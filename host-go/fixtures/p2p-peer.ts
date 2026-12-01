// The Node side of the libp2p interop tests (GH8-0, plan-go-host-g3-g5.md section LP "The FIRST interop test"):
// the Node host's own `P2PHost` (src/host/p2p.ts, imported unchanged), standalone as p2p-fetch-failures.test.ts's
// `asker()` builds it — loopback TCP only, no bootstrap, DHT, mDNS, UPnP or relay — with a fixed key through the
// Node host's own `Signer` (master-key or one-key), serving a small echo handler on `/http/1.1` and asking peers
// with `P2PHost.fetch`. Only CALLS the Node host; nothing under src/ is changed.
//
//   node --experimental-strip-types --no-warnings host-go/fixtures/p2p-peer.ts \
//        --key <hex> [--mode master|one-key] [--handle <h>] [--topics t1,t2] [--handles a,b,…]
//
// Prints one JSON line {peerId, nodePeerId, addrs, handle, mode, peerIds: {<handle>: <peer id>}, peerHost (p2p.ts
// peerHost of the node's own peer ID), hostPeerId} — peerIds is
// Signer.peerKey(h) → peerIdOf for every --handles entry — then answers JSON lines on stdin, one JSON line each
// on stdout: {id, op, ...} → {id, ok: true, ...} | {id, ok: false, error}.
//   connect   {peer, addrs}                         P2PHost.connect
//   fetch     {peer, url, method?, headers?, body? (base64), size? (a pattern body of size bytes),
//              chunked? (the body as a stream: chunked), abortAfter? (abort once this many body bytes are read),
//              close? (send `connection: close`)}
//             → {status, headers, len, sha256, text? (≤ 4096 bytes)} | {error} | {status, headers, bodyError, len}
//   streams   {peer}                                → {conns, http (open /http/1.1 streams to the peer)}
//   publish   {topic, data (base64)}                → {seqno (hex), recipients, msgId (hex, the JS id function)}
//   received  {}                                    → {messages: [{topic, from, seqno, data, msgId, eventMsgId}]}
//   subscribers {topic}                             → {peers}
//   score     {peer}                                → {score (gossipsub's), stats (its dump for the peer)}
//   served    {}                                    → {requests: [{method, url, host, headers, len, sha256}]}
//   reset     {}                                    → every connection of the node aborted
//   liveness  {lives: [{app, topic, window}]}       P2PHost.liveness
//   beacons   {beacons: [{app, topic, every, body}]} P2PHost.beacons
//   live      {topic}                               → {beats} (Liveness.live)
//   stored    {}                                    → {rows}: the in-memory BeatStore (host.db live_beats' rows)
//   told      {}                                    → {beats} the `beat` hook was told (and clears)
//   inbound   {verdict?}                            → {seen}: the front-door calls (and clears); verdict from now on
//   frame     {topic, body, at}                     → {frame}: beaconFrame signed as this instance
//   providers {topic, ms?}                          → {peers}: the skein DHT's providers of the topic's CID
//   declare   {topics?}                             P2PHost.declare (no topics: the handle leaves)
//   stop      {}                                    → the host stopped; the process exits
// More flags (GH8): --dht off|auto|client|server, --network <name> (default regtest), --bootstrap a,b,
// --discovery <ms>. The instance signs beats with its own wallet (signer.instanceKey), keeps beats in memory.
//
// The echo handler (the node's one handler): GET /big → 4 MiB of the pattern (content-length; `?chunked=1`:
// chunked); GET /reset-mid → 1 MiB of the pattern, then every inbound /http/1.1 stream reset (abort); GET /stream
// → a head and one chunk, then nothing until the stream goes; anything else: the body read, then JSON {method,
// url, host, headers, len, sha256}.

import { createHash } from "node:crypto";
import { createInterface } from "node:readline";
import type { IncomingMessage, ServerResponse } from "node:http";
import { PrivateKey } from "@bsv/sdk";
import { publicKeyToProtobuf } from "@libp2p/crypto/keys";
import { peerIdFromString } from "@libp2p/peer-id";
import { beaconFrame, dhtOf, HTTP_PROTOCOL, P2PHost, peerHost, peerIdOf, providersOf, topicCid, type NodeInterface } from "../../src/host/p2p.ts";
import type { BeatStore, StoredBeat } from "../../src/host/liveness.ts";
import { ProtoWallet } from "@bsv/sdk";
import { peerIdFromMultihash } from "@libp2p/peer-id";
import * as Digest from "multiformats/hashes/digest";
import { Signer } from "../../src/host/signer.ts";

const args = new Map<string, string>();
for (let i = 2; i < process.argv.length; i += 2) args.set(process.argv[i]!.replace(/^--/, ""), process.argv[i + 1] ?? "");
const mode = args.get("mode") ?? "master";
const key = PrivateKey.fromHex(args.get("key") ?? "71".repeat(32));
const signer = mode === "one-key" ? Signer.oneKey(key) : new Signer(key);
const handle = args.get("handle") ?? "peer";
const topics = (args.get("topics") ?? "").split(",").filter(Boolean);
const handles = (args.get("handles") ?? "").split(",").filter(Boolean);

const hex = (b: Uint8Array) => Buffer.from(b).toString("hex");
const b64 = (b: Uint8Array) => Buffer.from(b).toString("base64");
const u64 = (n: bigint) => { const b = new Uint8Array(8); new DataView(b.buffer).setBigUint64(0, n, false); return b; };
/** The pattern body: byte i = (i * 7 + 3) mod 256. */
const pattern = (from: number, n: number) => { const b = Buffer.alloc(n); for (let i = 0; i < n; i++) b[i] = ((from + i) * 7 + 3) & 0xff; return b; };
const MiB = 1 << 20;

// ---- the echo handler
const served: unknown[] = [];
let host: P2PHost;
function serve(_on: NodeInterface) {
  return (req: IncomingMessage, res: ServerResponse) => {
    req.on("error", () => {});
    res.on("error", () => {});
    const u = new URL(req.url ?? "/", "http://x");
    if (req.method === "GET" && u.pathname === "/big") {
      const total = Number(u.searchParams.get("n") ?? 4 * MiB);
      if (u.searchParams.get("chunked")) res.writeHead(200, { "content-type": "application/octet-stream" });
      else res.writeHead(200, { "content-type": "application/octet-stream", "content-length": String(total) });
      let at = 0;
      const more = () => {
        while (at < total) {
          const n = Math.min(64 * 1024, total - at);
          const ok = res.write(pattern(at, n));
          at += n;
          if (!ok) { res.once("drain", more); return; }
        }
        res.end();
      };
      more();
      return;
    }
    if (req.method === "GET" && u.pathname === "/reset-mid") {
      res.writeHead(200, { "content-type": "application/octet-stream", "content-length": String(4 * MiB) });
      res.write(pattern(0, MiB), () => {
        setTimeout(() => {
          if (process.env.SKEIN_INTEROP_VERBOSE) for (const c of host.node(handle)!.getConnections()) process.stderr.write(`p2p-peer:   before: conn ${c.id} ${c.status}: ${c.streams.map((s) => `${s.id} ${s.protocol} ${s.direction} ${s.status} r=${s.readStatus} w=${s.writeStatus}`).join("; ")}\n`);
          let n = 0;
          for (const c of host.node(handle)!.getConnections()) for (const s of [...c.streams]) if (s.protocol === HTTP_PROTOCOL && s.direction === "inbound") { n++; s.abort(new Error("reset by the fixture")); }
          process.stderr.write(`p2p-peer: /reset-mid: ${n} inbound ${HTTP_PROTOCOL} stream(s) reset\n`);
          if (process.env.SKEIN_INTEROP_VERBOSE) for (const c of host.node(handle)!.getConnections()) process.stderr.write(`p2p-peer:   conn ${c.id} ${c.status}: ${c.streams.map((s) => `${s.id} ${s.protocol} ${s.direction} ${s.status} r=${s.readStatus} w=${s.writeStatus}`).join("; ")}\n`);
        }, 100);
      });
      return;
    }
    if (u.pathname === "/stream") { res.writeHead(200, { "content-type": "text/plain" }); res.write("the first chunk\n"); return; }
    const h = createHash("sha256");
    let len = 0;
    req.on("data", (c: Buffer) => { h.update(c); len += c.length; });
    req.on("end", () => {
      const seen = { method: req.method, url: req.url, host: req.headers.host, headers: req.rawHeaders, len, sha256: h.digest("hex") };
      served.push(seen);
      res.writeHead(200, { "content-type": "application/json" }).end(JSON.stringify(seen));
    });
  };
}

// ---- gossip: what the node received (the library's own id, and the JS id function recomputed)
const received: unknown[] = [];
// GH8: the instance's beat signer and identity as the router's (signAs: the instance wallet, [2, "metanet handles
// envelope"] / send / anyone), a BeatStore in memory (host.db live_beats' rows), the beats told (the router's beat hook).
const dhtMode = (args.get("dht") ?? "off") as "off" | "auto" | "client" | "server";
const network = args.get("network") ?? "regtest";
const stored = new Map<string, StoredBeat & { handle: string }>();
const beatStore: BeatStore = {
  putBeat: (h, topic, b) => { stored.set(`${h} ${topic} ${b.sender}`, { handle: h, topic, ...b }); },
  beatsOf: (h, topic) => [...stored.values()].filter((r) => r.handle === h && (topic === undefined || r.topic === topic)),
  dropBeats: (h, topic, sender) => { for (const [k, r] of stored) if (r.handle === h && (topic === undefined || r.topic === topic) && (sender === undefined || r.sender === sender)) stored.delete(k); },
};
const told: unknown[] = [];
const inboundSeen: unknown[] = [];
let inboundVerdict: "accept" | "reject" | "ignore" = "accept";
const instanceWallet = (h: string) => new ProtoWallet(signer.instanceKey(h));
host = new P2PHost({
  host: { listen: ["/ip4/127.0.0.1/tcp/0"], bootstrap: (args.get("bootstrap") ?? "").split(",").filter(Boolean), dht: dhtMode, relays: [], mdns: false, network },
  keyOf: (h) => signer.peerKey(h),
  hostKey: signer.hostPeerKey(),
  inbound: async (h, c) => { inboundSeen.push({ handle: h, topic: c.topic, from: peerIdFromMultihash(Digest.decode(c.from)).toString(), seqno: hex(c.seqno!), body: b64(c.body) }); return { verdict: inboundVerdict }; },
  serve,
  discoveryMs: Number(args.get("discovery") ?? 3_600_000),
  sign: async (h, d) => Uint8Array.from((await instanceWallet(h).createSignature({ protocolID: [2, "metanet handles envelope"], keyID: "send", counterparty: "anyone", data: [...d] })).signature),
  identity: async (h) => Uint8Array.from(signer.instanceKey(h).toPublicKey().encode(true) as number[]),
  beat: (h, topic, b) => { told.push({ handle: h, topic, sender: b.sender, at: b.at, body: b64(b.body), from: b.from }); },
  beats: beatStore,
  log: (source, line) => process.stderr.write(`p2p-peer ${source}: ${line}\n`),
});
await host.declare(handle, { topics });
const node = host.node(handle)!;
type Ps = { addEventListener(e: string, f: (ev: CustomEvent) => void): void; getScore(p: string): number; dumpPeerScoreStats(): Record<string, unknown>; getSubscribers(t: string): { toString(): string }[] };
const ps = (node.services as unknown as { pubsub: Ps }).pubsub;
const jsMsgId = (k: Parameters<typeof publicKeyToProtobuf>[0], seqno: bigint) => { const p = publicKeyToProtobuf(k); const out = new Uint8Array(p.length + 8); out.set(p); out.set(u64(seqno), p.length); return out; };
ps.addEventListener("gossipsub:message", (ev) => {
  const { msg, msgId } = ev.detail as { msgId: string; msg: { type: string; topic: string; from: { publicKey?: never; toString(): string }; key: never; sequenceNumber: bigint; data: Uint8Array } };
  if (msg.type !== "signed") return;
  received.push({
    topic: msg.topic, from: msg.from.toString(), seqno: hex(u64(msg.sequenceNumber)), data: b64(msg.data),
    msgId: hex(jsMsgId(msg.from.publicKey ?? msg.key, msg.sequenceNumber)), eventMsgId: hex(Buffer.from(msgId, "base64")),
  });
});

const peerIds: Record<string, string> = {};
for (const h of handles) peerIds[h] = peerIdOf(signer.peerKey(h)).toString();
process.stdout.write(JSON.stringify({ peerId: host.peerId(handle), nodePeerId: node.peerId.toString(), addrs: host.addrs(handle), handle, mode, peerIds, peerHost: peerHost(node.peerId.toString()), hostPeerId: peerIdOf(signer.hostPeerKey()).toString() }) + "\n");

// ---- the ops
const errText = (e: unknown) => { const x = e as Error & { cause?: Error & { code?: string } }; return `${x?.name}: ${x?.message}${x?.cause ? ` (cause: ${x.cause.message ?? x.cause})` : ""}`; };
async function op(m: Record<string, any>): Promise<Record<string, unknown>> {
  switch (m.op) {
    case "connect": await host.connect(handle, m.peer, m.addrs ?? []); return {};
    case "fetch": {
      const ctl = new AbortController();
      const headers: Record<string, string> = { ...(m.headers ?? {}) };
      if (m.close) headers["connection"] = "close";
      let body: BodyInit | undefined;
      const raw = m.body !== undefined ? Buffer.from(m.body, "base64") : m.size !== undefined ? pattern(0, m.size) : undefined;
      if (raw && m.chunked) {
        let at = 0;
        body = new ReadableStream<Uint8Array>({ pull(c) { if (at >= raw.length) { c.close(); return; } const n = Math.min(64 * 1024, raw.length - at); c.enqueue(raw.subarray(at, at + n)); at += n; } }) as never;
      } else if (raw) body = raw;
      let r;
      try {
        r = await host.fetch(handle, m.peer, m.url, { method: m.method ?? "GET", headers, ...(body ? { body, duplex: "half" } : {}), signal: ctl.signal } as never);
      } catch (e) { return { error: errText(e) }; }
      const hdrs: Record<string, string> = {};
      r.headers.forEach((v, k) => { hdrs[k] = v; });
      const h = createHash("sha256");
      let len = 0;
      const chunks: Buffer[] = [];
      try {
        const reader = r.body!.getReader();
        for (;;) {
          const { done, value } = await reader.read();
          if (done) break;
          h.update(value); len += value.length;
          if (len <= 4096) chunks.push(Buffer.from(value));
          if (m.abortAfter !== undefined && len >= m.abortAfter) { const t0 = Date.now(); ctl.abort(); try { await reader.read(); } catch (e) { return { status: r.status, headers: hdrs, len, aborted: errText(e), abortMs: Date.now() - t0 }; } return { status: r.status, headers: hdrs, len, aborted: "read after abort did not reject" }; }
        }
      } catch (e) { return { status: r.status, headers: hdrs, bodyError: errText(e), len }; }
      return { status: r.status, headers: hdrs, len, sha256: h.digest("hex"), ...(len <= 4096 ? { text: Buffer.concat(chunks).toString("utf8") } : {}) };
    }
    case "streams": {
      const conns = node.getConnections(peerIdFromString(m.peer));
      return { conns: conns.length, http: conns.flatMap((c) => c.streams).filter((s) => s.protocol === HTTP_PROTOCOL).length };
    }
    case "publish": {
      const r = await host.publish(handle, m.topic, Buffer.from(m.data, "base64"));
      const seqno = new DataView(r.seqno.buffer, r.seqno.byteOffset, 8).getBigUint64(0, false);
      return { seqno: hex(r.seqno), recipients: r.recipients, msgId: hex(jsMsgId(node.peerId.publicKey as never, seqno)) };
    }
    case "received": return { messages: received.splice(0) };
    case "subscribers": return { peers: ps.getSubscribers(m.topic).map(String) };
    case "score": return { score: ps.getScore(m.peer), stats: ps.dumpPeerScoreStats()[m.peer] ?? null };
    case "served": return { requests: served.splice(0) };
    case "reset": for (const c of [...node.getConnections()]) c.abort(new Error("reset by the fixture")); return {};
    case "liveness": host.liveness(handle, m.lives); return {};
    case "beacons": host.beacons(handle, (m.beacons as Array<Record<string, any>>).map((b) => ({ app: b.app, topic: b.topic, every: b.every, body: Buffer.from(b.body, "base64") }))); return {};
    case "live": return { beats: host.live.live(handle, m.topic).map((b) => ({ sender: b.sender, at: b.at, body: b64(b.body), from: b.from })) };
    case "stored": return { rows: [...stored.values()].map((r) => ({ handle: r.handle, topic: r.topic, sender: r.sender, at: r.at, from: r.from, frame: hex(r.frame) })) };
    case "told": return { beats: told.splice(0) };
    case "inbound": if (m.verdict) inboundVerdict = m.verdict; return { seen: inboundSeen.splice(0) };
    case "frame": return { frame: hex(await beaconFrame(m.topic, Buffer.from(m.body ?? "", "base64"), m.at, Uint8Array.from(signer.instanceKey(handle).toPublicKey().encode(true) as number[]), async (d) => Uint8Array.from((await instanceWallet(handle).createSignature({ protocolID: [2, "metanet handles envelope"], keyID: "send", counterparty: "anyone", data: [...d] })).signature))) };
    case "providers": {
      const dht = dhtOf(node);
      if (!dht) return { peers: [] };
      const out: string[] = [];
      for await (const p of providersOf(dht, await topicCid(m.topic), { signal: AbortSignal.timeout(m.ms ?? 10_000) })) out.push(p.id.toString());
      return { peers: out };
    }
    case "declare": await host.declare(handle, m.topics ? { topics: m.topics } : undefined); return {};
    case "stop": await host.stop(); return {};
    default: throw new Error(`unknown op ${m.op}`);
  }
}

const rl = createInterface({ input: process.stdin });
rl.on("line", (line) => {
  let m: Record<string, any>;
  try { m = JSON.parse(line); } catch { return; }
  void op(m).then(
    (r) => { process.stdout.write(JSON.stringify({ id: m.id, ok: true, ...r }) + "\n"); if (m.op === "stop") process.exit(0); },
    (e) => process.stdout.write(JSON.stringify({ id: m.id, ok: false, error: errText(e) }) + "\n"),
  );
});
rl.on("close", () => { void host.stop().finally(() => process.exit(0)); });
process.on("unhandledRejection", (e) => { process.stderr.write(`p2p-peer: UNHANDLED rejection ${errText(e)}\n`); process.stdout.write(JSON.stringify({ unhandled: errText(e) }) + "\n"); });
process.on("uncaughtException", (e) => { process.stderr.write(`p2p-peer: UNCAUGHT ${errText(e)}\n`); process.stdout.write(JSON.stringify({ unhandled: errText(e) }) + "\n"); });

// A request over a direct connection that fails is an ordinary failure of THAT request, never the
// process's (build-PX6 BLOCKER, 2026-12-01): `P2PHost.fetch` rejects (or its answer's body errors) in
// bounded time in every failure mode — the peer refuses the connection; the peer is unreachable (no
// address; an address that accepts and never speaks); the dial is in progress when this node stops; the
// caller's signal fires before the connection, during the request, during the response body; the peer
// accepts the connection but does not speak HTTP on it (no /http/1.1 handler); the peer closes the
// connection mid-request and mid-response; the peer stops while a response is streaming; a real host that
// stopped — and nothing is left unhandled (the probe below, in this file only) and nothing keeps the
// process alive once the nodes stop. The server side's mirror: a client that sends garbage, or resets
// mid-request or mid-response, or a request it cannot parse (refused: a 400 or the stream reset), does not crash
// or wedge the answering host — it answers the next request.
// Loopback only: no bootstrap, DHT, mDNS or UPnP.

import { test } from "node:test";
import type { IncomingMessage, ServerResponse } from "node:http";
import assert from "node:assert/strict";
import * as net from "node:net";
import { PrivateKey } from "@bsv/sdk";
import { createLibp2p, type Libp2p } from "libp2p";
import { tcp } from "@libp2p/tcp";
import { noise } from "@chainsafe/libp2p-noise";
import { yamux } from "@chainsafe/libp2p-yamux";
import { generateKeyPair } from "@libp2p/crypto/keys";
import { peerIdFromPrivateKey } from "@libp2p/peer-id";
import { multiaddr } from "@multiformats/multiaddr";
import { Signer } from "./signer.ts";
import { HTTP_PROTOCOL, P2PHost, type NodeInterface } from "./p2p.ts";
import { testHost } from "./testhost.ts";

// ---- the probe: anything unhandled anywhere in this file's process (a listener here only; the host adds none)
const unhandled: string[] = [];
const onRejection = (e: unknown) => { unhandled.push(`unhandledRejection: ${(e as Error)?.stack ?? String(e)}`); };
const onException = (e: unknown) => { unhandled.push(`uncaughtException: ${(e as Error)?.stack ?? String(e)}`); };
process.on("unhandledRejection", onRejection);
process.on("uncaughtException", onException);
const KEPT = ["TCPSocketWrap", "TCPServerWrap", "Timeout", "PipeWrap"];
const kept = () => process.getActiveResourcesInfo().filter((r) => KEPT.includes(r)).sort();
const baseline = kept();

const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms));
/** `p` settles within `ms`: its outcome ({ok, value} | {ok: false, error}). */
async function within<T>(ms: number, p: Promise<T>, what: string): Promise<{ ok: true; value: T } | { ok: false; error: Error }> {
  let timer: NodeJS.Timeout | undefined;
  const bound = new Promise<never>((_, rej) => { timer = setTimeout(() => rej(new Error(`BOUND: ${what} did not settle in ${ms} ms`)), ms); });
  try {
    return await Promise.race([p.then((value) => ({ ok: true as const, value }), (error: Error) => ({ ok: false as const, error })), bound]);
  } finally { clearTimeout(timer); }
}
/** `p` rejects within `ms`; the error's message (with its cause's). */
async function rejects(ms: number, p: Promise<unknown>, what: string): Promise<string> {
  const r = await within(ms, p, what);
  assert.equal(r.ok, false, `${what}: rejects`);
  const e = (r as { error: Error }).error;
  const said = `${e.name}: ${e.message}${e.cause ? ` (cause: ${(e.cause as Error).message ?? e.cause})` : ""}`;
  console.log(`  ${what} → ${said}`);
  return said;
}
/** The probe's entries from here on: `clean(what)` asserts none came (after a moment for late rejections). */
function probe() {
  const from = unhandled.length;
  return async (what: string) => {
    await sleep(300);
    assert.deepEqual(unhandled.slice(from), [], `${what}: nothing unhandled`);
  };
}

type T = { after(f: () => unknown): void };
const signer = new Signer(PrivateKey.fromHex("71".repeat(32)));
/** A P2PHost on loopback (no bootstrap, DHT, mDNS, UPnP) serving `serve` on its nodes. */
function p2pHost(t: T, serve?: (on: NodeInterface) => (req: IncomingMessage, res: ServerResponse) => void) {
  const h = new P2PHost({
    host: { listen: ["/ip4/127.0.0.1/tcp/0"], bootstrap: [], dht: "off", relays: [], mdns: false },
    keyOf: (x) => signer.peerKey(x), inbound: async () => ({ verdict: "accept" }), discoveryMs: 60_000,
    ...(serve ? { serve } : {}),
  });
  t.after(() => h.stop());
  return h;
}
/** The asking side: a host with one node, `ask`. */
async function asker(t: T) {
  const h = p2pHost(t);
  await h.declare("ask", { topics: [] });
  return h;
}
/** The address of a peer's node (libp2p's own: it ends /p2p/<id>, so the dial needs no peer store). */
const at = (h: P2PHost, handle: string) => h.addrs(handle).find((a) => !a.includes("/ws"))!;
/** A peer ID nobody runs. */
const nobody = async () => peerIdFromPrivateKey(await generateKeyPair("Ed25519")).toString();
/** A loopback TCP port nothing listens on. */
async function closedPort(): Promise<number> {
  const s = net.createServer();
  await new Promise<void>((r) => s.listen(0, "127.0.0.1", r));
  const port = (s.address() as net.AddressInfo).port;
  await new Promise<void>((r) => s.close(() => r()));
  return port;
}
/** A loopback TCP server that accepts and never says a word (closed, with its sockets, after the test). */
async function silentServer(t: T): Promise<number> {
  const socks = new Set<net.Socket>();
  const s = net.createServer((c) => { socks.add(c); c.on("error", () => {}); });
  await new Promise<void>((r) => s.listen(0, "127.0.0.1", r));
  t.after(async () => { for (const c of socks) c.destroy(); await new Promise<void>((r) => s.close(() => r())); });
  return (s.address() as net.AddressInfo).port;
}
/** A request body that sends one chunk and then waits for ever (until the request is torn down). */
function endlessBody() {
  return new ReadableStream<Uint8Array>({
    start(c) { c.enqueue(new TextEncoder().encode("the start of a body")); },
    pull() { return new Promise(() => {}); },
  });
}
/** A request body that sends a chunk every 50 ms for 5 s (undici does not cancel a request's body stream when the request fails: the test's own timer ends it). */
function tricklingBody() {
  let timer: NodeJS.Timeout | undefined;
  const t0 = Date.now();
  return new ReadableStream<Uint8Array>({
    start(c) {
      timer = setInterval(() => {
        try { if (Date.now() - t0 > 5_000) { clearInterval(timer); c.close(); } else c.enqueue(new TextEncoder().encode("more ")); } catch { clearInterval(timer); }
      }, 50);
    },
    cancel() { clearInterval(timer); },
  });
}
/** A server that, per path: /hang-request (reads the head, never answers), /stream (a head and one chunk, then nothing), else 200 "ok". */
function scripted(seen: string[]) {
  return () => (req: IncomingMessage, res: ServerResponse) => {
    seen.push(req.url ?? "");
    req.on("error", () => {});
    res.on("error", () => {});
    if (req.url === "/hang-request") return;
    if (req.url === "/stream") { res.writeHead(200, { "content-type": "text/plain" }); res.write("the first chunk\n"); return; }
    res.writeHead(200, { "content-type": "text/plain" }).end("ok");
  };
}
const until = async (f: () => boolean, what: string, ms = 10_000) => { const t0 = Date.now(); while (!f()) { if (Date.now() - t0 > ms) throw new Error(`timed out: ${what}`); await sleep(20); } };
/** Every connection between `h`'s node and peers, aborted (a reset, as a crashed peer's). */
const resetAll = (h: P2PHost, handle: string) => { for (const c of h.node(handle)!.getConnections()) c.abort(new Error("reset by the test")); };
/** `a`'s node holds no connection to `b`'s any more (it saw the reset or close). */
const gone = (a: P2PHost, b: P2PHost, handle: string) => until(() => a.node("ask")!.getConnections().every((c) => c.remotePeer.toString() !== b.peerId(handle)), "the connection gone on the asking side");

const BOUND = 15_000; // every failure below settles well inside this (the connect bound is 10 s)

test("fetch fails as a rejection: the peer refuses the connection (nothing listens on its port)", { timeout: 60_000 }, async (t) => {
  const clean = probe();
  const a = await asker(t);
  const peer = `/ip4/127.0.0.1/tcp/${await closedPort()}/p2p/${await nobody()}`;
  await rejects(BOUND, a.fetch("ask", peer, "/x"), "refused");
  await rejects(BOUND, a.fetch("ask", peer, "/x"), "refused again (the kept client)");
  await clean("refused");
});

test("fetch fails as a rejection: the peer is unreachable — no address known; an address that accepts and never speaks (the connect bound)", { timeout: 60_000 }, async (t) => {
  const clean = probe();
  const a = await asker(t);
  await rejects(BOUND, a.fetch("ask", await nobody(), "/x"), "no address");
  const port = await silentServer(t);
  const t0 = Date.now();
  await rejects(BOUND, a.fetch("ask", `/ip4/127.0.0.1/tcp/${port}/p2p/${await nobody()}`, "/x"), "silent (no signal: the connect bound)");
  console.log(`  silent: settled in ${Date.now() - t0} ms`);
  await clean("unreachable");
});

test("fetch fails as a rejection: the dial is in progress when this node stops", { timeout: 60_000 }, async (t) => {
  const clean = probe();
  const a = await asker(t);
  const port = await silentServer(t);
  const pending = a.fetch("ask", `/ip4/127.0.0.1/tcp/${port}/p2p/${await nobody()}`, "/x");
  const settled = within(BOUND, pending, "the dial at stop");
  await sleep(300);
  await a.stop();
  const r = await settled;
  assert.equal(r.ok, false, "rejects");
  console.log(`  dial at stop → ${(r as { error: Error }).error.message}`);
  await clean("dial at stop");
  await assert.rejects(a.fetch("ask", `/ip4/127.0.0.1/tcp/${port}/p2p/${await nobody()}`, "/x"), "a fetch on a stopped host rejects");
  await clean("fetch after stop");
});

test("fetch fails as a rejection: the caller's signal fires before the connection (aborted already; during the dial), then the node stops", { timeout: 60_000 }, async (t) => {
  const clean = probe();
  const a = await asker(t);
  const port = await silentServer(t);
  const peer = `/ip4/127.0.0.1/tcp/${port}/p2p/${await nobody()}`;
  await rejects(BOUND, a.fetch("ask", peer, "/x", { signal: AbortSignal.abort() }), "aborted already");
  const ctl = new AbortController();
  const p = a.fetch("ask", peer, "/x", { signal: ctl.signal });
  await sleep(300);
  const t0 = Date.now();
  ctl.abort();
  await rejects(BOUND, p, "aborted during the dial");
  assert.ok(Date.now() - t0 < 2_000, "the abort is felt at once");
  await a.stop(); // the build-PX6 path: the abandoned dial was still running when the node stopped
  await clean("abort before the connection");
});

test("fetch fails as a rejection: the caller's signal fires during the request (body still sending) and during the response body", { timeout: 60_000 }, async (t) => {
  const clean = probe();
  const seen: string[] = [];
  const b = p2pHost(t, scripted(seen));
  await b.declare("srv", { topics: [] });
  const a = await asker(t);
  const peer = at(b, "srv");
  assert.equal(await (await a.fetch("ask", peer, "/ok")).text(), "ok", "the peer answers");
  // during the request: the head sent, the body still going, the server not answering
  const c1 = new AbortController();
  const p1 = a.fetch("ask", peer, "/hang-request", { method: "POST", body: endlessBody(), duplex: "half", signal: c1.signal } as never);
  await until(() => seen.includes("/hang-request"), "the server saw the request");
  c1.abort();
  await rejects(BOUND, p1, "aborted during the request");
  // during the response body: the head and a first chunk came, the rest never does
  const c2 = new AbortController();
  const r = await a.fetch("ask", peer, "/stream", { signal: c2.signal });
  assert.equal(r.status, 200);
  const reader = r.body!.getReader();
  assert.equal(new TextDecoder().decode((await reader.read()).value), "the first chunk\n");
  const rest = reader.read();
  c2.abort();
  await rejects(BOUND, rest, "aborted during the response body");
  assert.equal(await (await a.fetch("ask", peer, "/ok")).text(), "ok", "the same peer answers the next request");
  await a.stop();
  await clean("abort during the request and the body");
});

test("fetch fails as a rejection: the peer accepts the connection but has no /http/1.1 handler", { timeout: 60_000 }, async (t) => {
  const clean = probe();
  const raw: Libp2p = await createLibp2p({ addresses: { listen: ["/ip4/127.0.0.1/tcp/0"] }, transports: [tcp()], connectionEncrypters: [noise()], streamMuxers: [yamux()] });
  t.after(() => raw.stop());
  assert.ok(!raw.getProtocols().includes(HTTP_PROTOCOL));
  const a = await asker(t);
  const peer = raw.getMultiaddrs()[0]!.toString();
  await rejects(BOUND, a.fetch("ask", peer, "/x"), "no handler for the label");
  await rejects(BOUND, a.fetch("ask", peer, "/x"), "no handler, again (the connection kept)");
  await a.stop();
  await clean("no handler");
});

test("fetch fails as a rejection: the peer closes the connection mid-request and mid-response", { timeout: 60_000 }, async (t) => {
  const clean = probe();
  const seen: string[] = [];
  const b = p2pHost(t, scripted(seen));
  await b.declare("srv", { topics: [] });
  const a = await asker(t);
  const peer = at(b, "srv");
  // mid-request: the head arrived, the body is still being sent
  const p1 = a.fetch("ask", peer, "/hang-request", { method: "POST", body: endlessBody(), duplex: "half" } as never);
  await until(() => seen.includes("/hang-request"), "the server saw the request");
  resetAll(b, "srv");
  await rejects(BOUND, p1, "the peer reset mid-request");
  await gone(a, b, "srv");
  // mid-request, the body still being written: a reset; then a clean close (each of the peer's streams closed, then the connection)
  for (const how of ["reset", "close"] as const) {
    seen.length = 0;
    const p = a.fetch("ask", peer, "/hang-request", { method: "POST", body: tricklingBody(), duplex: "half" } as never);
    await until(() => seen.includes("/hang-request"), "the server saw the request");
    await sleep(200); // a few chunks written
    const failed = rejects(BOUND, p, `the peer ${how === "reset" ? "reset" : "closed"} the connection while the body was being written`); // handled before the close is awaited
    if (how === "reset") resetAll(b, "srv");
    else await Promise.all(b.node("srv")!.getConnections().map((c) => c.close({ signal: AbortSignal.timeout(5_000) }).catch((e: Error) => c.abort(e))));
    await failed;
    await gone(a, b, "srv");
  }
  // mid-response: the head and a first chunk came
  const r = await a.fetch("ask", peer, "/stream");
  const reader = r.body!.getReader();
  await reader.read();
  const rest = reader.read();
  resetAll(b, "srv");
  await rejects(BOUND, rest, "the peer reset mid-response");
  await gone(a, b, "srv");
  // a clean close (not a reset) mid-response: the body still fails (no end of the chunked body)
  const r2 = await a.fetch("ask", peer, "/stream");
  const reader2 = r2.body!.getReader();
  await reader2.read();
  const rest2 = reader2.read();
  await Promise.all(b.node("srv")!.getConnections().map((c) => c.close()));
  await rejects(BOUND, rest2, "the peer closed mid-response");
  await gone(a, b, "srv");
  await sleep(1_100); // libp2p's inbound rate limit (inboundConnectionThreshold, 5 a second from one address): this test opened six
  assert.equal(await (await a.fetch("ask", peer, "/ok")).text(), "ok", "the next request is answered on a new connection");
  await a.stop();
  await clean("peer closes");
});

test("fetch fails as a rejection: the peer stops while a response is streaming; then it is down", { timeout: 60_000 }, async (t) => {
  const clean = probe();
  const seen: string[] = [];
  const b = p2pHost(t, scripted(seen));
  await b.declare("srv", { topics: [] });
  const a = await asker(t);
  const peer = at(b, "srv");
  const r = await a.fetch("ask", peer, "/stream");
  const reader = r.body!.getReader();
  await reader.read();
  const rest = reader.read();
  await b.stop();
  await rejects(BOUND, rest, "the peer stopped mid-stream");
  await rejects(BOUND, a.fetch("ask", peer, "/ok"), "the peer is down (its port closed)");
  await a.stop();
  await clean("peer stops");
});

test("a real host: a request to a host that stopped rejects (sync and the relay's case); the asker keeps going", { timeout: 120_000 }, async (t) => {
  const clean = probe();
  const h1 = await testHost(t, { libp2p: true });
  await h1.instance("a");
  await h1.router.start();
  await h1.router.p2p!.declare("a", { topics: [] });
  const h2 = await testHost(t, { libp2p: true });
  await h2.instance("b");
  await h2.router.start();
  await h2.router.p2p!.declare("b", { topics: [] });
  const peerA = h1.router.p2p!.peerId("a");
  await h2.router.p2p!.connect("b", peerA, h1.router.p2p!.addrs("a"));
  assert.equal((await h2.router.p2p!.fetch("b", peerA, "/@a/.well-known/skein")).status, 200);
  // an event stream (held open by the host) is streaming when the host stops
  const r = await h2.router.p2p!.fetch("b", peerA, "/@a/events/", { headers: { accept: "text/event-stream" } });
  assert.equal(r.status, 200);
  const body = r.arrayBuffer();
  await h1.router.stop();
  const end = await within(BOUND, body, "the event stream when its host stopped");
  console.log(`  the event stream at the host's stop → ${end.ok ? "ended" : end.error.message}`);
  await rejects(BOUND, h2.router.p2p!.fetch("b", peerA, "/@a/.well-known/skein"), "the host is down");
  await rejects(BOUND, h2.router.p2p!.fetch("b", peerA, "/@a/.well-known/skein", { signal: AbortSignal.timeout(500) }), "the host is down, with a bound");
  await h2.router.stop();
  await clean("a real host stopped");
});

test("the server side: garbage, a reset mid-request and mid-response, a head never finished — the host answers the next request", { timeout: 120_000 }, async (t) => {
  const clean = probe();
  const h1 = await testHost(t, { libp2p: true });
  await h1.instance("a");
  await h1.router.start();
  await h1.router.p2p!.declare("a", { topics: [] });
  const a = await asker(t);
  const target = h1.router.p2p!.addrs("a").find((x) => !x.includes("/ws"))!;
  const node = a.node("ask")!;
  const ok = async (what: string) => {
    const r = await within(BOUND, a.fetch("ask", target, "/@a/.well-known/skein"), what);
    assert.ok(r.ok, `${what}: answered`);
    assert.equal((r as { value: { status: number } }).value.status, 200, `${what}: 200`);
  };
  await ok("before");
  /** A raw /http/1.1 stream to the host: `bytes` sent; resolves with what came back before `then` ran. */
  const raw = async (bytes: string, then: (s: Awaited<ReturnType<Libp2p["dialProtocol"]>>, got: () => string) => Promise<void>) => {
    const s = await node.dialProtocol(multiaddr(target), HTTP_PROTOCOL);
    let got = "";
    s.addEventListener("message", (e) => { got += new TextDecoder().decode((e as unknown as { data: { subarray(): Uint8Array } }).data.subarray()); });
    s.send(new TextEncoder().encode(bytes));
    await then(s, () => got);
    return got;
  };
  // garbage: not HTTP at all
  const g = await raw("\x00\x01\x02 this is not HTTP\r\n\r\n", async (_s, got) => { await until(() => got().length > 0, "an answer to garbage", 5_000).catch(() => {}); });
  console.log(`  garbage → ${JSON.stringify(g.split("\r\n")[0])}`);
  await ok("after garbage");
  // a head never finished, then the stream closed
  await raw("GET /@a/.well-known/skein HTTP/1.1\r\nhost: x", async (s) => { await sleep(200); await s.close(); });
  await ok("after an unfinished head");
  // reset mid-request: a POST whose body never completes
  await raw("POST /@a/.well-known/auth HTTP/1.1\r\nhost: x\r\ncontent-type: application/json\r\ncontent-length: 1000\r\n\r\n{\"ver", async (s) => { await sleep(300); s.abort(new Error("the client reset mid-request")); });
  await ok("after a reset mid-request");
  // the client closes its whole connection (cleanly, not a reset) mid-request: the host's HTTP server answers the
  // broken request with a 400 on a stream already closed both ways (build-fetch-failures: the patched socket)
  await raw("POST /@a/.well-known/auth HTTP/1.1\r\nhost: x\r\ncontent-type: application/json\r\ncontent-length: 1000\r\n\r\n{\"ver", async () => {
    await sleep(300);
    await Promise.all(node.getConnections().map((c) => c.close({ signal: AbortSignal.timeout(5_000) }).catch((e: Error) => c.abort(e))));
  });
  await ok("after a clean close mid-request");
  // reset mid-response: an event stream (held open) reset once its head came
  await raw("GET /@a/events/ HTTP/1.1\r\nhost: x\r\naccept: text/event-stream\r\n\r\n", async (s, got) => { await until(() => got().startsWith("HTTP/1.1 200"), "the event stream's head"); s.abort(new Error("the client reset mid-response")); });
  await ok("after a reset mid-response");
  // the whole connection reset while an event stream is open
  await raw("GET /@a/events/ HTTP/1.1\r\nhost: x\r\naccept: text/event-stream\r\n\r\n", async (_s, got) => { await until(() => got().startsWith("HTTP/1.1 200"), "the event stream's head"); resetAll(a, "ask"); });
  await ok("after the connection was reset");
  // A request the host cannot parse (build-badreq, GH6 F1; the planner's ruling on build-G3 F3: the CLIENT's error,
  // refused 400 before any routing, never fatal). Over a direct connection what refuses it is the serving side's
  // transport: the client gets a 400 (the Node host's listener — JSON ERR_BAD_REQUEST — for a malformed escape; the
  // Go host's server — plain 400 — for both) OR the stream is reset (@libp2p/http's own registrar builds the URL
  // first and resets the stream on a Host that makes none, before the Node host's handler). Either way nothing goes
  // unhandled, the serving host stays up, and the next ordinary request on a new stream is answered.
  /** A whole answer in `g` (by content-length, chunked to its end, or closed by the peer after its head). */
  const whole = (g: string, s: { remoteWriteStatus?: string }) => {
    const head = g.indexOf("\r\n\r\n");
    if (head < 0) return false;
    const len = /\r\ncontent-length: (\d+)/i.exec(g.slice(0, head));
    if (len) return g.length >= head + 4 + Number(len[1]);
    if (/\r\ntransfer-encoding: chunked/i.test(g.slice(0, head))) return g.endsWith("\r\n0\r\n\r\n");
    return s.remoteWriteStatus !== undefined && s.remoteWriteStatus !== "writable";
  };
  for (const [what, req] of [
    ["an event stream at /@%zz/events", "GET /@%zz/events/ HTTP/1.1\r\nhost: x\r\naccept: text/event-stream\r\n\r\n"],
    ["no event stream at /@%zz/events", "GET /@%zz/events/ HTTP/1.1\r\nhost: x\r\n\r\n"],
    ["an event stream, Host 'a b'", "GET /@a/events/ HTTP/1.1\r\nhost: a b\r\naccept: text/event-stream\r\n\r\n"],
    ["no event stream, Host 'a b'", "GET /@a/.well-known/skein HTTP/1.1\r\nhost: a b\r\n\r\n"],
  ] as const) {
    const from = unhandled.length;
    let status = "";
    const got = await raw(req, async (s, got) => {
      await until(() => s.status !== "open" || whole(got(), s as unknown as { remoteWriteStatus?: string }), `${what}: refused`, 5_000);
      status = s.status;
      if (s.status === "open") await s.close();
    });
    console.log(`  ${what} → ${JSON.stringify(got.split("\r\n")[0])} (stream ${status})`);
    assert.ok(/^HTTP\/1\.1 400 /.test(got) || (got === "" && status === "reset"), `${what}: refused — a 400, or the stream reset (got ${JSON.stringify(got.slice(0, 80))}, stream ${status})`);
    if (/^HTTP\/1\.1 400 /.test(got) && /\r\ncontent-type: application\/json/i.test(got)) {
      assert.match(got, /\r\naccess-control-allow-origin: \*\r\n/i, `${what}: CORS`);
      assert.match(got, /"code":"ERR_BAD_REQUEST"/, `${what}: the code`);
    }
    await sleep(100);
    assert.deepEqual(unhandled.slice(from), [], `${what}: nothing unhandled`);
    await ok(`after ${what}`);
  }
  await a.stop();
  await h1.router.stop();
  await clean("the server side");
});

test("nothing left: no unhandled rejection or exception in this file, and no socket, server or timer keeping the process alive", async () => {
  await sleep(500);
  assert.deepEqual(unhandled, [], "nothing unhandled");
  // A stopped libp2p node's own debounce timers (the address manager's, gossipsub's: ~1 s) run out on their
  // own; what must not be is anything still holding the process after that.
  const t0 = Date.now();
  while (kept().join() !== baseline.join() && Date.now() - t0 < 5_000) await sleep(100);
  assert.deepEqual(kept(), baseline, "the process's live sockets, servers and timers are back to where the file started");
  process.off("unhandledRejection", onRejection);
  process.off("uncaughtException", onException);
});

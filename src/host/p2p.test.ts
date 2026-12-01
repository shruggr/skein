// The router's libp2p host (#51, p2p.ts) on its own, no kernel: the peer key
// and its peer ID both ways, the host-wide settings, and two nodes on
// loopback — a topic message judged by the validator (the front-door call is
// a stand-in here), and real HTTP over a direct connection on /http/1.1 (2026-11-30:
// every node serves its `serve` handler for the instances it carries; `fetch` asks a
// peer); a node declared again following its instance's config.

import { test } from "node:test";
import type { IncomingMessage, ServerResponse } from "node:http";
import assert from "node:assert/strict";
import * as fs from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { PrivateKey, ProtoWallet, WalletWireProcessor, WalletWireTransceiver } from "@bsv/sdk";
import { CID } from "multiformats/cid";
import { INSTANCE_PROTOCOL, Signer } from "./signer.ts";
import { MESSAGE_KEY_ID, MESSAGE_PROTOCOL as SIGN_PROTOCOL } from "../client/raw.ts";
import { anyPort, bootstrapDials, OVERLAY_BOOTSTRAP, overlayBootstrap, beaconBeat, beaconFrame, DEFAULT_LISTEN, DEFAULT_PORT, dhtClientMode, foldSubscriptions, upnpTold, hostP2PConfig, type DhtMode, keyOfPeerId, libp2pConfig, HTTP_PROTOCOL, P2PHost, type NodeInterface, peerIdOf, subscribedTopics, subscriptionEvent, topicCid, type InboundAnswer, type InboundCall } from "./p2p.ts";

const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms));
async function until<T>(f: () => T | undefined | false, what: string, ms = 15_000): Promise<T> {
  const t0 = Date.now();
  for (;;) {
    const v = f();
    if (v) return v;
    if (Date.now() - t0 > ms) throw new Error(`timed out: ${what}`);
    await sleep(25);
  }
}

test("p2p: the peer key is a child of the instance's root key (#129: [2, \"skein instance\"] / libp2p:<handle> / self), what the instance's signer answers, and the peer ID carries its compressed key", async () => {
  const master = PrivateKey.fromHex("33".repeat(32));
  const o = new Signer(master);
  const k = o.peerKey("martha");
  const args = { protocolID: INSTANCE_PROTOCOL, keyID: "libp2p:martha", counterparty: "self" } as const;
  // A program asks its signer: the kernel's `wallet` frames go to a WalletWireProcessor over the instance's signer (kernel.ts).
  const { publicKey } = await new WalletWireTransceiver(new WalletWireProcessor(o.wallet("martha"))).getPublicKey(args);
  assert.equal(k.toPublicKey().toString(), publicKey, "the instance's signer, over the wire: [2, \"skein instance\"] / libp2p:martha / self");
  assert.equal((await new ProtoWallet(o.instanceKey("martha")).getPublicKey(args)).publicKey, publicKey, "a ProtoWallet over the instance's root");
  assert.notEqual((await new ProtoWallet(master).getPublicKey(args)).publicKey, publicKey, "not a child of the master");
  assert.notEqual(k.toPublicKey().toString(), o.identity("martha"), "not the instance's root key itself");
  const id = peerIdOf(k);
  assert.equal(keyOfPeerId(id.toString()), publicKey, "peer ID → key");
  assert.equal(Buffer.from(id.toMultihash().bytes).toString("hex"), `0025080212${"21"}${publicKey}`, "identity multihash of protobuf {secp256k1, 33 bytes}");
  assert.equal(peerIdOf(o.peerKey("martha")).toString(), id.toString(), "stable");
  assert.notEqual(peerIdOf(o.peerKey("kurt")).toString(), id.toString(), "one per instance");
});

test("p2p: host-wide settings from the environment, else host.env", async (t) => {
  const home = await fs.mkdtemp(join(tmpdir(), "skein-p2p-"));
  t.after(() => fs.rm(home, { recursive: true, force: true }));
  const d = hostP2PConfig({}, home);
  assert.deepEqual(d, { listen: DEFAULT_LISTEN, bootstrap: [], dht: "auto", relays: [], mdns: false, upnp: true });
  await fs.writeFile(join(home, "host.env"), "OTHER=x\nSKEIN_LIBP2P_LISTEN=/ip4/0.0.0.0/tcp/4001,/ip4/0.0.0.0/tcp/4002/ws\nexport SKEIN_LIBP2P_DHT=server\nSKEIN_LIBP2P_MDNS=on\nSKEIN_LIBP2P_BOOTSTRAP=\"/ip4/1.2.3.4/tcp/4001/p2p/x\"\n");
  const c = hostP2PConfig({ SKEIN_LIBP2P_DHT: "client" }, home);
  assert.deepEqual(c, { listen: ["/ip4/0.0.0.0/tcp/4001", "/ip4/0.0.0.0/tcp/4002/ws"], bootstrap: ["/ip4/1.2.3.4/tcp/4001/p2p/x"], dht: "client", relays: [], mdns: true, upnp: true });
  assert.throws(() => hostP2PConfig({ SKEIN_LIBP2P_DHT: "maybe" }, home), /off \| auto \| client \| server/);
  for (const m of ["off", "auto", "client", "server", "AUTO"] as const) assert.equal(hostP2PConfig({ SKEIN_LIBP2P_DHT: m }, home).dht, m.toLowerCase());
  assert.equal(hostP2PConfig({}, home).dht, "server", "host.env's");
  assert.equal(hostP2PConfig({ SKEIN_LIBP2P_UPNP: "off" }, home).upnp, false);
  assert.equal(hostP2PConfig({ SKEIN_LIBP2P_UPNP: "on" }, home).upnp, true);
  assert.throws(() => hostP2PConfig({ SKEIN_LIBP2P_UPNP: "maybe" }, home), /SKEIN_LIBP2P_UPNP: on \| off/);
  // The network's overlay bootstrap peers (OVERLAY_BOOTSTRAP): unset, the network's; named, unioned; `off`, none.
  const ovh = OVERLAY_BOOTSTRAP.test![0]!;
  assert.deepEqual(OVERLAY_BOOTSTRAP.main ?? [], [], "mainnet: none yet");
  assert.deepEqual(hostP2PConfig({ SKEIN_NETWORK: "test" }, home).bootstrap, [ovh, "/ip4/1.2.3.4/tcp/4001/p2p/x"], "testnet: the network's and host.env's");
  assert.deepEqual(hostP2PConfig({ SKEIN_NETWORK: "test", SKEIN_LIBP2P_BOOTSTRAP: ovh }, home).bootstrap, [ovh], "a default named again: once");
  assert.deepEqual(hostP2PConfig({ SKEIN_NETWORK: "test", SKEIN_LIBP2P_BOOTSTRAP: "off" }, home).bootstrap, [], "off: none");
  assert.deepEqual(hostP2PConfig({ SKEIN_NETWORK: "regtest" }, home).bootstrap, ["/ip4/1.2.3.4/tcp/4001/p2p/x"], "regtest: none of its own");
  assert.deepEqual(overlayBootstrap("test", undefined), [ovh]);
  const netHome = await fs.mkdtemp(join(tmpdir(), "skein-p2p-net-"));
  t.after(() => fs.rm(netHome, { recursive: true, force: true }));
  await fs.writeFile(join(netHome, "host.env"), "SKEIN_NETWORK=test\n");
  assert.deepEqual(hostP2PConfig({}, netHome).bootstrap, [ovh], "the network from host.env");
  // A node whose own peer id is a default bootstrap (the hosted node) skips itself; a connected peer is not redialled.
  const ovhId = "16Uiu2HAmVN7Cc7TrFGVrbdoV1mMGBF8LQBvPZ5trzgPArfagBRSB";
  const other = "/ip4/1.2.3.4/tcp/4001/p2p/16Uiu2HAmVaxF2a3HnwRUHyEL8XCg92E5Hx9voSjb13tABcpdg1bo";
  const bad: string[] = [];
  assert.deepEqual(bootstrapDials([ovh, other, "nope"], ovhId, new Set(), (a) => bad.push(a)), [other], "itself skipped");
  assert.deepEqual(bad, ["nope"]);
  assert.deepEqual(bootstrapDials([ovh, other], "someone", new Set(["16Uiu2HAmVaxF2a3HnwRUHyEL8XCg92E5Hx9voSjb13tABcpdg1bo"])), [ovh], "connected skipped");
  // kad-DHT's clientMode per mode: auto leaves it unset (the DHT's own switch), client true, server false.
  assert.deepEqual(dhtClientMode("auto"), {});
  assert.deepEqual(dhtClientMode("client"), { clientMode: true });
  assert.deepEqual(dhtClientMode("server"), { clientMode: false });
  // go-libp2p's nsToCid: CID v1, raw, sha2-256 of the name.
  assert.equal((await topicCid("hello")).toString(), CID.parse("bafkreibm6jg3ux5qumhcn2b3flc3tyu6dmlb4xa7u5bf44yegnrjhc4yeq").toString());
});

test("p2p: two nodes — a topic message through the validator; real HTTP over a direct connection on /http/1.1 (the node's handler, for the instances it carries; the query and body kept; keep-alive)", async (t) => {
  const master = PrivateKey.fromHex("44".repeat(32));
  const o = new Signer(master);
  const calls: Array<{ handle: string; call: InboundCall }> = [];
  const inbound = async (handle: string, call: InboundCall): Promise<InboundAnswer> => {
    calls.push({ handle, call });
    return { verdict: new TextDecoder().decode(call.body).startsWith("bad") ? "reject" : "accept" };
  };
  // The node's HTTP handler (the router's, in the host): here an echo of what arrived and which instances the node carries.
  const serve = (on: NodeInterface) => (req: IncomingMessage, res: ServerResponse) => {
    const chunks: Buffer[] = [];
    req.on("data", (c: Buffer) => chunks.push(c));
    req.on("end", () => {
      res.writeHead(req.url?.startsWith("/missing") ? 404 : 200, { "content-type": "application/json", "x-bsv-thing": "kept" });
      res.end(JSON.stringify({ method: req.method, url: req.url, host: req.headers.host, topics: req.headers["x-topics"] ?? null, body: Buffer.concat(chunks).toString("utf8"), on: on.handles() }));
    });
  };
  const mk = (bootstrap: string[] = []) => new P2PHost({
    host: { listen: ["/ip4/127.0.0.1/tcp/0"], bootstrap, dht: "off", relays: [], mdns: false },
    keyOf: (h) => o.peerKey(h), inbound, serve, discoveryMs: 300,
  });
  const a = mk();
  t.after(() => a.stop());
  await a.declare("alpha", { topics: ["demo"] });
  const b = mk(a.addrs("alpha"));
  t.after(() => b.stop());
  await b.declare("beta", { topics: ["demo"] });
  assert.equal(a.peerId("alpha"), a.node("alpha")!.peerId.toString(), "the node runs as the derived peer ID");

  // Gossip: beta finds alpha by bootstrap; alpha's topic mesh then includes beta.
  const ps = (h: P2PHost, x: string) => (h.node(x)!.services as { pubsub: { getSubscribers(t: string): unknown[] } }).pubsub;
  await until(() => ps(a, "alpha").getSubscribers("demo").length > 0, "alpha sees beta on the topic");
  await sleep(1200); // a heartbeat: beta in alpha's mesh
  const pub = await a.publish("alpha", "demo", new TextEncoder().encode("hello"));
  assert.equal(pub.seqno.length, 8, "publish → an 8-byte seqno");
  const got = await until(() => calls.find((c) => c.call.topic === "demo"), "beta's validator is called");
  assert.equal(got.handle, "beta");
  assert.equal(Buffer.from(got.call.seqno!).toString("hex"), Buffer.from(pub.seqno).toString("hex"), "the seqno published is the one validated");
  assert.equal(keyOfPeerId(got.call.from), o.peerKey("alpha").toPublicKey().toString(), "from: alpha's peer ID");
  assert.equal(new TextDecoder().decode(got.call.body), "hello");
  assert.ok(got.call.signature && got.call.signature.length > 60, "the GossipSub signature");

  // HTTP over a direct connection: every node serves /http/1.1 (no skein label of its own any more).
  assert.ok(b.handledProtocols("beta").includes(HTTP_PROTOCOL), "beta's node serves /http/1.1");
  assert.ok(!b.handledProtocols("beta").some((p) => p.startsWith("/skein/request") || p.startsWith("/skein/message")), "no skein request label");
  const r = await a.fetch("alpha", b.peerId("beta"), "/@beta/x/y?q=1&r=two", { method: "POST", headers: { "content-type": "text/plain", "x-topics": "tm_a" }, body: "ping" });
  assert.equal(r.status, 200);
  assert.equal(r.headers.get("x-bsv-thing"), "kept", "the handler's headers come back");
  const got1 = await r.json() as { method: string; url: string; host: string; topics: string; body: string; on: string[] };
  assert.deepEqual({ ...got1, host: undefined }, { method: "POST", url: "/@beta/x/y?q=1&r=two", host: undefined, topics: "tm_a", body: "ping", on: ["beta"] }, "the request as sent, its query kept; the node's instances");
  assert.ok(got1.host && !got1.host.includes("."), `the host name a peer ID states names no instance (${got1.host})`);
  // A second request on the same client (keep-alive), a full URL whose host the request states, a 404 from the handler.
  const r2 = await a.fetch("alpha", b.peerId("beta"), "http://beta.example/missing");
  assert.equal(r2.status, 404);
  assert.equal((await r2.json() as { host: string }).host, "beta.example", "a whole URL: its host is the request's");
  // A peer by multiaddr.
  const r3 = await a.fetch("alpha", b.addrs("beta")[0]!, "/z");
  assert.equal((await r3.json() as { url: string }).url, "/z");
  await assert.rejects(a.fetch("nobody", b.peerId("beta"), "/z"), /no libp2p node/);
  await assert.rejects(a.publish("nobody", "demo", new Uint8Array()), /no libp2p node/);
});

test("p2p: subscriptions (SPEC 7) — the topics the apps subscribe ({topic} only: membership); keyed by (app, topic), folded in order; the node's config from them", () => {
  assert.equal(libp2pConfig([]), undefined, "nothing: no node");
  assert.deepEqual(libp2pConfig(["tm_ab"]), { topics: ["tm_ab"] }, "a subscribed topic starts one");
  assert.deepEqual(libp2pConfig([], true), { topics: [] }, "a beacon or liveness needs the node, adds no topic");
  const sub = (app: string, topic: string) => ({ event: "subscribe" as const, sub: { app, topic } });
  const unsub = (app: string, topic: string) => ({ event: "unsubscribe" as const, app, topic });
  const subs = foldSubscriptions([sub("overlay", "tm_ab"), sub("overlay", "tm_cd"), sub("other", "tm_ab"), sub("overlay", "tm_ab"), unsub("overlay", "tm_cd"), unsub("other", "tm_zz")]);
  assert.deepEqual(subs.map((s) => `${s.app} ${s.topic}`), ["overlay tm_ab", "other tm_ab"]);
  assert.deepEqual(subscribedTopics(subs), ["tm_ab"], "each topic once");
  assert.deepEqual(subscribedTopics(foldSubscriptions([unsub("overlay", "tm_ab")], subs)), ["tm_ab"], "other's still takes it");
  assert.deepEqual(subscriptionEvent({ kind: "event", event: "subscribe", app: "overlay", topic: "tm_ab" }), sub("overlay", "tm_ab"));
  assert.deepEqual(subscriptionEvent({ kind: "event", event: "unsubscribe", app: "overlay", topic: "tm_ab" }), unsub("overlay", "tm_ab"));
  assert.ok("refused" in subscriptionEvent({ kind: "event", event: "subscribe", topic: "tm_ab" }), "no app: ignored");
  assert.ok("refused" in subscriptionEvent({ kind: "event", event: "subscribe", app: "overlay", topic: "/proto/1" }), "a /protocol: not by event");
  assert.ok("refused" in subscriptionEvent({ kind: "event", event: "made-up", app: "overlay" }), "another event: not the node's");
});

test("p2p: a node declared again follows its config — subscribed, unsubscribed, stopped — with no restart", async (t) => {
  const o = new Signer(PrivateKey.fromHex("45".repeat(32)));
  const calls: InboundCall[] = [];
  const mk = (bootstrap: string[] = []) => new P2PHost({
    host: { listen: ["/ip4/127.0.0.1/tcp/0"], bootstrap, dht: "off", relays: [], mdns: false },
    keyOf: (h) => o.peerKey(h), inbound: async (_h, call) => { calls.push(call); return { verdict: "accept" }; }, discoveryMs: 300,
  });
  const a = mk();
  t.after(() => a.stop());
  await a.declare("alpha", { topics: ["one"] });
  const b = mk(a.addrs("alpha"));
  t.after(() => b.stop());
  await b.declare("beta", { topics: ["one"] });
  const subs = (h: P2PHost, x: string, topic: string) => (h.node(x)!.services as { pubsub: { getSubscribers(t: string): unknown[] } }).pubsub.getSubscribers(topic).length;
  await until(() => subs(a, "alpha", "one") > 0, "alpha sees beta on one");
  const node = b.node("beta");

  // Declared again: `two` subscribed, on the same node.
  await b.declare("beta", { topics: ["one", "two"] });
  assert.equal(b.node("beta"), node, "the same node: no restart");
  assert.deepEqual(b.served("beta"), { topics: ["one", "two"] });
  await until(() => subs(a, "alpha", "two") > 0, "alpha sees beta on two");
  await sleep(1200); // a heartbeat: beta in alpha's mesh for two
  await a.publish("alpha", "two", new TextEncoder().encode("on two"));
  await until(() => calls.find((c) => c.topic === "two"), "beta's validator is called on two");

  // Declared again without it: unsubscribed.
  await b.declare("beta", { topics: ["one"] });
  assert.deepEqual(b.served("beta"), { topics: ["one"] });
  await until(() => subs(a, "alpha", "two") === 0, "alpha sees beta leave two");

  // No config: the node stops.
  await b.declare("beta", undefined);
  assert.equal(b.node("beta"), undefined);
});


test("p2p: a beacon's beat (#126) is a new frame each time — {body, at, sender, signature}, signed by the instance's signer over the topic too", async () => {
  const o = new Signer(PrivateKey.fromHex("44".repeat(32)));
  const w = o.wallet("martha");
  const sender = Uint8Array.from(Buffer.from(o.identity("martha"), "hex"));
  const sign = async (d: Uint8Array) => Uint8Array.from((await w.createSignature({ protocolID: SIGN_PROTOCOL, keyID: MESSAGE_KEY_ID, counterparty: "anyone", data: [...d] })).signature);
  const body = new TextEncoder().encode("alive");
  const f1 = await beaconFrame("t", body, 1000, sender, sign), f2 = await beaconFrame("t", body, 2000, sender, sign);
  assert.notDeepEqual(f1, f2, "a new frame per beat");
  const b1 = beaconBeat("t", f1), b2 = beaconBeat("t", f2);
  assert.ok(!("problem" in b1) && !("problem" in b2));
  assert.equal(b1.at, 1000); assert.equal(b2.at, 2000);
  assert.deepEqual([...b1.body], [...body]);
  assert.match(String((beaconBeat("u", f1) as { problem: string }).problem), /signature/, "the topic is signed: another topic's beat does not verify");
  const other = Uint8Array.from(Buffer.from(o.identity("kurt"), "hex"));
  const forged = (await import("@ipld/dag-cbor")).encode({ ...(b1 as object), sender: other });
  assert.match(String((beaconBeat("t", forged) as { problem: string }).problem), /signature/, "another sender: no");
  assert.match(String((beaconBeat("t", body) as { problem: string }).problem), /dag-cbor|want/);
});

test("p2p: beacons publish on the timer only (the settled sync design, David 2026-10-30) — the first at once; a replacing body swaps what the next beat carries, no publish now; a new `every` resets the timer, still no publish now", async (t) => {
  const o = new Signer(PrivateKey.fromHex("47".repeat(32)));
  const sign = async (h: string, d: Uint8Array) => Uint8Array.from((await o.wallet(h).createSignature({ protocolID: SIGN_PROTOCOL, keyID: MESSAGE_KEY_ID, counterparty: "anyone", data: [...d] })).signature);
  const a = new P2PHost({
    host: { listen: ["/ip4/127.0.0.1/tcp/0"], bootstrap: [], dht: "off", relays: [], mdns: false },
    keyOf: (h) => o.peerKey(h), inbound: async () => ({ verdict: "accept" }), discoveryMs: 60_000,
    sign, identity: async (h) => Uint8Array.from(Buffer.from(o.identity(h), "hex")),
  });
  t.after(() => a.stop());
  await a.declare("alpha", { topics: [] });
  const sent: string[] = [];
  a.publish = async (_h: string, _t: string, frame: Uint8Array) => {
    const b = beaconBeat("tm_x-live", frame);
    sent.push("problem" in b ? "?" : new TextDecoder().decode(b.body));
    return { seqno: new Uint8Array(8), recipients: 0 };
  };
  const body = (s: string) => new TextEncoder().encode(s);
  a.beacons("alpha", [{ app: "overlay", topic: "tm_x-live", every: 1000, body: body("v1") }]);
  await until(() => sent.length === 1, "the first beacon publishes at once");
  // A burst of changes: nothing published now.
  for (const v of ["v2", "v3", "v4"]) a.beacons("alpha", [{ app: "overlay", topic: "tm_x-live", every: 1000, body: body(v) }]);
  await sleep(300);
  assert.deepEqual(sent, ["v1"], "a replacing beacon publishes nothing now");
  await until(() => sent.length === 2, "the timer's next tick", 3000);
  assert.deepEqual(sent, ["v1", "v4"], "the tick carries the latest body");
  // A new `every`: the timer reset to it, nothing now.
  const n = sent.length;
  a.beacons("alpha", [{ app: "overlay", topic: "tm_x-live", every: 2500, body: body("v5") }]);
  await sleep(1500);
  assert.equal(sent.length, n, "no publish at the change, none at the old interval");
  await until(() => sent.length === n + 1, "the new interval's first tick", 3000);
  assert.equal(sent.at(-1), "v5");
  a.beacons("alpha", []);
});

test("p2p: the default listeners — TCP on every interface, IPv4 and IPv6, on the one fixed port; WebSocket on loopback", () => {
  assert.deepEqual(DEFAULT_LISTEN, [`/ip4/0.0.0.0/tcp/${DEFAULT_PORT}`, `/ip6/::/tcp/${DEFAULT_PORT}`, "/ip4/127.0.0.1/tcp/0/ws"]);
  assert.deepEqual(anyPort(DEFAULT_LISTEN), ["/ip4/0.0.0.0/tcp/0", "/ip6/::/tcp/0", "/ip4/127.0.0.1/tcp/0/ws"], "the fallback: the same interfaces, OS-chosen ports");
});

test("p2p: the DHT modes on a started host node — one DHT, the skein DHT: server a server, client and auto clients (no public address on loopback), auto runs AutoNAT; no Teranode DHT", async (t) => {
  const inbound = async (): Promise<InboundAnswer> => ({ verdict: "accept" });
  const none = () => { throw new Error("no instance here"); };
  const want: Record<Exclude<DhtMode, "off">, "client" | "server"> = { server: "server", client: "client", auto: "client" };
  for (const dht of ["server", "client", "auto"] as const) {
    const h = new P2PHost({ host: { listen: ["/ip4/127.0.0.1/tcp/0"], bootstrap: [], dht, relays: [], mdns: false, network: "regtest" }, keyOf: none, inbound });
    t.after(() => h.stop());
    const node = await h.hostNode();
    assert.equal(h.hostDhtMode(), want[dht], dht);
    assert.ok(!("teranodeDht" in node.services), `${dht}: no Teranode DHT`);
    assert.equal("autoNAT" in node.services, dht !== "client", `${dht}: AutoNAT`);
    assert.deepEqual(h.hostPublicAddrs(), [], `${dht}: no public address confirmed on loopback`);
  }
  const off = new P2PHost({ host: { listen: ["/ip4/127.0.0.1/tcp/0"], bootstrap: [], dht: "off", relays: [], mdns: false }, keyOf: none, inbound });
  t.after(() => off.stop());
  await off.hostNode();
  assert.equal(off.hostDhtMode(), undefined);
  assert.equal(off.hostDht(), undefined);
});

test("p2p: the default port — the first node listens on it in both families; a second finds it taken, says so in one line and listens on an OS-chosen port", async (t) => {
  const inbound = async (): Promise<InboundAnswer> => ({ verdict: "accept" });
  const none = () => { throw new Error("no instance here"); };
  const lines: string[] = [];
  const host = { listen: DEFAULT_LISTEN, bootstrap: [], dht: "off" as const, relays: [], mdns: false };
  const A = new P2PHost({ host, keyOf: none, inbound });
  t.after(() => A.stop());
  const a = (await A.hostNode()).getMultiaddrs().map(String);
  assert.ok(a.some((m) => m.startsWith("/ip4/") && m.includes(`/tcp/${DEFAULT_PORT}/p2p/`)), `IPv4 on ${DEFAULT_PORT}: ${a.join(" ")}`);
  assert.ok(a.some((m) => m.startsWith("/ip6/") && m.includes(`/tcp/${DEFAULT_PORT}/p2p/`)), `IPv6 on ${DEFAULT_PORT}: ${a.join(" ")}`);
  assert.ok(a.some((m) => m.startsWith("/ip4/127.0.0.1/") && m.includes("/ws/")), "WebSocket on loopback");
  assert.ok(!a.some((m) => m.includes("/ws/") && !m.startsWith("/ip4/127.0.0.1/")), "WebSocket nowhere else");
  const B = new P2PHost({ host, keyOf: none, inbound, log: (_s, l) => lines.push(l) });
  t.after(() => B.stop());
  const b = (await B.hostNode()).getMultiaddrs().map(String);
  assert.deepEqual(lines.filter((l) => l.includes("taken")), [`libp2p: port ${DEFAULT_PORT} is taken: listening on an OS-chosen port instead`]);
  assert.ok(b.length && !b.some((m) => m.includes(`/tcp/${DEFAULT_PORT}/`)), `B elsewhere: ${b.join(" ")}`);
  assert.ok(b.some((m) => m.startsWith("/ip4/") && !m.startsWith("/ip4/127.0.0.1/")) || b.some((m) => m.startsWith("/ip6/")), "B still on every interface");
  // A listen SKEIN_LIBP2P_LISTEN names is honoured as named: taken, the node does not start.
  const C = new P2PHost({ host: { ...host, listen: [`/ip4/0.0.0.0/tcp/${DEFAULT_PORT}`] }, keyOf: none, inbound });
  t.after(() => C.stop());
  await assert.rejects(C.hostNode(), /EADDRINUSE/);
});

test("p2p: the UPnP service's outcome told once per distinct line; other components' logs untouched", () => {
  const told: string[] = [];
  const l = upnpTold((x) => told.push(x));
  const u = l.forComponent("libp2p:upnp-nat");
  u("begin gateway search, sending M-SEARCH every %dms", 1000);
  u("gateway search finished, found %d gateways", 0);
  u("gateway search finished, found %d gateways", 0);
  l.forComponent("libp2p:upnp-nat:gateway:x").error("failed to create mapping for %s:%d for protocol - %e", "192.168.1.2", 7534, new Error("refused"));
  l.forComponent("libp2p:dht")("gateway search finished, found %d gateways", 9);
  assert.deepEqual(told, ["libp2p: UPnP gateway search finished, found 0 gateways", "libp2p: UPnP failed to create mapping for 192.168.1.2:7534 for protocol - refused"]);
});

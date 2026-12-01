// The adapter (gotesthost.ts) tested ALONE, against the stub of I.19 (stub-host.ts) spawned as $SKEIN_GO_HOST_BIN:
// every Router member the reach table maps — the op and fields it sends (each checked against I.19 by the stub), how the
// answer comes back in Node's shapes — plus host.env from the options, the refusals by name, SKEIN_TEST_HOSTS, a restart
// keeping its kind and keys, the hook. Run: host-go/itest/run-gh11.sh (or node --test this file).

import { after, test } from "node:test";
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { chmodSync, existsSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import * as dagCbor from "@ipld/dag-cbor";
import { CID } from "multiformats/cid";
import { DoorAnswered } from "../../src/host/door-answer.ts";
import { Router } from "../../src/host/router.ts";
import { Signer } from "../../src/host/signer.ts";
import { PrivateKey } from "@bsv/sdk";
import { hostEnvOf, hostKinds, resetHostOrder, testHost, DEFAULT_IMAGE_DIR } from "./gotesthost.ts";
import { checkRequest } from "./i19.ts";

const REPO = resolve(import.meta.dirname, "../..");
const scratch = mkdtempSync(join(tmpdir(), "gh11-stub-"));
after(() => rmSync(scratch, { recursive: true, force: true }));
const shim = join(scratch, "stub-skein-host");
writeFileSync(shim, `#!/bin/sh\nexec "${process.execPath}" --experimental-strip-types --no-warnings "${join(REPO, "host-go/itest/stub-host.ts")}" "$@"\n`);
chmodSync(shim, 0o755);
const CID1 = "bafyreihxwzmvxhcre6zcry7zno5eqkkmybuqwul3ddksopxvlx25rpblcy";
const CID2 = "bafyreicpe7qugnfsciadaqdc7qzcm6j37t65i66q2uqwagbkddsx5zd3ei";
const b64 = (b: Uint8Array | string) => Buffer.from(b).toString("base64");
const canned = {
  create: [{ identity: "0279be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f81798" }],
  routes: [[{ path: "/overlay/submit", checks: ["chain.beef", "overlay.overlay.admits"] }, { name: "chain/proof" }]],
  holders: [["ov"], []],
  submit: [{ verdict: "accept", entry: CID1 }, { verdict: "reject", reason: "Judged: x", code: "ERR_JUDGED" }],
  local: [
    { status: 200, entry: CID1, body: b64('{"txid":"t","verdict":"admitted"}') },
    { status: 409, code: "ERR_JUDGED", reason: "Judged: c 1", body: "" },
    { status: 200, body: b64("read") },
    { status: 404, entry: CID2, body: b64("no such") },
  ],
  proof: [{ taken: true, entry: CID1 }, { taken: false }],
  status: [{ entry: CID2 }],
  event: [{ entry: CID1 }, { refused: true, status: 409, code: "ERR_HAS_TOKEN", reason: "a token here already" }],
  catchup: [{ published: [{ topic: "tm_demo", body: b64(dagCbor.encode({ kind: "admit", txid: "t1" })) }] }],
  p2p: [{ peerId: "16Uiu2HAm", addrs: ["/ip4/127.0.0.1/tcp/1"], handlesOn: ["a", "c"] }],
  "p2p-fetch": [{ status: 200, headers: { "content-type": "text/plain" }, body: b64("hi") }],
  frames: [[], [{ handle: "a", peer: "16Uiu2HAm", method: "POST", path: "/1color/syncFrame", query: "", topics: "tm_x", hex: Buffer.from(dagCbor.encode({ kind: "locator" })).toString("hex"), status: 200 }], []],
  "GET /@ov/events/overlay/topic/tx/?after=3.1.bafyreihxwzmvxhcre6zcry7zno5eqkkmybuqwul3ddksopxvlx25rpblcy&latest=1": [[{ id: `4.0.${CID2}`, event: "overlay/topic/tx/t1", record: { verdict: "admitted", topics: { tm_demo: {} } } }]],
};
const cannedFile = join(scratch, "canned.json");
writeFileSync(cannedFile, JSON.stringify(canned));
process.env.SKEIN_GO_HOST_BIN = shim;
process.env.STUB_CANNED = cannedFile;
process.env.SKEIN_CHAIN_DIR = "/not/for/the/child"; // a SKEIN_* of the test's own: never reaches the Go host

const requests = (home: string) => readFileSync(join(home, "stub-requests.jsonl"), "utf8").trim().split("\n").map((l) => JSON.parse(l) as { line: string; problem?: string });
const sent = (home: string) => requests(home).map((r) => JSON.parse(r.line) as Record<string, unknown>);

test("SKEIN_TEST_HOSTS: go | node, comma-separated; unset: go", () => {
  assert.deepEqual(hostKinds(undefined), ["go"]);
  assert.deepEqual(hostKinds("go, node"), ["go", "node"]);
  assert.deepEqual(hostKinds("go-pebble,node"), ["go-pebble", "node"]);
  assert.throws(() => hostKinds("go,rust"), /SKEIN_TEST_HOSTS: go \| go-pebble \| node/);
});

test("host.env from the options: first-cut's, libp2p, one-key; the options with no Go setting refused by name", () => {
  const fc = hostEnvOf({ network: "regtest", genesis: { defaults: { walletNetwork: "regtest" } } }, 8123);
  assert.deepEqual(fc, ["SKEIN_NETWORK=regtest", "SKEIN_IDLE_MS=0", "SKEIN_ROUTER_PORT=8123", "SKEIN_ROUTER_BIND=127.0.0.1", "SKEIN_TEST_CONTROL=on", "SKEIN_LIBP2P=off",
    "SKEIN_LIBP2P_LISTEN=/ip4/127.0.0.1/tcp/0,/ip4/127.0.0.1/tcp/0/ws", "SKEIN_LIBP2P_BOOTSTRAP=off", "SKEIN_LIBP2P_DHT=off", "SKEIN_LIBP2P_UPNP=off", "SKEIN_LIBP2P_MDNS=off",
    "SKEIN_ARC_URL=off"]); // no `arc`: no broadcaster, as testhost.ts (the Go default would be the network's real Arcade)
  assert.ok(!hostEnvOf({ libp2p: true }, 1).includes("SKEIN_LIBP2P=off"), "libp2p given: a libp2p host (testhost.ts's peer keys)");
  assert.ok(hostEnvOf({ libp2p: "one-key", idleMs: 50 }, 1, "/h/host.key").includes("SKEIN_KEY_FILE=/h/host.key"));
  assert.ok(hostEnvOf({ idleMs: 50 }, 1).includes("SKEIN_IDLE_MS=50"));
  assert.ok(hostEnvOf({}, 1, undefined, "/h/store.pebble").includes("SKEIN_STORE_PEBBLE=/h/store.pebble"), "go-pebble: the Go host's second engine");
  assert.ok(!hostEnvOf({}, 1).some((l) => l.startsWith("SKEIN_STORE")), "go: the default engine (SQLite, <home>/store.sqlite)");
  assert.ok(hostEnvOf({ arc: { url: "http://127.0.0.1:9", token: "tk", events: "http://127.0.0.1:9/ev" }, headersUrl: "http://127.0.0.1:8" }, 1).join("\n").includes("SKEIN_ARC_URL=http://127.0.0.1:9\nSKEIN_ARC_TOKEN=tk\nSKEIN_ARC_EVENTS_URL=http://127.0.0.1:9/ev\nSKEIN_HEADERS_URL=http://127.0.0.1:8"));
  assert.ok(!hostEnvOf({ arc: { url: "http://127.0.0.1:9", token: "tk" } }, 1).includes("SKEIN_ARC_URL=off"));
  assert.throws(() => hostEnvOf({ now: () => ({ ms: 0 }) as never }, 1), /not mapped: testHost option now/);
  assert.throws(() => hostEnvOf({ rocks: true }, 1), /not mapped: testHost option rocks/);
  assert.throws(() => hostEnvOf({ teranode: { bootstrap: [] } }, 1), /not mapped: testHost option teranode/);
  assert.throws(() => hostEnvOf({ arcFetch: fetch }, 1), /not mapped: testHost option arcFetch/);
  assert.throws(() => hostEnvOf({ genesis: { defaults: { fuelPerStep: "9" } } }, 1), /not mapped: testHost option genesis.defaults.fuelPerStep/);
  assert.throws(() => hostEnvOf({ network: "main", genesis: { defaults: { walletNetwork: "regtest" } } }, 1), /one setting/);
});

test("I.19 requests checked as the stub checks them", () => {
  assert.equal(checkRequest({ op: "settled" }), undefined);
  assert.equal(checkRequest({ op: "create", handle: "a", dir: "/x", owner: "02", topics: ["t"], libp2p: "on" }), undefined);
  assert.match(checkRequest({ op: "create", handle: "a" })!, /dir missing/);
  assert.match(checkRequest({ op: "create", handle: "a", dir: "/x", libp2p: "yes" })!, /libp2p is not on\|off/);
  assert.match(checkRequest({ op: "headers", raws: ["!!"], at: 0 })!, /not base64/);
  assert.match(checkRequest({ op: "nope" })!, /no such op/);
  assert.match(checkRequest({ op: "holders", txid: "t", extra: 1 })!, /no field extra/);
});

let stubHome = "";
let stubPid = 0;
test("against the stub: each member → its I.19 op (checked by the stub) or its wire request; answers in Node's shapes", { timeout: 120_000 }, async (t) => {
  resetHostOrder();
  process.env.SKEIN_TEST_HOSTS = "go";
  const h = await testHost(t, { network: "regtest", genesis: { defaults: { walletNetwork: "regtest" } } });
  stubHome = h.home;
  stubPid = (h.router as unknown as { child: { pid: number } }).child.pid;
  // host.env, the child's environment, the lines.
  assert.match(readFileSync(join(h.home, "host.env"), "utf8"), /^SKEIN_NETWORK=regtest\nSKEIN_IDLE_MS=0\nSKEIN_ROUTER_PORT=\d+\nSKEIN_ROUTER_BIND=127\.0\.0\.1\nSKEIN_TEST_CONTROL=on\n/);
  assert.deepEqual(JSON.parse(readFileSync(join(h.home, "stub-env.json"), "utf8")), { SKEIN_HOME: h.home }, "the child sees SKEIN_HOME only of SKEIN_* (host.env is its settings)");
  assert.ok(existsSync(join(h.home, "master.key")), "master-key mode: master.key in the home");
  assert.ok(h.lines.some((l) => l.startsWith("skein-host: network regtest")), "the child's stdout lines");
  // The keys: each instance's the master's derivation (signer.ts), as the Go host's keys.Signer.
  const master = PrivateKey.fromHex(readFileSync(join(h.home, "master.key"), "utf8").trim());
  assert.equal(h.keyOf("ov").toHex(), new Signer(master).instanceKey("ov").toHex());

  assert.equal(await h.instance("ov", "/some/img"), "0279be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f81798");
  await h.image("u");
  await h.router.start();
  await h.router.takeHeaders([new Uint8Array([1, 2]), new Uint8Array([3])], 7);
  await h.router.settled();
  const k = (await h.router.hydrate("ov")).kernel;
  assert.deepEqual((await k.routes()).rows.map((r: Record<string, unknown>) => r.path ?? r.name), ["/overlay/submit", "chain/proof"]);
  assert.deepEqual(h.router.holdersOf("t1"), ["ov"], "holdersOf: synchronous");
  assert.deepEqual(h.router.holdersOf("t1"), []);
  const s1 = await h.router.submitBeef("ov", "/overlay/sync", new Uint8Array([9]));
  assert.equal(s1.verdict, "accept");
  assert.ok(s1.entry instanceof CID && s1.entry.toString() === CID1);
  const s2 = await h.router.submitBeef("ov", "/overlay/sync", new Uint8Array([9]));
  assert.deepEqual(s2, { verdict: "reject", reason: "Judged: x", code: "ERR_JUDGED" });
  const rec = { kind: "request" as const, payload: { method: "POST", path: "/overlay/sync", query: "", headers: {}, body: new Uint8Array([1]) } };
  const m1 = await h.router.messageLocal("ov", rec);
  assert.equal(m1.entry.toString(), CID1);
  assert.deepEqual(JSON.parse(new TextDecoder().decode(m1.answer.body)), { txid: "t", verdict: "admitted" });
  await assert.rejects(h.router.messageLocal("ov", rec), (x) => x instanceof DoorAnswered && x.answer.status === 409 && x.answer.code === "ERR_JUDGED" && x.answer.reason === "Judged: c 1");
  const m3 = await h.router.messageLocal("ov", rec);
  assert.equal(m3.entry, undefined, "a read row: no entry");
  assert.equal(new TextDecoder().decode(m3.answer.body), "read");
  await assert.rejects(h.router.messageLocal("ov", rec), (x: Error & { entry?: CID; answer?: { status: number } }) => !(x instanceof DoorAnswered) && x.entry?.toString() === CID2 && x.answer?.status === 404);
  // h.request: the owner's signed record through op local (the stub's last local answer repeats: committed 404).
  await assert.rejects(h.request("ov", "POST", "/chain/rejected", { txid: "t4" }), /404/);
  const proofRec = { kind: "proof", subject: CID.parse(CID1), txid: "t1", path: new Uint8Array([5, 6]) };
  assert.equal((await h.router.offerProof("ov", proofRec))?.toString(), CID1);
  assert.equal(await h.router.offerProof("ov", proofRec), undefined, "early: undefined");
  assert.equal((await h.router.statusRequest("ov", { kind: "status", txid: "t4", txStatus: "REJECTED" })).toString(), CID2);
  // events over the wire.
  const ev = await h.router.events.read("ov", { name: "overlay/topic/tx/", prefix: true, after: { s: 3, i: 1, thread: CID.parse(CID1) }, latest: true });
  assert.deepEqual(ev.map((d) => d.event), ["overlay/topic/tx/t1"]);
  assert.equal(ev[0]!.data, '{"topics":{"tm_demo":{}},"verdict":"admitted"}', "the wire's record read back as Delivered.data (events.ts dataOf: DAG-JSON)");
  assert.deepEqual(await h.router.events.read("ov", { name: "chain/tx/a b", prefix: false }), []);
  assert.deepEqual(await h.router.events.read("ov", { name: "chain/tx/a b" }), [], "no prefix field: an exact name (first-cut:161)");
  await assert.rejects(h.router.events.read("ov", { name: "chain/tx/" }), /not mapped: router.events.read/);
  await assert.rejects(h.router.events.read("ov", { name: "chain/tx", prefix: true }), /not mapped: router.events.read/);
  // first-cut:177-183: the stand-in p2p, the catch-up, its publishes.
  assert.equal(h.router.p2p, undefined, "no libp2p: no p2p");
  const r = h.router as unknown as { p2p?: unknown; catchUpAnnouncements(l: unknown): void };
  const published: Array<{ topic: string; body: unknown }> = [];
  r.p2p = { node: () => ({}), publish: async (_h: string, topic: string, body: Uint8Array) => { published.push({ topic, body: dagCbor.decode(body) }); return {}; } };
  try { r.catchUpAnnouncements(h.router.loaded.get("ov")!); await h.router.settled(); } finally { r.p2p = undefined; }
  assert.deepEqual(published, [{ topic: "tm_demo", body: { kind: "admit", txid: "t1" } }]);
  r.catchUpAnnouncements(h.router.loaded.get("ov")!); // none set, no libp2p: Node's rule, nothing asked
  h.router.sessions.forget("ov");
  assert.equal(h.origin("ov"), `http://ov.localhost:${h.router.port}`);
  assert.equal(h.origin(`${"ab".repeat(32)}_0`), `${h.base}/@${"ab".repeat(32)}_0`);
  // Not mapped: by name.
  assert.throws(() => (h.router as unknown as { stopInstance: unknown }).stopInstance, /not mapped: router.stopInstance/);
  assert.throws(() => (h.router.events as unknown as { subscribe: unknown }).subscribe, /not mapped: router.events.subscribe/);
  assert.throws(() => (h.router.o as unknown as { claimer: unknown }).claimer, /not mapped: router.o.claimer/);
  assert.throws(() => { (h.router.o as unknown as { arc: unknown }).arc = 1; }, /not mapped: setting router.o.arc/);

  // What the adapter sent: every line an I.19 request (the stub's check), in order.
  const rs = requests(h.home);
  assert.deepEqual(rs.filter((x) => x.problem), [], "no request the stub refused");
  const ops = sent(h.home);
  // router.start(): each enabled row hydrated, then settled (Node's start hydrates every enabled row — G3-INT)
  assert.deepEqual(ops.map((o) => o.op), ["create", "create", "hydrate", "hydrate", "settled", "headers", "settled", "hydrate", "routes", "holders", "holders", "submit", "submit", "local", "local", "local", "local", "local", "proof", "proof", "status", "catchup", "settled", "forget-sessions"]);
  assert.deepEqual(ops[0], { op: "create", handle: "ov", dir: "/some/img", owner: h.ownerId });
  assert.deepEqual(ops[1], { op: "create", handle: "u", dir: DEFAULT_IMAGE_DIR });
  assert.deepEqual([ops[2], ops[3]], [{ op: "hydrate", handle: "ov" }, { op: "hydrate", handle: "u" }], "start: host.db's enabled rows, in order");
  assert.deepEqual(ops[5], { op: "headers", raws: [b64(new Uint8Array([1, 2])), b64(new Uint8Array([3]))], at: 7 });
  assert.deepEqual(ops[11], { op: "submit", handle: "ov", path: "/overlay/sync", beef: b64(new Uint8Array([9])) });
  assert.deepEqual(dagCbor.decode(Buffer.from(ops[13]!.record as string, "base64")), rec);
  const signed = dagCbor.decode(Buffer.from(ops[17]!.record as string, "base64")) as { kind: string; payload: { path: string; method: string } };
  assert.equal(signed.kind, "request");
  assert.equal(signed.payload.path, "/chain/rejected");
  assert.deepEqual(dagCbor.decode(Buffer.from(ops[18]!.proof as string, "base64")), proofRec);
  assert.deepEqual(dagCbor.decode(Buffer.from(ops[20]!.body as string, "base64")), { kind: "status", txid: "t4", txStatus: "REJECTED" });
  assert.deepEqual(ops[21], { op: "catchup", handle: "ov" });
  const urls = readFileSync(join(h.home, "stub-http.jsonl"), "utf8").trim().split("\n").map((l) => (JSON.parse(l) as { url: string }).url).filter((u) => u.includes("/events/"));
  assert.deepEqual(urls, [`/@ov/events/overlay/topic/tx/?after=3.1.${CID1}&latest=1`, "/@ov/events/chain/tx/a%20b", "/@ov/events/chain/tx/a%20b"]);

  // A restart (`reuse`): the same kind, home and keys.
  await h.router.stop();
  assert.ok(h.lines.includes("SIGTERM: stopping"));
  const h2 = await testHost(t, { reuse: { home: h.home, keyOf: h.keyOf } });
  assert.equal(h2.home, h.home);
  assert.ok(!(h2.router instanceof Router), "a reuse keeps the kind: go");
  assert.equal(h2.keyOf("ov").toHex(), h.keyOf("ov").toHex());
  assert.ok(h2.db.get("ov"), "host.db kept");
});

test("against the stub: the app tests' members — router.o.imagesDir, createInstance, startInstance, admitEvent, beacons; a reuse of a home the test made, its key file and keyOf checked", { timeout: 120_000 }, async (t) => {
  resetHostOrder();
  process.env.SKEIN_TEST_HOSTS = "go";
  // A home the test made itself, with its own host.key (skein-amm next-token.ts): the next place, one-key mode.
  const home = mkdtempSync(join(tmpdir(), "gh11-apptests-"));
  t.after(() => rmSync(home, { recursive: true, force: true }));
  const key = PrivateKey.fromHex("7f".repeat(32));
  writeFileSync(join(home, "host.key"), `${key.toHex()}\n`);
  const h = await testHost(t, { network: "regtest", reuse: { home, keyOf: (x: string) => (x === "other" ? PrivateKey.fromHex("01".repeat(32)) : key) } });
  assert.equal(h.home, home);
  assert.ok(readFileSync(join(home, "host.env"), "utf8").includes(`SKEIN_KEY_FILE=${join(home, "host.key")}\n`), "the home's host.key: one-key mode");
  assert.ok(!existsSync(join(home, "master.key")), "no master.key written");
  // router.o: imagesDir only.
  assert.equal(h.router.o.imagesDir, undefined);
  h.router.o.imagesDir = "/the/images";
  // createInstance → op create (the image under imagesDir; owner when owned) then op hydrate; its answer in Node's shape.
  const made = await h.router.createInstance(`${"ab".repeat(32)}_0`, h.ownerId, { image: "token", owned: true, topics: ["tm_a"], libp2p: true });
  assert.deepEqual(made, { handle: `${"ab".repeat(32)}_0`, identity: canned.create[0]!.identity, url: h.origin(`${"ab".repeat(32)}_0`) });
  await h.router.createInstance("u", h.ownerId);
  await assert.rejects(h.router.createInstance("x", h.ownerId, { claim: {} } as never), /not mapped: router.createInstance option claim/);
  await assert.rejects(h.router.createInstance("other", h.ownerId, { owned: true }), /not mapped: reuse\.keyOf\("other"\) is not the Go host's key for other/);
  // startInstance → host.db's topics and status (the TS HostDb), then op hydrate.
  h.db.setStatus("u", "disabled");
  const st = await h.router.startInstance("u", { topics: ["tm_u", "ls_u"] });
  assert.deepEqual(st, { handle: "u", started: true, url: h.origin("u") });
  assert.equal(h.db.get("u")!.topics, JSON.stringify(["tm_u", "ls_u"]));
  assert.equal(h.db.get("u")!.status, "enabled");
  await h.router.startInstance("u");
  assert.equal(h.db.get("u")!.topics, JSON.stringify(["tm_u", "ls_u"]), "no topics: kept");
  await assert.rejects(h.router.startInstance("u", { topics: ["a", "a"] }), /topics: the overlay names the host routes to it/);
  await assert.rejects(h.router.startInstance("nobody"), /no instance nobody/);
  // admitEvent → op event: the entry; refused → DoorAnswered.
  const ev = { kind: "deploy", beef: new Uint8Array([1, 2]) };
  assert.equal((await h.router.admitEvent("u", "amm/deploy", ev)).toString(), CID1);
  await assert.rejects(h.router.admitEvent("u", "amm/deploy", ev), (x) => x instanceof DoorAnswered && x.answer.status === 409 && x.answer.code === "ERR_HAS_TOKEN" && x.answer.reason === "a token here already");
  // beacons: a host with no libp2p has none (router.ts foldBeacons), no store read; kernel.call: "head" only.
  const l = await h.router.hydrate("u");
  assert.deepEqual(l.beacons, []);
  await assert.rejects(l.kernel.call("grant", {}), /not mapped: kernel.call\("grant"\)/);
  const ops = sent(home);
  assert.deepEqual(requests(home).filter((x) => x.problem), [], "no request the stub refused");
  assert.deepEqual(ops.map((o) => o.op), ["create", "hydrate", "create", "hydrate", "hydrate", "hydrate", "event", "event", "hydrate"]);
  assert.deepEqual(ops[0], { op: "create", handle: `${"ab".repeat(32)}_0`, dir: "/the/images/token", owner: h.ownerId, topics: ["tm_a"], libp2p: "on" });
  assert.deepEqual(ops[2], { op: "create", handle: "u", dir: DEFAULT_IMAGE_DIR });
  assert.deepEqual({ ...ops[6], event: undefined }, { op: "event", handle: "u", name: "amm/deploy", event: undefined });
  assert.deepEqual(dagCbor.decode(Buffer.from(ops[6]!.event as string, "base64")), ev);
  // A home the test made with no key file: refused by name.
  const bare = mkdtempSync(join(tmpdir(), "gh11-apptests-"));
  t.after(() => rmSync(bare, { recursive: true, force: true }));
  await assert.rejects(testHost(t, { reuse: { home: bare, keyOf: () => key } }), /not mapped: reuse of .* with no host\.key or master\.key in it/);
});

test("after the test: every Go process stopped, its home removed", async () => {
  assert.ok(stubHome && !existsSync(stubHome), "the home removed");
  assert.throws(() => process.kill(stubPid, 0), /ESRCH/, "the process gone");
});

test("a libp2p host: router.p2p and router.sync over the p2p ops; a tap on p2p.fetch fed from op frames", { timeout: 120_000 }, async (t) => {
  resetHostOrder();
  process.env.SKEIN_TEST_HOSTS = "go";
  const h = await testHost(t, { libp2p: "one-key" });
  assert.ok(existsSync(join(h.home, "host.key")) && !existsSync(join(h.home, "master.key")), "one-key: host.key");
  assert.ok(readFileSync(join(h.home, "host.env"), "utf8").includes(`SKEIN_KEY_FILE=${join(h.home, "host.key")}\n`));
  const key = PrivateKey.fromHex(readFileSync(join(h.home, "host.key"), "utf8").trim());
  assert.equal(h.keyOf("a").toHex(), Signer.oneKey(key).instanceKey("a").toHex(), "one-key: every instance's key the host's");
  type P = { handlesOn(h: string): string[]; peerId(h: string): string; addrs(h: string): string[]; connect(h: string, p: string, a: unknown[]): Promise<void>; fetch: (h: string, p: string, u: string, i?: { method?: string; headers?: HeadersInit; body?: Uint8Array }) => Promise<Response> };
  const p = h.router.p2p as unknown as P;
  assert.equal(h.router.p2p, h.router.p2p, "the same object each time");
  assert.deepEqual(p.handlesOn("a"), ["a", "c"]);
  assert.equal(p.peerId("a"), "16Uiu2HAm");
  assert.deepEqual(p.addrs("a"), ["/ip4/127.0.0.1/tcp/1"]);
  await p.connect("a", "16Uiu2HAm", ["/ip4/127.0.0.1/tcp/1"]);
  const own = await p.fetch("a", "16Uiu2HAm", "/next/user", { method: "POST", headers: { "x-topics": "tm_x" }, body: new Uint8Array([1]) });
  assert.equal(own.status, 200);
  assert.equal(await own.text(), "hi");
  // sync-instances:114-124's tap.
  const seen: string[] = [];
  const orig = p.fetch.bind(p);
  p.fetch = async (handle, peer, url, init = {}) => {
    const r = await orig(handle, peer, url, init);
    seen.push(`${init.method} ${url} x-topics=${new Headers(init.headers).get("x-topics")} ${String((dagCbor.decode(init.body!) as { kind: string }).kind)} → ${r.status}`);
    return r;
  };
  h.router.sync!.reconnect("a", "1color", "tm_x", "16Uiu2HAm");
  await h.router.settled();
  assert.deepEqual(seen, ["POST /1color/syncFrame x-topics=tm_x locator → 200"]);
  const ops = sent(h.home);
  assert.deepEqual(requests(h.home).filter((x) => x.problem), []);
  assert.deepEqual(ops.map((o) => o.op), ["p2p", "p2p", "p2p", "p2p-connect", "p2p-fetch", "frames", "sync-reconnect", "settled", "frames"]);
  assert.deepEqual(ops[4], { op: "p2p-fetch", handle: "a", peer: "16Uiu2HAm", method: "POST", url: "/next/user", headers: { "x-topics": "tm_x" }, body: b64(new Uint8Array([1])), stream: true });
  assert.deepEqual(ops[5], { op: "frames", clear: true }, "tapping drops what was sent before");
  assert.deepEqual(ops[6], { op: "sync-reconnect", handle: "a", app: "1color", topic: "tm_x", peer: "16Uiu2HAm" });
});

test("SKEIN_TEST_HOSTS=go,node: the first testHost() the Go host, the second the Node host's own", { timeout: 120_000 }, async (t) => {
  resetHostOrder();
  process.env.SKEIN_TEST_HOSTS = "go,node";
  const a = await testHost(t, {});
  const b = await testHost(t, {});
  assert.ok(!(a.router instanceof Router), "first: go");
  assert.ok(b.router instanceof Router, "second: node (testhost.ts's own Router)");
  const c = await testHost(t, {});
  assert.ok(c.router instanceof Router, "past the list: its last");
});

test("an op the Go host lacks: named, with I.19 and GH10", { timeout: 60_000 }, async (t) => {
  resetHostOrder();
  process.env.SKEIN_TEST_HOSTS = "go";
  const f = join(scratch, "canned-gone.json");
  writeFileSync(f, JSON.stringify({ settled: [{ error: 'want {op: "message", handle, request}' }], catchup: [{ error: 'want {op: "message", handle, request}' }] }));
  process.env.STUB_CANNED = f;
  try {
    const h = await testHost(t, {});
    await assert.rejects(h.router.settled(), /this Go host has no test op settled \(I\.19, GH10; SKEIN_TEST_CONTROL=on\)/);
    // first-cut:181-182: the catch-up the adapter starts untracked by the test; its op missing is thrown at `settled`,
    // not swallowed (no publishes would otherwise read as "nothing to announce").
    const r = h.router as unknown as { p2p?: unknown; catchUpAnnouncements(l: unknown): void };
    r.p2p = { node: () => ({}), publish: async () => ({}) };
    try { r.catchUpAnnouncements({ handle: "ov" }); } finally { r.p2p = undefined; }
    await assert.rejects(h.router.settled(), /op catchup: this Go host has no test op catchup/);
  } finally { process.env.STUB_CANNED = cannedFile; }
});

test("the hook: an import of src/host/testhost.ts answered by gotesthost.ts; gotesthost.ts's own import not", () => {
  const out = execFileSync(process.execPath, ["--experimental-strip-types", "--no-warnings", "--import", "./host-go/itest/use-go-host.ts", "--input-type=module", "-e",
    "const m = await import('./src/host/testhost.ts'); console.log(typeof m.hostKinds, typeof m.testHost, typeof m.imageTree, typeof m.bodyOf, typeof m.until, m.DEFAULT_IMAGE_DIR.endsWith('images/default'))"], { cwd: REPO, encoding: "utf8" });
  assert.equal(out.trim(), "function function function function function true");
  const plain = execFileSync(process.execPath, ["--experimental-strip-types", "--no-warnings", "--input-type=module", "-e",
    "const m = await import('./src/host/testhost.ts'); console.log(typeof m.hostKinds)"], { cwd: REPO, encoding: "utf8" });
  assert.equal(plain.trim(), "undefined", "without the hook: testhost.ts itself");
});

// GH11's self-test: the adapter (gotesthost.ts) driving the REAL Go executable through the parts of
// src/host/first-cut.test.ts that need no I.19 op (GH10) and no chain service (G2) — the same steps run on the Node
// host (testhost.ts's own, through the same adapter: SKEIN_TEST_HOSTS order go, node) and the observations compared.
// What first-cut does that this cannot yet: build-GH11.md "the self-test", per case, with the op it waits for.
//
// The one step that is NOT first-cut's: its instance is born by op `create` (h.instance, first-cut:67); with no op
// yet, the Go host's instance comes from the executable's own `skein-host add <h> --image <dir>` with the host stopped,
// then a `reuse` restart (so: unowned, its claim row — the Node side uses h.image, the same birth).
//
//   SKEIN_GO_HOST_BIN=host-go/bin/skein-host-linux-amd64 node --experimental-strip-types --no-warnings \
//     --test host-go/itest/selftest-go.test.ts

import { test } from "node:test";
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { createHash } from "node:crypto";
import { existsSync, mkdirSync, mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { MerklePath, P2PKH, PrivateKey, Script, Transaction, UnlockingScript } from "@bsv/sdk";
import { placeOf } from "../../src/host/events.ts";
import { openStoreFile } from "../../src/host/stores.ts";
import { chainHolds } from "../../src/host/sync.ts";
import { storeSpec } from "../../src/runtime/index-store.ts";
import { headTree } from "../../src/runtime/heads.ts";
import type { Store } from "../../src/runtime/store.ts";
import { DoorAnswered } from "../../src/host/door-answer.ts";
import { goHostBin, imageTree, NEXT_APP, resetHostOrder, testHost, until } from "./gotesthost.ts";

const AGENT_ENV = resolve(import.meta.dirname, "../../..");
const CHAIN_DIR = process.env.SKEIN_CHAIN_DIR ?? join(AGENT_ENV, "wt-skein-chain-next");
const OVERLAY_DIR = process.env.SKEIN_OVERLAY_DIR ?? join(AGENT_ENV, "wt-skein-overlay-next");
const skip = !process.env.SKEIN_GO_HOST_BIN ? "SKEIN_GO_HOST_BIN not set (host-go/itest/run-gh11.sh sets it)"
  : (!existsSync(join(CHAIN_DIR, "bin/chain.wasm")) || !existsSync(join(OVERLAY_DIR, "bin/overlay.wasm"))) && "the chain app and overlay not here (SKEIN_CHAIN_DIR, SKEIN_OVERLAY_DIR)";

// first-cut's token (:68-73, :129-135): F with a stand-in input, a tm_demo token spending F:0.
const sha256d = (b: Uint8Array) => createHash("sha256").update(createHash("sha256").update(b).digest()).digest();
async function firstCutToken(): Promise<Transaction> {
  const alice = new PrivateKey("3333", 16);
  const lock = () => new P2PKH().lock(alice.toPublicKey().toHash());
  const fund = new Transaction();
  fund.addInput({ sourceTXID: "72".repeat(32), sourceOutputIndex: 0, unlockingScript: UnlockingScript.fromHex("51"), sequence: 0xffffffff });
  for (let i = 0; i < 4; i++) fund.addOutput({ lockingScript: lock(), satoshis: 10_000 });
  const cb = (17).toString(16).padStart(2, "0").repeat(32);
  fund.merklePath = new MerklePath(1, [[{ offset: 0, hash: cb }, { offset: 1, hash: fund.id("hex"), txid: true }]]);
  const tx = new Transaction();
  tx.addInput({ sourceTransaction: fund, sourceOutputIndex: 0, unlockingScriptTemplate: new P2PKH().unlock(alice), sequence: 0xffffffff });
  tx.addOutput({ lockingScript: Script.fromBinary([0x07, ...Buffer.from("tm_demo"), 0x75, ...lock().toBinary()]), satoshis: 9_001 });
  await tx.sign();
  void sha256d;
  return tx;
}

type Seen = Record<string, unknown>;
const seen: Partial<Record<"go" | "node", Seen>> = {};
let goHome = "", goPid = 0;

for (const kind of ["go", "node"] as const) {
  test(`first-cut's portable steps on the ${kind} host through the adapter (launch, image, wire, events, host.db, store reads, lines, restart)`, { skip, timeout: 300_000 }, async (t) => {
    resetHostOrder();
    process.env.SKEIN_TEST_HOSTS = kind;
    const s: Seen = {};
    // S1 (:65): the launch with first-cut's options.
    const opts = { network: "regtest", genesis: { defaults: { walletNetwork: "regtest" } } };
    let h = await testHost(t, opts);
    // S2 (:66): the image tree with the chain app and the overlay.
    const img = await imageTree(join(h.home, "img"), { apps: [CHAIN_DIR, OVERLAY_DIR] });
    // S3 (:67, its stand-in): the instance born from the image, unowned.
    if (kind === "go") {
      await h.router.stop();
      const out = execFileSync(goHostBin(), ["add", "ov", "--image", img], { env: { ...process.env, SKEIN_HOME: h.home, SKEIN_CHAIN_DIR: "", SKEIN_OVERLAY_DIR: "" }, encoding: "utf8" });
      assert.match(out, /^ov: booted from the image .* apps chain [\d.]+, overlay [\d.]+ · genesis /m, out);
      h = await testHost(t, { ...opts, reuse: { home: h.home, keyOf: h.keyOf } });
      goHome = h.home;
      goPid = (h.router as unknown as { child: { pid: number } }).child.pid;
      s.restartKept = "go";
    } else {
      await h.image("ov", img);
      await h.router.start();
      await h.router.settled();
    }
    // S1 again: the launch's facts.
    s.hostCard = (await fetch(`${h.base}/.well-known/skein-host`)).status;
    // `run` prints its start lines after it serves: waited for (the Node test host prints none: a Router, not `run`).
    s.networkLine = kind === "node" || !!await until("the start lines", () => h.lines.some((l) => /^skein-host: network regtest /.test(l)) || undefined, 10_000).catch(() => false);
    // S4: the card — the adapter's keyOf is the key the host signs with.
    const card = await (await fetch(`${h.base}/@ov/.well-known/skein`)).json() as { handle: string; identity: string; origin: string; claimed: boolean };
    s.cardIdentityIsKeyOf = card.identity === h.keyOf("ov").toPublicKey().toString();
    s.claimed = card.claimed;
    s.originIsAdapters = card.origin === h.origin("ov");
    // S5 (:100-105, :107, :198-199): first-cut's store reads over the home's store.sqlite (read only, beside the running host).
    const withStore = async <T>(f: (st: ReturnType<typeof openStoreFile>) => Promise<T>): Promise<T> => {
      const st = openStoreFile(storeSpec(h.db.get("ov")!), { readOnly: true });
      try { return await f(st); } finally { await st.close(); }
    };
    const tip = async () => withStore(async (st) => { const c = (await st.log.tip())!; return { cid: c.toString(), n: (await st.get(c) as unknown as { n: number }).n }; });
    s.tip0 = (await tip()).n;
    s.chainStateHead = typeof await withStore(async (st) => (await headTree(st as unknown as Store, "chain/state"))?.toString());
    s.holdsNothing = await withStore((st) => chainHolds(st as unknown as Store, "ab".repeat(32)));
    s.threads = await withStore(async (st) => { let n = 0; for await (const _ of st.edges.query({ kind: "thread" })) n++; return n; });
    // S6 (:161, :169, :172): events over the wire.
    const all = await h.router.events.read("ov", { name: "", prefix: true });
    s.eventNames = [...new Set(all.map((d) => d.event))].sort();
    s.txFacts = (await h.router.events.read("ov", { name: "overlay/topic/tx/", prefix: true })).length;
    if (all.length) {
      const at = placeOf(all[0]!.id)!;
      const later = await h.router.events.read("ov", { name: "", prefix: true, after: at });
      s.afterExcludes = !later.some((d) => d.id === all[0]!.id) && later.length === all.length - all.filter((d) => { const p = placeOf(d.id)!; return p.s < at.s || (p.s === at.s && p.i <= at.i); }).length;
    }
    s.latest = (await h.router.events.read("ov", { name: "", prefix: true, latest: true })).length <= all.length;
    // S7 (:174, :176): host.db through the TS HostDb beside the running host.
    const row = h.db.get("ov")!;
    s.announced = row.announced ?? null;
    s.storeIsHomes = row.store === `sqlite:${join(h.home, "store.sqlite")}`;
    h.db.db.prepare("UPDATE instances SET announced = NULL WHERE handle = ?").run("ov");
    s.afterUpdate = (await fetch(`${h.base}/@ov/.well-known/skein`)).status;
    // S8 (:216-217): the sync row not offered over HTTP.
    const viaHttp = await fetch(`${h.base}/@ov/overlay/sync`, { method: "POST", body: Buffer.from([1, 2, 3]) });
    s.syncOverHttp = viaHttp.status;
    // S9 (:136, the public submit) before any header (no op `headers` yet): the answer, and nothing written.
    const t1 = await firstCutToken();
    const before = await tip();
    const r1 = await fetch(`${h.base}/@ov/overlay/submit`, { method: "POST", headers: { "content-type": "application/octet-stream" }, body: Buffer.from(t1.toBEEF()) });
    const body = await r1.text();
    let parsed: { code?: string; description?: string } = {};
    try { parsed = JSON.parse(body); } catch { /* text */ }
    s.submitNoHeaders = { status: r1.status, code: parsed.code };
    s.submitText = body;
    s.submitWroteNothing = (await tip()).cid === before.cid;
    // S10 (:289): the host's lines in Node's form.
    if (kind === "go") s.lineForm = h.lines.some((l) => /^\[ov\] /.test(l)) && h.lines.some((l) => /^\[router\] hydrated ov /.test(l));
    // S11: a restart keeps the log (the Go side restarted above): the tip read again after a stop and a reuse.
    if (kind === "go") {
      const t0 = await tip();
      await h.router.stop();
      const h3 = await testHost(t, { ...opts, reuse: { home: h.home, keyOf: h.keyOf } });
      s.tipAfterRestart = (await withStore(async (st) => (await st.log.tip())!.toString())) === t0.cid;
      s.cardAfterRestart = (await fetch(`${h3.base}/@ov/.well-known/skein`)).status;
      goPid = (h3.router as unknown as { child: { pid: number } }).child.pid;
    }
    seen[kind] = s;
    console.log(`GH11-SELFTEST ${kind} ${JSON.stringify(s)}`);
  });
}

test("one-key (testHost {libp2p: \"one-key\"}): SKEIN_KEY_FILE in the home; keyOf is the key the Go host signs every instance with", { skip, timeout: 120_000 }, async (t) => {
  resetHostOrder();
  process.env.SKEIN_TEST_HOSTS = "go";
  let h = await testHost(t, { libp2p: "one-key" });
  await h.router.stop();
  execFileSync(goHostBin(), ["add", "a", "--image", "default"], { env: { ...process.env, SKEIN_HOME: h.home }, encoding: "utf8" });
  execFileSync(goHostBin(), ["add", "b", "--image", "default"], { env: { ...process.env, SKEIN_HOME: h.home }, encoding: "utf8" });
  h = await testHost(t, { libp2p: "one-key", reuse: { home: h.home, keyOf: h.keyOf } });
  const id = async (x: string) => ((await (await fetch(`${h.base}/@${x}/.well-known/skein`)).json()) as { identity: string }).identity;
  assert.equal(await id("a"), h.keyOf("a").toPublicKey().toString());
  assert.equal(await id("b"), await id("a"), "one key for every instance");
});

// The members the app end-to-end tests reach (skein-amm scripts/e2e/next-token.ts, skein-1color next-1color.ts;
// plan-apptests-go.md), on both hosts through the adapter, the observations compared: a reuse of a home the test made
// itself with its own host.key (the instance's key the test's), router.o.imagesDir, createInstance from a named image,
// admitEvent (committed; refused), kernel.call("head"), hydrate().beacons, startInstance with topics (the bare host's
// /submit routed by them).
const appSeen: Partial<Record<"go" | "node", Seen>> = {};
for (const kind of ["go", "node"] as const) {
  test(`the app tests' members on the ${kind} host (reuse of the test's home and key, imagesDir, createInstance, admitEvent, kernel.call head, beacons, startInstance topics)`, { skip, timeout: 300_000 }, async (t) => {
    resetHostOrder();
    process.env.SKEIN_TEST_HOSTS = kind;
    const s: Seen = {};
    const work = mkdtempSync(join(tmpdir(), "gh11-apptests-"));
    t.after(() => rmSync(work, { recursive: true, force: true }));
    const home = join(work, "home");
    mkdirSync(home);
    const key = PrivateKey.fromHex("5a".repeat(32));
    writeFileSync(join(home, "host.key"), `${key.toHex()}\n`, { mode: 0o600 });
    const h = await testHost(t, { network: "regtest", libp2p: true, reuse: { home, keyOf: () => key } });
    const images = join(work, "images");
    await imageTree(join(images, "app"), { apps: [NEXT_APP] });
    h.router.o.imagesDir = images;
    await h.router.start();
    const made = await h.router.createInstance("app1", h.ownerId, { image: "app", owned: true });
    await h.router.settled();
    s.identityIsTheTests = made.identity === key.toPublicKey().toString();
    s.url = made.url === h.origin("app1");
    const l = await h.router.hydrate("app1");
    const tip = async () => (await l.kernel.store.log.tip())!.toString();
    const e1 = await h.router.admitEvent("app1", "next/event", { kind: "event", n: 1 });
    await h.router.settled();
    s.eventEntryIsTip = e1.toString() === await tip();
    const before = await tip();
    await assert.rejects(h.router.admitEvent("app1", "next/no-such-event", { kind: "event", n: 2 }), (x: unknown) => {
      assert.ok(x instanceof DoorAnswered, String(x));
      s.refused = { status: x.answer.status, code: x.answer.code, reason: x.answer.reason };
      return true;
    });
    s.refusedWroteNothing = await tip() === before;
    const grants = await l.kernel.call("head", "grants");
    const st = openStoreFile(storeSpec(h.db.get("app1")!), { readOnly: true });
    try { s.headGrants = grants !== null && String(grants) === String(await headTree(st as unknown as Store, "grants")); } finally { await st.close(); }
    s.headNone = await l.kernel.call("head", "no/such/head");
    s.beacons = (await h.router.hydrate("app1")).beacons.length;
    const submit = () => fetch(`${h.base}/submit`, { method: "POST", headers: { "content-type": "application/octet-stream", "x-topics": JSON.stringify(["tm_app1"]) }, body: Buffer.from([1, 2, 3]) }).then(async (r) => { const j = JSON.parse(await r.text()) as { code?: string; description?: string }; return { status: r.status, code: j.code, description: j.description }; });
    s.submitBefore = await submit();
    const started = await h.router.startInstance("app1", { topics: ["tm_app1", "ls_app1"] });
    s.started = started.started === true && started.url === h.origin("app1");
    s.topicsRow = h.db.get("app1")!.topics;
    s.submitAfter = await submit();
    await assert.rejects(h.router.startInstance("app1", { topics: ["x", "x"] }), /topics: the overlay names the host routes to it/);
    appSeen[kind] = s;
    console.log(`GH11-APPTESTS ${kind} ${JSON.stringify(s)}`);
  });
}

test("the app tests' members: the Go host's observations equal the Node host's", { skip }, () => {
  const g = appSeen.go!, n = appSeen.node!;
  assert.ok(g && n, "both ran");
  assert.equal(g.identityIsTheTests, true, "the instance's key is the home's host.key (the test's reuse.keyOf)");
  assert.equal(g.eventEntryIsTip, true);
  assert.equal(g.headGrants, true);
  assert.notDeepEqual(g.submitBefore, g.submitAfter, "startInstance's topics route the bare host's /submit");
  assert.deepEqual(g, n);
});

test("a reuse of the test's home: a keyOf that is not the home's key file's is refused by name when an instance is made; a home with no key file refused", { skip, timeout: 120_000 }, async (t) => {
  resetHostOrder();
  process.env.SKEIN_TEST_HOSTS = "go";
  const work = mkdtempSync(join(tmpdir(), "gh11-apptests-"));
  t.after(() => rmSync(work, { recursive: true, force: true }));
  const home = join(work, "home");
  mkdirSync(home);
  writeFileSync(join(home, "host.key"), `${"5a".repeat(32)}\n`, { mode: 0o600 });
  const other = PrivateKey.fromHex("6b".repeat(32));
  const h = await testHost(t, { reuse: { home, keyOf: () => other } });
  await assert.rejects(h.router.createInstance("a", h.ownerId, { owned: true }), /not mapped: reuse\.keyOf\("a"\) is not the Go host's key for a/);
  await assert.rejects(h.instance("b"), /not mapped: reuse\.keyOf\("b"\) is not the Go host's key for b/);
  assert.equal(h.db.get("a"), undefined, "nothing made");
  const bare = join(work, "bare");
  mkdirSync(bare);
  await assert.rejects(testHost(t, { reuse: { home: bare, keyOf: () => other } }), /not mapped: reuse of .* with no host\.key or master\.key in it/);
});

test("after the Go run: its process stopped, its home removed", { skip }, () => {
  assert.ok(goHome && !existsSync(goHome), "the home removed");
  assert.throws(() => process.kill(goPid, 0), /ESRCH/, "the process gone");
});

test("the Go host's observations equal the Node host's (and first-cut's assertions where it makes them)", { skip }, () => {
  const g = seen.go!, n = seen.node!;
  assert.ok(g && n, "both ran");
  // first-cut's own assertions on these steps:
  assert.equal(g.syncOverHttp, 404, "first-cut:217 the sync row is the host's: not offered over HTTP");
  assert.equal(g.txFacts, 0);
  // the adapter's facts on the Go side:
  assert.equal(g.hostCard, 200);
  assert.equal(g.networkLine, true, "the child's lines: network regtest");
  assert.equal(g.cardIdentityIsKeyOf, true, "keyOf is the Go host's key for the instance (master.key, signer.ts derivation)");
  assert.equal(g.originIsAdapters, true, "origin(h) is the Go host's");
  assert.equal(g.storeIsHomes, true, "host.db's store: the home's store.sqlite");
  assert.equal(g.afterUpdate, 200, "the Go host answers after the TS HostDb's write");
  assert.equal(g.lineForm, true, "Node's line form [source] line");
  assert.equal(g.tipAfterRestart, true, "the log kept over a restart");
  assert.equal(g.cardAfterRestart, 200);
  assert.equal(g.submitWroteNothing, true, "the refused submit wrote nothing");
  // equal to the Node host's:
  for (const k of ["hostCard", "cardIdentityIsKeyOf", "claimed", "originIsAdapters", "tip0", "chainStateHead", "holdsNothing", "threads", "eventNames", "txFacts", "afterExcludes", "latest", "announced", "storeIsHomes", "afterUpdate", "syncOverHttp", "submitNoHeaders", "submitWroteNothing"]) {
    assert.deepEqual(g[k], n[k], `${k}: go ${JSON.stringify(g[k])} · node ${JSON.stringify(n[k])}`);
  }
});

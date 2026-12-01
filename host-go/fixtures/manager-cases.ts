// GH5's cases (plan-go-host-g1-g2.md D "GH5"): the Node host's instance manager (src/host/router.ts, its
// manager half) driven step by step over fixed keys, a fixed clock and the pinned randomness, the call's
// result, host.db's rows and the log lines kept per step; at the end each case's store and host.db. The Go
// `host` package runs the same steps through its API with the same pins (host/cases_test.go) and must give
// the same results, rows and lines, and the same sets, byte for byte.
//
//   SKEIN_CASES_DIR=host-go/testdata/gen/manager node --experimental-strip-types --no-warnings \
//     --import ./host-go/fixtures/pin-random.ts host-go/fixtures/manager-cases.ts
//
// Writes <dir>/<case>/: case.json ({config, steps: [{op, args, result, rows, lines}]}), store.sqlite and
// host.db (the router's, after its stop), images/ and apps/ (the trees the case boots). The fixture signs
// what a client would with explicit nonces, so the pinned stream is drawn by the host alone (the one-key
// claim, the status service's request) — the same draws the Go host makes from Options.Rand.
//
// Only CALLS the Node host (a few of the Router's private methods by name: carryIn, hostTip, findHeader,
// rootsOf); nothing under src/ is changed.

import { createHash } from "node:crypto";
import { existsSync, readFileSync } from "node:fs";
import * as fs from "node:fs/promises";
import { join, resolve } from "node:path";
import { backup, DatabaseSync } from "node:sqlite";
import { fileURLToPath } from "node:url";
import { MerklePath, P2PKH, PrivateKey, Script, Transaction, UnlockingScript } from "@bsv/sdk";
import * as dagCbor from "@ipld/dag-cbor";
import { CID } from "multiformats/cid";
import { requestPayload, signRequest } from "../../src/client/raw.ts";
import { ephemeralWallet } from "../../src/wallet.ts";
import { HostDb } from "../../src/host/instances.ts";
import { Router } from "../../src/host/router.ts";
import { Signer } from "../../src/host/signer.ts";
import { mineHeader, REGTEST_GENESIS } from "../../src/host/fake-teranode.ts";
import { txCid } from "../../src/host/feeds.ts";
import { msStamp } from "../../src/runtime/syscalls.ts";
import { peerIdFromString } from "@libp2p/peer-id";
import { admitBody } from "../../src/host/sync.ts";

const HERE = fileURLToPath(new URL(".", import.meta.url));
const REPO = resolve(HERE, "../..");
const OUT = resolve(process.env.SKEIN_CASES_DIR ?? join(REPO, "host-go/testdata/gen/manager"));
const AGENT_ENV = resolve(REPO, "..");
const CHAIN_DIR = process.env.SKEIN_CHAIN_DIR ?? join(AGENT_ENV, "wt-skein-chain-next");
const OVERLAY_DIR = process.env.SKEIN_OVERLAY_DIR ?? join(AGENT_ENV, "wt-skein-overlay-next");

const sdk = JSON.parse(readFileSync(join(REPO, "node_modules/@bsv/sdk/package.json"), "utf8")).version as string;
console.log(`@bsv/sdk ${sdk}`);
if (sdk !== "2.8.6") { console.error(`the cases are made with @bsv/sdk 2.8.6, not ${sdk}`); process.exit(1); }
if (!(globalThis as { __skeinSeed?: unknown }).__skeinSeed) { console.error("run with --import ./host-go/fixtures/pin-random.ts"); process.exit(1); }

const hex = (b: Uint8Array) => Buffer.from(b).toString("hex");
const unhex = (s: string) => new Uint8Array(Buffer.from(s, "hex"));
const sha = (s: string) => createHash("sha256").update(s).digest("hex");
const sha256d = (b: Uint8Array) => createHash("sha256").update(createHash("sha256").update(b).digest()).digest();
/** A fixed key: SHA-256 of its label. */
const keyOf = (label: string) => new PrivateKey(sha(`gh5 ${label}`), 16);
const T0 = 1_790_000_000_000;

/** A client's signed request (the `signed` scheme) with a fixed nonce: no draw from the pinned stream. */
async function signedRecord(key: PrivateKey, recipient: string, method: string, path: string, body?: unknown, nonce = "n"): Promise<string> {
  const r = await signRequest(ephemeralWallet(key), { recipient, payload: requestPayload(method, path, body), nonce: unhex(sha(`nonce ${nonce}`).slice(0, 32)) });
  return hex(dagCbor.encode(r));
}
/** An unsigned (content-proven) request record. */
const plainRecord = (path: string, body: Uint8Array, method = "POST", headers: Record<string, string> = {}) =>
  hex(dagCbor.encode({ kind: "request", payload: { method, path, query: "", headers, body } }));

type Json = null | boolean | number | string | Json[] | { [k: string]: Json };
interface Config {
  key: { mode: "master" | "one"; hex: string };
  network?: string; defaults?: Record<string, string>; origin?: string; instanceOrigin?: string; port?: number;
  rootInstance?: string; fuelPerStep?: string;
  /** GHW: the router's libp2p host and its overlay sync replaced by stand-ins recording every call (StandIn). */
  p2p?: boolean;
}
interface Step { op: string; args: Record<string, Json>; result: Json; rows: Json; lines: string[]; calls?: Json[] }

/**
 * GHW's stand-ins (case `p2p`): the router's P2PHost and OverlaySync replaced, as first-cut.test.ts:179 stands in
 * `router.p2p`, each call recorded with its bytes. The Go case (host/cases_test.go) records the same from its
 * Options.P2P and Options.Sync. A handle has a node from a declare with a config until a declare without one;
 * a publish on a topic set to fail fails once; a connect to a peer named "gone…" fails.
 */
class StandIn {
  readonly calls: Json[];
  readonly fail: Set<string>;
  private nodes = new Set<string>();
  constructor(calls: Json[], fail: Set<string>) { this.calls = calls; this.fail = fail; }
  async declare(handle: string, c?: { topics: string[] }): Promise<void> {
    this.calls.push({ call: "declare", handle, config: c ? { topics: [...c.topics] } : null });
    if (c) this.nodes.add(handle); else this.nodes.delete(handle);
  }
  beacons(handle: string, bs: Array<{ app: string; topic: string; every: number; body: Uint8Array }>): void {
    this.calls.push({ call: "beacons", handle, beacons: bs.map((b) => ({ app: b.app, topic: b.topic, every: b.every, body: hex(b.body) })) });
  }
  liveness(handle: string, ls: Array<{ app: string; topic: string; window: number }>): void {
    this.calls.push({ call: "liveness", handle, live: ls.map((x) => ({ app: x.app, topic: x.topic, window: x.window })) });
  }
  async publish(handle: string, topic: string, body: Uint8Array): Promise<{ seqno: Uint8Array; recipients: number }> {
    this.calls.push({ call: "publish", handle, topic, body: hex(body) });
    if (this.fail.delete(topic)) throw new Error("the stand-in refuses this publish");
    return { seqno: new Uint8Array(8), recipients: 2 };
  }
  node(handle: string): object | undefined { return this.nodes.has(handle) ? {} : undefined; }
  peerId(handle: string): string { return `self-${handle}`; }
  async connect(handle: string, peer: string, addrs: string[] = []): Promise<void> {
    this.calls.push({ call: "connect", handle, peer, addrs: [...addrs] });
    if (peer.startsWith("gone")) throw new Error("the stand-in cannot reach it");
  }
  async peerAddrs(_handle: string, peer: string): Promise<string[]> { return [`/ip4/127.0.0.1/tcp/4001/p2p/${peer}`]; }
  async stop(): Promise<void> {}
}
class SyncStandIn {
  readonly calls: Json[];
  constructor(calls: Json[]) { this.calls = calls; }
  admit(handle: string, app: string, topic: string, txid: string, from: string): void { this.calls.push({ call: "admit", handle, app, topic, txid, from }); }
  beat(handle: string, topic: string, b: { sender: string; at: number; body: Uint8Array; from: string }): void {
    this.calls.push({ call: "beat", handle, topic, sender: b.sender, at: b.at, body: hex(b.body), from: b.from });
  }
  reconnect(handle: string, app: string, topic: string, peer: string): void { this.calls.push({ call: "reconnect", handle, app, topic, peer }); }
  stop(): void {}
}

/** One case: a router over a home of its own, its steps recorded. */
class Case {
  readonly dir: string; readonly home: string; readonly steps: Step[] = [];
  router!: Router; db!: HostDb; signer!: Signer;
  ms = T0;
  private lines: string[] = [];
  private calls: Json[] = [];
  private fail = new Set<string>();
  private pending = new Map<string, Promise<unknown>>();
  readonly name: string; readonly config: Config;
  constructor(name: string, config: Config) {
    this.name = name;
    this.config = config;
    this.dir = join(OUT, name);
    this.home = join(this.dir, "home");
  }

  async open(): Promise<void> {
    await fs.rm(this.dir, { recursive: true, force: true });
    await fs.mkdir(join(this.dir, "images"), { recursive: true });
    await fs.mkdir(this.home, { recursive: true });
    (globalThis as unknown as { __skeinSeed(s: string): void }).__skeinSeed(`gh5 ${this.name}`);
    const c = this.config;
    const k = new PrivateKey(c.key.hex, 16);
    this.signer = c.key.mode === "one" ? Signer.oneKey(k) : new Signer(k);
    this.db = new HostDb(join(this.home, "host.db"));
    this.router = this.makeRouter();
  }

  private makeRouter(): Router {
    const c = this.config;
    const signer = this.signer;
    const router = new Router({
      db: this.db, walletFor: (row) => signer.wallet(row.handle), providerKeyFor: (n) => signer.providerKey(n),
      ...(signer.shared ? { claimer: signer.wallet("") } : {}),
      home: this.home, sqliteStore: join(this.home, "store.sqlite"), imagesDir: join(this.dir, "images"),
      idleMs: 0, ledgerMs: 3_600_000, now: () => msStamp(this.ms),
      ...(c.network ? { network: c.network } : {}), ...(c.defaults ? { genesis: { defaults: c.defaults } } : {}),
      ...(c.origin ? { origin: c.origin } : {}), ...(c.instanceOrigin ? { instanceOrigin: c.instanceOrigin } : {}),
      port: c.port ?? 8100, ...(c.rootInstance ? { rootInstance: c.rootInstance } : {}), ...(c.fuelPerStep ? { fuelPerStep: c.fuelPerStep } : {}),
      ...(c.p2p ? { peerKeyFor: (h: string) => signer.peerKey(h), hostPeerKey: signer.hostPeerKey() } : {}),
      log: (s, l) => { this.lines.push(`[${s}] ${l}`); if (process.env.VERBOSE) console.log(`  [${s}] ${l}`); },
    });
    if (c.p2p) {
      const r = router as unknown as { p2p: unknown; sync: unknown };
      r.p2p = new StandIn(this.calls, this.fail);
      r.sync = new SyncStandIn(this.calls);
    }
    return router;
  }

  /** The router stopped and a new one made over the same home and host.db, then started. */
  restart() { return this.step("restart", {}, async () => { await this.router.stop(); this.router = this.makeRouter(); await this.router.start(); return null; }); }

  private norm(s: string): string { return s.split(this.home).join("<home>").split(this.dir).join("<case>"); }

  private rows(): Json {
    return this.db.list().map((r) => {
      const o: Record<string, Json> = {};
      for (const [k, v] of Object.entries(r)) if (k !== "created_at") o[k] = typeof v === "string" ? this.norm(v) : (v as Json) ?? null;
      return o;
    }).sort((a, b) => String(a.handle).localeCompare(String(b.handle)));
  }

  /** One step: the call, its result (or its error), then settled; host.db's rows and the lines since. */
  async step(op: string, args: Record<string, Json>, f: () => Promise<Json>): Promise<Json> {
    this.lines = [];
    this.calls.length = 0;
    let result: Json;
    try { result = await f(); } catch (e) { result = errorOf(e); }
    await this.router.settled();
    result = JSON.parse(this.norm(JSON.stringify(result))) as Json;
    this.steps.push({ op, args, result, rows: this.rows(), lines: this.lines.map((l) => this.norm(l)), ...(this.config.p2p ? { calls: JSON.parse(this.norm(JSON.stringify(this.calls))) as Json[] } : {}) });
    return result;
  }

  // ---------------------------------------------------------------- the ops (the Go test runs the same)

  clock(ms: number) { return this.step("clock", { ms }, async () => { this.ms = ms; return null; }); }
  start() { return this.step("start", {}, async () => { await this.router.start(); return null; }); }
  create(handle: string, owner: string, o: Record<string, Json> = {}) {
    return this.step("create", { handle, owner, ...o }, async () => {
      const opts: Record<string, unknown> = { ...o };
      if (typeof o.claim === "string") opts.claim = dagCbor.decode(unhex(o.claim));
      const r = await this.router.createInstance(handle, owner, opts as never);
      return { handle: r.handle, identity: r.identity, url: r.url };
    });
  }
  startInstance(handle: string, topics?: string[]) {
    return this.step("startInstance", { handle, ...(topics ? { topics } : {}) }, async () => ({ url: (await this.router.startInstance(handle, topics ? { topics } : {})).url }));
  }
  stopInstance(handle: string) { return this.step("stopInstance", { handle }, async () => { await this.router.stopInstance(handle); return null; }); }
  message(handle: string, record: string) {
    return this.step("message", { handle, record }, async () => {
      try {
        const r = await this.router.messageLocal(handle, unhex(record));
        return { entry: r.entry ? r.entry.toString() : null, answer: answerOf(r.answer) };
      } catch (e) {
        const x = e as { entry?: CID; answer?: { status: number; type?: string; body: Uint8Array } };
        if (x.entry && x.answer) return { ...(errorOf(e) as object), entry: x.entry.toString(), answer: answerOf(x.answer) };
        throw e;
      }
    });
  }
  admitEvent(handle: string, name: string, event: unknown) {
    return this.step("admitEvent", { handle, name, event: hex(dagCbor.encode(event)) }, async () => ({ entry: (await this.router.admitEvent(handle, name, event as Record<string, unknown>)).toString() }));
  }
  submitBeef(handle: string, path: string, beef: Uint8Array) {
    return this.step("submitBeef", { handle, path, beef: hex(beef) }, async () => {
      const v = await this.router.submitBeef(handle, path, beef);
      return { verdict: v.verdict, reason: v.reason ?? null, code: v.code ?? null, entry: v.entry ? v.entry.toString() : null };
    });
  }
  statusRequest(handle: string, body: Record<string, unknown>) {
    return this.step("statusRequest", { handle, body: hex(dagCbor.encode(body)) }, async () => ({ entry: (await this.router.statusRequest(handle, body)).toString() }));
  }
  offerProof(handle: string, proof: Record<string, unknown>) {
    return this.step("offerProof", { handle, proof: hex(dagCbor.encode(proof)) }, async () => {
      const e = await this.router.offerProof(handle, proof);
      return { entry: e ? e.toString() : null };
    });
  }
  takeHeaders(raws: Uint8Array[], at: number) {
    return this.step("takeHeaders", { raws: raws.map(hex), at }, async () => { await this.router.takeHeaders(raws, at); return null; });
  }
  hostTip() {
    return this.step("hostTip", {}, async () => {
      const t = await (this.router as unknown as { hostTip(): Promise<{ root: CID; height: number; hash: string } | undefined> }).hostTip();
      return t ? { root: t.root.toString(), height: t.height, hash: t.hash } : null;
    });
  }
  findHeader(hash: string) {
    return this.step("findHeader", { hash }, async () => (await (this.router as unknown as { findHeader(h: string): Promise<number | undefined> }).findHeader(hash)) ?? null);
  }
  holdersOf(txid: string) { return this.step("holdersOf", { txid }, async () => this.router.holdersOf(txid)); }
  roots(handle: string) {
    return this.step("roots", { handle }, async () => {
      const row = this.db.get(handle);
      return row ? await (this.router as unknown as { rootsOf(r: unknown): Promise<string[]> }).rootsOf(row) : [];
    });
  }
  grants(handle: string) {
    return this.step("grants", { handle }, async () => {
      const g = await (await this.router.hydrate(handle)).kernel.genesis() as { grants?: Record<string, Uint8Array[]> };
      const out: Record<string, Json> = {};
      for (const [role, ks] of Object.entries(g.grants ?? {}).sort(([a], [b]) => (a < b ? -1 : 1))) out[role] = ks.map(hex);
      return out;
    });
  }
  events(handle: string, name: string, prefix = false) {
    return this.step("events", { handle, name, prefix }, async () => (await this.router.events.read(handle, { name, prefix })).map((d) => ({ id: d.id, event: d.event })));
  }
  logTip(handle: string) {
    return this.step("logTip", { handle }, async () => String(await (await this.router.hydrate(handle)).kernel.store.log.tip()));
  }
  /** A carry not queued and not awaited (an awaiting handler): started, then until its entry is in the log. */
  carryAsync(id: string, handle: string, record: string) {
    return this.step("carryAsync", { id, handle, record }, async () => {
      const k = (await this.router.hydrate(handle)).kernel;
      const before = String(await k.store.log.tip());
      let done = false;
      const p = (this.router as unknown as { carryIn(h: string, a: unknown): Promise<unknown> }).carryIn(handle, { request: dagCbor.decode(unhex(record)) });
      void p.then(() => { done = true; }, () => { done = true; });
      this.pending.set(id, p);
      for (let i = 0; i < 2000 && !done && String(await k.store.log.tip()) === before; i++) await new Promise((r) => setTimeout(r, 10));
      return null;
    });
  }
  carryWait(id: string) {
    return this.step("carryWait", { id }, async () => {
      const o = await this.pending.get(id) as { kind: string; entry?: CID; answer?: { status: number; type?: string; body: Uint8Array } };
      return { kind: o.kind, entry: o.entry ? o.entry.toString() : null, answer: o.answer ? answerOf(o.answer) : null };
    });
  }

  // GHW (case p2p): the wiring's own entries, each the Node router's
  failPublish(topic: string) { return this.step("failPublish", { topic }, async () => { this.fail.add(topic); return null; }); }
  inbound(handle: string, topic: string, from: string, body: Uint8Array) {
    return this.step("inbound", { handle, topic, from, body: hex(body) }, async () => {
      const a = await this.router.p2pInbound(handle, { topic, from: peerIdFromString(from).toMultihash().bytes, seqno: new Uint8Array(8), signature: new Uint8Array(), body } as never);
      return { verdict: a.verdict };
    });
  }
  /** A beat kept from a peer: the router's own `beat` option of its P2PHost (router.ts:379). */
  beat(handle: string, topic: string, from: string, sender: string, at: number, body: Uint8Array) {
    return this.step("beat", { handle, topic, from, sender, at, body: hex(body) }, async () => {
      (this.router.hostP2p as unknown as { o: { beat(h: string, t: string, b: unknown): void } }).o.beat(handle, topic, { sender, at, body, from });
      return null;
    });
  }
  signBeat(handle: string, data: Uint8Array) {
    return this.step("signBeat", { handle, data: hex(data) }, async () => hex(await (this.router.hostP2p as unknown as { o: { sign(h: string, d: Uint8Array): Promise<Uint8Array> } }).o.sign(handle, data)));
  }
  overlayRead(handle: string, app: string, fn: string, query: Record<string, string>) {
    return this.step("overlayRead", { handle, app, fn, query }, async () => await (this.router as unknown as { overlayRead(h: string, a: string, f: string, q: Record<string, string>): Promise<Json> }).overlayRead(handle, app, fn, query));
  }
  topicPeers(handle: string, topic: string) { return this.step("topicPeers", { handle, topic }, async () => this.db.topicPeers(handle, topic) as unknown as Json); }
  seenPeer(handle: string, topic: string, peer: string, addrs: string[]) {
    return this.step("seenPeer", { handle, topic, peer, addrs }, async () => { this.db.seenPeer(handle, topic, peer, addrs, this.ms); return null; });
  }
  announcedNull(handle: string) {
    return this.step("announcedNull", { handle }, async () => { this.db.db.prepare("UPDATE instances SET announced = NULL WHERE handle = ?").run(handle); return null; });
  }

  /** The router stopped; its store and host.db kept beside case.json. */
  async close(): Promise<void> {
    await this.router.stop();
    if (existsSync(join(this.home, "store.sqlite"))) {
      const src = new DatabaseSync(join(this.home, "store.sqlite"), { readOnly: true });
      try { await backup(src, join(this.dir, "store.sqlite")); } finally { src.close(); }
    }
    await backup(this.db.db, join(this.dir, "host.db"));
    this.db.close();
    await fs.rm(this.home, { recursive: true, force: true });
    await fs.writeFile(join(this.dir, "case.json"), JSON.stringify({ config: this.config, steps: this.steps }, null, 1) + "\n");
    console.log(`${this.name}: ${this.steps.length} steps → ${this.dir}`);
  }

  // ---------------------------------------------------------------- trees

  /** An app directory copied under <case>/apps (a bin/ file added from `wasm`). */
  async app(name: string, from: string, wasm?: [string, string]): Promise<string> {
    const to = join(this.dir, "apps", name);
    await fs.cp(from, to, { recursive: true });
    if (wasm) { await fs.mkdir(join(to, "bin"), { recursive: true }); await fs.copyFile(wasm[1], join(to, "bin", wasm[0])); }
    return to;
  }
  /** An image <case>/images/<name>: the default image's rows and `routes`, etc/apps.json naming `apps` (paths as given) and `appRoutes`. */
  async image(name: string, o: { routes?: unknown[]; apps?: string[]; appRoutes?: unknown[] } = {}): Promise<void> {
    const dir = join(this.dir, "images", name);
    await fs.mkdir(join(dir, "etc"), { recursive: true });
    const rows = JSON.parse(await fs.readFile(join(REPO, "images/default/etc/routes.json"), "utf8")) as unknown[];
    await fs.writeFile(join(dir, "etc/routes.json"), JSON.stringify([...rows, ...(o.routes ?? [])]));
    await fs.writeFile(join(dir, "etc/config.json"), "{}");
    if (o.apps || o.appRoutes) await fs.writeFile(join(dir, "etc/apps.json"), JSON.stringify({ install: o.apps ?? [], ...(o.appRoutes ? { routes: o.appRoutes } : {}) }));
  }
}

function answerOf(a: { status: number; type?: string; body: Uint8Array }): Json {
  return { status: a.status, type: a.type ?? null, body: hex(a.body ?? new Uint8Array()) };
}
function errorOf(e: unknown): Json {
  const x = e as { message?: string; answer?: { status: number; code?: string; reason?: string } };
  const out: Record<string, Json> = { error: String(x?.message ?? e) };
  if (x && x.constructor?.name === "DoorAnswered" && x.answer) out.refused = { status: x.answer.status, code: x.answer.code ?? null, reason: x.answer.reason ?? null };
  return out;
}

const NEXT_APP = join(REPO, "programs/test/next-app");
const ownerKey = keyOf("owner"), owner = ownerKey.toPublicKey().toString();
const stranger = keyOf("stranger");
const regtestChain = (n: number): Uint8Array[] => {
  const out: Uint8Array[] = [new Uint8Array(REGTEST_GENESIS)];
  while (out.length < n) out.push(new Uint8Array(mineHeader(sha256d(out.at(-1)!), out.length)));
  return out;
};

await fs.mkdir(OUT, { recursive: true });

// ------------------------------------------------------------------ 1. the manager (manager.test.ts)
{
  const c = new Case("manager", { key: { mode: "master", hex: sha("gh5 master") } });
  await c.open();
  await c.clock(T0);
  await c.start();
  const id = (h: string) => c.signer.identity(h);
  // refusals before any row
  await c.create("Bad", owner, { owned: true });
  await c.create("id", owner, { owned: true });
  await c.create("host", owner, { owned: true });
  await c.create("x1", "02zz", { owned: true });
  await c.create("x1", owner, { image: "nope", owned: true });
  await c.create("x1", owner, { domain: "Bad Domain", owned: true });
  await c.create("tok", owner, { owned: true, claim: await signedRecord(ownerKey, id("tok"), "POST", "/kernel/claim", {}) });
  await c.create("tok", owner, { owned: true, needsClaim: true });
  await c.create("x1", owner, { needsClaim: true });
  // #164: born owned
  await c.clock(T0 + 1000);
  await c.create("tok", owner, { owned: true });
  await c.create("tok", owner, { owned: true });
  await c.grants("tok");
  await c.roots("tok");
  const row = { kind: "request", path: "/x", role: "user", handler: "x.main.f" };
  await c.clock(T0 + 2000);
  await c.message("tok", await signedRecord(stranger, id("tok"), "POST", "/kernel/route", { op: "add", row }, "s1"));
  await c.message("tok", await signedRecord(ownerKey, id("tok"), "POST", "/kernel/route", { op: "add", row }, "o1"));
  await c.message("tok", await signedRecord(ownerKey, id("tok"), "POST", "/kernel/grant", { op: "add", role: "user", principal: new Uint8Array(33) }, "o2"));
  await c.message("tok", "a1");
  await c.message("tok", hex(dagCbor.encode({ kind: "x" })));
  await c.message("nobody", "a0");
  // an unclaimed create, the first claim, a second refused
  await c.clock(T0 + 3000);
  await c.create("ex", owner, {});
  await c.roots("ex");
  const first = keyOf("first"), second = keyOf("second");
  await c.message("ex", await signedRecord(first, id("ex"), "POST", "/kernel/claim", {}, "c1"));
  await c.roots("ex");
  await c.message("ex", await signedRecord(second, id("ex"), "POST", "/kernel/claim", {}, "c2"));
  // a forwarded claim: another sender's refused; the owner's claimed before it is published
  await c.clock(T0 + 4000);
  await c.create("bob", owner, { claim: await signedRecord(first, id("bob"), "POST", "/kernel/claim", {}, "b1") });
  await c.create("bob2", owner, { claim: await signedRecord(ownerKey, id("bob2"), "POST", "/kernel/claim", {}, "b2"), topics: ["tm_b2", "ls_b2"] });
  await c.create("bob3", owner, { claim: hex(dagCbor.encode({ kind: "request", payload: { path: "/elsewhere" } })) });
  // the libp2p setting stored (STATUS 4 Q1)
  await c.create("withnode", owner, { owned: true, libp2p: true });
  await c.create("without", owner, { owned: true, libp2p: false });
  await c.create("unpub", owner, { owned: true, publish: false, domain: "example.test" });
  await c.create("ab".repeat(32) + "_0", owner, { owned: true });
  // stop and start (SPEC 8: the host's own actions)
  await c.clock(T0 + 5000);
  await c.stopInstance("tok");
  await c.message("tok", await signedRecord(ownerKey, id("tok"), "POST", "/kernel/route", { op: "add", row: { ...row, path: "/y" } }, "o3"));
  await c.startInstance("tok", ["tm_b", "ls_b"]);
  await c.stopInstance("tok");
  await c.startInstance("tok");
  await c.startInstance("nobody");
  await c.stopInstance("nobody");
  await c.startInstance("tok", ["a", "a"]);
  await c.startInstance("unpub");
  await c.logTip("tok");
  await c.close();
}

// ------------------------------------------------------------------ 2. the root instance takes the host's own label
{
  const c = new Case("ownlabel", { key: { mode: "master", hex: sha("gh5 master 2") }, origin: "https://swap.example.test", rootInstance: "swap", instanceOrigin: "https://{handle}.example.test" });
  await c.open();
  await c.clock(T0);
  await c.start();
  await c.create("swap", owner, { owned: true });
  await c.create("id", owner, { owned: true });
  await c.roots("swap");
  await c.close();
  const d = new Case("ownlabel-reserved", { key: { mode: "master", hex: sha("gh5 master 2") }, origin: "https://swap.example.test" });
  await d.open();
  await d.clock(T0);
  await d.create("swap", owner, { owned: true });
  await d.close();
}

// ------------------------------------------------------------------ 3. one-key mode: the host's own key claims what it creates (#160, #162)
{
  const shared = keyOf("one key");
  const c = new Case("onekey", { key: { mode: "one", hex: sha("gh5 one key") } });
  await c.open();
  await c.clock(T0);
  await c.create("one", owner, { needsClaim: true });
  await c.create("two", shared.toPublicKey().toString(), { needsClaim: true });
  await c.create("three", shared.toPublicKey().toString(), { needsClaim: true });
  await c.roots("two");
  await c.grants("three");
  await c.close();
}

// ------------------------------------------------------------------ 4. headers (headers.test.ts): one intake, the first event inside the load, an install
{
  const c = new Case("headers", { key: { mode: "master", hex: sha("gh5 master 3") }, defaults: { walletNetwork: "regtest" } });
  await c.open();
  await c.app("next-app", NEXT_APP);
  const appRoutes = [{ kind: "event", name: "chain", handler: "next.main.event" }, { kind: "event", name: "x", handler: "next.main.event" }];
  await c.image("chainy", { apps: ["../../apps/next-app"], appRoutes });
  await c.image("plain", { apps: ["../../apps/next-app"] });
  const chain = regtestChain(6);
  await c.clock(T0);
  await c.hostTip();
  await c.create("a", owner, { image: "chainy", owned: true });
  await c.create("b", owner, { image: "chainy", owned: true });
  await c.create("c", owner, { owned: true });
  await c.start();
  await c.clock(T0 + 1000);
  await c.takeHeaders(chain.slice(0, 4), 0);
  await c.hostTip();
  await c.findHeader(Buffer.from(sha256d(chain[2]!)).reverse().toString("hex"));
  await c.findHeader("00".repeat(32));
  await c.events("a", "chain");
  await c.clock(T0 + 2000);
  await c.takeHeaders(chain.slice(4, 5), 4);
  await c.takeHeaders(chain.slice(4, 5), 4);
  await c.events("a", "chain");
  await c.events("b", "chain");
  await c.events("c", "chain");
  // a create after the headers: told the chain inside its load; an event admitted right after it lands after
  await c.clock(T0 + 3000);
  await c.create("tok", owner, { image: "chainy", owned: true });
  await c.admitEvent("tok", "x", { kind: "deploy", n: 1 });
  await c.admitEvent("tok", "nope", { kind: "deploy", n: 2 });
  await c.events("tok", "", true);
  // an app taking `chain` installed into a running instance: the pointer event at once
  await c.clock(T0 + 4000);
  await c.create("d", owner, { image: "plain", owned: true });
  await c.events("d", "chain");
  await c.message("d", await signedRecord(ownerKey, c.signer.identity("d"), "POST", "/kernel/route", { op: "add", row: { kind: "event", name: "chain", handler: "next.main.event" } }, "d1"));
  await c.events("d", "chain");
  // a bad run: not taken, nothing sent
  await c.takeHeaders([new Uint8Array(80)], 9);
  await c.hostTip();
  // a restart over the same store and host.db: hydrated again (each told the chain it has already)
  await c.clock(T0 + 5000);
  await c.restart();
  await c.events("a", "chain");
  await c.takeHeaders(chain.slice(5, 6), 5);
  await c.events("a", "chain");
  await c.events("d", "chain");
  await c.close();
}

// ------------------------------------------------------------------ 5. an awaiting handler, a read, the halted chain stage (GH1's scenarios)
{
  const c = new Case("requests", { key: { mode: "master", hex: sha("gh5 master 4") } });
  await c.open();
  await c.app("next-app", NEXT_APP);
  await c.app("stage-chain", join(REPO, "host-go/fixtures/apps/stage-chain"), ["chain.wasm", join(REPO, "kernel-zig/test/call/chain.wasm")]);
  await c.image("app", {
    apps: ["../../apps/next-app", "../../apps/stage-chain"],
    appRoutes: [
      { kind: "request", path: "/ping", role: "user", handler: "next.main.handle" },
      { kind: "request", path: "/door1", role: "anyone", checks: ["chain.beef"], handler: "next.main.handle" },
    ],
  });
  await c.clock(T0);
  await c.create("a", owner, { image: "app", owned: true });
  const id = c.signer.identity("a");
  await c.clock(T0 + 1000);
  await c.message("a", plainRecord("/next/proven", new TextEncoder().encode("{}")));
  await c.message("a", plainRecord("/next/refused", new TextEncoder().encode("{}")));
  await c.message("a", await signedRecord(ownerKey, id, "POST", "/next/read/x", {}, "r1"));
  await c.message("a", await signedRecord(ownerKey, id, "POST", "/next/user", { hi: 1 }, "u1"));
  await c.message("a", await signedRecord(stranger, id, "POST", "/next/admin", { x: 2 }, "u2"));
  // an awaiting handler: committed `waiting`; another request emits the fact; the first answered
  await c.clock(T0 + 2000);
  await c.carryAsync("w", "a", await signedRecord(ownerKey, id, "POST", "/next/awaitname", {}, "w1"));
  await c.clock(T0 + 3000);
  await c.message("a", await signedRecord(ownerKey, id, "POST", "/ping", {}, "p1"));
  await c.carryWait("w");
  // the chain stage's stand-in: a record step that does not finish stops the instance at that entry
  await c.clock(T0 + 4000);
  await c.message("a", plainRecord("/door1", new TextEncoder().encode("BEEF-one")));
  await c.message("a", plainRecord("/door1", new TextEncoder().encode("FAIL-two")));
  await c.message("a", plainRecord("/door1", new TextEncoder().encode("BEEF-three")));
  await c.submitBeef("a", "/door1", new TextEncoder().encode("BEEF-four"));
  await c.message("a", await signedRecord(ownerKey, id, "POST", "/next/read/x", {}, "r2"));
  await c.logTip("a");
  await c.close();
}

// ------------------------------------------------------------------ 6. the chain app's round (first-cut.test.ts), when its worktrees are here
if (existsSync(join(CHAIN_DIR, "bin/chain.wasm")) && existsSync(join(OVERLAY_DIR, "bin/overlay.wasm"))) {
  const c = new Case("round", { key: { mode: "master", hex: sha("gh5 master 5") }, network: "regtest", defaults: { walletNetwork: "regtest" } });
  await c.open();
  await c.image("ov", { apps: [CHAIN_DIR, OVERLAY_DIR] });
  const internal = (d: string) => Buffer.from(d, "hex").reverse();
  const TARGET = 0x7fffffn << BigInt(8 * (0x20 - 3));
  const mine = (prev: Uint8Array, root: Uint8Array, time: number): Uint8Array => {
    const h = Buffer.alloc(80);
    h.writeInt32LE(1, 0); Buffer.from(prev).copy(h, 4); Buffer.from(root).copy(h, 36);
    h.writeUInt32LE(time, 68); h.writeUInt32LE(0x207fffff, 72);
    for (let nonce = 0; ; nonce++) { h.writeUInt32LE(nonce, 76); if (BigInt("0x" + Buffer.from(sha256d(h)).reverse().toString("hex")) <= TARGET) return new Uint8Array(h); }
  };
  const alice = new PrivateKey("3333", 16);
  const lock = () => new P2PKH().lock(alice.toPublicKey().toHash());
  const fund = new Transaction();
  fund.addInput({ sourceTXID: "72".repeat(32), sourceOutputIndex: 0, unlockingScript: UnlockingScript.fromHex("51"), sequence: 0xffffffff });
  for (let i = 0; i < 4; i++) fund.addOutput({ lockingScript: lock(), satoshis: 10_000 });
  const headers: Uint8Array[] = [new Uint8Array(REGTEST_GENESIS)];
  const mineAlone = (tx: Transaction) => {
    const height = headers.length;
    const cb = (height * 17 % 256).toString(16).padStart(2, "0").repeat(32);
    tx.merklePath = new MerklePath(height, [[{ offset: 0, hash: cb }, { offset: 1, hash: tx.id("hex"), txid: true }]]);
    headers.push(mine(sha256d(headers.at(-1)!), sha256d(Buffer.concat([internal(cb), internal(tx.id("hex"))])), 1_790_200_000 + height * 600));
  };
  const token = async (vout: number, n: number) => {
    const tx = new Transaction();
    tx.addInput({ sourceTransaction: fund, sourceOutputIndex: vout, unlockingScriptTemplate: new P2PKH().unlock(alice), sequence: 0xffffffff });
    tx.addOutput({ lockingScript: Script.fromBinary([0x07, ...Buffer.from("tm_demo"), 0x75, ...lock().toBinary()]), satoshis: 9_000 + n });
    await tx.sign();
    return tx;
  };
  const proofOf = (tx: Transaction) => ({ kind: "proof", subject: txCid(tx.id("hex")), txid: tx.id("hex"), path: Uint8Array.from(tx.merklePath!.toBinary()) });
  mineAlone(fund);
  await c.clock(T0);
  await c.create("ov", owner, { image: "ov", owned: true });
  await c.start();
  await c.takeHeaders(headers, 0);
  await c.clock(T0 + 1000);
  const t1 = await token(0, 1);
  await c.submitBeef("ov", "/overlay/submit", Uint8Array.from(t1.toBEEF()));
  await c.holdersOf(t1.id("hex"));
  await c.events("ov", "overlay/topic/tx/", true);
  const t2 = await token(0, 2);
  await c.message("ov", plainRecord("/overlay/submit", Uint8Array.from(t2.toBEEF()), "POST", { "content-type": "application/octet-stream" }));
  await c.clock(T0 + 2000);
  const t3 = await token(1, 3);
  await c.submitBeef("ov", "/overlay/sync", Uint8Array.from(t3.toBEEF()));
  const P = await token(3, 5);
  const C = new Transaction();
  C.addInput({ sourceTransaction: P, sourceOutputIndex: 0, unlockingScriptTemplate: new P2PKH().unlock(alice), sequence: 0xffffffff });
  C.addOutput({ lockingScript: Script.fromBinary([0x07, ...Buffer.from("tm_demo"), 0x75, ...lock().toBinary()]), satoshis: 8_000 });
  await C.sign();
  const pc = Uint8Array.from(C.toBEEF());
  await c.message("ov", plainRecord("/overlay/sync", pc, "POST", { "content-type": "application/octet-stream" }));
  await c.message("ov", plainRecord("/overlay/sync", pc, "POST", { "content-type": "application/octet-stream" }));
  await c.submitBeef("ov", "/overlay/sync", pc);
  // proofs: t1 mined at 2 (its header first) taken; t3 mined at 3, its proof before the header: early, kept, taken after it
  await c.clock(T0 + 3000);
  mineAlone(t1);
  await c.takeHeaders([headers[2]!], 2);
  await c.offerProof("ov", proofOf(t1));
  await c.holdersOf(t1.id("hex"));
  mineAlone(t3);
  await c.offerProof("ov", proofOf(t3));
  await c.holdersOf(t3.id("hex"));
  await c.takeHeaders([headers[3]!], 3);
  await c.holdersOf(t3.id("hex"));
  await c.offerProof("ov", { kind: "proof", subject: txCid(t3.id("hex")), txid: t3.id("hex"), path: new Uint8Array([1, 2, 3]) });
  // a rejection from the status service (its own key, role chain.status); the owner's own is refused
  await c.clock(T0 + 4000);
  const t4 = await token(2, 4);
  await c.submitBeef("ov", "/overlay/submit", Uint8Array.from(t4.toBEEF()));
  await c.holdersOf(t4.id("hex"));
  await c.restart();
  await c.holdersOf(t4.id("hex"));
  await c.holdersOf(t1.id("hex"));
  await c.statusRequest("ov", { kind: "status", txid: t4.id("hex"), txStatus: "REJECTED", extraInfo: "a test" });
  await c.events("ov", `chain/tx/${t4.id("hex")}`);
  await c.message("ov", await signedRecord(ownerKey, c.signer.identity("ov"), "POST", "/chain/rejected", { txid: t4.id("hex"), txStatus: "REJECTED" }, "rj"));
  await c.statusRequest("nobody", { kind: "status" });
  await c.events("ov", "", true);
  await c.close();
} else console.log(`round: skipped (no chain app at ${CHAIN_DIR} or no overlay at ${OVERLAY_DIR})`);

// ------------------------------------------------------------------ 7. GHW: the libp2p and sync wiring over stand-ins (case p2p)
// The overlay's facts with a node: each admitted fact published once per topic, a failed publish holding the number;
// the load's membership folds and declares by the host's setting (unset / on / off); the membership events
// redeclaring; inbound gossip to the sync; a beat to the sync and host.db; the overlay's own reads; the catch-up
// after a NULL number at a restart; the known peers asked at a load; a stop leaving the node.
if (existsSync(join(CHAIN_DIR, "bin/chain.wasm")) && existsSync(join(OVERLAY_DIR, "bin/overlay.wasm"))) {
  const c = new Case("p2p", { key: { mode: "master", hex: sha("gh5 master 6") }, network: "regtest", defaults: { walletNetwork: "regtest" }, p2p: true });
  await c.open();
  await c.image("ov", { apps: [CHAIN_DIR, OVERLAY_DIR] });
  const internal = (d: string) => Buffer.from(d, "hex").reverse();
  const TARGET = 0x7fffffn << BigInt(8 * (0x20 - 3));
  const mine = (prev: Uint8Array, root: Uint8Array, time: number): Uint8Array => {
    const h = Buffer.alloc(80);
    h.writeInt32LE(1, 0); Buffer.from(prev).copy(h, 4); Buffer.from(root).copy(h, 36);
    h.writeUInt32LE(time, 68); h.writeUInt32LE(0x207fffff, 72);
    for (let nonce = 0; ; nonce++) { h.writeUInt32LE(nonce, 76); if (BigInt("0x" + Buffer.from(sha256d(h)).reverse().toString("hex")) <= TARGET) return new Uint8Array(h); }
  };
  const alice = new PrivateKey("4444", 16);
  const lock = () => new P2PKH().lock(alice.toPublicKey().toHash());
  const fund = new Transaction();
  fund.addInput({ sourceTXID: "73".repeat(32), sourceOutputIndex: 0, unlockingScript: UnlockingScript.fromHex("51"), sequence: 0xffffffff });
  for (let i = 0; i < 4; i++) fund.addOutput({ lockingScript: lock(), satoshis: 10_000 });
  const headers: Uint8Array[] = [new Uint8Array(REGTEST_GENESIS)];
  {
    const cb = "11".repeat(32);
    fund.merklePath = new MerklePath(1, [[{ offset: 0, hash: cb }, { offset: 1, hash: fund.id("hex"), txid: true }]]);
    headers.push(mine(sha256d(headers[0]!), sha256d(Buffer.concat([internal(cb), internal(fund.id("hex"))])), 1_790_300_600));
  }
  const token = async (vout: number, n: number) => {
    const tx = new Transaction();
    tx.addInput({ sourceTransaction: fund, sourceOutputIndex: vout, unlockingScriptTemplate: new P2PKH().unlock(alice), sequence: 0xffffffff });
    tx.addOutput({ lockingScript: Script.fromBinary([0x07, ...Buffer.from("tm_demo"), 0x75, ...lock().toBinary()]), satoshis: 9_000 + n });
    await tx.sign();
    return tx;
  };
  const peerA = "12D3KooWGzBfpL7HDQ5MuFgjSCLtpjrTK5Qe4B7WS7fyHHTLDsfh", peerB = "12D3KooWRBy97UB99e3J6hiPesre1MZeuNQvfan4gBziswrRJsNK";
  await c.clock(T0);
  await c.create("ov", owner, { image: "ov", owned: true });
  await c.create("on1", owner, { owned: true, libp2p: true });
  await c.create("off1", owner, { image: "ov", owned: true, libp2p: false });
  await c.create("plain", owner, { owned: true });
  await c.start();
  await c.takeHeaders(headers, 0);
  await c.clock(T0 + 1000);
  const t1 = await token(0, 1);
  await c.submitBeef("ov", "/overlay/submit", Uint8Array.from(t1.toBEEF()));
  await c.events("ov", "overlay/topic/tx/", true);
  await c.failPublish("tm_demo");
  const t2 = await token(1, 2);
  await c.submitBeef("ov", "/overlay/submit", Uint8Array.from(t2.toBEEF()));
  const t3 = await token(2, 3);
  await c.submitBeef("ov", "/overlay/submit", Uint8Array.from(t3.toBEEF()));
  await c.submitBeef("off1", "/overlay/submit", Uint8Array.from(t1.toBEEF()));
  await c.clock(T0 + 2000);
  await c.inbound("ov", "tm_demo", peerA, admitBody("ab".repeat(32), "tm_demo", { outputsToAdmit: [0], coinsToRetain: [] }));
  await c.inbound("ov", "tm_other", peerA, admitBody("ab".repeat(32), "tm_other", { outputsToAdmit: [0], coinsToRetain: [] }));
  await c.inbound("ov", "tm_demo", peerA, new Uint8Array([1, 2, 3]));
  await c.inbound("off1", "tm_demo", peerA, admitBody("ab".repeat(32), "tm_demo", { outputsToAdmit: [0], coinsToRetain: [] }));
  await c.beat("ov", "tm_demo-live", peerA, "02" + "aa".repeat(32), T0 + 1500, new Uint8Array([9, 9]));
  await c.beat("ov", "tm_none-live", peerB, "02" + "bb".repeat(32), T0 + 1500, new Uint8Array([8]));
  await c.topicPeers("ov", "tm_demo");
  await c.signBeat("ov", new TextEncoder().encode("a beat's preimage"));
  await c.overlayRead("ov", "overlay", "anchors", { topic: "tm_demo", heights: "1,2" });
  await c.overlayRead("ov", "overlay", "admitted", { topic: "tm_demo", fromHeight: "0", toHeight: "5" });
  await c.overlayRead("ov", "overlay", "holds", { txid: t1.id("hex") });
  await c.overlayRead("ov", "overlay", "nope", { topic: "a b&c" });
  // a restart: the number NULL (never announced), a peer known and one gone: the catch-up publishes every admitted fact
  await c.clock(T0 + 3000);
  await c.seenPeer("ov", "tm_demo", "gone-peer", ["/ip4/127.0.0.1/tcp/9/p2p/gone-peer"]);
  await c.announcedNull("ov");
  await c.restart();
  await c.clock(T0 + 4000);
  await c.stopInstance("ov");
  await c.stopInstance("on1");
  await c.close();
} else console.log(`p2p: skipped (no chain app at ${CHAIN_DIR} or no overlay at ${OVERLAY_DIR})`);

void CID;

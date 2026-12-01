// The Go host behind skein's own reference tests (plan-go-host-g3-g5.md D "GH11", G4, G3). Loaded in place of
// src/host/testhost.ts by use-go-host.ts (a resolve hook: nothing under src/ is edited), it exports everything
// testhost.ts exports. `testHost(t, o)` gives, per call in order, the host SKEIN_TEST_HOSTS names (go | node, comma-
// separated; past the list's end its last; unset: go; a `reuse` restart keeps the kind of the home it reuses, and a reuse
// of a home the test made itself takes the next place, its keys the home's own key file):
//
//   node — testhost.ts's own testHost, unchanged (the Node host in this process);
//   go-pebble — the same Go host with its store on the Pebble engine (host.env SKEIN_STORE_PEBBLE=<home>/store.pebble);
//          a read of the instance's store (the TS reader: Node's SQLite layout only) refused by name there;
//   go   — $SKEIN_GO_HOST_BIN `run` on a fresh home (or the reused one), host.env written from `o`, SKEIN_TEST_CONTROL=on;
//          `router` a GoRouter: each Router member the tests use is a request on the wire, an I.19 op on host.sock
//          (i19.ts), or a read of the home's files (store.sqlite read only, host.db through the TS HostDb) — the table in
//          build-GH11.md. A member not in the table throws "not mapped: <name>", never a quiet stand-in.

import { spawn, type ChildProcess } from "node:child_process";
import { existsSync, readFileSync, statSync } from "node:fs";
import * as fs from "node:fs/promises";
import { request as httpRequest } from "node:http";
import { createServer } from "node:net";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { PrivateKey } from "@bsv/sdk";
import * as dagCbor from "@ipld/dag-cbor";
import * as dagJson from "@ipld/dag-json";
import { CID } from "multiformats/cid";
import * as real from "../../src/host/testhost.ts";
import { requestPayload, signRequest } from "../../src/client/raw.ts";
import { planInstallApp } from "../../src/client/admin.ts";
import { ephemeralWallet } from "../../src/wallet.ts";
import { WASM_DIR, wasmDirObjects } from "../../src/host/boot.ts";
import { DoorAnswered } from "../../src/host/door-answer.ts";
import { idOf, type Delivered } from "../../src/host/events.ts";
import { HostDb, pathOnly } from "../../src/host/instances.ts";
import { instanceView, readApp } from "../../src/host/install.ts";
import { beaconsOf, LOOPBACK_LISTEN, type Beacon } from "../../src/host/p2p.ts";
import { Signer } from "../../src/host/signer.ts";
import { openStoreFile } from "../../src/host/stores.ts";
import { storeSpec, type EventsQuery } from "../../src/runtime/index-store.ts";
import { headTree } from "../../src/runtime/heads.ts";
import type { Answer } from "../../src/host/kernel.ts";
import { testOp, testOpSync } from "./control-client.ts";
import type { Frame, OpName, Ops } from "./i19.ts";

export { DEFAULT_IMAGE_DIR, NEXT_APP, imageTree, until, bodyOf } from "../../src/host/testhost.ts";

type Options = NonNullable<Parameters<typeof real.testHost>[1]>;
type TestHost = Awaited<ReturnType<typeof real.testHost>>;
type T = Parameters<typeof real.testHost>[0];
export type HostKind = "go" | "go-pebble" | "node";

// ---------------------------------------------------------------- which host, per call

/** SKEIN_TEST_HOSTS: the kinds, in testHost() call order. */
export function hostKinds(env: string | undefined = process.env.SKEIN_TEST_HOSTS): HostKind[] {
  const kinds = (env ?? "go").split(",").map((s) => s.trim()).filter(Boolean);
  if (!kinds.length) return ["go"];
  for (const k of kinds) if (k !== "go" && k !== "go-pebble" && k !== "node") throw new Error(`SKEIN_TEST_HOSTS: go | go-pebble | node, comma-separated, not ${JSON.stringify(k)}`);
  return kinds as HostKind[];
}
// The places are counted PER TEST (G3-INT): the n-th testHost() of a test (its test context `t`) is the n-th kind, in
// every test of the run — `go,node` makes every test's host 1 Go and host 2 Node, whatever the tests before it made.
// (GH11 counted across the whole process, so a mixed run's direction depended on how many hosts earlier tests made:
// build-G4.md "The sync-instances smoke".)
let perTest = new WeakMap<object, { n: number; hosts: Array<{ kind: HostKind; h: TestHost }> }>();
const kindOfHome = new Map<string, HostKind>();
/** The adapter's own tests: the next testHost() of any test takes SKEIN_TEST_HOSTS's first place again. */
export function resetHostOrder(): void { perTest = new WeakMap(); }
/**
 * The kind of the next testHost() call of test `t`: a `reuse` of a home a testHost() of this process made takes that
 * home's kind and no place in the list; a reuse of a home the test made itself (testhost.ts takes any home) takes the
 * next place, as a fresh host does.
 */
function nextKind(t: T, o: Options): HostKind {
  if (o.reuse) {
    const k = kindOfHome.get(o.reuse.home);
    if (k) return k;
  }
  const kinds = hostKinds();
  return kinds[Math.min(testOf(t).n++, kinds.length - 1)]!;
}
function testOf(t: T) {
  let s = perTest.get(t);
  if (!s) {
    perTest.set(t, (s = { n: 0, hosts: [] }));
    // SKEIN_TEST_DUMP=<dir>: at the test's end, before any host of it stops (the first `after` registered runs
    // first), each live host's instances' state written to <dir> — evidence only (G3: the two hosts' final states
    // compared); nothing is asserted here and no test reads it.
    const dir = process.env.SKEIN_TEST_DUMP;
    if (dir) t.after(() => dumpHosts(dir, (t as { name?: string }).name ?? "test", s!.hosts));
  }
  return s;
}

/** A host with instances: the Node host or the Go host, as SKEIN_TEST_HOSTS says (testhost.ts testHost's contract). */
export async function testHost(t: T, o: Options = {}): Promise<TestHost> {
  const kind = nextKind(t, o);
  const rec = testOf(t);
  const h = kind === "node" ? await real.testHost(t, o) : await goHost(t, o, kind === "go-pebble");
  kindOfHome.set(h.home, kind);
  const place = o.reuse ? rec.hosts.findIndex((x) => x.h.home === h.home) : -1;
  if (place >= 0) rec.hosts[place] = { kind, h }; else rec.hosts.push({ kind, h });
  // Which host of the test is which kind, in the run's output (node:test prints a diagnostic under the test).
  (t as { diagnostic?(m: string): void }).diagnostic?.(`testHost ${place >= 0 ? `${place + 1} (restarted over its home)` : rec.hosts.length}: ${kind}${kind === "node" ? "" : ` (${h.home})`}`);
  return h;
}

/** A tree read out of the store as JSON for the dump: each dag-cbor block's links expanded (raw blocks as hex), bounded. */
async function expand(st: Store, cid: CID, depth: number): Promise<unknown> {
  if (depth > 12) return { "/": cid.toString() };
  let v: unknown;
  try { v = await st.get(cid as never); } catch { return { "/": cid.toString(), missing: true }; }
  const walk = async (x: unknown): Promise<unknown> => {
    const c = CID.asCID(x);
    if (c) return { "/": c.toString(), v: await expand(st, c, depth + 1) };
    if (x instanceof Uint8Array) return { bytes: Buffer.from(x).toString("hex") };
    if (Array.isArray(x)) return Promise.all(x.map(walk));
    if (x && typeof x === "object") { const o: Record<string, unknown> = {}; for (const [k, y] of Object.entries(x)) o[k] = await walk(y); return o; }
    return typeof x === "bigint" ? String(x) : x;
  };
  return walk(v);
}

/** SKEIN_TEST_DUMP: each live host's instances — every event (name, record) over the wire and the named heads' trees. */
async function dumpHosts(dir: string, test: string, hosts: Array<{ kind: HostKind; h: TestHost }>): Promise<void> {
  const out: unknown[] = [];
  for (const [i, { kind, h }] of hosts.entries()) {
    const one: Record<string, unknown> = { host: i + 1, kind, instances: {}, lines: [...h.lines] };
    try {
      // A Go host's recorded requests (its own outbound: the sync's, p2p-fetch's) not yet drained by a test's tap.
      if (kind !== "node") one.frames = await (h.router as unknown as GoRouter).op("frames", {}).catch((e: Error) => `frames: ${e.message}`);
      for (const row of h.db.list()) {
        const events = await fetch(`${h.base}/@${row.handle}/events/`, { headers: { accept: "application/json" } });
        if (events.status !== 200) throw new Error(`events of ${row.handle}: ${events.status}`);
        const rows = dagJson.decode(new Uint8Array(await events.arrayBuffer())) as Array<{ event: string; record: unknown }>;
        const heads: Record<string, string | null> = {};
        const trees: Record<string, unknown> = {};
        if (!row.store.startsWith("pebble:")) {
          const st = openStoreFile(storeSpec(row), { readOnly: true });
          try {
            for (const name of ["chain/state", "1color/state", "overlay/state"]) {
              const tree = await headTree(st as never, name);
              heads[name] = tree?.toString() ?? null;
              if (tree) trees[name] = await expand(st, tree, 0);
            }
          } finally { await st.close(); }
        }
        (one.instances as Record<string, unknown>)[row.handle] = {
          heads, trees,
          events: rows.map((d) => ({ event: d.event, record: JSON.parse(new TextDecoder().decode(dagJson.encode(d.record))) })).sort((a, b) => a.event < b.event ? -1 : a.event > b.event ? 1 : 0),
        };
      }
    } catch (e) { one.error = (e as Error).message; }
    out.push(one);
  }
  await fs.mkdir(dir, { recursive: true });
  await fs.writeFile(join(dir, `${test.replace(/[^A-Za-z0-9-]+/g, "_").slice(0, 80)}.${Date.now()}.json`), JSON.stringify({ test, kinds: process.env.SKEIN_TEST_HOSTS, hosts: out }, null, 1));
}

// ---------------------------------------------------------------- strictness

const PASS = new Set<string | symbol>(["then", "toJSON", "constructor", "asymmetricMatch", "$$typeof", "nodeType", "tagName"]);
/** `target`, where reading or setting a member it lacks throws "not mapped: <name>.<member>". */
function strict<O extends object>(target: O, name: string): O {
  return new Proxy(target, {
    get(o, p, r) {
      if (typeof p === "symbol" || p in o || PASS.has(p)) return Reflect.get(o, p, r);
      throw new Error(`not mapped: ${name}.${p} (gotesthost.ts: the Go host's adapter has no stand-in for it; build-GH11.md reach table)`);
    },
    set(o, p, v, r) {
      if (typeof p === "symbol" || p in o) return Reflect.set(o, p, v, r);
      throw new Error(`not mapped: setting ${name}.${String(p)} (gotesthost.ts)`);
    },
  });
}

const b64 = (b: Uint8Array) => Buffer.from(b).toString("base64");
const unb64 = (s: string) => new Uint8Array(Buffer.from(s, "base64"));

// ---------------------------------------------------------------- host.env from the options

/** The options testhost.ts takes that the Go host has no setting for: refused by name (each line: why). */
const UNMAPPED: Partial<Record<keyof Options, string>> = {
  now: "the clock entries are stamped with: the Go host takes its clock in code only (g1.Config.Now), no setting",
  arcFetch: "a fetch function for the broadcaster: no setting carries a function",
  arcRetry: "the broadcaster's retry bounds: no setting in Node's names",
  teranode: "the embedded header source (Teranode block topic) is not in the Go host (plan-go-host-g3-g5.md [D]: remote first)",
  rocks: "RocksDB: the Go host refuses SKEIN_STORE_ROCKSDB (build-G1; its engines are SQLite and Pebble)",
};

/** host.env's lines for a Go test host (Node's setting names, cli.ts / p2p.ts / g1.FromVars). */
export function hostEnvOf(o: Options, port: number, oneKeyFile?: string, pebbleDir?: string): string[] {
  for (const k of Object.keys(UNMAPPED) as Array<keyof Options>) if (o[k] !== undefined && o[k] !== false) throw new Error(`not mapped: testHost option ${k} — ${UNMAPPED[k]}`);
  const lines: string[] = [];
  const d = o.genesis?.defaults ?? {};
  for (const k of Object.keys(d)) if (k !== "walletNetwork") throw new Error(`not mapped: testHost option genesis.defaults.${k} — the Go host writes a genesis's defaults from SKEIN_NETWORK only (walletNetwork)`);
  if (o.network && d.walletNetwork && d.walletNetwork !== o.network) throw new Error(`not mapped: genesis.defaults.walletNetwork ${d.walletNetwork} beside network ${o.network} — one setting (SKEIN_NETWORK) gives both`);
  const network = o.network ?? d.walletNetwork;
  if (network) lines.push(`SKEIN_NETWORK=${network}`);
  lines.push(`SKEIN_IDLE_MS=${o.idleMs ?? 0}`, `SKEIN_ROUTER_PORT=${port}`, "SKEIN_ROUTER_BIND=127.0.0.1", "SKEIN_TEST_CONTROL=on");
  if (oneKeyFile) lines.push(`SKEIN_KEY_FILE=${oneKeyFile}`); // absolute: the Go host reads it from its working directory
  if (pebbleDir) lines.push(`SKEIN_STORE_PEBBLE=${pebbleDir}`); // the Go host's second engine (compose StoreSpec)
  // libp2p: testhost.ts makes a libp2p host only when `libp2p` is given (no peer keys otherwise: `router.p2p`
  // undefined) — the Go host's SKEIN_LIBP2P=off. Given: loopback only as testhost.ts's router (LOOPBACK_LISTEN; no
  // bootstrap, DHT, UPnP or mDNS).
  if (!o.libp2p) lines.push("SKEIN_LIBP2P=off");
  lines.push(`SKEIN_LIBP2P_LISTEN=${LOOPBACK_LISTEN.join(",")}`, "SKEIN_LIBP2P_BOOTSTRAP=off", "SKEIN_LIBP2P_DHT=off", "SKEIN_LIBP2P_UPNP=off", "SKEIN_LIBP2P_MDNS=off");
  if (o.arc) {
    lines.push(`SKEIN_ARC_URL=${o.arc.url}`, `SKEIN_ARC_TOKEN=${o.arc.token}`);
    if (o.arc.events) lines.push(`SKEIN_ARC_EVENTS_URL=${o.arc.events}`);
    if (o.arc.callbackUrl) lines.push(`SKEIN_ARC_CALLBACK_URL=${o.arc.callbackUrl}`);
  } else {
    // testhost.ts gives its Router a broadcaster only with `arc`; the Go host's default is the network's Arcade (on
    // main — a test host with no `network` — the real https://arcade.1sat.app). Off, as Node's test host: nothing
    // leaves loopback.
    lines.push("SKEIN_ARC_URL=off");
  }
  if (o.headersUrl) lines.push(`SKEIN_HEADERS_URL=${o.headersUrl}`);
  return lines;
}

async function freePort(): Promise<number> {
  const s = createServer();
  await new Promise<void>((r, j) => { s.once("error", j); s.listen(0, "127.0.0.1", () => r()); });
  const port = (s.address() as { port: number }).port;
  await new Promise<void>((r) => s.close(() => r()));
  return port;
}

/** The child's environment: ours without any SKEIN_* (host.env is the host's settings), SKEIN_HOME the home. */
function childEnv(home: string): NodeJS.ProcessEnv {
  const env: NodeJS.ProcessEnv = {};
  for (const [k, v] of Object.entries(process.env)) if (!k.startsWith("SKEIN_") || k === "SKEIN_KERNEL_WASM") env[k] = v;
  env.SKEIN_HOME = home;
  return env;
}

/** The Go executable: SKEIN_GO_HOST_BIN. */
export function goHostBin(): string {
  const bin = process.env.SKEIN_GO_HOST_BIN;
  if (!bin) throw new Error("SKEIN_GO_HOST_BIN: the Go host's executable (host-go/scripts/build.sh → host-go/bin/skein-host-<os>-<arch>)");
  return resolve(bin);
}

/** The Go processes per home (a restart's second over the first's home): stopped before the home is removed. */
const live = new Map<string, Set<GoRouter>>();

// ---------------------------------------------------------------- the Go host

async function goHost(t: T, o: Options, pebble: boolean): Promise<TestHost> {
  const bin = goHostBin();
  const home = o.reuse?.home ?? await fs.mkdtemp(join(tmpdir(), "skein-gohost-"));
  if (!o.reuse) t.after(async () => { for (const r of [...live.get(home) ?? []]) await r.stop(); await fs.rm(home, { recursive: true, force: true }); });
  // Keys: one-key (libp2p "one-key") — host.key, every instance's key; else master.key, each instance's key derived (signer.ts).
  // A reuse takes the home's own key file: the first host's, or — a home the test made itself — the one the test wrote
  // there (host.key → one-key mode, else master.key). The Go host takes an instance's key from that file only, so the
  // test's `reuse.keyOf(handle)` must be the host's key for the handle: checked when an instance is made (keyCheck).
  const oneKeyFile = join(home, "host.key"), masterFile = join(home, "master.key");
  if (!o.reuse) await fs.writeFile(o.libp2p === "one-key" ? oneKeyFile : masterFile, `${PrivateKey.fromRandom().toHex().padStart(64, "0")}\n`, { mode: 0o600 });
  const oneKey = existsSync(oneKeyFile);
  if (!oneKey && !existsSync(masterFile)) throw new Error(`not mapped: reuse of ${home} with no host.key or master.key in it — the Go host takes its instances' keys from the home's key file (host.key: one key for every instance; master.key: a key derived per instance), not from reuse.keyOf`);
  const hostKey = PrivateKey.fromHex(readFileSync(oneKey ? oneKeyFile : masterFile, "utf8").trim());
  const signer = oneKey ? Signer.oneKey(hostKey) : new Signer(hostKey);
  const keyOf = (h: string) => (o.reuse ? o.reuse.keyOf(h) : signer.instanceKey(h));
  const keyCheck = (handle: string) => {
    if (o.reuse && o.reuse.keyOf(handle).toHex() !== signer.instanceKey(handle).toHex()) throw new Error(`not mapped: reuse.keyOf(${JSON.stringify(handle)}) is not the Go host's key for ${handle} (${oneKey ? "host.key: one key for every instance" : "master.key: the key derived for the handle"}) — the Go host takes an instance's key from its home's key file only`);
  };
  const ownerKey = o.ownerKey ?? PrivateKey.fromRandom();
  const owner = ephemeralWallet(ownerKey), ownerId = ownerKey.toPublicKey().toString();
  const port = await freePort();
  await fs.writeFile(join(home, "host.env"), hostEnvOf(o, port, oneKey ? oneKeyFile : undefined, pebble ? join(home, "store.pebble") : undefined).join("\n") + "\n");
  const lines: string[] = [];
  const router = new GoRouter(bin, home, port, lines, !!o.libp2p);
  router.keyCheck = keyCheck;
  let set = live.get(home);
  if (!set) live.set(home, (set = new Set()));
  set.add(router);
  t.after(async () => { await router.stop(); set.delete(router); });
  await router.launch();
  const db = new HostDb(join(home, "host.db"));
  router.db = db;
  t.after(() => db.close());
  const base = `http://127.0.0.1:${port}`;
  const proxied = strict(router, "router");
  const h = {
    home, db, router: proxied, base, owner, ownerKey, ownerId, lines, keyOf,
    /** testhost.ts `instance`: born owned by the owner from the image directory (op create with owner). Its identity. */
    async instance(handle: string, dir = real.DEFAULT_IMAGE_DIR) {
      keyCheck(handle);
      return (await router.op("create", { handle, dir: resolve(dir), owner: ownerId })).identity;
    },
    /** testhost.ts `image`: unowned, its claim row from anyone (op create). The Go answer is {identity} (Node's is the boot result). */
    async image(handle: string, dir = real.DEFAULT_IMAGE_DIR) {
      keyCheck(handle);
      return await router.op("create", { handle, dir: resolve(dir) });
    },
    /** testhost.ts `request`: signed by `key` (default the owner's), handed in (messageLocal → op local). */
    async request(handle: string, method: string, path: string, body?: unknown, key: PrivateKey = ownerKey) {
      const id = db.get(handle)?.identity ?? (await router.hydrate(handle)).identity;
      const r = await signRequest(ephemeralWallet(key), { recipient: id, payload: requestPayload(method, path, body) });
      return await router.messageLocal(handle, r);
    },
    /** testhost.ts `install`: planned over the store (read only), each request signed by the owner and handed in. */
    async install(handle: string, dir: string, config?: Record<string, unknown>) {
      await router.hydrate(handle);
      const st = openStoreFile(readable(storeSpec(db.get(handle)!)), { readOnly: true });
      let plan;
      try { plan = await planInstallApp(await readApp(dir), await instanceView(st as never), { config, modules: wasmDirObjects(WASM_DIR) }); } finally { st.close(); }
      for (const r of plan.requests) await h.request(handle, "POST", r.path, r.body);
      await router.settled();
      return plan;
    },
    origin: (handle: string) => router.originOf(handle),
    storeSize(handle: string) { const p = db.get(handle)!.store; return statSync(p).size + (existsSync(`${p}-wal`) ? statSync(`${p}-wal`).size : 0); },
    async entries(handle: string) { const k = (await router.hydrate(handle)).kernel; return (await k.store.get((await k.store.log.tip())!) as unknown as { n: number }).n + 1; },
  };
  return strict(h, "testHost()") as unknown as TestHost;
}

type Store = ReturnType<typeof openStoreFile>;

/** A store spec the TS reader can open beside the running host; a Pebble set refused by name (no TS reader of Pebble; the Go host holds its lock). */
function readable(spec: string): string {
  if (spec.startsWith("pebble:")) throw new Error(`not mapped: a read of the instance's store ${spec} — the TS reader (stores.ts openStoreFile) reads Node's SQLite layout only, and the running Go host holds Pebble's lock (plan-go-host-g3-g5.md G5(d): a Pebble run passes every check that is not a file read)`);
  return spec;
}
type Publish = (handle: string, topic: string, body: Uint8Array) => Promise<unknown>;

/** The Router as the tests use it, over the Go process (each member: the wire, an I.19 op, or a file read). */
export class GoRouter {
  readonly bin: string;
  readonly home: string;
  readonly port: number;
  readonly sock: string;
  readonly lines: string[];
  db?: HostDb;
  child?: ChildProcess;
  exited?: Promise<void>;
  stderr: string[] = [];
  stores = new Map<string, Store>();
  /** Work started by a member the tests do not await (a catch-up's publishes, a reconnect): `settled` waits on it. */
  pending = new Set<Promise<unknown>>();
  /** A stand-in p2p set by a test (first-cut:179); `undefined` after the test unsets it. */
  p2pSet?: { publish: Publish };
  p2pOwn?: GoP2P;
  syncOwn?: GoSync;
  readonly libp2p: boolean;
  readonly events: { read(handle: string, q: EventsQuery): Promise<Delivered[]> };
  readonly loaded: { get(handle: string): { handle: string } | undefined; has(handle: string): boolean };
  readonly sessions: { forget(handle: string): void };
  /** Router.o: `imagesDir` only (router.ts:179) — set by a test after the launch (next-token.ts:144); createInstance resolves a named image under it. */
  readonly o: { imagesDir?: string };
  /** goHost's check that a reuse's keyOf(handle) is the Go host's key for the handle (an instance being made). */
  keyCheck: (handle: string) => void = () => {};

  constructor(bin: string, home: string, port: number, lines: string[], libp2p: boolean) {
    this.bin = bin; this.home = home; this.port = port; this.lines = lines; this.libp2p = libp2p;
    this.sock = join(home, "host.sock");
    this.events = strict({ read: (handle: string, q: EventsQuery) => this.readEvents(handle, q) }, "router.events");
    this.loaded = strict({
      get: (handle: string) => (this.db?.get(handle) ? { handle } : undefined),
      has: (handle: string) => !!this.db?.get(handle),
    }, "router.loaded");
    this.sessions = strict({ forget: (handle: string) => { this.opSync("forget-sessions", { handle }); } }, "router.sessions");
    this.o = strict({ imagesDir: undefined as string | undefined }, "router.o");
  }

  // ---- the process

  /** `skein-host run` on the home; resolves once host.sock is there and GET /.well-known/skein-host answers 200. */
  async launch(): Promise<void> {
    const child = spawn(this.bin, ["run"], { env: childEnv(this.home), stdio: ["ignore", "pipe", "pipe"] });
    this.child = child;
    let code: number | null | undefined, signal: NodeJS.Signals | null | undefined;
    this.exited = new Promise((r) => {
      child.once("exit", (c, s) => { code = c; signal = s; r(); });
      child.once("error", (e) => { this.stderr.push(`spawn ${this.bin}: ${e.message}`); code = -1; r(); });
    });
    const take = (into: string[], tag: string) => {
      let buf = "";
      return (d: Buffer) => {
        buf += d.toString("utf8");
        for (let i = buf.indexOf("\n"); i >= 0; i = buf.indexOf("\n")) {
          const l = buf.slice(0, i); buf = buf.slice(i + 1);
          into.push(l);
          if (process.env.VERBOSE) console.log(`${tag}${l}`);
        }
      };
    };
    child.stdout!.on("data", take(this.lines, ""));
    child.stderr!.on("data", take(this.stderr, "[skein-host stderr] "));
    const base = `http://127.0.0.1:${this.port}`;
    for (const end = Date.now() + 60_000; ;) {
      if (code !== undefined || signal !== undefined) throw new Error(`skein-host run exited (${code ?? signal}) before it answered:\n${[...this.lines, ...this.stderr].slice(-20).join("\n")}`);
      if (existsSync(this.sock)) {
        const ok = await fetch(`${base}/.well-known/skein-host`).then((r) => r.status === 200, () => false);
        if (ok) return;
      }
      if (Date.now() > end) { await this.stop(); throw new Error(`skein-host run: no answer in 60 s on ${base} and ${this.sock}`); }
      await new Promise((r) => setTimeout(r, 50));
    }
  }

  /** The process stopped (SIGTERM; SIGKILL after 60 s), the read-only stores closed. Again: nothing. */
  async stop(): Promise<void> {
    for (const s of this.stores.values()) s.close();
    this.stores.clear();
    const c = this.child;
    if (!c || c.exitCode !== null || c.signalCode !== null) { await this.exited; return; }
    c.kill("SIGTERM");
    const killer = setTimeout(() => c.kill("SIGKILL"), 60_000);
    await this.exited;
    clearTimeout(killer);
  }

  op<K extends OpName>(op: K, fields: Ops[K]["in"]): Promise<Ops[K]["out"]> { return testOp(this.sock, op, fields); }
  opSync<K extends OpName>(op: K, fields: Ops[K]["in"]): Ops[K]["out"] { return testOpSync(this.sock, op, fields); }
  /** Track work a test does not await, for `settled`. */
  track<P extends Promise<unknown>>(p: P): P { this.pending.add(p); void p.catch((e) => { this.failed.push(e); }).finally(() => this.pending.delete(p)); return p; }
  /** What the adapter's own untracked work threw (an op the Go host lacks, its refusal): `settled` throws it, never swallows it. */
  failed: unknown[] = [];

  // ---- the members (build-GH11.md reach table)

  /**
   * Router.start: Node's start hydrates every enabled row (router.ts start: `for (const row of db.list("enabled"))
   * hydrate`), so an instance created after the launch is LOADED — its first declare made — before start resolves.
   * The Go host's `run` hydrated only the rows there at launch: each enabled row → op hydrate, in host.db's order,
   * then op settled (the loads' membership chains, their declares). (GH11 had this a no-op; http-direct found it: a
   * node declared by the test before the instance's load was dropped by the load's own declare.)
   */
  async start(): Promise<void> {
    for (const row of this.db!.list("enabled")) await this.op("hydrate", { handle: row.handle });
    await this.op("settled", {});
  }

  /**
   * Router.createInstance (router.ts:1294-1333) → op create, then op hydrate. Options `image` (the default image, or
   * `<o.imagesDir>/<image>`: op create resolves it as the Go host's images.Named(default, <imagesDir>)(<image>), the
   * resolver CreateInstance uses), `owned` (the owner sent: born owned; else unowned, its claim row from anyone),
   * `topics`, `libp2p`; any other option refused by name. NOT exercised (op create is DB.Add + BootRow, not
   * Host.CreateInstance): the row born enabled (no disabled → enabled), the "created … from the" line, create.go's
   * checks (handle, reserved, owner key, domain, a store already there).
   */
  async createInstance(handle: string, owner: string, o: { image?: string; owned?: boolean; topics?: string[]; libp2p?: boolean } & Record<string, unknown> = {}): Promise<{ handle: string; identity: string; url: string }> {
    for (const k of Object.keys(o)) if (!["image", "owned", "topics", "libp2p"].includes(k)) throw new Error(`not mapped: router.createInstance option ${k} — op create has no field for it (gotesthost.ts)`);
    this.keyCheck(handle);
    let dir = real.DEFAULT_IMAGE_DIR;
    if (o.image !== undefined && o.image !== "default") {
      if (!this.o.imagesDir) throw new Error(`image ${JSON.stringify(o.image)}: this host has the default image`);
      dir = join(this.o.imagesDir, o.image);
    }
    const { identity } = await this.op("create", { handle, dir, ...(o.owned ? { owner } : {}), ...(o.topics ? { topics: o.topics } : {}), ...(o.libp2p !== undefined ? { libp2p: o.libp2p ? "on" as const : "off" as const } : {}) });
    await this.op("hydrate", { handle });
    return { handle, identity, url: this.originOf(handle) };
  }

  /**
   * Router.startInstance (router.ts:1348-1357; Go Host.StartInstance create.go:289-310): the topics checked as
   * router.ts topicsArg, host.db's topics (when given) and status `enabled` through the TS HostDb over the Go host's
   * host.db (the Go host reads host.db per request), then op hydrate. NOT exercised: Host.StartInstance itself, its
   * "<handle>: started" line.
   */
  async startInstance(handle: string, o: { topics?: string[] } = {}): Promise<{ handle: string; started: true; url: string }> {
    const db = this.db!;
    if (!db.get(handle)) throw new Error(`no instance ${handle}`);
    const t: unknown = o.topics;
    if (t != null && (!Array.isArray(t) || t.some((x) => typeof x !== "string" || !x) || new Set(t).size !== t.length)) throw new Error("topics: the overlay names the host routes to it, [text, …], each non-empty, no duplicates");
    if (t) db.setTopics(handle, t as string[]);
    db.setStatus(handle, "enabled");
    await this.op("hydrate", { handle });
    return { handle, started: true, url: this.originOf(handle) };
  }

  /** Router.admitEvent (router.ts:585-592) → op event (Host.AdmitEvent): the entry; refused → DoorAnswered thrown, as Node. */
  async admitEvent(handle: string, name: string, event: Record<string, unknown>): Promise<CID> {
    const a = await this.op("event", { handle, name, event: b64(dagCbor.encode(event)) });
    if (a.refused) throw new DoorAnswered({ kind: "reject", status: a.status ?? 0, fuel: 0, ...(a.code !== undefined ? { code: a.code } : {}), ...(a.reason !== undefined ? { reason: a.reason } : {}) });
    if (a.entry === undefined) throw new Error("op event: no entry and not refused");
    return CID.parse(a.entry);
  }

  /** Router.settled: op settled, after what the adapter itself started; then the p2p tap's frames (if a test tapped). */
  async settled(): Promise<void> {
    while (this.pending.size) await Promise.all([...this.pending].map((p) => p.catch(() => {})));
    if (this.failed.length) { const e = this.failed[0]; this.failed = []; throw e; }
    await this.op("settled", {});
    await this.p2pOwn?.drain();
  }

  /** Router.takeHeaders → op headers. */
  async takeHeaders(raws: Uint8Array[], at: number): Promise<void> { await this.op("headers", { raws: raws.map(b64), at }); }

  /**
   * Router.hydrate → op hydrate; its kernel: routes() → op routes, store → the home's store.sqlite read only,
   * call("head", name) → the head's tree read from that store (runtime/heads.ts headTree; the kernel's head op
   * answers the same CID, or null). `beacons` (router.ts Loaded.beacons): [] on a host with no libp2p, else folded from
   * the store read only (p2p.ts beaconsOf — router.ts foldBeacons :1436-1440). Both are store reads: on Pebble refused
   * by name (call through `readable`; `beacons` absent, so `strict` names it).
   */
  async hydrate(handle: string) {
    await this.op("hydrate", { handle });
    const row = this.db!.get(handle);
    if (!row) throw new Error(`no instance ${handle}`);
    if (!row.identity) throw new Error(`${handle}: host.db's row has no identity`);
    const identity: string = row.identity;
    const self = this;
    const kernel = strict({
      routes: async () => ({ rows: await self.op("routes", { handle }) }),
      call: async (op: string, v?: unknown) => {
        if (op !== "head" || typeof v !== "string") throw new Error(`not mapped: kernel.call(${JSON.stringify(op)}) — only "head" (a head name) is read, from the store`);
        return (await headTree(self.storeOf(handle) as never, v)) ?? null;
      },
      get store(): Store { return self.storeOf(handle); },
    }, `router.hydrate(${handle}).kernel`);
    let beacons: Beacon[] | undefined;
    if (!this.libp2p) beacons = [];
    else if (!row.store.startsWith("pebble:")) beacons = await beaconsOf(this.storeOf(handle) as never);
    return strict({ identity, row, kernel, ...(beacons ? { beacons } : {}) }, `router.hydrate(${handle})`);
  }

  /** An instance's set, read only (the TS reader over the Go host's store.sqlite: Node's layout). */
  storeOf(handle: string): Store {
    let s = this.stores.get(handle);
    if (!s) this.stores.set(handle, (s = openStoreFile(readable(storeSpec(this.db!.get(handle)!)), { readOnly: true })));
    return s;
  }

  /** Router.holdersOf → op holders (synchronous: the tests call it without await, first-cut:160, :286, :291). */
  holdersOf(txid: string): string[] { return this.opSync("holders", { txid }); }

  /** Router.events.read → GET /@<handle>/events/<name>?after=&limit=&latest= (events.ts eventsQuery's form). */
  async readEvents(handle: string, q: EventsQuery): Promise<Delivered[]> {
    // EventsQuery.prefix is optional (index-store.ts): absent = an exact name, as Node's readEvents takes it.
    if ((q.prefix === true) !== (q.name === "" || q.name.endsWith("/"))) throw new Error(`not mapped: router.events.read ${JSON.stringify(q)} — on the wire a prefix is a name ending in "/" (or none), and a name ending in "/" is a prefix (events.ts eventsPath)`);
    const params = new URLSearchParams();
    if (q.after) params.set("after", idOf(q.after));
    if (q.limit !== undefined) params.set("limit", String(q.limit));
    if (q.latest) params.set("latest", "1");
    const path = q.name.split("/").map(encodeURIComponent).join("/");
    const qs = params.size ? `?${params}` : "";
    const r = await fetch(`http://127.0.0.1:${this.port}/@${handle}/events/${path}${qs}`, { headers: { accept: "application/json" } });
    const text = await r.text();
    if (r.status !== 200) throw new Error(`GET /@${handle}/events/${path}${qs}: ${r.status} ${text}`);
    await this.p2pOwn?.drain();
    // The wire's form (router.ts eventsRead, front/reads.go — the same on both hosts): [{id, event, record: <the record
    // as DAG-JSON>}]. Router.events.read's Delivered carries `data`, the record's DAG-JSON text (events.ts dataOf:
    // dagJson.encode of the decoded record) — read back here the same way, so `data` is Node's text byte for byte.
    const rows = dagJson.decode(new TextEncoder().encode(text)) as Array<{ id: string; event: string; record: unknown }>;
    return rows.map((d) => ({ id: d.id, event: d.event, data: new TextDecoder().decode(dagJson.encode(d.record)) }));
  }

  /** Router.submitBeef → op submit. */
  async submitBeef(handle: string, path: string, beef: Uint8Array) {
    const a = await this.op("submit", { handle, path, beef: b64(beef) });
    return { verdict: a.verdict, ...(a.reason !== undefined ? { reason: a.reason } : {}), ...(a.code !== undefined ? { code: a.code } : {}), ...(a.entry !== undefined ? { entry: CID.parse(a.entry) } : {}) };
  }

  /**
   * Router.messageLocal → op local. Refused (no entry; `reason` or `code`): DoorAnswered thrown, as Node; a read row
   * (no entry, no reason, no code): {entry: undefined, answer}; committed with status ≥ 400: an Error with entry and
   * answer, as Node; else {entry, answer}. I.19's answer has no fuel: the DoorAnswer's is 0.
   */
  async messageLocal(handle: string, request: Uint8Array | object): Promise<{ entry: CID; answer: Answer }> {
    const bytes = request instanceof Uint8Array ? request : dagCbor.encode(request);
    const a = await this.op("local", { handle, record: b64(bytes) });
    const answer: Answer = { status: a.status, body: unb64(a.body) };
    if (a.entry === undefined) {
      if (a.reason !== undefined || a.code !== undefined) throw new DoorAnswered({ kind: "reject", status: a.status, fuel: 0, ...(a.code !== undefined ? { code: a.code } : {}), ...(a.reason !== undefined ? { reason: a.reason } : {}) });
      return { entry: undefined as never, answer };
    }
    const entry = CID.parse(a.entry);
    if (a.status >= 400) throw Object.assign(new Error(`${a.status} ${new TextDecoder().decode(answer.body)} (entry ${entry})`), { entry, answer });
    return { entry, answer };
  }

  /** Router.offerProof → op proof: taken → its entry; early (kept, offered again by the host) → undefined. */
  async offerProof(handle: string, proof: Record<string, unknown>): Promise<CID | undefined> {
    const a = await this.op("proof", { handle, proof: b64(dagCbor.encode(proof)) });
    if (!a.taken) return undefined;
    if (a.entry === undefined) throw new Error("op proof: taken, with no entry");
    return CID.parse(a.entry);
  }

  /** Router.statusRequest → op status (the host's status service signs; the body as dag-cbor). */
  async statusRequest(handle: string, body: Record<string, unknown>): Promise<CID> {
    return CID.parse((await this.op("status", { handle, body: b64(dagCbor.encode(body)) })).entry);
  }

  /**
   * Router.dispatch (http-direct:127: a request by the instance's hostname, `http://a.localhost:<port>/…`) → the same
   * request on the wire to the Go host's HTTP listener, its Host the URL's host. Node's answer form: {status,
   * headers (lowercase, a repeated one joined ", "), body}.
   */
  async dispatch(r: { method: string; url: string; headers: Record<string, string>; body: Uint8Array }): Promise<{ status: number; headers: Record<string, string>; body: Uint8Array }> {
    const u = new URL(r.url);
    return await new Promise((resolve, reject) => {
      const q = httpRequest({ host: "127.0.0.1", port: this.port, method: r.method, path: `${u.pathname}${u.search}`, headers: { ...r.headers, host: u.host } }, (res) => {
        const chunks: Buffer[] = [];
        res.on("data", (c: Buffer) => chunks.push(c));
        res.on("end", () => {
          const headers: Record<string, string> = {};
          for (const [k, v] of Object.entries(res.headers)) if (v !== undefined) headers[k] = Array.isArray(v) ? v.join(", ") : v;
          resolve({ status: res.statusCode ?? 0, headers, body: new Uint8Array(Buffer.concat(chunks)) });
        });
        res.on("error", reject);
      });
      q.on("error", reject);
      q.end(r.body.length ? Buffer.from(r.body) : undefined);
    });
  }

  /** Router.originOf: as Node's (router.ts originOf; the Go host's front: host/origin.go OriginOf). */
  originOf(handle: string): string {
    return pathOnly(handle) ? `http://127.0.0.1:${this.port}/@${handle}` : `http://${handle}.localhost:${this.port}`;
  }

  /**
   * first-cut:177-183 (NOT PORTABLE as written: a private method, a monkeypatched field — plan G4 table): with a
   * stand-in p2p set (`router.p2p = fake`), op catchup (the host's catch-up with compose's recording P2P), each
   * published {topic, body} handed to the stand-in's `publish`; `settled` waits on it. With none set on a host with no
   * libp2p: Node's rule, nothing read or published.
   */
  catchUpAnnouncements(l: { handle: string }): void {
    const fake = this.p2pSet;
    if (!fake) {
      if (this.libp2p) throw new Error("not mapped: router.catchUpAnnouncements on a libp2p host with no stand-in p2p");
      return;
    }
    this.track((async () => {
      const a = await this.op("catchup", { handle: l.handle });
      for (const p of a.published) await fake.publish(l.handle, p.topic, unb64(p.body));
    })());
  }

  /** Router.p2p: the stand-in a test set, else the host's (a libp2p host: GoP2P over the p2p ops), else undefined. */
  get p2p(): unknown {
    if (this.p2pSet) return this.p2pSet;
    if (!this.libp2p) return undefined;
    return (this.p2pOwn ??= strict(new GoP2P(this), "router.p2p"));
  }
  set p2p(v: unknown) { this.p2pSet = v as { publish: Publish } | undefined; }

  /** Router.sync: a libp2p host's (GoSync over op sync-reconnect). */
  get sync(): GoSync | undefined {
    if (!this.libp2p) return undefined;
    return (this.syncOwn ??= strict(new GoSync(this), "router.sync"));
  }
}

type FetchFn = (handle: string, peer: string, url: string | URL, init?: { method?: string; headers?: HeadersInit; body?: Uint8Array }) => Promise<Response>;

/** Router.p2p on a Go libp2p host: each member an I.19 p2p op. */
export class GoP2P {
  readonly r: GoRouter;
  /** A test's replacement of `fetch` (sync-instances:117: a tap on what the host sends): fed from op frames. */
  tap?: FetchFn;
  /** The frame being fed through the tap: the original `fetch` answers with its recorded outcome. */
  replaying?: Frame;
  constructor(r: GoRouter) { this.r = r; }
  handlesOn(handle: string): string[] { return this.r.opSync("p2p", { handle }).handlesOn; }
  peerId(handle: string): string { return this.r.opSync("p2p", { handle }).peerId; }
  addrs(handle: string): string[] { return this.r.opSync("p2p", { handle }).addrs; }
  async connect(handle: string, peer: string, addrs: unknown[]): Promise<void> { await this.r.op("p2p-connect", { handle, peer, addrs: addrs.map(String) }); }
  /** P2PHost.declare(handle, config): a config's topics (op p2p-declare); no config (leave the node) has no op. */
  async declare(handle: string, c?: { topics?: string[] }): Promise<void> {
    if (!c) throw new Error("not mapped: router.p2p.declare(handle, undefined) — I.19's p2p-declare declares a config");
    await this.r.op("p2p-declare", { handle, topics: c.topics ?? [] });
  }
  async subscribers(handle: string, topic: string): Promise<string[]> { return await this.r.op("p2p-subscribers", { handle, topic }); }

  /** p2p.fetch: the Go node as the client (op p2p-fetch); while a tapped frame is fed, that frame's recorded outcome. */
  get fetch(): FetchFn { return this.tap ?? this.ownFetch; }
  set fetch(f: FetchFn) { this.r.opSync("frames", { clear: true }); this.tap = f; }
  ownFetch: FetchFn = async (handle, peer, url, init = {}) => {
    const fr = this.replaying;
    if (fr) {
      if (fr.error !== undefined) throw new Error(fr.error);
      return new Response(null, { status: fr.status ?? 200 });
    }
    // Node's P2PHost.fetch hands `init` to undici's fetch as it is (p2p.ts fetch), so the request is what a Request
    // makes of it: a string body as UTF-8 with `content-type: text/plain;charset=UTF-8` when none is set, and so on
    // (the Fetch standard's body extraction). The same Request here, its headers and bytes handed to the Go node.
    const q = new Request(new URL(String(url), "http://peer.invalid"), { method: init.method ?? "GET", headers: init.headers, body: init.body as BodyInit | undefined });
    const headers: Record<string, string> = {};
    q.headers.forEach((v, k) => { headers[k] = v; });
    const body = q.body ? new Uint8Array(await q.arrayBuffer()) : new Uint8Array();
    // Head first, as a fetch resolves (undici: at the answer's head; its body read after — an event stream the peer
    // holds open is answered at all): op p2p-fetch with `stream`, the body by op p2p-fetch-body when it is read.
    const a = await this.r.op("p2p-fetch", { handle, peer, method: q.method, url: String(url), headers, body: b64(body), stream: true });
    const take = async (): Promise<Uint8Array> => (a.id === undefined ? unb64(a.body ?? "") : unb64((await this.r.op("p2p-fetch-body", { id: a.id })).body));
    if (a.status === 204 || a.status === 304) { void take().catch(() => {}); return new Response(null, { status: a.status, headers: a.headers }); }
    const stream = new ReadableStream<Uint8Array>({
      async pull(c) {
        try { const b = await take(); if (b.length) c.enqueue(b); c.close(); } catch (e) { c.error(e); }
      },
    });
    return new Response(stream, { status: a.status, headers: a.headers });
  };

  /** The frames the Go host sent since the last drain, each fed through the tap (op frames {clear: true}). */
  async drain(): Promise<void> {
    if (!this.tap) return;
    for (const fr of await this.r.op("frames", { clear: true })) {
      this.replaying = fr;
      try {
        await this.tap(fr.handle, fr.peer, fr.query ? `${fr.path}?${fr.query}` : fr.path, { method: fr.method, headers: { "x-topics": fr.topics }, body: new Uint8Array(Buffer.from(fr.hex, "hex")) });
      } catch { /* the tap passes on the recorded failure; the test reads only what it recorded */ } finally { this.replaying = undefined; }
    }
  }
}

/** Router.sync on a Go libp2p host. */
export class GoSync {
  readonly r: GoRouter;
  constructor(r: GoRouter) { this.r = r; }
  /** OverlaySync.reconnect (void in Node: it runs on) → op sync-reconnect, tracked for `settled`. */
  reconnect(handle: string, app: string, topic: string, peer: string): void { this.r.track(this.r.op("sync-reconnect", { handle, app, topic, peer })); }
}

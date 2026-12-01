// Milestone G1's driver (plan-go-host-g1-g2.md G1): ONE sequence run against the Node fixture host
// (itest/nodehost.ts), then against the Go fixture host (itest/gohost) over SQLite, then over Pebble — each on
// a fresh home, the same port, the same keys (itest/config.json), the clock set before every step, the hosts'
// randomness and this process's (the clients') pinned and reseeded per run (fixtures/pin-random.ts). Every
// answer on the wire is recorded (status, every header but the transport's, the body; the handshakes and every
// signed reply included), then compared byte for byte with the Node host's; then, the hosts stopped, the
// instances' stores (state pointer, log, heads, events, the whole set's bytes), host.db's rows (created_at
// aside) and the fuel ledger (updated_at aside).
//
//   node --experimental-strip-types --no-warnings --import ./host-go/fixtures/pin-random.ts host-go/itest/drive-g1.ts
//
// GOHOST names the fixture binary (default host-go/bin/gohost: itest/run-g1.sh builds it). G1_ENGINES picks the
// Go runs (default "sqlite,pebble"). The results go to $G1_OUT (default <work>/results.json); the exit code is 1
// on any difference. Nothing under src/ is changed: the Node host is driven through its own code.

import { spawn, type ChildProcess } from "node:child_process";
import { cpSync, copyFileSync, existsSync, mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { createServer, request as httpRequest } from "node:http";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { DatabaseSync } from "node:sqlite";
import { fileURLToPath } from "node:url";
import { AuthFetch, PrivateKey } from "@bsv/sdk";
import * as dagCbor from "@ipld/dag-cbor";
import { requestPayload, signRequest } from "../../src/client/raw.ts";
import { controlRequest } from "../../src/host/control.ts";
import { openSqliteSetStore } from "../../src/host/stores.ts";
import { fmt } from "../../src/runtime/cid.ts";
import { prefixedFetch } from "../../src/session-base.ts";
import { ephemeralWallet } from "../../src/wallet.ts";

const HERE = fileURLToPath(new URL(".", import.meta.url));
const REPO = resolve(HERE, "../..");
const GOHOST = resolve(process.env.GOHOST ?? join(REPO, "host-go/bin/gohost"));
const CONFIG = join(HERE, "config.json");
const cfg = JSON.parse(readFileSync(CONFIG, "utf8")) as { keys: Record<string, string>; t0: number; instances: Array<{ handle: string }> };
const seed = (globalThis as { __skeinSeed?: (s: string) => void }).__skeinSeed;
if (!seed) { console.error("run with --import ./host-go/fixtures/pin-random.ts"); process.exit(2); }
const sdk = JSON.parse(readFileSync(join(REPO, "node_modules/@bsv/sdk/package.json"), "utf8")).version as string;
console.log(`@bsv/sdk ${sdk}`);

const keyOf = (label: string) => PrivateKey.fromHex(cfg.keys[label]!);
const pub = (label: string) => keyOf(label).toPublicKey().toString();
const hex = (b: Uint8Array) => Buffer.from(b).toString("hex");
const b64 = (b: Uint8Array) => Buffer.from(b).toString("base64");
const IGNORED = new Set(["date", "connection", "keep-alive", "content-length", "transfer-encoding"]);
const NODE = [process.execPath, "--experimental-strip-types", "--no-warnings", "--import", "./host-go/fixtures/pin-random.ts"];

// ------------------------------------------------------------------ the image and the apps (one copy, both hosts read it)
const work = mkdtempSync(join(tmpdir(), "g1-work-"));
const NEXT_APP = join(REPO, "programs/test/next-app");
const ROOT_ROWS = [
  { kind: "request", path: "/ping", role: "user", handler: "next.main.handle" },
  { kind: "request", path: "/spend", role: "anyone", checks: ["next.main.pass"], recheck: "next.main.unspent", handler: "next.main.handle" },
  { kind: "request", path: "/door1", role: "anyone", checks: ["chain.beef"], handler: "next.main.handle" },
];
function prepare(): { imagesDir: string; oneApp: string } {
  cpSync(NEXT_APP, join(work, "apps/next-app"), { recursive: true });
  cpSync(join(REPO, "host-go/fixtures/apps/stage-chain"), join(work, "apps/stage-chain"), { recursive: true });
  mkdirSync(join(work, "apps/stage-chain/bin"), { recursive: true });
  copyFileSync(join(REPO, "kernel-zig/test/call/chain.wasm"), join(work, "apps/stage-chain/bin/chain.wasm"));
  // `one`: a copy of the test app renamed (plan.test.ts appCopy): /next/… → /one/…, next.main → one.main.
  const one = join(work, "apps/one");
  cpSync(NEXT_APP, one, { recursive: true });
  const m = JSON.parse(readFileSync(join(one, "etc/app.json"), "utf8")) as { routes: Array<Record<string, unknown>> } & Record<string, unknown>;
  const re = (x: unknown) => typeof x === "string" ? x.replace(/^(\/?)next([./]|$)/, "$1one$2") : x;
  m.routes = m.routes.map((r) => Object.fromEntries(Object.entries(r).map(([k, v]) => [k, Array.isArray(v) ? v.map(re) : re(v)])));
  writeFileSync(join(one, "etc/app.json"), `${JSON.stringify({ ...m, name: "one" }, null, 2)}\n`);
  const img = join(work, "images/g1");
  mkdirSync(join(img, "etc"), { recursive: true });
  const rows = JSON.parse(readFileSync(join(REPO, "images/default/etc/routes.json"), "utf8")) as unknown[];
  writeFileSync(join(img, "etc/routes.json"), JSON.stringify(rows));
  writeFileSync(join(img, "etc/config.json"), "{}");
  writeFileSync(join(img, "etc/apps.json"), JSON.stringify({ install: ["../../apps/next-app", "../../apps/stage-chain"], routes: ROOT_ROWS }));
  return { imagesDir: join(work, "images"), oneApp: one };
}
const { imagesDir, oneApp } = prepare();

async function freePort(): Promise<number> {
  const s = createServer();
  await new Promise<void>((ok) => s.listen(0, "127.0.0.1", () => ok()));
  const p = (s.address() as { port: number }).port;
  await new Promise((ok) => s.close(ok));
  return p;
}
const PORT = await freePort();
const CTL = await freePort();
const base = `http://127.0.0.1:${PORT}`;

// ------------------------------------------------------------------ one run
type Exchange = { step: string; method: string; url: string; reqHeaders: Record<string, string>; reqBody: string; status: number; headers: Record<string, string>; body: string };
type Note = { step: string; what: string; value: unknown };
interface Run { kind: string; home: string; exchanges: Exchange[]; notes: Note[]; controlLog: unknown[]; dump: Record<string, unknown>; tsDump?: Record<string, unknown>; rows: unknown[]; ledger: unknown[] }

const headerObj = (h: Headers) => { const o: Record<string, string> = {}; h.forEach((v, k) => { if (!IGNORED.has(k)) o[k] = v; }); return o; };
const initHeaders = (h: HeadersInit | undefined) => { const o: Record<string, string> = {}; new Headers(h ?? {}).forEach((v, k) => { o[k] = v; }); return o; };
async function bodyBytes(b: BodyInit | null | undefined): Promise<string> {
  if (b == null) return "";
  return hex(new Uint8Array(await new Response(b).arrayBuffer()));
}

async function sequence(kind: "node" | "go-sqlite" | "go-pebble", replay?: Run): Promise<Run> {
  const home = mkdtempSync(join(tmpdir(), `g1-${kind}-`));
  writeFileSync(join(home, "operator.key"), `${cfg.keys.owner}\n`, { mode: 0o600 });
  const run: Run = { kind, home, exchanges: [], notes: [], controlLog: [], dump: {}, rows: [], ledger: [] };
  let step = "";
  let child: ChildProcess | undefined;
  const start = async (hostSeed: string) => {
    const args = kind === "node"
      ? [...NODE.slice(1), join(HERE, "nodehost.ts"), CONFIG, home, String(PORT), String(CTL), imagesDir]
      : ["serve", CONFIG, home, String(PORT), String(CTL), imagesDir, kind === "go-sqlite" ? "sqlite" : "pebble"];
    const c = spawn(kind === "node" ? process.execPath : GOHOST, args, { cwd: REPO, stdio: ["ignore", "pipe", "inherit"], env: { ...process.env, SKEIN_TEST_SEED: hostSeed } });
    await new Promise<void>((ok, fail) => {
      let out = "";
      c.stdout!.on("data", (d: Buffer) => { out += d.toString(); if (process.env.VERBOSE) process.stdout.write(d); if (out.includes("ready")) ok(); });
      c.once("exit", (code) => fail(new Error(`${kind} host exited ${code} before ready`)));
    });
    child = c;
  };
  const exited = () => new Promise<void>((ok) => { if (!child || child.exitCode !== null) ok(); else child.once("exit", () => ok()); });
  const ctl = async (path: string, method = "POST") => (await fetch(`http://127.0.0.1:${CTL}${path}`, { method })).json() as Promise<Record<string, unknown>>;

  /** fetch, the exchange recorded on the wire (the AuthFetch's underlying fetch too: handshakes, signed replies). */
  const wfetch = (async (input: string | URL | Request, init?: RequestInit) => {
    const req = input instanceof Request ? input : new Request(input, init);
    const reqBody = req.body ? hex(new Uint8Array(await req.clone().arrayBuffer())) : await bodyBytes(init?.body);
    const r = await fetch(req);
    const body = hex(new Uint8Array(await r.clone().arrayBuffer()));
    run.exchanges.push({ step, method: req.method, url: req.url, reqHeaders: initHeaders(req.headers), reqBody, status: r.status, headers: headerObj(r.headers), body });
    return r;
  }) as typeof fetch;
  /** A raw HTTP/1.1 request with its own Host header. */
  const raw = (method: string, path: string, headers: Record<string, string>, body = ""): Promise<void> => new Promise((ok, fail) => {
    const q = httpRequest({ host: "127.0.0.1", port: PORT, method, path, headers: { ...headers, "content-length": String(Buffer.byteLength(body)) } }, (res) => {
      const chunks: Buffer[] = [];
      res.on("data", (c: Buffer) => chunks.push(c));
      res.on("end", () => {
        const h: Record<string, string> = {};
        for (const [k, v] of Object.entries(res.headers)) if (!IGNORED.has(k) && v !== undefined) h[k] = Array.isArray(v) ? v.join(", ") : v;
        run.exchanges.push({ step, method, url: `http://${headers.host}${path}`, reqHeaders: headers, reqBody: hex(Buffer.from(body)), status: res.statusCode ?? 0, headers: h, body: hex(Buffer.concat(chunks)) });
        ok();
      });
    });
    q.on("error", fail);
    q.end(body);
  });
  let k = 0;
  const S = async (name: string, f: () => Promise<unknown>) => {
    step = name;
    await ctl(`/clock?ms=${cfg.t0 + ++k * 1000}`);
    try { await f(); } catch (e) { run.notes.push({ step, what: "error", value: (e as Error).message }); }
    await ctl("/settled");
  };
  const note = (what: string, value: unknown) => run.notes.push({ step, what, value });
  const tip = async (h: string) => String((await ctl(`/tip?h=${h}`, "GET")).tip);
  const until = async (what: string, f: () => Promise<boolean>) => {
    for (let i = 0; i < 600; i++) { if (await f()) return; await new Promise((r) => setTimeout(r, 25)); }
    throw new Error(`timed out: ${what}`);
  };
  const authFetch = (label: string) => new AuthFetch(ephemeralWallet(keyOf(label)), undefined, undefined, undefined, {}, prefixedFetch(`${base}/@a`, wfetch));
  const json = { "content-type": "application/json" };
  const sock = join(home, "host.sock");
  /** The owner's signed request (the `signed` scheme) over the control socket, its answer noted. */
  const local = async (handle: string, identity: string, path: string, body: unknown) => {
    const r = await signRequest(ephemeralWallet(keyOf("owner")), { recipient: identity, payload: requestPayload("POST", path, body) });
    const a = await controlRequest(sock, { op: "message", handle, request: b64(dagCbor.encode(r)) }, 120_000);
    note(`control ${path}`, a);
  };
  /** The client `skein` as the operator runs it, in its own process under its own pinned stream. */
  const cli = (args: string[]): Promise<{ code: number | null; out: string }> => new Promise((ok) => {
    const c = spawn(process.execPath, [...NODE.slice(1), join(REPO, "src/client/cli.ts"), ...args], { cwd: REPO, stdio: ["ignore", "pipe", "pipe"], env: { ...process.env, SKEIN_HOME: home, SKEIN_TEST_SEED: `g1 cli ${args[0]}` } });
    let out = "";
    c.stdout!.on("data", (d: Buffer) => { out += d.toString(); });
    c.stderr!.on("data", (d: Buffer) => { out += d.toString(); });
    c.once("exit", (code) => ok({ code, out: out.replace(/\(\d+ ms\)/g, "(… ms)").split(home).join("<home>") }));
  });

  seed!("g1 client");
  await start("g1 host 1");
  const ready = await ctl("/ready", "GET") as { created: Record<string, { identity?: string } | null> };
  step = "1 birth";
  note("created", ready.created);
  const idA = ready.created.a?.identity ?? "";
  const af = authFetch("client");

  // 2. the host's reads
  await S("2 /.well-known/skein-host", () => wfetch(`${base}/.well-known/skein-host`));
  await S("2 the card at /@a", () => wfetch(`${base}/@a/.well-known/skein`));
  await S("2 the card at a.localhost", () => raw("GET", "/.well-known/skein", { host: `a.localhost:${PORT}` }));
  await S("2 skeins of the owner", () => wfetch(`${base}/skeins?key=${pub("owner")}`));
  await S("2 /events/ at the listener", () => wfetch(`${base}/events/`));
  // 3. unsigned
  await S("3 content-proven, passes", () => wfetch(`${base}/@a/next/proven`, { method: "POST", body: "y" }));
  await S("3 content-proven, refused", () => wfetch(`${base}/@a/next/refused`, { method: "POST", body: "x" }));
  await S("3 a read row (CHECK only)", () => wfetch(`${base}/@a/next/read/thing?x=1`));
  await S("3 no row", () => wfetch(`${base}/@a/nope`));
  await S("3 no instance", () => wfetch(`${base}/@b/x`));
  await S("3 the hostname form (base 0)", () => raw("POST", "/next/proven", { host: `a.localhost:${PORT}` }, "n"));
  await S("3 the /@a form (base 3)", () => wfetch(`${base}/@a/next/proven`, { method: "POST", body: "p" }));
  await S("3 unsigned at a user row", () => wfetch(`${base}/@a/next/user`, { method: "POST", body: "z" }));
  await S("3 a recheck at COMMIT", async () => { await wfetch(`${base}/@a/spend`, { method: "POST", body: "1" }); await wfetch(`${base}/@a/spend`, { method: "POST", body: "2" }); });
  // 4. signed by the stock AuthFetch
  await S("4 AuthFetch: the handshake and a request", () => af.fetch(`${base}/@a/next/user`, { method: "POST", headers: json, body: JSON.stringify({ hi: 1 }) }));
  await S("4 AuthFetch: a second request on the session", () => af.fetch(`${base}/@a/next/user`, { method: "POST", headers: json, body: JSON.stringify({ hi: 2 }) }));
  // 5. a forgotten session: the host restarted on the same home (sessions are memory only)
  step = "5 restart";
  await ctl("/stop");
  await exited();
  await start("g1 host 2");
  await S("5 AuthFetch after the restart: the plain 401, the handshake again, the request", () => af.fetch(`${base}/@a/next/user`, { method: "POST", headers: json, body: JSON.stringify({ hi: 3 }) }));
  await S("5 a forged session", () => wfetch(`${base}/@a/next/user`, { method: "POST", headers: { "x-bsv-auth-version": "0.1", "x-bsv-auth-identity-key": pub("client"), "x-bsv-auth-nonce": "bm9uY2U=", "x-bsv-auth-your-nonce": "bm9uY2U=", "x-bsv-auth-request-id": Buffer.alloc(32).toString("base64"), "x-bsv-auth-signature": "3006020101020101" }, body: "" }));
  // 6. an awaiting handler: held; the owner's /ping over the control socket emits the fact; the first answered
  await S("6 an awaiting handler, woken by another request", async () => {
    const before = await tip("a");
    const waiting = af.fetch(`${base}/@a/next/awaitname`, { method: "POST", headers: json, body: "{}" });
    await until("the awaiting request committed", async () => (await tip("a")) !== before);
    await local("a", idA, "/ping", {});
    const r = await waiting;
    note("the awaiting answer", { status: r.status, body: hex(new Uint8Array(await r.arrayBuffer())) });
  });
  if (kind === "node") await ctl("/control-log", "GET"); // the control log from here on is step 7's
  // 7. skein install (the client reads host.db and the store, sends the operator's signed requests over host.sock)
  await S("7 skein install (the test app as `one`)", async () => {
    if (replay) {
      // Pebble: the TypeScript client cannot read a Pebble store; the requests the client sent the Node host are sent as they were.
      for (const x of (replay.controlLog as Array<{ handle: string; request: string; label: string }>).filter((x) => x.label === "install")) {
        note("control", await controlRequest(sock, { op: "message", handle: x.handle, request: x.request }, 120_000));
      }
    } else note("skein install", await cli(["install", oneApp, "--instance", "a"]));
    if (kind === "node") run.controlLog.push(...((await ctl("/control-log", "GET")) as unknown as Array<Record<string, unknown>>).map((x) => ({ ...x, label: "install" })));
  });
  await S("7 skein grant add <admin> --role one.admin", async () => {
    if (replay) {
      for (const x of (replay.controlLog as Array<{ handle: string; request: string; label: string }>).filter((x) => x.label === "grant")) {
        note("control", await controlRequest(sock, { op: "message", handle: x.handle, request: x.request }, 120_000));
      }
    } else note("skein grant", await cli(["grant", "add", pub("admin"), "--role", "one.admin", "--instance", "a"]));
    if (kind === "node") run.controlLog.push(...((await ctl("/control-log", "GET")) as unknown as Array<Record<string, unknown>>).map((x) => ({ ...x, label: "grant" })));
  });
  await S("7 the granted key at /one/admin: passes", () => authFetch("admin").fetch(`${base}/@a/one/admin`, { method: "POST", headers: json, body: JSON.stringify({ x: 1 }) }));
  await S("7 another key at /one/admin: refused", () => authFetch("stranger").fetch(`${base}/@a/one/admin`, { method: "POST", headers: json, body: JSON.stringify({ x: 2 }) }));
  // 8. the event index: JSON, then a stream (the read, then a live event)
  await S("8 /@a/events/ (JSON)", () => wfetch(`${base}/@a/events/`));
  await S("8 /@a/events/ as a stream: the read, then a live event", async () => {
    const had = ((await (await fetch(`${base}/@a/events/`)).json()) as unknown[]).length;
    const ac = new AbortController();
    const r = await fetch(`${base}/@a/events/`, { headers: { accept: "text/event-stream" }, signal: ac.signal });
    const reader = r.body!.getReader();
    let text = "";
    const want = async (n: number) => { while ((text.match(/\n\n/g) ?? []).length < n) { const { value, done } = await reader.read(); if (done) break; text += new TextDecoder().decode(value); } };
    await want(had);
    await af.fetch(`${base}/@a/ping`, { method: "POST", headers: json, body: "{}" });
    await want(had + 1);
    ac.abort();
    note("the stream", { status: r.status, headers: headerObj(r.headers), text });
  });
  // the halted instance (the chain stage's stand-in: a record step that does not finish stops the instance at that entry)
  await S("halted: BEEF-one", () => wfetch(`${base}/@h/door1`, { method: "POST", body: "BEEF-one" }));
  await S("halted: FAIL-two (the chain stage stops)", () => wfetch(`${base}/@h/door1`, { method: "POST", body: "FAIL-two" }));
  await S("halted: BEEF-three (a request to a halted instance)", () => wfetch(`${base}/@h/door1`, { method: "POST", body: "BEEF-three" }));
  await S("halted: a read still answered", () => wfetch(`${base}/@h/next/read/x`));
  await S("halted: a signed request to the halted instance", () => new AuthFetch(ephemeralWallet(keyOf("client")), undefined, undefined, undefined, {}, prefixedFetch(`${base}/@h`, wfetch)).fetch(`${base}/@h/next/user`, { method: "POST", headers: json, body: "{}" }));
  // 9. CORS, and a shutdown with an awaiting request in flight
  await S("9 OPTIONS (CORS)", () => wfetch(`${base}/@a/x`, { method: "OPTIONS" }));
  step = "9 a shutdown with an awaiting request in flight";
  await ctl(`/clock?ms=${cfg.t0 + ++k * 1000}`);
  {
    const before = await tip("a");
    const waiting = af.fetch(`${base}/@a/next/awaitname`, { method: "POST", headers: json, body: "{}" }).then(
      async (r) => ({ status: r.status, body: hex(new Uint8Array(await r.arrayBuffer())) }), (e: Error) => ({ error: e.message }));
    await until("the awaiting request committed", async () => (await tip("a")) !== before);
    const stopped = ctl("/stop");
    note("the held request's answer", await waiting);
    await stopped;
    await exited();
  }

  // the stores and host.db, the hosts stopped
  const spec = kind === "go-pebble" ? `pebble:${join(home, "store.pebble")}` : `sqlite:${join(home, "store.sqlite")}`;
  run.dump = await goDump(spec, ["a", "h", "host/chain"]);
  if (kind !== "go-pebble") run.tsDump = await tsDump(join(home, "store.sqlite"), ["a", "h"]);
  const db = new DatabaseSync(join(home, "host.db"), { readOnly: true });
  run.rows = (db.prepare("SELECT * FROM instances ORDER BY handle").all() as Array<Record<string, unknown>>).map((r) => {
    const o: Record<string, unknown> = {};
    for (const [key, v] of Object.entries(r)) if (key !== "created_at") o[key] = typeof v === "string" ? v.split(home).join("<home>") : v;
    return o;
  });
  run.ledger = (db.prepare("SELECT instance, caller, op, calls, fuel FROM fuel_ledger ORDER BY instance, caller, op").all());
  db.close();
  return run;
}

function goDump(spec: string, sets: string[]): Promise<Record<string, unknown>> {
  return new Promise((ok, fail) => {
    const c = spawn(GOHOST, ["dump", spec, ...sets], { stdio: ["ignore", "pipe", "inherit"] });
    let out = "";
    c.stdout!.on("data", (d: Buffer) => { out += d.toString(); });
    c.once("exit", (code) => (code === 0 ? ok(JSON.parse(out)) : fail(new Error(`gohost dump ${spec}: exit ${code}`))));
  });
}

/** The sets as the TypeScript reader reads them (dump-index.ts's form, plus the state record's CID). */
async function tsDump(db: string, sets: string[]): Promise<Record<string, unknown>> {
  const out: Record<string, unknown> = {};
  for (const set of sets) {
    const s = openSqliteSetStore(db, set) as ReturnType<typeof openSqliteSetStore> & { state(): { cid?: unknown; log?: unknown } };
    try {
      const st = s.state();
      const log: Array<{ n: number; cid: string }> = [];
      for await (const { cid, entry } of s.log.entries()) log.push({ n: Number(entry.n), cid: fmt(cid) });
      const heads: Record<string, string> = {};
      for (const h of s.heads()) heads[h.name] = fmt(h.root);
      const events = s.events({ name: "", prefix: true }).map((r) => ({ name: r.name, place: `${r.place.s}.${r.place.i}.${fmt(r.place.thread)}`, record: fmt(r.record) }));
      out[set] = { state: st.cid ? fmt(st.cid as never) : "", tip: st.log ? fmt(st.log as never) : "", log, heads, events };
    } finally { await s.close(); }
  }
  return out;
}

// ------------------------------------------------------------------ the runs and the comparison
const runs: Run[] = [];
const engines = (process.env.G1_ENGINES ?? "sqlite,pebble").split(",").filter(Boolean);
if (!existsSync(GOHOST)) { console.error(`no ${GOHOST}: build it (host-go/itest/run-g1.sh)`); process.exit(2); }
const node = await sequence("node");
runs.push(node);
console.log(`node: ${node.exchanges.length} exchanges, ${node.notes.length} notes`);
for (const e of engines) {
  const r = await sequence(e === "pebble" ? "go-pebble" : "go-sqlite", e === "pebble" ? node : undefined);
  runs.push(r);
  console.log(`${r.kind}: ${r.exchanges.length} exchanges, ${r.notes.length} notes`);
}

const differences: Array<{ run: string; where: string; node: unknown; go: unknown }> = [];
const eq = (a: unknown, b: unknown) => JSON.stringify(a) === JSON.stringify(b);
const sortKeys = (o: unknown): unknown => (o && typeof o === "object" && !Array.isArray(o) ? Object.fromEntries(Object.entries(o).sort(([a], [b]) => (a < b ? -1 : 1)).map(([k, v]) => [k, sortKeys(v)])) : Array.isArray(o) ? o.map(sortKeys) : o);
for (const r of runs.slice(1)) {
  const d = (where: string, a: unknown, b: unknown) => { if (!eq(sortKeys(a), sortKeys(b))) differences.push({ run: r.kind, where, node: a, go: b }); };
  d("exchange count", node.exchanges.length, r.exchanges.length);
  for (let i = 0; i < Math.max(node.exchanges.length, r.exchanges.length); i++) {
    const a = node.exchanges[i], b = r.exchanges[i];
    if (!a || !b) { d(`exchange ${i}`, a ?? null, b ?? null); continue; }
    const at = `exchange ${i} (${a.step}: ${a.method} ${a.url.replace(base, "")})`;
    d(`${at}: the request`, { method: a.method, url: a.url, h: a.reqHeaders, b: a.reqBody }, { method: b.method, url: b.url, h: b.reqHeaders, b: b.reqBody });
    d(`${at}: status`, a.status, b.status);
    d(`${at}: headers`, a.headers, b.headers);
    d(`${at}: body`, a.body, b.body);
  }
  const notesOf = (x: Run) => x.notes.filter((n) => !(r.kind === "go-pebble" && /^skein (install|grant)$|^control$/.test(n.what)));
  d("notes", notesOf(node), notesOf(r));
  if (r.kind === "go-pebble") {
    // the replayed client requests: the answers the Node host gave them
    const sent = r.notes.filter((n) => n.what === "control").map((n) => n.value as { ok: boolean; entry?: string; status?: number; body?: string; error?: string });
    const want = (node.controlLog as Array<{ result: { entry?: string | null; status?: number; body?: string; error?: string } }>).map((x) => x.result.error !== undefined ? { ok: false, error: x.result.error } : { ok: true, entry: x.result.entry, status: x.result.status, body: x.result.body });
    d("the client's requests (replayed over host.sock): answers", want, sent);
  }
  for (const set of ["a", "h", "host/chain"]) d(`store ${set} (Go reader)`, node.dump[set], r.dump[set]);
  if (r.tsDump) for (const set of ["a", "h"]) d(`store ${set} (TS reader)`, node.tsDump![set], r.tsDump[set]);
  const rows = (x: Run) => x.rows.map((row) => ({ ...(row as Record<string, unknown>), store: String((row as { store: string }).store).replace(/^(sqlite|pebble):<home>\/store\.(sqlite|pebble)$/, "<the host's store>") }));
  d("host.db instances (created_at aside; the store column as the host's store)", rows(node), rows(r));
  d("the fuel ledger (updated_at aside)", node.ledger, r.ledger);
}
// Go's and the TS reader agree on the Node home (the reader check itself)
for (const set of ["a", "h"]) {
  const g = node.dump[set] as Record<string, unknown> | null, t = node.tsDump![set] as Record<string, unknown>;
  const { bundle: _b, ...gx } = g ?? {};
  if (!eq(sortKeys(gx), sortKeys(t))) differences.push({ run: "node", where: `store ${set}: Go reader vs TS reader`, node: t, go: gx });
}

const summary = {
  port: PORT, sdk, engines,
  stateCIDs: Object.fromEntries(runs.map((r) => [r.kind, Object.fromEntries(["a", "h"].map((s) => [s, (r.dump[s] as { state?: string; log?: unknown[]; bundle?: string } | null)?.state ?? null]))])),
  logLengths: Object.fromEntries(runs.map((r) => [r.kind, Object.fromEntries(["a", "h"].map((s) => [s, ((r.dump[s] as { log?: unknown[] } | null)?.log ?? []).length]))])),
  bundles: Object.fromEntries(runs.map((r) => [r.kind, Object.fromEntries(["a", "h", "host/chain"].map((s) => [s, (r.dump[s] as { bundle?: string } | null)?.bundle ?? null]))])),
  exchanges: runs.map((r) => r.exchanges.length),
  statuses: node.exchanges.map((x) => `${x.status} ${x.method} ${x.url.replace(base, "")} — ${x.step}`),
  differences,
};
const outFile = process.env.G1_OUT ?? join(work, "results.json");
writeFileSync(outFile, `${JSON.stringify({ summary, runs }, null, 1)}\n`);
console.log(JSON.stringify({ ...summary, statuses: undefined, differences: differences.length }, null, 1));
for (const x of differences.slice(0, 40)) console.log(`DIFFERENT ${x.run}: ${x.where}\n  node: ${JSON.stringify(x.node)?.slice(0, 600)}\n  go:   ${JSON.stringify(x.go)?.slice(0, 600)}`);
console.log(`${differences.length ? "G1 NOT EQUAL" : "G1 EQUAL"}: ${runs.map((r) => r.kind).join(", ")} · results in ${outFile}`);
if (!process.env.G1_KEEP) for (const r of runs) rmSync(r.home, { recursive: true, force: true });
process.exit(differences.length ? 1 : 0);

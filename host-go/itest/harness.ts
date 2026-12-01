// The two-host harness of milestones G1 and G2 (plan-go-host-g1-g2.md G1, G2): one fixture host at a time —
// the Node host (itest/nodehost.ts, under the pinned randomness) or the Go host (itest/gohost) over SQLite or
// Pebble — on a fresh home and the same port, driven by a sequence of steps (the clock set before each, the
// host `settled` after each), every answer on the wire recorded (status, every header but the transport's, the
// body; the request too), notes beside; and after the run the stores read by the Go reader (`gohost dump`) and
// the TypeScript reader. drive-g1.ts and drive-g2.ts are its two sequences.
//
// Nothing under src/ is changed: the Node host is driven through its own code.

import { spawn, type ChildProcess } from "node:child_process";
import { readFileSync } from "node:fs";
import { createServer, request as httpRequest } from "node:http";
import { join, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { openSqliteSetStore } from "../../src/host/stores.ts";
import { fmt } from "../../src/runtime/cid.ts";

export const HERE = fileURLToPath(new URL(".", import.meta.url));
export const REPO = resolve(HERE, "../..");
export const GOHOST = resolve(process.env.GOHOST ?? join(REPO, "host-go/bin/gohost"));
export const NODE = [process.execPath, "--experimental-strip-types", "--no-warnings", "--import", "./host-go/fixtures/pin-random.ts"];
export const IGNORED = new Set(["date", "connection", "keep-alive", "content-length", "transfer-encoding"]);
export const hex = (b: Uint8Array) => Buffer.from(b).toString("hex");
export const b64 = (b: Uint8Array) => Buffer.from(b).toString("base64");

/** The pinned stream's reseed (fixtures/pin-random.ts), refused when the process does not run under it. */
export function pinned(): (s: string) => void {
  const seed = (globalThis as { __skeinSeed?: (s: string) => void }).__skeinSeed;
  if (!seed) { console.error("run with --import ./host-go/fixtures/pin-random.ts"); process.exit(2); }
  return seed;
}

/** The @bsv/sdk version installed (every vector is made with 2.8.6). */
export const sdkVersion = () => JSON.parse(readFileSync(join(REPO, "node_modules/@bsv/sdk/package.json"), "utf8")).version as string;

export async function freePort(): Promise<number> {
  const s = createServer();
  await new Promise<void>((ok) => s.listen(0, "127.0.0.1", () => ok()));
  const p = (s.address() as { port: number }).port;
  await new Promise((ok) => s.close(ok));
  return p;
}

export type Kind = "node" | "go-sqlite" | "go-pebble";
export type Exchange = { step: string; method: string; url: string; reqHeaders: Record<string, string>; reqBody: string; status: number; headers: Record<string, string>; body: string };
export type Note = { step: string; what: string; value: unknown };
export interface Run { kind: string; home: string; exchanges: Exchange[]; notes: Note[]; controlLog: unknown[]; dump: Record<string, unknown>; tsDump?: Record<string, unknown>; rows: unknown[]; ledger: unknown[] }

export const headerObj = (h: Headers) => { const o: Record<string, string> = {}; h.forEach((v, k) => { if (!IGNORED.has(k)) o[k] = v; }); return o; };
const initHeaders = (h: HeadersInit | undefined) => { const o: Record<string, string> = {}; new Headers(h ?? {}).forEach((v, k) => { o[k] = v; }); return o; };
async function bodyBytes(b: BodyInit | null | undefined): Promise<string> {
  if (b == null) return "";
  return hex(new Uint8Array(await new Response(b).arrayBuffer()));
}

/**
 * One host run's driving: `start(seed)` spawns the fixture host (`env` beside its pinned seed) and waits for its
 * "ready"; `ctl` speaks its control port; `wfetch` and `raw` record each exchange under the current step; `S`
 * is a step (the clock at t0 + k s first, the host settled after); `note` records a value under the step.
 */
export function session(o: { kind: Kind; run: Run; config: string; port: number; ctl: number; imagesDir: string; t0: number; env?: Record<string, string> }) {
  const { kind, run } = o;
  const base = `http://127.0.0.1:${o.port}`;
  const s = {
    base, step: "", k: 0, child: undefined as ChildProcess | undefined,
    async start(hostSeed: string) {
      const args = kind === "node"
        ? [...NODE.slice(1), join(HERE, "nodehost.ts"), o.config, run.home, String(o.port), String(o.ctl), o.imagesDir]
        : ["serve", o.config, run.home, String(o.port), String(o.ctl), o.imagesDir, kind === "go-sqlite" ? "sqlite" : "pebble"];
      const c = spawn(kind === "node" ? process.execPath : GOHOST, args, { cwd: REPO, stdio: ["ignore", "pipe", "inherit"], env: { ...process.env, ...o.env, SKEIN_TEST_SEED: hostSeed } });
      await new Promise<void>((ok, fail) => {
        let out = "";
        c.stdout!.on("data", (d: Buffer) => { out += d.toString(); if (process.env.VERBOSE) process.stdout.write(d); if (out.includes("ready")) ok(); });
        c.once("exit", (code) => fail(new Error(`${kind} host exited ${code} before ready`)));
      });
      s.child = c;
    },
    exited: () => new Promise<void>((ok) => { if (!s.child || s.child.exitCode !== null) ok(); else s.child.once("exit", () => ok()); }),
    ctl: async (path: string, method = "POST") => (await fetch(`http://127.0.0.1:${o.ctl}${path}`, { method })).json() as Promise<Record<string, unknown>>,
    /** fetch, the exchange recorded on the wire (an AuthFetch's underlying fetch too: handshakes, signed replies). */
    wfetch: (async (input: string | URL | Request, init?: RequestInit) => {
      const req = input instanceof Request ? input : new Request(input, init);
      const reqBody = req.body ? hex(new Uint8Array(await req.clone().arrayBuffer())) : await bodyBytes(init?.body);
      const r = await fetch(req);
      const body = hex(new Uint8Array(await r.clone().arrayBuffer()));
      run.exchanges.push({ step: s.step, method: req.method, url: req.url, reqHeaders: initHeaders(req.headers), reqBody, status: r.status, headers: headerObj(r.headers), body });
      return r;
    }) as typeof fetch,
    /** A raw HTTP/1.1 request with its own Host header. */
    raw: (method: string, path: string, headers: Record<string, string>, body = ""): Promise<void> => new Promise((ok, fail) => {
      const q = httpRequest({ host: "127.0.0.1", port: o.port, method, path, headers: { ...headers, "content-length": String(Buffer.byteLength(body)) } }, (res) => {
        const chunks: Buffer[] = [];
        res.on("data", (c: Buffer) => chunks.push(c));
        res.on("end", () => {
          const h: Record<string, string> = {};
          for (const [key, v] of Object.entries(res.headers)) if (!IGNORED.has(key) && v !== undefined) h[key] = Array.isArray(v) ? v.join(", ") : v;
          run.exchanges.push({ step: s.step, method, url: `http://${headers.host}${path}`, reqHeaders: headers, reqBody: hex(Buffer.from(body)), status: res.statusCode ?? 0, headers: h, body: hex(Buffer.concat(chunks)) });
          ok();
        });
      });
      q.on("error", fail);
      q.end(body);
    }),
    /** The clock to the next step's value (t0 + k s). */
    tick: async () => { await s.ctl(`/clock?ms=${o.t0 + ++s.k * 1000}`); },
    async S(name: string, f: () => Promise<unknown>) {
      s.step = name;
      await s.tick();
      try { await f(); } catch (e) { run.notes.push({ step: s.step, what: "error", value: (e as Error).message }); }
      await s.ctl("/settled");
    },
    note: (what: string, value: unknown) => { run.notes.push({ step: s.step, what, value }); },
    tip: async (h: string) => String((await s.ctl(`/tip?h=${h}`, "GET")).tip),
    async until(what: string, f: () => Promise<boolean>, tries = 600, ms = 25) {
      for (let i = 0; i < tries; i++) { if (await f()) return; await new Promise((r) => setTimeout(r, ms)); }
      throw new Error(`timed out: ${what}`);
    },
  };
  return s;
}

/** The sets as the Go index reader reads them (`gohost dump`). */
export function goDump(spec: string, sets: string[]): Promise<Record<string, unknown>> {
  return new Promise((ok, fail) => {
    const c = spawn(GOHOST, ["dump", spec, ...sets], { stdio: ["ignore", "pipe", "inherit"] });
    let out = "";
    c.stdout!.on("data", (d: Buffer) => { out += d.toString(); });
    c.once("exit", (code) => (code === 0 ? ok(JSON.parse(out)) : fail(new Error(`gohost dump ${spec}: exit ${code}`))));
  });
}

/** The sets as the TypeScript reader reads them (dump-index.ts's form, plus the state record's CID). */
export async function tsDump(db: string, sets: string[]): Promise<Record<string, unknown>> {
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

export const eq = (a: unknown, b: unknown) => JSON.stringify(a) === JSON.stringify(b);
export const sortKeys = (o: unknown): unknown => (o && typeof o === "object" && !Array.isArray(o) ? Object.fromEntries(Object.entries(o).sort(([a], [b]) => (a < b ? -1 : 1)).map(([k, v]) => [k, sortKeys(v)])) : Array.isArray(o) ? o.map(sortKeys) : o);

/** Every exchange of `r` against the Node run's, byte for byte (the request, the status, the headers, the body). */
export function compareExchanges(node: Run, r: Run, base: string, d: (where: string, a: unknown, b: unknown) => void): void {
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
}

/** host.db's instances rows: created_at aside, the home path as <home>, the store column as "the host's store". */
export const rowsOf = (x: Run) => x.rows.map((row) => ({ ...(row as Record<string, unknown>), store: String((row as { store: string }).store).replace(/^(sqlite|pebble):<home>\/store\.(sqlite|pebble)$/, "<the host's store>") }));

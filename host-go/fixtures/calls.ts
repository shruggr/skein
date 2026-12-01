// GH1 (plan-go-host.md D "GH1", I.4): replays each captured case's frames.bin (record.ts) on
// kernel.js — the Node host's own shim, unchanged — over in-memory stores loaded from the case's
// bundles, as wasm-worker.ts drives it (start then drain; idle and stop answered by the worker), and
//   - checks every reply, notice, wallet request, state pointer and final set equals the recorded
//     live run (a difference means this harness is wrong: it stops);
//   - writes calls.bin: the import-call transcript (every skein_store / skein_engine / skein_peer
//     import and every export the shim calls, in order, from every machine of the case);
//   - writes replays.json: for each instance set (first-open order) the report of kernel.js's
//     replayInto from the final set into a fresh one;
//   - writes kjs-timings.json: each call's time on kernel.js here (one thread, no worker).
// And, once, <dir>/traps.bin: the engine texts of kernel.js on V8 for hand-built modules (the
// kernel's own trap cases, kernel-zig/src/tests.zig "v8Message"; two link failures), and
// <dir>/kernel.sha256: the kernel wasm the fixtures were made with.
//
//   node --experimental-strip-types --no-warnings host-go/fixtures/calls.ts <dir> [<dir>…]
import { closeSync, existsSync, openSync, readdirSync, readFileSync, statSync, writeFileSync, writeSync } from "node:fs";
import { createHash } from "node:crypto";
import { dirname, join, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import * as dagCbor from "@ipld/dag-cbor";
// @ts-ignore: the shim is plain JS
import { Kernel, MemoryStore, readBundle, codecOf } from "../../kernel-zig/web/kernel.js";

const ROOT = resolve(dirname(fileURLToPath(import.meta.url)), "../..");
const KERNEL_WASM = process.env.SKEIN_KERNEL_WASM || join(ROOT, "kernel-zig/zig-out/web/skein-kernel.wasm");
const CHAIN_SET = "host/chain";
const enc = new TextEncoder();
const dec = new TextDecoder();
const hex = (b: Uint8Array | null | undefined) => (b ? Buffer.from(b).toString("hex") : "null");
const eq = (a: Uint8Array | null | undefined, b: Uint8Array | null | undefined) => (a == null && b == null) || (!!a && !!b && Buffer.compare(Buffer.from(a), Buffer.from(b)) === 0);
const cat = (...bs: Uint8Array[]) => { const o = new Uint8Array(bs.reduce((n, b) => n + b.length, 0)); let i = 0; for (const b of bs) { o.set(b, i); i += b.length; } return o; };

// ------------------------------------------------------------ records

function readLp(buf: Uint8Array): Array<Record<string, any>> {
  const out: Array<Record<string, any>> = [];
  const d = new DataView(buf.buffer, buf.byteOffset, buf.byteLength);
  for (let i = 0; i < buf.length;) { const n = d.getUint32(i, true); i += 4; out.push(dagCbor.decode(buf.subarray(i, i + n)) as Record<string, any>); i += n; }
  return out;
}

class Out {
  fd: number;
  constructor(path: string) { this.fd = openSync(path, "w"); }
  put(r: unknown) { const b = dagCbor.encode(r); const n = Buffer.alloc(4); n.writeUInt32LE(b.length); writeSync(this.fd, n); writeSync(this.fd, b); }
  close() { if (this.fd >= 0) closeSync(this.fd); this.fd = -1; }
}

// ------------------------------------------------------------ stores: kernel.js's MemoryStore with the chain exception

/** A set as the worker's SqliteSetStore reads it: its own blocks, then host/chain's (none for host/chain itself). */
class SetStore extends MemoryStore {
  chain?: SetStore;
  constructor(chain?: SetStore, o: { readOnly?: boolean } = {}) { super(o); this.chain = chain; }
  getBlock(cid: Uint8Array) { return super.getBlock(cid) ?? this.chain?.getBlock(cid); }
}

/** The blocks a set and the chain set hold together, and the set's pointers: what a bundle of it holds. */
function contentOf(s: SetStore): string {
  const blocks = new Map<string, string>();
  for (const [k, v] of (s as any).blocks as Map<string, Uint8Array>) blocks.set(Buffer.from(k, "latin1").toString("hex"), hex(v));
  if (s.chain) for (const [k, v] of (s.chain as any).blocks as Map<string, Uint8Array>) blocks.set(Buffer.from(k, "latin1").toString("hex"), hex(v));
  const ptrs = [...((s as any).pointers as Map<string, Uint8Array>)].map(([n, c]) => `${n}=${hex(c)}`).sort();
  return [...[...blocks].sort(([a], [b]) => (a < b ? -1 : a > b ? 1 : 0)).map(([k, v]) => `${k}:${v}`), "--", ...ptrs].join("\n");
}
function bundleContent(buf: Uint8Array): string {
  const s = readBundle(buf, new SetStore());
  return contentOf(s);
}

// ------------------------------------------------------------ the traced kernel

type Rec = { m: number; ns: string; fn: string; args: unknown[]; in?: Uint8Array; out?: Uint8Array; ret?: unknown };
let sink: ((r: Rec) => void) | undefined;
/** The live run's clock per machine (record.ts now.json): now_ms answers from it, so the step lines are the same. */
let clocks: Map<number, number[]> | undefined;
const sha = (b: Uint8Array) => new Uint8Array(createHash("sha256").update(b).digest());

/** In bytes an import reads from kernel memory before it runs, by function (I.4 calls.bin). */
const INS: Record<string, (k: any, a: number[]) => Uint8Array> = {
  "skein_store.get": (k, a) => k.bytesAt(a[1], a[2]).slice(),
  "skein_store.has": (k, a) => k.bytesAt(a[1], a[2]).slice(),
  "skein_store.put": (k, a) => cat(k.bytesAt(a[1], a[2]), k.bytesAt(a[3], a[4])),
  "skein_store.pointer_get": (k, a) => k.bytesAt(a[1], a[2]).slice(),
  "skein_store.pointer_set": (k, a) => cat(k.bytesAt(a[1], a[2]), k.bytesAt(a[3], a[4])),
  "skein_engine.compile": (k, a) => cat(sha(k.bytesAt(a[0], a[1])), k.bytesAt(a[2], a[3])),
  "skein_engine.run": (k, a) => k.bytesAt(a[2], a[3]).slice(),
  "skein_engine.mem_write": (k, a) => k.bytesAt(a[3], a[2]).slice(),
  "skein_peer.request": (k, a) => cat(k.bytesAt(a[0], a[1]), k.bytesAt(a[2], a[3])),
  "skein_peer.notify": (k, a) => cat(k.bytesAt(a[0], a[1]), k.bytesAt(a[2], a[3])),
};
/** Out bytes an import writes into kernel memory: [where, how many], read after it ran. */
const OUTS: Record<string, (k: any, a: number[]) => [number, number]> = {
  "skein_store.take": (k, a) => [a[0], k.held.length],
  "skein_peer.take": (k, a) => [a[0], k.held.length],
  "skein_engine.mem_read": (_k, a) => [a[3], a[2]],
  "skein_engine.error_take": (k, a) => [a[0], enc.encode(k.engineError).length],
};

class Traced extends Kernel {
  m = 0;
  imports() {
    const base = super.imports() as Record<string, Record<string, (...a: any[]) => any>>;
    const k = this as any;
    const out: Record<string, Record<string, (...a: any[]) => any>> = {};
    for (const [ns, fns] of Object.entries(base)) {
      out[ns] = {};
      for (const [fn, f] of Object.entries(fns)) {
        const name = `${ns}.${fn}`;
        const g = fn === "now_ms" ? () => { const q = clocks?.get(k.m); if (!q) return f(); if (!q.length) throw new Error(`m${k.m}: the recorded clock ran out`); return q.shift(); } : f;
        out[ns]![fn] = (...args: any[]) => {
          if (!sink) return g(...args);
          const r: Rec = { m: k.m, ns, fn, args: fn === "now_ms" ? [] : args };
          try { const i = INS[name]?.(k, args); if (i) r.in = i; } catch { /* unreadable: no in */ }
          const where = OUTS[name]?.(k, args);
          let ret: unknown;
          try { ret = g(...args); } catch (e) { sink(r); throw e; }
          if (where) { try { r.out = k.bytesAt(where[0], where[1]).slice(); } catch { /* none */ } }
          if (ret !== undefined && fn !== "now_ms") r.ret = ret;
          sink(r);
          return ret;
        };
      }
    }
    return out;
  }
  /** After construction: every export the shim calls, traced (the memory passes through). */
  traceExports() {
    const k = this as any;
    const raw = k.instance.exports;
    const x: Record<string, unknown> = { memory: raw.memory };
    for (const [name, f] of Object.entries(raw)) {
      if (typeof f !== "function") { x[name] = f; continue; }
      x[name] = (...args: any[]) => {
        if (!sink) return (f as any)(...args);
        const r: Rec = { m: k.m, ns: "export", fn: name, args };
        let ap = 0;
        if (name === "skein_host_call") { ap = raw.skein_args() >>> 0; r.in = new Uint8Array(raw.memory.buffer, ap, 8 * args[2]).slice(); }
        let ret: unknown;
        try { ret = (f as any)(...args); } catch (e) { sink(r); throw e; }
        if (name === "skein_host_call" && ret === 0) r.out = new Uint8Array(raw.memory.buffer, ap, 8).slice();
        if (ret !== undefined) r.ret = ret;
        sink(r);
        return ret;
      };
    }
    k.x = x;
  }
}

// ------------------------------------------------------------ a case

function replayCase(dir: string, module: WebAssembly.Module): void {
  const records = readLp(readFileSync(join(dir, "frames.bin")));
  const calls = new Out(join(dir, "calls.bin"));
  sink = (r) => calls.put(r);
  const sets = new Map<string, SetStore>();
  const chain = () => { let c = sets.get(CHAIN_SET); if (!c) { c = new SetStore(); sets.set(CHAIN_SET, c); } return c; };
  const setOf = (name: string) => { let s = sets.get(name); if (!s) { s = name === CHAIN_SET ? chain() : new SetStore(chain()); sets.set(name, s); } return s; };
  const order: string[] = [];
  const loaded = new Set<string>();
  const machines = new Map<number, { k: Traced; set: string; mode: string; dead: boolean }>();
  // Per machine, what it will be told and asked, in order.
  const notices = new Map<number, Array<Record<string, any>>>();
  const wallets = new Map<number, Array<Record<string, any>>>();
  for (const r of records) {
    if (r.t === "notice") (notices.get(r.m) ?? notices.set(r.m, []).get(r.m)!).push(r);
    if (r.t === "wallet") (wallets.get(r.m) ?? wallets.set(r.m, []).get(r.m)!).push(r);
  }
  let problem: string | undefined;
  // A failure inside a kernel callback may be swallowed by kernel.js (a notify's): kept, and checked after each record.
  const fail = (why: string): never => { problem ??= why; calls.close(); throw new Error(`${dir}: the harness is wrong: ${problem}`); };
  const timings: Array<{ m: number; op: string; ms: number }> = [];
  clocks = new Map(Object.entries(JSON.parse(readFileSync(join(dir, "now.json"), "utf8")) as Record<string, number[]>).map(([m, v]) => [Number(m), v]));

  for (const [idx, r] of records.entries()) {
    if (problem) fail(problem);
    const at = `record ${idx} (${r.t} m${r.m})`;
    if (r.t === "open") {
      const s = setOf(r.set);
      const before = readFileSync(join(dir, `m${r.m}`, "before.bundle"));
      if (!loaded.has(r.set)) { readBundle(before, s); loaded.add(r.set); order.push(r.set); }
      else if (contentOf(s) !== bundleContent(before)) fail(`${at}: set ${r.set} differs from its before.bundle`);
      const m = r.m as number;
      const peers = {
        request: (op: string, v: Uint8Array) => {
          const w = wallets.get(m)?.shift();
          if (!w) fail(`m${m}: an unrecorded request ${op}`);
          if (!eq(w!.req, v)) fail(`m${m}: request ${op} differs`);
          return w!.ans ? { ok: w!.ans } : { error: w!.error };
        },
        notify: (op: string, v: unknown) => {
          const n = notices.get(m)?.shift();
          const b = typeof v === "string" ? enc.encode(v) : (v as Uint8Array);
          if (!n) fail(`m${m}: an unrecorded notice ${op} ${typeof v === "string" ? v : ""}`);
          if (n!.op !== op || !eq(n!.v, b)) fail(`m${m}: notice ${op} differs: ${typeof v === "string" ? v : hex(b)} vs ${dec.decode(n!.v)}`);
          if (op === "panic") machines.get(m)!.dead = true;
        },
      };
      const k = new Traced(module, { stores: { 1: s }, peers });
      k.m = m;
      k.traceExports();
      machines.set(m, { k, set: r.set, mode: r.mode, dead: false });
      if (r.mode === "chain") {
        const net = k.push(r.network ?? "main");
        try { k.check(k.x.skein_open_chain(1, net[0], net[1])); } finally { k.release(net); }
      } else k.open(1);
      continue;
    }
    if (r.t === "call") {
      const mc = machines.get(r.m)!;
      const k = mc.k;
      const f = dagCbor.decode(r.frame) as { op: string };
      let reply: Uint8Array;
      let drain = false;
      const t0 = performance.now();
      try {
        switch (f.op) {
          case "start": reply = k.start(); drain = true; break;
          case "drain": reply = k.drain(); break;
          case "idle": reply = dagCbor.encode({ ok: null }); break;
          case "stop": reply = dagCbor.encode({ ok: null }); break;
          case "chain-import": fail(`${at}: chain-import is not replayed (no case has one)`); break;
          default: reply = k.call(r.frame);
        }
      } catch (e) {
        reply = dagCbor.encode({ error: `${f.op}: ${(e as Error)?.message ?? String(e)}` });
      }
      if (!eq(reply!, r.reply)) fail(`${at} ${f.op}: reply ${hex(reply!).slice(0, 400)} vs recorded ${hex(r.reply).slice(0, 400)}`);
      const st = mc.mode === "instance" ? (setOf(mc.set) as any).pointers.get("state") ?? null : null;
      if (mc.mode === "instance" && !eq(st, r.state)) fail(`${at} ${f.op}: state ${hex(st)} vs recorded ${hex(r.state)}`);
      if (drain) { try { k.drain(); } catch { /* the worker's drain after a start: its reply is no one's */ } }
      timings.push({ m: r.m, op: f.op, ms: performance.now() - t0 });
      continue;
    }
    if (r.t === "close") {
      const mc = machines.get(r.m)!;
      const after = readFileSync(join(dir, `m${r.m}`, "after.bundle"));
      if (contentOf(setOf(mc.set)) !== bundleContent(after)) fail(`${at}: set ${mc.set} differs from its after.bundle`);
      continue;
    }
  }
  if (problem) fail(problem);
  for (const [m, q] of notices) if (q.length) fail(`m${m}: ${q.length} recorded notices never came (first ${q[0]!.op} ${dec.decode(q[0]!.v)})`);
  for (const [m, q] of wallets) if (q.length) fail(`m${m}: ${q.length} recorded wallet requests never came`);

  // Replay of each instance set (first-open order): kernel.js replayInto, src read-only.
  let next = Math.max(0, ...machines.keys()) + 1;
  const replays: Array<{ set: string; m: number; report: string }> = [];
  for (const name of order) {
    if (name === CHAIN_SET) continue;
    const final = setOf(name);
    const src = new SetStore(chain(), { readOnly: true });
    (src as any).blocks = new Map((final as any).blocks);
    (src as any).pointers = new Map((final as any).pointers);
    const dst = new SetStore(chain());
    const k = new Traced(module, { stores: { 1: src, 2: dst } });
    k.m = next++;
    k.traceExports();
    for (const [cid, bytes] of src.entries()) if (codecOf(cid) === 0x55) dst.putBlock(cid, bytes);
    const t0 = performance.now();
    let report: string;
    try { report = k.replay(1, 2); } catch (e) { report = `error: ${(e as Error).message}`; }
    timings.push({ m: k.m, op: "replay", ms: performance.now() - t0 });
    replays.push({ set: name, m: k.m, report });
  }
  for (const [m, q] of clocks) if (q.length) fail(`m${m}: ${q.length} recorded clock values never asked for`);
  sink = undefined;
  clocks = undefined;
  calls.close();
  writeFileSync(join(dir, "replays.json"), JSON.stringify(replays, null, 1));
  writeFileSync(join(dir, "kjs-timings.json"), JSON.stringify(timings));
  console.log(`${dir}: ${records.length} records, ${machines.size} machines, ${replays.length} replays, calls.bin ${statSync(join(dir, "calls.bin")).size} bytes: equal to the live run`);
}

// ------------------------------------------------------------ engine texts (L.1, L.6)

/** A module exporting f: () -> () with `body` (kernel-zig/src/tests.zig's trap cases' shape). */
function fModule(body: number[], o: { mem?: boolean; table?: boolean } = {}): Uint8Array {
  const b = [0, 0x61, 0x73, 0x6d, 1, 0, 0, 0, 1, 4, 1, 0x60, 0, 0, 3, 2, 1, 0];
  if (o.table) b.push(4, 4, 1, 0x70, 0, 1);
  if (o.mem) b.push(5, 3, 1, 0, 1);
  b.push(7, 5, 1, 1, 0x66, 0, 0);
  const code = body.length + 2;
  b.push(10, code + 2, 1, code, 0, ...body, 0x0b);
  return new Uint8Array(b);
}

/** A module importing `imports` (kind 0 func of type ()->(), 2 memory min 1) and exporting f: () -> () (empty). */
function importModule(imports: Array<[string, string, number]>): Uint8Array {
  const b = [0, 0x61, 0x73, 0x6d, 1, 0, 0, 0, 1, 4, 1, 0x60, 0, 0];
  const sec: number[] = [imports.length];
  let funcs = 0;
  for (const [m, n, kind] of imports) {
    sec.push(m.length, ...enc.encode(m), n.length, ...enc.encode(n), kind);
    if (kind === 0) { sec.push(0); funcs++; } else sec.push(0, 1);
  }
  b.push(2, sec.length, ...sec);
  b.push(3, 2, 1, 0);
  b.push(7, 5, 1, 1, 0x66, 0, funcs);
  b.push(10, 4, 1, 2, 0, 0x0b);
  return new Uint8Array(b);
}

function engineTexts(dir: string, module: WebAssembly.Module): void {
  const cases: Array<{ name: string; module: Uint8Array }> = [
    { name: "unreachable", module: fModule([0x00]) },
    { name: "divide by zero", module: fModule([0x41, 1, 0x41, 0, 0x6d, 0x1a]) },
    { name: "integer overflow", module: fModule([0x41, 0x80, 0x80, 0x80, 0x80, 0x78, 0x41, 0x7f, 0x6d, 0x1a]) },
    { name: "memory out of bounds", module: fModule([0x41, 0x7f, 0x28, 2, 0, 0x1a], { mem: true }) },
    { name: "bad conversion", module: fModule([0x43, 0, 0, 0xc0, 0x7f, 0xa8, 0x1a]) },
    { name: "indirect call to null", module: fModule([0x41, 0, 0x11, 0, 0], { table: true }) },
    { name: "table out of bounds", module: fModule([0x41, 5, 0x11, 0, 0], { table: true }) },
    { name: "stack overflow", module: fModule([0x10, 0]) },
    { name: "returns", module: fModule([]) },
    { name: "link: a memory import beside a function import of its module", module: importModule([["env", "g", 0], ["env", "memory", 2]]) },
    { name: "link: a memory import of a module with no function import", module: importModule([["env", "g", 0], ["mem", "memory", 2]]) },
  ];
  const o = new Out(join(dir, "traps.bin"));
  for (const c of cases) {
    const k = new Kernel(module, {}) as any;
    const h = k.compile(c.module, new Uint8Array());
    let code: number, error = "";
    if (h < 0) { code = -100; error = k.engineError; }
    else {
      const id = k.instantiate(h);
      if (id < 0) { code = -101; error = k.engineError; }
      else { code = k.run(id, false, "f"); error = k.engineError; }
    }
    o.put({ name: c.name, module: c.module, entry: "f", code, error });
    console.log(`engine text: ${c.name}: ${code} ${JSON.stringify(error)}`);
  }
  o.close();
}

// ------------------------------------------------------------ main

const roots = process.argv.slice(2);
if (!roots.length) { console.error("usage: calls.ts <dir>…"); process.exit(2); }
const wasm = readFileSync(KERNEL_WASM);
const module = new WebAssembly.Module(wasm);
for (const root of roots) {
  writeFileSync(join(root, "kernel.sha256"), `${createHash("sha256").update(wasm).digest("hex")}\n`);
  engineTexts(root, module);
  const dirs = readdirSync(root).map((n) => join(root, n)).filter((d) => existsSync(join(d, "frames.bin"))).sort();
  for (const d of dirs) replayCase(d, module);
}

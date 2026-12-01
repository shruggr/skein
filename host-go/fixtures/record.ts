// GH1 capture (plan-go-host.md D "GH1", I.4): a `--import` preload that records what the Node host's
// main thread and each wasm kernel worker (src/host/wasm-worker.ts) say to each other, while an
// unchanged test of src/host runs. Nothing under src/ is edited: the preload replaces
// `node:worker_threads`'s Worker on the main thread (module.syncBuiltinESMExports, before
// src/host/wasm-kernel.ts is loaded) and, in each worker (the preload runs there too), wraps the
// port's postMessage and Atomics.wait.
//
//   SKEIN_RECORD_DIR=<dir> node --experimental-strip-types --no-warnings \
//     --import ./host-go/fixtures/record.ts --test src/host/<x>.test.ts
//
// One CASE per host database (a test host: its own home, its own SQLite file), in the order the
// process first opens a machine over it: <dir>/<test file stem>-<k>/
//   frames.bin       I.4: length-prefixed (u32le) dag-cbor records in the main thread's order —
//                    {t:"open", m, mode, set, network?}  a machine's worker made
//                    {t:"call", m, frame, reply, state}  a frame sent (recorded at the send) and its
//                                                       reply; state: the set's `state` pointer as the
//                                                       worker read it when it posted the reply (null:
//                                                       none) — read in the worker, so a `start`'s state
//                                                       is the one before its drain, deterministically
//                    {t:"notice", m, op, v}             emit | answered | say | panic (say and panic as
//                                                       the UTF-8 of the text the host got)
//                    {t:"wallet", m, req, ans | error}  the kernel's `wallet` request and its answer, the
//                                                       dag-cbor bytes each way (read in the worker)
//                    {t:"close", m}                     the worker exited
//   m<m>/before.bundle, m<m>/after.bundle  I.2's bundle of the machine's set (with host/chain's
//                    blocks for an instance's set) as SQLite held it when the worker was made / when it
//                    exited
//   timings.json     [{m, op, ms}] each call's send-to-reply time on the main thread (the live run)
//   now.json         {"<m>": [ms, …]} every value kernel.js's `skein_peer.now_ms` handed the machine's
//                    kernel, in order (read in the worker): a step line's duration is made of them
//                    (plan L.7), so a replay that answers the same values says the same lines
import { createRequire, syncBuiltinESMExports } from "node:module";
import { mkdirSync, writeFileSync } from "node:fs";
import { basename, dirname, join, resolve } from "node:path";
import { fileURLToPath, pathToFileURL } from "node:url";
import { DatabaseSync } from "node:sqlite";
import * as dagCbor from "@ipld/dag-cbor";

const require = createRequire(import.meta.url);
const wt = require("node:worker_threads") as typeof import("node:worker_threads");
const CHAIN_SET = "host/chain";
const enc = new TextEncoder();
const dec = new TextDecoder();

type WorkerData = { db: string; set: string; mode: "instance" | "chain"; network?: string; control: SharedArrayBuffer; data: SharedArrayBuffer };
const isKernelWorker = (d: unknown): d is WorkerData => {
  const w = d as Partial<WorkerData> | undefined;
  return !!w && typeof w.db === "string" && typeof w.set === "string" && (w.mode === "instance" || w.mode === "chain") && w.control instanceof SharedArrayBuffer;
};

/** I.2's bundle of `set` in the host database `db` (blocks in CID byte order; the chain set's too for an instance's set; its pointers by name). */
export function bundleOf(db: string, set: string): Uint8Array {
  let d: DatabaseSync;
  try { d = new DatabaseSync(db, { readOnly: true }); } catch { return new Uint8Array(4); }
  try { return bundleOn(d, set); } finally { d.close(); }
}

function bundleOn(d: DatabaseSync, set: string): Uint8Array {
  {
    let blocks: Array<{ cid: Uint8Array; bytes: Uint8Array }> = [];
    let ptrs: Array<{ name: string; cid: Uint8Array }> = [];
    try {
      blocks = (set === CHAIN_SET
        ? d.prepare(`SELECT DISTINCT b.cid AS cid, b.bytes AS bytes FROM members m JOIN blocks b ON b.cid = m.cid WHERE m."set" = ? ORDER BY b.cid`).all(set)
        : d.prepare(`SELECT DISTINCT b.cid AS cid, b.bytes AS bytes FROM members m JOIN blocks b ON b.cid = m.cid WHERE m."set" = ? OR m."set" = ? ORDER BY b.cid`).all(set, CHAIN_SET)) as typeof blocks;
      ptrs = d.prepare(`SELECT name, cid FROM pointers WHERE "set" = ? ORDER BY name`).all(set) as typeof ptrs;
    } catch { /* no tables yet: empty */ }
    const parts: Buffer[] = [];
    const put = (b: Uint8Array) => { const n = Buffer.alloc(4); n.writeUInt32LE(b.length); parts.push(n, Buffer.from(b)); };
    for (const r of blocks) { put(new Uint8Array(r.cid)); put(new Uint8Array(r.bytes)); }
    parts.push(Buffer.alloc(4));
    for (const p of ptrs) { put(enc.encode(p.name)); put(new Uint8Array(p.cid)); }
    return Buffer.concat(parts);
  }
}

function lp(records: unknown[]): Uint8Array {
  const parts: Buffer[] = [];
  for (const r of records) { const b = dagCbor.encode(r); const n = Buffer.alloc(4); n.writeUInt32LE(b.length); parts.push(n, Buffer.from(b)); }
  return Buffer.concat(parts);
}

const copy = (b: unknown): Uint8Array => b instanceof Uint8Array ? new Uint8Array(b) : typeof b === "string" ? enc.encode(b) : new Uint8Array();

if (wt.isMainThread) {
  const DIR = process.env.SKEIN_RECORD_DIR;
  if (DIR) {
    const file = process.argv.find((a) => /\.test\.ts$/.test(a)) ?? process.argv.find((a) => /\.ts$/.test(a) && !/record\.ts$/.test(a)) ?? "case";
    const stem = basename(file).replace(/(\.test)?\.ts$/, "");
    type CallRec = { t: "call"; m: number; frame: Uint8Array; reply: Uint8Array | null; state: Uint8Array | null };
    type Case = { dir: string; records: Array<Record<string, unknown>>; nextM: number; timings: Array<{ m: number; op: string; ms: number }>; now: Record<string, number[]> };
    const cases = new Map<string, Case>();
    const caseOf = (db: string): Case => {
      let c = cases.get(db);
      if (!c) { c = { dir: join(DIR, `${stem}-${cases.size + 1}`), records: [], nextM: 0, timings: [], now: {} }; cases.set(db, c); mkdirSync(c.dir, { recursive: true }); }
      return c;
    };
    const Base = wt.Worker;
    class RecWorker extends Base {
      constructor(filename: string | URL, options?: import("node:worker_threads").WorkerOptions) {
        const wd = options?.workerData;
        const rec = isKernelWorker(wd);
        let c: Case | undefined, m = 0;
        if (rec) {
          c = caseOf(wd.db);
          m = ++c.nextM;
          mkdirSync(join(c.dir, `m${m}`), { recursive: true });
          writeFileSync(join(c.dir, `m${m}`, "before.bundle"), bundleOf(wd.db, wd.set));
          c.records.push({ t: "open", m, mode: wd.mode, set: wd.set, ...(wd.mode === "chain" ? { network: wd.network ?? "main" } : {}) });
        }
        super(filename, options);
        if (!rec || !c) return;
        const cs = c;
        const pending = new Map<number, { r: CallRec; t0: number; op: string }>();
        let gotAfter = false;
        const post = this.postMessage.bind(this);
        this.postMessage = (msg: unknown, transfer?: readonly import("node:worker_threads").Transferable[]) => {
          const x = msg as { id?: number; frame?: Uint8Array };
          if (typeof x?.id === "number" && x.frame instanceof Uint8Array) {
            const r: CallRec = { t: "call", m, frame: copy(x.frame), reply: null, state: null };
            cs.records.push(r);
            let op = "?";
            try { op = String((dagCbor.decode(x.frame) as { op?: unknown }).op); } catch { /* not ours to judge */ }
            pending.set(x.id, { r, t0: performance.now(), op });
          }
          return post(msg, transfer as never);
        };
        this.on("message", (msg: Record<string, unknown>) => {
          if (msg?.__rec === "state") {
            const p = pending.get(msg.__re as number);
            if (p) p.r.state = msg.cid ? copy(msg.cid) : null;
            (cs.now[String(m)] ??= []).push(...(msg.now as number[]));
            return;
          }
          if (msg?.__rec === "after") { gotAfter = true; writeFileSync(join(cs.dir, `m${m}`, "after.bundle"), copy(msg.bundle)); return; }
          if (msg?.__rec === "wallet") { cs.records.push({ t: "wallet", m, req: copy(msg.req), ...(msg.ok ? { ans: copy(msg.ans) } : { error: String(msg.error) }) }); return; }
          if (typeof msg?.re === "number") {
            const p = pending.get(msg.re);
            if (p) { p.r.reply = copy(msg.frame); pending.delete(msg.re); cs.timings.push({ m, op: p.op, ms: performance.now() - p.t0 }); }
            return;
          }
          if (typeof msg?.notify === "string") cs.records.push({ t: "notice", m, op: msg.notify, v: copy(msg.v) });
        });
        this.once("exit", () => {
          if (!gotAfter) writeFileSync(join(cs.dir, `m${m}`, "after.bundle"), bundleOf(wd.db, wd.set));
          cs.records.push({ t: "close", m });
        });
      }
    }
    wt.Worker = RecWorker as typeof wt.Worker;
    syncBuiltinESMExports();
    process.on("exit", () => {
      for (const c of cases.values()) {
        writeFileSync(join(c.dir, "frames.bin"), lp(c.records));
        writeFileSync(join(c.dir, "timings.json"), JSON.stringify(c.timings));
        writeFileSync(join(c.dir, "now.json"), JSON.stringify(c.now));
      }
    });
  }
} else if (process.env.SKEIN_RECORD_DIR && isKernelWorker(wt.workerData)) {
  // In a kernel worker: the state pointer beside each reply, the wallet pairs.
  const d = wt.workerData as WorkerData;
  const port = wt.parentPort!;
  const post = port.postMessage.bind(port);
  let rdb: DatabaseSync | undefined;
  let req: Uint8Array | undefined;
  let op = "", panicked = false;
  // kernel.js's clock as its kernel saw it (the same module instance wasm-worker.ts imports).
  const clock: number[] = [];
  const km = await import(pathToFileURL(resolve(dirname(fileURLToPath(import.meta.url)), "../../kernel-zig/web/kernel.js")).href) as { Kernel: { prototype: { imports(): Record<string, Record<string, () => number>> } } };
  const imports = km.Kernel.prototype.imports;
  km.Kernel.prototype.imports = function (this: unknown) {
    const o = imports.call(this);
    const now = o.skein_peer!.now_ms!;
    o.skein_peer!.now_ms = () => { const v = now(); clock.push(v); return v; };
    return o;
  };
  const conn = (): DatabaseSync => (rdb ??= new DatabaseSync(d.db, { readOnly: true }));
  const statePointer = (): Uint8Array | null => {
    try {
      conn();
      const r = rdb.prepare(`SELECT cid FROM pointers WHERE "set" = ? AND name = 'state'`).get(d.set) as { cid: Uint8Array } | undefined;
      return r ? new Uint8Array(r.cid) : null;
    } catch { return null; }
  };
  port.postMessage = (msg: unknown, transfer?: readonly import("node:worker_threads").Transferable[]) => {
    const x = msg as { re?: number; request?: string; v?: Uint8Array };
    if (typeof x?.re === "number") {
      post({ __rec: "state", __re: x.re, cid: statePointer(), now: clock.splice(0) });
      // The worker ends after this reply: the set as it holds it now (read on this thread's own
      // connection, opened earlier, which keeps the file even when a test has removed its home).
      if (op === "stop" || panicked) post({ __rec: "after", bundle: bundleOn(conn(), d.set) });
    }
    if (typeof (x as { notify?: string })?.notify === "string" && (x as { notify?: string }).notify === "panic") panicked = true;
    if (typeof x?.request === "string") req = copy(x.v);
    return post(msg, transfer as never);
  };
  const on = port.on.bind(port);
  port.on = ((ev: string, f: (m: unknown) => void) => on(ev as "message", ev === "message" ? (m: unknown) => {
    const fr = (m as { frame?: Uint8Array })?.frame;
    try { op = fr ? String((dagCbor.decode(fr) as { op?: unknown }).op) : ""; } catch { op = ""; }
    f(m);
  } : f)) as typeof port.on;
  const wait = Atomics.wait;
  Atomics.wait = function (ta: Int32Array, index: number, value: number, timeout?: number) {
    const r = wait.call(Atomics, ta, index, value, timeout);
    if (req && ta.buffer === d.control) {
      const ctrl = new Int32Array(d.control);
      const bytes = new Uint8Array(d.data, 0, ctrl[2]!).slice();
      post(ctrl[1] === 0 ? { __rec: "wallet", req, ok: true, ans: bytes } : { __rec: "wallet", req, ok: false, error: dec.decode(bytes) });
      req = undefined;
    }
    return r;
  } as typeof Atomics.wait;
}

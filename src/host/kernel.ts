// One instance's kernel as the router holds it (#33, #158): the frames of the host's one
// `skein-kernel host` process (kernel-zig/src/host.zig), length-prefixed dag-cbor
// (kernel-zig/src/ipc.zig), tagged with the instance's handle `h`. skein next: the
// one-process-per-instance `serve` mode is gone; `KernelHost` (RocksDB sets) and `WasmKernel`
// (wasm-kernel.ts: the kernel as a wasm module on a worker thread, over a set of the host's SQLite
// database — what the npm package runs) are the two ways a host runs kernels. Their surface is
// `KernelSurface`; the frames are listed in kernel-zig/README.md ("The host surface").

import { spawn, type ChildProcess } from "node:child_process";
import { mkdirSync } from "node:fs";
import { dirname, join, resolve as resolvePath } from "node:path";
import { fileURLToPath } from "node:url";
import { WalletWireProcessor, type WalletInterface } from "@bsv/sdk";
import type { CID } from "multiformats/cid";
import { decode, encode } from "../runtime/cid.ts";
import { parseRocksSpec } from "../runtime/index-store.ts";
import type { Entry } from "../runtime/log.ts";
import type { Stamp } from "../runtime/syscalls.ts";
import { now as clockNow } from "./clock.ts";
import { NotFound, Rejected, type Store } from "../runtime/store.ts";
import type { Outgoing } from "./providers.ts";

const ROOT = resolvePath(dirname(fileURLToPath(import.meta.url)), "../..");
/** The kernel binary: $SKEIN_KERNEL_BIN, else kernel-zig's release build. */
export const KERNEL_BIN = process.env.SKEIN_KERNEL_BIN || join(ROOT, "kernel-zig/zig-out/bin/skein-kernel");

type Frame = Record<string, unknown>;

// ---------------------------------------------------------------- CHECK and COMMIT (SPEC.md section 4)

/** A request record (kernel-zig/src/log.zig): the payload, and the signature when its sender is proven. */
export interface RequestRecord {
  kind: "request";
  payload: { method: string; path: string; query: string; headers: Record<string, string>; body: Uint8Array };
  /** brc104: {scheme, version, identityKey: bytes(33), nonce, yourNonce, requestId (base64), signature: bytes}
   *  signed: {scheme, sender: bytes(33), recipient: bytes(33), nonce: bytes, signature: bytes}. Absent: content-proven. */
  signature?: Record<string, unknown>;
}
/** What a handler answers, and what a kernel operation returns (body dag-cbor {done} | {refused}). */
export type Answer = { status: number; type?: string; headers?: Record<string, string>; body: Uint8Array };
/** A refusal: nothing was stored or logged. */
export type Refusal = { status: number; code?: string; reason: string; principal?: Uint8Array; fuel: number };
/** The READY package CHECK hands back, for COMMIT (the host carries it between the two calls, untouched). */
/** The READY package CHECK made (opaque to the host; `base` when the route starts past 0, K2-3). */
export type Ready = Record<string, unknown> & { kind: "ready"; base?: number };
/** CHECK's outcome: refused (nothing written), READY, or a read row's answer (nothing written). */
export type CheckResult = { refused: Refusal } | { ready: Ready } | { read: { answer: Answer; fuel: number; principal?: Uint8Array } };
/** COMMIT's outcome: the entry written and its step run (the handler's answer when it came to rest), or refused. */
export type CommitResult = { committed: { entry: CID; state: "finished" | "errored" | "waiting" | "kernel" | "none"; thread?: CID; answer?: Answer } } | { refused: Refusal };
/** The `answered` notice: a request's thread came to rest after its COMMIT returned. */
export type Answered = { entry: CID; thread: CID; state: string; answer?: Answer };
/** The host chain as the kernel answers it (#156): its record's CID and tip; `headers`/`chain-import` also count. */
export type HostChainTip = { root: CID; height: number; hash: string; added?: number; replaced?: number };

/** A kernel call's answer (#40): the program's stdout, or its error; the fuel it used either way. */
export type CallAnswer = { ok: true; result: Uint8Array; fuel: number } | { ok: false; error: string; fuel: number };

export interface KernelOptions {
  /** The store file (the kernel gets SKEIN_DB). */
  db: string;
  handle: string;
  domain: string;
  /** Answers the kernel's `wallet` frames: the instance's signer. Absent: every wallet call fails. */
  wallet?: WalletInterface;
  /** An event the kernel hands over to carry out (the `emit` notice: a broadcast, a fact, a membership declaration). Absent: dropped. */
  emit?(o: Outgoing): void;
  /** The `answered` notice: a request's thread came to rest after its COMMIT returned. */
  answered?(a: Answered): void;
  /** Log lines (the kernel's stderr and this side's notes). */
  log?(line: string): void;
  /** The process exited (code or signal). */
  exited?(code: number | null, signal: string | null): void;
  /** Environment for the process, added to this one's. */
  env?: Record<string, string | undefined>;
  command?: string;
}

/**
 * What the router holds of an instance's kernel, whichever process runs it (#158): the frames
 * above, as calls. `call` is the transport's; the rest is built on it.
 */
export abstract class KernelSurface {
  abstract readonly o: KernelOptions;
  /** Pending calls in both directions: the router stops a kernel only when this is 0. */
  busy = 0;
  last = Date.now();
  gone = false;
  /** The kernel process's pid (a hosted instance's: the host process's). */
  abstract get pid(): number | undefined;
  abstract call(op: string, v?: unknown): Promise<unknown>;
  /** Print the ready line (`skein runtime <identity> (<handle>@<domain>) · pid …`). */
  abstract running(identity: string): Promise<void>;
  abstract stop(killAfterMs?: number): Promise<void>;
  abstract exited(): Promise<void>;

  readonly store = {
    get: async (cid: CID) => { const v = await this.call("get", cid); if (v === null || v === undefined) throw new NotFound(cid.toString()); return v; },
    put: async (value: unknown) => await this.call("put", value) as CID,
    has: async (cid: CID) => (await this.call("get", cid)) != null,
    log: {
      tip: async () => (await this.call("tip") as CID | null) ?? undefined,
      append: async (entry: Entry) => await this.call("append", entry) as CID,
    },
  } as unknown as Store;

  /** Any block, whatever its codec. */
  async hasBlock(cid: CID): Promise<boolean> { return await this.call("has", cid) === true; }
  /** A block minted elsewhere (git-raw, raw, dag-cbor, bitcoin-*), hash-checked by the kernel (#4: the loader's pre-fill). */
  async putBlock(cid: CID, bytes: Uint8Array): Promise<void> { await this.call("putblock", { cid, bytes }); }
  /** Adopt a checkpoint's state record (its blocks put first) as this empty store's state (#4). */
  async restore(state: CID): Promise<void> { await this.call("restore", state); }
  /** The route table as it stands: its chain's tip (the change key; null before the genesis is processed) and its rows. */
  async routes(): Promise<{ tip: CID | null; rows: Record<string, unknown>[] }> { return await this.call("routes") as { tip: CID | null; rows: Record<string, unknown>[] }; }
  async genesis(): Promise<Record<string, unknown>> { return await this.call("genesis") as Record<string, unknown>; }
  /**
   * CHECK (SPEC 4): an arrival — a request record (with `base`, K2-3: the bytes of its signed path
   * before the route, the host's to name; absent = 0), or an event record and its name — with its
   * stamp (the host's clock at arrival; default now). Reads only: nothing is stored or logged. A
   * read row answers here; a refusal is sent back; READY goes to `commit`. On a hosted kernel
   * (#158) it runs over the set as committed, beside the instance's step.
   */
  async check(arrival: { request: RequestRecord; base?: number } | { event: Record<string, unknown>; name: string }, time: Stamp = clockNow()): Promise<CheckResult> {
    return await this.call("check", { ...arrival, time }) as CheckResult;
  }
  /**
   * COMMIT (SPEC 4): the READY package `check` made, on the instance's one writer — the row's
   * recheck at the tip, the gate again if the grants moved, then the blocks and the entry written
   * and its step run to completion before anything else is taken. The entry and the handler's
   * answer (when its thread came to rest; else the `answered` notice comes later), or a refusal
   * with nothing written.
   */
  async commit(ready: Ready): Promise<CommitResult> {
    return await this.call("commit", ready) as CommitResult;
  }
  /**
   * The kernel's `call` (#40): a program's function (by its record's CID) over the current state —
   * no entry, no writes, the signer answered but not recorded; fuel-limited (`callFuelLimit`). The
   * result is what the program wrote to stdout; `fuel` is reported either way (the host's ledger).
   * On a hosted kernel (#158) it reads the state as committed, beside a step that may be running.
   */
  async invoke(program: CID, fn: string, arg: Uint8Array, o: { caller?: Uint8Array; now?: number } = {}): Promise<CallAnswer> {
    return await this.call("call", { program, fn, arg, ...(o.caller ? { caller: o.caller } : {}), now: o.now ?? Date.now() }) as CallAnswer;
  }
  async idle(): Promise<void> { await this.call("idle"); }
  async start(): Promise<void> { await this.call("start"); }
  /** #156: a run of headers (parents first) into the host chain this instance reads; its record and tip after. */
  async chainHeaders(raws: Uint8Array[]): Promise<HostChainTip> { return tipOf(await this.call("headers", { raws })); }
  /** #156: an image's chain/headers (the tree `root`, held by this instance) into the empty host chain. */
  async chainImport(root: CID): Promise<HostChainTip> { return tipOf(await this.call("chain-import", { set: this.o.handle, root })); }
  /** #156: the host chain as it stands, or undefined (empty). */
  async chainTip(): Promise<HostChainTip | undefined> { const v = await this.call("chain"); return v == null ? undefined : tipOf(v); }
  async tip(): Promise<CID | undefined> { return this.store.log.tip(); }
}

function tipOf(v: unknown): HostChainTip {
  const o = v as { root: CID; height: number | bigint; hash: string; added?: number | bigint; replaced?: number | bigint };
  return { root: o.root, height: Number(o.height), hash: o.hash, ...(o.added !== undefined ? { added: Number(o.added) } : {}), ...(o.replaced !== undefined ? { replaced: Number(o.replaced) } : {}) };
}

/**
 * The kernel's own request (`wallet`) or notice (`emit`, `answered`, `stop`), answered for instance
 * `o` through `answer`/`fail`.
 */
async function kernelRequest(k: KernelSurface, wire: WalletWireProcessor | undefined, f: Frame, answer: (ok: unknown) => void, fail: (e: unknown) => void): Promise<void> {
  const o = k.o;
  k.busy++;
  k.last = Date.now();
  try {
    switch (f.op) {
      case "wallet":
        if (!wire) throw new Error("no wallet");
        return answer(Uint8Array.from(await wire.transmitToWallet([...(f.v as Uint8Array)])));
      case "emit":
        // An event to carry out, its step committed: nothing goes back.
        o.emit?.(f.v as Outgoing);
        return;
      case "answered":
        // A request's thread came to rest after its COMMIT returned.
        o.answered?.(f.v as Answered);
        return;
      case "stop": return;
    }
  } catch (e) {
    if (f.id !== undefined) fail(e);
    else o.log?.(`router: ${String(f.op)}: ${(e as Error).message}`);
  } finally {
    k.busy--;
    k.last = Date.now();
  }
}

/** Length-prefixed dag-cbor frames out of a byte stream (ipc.zig). */
class FrameReader {
  private buf = Buffer.alloc(0);
  private onFrame: (f: Frame) => void;
  constructor(onFrame: (f: Frame) => void) { this.onFrame = onFrame; }
  push(d: Buffer): void {
    this.buf = Buffer.concat([this.buf, d]);
    while (this.buf.length >= 4) {
      const n = this.buf.readUInt32BE(0);
      if (this.buf.length < 4 + n) break;
      const f = decode<Frame>(this.buf.subarray(4, 4 + n));
      this.buf = this.buf.subarray(4 + n);
      this.onFrame(f);
    }
  }
}

function frameBytes(v: Frame): Buffer {
  const body = encode(v).bytes;
  const h = Buffer.alloc(4);
  h.writeUInt32BE(body.length);
  return Buffer.concat([h, body]);
}

/** Lines of a child's stderr, whole. */
function lines(stream: NodeJS.ReadableStream, each: (line: string) => void): void {
  let partial = "";
  stream.on("data", (d: Buffer) => {
    const s = partial + d.toString();
    const ls = s.split("\n");
    partial = ls.pop()!;
    for (const l of ls) each(l);
  });
}

function settle(w: { resolve(v: unknown): void; reject(e: Error): void }, f: Frame): void {
  if (typeof f.rejected === "string") w.reject(new Rejected(f.rejected as Rejected["reason"], String(f.error)));
  else if (typeof f.error === "string") w.reject(new Error(f.error));
  else w.resolve(f.ok);
}

// ---------------------------------------------------------------- the one-process kernel (#158)

export interface KernelHostOptions {
  command?: string;
  /** Environment for the process, added to this one's (SKEIN_WORKERS, SKEIN_HOME…). */
  env?: Record<string, string | undefined>;
  /** The process's own lines (not an instance's). */
  log?(line: string): void;
}

/**
 * The host's one `skein-kernel host` process over the RocksDB database at `dir` (#158): every
 * instance of the host in it, each a `HostedKernel`. One per database per node process
 * (`KernelHost.acquire`, counted: the routers and one-shot boots of a process share it; the last
 * `release` stops it). The process is started at acquire; if it dies, every instance's view is
 * gone (their `exited` called) and the next `open` starts it again (the router hydrates on demand,
 * replay at hydrate as for serve).
 */
export class KernelHost {
  private static all = new Map<string, KernelHost>();

  /** The process for the database at `dir`, started if this node process has none. */
  static acquire(dir: string, o: KernelHostOptions = {}): KernelHost {
    let h = KernelHost.all.get(dir);
    if (!h) { h = new KernelHost(dir, o); KernelHost.all.set(dir, h); }
    h.holders++;
    h.ensure();
    return h;
  }

  /** Whether this node process runs the kernel process for `dir` (stores.ts waits for its socket then). */
  static running(dir: string): boolean { const h = KernelHost.all.get(dir); return !!h?.proc && !h.dead; }

  readonly dir: string;
  readonly o: KernelHostOptions;
  proc?: ChildProcess;
  private holders = 0;
  private nextId = 1;
  private waiting = new Map<number, { resolve(v: unknown): void; reject(e: Error): void }>();
  private views = new Map<string, HostedKernel>();
  /** A handle's close in flight: its next open waits for it. */
  private closing = new Map<string, Promise<unknown>>();
  private done?: Promise<void>;
  private dead = false;
  /** #156: the last `headers` runs asked for (their answers shared). */
  private recent = new Map<string, Promise<HostChainTip>>();

  private constructor(dir: string, o: KernelHostOptions) { this.dir = dir; this.o = o; }

  private ensure(): void {
    if (this.proc && !this.dead) return;
    mkdirSync(this.dir, { recursive: true });
    const proc = spawn(this.o.command ?? KERNEL_BIN, ["host"], {
      env: { ...process.env, ...this.o.env, SKEIN_STORE_ROCKSDB: this.dir },
      stdio: ["pipe", "pipe", "pipe"],
    });
    this.proc = proc;
    this.dead = false;
    lines(proc.stderr!, (l) => {
      // An instance's line: `@<handle> <line>` (host.zig sayFor) → that instance's log.
      const m = /^@(\S+) (.*)$/s.exec(l);
      const v = m ? this.views.get(m[1]!) : undefined;
      if (v) v.o.log?.(m![2]!);
      else this.o.log?.(l);
    });
    const reader = new FrameReader((f) => void this.onFrame(f));
    proc.stdout!.on("data", (d: Buffer) => reader.push(d));
    proc.stdin!.on("error", () => {});
    this.done = new Promise((resolve) => proc.once("close", (code, signal) => {
      this.dead = true;
      if (this.proc === proc) this.proc = undefined;
      if (code !== 0) this.o.log?.(`skein-kernel host exited (${signal ?? `code ${code}`})`);
      for (const w of this.waiting.values()) w.reject(new Error(`skein-kernel host: exited (${signal ?? code})`));
      this.waiting.clear();
      const views = [...this.views.values()];
      this.views.clear();
      this.closing.clear();
      for (const v of views) v.lost(code, signal);
      resolve();
    }));
    proc.on("error", (e) => this.o.log?.(`skein-kernel host: ${e.message}`));
  }

  private write(v: Frame): void {
    if (!this.proc || this.dead) throw new Error("skein-kernel host: not running");
    this.proc.stdin!.write(frameBytes(v));
  }

  /** A frame to the process (`h`: an instance's, else a host-level op) and its answer. */
  request(h: string | undefined, op: string, v?: unknown): Promise<unknown> {
    const id = this.nextId++;
    return new Promise<unknown>((resolve, reject) => {
      this.waiting.set(id, { resolve, reject });
      try { this.write({ id, op, ...(h !== undefined ? { h } : {}), v }); } catch (e) { this.waiting.delete(id); reject(e as Error); }
    });
  }

  /** A frame that wants no answer. */
  tell(h: string, op: string, v?: unknown): void { this.write({ op, h, v }); }

  private async onFrame(f: Frame): Promise<void> {
    if (typeof f.re === "number") {
      const w = this.waiting.get(f.re);
      if (!w) return;
      this.waiting.delete(f.re);
      settle(w, f);
      return;
    }
    const v = typeof f.h === "string" ? this.views.get(f.h) : undefined;
    const unwritten = (x: unknown) => { if (!this.dead) this.o.log?.(`the answer to the kernel's ${String(f.op)} frame not written: ${(x as Error).message ?? String(x)}`); };
    const answer = (ok: unknown) => { try { this.write({ re: f.id, ...(typeof f.h === "string" ? { h: f.h } : {}), ok }); } catch (x) { unwritten(x); } };
    const fail = (e: unknown) => { try { this.write({ re: f.id, ...(typeof f.h === "string" ? { h: f.h } : {}), error: (e as Error).message ?? String(e) }); } catch (x) { unwritten(x); } };
    if (!v) {
      if (f.op === "stop") return;
      if (f.id !== undefined) fail(new Error(`no instance ${String(f.h)} open here`));
      return;
    }
    await v.onKernelFrame(f, answer, fail);
  }

  /** Hydrate an instance (#158 `open`): its set opened in the process, its runtime built (replay at hydrate). */
  async open(o: KernelOptions): Promise<HostedKernel> {
    const p = parseRocksSpec(o.db);
    if (!p) throw new Error(`kernel ${o.handle}: ${o.db} is not a RocksDB set`);
    if (p.set !== o.handle) throw new Error(`kernel ${o.handle}: its RocksDB set is its handle, not ${p.set}`);
    if (p.dir !== this.dir) throw new Error(`kernel ${o.handle}: its database is ${p.dir}, this process's ${this.dir}`);
    await this.closing.get(o.handle)?.catch(() => {});
    if (this.views.has(o.handle)) throw new Error(`kernel ${o.handle}: open already`);
    this.ensure();
    const v = new HostedKernel(this, o);
    this.views.set(o.handle, v);
    try {
      await this.request(o.handle, "open", { domain: o.domain, db: o.db });
    } catch (e) {
      if (this.views.get(o.handle) === v) this.views.delete(o.handle);
      v.lost(null, null, true);
      throw e;
    }
    return v;
  }

  /** Dehydrate (#158 `close`): after its inbox drains, its runtime freed. */
  async close(v: HostedKernel): Promise<void> {
    if (this.views.get(v.o.handle) !== v) return;
    const p = this.request(v.o.handle, "close");
    this.closing.set(v.o.handle, p);
    try { await p; } finally {
      if (this.closing.get(v.o.handle) === p) this.closing.delete(v.o.handle);
      if (this.views.get(v.o.handle) === v) this.views.delete(v.o.handle);
    }
  }

  /** The instances open in the process (#158 `instances`). */
  async instances(): Promise<string[]> { return await this.request(undefined, "instances") as string[]; }
  /** The host reads (#158): a block by CID — through `set`'s gate if named, else whichever set holds it; a set's committed state pointer. */
  async get(cid: CID, set?: string): Promise<Uint8Array | undefined> { return (await this.hostRead("get", cid, set) as Uint8Array | null) ?? undefined; }
  async has(cid: CID, set?: string): Promise<boolean> { return await this.hostRead("has", cid, set) === true; }
  /** A host read, through `set`'s gate when one is named. */
  private hostRead(op: string, cid: CID, set?: string): Promise<unknown> {
    const id = this.nextId++;
    return new Promise<unknown>((resolve, reject) => {
      this.waiting.set(id, { resolve, reject });
      try { this.write({ id, op, ...(set !== undefined ? { set } : {}), v: cid }); } catch (e) { this.waiting.delete(id); reject(e as Error); }
    });
  }
  async state(set: string): Promise<CID | undefined> { return (await this.request(set, "state") as CID | null) ?? undefined; }

  /**
   * #156: a run of headers into the host chain (the frame `headers`, run in order on the process's
   * chain thread). The same run asked for again while it is in flight or just answered (every
   * instance subscribed to one feed asks for the same SSE event) is one frame: its answer shared.
   */
  chainHeaders(raws: Uint8Array[]): Promise<HostChainTip> {
    const key = raws.map((r) => Buffer.from(r).toString("hex")).join("");
    const had = this.recent.get(key);
    if (had) return had;
    const p = this.request(undefined, "headers", { raws }).then(tipOf);
    this.recent.set(key, p);
    p.catch(() => this.recent.delete(key));
    while (this.recent.size > 64) this.recent.delete(this.recent.keys().next().value!);
    return p;
  }
  /** #156: an image's chain/headers (the tree `root`, whose blocks the set `set` holds) into the empty host chain. */
  async chainImport(set: string, root: CID): Promise<HostChainTip> { return tipOf(await this.request(undefined, "chain-import", { set, root })); }
  /** #156: the host chain as it stands, or undefined (empty). */
  async chainTip(): Promise<HostChainTip | undefined> { const v = await this.request(undefined, "chain"); return v == null ? undefined : tipOf(v); }
  /** SPEC 5: a header's height on the host chain's active line, by hash (display hex), or undefined. */
  async chainHolds(hash: string): Promise<number | undefined> { const v = await this.request(undefined, "chain-holds", { hash }) as { height?: number | bigint } | null; return v?.height === undefined ? undefined : Number(v.height); }
  /** SPEC 5: the host chain's header at `height` on its active line, or undefined. */
  async chainAt(height: number): Promise<{ height: number; hash: string; raw: Uint8Array } | undefined> { const v = await this.request(undefined, "chain-at", { height }) as { height: number | bigint; hash: string; raw: Uint8Array } | null; return v ? { height: Number(v.height), hash: v.hash, raw: v.raw } : undefined; }

  /** One holder less; the last one's release stops the process (every instance closed, the database flushed). */
  async release(): Promise<void> {
    if (--this.holders > 0) return;
    KernelHost.all.delete(this.dir);
    await this.shutdown();
  }

  /** `stop`: the process finishes what runs, closes every instance and the database, exits. */
  async shutdown(killAfterMs = 30_000): Promise<void> {
    const proc = this.proc;
    if (!proc || this.dead) return;
    const t = setTimeout(() => proc.kill("SIGTERM"), killAfterMs);
    const k = setTimeout(() => proc.kill("SIGKILL"), 2 * killAfterMs);
    try { await this.request(undefined, "stop"); } catch { /* it exited */ }
    proc.stdin!.end();
    await this.done;
    clearTimeout(t);
    clearTimeout(k);
  }

  /** Until the process has exited. */
  exited(): Promise<void> { return this.done ?? Promise.resolve(); }
}

/** One instance of the host's one kernel process (#158): the `Kernel` surface over frames tagged `h`. */
export class HostedKernel extends KernelSurface {
  readonly o: KernelOptions;
  readonly host: KernelHost;
  private wire?: WalletWireProcessor;
  private resolveDone!: () => void;
  private done = new Promise<void>((r) => { this.resolveDone = r; });

  constructor(host: KernelHost, o: KernelOptions) {
    super();
    this.host = host;
    this.o = o;
    if (o.wallet) this.wire = new WalletWireProcessor(o.wallet);
  }

  get pid(): number | undefined { return this.host.proc?.pid; }

  call(op: string, v?: unknown): Promise<unknown> {
    if (this.gone) return Promise.reject(new Error(`kernel ${this.o.handle}: not running`));
    this.busy++;
    this.last = Date.now();
    return this.host.request(this.o.handle, op, v).finally(() => { this.busy--; this.last = Date.now(); });
  }

  async onKernelFrame(f: Frame, answer: (ok: unknown) => void, fail: (e: unknown) => void): Promise<void> {
    await kernelRequest(this, this.wire, f, answer, fail);
  }

  async running(identity: string): Promise<void> { this.host.tell(this.o.handle, "running", identity); }

  /** #156: the host chain is the process's, not the instance's: its host-level frames. */
  override chainHeaders(raws: Uint8Array[]): Promise<HostChainTip> { return this.host.chainHeaders(raws); }
  override chainImport(root: CID): Promise<HostChainTip> { return this.host.chainImport(this.o.handle, root); }
  override chainTip(): Promise<HostChainTip | undefined> { return this.host.chainTip(); }

  /** Close the instance in the process (its inbox drained first); the process keeps running. */
  async stop(): Promise<void> {
    if (this.gone) return;
    try { await this.host.close(this); } catch (e) { this.o.log?.(`kernel: close: ${(e as Error).message}`); }
    this.lost(0, null);
  }

  /** Gone: closed, or the process exited (code/signal), or its open failed (`quiet`: no exited). */
  lost(code: number | null, signal: string | null, quiet = false): void {
    if (this.gone) return;
    this.gone = true;
    if (!quiet) this.o.exited?.(code, signal);
    this.resolveDone();
  }

  exited(): Promise<void> { return this.done; }
}

// The browser build's shim (issue #35): the JS around zig-out/web/skein-kernel.wasm.
// Dependency-free and synchronous, so it runs wherever V8 does (a Worker in the
// browser, node for the tests). It gives the kernel what it imports:
//
//   skein_engine   V8 as the kernel's engine: compile the (fuel-instrumented)
//                  program modules it hands over, instantiate them with an
//                  import object whose every function calls back into the
//                  kernel (skein_host_call), run them, a trap → its number
//                  (V8's message read here; the text is the kernel's), read and
//                  write their memory and their fuel counter
//   skein_store    stores by id: blocks by CID, named pointers and the index's
//                  ordered keys (MemoryStore here, IdbStore in store.js), with
//                  begin/commit/rollback
//   skein_peer     the host: request(op, v) answered synchronously (wallet:
//                  the signer — a Worker blocks on a SharedArrayBuffer while
//                  the page answers: worker.js; WP-K5 chain: the chain
//                  service, v dag-cbor {op: "register", body, callback}
//                  → {pass: {ticket}} | {reject: {status, code?,
//                  reason}}; {op: "events", …query} → {rows}, the
//                  node's facts; facts: the facts service, v the
//                  program's `events` query {name | prefix, …} →
//                  {rows} of the instance the host wires to this
//                  one (none in the browser: no other instance);
//                  a host with no `request` answers
//                  every op "this host answers no <op>"), notify(op, v) (emit:
//                  a message or an event to carry out; say, panic)
//
// and wraps the kernel's exports as methods (Kernel below). Values cross as
// dag-cbor bytes; decoding them is the caller's (the page bundles
// @ipld/dag-cbor; this file needs nothing).

const enc = new TextEncoder();
const dec = new TextDecoder();

/** Thrown through a program's frames when the kernel aborts it (exit, a park, a fatal host error). */
class Abort extends Error {}
/** The kernel itself failed inside a host call: rethrown out of `run`, never reported as the program's trap. */
class KernelFault extends Error {
  constructor(cause) { super(`kernel fault: ${cause?.message ?? cause}`); this.cause = cause; }
}

/**
 * A trap's number from V8's message: its class in the kernel (kernel-zig/src/engine.zig `Trap`, by
 * index; `run` answers 16 + it). The kernel writes its own text per class, the same on every engine,
 * so classes are only what every engine can tell apart: a table index out of range, a null entry and
 * a signature mismatch are one; a divide overflow and a float truncation out of range or of NaN are
 * one. Messages as V8 (Node 26) words them; anything else is `other`.
 */
const TRAP = { unreachable: 0, memory: 1, tableOrCall: 2, divideByZero: 3, integer: 4, stackOverflow: 5, other: 6 };
const V8_TRAPS = new Map([
  ["unreachable", TRAP.unreachable],
  ["memory access out of bounds", TRAP.memory],
  ["table index is out of bounds", TRAP.tableOrCall],
  ["function signature mismatch", TRAP.tableOrCall], // a null entry too
  ["divide by zero", TRAP.divideByZero],
  ["remainder by zero", TRAP.divideByZero],
  ["divide result unrepresentable", TRAP.integer],
  ["float unrepresentable in integer range", TRAP.integer],
  ["Maximum call stack size exceeded", TRAP.stackOverflow], // a RangeError
]);
function trapNumber(msg) {
  const t = V8_TRAPS.get(msg);
  if (t !== undefined) return t;
  if (msg.includes("signature mismatch") || msg.includes("null function")) return TRAP.tableOrCall;
  if (msg.includes("call stack")) return TRAP.stackOverflow;
  if (msg.includes("out of bounds")) return msg.includes("table") ? TRAP.tableOrCall : TRAP.memory;
  return TRAP.other;
}

const key = (b) => { let s = ""; for (let i = 0; i < b.length; i++) s += String.fromCharCode(b[i]); return s; };
const unkey = (s) => { const b = new Uint8Array(s.length); for (let i = 0; i < s.length; i++) b[i] = s.charCodeAt(i); return b; };

/**
 * A store in memory: blocks by CID, named pointers, the index's ordered keys
 * (plan-facts-index R-b), and a transaction buffer (block and pointer reads see
 * it; key reads read the committed keys only — the kernel holds its own
 * changes; commit applies it, rollback drops it). Key writes go into the
 * transaction only. `onCommit(batch)` is told every applied batch in order —
 * IdbStore makes it durable there. A pointer move may name the value it
 * expects (WP-K2: "from A to B only if it is still A"; null: the pointer must
 * not exist): commit compares every such move with the committed pointers
 * and, on a mismatch, drops the whole batch and answers "moved".
 */
export class MemoryStore {
  constructor({ readOnly = false } = {}) {
    this.blocks = new Map();
    this.pointers = new Map();
    /** The index's keys: latin1 string of the key's bytes → value bytes. */
    this.keys = new Map();
    this.readOnly = readOnly;
    this.tx = null;
  }
  /**
   * A view's store (plan-facts-index R-b): read only, the pointers and keys as committed now (the
   * blocks shared: they never change), for `Kernel.openView`.
   */
  snapshot() {
    const v = new MemoryStore({ readOnly: true });
    v.blocks = this.blocks;
    v.pointers = new Map(this.pointers);
    v.keys = new Map(this.keys);
    return v;
  }
  keyGet(k) { return this.keys.get(key(k)); }
  /** The keys in [lo, hi) (hi null: no bound) in order or reverse, at most `limit` (0: all): [[key, value]]. */
  keyRange(lo, hi, limit, reverse) {
    const l = key(lo), h = hi === null ? null : key(hi);
    const ks = [...this.keys.keys()].filter((x) => x >= l && (h === null || x < h)).sort();
    if (reverse) ks.reverse();
    const out = [];
    for (const x of ks) { if (limit && out.length >= limit) break; out.push([unkey(x), this.keys.get(x)]); }
    return out;
  }
  /** Into the transaction only (none open, or read only: false). `value` null: a delete. */
  keySet(k, value) {
    if (this.readOnly || !this.tx) return false;
    this.tx.keys.set(key(k), value);
    return true;
  }
  keyClear() {
    if (this.readOnly || !this.tx) return false;
    this.tx.keys.clear();
    this.tx.cleared = true;
    return true;
  }
  /** Every block (cid bytes, bytes) and pointer, e.g. to write the store out. */
  *entries() { for (const [k, v] of this.blocks) yield [unkey(k), v]; }
  pointer(name) { return this.pointers.get(name); }
  getBlock(cid) {
    const k = key(cid);
    if (this.tx?.blocks.has(k)) return this.tx.blocks.get(k);
    return this.blocks.get(k);
  }
  hasBlock(cid) { return this.getBlock(cid) !== undefined; }
  putBlock(cid, bytes) {
    if (this.readOnly) return false;
    const k = key(cid);
    if (this.hasBlock(cid)) return true;
    if (this.tx) this.tx.blocks.set(k, bytes);
    else this.apply({ blocks: new Map([[k, bytes]]), pointers: new Map(), keys: new Map(), cleared: false });
    return true;
  }
  getPointer(name) { return this.tx?.pointers.has(name) ? this.tx.pointers.get(name) : this.pointers.get(name); }
  /** `expected`: the CID the pointer must still hold (null: none); undefined: no compare. */
  setPointer(name, cid, expected = undefined) {
    if (this.readOnly) return false;
    if (this.tx) {
      this.tx.pointers.set(name, cid);
      // A second move of `name` in one batch keeps the first one's expectation.
      if (expected !== undefined && !this.tx.expect.has(name)) this.tx.expect.set(name, expected);
      return true;
    }
    if (expected !== undefined && !this.holds(name, expected)) return false;
    this.apply({ blocks: new Map(), pointers: new Map([[name, cid]]), keys: new Map(), cleared: false });
    return true;
  }
  /** The committed pointer `name` is exactly `expected` (null: absent). */
  holds(name, expected) {
    const now = this.pointers.get(name);
    if (expected === null || now === undefined) return expected === null && now === undefined;
    return now.length === expected.length && now.every((b, i) => b === expected[i]);
  }
  begin() { this.tx = { blocks: new Map(), pointers: new Map(), expect: new Map(), keys: new Map(), cleared: false }; }
  /** true: applied; "moved": a pointer no longer held what its move expected, nothing applied. */
  commit() {
    const t = this.tx; this.tx = null;
    if (!t) return true;
    for (const [name, e] of t.expect) if (!this.holds(name, e)) return "moved";
    this.apply(t);
    return true;
  }
  rollback() { this.tx = null; }
  apply(batch) {
    for (const [k, v] of batch.blocks) this.blocks.set(k, v);
    for (const [k, v] of batch.pointers) this.pointers.set(k, v);
    if (batch.cleared) this.keys.clear();
    for (const [k, v] of batch.keys) { if (v === null) this.keys.delete(k); else this.keys.set(k, v); }
    this.onCommit?.(batch);
  }
}

/** A codec of a binary CID (v1: version varint, codec varint), e.g. 0x55 raw. */
export function codecOf(cid) {
  let i = 0;
  const varint = () => { let x = 0, s = 0; for (;;) { const b = cid[i++]; x += (b & 0x7f) * 2 ** s; if (!(b & 0x80)) return x; s += 7; } };
  varint();
  return varint();
}

/**
 * The kernel: one wasm instance of skein-kernel.wasm, with its stores (by id)
 * and its host (`peers`: request(op, bytes) → {ok: bytes} | {error: string},
 * notify(op, bytes)). One open at a time — a writer (open) or a view (openView) of a store; close drops
 * it without writing and the module can be opened again (WP-K1); replay uses two stores.
 */
export class Kernel {
  static async load(source, o) {
    const bytes = source instanceof Uint8Array || source instanceof ArrayBuffer ? source : new Uint8Array(await (await fetch(source)).arrayBuffer());
    const module = source instanceof WebAssembly.Module ? source : await WebAssembly.compile(bytes);
    return new Kernel(module, o);
  }

  constructor(module, { stores = {}, peers = {} } = {}) {
    this.stores = stores;
    this.peers = peers;
    this.modules = [];
    this.instances = new Map();
    this.nextInstance = 1;
    this.engineError = "";
    this.held = new Uint8Array();
    this.stats = { compiled: 0, instances: 0, hostCalls: 0 };
    this.instance = new WebAssembly.Instance(module, this.imports());
    this.x = this.instance.exports;
  }

  // ---------------------------------------------------------------- kernel memory

  get mem() { return new Uint8Array(this.x.memory.buffer); }
  // A wasm32 address arrives in JS as a signed i32: above 2 GiB it is negative (#83: a store with the
  // shell app's modules takes the kernel past it). `>>> 0` reads every address and length unsigned.
  bytesAt(ptr, len) { return new Uint8Array(this.x.memory.buffer, ptr >>> 0, len >>> 0); }
  str(ptr, len) { return dec.decode(this.bytesAt(ptr, len)); }
  /** Copy bytes into a fresh kernel buffer: [ptr, len]; free with release. */
  push(bytes) {
    const b = typeof bytes === "string" ? enc.encode(bytes) : bytes;
    const p = b.length ? this.x.skein_alloc(b.length) : 0;
    if (b.length && !p) throw new Error("kernel: out of memory");
    if (b.length) this.bytesAt(p, b.length).set(b);
    return [p, b.length];
  }
  release([p, n]) { if (n) this.x.skein_free(p, n); }
  /** The kernel's result buffer, copied out. */
  result(n) { return n < 0 ? new Uint8Array() : this.bytesAt(this.x.skein_result(), n).slice(); }
  hold(b) { this.held = b; return b.length; }

  imports() {
    const k = this;
    const store = (id) => { const s = k.stores[id]; if (!s) throw new Error(`kernel: no store ${id}`); return s; };
    const guest = (h) => { const g = k.instances.get(h); if (!g) throw new Error(`kernel: no instance ${h}`); return g; };
    return {
      skein_store: {
        get(id, c, n) { const b = store(id).getBlock(k.bytesAt(c, n)); if (b === undefined) return -1; return k.hold(b); },
        take(p) { k.bytesAt(p, k.held.length).set(k.held); },
        has(id, c, n) { return store(id).hasBlock(k.bytesAt(c, n)) ? 1 : 0; },
        put(id, c, cn, b, bn) { return store(id).putBlock(k.bytesAt(c, cn).slice(), k.bytesAt(b, bn).slice()) ? 0 : -1; },
        begin(id) { store(id).begin(); },
        // WP-K2: 0 written, -1 a store error, -2 a pointer moved (nothing of the batch written).
        commit(id) { const r = store(id).commit(); return r === "moved" ? -2 : r ? 0 : -1; },
        rollback(id) { store(id).rollback(); },
        pointer_get(id, p, n) { const c = store(id).getPointer(k.str(p, n)); if (c === undefined) return -1; return k.hold(c); },
        // WP-K2: the move with the value it expects (en 0: the pointer must not exist), compared at commit.
        pointer_set(id, p, n, c, cn, e, en) { return store(id).setPointer(k.str(p, n), k.bytesAt(c, cn).slice(), en ? k.bytesAt(e, en).slice() : null) ? 0 : -1; },
        // The index operations (plan-facts-index R-b): reads the committed keys; writes into the batch.
        key_get(id, p, n) { const v = store(id).keyGet(k.bytesAt(p, n)); if (v === undefined) return -1; return k.hold(v); },
        // The rows as u32le klen ‖ key ‖ u32le vlen ‖ value, by take.
        key_range(id, lp, ln, hp, hn, limit, reverse) {
          const rows = store(id).keyRange(k.bytesAt(lp, ln).slice(), hn ? k.bytesAt(hp, hn).slice() : null, limit >>> 0, reverse !== 0);
          let size = 0;
          for (const [kk, v] of rows) size += 8 + kk.length + v.length;
          const out = new Uint8Array(size), dv = new DataView(out.buffer);
          let i = 0;
          for (const [kk, v] of rows) {
            dv.setUint32(i, kk.length, true); out.set(kk, i + 4); i += 4 + kk.length;
            dv.setUint32(i, v.length, true); out.set(v, i + 4); i += 4 + v.length;
          }
          return k.hold(out);
        },
        key_put(id, p, n, v, vn) { return store(id).keySet(k.bytesAt(p, n).slice(), k.bytesAt(v, vn).slice()) ? 0 : -1; },
        key_del(id, p, n) { return store(id).keySet(k.bytesAt(p, n).slice(), null) ? 0 : -1; },
        key_clear(id) { return store(id).keyClear() ? 0 : -1; },
      },
      skein_engine: {
        compile(p, n, d, dn) { return k.compile(k.bytesAt(p, n), k.bytesAt(d, dn).slice()); },
        instantiate(h) { return k.instantiate(h); },
        run(inst, hasStart, e, en) { return k.run(inst, hasStart !== 0, k.str(e, en)); },
        release(inst) { k.instances.delete(inst); },
        fuel_get(inst) { return guest(inst).exports.__skein_fuel.value; },
        fuel_set(inst, v) { guest(inst).exports.__skein_fuel.value = v; },
        mem_read(inst, at, len, p) { k.bytesAt(p, len).set(new Uint8Array(guest(inst).exports.memory.buffer, at >>> 0, len >>> 0)); },
        mem_write(inst, at, len, p) { new Uint8Array(guest(inst).exports.memory.buffer, at >>> 0, len >>> 0).set(k.bytesAt(p, len)); },
        error_len() { return enc.encode(k.engineError).length; },
        error_take(p) { const b = enc.encode(k.engineError); k.bytesAt(p, b.length).set(b); },
      },
      skein_peer: {
        request(o, on, v, vn) {
          const op = k.str(o, on);
          let r;
          try { r = k.peers.request ? k.peers.request(op, k.bytesAt(v, vn).slice()) : { error: `this host answers no ${op}` }; } catch (e) { r = { error: e?.message ?? String(e) }; }
          if (r.ok) return k.hold(r.ok);
          return -k.hold(enc.encode(String(r.error ?? "no answer"))) - 1;
        },
        notify(o, on, v, vn) {
          const op = k.str(o, on);
          const b = k.bytesAt(v, vn).slice();
          try { k.peers.notify?.(op, op === "say" || op === "panic" ? dec.decode(b) : b); } catch { /* the host's problem */ }
        },
        take(p) { k.bytesAt(p, k.held.length).set(k.held); },
        // 0.9.1: a monotonic clock for a step line's duration (the line only, never recorded).
        now_ms() { return performance.now(); },
      },
    };
  }

  // ---------------------------------------------------------------- the engine: programs on V8

  compile(bytes, desc) {
    try {
      const module = new WebAssembly.Module(bytes);
      const kinds = [];
      for (let i = 0; i < desc.length; i += 5) kinds.push({ result: desc[i], first: desc[i + 1] | (desc[i + 2] << 8) | (desc[i + 3] << 16) | (desc[i + 4] << 24) });
      this.modules.push({ module, kinds, names: WebAssembly.Module.imports(module).filter((x) => x.kind === "function") });
      this.stats.compiled++;
      return this.modules.length - 1;
    } catch (e) {
      this.engineError = e?.message ?? String(e);
      return -1;
    }
  }

  instantiate(h) {
    const m = this.modules[h];
    const id = this.nextInstance++;
    const imports = {};
    const fns = [];
    const k = this;
    m.names.forEach((imp, i) => {
      const kind = m.kinds[i] ?? { result: 0, first: i };
      if (kind.first !== i) { (imports[imp.module] ??= {})[imp.name] = fns[kind.first]; return; }
      const index = i, result = kind.result;
      const f = function (...args) {
        const x = k.x;
        const a = new BigInt64Array(x.memory.buffer, x.skein_args() >>> 0, 16);
        const n = Math.min(args.length, 16);
        for (let j = 0; j < n; j++) a[j] = typeof args[j] === "bigint" ? args[j] : BigInt(Math.trunc(args[j]));
        const g = k.instances.get(id);
        const memLen = g?.exports.memory ? g.exports.memory.buffer.byteLength : 0;
        let r;
        k.stats.hostCalls++;
        try { r = x.skein_host_call(id, index, n, memLen); } catch (e) { throw new KernelFault(e); }
        if (r !== 0) throw new Abort("skein: abort");
        const v = new BigInt64Array(x.memory.buffer, x.skein_args() >>> 0, 1)[0];
        return result === 2 ? v : result === 1 ? Number(BigInt.asIntN(32, v)) : undefined;
      };
      fns[i] = f;
      (imports[imp.module] ??= {})[imp.name] = f;
    });
    try {
      const inst = new WebAssembly.Instance(m.module, imports);
      this.instances.set(id, inst);
      this.stats.instances++;
      return id;
    } catch (e) {
      this.engineError = e?.message ?? String(e);
      return -1;
    }
  }

  run(id, hasStart, entry) {
    const inst = this.instances.get(id);
    try {
      if (hasStart) inst.exports.__skein_start();
      const f = inst.exports[entry];
      if (typeof f !== "function") { this.engineError = `no ${entry}`; return -2; }
      f();
      return 0;
    } catch (e) {
      if (e instanceof KernelFault) throw e;
      if (e instanceof Abort) return 1;
      if (inst.exports.__skein_oog?.value) return 3;
      if (e instanceof WebAssembly.RuntimeError || e instanceof RangeError) { this.engineError = e.message; return 16 + trapNumber(String(e.message)); }
      this.engineError = e?.message ?? String(e);
      return -1;
    }
  }

  // ---------------------------------------------------------------- the kernel's exports

  /** A writer over store `id` at its `log` pointer (no resume: `start` does that). */
  open(id) { this.check(this.x.skein_open(id)); }
  /** A view of store `id` (a read-only store: `MemoryStore.snapshot()`); an op that writes is refused. */
  openView(id) { this.check(this.x.skein_open_view(id)); }
  /** Drop what is open (writer, view, chain holder) without writing; the compiled programs are kept. */
  close() { this.check(this.x.skein_close()); }
  /**
   * WP-K6b: an instance made from a tree of files. Store `src` holds the files as git blob objects;
   * store `dst` is the new instance's (it must hold no `log` pointer); `args` dag-cbor {image, apps,
   * identity, handle, domain, network?, time}. Nothing may be open; nothing is open after. The answer's
   * dag-cbor: {entry, genesis, tree, apps, own_chain} (made) | {need: [<entry>, …]} (nothing written:
   * give those install entries' files in `apps` and call again). A refusal or failure throws.
   */
  boot(src, dst, args) {
    const p = this.push(args);
    try { return this.result(this.check(this.x.skein_boot(src, dst, p[0], p[1]))); } finally { this.release(p); }
  }
  /** A call's return value: a failure (< 0) throws with the kernel's message. */
  check(r) { if (r < 0) throw new Error(`kernel: ${dec.decode(this.result(-r - 1))}`); return r; }
  putBlock(cid, bytes) {
    const c = this.push(cid), b = this.push(bytes);
    try { this.check(this.x.skein_put_block(c[0], c[1], b[0], b[1])); } finally { this.release(c); this.release(b); }
  }
  getBlock(cid) {
    const c = this.push(cid);
    try { const n = this.x.skein_get_block(c[0], c[1]); return n === -1 ? undefined : this.result(this.check(n)); } finally { this.release(c); }
  }
  /**
   * An op as a frame {op, v} (dag-cbor) → the reply frame (dag-cbor {ok} | {error, rejected}) —
   * among them `check` (CHECK: reads only) and `commit` (COMMIT: the entry written and its step run
   * here, before the next call), and the kernel's `call` (#40): {op: "call", v: {program, fn, arg,
   * caller?, now}} → ok {ok, result | error, fuel}; WP-K4: `events` (the event index read) and
   * `delivered` ({name} → the place of the last service event logged under it, or null), both on a
   * view. kernel-zig/README.md, "The host surface".
   */
  call(frame) { const f = this.push(frame); try { return this.result(this.x.skein_call(f[0], f[1])); } finally { this.release(f); } }
  start() { return this.result(this.x.skein_start()); }
  drain() { return this.result(this.x.skein_drain()); }
  state() { return this.result(this.x.skein_state()); }
  /** `skein-kernel replay`: store `src`'s log into store `dst` (its raw blocks put there first: replayInto). The JSON report. */
  replay(src, dst) {
    return dec.decode(this.result(this.check(this.x.skein_replay(src, dst))));
  }
}

/**
 * replay.zig's order: the destination gets every raw block of the source
 * (the modules it ran), then the kernel copies the log and runs it.
 */
export function replayInto(kernel, srcId, dstId) {
  const src = kernel.stores[srcId], dst = kernel.stores[dstId];
  for (const [cid, bytes] of src.entries()) if (codecOf(cid) === 0x55) dst.putBlock(cid, bytes);
  return kernel.replay(srcId, dstId);
}

/** Blocks as one binary stream: [u32 cid length][cid][u32 length][bytes]…, then the pointers as [u32 name length][name][u32 cid length][cid]… after a zero u32. */
export function readBundle(buf, store) {
  const d = new DataView(buf.buffer, buf.byteOffset, buf.byteLength);
  let i = 0;
  const u32 = () => { const v = d.getUint32(i, true); i += 4; return v; };
  for (;;) {
    const cn = u32();
    if (cn === 0) break;
    const cid = buf.subarray(i, i + cn); i += cn;
    const bn = u32();
    const bytes = buf.subarray(i, i + bn); i += bn;
    store.blocks.set(key(cid), bytes.slice());
  }
  while (i < buf.length) {
    const nn = u32();
    const name = dec.decode(buf.subarray(i, i + nn)); i += nn;
    const cn = u32();
    store.pointers.set(name, buf.slice(i, i + cn)); i += cn;
  }
  return store;
}

export function writeBundle(store) {
  const parts = [];
  let size = 4;
  for (const [cid, bytes] of store.entries()) { parts.push(cid, bytes); size += 8 + cid.length + bytes.length; }
  const ptrs = [...store.pointers].map(([n, c]) => [enc.encode(n), c]);
  for (const [n, c] of ptrs) size += 8 + n.length + c.length;
  const out = new Uint8Array(size);
  const d = new DataView(out.buffer);
  let i = 0;
  const put = (b) => { d.setUint32(i, b.length, true); i += 4; out.set(b, i); i += b.length; };
  for (let j = 0; j < parts.length; j += 2) { put(parts[j]); put(parts[j + 1]); }
  d.setUint32(i, 0, true); i += 4;
  for (const [n, c] of ptrs) { put(n); put(c); }
  return out;
}

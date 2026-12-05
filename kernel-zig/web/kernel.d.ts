// Types for kernel.js (the wasm kernel's dependency-free shim), for the TypeScript host that loads it.

/** A store the kernel's `skein_store` imports reach by id. */
export interface ShimStore {
  getBlock(cid: Uint8Array): Uint8Array | undefined;
  hasBlock(cid: Uint8Array): boolean;
  putBlock(cid: Uint8Array, bytes: Uint8Array): boolean;
  getPointer(name: string): Uint8Array | undefined;
  /** WP-K2: `expected` the CID the pointer must still hold at commit (null: none); omitted: no compare. */
  setPointer(name: string, cid: Uint8Array, expected?: Uint8Array | null): boolean;
  begin(): void;
  /** true written; false a store error; "moved" (WP-K2) a pointer moved: nothing of the batch written. */
  commit(): boolean | "moved";
  rollback(): void;
  /** The index operations (plan-facts-index R-b): reads read the committed keys. */
  keyGet(key: Uint8Array): Uint8Array | undefined;
  /** [lo, hi) (hi null: no bound), in order or reverse, at most `limit` (0: all). */
  keyRange(lo: Uint8Array, hi: Uint8Array | null, limit: number, reverse: boolean): [Uint8Array, Uint8Array][];
  /** Into the open transaction only (false: none open, or read only); `value` null: a delete. */
  keySet(key: Uint8Array, value: Uint8Array | null): boolean;
  /** The store's keys cleared in the open transaction (never a block or a pointer). */
  keyClear(): boolean;
  entries?(): Iterable<[Uint8Array, Uint8Array]>;
}

export interface Peers {
  /**
   * The kernel's blocking requests: `wallet` (v: dag-cbor bytes of a BRC-100 wire frame) and, WP-K5, `chain`
   * (v: dag-cbor {op: "register", body, callback} → {pass: {ticket: bytes(16)}} | {reject: {status, code?, reason}};
   * {op: "events", name | prefix, after?, limit?, latest?} → {rows: [{name, place, cid, record}]}, the node's facts)
   * and `facts` (v: dag-cbor `events` query {name | prefix, after?, limit?, latest?} → {rows: [...]}, the facts of
   * the instance the host wires to this one; in the browser there is none).
   * `{error}`: the request failed (its text reaches the refusal).
   */
  request?(op: string, v: Uint8Array): { ok: Uint8Array } | { error: string };
  notify?(op: string, v: Uint8Array | string): void;
}

export declare class MemoryStore implements ShimStore {
  constructor(o?: { readOnly?: boolean });
  blocks: Map<string, Uint8Array>;
  pointers: Map<string, Uint8Array>;
  getBlock(cid: Uint8Array): Uint8Array | undefined;
  hasBlock(cid: Uint8Array): boolean;
  putBlock(cid: Uint8Array, bytes: Uint8Array): boolean;
  getPointer(name: string): Uint8Array | undefined;
  /** WP-K2: `expected` the CID the pointer must still hold at commit (null: none); omitted: no compare. */
  setPointer(name: string, cid: Uint8Array, expected?: Uint8Array | null): boolean;
  begin(): void;
  /** true written; false a store error; "moved" (WP-K2) a pointer moved: nothing of the batch written. */
  commit(): boolean | "moved";
  rollback(): void;
  keys: Map<string, Uint8Array>;
  keyGet(key: Uint8Array): Uint8Array | undefined;
  keyRange(lo: Uint8Array, hi: Uint8Array | null, limit: number, reverse: boolean): [Uint8Array, Uint8Array][];
  keySet(key: Uint8Array, value: Uint8Array | null): boolean;
  keyClear(): boolean;
  /** A view's store: read only, the pointers and keys as committed now. */
  snapshot(): MemoryStore;
  entries(): Iterable<[Uint8Array, Uint8Array]>;
}

export declare function codecOf(cid: Uint8Array): number;

export declare class Kernel {
  constructor(module: WebAssembly.Module, o?: { stores?: Record<number, ShimStore>; peers?: Peers });
  stores: Record<number, ShimStore>;
  stats: { compiled: number; instances: number; hostCalls: number };
  x: Record<string, (...a: number[]) => number> & { memory: WebAssembly.Memory };
  push(bytes: Uint8Array | string): [number, number];
  release(p: [number, number]): void;
  result(n: number): Uint8Array;
  check(r: number): number;
  open(id: number): void;
  /** A view of store `id` (a read-only store, e.g. `MemoryStore.snapshot()`). */
  openView(id: number): void;
  close(): void;
  /** WP-K6b: an instance from a tree of files (dag-cbor args) into store `dst`; the dag-cbor answer. */
  boot(src: number, dst: number, args: Uint8Array): Uint8Array;
  putBlock(cid: Uint8Array, bytes: Uint8Array): void;
  getBlock(cid: Uint8Array): Uint8Array | undefined;
  call(frame: Uint8Array): Uint8Array;
  start(): Uint8Array;
  drain(): Uint8Array;
  state(): Uint8Array;
  replay(src: number, dst: number): string;
}

export declare function replayInto(kernel: Kernel, srcId: number, dstId: number): string;

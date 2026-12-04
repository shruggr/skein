// The instance store over IndexedDB (issue #35): the kernel's blocks, its
// pointers (`log`, the signer's answers) and the index's ordered keys
// (plan-facts-index R-b), one database per instance with three object stores,
// `blocks` (CID bytes → bytes), `pointers` (name → CID bytes) and `keys` (key
// bytes → value bytes). The kernel reads synchronously, so the whole store is loaded into
// memory at open (a MemoryStore) and every committed batch is written behind,
// one readwrite transaction per batch, created at the commit — IndexedDB runs
// transactions over the same stores in creation order, so what is durable is
// always a prefix of what was committed, and the pointer never names a state
// whose blocks are not written. `flushed()` resolves once everything committed
// so far is durable: the host acknowledges an admission (to the messagebox it
// came from) only after that.

import { MemoryStore } from "./kernel.js";

const req = (r) => new Promise((resolve, reject) => { r.onsuccess = () => resolve(r.result); r.onerror = () => reject(r.error); });

export class IdbStore extends MemoryStore {
  /** Open (or create) the database `name` and load it. */
  static async open(name, { idb = globalThis.indexedDB } = {}) {
    const open = idb.open(name, 2);
    open.onupgradeneeded = () => {
      const db = open.result;
      if (!db.objectStoreNames.contains("blocks")) db.createObjectStore("blocks");
      if (!db.objectStoreNames.contains("pointers")) db.createObjectStore("pointers");
      if (!db.objectStoreNames.contains("keys")) db.createObjectStore("keys");
    };
    const db = await req(open);
    const s = new IdbStore();
    s.db = db;
    s.name = name;
    const t = db.transaction(["blocks", "pointers", "keys"], "readonly");
    const [keys, values, pkeys, pvalues, kkeys, kvalues] = await Promise.all([
      req(t.objectStore("blocks").getAllKeys()), req(t.objectStore("blocks").getAll()),
      req(t.objectStore("pointers").getAllKeys()), req(t.objectStore("pointers").getAll()),
      req(t.objectStore("keys").getAllKeys()), req(t.objectStore("keys").getAll()),
    ]);
    for (let i = 0; i < keys.length; i++) s.blocks.set(keyOf(new Uint8Array(keys[i])), new Uint8Array(values[i]));
    for (let i = 0; i < pkeys.length; i++) s.pointers.set(pkeys[i], new Uint8Array(pvalues[i]));
    for (let i = 0; i < kkeys.length; i++) s.keys.set(keyOf(new Uint8Array(kkeys[i])), new Uint8Array(kvalues[i]));
    s.last = Promise.resolve();
    s.failed = null;
    s.onCommit = (batch) => s.writeBehind(batch);
    return s;
  }

  writeBehind(batch) {
    const t = this.db.transaction(["blocks", "pointers", "keys"], "readwrite");
    const blocks = t.objectStore("blocks"), pointers = t.objectStore("pointers"), keys = t.objectStore("keys");
    for (const [k, v] of batch.blocks) blocks.put(v, unkeyOf(k));
    for (const [k, v] of batch.pointers) pointers.put(v, k);
    if (batch.cleared) keys.clear();
    for (const [k, v] of batch.keys) { if (v === null) keys.delete(unkeyOf(k)); else keys.put(v, unkeyOf(k)); }
    const done = new Promise((resolve, reject) => {
      t.oncomplete = () => resolve();
      t.onerror = t.onabort = () => { this.failed ??= t.error ?? new Error("IndexedDB write failed"); reject(this.failed); };
    });
    done.catch(() => {});
    this.last = this.last.then(() => done);
  }

  /** Everything committed so far is durable (or the first write failure). */
  async flushed() { await this.last; if (this.failed) throw this.failed; }

  close() { this.db.close(); }

  /** Delete the database `name`. */
  static async remove(name, { idb = globalThis.indexedDB } = {}) { await req(idb.deleteDatabase(name)); }
}

// MemoryStore's map key: the CID's bytes as a latin1 string (kernel.js).
function keyOf(b) { let s = ""; for (let i = 0; i < b.length; i++) s += String.fromCharCode(b[i]); return s; }
function unkeyOf(s) { const b = new Uint8Array(s.length); for (let i = 0; i < s.length; i++) b[i] = s.charCodeAt(i); return b; }

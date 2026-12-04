// The kernel's browser glue (kernel.js) against the current wasm (zig-out/web/skein-kernel.wasm): in
// `npm test`. A kernel change to an import or an export updates kernel.js / store.js / kernel.d.ts and
// this test with it (skein next, step 1). Build the wasm first: `npm run build:kernel`.

import { test } from "node:test";
import assert from "node:assert/strict";
import { existsSync, readFileSync, readdirSync, statSync } from "node:fs";
import { createHash } from "node:crypto";
import { join } from "node:path";
import { fileURLToPath } from "node:url";
import { decode, encode } from "@ipld/dag-cbor";
import { CID } from "multiformats/cid";
import { sha256 } from "multiformats/hashes/sha2";
import * as Digest from "multiformats/hashes/digest";
import { Kernel, MemoryStore } from "./kernel.js";

const WASM = fileURLToPath(new URL("../zig-out/web/skein-kernel.wasm", import.meta.url));
// The secp256k1 generator, compressed: a valid identity key.
const IDENTITY = Uint8Array.from(Buffer.from("0279be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f81798", "hex"));
const ROW = { kind: "request", path: "/kernel/head", role: "root", handler: "kernel.head" };

test("kernel.js: a minimal genesis (no apps) appended and processed; state, routes, a refused check", async () => {
  assert.ok(existsSync(WASM), `no wasm kernel at ${WASM}: build it first with \`npm run build:kernel\` (cd kernel-zig && zig build web)`);
  const k = await Kernel.load(readFileSync(WASM), { stores: { 1: new MemoryStore() }, peers: { notify() {} } });
  k.open(1);
  const call = (op, v) => decode(k.call(encode({ op, v: v ?? null })));

  const g = call("put", { kind: "genesis", identity: IDENTITY, handle: "glue", domain: "example.com", routes: [ROW] });
  assert.ok(CID.asCID(g.ok), `put: ${JSON.stringify(g)}`);
  const e = call("append", { kind: "log", prev: null, n: 0, time: [1, 0], genesis: g.ok });
  assert.ok(CID.asCID(e.ok), `append: ${JSON.stringify(e)}`);
  assert.equal(decode(k.start()).ok, null);
  assert.equal(decode(k.drain()).ok, null);

  const st = decode(k.state()).ok;
  assert.equal(st.state, undefined); // format 14: no state record, the log and the cursor
  assert.equal(String(st.log), String(e.ok));
  assert.equal(st.cursor, 1);

  const routes = call("routes").ok;
  assert.ok(CID.asCID(routes.tip));
  assert.deepEqual(routes.rows, [ROW]);

  const empty = new Uint8Array();
  const c = call("check", { request: { kind: "request", payload: { method: "GET", path: "/nothing", query: "", headers: {}, body: empty } }, time: [2, 0] });
  assert.equal(c.ok.refused.status, 404);
  assert.equal(c.ok.refused.code, "ERR_NOT_FOUND");
});

// The kernel's trap cases (kernel-zig/src/tests.zig `trap_cases`, the same modules exporting `_start`),
// run as programs through kernel.js on V8: each comes back in the kernel's class, with the kernel's
// one text for it (the same text the native build writes for the same module).
const T = {
  unreachable: "unreachable",
  memory: "memory access out of bounds",
  tableOrCall: "table access or indirect call failed",
  divideByZero: "divide by zero",
  integer: "integer result unrepresentable",
  other: "wasm trap",
};
const TRAP_CASES = [
  { name: "unreachable", body: [0x00], want: T.unreachable },
  { name: "i32.div_s by zero", body: [0x41, 1, 0x41, 0, 0x6d, 0x1a], want: T.divideByZero },
  { name: "i32.rem_s by zero", body: [0x41, 1, 0x41, 0, 0x6f, 0x1a], want: T.divideByZero },
  { name: "i32.div_s overflow", body: [0x41, 0x80, 0x80, 0x80, 0x80, 0x78, 0x41, 0x7f, 0x6d, 0x1a], want: T.integer },
  { name: "i32.trunc_f32_s of NaN", body: [0x43, 0, 0, 0xc0, 0x7f, 0xa8, 0x1a], want: T.integer },
  { name: "i32.trunc_f32_s of 1e10", body: [0x43, 0xf9, 0x02, 0x15, 0x50, 0xa8, 0x1a], want: T.integer },
  { name: "load out of bounds", body: [0x41, 0x7f, 0x28, 2, 0, 0x1a], mem: true, want: T.memory },
  { name: "memory.fill out of bounds", body: [0x41, 0x80, 0x80, 4, 0x41, 0, 0x41, 1, 0xfc, 0x0b, 0], mem: true, want: T.memory },
  { name: "call_indirect to a null entry", body: [0x41, 0, 0x11, 0, 0], table: true, want: T.tableOrCall },
  { name: "call_indirect past the table", body: [0x41, 5, 0x11, 0, 0], table: true, want: T.tableOrCall },
  { name: "call_indirect signature mismatch", body: [0x41, 0, 0x11, 0, 0], table: true, sig: true, want: T.tableOrCall },
  { name: "table.get past the table", body: [0x41, 5, 0x25, 0, 0x1a], table: true, want: T.tableOrCall },
  { name: "unaligned atomic load", body: [0x41, 1, 0xfe, 0x10, 2, 0, 0x1a], mem: true, want: T.other },
];

/**
 * tests.zig `trapModule`, exporting `_start`, with one function import (env.x, never called) in
 * front, as every real program has: kernel.js cannot compile a module with no function import (its
 * `compile` reads the empty import list at the kernel's empty-slice address). So the module's own
 * functions are 1 (`_start`) and 2 (the table entry for a signature mismatch).
 */
function trapModule({ body, mem = false, table = false, sig = false }) {
  const b = [0, 0x61, 0x73, 0x6d, 1, 0, 0, 0];
  b.push(...(sig ? [1, 8, 2, 0x60, 0, 0, 0x60, 0, 1, 0x7f] : [1, 4, 1, 0x60, 0, 0]));
  b.push(2, 9, 1, 3, ...Buffer.from("env"), 1, ...Buffer.from("x"), 0, 0);
  b.push(...(sig ? [3, 3, 2, 0, 1] : [3, 2, 1, 0]));
  if (table) b.push(4, 4, 1, 0x70, 0, 1);
  if (mem) b.push(5, 3, 1, 0, 1);
  b.push(7, 10, 1, 6, ...Buffer.from("_start"), 0, 1);
  if (sig) b.push(9, 7, 1, 0, 0x41, 0, 0x0b, 1, 2);
  const code = body.length + 2;
  b.push(10, code + 2 + (sig ? 5 : 0), sig ? 2 : 1, code, 0, ...body, 0x0b);
  if (sig) b.push(4, 0, 0x41, 0, 0x0b);
  return Uint8Array.from(b);
}

test("kernel.js: a program's trap comes back as its number; the kernel writes its class's text", async () => {
  const k = await Kernel.load(readFileSync(WASM), { stores: { 1: new MemoryStore() }, peers: { notify() {} } });
  k.open(1);
  const call = (op, v) => decode(k.call(encode({ op, v: v ?? null })));
  const g = call("put", { kind: "genesis", identity: IDENTITY, handle: "glue", domain: "example.com", routes: [ROW] });
  call("append", { kind: "log", prev: null, n: 0, time: [1, 0], genesis: g.ok });
  decode(k.start());
  decode(k.drain());

  const run = (name, wasm) => {
    const cid = CID.create(1, 0x55, sha256.digest(wasm));
    k.putBlock(cid.bytes, wasm);
    const p = call("put", { kind: "program", name, description: "", code: { wasm: cid }, inputs: {}, services: [] });
    assert.ok(CID.asCID(p.ok), `put ${name}: ${JSON.stringify(p)}`);
    const r = call("call", { program: p.ok, fn: "f", arg: new Uint8Array(), now: 1 });
    assert.ok(r.ok, `call ${name}: ${JSON.stringify(r)}`);
    return r.ok;
  };

  for (const c of TRAP_CASES) {
    const r = run("trap", trapModule(c));
    assert.equal(r.ok, false, c.name);
    assert.equal(r.error, `trap: trapped: ${c.want}`, c.name);
  }
  // A stack overflow is the step's fatal, bare (runner.zig).
  const so = run("trap", trapModule({ body: [0x10, 1] }));
  assert.equal(so.ok, false);
  assert.equal(so.error, "Maximum call stack size exceeded");
  // Nothing broken on the way out of a run that returns.
  const ok = run("trap", trapModule({ body: [] }));
  assert.equal(ok.ok, true, JSON.stringify(ok));
});

// WP-K1: one kernel opened, closed, opened again, and opened as a view.
test("kernel.js: open, close, open again; a view (a snapshot of the store) answers reads and refuses every write; one open at a time", async () => {
  const store = new MemoryStore();
  const k = await Kernel.load(readFileSync(WASM), { stores: { 1: store }, peers: { notify() {} } });
  const call = (op, v) => decode(k.call(encode({ op, v: v ?? null })));
  const empty = new Uint8Array();
  const nothing = { request: { kind: "request", payload: { method: "GET", path: "/nothing", query: "", headers: {}, body: empty } }, time: [2, 0] };

  k.open(1);
  const g = call("put", { kind: "genesis", identity: IDENTITY, handle: "glue", domain: "example.com", routes: [ROW] });
  call("append", { kind: "log", prev: null, n: 0, time: [1, 0], genesis: g.ok });
  decode(k.start());
  const st = decode(k.state()).ok;
  assert.equal(st.cursor, 1); // start = resume, then the drain
  const routes = call("routes").ok;
  const refused = call("check", nothing).ok;
  assert.throws(() => k.open(1), /already open/);
  k.stores[2] = store.snapshot();
  assert.throws(() => k.openView(2), /already open/);
  k.close();
  assert.deepEqual(decode(k.call(encode({ op: "routes", v: null }))).error, "no store open");

  // Opened again: the same instance, the same answers.
  k.open(1);
  assert.equal(String(decode(k.state()).ok.log), String(st.log));
  assert.deepEqual(call("routes").ok, routes);
  assert.deepEqual(call("check", nothing).ok, refused);
  k.close();

  // A view: the store's keys and pointers as committed now.
  k.stores[2] = store.snapshot();
  k.openView(2);
  assert.equal(String(decode(k.state()).ok.log), String(st.log));
  assert.equal(decode(k.state()).ok.cursor, 1);
  assert.deepEqual(call("routes").ok, routes);
  assert.deepEqual(call("check", nothing).ok, refused);
  assert.equal(String(call("tip").ok), String(st.log));
  assert.equal(call("idle").error ?? null, null);
  for (const [op, v] of [["commit", {}], ["append", {}], ["put", { kind: "x" }], ["putblock", {}], ["rebuild"], ["start"], ["drain"]]) {
    assert.equal(call(op, v).error, "a view writes nothing", op);
  }
  assert.equal(decode(k.start()).error, "a view writes nothing");
  assert.equal(decode(k.drain()).error, "a view writes nothing");
  const raw = Uint8Array.from([1, 2, 3]);
  assert.throws(() => k.putBlock(CID.create(1, 0x55, sha256.digest(raw)).bytes, raw), /a view writes nothing/);
  assert.throws(() => k.open(1), /already open/);
  k.close();
  k.close(); // nothing open: still 0

  // The view wrote nothing: the store's `log` is the tip it was opened at, its keys as they were.
  assert.equal(String(CID.decode(store.getPointer("log"))), String(st.log));
  assert.deepEqual(store.keys, k.stores[2].keys);
  k.open(1);
  assert.equal(String(decode(k.state()).ok.log), String(st.log));
  k.close();
});

test("kernel.js: a store in an older format (its `state` pointer) is refused by open and openView and left as it was", async () => {
  const store = new MemoryStore();
  const k = await Kernel.load(readFileSync(WASM), { stores: { 1: store }, peers: { notify() {} } });
  const block = (v) => { const bytes = encode(v); return { cid: CID.create(1, 0x71, sha256.digest(bytes)), bytes }; };
  const tip = block("an old log's tip");
  const old = block({ kind: "skein-state", format: 12, log: tip.cid, cursor: 3, heads: null, index: {} });
  store.putBlock(tip.cid.bytes, tip.bytes);
  store.putBlock(old.cid.bytes, old.bytes);
  store.setPointer("state", old.cid.bytes);
  const blocks = store.blocks.size;
  assert.throws(() => k.open(1), /format 14/);
  k.stores[2] = store.snapshot();
  assert.throws(() => k.openView(2), /format 14/);
  assert.throws(() => k.open(1), /format 14/); // still refused: nothing was written over it
  assert.equal(String(CID.decode(store.getPointer("state"))), String(old.cid));
  assert.equal(store.getPointer("log"), undefined);
  assert.equal(store.keys.size, 0);
  assert.equal(store.blocks.size, blocks);
});

test("kernel.js (WP-K2): MemoryStore moves a pointer from A to B only if it is still A — a stale or unwanted move drops its whole batch (\"moved\")", () => {
  const s = new MemoryStore();
  const a = Uint8Array.from([1]), b = Uint8Array.from([2]), c = Uint8Array.from([3]);
  const blk = Uint8Array.from([9]), bytes = Uint8Array.from([7]);
  // Expecting none: written when there is none.
  s.begin(); s.setPointer("p", a, null); assert.equal(s.commit(), true);
  assert.deepEqual(s.getPointer("p"), a);
  // Stale: p is a, not b — nothing of the batch applied.
  s.begin(); s.putBlock(blk, bytes); s.setPointer("p", c, b); assert.equal(s.commit(), "moved");
  assert.deepEqual(s.getPointer("p"), a);
  assert.equal(s.hasBlock(blk), false);
  // Expecting none where there is one: refused.
  s.begin(); s.setPointer("p", c, null); assert.equal(s.commit(), "moved");
  // The value it holds: written.
  s.begin(); s.putBlock(blk, bytes); s.setPointer("p", c, a); assert.equal(s.commit(), true);
  assert.deepEqual(s.getPointer("p"), c);
  assert.equal(s.hasBlock(blk), true);
  // Outside a batch: compared at once; a caller that names no expectation is not compared.
  assert.equal(s.setPointer("p", a, b), false);
  assert.equal(s.setPointer("p", a), true);
  assert.deepEqual(s.getPointer("p"), a);
});

test("kernel.js (WP-K2): a write that finds `log` moved fails the frame — {error: \"PointerMoved\", failed: {code: \"ERR_NOT_APPENDED\"}}, nothing written; the kernel answers it to start, drain and append until closed", async () => {
  const store = new MemoryStore();
  const k = await Kernel.load(readFileSync(WASM), { stores: { 1: store }, peers: { notify() {} } });
  const call = (op, v) => decode(k.call(encode({ op, v: v ?? null })));
  k.open(1); // an empty store: this writer expects no pointer
  const g = call("put", { kind: "genesis", identity: IDENTITY, handle: "glue", domain: "example.com", routes: [ROW] });
  // Another writer gives the store a log meanwhile.
  const other = encode({ another: "writer's log tip" });
  const otherCid = CID.create(1, 0x71, sha256.digest(other));
  store.putBlock(otherCid.bytes, other);
  store.setPointer("log", otherCid.bytes);
  const before = new Set(store.blocks.keys());
  // Entry 0 appended and processed: one write, refused (format 14).
  const r = call("append", { kind: "log", prev: null, n: 0, time: [1, 0], genesis: g.ok });
  assert.equal(r.error, "PointerMoved");
  assert.deepEqual(r.failed, { code: "ERR_NOT_APPENDED" });
  assert.equal(String(CID.decode(store.getPointer("log"))), String(otherCid));
  assert.equal(store.keys.size, 0); // none of the write's keys
  // The write dropped whole (its batch: the entry and its keys). Only the entry's own record, put before
  // the write's batch opened, may be there, named by nothing.
  const added = [...store.blocks.keys()].filter((k2) => !before.has(k2)).map((k2) => decode(store.blocks.get(k2)));
  assert.ok(added.length <= 1 && added.every((v) => v.kind === "log"), JSON.stringify(added.map((v) => v.kind)));
  for (const f of [() => decode(k.start()), () => decode(k.drain()), () => call("append", { kind: "log", prev: null, n: 0, time: [1, 0], genesis: g.ok })]) {
    const x = f();
    assert.equal(x.error, "PointerMoved");
    assert.deepEqual(x.failed, { code: "ERR_NOT_APPENDED" });
  }
  k.close();
  assert.equal(String(CID.decode(store.getPointer("log"))), String(otherCid)); // the close wrote nothing
});

// WP-K6b: skein_boot — an instance made from a tree of files, as the host does it: walk the folder
// (every regular file, `.git` skipped), put each file as a git blob object into a source store, call.
const ROOT = fileURLToPath(new URL("../../", import.meta.url));

function gitBlob(store, bytes) {
  const object = Buffer.concat([Buffer.from(`blob ${bytes.length}\0`), bytes]);
  const cid = CID.create(1, 0x78, Digest.create(0x11, createHash("sha1").update(object).digest()));
  store.putBlock(cid.bytes, new Uint8Array(object));
  return cid;
}

function walk(store, dir, at = "") {
  const out = [];
  for (const name of readdirSync(join(dir, at)).sort()) {
    const rel = at ? `${at}/${name}` : name;
    const st = statSync(join(dir, rel));
    if (st.isDirectory()) { if (name !== ".git") out.push(...walk(store, dir, rel)); continue; }
    out.push({ path: rel, mode: st.mode & 0o100 ? "100755" : "100644", blob: gitBlob(store, readFileSync(join(dir, rel))) });
  }
  return out;
}

function nodeImage(src) {
  const image = walk(src, join(ROOT, "images/default"));
  image.push({ path: "etc/apps.json", mode: "100644", blob: gitBlob(src, Buffer.from(JSON.stringify({ install: ["../chain"] }))) });
  return image;
}
const bootArgs = (image, apps) => encode({ image, apps, identity: IDENTITY, handle: "node", domain: "localhost", network: "regtest", time: [1764547200, 0] });

test("kernel.js: boot — the node image: first the entry it still needs, then made; closed after; opened: routes, tip, cursor", async () => {
  const src = new MemoryStore(), dst = new MemoryStore();
  const k = await Kernel.load(readFileSync(WASM), { stores: { 1: src, 2: dst }, peers: { notify() {} } });
  const image = nodeImage(src);

  // No files for the chain app yet: the kernel names the entry; nothing written.
  const need = decode(k.boot(1, 2, bootArgs(image, {})));
  assert.deepEqual(need, { need: ["../chain"] });
  assert.equal(dst.blocks.size, 0);
  assert.equal(dst.getPointer("log"), undefined);

  const chain = walk(src, join(ROOT, "kernel-zig/test/boot/chain"));
  const before = src.blocks.size;
  const made = decode(k.boot(1, 2, bootArgs(image, { "../chain": chain })));
  assert.deepEqual(made.apps, ["chain"]);
  assert.equal(made.own_chain, true);
  for (const f of ["entry", "genesis", "tree"]) assert.ok(CID.asCID(made[f]), f);
  assert.equal(src.blocks.size, before); // the source is only read
  assert.equal(src.getPointer("log"), undefined);

  // Nothing is open after boot: a writer opens; the instance is entry 0 processed.
  k.open(2);
  const call = (op, v) => decode(k.call(encode({ op, v: v ?? null })));
  const st = decode(k.state()).ok;
  assert.equal(st.cursor, 1);
  assert.equal(String(st.log), String(made.entry));
  assert.equal(String(call("tip").ok), String(made.entry));
  const rows = call("routes").ok.rows;
  assert.equal(rows.length, 8);
  assert.deepEqual(rows.slice(5).map((r) => r.name ?? r.path), ["chain", "chain/proof", "/chain/rejected"]);
  assert.equal(String(call("head", "main").ok), String(made.tree));
  assert.ok(CID.asCID(call("head", "chain/app").ok));
  assert.equal(String(CID.decode(dst.getPointer("log"))), String(st.log));
  k.close();
});

test("kernel.js: boot — a refusal leaves dst without a block or a pointer; refused while open; refused over an instance", async () => {
  const src = new MemoryStore(), dst = new MemoryStore();
  const k = await Kernel.load(readFileSync(WASM), { stores: { 1: src, 2: dst, 3: new MemoryStore() }, peers: { notify() {} } });
  const image = nodeImage(src).filter((f) => f.path !== "etc/routes.json");
  assert.throws(() => k.boot(1, 2, bootArgs(image, {})), /etc\/routes\.json: missing/);
  assert.equal(dst.blocks.size, 0);
  assert.equal(dst.getPointer("log"), undefined);
  assert.throws(() => k.boot(1, 2, Uint8Array.from([0xff])), /args malformed: not dag-cbor/);

  k.open(3);
  assert.throws(() => k.boot(1, 2, bootArgs(nodeImage(src), {})), /already open/);
  k.close();

  const chain = walk(src, join(ROOT, "kernel-zig/test/boot/chain"));
  decode(k.boot(1, 2, bootArgs(nodeImage(src), { "../chain": chain })));
  const ptr = dst.getPointer("log");
  assert.throws(() => k.boot(1, 2, bootArgs(nodeImage(src), { "../chain": chain })), /dst not empty: it has a log/);
  assert.equal(String(CID.decode(dst.getPointer("log"))), String(CID.decode(ptr)));
});

test("kernel.js (WP-K4): a service event — flagged, its place and a block — commits into its service row; `delivered` names its place on a view; the same place again is 409 ERR_DELIVERED; an unflagged one 403 ERR_SERVICE; `events` answers on a view", async () => {
  const store = new MemoryStore();
  const k = await Kernel.load(readFileSync(WASM), { stores: { 1: store }, peers: { notify() {} } });
  k.open(1);
  const call = (op, v) => decode(k.call(encode({ op, v: v ?? null })));
  const SVC = { kind: "event", name: "x/svc", service: "chain", handler: "x.h" };
  const g = call("put", { kind: "genesis", identity: IDENTITY, handle: "glue", domain: "example.com", routes: [ROW, SVC] });
  call("append", { kind: "log", prev: null, n: 0, time: [1, 0], genesis: g.ok });
  decode(k.start());
  assert.equal(call("delivered", { name: "x/svc" }).ok, null); // nothing delivered yet

  const thread = CID.create(1, 0x71, await sha256.digest(encode({ kind: "thread", of: "the node" })));
  const bytes = new TextEncoder().encode("a transaction");
  const block = CID.create(1, 0x55, await sha256.digest(bytes));
  const arrival = (s, i, flagged = true) => ({
    event: { kind: "event", app: "chain", event: "chain/watch/glue/x/svc", v: s },
    name: "x/svc", time: [2, s],
    ...(flagged ? { service: "chain", place: { s, i, thread }, blocks: [{ cid: block, bytes }] } : {}),
  });
  const c = call("check", arrival(5, 0));
  assert.ok(c.ok.ready, JSON.stringify(c));
  assert.equal(c.ok.ready.service, "chain");
  const o = call("commit", c.ok.ready);
  assert.ok(o.ok.committed, JSON.stringify(o));
  assert.deepEqual(k.getBlock(block.bytes), bytes);
  const entry = decode(k.getBlock(o.ok.committed.entry.bytes));
  assert.equal(entry.door.place.s, 5);
  assert.equal(String(entry.door.blocks[0]), String(block));

  const un = call("check", arrival(6, 0, false));
  assert.equal(un.ok.refused.status, 403);
  assert.equal(un.ok.refused.code, "ERR_SERVICE");

  // The host's view of the instance: the marker, the refusal of a redelivery, the events read.
  k.close();
  k.stores[2] = store.snapshot();
  k.openView(2);
  const d = call("delivered", { name: "x/svc" }).ok;
  assert.equal(d.s, 5);
  assert.equal(d.i, 0);
  assert.equal(String(d.thread), String(thread));
  const again = call("check", arrival(5, 0));
  assert.equal(again.ok.refused.status, 409);
  assert.equal(again.ok.refused.code, "ERR_DELIVERED");
  assert.ok(call("check", arrival(7, 0)).ok.ready);
  assert.deepEqual(call("events", { prefix: "" }).ok, []);
  assert.deepEqual(call("events", { name: "x/svc", after: { s: 5, i: 0, thread }, limit: 10 }).ok, []);
  assert.match(call("events", { limit: 1 }).error, /^events: want/);
  k.close();
});

test("kernel.js (WP-K5): the chain service — a handler-less row's chain.beef asks the host (`request(\"chain\")`) and CHECK hands off with its pass and the row, nothing written; a host with no chain service refuses 500; the `chain` import answers {root} in a check, refused when the host has no service", async () => {
  const store = new MemoryStore();
  const peers = { notify() {} }; // no `request` yet: the glue's own default answers
  const k = await Kernel.load(readFileSync(WASM), { stores: { 1: store }, peers });
  k.open(1);
  const call = (op, v) => decode(k.call(encode({ op, v: v ?? null })));
  // The app `next` (the kernel's test program, test/call/next.wasm), holding the chain service.
  const wasm = readFileSync(fileURLToPath(new URL("../test/call/next.wasm", import.meta.url)));
  const mod = CID.create(1, 0x55, await sha256.digest(wasm));
  assert.ok(call("putblock", { cid: mod, bytes: wasm }).ok);
  const prog = call("put", { kind: "program", name: "next", app: "next", code: { wasm: mod }, inputs: {}, services: [], description: "the skein-next test program" }).ok;
  const app = call("put", { kind: "app", name: "next", programs: { main: prog } }).ok;
  const SVC = { kind: "event", name: "next/svc", service: "chain", handler: "next.main.event" };
  const SUBMIT = { kind: "request", path: "/submit", role: "anyone", checks: ["chain.beef"], callback: "next/svc", answer: "/read" };
  const STATE = { kind: "request", path: "/state", role: "anyone", checks: ["next.main.chainstate"], handler: "next.main.handle" };
  const g = call("put", { kind: "genesis", identity: IDENTITY, handle: "glue", domain: "example.com", routes: [ROW, SVC, SUBMIT, STATE], heads: { "next/app": app }, services: { next: ["chain"] } });
  call("append", { kind: "log", prev: null, n: 0, time: [1, 0], genesis: g.ok });
  decode(k.start());
  const tip = call("tip").ok;
  const req = (path, body) => ({ request: { kind: "request", payload: { method: "POST", path, query: "", headers: {}, body } }, time: [3, 0] });
  const beef = new TextEncoder().encode("a beef");

  // No chain service on this host: the glue's own answer, carried into the refusal.
  const none = call("check", req("/submit", beef));
  assert.equal(none.ok.refused.status, 500);
  assert.equal(none.ok.refused.code, "ERR_CHECK");
  assert.equal(none.ok.refused.reason, "check chain.beef: the chain service failed: this host answers no chain");
  const seenNone = call("check", req("/state", new Uint8Array()));
  assert.equal(seenNone.ok.refused.reason, "error chain: the chain service failed: this host answers no chain");

  // A host whose chain service passes: the hand-off, the pass exactly as given, the row.
  const asked = [];
  const ticket = new Uint8Array(16).fill(5);
  peers.request = (op, v) => {
    asked.push([op, decode(v)]);
    return op === "chain" ? { ok: encode(decode(v).op === "state" ? { root: null } : { pass: { ticket } }) } : { error: "no" };
  };
  const h = call("check", req("/submit", beef));
  assert.ok(h.ok.handoff, JSON.stringify(h));
  assert.deepEqual(h.ok.handoff.chain, [{ ticket }]);
  assert.deepEqual(h.ok.handoff.checks, ["chain.beef"]);
  assert.equal(h.ok.handoff.row.callback, "next/svc");
  assert.equal(h.ok.handoff.row.answer, "/read");
  assert.equal(asked.length, 1);
  assert.equal(asked[0][0], "chain");
  assert.deepEqual(asked[0][1], { op: "register", body: beef, callback: "next/svc" });
  assert.equal(String(call("tip").ok), String(tip)); // nothing written
  // The import, on a view: the service's root.
  k.close();
  k.stores[2] = store.snapshot();
  k.openView(2);
  const seen = call("check", req("/state", new Uint8Array()));
  assert.equal(seen.ok.refused.status, 418);
  assert.equal(seen.ok.refused.reason, "root null");
  assert.deepEqual(asked[1], ["chain", { op: "state" }]);
  assert.ok(call("check", req("/submit", beef)).ok.handoff);
  k.close();
});

// WP-K8: the program-memory mirror (engine_v8.zig) is never cleared, so the kernel must read a byte of a
// program's memory only after fetching its page in the same host call. The test build
// (zig-out/web-poison: `npm run build:kernel:test`, never shipped) overwrites the whole mirror at the start
// of every host call with a byte that changes per call: a read that skipped the fetch sees that byte, never
// the program's. The same calls on both builds answer byte for byte the same, and each echo is exact.
// Bodies cross 4 KiB pages and differ per call, so no earlier call or run leaves the right bytes behind.
const POISONED = fileURLToPath(new URL("../zig-out/web-poison/skein-kernel.wasm", import.meta.url));

test("kernel.js (WP-K8): every byte read of a program's memory is fetched in the same call — the poisoned test build answers byte for byte as the real one", async () => {
  assert.ok(existsSync(POISONED), `no poisoned test kernel at ${POISONED}: build it first with \`npm run build:kernel:test\` (cd kernel-zig && zig build web-poison --release)`);
  const wasm = readFileSync(fileURLToPath(new URL("../test/call/next.wasm", import.meta.url)));
  const mod = CID.create(1, 0x55, await sha256.digest(wasm));
  // The app `next` holds the chain service and the host answers it, so `chainstate` goes through the
  // `chain` import, the host and back (take, error): more host calls per run over the same pages.
  const peers = { notify() {}, request: (op, v) => ({ ok: encode(op === "chain" && decode(v).op === "state" ? { root: null } : { pass: {} }) }) };
  const open = async (file) => {
    const k = await Kernel.load(readFileSync(file), { stores: { 1: new MemoryStore() }, peers });
    k.open(1);
    const raw = (op, v) => k.call(encode({ op, v: v ?? null }));
    assert.ok(decode(raw("putblock", { cid: mod, bytes: wasm })).ok);
    const prog = decode(raw("put", { kind: "program", name: "next", app: "next", code: { wasm: mod }, inputs: {}, services: [], description: "" })).ok;
    const app = decode(raw("put", { kind: "app", name: "next", programs: { main: prog } })).ok;
    const g = decode(raw("put", { kind: "genesis", identity: IDENTITY, handle: "glue", domain: "example.com", routes: [ROW], heads: { "next/app": app }, services: { next: ["chain"] } }));
    decode(raw("append", { kind: "log", prev: null, n: 0, time: [1, 0], genesis: g.ok }));
    decode(k.start());
    assert.ok(CID.asCID(prog));
    return { k, raw, prog };
  };
  const real = await open(WASM);
  const poisoned = await open(POISONED);
  assert.equal(String(poisoned.prog), String(real.prog));
  const body = (n, seed) => Uint8Array.from({ length: n }, (_, i) => (i * 31 + seed * 7 + (i >> 12)) & 0xff);
  const calls = [];
  for (const [i, n] of [0, 1, 4095, 4096, 4097, 9000, 20000, 9000, 4097, 70000].entries()) {
    calls.push({ fn: "principal", body: body(n, i) });
    calls.push({ fn: "pass" }, { fn: "reject" }, { fn: "chainstate", arg: { op: "state" } }, { fn: "chainstate", arg: { op: "nothing" } });
  }
  for (const c of calls) {
    const arg = c.body ? encode({ body: c.body }) : c.arg ? encode(c.arg) : new Uint8Array();
    const v = { program: real.prog, fn: c.fn, arg, now: 1 };
    const a = Buffer.from(real.raw("call", v));
    const b = Buffer.from(poisoned.raw("call", v));
    assert.ok(b.equals(a), `${c.fn} ${c.body?.length ?? ""}: the poisoned build answered ${JSON.stringify(decode(b))}, the real one ${JSON.stringify(decode(a))}`);
    const r = decode(a).ok;
    assert.ok(r, `${c.fn}: ${JSON.stringify(decode(a))}`);
    if (c.fn === "chainstate") assert.equal(r.ok, true, JSON.stringify(r));
    if (c.body) {
      assert.equal(r.ok, true, JSON.stringify(r));
      assert.deepEqual(decode(r.result).pass.principal, c.body);
    }
  }
  real.k.close();
  poisoned.k.close();
});

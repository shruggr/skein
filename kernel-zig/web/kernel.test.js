// The kernel's browser glue (kernel.js) against the current wasm (zig-out/web/skein-kernel.wasm): in
// `npm test`. A kernel change to an import or an export updates kernel.js / store.js / kernel.d.ts and
// this test with it (skein next, step 1). Build the wasm first: `npm run build:kernel`.

import { test } from "node:test";
import assert from "node:assert/strict";
import { existsSync, readFileSync } from "node:fs";
import { fileURLToPath } from "node:url";
import { decode, encode } from "@ipld/dag-cbor";
import { CID } from "multiformats/cid";
import { sha256 } from "multiformats/hashes/sha2";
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
  assert.ok(CID.asCID(st.state));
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

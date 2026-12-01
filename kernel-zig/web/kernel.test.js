// The kernel's browser glue (kernel.js) against the current wasm (zig-out/web/skein-kernel.wasm): in
// `npm test`. A kernel change to an import or an export updates kernel.js / store.js / kernel.d.ts and
// this test with it (skein next, step 1). Build the wasm first: `npm run build:kernel`.

import { test } from "node:test";
import assert from "node:assert/strict";
import { existsSync, readFileSync } from "node:fs";
import { fileURLToPath } from "node:url";
import { decode, encode } from "@ipld/dag-cbor";
import { CID } from "multiformats/cid";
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

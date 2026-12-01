// GH6's DAG-JSON vectors (plan-go-host-g1-g2.md D "GH6"): what an event record is as the Node host serves it
// (events.ts dataOf: @ipld/dag-json's encode of the record decoded from DAG-CBOR), for the Go cbor package's
// EncodeDagJSON to match byte for byte. Run from the repo root:
//
//   node --experimental-strip-types --no-warnings host-go/fixtures/dagjson-vectors.ts
//
// Writes host-go/testdata/cbor/dagjson.json: [{name, cbor (hex), json, decoded (each the text's UTF-8, hex)}] —
// `json`: the value's DAG-JSON; `decoded`: the DAG-JSON of the value encoded as DAG-CBOR and decoded again, as the
// host serves a stored record (they differ where cborg's decode changes a value: it drops a text string's
// leading U+FEFF, TextDecoder's BOM rule).
// Nothing under src/ is changed.

import { readFileSync } from "node:fs";
import * as fs from "node:fs/promises";
import { join, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import * as dagCbor from "@ipld/dag-cbor";
import * as dagJson from "@ipld/dag-json";
import { CID } from "multiformats/cid";
import { encode } from "../../src/runtime/cid.ts";

const HERE = fileURLToPath(new URL(".", import.meta.url));
const REPO = resolve(HERE, "../..");
const OUT = join(REPO, "host-go/testdata/cbor");

const sdk = JSON.parse(readFileSync(join(REPO, "node_modules/@bsv/sdk/package.json"), "utf8")).version as string;
console.log(`@bsv/sdk ${sdk}`);
if (sdk !== "2.8.6") { console.error(`the vectors are made with @bsv/sdk 2.8.6, not ${sdk}`); process.exit(1); }

const hex = (b: Uint8Array) => Buffer.from(b).toString("hex");
const cid1 = encode({ a: 1 }).cid;
const cid0 = CID.parse("QmPZ9gcCEpqKTo6aq61g2nXGUhM4iCL3ewB6LDXZCtioEB");
const bytes = (n: number) => Uint8Array.from({ length: n }, (_, i) => (i * 37 + 11) & 255);

const corpus: Array<[string, unknown]> = [
  ["an event record", { kind: "event", event: "next/ping", app: "next" }],
  ["a chain pointer", { kind: "chain", root: cid1, height: 840000 }],
  ["a proof event", { kind: "event", event: "chain/tx/ab", app: "chain", txid: "ab".repeat(32), path: bytes(40), state: "mined", height: 7 }],
  ["integers", { a: 0, b: -1, c: 23, d: 24, e: 255, f: 256, g: 65535, h: 65536, i: 2 ** 32, j: 2 ** 53 - 1, k: -(2 ** 53 - 1) }],
  ["big integers", { a: 2n ** 53n, b: 2n ** 63n - 1n, c: 2n ** 64n - 1n, d: -(2n ** 63n), e: -(2n ** 64n), f: -(2n ** 53n) - 1n }],
  ["floats", { a: 1.5, b: -0.25, c: 1e21, d: 1e-7, e: 123456789.125, f: 5e-324, g: 1.7976931348623157e308, h: 0.1, i: 1e-6, j: 1.234e-7, k: 2 ** 53 + 2, l: 1e300, m: 3.14159, n: -1e-10 }],
  ["floats that are integers", [dagCbor.decode(Uint8Array.from([0xfb, 0x3f, 0xf0, 0, 0, 0, 0, 0, 0])), dagCbor.decode(Uint8Array.from([0xfb, 0x80, 0, 0, 0, 0, 0, 0, 0]))]],
  ["a leading BOM in a value and a key", { "\ufeffk": "\ufeffv", l: ["\ufeff", "a\ufeff", "\ufeff\ufeffx"] }],
  ["strings", ["", "a", "\"", "\\", "\b\f\n\r\t", "\u0000\u0001\u001f", "\u007f", "<>&'", "  ", "é", "\u{1f600}", "\ufeff", "/", "\u{10ffff}"]],
  ["key order: UTF-16, not UTF-8", { "\u{10000}": 1, "￿": 2, "": 3, z: 4, a: 5, aa: 6, B: 7, "": 8, "é": 9, "1": 10, "10": 11, "2": 12 }],
  ["bytes", { empty: new Uint8Array(), one: bytes(1), two: bytes(2), three: bytes(3), many: bytes(70) }],
  ["links", { v1: cid1, v0: cid0, list: [cid1, cid0] }],
  ["nested", { a: [{ b: [[], {}, null, true, false] }], c: { d: { e: { f: "g" } } } }],
  ["a map with a '/' key", { "/": "x", bytes: "y" }],
  ["a map like a link", { "/": { bytes: "zz" } }],
  ["top-level values", [null, true, false, 0, "s"]],
];
const out = corpus.map(([name, v]) => {
  const c = dagCbor.encode(v);
  const back = dagCbor.decode(c);
  return { name, cbor: hex(c), json: hex(dagJson.encode(v)), decoded: hex(dagJson.encode(back)) };
});
await fs.mkdir(OUT, { recursive: true });
await fs.writeFile(join(OUT, "dagjson.json"), `${JSON.stringify(out, null, 1)}\n`);
console.log(`host-go/testdata/cbor/dagjson.json: ${out.length} values`);

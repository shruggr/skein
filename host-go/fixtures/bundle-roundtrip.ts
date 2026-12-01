// GH2's bundle vector: a bundle read and written again by kernel.js (kernel-zig/web/kernel.js
// readBundle into a MemoryStore, writeBundle out). The Go tests check that a Go-written bundle comes
// back byte for byte and that Go reads kernel.js's.
//
//   node --experimental-strip-types --no-warnings host-go/fixtures/bundle-roundtrip.ts <in> <out>

import { readFileSync, writeFileSync } from "node:fs";
// @ts-expect-error kernel.js is plain JS without types
import { MemoryStore, readBundle, writeBundle } from "../../kernel-zig/web/kernel.js";

const [inp, out] = process.argv.slice(2);
if (!inp || !out) { process.stderr.write("usage: bundle-roundtrip.ts <in> <out>\n"); process.exit(2); }
writeFileSync(out, writeBundle(readBundle(new Uint8Array(readFileSync(inp)), new MemoryStore())));

// Test-only preload (plan-go-host-g1-g2.md G1, "what must be pinned"): the process's randomness
// becomes a stream both hosts can draw the same bytes from. Loaded with
//
//   node --experimental-strip-types --no-warnings --import ./host-go/fixtures/pin-random.ts …
//
// it replaces globalThis.crypto.getRandomValues — what @bsv/sdk's Random reads on every call
// (Random.js:17-30) and what src/client/raw.ts:48 calls — with the stream
//
//   SHA-256(seed ‖ u64be(0)) ‖ SHA-256(seed ‖ u64be(1)) ‖ …     (seed: UTF-8 bytes)
//
// consumed in order across calls, a call taking as many bytes as its array holds. The seed is
// SKEIN_TEST_SEED (default "skein"); globalThis.__skeinSeed(seed) starts the stream again from its
// first byte. The Go host's tests and its G1 fixture host draw the same stream (keys/stream_test.go
// is the Go form). Nothing under src/ is changed: this only replaces a global.

import { createHash } from "node:crypto";

let seed = Buffer.from(process.env.SKEIN_TEST_SEED ?? "skein", "utf8");
let counter = 0n;
let pool = Buffer.alloc(0);

function next(n: number): Buffer {
  while (pool.length < n) {
    const c = Buffer.alloc(8);
    c.writeBigUInt64BE(counter++);
    pool = Buffer.concat([pool, createHash("sha256").update(seed).update(c).digest()]);
  }
  const out = pool.subarray(0, n);
  pool = pool.subarray(n);
  return Buffer.from(out);
}

function getRandomValues<T extends ArrayBufferView | null>(array: T): T {
  if (array === null) return array;
  const view = new Uint8Array(array.buffer, array.byteOffset, array.byteLength);
  view.set(next(view.byteLength));
  return array;
}

Object.defineProperty(globalThis.crypto, "getRandomValues", { value: getRandomValues, configurable: true, writable: true });

(globalThis as { __skeinSeed?: (s: string) => void }).__skeinSeed = (s: string) => {
  seed = Buffer.from(s, "utf8");
  counter = 0n;
  pool = Buffer.alloc(0);
};

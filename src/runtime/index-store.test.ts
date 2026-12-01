// The store format of issue #30 read from TypeScript (index-store.ts): the
// Merkle search tree (canonical, ordered). The test of a whole instance
// written by the Zig kernel through the Node server host is
// src/host/index-store.test.ts (`npm run test:node-host`; WP-N0).

import { test } from "node:test";
import assert from "node:assert/strict";
import { buildTree, cat, compare, be64, Trees } from "./index-store.ts";

test("mst: lookups, ordered ranges and prefixes; one tree per set whatever the order", () => {
  const pairs: Array<[Uint8Array, unknown]> = [];
  for (let i = 0; i < 3000; i++) pairs.push([cat(be64(i * 7919 % 3001), Uint8Array.of(i & 3)), i]);
  const blocks = new Map<string, Uint8Array>();
  const a = buildTree(pairs);
  for (const b of a.blocks) blocks.set(b.cid.toString(), b.bytes);
  const shuffled = [...pairs].sort(() => Math.random() - 0.5);
  assert.ok(buildTree(shuffled).root!.equals(a.root!));
  assert.ok(a.blocks.length > 50, `fan-out ~32: ${a.blocks.length} nodes`);
  const t = new Trees((c) => blocks.get(c.toString()));
  for (const [k, v] of pairs.slice(0, 200)) assert.equal(t.lookup(a.root, k), v);
  assert.equal(t.lookup(a.root, Uint8Array.of(1, 2, 3)), undefined);
  const all = [...t.range(a.root)];
  assert.equal(all.length, 3000);
  for (let i = 1; i < all.length; i++) assert.ok(compare(all[i - 1][0], all[i][0]) < 0);
  const mid = [...t.range(a.root, be64(1000), be64(2000))];
  assert.deepEqual(mid.map(([k]) => k), all.map(([k]) => k).filter((k) => compare(k, be64(1000)) >= 0 && compare(k, be64(2000)) < 0));
  assert.ok(mid.length > 990);
  assert.equal([...t.prefixed(a.root, be64(5))].length, 1);
  assert.equal(buildTree([]).root, null);
});

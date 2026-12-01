// Overlay sync against a peer's odd answers (build-syncfix, 2026-12-01): a path that cannot be cut
// ends nothing but that transaction; the cut path right for every leaf of blocks of 1..17; a peer's
// numbers never size the work beyond our own headers.

import { test } from "node:test";
import assert from "node:assert/strict";
import { createHash } from "node:crypto";
import * as dagCbor from "@ipld/dag-cbor";
import { MerklePath } from "@bsv/sdk";
import { cutPath, OverlaySync } from "./sync.ts";

const sha256d = (b: Uint8Array) => createHash("sha256").update(createHash("sha256").update(b).digest()).digest();
const disp = (b: Uint8Array) => Buffer.from(b).reverse().toString("hex");
const txidOf = (s: string) => disp(sha256d(Buffer.from(s)));
const hashOf = (h: number) => Buffer.from(sha256d(Buffer.from(`header ${h}`))).toString("hex");

/** The block's merkle tree, computed here (Bitcoin's rule: an odd level's last node paired with itself). */
function tree(ts: string[]): Buffer[][] {
  const lv: Buffer[][] = [ts.map((t) => Buffer.from(t, "hex").reverse())];
  while (lv.at(-1)!.length > 1) {
    const p = lv.at(-1)!, n: Buffer[] = [];
    for (let j = 0; j < p.length; j += 2) n.push(sha256d(Buffer.concat([p[j]!, p[j + 1] ?? p[j]!])));
    lv.push(n);
  }
  return lv;
}
const rootOf = (ts: string[]) => disp(tree(ts).at(-1)![0]!);

/** Every leaf at level 0 (BRC-74 allows it; the tests build blocks so: testbeef.ts, sync-instances.test.ts). */
const level0 = (height: number, ts: string[]) => new MerklePath(height, [ts.map((t, i) => ({ offset: i, hash: t, txid: true }))]);
/** One leaf's path as ARC and skein-sdk's chain module write it: every level, a missing right sibling a duplicate. */
function oneLeaf(height: number, ts: string[], i: number): MerklePath {
  if (ts.length === 1) return level0(height, ts);
  const lv = tree(ts);
  const path = [];
  for (let k = 0; k < lv.length - 1; k++) {
    const so = (i >> k) ^ 1;
    const level: Array<{ offset: number; hash?: string; txid?: boolean; duplicate?: boolean }> = k === 0 ? [{ offset: i, hash: ts[i], txid: true }] : [];
    level.push(so < lv[k]!.length ? { offset: so, hash: disp(lv[k]![so]!) } : { offset: so, duplicate: true });
    path.push(level.sort((a, b) => a.offset - b.offset));
  }
  return new MerklePath(height, path);
}

test("sync (cut): every leaf of blocks of 1..17 transactions — its cut path's root is the block's, from a level-0-only BUMP and from multi-level ones; where @bsv/sdk's extract cuts, the bytes are its own", () => {
  let cuts = 0, mended = 0;
  for (let n = 1; n <= 17; n++) {
    const ts = Array.from({ length: n }, (_, i) => txidOf(`b${n}.${i}`));
    const root = rootOf(ts);
    const all = oneLeaf(900 + n, ts, 0);
    for (let i = 1; i < n; i++) all.combine(oneLeaf(900 + n, ts, i));
    const sources = [level0(900 + n, ts), all, ...ts.map((_, i) => oneLeaf(900 + n, ts, i))];
    for (const src of sources) {
      const mp = MerklePath.fromHex(src.toHex()); // as sync reads a peer's list
      for (const l of mp.path[0]!) {
        if (!l.hash || !l.txid) continue;
        const cut = MerklePath.fromBinary(cutPath(mp, l.hash).toBinary());
        assert.equal(cut.computeRoot(l.hash), root, `block of ${n}, leaf ${l.offset}`);
        assert.equal(cut.blockHeight, 900 + n);
        assert.ok(cut.path[0]!.some((x) => x.hash === l.hash && x.txid), "its leaf, flagged a txid");
        cuts++;
        let sdk: string | undefined;
        try { sdk = mp.extract([l.hash]).toHex(); } catch { mended++; }
        if (sdk !== undefined) assert.equal(cut.toHex(), sdk, "extract's own bytes where it cuts");
        else assert.ok(mp.path.length === 1 && n % 2 === 1 && l.offset === n - 1 && n > 1, `only the last leaf of an odd level-0-only block is mended (n ${n}, leaf ${l.offset})`);
      }
    }
  }
  assert.equal(mended, 8, "blocks of 3, 5 … 17: their last leaf from the level-0-only BUMP");
  assert.ok(cuts > 300);
});

/**
 * One instance's OverlaySync against one peer `P` over fakes: the chain 2..13 (block 5 of three
 * transactions, the others of two), each block's BUMP level-0-only; our headers up to `ourTip`.
 */
function harness(o: { locator: Record<string, unknown>; held?: string[]; ourTip?: number; rangeHeights?: number; blocks?: (h: number) => unknown; next?: (from: number, to: number) => unknown }) {
  const BLOCKS: Record<number, string[]> = {};
  for (let h = 2; h <= 13; h++) BLOCKS[h] = Array.from({ length: h === 5 ? 3 : 2 }, (_, i) => txidOf(`t ${h}.${i}`));
  const ourTip = o.ourTip ?? 13;
  const out = { lines: [] as string[], admitted: [] as Array<{ fromHeight: number; toHeight: number }>, headers: [] as number[], proofs: [] as Array<{ txid: string; height: number; rootOk: boolean }>, delivered: [] as string[], BLOCKS };
  const held = new Set(o.held ?? []);
  const sync = new OverlaySync({
    overlayOf: () => "overlay",
    local: async (_h, _a, fn) => fn === "anchors" ? { topic: "tm_t", anchors: [] } : fn === "admitted" ? { topic: "tm_t", blocks: [], nextHeight: null } : {},
    submit: async (_h, _a, beef) => { out.delivered.push(Buffer.from(beef).toString()); return { verdict: "accept" }; },
    holdsTx: async (_h, t) => held.has(t),
    proof: async (_h, t, path) => {
      const mp = MerklePath.fromBinary(Array.from(path));
      out.proofs.push({ txid: t, height: mp.blockHeight, rootOk: mp.computeRoot(t) === rootOf(BLOCKS[mp.blockHeight]!) });
    },
    header: async (_h, height) => {
      out.headers.push(height);
      return height >= 2 && height <= ourTip && BLOCKS[height] ? { hash: hashOf(height), root: rootOf(BLOCKS[height]!) } : undefined;
    },
    request: async (_h, _p, _a, topic, frame) => {
      const req = dagCbor.decode(frame) as Record<string, unknown>;
      if (req.kind === "locator") return dagCbor.encode({ kind: "locator", topic, ...o.locator });
      if (req.kind === "admitted") {
        const from = req.fromHeight as number, to = req.toHeight as number;
        out.admitted.push({ fromHeight: from, toHeight: to });
        const blocks = [];
        for (let h = from; h <= Math.min(to, 13); h++) {
          if (BLOCKS[h]) blocks.push(o.blocks?.(h) ?? { height: h, blockHash: hashOf(h), txids: BLOCKS[h], bump: level0(h, BLOCKS[h]!).toHex() });
        }
        return dagCbor.encode({ kind: "admitted", topic, blocks, nextHeight: o.next ? o.next(from, to) : null });
      }
      if (req.kind === "tx") return dagCbor.encode({ kind: "tx", txid: req.txid as string, beef: Buffer.from(String(req.txid)) });
      if (req.kind === "tail") return dagCbor.encode({ kind: "tail", topic, txids: [] });
      return dagCbor.encode({ kind: "error", message: "no such request" });
    },
    beats: () => [], ownBeat: () => undefined, self: () => "me",
    log: (_s, l) => out.lines.push(l),
    ...(o.rangeHeights ? { rangeHeights: o.rangeHeights } : {}),
  });
  return { sync, out, run: async () => { sync.reconnect("h", "overlay", "tm_t", "P"); await sync.idle(); return out; } };
}

test("sync (cut): the last transaction of an odd block held by the chain app — its proof cut and admitted; the rest of the pull goes on (it ended the reconcile before: \"Missing hash for index 2 at height 0\")", async () => {
  const B = (h: number, i: number) => txidOf(`t ${h}.${i}`);
  const { run } = harness({ locator: { genesisHeight: 5, tipHeight: 6 }, held: [B(5, 1), B(5, 2), B(6, 0)] });
  const out = await run();
  assert.deepEqual(out.proofs, [{ txid: B(5, 1), height: 5, rootOk: true }, { txid: B(5, 2), height: 5, rootOk: true }, { txid: B(6, 0), height: 6, rootOk: true }]);
  assert.deepEqual(out.delivered, [B(5, 0), B(6, 1)], "the ones not held fetched, block 6's too");
  assert.deepEqual(out.lines, ["sync: tm_t: agreed with P through 4; pulling 5..6 from 1 peer(s)"]);
});

test("sync (cut): a path that cannot be cut from a block that checked skips that transaction with a line — not the peer lying: the rest of the block and the next block go on, the peer kept", async () => {
  const B = (h: number, i: number) => txidOf(`t ${h}.${i}`);
  // @bsv/sdk's computeRoot takes a non-string txid as "any leaf", so the block checks; extract finds no 7.
  const { run } = harness({
    locator: { genesisHeight: 5, tipHeight: 6 }, held: [7 as unknown as string, B(5, 2), B(6, 0)],
    blocks: (h) => h === 5 ? { height: 5, blockHash: hashOf(5), txids: [B(5, 0), 7, B(5, 2)], bump: level0(5, [B(5, 0), B(5, 1), B(5, 2)]).toHex() } : undefined,
  });
  const out = await run();
  assert.deepEqual(out.lines, [
    "sync: tm_t: agreed with P through 4; pulling 5..6 from 1 peer(s)",
    "sync: tm_t: 7's path at 5 not cut (Transaction ID 7 not found in the Merkle Path): skipped",
  ]);
  assert.deepEqual(out.proofs.map((p) => [p.txid, p.rootOk]), [[B(5, 2), true], [B(6, 0), true]], "the rest of block 5, then block 6");
  assert.deepEqual(out.delivered, [B(5, 0), B(6, 1)]);
});

test("sync (bound): a peer's claimed tip of 2^53-1 or 4294967295 plans no range above our own header tip — ranges counted; a tip, genesis or agreed height that is not a height is a bad answer (a line, nothing pulled, the peer kept)", async () => {
  // 2^53-1 (a safe integer, no block height): a bad answer, before any header read or request.
  let out = await harness({ locator: { genesisHeight: 2, tipHeight: 2 ** 53 - 1 } }).run();
  assert.deepEqual(out.admitted, []);
  assert.deepEqual(out.headers, []);
  assert.deepEqual(out.lines, ["sync: tm_t from P: P: locator: tipHeight 9007199254740991 is not a height"]);

  // 4294967295 (the last u32): bounded by our tip, 13 — one range of 1 000 heights.
  out = await harness({ locator: { genesisHeight: 2, tipHeight: 4294967295 } }).run();
  assert.deepEqual(out.admitted, [{ fromHeight: 2, toHeight: 13 }], "one range planned: 2..13");
  assert.ok(out.headers.filter((h) => h > 13).length <= 32, "our tip found in at most 32 header reads above it");
  assert.deepEqual(out.lines, [
    "sync: tm_t: agreed with P through 1; pulling 2..13 from 1 peer(s)",
    "sync: tm_t: no header of ours above 13 yet: P's 14..4294967295 left for its next changed beat",
  ]);
  // ranges of 3 heights: 2..4, 5..7, 8..10, 11..13 — four, not 1 431 655 765.
  out = await harness({ locator: { genesisHeight: 2, tipHeight: 4294967295 }, rangeHeights: 3 }).run();
  assert.deepEqual(out.admitted.map((r) => `${r.fromHeight}..${r.toHeight}`).sort(), ["11..13", "2..4", "5..7", "8..10"]);
  // our tip below where it would start: nothing asked
  out = await harness({ locator: { genesisHeight: 20, tipHeight: 4294967295 } }).run();
  assert.deepEqual(out.admitted, []);
  assert.deepEqual(out.lines, ["sync: tm_t: no header of ours at 20 yet: P's 20..4294967295 left for its next changed beat"]);
  // our tip inside a claimed range: pulled up to it
  out = await harness({ locator: { genesisHeight: 2, tipHeight: 13 }, ourTip: 7 }).run();
  assert.deepEqual(out.admitted, [{ fromHeight: 2, toHeight: 7 }]);

  for (const [locator, line] of [
    [{ genesisHeight: 2, tipHeight: 2 ** 32 }, "tipHeight 4294967296 is not a height"],
    [{ genesisHeight: 2, tipHeight: 1e300 }, "tipHeight 1e+300 is not a height"],
    [{ genesisHeight: 2.5, tipHeight: 13 }, "genesisHeight 2.5 is not a height"],
    [{ genesisHeight: -1, tipHeight: 13 }, "genesisHeight -1 is not a height"],
    [{ genesisHeight: 2, tipHeight: 13, agreedHeight: 0.5 }, "agreedHeight 0.5 is not a height"],
    [{ genesisHeight: 2, tipHeight: 13, agreedHeight: 14 }, "agreedHeight 14 is above tipHeight 13"],
  ] as const) {
    out = await harness({ locator }).run();
    assert.deepEqual(out.lines, [`sync: tm_t from P: P: locator: ${line}`]);
    assert.deepEqual(out.admitted, []);
  }
});

test("sync (bound): a nextHeight that is not a height ends that range with a line — one request, not one per fraction", async () => {
  const out = await harness({ locator: { genesisHeight: 2, tipHeight: 13 }, next: (from) => from + 1e-9 }).run();
  assert.equal(out.admitted.length, 1);
  assert.deepEqual(out.lines, [
    "sync: tm_t: agreed with P through 1; pulling 2..13 from 1 peer(s)",
    "sync: tm_t: 2..13 from P: nextHeight 2.000000001 is not a height",
  ]);
});

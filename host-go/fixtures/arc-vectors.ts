// GH7's broadcaster vectors (plan-go-host-g1-g2.md D GH7): what the Node host's arc.ts and feeds.ts make,
// for the Go `broadcast` package to match byte for byte / text for text. Run from the repo root:
//
//   node --experimental-strip-types --no-warnings host-go/fixtures/arc-vectors.ts
//
// Writes host-go/testdata/broadcast/:
//   spends.json    the test transactions arc.test.ts's spend(n) makes (a funded transaction, its source
//                  proven at 101, spending to a key): raw, Atomic BEEF, Extended Format, and a merkle path
//                  at 103 proving it (hex) — the Go tests post these to the fake Arcade
//   bodies.json    arcadeBody over a corpus of bodies (Atomic BEEF, BEEF V1/V2, a raw transaction, no
//                  source, proven, unrelated data, truncated, garbage): {txid?, bytes?, why?, mined?}
//   answers.json   answerOf over (HTTP status, JSON text) pairs (arc.test.ts:116-133's and every ARC code
//                  at intake and in a 2xx, odd values): {class, status?, why}
//   statuses.json  statusOf over JSON texts: the refusal, or the record as dag-cbor hex; proofOf and
//                  statusBodyOf of each record (dag-cbor hex, or null); txCid
//   codes.json     ARC_CODES
//
// Only CALLS the Node host's functions; nothing under src/ is changed.

import { mkdirSync, readFileSync, writeFileSync } from "node:fs";
import { join, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { Beef, MerklePath, P2PKH, PrivateKey, Transaction, UnlockingScript } from "@bsv/sdk";
import * as dagCbor from "@ipld/dag-cbor";
import { answerOf, arcadeBody, ARC_CODES, proofOf, statusBodyOf } from "../../src/host/arc.ts";
import { statusOf, txCid } from "../../src/host/feeds.ts";

const HERE = fileURLToPath(new URL(".", import.meta.url));
const REPO = resolve(HERE, "../..");
const OUT = join(REPO, "host-go/testdata/broadcast");
const sdk = JSON.parse(readFileSync(join(REPO, "node_modules/@bsv/sdk/package.json"), "utf8")).version as string;
console.log(`@bsv/sdk ${sdk}`);
if (sdk !== "2.8.6") { console.error(`the vectors are made with @bsv/sdk 2.8.6, not ${sdk}`); process.exit(1); }

const hex = (b: Uint8Array | number[]) => Buffer.from(b).toString("hex");

/** arc.test.ts spend(n), as it is. */
async function spend(n: number): Promise<{ tx: Transaction; beef: Uint8Array }> {
  const k = new PrivateKey(0x1000 + n);
  const fund = new Transaction();
  fund.addInput({ sourceTXID: n.toString(16).padStart(64, "0"), sourceOutputIndex: 0, unlockingScript: UnlockingScript.fromHex("51"), sequence: 0xffffffff });
  fund.addOutput({ lockingScript: new P2PKH().lock(k.toPublicKey().toHash()), satoshis: 10_000 });
  fund.merklePath = new MerklePath(101, [[{ offset: 0, hash: fund.id("hex"), txid: true }]]);
  const tx = new Transaction();
  tx.addInput({ sourceTransaction: fund, sourceOutputIndex: 0, unlockingScriptTemplate: new P2PKH().unlock(k), sequence: 0xffffffff });
  tx.addOutput({ lockingScript: new P2PKH().lock(k.toPublicKey().toHash()), satoshis: 9_000 });
  await tx.sign();
  return { tx, beef: Uint8Array.from(tx.toAtomicBEEF()) };
}

mkdirSync(OUT, { recursive: true });
const write = (name: string, v: unknown) => { writeFileSync(join(OUT, name), JSON.stringify(v, null, 1) + "\n"); console.log(`host-go/testdata/broadcast/${name}: ${Array.isArray(v) ? v.length : Object.keys(v as object).length} entries`); };

// ---------------------------------------------------------------- spends
const NS = [1, 2, 3, 4, 5, 6, 7, 11, 20, 21, 22, 23, 24, 25, 40, 50, 51, 52, 53, 60, 61, 62, 63, 70, 71];
const spends: Record<string, unknown> = {};
const made = new Map<number, { tx: Transaction; beef: Uint8Array }>();
for (const n of NS) {
  const s = await spend(n);
  made.set(n, s);
  const X = s.tx.id("hex");
  spends[n] = { txid: X, raw: hex(s.tx.toBinary()), beef: hex(s.beef), ef: hex(s.tx.toEF()), bump103: new MerklePath(103, [[{ offset: 0, hash: X, txid: true }]]).toHex() };
}
write("spends.json", spends);

// ---------------------------------------------------------------- bodies
const bodies: Array<{ name: string; body: string; result: unknown }> = [];
const body = (name: string, b: Uint8Array | number[]) => {
  const r = arcadeBody(Uint8Array.from(b)) as Record<string, unknown>;
  bodies.push({ name, body: hex(b), result: { ...r, ...(r.bytes ? { bytes: hex(r.bytes as Uint8Array) } : {}) } });
};
{
  const { tx, beef } = made.get(1)!;
  body("atomic beef", beef);
  body("beef v1 (toBEEF)", tx.toBEEF());
  const v2 = new Beef();
  v2.mergeTransaction(tx);
  body("beef v2 (Beef.toBinary)", v2.toBinary());
  body("raw transaction", tx.toBinary());
  body("extended format", tx.toEF());
  const t11 = made.get(11)!.tx;
  const bare = new Beef();
  bare.mergeRawTx(t11.toBinary());
  body("atomic, its input's source missing", bare.toBinaryAtomic(t11.id("hex")));
  body("beef v2, its input's source missing", bare.toBinary());
  const mined = Transaction.fromAtomicBEEF(t11.toAtomicBEEF());
  mined.merklePath = new MerklePath(120, [[{ offset: 0, hash: t11.id("hex"), txid: true }, { offset: 1, hash: "ab".repeat(32) }]]);
  body("atomic, proving its subject", mined.toAtomicBEEF());
  body("beef v1, proving its subject", mined.toBEEF());
  // An Atomic BEEF with a transaction outside the subject's graph: fromAtomicBEEF refuses it, fromBEEF takes the subject.
  const unrelated = new Beef();
  unrelated.mergeTransaction(tx);
  unrelated.mergeTransaction(made.get(2)!.tx);
  const subj = tx.id("hex");
  const inner = unrelated.toBinary();
  body("atomic with unrelated data", [1, 1, 1, 1, ...Buffer.from(subj, "hex").reverse(), ...inner]);
  // An Atomic BEEF naming a subject that is not in it.
  body("atomic naming another subject", [1, 1, 1, 1, ...Buffer.from("cd".repeat(32), "hex"), ...made.get(3)!.tx.toBEEF()]);
  body("truncated atomic", beef.subarray(0, 30));
  body("atomic, cut short", beef.subarray(0, beef.length - 5));
  body("empty", []);
  body("garbage", Buffer.from("not a beef at all"));
  body("beef v2 with no transactions", new Beef().toBinary());
}
write("bodies.json", bodies);

// ---------------------------------------------------------------- answers
const answers: Array<{ http: number; json: string; result: unknown }> = [];
const answer = (http: number, json: string) => { answers.push({ http, json, result: answerOf(http, JSON.parse(json)) }); };
const codes = [...Object.keys(ARC_CODES).map(Number), 470, 477, 499];
for (const c of codes) {
  answer(400, JSON.stringify({ status: c, reason: "r" }));
  answer(400, JSON.stringify({ status: c }));
  answer(202, JSON.stringify({ txStatus: "REJECTED", status: c, extraInfo: "e" }));
}
for (const [http, v] of [
  [400, { error: "failed to parse transaction" }], [400, { status: 400 }], [401, {}], [403, {}], [404, { title: "Not Found" }], [418, { detail: "teapot" }],
  [400, { status: 476, reason: "non-final" }], [0, {}], [408, {}], [425, {}], [429, {}], [500, {}], [503, { status: 503, title: "Service Unavailable", detail: "backpressure" }],
  [202, { txStatus: "SEEN_ON_NETWORK", status: 202 }], [202, {}], [200, { txid: "ab".repeat(32), txStatus: "MINED", blockHeight: 5, merklePath: "00" }], [202, { txStatus: "" }],
  [202, { txStatus: "REJECTED", status: 460 }], [202, { txStatus: "REJECTED", status: 465 }], [202, { txStatus: "REJECTED" }],
  [400, { status: 465.5, reason: "x" }], [400, { status: "465" }], [400, { status: 465, reason: "", extraInfo: "ei", detail: "d" }], [400, { status: 465, title: "t", error: "e" }],
  [400, { status: 465, reason: 5, title: "t" }], [301, {}], [100, {}], [499, { status: 499 }], [400, { status: 1e300 }], [202, { txStatus: "RECEIVED", blockHeight: 9007199254740992, n: 1.5 }],
] as const) answer(http, JSON.stringify(v));
write("answers.json", answers);

// ---------------------------------------------------------------- statuses
const X = made.get(1)!.tx.id("hex");
const statuses: Array<{ json: string; result: string; proof?: string | null; body?: string }> = [];
const status = (json: string) => {
  const ev = statusOf(JSON.parse(json));
  if (typeof ev === "string") { statuses.push({ json, result: ev }); return; }
  const p = proofOf(ev);
  statuses.push({ json, result: hex(dagCbor.encode(ev)), proof: p ? hex(dagCbor.encode(p)) : null, body: hex(dagCbor.encode(statusBodyOf(ev))) });
};
const bump = (spends[1] as { bump103: string }).bump103;
for (const v of [
  null, [], "str", 5, true, {}, { txid: "zz" }, { txid: X }, { txid: X, txStatus: "" }, { txid: X, txStatus: 5 },
  { txid: X, txStatus: "RECEIVED" }, { txid: X.toUpperCase(), txStatus: "SEEN_ON_NETWORK", timestamp: "2026-12-01T00:00:00.000Z" },
  { txid: X, txStatus: "MINED", merklePath: bump, blockHash: "11".repeat(32), blockHeight: 103 },
  { txid: X, txStatus: "MINED", merklePath: bump.toUpperCase(), blockHeight: 103.5 },
  { txid: X, txStatus: "MINED", merklePath: "abc" }, { txid: X, txStatus: "MINED", merklePath: "zz" }, { txid: X, txStatus: "MINED", merklePath: "" },
  { txid: X, txStatus: "IMMUTABLE", blockHash: "11".repeat(32), blockHeight: 103 }, { txid: X, txStatus: "IMMUTABLE", blockHash: "", blockHeight: "103" },
  { txid: X, txStatus: "REJECTED", status: 465, extraInfo: "fee is too low" }, { txid: X, txStatus: "REJECTED", status: 460, extraInfo: "" },
  { txid: X, txStatus: "REJECTED", status: 476.5 }, { txid: X, txStatus: "REJECTED", status: 500 }, { txid: X, txStatus: "REJECTED", status: 459 },
  { txid: X, txStatus: "REJECTED", status: "465" }, { txid: X, txStatus: "MINED", blockHeight: 9007199254740992 }, { txid: X, txStatus: "MINED", blockHeight: -1 },
  { txid: X, txStatus: "MINED", blockHash: null, extraInfo: null, merklePath: null },
]) status(JSON.stringify(v));
write("statuses.json", statuses);

write("txcids.json", [X, "00".repeat(32), "ff".repeat(32)].map((t) => ({ txid: t, cid: txCid(t).toString() })));
write("codes.json", ARC_CODES);

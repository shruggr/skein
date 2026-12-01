// The first cut's bar (skein next, the H2 brief), on the chain stage (plan-chain-stage.md revision 3,
// PK-HOST; chain-stage-settled-2026-11-30.md): an instance born from an image on this host with the
// rebuilt chain app and overlay installed at birth (skein-chain and skein-overlay `next` worktrees:
// SKEIN_CHAIN_DIR / SKEIN_OVERLAY_DIR, default ../wt-skein-chain-next, ../wt-skein-overlay-next), on regtest
// with the host's one header intake:
//   - a BEEF taken in through the public submit row (/overlay/submit: checks chain.beef, overlay.admits; no
//     recheck — the chain stage's recheck is the kernel's) → BRC-22's STEAK; the entry carries the chain
//     stage's result (door.chain) and the overlay's door verdict (door.blocks); the chain app's record step
//     ran for the entry; its chain/tx fact makes the host remember the holder; the overlay's admitted fact
//     carries `topics`;
//   - a second BEEF spending the same output: checks pass, refused at COMMIT by the chain app's recheck
//     (409 ERR_SPENT), nothing written (no entry, chain/state unchanged, no chain/tx/<t2>);
//   - a sync delivery (the host's own: /overlay/sync, plain BEEF) taken in; the sync row not offered over HTTP;
//     a parent+child BEEF both new: both judged and admitted in the one step; the same BEEF again refused at
//     COMMIT by the sync row's recheck (F1: 409 ERR_JUDGED), nothing written, no fact, the state heads unchanged;
//   - a merkle proof as the event chain/proof (checked by chain.proof): taken; an EARLY one (its header not
//     held yet) refused 425, kept, and offered again by the host when the header arrives;
//   - a rejected status from the host's status service (its own key, role chain.status) → outcome rejected.
// The second test: the undecided flow (SPEC 7) over the demo topic tm_chain_demo (a root: its first output
// tm_demo's marker; a non-root spending nothing admitted, with a source unreadable here: MissingParents).
// Replay of an instance's log is not exercised here: the host harness exposes none (the kernel's runtime_test
// replays a chain-stage log; `skein-kernel replay` is run by hand).

import { test } from "node:test";
import assert from "node:assert/strict";
import { existsSync } from "node:fs";
import { createHash } from "node:crypto";
import { join, resolve } from "node:path";
import { MerklePath, P2PKH, PrivateKey, Script, Transaction, UnlockingScript } from "@bsv/sdk";
import * as dagCbor from "@ipld/dag-cbor";
import { txCid } from "./feeds.ts";
import { REGTEST_GENESIS } from "./fake-teranode.ts";
import { DoorAnswered } from "./door-answer.ts";
import { placeOf } from "./events.ts";
import { imageTree, testHost, until, bodyOf } from "./testhost.ts";
import { openStoreFile } from "./stores.ts";
import { chainHolds } from "./sync.ts";
import { storeSpec } from "../runtime/index-store.ts";
import { headTree } from "../runtime/heads.ts";
import type { Store } from "../runtime/store.ts";
import type { CID } from "multiformats/cid";

const AGENT_ENV = resolve(import.meta.dirname, "../../..");
const CHAIN_DIR = process.env.SKEIN_CHAIN_DIR ?? join(AGENT_ENV, "wt-skein-chain-next");
const OVERLAY_DIR = process.env.SKEIN_OVERLAY_DIR ?? join(AGENT_ENV, "wt-skein-overlay-next");
const skip = (!existsSync(join(CHAIN_DIR, "bin/chain.wasm")) || !existsSync(join(OVERLAY_DIR, "bin/overlay.wasm"))) && "build C's chain app and overlay not here (SKEIN_CHAIN_DIR, SKEIN_OVERLAY_DIR)";

const sha256d = (b: Uint8Array) => createHash("sha256").update(createHash("sha256").update(b).digest()).digest();
const internal = (displayHex: string) => Buffer.from(displayHex, "hex").reverse();
const TARGET = 0x7fffffn << BigInt(8 * (0x20 - 3));
function mine(prev: Uint8Array, merkleRoot: Uint8Array, time: number): Uint8Array {
  const h = Buffer.alloc(80);
  h.writeInt32LE(1, 0);
  Buffer.from(prev).copy(h, 4);
  Buffer.from(merkleRoot).copy(h, 36);
  h.writeUInt32LE(time, 68);
  h.writeUInt32LE(0x207fffff, 72);
  for (let nonce = 0; ; nonce++) {
    h.writeUInt32LE(nonce, 76);
    if (BigInt("0x" + Buffer.from(sha256d(h)).reverse().toString("hex")) <= TARGET) return new Uint8Array(h);
  }
}

test("the first cut: an instance with the chain app and the overlay, born from an image — public submit, a double spend refused at COMMIT, a sync delivery, proofs (one early, offered again), a rejection", { skip, timeout: 300_000 }, async (t) => {
  const h = await testHost(t, { network: "regtest", genesis: { defaults: { walletNetwork: "regtest" } } });
  const img = await imageTree(join(h.home, "img"), { apps: [CHAIN_DIR, OVERLAY_DIR] });
  await h.instance("ov", img);
  // Regtest: the genesis, then F (a funding transaction with a stand-in input) mined at height 1.
  const alice = new PrivateKey("3333", 16);
  const lock = () => new P2PKH().lock(alice.toPublicKey().toHash());
  const fund = new Transaction();
  fund.addInput({ sourceTXID: "72".repeat(32), sourceOutputIndex: 0, unlockingScript: UnlockingScript.fromHex("51"), sequence: 0xffffffff });
  for (let i = 0; i < 4; i++) fund.addOutput({ lockingScript: lock(), satoshis: 10_000 });
  const headers: Uint8Array[] = [new Uint8Array(REGTEST_GENESIS)];
  const mineAlone = (tx: Transaction) => {
    const height = headers.length;
    const cb = (height * 17 % 256).toString(16).padStart(2, "0").repeat(32);
    tx.merklePath = new MerklePath(height, [[{ offset: 0, hash: cb }, { offset: 1, hash: tx.id("hex"), txid: true }]]);
    headers.push(mine(sha256d(headers.at(-1)!), sha256d(Buffer.concat([internal(cb), internal(tx.id("hex"))])), 1_790_200_000 + height * 600));
    return height;
  };
  mineAlone(fund);
  await h.router.start();
  await h.router.takeHeaders(headers, 0);
  await h.router.settled();
  const k = (await h.router.hydrate("ov")).kernel;
  const rows = (await k.routes()).rows as Array<Record<string, unknown>>;
  assert.ok(rows.some((r) => r.path === "/overlay/submit") && rows.some((r) => r.name === "chain/proof") && rows.some((r) => r.path === "/chain/rejected"), "the apps' rows installed at birth");
  // The overlay's BEEF rows: the chain app's check first (settled point 6: the double-spend guard is the chain
  // stage's own recheck (chain.recheck), not a row's recheck; plan B5, build-O3 O3-1). The submit row has no row
  // recheck; the sync row's recheck is the overlay's `unjudged` (F1: a delivery it judged already refused).
  const rowAt = (path: string) => rows.find((r) => r.path === path)!;
  assert.deepEqual(rowAt("/overlay/submit").checks, ["chain.beef", "overlay.overlay.admits"]);
  assert.deepEqual(rowAt("/overlay/sync").checks, ["chain.beef"]);
  assert.equal(rowAt("/overlay/submit").recheck, undefined, "/overlay/submit: no recheck");
  assert.equal(rowAt("/overlay/sync").recheck, "overlay.overlay.unjudged", "/overlay/sync: the overlay's recheck (F1)");

  // The ov store, read: a head's tree, whether the chain app holds a transaction, the log's tip entry, the
  // chain app's record steps opened for an entry (plan section I.6: args {fn: "record", envelopes}, input the entry).
  const withStore = async <T>(f: (st: ReturnType<typeof openStoreFile>) => Promise<T>): Promise<T> => {
    const st = openStoreFile(storeSpec(h.db.get("ov")!), { readOnly: true });
    try { return await f(st); } finally { await st.close(); }
  };
  const headNow = (name: string) => withStore(async (st) => (await headTree(st as unknown as Store, name))?.toString());
  const holds = (txid: string) => withStore((st) => chainHolds(st as unknown as Store, txid));
  type Door = { row: Record<string, unknown>; checks: string[]; blocks?: CID[]; chain?: Array<Record<string, unknown>> };
  const tipEntry = async () => { const cid = (await k.store.log.tip())!; return { cid, e: await k.store.get(cid) as unknown as { n: number; door: Door } }; };
  const recordSteps = (entry: CID) => withStore(async (st) => {
    const out: string[] = [];
    for await (const th of st.edges.query({ kind: "thread" })) {
      const o = await st.get(th) as unknown as { args?: { fn?: unknown; envelopes?: unknown }; input?: CID };
      if (o.args?.fn !== "record" || !o.input || !o.input.equals(entry)) continue;
      out.push(String((await st.get(await st.chains.tip(th)) as unknown as { state?: string }).state));
    }
    return out;
  });
  /** The dag-cbor blocks among `cids` that are the overlay's door verdict ({kind: "submit", txid}). */
  const verdictsIn = async (cids: CID[] = []) => {
    const out: string[] = [];
    for (const c of cids) {
      if (c.code !== 0x71) continue;
      const v = await k.store.get(c).catch(() => undefined) as { kind?: string; txid?: unknown } | undefined;
      if (v?.kind === "submit") out.push(String(v.txid));
    }
    return out;
  };

  /** A tm_demo token spending F's output `vout`. */
  const token = async (vout: number, n: number) => {
    const tx = new Transaction();
    tx.addInput({ sourceTransaction: fund, sourceOutputIndex: vout, unlockingScriptTemplate: new P2PKH().unlock(alice), sequence: 0xffffffff });
    tx.addOutput({ lockingScript: Script.fromBinary([0x07, ...Buffer.from("tm_demo"), 0x75, ...lock().toBinary()]), satoshis: 9_000 + n });
    await tx.sign();
    return tx;
  };
  const submit = async (tx: Transaction) => await fetch(`${h.base}/@ov/overlay/submit`, { method: "POST", headers: { "content-type": "application/octet-stream" }, body: Buffer.from(tx.toBEEF()) });

  // 1. The public submit row.
  const t1 = await token(0, 1);
  const n0 = await h.entries("ov");
  const r1 = await submit(t1);
  const steak = await r1.text();
  assert.equal(r1.status, 200, steak);
  assert.deepEqual(JSON.parse(steak).tm_demo?.outputsToAdmit, [0], `BRC-22's STEAK: ${steak}`);
  assert.equal(await h.entries("ov"), n0 + 1, "one entry");
  // The entry (plan I.3, build-O3 "what the host test must expect"): the row as matched has no recheck; door.chain
  // holds the chain stage's one envelope (chain.beef's), its pointer record among door.blocks; door.blocks also
  // lists the overlay's door verdict for t1; the chain app's record step ran for the entry and finished (I.6).
  const { cid: e1, e: entry1 } = await tipEntry();
  assert.equal(entry1.n, n0, "the tip is the submission's entry");
  assert.equal(entry1.door.row.path, "/overlay/submit");
  assert.equal(entry1.door.row.recheck, undefined, "the matched row has no recheck");
  assert.equal(entry1.door.chain?.length, 1, `door.chain: one envelope (${JSON.stringify(entry1.door.chain)})`);
  const env1 = entry1.door.chain![0]!;
  assert.ok((entry1.door.blocks ?? []).some((c) => c.equals(env1.beef as CID)), "the envelope's pointer record is among door.blocks");
  assert.deepEqual(await verdictsIn(entry1.door.blocks), [t1.id("hex")], "the overlay's door verdict for t1 in door.blocks");
  assert.deepEqual(await recordSteps(e1), ["finished"], "the chain app's record step for the entry, finished");
  assert.equal(await holds(t1.id("hex")), true, "t1 in chain/state");
  await h.router.settled();
  assert.deepEqual(h.router.holdersOf(t1.id("hex")), ["ov"], "the host remembers the holder from the chain app's chain/tx fact");
  const fact = (await h.router.events.read("ov", { name: `overlay/topic/tx/${t1.id("hex")}` })).at(-1);
  assert.ok(fact && /"admitted"/.test(fact.data) && /"tm_demo"/.test(fact.data), `the overlay's admitted fact with its topics: ${fact?.data}`);
  // STATUS 4 Q2 (build host-items): the gossip catch-up's read on this real store — the app's `overlay/topic/tx/`
  // facts after a place hold nothing at or before it; with no libp2p in this run t1's admission was counted done
  // (the planner's ruling on Q1.2); the catch-up itself (a stand-in node and publisher, the number reset to none)
  // publishes t1's admit from the real fact and moves the number.
  {
    const at = placeOf(fact!.id)!;
    const later = await h.router.events.read("ov", { name: "overlay/topic/tx/", prefix: true, after: at });
    assert.ok(!later.some((d) => d.id === fact!.id), "`after` its place: the fact itself not read again");
    assert.ok(later.every((d) => { const p = placeOf(d.id)!; return p.s > at.s || (p.s === at.s && p.i > at.i); }), "`after`: only later places");
    const all = await h.router.events.read("ov", { name: "overlay/topic/tx/", prefix: true });
    assert.ok(all.some((d) => d.id === fact!.id), "no `after` (no number yet): read from the start of the log");
    const counted = h.db.get("ov")!.announced;
    assert.ok(counted && placeOf(counted)!.s >= at.s, `no libp2p in this run: t1's admission counted done, the number past it (${counted})`);
    h.db.db.prepare("UPDATE instances SET announced = NULL WHERE handle = ?").run("ov"); // none yet, as for an instance never announced
    const r = h.router as unknown as { p2p?: unknown; catchUpAnnouncements(l: unknown): void };
    const published: Array<{ topic: string; body: Uint8Array }> = [];
    r.p2p = { node: () => ({}), publish: async (_h: string, topic: string, body: Uint8Array) => { published.push({ topic, body }); return { seqno: new Uint8Array(8), recipients: 0 }; } };
    try {
      r.catchUpAnnouncements(h.router.loaded.get("ov")!);
      await h.router.settled();
    } finally { r.p2p = undefined; }
    const admits = published.map((p) => ({ topic: p.topic, body: dagCbor.decode(p.body) as { kind: string; txid: string; topics: Record<string, { outputsToAdmit: number[] }> } }));
    const mine = admits.filter((a) => a.body.txid === t1.id("hex"));
    const factTopics = Object.keys((JSON.parse(fact!.data) as { topics: Record<string, unknown> }).topics).sort();
    assert.deepEqual(mine.map((m) => m.topic).sort(), factTopics, `t1's admit published once per topic of the real fact: ${JSON.stringify(admits.map((a) => [a.topic, a.body.txid]))}`);
    assert.deepEqual(mine.find((m) => m.topic === "tm_demo")!.body.topics.tm_demo!.outputsToAdmit, [0], "the real fact's outputsToAdmit");
    const num = h.db.get("ov")!.announced!;
    assert.ok(num && placeOf(num)!.s >= at.s, `the number advanced to the last fact read (${num})`);
  }

  // 2. A second BEEF spending the same output: past the checks, refused at COMMIT by the chain app's recheck
  //    (settled point 2, plan I.5: 409 ERR_SPENT naming the held spender), nothing written — no entry,
  //    chain/state unchanged, t2 not held, no chain/tx/<t2> fact.
  const t2 = await token(0, 2);
  const chainBefore = await headNow("chain/state");
  assert.ok(chainBefore, "chain/state exists");
  const tipBefore = (await k.store.log.tip())!.toString();
  const r2 = await submit(t2);
  const r2text = await r2.text();
  assert.equal(r2.status, 409, r2text);
  const refusal = JSON.parse(r2text) as { code: string; description: string };
  assert.equal(refusal.code, "ERR_SPENT");
  assert.ok(refusal.description.includes(t1.id("hex")), `recheck names the held spender t1: ${refusal.description}`);
  assert.equal(await h.entries("ov"), n0 + 1, "nothing written: no entry");
  assert.equal((await k.store.log.tip())!.toString(), tipBefore, "the log's tip unchanged");
  assert.equal(await headNow("chain/state"), chainBefore, "chain/state unchanged");
  assert.equal(await holds(t2.id("hex")), false, "t2 not held");
  assert.equal((await h.router.events.read("ov", { name: `chain/tx/${t2.id("hex")}` })).length, 0, "no chain/tx/<t2>");

  // 3. A sync delivery: the host's own (plain BEEF to /overlay/sync); the sync row not offered over HTTP.
  const t3 = await token(1, 3);
  const s3 = await h.router.submitBeef("ov", "/overlay/sync", Uint8Array.from(t3.toBEEF()));
  assert.equal(s3.verdict, "accept", s3.reason ?? "");
  const viaHttp = await fetch(`${h.base}/@ov/overlay/sync`, { method: "POST", body: Buffer.from(t3.toBEEF()) });
  assert.equal(viaHttp.status, 404, "the sync row is the host's: not offered over HTTP");
  assert.equal(await h.entries("ov"), n0 + 2);

  // 3b. A parent+child BEEF, both new (P spends F:3, C spends P:0; F mined, carried with its BUMP), to the sync row
  //     (settled "The sync route — FINAL", plan B10/B11, build-O3): the chain stage records both before the
  //     handler; the handler judges what the overlay's own record says it has not judged — both — and admits both
  //     in its one step; the answer is the subject's (C) verdict. The same BEEF again (F1, build-review item 4):
  //     refused at COMMIT by the sync row's recheck `overlay.unjudged` — 409 ERR_JUDGED, the overlay judged it all
  //     already by its own record — nothing written: no entry, the log tip, chain/state and overlay/state
  //     unchanged, no new fact; the host's carrier (submitBeef) hands the sync the code it takes as the delivery
  //     taken. (Router.messageLocal hands in the same unsigned record submitBeef builds, and gives the answer.)
  const P = await token(3, 5);
  const C = new Transaction();
  C.addInput({ sourceTransaction: P, sourceOutputIndex: 0, unlockingScriptTemplate: new P2PKH().unlock(alice), sequence: 0xffffffff });
  C.addOutput({ lockingScript: Script.fromBinary([0x07, ...Buffer.from("tm_demo"), 0x75, ...lock().toBinary()]), satoshis: 8_000 });
  await C.sign();
  const pcBeef = Uint8Array.from(C.toBEEF());
  const syncRecord = (beef: Uint8Array) => ({ kind: "request" as const, payload: { method: "POST", path: "/overlay/sync", query: "", headers: { "content-type": "application/octet-stream" }, body: beef } });
  const txFacts = async (tx: Transaction) => (await h.router.events.read("ov", { name: `overlay/topic/tx/${tx.id("hex")}` })).map((d) => ({ id: d.id, verdict: (JSON.parse(d.data) as { verdict?: string }).verdict }));
  const placeThread = (id: string) => id.split(".")[2];
  const e3 = await h.entries("ov");
  const pc = await h.router.messageLocal("ov", syncRecord(pcBeef));
  await h.router.settled();
  assert.deepEqual(bodyOf(pc.answer), { txid: C.id("hex"), verdict: "admitted" }, "the sync answer: the subject admitted");
  assert.equal(await h.entries("ov"), e3 + 1, "one entry");
  const { e: entryPC } = await tipEntry();
  assert.equal(entryPC.door.row.path, "/overlay/sync");
  assert.equal(entryPC.door.chain?.length, 1, "door.chain: the chain stage's one envelope");
  assert.deepEqual(await recordSteps(pc.entry), ["finished"], "the chain app's record step for the entry, finished");
  assert.equal(await holds(P.id("hex")), true, "P in chain/state");
  assert.equal(await holds(C.id("hex")), true, "C in chain/state");
  const pFacts = await txFacts(P), cFacts = await txFacts(C);
  assert.deepEqual(pFacts.map((f) => f.verdict), ["admitted"], "the parent judged and admitted");
  assert.deepEqual(cFacts.map((f) => f.verdict), ["admitted"], "the child judged and admitted");
  assert.equal(placeThread(pFacts[0]!.id), placeThread(cFacts[0]!.id), "both admitted in the one step");
  const pOut = (await h.router.events.read("ov", { name: `overlay/topic/output/${P.id("hex")}.0` })).at(-1);
  const pOutState = pOut && JSON.parse(pOut.data) as { state?: string; spentBy?: string };
  assert.ok(pOutState?.state === "spent" && pOutState.spentBy === C.id("hex"), `P:0 spent by C: ${pOut?.data}`);
  assert.equal(entryPC.door.row.recheck, "overlay.overlay.unjudged", "the sync entry's row names the overlay's recheck");
  const chainPC = await headNow("chain/state"), overlayPC = await headNow("overlay/state");
  const tipPC = (await k.store.log.tip())!.toString();
  const chainFactsC = (await h.router.events.read("ov", { name: `chain/tx/${C.id("hex")}` })).length;
  await assert.rejects(h.router.messageLocal("ov", syncRecord(pcBeef)), (x) => {
    assert.ok(x instanceof DoorAnswered, String(x));
    assert.equal(x.answer.status, 409);
    assert.equal(x.answer.code, "ERR_JUDGED");
    assert.ok(x.answer.reason?.startsWith(`Judged: ${C.id("hex")} `), `the refusal names C: ${x.answer.reason}`);
    return true;
  }, "the repeat refused by the sync row's recheck");
  const carried = await h.router.submitBeef("ov", "/overlay/sync", pcBeef);
  assert.equal(carried.verdict, "reject", carried.reason ?? "");
  assert.equal(carried.code, "ERR_JUDGED", "the carrier hands the sync the code it takes as taken (sync.ts fetchInto)");
  await h.router.settled();
  assert.equal(await h.entries("ov"), e3 + 1, "the repeat is not logged");
  assert.equal((await k.store.log.tip())!.toString(), tipPC, "the log's tip unchanged");
  assert.equal((await h.router.events.read("ov", { name: `chain/tx/${C.id("hex")}` })).length, chainFactsC, "no chain/tx fact raised again");
  assert.deepEqual((await txFacts(P)).map((f) => f.verdict), ["admitted"], "no new fact for P");
  assert.deepEqual((await txFacts(C)).map((f) => f.verdict), ["admitted"], "no new fact for C");
  assert.equal(await headNow("chain/state"), chainPC, "chain/state unchanged by the repeat");
  assert.equal(await headNow("overlay/state"), overlayPC, "overlay/state unchanged by the repeat");

  // 4. Proofs: t1 mined at height 2 (its header first) — taken; t3 mined at 3, its proof offered before the
  //    header — refused early (425), kept, offered again when the header arrives.
  const proofOf = (tx: Transaction) => ({ kind: "proof", subject: txCid(tx.id("hex")), txid: tx.id("hex"), path: Uint8Array.from(tx.merklePath!.toBinary()) });
  mineAlone(t1);
  await h.router.takeHeaders([headers[2]!], 2);
  await h.router.settled();
  assert.ok(await h.router.offerProof("ov", proofOf(t1)), "t1's proof taken");
  await h.router.settled();
  await until("t1 mined (the holder forgotten)", () => h.router.holdersOf(t1.id("hex")).length === 0 || undefined);
  mineAlone(t3);
  assert.equal(await h.router.offerProof("ov", proofOf(t3)), undefined, "early: kept, not taken");
  assert.ok(h.lines.some((l) => /proof .*: early/.test(l)));
  await h.router.takeHeaders([headers[3]!], 3);
  await until("t3's early proof taken after its header", async () => { await h.router.settled(); return h.router.holdersOf(t3.id("hex")).length === 0 || undefined; });

  // 5. A rejection from the host's status service (its own key, role chain.status).
  const t4 = await token(2, 4);
  assert.equal((await submit(t4)).status, 200);
  const e = await h.router.statusRequest("ov", { kind: "status", txid: t4.id("hex"), txStatus: "REJECTED", extraInfo: "a test" });
  await h.router.settled();
  const after = (await h.router.events.read("ov", { name: `chain/tx/${t4.id("hex")}` })).at(-1);
  assert.ok(after && /"rejected"/.test(after.data), `the chain app took the rejection: ${after?.data}`);
  void e;
  // The rejected row takes no other key: the owner (root) is no chain.status holder.
  await assert.rejects(h.request("ov", "POST", "/chain/rejected", { txid: t4.id("hex"), txStatus: "REJECTED" }), (x) => x instanceof DoorAnswered && x.answer.status === 403);
  void dagCbor;
});

/** N for the long chain (HF1): SKEIN_UNDECIDED_N, default 300. */
const N = Number(process.env.SKEIN_UNDECIDED_N ?? 300);

test("the undecided flow (SPEC 7): children delivered before their root are undecided; a repeat changes nothing; the public row refuses one; the root releases them one per launched step; a long chain released with no step out of fuel", { skip, timeout: 1_800_000 }, async (t) => {
  const h = await testHost(t, { network: "regtest", genesis: { defaults: { walletNetwork: "regtest" } } });
  const img = await imageTree(join(h.home, "img"), { apps: [CHAIN_DIR, OVERLAY_DIR] });
  await h.instance("ov", img);
  await h.instance("fresh", img);
  const alice = new PrivateKey("4444", 16);
  const lock = () => new P2PKH().lock(alice.toPublicKey().toHash());
  const marker = () => Script.fromBinary([0x07, ...Buffer.from("tm_demo"), 0x75, ...lock().toBinary()]);
  const fund = new Transaction();
  fund.addInput({ sourceTXID: "73".repeat(32), sourceOutputIndex: 0, unlockingScript: UnlockingScript.fromHex("51"), sequence: 0xffffffff });
  fund.addOutput({ lockingScript: lock(), satoshis: 10_000_000 });
  fund.addOutput({ lockingScript: lock(), satoshis: 10_000_000 });
  const headers: Uint8Array[] = [new Uint8Array(REGTEST_GENESIS)];
  const mineAlone = (tx: Transaction) => {
    const height = headers.length;
    const cb = createHash("sha256").update(`cb ${height}`).digest("hex");
    tx.merklePath = new MerklePath(height, [[{ offset: 0, hash: cb }, { offset: 1, hash: tx.id("hex"), txid: true }]]);
    headers.push(mine(sha256d(headers.at(-1)!), sha256d(Buffer.concat([internal(cb), internal(tx.id("hex"))])), 1_790_300_000 + height * 600));
  };
  mineAlone(fund);
  /** A transaction spending `src`:0, one output (`root`: tm_demo's marker first, so tm_chain_demo takes it as a root), mined alone. */
  const spend = async (src: Transaction, vout: number, root = false) => {
    const tx = new Transaction();
    tx.addInput({ sourceTransaction: src, sourceOutputIndex: vout, unlockingScriptTemplate: new P2PKH().unlock(alice), sequence: 0xffffffff });
    tx.addOutput({ lockingScript: root ? marker() : lock(), satoshis: src.outputs[vout]!.satoshis! - 10 });
    await tx.sign();
    mineAlone(tx);
    return tx;
  };
  // A root R and its chain C1 → C2 (the scenario), and a second root R2 with a chain of N.
  const R = await spend(fund, 0, true);
  const C1 = await spend(R, 0);
  const C2 = await spend(C1, 0);
  const R2 = await spend(fund, 1, true);
  const long: Transaction[] = [];
  for (let i = 0, src = R2; i < N; i++) { src = await spend(src, 0); long.push(src); }
  await h.router.start();
  await h.router.takeHeaders(headers, 0);
  await h.router.settled();

  /** A delivery on its own: the transaction alone, proven by its BUMP (no ancestors). */
  const beefOf = (tx: Transaction) => {
    const alone = Transaction.fromHex(tx.toHex());
    alone.merklePath = tx.merklePath;
    return Uint8Array.from(alone.toBEEF());
  };
  const sync = async (tx: Transaction, handle = "ov") => {
    const before = await h.entries(handle);
    const v = await h.router.submitBeef(handle, "/overlay/sync", beefOf(tx));
    await h.router.settled();
    return { v, entries: (await h.entries(handle)) - before };
  };
  const facts = async (tx: Transaction) => (await h.router.events.read("ov", { name: `overlay/topic/tx/${tx.id("hex")}` })).map((d) => ({ id: d.id, verdict: (JSON.parse(d.data) as { verdict?: string }).verdict }));
  const held = async (tx: Transaction) => (await h.router.events.read("ov", { name: `chain/tx/${tx.id("hex")}` })).length > 0;

  // The ov store, read: the threads launched to re-judge (args {fn: "rejudge", txid}) and every update's fuel.
  const { openStoreFile } = await import("./stores.ts");
  const { storeSpec } = await import("../runtime/index-store.ts");
  const rejudges = async () => {
    const st = openStoreFile(storeSpec(h.db.get("ov")!), { readOnly: true });
    const out: Array<{ thread: string; txid: string; fuel: number[] }> = [];
    try {
      for await (const th of st.edges.query({ kind: "thread" })) {
        const o = await st.get(th) as unknown as { args?: unknown };
        let args = o.args as Record<string, unknown> | undefined;
        if (args && (args as { "/"?: unknown })["/"] === undefined && typeof (args as { toString?: unknown }).toString === "function" && "multihash" in (args as object)) args = await st.get(args as never) as unknown as Record<string, unknown>;
        if (!args || args.fn !== "rejudge") continue;
        const fuel: number[] = [];
        for await (const u of st.chains.history(th)) { if (u.equals(th)) continue; const up = await st.get(u) as unknown as { fuel?: number | bigint }; if (up.fuel !== undefined) fuel.push(Number(up.fuel)); }
        out.push({ thread: th.toString(), txid: String(args.txid), fuel });
      }
    } finally { await st.close(); }
    return out;
  };
  const maxFuel = async () => {
    const st = openStoreFile(storeSpec(h.db.get("ov")!), { readOnly: true });
    let max = 0;
    try {
      for await (const th of st.edges.query({ kind: "thread" })) for await (const u of st.chains.history(th)) {
        if (u.equals(th)) continue;
        const up = await st.get(u) as unknown as { fuel?: number | bigint };
        if (up.fuel !== undefined && Number(up.fuel) > max) max = Number(up.fuel);
      }
    } finally { await st.close(); }
    return max;
  };
  const record: string[] = [];

  // 1. A mined child before its parent: committed, recorded by the chain app, undecided, nothing admitted.
  const s1 = await sync(C1);
  assert.equal(s1.v.verdict, "accept", s1.v.reason ?? "");
  assert.equal(s1.entries, 1, "one entry");
  assert.ok(await held(C1), "the chain app recorded it (chain/tx fact)");
  assert.deepEqual((await facts(C1)).map((f) => f.verdict), ["undecided"]);
  record.push("1. C1 before R: committed (1 entry), chain/tx recorded, verdict undecided");

  // 2. Its child next (its parent held but undecided): undecided too.
  const s2 = await sync(C2);
  assert.equal(s2.v.verdict, "accept", s2.v.reason ?? "");
  assert.deepEqual((await facts(C2)).map((f) => f.verdict), ["undecided"]);
  record.push("2. C2 (parent held, undecided): committed, verdict undecided");

  // 3. C1 again (nothing new beside it): refused by the sync row's recheck (F1: 409 ERR_JUDGED, the overlay's own
  //    record says undecided), not logged; no new verdict fact, no re-judge.
  const s3 = await sync(C1);
  assert.equal(s3.v.verdict, "reject", s3.v.reason ?? "");
  assert.equal((s3.v as { code?: string }).code, "ERR_JUDGED", s3.v.reason ?? "");
  assert.equal(s3.entries, 0, "not logged");
  assert.deepEqual((await facts(C1)).map((f) => f.verdict), ["undecided"], "no new verdict fact");
  assert.equal((await rejudges()).length, 0, "no re-judge");
  record.push(`3. C1 again: refused ${(s3.v as { code?: string }).code}, ${s3.entries} entry, no new fact, no re-judge`);

  // 4. C1 to the PUBLIC row of an instance lacking its parent: refused, nothing written.
  const nf = await h.entries("fresh");
  const pub = await fetch(`${h.base}/@fresh/overlay/submit`, { method: "POST", headers: { "content-type": "application/octet-stream" }, body: Buffer.from(beefOf(C1)) });
  const pubText = await pub.text();
  assert.equal(pub.status, 422, pubText);
  assert.equal(await h.entries("fresh"), nf, "nothing written");
  record.push(`4. C1 to /overlay/submit on a fresh instance: ${pub.status} ${pubText.slice(0, 120)}, nothing written`);

  // 5. The root: admitted; C1 and C2 released, each in its own launched step.
  const s5 = await sync(R);
  assert.equal(s5.v.verdict, "accept", s5.v.reason ?? "");
  await until("C1 and C2 admitted", async () => { await h.router.settled(); return ((await facts(C2)).at(-1)?.verdict === "admitted") || undefined; }, 60_000);
  assert.equal((await facts(R)).at(-1)?.verdict, "admitted");
  assert.equal((await facts(C1)).at(-1)?.verdict, "admitted");
  const rj = await rejudges();
  assert.deepEqual(rj.map((x) => x.txid).sort(), [C1.id("hex"), C2.id("hex")].sort(), "one re-judge thread per released transaction");
  const placeThread = (id: string) => id.split(".")[2];
  const rootThread = placeThread((await facts(R)).at(-1)!.id);
  for (const tx of [C1, C2]) {
    const th = placeThread((await facts(tx)).at(-1)!.id);
    assert.notEqual(th, rootThread, "the root's own step did not judge it");
    assert.equal(rj.find((x) => x.thread === th)?.txid, tx.id("hex"), "admitted in the re-judge step for it");
  }
  record.push(`5. R: admitted; C1, C2 admitted, each in its own launched re-judge thread (${rj.length} threads), not in R's step`);

  // 6. A long chain: N children child-first (all undecided), then the root; released one per step.
  const t0 = Date.now();
  for (const tx of [...long].reverse()) {
    const v = await h.router.submitBeef("ov", "/overlay/sync", beefOf(tx));
    assert.equal(v.verdict, "accept", v.reason ?? "");
  }
  await h.router.settled();
  const tDeliver = Date.now() - t0;
  assert.equal((await facts(long[0]!)).at(-1)?.verdict, "undecided");
  assert.equal((await facts(long.at(-1)!)).at(-1)?.verdict, "undecided");
  const t1 = Date.now();
  assert.equal((await h.router.submitBeef("ov", "/overlay/sync", beefOf(R2))).verdict, "accept");
  await until(`all ${N} released`, async () => { await h.router.settled(); return ((await facts(long.at(-1)!)).at(-1)?.verdict === "admitted") || undefined; }, 1_500_000);
  const tRelease = Date.now() - t1;
  const all = await rejudges();
  const longIds = new Set(long.map((x) => x.id("hex")));
  const longRj = all.filter((x) => longIds.has(x.txid));
  assert.equal(longRj.length, N, "one re-judge step per transaction");
  for (const tx of long) assert.equal((await facts(tx)).at(-1)?.verdict, "admitted");
  const rjFuel = Math.max(...longRj.flatMap((x) => x.fuel));
  const stepMax = await maxFuel();
  record.push(`6. N=${N}: delivered child-first in ${tDeliver} ms (all undecided), the root then released all in ${tRelease} ms, ${longRj.length} re-judge threads; the largest re-judge step's fuel ${rjFuel}, the largest step of any thread ${stepMax}, against fuelPerStep 1000000000000`);
  for (const l of record) console.log(`HF1 ${l}`);
});

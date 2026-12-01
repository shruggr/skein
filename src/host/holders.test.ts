// The host's holder map and the gossip `admit` it publishes (skein next, SPEC 8), without a kernel: the facts
// reach the router as a kernel's emit notices do (Providers.deliver, transport `event`, with the place), and
// the router follows them — `chain/tx/<txid>` pending/seen remembers the instance, mined forgets it, a
// reorg's `seen` remembers it again; the map is rebuilt at a start from the instances' event indexes with no
// kernel started; the overlay's `admitted` fact with `topics` is announced once per topic; the number up to which
// announcements are done (host.db `announced`, STATUS 4 Q2) and the load's catch-up from it.

import { test } from "node:test";
import assert from "node:assert/strict";
import * as fs from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import * as dagCbor from "@ipld/dag-cbor";
import { PrivateKey } from "@bsv/sdk";
import { CID } from "multiformats/cid";
import { encode } from "../runtime/cid.ts";
import { ephemeralWallet } from "../wallet.ts";
import type { Delivered } from "./events.ts";
import { HostDb } from "./instances.ts";
import { Router } from "./router.ts";
import { Signer } from "./signer.ts";
import { admitOf } from "./sync.ts";

const X = "aa".repeat(32), Y = "bb".repeat(32);
const THREAD = CID.parse("bafkreibilg3pxsatmgycfce6gpl4lfzrwjcqxkpjf7jitz6grn3e6nrxo4");

async function host(t: { after(f: () => unknown): void }, o: { p2p?: boolean } = {}) {
  const home = await fs.mkdtemp(join(tmpdir(), "skein-holders-"));
  t.after(() => fs.rm(home, { recursive: true, force: true }));
  const db = new HostDb(join(home, "host.db"));
  for (const h of ["a", "b", "c"]) db.add(h, { store: `sqlite:${join(home, "store.sqlite")}` });
  const signer = new Signer(PrivateKey.fromRandom());
  const r = new Router({
    db, walletFor: () => ephemeralWallet(PrivateKey.fromRandom()), home, idleMs: 0, ledgerMs: 60_000,
    ...(o.p2p ? { peerKeyFor: (h: string) => signer.peerKey(h), libp2p: { listen: ["/ip4/127.0.0.1/tcp/0"], bootstrap: [], dht: "off" as const, relays: [], mdns: false } } : {}),
  });
  t.after(async () => { await r.close(); db.close(); });
  let s = 0;
  /** A fact from `handle`, handed over as its kernel's emit notice is (after its step's commit). */
  const fact = (handle: string, rec: Record<string, unknown>) => {
    const message = { kind: "event", ...rec };
    r.emits.deliver(handle, { message: message as never, body: new Uint8Array(), transport: "event", address: String(rec.event), place: { s: ++s, i: 0, thread: THREAD } });
  };
  return { r, db, fact };
}

test("holders (SPEC 8): chain/tx facts — pending remembers, mined forgets, a reorg's seen remembers again; rejected changes nothing; only enabled instances", async (t) => {
  const { r, db, fact } = await host(t);
  assert.deepEqual(r.holdersOf(X), []);
  fact("a", { event: `chain/tx/${X}`, status: "pending" });
  fact("b", { event: `chain/tx/${X}`, status: "pending" });
  fact("c", { event: `chain/tx/${Y}`, status: "pending" });
  assert.deepEqual(r.holdersOf(X).sort(), ["a", "b"]);
  assert.deepEqual(r.holdersOf(X.toUpperCase()).sort(), ["a", "b"], "a txid in either case");
  assert.deepEqual(r.holdersOf(Y), ["c"]);

  fact("a", { event: `chain/tx/${X}`, status: "mined", height: 103 });
  assert.deepEqual(r.holdersOf(X), ["b"], "mined: a forgets it");
  fact("b", { event: `chain/tx/${X}`, status: "mined", height: 103 });
  assert.deepEqual(r.holdersOf(X), []);
  assert.ok(!r.holding.has(X), "settled everywhere: nothing kept");

  // A reorg: the block left the best chain; the chain app says `seen` (reason reorged).
  fact("a", { event: `chain/tx/${X}`, status: "seen", reason: "reorged" });
  assert.deepEqual(r.holdersOf(X), ["a"], "un-mined by a reorg: remembered again");
  fact("a", { event: `chain/tx/${X}`, status: "mined", height: 104 });
  assert.deepEqual(r.holdersOf(X), []);

  // rejected: not one of the three SPEC 8 names — the map is left as it stands (plan-host C8 open).
  fact("c", { event: `chain/tx/${Y}`, status: "rejected", reason: "double-spend" });
  assert.deepEqual(r.holdersOf(Y), ["c"]);
  // Other facts, and a txid that is no txid, are not followed.
  fact("a", { event: `chain/output/${X}.0`, state: "spent" });
  fact("a", { event: "chain/tx/nope", status: "pending" });
  fact("a", { event: `amm/tx/${X}`, status: "pending" });
  assert.deepEqual(r.holdersOf(X), []);
  // A disabled instance is no holder.
  db.setStatus("c", "disabled");
  assert.deepEqual(r.holdersOf(Y), []);
  db.setStatus("c", "enabled");
  // Handed over again (a kernel's start re-offers): the same state.
  fact("c", { event: `chain/tx/${Y}`, status: "pending" });
  assert.deepEqual(r.holdersOf(Y), ["c"]);
  assert.equal(r.loaded.size, 0, "no kernel was started for any of it");
});

test("holders (SPEC 8): rebuilt at a start from each enabled instance's event index (its latest chain/tx/ fact per txid), no kernel started", async (t) => {
  const { r, db } = await host(t);
  db.setStatus("c", "disabled");
  const index: Record<string, Array<{ txid: string; status: string }>> = {
    a: [{ txid: X, status: "pending" }, { txid: Y, status: "mined" }],
    b: [{ txid: X, status: "seen" }, { txid: Y, status: "pending" }],
    c: [{ txid: X, status: "pending" }],
  };
  const asked: Array<{ handle: string; q: unknown }> = [];
  // The store read (EventStreams.read: the instance's store file read-only, events.test.ts covers it), recorded.
  r.events.read = async (handle, q) => {
    asked.push({ handle, q });
    return (index[handle] ?? []).map((x, i): Delivered => ({ id: `${i + 1}.0.${THREAD}`, event: `chain/tx/${x.txid}`, data: JSON.stringify({ kind: "event", event: `chain/tx/${x.txid}`, status: x.status }) }));
  };
  r.holding.set("cc".repeat(32), new Set(["a"])); // what a previous run held in memory: gone at a rebuild
  await r.rebuildHolders();
  assert.deepEqual(asked, [{ handle: "a", q: { name: "chain/tx/", prefix: true, latest: true } }, { handle: "b", q: { name: "chain/tx/", prefix: true, latest: true } }], "each enabled instance's index, the latest per txid");
  assert.deepEqual(r.holdersOf(X).sort(), ["a", "b"]);
  assert.deepEqual(r.holdersOf(Y), ["b"], "a's Y is mined: not held");
  assert.ok(!r.holding.has("cc".repeat(32)));
  assert.equal(r.loaded.size, 0, "no kernel started");
});

test("admit (SPEC 7/8): the overlay's `admitted` fact with `topics` — the host publishes the gossip admit per topic, once; a fact without topics or another verdict publishes nothing", async (t) => {
  const { r, fact } = await host(t, { p2p: true });
  const published: Array<{ handle: string; topic: string; body: Uint8Array }> = [];
  r.p2p!.node = () => ({}) as never; // every instance has a node (a stand-in: none is started here)
  r.p2p!.publish = async (handle, topic, body) => { published.push({ handle, topic, body }); return { seqno: new Uint8Array(8), recipients: 1 }; };
  const settle = () => r.settled();

  fact("a", { event: `ovl/topic/tx/${X}`, verdict: "admitted" });
  fact("a", { event: `ovl/topic/tx/${Y}`, verdict: "undecided", topics: { tm_a: { outputsToAdmit: [0], coinsToRetain: [] } } });
  await settle();
  assert.equal(published.length, 0, "a fact without topics, or another verdict: nothing");

  fact("a", { event: `ovl/topic/tx/${X}`, verdict: "admitted", topics: { tm_a: { outputsToAdmit: [0, 2], coinsToRetain: [1] }, tm_b: { outputsToAdmit: [1], coinsToRetain: [] } } });
  await settle();
  assert.deepEqual(published.map((p) => [p.handle, p.topic]), [["a", "tm_a"], ["a", "tm_b"]], "one publish per topic, from the instance's node");
  const body = dagCbor.decode(published[0]!.body) as Record<string, unknown>;
  assert.deepEqual(body, { kind: "admit", txid: X, topics: { tm_a: { outputsToAdmit: [0, 2], coinsToRetain: [1] } } }, "gossip.zig admitBody's shape, that topic's entry alone");
  assert.equal(admitOf("tm_a", published[0]!.body), X, "the sync side reads it back");
  assert.equal(admitOf("tm_b", published[1]!.body), X);
  assert.deepEqual(encode(body).bytes, published[0]!.body, "canonical dag-cbor");

  // Handed over again: not published again; another instance's admission of the same transaction is its own.
  fact("a", { event: `ovl/topic/tx/${X}`, verdict: "admitted", topics: { tm_a: { outputsToAdmit: [0, 2], coinsToRetain: [1] } } });
  fact("b", { event: `ovl/topic/tx/${X}`, verdict: "admitted", topics: { tm_a: { outputsToAdmit: [0, 2], coinsToRetain: [1] } } });
  await settle();
  assert.deepEqual(published.map((p) => [p.handle, p.topic]), [["a", "tm_a"], ["a", "tm_b"], ["b", "tm_a"]]);

  // A malformed entry is not announced (a line says so); a failed publish may go again.
  fact("a", { event: `ovl/topic/tx/${Y}`, verdict: "admitted", topics: { tm_a: { outputsToAdmit: "0" } } });
  await settle();
  assert.equal(published.length, 3);
  let fail = true;
  r.p2p!.publish = async (handle, topic, body) => { if (fail) { fail = false; throw new Error("no peers"); } published.push({ handle, topic, body }); return { seqno: new Uint8Array(8), recipients: 1 }; };
  fact("c", { event: `ovl/topic/tx/${Y}`, verdict: "admitted", topics: { tm_c: { outputsToAdmit: [0], coinsToRetain: [] } } });
  await settle();
  assert.equal(published.length, 3, "the failed publish");
  fact("c", { event: `ovl/topic/tx/${Y}`, verdict: "admitted", topics: { tm_c: { outputsToAdmit: [0], coinsToRetain: [] } } });
  await settle();
  assert.deepEqual(published.at(-1)!.topic, "tm_c", "handed over again after a failure: published");
});

// ---------------------------------------------------------------- STATUS 4 Q2: the number and the catch-up

const T = ["11", "22", "33", "44", "55", "66"].map((x) => x.repeat(32));
const steak = (topic: string) => ({ [topic]: { outputsToAdmit: [0], coinsToRetain: [] } });
const idAt = (s: number, i = 0) => `${s}.${i}.${THREAD}`;
/** The router's private catch-up and hold, as `load` uses them (no kernel here: a Loaded stand-in with its route rows). */
type Inside = { catchUpAnnouncements(l: unknown): void; announceHeld: Set<string> };
const loadedOf = (db: HostDb, handle: string, apps: string[]) => ({ row: db.get(handle)!, rows: apps.map((a) => ({ kind: "request", path: `/${a}/submit`, handler: `${a}.overlay.submit` })) });
/** An event index stand-in: each handle's facts as `[place, name, record]`, read with name/prefix/after as the store's read is. */
function indexOf(r: Router, facts: Record<string, Array<[string, string, Record<string, unknown>]>>, asked: unknown[] = []) {
  r.events.read = async (handle, q) => {
    asked.push({ handle, ...q });
    const after = q.after;
    return (facts[handle] ?? [])
      .filter(([id, name]) => (q.prefix ? name.startsWith(q.name) : name === q.name))
      .filter(([id]) => { if (!after) return true; const [s, i] = id.split(".").map(Number) as [number, number]; return s > after.s || (s === after.s && i > after.i); })
      .map(([id, name, rec]): Delivered => ({ id, event: name, data: JSON.stringify({ kind: "event", event: name, ...rec }) }));
  };
  return asked;
}

test("the number (STATUS 4 Q2): advanced to a fact's place after every topic of it published; held after a failure; forward only", async (t) => {
  const { r, db, fact } = await host(t, { p2p: true });
  const published: string[] = [];
  let fail = "";
  r.p2p!.node = () => ({}) as never;
  r.p2p!.publish = async (_h, topic, body) => { if (topic === fail) throw new Error("gone"); published.push(`${topic} ${admitOf(topic, body)!.slice(0, 2)}`); return { seqno: new Uint8Array(8), recipients: 0 }; };
  assert.equal(db.get("a")!.announced, null, "none yet");
  fact("a", { event: `ovl/topic/tx/${T[0]}`, verdict: "admitted", topics: { ...steak("tm_a"), ...steak("tm_b") } }); // place 1
  await r.settled();
  assert.deepEqual(published, ["tm_a 11", "tm_b 11"]);
  assert.equal(db.get("a")!.announced, idAt(1), "both topics published (nobody connected: recipients 0, done): the number is its place");
  fact("a", { event: `ovl/topic/tx/${T[1]}`, verdict: "undecided" }); // place 2: not an admission, nothing moves
  await r.settled();
  assert.equal(db.get("a")!.announced, idAt(1));
  fail = "tm_b";
  fact("a", { event: `ovl/topic/tx/${T[2]}`, verdict: "admitted", topics: { ...steak("tm_a"), ...steak("tm_b") } }); // place 3: tm_b fails
  await r.settled();
  assert.equal(db.get("a")!.announced, idAt(1), "a topic failed: the number stays before the fact");
  assert.ok((r as unknown as Inside).announceHeld.has("a"), "the instance held");
  fail = "";
  fact("a", { event: `ovl/topic/tx/${T[3]}`, verdict: "admitted", topics: steak("tm_a") }); // place 4: published, but held
  await r.settled();
  assert.ok(published.includes("tm_a 44"), "publishes still go out while held");
  assert.equal(db.get("a")!.announced, idAt(1), "held: the number does not pass the failed fact");
  // Another instance is not held by a's failure; a fact handed over again behind the number moves nothing back.
  fact("b", { event: `ovl/topic/tx/${T[4]}`, verdict: "admitted", topics: steak("tm_a") }); // place 5
  await r.settled();
  assert.equal(db.get("b")!.announced, idAt(5));
  r.emits.deliver("b", { message: { kind: "event", event: `ovl/topic/tx/${T[0]}`, verdict: "admitted", topics: steak("tm_c") } as never, body: new Uint8Array(), transport: "event", address: "x", place: { s: 2, i: 0, thread: THREAD } });
  await r.settled();
  assert.equal(db.get("b")!.announced, idAt(5), "forward only");
});

test("the catch-up (STATUS 4 Q2): a new Router over the same host.db reads each app's admissions after the number, publishes them in place order, ends at the last fact read; a crash before the advance publishes again; no number: from the start", async (t) => {
  const { r, db } = await host(t, { p2p: true });
  db.setAnnounced("a", idAt(2));
  const facts = {
    a: [
      [idAt(1), `ovl/topic/tx/${T[0]}`, { verdict: "admitted", topics: steak("tm_a") }], // before the number: published already
      [idAt(2), `ovl/topic/tx/${T[1]}`, { verdict: "admitted", topics: steak("tm_a") }], // AT the number: done already
      [idAt(3), `two/topic/tx/${T[2]}`, { verdict: "admitted", topics: steak("tm_2") }],
      [idAt(4, 0), `ovl/topic/tx/${T[3]}`, { verdict: "rejected" }],
      [idAt(4, 1), `ovl/topic/tx/${T[4]}`, { verdict: "admitted", topics: steak("tm_a") }],
      [idAt(6), `two/topic/tx/${T[5]}`, { verdict: "undecided" }],
    ] as Array<[string, string, Record<string, unknown>]>,
  };
  const asked = indexOf(r, facts);
  const published: string[] = [];
  r.p2p!.node = () => ({}) as never;
  r.p2p!.publish = async (_h, topic, body) => { published.push(`${topic} ${admitOf(topic, body)!.slice(0, 2)}`); return { seqno: new Uint8Array(8), recipients: 1 }; };
  const inside = r as unknown as Inside;
  inside.announceHeld.add("a"); // as `load` does at its top
  inside.catchUpAnnouncements(loadedOf(db, "a", ["ovl", "two"]));
  await r.settled();
  assert.deepEqual(asked, [{ handle: "a", name: "ovl/topic/tx/", prefix: true, after: { s: 2, i: 0, thread: THREAD } }, { handle: "a", name: "two/topic/tx/", prefix: true, after: { s: 2, i: 0, thread: THREAD } }], "each app's admissions after the number");
  assert.deepEqual(published, ["tm_2 33", "tm_a 55"], "the admitted ones after it, in place order across the two apps; other verdicts not announced");
  assert.equal(db.get("a")!.announced, idAt(6), "the number at the last fact read (an undecided one: nothing owed before it)");
  assert.ok(!inside.announceHeld.has("a"), "released");

  // A crash between a publish and the advance (the number left behind): a new run publishes it again — harmless
  // (sync.test: the receiving host holds it, or fetches it once and its overlay refuses the repeat ERR_JUDGED).
  db.setAnnounced("a", idAt(4, 0));
  const r2 = new Router({ db, walletFor: () => ephemeralWallet(PrivateKey.fromRandom()), idleMs: 0, ledgerMs: 60_000, peerKeyFor: (h: string) => new Signer(PrivateKey.fromRandom()).peerKey(h), libp2p: { listen: ["/ip4/127.0.0.1/tcp/0"], bootstrap: [], dht: "off", relays: [], mdns: false } });
  t.after(() => r2.close());
  indexOf(r2, facts);
  const again: string[] = [];
  r2.p2p!.node = () => ({}) as never;
  r2.p2p!.publish = async (_h, topic, body) => { again.push(`${topic} ${admitOf(topic, body)!.slice(0, 2)}`); return { seqno: new Uint8Array(8), recipients: 1 }; };
  (r2 as unknown as Inside).catchUpAnnouncements(loadedOf(db, "a", ["ovl", "two"]));
  await r2.settled();
  assert.deepEqual(again, ["tm_a 55"], "the one after the number, published again");
  assert.equal(db.get("a")!.announced, idAt(6));

  // No number yet (a new instance): read from the start of its log.
  const askedB = indexOf(r2, { b: [[idAt(1), `ovl/topic/tx/${T[0]}`, { verdict: "admitted", topics: steak("tm_b") }]] });
  (r2 as unknown as Inside).catchUpAnnouncements(loadedOf(db, "b", ["ovl"]));
  await r2.settled();
  assert.deepEqual(askedB, [{ handle: "b", name: "ovl/topic/tx/", prefix: true }], "no `after`");
  assert.deepEqual(again.at(-1), "tm_b 11");
  assert.equal(db.get("b")!.announced, idAt(1));
});

test("the load window (STATUS 4 Q2, plan-host-items B1.3): a fact admitted while the load runs its steps, before the node is declared, finds no node — held, the number does not move — and the catch-up after the node publishes it", async (t) => {
  const { r, db, fact } = await host(t, { p2p: true });
  const facts: Record<string, Array<[string, string, Record<string, unknown>]>> = { a: [] };
  indexOf(r, facts);
  const published: string[] = [];
  let node = false;
  r.p2p!.node = () => (node ? {} : undefined) as never;
  r.p2p!.publish = async (_h, topic, body) => { published.push(`${topic} ${admitOf(topic, body)!.slice(0, 2)}`); return { seqno: new Uint8Array(8), recipients: 1 }; };
  const inside = r as unknown as Inside;
  inside.announceHeld.add("a"); // the top of `load`
  // The load's steps (a resumed thread, the first chain event) admit T0: committed, so in the index, and handed over.
  facts.a!.push([idAt(1), `ovl/topic/tx/${T[0]}`, { verdict: "admitted", topics: steak("tm_a") }]);
  fact("a", { event: `ovl/topic/tx/${T[0]}`, verdict: "admitted", topics: steak("tm_a") }); // place 1
  await r.settled();
  assert.deepEqual(published, [], "no node yet: not published");
  assert.equal(db.get("a")!.announced, null, "held: the no-node rule does not move the number during the load");
  node = true; // syncDispatch(l, true): the node declared
  inside.catchUpAnnouncements(loadedOf(db, "a", ["ovl"]));
  await r.settled();
  assert.deepEqual(published, ["tm_a 11"], "the catch-up published it");
  assert.equal(db.get("a")!.announced, idAt(1));
  // After the catch-up a live admission publishes and advances at once.
  fact("a", { event: `ovl/topic/tx/${T[1]}`, verdict: "admitted", topics: steak("tm_a") }); // place 2
  await r.settled();
  assert.deepEqual(published, ["tm_a 11", "tm_a 22"]);
  assert.equal(db.get("a")!.announced, idAt(2));
});

test("no node counts as done (the planner's ruling on Q1.2): an instance without a node, or a host without libp2p, moves the number past its admissions with no publish; a load without a node reads nothing; a failed catch-up stays held", async (t) => {
  const { r, db, fact } = await host(t, { p2p: true });
  const asked = indexOf(r, { a: [[idAt(9), `ovl/topic/tx/${T[0]}`, { verdict: "admitted", topics: steak("tm_a") }]] });
  const published: string[] = [];
  let fail = false;
  r.p2p!.node = (h) => (h === "b" ? {} : undefined) as never; // a has no node, b has one
  r.p2p!.publish = async (_h, topic, body) => { if (fail) throw new Error("gone"); published.push(`${topic} ${admitOf(topic, body)!.slice(0, 2)}`); return { seqno: new Uint8Array(8), recipients: 1 }; };
  fact("a", { event: `ovl/topic/tx/${T[1]}`, verdict: "admitted", topics: steak("tm_a") }); // place 1
  await r.settled();
  assert.deepEqual(published, []);
  assert.equal(db.get("a")!.announced, idAt(1), "no node: counted done, the number past it");
  const inside = r as unknown as Inside;
  inside.announceHeld.add("a");
  inside.catchUpAnnouncements(loadedOf(db, "a", ["ovl"]));
  await r.settled();
  assert.deepEqual(asked, [], "a load without a node: nothing read, nothing owed published");
  assert.ok(!inside.announceHeld.has("a"), "released: the facts followed from now on move the number");
  assert.equal(db.get("a")!.announced, idAt(1));

  // A failed catch-up (b has a node): stops at the failure, the number before it, still held.
  indexOf(r, { b: [[idAt(3), `ovl/topic/tx/${T[2]}`, { verdict: "admitted", topics: steak("tm_a") }], [idAt(4), `ovl/topic/tx/${T[3]}`, { verdict: "admitted", topics: steak("tm_a") }]] });
  db.setAnnounced("b", idAt(2));
  fail = true;
  inside.announceHeld.add("b");
  inside.catchUpAnnouncements(loadedOf(db, "b", ["ovl"]));
  await r.settled();
  assert.equal(db.get("b")!.announced, idAt(2), "the number before the failed fact");
  assert.ok(inside.announceHeld.has("b"), "held until the next load");

  // A host with no libp2p: counted done the same way.
  const { r: r0, db: db0, fact: fact0 } = await host(t);
  assert.equal(r0.p2p, undefined);
  fact0("c", { event: `ovl/topic/tx/${T[4]}`, verdict: "admitted", topics: steak("tm_a") });
  await r0.settled();
  assert.equal(db0.get("c")!.announced, idAt(1), "no libp2p on the host: counted done");
});

test("host.db (STATUS 4 Q2): an old file gains the `announced` column; `remove` drops the number with the row", async (t) => {
  const home = await fs.mkdtemp(join(tmpdir(), "skein-announced-"));
  t.after(() => fs.rm(home, { recursive: true, force: true }));
  const { DatabaseSync } = await import("node:sqlite");
  const old = new DatabaseSync(join(home, "host.db"));
  old.exec("CREATE TABLE instances (handle TEXT PRIMARY KEY, domain TEXT NOT NULL DEFAULT 'localhost', identity TEXT, store TEXT NOT NULL, tree TEXT, status TEXT NOT NULL DEFAULT 'enabled', created_at TEXT NOT NULL)");
  old.exec("INSERT INTO instances (handle, store, created_at) VALUES ('a', 'sqlite:x', '2026-11-30T00:00:00Z')");
  old.close();
  const db = new HostDb(join(home, "host.db"));
  t.after(() => db.close());
  assert.equal(db.get("a")!.announced, null, "migrated: none yet");
  assert.ok(db.setAnnounced("a", idAt(3)));
  assert.equal(db.get("a")!.announced, idAt(3));
  db.add("a", { domain: "example.com" });
  assert.equal(db.get("a")!.announced, idAt(3), "`add` does not touch it");
  db.remove("a");
  db.add("a", { store: "sqlite:y" });
  assert.equal(db.get("a")!.announced, null, "a handle taken again starts with none");
  assert.equal(db.setAnnounced("zz", idAt(1)), false, "no such row");
});

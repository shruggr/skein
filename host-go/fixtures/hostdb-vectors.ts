// GK's host.db vectors (plan-go-host-g1-g2.md D "GK"): the Node host's HostDb (src/host/instances.ts) writes
// a host.db through every method, the Go `hostdb` package reads it and writes its own from the same script, and
// this script reads the Go-written one back: the same rows (the times Node stamps with `new Date()` excepted).
// Run from the repo root:
//
//   node --experimental-strip-types --no-warnings host-go/fixtures/hostdb-vectors.ts
//       writes host-go/testdata/hostdb/: script.json (the steps, every HostDb method, and the reads after),
//       results.json (what each step returned on the TS HostDb), ts.db (the host.db it wrote), dump.json
//       (that file read back: sqlite_master's DDL, every table's rows as quote() gives them, the reads)
//   node --experimental-strip-types --no-warnings host-go/fixtures/hostdb-vectors.ts read <host.db>
//       prints the same dump of any host.db (the Go test runs it over the one Go wrote)
//
// Only CALLS the Node host's HostDb; nothing under src/ is changed.

import { DatabaseSync } from "node:sqlite";
import { readFileSync, rmSync } from "node:fs";
import * as fs from "node:fs/promises";
import { join, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { HostDb, type InstanceRow } from "../../src/host/instances.ts";

const HERE = fileURLToPath(new URL(".", import.meta.url));
const REPO = resolve(HERE, "../..");
const OUT = join(REPO, "host-go/testdata/hostdb");

const sdk = JSON.parse(readFileSync(join(REPO, "node_modules/@bsv/sdk/package.json"), "utf8")).version as string;
if (process.argv[2] !== "read") console.log(`@bsv/sdk ${sdk}`);
if (sdk !== "2.8.6") { console.error(`the vectors are made with @bsv/sdk 2.8.6, not ${sdk}`); process.exit(1); }

type Step = { op: string; args: unknown[] };
const T = "<t>"; // a time Node stamps with new Date(): not compared
const hex = (b: Uint8Array) => Buffer.from(b).toString("hex");
const unhex = (s: string) => new Uint8Array(Buffer.from(s, "hex"));
const TXA = "aa".repeat(32), TXB = "bb".repeat(32), TXC = "0c".repeat(32);
const TOKEN = "ab".repeat(32) + "_0";
const KEY1 = "02" + "11".repeat(32), KEY2 = "03" + "22".repeat(32);

// The steps: every HostDb method, its edges (an update, a no-such-row, the refusals), in an order whose
// `created_at` ties cannot reorder a list (rows added in handle order: list() orders by created_at, then handle,
// and a run within one millisecond ties).
const script: Step[] = [
  { op: "add", args: ["a", { store: "sqlite:/h/store.sqlite", identity: KEY1, domain: "example.test" }] },
  { op: "add", args: [TOKEN, { store: "sqlite:/h/store.sqlite" }] },
  { op: "add", args: ["b", { store: "sqlite:/h/store.sqlite", status: "disabled", topics: JSON.stringify(["tm_b", "ls_b"]), libp2p: "off" }] },
  { op: "add", args: ["c-1", { store: "pebble:/h/store", identity: KEY2, libp2p: "on", tree: "baf4bcfe", source: "/src/c" }] },
  { op: "add", args: ["a", { domain: "localhost", tree: "baf4bcfa" }] },
  { op: "add", args: ["a", {}] },
  { op: "add", args: ["Bad", { store: "x" }] },
  { op: "add", args: ["-x", { store: "x" }] },
  { op: "add", args: ["d", {}] },
  { op: "add", args: ["d", { store: "" }] },
  { op: "add", args: ["d", { store: "x", libp2p: "maybe" }] },
  { op: "add", args: ["b", { status: "paused" }] },
  { op: "get", args: ["a"] }, { op: "get", args: ["zz"] },
  { op: "identityOf", args: ["a", "localhost"] }, { op: "identityOf", args: ["a", "example.test"] }, { op: "identityOf", args: [TOKEN, "localhost"] },
  { op: "list", args: [null] }, { op: "list", args: ["enabled"] }, { op: "list", args: ["disabled"] },
  { op: "setKnows", args: ["a", ["b", "c-1", "b"]] }, { op: "setKnows", args: ["b", ["x", "*"]] }, { op: "setKnows", args: ["c-1", []] }, { op: "setKnows", args: ["zz", ["a"]] },
  { op: "setTopics", args: ["a", ["tm_a", "ü "]] }, { op: "setTopics", args: ["b", []] }, { op: "setTopics", args: ["zz", ["t"]] },
  { op: "setAnnounced", args: ["a", "3.1.bafy"] }, { op: "setAnnounced", args: ["zz", "1.0.x"] },
  { op: "setStatus", args: ["b", "enabled"] }, { op: "setStatus", args: ["zz", "enabled"] },
  { op: "putBeat", args: ["a", "tm_a-live", { sender: KEY1, at: 1000, from: "12D3KooA", frame: "0102" }] },
  { op: "putBeat", args: ["a", "tm_a-live", { sender: KEY2, at: 2000, from: "12D3KooB", frame: "" }] },
  { op: "putBeat", args: ["a", "tm_b-live", { sender: KEY1, at: 1500, from: "12D3KooA", frame: "ff" }] },
  { op: "putBeat", args: ["a", "tm_a-live", { sender: KEY1, at: 3000, from: "12D3KooC", frame: "0303" }] },
  { op: "putBeat", args: ["b", "tm_a-live", { sender: KEY1, at: 500, from: "12D3KooA", frame: "05" }] },
  { op: "beatsOf", args: ["a", null] }, { op: "beatsOf", args: ["a", "tm_a-live"] }, { op: "beatsOf", args: ["zz", null] },
  { op: "dropBeats", args: ["a", "tm_b-live", null] }, { op: "dropBeats", args: ["a", "tm_a-live", KEY2] },
  { op: "beatsOf", args: ["a", null] },
  { op: "pruneBeats", args: [1000] }, { op: "beatsOf", args: ["b", null] },
  { op: "putBeat", args: ["b", "t", { sender: KEY2, at: 10, from: "p", frame: "" }] }, { op: "dropBeats", args: ["b", null, null] }, { op: "beatsOf", args: ["b", null] },
  { op: "seenPeer", args: ["a", "tm_a", "12D3KooA", ["/ip4/1.2.3.4/tcp/1"], 100] },
  { op: "seenPeer", args: ["a", "tm_a", "12D3KooB", [], 200] },
  { op: "seenPeer", args: ["a", "tm_a", "12D3KooA", [], 300] },
  { op: "seenPeer", args: ["a", "tm_a", "12D3KooB", ["/dns4/x/tcp/2", "/ip6/::1/tcp/3"], 300] },
  { op: "seenPeer", args: ["a", "tm_z", "12D3KooC", ["a"], 50] },
  { op: "topicPeers", args: ["a", "tm_a"] }, { op: "topicPeers", args: ["a", "nope"] },
  { op: "prunePeers", args: [100] }, { op: "topicPeers", args: ["a", "tm_z"] },
  { op: "charge", args: [[{ instance: "a", caller: "", op: "/x", calls: 1, fuel: 100 }, { instance: "a", caller: KEY1, op: "/x", calls: 2, fuel: 50 }, { instance: "b", caller: "", op: "/y", calls: 1, fuel: 7 }]] },
  { op: "charge", args: [[{ instance: "a", caller: "", op: "/x", calls: 3, fuel: 1000 }]] },
  { op: "ledger", args: [null] }, { op: "ledger", args: ["a"] }, { op: "ledger", args: ["zz"] },
  { op: "cursor", args: ["https://arc/events"] }, { op: "setCursor", args: ["https://arc/events", "17"] }, { op: "setCursor", args: ["https://arc/events", "18-0"] }, { op: "cursor", args: ["https://arc/events"] },
  { op: "markStatus", args: [TXA, "SEEN_ON_NETWORK "] }, { op: "markStatus", args: [TXA, "SEEN_ON_NETWORK "] }, { op: "markStatus", args: [TXA, "MINED 00ff"] }, { op: "markStatus", args: [TXB, "REJECTED "] },
  { op: "hasStatus", args: [TXA, "MINED 00ff"] }, { op: "hasStatus", args: [TXA, "MINED"] }, { op: "statusesOf", args: [TXA] }, { op: "statusesOf", args: [TXC] },
  { op: "queueBroadcast", args: [TXA, "0100", "a", 5000] }, { op: "queueBroadcast", args: [TXB, "0200", "b", 4000] },
  { op: "queueBroadcast", args: [TXA, "ffff", "b", 6000] }, { op: "queueBroadcast", args: [TXA, "ffff", "c-1", 4500] }, { op: "queueBroadcast", args: [TXA, "ffff", "a", 9000] },
  { op: "queueBroadcast", args: [TXC, "", "c-1", 4000] },
  { op: "dueBroadcasts", args: [4000] }, { op: "dueBroadcasts", args: [1e13] }, { op: "nextBroadcastAt", args: [] },
  { op: "retryBroadcast", args: [TXB, 8000, "500 server error ü"] }, { op: "retryBroadcast", args: [TXB, 9000, ""] }, { op: "retryBroadcast", args: [TXC, 4001, "x"] },
  { op: "broadcasts", args: [] }, { op: "unqueueBroadcast", args: [TXC] }, { op: "unqueueBroadcast", args: ["nope"] }, { op: "broadcasts", args: [] }, { op: "nextBroadcastAt", args: [] },
  { op: "byIdentity", args: [KEY1] }, { op: "byIdentity", args: [KEY2] }, { op: "byIdentity", args: ["03"] },
  { op: "setting", args: ["host_skein"] }, { op: "hostSkein", args: [] }, { op: "setSetting", args: ["host_skein", "c-1"] }, { op: "setSetting", args: ["host_skein", "a"] }, { op: "setSetting", args: ["other", "ü"] },
  { op: "setting", args: ["host_skein"] }, { op: "hostSkein", args: [] },
  { op: "remove", args: ["c-1"] }, { op: "remove", args: ["c-1"] }, { op: "list", args: [null] },
  { op: "add", args: ["c-1", { store: "sqlite:/h/store.sqlite", knows: "[\"*\"]" }] },
];
// The reads over the final state (each implementation over each file).
const reads: Step[] = [
  ...["a", "b", "c-1", TOKEN, "zz"].map((h) => ({ op: "get", args: [h] })),
  { op: "list", args: [null] }, { op: "list", args: ["enabled"] }, { op: "list", args: ["disabled"] },
  { op: "identityOf", args: ["a", "localhost"] }, { op: "identityOf", args: ["b", "localhost"] },
  { op: "beatsOf", args: ["a", null] }, { op: "beatsOf", args: ["b", null] },
  { op: "topicPeers", args: ["a", "tm_a"] }, { op: "topicPeers", args: ["a", "tm_z"] },
  { op: "ledger", args: [null] }, { op: "ledger", args: ["a"] },
  { op: "cursor", args: ["https://arc/events"] }, { op: "statusesOf", args: [TXA] }, { op: "hasStatus", args: [TXB, "REJECTED "] },
  { op: "dueBroadcasts", args: [1e13] }, { op: "nextBroadcastAt", args: [] }, { op: "broadcasts", args: [] },
  { op: "byIdentity", args: [KEY1] }, { op: "setting", args: ["other"] }, { op: "hostSkein", args: [] },
];

const rowV = (r: InstanceRow | undefined) => r ? {
  handle: r.handle, domain: r.domain, identity: r.identity ?? null, store: r.store, tree: r.tree ?? null, source: r.source ?? null,
  knows: r.knows ?? null, status: r.status, created_at: T, topics: r.topics ?? null, libp2p: r.libp2p ?? null, announced: r.announced ?? null,
} : null;

function run(db: HostDb, s: Step): unknown {
  const a = s.args as any[];
  try {
    switch (s.op) {
      case "add": return rowV(db.add(a[0], a[1]));
      case "get": return rowV(db.get(a[0]));
      case "identityOf": return db.identityOf(a[0], a[1]) ?? null;
      case "list": return db.list(a[0] ?? undefined).map(rowV);
      case "setKnows": return db.setKnows(a[0], a[1]);
      case "setTopics": return db.setTopics(a[0], a[1]);
      case "setAnnounced": return db.setAnnounced(a[0], a[1]);
      case "setStatus": return db.setStatus(a[0], a[1]);
      case "remove": return db.remove(a[0]);
      case "putBeat": db.putBeat(a[0], a[1], { ...a[2], frame: unhex(a[2].frame) }); return null;
      case "beatsOf": return db.beatsOf(a[0], a[1] ?? undefined).map((b) => ({ ...b, frame: hex(b.frame) }));
      case "dropBeats": db.dropBeats(a[0], a[1] ?? undefined, a[2] ?? undefined); return null;
      case "pruneBeats": return db.pruneBeats(a[0]);
      case "seenPeer": db.seenPeer(a[0], a[1], a[2], a[3], a[4]); return null;
      case "topicPeers": return db.topicPeers(a[0], a[1]);
      case "prunePeers": return db.prunePeers(a[0]);
      case "charge": db.charge(a[0]); return null;
      case "ledger": return db.ledger(a[0] ?? undefined).map((l) => ({ instance: l.instance, caller: l.caller, op: l.op, calls: l.calls, fuel: l.fuel, updated_at: T }));
      case "cursor": return db.cursor(a[0]) ?? null;
      case "setCursor": db.setCursor(a[0], a[1]); return null;
      case "markStatus": return db.markStatus(a[0], a[1]);
      case "hasStatus": return db.hasStatus(a[0], a[1]);
      case "statusesOf": return db.statusesOf(a[0]);
      case "queueBroadcast": db.queueBroadcast(a[0], unhex(a[1]), a[2], a[3]); return null;
      case "dueBroadcasts": return db.dueBroadcasts(a[0]).map((q) => ({ ...q, body: hex(q.body) }));
      case "nextBroadcastAt": return db.nextBroadcastAt() ?? null;
      case "retryBroadcast": db.retryBroadcast(a[0], a[1], a[2]); return null;
      case "unqueueBroadcast": db.unqueueBroadcast(a[0]); return null;
      case "broadcasts": return db.broadcasts().map((b) => ({ txid: b.txid, attempts: b.attempts, next: b.next, error: b.error ?? null }));
      case "byIdentity": return rowV(db.byIdentity(a[0]));
      case "setting": return db.setting(a[0]) ?? null;
      case "setSetting": db.setSetting(a[0], a[1]); return null;
      case "hostSkein": return rowV(db.hostSkein());
    }
  } catch (e) {
    return { error: (e as Error).message };
  }
  throw new Error(`no step ${s.op}`);
}

// Every table's rows as quote() gives them (the stamps: their type only), in key order; the DDL as stored.
const TABLES: Record<string, { key: string; times: string[] }> = {
  instances: { key: "handle", times: ["created_at"] },
  fuel_ledger: { key: "instance, caller, op", times: ["updated_at"] },
  stream_cursor: { key: "stream", times: ["updated_at"] },
  status_seen: { key: "txid, status", times: ["at"] },
  broadcast_queue: { key: "txid", times: [] },
  host_settings: { key: "key", times: [] },
  topic_peers: { key: "handle, topic, peer_id", times: [] },
  live_beats: { key: "handle, topic, sender", times: [] },
};
function dump(path: string): unknown {
  const raw = new DatabaseSync(path, { readOnly: true });
  const master = raw.prepare("SELECT type, name, tbl_name, sql FROM sqlite_master ORDER BY name").all().map((r) => ({ ...r }));
  const tables: Record<string, unknown[]> = {};
  for (const [t, { key, times }] of Object.entries(TABLES)) {
    const cols = (raw.prepare(`PRAGMA table_info(${t})`).all() as Array<{ name: string }>).map((c) => c.name);
    const sel = cols.map((c) => (times.includes(c) ? `typeof(${c})` : `quote(${c})`) + ` AS "${c}"`).join(", ");
    tables[t] = raw.prepare(`SELECT ${sel} FROM ${t} ORDER BY ${key}`).all().map((r) => ({ ...r }));
  }
  raw.close();
  const db = new HostDb(path, { readOnly: true });
  const r = reads.map((s) => ({ op: s.op, args: s.args, result: run(db, s) }));
  db.close();
  return { master, tables, reads: r };
}

if (process.argv[2] === "read") {
  process.stdout.write(JSON.stringify(dump(process.argv[3]!)) + "\n");
} else {
  await fs.mkdir(OUT, { recursive: true });
  const path = join(OUT, "ts.db");
  rmSync(path, { force: true });
  const db = new HostDb(path);
  const results = script.map((s) => ({ op: s.op, args: s.args, result: run(db, s) }));
  db.close();
  const write = async (name: string, v: unknown) => { await fs.writeFile(join(OUT, name), JSON.stringify(v, null, 1) + "\n"); console.log(`host-go/testdata/hostdb/${name}`); };
  await write("script.json", { steps: script, reads });
  await write("results.json", results);
  await write("dump.json", dump(path));
  console.log(`host-go/testdata/hostdb/ts.db: ${script.length} steps, ${reads.length} reads`);
}

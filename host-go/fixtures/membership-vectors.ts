// GH8's membership vectors (plan-go-host-g3-g5.md D "GH8", I.14): the Node host's own membership code (src/host/
// p2p.ts subscriptionEvent / foldSubscriptions / subscribedTopics / beaconEvent / foldBeacons / beaconPreimage /
// beaconFrame / beaconBeat / topicCid / emittedEvents; liveness.ts livenessEvent / foldLiveness; sync.ts
// admitBody / admitOf), run over a fixed corpus; every input and Node's answer written to
// host-go/testdata/membership/vectors.json for host-go/membership's tests. Only CALLS the Node host.
//
//   node --experimental-strip-types --no-warnings host-go/fixtures/membership-vectors.ts

import { mkdirSync, writeFileSync } from "node:fs";
import { dirname, join } from "node:path";
import * as dagCbor from "@ipld/dag-cbor";
import { CID } from "multiformats/cid";
import { sha256 } from "multiformats/hashes/sha2";
import { PrivateKey, ProtoWallet } from "@bsv/sdk";
import {
  beaconBeat, beaconEvent, beaconFrame, beaconPreimage, emittedEvents, foldBeacons, foldSubscriptions, subscribedTopics,
  subscriptionEvent, topicCid, type BeaconEvent, type SubscriptionEvent,
} from "../../src/host/p2p.ts";
import { foldLiveness, livenessEvent, type LivenessEvent } from "../../src/host/liveness.ts";
import { admitBody, admitOf } from "../../src/host/sync.ts";

const OUT = join(dirname(new URL(import.meta.url).pathname), "../testdata/membership/vectors.json");
const hex = (b: Uint8Array) => Buffer.from(b).toString("hex");
const b64 = (b: Uint8Array) => Buffer.from(b).toString("base64");
const enc = (v: unknown) => dagCbor.encode(v);
const bytes = (s: string) => new TextEncoder().encode(s);

// ---- event records
const topics: unknown[] = ["t", "tm_color_abc", "a b", "a\tb", "a　b", "a b", "a b", "a﻿b", "a\0b", "/proto", "", "ünï-çødé", "x/y", 5, -1, 1.5, true, null, bytes("t"), [1, "a"], { b: 1, a: [2], "10": 3, "2": 4, aa: null }, "a b", "q\"\\\n\u0001"];
const apps: unknown[] = ["app", "", 7, null];
const records: Array<Record<string, unknown>> = [];
for (const event of ["subscribe", "unsubscribe", "beacon", "unbeacon", "liveness", "unliveness", "other"]) {
  for (const topic of topics) records.push({ kind: "event", event, app: "app", topic });
  records.push({ kind: "event", event, app: "app" }); // topic absent
  for (const app of apps) records.push({ kind: "event", event, app, topic: "t" });
  records.push({ kind: "event", event, topic: "t" }); // app absent
  records.push({ kind: "record", event, app: "app", topic: "t" });
}
for (const every of [999, 1000, 1000.5, 60_000, -5, 2 ** 53 + 2, 2n ** 60n, "1000", null, true]) records.push({ kind: "event", event: "beacon", app: "app", topic: "t", every, body: bytes("hi") });
records.push({ kind: "event", event: "beacon", app: "app", topic: "t", body: bytes("hi") });
for (const body of [bytes(""), "text", null, [1], 5]) records.push({ kind: "event", event: "beacon", app: "app", topic: "t", every: 1000, body });
for (const window of [999, 1000, 1500.5, 86_400_000, 86_400_001, -1, 2n ** 60n, "5000", null]) records.push({ kind: "event", event: "liveness", app: "app", topic: "t", window });
records.push({ kind: "event", event: "liveness", app: "app", topic: "t" });

const evJSON = (e: SubscriptionEvent | BeaconEvent | LivenessEvent | { refused: string }) => {
  if ("refused" in e) return { refused: e.refused };
  const x = e as Record<string, unknown>;
  const b = (x.beacon as { body?: Uint8Array; every?: number } | undefined);
  return { ...x, ...(b ? { beacon: { ...b, body: b64(b.body!) } } : {}) };
};
const recordCases = records.map((r) => ({
  cbor: b64(enc(r)),
  subscription: evJSON(subscriptionEvent(dagCbor.decode(enc(r)) as Record<string, unknown>)),
  beacon: evJSON(beaconEvent(dagCbor.decode(enc(r)) as Record<string, unknown>)),
  liveness: evJSON(livenessEvent(dagCbor.decode(enc(r)) as Record<string, unknown>)),
}));

// ---- folds: sequences of event records (in order) → the fold
const sub = (event: string, app: string, topic: string) => ({ kind: "event", event, app, topic });
const seqs: Array<Array<Record<string, unknown>>> = [
  [sub("subscribe", "a", "t1"), sub("subscribe", "b", "t1"), sub("subscribe", "a", "t2"), sub("unsubscribe", "a", "t1"), sub("subscribe", "a", "t1")],
  [sub("subscribe", "a", "t1"), sub("subscribe", "a", "t1"), sub("unsubscribe", "a", "t9"), sub("unsubscribe", "a", "t1"), sub("unsubscribe", "a", "t1")],
  [{ kind: "event", event: "beacon", app: "a", topic: "x", every: 1000, body: bytes("1") }, { kind: "event", event: "beacon", app: "b", topic: "x", every: 2000, body: bytes("2") },
    { kind: "event", event: "beacon", app: "a", topic: "x", every: 5000, body: bytes("3") }, { kind: "event", event: "unbeacon", app: "b", topic: "x" },
    { kind: "event", event: "beacon", app: "b", topic: "y", every: 1000, body: bytes("4") }],
  [{ kind: "event", event: "liveness", app: "a", topic: "x-live", window: 60000 }, { kind: "event", event: "liveness", app: "b", topic: "x-live", window: 1000 },
    { kind: "event", event: "liveness", app: "a", topic: "x-live", window: 2000 }, { kind: "event", event: "unliveness", app: "a", topic: "x-live" },
    { kind: "event", event: "liveness", app: "a", topic: "y-live", window: 86400000 }],
];
const foldCases = seqs.map((seq) => {
  const recs = seq.map((r) => dagCbor.decode(enc(r)) as Record<string, unknown>);
  const subs = foldSubscriptions(recs.map((r) => subscriptionEvent(r)).filter((e): e is SubscriptionEvent => !("refused" in e)));
  const beacons = foldBeacons(recs.map((r) => beaconEvent(r)).filter((e): e is BeaconEvent => !("refused" in e)));
  const lives = foldLiveness(recs.map((r) => livenessEvent(r)).filter((e): e is LivenessEvent => !("refused" in e)));
  return { records: seq.map((r) => b64(enc(r))), subscriptions: subs, topics: subscribedTopics(subs), beacons: beacons.map((b) => ({ ...b, body: b64(b.body) })), liveness: lives };
});

// ---- beats: a fixed key, clock, body; signed as the router signs ([2, "metanet handles envelope"] / send / anyone)
const key = PrivateKey.fromHex("5a".repeat(32));
const wallet = new ProtoWallet(key);
const sender = Uint8Array.from(key.toPublicKey().encode(true) as number[]);
const sign = async (d: Uint8Array) => Uint8Array.from((await wallet.createSignature({ protocolID: [2, "metanet handles envelope"], keyID: "send", counterparty: "anyone", data: [...d] })).signature);
const beatCases: unknown[] = [];
for (const [topic, body, at] of [["t-live", bytes("anchor 1"), 1_764_000_000_000], ["x", new Uint8Array(0), 0], ["ünï", bytes("z".repeat(300)), 2 ** 53 - 1]] as Array<[string, Uint8Array, number]>) {
  const pre = beaconPreimage(topic, { body, at, sender });
  const frame = await beaconFrame(topic, body, at, sender, sign);
  beatCases.push({ topic, body: b64(body), at, sender: hex(sender), preimage: hex(pre), frame: hex(frame) });
}
// parse: good frames, and every way one is refused
const good = await beaconFrame("t-live", bytes("b"), 1_764_000_000_000, sender, sign);
const goodV = dagCbor.decode(good) as Record<string, unknown>;
const sig = goodV.signature as Uint8Array;
const flipped = Uint8Array.from(sig); flipped[flipped.length - 1] ^= 1;
const other = PrivateKey.fromHex("6b".repeat(32));
const otherSender = Uint8Array.from(other.toPublicKey().encode(true) as number[]);
const frames: Array<[string, Uint8Array]> = [
  ["t-live", good], ["other-topic", good], ["t-live", enc({ ...goodV, signature: flipped })], ["t-live", enc({ ...goodV, sender: otherSender })],
  ["t-live", enc({ ...goodV, sender: sender.subarray(0, 32) })], ["t-live", enc({ ...goodV, at: 1.5 })], ["t-live", enc({ ...goodV, at: 2n ** 60n })],
  ["t-live", enc({ ...goodV, at: "1" })], ["t-live", enc({ ...goodV, body: "b" })], ["t-live", enc({ body: goodV.body, at: goodV.at, sender })],
  ["t-live", enc([1, 2])], ["t-live", enc("text")], ["t-live", enc(null)], ["t-live", Uint8Array.from([0xff, 0x00])], ["t-live", new Uint8Array(0)],
  ["t-live", enc({ ...goodV, signature: Uint8Array.from([0x30, 0x02, 0x01, 0x01]) })], ["t-live", enc({ ...goodV, extra: 1 })],
];
const parseCases = frames.map(([topic, f]) => {
  const r = beaconBeat(topic, f);
  return { topic, frame: hex(f), ...("problem" in r ? { problem: r.problem } : { beat: { body: b64(r.body), at: r.at, sender: hex(r.sender), signature: hex(r.signature) } }) };
});

// ---- admit bodies and admitOf
const txid = "ab".repeat(32);
const admitCases = [
  { txid, topic: "tm_color_x", outputsToAdmit: [0], coinsToRetain: [] },
  { txid, topic: "tm_chain_demo", outputsToAdmit: [0, 2, 5], coinsToRetain: [1, 3] },
  { txid: "00".repeat(32), topic: "ünï", outputsToAdmit: [], coinsToRetain: [4294967295] },
].map((c) => ({ ...c, body: hex(admitBody(c.txid, c.topic, c)) }));
const admitOfCases = ([
  ["tm_x", admitBody(txid, "tm_x", { outputsToAdmit: [0], coinsToRetain: [] })],
  ["tm_y", admitBody(txid, "tm_x", { outputsToAdmit: [0], coinsToRetain: [] })],
  ["toString", admitBody(txid, "tm_x", { outputsToAdmit: [0], coinsToRetain: [] })],
  ["tm_x", enc({ kind: "admit", txid: "AB".repeat(32), topics: { tm_x: {} } })],
  ["tm_x", enc({ kind: "admit", txid: "ab".repeat(31), topics: { tm_x: {} } })],
  ["tm_x", enc({ kind: "other", txid, topics: { tm_x: {} } })],
  ["tm_x", enc({ kind: "admit", txid, topics: null })],
  ["tm_x", enc({ kind: "admit", txid, topics: "tm_x" })],
  ["0", enc({ kind: "admit", txid, topics: ["a"] })],
  ["1", enc({ kind: "admit", txid, topics: ["a"] })],
  ["length", enc({ kind: "admit", txid, topics: [] })],
  ["tm_x", enc({ kind: "admit", txid, topics: { tm_x: null } })],
  ["tm_x", enc([1])], ["tm_x", Uint8Array.from([0xff])],
] as Array<[string, Uint8Array]>).map(([topic, body]) => ({ topic, body: hex(body), txid: admitOf(topic, body) ?? null }));

// ---- topic CIDs
const cidCases = await Promise.all(["t", "tm_color_abc", "ünï", "", "x".repeat(1000)].map(async (t) => ({ topic: t, cid: hex((await topicCid(t)).bytes) })));

// ---- emittedEvents over a recorded log (threads, histories, blocks)
const blocks = new Map<string, Uint8Array>();
const put = async (v: unknown): Promise<CID> => { const b = enc(v); const c = CID.createV1(0x71, await sha256.digest(b)); blocks.set(c.toString(), b); return c; };
const fakeCid = async (s: string) => CID.createV1(0x71, await sha256.digest(bytes(s)));
const threads: CID[] = [];
const histories = new Map<string, CID[]>();
const thread = async (name: string, updates: Array<{ ord?: unknown; emitted?: unknown[] }>) => {
  const origin = await put({ kind: "thread", name });
  const hist: CID[] = [origin];
  for (const u of updates) hist.push(await put({ kind: "update", ...u }));
  threads.push(origin);
  histories.set(origin.toString(), hist);
};
const ev = (event: string, app: string, topic: string, extra: Record<string, unknown> = {}) => put({ kind: "event", event, app, topic, ...extra });
await thread("a", [
  { ord: 3, emitted: [await ev("subscribe", "a1", "t1"), await ev("beacon", "a1", "t1-live", { every: 1000, body: bytes("x") })] },
  { ord: 1, emitted: [await ev("subscribe", "a1", "t0")] },
  { ord: 7, emitted: [] },
  { ord: 9, emitted: [await put({ kind: "record", event: "subscribe" }), "not a cid", await fakeCid("missing"), await ev("unsubscribe", "a1", "t0")] },
  { emitted: [await ev("liveness", "a1", "t1-live", { window: 60000 })] },
]);
await thread("b", [
  { ord: 3, emitted: [await ev("subscribe", "b1", "t2")] },
  { ord: 2, emitted: [await ev("subscribe", "b1", "t3"), await ev("subscribe", "b1", "t3")] },
  { ord: 9, emitted: [await ev("subscribe", "b1", "t9")] },
  { ord: 2.5 },
]);
const store = {
  get: async (c: CID) => { const b = blocks.get(c.toString()); if (!b) throw new Error("not found"); return dagCbor.decode(b); },
  edges: { query: async function* (_q: unknown) { yield* threads; } },
  chains: { history: async function* (o: CID) { yield* histories.get(o.toString()) ?? []; } },
};
const order = await emittedEvents(store as never, (rec) => `${rec.event} ${rec.app} ${rec.topic}`);
const log = {
  threads: threads.map((c) => hex(c.bytes)),
  histories: Object.fromEntries([...histories].map(([k, v]) => [hex(CID.parse(k).bytes), v.map((c) => hex(c.bytes))])),
  blocks: Object.fromEntries([...blocks].map(([k, v]) => [hex(CID.parse(k).bytes), hex(v)])),
  order,
};

mkdirSync(dirname(OUT), { recursive: true });
writeFileSync(OUT, JSON.stringify({ records: recordCases, folds: foldCases, beats: beatCases, parse: parseCases, admit: admitCases, admitOf: admitOfCases, cids: cidCases, log }, (_k, v) => typeof v === "bigint" ? `${v}n` : v, 1) + "\n");
console.log(`${OUT}: ${recordCases.length} records, ${foldCases.length} folds, ${beatCases.length} beats, ${parseCases.length} frames, ${admitCases.length + admitOfCases.length} admit, ${cidCases.length} CIDs, ${order.length} emitted in order`);

// GH9's vectors (plan-go-host-g3-g5.md D GH9, I.16): what the Node host's overlay sync (src/host/sync.ts)
// does, for the Go `overlaysync` package to match. Only CALLS the Node host; nothing under src/ changes.
// Run from the repo root:
//
//   node --experimental-strip-types --no-warnings host-go/fixtures/sync-vectors.ts
//
// Writes host-go/testdata/overlaysync/:
//   flows.json   scenarios: Node's OverlaySync driven by a script over fakes of every option (fake overlays
//                answering the four frames as skein-overlay's fn `sync` does, sync.test.ts's shape); every
//                call it makes recorded in order with its arguments and the fake's answer (local, request,
//                submit, holdsTx, header, proof, ownBeat, beats, log). The Go test replays the answers and
//                compares the calls.
//   merkle.json  @bsv/sdk's MerklePath as sync uses it: fromHex (ok / the refusal), computeRoot per leaf,
//                extract per txid (toBinary), over full, compound, truncated, mutated and malformed BUMPs.
//   chain.json   chainHeader / chainHolds over each kept home's sets (host-go/testdata/store/*).
//   misc.json    the proof record's bytes (router.ts:396), String() and Number#toString of values sync prints.

import { createHash } from "node:crypto";
import { existsSync, mkdirSync, mkdtempSync, readdirSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { gunzipSync } from "node:zlib";
import { DatabaseSync } from "node:sqlite";
import * as dagCbor from "@ipld/dag-cbor";
import { MerklePath } from "@bsv/sdk";
import { chainHeader, chainHolds, cutPath, OverlaySync } from "../../src/host/sync.ts";
import { openSqliteSetStore } from "../../src/host/stores.ts";
import { txCid } from "../../src/host/feeds.ts";
import { headTree } from "../../src/runtime/heads.ts";
import type { LiveBeat } from "../../src/host/liveness.ts";
import type { InboundAnswer } from "../../src/host/p2p.ts";

const HERE = fileURLToPath(new URL(".", import.meta.url));
const REPO = resolve(HERE, "../..");
const OUT = join(REPO, "host-go/testdata/overlaysync");
const sdk = JSON.parse(readFileSync(join(REPO, "node_modules/@bsv/sdk/package.json"), "utf8")).version as string;
if (sdk !== "2.8.6") { console.error(`the vectors are made with @bsv/sdk 2.8.6, not ${sdk}`); process.exit(1); }
mkdirSync(OUT, { recursive: true });

const sha256d = (b: Uint8Array) => createHash("sha256").update(createHash("sha256").update(b).digest()).digest();
const hex = (b: Uint8Array) => Buffer.from(b).toString("hex");
const rev = (h: string) => Buffer.from(h, "hex").reverse();
const txidOf = (s: string) => Buffer.from(sha256d(Buffer.from(s))).reverse().toString("hex");
const peerOf = (h: string) => `12D3KooW${h.toUpperCase()}peer`;

// ================================================================ the chain of the fake overlays

const BLOCKS: Record<number, string[]> = {};
for (let h = 2; h <= 13; h++) {
  const n = [2, 0, 1, 3, 5, 2, 1, 4, 2, 3, 1, 2][h - 2]!;
  BLOCKS[h] = Array.from({ length: n }, (_, i) => txidOf(`tx ${h}.${i}`));
}
const X = BLOCKS[2]![0]!, Y = BLOCKS[2]![1]!, Z = BLOCKS[4]![0]!;
const W = txidOf("w"), U = txidOf("u"), V = txidOf("v");
function bumpOf(height: number, txids: string[]): MerklePath {
  const all = BLOCKS[height]!;
  if (all.length === 1) return new MerklePath(height, [[{ offset: 0, hash: all[0], txid: true }]]);
  return new MerklePath(height, [all.map((t, i) => ({ offset: i, hash: t, ...(txids.includes(t) ? { txid: true } : {}) }))]);
}
const rootOf = (height: number) => BLOCKS[height]!.length ? bumpOf(height, BLOCKS[height]!).computeRoot(BLOCKS[height]![0]) : "77".repeat(32);
const hashOf = (height: number) => Buffer.from(sha256d(Buffer.from(`header ${height}`))).toString("hex");

/** A fake overlay's state (sync.test.ts FakeOverlay, grown: pages, extra held txids). */
class FakeOverlay {
  have: Array<{ height: number; txid: string }> = [];
  tail: string[] = [];
  /** Held by the overlay (its `holds`) beyond what it lists: e.g. W. */
  extra = new Set<string>();
  /** The chain app holds these (beyond the tail). */
  chainHolds = new Set<string>();
  /** Engine pages: at most this many blocks per `admitted` answer. */
  page = 1000;
  stuck = false;
  constructor(have: Array<[number, string]>) { this.have = have.map(([height, txid]) => ({ height, txid })); }
  holdsTx(txid: string) { return this.tail.includes(txid) || this.chainHolds.has(txid); }
  proven(txid: string, path: Uint8Array) {
    const mp = MerklePath.fromBinary(Array.from(path));
    this.tail = this.tail.filter((t) => t !== txid);
    this.have.push({ height: mp.blockHeight, txid });
  }
  span() { const hs = this.have.map((x) => x.height); return hs.length ? { genesis: Math.min(...hs), tip: Math.max(...hs) } : undefined; }
  at(h: number) { return (BLOCKS[h] ?? []).filter((t) => this.have.some((x) => x.height === h && x.txid === t)); }
  anchor(h: number): string | undefined {
    const sp = this.span();
    if (!sp || h < sp.genesis || h > sp.tip) return undefined;
    let prev = Buffer.alloc(32);
    for (let i = sp.genesis; i <= h; i++) {
      const ts = this.at(i).map(rev);
      let layer: Buffer[] = ts;
      while (layer.length > 1) { const n: Buffer[] = []; for (let j = 0; j < layer.length; j += 2) n.push(sha256d(Buffer.concat([layer[j]!, layer[j + 1] ?? layer[j]!]))); layer = n; }
      prev = sha256d(Buffer.concat([prev, rev(hashOf(i)), layer[0] ?? Buffer.alloc(32)]));
    }
    return prev.toString("hex");
  }
  tipBeat(): Uint8Array {
    const sp = this.span();
    const tailDigest = this.tail.length ? Uint8Array.from(createHash("sha256").update([...this.tail].sort().join()).digest()) : new Uint8Array(32);
    return dagCbor.encode(sp ? { tipHeight: sp.tip, tipAnchor: Uint8Array.from(Buffer.from(this.anchor(sp.tip)!, "hex")), tailDigest } : { tailDigest });
  }
  read(path: string, q: Record<string, string>): unknown {
    const sp = this.span();
    if (path === "/anchors") {
      const heights = q.heights ? q.heights.split(",").map(Number) : sp ? [sp.tip, sp.genesis] : [];
      return { topic: q.topic, ...(sp ? { genesisHeight: sp.genesis, tipHeight: sp.tip } : {}), anchors: heights.filter((h) => this.anchor(h)).map((h) => ({ height: h, anchor: this.anchor(h) })) };
    }
    if (path === "/admitted") {
      const from = Number(q.fromHeight ?? 0), to = Math.min(Number(q.toHeight ?? 1e9), sp?.tip ?? -1);
      const blocks = [];
      let next: number | null = null;
      for (let h = Math.max(from, sp?.genesis ?? 0); h <= to; h++) {
        const ts = this.at(h);
        if (!ts.length) continue;
        if (blocks.length >= this.page) { next = this.stuck ? from : h; break; }
        blocks.push({ height: h, blockHash: hashOf(h), txids: ts, bump: bumpOf(h, ts).toHex() });
      }
      return { topic: q.topic, blocks, nextHeight: next };
    }
    if (path === "/holds") return this.have.some((x) => x.txid === q.txid) || this.tail.includes(q.txid!) || this.extra.has(q.txid!) ? { txid: q.txid, via: "admitted", beef: Buffer.from(q.txid!).toString("hex") } : {};
    throw new Error(`no read ${path}`);
  }
}

/** A fake overlay's engine answering one frame (skein-overlay fn `sync`): sync.test.ts engineSync. */
function engineSync(ov: FakeOverlay, frame: Uint8Array): Uint8Array {
  let req: Record<string, unknown>;
  try { req = dagCbor.decode(frame) as Record<string, unknown>; } catch { return dagCbor.encode({ kind: "error", message: "not dag-cbor" }); }
  const topic = req.topic;
  if (topic !== "tm_t") return dagCbor.encode({ kind: "error", message: `${String(topic)} is not served here` });
  if (req.kind === "locator") {
    const loc = (req.locator ?? []) as Array<{ height: number; anchor: Uint8Array }>;
    const ours = ov.read("/anchors", { topic, heights: loc.length ? loc.map((x) => x.height).join(",") : "0" }) as { genesisHeight?: number; tipHeight?: number; anchors: Array<{ height: number; anchor: string }> };
    const mine = new Map(ours.anchors.map((x) => [x.height, x.anchor]));
    let agreed: number | undefined;
    for (const x of loc) if (mine.get(x.height) === Buffer.from(x.anchor).toString("hex") && (agreed === undefined || x.height > agreed)) agreed = x.height;
    return dagCbor.encode({ kind: "locator", topic, ...(ours.genesisHeight !== undefined ? { genesisHeight: ours.genesisHeight, tipHeight: ours.tipHeight } : {}), ...(agreed !== undefined ? { agreedHeight: agreed } : {}) });
  }
  if (req.kind === "admitted") {
    const a = ov.read("/admitted", { topic, fromHeight: String(req.fromHeight), toHeight: String(req.toHeight) }) as { blocks: unknown[]; nextHeight: number | null };
    return dagCbor.encode({ kind: "admitted", topic, blocks: a.blocks, nextHeight: a.nextHeight });
  }
  if (req.kind === "tail") return dagCbor.encode({ kind: "tail", topic, txids: ov.tail });
  if (req.kind === "tx") {
    const h = ov.read("/holds", { txid: String(req.txid) }) as { beef?: string };
    return dagCbor.encode({ kind: "tx", txid: req.txid, ...(h.beef ? { beef: Uint8Array.from(Buffer.from(h.beef, "hex")) } : {}) });
  }
  return dagCbor.encode({ kind: "error", message: `no request ${String(req.kind)}` });
}

// ================================================================ the recording world

type Ev = Record<string, unknown>;
type Step = Record<string, unknown>;
interface WorldOpts {
  /** A peer whose admitted lists carry a BUMP reaching another root. */
  lie?: string;
  refuse?: (txid: string, peer: string) => (InboundAnswer & { code?: string }) | undefined;
  /** A peer whose requests fail (an ordinary error), per frame kind or all. */
  fail?: Record<string, string | ((kind: string) => string | undefined)>;
  /** A peer that answers a frame with something else (raw dag-cbor values). */
  answerWith?: (peer: string, req: Record<string, unknown>) => unknown;
  /** Heights the puller holds no header for. */
  noHeader?: number[];
  /** local reads that fail: fn → message. */
  localFails?: (fn: string, q: Record<string, string>) => string | undefined;
  /** proof() fails with this message. */
  proofFails?: string;
  /** The handles whose overlay beacons on tm_t-live (default: all). */
  overlays?: string[];
  range?: number;
  /** Gated calls: a predicate over the event → the gate's name. */
  gate?: (ev: Ev) => string | undefined;
}

const sortQ = (q: Record<string, string>) => Object.fromEntries(Object.entries(q).sort(([a], [b]) => a < b ? -1 : a > b ? 1 : 0));
const jsonOf = (v: unknown): unknown => v === undefined ? { undefined: true } : v;

function world(name: string, overlays: Record<string, FakeOverlay>, o: WorldOpts = {}) {
  const trace: Ev[] = [];
  const steps: Step[] = [];
  const syncs: Record<string, OverlaySync> = {};
  const beats: Record<string, LiveBeat[]> = {};
  const byPeer = (p: string) => Object.keys(overlays).find((h) => peerOf(h) === p);
  const gates = new Map<string, { pending: boolean; release: () => void; released: Promise<void> }>();
  const gateFor = (g: string) => {
    let x = gates.get(g);
    if (!x) { let release!: () => void; const released = new Promise<void>((r) => { release = r; }); x = { pending: false, release, released }; gates.set(g, x); }
    return x;
  };
  const rec = async <T>(ev: Ev, f: () => Promise<T> | T, out: (v: T) => Ev): Promise<T> => {
    trace.push(ev);
    const g = o.gate?.(ev);
    if (g) { ev.gate = g; const x = gateFor(g); x.pending = true; await x.released; }
    try { const v = await f(); Object.assign(ev, out(v)); return v; } catch (e) { ev.error = (e as Error).message; throw e; }
  };
  const overlayHandles = o.overlays ?? Object.keys(overlays);
  for (const h of Object.keys(overlays)) {
    const ov = overlays[h]!;
    syncs[h] = new OverlaySync({
      overlayOf: (hh, t) => t === "tm_t-live" && overlayHandles.includes(hh) ? "overlay" : undefined,
      local: (hh, app, fn, q) => rec({ call: "local", handle: hh, app, fn, query: sortQ(q) }, () => {
        const m = o.localFails?.(fn, q);
        if (m) throw new Error(m);
        // overlayRead: the JSON body, JSON.parse'd (the Go side gets the text).
        return JSON.parse(JSON.stringify(ov.read(`/${fn}`, q)));
      }, (v) => ({ json: JSON.stringify(v) })),
      holdsTx: (hh, t) => rec({ call: "holdsTx", handle: hh, txid: jsonOf(t) }, () => ov.holdsTx(t), (v) => ({ result: v })),
      proof: (hh, t, path) => rec({ call: "proof", handle: hh, txid: t, path: hex(path) }, () => { if (o.proofFails) throw new Error(o.proofFails); ov.proven(t, path); }, () => ({})),
      submit: (hh, app, beef) => rec({ call: "submit", handle: hh, app, beef: hex(beef) }, (): InboundAnswer & { code?: string } => {
        const txid = Buffer.from(beef).toString("utf8");
        const r = o.refuse?.(txid, "");
        if (r) return r;
        const height = Number(Object.keys(BLOCKS).find((k) => BLOCKS[Number(k)]!.includes(txid)) ?? 0);
        if (height) ov.have.push({ height, txid }); else if (!ov.tail.includes(txid)) ov.tail.push(txid);
        return { verdict: "accept" };
      }, (v) => ({ verdict: v.verdict, reason: v.reason ?? "", code: v.code ?? "" })),
      header: (hh, height) => rec({ call: "header", handle: hh, height: jsonOf(height) }, () => BLOCKS[height] && !(o.noHeader ?? []).includes(height) ? { hash: hashOf(height), root: rootOf(height) } : undefined, (v) => ({ result: v ?? null })),
      request: (hh, p, app, topic, body) => rec({ call: "request", handle: hh, peer: p, app, topic, frame: hex(body) }, () => {
        const req = dagCbor.decode(body) as Record<string, unknown>;
        const f = o.fail?.[p];
        const m = typeof f === "function" ? f(String(req.kind)) : f;
        if (m) throw new Error(m);
        const special = o.answerWith?.(p, req);
        if (special !== undefined) return special instanceof Uint8Array ? special : dagCbor.encode(special);
        const other = byPeer(p);
        if (!other) throw new Error(`${p}: no such peer`);
        const answer = engineSync(overlays[other]!, body);
        if (o.lie === other) {
          const a = dagCbor.decode(answer) as { kind: string; blocks?: Array<{ bump: string; txids: string[]; height: number }> };
          if (a.kind === "admitted") for (const b of a.blocks ?? []) b.bump = new MerklePath(b.height, [[{ offset: 0, hash: b.txids[0], txid: true }, { offset: 1, hash: W }]]).toHex();
          return dagCbor.encode(a);
        }
        return answer;
      }, (v) => ({ answer: hex(v) })),
      beats: (hh, t) => { const l = beats[`${hh} ${t}`] ?? []; trace.push({ call: "beats", handle: hh, topic: t, result: l.map((b) => ({ from: b.from, body: hex(b.body) })) }); return l; },
      ownBeat: (hh, t) => { const b = t === "tm_t-live" ? ov.tipBeat() : undefined; trace.push({ call: "ownBeat", handle: hh, topic: t, result: b ? hex(b) : null }); return b; },
      self: (hh) => peerOf(hh),
      log: (source, line) => { trace.push({ call: "log", source, line }); },
      ...(o.range ? { rangeHeights: o.range } : {}),
    });
  }
  const setBeat = (to: string, from: string, body: Uint8Array, topic = "tm_t-live") => {
    const k = `${to} ${topic}`;
    const b: LiveBeat = { sender: from, at: 0, body, from: peerOf(from) };
    beats[k] = [...(beats[k] ?? []).filter((x) => x.from !== b.from), b];
    return b;
  };
  const drain = async () => { for (let i = 0; i < 8; i++) await new Promise((r) => setImmediate(r)); };
  const w = {
    syncs, overlays,
    /** A beat from `from` kept at `to`, handed to sync. */
    beat: (to: string, from: string, body = overlays[from]!.tipBeat(), topic = "tm_t-live") => {
      const b = setBeat(to, from, body, topic);
      steps.push({ op: "beat", handle: to, topic, from: b.from, body: hex(body) });
      syncs[to]!.beat(to, topic, b);
    },
    /** A beat kept at `to` (the liveness set) without the hook (a peer seen before). */
    keep: (to: string, from: string, body = overlays[from]!.tipBeat(), topic = "tm_t-live") => {
      const b = setBeat(to, from, body, topic);
      steps.push({ op: "keep", handle: to, topic, from: b.from, body: hex(body) });
    },
    admit: (to: string, txid: string, from: string, app = "overlay", topic = "tm_t") => {
      steps.push({ op: "admit", handle: to, app, topic, txid, from: peerOf(from) });
      syncs[to]!.admit(to, app, topic, txid, peerOf(from));
    },
    reconnect: (to: string, from: string, app = "overlay", topic = "tm_t") => {
      steps.push({ op: "reconnect", handle: to, app, topic, peer: peerOf(from) });
      syncs[to]!.reconnect(to, app, topic, peerOf(from));
    },
    stop: (h: string) => { steps.push({ op: "stop", handle: h }); syncs[h]!.stop(); },
    idle: async (h: string) => { steps.push({ op: "idle", handle: h }); await syncs[h]!.idle(); },
    settle: async () => { steps.push({ op: "settle" }); await drain(); },
    awaitGate: async (g: string) => {
      steps.push({ op: "await", gate: g });
      for (let i = 0; i < 1000 && !gates.get(g)?.pending; i++) await new Promise((r) => setImmediate(r));
      if (!gates.get(g)?.pending) throw new Error(`${name}: gate ${g} never reached`);
    },
    release: (g: string) => { steps.push({ op: "release", gate: g }); gateFor(g).release(); },
    done: () => {
      const handles = Object.fromEntries(Object.keys(overlays).map((h) => [h, { self: peerOf(h), overlay: overlayHandles.includes(h) }]));
      scenarios.push({ name, range: o.range ?? 0, handles, steps, trace });
    },
  };
  return w;
}

const scenarios: Array<Record<string, unknown>> = [];

// ---------------------------------------------------------------- the scenarios

{ // a beat whose tip anchor is ours starts nothing; one that is not: the locator, then only what is lacking
  const a = new FakeOverlay([[2, X]]);
  const b = new FakeOverlay([[2, X], [2, Y], [4, Z]]);
  const w = world("beat: pull what is lacking, in height order", { a, b });
  w.beat("b", "a");
  await w.idle("b");
  w.beat("a", "b");
  await w.idle("a");
  w.beat("a", "b");
  await w.idle("a");
  w.done();
}
{ // a new instance from genesis: an empty locator, the whole range; several blocks per page and pages
  const c = new FakeOverlay([]);
  const b = new FakeOverlay(Object.entries(BLOCKS).flatMap(([h, ts]) => ts.map((t) => [Number(h), t] as [number, string])));
  b.page = 2;
  const w = world("beat: from genesis, paged", { c, b });
  w.beat("c", "b");
  await w.idle("c");
  w.done();
}
{ // ranges spread round-robin across the peers whose last beat names the same tip
  const all = Object.entries(BLOCKS).flatMap(([h, ts]) => ts.map((t) => [Number(h), t] as [number, string]));
  const a = new FakeOverlay([]);
  const b = new FakeOverlay(all), c = new FakeOverlay(all), d = new FakeOverlay(all), e = new FakeOverlay(all.filter(([h]) => h < 13));
  const w = world("beat: ranges spread over the agreeing peers", { a, b, c, d, e }, { range: 3 });
  w.keep("a", "c");
  w.keep("a", "e"); // another tip: not agreeing
  w.keep("a", "d");
  w.beat("a", "b");
  await w.idle("a");
  w.done();
}
{ // a lying peer among the agreeing ones: its range fails the check, it is dropped, the others are taken
  const all = Object.entries(BLOCKS).flatMap(([h, ts]) => ts.map((t) => [Number(h), t] as [number, string]));
  const a = new FakeOverlay([]);
  const b = new FakeOverlay(all), c = new FakeOverlay(all);
  const w = world("beat: a liar among the agreeing peers is dropped", { a, b, c }, { range: 4, lie: "c" });
  w.keep("a", "c");
  w.beat("a", "b");
  await w.idle("a");
  w.beat("a", "c", dagCbor.encode({ tipHeight: 99, tipAnchor: new Uint8Array(32), tailDigest: new Uint8Array(32) }));
  await w.idle("a");
  w.reconnect("a", "c");
  await w.idle("a");
  w.beat("a", "b", dagCbor.encode({ tipHeight: 13, tipAnchor: Uint8Array.from(Buffer.from(b.anchor(13)!, "hex")), tailDigest: new Uint8Array(31) }));
  await w.idle("a");
  w.done();
}
{ // a list whose BUMP does not reach our header drops the peer before any transaction is fetched
  const a = new FakeOverlay([]);
  const liar = new FakeOverlay([[2, X], [2, Y]]);
  const w = world("beat: a lying list drops the peer", { a, liar }, { lie: "liar" });
  w.beat("a", "liar");
  await w.idle("a");
  w.beat("a", "liar", dagCbor.encode({ tailDigest: new Uint8Array(3) }));
  await w.idle("a");
  w.done();
}
{ // a height we hold no header for ends the range; the next changed beat resumes it
  const all = Object.entries(BLOCKS).flatMap(([h, ts]) => ts.map((t) => [Number(h), t] as [number, string]));
  const a = new FakeOverlay([]);
  const b = new FakeOverlay(all);
  const w = world("beat: no header of ours yet", { a, b }, { range: 5, noHeader: [6] });
  w.beat("a", "b");
  await w.idle("a");
  w.done();
}
{ // announce, then fetch: unless held; a failure → the next announcer; exhausted → waits; a new admit adds a peer
  const a = new FakeOverlay([]), b = new FakeOverlay([]), c = new FakeOverlay([]);
  c.extra.add(W);
  const w = world("announce: fetch, next peer, exhausted, a new admit", { a, b, c });
  w.admit("a", W, "b");
  await w.idle("a");
  w.admit("a", W, "b");
  await w.idle("a");
  w.admit("a", W, "c");
  await w.idle("a");
  w.admit("a", W, "b");
  await w.idle("a");
  w.admit("a", txidOf("own"), "a");
  await w.idle("a");
  w.done();
}
{ // two announcers back to back, the first fails: the next, one fetch at a time
  const d = new FakeOverlay([]), c = new FakeOverlay([]), b = new FakeOverlay([]);
  b.tail = [V];
  const w = world("announce: two announcers, the first lacks it", { d, c, b });
  w.admit("d", V, "c");
  w.admit("d", V, "b");
  await w.idle("d");
  w.done();
}
{ // F1: refused ERR_JUDGED is taken; another refusal moves to the next peer and the set waits
  const a = new FakeOverlay([]), b = new FakeOverlay([]), c = new FakeOverlay([]);
  b.extra.add(W); c.extra.add(W);
  const w = world("announce: ERR_JUDGED is taken", { a, b, c }, { refuse: () => ({ verdict: "reject", code: "ERR_JUDGED", reason: "Judged: …" }) });
  w.admit("a", W, "b");
  w.admit("a", W, "c");
  await w.idle("a");
  w.done();
  const d = new FakeOverlay([]);
  const w2 = world("announce: another refusal, the next peer", { d, b, c }, { refuse: () => ({ verdict: "reject", code: "ERR_SPENT", reason: "InputSpent: …" }) });
  w2.admit("d", W, "b");
  w2.admit("d", W, "c");
  await w2.idle("d");
  const w3 = world("announce: a refusal with no reason", { d: new FakeOverlay([]), b }, { refuse: () => ({ verdict: "ignore" }) });
  w3.admit("d", W, "b");
  await w3.idle("d");
  w3.done();
  w2.done();
}
{ // ordinary errors: a request that fails, an error frame, another kind, no beef, a failing holds read
  const a = new FakeOverlay([]), b = new FakeOverlay([]), c = new FakeOverlay([]), d = new FakeOverlay([]), e = new FakeOverlay([]);
  for (const x of [b, c, d, e]) x.extra.add(W);
  const w = world("announce: ordinary errors move to the next peer", { a, b, c, d, e }, {
    fail: { [peerOf("b")]: "12D3KooWBpeer: /overlay/syncFrame: 503 busy" },
    answerWith: (p, req) => p === peerOf("c") ? { kind: "error", message: "no such topic" } : p === peerOf("d") ? { kind: "tail", topic: req.topic, txids: [] } : p === peerOf("e") && req.kind === "tx" ? { kind: "tx", txid: req.txid } : undefined,
  });
  w.admit("a", W, "b"); w.admit("a", W, "c"); w.admit("a", W, "d"); w.admit("a", W, "e");
  await w.idle("a");
  w.done();
  const w2 = world("announce: odd answers", { a: new FakeOverlay([]), b, c, d }, {
    answerWith: (p, req) => p === peerOf("b") ? { kind: "error" } : p === peerOf("c") ? 7 : p === peerOf("d") && req.kind === "tx" ? { kind: "tx", beef: "not bytes" } : undefined,
  });
  w2.admit("a", W, "b"); w2.admit("a", W, "c"); w2.admit("a", W, "d");
  await w2.idle("a");
  w2.done();
  const w3 = world("announce: our holds read fails", { a: new FakeOverlay([]), b }, { localFails: (fn) => fn === "holds" ? "overlay.holds: 500 boom" : undefined });
  w3.admit("a", W, "b");
  await w3.idle("a");
  w3.done();
  const w4 = world("announce: no overlay beats on the topic here", { a: new FakeOverlay([]), b }, { overlays: ["b"] });
  w4.admit("a", W, "b");
  await w4.idle("a");
  w4.done();
}
{ // the tail: mined side ours, tail digest not: the tail asked, what we lack fetched, parents first
  const a = new FakeOverlay([[2, X], [2, Y], [4, Z]]);
  const b = new FakeOverlay([[2, X], [2, Y], [4, Z]]);
  const P = txidOf("parent"), C = txidOf("child");
  b.tail = [U, P, C, V];
  a.tail = [U];
  const w = world("tail: what we lack, in its order", { a, b });
  w.beat("a", "b");
  await w.idle("a");
  w.beat("a", "b");
  await w.idle("a");
  w.done();
  const c = new FakeOverlay([]), e = new FakeOverlay([]);
  e.tail = [U, "nothex", U.toUpperCase()];
  const w2 = world("tail: nothing mined on either side", { c, e });
  w2.beat("c", "e");
  await w2.idle("c");
  w2.done();
  const f = new FakeOverlay([]), g = new FakeOverlay([[2, X]]);
  g.tail = [V];
  const w3 = world("tail: the pull first, then the tail", { f, g });
  w3.beat("f", "g");
  await w3.idle("f");
  w3.done();
}
{ // one reconcile per (topic, peer) at a time; a changed beat; a start asks at once
  const a = new FakeOverlay([]);
  const b = new FakeOverlay([[2, X], [2, Y], [4, Z]]);
  const w = world("reconcile: one at a time, a changed beat, a start", { a, b });
  w.beat("a", "b");
  w.beat("a", "b");
  await w.idle("a");
  b.tail = [W]; b.extra.add(W);
  w.beat("a", "b");
  await w.idle("a");
  w.done();
  const c = new FakeOverlay([]);
  const w2 = world("reconcile: a start without a beat", { c, b });
  w2.reconnect("c", "b");
  await w2.idle("c");
  w2.reconnect("c", "c");
  await w2.idle("c");
  w2.done();
  // a beat that changes while the reconcile runs: the latest reconciled at its end
  const d = new FakeOverlay([]);
  const e = new FakeOverlay([[2, X], [2, Y]]);
  const w3 = world("reconcile: the latest beat at its end", { d, e }, { gate: (ev) => ev.call === "request" && String((dagCbor.decode(Buffer.from(ev.frame as string, "hex")) as { kind: string }).kind) === "admitted" && !(w3gated++) ? "g1" : undefined });
  let w3gated = 0;
  w3.beat("d", "e");
  await w3.awaitGate("g1");
  e.have.push({ height: 4, txid: Z });
  w3.beat("d", "e");
  await w3.settle();
  w3.release("g1");
  await w3.idle("d");
  w3.done();
}
{ // skein 0.6.0 (D3): a held unmined transaction gets one proof cut from the block's BUMP, no fetch
  const a = new FakeOverlay([[2, X]]);
  a.tail = [Y];
  const b = new FakeOverlay([[2, X], [2, Y], [5, BLOCKS[5]![1]!], [5, BLOCKS[5]![2]!], [6, BLOCKS[6]![4]!], [6, BLOCKS[6]![0]!]]);
  a.chainHolds.add(BLOCKS[5]![2]!); a.chainHolds.add(BLOCKS[6]![4]!);
  const w = world("pull: a held transaction gets a proof", { a, b });
  w.beat("a", "b");
  await w.idle("a");
  w.done();
  const c = new FakeOverlay([]);
  c.chainHolds.add(X);
  const w2 = world("pull: a proof refused is logged", { c, b }, { proofFails: "proof: the chain app refused it" });
  w2.beat("c", "b");
  await w2.idle("c");
  w2.done();
}
{ // skein 0.6.0 (D4): the pull goes through the announced entry — a txid being fetched is not fetched again
  const a = new FakeOverlay([]);
  const b = new FakeOverlay([[2, X], [2, Y]]);
  const w = world("pull: through the announced entry", { a, b }, { gate: (ev) => ev.call === "request" && ev.peer === peerOf("b") && (dagCbor.decode(Buffer.from(ev.frame as string, "hex")) as { txid?: string }).txid === X && !(gated++) ? "g1" : undefined });
  let gated = 0;
  w.admit("a", X, "b");
  await w.awaitGate("g1");
  w.beat("a", "b");
  await w.settle();
  w.release("g1");
  await w.idle("a");
  w.done();
}
{ // errors in the reconcile: the locator refused, nextHeight not advancing, a range's request failing, our anchors failing
  const all = Object.entries(BLOCKS).flatMap(([h, ts]) => ts.map((t) => [Number(h), t] as [number, string]));
  const a = new FakeOverlay([]);
  const b = new FakeOverlay(all), c = new FakeOverlay(all);
  c.page = 1; c.stuck = true;
  const w = world("reconcile: errors are lines, never fatal", { a, b, c }, { range: 4, fail: { [peerOf("b")]: (k) => k === "admitted" ? "the node stopped" : undefined } });
  w.keep("a", "b");
  w.beat("a", "c");
  await w.idle("a");
  w.done();
  const w2 = world("reconcile: the locator refused", { a: new FakeOverlay([]), b }, { answerWith: (p, req) => req.kind === "locator" ? { kind: "error", message: "no anchors yet" } : undefined });
  w2.reconnect("a", "b");
  await w2.idle("a");
  w2.done();
  const w3 = world("reconcile: our anchors fail", { a: new FakeOverlay([]), b }, { localFails: (fn) => fn === "anchors" ? "overlay.anchors: 404 not found" : undefined });
  w3.beat("a", "b");
  await w3.idle("a");
  w3.done();
  const w4 = world("reconcile: odd beats and locators", { a: new FakeOverlay([[2, X]]), b }, {
    answerWith: (p, req) => req.kind === "locator" ? { kind: "locator", topic: req.topic, genesisHeight: 2 } : undefined,
  });
  w4.beat("a", "b", new Uint8Array([0xff]));
  await w4.idle("a");
  w4.beat("a", "b", dagCbor.encode(null));
  await w4.idle("a");
  w4.beat("a", "b", dagCbor.encode(0));
  await w4.idle("a");
  w4.beat("a", "b", dagCbor.encode([1, 2]));
  await w4.idle("a");
  w4.beat("a", "b", dagCbor.encode({ tipHeight: 2, tipAnchor: "not bytes", tailDigest: new Uint8Array(32) }));
  await w4.idle("a");
  w4.beat("a", "b", dagCbor.encode({ tipHeight: 4, tipAnchor: new Uint8Array(32) }));
  await w4.idle("a");
  w4.beat("a", "b", new Uint8Array(0), "tm_t");
  await w4.idle("a");
  w4.beat("a", "b", dagCbor.encode({ tailDigest: new Uint8Array(32) }), "tm_other-live");
  await w4.idle("a");
  w4.reconnect("a", "b");
  await w4.idle("a");
  w4.done();
  const w5 = world("reconcile: odd admitted lists", { a: new FakeOverlay([]), b }, {
    answerWith: (p, req) => req.kind === "locator" ? { kind: "locator", topic: req.topic, genesisHeight: 2, tipHeight: 9 } : req.kind === "admitted" ? {
      kind: "admitted", topic: req.topic, nextHeight: null, blocks: req.fromHeight === 2 ? [
        { height: 2, blockHash: hashOf(2), txids: [X, Y], bump: bumpOf(2, [X]).toHex() },
        { height: 3, blockHash: hashOf(3), txids: [], bump: "00" },
      ] : req.fromHeight === 4 ? [{ height: 4, blockHash: hashOf(4), txids: [Z], bump: "" }]
        : req.fromHeight === 6 ? [{ height: 6, blockHash: hashOf(6), txids: [BLOCKS[6]![0]], bump: "zz" }]
        : [{ height: 8, blockHash: hashOf(8), txids: [BLOCKS[8]![0], W], bump: bumpOf(8, [BLOCKS[8]![0]!]).toHex() }],
    } : undefined,
    range: 2,
  });
  w5.keep("a", "b");
  w5.reconnect("a", "b");
  await w5.idle("a");
  w5.done();
  const w6 = world("reconcile: a BUMP at another height, a list naming a txid not in it", { a: new FakeOverlay([]), b }, {
    answerWith: (p, req) => req.kind === "locator" ? { kind: "locator", topic: req.topic, genesisHeight: 4, tipHeight: 5 } : req.kind === "admitted" ? {
      kind: "admitted", topic: req.topic, nextHeight: null, blocks: req.fromHeight === 4 ? [{ height: 4, blockHash: hashOf(4), txids: [Z], bump: bumpOf(2, [X]).toHex() }] : [{ height: 5, blockHash: hashOf(5), txids: [BLOCKS[5]![0], W], bump: bumpOf(5, [BLOCKS[5]![0]!]).toHex() }],
    } : undefined,
    range: 1,
  });
  w6.reconnect("a", "b");
  await w6.idle("a");
  w6.done();
}
{ // stopped: nothing starts
  const a = new FakeOverlay([]), b = new FakeOverlay([[2, X]]);
  b.extra.add(W);
  const w = world("stop: nothing starts after", { a, b });
  w.stop("a");
  w.admit("a", W, "b");
  w.beat("a", "b");
  w.reconnect("a", "b");
  await w.idle("a");
  w.done();
}

// build-syncfix (2026-12-01): a path that cannot be cut, and a peer's numbers bounded by our own headers.
{ // a block that checked, one txid whose path cannot be cut (a number: @bsv/sdk's computeRoot takes it as any leaf): skipped with a line, the rest go on
  const a = new FakeOverlay([]);
  const b = new FakeOverlay(Object.entries(BLOCKS).filter(([h]) => Number(h) <= 6).flatMap(([h, ts]) => ts.map((t) => [Number(h), t] as [number, string])));
  a.chainHolds.add(7 as unknown as string); a.chainHolds.add(BLOCKS[5]![2]!); a.chainHolds.add(BLOCKS[6]![0]!);
  const w = world("pull: a path that cannot be cut is skipped, the rest go on", { a, b }, {
    answerWith: (p, req) => req.kind === "admitted" && p === peerOf("b") ? {
      kind: "admitted", topic: req.topic, nextHeight: null, blocks: [5, 6].map((h) => ({ height: h, blockHash: hashOf(h), txids: h === 5 ? [BLOCKS[5]![0], 7, BLOCKS[5]![2]] : BLOCKS[h], bump: bumpOf(h, BLOCKS[h]!).toHex() })),
    } : req.kind === "locator" ? { kind: "locator", topic: req.topic, genesisHeight: 5, tipHeight: 6 } : undefined,
  });
  w.reconnect("a", "b");
  await w.idle("a");
  w.done();
}
{ // a claimed tip: 2^53-1 (no height: a bad answer), 4294967295 (bounded by our header tip, 13), our tip below its genesis
  const all = Object.entries(BLOCKS).flatMap(([h, ts]) => ts.map((t) => [Number(h), t] as [number, string]));
  for (const [name, locator, range] of [
    ["bound: a claimed tip of 2^53-1 is a bad answer", { genesisHeight: 2, tipHeight: 2 ** 53 - 1 }, 0],
    ["bound: a claimed tip of 4294967295 pulls up to our header tip", { genesisHeight: 2, tipHeight: 4294967295 }, 3],
    ["bound: our header tip below its genesis asks nothing", { genesisHeight: 20, tipHeight: 4294967295 }, 0],
    ["bound: odd locator numbers are bad answers", undefined, 0],
  ] as const) {
    const odd = [{ genesisHeight: 2.5, tipHeight: 13 }, { genesisHeight: -1, tipHeight: 13 }, { genesisHeight: 2, tipHeight: 1e300 }, { genesisHeight: 2, tipHeight: 13, agreedHeight: 0.5 }, { genesisHeight: 2, tipHeight: 13, agreedHeight: 14 }];
    let n = 0;
    const w = world(name, { a: new FakeOverlay([]), b: new FakeOverlay(all) }, {
      answerWith: (_p, req) => req.kind === "locator" ? { kind: "locator", topic: req.topic, ...(locator ?? odd[n++]) } : undefined,
      ...(range ? { range } : {}),
    });
    for (let i = 0; i < (locator ? 1 : odd.length); i++) { w.reconnect("a", "b"); await w.idle("a"); }
    w.done();
  }
  const w = world("bound: a nextHeight that is not a height ends the range", { a: new FakeOverlay([]), b: new FakeOverlay(all) }, {
    answerWith: (_p, req) => req.kind === "admitted" ? { kind: "admitted", topic: req.topic, blocks: [], nextHeight: (req.fromHeight as number) + 0.5 } : undefined,
  });
  w.reconnect("a", "b");
  await w.idle("a");
  w.done();
}

writeFileSync(join(OUT, "flows.json"), JSON.stringify(scenarios, null, 1) + "\n");
console.log(`flows.json: ${scenarios.length} scenarios, ${scenarios.reduce((n, s) => n + (s.trace as unknown[]).length, 0)} calls`);

// ================================================================ merkle.json

const merkle: Array<Record<string, unknown>> = [];
function mpCase(h: string, txids: string[] = []) {
  const c: Record<string, unknown> = { hex: h };
  let mp: MerklePath;
  try { mp = MerklePath.fromHex(h); } catch (e) { c.error = (e as Error).message; merkle.push(c); return; }
  c.blockHeight = mp.blockHeight;
  c.binary = mp.toHex();
  const leaves = [...new Set([...mp.path[0]!.filter((l) => l.hash).map((l) => l.hash!), ...txids])];
  c.roots = leaves.map((t) => { try { return { txid: t, root: mp.computeRoot(t) }; } catch (e) { return { txid: t, error: (e as Error).message }; } });
  try { c.root = mp.computeRoot(); } catch (e) { c.rootError = (e as Error).message; }
  c.extracts = leaves.map((t) => { try { return { txid: t, hex: mp.extract([t]).toHex() }; } catch (e) { return { txid: t, error: (e as Error).message }; } });
  // build-syncfix: sync's own cut (extract, the duplicate of an odd level-0-only BUMP's last leaf written in first)
  c.cuts = leaves.map((t) => { try { return { txid: t, hex: cutPath(mp, t).toHex() }; } catch (e) { return { txid: t, error: (e as Error).message }; } });
  merkle.push(c);
}
let seed = 0x5eed;
const rnd = (n: number) => { seed = (seed * 1103515245 + 12345) & 0x7fffffff; return seed % n; };
const full: string[] = [];
for (let n = 1; n <= 13; n++) {
  const ts = Array.from({ length: n }, (_, i) => txidOf(`m ${n}.${i}`));
  const height = 100 + n * 37;
  const flagged = (pick: (i: number) => boolean) => n === 1
    ? new MerklePath(height, [[{ offset: 0, hash: ts[0], txid: true }]])
    : new MerklePath(height, [ts.map((t, i) => ({ offset: i, hash: t, ...(pick(i) ? { txid: true } : {}) }))]);
  for (const mp of [flagged(() => true), flagged((i) => i % 3 === 1), flagged(() => false)]) { full.push(mp.toHex()); mpCase(mp.toHex(), [txidOf("absent")]); }
  // compound, trimmed (multi-level) paths: one txid, two txids combined
  const all = flagged(() => true);
  // (@bsv/sdk 2.8.6 refuses to cut the last txid of an odd level: "Missing hash for index …" — kept by mpCase's extracts)
  for (let i = 0; i < n; i++) {
    try { const one = all.extract([ts[i]!]); mpCase(one.toHex(), [ts[(i + 1) % n]!]); } catch { /* in mpCase's extracts */ }
    if (n > 2 && i + 2 < n) { try { const two = all.extract([ts[i]!, ts[i + 2]!]); mpCase(two.toHex()); full.push(two.toHex()); } catch { /* idem */ } }
  }
}
// malformed by hand
const fh = full[20]!;
for (const h of ["", "0", "zz", fh.slice(0, -1), fh.toUpperCase(), "0100", "0137", "01" + "37".repeat(1),
  "fd0500" + fh.slice(2), "fe05000000" + fh.slice(2), "ff0500000000000000" + fh.slice(2), "ff" + "ff".repeat(8) + fh.slice(2),
  "0a01" + "02" + "00" + "02" + "11".repeat(32) + "00" + "02" + "22".repeat(32),      // a duplicate offset
  "0a02" + "02" + "00" + "02" + "11".repeat(32) + "01" + "00" + "22".repeat(32) + "01" + "05" + "00" + "33".repeat(32), // an illegal offset
  "0a02" + "02" + "00" + "02" + "11".repeat(32) + "01" + "00" + "22".repeat(32) + "01" + "01" + "00" + "33".repeat(32), // a legal one
  "0a01" + "02" + "00" + "02" + "11".repeat(32) + "01" + "01",                        // a duplicate marker
  "0a01" + "01" + "00" + "01",                                                         // only a duplicate at level 0
  "0a02" + "00" + "00",                                                                // an empty level 0
  "0a" + "37" + "01" + "00" + "02" + "11".repeat(32) + "00".repeat(54),                 // 55 levels
  "0a" + "36" + "01" + "00" + "02" + "11".repeat(32) + "00".repeat(53),                 // 54 levels
  "0a02" + "02" + "00" + "02" + "11".repeat(32) + "01" + "00" + "22".repeat(32) + "01" + "01" + "03" + "33".repeat(32), // both flags at level 1
]) mpCase(h, [txidOf("absent")]);
// every prefix of a few, and seeded mutations
for (const h of [full[3]!, full[25]!, full[40]!]) for (let i = 0; i < h.length; i += 2) mpCase(h.slice(0, i));
for (let k = 0; k < 400; k++) {
  const h = full[rnd(full.length)]!;
  const b = Buffer.from(h, "hex");
  const pos = rnd(b.length);
  b[pos] = rnd(3) === 0 ? b[pos]! ^ 1 : rnd(256);
  mpCase(b.toString("hex"));
}
// build-syncfix: blocks of 14..17 level-0-only, and every one-leaf multi-level path (ARC's and the chain
// module's shape: each missing right sibling a duplicate) of blocks of 1..17.
for (let n = 1; n <= 17; n++) {
  const ts = Array.from({ length: n }, (_, i) => txidOf(`c ${n}.${i}`));
  const height = 2000 + n;
  if (n >= 14) mpCase(new MerklePath(height, [ts.map((t, i) => ({ offset: i, hash: t, txid: true }))]).toHex());
  let lv: Buffer[] = ts.map(rev);
  const levels: Buffer[][] = [lv];
  while (lv.length > 1) { const nx: Buffer[] = []; for (let j = 0; j < lv.length; j += 2) nx.push(sha256d(Buffer.concat([lv[j]!, lv[j + 1] ?? lv[j]!]))); levels.push(lv = nx); }
  for (let i = 0; i < n && n > 1; i++) {
    const path = [];
    for (let k = 0; k < levels.length - 1; k++) {
      const so = (i >> k) ^ 1;
      const level: Array<{ offset: number; hash?: string; txid?: boolean; duplicate?: boolean }> = k === 0 ? [{ offset: i, hash: ts[i], txid: true }] : [];
      level.push(so < levels[k]!.length ? { offset: so, hash: Buffer.from(levels[k]![so]!).reverse().toString("hex") } : { offset: so, duplicate: true });
      path.push(level.sort((x, y) => x.offset - y.offset));
    }
    mpCase(new MerklePath(height, path).toHex());
  }
}
writeFileSync(join(OUT, "merkle.json"), JSON.stringify(merkle) + "\n");
console.log(`merkle.json: ${merkle.length} cases`);

// ================================================================ chain.json

type ChainCase = { home: string; set: string; headers: Array<{ height: number; result: { hash: string; root: string } | null }>; holds: Array<{ txid: string; result: boolean }> };
const chain: ChainCase[] = [];
const STORE = join(REPO, "host-go/testdata/store");
for (const home of readdirSync(STORE).sort()) {
  const dir = join(STORE, home);
  let db = join(dir, "store.sqlite");
  let tmp: string | undefined;
  if (!existsSync(db) && existsSync(`${db}.gz`)) {
    tmp = mkdtempSync(join(tmpdir(), "skein-sync-vectors-"));
    db = join(tmp, "store.sqlite");
    writeFileSync(db, gunzipSync(readFileSync(`${join(dir, "store.sqlite")}.gz`)));
  }
  if (!existsSync(db)) continue;
  try {
    const h = new DatabaseSync(db, { readOnly: true });
    const sets = (h.prepare(`SELECT "set" FROM pointers WHERE name = 'state' ORDER BY "set"`).all() as Array<{ set: string }>).map((r) => r.set);
    h.close();
    for (const set of sets) {
      const st = openSqliteSetStore(db, set);
      try {
        // Every key of the chain state's maps `headers` and `txs` (walked here), and keys around them.
        const keys = async (map: string): Promise<Uint8Array[]> => {
          const tree = await headTree(st, "chain/state");
          if (!tree) return [];
          const v = await st.get(tree).catch(() => undefined) as { kind?: string; maps?: Record<string, unknown> } | undefined;
          const out: Uint8Array[] = [];
          const walk = async (node: unknown): Promise<void> => {
            if (!node) return;
            const [left, es] = dagCbor.decode(await st.bytes(node as never)) as [unknown, Array<[Uint8Array, unknown, unknown]>];
            await walk(left);
            for (const [k, , right] of es) { out.push(k); await walk(right); }
          };
          if (v?.kind === "chain-state") await walk(v.maps?.[map]);
          return out;
        };
        const heights = (await keys("headers")).map((k) => Buffer.from(k).readUInt32BE(0));
        const probe = [...new Set([...heights, 0, 1, ...heights.map((x) => x + 1), ...heights.map((x) => x - 1).filter((x) => x >= 0), 4294967295])].sort((p, q) => p - q);
        const txs = (await keys("txs")).map((k) => Buffer.from(k).reverse().toString("hex"));
        const c: ChainCase = { home, set, headers: [], holds: [] };
        for (const ht of probe) c.headers.push({ height: ht, result: (await chainHeader(st, ht)) ?? null });
        for (const t of [...txs, txidOf("absent"), "00".repeat(32), "ff".repeat(32)]) c.holds.push({ txid: t, result: await chainHolds(st, t) });
        chain.push(c);
        console.log(`chain.json: ${home}/${set}: ${heights.length} headers, ${txs.length} txs`);
      } finally { await st.close(); }
    }
  } finally { if (tmp) rmSync(tmp, { recursive: true, force: true }); }
}
writeFileSync(join(OUT, "chain.json"), JSON.stringify(chain, null, 1) + "\n");

// ================================================================ misc.json

const proofs = [X, Y, W].map((t, i) => ({ txid: t, path: hex(Uint8Array.from(bumpOf(2, [X]).extract([X]).toBinary().slice(0, 10 + i))), record: hex(dagCbor.encode({ kind: "proof", subject: txCid(t), txid: t, path: Uint8Array.from(bumpOf(2, [X]).extract([X]).toBinary().slice(0, 10 + i)) })) }));
const numbers = [0, -0, 1, -1, 1.5, 4294967296, 9007199254740991, 1e21, 1.5e21, 1e-6, 1e-7, 123456789.125, -2.5e-8, 0.1, 1 / 3, 2 ** 53 * 3];
const numStrings = numbers.map((n) => ({ n: hex(dagCbor.encode(n)), s: String(n) }));
const values = [null, true, "x", 5, -3, 1.25, [1, "a", null], { a: 1 }, new Uint8Array([1, 2, 255]), 2n ** 64n - 1n, -(2n ** 63n) - 5n, 9007199254740993n, [], [[1, 2], 3]];
const strings = values.map((v) => ({ cbor: hex(dagCbor.encode(v)), s: String(v) }));
const frames = [
  { kind: "locator", topic: "tm_t", locator: [{ height: 7, anchor: new Uint8Array(32).fill(7) }, { height: 0, anchor: new Uint8Array(0) }] },
  { kind: "locator", topic: "tm_color_x", locator: [] },
  { kind: "admitted", topic: "tm_t", fromHeight: 3, toHeight: 1002, limit: 1000 },
  { kind: "admitted", topic: "tm_t", fromHeight: 2.5, toHeight: 9007199254740991, limit: 1000 },
  { kind: "tx", topic: "tm_t", txid: X },
  { kind: "tail", topic: "tm_t" },
].map((f) => ({ frame: hex(dagCbor.encode(f)) }));
const slices = ["", "short", "x".repeat(250), "é".repeat(150), "a" + "😀".repeat(120), "😀".repeat(99) + "ab😀c"].map((s) => ({ text: s, slice: s.slice(0, 200) }));
// A block's height as the router's `header` takes it (Buffer#writeUInt32BE over a decoded value: sync.ts:453 → router.ts:401).
const u32 = [null, "5", 1.5, -0.5, -1, 4294967295, 4294967296, 5e20, -5e20, true, false, "abc", [7], [], [1, 2], {}, " 12 ", "", "1e3", "0x10", "0b11", "-0", "Infinity", new Uint8Array([3]), 0, 2 ** 53 + 2]
  .map((v) => { const b = Buffer.alloc(4); try { b.writeUInt32BE(v as number); return { v: hex(dagCbor.encode(v)), out: b.toString("hex") }; } catch (e) { return { v: hex(dagCbor.encode(v)), error: (e as Error).message }; } });
writeFileSync(join(OUT, "misc.json"), JSON.stringify({ proofs, numStrings, strings, frames, slices, u32 }, null, 1) + "\n");
console.log("misc.json written");

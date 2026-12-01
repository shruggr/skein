// Overlay sync (shruggr/skein#150; the settled design, David 2026-10-30,
// shruggr/skein-overlay 0.20.0): the host half of keeping an overlay topic's
// admitted set equal across peers. The overlay engine keeps, per topic,
// BRC-136's anchors and answers the sync protocol's frames; its beacon on
// `<topic>-live` carries `{tipHeight, tipAnchor, tailDigest}`. No timer, no
// retry on a clock, no backoff anywhere here ("a non-starter").
//
//   announce, then  a peer's `admit {txid, topics}` on `<topic>` (router.ts
//   fetch           p2pInbound takes it, never delivers it to the instance):
//                   unless the instance holds the txid (the engine's `holds`
//                   read, by kernel call) or a fetch of it is under way, the
//                   host asks that peer `{kind: "tx", topic, txid}` and
//                   hands the BEEF to the overlay's sync row `/<app>/sync`
//                   (SPEC 7/8: plain BEEF, content-proven, no signature, no
//                   topics; router.ts submitBeef). Per (handle,
//                   txid) it keeps the SET of peers whose admit named it:
//                   fetch from one; on a failure (no answer, no `beef`, the
//                   delivery not taken) the next; the set exhausted, it stops
//                   and waits for a new admit to add a peer (then one more
//                   try, from that peer). A delivery taken (accepted, refused
//                   by the overlay as judged already — F1, 409 ERR_JUDGED — or
//                   the transaction now held) drops the entry. Nothing logged in
//                   the instance but the sync delivery.
//   the beat        a beat newly kept from another peer on `<topic>-live`
//                   starts a reconcile from it — at most one per (handle,
//                   topic, peer) at a time, and a new one only when that
//                   peer's LATEST beat body differs from the one that started
//                   (or, at its end, was the latest for) the last one.
//   mined history   the reconcile's first half: when its tip anchor is not
//                   ours, the locator (our anchors at tip, tip-1,
//                   tip-2, tip-4 … genesis; the peer answers the highest height
//                   where it agrees, its genesis and its tip), then the
//                   peer's admitted lists above the agreed height, by ranges
//                   of `rangeHeights` spread across the peers whose last beat
//                   has the same tip anchor; each block checked against our
//                   headers (its hash, the BUMP's root for every txid) before
//                   any transaction is fetched (a height we hold no header for
//                   yet ends the range: the next changed beat resumes it; no
//                   range is planned above our own header tip, whatever tip
//                   the peer claims — the locator's heights must be heights,
//                   an integer 0..2^32-1, its agreed one not above its tip,
//                   else the answer is a bad one: a line, the reconcile ends,
//                   the peer is not dropped); per
//                   block, each txid we do not list mined (skein 0.6.0, D3):
//                   held by the chain app → its own path cut from the block's
//                   BUMP (`MerklePath.extract`) admitted as ONE proof event in
//                   box `chain` (arc.ts's shape); not held → fetched and
//                   submitted through the per-txid announced entry (D4: once
//                   per (handle, txid) while in flight, whatever path names
//                   it), block by block in height order, no wait for it to land
//                   (the 10-31 decision). A peer whose
//                   list fails the check (a BLOCK that fails against our
//                   headers) is dropped for the rest of the host's run. A
//                   path we fail to cut from a block that checked is not the
//                   peer lying: that one transaction is skipped with a line
//                   (its proof comes by the broadcaster's route or a later
//                   beat) and the rest of the block and the blocks after it
//                   go on. A level-0-only BUMP (every leaf of the block at
//                   level 0, BRC-74 allows it) leaves out the duplicate of
//                   an odd block's last leaf, which `MerklePath.extract`
//                   (@bsv/sdk 2.8.6) needs: `cutPath` writes it in first.
//   the tail        the reconcile's second half: when the mined side is equal
//                   (its tip anchor is ours at its height, or neither has one)
//                   and its `tailDigest` is not ours (our own beacon's body),
//                   `{kind: "tail", topic}` to that peer, and each txid we do
//                   not hold fetched as an announced one (the per-txid set,
//                   that peer).
//   a start         `reconnect`: the peers a topic's beats came from (host.db,
//                   router.ts) asked at once — the locator and the tail —
//                   without waiting for a beat.
//   answering       not the host's (#154): the engine's read row
//                   `/<app>/syncFrame` answers, through the router's one
//                   HTTP handler.
//   our own reads   the locator, "what we lack" and "do we hold it" read our
//                   own overlay's state by a kernel call of its engine (fn
//                   `anchors`, `admitted`, `holds`; router.ts `overlayRead`).
//
// The wire (2026-11-30): an ordinary HTTP request over a direct connection between nodes (libp2p
// `/http/1.1`, P2PHost.fetch): `POST /<app>/syncFrame`, content-type application/cbor, `X-Topics: <topic>`
// (the answering host picks the instance by it, as for a public submit), unsigned; the body one dag-cbor
// frame, the 200 answer's body one dag-cbor frame:
//
//   {kind: "locator", topic, locator: [{height, anchor: bytes(32)}]}
//       → {kind: "locator", topic, genesisHeight?, agreedHeight?, tipHeight?}
//   {kind: "admitted", topic, fromHeight, toHeight, limit}
//       → {kind: "admitted", topic, blocks: [{height, blockHash, txids, bump}], nextHeight}   (hex, as /admitted)
//   {kind: "tx", topic, txid}
//       → {kind: "tx", txid, beef?: bytes}                                                   (absent: not held)
//   {kind: "tail", topic}
//       → {kind: "tail", topic, txids: [hex]}                        the admitted, not mined, in admission order
//   anything else → {kind: "error", message}

import * as dagCbor from "@ipld/dag-cbor";
import { MerklePath } from "@bsv/sdk";
import { peerIdFromMultihash } from "@libp2p/peer-id";
import * as Digest from "multiformats/hashes/digest";
import type { InboundAnswer } from "./p2p.ts";
import type { LiveBeat } from "./liveness.ts";
import { createHash } from "node:crypto";
import type { CID } from "multiformats/cid";
import { headTree } from "../runtime/heads.ts";
import type { Store } from "../runtime/store.ts";

export const SYNC_PROTOCOL = "/skein/overlay/sync/1.0.0";
/** F1: the overlay's sync row refuses a delivery it judged already (its recheck `overlay.unjudged`): taken. */
export const JUDGED = "ERR_JUDGED";
const LIVE = "-live";

export interface SyncOptions {
  /** The app that beats on `<topic>-live` for `handle` (its overlay), if any. */
  overlayOf(handle: string, liveTopic: string): string | undefined;
  /**
   * Our own overlay's read (shruggr/skein#154): the engine's function `fn` (`anchors`, `admitted`,
   * `holds`) over `handle`'s current state, with its read route's query; its JSON answer. Throws on
   * a status other than 200.
   */
  local(handle: string, app: string, fn: "anchors" | "admitted" | "holds", query: Record<string, string>): Promise<unknown>;
  /**
   * One fetched BEEF handed to `handle`'s overlay `app`'s sync row (SPEC 7, 8: `/<app>/sync`, plain BEEF,
   * no signature, no topics: the instance serves what it serves). → the verdict (accept: committed),
   * and a refusal's code (F1: `ERR_JUDGED`, the overlay judged it all already — taken).
   */
  submit(handle: string, app: string, beef: Uint8Array, topic: string): Promise<InboundAnswer & { code?: string }>;
  /** Whether `handle`'s chain state holds `txid` (the chain app's `txs`). */
  holdsTx(handle: string, txid: string): Promise<boolean>;
  /**
   * skein 0.6.0 (D3): a proof the pull found for a transaction the chain app holds — `path` the BUMP of
   * this txid alone — admitted into box `chain` as the broadcaster's proof event (arc.ts `proofOf`).
   */
  proof(handle: string, txid: string, path: Uint8Array): Promise<void>;
  /** The chain state's header at `height`: its hash and merkle root (display hex). */
  header(handle: string, height: number): Promise<{ hash: string; root: string } | undefined>;
  /**
   * One sync frame to `peer`'s overlay `app` for `topic` (SPEC 7 [P]: the sync protocol's read is a read
   * row, `/<app>/syncFrame`; 2026-11-30: asked by an ordinary HTTP request over a direct connection, the
   * topic naming the peer's instance): its answer frame.
   */
  request(handle: string, peer: string, app: string, topic: string, frame: Uint8Array): Promise<Uint8Array>;
  /** The live beats on a liveness topic at `handle` (the liveness tool's: the latest per sender). */
  beats(handle: string, liveTopic: string): LiveBeat[];
  /** Our own beacon's body on a liveness topic (what our overlay declared last), if any. */
  ownBeat(handle: string, liveTopic: string): Uint8Array | undefined;
  /** `handle`'s own peer ID. */
  self(handle: string): string;
  log?(source: string, line: string): void;
  /** The heights per ranged pull; default 1 000. */
  rangeHeights?: number;
}

/** The beat body's sync fields (skein-overlay topics.zig `beatBody`). */
interface SyncBeat { tipHeight?: number; tipAnchor?: Uint8Array; tailDigest?: Uint8Array }

interface Anchors { topic: string; genesisHeight?: number; tipHeight?: number; anchors: Array<{ height: number; anchor: string }> }
interface AdmittedBlock { height: number; blockHash: string; txids: string[]; bump: string }
interface Admitted { topic: string; blocks: AdmittedBlock[]; nextHeight: number | null }

/** A transaction announced and not yet taken (per handle and txid): the peers that named it. */
interface Announced { app: string; topic: string; peers: string[]; tried: Set<string>; fetching: boolean }

const hex = (b: Uint8Array) => Buffer.from(b).toString("hex");
/** A block height: an integer 0..2^32-1 (our headers are keyed by a u32). */
const isHeight = (v: number) => Number.isInteger(v) && v >= 0 && v <= 0xffff_ffff;
const HEX64 = /^[0-9a-f]{64}$/;

/** A peer ID's string from its multihash bytes. */
export const peerOf = (mh: Uint8Array): string => peerIdFromMultihash(Digest.decode(mh)).toString();

/**
 * The `admit` announcement for `txid` on `<topic>` (skein-overlay gossip.zig admitBody: dag-cbor `{kind:
 * "admit", txid (hex), topics: {<topic>: {outputsToAdmit: [vout], coinsToRetain: [input index]}}}`): what the
 * HOST publishes (skein next, SPEC 8) when it sees the overlay's `admitted` fact.
 */
export function admitBody(txid: string, topic: string, steak: { outputsToAdmit: number[]; coinsToRetain: number[] }): Uint8Array {
  return dagCbor.encode({ kind: "admit", txid, topics: { [topic]: { outputsToAdmit: steak.outputsToAdmit, coinsToRetain: steak.coinsToRetain } } });
}

/**
 * An `admit` announcement on `<topic>` (skein-overlay gossip.zig: dag-cbor `{kind: "admit", txid,
 * topics: {<topic>: {outputsToAdmit, coinsToRetain}}}`) → its txid, or undefined when the body is
 * not one naming `topic`.
 */
export function admitOf(topic: string, body: Uint8Array): string | undefined {
  let v: unknown;
  try { v = dagCbor.decode(body); } catch { return undefined; }
  if (!v || typeof v !== "object") return undefined;
  const m = v as { kind?: unknown; txid?: unknown; topics?: unknown };
  if (m.kind !== "admit" || typeof m.txid !== "string" || !HEX64.test(m.txid)) return undefined;
  if (!m.topics || typeof m.topics !== "object" || !(topic in (m.topics as object))) return undefined;
  return m.txid;
}

export class OverlaySync {
  private readonly o: SyncOptions;
  /** `${handle} ${txid}` → the announced transaction, while it is not taken. */
  private announced = new Map<string, Announced>();
  /** Reconciles running: `${handle} ${topic} ${peer}`. */
  private running = new Set<string>();
  /** The beat body (hex) that started, or ended, the last reconcile per `${handle} ${topic} ${peer}`. */
  private seen = new Map<string, string>();
  /** Peers caught serving a list that does not check: per handle. */
  private dropped = new Map<string, Set<string>>();
  private inflight = new Set<Promise<unknown>>();
  private stopped = false;

  constructor(o: SyncOptions) { this.o = o; }

  private say(handle: string, line: string): void { this.o.log?.(handle, `sync: ${line}`); }

  private track<T>(p: Promise<T>): void {
    const q = p.catch(() => {});
    this.inflight.add(q);
    void q.finally(() => this.inflight.delete(q));
  }

  /** Whether anything is under way (a reconcile, a fetch). */
  busy(): boolean { return this.inflight.size > 0; }

  async idle(): Promise<void> { while (this.inflight.size) await Promise.all([...this.inflight]); }

  stop(): void { this.stopped = true; this.announced.clear(); }

  /** The announced transactions not taken yet, per handle (tests). */
  pending(handle: string): Array<{ txid: string; peers: string[]; fetching: boolean }> {
    return [...this.announced].filter(([k]) => k.startsWith(`${handle} `)).map(([k, e]) => ({ txid: k.slice(handle.length + 1), peers: [...e.peers], fetching: e.fetching }));
  }

  private isDropped(handle: string, peer: string): boolean { return this.dropped.get(handle)?.has(peer) ?? false; }

  // ---------------------------------------------------------------- announce, then fetch

  /**
   * A peer's `admit` for `txid` on `topic` (its announcement), at `handle` whose overlay `app` runs
   * the topic: fetched from that peer unless the instance holds it or a fetch of it is under way;
   * the peer joins the transaction's set either way.
   */
  admit(handle: string, app: string, topic: string, txid: string, peer: string): void {
    const p = this.announce(handle, app, topic, txid, peer);
    if (p) this.track(p);
  }

  /** `admit`'s work: the fetch it started, if any (the tail awaits it). */
  private announce(handle: string, app: string, topic: string, txid: string, peer: string): Promise<void> | undefined {
    if (this.stopped || peer === this.o.self(handle)) return undefined;
    const k = `${handle} ${txid}`;
    const e = this.announced.get(k);
    if (e) {
      if (!e.peers.includes(peer)) e.peers.push(peer);
      return e.fetching ? undefined : this.pursue(handle, k, e);
    }
    const fresh: Announced = { app, topic, peers: [peer], tried: new Set(), fetching: true };
    this.announced.set(k, fresh);
    return (async () => {
      if (await this.holds(handle, app, txid)) { this.announced.delete(k); fresh.fetching = false; return; }
      await this.pursue(handle, k, fresh);
    })();
  }

  /** Whether `handle`'s overlay state reaches `txid` (its engine's `holds`). */
  private async holds(handle: string, app: string, txid: string): Promise<boolean> {
    try {
      const h = await this.o.local(handle, app, "holds", { txid }) as { txid?: string };
      return typeof h?.txid === "string";
    } catch (e) {
      this.say(handle, `holds ${txid}: ${(e as Error).message}`);
      return false;
    }
  }

  /** Fetch an announced transaction from its peers, one after another, until one delivery is taken or none is left. */
  private async pursue(handle: string, k: string, e: Announced): Promise<void> {
    e.fetching = true;
    try {
      for (;;) {
        if (this.stopped || this.announced.get(k) !== e) return;
        const peer = e.peers.find((p) => !e.tried.has(p));
        if (!peer) return; // exhausted: a new admit adds a peer
        e.tried.add(peer);
        const txid = k.slice(handle.length + 1);
        const taken = await this.fetchInto(handle, peer, e.topic, txid).catch((x) => { this.say(handle, `${e.topic}: ${txid} from ${peer}: ${(x as Error).message}`); return false; });
        if (taken || await this.holds(handle, e.app, txid)) { this.announced.delete(k); return; }
      }
    } finally { e.fetching = false; }
  }

  // ---------------------------------------------------------------- the beat and the reconcile

  /** A beat newly kept on `liveTopic` from another peer: a reconcile from it when its body changed since the last. */
  beat(handle: string, liveTopic: string, b: LiveBeat): void {
    if (this.stopped || !liveTopic.endsWith(LIVE)) return;
    const app = this.o.overlayOf(handle, liveTopic);
    if (!app || this.isDropped(handle, b.from) || b.from === this.o.self(handle)) return;
    this.start(handle, app, liveTopic.slice(0, -LIVE.length), b.from, b.body);
  }

  /**
   * A start (router.ts, the persisted peers): each peer that beat on the topic before asked at once,
   * the locator and the tail, without a beat. One reconcile per peer, as for a beat.
   */
  reconnect(handle: string, app: string, topic: string, peer: string): void {
    if (this.stopped || this.isDropped(handle, peer) || peer === this.o.self(handle)) return;
    this.start(handle, app, topic, peer, undefined);
  }

  private start(handle: string, app: string, topic: string, peer: string, body: Uint8Array | undefined): void {
    const k = `${handle} ${topic} ${peer}`;
    if (this.running.has(k)) return; // its end looks at the peer's latest beat
    if (body && this.seen.get(k) === hex(body)) return;
    if (body) this.seen.set(k, hex(body));
    this.running.add(k);
    this.track(this.reconcile(handle, app, topic, peer, body)
      .catch((e) => this.say(handle, `${topic} from ${peer}: ${(e as Error).message}`))
      .finally(() => {
        this.running.delete(k);
        // A beat that came while it ran: the latest, if it is not the one already reconciled from.
        const latest = this.o.beats(handle, `${topic}${LIVE}`).find((x) => x.from === peer);
        if (latest && !this.stopped && this.seen.get(k) !== hex(latest.body)) this.start(handle, app, topic, peer, latest.body);
      }));
  }

  private async anchors(handle: string, app: string, topic: string, heights?: number[]): Promise<Anchors> {
    return await this.o.local(handle, app, "anchors", { topic, ...(heights ? { heights: heights.join(",") } : {}) }) as Anchors;
  }

  private async ask(handle: string, peer: string, req: Record<string, unknown>): Promise<Record<string, unknown>> {
    const app = this.o.overlayOf(handle, `${String(req.topic)}${LIVE}`);
    if (!app) throw new Error(`${String(req.topic)}: no overlay beats on it here`);
    const a = dagCbor.decode(await this.o.request(handle, peer, app, String(req.topic), dagCbor.encode(req))) as Record<string, unknown>;
    if (a.kind === "error") throw new Error(`${peer}: ${String(a.message)}`);
    if (a.kind !== req.kind) throw new Error(`${peer}: answered ${String(a.kind)} to ${String(req.kind)}`);
    return a;
  }

  /** The beat body's sync fields, or undefined when it does not decode. */
  private static fields(body: Uint8Array | undefined): SyncBeat | undefined {
    if (!body) return undefined;
    try { return dagCbor.decode(body) as SyncBeat; } catch { return undefined; }
  }

  /**
   * One reconcile with `peer` on `topic`: its mined history (the locator and the pulls) when its
   * tip anchor is not ours, then its unmined tail when the mined side is equal and its tail digest
   * is not ours. No beat (a start): both asked.
   */
  private async reconcile(handle: string, app: string, topic: string, peer: string, body: Uint8Array | undefined): Promise<void> {
    const theirs = OverlaySync.fields(body);
    if (body && !theirs) return;
    const hasTip = (b?: SyncBeat) => typeof b?.tipHeight === "number" && b.tipAnchor instanceof Uint8Array;
    if (!theirs) {
      await this.catchUp(handle, app, topic, peer);
    } else if (hasTip(theirs)) {
      const at = await this.anchors(handle, app, topic, [theirs.tipHeight!]);
      if (!at.anchors.some((x) => x.height === theirs.tipHeight && x.anchor === hex(theirs.tipAnchor!))) {
        const done = await this.catchUp(handle, app, topic, peer, { height: theirs.tipHeight!, anchor: hex(theirs.tipAnchor!) });
        if (!done) return; // a range left for a later beat: the mined side is not equal yet
      }
    }
    if (this.stopped || this.isDropped(handle, peer)) return;
    if (theirs) {
      // The mined side equal: its tip anchor ours at its height (after any pull), or neither has one.
      if (hasTip(theirs)) {
        const at = await this.anchors(handle, app, topic, [theirs.tipHeight!]);
        if (!at.anchors.some((x) => x.height === theirs.tipHeight && x.anchor === hex(theirs.tipAnchor!))) return;
      } else if (typeof (await this.anchors(handle, app, topic)).tipHeight === "number") return;
      const ours = OverlaySync.fields(this.o.ownBeat(handle, `${topic}${LIVE}`));
      const a = theirs.tailDigest instanceof Uint8Array ? hex(theirs.tailDigest) : "";
      const b = ours?.tailDigest instanceof Uint8Array ? hex(ours.tailDigest) : "";
      if (a === b) return;
    }
    await this.tail(handle, app, topic, peer);
  }

  /** The peer's unmined tail: each txid we do not hold fetched as an announced one from that peer. */
  private async tail(handle: string, app: string, topic: string, peer: string): Promise<void> {
    const t = await this.ask(handle, peer, { kind: "tail", topic });
    const txids = (Array.isArray(t.txids) ? t.txids : []).filter((x): x is string => typeof x === "string" && HEX64.test(x));
    let asked = 0;
    // One at a time, in its order (admission order: parents first): each through the per-txid set.
    for (const txid of txids) {
      if (this.stopped) return;
      const known = this.announced.has(`${handle} ${txid}`);
      if (!known && await this.holds(handle, app, txid)) continue;
      asked++;
      await this.announce(handle, app, topic, txid, peer);
    }
    if (asked) this.say(handle, `${topic}: ${peer}'s tail: ${txids.length} unmined, ${asked} asked`);
  }

  /**
   * Catch `topic` up from `peer`: the locator, then the pulls. `tip`: the tip its beat named (the
   * ranges are spread across the peers whose last beat names the same); none (a start): that peer
   * alone. → whether every range was taken (a height we hold no header for, or a list that fails,
   * leaves it unfinished).
   */
  private async catchUp(handle: string, app: string, topic: string, peer: string, tip?: { height: number; anchor: string }): Promise<boolean> {
    const mine = await this.anchors(handle, app, topic);
    const answer = await this.ask(handle, peer, {
      kind: "locator", topic,
      locator: mine.anchors.map((x) => ({ height: x.height, anchor: Uint8Array.from(Buffer.from(x.anchor, "hex")) })),
    });
    if (typeof answer.tipHeight !== "number" || typeof answer.genesisHeight !== "number") return true;
    // The peer's numbers size the work below: each a height, the agreed one not above its tip.
    for (const k of ["genesisHeight", "tipHeight", "agreedHeight"] as const) {
      const v = answer[k];
      if (typeof v === "number" && !isHeight(v)) throw new Error(`${peer}: locator: ${k} ${v} is not a height`);
    }
    if (typeof answer.agreedHeight === "number" && answer.agreedHeight > answer.tipHeight) throw new Error(`${peer}: locator: agreedHeight ${answer.agreedHeight} is above tipHeight ${answer.tipHeight}`);
    const from = typeof answer.agreedHeight === "number" ? answer.agreedHeight + 1 : answer.genesisHeight;
    const to = answer.tipHeight;
    if (from > to) return true;
    // No range planned above what we can check: our own header tip.
    const top = await this.headerTip(handle, from, to);
    if (top < from) {
      this.say(handle, `${topic}: no header of ours at ${from} yet: ${peer}'s ${from}..${to} left for its next changed beat`);
      return false;
    }
    // The peers whose last beat has the same tip anchor: the ranges are spread across them.
    const agreeing = [peer, ...(tip ? this.o.beats(handle, `${topic}${LIVE}`).filter((b) => {
      if (b.from === peer || b.from === this.o.self(handle) || this.isDropped(handle, b.from)) return false;
      const t = OverlaySync.fields(b.body);
      return t?.tipHeight === tip.height && t.tipAnchor instanceof Uint8Array && hex(t.tipAnchor) === tip.anchor;
    }).map((b) => b.from) : [])];
    this.say(handle, `${topic}: agreed with ${peer} through ${from - 1}; pulling ${from}..${top} from ${agreeing.length} peer(s)`);
    if (top < to) this.say(handle, `${topic}: no header of ours above ${top} yet: ${peer}'s ${top + 1}..${to} left for its next changed beat`);
    const span = this.o.rangeHeights ?? 1_000;
    const ranges: Array<{ from: number; to: number; peer: string }> = [];
    for (let h = from, i = 0; h <= top; h += span, i++) ranges.push({ from: h, to: Math.min(top, h + span - 1), peer: agreeing[i % agreeing.length]! });
    const lists = await Promise.all(ranges.map(async (r) => ({ r, blocks: await this.pullRange(handle, topic, r.peer, r.from, r.to).catch((e) => { this.say(handle, `${topic}: ${r.from}..${r.to} from ${r.peer}: ${(e as Error).message}`); return undefined; }) })));
    let whole = top === to;
    for (const { r, blocks } of lists) {
      if (!blocks) { whole = false; continue; }
      const ok = await this.checked(handle, topic, r.peer, blocks);
      if (!ok) { whole = false; continue; }
      const ours = new Set<string>();
      for (let h: number | null = r.from; h !== null && h <= r.to;) {
        const page = await this.o.local(handle, app, "admitted", { topic, fromHeight: String(h), toHeight: String(r.to) }) as Admitted;
        for (const b of page.blocks) for (const t of b.txids) ours.add(t);
        h = page.nextHeight;
      }
      for (const b of blocks) {
        // skein 0.6.0 (D3, D4): a transaction the peer lists mined here and we do not list: held by the
        // chain app → its own path cut from the block's BUMP, one proof event; not held → fetched and
        // submitted through the same announced entry as an announcement or a tail (once per txid while
        // in flight). Listed mined here: nothing. No wait for it to land (the 10-31 decision): a child
        // whose parent is not admitted yet pauses on it.
        let mp: MerklePath | undefined;
        for (const txid of b.txids.filter((t) => !ours.has(t))) {
          if (this.stopped) return whole;
          if (await this.o.holdsTx(handle, txid)) {
            let path: Uint8Array;
            try {
              mp ??= MerklePath.fromHex(b.bump);
              path = Uint8Array.from(cutPath(mp, txid).toBinary());
            } catch (e) {
              // The block checked: a path we fail to cut is not the peer lying. This one skipped; the rest go on.
              this.say(handle, `${topic}: ${txid}'s path at ${b.height} not cut (${(e as Error).message}): skipped`);
              continue;
            }
            await this.o.proof(handle, txid, path)
              .catch((e) => this.say(handle, `${topic}: ${txid}'s proof at ${b.height}: ${(e as Error).message}`));
          } else await this.announce(handle, app, topic, txid, r.peer);
        }
      }
    }
    return whole;
  }

  /**
   * The highest height in `from - 1 .. to` we hold a header for (the chain state's headers run unbroken
   * up to its tip): `to` when we hold it (one read), else found by halving (at most 32 reads);
   * `from - 1`: none in the range.
   */
  private async headerTip(handle: string, from: number, to: number): Promise<number> {
    if (await this.o.header(handle, to)) return to;
    let lo = from - 1, hi = to;
    while (hi - lo > 1) {
      const mid = lo + Math.floor((hi - lo) / 2);
      if (await this.o.header(handle, mid)) lo = mid; else hi = mid;
    }
    return lo;
  }

  /** The peer's admitted lists for `from..to`, every page. */
  private async pullRange(handle: string, topic: string, peer: string, from: number, to: number): Promise<AdmittedBlock[]> {
    const out: AdmittedBlock[] = [];
    for (let h: number | null = from; h !== null && h <= to;) {
      const a = await this.ask(handle, peer, { kind: "admitted", topic, fromHeight: h, toHeight: to, limit: 1_000 });
      const blocks = (a.blocks ?? []) as AdmittedBlock[];
      out.push(...blocks);
      const next = a.nextHeight;
      if (typeof next === "number" && next <= h) throw new Error("nextHeight does not advance");
      // An integer, or the pages of one range are not bounded by its heights.
      if (typeof next === "number" && !isHeight(next)) throw new Error(`nextHeight ${next} is not a height`);
      h = typeof next === "number" ? next : null;
    }
    return out;
  }

  /**
   * Each block against our headers before any transaction is fetched: its hash ours at its height,
   * the BUMP at that height and every listed txid in it with our merkle root. A failure drops the
   * peer; a height we hold no header for yet stops the range (the next changed beat resumes it).
   * → whether all checked.
   */
  private async checked(handle: string, topic: string, peer: string, blocks: AdmittedBlock[]): Promise<boolean> {
    for (const b of blocks) {
      if (!(await this.o.header(handle, b.height))) {
        this.say(handle, `${topic}: no header of ours at ${b.height} yet: ${peer}'s range left for its next changed beat`);
        return false;
      }
      const why = await this.problem(handle, b);
      if (!why) continue;
      this.say(handle, `${topic}: ${peer}'s list at ${b.height}: ${why}; peer dropped`);
      let d = this.dropped.get(handle);
      if (!d) this.dropped.set(handle, d = new Set());
      d.add(peer);
      return false;
    }
    return true;
  }

  private async problem(handle: string, b: AdmittedBlock): Promise<string | undefined> {
    const h = await this.o.header(handle, b.height);
    if (!h) return "no header of ours at that height";
    if (h.hash !== b.blockHash) return `block ${b.blockHash} is not ours (${h.hash})`;
    if (!b.txids.length) return "no txids";
    let mp: MerklePath;
    try { mp = MerklePath.fromHex(b.bump); } catch (e) { return `a BUMP that does not parse: ${(e as Error).message}`; }
    if (mp.blockHeight !== b.height) return `a BUMP at ${mp.blockHeight}`;
    for (const t of b.txids) {
      let root: string;
      try { root = mp.computeRoot(t); } catch { return `${t} is not in its BUMP`; }
      if (root !== h.root) return `${t}'s root is not our header's`;
    }
    return undefined;
  }

  /**
   * One transaction asked of `peer` and submitted to the topic's overlay for `topic` (D10). → whether it
   * was taken: accepted, or refused by the overlay's sync row as judged already (F1: 409 `ERR_JUDGED`,
   * nothing written — the entry is dropped, no other peer asked).
   */
  private async fetchInto(handle: string, peer: string, topic: string, txid: string): Promise<boolean> {
    const app = this.o.overlayOf(handle, `${topic}${LIVE}`);
    if (!app) { this.say(handle, `${topic}: ${txid}: no overlay beats on ${topic}${LIVE} here`); return false; }
    const a = await this.ask(handle, peer, { kind: "tx", topic, txid });
    if (!(a.beef instanceof Uint8Array)) return false;
    const r = await this.o.submit(handle, app, a.beef, topic);
    if (r.verdict === "accept" || r.code === JUDGED) return true;
    this.say(handle, `${topic}: ${txid} from ${peer}: ${r.verdict}${r.reason ? ` (${r.reason})` : ""}`);
    return false;
  }
}

/**
 * `txid`'s own path cut from a block's BUMP `mp`: `mp.extract([txid])` (@bsv/sdk 2.8.6), save for the
 * one shape it cannot cut — a level-0-only BUMP (every leaf at level 0) and `txid` the last leaf of an
 * odd level 0 (block of 3, 5, 7 … transactions): there its sibling is the leaf itself (BRC-74's
 * duplicate), which a level-0-only BUMP may leave out and extract does not write in, so the cut
 * path (more than one level) has no sibling at height 0 ("Missing hash for index N at height 0").
 * The duplicate marker is written into level 0 first; every other shape is extract's own (the bytes
 * unchanged). A multi-level BUMP carries its duplicates (BRC-74; @bsv/sdk refuses one without them).
 */
export function cutPath(mp: MerklePath, txid: string): MerklePath {
  const level0 = mp.path[0]!;
  const last = level0.reduce((m, l) => Math.max(m, l.offset), 0);
  const leaf = level0.find((l) => l.hash === txid);
  if (mp.path.length === 1 && level0.length > 1 && leaf?.offset === last && last % 2 === 0) {
    return new MerklePath(mp.blockHeight, [[...level0, { offset: last + 1, duplicate: true }]]).extract([txid]);
  }
  return mp.extract([txid]);
}

// ---------------------------------------------------------------- reads of an instance's chain state (moved from image-chain.ts, skein next)

const sha256dOf = (b: Uint8Array) => createHash("sha256").update(createHash("sha256").update(b).digest()).digest();
const displayOf = (h: Uint8Array) => Buffer.from(h).reverse().toString("hex");

/**
 * shruggr/skein#150: the chain app's best-chain header at `height` (the head `chain/state`, map
 * `headers`: the MST height (u32 big-endian) → header): its hash (display hex) and merkle root
 * (display hex); undefined when the chain state holds none there.
 */
export async function chainHeader(store: Store, height: number): Promise<{ hash: string; root: string } | undefined> {
  const key = Buffer.alloc(4);
  key.writeUInt32BE(height);
  const found = await chainMapGet(store, "headers", key);
  if (found === undefined) return undefined;
  const raw = await store.bytes(found as CID);
  return { hash: displayOf(sha256dOf(raw)), root: Buffer.from(raw.subarray(36, 68)).reverse().toString("hex") };
}

/**
 * skein 0.6.0 (D3): whether the chain app's state (the head `chain/state`, map `txs`: txid (internal
 * byte order) → its block) holds the transaction `txid` (display hex).
 */
export async function chainHolds(store: Store, txid: string): Promise<boolean> {
  return (await chainMapGet(store, "txs", Buffer.from(txid, "hex").reverse())) !== undefined;
}

/** One key's value in a map of the chain app's state (a Merkle search tree), or undefined. */
async function chainMapGet(store: Store, map: string, key: Buffer): Promise<unknown> {
  const state = await headTree(store, "chain/state");
  if (!state) return undefined;
  const v = await store.get(state).catch(() => undefined) as { kind?: string; maps?: Record<string, CID | null> } | undefined;
  let node = v?.kind === "chain-state" ? v.maps?.[map] ?? undefined : undefined;
  while (node) {
    const [left, es] = dagCbor.decode(await store.bytes(node)) as [CID | null, Array<[Uint8Array, unknown, CID | null]>];
    let next: CID | null = left;
    for (const [k, val, right] of es) {
      const c = Buffer.compare(Buffer.from(k), key);
      if (c === 0) return val ?? null;
      if (c > 0) break;
      next = right;
    }
    node = next ?? undefined;
  }
  return undefined;
}

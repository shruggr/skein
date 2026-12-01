// Milestone G2's driver (plan-go-host-g1-g2.md G2): first-cut's SINGLE-NODE cases (src/host/first-cut.test.ts,
// both tests) against the Node fixture host and the Go fixture host (SQLite, then Pebble) through the REAL
// paths — the public submit row over HTTP; the fake chaintracks' history and tip stream into the host's header
// intake (SKEIN_HEADERS_URL); the fake Arcade (POST /tx, its event stream, its webhook at /arc/callback) as the
// host's broadcaster (SKEIN_ARC_URL); the sync deliveries and the owner's requests over host.sock — with the
// TypeScript fakes as a separate process (fixtures/fakes.ts: the Node tests' own FakeArcade), a fresh one per
// host run. The same harness as G1 (itest/harness.ts): the same keys, clock and randomness pins, every answer on
// the wire recorded and compared byte for byte with the Node host's, every note (the control socket's answers,
// the fixture's state reads, what the fakes saw) compared; after each run the stores (state CID, every log
// entry, heads, events, the whole set's bytes), host.db (instances, the fuel ledger, the broadcaster's tables)
// and every thread's per-step fuel compared.
//
// Two runs per host, as first-cut has two tests (each its own regtest chain from the genesis):
//   cut        t1 submitted (admitted, broadcast to the fake), t2 a double spend (409 ERR_SPENT, nothing
//              written), t3 a sync delivery (the sync row not over HTTP), P+C one sync delivery (both admitted
//              in one step) and its repeat (409 ERR_JUDGED, nothing written), t1's proof (header 2 streamed, then
//              MINED on Arcade's stream; the webhook's redelivery and a wrong token), t3's EARLY proof (kept, taken
//              when header 3 is streamed), t4 rejected (REJECTED on the stream → the status service's request),
//              the owner's own /chain/rejected refused 403;
//   undecided  C1 before its root (undecided), C2, C1 again (ERR_JUDGED), C1 to a fresh instance's public row
//              (422), the root R (C1, C2 released one per launched step), then N (SKEIN_UNDECIDED_N, 300)
//              children child-first and their root R2: all released, one re-judge step each — timed.
//
//   node --experimental-strip-types --no-warnings --import ./host-go/fixtures/pin-random.ts host-go/itest/drive-g2.ts
//
// G2_ENGINES picks the Go runs (default "sqlite,pebble"); G2_RUNS the runs (default "cut,undecided"). The results
// go to $G2_OUT (default <work>/results.json); the exit code is 1 on any difference or failed case. Skipped (exit
// 0, a message) without the chain app and the overlay (SKEIN_CHAIN_DIR / SKEIN_OVERLAY_DIR, first-cut's defaults).

import { spawn, type ChildProcess } from "node:child_process";
import { createHash } from "node:crypto";
import { existsSync, mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { DatabaseSync } from "node:sqlite";
import { MerklePath, P2PKH, PrivateKey, Script, Transaction, UnlockingScript } from "@bsv/sdk";
import * as dagCbor from "@ipld/dag-cbor";
import { CID } from "multiformats/cid";
import { requestPayload, signRequest } from "../../src/client/raw.ts";
import { controlRequest, type ControlAnswer } from "../../src/host/control.ts";
import { REGTEST_GENESIS } from "../../src/host/fake-teranode.ts";
import { openStoreFile } from "../../src/host/stores.ts";
import { ephemeralWallet } from "../../src/wallet.ts";
import { b64, compareExchanges, eq, freePort, GOHOST, goDump, HERE, hex, pinned, REPO, rowsOf, type Run, sdkVersion, session, sortKeys, tsDump } from "./harness.ts";

const AGENT_ENV = resolve(REPO, "..");
const CHAIN_DIR = process.env.SKEIN_CHAIN_DIR ?? join(AGENT_ENV, "wt-skein-chain-next");
const OVERLAY_DIR = process.env.SKEIN_OVERLAY_DIR ?? join(AGENT_ENV, "wt-skein-overlay-next");
if (!existsSync(join(CHAIN_DIR, "bin/chain.wasm")) || !existsSync(join(OVERLAY_DIR, "bin/overlay.wasm"))) {
  console.log(`G2 skipped: the chain app and the overlay are not here (SKEIN_CHAIN_DIR ${CHAIN_DIR}, SKEIN_OVERLAY_DIR ${OVERLAY_DIR})`);
  process.exit(0);
}
const seed = pinned();
const sdk = sdkVersion();
console.log(`@bsv/sdk ${sdk}`);
if (!existsSync(GOHOST)) { console.error(`no ${GOHOST}: build it (host-go/itest/run-g2.sh)`); process.exit(2); }

const CONFIG = join(HERE, "config-g2.json");
const cfg = JSON.parse(readFileSync(CONFIG, "utf8")) as { keys: Record<string, string>; t0: number; arcToken: string } & Record<string, unknown>;
const keyOf = (label: string) => PrivateKey.fromHex(cfg.keys[label]!);
const N = Number(process.env.SKEIN_UNDECIDED_N ?? 300);

// ------------------------------------------------------------------ the image (default rows + the chain app + the overlay)
const work = mkdtempSync(join(tmpdir(), "g2-work-"));
const imagesDir = join(work, "images");
{
  const img = join(imagesDir, "g2");
  mkdirSync(join(img, "etc"), { recursive: true });
  writeFileSync(join(img, "etc/routes.json"), JSON.stringify(JSON.parse(readFileSync(join(REPO, "images/default/etc/routes.json"), "utf8"))));
  writeFileSync(join(img, "etc/config.json"), "{}");
  writeFileSync(join(img, "etc/apps.json"), JSON.stringify({ install: [CHAIN_DIR, OVERLAY_DIR] }));
}
const configFor = (instances: string[]) => {
  const f = join(work, `config-${instances.join("-")}.json`);
  writeFileSync(f, JSON.stringify({ ...cfg, instances: instances.map((handle) => ({ handle, image: "g2" })) }, null, 1));
  return f;
};
const PORT = await freePort();
const CTL = await freePort();
const base = `http://127.0.0.1:${PORT}`;

// ------------------------------------------------------------------ first-cut's chain and transactions (its own code, its keys)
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
const blockHash = (h: Uint8Array) => Buffer.from(sha256d(h)).reverse().toString("hex");
const marker = (lock: Script) => Script.fromBinary([0x07, ...Buffer.from("tm_demo"), 0x75, ...lock.toBinary()]);

/** first-cut's first test's world: alice 3333, F with four outputs mined at 1, the tokens t1-t4, P and C. */
async function cutWorld() {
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
  const token = async (vout: number, n: number) => {
    const tx = new Transaction();
    tx.addInput({ sourceTransaction: fund, sourceOutputIndex: vout, unlockingScriptTemplate: new P2PKH().unlock(alice), sequence: 0xffffffff });
    tx.addOutput({ lockingScript: marker(lock()), satoshis: 9_000 + n });
    await tx.sign();
    return tx;
  };
  const t1 = await token(0, 1), t2 = await token(0, 2), t3 = await token(1, 3), t4 = await token(2, 4), P = await token(3, 5);
  const C = new Transaction();
  C.addInput({ sourceTransaction: P, sourceOutputIndex: 0, unlockingScriptTemplate: new P2PKH().unlock(alice), sequence: 0xffffffff });
  C.addOutput({ lockingScript: marker(lock()), satoshis: 8_000 });
  await C.sign();
  // The BEEFs as each step sends them (made once: both hosts get the same bytes). t1 and t3 are mined later
  // (headers 2 and 3), their proofs then; their BEEFs are taken before (unmined), as first-cut takes them.
  const beefs = { t1: Uint8Array.from(t1.toBEEF()), t2: Uint8Array.from(t2.toBEEF()), t3: Uint8Array.from(t3.toBEEF()), t4: Uint8Array.from(t4.toBEEF()), pc: Uint8Array.from(C.toBEEF()) };
  mineAlone(t1);
  mineAlone(t3);
  return { headers, t1, t2, t3, t4, P, C, beefs };
}

/** first-cut's second test's world: alice 4444, F (two outputs) mined at 1, R → C1 → C2, R2 → N children, each mined alone. */
async function undecidedWorld() {
  const alice = new PrivateKey("4444", 16);
  const lock = () => new P2PKH().lock(alice.toPublicKey().toHash());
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
  const spend = async (src: Transaction, vout: number, root = false) => {
    const tx = new Transaction();
    tx.addInput({ sourceTransaction: src, sourceOutputIndex: vout, unlockingScriptTemplate: new P2PKH().unlock(alice), sequence: 0xffffffff });
    tx.addOutput({ lockingScript: root ? marker(lock()) : lock(), satoshis: src.outputs[vout]!.satoshis! - 10 });
    await tx.sign();
    mineAlone(tx);
    return tx;
  };
  const R = await spend(fund, 0, true);
  const C1 = await spend(R, 0);
  const C2 = await spend(C1, 0);
  const R2 = await spend(fund, 1, true);
  const long: Transaction[] = [];
  for (let i = 0, src = R2; i < N; i++) { src = await spend(src, 0); long.push(src); }
  /** A delivery on its own: the transaction alone, proven by its BUMP (no ancestors). */
  const beefOf = (tx: Transaction) => { const alone = Transaction.fromHex(tx.toHex()); alone.merklePath = tx.merklePath; return Uint8Array.from(alone.toBEEF()); };
  return { headers, R, C1, C2, R2, long, beefOf };
}

const cut = await cutWorld();
const und = await undecidedWorld();
console.log(`worlds: cut ${cut.headers.length} headers; undecided ${und.headers.length} headers, N = ${N}`);

// ------------------------------------------------------------------ the fakes (one process per host run)
type Fakes = { control: string; arcade: { url: string; events: string }; chaintracks: { stream: string; headers: string }; proc: ChildProcess; op(op: string, a?: Record<string, unknown>): Promise<Record<string, unknown>>; stop(): Promise<void> };
async function startFakes(): Promise<Fakes> {
  const proc = spawn(process.execPath, ["--experimental-strip-types", "--no-warnings", join(REPO, "host-go/fixtures/fakes.ts")], { cwd: REPO, stdio: ["pipe", "pipe", "inherit"] });
  const first = await new Promise<string>((ok, fail) => {
    let out = "";
    proc.stdout!.on("data", (d: Buffer) => { out += d.toString(); const i = out.indexOf("\n"); if (i >= 0) ok(out.slice(0, i)); });
    proc.once("exit", (code) => fail(new Error(`fakes exited ${code}`)));
  });
  const info = JSON.parse(first) as Omit<Fakes, "proc" | "op" | "stop">;
  const op = async (o: string, a: Record<string, unknown> = {}) => {
    const r = await fetch(info.control, { method: "POST", body: JSON.stringify({ op: o, ...a }) });
    const v = await r.json() as Record<string, unknown>;
    if (r.status !== 200) throw new Error(`fakes ${o}: ${JSON.stringify(v)}`);
    return v;
  };
  const stop = async () => { await op("stop").catch(() => {}); await new Promise<void>((ok) => { if (proc.exitCode !== null) ok(); else proc.once("exit", () => ok()); }); };
  return { ...info, proc, op, stop };
}

// ------------------------------------------------------------------ one host run
type Kind = "node" | "go-sqlite" | "go-pebble";
type Check = { run: string; scenario: string; case: string; ok: boolean; detail?: string };
interface G2Run extends Run { scenario: string; checks: Check[]; arc: Record<string, unknown[]>; threads?: Array<{ thread: string; fn?: string; txid?: string; fuel: number[] }>; timings: Record<string, number>; posts?: Record<string, unknown> }

async function hostRun(kind: Kind, scenario: "cut" | "undecided"): Promise<G2Run> {
  const instances = scenario === "cut" ? ["ov"] : ["ov", "fresh"];
  const home = mkdtempSync(join(tmpdir(), `g2-${scenario}-${kind}-`));
  const run: G2Run = { kind, scenario, home, exchanges: [], notes: [], controlLog: [], dump: {}, rows: [], ledger: [], checks: [], arc: {}, timings: {} };
  const world = scenario === "cut" ? cut.headers : und.headers;
  const fakes = await startFakes();
  await fakes.op("chain", { headers: world.map(hex) });
  await fakes.op("serve", { count: scenario === "cut" ? 2 : world.length }); // cut: genesis + F (t1, t3 mined later)
  const h = session({ kind, run, config: configFor(instances), port: PORT, ctl: CTL, imagesDir, t0: cfg.t0,
    env: { SKEIN_ARC_URL: fakes.arcade.url, SKEIN_ARC_EVENTS_URL: fakes.arcade.events, SKEIN_ARC_TOKEN: cfg.arcToken, SKEIN_HEADERS_URL: fakes.chaintracks.stream } });
  const { S, note, ctl, wfetch } = h;
  const check = (name: string, ok: boolean, detail?: unknown) => { run.checks.push({ run: kind, scenario, case: name, ok, ...(ok ? {} : { detail: JSON.stringify(detail)?.slice(0, 800) }) }); };
  const sock = join(home, "host.sock");
  const syncRecord = (beef: Uint8Array) => ({ kind: "request" as const, payload: { method: "POST", path: "/overlay/sync", query: "", headers: { "content-type": "application/octet-stream" }, body: beef } });
  /** A record over host.sock (op message): the control answer, noted. */
  const control = async (handle: string, rec: unknown, what: string) => {
    const a = await controlRequest(sock, { op: "message", handle, request: b64(dagCbor.encode(rec)) }, 300_000) as ControlAnswer;
    note(what, a);
    return a;
  };
  const sync = (handle: string, beef: Uint8Array, what: string) => control(handle, syncRecord(beef), what);
  /** The owner's signed request (the `signed` scheme) over host.sock. */
  const owners = async (handle: string, path: string, body: unknown, what: string) => {
    const id = String((ready.created[handle] as { identity?: string }).identity);
    const r = await signRequest(ephemeralWallet(keyOf("owner")), { recipient: id, payload: requestPayload("POST", path, body) });
    return await control(handle, r, what);
  };
  const state = async (handle: string) => await ctl(`/state?h=${handle}`, "GET") as { tip: string; entries: number; heads: Record<string, string> };
  const holders = async (txid: string) => ((await ctl(`/holders?tx=${txid}`, "GET")).holders as string[]);
  const chaintip = async () => (await ctl("/chaintip", "GET")).tip as { height: number; hash: string } | null;
  /** An event read over HTTP, recorded. */
  const events = async (handle: string, name: string) => JSON.parse(await (await wfetch(`${base}/@${handle}/events/${name}`)).text()) as Array<{ id: string; event: string; record: unknown }>;
  /** The same read, not recorded (a wait's poll). */
  const peek = async (handle: string, name: string) => JSON.parse(await (await fetch(`${base}/@${handle}/events/${name}`)).text()) as Array<{ id: string; event: string; record: unknown }>;
  const verdictOf = (e: { record: unknown } | undefined) => (e?.record as { verdict?: string } | undefined)?.verdict;
  const outcomeOf = (e: { record: unknown } | undefined) => JSON.stringify(e?.record ?? null);
  const cursor = () => { try { const db = new DatabaseSync(join(home, "host.db"), { readOnly: true }); try { return (db.prepare("SELECT last_id FROM stream_cursor").get() as { last_id?: string } | undefined)?.last_id; } finally { db.close(); } } catch { return undefined; } };
  const routed = (id: string) => h.until(`Arcade's event ${id} routed (the cursor past it)`, async () => cursor() === id, 2400, 25);
  const settled = () => ctl("/settled");
  const placeThread = (id: string) => id.split(".")[2];

  seed(`g2 client ${scenario}`);
  await h.start(`g2 host ${scenario}`);
  const ready = await ctl("/ready", "GET") as { created: Record<string, unknown> };
  h.step = "0 birth";
  note("created", ready.created);
  note("the host chain's tip after the history fill", await chaintip());

  if (scenario === "cut") {
    const { t1, t2, t3, t4, P, C, beefs } = cut;
    const id1 = t1.id("hex"), id2 = t2.id("hex"), id3 = t3.id("hex"), id4 = t4.id("hex");
    const submit = (b: Uint8Array) => wfetch(`${base}/@ov/overlay/submit`, { method: "POST", headers: { "content-type": "application/octet-stream" }, body: Buffer.from(b) });
    check("0 history fill: the host chain at F (height 1)", (await chaintip())?.height === 1, await chaintip());

    await S("1 the public submit row: t1", async () => {
      const before = await state("ov");
      const r = await submit(beefs.t1);
      const steak = await r.text();
      check("1 t1 → 200 STEAK tm_demo [0]", r.status === 200 && eq((JSON.parse(steak) as { tm_demo?: { outputsToAdmit?: unknown } }).tm_demo?.outputsToAdmit, [0]), { status: r.status, steak });
      await settled();
      const after = await state("ov");
      note("state", after);
      check("1 one entry", after.entries === before.entries + 1, [before.entries, after.entries]);
      const hs = await holders(id1);
      note("holders t1", hs);
      check("1 the host remembers the holder (chain/tx fact)", eq(hs, ["ov"]), hs);
      const fact = (await events("ov", `overlay/topic/tx/${id1}`)).at(-1);
      check("1 the overlay's admitted fact with its topics", verdictOf(fact) === "admitted" && /tm_demo/.test(JSON.stringify(fact?.record)), fact);
      const seen = await fakes.op("posts");
      const ef = Buffer.from(Transaction.fromBEEF([...beefs.t1]).toEF()).toString("hex");
      const posts = seen.posts as string[];
      note("the fake Arcade's posts", { posts, headers: (seen.postHeaders as Array<Record<string, string>>).map((x) => ({ "x-callbacktoken": x["x-callbacktoken"], "x-fullstatusupdates": x["x-fullstatusupdates"], "content-type": x["content-type"], "x-callbackurl": x["x-callbackurl"] ?? null })) });
      check("1 the chain app's broadcast reached the fake Arcade's POST /tx (t1's EF)", posts.includes(ef), posts);
    });

    await S("2 a double spend: t2", async () => {
      const before = await state("ov");
      const r = await submit(beefs.t2);
      const text = await r.text();
      const j = JSON.parse(text) as { code?: string; description?: string };
      check("2 t2 → 409 ERR_SPENT naming t1", r.status === 409 && j.code === "ERR_SPENT" && !!j.description?.includes(id1), text);
      await settled();
      const after = await state("ov");
      check("2 nothing written (tip, entries, every head unchanged)", eq(before, after), { before, after });
      check("2 t2 not held", eq(await holders(id2), []), await holders(id2));
      check("2 no chain/tx/<t2>", (await events("ov", `chain/tx/${id2}`)).length === 0);
    });

    await S("3 a sync delivery: t3 over host.sock; the sync row not over HTTP", async () => {
      const before = await state("ov");
      const a = await sync("ov", beefs.t3, "sync t3");
      check("3 t3 taken (200)", a.ok && a.status === 200, a);
      const viaHttp = await wfetch(`${base}/@ov/overlay/sync`, { method: "POST", body: Buffer.from(beefs.t3) });
      check("3 /overlay/sync over HTTP → 404", viaHttp.status === 404, viaHttp.status);
      await settled();
      check("3 one entry", (await state("ov")).entries === before.entries + 1);
    });

    await S("3b P+C in one sync delivery; the same again refused", async () => {
      const before = await state("ov");
      const a = await sync("ov", beefs.pc, "sync P+C");
      const body = a.ok ? dagCbor.decode(Buffer.from(a.body, "base64")) : undefined;
      check("3b the sync answer: the subject C admitted", eq(body, { txid: C.id("hex"), verdict: "admitted" }), { a, body });
      await settled();
      const mid = await state("ov");
      check("3b one entry", mid.entries === before.entries + 1, [before.entries, mid.entries]);
      const pf = await events("ov", `overlay/topic/tx/${P.id("hex")}`), cf = await events("ov", `overlay/topic/tx/${C.id("hex")}`);
      check("3b P and C judged and admitted, in the one step", eq(pf.map(verdictOf), ["admitted"]) && eq(cf.map(verdictOf), ["admitted"]) && placeThread(pf[0]!.id) === placeThread(cf[0]!.id), { pf, cf });
      const pOut = (await events("ov", `overlay/topic/output/${P.id("hex")}.0`)).at(-1)?.record as { state?: string; spentBy?: string } | undefined;
      check("3b P:0 spent by C", pOut?.state === "spent" && pOut.spentBy === C.id("hex"), pOut);
      const again = await sync("ov", beefs.pc, "sync P+C again");
      check("3b the repeat refused 409 Judged: C", !again.ok && /^refused: 409 Judged: /.test(again.error) && again.error.includes(C.id("hex")), again);
      await settled();
      const after = await state("ov");
      check("3b the repeat: nothing written (tip, entries, chain/state, overlay/state)", eq(mid, after), { mid, after });
      check("3b no new fact for P or C", (await peek("ov", `overlay/topic/tx/${P.id("hex")}`)).length === 1 && (await peek("ov", `overlay/topic/tx/${C.id("hex")}`)).length === 1);
    });

    await S("4 t1 mined at 2: header 2 streamed, then MINED on Arcade's stream", async () => {
      const s = await fakes.op("stream", { data: hex(cut.headers[2]!) });
      note("tip streams", s.streams);
      await h.until("header 2 taken", async () => (await chaintip())?.height === 2, 2400, 25);
      await settled();
      const ev = await fakes.op("emit", { txid: id1, status: { txStatus: "MINED", merklePath: t1.merklePath!.toHex(), blockHash: blockHash(cut.headers[2]!), blockHeight: 2 } });
      note("emitted", ev);
      await routed(String(ev.id));
      await settled();
      await h.until("t1 mined (the holder forgotten)", async () => (await holders(id1)).length === 0, 2400, 25);
      const tx = (await events("ov", `chain/tx/${id1}`)).at(-1);
      check("4 t1's proof taken: chain/tx/<t1> mined, the holder forgotten", /mined/.test(outcomeOf(tx)) && (await holders(id1)).length === 0, tx);
    });

    await S("4b Arcade's webhook: the same status again (nothing written), a wrong token (401)", async () => {
      const before = await state("ov");
      // Arcade's body for t1's last status, its `timestamp` (the fake's wall clock; it enters no record) pinned.
      const body = { ...(await fakes.op("webhook", { txid: id1 })).body as Record<string, unknown>, timestamp: new Date(cfg.t0).toISOString() };
      const r = await wfetch(`${base}/arc/callback`, { method: "POST", headers: { "content-type": "application/json", authorization: `Bearer ${cfg.arcToken}` }, body: JSON.stringify(body) });
      check("4b the webhook's redelivery → 200", r.status === 200, r.status);
      const bad = await wfetch(`${base}/arc/callback`, { method: "POST", headers: { "content-type": "application/json", authorization: "Bearer nope" }, body: JSON.stringify(body) });
      check("4b a wrong token → 401", bad.status === 401, bad.status);
      await settled();
      check("4b nothing written", eq(before, await state("ov")));
    });

    await S("5 an EARLY proof: t3 MINED at 3 before header 3", async () => {
      const ev = await fakes.op("emit", { txid: id3, status: { txStatus: "MINED", merklePath: t3.merklePath!.toHex(), blockHash: blockHash(cut.headers[3]!), blockHeight: 3 } }).catch((e: Error) => ({ error: e.message }));
      note("emitted", ev);
      if ("error" in ev) { check("5 the fake Arcade took t3 (the chain app broadcast the sync delivery)", false, ev); return; }
      await routed(String(ev.id));
      await settled();
      check("5 early: kept, not taken (still held)", eq(await holders(id3), ["ov"]), await holders(id3));
      await fakes.op("stream", { data: hex(cut.headers[3]!) });
      await h.until("header 3 taken", async () => (await chaintip())?.height === 3, 2400, 25);
      await h.until("t3's early proof taken after its header", async () => { await settled(); return (await holders(id3)).length === 0; }, 2400, 25);
      const tx = (await events("ov", `chain/tx/${id3}`)).at(-1);
      check("5 t3's early proof offered again and taken after header 3", /mined/.test(outcomeOf(tx)), tx);
    });

    await S("6 a rejection: t4 submitted, REJECTED on Arcade's stream → the status service's request", async () => {
      const r = await submit(beefs.t4);
      check("6 t4 → 200", r.status === 200, await r.clone().text());
      await settled();
      const ev = await fakes.op("emit", { txid: id4, status: { txStatus: "REJECTED", extraInfo: "a test" } });
      note("emitted", ev);
      await routed(String(ev.id));
      await settled();
      const tx = (await events("ov", `chain/tx/${id4}`)).at(-1);
      check("6 the chain app took the rejection from the status key", /rejected/.test(outcomeOf(tx)), tx);
    });

    await S("6b the owner's own /chain/rejected: refused 403", async () => {
      const before = await state("ov");
      const a = await owners("ov", "/chain/rejected", { txid: id4, txStatus: "REJECTED" }, "owner /chain/rejected");
      check("6b root is no chain.status holder → 403", !a.ok && /^refused: 403/.test(a.error), a);
      await settled();
      check("6b nothing written", eq(before, await state("ov")));
    });
    h.step = "end";
    run.posts = await fakes.op("posts");
  } else {
    const { R, C1, C2, R2, long, beefOf } = und;
    const facts = async (tx: Transaction) => (await events("ov", `overlay/topic/tx/${tx.id("hex")}`)).map((d) => ({ id: d.id, verdict: verdictOf(d) }));
    const held = async (tx: Transaction) => (await events("ov", `chain/tx/${tx.id("hex")}`)).length > 0;
    check("0 history fill: the host chain at every header", (await chaintip())?.height === und.headers.length - 1, await chaintip());

    await S("1 a mined child before its parent: C1", async () => {
      const before = await state("ov");
      const a = await sync("ov", beefOf(C1), "sync C1");
      await settled();
      check("1 C1 taken, one entry, recorded, undecided", a.ok && (await state("ov")).entries === before.entries + 1 && await held(C1) && eq((await facts(C1)).map((f) => f.verdict), ["undecided"]), a);
    });
    await S("2 its child: C2 (parent held, undecided)", async () => {
      const a = await sync("ov", beefOf(C2), "sync C2");
      await settled();
      check("2 C2 taken, undecided", a.ok && eq((await facts(C2)).map((f) => f.verdict), ["undecided"]), a);
    });
    await S("3 C1 again: refused (ERR_JUDGED)", async () => {
      const before = await state("ov");
      const a = await sync("ov", beefOf(C1), "sync C1 again");
      await settled();
      check("3 C1 again refused 409 Judged, not logged, no new fact", !a.ok && /^refused: 409 Judged: /.test(a.error) && eq(before, await state("ov")) && eq((await facts(C1)).map((f) => f.verdict), ["undecided"]), a);
    });
    await S("4 C1 to the public row of a fresh instance: 422", async () => {
      const before = await state("fresh");
      const r = await wfetch(`${base}/@fresh/overlay/submit`, { method: "POST", headers: { "content-type": "application/octet-stream" }, body: Buffer.from(beefOf(C1)) });
      const text = await r.text();
      await settled();
      check("4 refused 422, nothing written", r.status === 422 && eq(before, await state("fresh")), { status: r.status, text });
    });
    await S("5 the root R: admitted; C1, C2 released", async () => {
      const a = await sync("ov", beefOf(R), "sync R");
      await h.until("C1 and C2 admitted", async () => { await settled(); return verdictOf((await peek("ov", `overlay/topic/tx/${C2.id("hex")}`)).at(-1)) === "admitted"; }, 2400, 25);
      const fr = await facts(R), f1 = await facts(C1), f2 = await facts(C2);
      check("5 R, C1, C2 admitted; C1 and C2 not in R's step", a.ok && fr.at(-1)?.verdict === "admitted" && f1.at(-1)?.verdict === "admitted" && f2.at(-1)?.verdict === "admitted"
        && placeThread(f1.at(-1)!.id) !== placeThread(fr.at(-1)!.id) && placeThread(f2.at(-1)!.id) !== placeThread(fr.at(-1)!.id) && placeThread(f1.at(-1)!.id) !== placeThread(f2.at(-1)!.id), { a, fr, f1, f2 });
    });
    await S(`6 the long chain: ${N} children child-first, then the root R2`, async () => {
      const t0 = Date.now();
      const answers: unknown[] = [];
      let refused = 0;
      for (const tx of [...long].reverse()) {
        const a = await controlRequest(sock, { op: "message", handle: "ov", request: b64(dagCbor.encode(syncRecord(beefOf(tx)))) }, 300_000) as ControlAnswer;
        answers.push(a);
        if (!a.ok) refused++;
      }
      await settled();
      run.timings.deliveredMs = Date.now() - t0;
      note(`the ${N} deliveries' answers (sha256)`, createHash("sha256").update(JSON.stringify(answers)).digest("hex"));
      check(`6 ${N} delivered, all taken, all undecided`, refused === 0 && verdictOf((await peek("ov", `overlay/topic/tx/${long[0]!.id("hex")}`)).at(-1)) === "undecided" && verdictOf((await peek("ov", `overlay/topic/tx/${long.at(-1)!.id("hex")}`)).at(-1)) === "undecided", { refused });
      const t1 = Date.now();
      const a = await sync("ov", beefOf(R2), "sync R2");
      await h.until(`all ${N} released`, async () => { await settled(); return verdictOf((await peek("ov", `overlay/topic/tx/${long.at(-1)!.id("hex")}`)).at(-1)) === "admitted"; }, 60_000, 50);
      run.timings.releasedMs = Date.now() - t1;
      let all = true;
      for (const tx of long) if (verdictOf((await peek("ov", `overlay/topic/tx/${tx.id("hex")}`)).at(-1)) !== "admitted") all = false;
      check(`6 R2 taken; all ${N} released (admitted)`, a.ok && all, a);
      note("the last's facts", await facts(long.at(-1)!));
    });
    h.step = "end";
    run.posts = await fakes.op("posts");
  }

  // stopped; the stores, host.db, the threads' fuel
  await ctl("/stop");
  await h.exited();
  await fakes.stop();
  const spec = kind === "go-pebble" ? `pebble:${join(home, "store.pebble")}` : `sqlite:${join(home, "store.sqlite")}`;
  run.dump = await goDump(spec, [...instances, "host/chain"]);
  if (kind !== "go-pebble") {
    run.tsDump = await tsDump(join(home, "store.sqlite"), instances);
    run.threads = await threadsOf(join(home, "store.sqlite"), "ov");
    if (scenario === "cut") await entryChecks(run, join(home, "store.sqlite"), cut.t1.id("hex"), check);
    else {
      const ids = new Set(und.long.map((x) => x.id("hex")));
      const rj = run.threads.filter((t) => t.fn === "rejudge");
      const longRj = rj.filter((t) => ids.has(String(t.txid)));
      check(`6 one re-judge step per transaction (${N} for the long chain; C1 and C2 one each; none for the refused repeat)`,
        longRj.length === N && rj.length === N + 2 && rj.filter((t) => t.txid === und.C1.id("hex")).length === 1 && rj.filter((t) => t.txid === und.C2.id("hex")).length === 1, { rejudges: rj.length, long: longRj.length });
    }
  }
  const db = new DatabaseSync(join(home, "host.db"), { readOnly: true });
  run.rows = (db.prepare("SELECT * FROM instances ORDER BY handle").all() as Array<Record<string, unknown>>).map((r) => {
    const o: Record<string, unknown> = {};
    for (const [key, v] of Object.entries(r)) if (key !== "created_at") o[key] = typeof v === "string" ? v.split(home).join("<home>") : v;
    return o;
  });
  run.ledger = db.prepare("SELECT instance, caller, op, calls, fuel FROM fuel_ledger ORDER BY instance, caller, op").all();
  const evUrl = fakes.arcade.events;
  run.arc = {
    // (the wall-clock stamps aside: arc.ts and hostdb write new Date() there, not the host's clock)
    stream_cursor: (db.prepare("SELECT stream, last_id FROM stream_cursor ORDER BY stream").all() as Array<Record<string, unknown>>).map((r) => ({ ...r, stream: String(r.stream).split(evUrl).join("<events>") })),
    status_seen: db.prepare("SELECT txid, status FROM status_seen ORDER BY txid, status").all(),
    broadcast_queue: (db.prepare("SELECT txid, hex(body) AS body, instances, attempts, next_at, since, last_error FROM broadcast_queue ORDER BY txid").all()),
  };
  db.close();
  return run;
}

/** Every thread of a set (its args' fn and txid) and each update's fuel, in order (first-cut's rejudges()/maxFuel() read). */
async function threadsOf(dbFile: string, set: string): Promise<Array<{ thread: string; fn?: string; txid?: string; fuel: number[] }>> {
  const st = openStoreFile(`sqlite:${dbFile}#${set}`, { readOnly: true }) as unknown as {
    edges: { query(q: { kind: string }): AsyncIterable<CID> }; chains: { history(th: CID): AsyncIterable<CID> }; get(c: CID): Promise<unknown>; close(): Promise<void> | void;
  };
  const out: Array<{ thread: string; fn?: string; txid?: string; fuel: number[] }> = [];
  try {
    for await (const th of st.edges.query({ kind: "thread" })) {
      const o = await st.get(th) as { args?: unknown };
      let args = o.args as Record<string, unknown> | undefined;
      const link = CID.asCID(args);
      if (link) args = await st.get(link) as Record<string, unknown>;
      const fuel: number[] = [];
      for await (const u of st.chains.history(th)) { if (u.equals(th)) continue; const up = await st.get(u) as { fuel?: number | bigint }; if (up.fuel !== undefined) fuel.push(Number(up.fuel)); }
      out.push({ thread: th.toString(), ...(typeof args?.fn === "string" ? { fn: args.fn } : {}), ...(typeof args?.txid === "string" ? { txid: args.txid } : {}), fuel });
    }
  } finally { await st.close(); }
  return out;
}

/** first-cut's entry checks on t1's submission entry (read from the store): the row, door.chain, door.blocks, the record step. */
async function entryChecks(run: G2Run, dbFile: string, t1: string, check: (n: string, ok: boolean, d?: unknown) => void): Promise<void> {
  const st = openStoreFile(`sqlite:${dbFile}#ov`, { readOnly: true }) as unknown as {
    log: { entries(): AsyncIterable<{ cid: CID; entry: { n: number; door?: { row: Record<string, unknown>; blocks?: CID[]; chain?: Array<Record<string, unknown>> } } }> };
    edges: { query(q: { kind: string }): AsyncIterable<CID> }; chains: { tip(th: CID): Promise<CID> }; get(c: CID): Promise<unknown>; close(): Promise<void> | void;
  };
  try {
    type E = { cid: CID; entry: { n: number; door?: { row: Record<string, unknown>; blocks?: CID[]; chain?: Array<Record<string, unknown>> } } };
    let found: E | undefined;
    const syncs: E[] = [];
    for await (const x of st.log.entries()) {
      if (!found && x.entry.door?.row?.path === "/overlay/submit") found = x;
      if (x.entry.door?.row?.path === "/overlay/sync") syncs.push(x);
    }
    if (!found) { check("1 the submission's entry", false, "none"); return; }
    const recordSteps = async (entry: CID) => {
      const out: string[] = [];
      for await (const th of st.edges.query({ kind: "thread" })) {
        const o = await st.get(th) as { args?: { fn?: unknown }; input?: CID };
        if (o.args?.fn !== "record" || !o.input || !o.input.equals(entry)) continue;
        out.push(String((await st.get(await st.chains.tip(th)) as { state?: string }).state));
      }
      return out;
    };
    // 3b: the P+C entry (the second sync entry): its row names the overlay's recheck; door.chain one envelope; the record step finished.
    const pc = syncs[1];
    check("3b the P+C entry: /overlay/sync with the overlay's recheck (overlay.overlay.unjudged), door.chain one envelope, the chain app's record step finished",
      !!pc && pc.entry.door?.row.recheck === "overlay.overlay.unjudged" && pc.entry.door?.chain?.length === 1 && eq(await recordSteps(pc.cid), ["finished"]), pc && { row: pc.entry.door?.row, chain: pc.entry.door?.chain?.length, syncs: syncs.length });
    const door = found.entry.door!;
    const env = door.chain?.[0];
    const verdicts: string[] = [];
    for (const c of door.blocks ?? []) {
      if (c.code !== 0x71) continue;
      const v = await st.get(c).catch(() => undefined) as { kind?: string; txid?: unknown } | undefined;
      if (v?.kind === "submit") verdicts.push(String(v.txid));
    }
    const steps = await recordSteps(found.cid);
    check("1 the entry: /overlay/submit, no recheck, door.chain one envelope (its pointer record among door.blocks), the overlay's verdict for t1 in door.blocks, the chain app's record step finished",
      door.row.recheck === undefined && door.chain?.length === 1 && !!env && (door.blocks ?? []).some((c) => c.equals(env.beef as CID)) && eq(verdicts, [t1]) && eq(steps, ["finished"]),
      { row: door.row, chain: door.chain?.length, verdicts, steps });
  } finally { await st.close(); }
  void run;
}

// ------------------------------------------------------------------ the runs and the comparison
const engines = (process.env.G2_ENGINES ?? "sqlite,pebble").split(",").filter(Boolean);
const scenarios = (process.env.G2_RUNS ?? "cut,undecided").split(",").filter(Boolean) as Array<"cut" | "undecided">;
const runs: G2Run[] = [];
const differences: Array<{ run: string; where: string; node: unknown; go: unknown }> = [];
for (const sc of scenarios) {
  const node = await hostRun("node", sc);
  runs.push(node);
  console.log(`${sc} node: ${node.exchanges.length} exchanges, ${node.notes.length} notes, checks ${node.checks.filter((c) => c.ok).length}/${node.checks.length}${node.timings.deliveredMs !== undefined ? `, delivered ${node.timings.deliveredMs} ms, released ${node.timings.releasedMs} ms` : ""}`);
  for (const e of engines) {
    const r = await hostRun(e === "pebble" ? "go-pebble" : "go-sqlite", sc);
    runs.push(r);
    console.log(`${sc} ${r.kind}: ${r.exchanges.length} exchanges, ${r.notes.length} notes, checks ${r.checks.filter((c) => c.ok).length}/${r.checks.length}${r.timings.deliveredMs !== undefined ? `, delivered ${r.timings.deliveredMs} ms, released ${r.timings.releasedMs} ms` : ""}`);
    const d = (where: string, a: unknown, b: unknown) => { if (!eq(sortKeys(a), sortKeys(b))) differences.push({ run: `${sc} ${r.kind}`, where, node: a, go: b }); };
    compareExchanges(node, r, base, d);
    d("notes", node.notes, r.notes);
    d("checks (pass/fail per case)", node.checks.filter((c) => !storeCheck(c.case)).map((c) => [c.case, c.ok]), r.checks.filter((c) => !storeCheck(c.case)).map((c) => [c.case, c.ok]));
    for (const set of Object.keys(node.dump)) d(`store ${set} (Go reader)`, node.dump[set], r.dump[set]);
    if (r.tsDump) for (const set of Object.keys(node.tsDump!)) d(`store ${set} (TS reader)`, node.tsDump![set], r.tsDump[set]);
    d("host.db instances (created_at aside; the store column as the host's store)", rowsOf(node), rowsOf(r));
    d("the fuel ledger (updated_at aside)", node.ledger, r.ledger);
    for (const t of Object.keys(node.arc)) d(`host.db ${t}`, node.arc[t], r.arc[t]);
    d("what the fakes saw (posts, their headers, the stream connects, the chaintracks paths asked, the txs)", fakeView(node.posts), fakeView(r.posts));
    if (r.threads) {
      // fuel, step for step: the first thread/step whose fuel differs
      const byThread = new Map(node.threads!.map((t) => [t.thread, t]));
      d("threads (the same set of threads)", node.threads!.map((t) => t.thread).sort(), r.threads.map((t) => t.thread).sort());
      for (const t of r.threads) {
        const a = byThread.get(t.thread);
        if (!a) continue;
        for (let i = 0; i < Math.max(a.fuel.length, t.fuel.length); i++) if (a.fuel[i] !== t.fuel[i]) { d(`FUEL thread ${t.thread} (${t.fn ?? ""} ${t.txid ?? ""}) step ${i}`, a.fuel[i] ?? null, t.fuel[i] ?? null); break; }
      }
    }
  }
}
for (const node of runs.filter((r) => r.kind === "node")) {
  for (const set of Object.keys(node.tsDump ?? {})) {
    const g = node.dump[set] as Record<string, unknown> | null, t = node.tsDump![set] as Record<string, unknown>;
    const { bundle: _b, ...gx } = g ?? {};
    if (!eq(sortKeys(gx), sortKeys(t))) differences.push({ run: `${node.scenario} node`, where: `store ${set}: Go reader vs TS reader`, node: t, go: gx });
  }
}
/** The checks made on the store after the run with the TypeScript reader (SQLite homes only; a Pebble home is equal by its bytes). */
function storeCheck(name: string): boolean { return name.startsWith("1 the entry") || name.startsWith("3b the P+C entry") || name.startsWith("6 one re-judge"); }
function fakeView(p: Record<string, unknown> | undefined) {
  if (!p) return null;
  const strip = (h: Record<string, string>) => ({ "x-callbacktoken": h["x-callbacktoken"], "x-fullstatusupdates": h["x-fullstatusupdates"], "content-type": h["content-type"], "x-callbackurl": h["x-callbackurl"] ?? null });
  return { posts: p.posts, postHeaders: (p.postHeaders as Array<Record<string, string>>).map(strip), connects: p.connects, gets: p.gets, asked: p.asked, txs: p.txs };
}

const failed = runs.flatMap((r) => r.checks.filter((c) => !c.ok));
const fuelOf = (r: G2Run) => r.threads ? { threads: r.threads.length, steps: r.threads.reduce((n, t) => n + t.fuel.length, 0), max: Math.max(0, ...r.threads.flatMap((t) => t.fuel)), maxRejudge: Math.max(0, ...r.threads.filter((t) => t.fn === "rejudge").flatMap((t) => t.fuel)) } : null;
const summary = {
  port: PORT, sdk, engines, scenarios, N,
  cases: Object.fromEntries(runs.map((r) => [`${r.scenario} ${r.kind}`, `${r.checks.filter((c) => c.ok).length}/${r.checks.length}`])),
  stateCIDs: Object.fromEntries(runs.map((r) => [`${r.scenario} ${r.kind}`, Object.fromEntries(Object.keys(r.dump).map((s) => [s, (r.dump[s] as { state?: string } | null)?.state ?? null]))])),
  logLengths: Object.fromEntries(runs.map((r) => [`${r.scenario} ${r.kind}`, Object.fromEntries(Object.keys(r.dump).map((s) => [s, ((r.dump[s] as { log?: unknown[] } | null)?.log ?? []).length]))])),
  bundles: Object.fromEntries(runs.map((r) => [`${r.scenario} ${r.kind}`, Object.fromEntries(Object.keys(r.dump).map((s) => [s, (r.dump[s] as { bundle?: string } | null)?.bundle ?? null]))])),
  timings: Object.fromEntries(runs.filter((r) => r.timings.deliveredMs !== undefined).map((r) => [r.kind, r.timings])),
  fuel: Object.fromEntries(runs.map((r) => [`${r.scenario} ${r.kind}`, fuelOf(r)])),
  exchanges: Object.fromEntries(runs.map((r) => [`${r.scenario} ${r.kind}`, r.exchanges.length])),
  failed,
  differences: differences.length,
};
const outFile = process.env.G2_OUT ?? join(work, "results.json");
writeFileSync(outFile, `${JSON.stringify({ summary, differences, runs }, null, 1)}\n`);
console.log(JSON.stringify(summary, null, 1));
for (const x of differences.slice(0, 40)) console.log(`DIFFERENT ${x.run}: ${x.where}\n  node: ${JSON.stringify(x.node)?.slice(0, 600)}\n  go:   ${JSON.stringify(x.go)?.slice(0, 600)}`);
for (const c of failed) console.log(`FAILED ${c.scenario} ${c.run}: ${c.case}\n  ${c.detail ?? ""}`);
const green = !differences.length && !failed.length;
console.log(`${green ? "G2 EQUAL" : "G2 NOT EQUAL"}: ${runs.map((r) => `${r.scenario}/${r.kind}`).join(", ")} · results in ${outFile}`);
if (!process.env.G2_KEEP) { for (const r of runs) rmSync(r.home, { recursive: true, force: true }); }
process.exit(green ? 0 : 1);

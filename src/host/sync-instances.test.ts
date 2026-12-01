// Host-to-host overlay sync when the answering host carries SEVERAL instances (2026-11-30): the defect of
// plans/skein-next/verify-sync-routing-2026-11-30.md — on /skein/request/1.0.0 a node carrying two instances
// answered every sync request 404 "this node carries 2 instances: name one" — fixed by sync asking an ordinary
// HTTP request over a direct connection, `POST /<app>/syncFrame` with `X-Topics: <topic>`, which the answering
// host routes by the same topic routing a public submit uses (David, plan-http-over-libp2p Q1).
//
// Two hosts on loopback, Open Exchange's shape: a token instance (1Color, topic tm_color_<id>) beside a
// `discovery` instance (topic tm_color), in BOTH key modes — one-key (every instance on the host's one node,
// one peer ID) and master-key (a node per instance). Host 1 holds the deploy (mined) and a transfer
// (unmined); host 2 holds nothing: the reconcile asks the locator, the admitted ranges, each missing
// transaction, the tail. Then host 1 admits another transaction: its announcement makes host 2 fetch it.
// Every request host 2 sends is POST /1color/syncFrame with X-Topics, answered 200.
// Apps from the sibling worktrees (as first-cut.test.ts), fixtures from skein-amm v0.55.1 (git show).

import { test } from "node:test";
import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import { createHash } from "node:crypto";
import { existsSync } from "node:fs";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";
import { MerklePath, Transaction } from "@bsv/sdk";
import * as dagCbor from "@ipld/dag-cbor";
import { REGTEST_GENESIS } from "./fake-teranode.ts";
import { imageTree, testHost, until } from "./testhost.ts";

const AGENT_ENV = join(dirname(fileURLToPath(import.meta.url)), "../../..");
const CHAIN_DIR = process.env.SKEIN_CHAIN_DIR ?? join(AGENT_ENV, "wt-skein-chain-next");
const COLOR_DIR = process.env.SKEIN_COLOR_DIR ?? join(AGENT_ENV, "wt-skein-mandala-next");
const AMM_REPO = process.env.SKEIN_AMM_REPO ?? join(AGENT_ENV, "skein-amm");
const vectors = existsSync(AMM_REPO) ? spawnSync("git", ["-C", AMM_REPO, "show", "v0.55.1:src/fixtures/vectors.zig"], { encoding: "utf8", maxBuffer: 1 << 26 }).stdout : "";
const skip = (!existsSync(join(CHAIN_DIR, "bin/chain.wasm")) || !existsSync(join(COLOR_DIR, "bin/overlay.wasm")) || !vectors) && "the chain app, the 1Color app or skein-amm's fixtures not here (SKEIN_CHAIN_DIR, SKEIN_COLOR_DIR, SKEIN_AMM_REPO)";

// ---------------- fixtures: a deploy and three transactions after it, each mined in its own regtest block
type Tx = InstanceType<typeof Transaction>;
const vec = (name: string) => { const m = new RegExp(`pub const ${name} = "([0-9a-f]*)";`).exec(vectors); if (!m) throw new Error(`no vector ${name}`); return m[1]!; };
const names = ["fund", "token_deploy", "pool_deploy", "swap_bsv_in", "swap_tokens_in"] as const;
const tx = skip ? undefined : Object.fromEntries(names.map((n) => [n, Transaction.fromHex(vec(n))])) as Record<(typeof names)[number], Tx>;
const sha256d = (b: Uint8Array) => createHash("sha256").update(createHash("sha256").update(b).digest()).digest();
const internal = (hex: string) => Buffer.from(hex, "hex").reverse();
const TARGET = 0x7fffffn << BigInt(8 * (0x20 - 3));
function mine(prev: Uint8Array, merkleRoot: Uint8Array, time: number): Uint8Array {
  const h = Buffer.alloc(80);
  h.writeInt32LE(1, 0); Buffer.from(prev).copy(h, 4); Buffer.from(merkleRoot).copy(h, 36); h.writeUInt32LE(time, 68); h.writeUInt32LE(0x207fffff, 72);
  for (let nonce = 0; ; nonce++) { h.writeUInt32LE(nonce, 76); if (BigInt("0x" + Buffer.from(sha256d(h)).reverse().toString("hex")) <= TARGET) return new Uint8Array(h); }
}
const headers: Uint8Array[] = [new Uint8Array(REGTEST_GENESIS)];
if (tx) {
  const byId = new Map<string, Tx>(Object.values(tx).map((x) => [x.id("hex"), x]));
  for (const x of Object.values(tx)) for (const i of x.inputs) i.sourceTransaction = byId.get(i.sourceTXID ?? "") ?? i.sourceTransaction;
  for (const x of [tx.fund, tx.token_deploy, tx.pool_deploy, tx.swap_bsv_in, tx.swap_tokens_in]) {
    const height = headers.length;
    const cb = createHash("sha256").update(`sync-instances coinbase ${height}`).digest("hex");
    x.merklePath = new MerklePath(height, [[{ offset: 0, hash: cb }, { offset: 1, hash: x.id("hex"), txid: true }]]);
    headers.push(mine(sha256d(headers.at(-1)!), sha256d(Buffer.concat([internal(cb), internal(x.id("hex"))])), 1_790_400_000 + height * 600));
  }
}
/** A transaction's BEEF with its proof (mined). */
const mined = (x: Tx) => { const y = Transaction.fromHex(x.toHex()); y.merklePath = x.merklePath; return Uint8Array.from(y.toBEEF()); };
/** Its BEEF without its own proof (unmined; its parents' proofs kept). */
const unmined = (x: Tx) => { const m = x.merklePath; x.merklePath = undefined; try { return Uint8Array.from(x.toBEEF()); } finally { x.merklePath = m; } };

const ROOT_ROWS = [
  { kind: "request", path: "/submit", role: "anyone", checks: ["chain.beef", "1color.overlay.admits"], handler: "1color.overlay.submit" },
  { kind: "read", path: "/lookup", role: "anyone", handler: "1color.overlay.lookup" },
];

for (const mode of ["one-key", "master-key"] as const) {
  test(`sync between two hosts, each carrying a token instance AND a discovery instance (${mode}): the locator, the admitted ranges, each transaction, the tail and an announced fetch all reach the token instance by X-Topics`, { skip, timeout: 300_000 }, async (t) => {
    const { token_deploy: deploy, pool_deploy: transfer, swap_bsv_in: later } = tx!;
    const ID = `${deploy.id("hex")}_0`;
    const TOPIC = `tm_color_${ID}`, LOOKUP = `ls_color_${ID}`;

    const build = async (seed: Array<[Tx, "mined" | "unmined"]>) => {
      const h = await testHost(t, { libp2p: mode === "one-key" ? "one-key" : true, network: "regtest", genesis: { defaults: { walletNetwork: "regtest" } } });
      await h.instance(ID, await imageTree(join(h.home, "img-token"), { apps: [CHAIN_DIR, COLOR_DIR], appRoutes: ROOT_ROWS }));
      await h.instance("discovery", await imageTree(join(h.home, "img-discovery"), { apps: [CHAIN_DIR, COLOR_DIR], appRoutes: ROOT_ROWS }));
      // The names the host holds for its instances (Open Exchange's createInstance `topics`): what the topic routing reads.
      h.db.setTopics(ID, [TOPIC, LOOKUP]);
      h.db.setTopics("discovery", ["tm_color", "ls_color"]);
      await h.router.start();
      await h.router.takeHeaders(headers, 0);
      await h.router.settled();
      for (const [handle, topic, lookup] of [[ID, TOPIC, LOOKUP], ["discovery", "tm_color", "ls_color"]] as const) {
        await h.router.hydrate(handle);
        assert.equal((await h.request(handle, "POST", "/1color/register", { topic, program: "color-topic" })).answer.status, 200);
        assert.equal((await h.request(handle, "POST", "/1color/registerLookup", { service: lookup, program: "color-lookup", topics: [topic] })).answer.status, 200);
      }
      await h.router.settled();
      for (const [x, how] of seed) {
        if (how === "mined") assert.equal((await h.router.submitBeef(ID, "/1color/sync", mined(x))).verdict, "accept");
        else assert.equal((await fetch(`${h.base}/submit`, { method: "POST", headers: { "content-type": "application/octet-stream", "x-topics": TOPIC }, body: Buffer.from(unmined(x)) })).status, 200);
      }
      await h.router.settled();
      return h;
    };
    const holds = async (h: Awaited<ReturnType<typeof build>>, x: Tx) => (await h.router.events.read(ID, { name: `1color/topic/tx/${x.id("hex")}` }))
      .some((d: { data: string }) => (JSON.parse(d.data) as { verdict?: string }).verdict === "admitted");

    const h1 = await build([[deploy, "mined"], [transfer, "unmined"]]);
    const h2 = await build([]);
    const p1 = h1.router.p2p!;
    if (mode === "one-key") {
      assert.deepEqual(p1.handlesOn(ID).sort(), ["discovery", ID].sort(), "one node carries both instances (the case that answered 404)");
      assert.equal(p1.peerId(ID), p1.peerId("discovery"));
    } else {
      assert.deepEqual(p1.handlesOn(ID), [ID], "a node per instance");
      assert.notEqual(p1.peerId(ID), p1.peerId("discovery"));
    }
    assert.ok(await holds(h1, deploy) && await holds(h1, transfer), "host 1 holds the deploy (mined) and the transfer (unmined)");
    assert.ok(!(await holds(h2, deploy)), "host 2 holds nothing");

    // Every request host 2 sends to a peer, as the peer's host sees it.
    const sent: string[] = [];
    const p2 = h2.router.p2p!;
    const fetchOrig = p2.fetch.bind(p2);
    p2.fetch = async (handle, peer, url, init = {}) => {
      const r = await fetchOrig(handle, peer, url, init);
      const hs = new Headers(init.headers as HeadersInit);
      let kind = "?";
      try { kind = String((dagCbor.decode(init.body as Uint8Array) as { kind?: unknown }).kind); } catch { /* not a frame */ }
      sent.push(`${init.method ?? "GET"} ${String(url)} x-topics=${hs.get("x-topics")} ${kind} → ${r.status}`);
      return r;
    };
    const peer1 = p1.peerId(ID);
    await p2.connect(ID, peer1, p1.addrs(ID));

    // The reconcile (as a start asks a peer the topic's beats came from): locator, admitted ranges, each transaction, the tail.
    h2.router.sync!.reconnect(ID, "1color", TOPIC, peer1);
    await until("host 2 holds the deploy and the transfer", async () => (await holds(h2, deploy)) && (await holds(h2, transfer)) || undefined, 60_000);
    await h2.router.settled();
    const kinds = new Set(sent.map((s) => s.split(" ")[3]));
    for (const k of ["locator", "admitted", "tx", "tail"]) assert.ok(kinds.has(k), `asked ${k} (${sent.join(" | ")})`);

    // The announcement: host 1 admits another transaction; its gossip `admit` makes host 2 fetch it from host 1.
    await new Promise((r) => setTimeout(r, 6_000)); // a GossipSub heartbeat or two: host 2 in host 1's mesh for the topic
    const s = await fetch(`${h1.base}/submit`, { method: "POST", headers: { "content-type": "application/octet-stream", "x-topics": TOPIC }, body: Buffer.from(mined(later)) });
    assert.equal(s.status, 200, `host 1 admits it (${await s.text()})`);
    await until("host 2 holds the announced transaction", async () => (await holds(h2, later)) || undefined, 60_000);

    if (process.env.SYNC_SENT) console.log(`${mode}: handles on host 1's node of ${ID.slice(0, 8)}…: ${JSON.stringify(p1.handlesOn(ID).map((x) => x.slice(0, 12)))}\n  ${sent.join("\n  ").replaceAll(ID, "<id>")}`);
    assert.ok(sent.length >= 5, `requests sent: ${sent.length}`);
    for (const line of sent) assert.match(line, new RegExp(`^POST /1color/syncFrame x-topics=${TOPIC} \\w+ → 200$`), "every sync request: POST /1color/syncFrame, X-Topics the token's topic, answered 200");
    assert.ok(!h1.lines.some((l) => /carries \d+ instances|name one/.test(l)), "no 'name one' refusal on host 1");
  });
}

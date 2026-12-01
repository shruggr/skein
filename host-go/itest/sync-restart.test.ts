// G3's restart case (plan-go-host-g3-g5.md G3, written as a NEW file: no test under src/ is edited): two hosts on
// loopback, each carrying a token instance (1Color) and `discovery` as sync-instances.test.ts sets them up, in BOTH
// key modes. Each host is STOPPED in turn while the other admits a transaction, then restarted over its home
// (`reuse`): at its load it asks the peers its host.db remembers (router.ts askKnownPeers: the peers whose beats it
// kept, topic_peers) and pulls what it missed — no call from the test. Then the catch-up: a host stopped with its
// announcement number moved back (what a crash before the publishes leaves), restarted → it publishes what was
// owed (router.ts catchUpAnnouncements). Written against the Node host first (SKEIN_TEST_HOSTS=node,node); run
// through the --import hook in every mix (SKEIN_TEST_HOSTS=go,go | go,node | node,go: per test, host 1 then host 2).
//
// The waits for a beat are REAL beats: the 1Color overlay beacons every 120 s and its first beat leaves at the
// declare, before the hosts are connected (build-GHW.md finding 3), so a host remembers its peer only at the
// peer's next beat — up to ~2 minutes, twice per key mode (once at the start, once after a restart: new ports).
//
//   SKEIN_GO_HOST_BIN=host-go/bin/skein-host-linux-amd64 SKEIN_TEST_HOSTS=go,node node --experimental-strip-types \
//     --no-warnings --import ./host-go/itest/use-go-host.ts --test host-go/itest/sync-restart.test.ts

import { test } from "node:test";
import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import { createHash } from "node:crypto";
import { existsSync } from "node:fs";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";
import { MerklePath, Transaction } from "@bsv/sdk";
import { REGTEST_GENESIS } from "../../src/host/fake-teranode.ts";
import { imageTree, testHost, until } from "../../src/host/testhost.ts";

const AGENT_ENV = join(dirname(fileURLToPath(import.meta.url)), "../../..");
const CHAIN_DIR = process.env.SKEIN_CHAIN_DIR ?? join(AGENT_ENV, "wt-skein-chain-next");
const COLOR_DIR = process.env.SKEIN_COLOR_DIR ?? join(AGENT_ENV, "wt-skein-mandala-next");
const AMM_REPO = process.env.SKEIN_AMM_REPO ?? join(AGENT_ENV, "skein-amm");
const vectors = existsSync(AMM_REPO) ? spawnSync("git", ["-C", AMM_REPO, "show", "v0.55.1:src/fixtures/vectors.zig"], { encoding: "utf8", maxBuffer: 1 << 26 }).stdout : "";
const skip = (!existsSync(join(CHAIN_DIR, "bin/chain.wasm")) || !existsSync(join(COLOR_DIR, "bin/overlay.wasm")) || !vectors) && "the chain app, the 1Color app or skein-amm's fixtures not here (SKEIN_CHAIN_DIR, SKEIN_COLOR_DIR, SKEIN_AMM_REPO)";

// ---------------- fixtures (sync-instances.test.ts's): a deploy and the transactions after it, each mined in its own regtest block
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

const ROOT_ROWS = [
  { kind: "request", path: "/submit", role: "anyone", checks: ["chain.beef", "1color.overlay.admits"], handler: "1color.overlay.submit" },
  { kind: "read", path: "/lookup", role: "anyone", handler: "1color.overlay.lookup" },
];
const BEAT_WAIT = 200_000; // the overlay's 120 s beacon, with room

for (const mode of ["one-key", "master-key"] as const) {
  test(`a host stopped while its peer admits catches up at its restart from the peers it remembers, each host in turn; the catch-up publishes what was owed (${mode})`, { skip, timeout: 900_000 }, async (t) => {
    const { token_deploy: deploy, pool_deploy: transfer, swap_bsv_in: x1, swap_tokens_in: x2 } = tx!;
    const ID = `${deploy.id("hex")}_0`;
    const TOPIC = `tm_color_${ID}`, LOOKUP = `ls_color_${ID}`;
    const opts = { libp2p: mode === "one-key" ? "one-key" as const : true, network: "regtest", genesis: { defaults: { walletNetwork: "regtest" } } };
    type Host = Awaited<ReturnType<typeof testHost>>;

    const build = async (seed: Tx[]) => {
      const h = await testHost(t, opts);
      await h.instance(ID, await imageTree(join(h.home, "img-token"), { apps: [CHAIN_DIR, COLOR_DIR], appRoutes: ROOT_ROWS }));
      await h.instance("discovery", await imageTree(join(h.home, "img-discovery"), { apps: [CHAIN_DIR, COLOR_DIR], appRoutes: ROOT_ROWS }));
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
      for (const x of seed) assert.equal((await h.router.submitBeef(ID, "/1color/sync", mined(x))).verdict, "accept");
      await h.router.settled();
      return h;
    };
    /** The host restarted over its own home and keys (its process or Router stopped first). */
    const restart = async (h: Host) => {
      await h.router.stop();
      const r = await testHost(t, { ...opts, ownerKey: h.ownerKey, reuse: { home: h.home, keyOf: h.keyOf } });
      await r.router.start();
      return r;
    };
    const holds = async (h: Host, x: Tx) => (await h.router.events.read(ID, { name: `1color/topic/tx/${x.id("hex")}` }))
      .some((d: { data: string }) => (JSON.parse(d.data) as { verdict?: string }).verdict === "admitted");
    /** `h` remembers `other`'s node for the token's topic from a beat kept after `since` (host.db topic_peers). */
    const remembers = (h: Host, other: Host, since: number, what: string) =>
      until(what, async () => h.db.topicPeers(ID, TOPIC).some((r) => r.peer === other.router.p2p!.peerId(ID) && r.lastSeen >= since) || undefined, BEAT_WAIT);
    const submit = async (h: Host, x: Tx) => {
      const s = await fetch(`${h.base}/submit`, { method: "POST", headers: { "content-type": "application/octet-stream", "x-topics": TOPIC }, body: Buffer.from(mined(x)) });
      assert.equal(s.status, 200, `admitted (${await s.text()})`);
      await h.router.settled();
    };

    let h1 = await build([deploy, transfer]);
    let h2 = await build([]);
    // The two meet; host 2 reconciles from host 1 (as sync-instances does), so both hold the deploy and the transfer.
    const t0 = Date.now();
    await h2.router.p2p!.connect(ID, h1.router.p2p!.peerId(ID), h1.router.p2p!.addrs(ID));
    h2.router.sync!.reconnect(ID, "1color", TOPIC, h1.router.p2p!.peerId(ID));
    await until("host 2 holds the deploy and the transfer", async () => (await holds(h2, deploy)) && (await holds(h2, transfer)) || undefined, 60_000);
    // Each remembers the other from a beat (what a restart asks first).
    await remembers(h1, h2, t0, "host 1 remembers host 2 from its beats");
    await remembers(h2, h1, t0, "host 2 remembers host 1 from its beats");
    console.log(`${mode}: both remember each other after ${Date.now() - t0} ms`);

    // Host 2 stopped; host 1 admits x1; host 2 restarted → it asks host 1 at its load and pulls x1, with no call.
    await h2.router.stop();
    await submit(h1, x1);
    assert.ok(await holds(h1, x1));
    const t1 = Date.now();
    h2 = await restart(h2);
    await until("host 2, restarted, holds what host 1 admitted while it was down", async () => (await holds(h2, x1)) || undefined, 60_000);
    console.log(`${mode}: host 2 caught up ${Date.now() - t1} ms after its restart`);

    // Host 1 must know host 2 as it is now (a restart listens on new ports; Node's test host takes a new peer key): a beat after the restart.
    const t2 = Date.now();
    await remembers(h1, h2, t1, "host 1 remembers the restarted host 2 from its beats");
    console.log(`${mode}: host 1 remembers the restarted host 2 after ${Date.now() - t2} ms`);

    // Host 1 stopped; host 2 admits x2 (x1's child); host 1 restarted → it asks host 2 at its load and pulls x2.
    await h1.router.stop();
    await submit(h2, x2);
    assert.ok(await holds(h2, x2));
    const t3 = Date.now();
    h1 = await restart(h1);
    await until("host 1, restarted, holds what host 2 admitted while it was down", async () => (await holds(h1, x2)) || undefined, 60_000);
    console.log(`${mode}: host 1 caught up ${Date.now() - t3} ms after its restart`);

    // The catch-up: host 1 stopped with its number moved back to its first fact (an admission owed), restarted →
    // at its load it publishes the admissions after it on the topic, and the number moves on.
    const facts = await h1.router.events.read(ID, { name: "1color/topic/tx/", prefix: true });
    assert.ok(facts.length >= 4, `host 1's facts: ${facts.length}`);
    const first = facts[0]!.id;
    await h1.router.stop();
    h1.db.setAnnounced(ID, first);
    h1 = await restart(h1);
    await until("host 1's catch-up publishes what was owed", async () => (h1.lines.some((l) => l.startsWith(`[${ID}] gossip: the catch-up announced `) && l.endsWith(` after ${first}`)) && h1.lines.some((l) => l.startsWith(`[${ID}] gossip: `) && l.includes(` admit published on ${TOPIC} `))) || undefined, 30_000);
    await h1.router.settled();
    assert.notEqual(h1.db.get(ID)!.announced, first, "the number moved past what the catch-up published");
    if (process.env.SYNC_SENT) console.log(`${mode}: ${h1.lines.filter((l) => l.includes("catch-up") || l.includes("admit published")).join("\n  ")}`);

    // Both hosts hold every transaction.
    for (const x of [deploy, transfer, x1, x2]) for (const [n, h] of [["1", h1], ["2", h2]] as const) assert.ok(await holds(h, x), `host ${n} holds ${x.id("hex").slice(0, 8)}`);
  });
}

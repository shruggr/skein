// GHW's Go-to-Go fixture (plan-go-host-g3-g5.md D "GHW": a Go host against a Go host on loopback): the transactions
// and headers sync-instances.test.ts builds — skein-amm v0.55.1's token deploy and the transactions after it, each
// mined in its own regtest block — written for compose/gotogo_test.go, which composes two Go hosts in one process.
// Calls nothing of the Node host but its fixture helpers (fake-teranode.ts REGTEST_GENESIS).
//
//   node --experimental-strip-types --no-warnings host-go/fixtures/sync-pair.ts      → host-go/testdata/gen/syncpair/fixture.json

import { spawnSync } from "node:child_process";
import { createHash } from "node:crypto";
import { existsSync, mkdirSync, writeFileSync } from "node:fs";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";
import { MerklePath, Transaction } from "@bsv/sdk";
import { REGTEST_GENESIS } from "../../src/host/fake-teranode.ts";

const HERE = dirname(fileURLToPath(import.meta.url));
const AGENT_ENV = join(HERE, "../../..");
const AMM_REPO = process.env.SKEIN_AMM_REPO ?? join(AGENT_ENV, "skein-amm");
if (!existsSync(AMM_REPO)) { console.error(`no skein-amm at ${AMM_REPO} (SKEIN_AMM_REPO)`); process.exit(1); }
const vectors = spawnSync("git", ["-C", AMM_REPO, "show", "v0.55.1:src/fixtures/vectors.zig"], { encoding: "utf8", maxBuffer: 1 << 26 }).stdout;
type Tx = InstanceType<typeof Transaction>;
const vec = (name: string) => { const m = new RegExp(`pub const ${name} = "([0-9a-f]*)";`).exec(vectors); if (!m) throw new Error(`no vector ${name}`); return m[1]!; };
const names = ["fund", "token_deploy", "pool_deploy", "swap_bsv_in", "swap_tokens_in"] as const;
const tx = Object.fromEntries(names.map((n) => [n, Transaction.fromHex(vec(n))])) as Record<(typeof names)[number], Tx>;
const sha256d = (b: Uint8Array) => createHash("sha256").update(createHash("sha256").update(b).digest()).digest();
const internal = (hex: string) => Buffer.from(hex, "hex").reverse();
const TARGET = 0x7fffffn << BigInt(8 * (0x20 - 3));
function mine(prev: Uint8Array, merkleRoot: Uint8Array, time: number): Uint8Array {
  const h = Buffer.alloc(80);
  h.writeInt32LE(1, 0); Buffer.from(prev).copy(h, 4); Buffer.from(merkleRoot).copy(h, 36); h.writeUInt32LE(time, 68); h.writeUInt32LE(0x207fffff, 72);
  for (let nonce = 0; ; nonce++) { h.writeUInt32LE(nonce, 76); if (BigInt("0x" + Buffer.from(sha256d(h)).reverse().toString("hex")) <= TARGET) return new Uint8Array(h); }
}
const headers: Uint8Array[] = [new Uint8Array(REGTEST_GENESIS)];
const byId = new Map<string, Tx>(Object.values(tx).map((x) => [x.id("hex"), x]));
for (const x of Object.values(tx)) for (const i of x.inputs) i.sourceTransaction = byId.get(i.sourceTXID ?? "") ?? i.sourceTransaction;
for (const x of [tx.fund, tx.token_deploy, tx.pool_deploy, tx.swap_bsv_in, tx.swap_tokens_in]) {
  const height = headers.length;
  const cb = createHash("sha256").update(`sync-instances coinbase ${height}`).digest("hex");
  x.merklePath = new MerklePath(height, [[{ offset: 0, hash: cb }, { offset: 1, hash: x.id("hex"), txid: true }]]);
  headers.push(mine(sha256d(headers.at(-1)!), sha256d(Buffer.concat([internal(cb), internal(x.id("hex"))])), 1_790_400_000 + height * 600));
}
const hex = (b: Uint8Array | number[]) => Buffer.from(b).toString("hex");
const mined = (x: Tx) => { const y = Transaction.fromHex(x.toHex()); y.merklePath = x.merklePath; return hex(y.toBEEF()); };
const unmined = (x: Tx) => { const m = x.merklePath; x.merklePath = undefined; try { return hex(x.toBEEF()); } finally { x.merklePath = m; } };
const out = {
  id: `${tx.token_deploy.id("hex")}_0`,
  headers: headers.map(hex),
  txs: Object.fromEntries(names.map((n) => [n, { txid: tx[n].id("hex"), mined: mined(tx[n]), unmined: unmined(tx[n]) }])),
};
const dir = join(HERE, "../testdata/gen/syncpair");
mkdirSync(dir, { recursive: true });
writeFileSync(join(dir, "fixture.json"), JSON.stringify(out, null, 1) + "\n");
console.log(`sync-pair: ${headers.length} headers, ${names.length} transactions → ${join(dir, "fixture.json")}`);

// G0-INT (plan-go-host.md D "G0-INT"): kernel.js's replay of every instance set of a SQLite home — the
// Node side of "Replay … → the same report", both ways:
//   - a Node-written home (keep-home.ts's store.sqlite, or .gz): the reports are written for the Go
//     test (host-go/g0) to replay the same sets into fresh sets of both Go engines and compare;
//   - a Go-written home (kernel TestCases/sqlite with SKEIN_G0_HOMES): beside its go-replays.json —
//     the reports are compared with Go's here, and a difference exits 1.
// Each instance set (a set with a `state` pointer; not host/chain, not Go's replay/<set> destinations)
// is replayed as kernel.js replayInto does: the source the set read-only (SqliteSetStore: the chain
// exception), the destination a fresh MemoryStore reading the home's host/chain set, the source's raw
// (0x55) blocks put there first, then skein_replay.
//
//   node --experimental-strip-types --no-warnings host-go/fixtures/replay-home.ts [--out <dir>] <home>…
// writes <out or home>/<home name>/node-replays.json ([{set, report}], set order).
import { copyFileSync, existsSync, mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { gunzipSync } from "node:zlib";
import { tmpdir } from "node:os";
import { basename, dirname, join, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { DatabaseSync } from "node:sqlite";
// @ts-ignore: the shim is plain JS
import { Kernel, MemoryStore, codecOf } from "../../kernel-zig/web/kernel.js";
import { SqliteSetStore } from "../../src/host/store-sqlite.ts";

const ROOT = resolve(dirname(fileURLToPath(import.meta.url)), "../..");
const KERNEL_WASM = process.env.SKEIN_KERNEL_WASM || join(ROOT, "kernel-zig/zig-out/web/skein-kernel.wasm");
const CHAIN_SET = "host/chain";

class SetStore extends MemoryStore {
  chain?: MemoryStore;
  constructor(chain?: MemoryStore) { super(); this.chain = chain; }
  getBlock(cid: Uint8Array) { return super.getBlock(cid) ?? this.chain?.getBlock(cid); }
}

const args = process.argv.slice(2);
let out: string | undefined;
if (args[0] === "--out") { out = args[1]; args.splice(0, 2); }
const module = new WebAssembly.Module(readFileSync(KERNEL_WASM));
let differ = 0;
for (const home of args) {
  const tmp = mkdtempSync(join(tmpdir(), "skein-g0-home-"));
  try {
    const db = join(tmp, "store.sqlite");
    if (existsSync(join(home, "store.sqlite"))) copyFileSync(join(home, "store.sqlite"), db);
    else writeFileSync(db, gunzipSync(readFileSync(join(home, "store.sqlite.gz"))));
    const d = new DatabaseSync(db, { readOnly: true });
    const sets = (d.prepare(`SELECT DISTINCT "set" FROM pointers WHERE name = 'state' ORDER BY "set"`).all() as Array<{ set: string }>).map((r) => r.set).filter((s) => s !== CHAIN_SET && !s.startsWith("replay/"));
    const chain = new MemoryStore();
    for (const r of d.prepare(`SELECT b.cid AS cid, b.bytes AS bytes FROM members m JOIN blocks b ON b.cid = m.cid WHERE m."set" = ?`).iterate(CHAIN_SET) as Iterable<{ cid: Uint8Array; bytes: Uint8Array }>) chain.putBlock(new Uint8Array(r.cid), new Uint8Array(r.bytes));
    const reports: Array<{ set: string; report: string }> = [];
    for (const set of sets) {
      const src = new SqliteSetStore(d, set, { readOnly: true });
      const dst = new SetStore(chain);
      const k = new Kernel(module, { stores: { 1: src, 2: dst } });
      for (const [cid, bytes] of src.entries()) if (codecOf(cid) === 0x55) dst.putBlock(cid, bytes);
      let report: string;
      try { report = k.replay(1, 2); } catch (e) { report = `error: ${(e as Error).message}`; }
      reports.push({ set, report });
    }
    d.close();
    const dest = out ? join(out, basename(home)) : home;
    mkdirSync(dest, { recursive: true });
    writeFileSync(join(dest, "node-replays.json"), JSON.stringify(reports, null, 1));
    const goPath = join(home, "go-replays.json");
    if (existsSync(goPath)) {
      const go = new Map((JSON.parse(readFileSync(goPath, "utf8")) as Array<{ set: string; report: string }>).map((r) => [r.set, r.report]));
      for (const r of reports) {
        if (go.get(r.set) === r.report) console.log(`${basename(home)} ${r.set}: the Go-written set's replay on kernel.js equals Go's report`);
        else { differ++; console.log(`${basename(home)} ${r.set}: DIFFERS\n  go:   ${String(go.get(r.set)).slice(0, 400)}\n  node: ${r.report.slice(0, 400)}`); }
      }
      if (go.size !== reports.length) { differ++; console.log(`${basename(home)}: Go replayed ${go.size} sets, kernel.js ${reports.length}`); }
    } else console.log(`${basename(home)}: ${reports.length} sets replayed on kernel.js → ${join(dest, "node-replays.json")}`);
  } finally { rmSync(tmp, { recursive: true, force: true }); }
}
if (differ) process.exit(1);

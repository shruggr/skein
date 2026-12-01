// GH2's index fixture (plan-go-host.md I.4): for every kept home under the directory given — a
// folder holding `store.sqlite` (or `store.sqlite.gz`, unpacked to a temporary file) — `index.json`:
// per set that has committed a state (its `state` pointer), as the TypeScript reader reads it
// (src/host/stores.ts openSqliteSetStore over src/runtime/index-store.ts):
//
//   { <set>: { tip, log: [{n, cid}], heads: {name: cid}, events: [{name, place: "s.i.thread", record}],
//              threads: [origin], history: {<origin>: [origin, update…]} } }
//
// `threads` is `edges.query({kind: "thread"})` in its order, `history` each one's `chains.history` (GHW, R-index:
// what p2p.ts emittedEvents reads).
//
// CIDs as strings; sets in name order. `--out <name>` writes that file name instead of index.json
// (the Go tests read a Go-written home back through this script).
//
//   node --experimental-strip-types --no-warnings host-go/fixtures/dump-index.ts host-go/testdata/store

import { existsSync, mkdtempSync, readdirSync, readFileSync, rmSync, statSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { gunzipSync } from "node:zlib";
import { DatabaseSync } from "node:sqlite";
import { openSqliteSetStore } from "../../src/host/stores.ts";
import { fmt } from "../../src/runtime/cid.ts";

type SetIndex = { tip: string | null; log: Array<{ n: number; cid: string }>; heads: Record<string, string>; events: Array<{ name: string; place: string; record: string }>; threads: string[]; history: Record<string, string[]> };

async function dumpSet(db: string, set: string): Promise<SetIndex> {
  const s = openSqliteSetStore(db, set);
  try {
    const st = s.state();
    const log: SetIndex["log"] = [];
    for await (const { cid, entry } of s.log.entries()) log.push({ n: Number(entry.n), cid: fmt(cid) });
    const heads: SetIndex["heads"] = {};
    for (const h of s.heads()) heads[h.name] = fmt(h.root);
    const events = s.events({ name: "", prefix: true }).map((r) => ({ name: r.name, place: `${r.place.s}.${r.place.i}.${fmt(r.place.thread)}`, record: fmt(r.record) }));
    const threads: string[] = [];
    const history: SetIndex["history"] = {};
    for await (const o of s.edges.query({ kind: "thread" })) {
      threads.push(fmt(o));
      const h: string[] = [];
      for await (const c of s.chains.history(o)) h.push(fmt(c));
      history[fmt(o)] = h;
    }
    return { tip: st.log ? fmt(st.log) : null, log, heads, events, threads, history };
  } finally { await s.close(); }
}

async function dumpHome(dir: string, out: string): Promise<void> {
  let db = join(dir, "store.sqlite");
  let tmp: string | undefined;
  if (!existsSync(db) && existsSync(`${db}.gz`)) {
    tmp = mkdtempSync(join(tmpdir(), "skein-dump-index-"));
    db = join(tmp, "store.sqlite");
    writeFileSync(db, gunzipSync(readFileSync(join(dir, "store.sqlite.gz"))));
  }
  if (!existsSync(db)) return;
  try {
    const h = new DatabaseSync(db, { readOnly: true });
    const sets = (h.prepare(`SELECT "set" FROM pointers WHERE name = 'state' ORDER BY "set"`).all() as Array<{ set: string }>).map((r) => r.set);
    h.close();
    const index: Record<string, SetIndex> = {};
    for (const set of sets) index[set] = await dumpSet(db, set);
    writeFileSync(join(dir, out), JSON.stringify(index, null, 1) + "\n");
    process.stderr.write(`dump-index: ${join(dir, out)}: ${sets.length} sets\n`);
  } finally { if (tmp) rmSync(tmp, { recursive: true, force: true }); }
}

const args = process.argv.slice(2);
const oi = args.indexOf("--out");
const out = oi >= 0 ? args.splice(oi, 2)[1]! : "index.json";
const root = args[0];
if (!root) { process.stderr.write("usage: dump-index.ts <dir of homes | a home> [--out <file name>]\n"); process.exit(2); }
if (existsSync(join(root, "store.sqlite")) || existsSync(join(root, "store.sqlite.gz"))) await dumpHome(root, out);
else for (const d of readdirSync(root).sort()) if (statSync(join(root, d)).isDirectory()) await dumpHome(join(root, d), out);

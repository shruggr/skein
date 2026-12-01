// GH10's command vectors (plan-go-host-g3-g5.md D "GH10"): the Node host's own `skein-host` commands (src/host/cli.ts
// `main`, called in process with an Env that records stdout's and stderr's lines) run over a fresh home with a fixed
// master key, one step after another; the Go host's `cli` (cmd/skein-host/cli_test.go) runs the same steps over its
// own fresh home and compares every exit code and line.
//
// A step: {argv, vars?: {NAME: value | null (unset)}, ledger?: rows put into host.db's fuel_ledger before it}.
// "<home>" in an argument or a variable is the step's home. Lines are written with the home as "<home>" and a
// genesis CID as "<genesis>" (a genesis carries the wall-clock time of its birth). After each step, host.db's rows
// (created_at, announced aside) are kept too.
//
// Run: node --experimental-strip-types --no-warnings host-go/fixtures/cli-vectors.ts → host-go/testdata/cli/vectors.json

import { mkdirSync, mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { DatabaseSync } from "node:sqlite";
import { main } from "../../src/host/cli.ts";

const OUT = resolve(import.meta.dirname, "../testdata/cli/vectors.json");
const MASTER = "01".repeat(32);
const ONE_KEY = "02".repeat(32);

type Step = { argv: string[]; vars?: Record<string, string | null>; ledger?: Array<[string, string, string, number, number, string]> };

const steps: Step[] = [
  { argv: ["list"] },
  { argv: ["add", "a", "--image", "default"] },
  { argv: ["add", "b", "--image", "default", "--domain", "example.test", "--disabled"] },
  { argv: ["add", "a", "--libp2p", "on"] },
  { argv: ["add", "a", "--libp2p", ""] },
  { argv: ["add", "a", "--libp2p", "bogus"] },
  { argv: ["add", "c"] },
  { argv: ["add", "a", "--identity", "02" + "aa".repeat(32)] },
  { argv: ["add", "a", "--derive"] },
  { argv: ["add", "b", "--store", "sqlite:<home>/other.sqlite"] },
  { argv: ["add", "--libp2p", "off", "b"] },
  { argv: ["add", "c", "--image", "0".repeat(64) + "_0"] },
  { argv: ["add"] },
  { argv: ["list"] },
  { argv: ["identity", "a"] },
  { argv: ["identity", "a", "--peer"] },
  { argv: ["identity"] },
  { argv: ["identity", "a", "--x"] },
  { argv: ["ledger"], ledger: [["a", "", "read", 3, 159924, "2026-12-01T00:00:00.000Z"], ["a", "02" + "bb".repeat(32), "refused", 4, 729142, "2026-12-01T00:00:01.000Z"], ["b", "", "read", 1, 1000, "2026-12-01T00:00:02.000Z"]] },
  { argv: ["ledger", "a"] },
  { argv: ["ledger", "zz"] },
  { argv: ["disable", "a"] },
  { argv: ["enable", "a"] },
  { argv: ["remove", "b"] },
  { argv: ["remove", "zz"] },
  { argv: ["enable"] },
  { argv: ["chain"] },
  { argv: ["chain", "a"] },
  { argv: ["chain", "zz"] },
  { argv: ["list"], vars: { SKEIN_MASTER_KEY_FILE: "<home>/missing.key" } },
  { argv: ["list"], vars: { SKEIN_NETWORK: "bogus" } },
  { argv: ["list"], vars: { SKEIN_KEY: ONE_KEY } },
  { argv: ["identity", "a", "--peer"], vars: { SKEIN_KEY: ONE_KEY } },
  { argv: ["identity", "a"], vars: { SKEIN_KEY: ONE_KEY } },
  { argv: ["list"] },
];

const home = mkdtempSync(join(tmpdir(), "skein-cli-vectors-"));
mkdirSync(home, { recursive: true });
writeFileSync(join(home, "master.key"), `${MASTER}\n`, { mode: 0o600 });
const sub = (s: string) => s.replaceAll("<home>", home);
const norm = (s: string) => s.replaceAll(home, "<home>").replace(/genesis baf[a-z2-7]+/g, "genesis <genesis>");
const out: Array<Step & { code: number; out: string[]; err: string[]; rows: Array<Array<string | null>> }> = [];
try {
  for (const st of steps) {
    if (st.ledger) {
      const db = new DatabaseSync(join(home, "host.db"));
      for (const r of st.ledger) db.prepare("INSERT INTO fuel_ledger (instance, caller, op, calls, fuel, updated_at) VALUES (?, ?, ?, ?, ?, ?)").run(...r);
      db.close();
    }
    const vars: Record<string, string | undefined> = { SKEIN_HOME: home, HOME: home };
    for (const [k, v] of Object.entries(st.vars ?? {})) vars[k] = v === null ? undefined : sub(v);
    const o: string[] = [], e: string[] = [];
    let code: number;
    try {
      code = await main(st.argv.map(sub), { vars, out: (l) => o.push(...norm(l).split("\n")), err: (l) => e.push(...norm(l).split("\n")) });
    } catch (x) {
      code = -1;
      e.push(`thrown: ${norm((x as Error).message)}`);
    }
    const db = new DatabaseSync(join(home, "host.db"), { readOnly: true });
    const rows = (db.prepare("SELECT handle, domain, identity, store, tree, status, libp2p, topics, knows FROM instances ORDER BY handle").all() as Array<Record<string, unknown>>)
      .map((r) => Object.values(r).map((x) => (x === null ? null : norm(String(x)))));
    db.close();
    out.push({ ...st, code, out: o, err: e, rows });
    console.log(`${code}\t${st.argv.join(" ")}\t${o.length} out, ${e.length} err`);
  }
} finally {
  rmSync(home, { recursive: true, force: true });
}
mkdirSync(resolve(OUT, ".."), { recursive: true });
writeFileSync(OUT, `${JSON.stringify({ master: MASTER, steps: out }, null, 1)}\n`);
console.log(`${OUT}: ${out.length} steps`);

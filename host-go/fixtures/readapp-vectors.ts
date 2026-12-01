// ReadApp (requested by OX2; build-GH4.md "ReadApp"): the vectors of install.ts readApp — an app read
// from a directory — made by the Node host's own code (readApp, planInstall, installRequests), nothing
// under src/ edited.
//
//   - folders: the result of readApp(dir) — the root, every record (CID and bytes; in CID text order,
//     readApp's own order being a concurrent scan's), the manifest as installed and its sources, what
//     `read` gives for the files the install reads and some it does not — or the refusal's text.
//     Real folders: programs/test/next-app (committed: host-go/testdata/images/readapp.json); the chain
//     overlay, signer and wallet app worktrees and Open Exchange's apps/swap, then a copy of apps/swap
//     with its version bumped: an update (siblings, read only:
//     host-go/testdata/gen/images/readapp.json, ignored; skipped with a line when absent). Made folders:
//     a spec (files, modes, links, empty directories; optionally over a copy of next-app) the Go test
//     makes again; the made directory's path in a refusal is written "<dir>".
//   - plans: each folder that reads, planInstall over one view after the other (the default image's
//     rows; each plan applied), as boot-vectors.ts planVectors writes a step (the same JSON shape).
//
//   node --experimental-strip-types --no-warnings host-go/fixtures/readapp-vectors.ts
import { existsSync, mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import * as fs from "node:fs/promises";
import { tmpdir } from "node:os";
import { dirname, join, relative, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import * as dagCbor from "@ipld/dag-cbor";
import type { CID } from "multiformats/cid";
import { MemBlocks } from "../../src/host/boot.ts";
import { ManifestError } from "../../src/host/manifest.ts";
import { installRequests, planInstall, type AppTree, type InstanceView, type Plan } from "../../src/host/plan.ts";
import { readApp } from "../../src/host/install.ts";
import { fold, type DispatchRow } from "../../src/runtime/dispatch.ts";
import { encode } from "../../src/runtime/cid.ts";
import { rawCid } from "../../src/runtime/programs.ts";

const HERE = dirname(fileURLToPath(import.meta.url));
const ROOT = resolve(HERE, "../..");
const OUT = join(ROOT, "host-go/testdata/images");
const GEN = join(ROOT, "host-go/testdata/gen/images");
const AGENT_ENV = resolve(ROOT, "..");
const NEXT_APP = "programs/test/next-app";
const DEFAULT_ROWS = JSON.parse(readFileSync(join(ROOT, "images/default/etc/routes.json"), "utf8")) as unknown[];
const hex = (b: Uint8Array) => Buffer.from(b).toString("hex");

type Spec = {
  base?: string; // a folder (repo-relative) copied first, modes kept
  remove?: string[];
  files?: Array<{ path: string; text?: string; hex?: string; exec?: boolean }>;
  links?: Array<{ path: string; target: string }>;
  dirs?: string[]; // empty directories
};

/** Make the spec's folder in `dir` (the Go test does the same). */
async function make(dir: string, s: Spec) {
  if (s.base) await fs.cp(join(ROOT, s.base), dir, { recursive: true });
  else await fs.mkdir(dir, { recursive: true });
  for (const p of s.remove ?? []) await fs.rm(join(dir, p), { recursive: true, force: true });
  for (const d of s.dirs ?? []) await fs.mkdir(join(dir, d), { recursive: true });
  for (const f of s.files ?? []) {
    await fs.mkdir(dirname(join(dir, f.path)), { recursive: true });
    await fs.writeFile(join(dir, f.path), f.hex !== undefined ? Buffer.from(f.hex, "hex") : f.text ?? "");
    await fs.chmod(join(dir, f.path), f.exec ? 0o755 : 0o644);
  }
  for (const l of s.links ?? []) {
    await fs.mkdir(dirname(join(dir, l.path)), { recursive: true });
    await fs.symlink(l.target, join(dir, l.path));
  }
}

const NEXT_MANIFEST = readFileSync(join(ROOT, NEXT_APP, "etc/app.json"), "utf8");
const IGNORED: Spec["files"] = [
  { path: "node_modules/x/index.js", text: "x" }, { path: ".git/HEAD", text: "ref: refs/heads/next\n" },
  { path: "zig-out/bin/next.wasm", text: "built" }, { path: ".zig-cache/h/o", text: "cache" },
  { path: "zig-pkg/p/build.zig", text: "pkg" }, { path: "src/zig-out/x", text: "x" }, { path: "src/node_modules/y", text: "y" },
  { path: "docs/.git", text: "gitdir: ../x\n" }, { path: "deep/a/b/.zig-cache", text: "c", exec: true },
];

const MADE: Array<{ name: string; spec: Spec }> = [
  { name: "no manifest", spec: { files: [{ path: "README.md", text: "no app here\n" }] } },
  { name: "manifest in the wrong place", spec: { files: [{ path: "app.json", text: NEXT_MANIFEST }, { path: "etc/apps.json", text: "{}" }] } },
  { name: "manifest not JSON", spec: { base: NEXT_APP, files: [{ path: "etc/app.json", text: '{"kind": "app",' }] } },
  { name: "manifest empty", spec: { base: NEXT_APP, files: [{ path: "etc/app.json", text: "" }] } },
  { name: "manifest with a byte-order mark", spec: { base: NEXT_APP, files: [{ path: "etc/app.json", hex: "efbbbf" + Buffer.from(NEXT_MANIFEST).toString("hex") }] } },
  { name: "manifest {}", spec: { base: NEXT_APP, files: [{ path: "etc/app.json", text: "{}" }] } },
  { name: "manifest an array", spec: { base: NEXT_APP, files: [{ path: "etc/app.json", text: "[]" }] } },
  { name: "manifest null", spec: { base: NEXT_APP, files: [{ path: "etc/app.json", text: "null" }] } },
  { name: "manifest: bad name, no version, bad program", spec: { base: NEXT_APP, files: [{ path: "etc/app.json", text: JSON.stringify({ ...JSON.parse(NEXT_MANIFEST), name: "Next!", version: undefined, programs: { main: "src/next.wasm" } }) }] } },
  { name: "program missing", spec: { base: NEXT_APP, remove: ["bin/next.wasm"] } },
  { name: "program a directory", spec: { base: NEXT_APP, remove: ["bin/next.wasm"], files: [{ path: "bin/next.wasm/x", text: "x" }] } },
  { name: "program a dangling link", spec: { base: NEXT_APP, remove: ["bin/next.wasm"], links: [{ path: "bin/next.wasm", target: "../nowhere.wasm" }] } },
  { name: "program only in an ignored directory (no link)", spec: { base: NEXT_APP, remove: ["bin/next.wasm"], files: [{ path: "zig-out/bin/next.wasm", hex: hex(readFileSync(join(ROOT, NEXT_APP, "bin/next.wasm"))) }] } },
  // A link into an ignored directory: the check and read follow it (the directory's own file), the tree holds the link.
  { name: "program a link into zig-out", spec: { base: NEXT_APP, remove: ["bin/next.wasm"], files: [{ path: "zig-out/bin/next.wasm", hex: hex(readFileSync(join(ROOT, NEXT_APP, "bin/next.wasm"))) }], links: [{ path: "bin/next.wasm", target: "../zig-out/bin/next.wasm" }] } },
  { name: "next-app with ignored files", spec: { base: NEXT_APP, files: IGNORED } },
  { name: "next-app with ignored files and the program not executable", spec: { base: NEXT_APP, files: [...IGNORED!, { path: "bin/next.wasm", hex: hex(readFileSync(join(ROOT, NEXT_APP, "bin/next.wasm"))) }] } },
  {
    name: "next-app with lookalikes, modes, links, empty directories, names in git's order", spec: {
      base: NEXT_APP,
      files: [
        { path: "zig-out.txt", text: "kept" }, { path: "zig-outs/a", text: "kept" }, { path: ".zig-cache2", text: "kept" }, { path: "node_module/x", text: "kept" },
        { path: "a/zig-pkg.bak", text: "kept" }, { path: ".gitignore", text: "zig-out\n" }, { path: "tools/run.sh", text: "#!/bin/sh\necho hi\n", exec: true },
        { path: "a.b", text: "1" }, { path: "a-b", text: "2" }, { path: "a0", text: "3" }, { path: "a/x", text: "4" }, { path: "docs/ünï.md", text: "ü\n" },
        { path: "bin/next.json", text: '{"services": ["signer"]}\n' }, { path: "big.bin", hex: "00".repeat(70000) },
      ],
      links: [{ path: "docs/readme", target: "../README.md" }, { path: "docs/away", target: "/nonexistent/x" }],
      dirs: ["empty", "empty2/a/b", "a/empty"],
    },
  },
  { name: "only ignored content", spec: { files: [{ path: "etc/app.json", text: NEXT_MANIFEST }, ...IGNORED!] } },
];

// ---------------------------------------------------------------- blocks, view, plan (boot-vectors.ts' shapes)

const BLOCKS = new Map<string, string>();
const table = (c: CID, b: Uint8Array): string => { const k = c.toString(); if (!BLOCKS.has(k)) BLOCKS.set(k, hex(b)); return k; };

class View {
  mem = new MemBlocks();
  heads: Array<{ name: string; root: CID }> = [];
  dispatch: DispatchRow[] = [...DEFAULT_ROWS] as DispatchRow[];
  view(): InstanceView {
    const m = this.mem;
    return { store: { bytes: (c: CID) => m.bytes(c), has: (c: CID) => m.has(c), get: async (c: CID) => dagCbor.decode(await m.bytes(c)), putBlock: (c: CID, b: Uint8Array) => m.putBlock(c, b) } as never, identity: "", heads: [...this.heads], dispatch: [...this.dispatch] };
  }
  head(name: string, root: CID) { this.heads = [...this.heads.filter((h) => h.name !== name), { name, root }]; }
  apply(p: Plan) {
    for (const r of p.records) this.mem.map.set(r.cid.toString(), { cid: r.cid, bytes: r.bytes });
    for (const h of p.heads) this.head(h.name, h.tree);
    const ops = [...p.rows].sort((a, b) => (a.op === b.op ? 0 : a.op === "remove" ? -1 : 1));
    this.dispatch = fold([...this.dispatch.map((row) => ({ op: "add" as const, row })), ...ops]);
  }
  dump() {
    return {
      blocks: [...this.mem.map.values()].map((b) => table(b.cid, b.bytes)),
      heads: this.heads.map((h) => ({ name: h.name, root: h.root.toString() })),
      dispatch: this.dispatch.map((r) => hex(dagCbor.encode(r))),
    };
  }
}

function planDump(p: Plan) {
  return {
    app: p.app, version: p.version, record: hex(encode(p.record as never).bytes), recordCid: p.recordCid.toString(),
    records: p.records.map((r) => r.cid.toString()), heads: p.heads.map((h) => ({ name: h.name, tree: h.tree.toString() })),
    rows: p.rows.map((r) => ({ op: r.op, row: hex(dagCbor.encode(r.row)) })), grants: p.grants.map((g) => hex(dagCbor.encode(g))),
    upgrade: p.upgrade ?? null, requires: p.requires, notes: p.notes,
    requests: installRequests(p).map((r) => ({ path: r.path, body: hex(r.body) })),
  };
}

// ---------------------------------------------------------------- the cases

const PROBES = ["etc/app.json", "README.md", "nope", "zig-out/bin/next.wasm", "bin", "docs/readme", "docs/away"];

async function readCase(name: string, dir: string, shown: string, extra: Record<string, unknown>, v: View, steps: unknown[]) {
  const rec: Record<string, unknown> = { name, ...extra };
  let t: AppTree;
  try {
    t = await readApp(dir);
  } catch (e) {
    rec.error = (e as Error).message.split(dir).join(shown);
    if (e instanceof ManifestError) rec.problems = e.problems;
    if (e instanceof SyntaxError || /^etc\/app\.json: /.test(rec.error as string)) rec.syntax = true;
    return rec;
  }
  t.records.sort((a, b) => (a.cid.toString() < b.cid.toString() ? -1 : a.cid.toString() > b.cid.toString() ? 1 : 0));
  const k = t.checked;
  const sources = Object.entries(k.sources).map(([role, s]) => ({ role, ...s }));
  const probes = [...new Set([...sources.flatMap((s) => [s.path, `bin/${s.name}.json`]), ...PROBES])];
  const read: Record<string, string | null> = {};
  for (const p of probes) { const b = t.read(p); read[p] = b ? table(rawCid(b), b) : null; }
  Object.assign(rec, {
    root: t.root.toString(), records: t.records.map((r) => table(r.cid, r.bytes)),
    manifest: JSON.stringify(k.manifest), sources, read,
  });
  // The install plan from this tree over the view as it stands (each plan applied).
  const step: Record<string, unknown> = { name: `install ${name}`, op: "install", view: v.dump(), modules: [] };
  try {
    const p = await planInstall(t, v.view(), {});
    step.plan = planDump(p);
    v.apply(p);
  } catch (e) { step.error = (e as Error).message; }
  rec.step = step;
  steps.push(step);
  return rec;
}

async function run(file: string, real: Array<{ name: string; dir: string }>, made: typeof MADE) {
  BLOCKS.clear();
  const v = new View();
  const steps: unknown[] = [];
  const cases: unknown[] = [];
  for (const r of real) cases.push(await readCase(r.name, r.dir, r.dir, { dir: relative(ROOT, r.dir) }, v, steps));
  const work = mkdtempSync(join(tmpdir(), "readapp-"));
  try {
    for (const [i, m] of made.entries()) {
      const dir = join(work, `m${i}`);
      await make(dir, m.spec);
      cases.push(await readCase(m.name, dir, "<dir>", { spec: m.spec }, v, steps));
    }
  } finally { rmSync(work, { recursive: true, force: true }); }
  mkdirSync(dirname(file), { recursive: true });
  writeFileSync(file, `${JSON.stringify({ blocks: Object.fromEntries([...BLOCKS].sort(([a], [b]) => (a < b ? -1 : a > b ? 1 : 0))), cases }, null, 1)}\n`);
  const bad = cases.filter((c) => (c as { error?: string }).error).length;
  const plans = steps.filter((s) => (s as { plan?: unknown }).plan).length;
  console.log(`${relative(ROOT, file)}: ${cases.length} folders (${bad} refusals), ${steps.length} plans (${steps.length - plans} refused)`);
}

await run(join(OUT, "readapp.json"), [{ name: "next-app", dir: join(ROOT, NEXT_APP) }], MADE);

const SIBLINGS = [
  { name: "chain (wt-skein-chain-next)", dir: join(AGENT_ENV, "wt-skein-chain-next") },
  { name: "overlay (wt-skein-overlay-next)", dir: join(AGENT_ENV, "wt-skein-overlay-next") },
  { name: "signer (wt-skein-signer-next)", dir: join(AGENT_ENV, "wt-skein-signer-next") },
  { name: "wallet (wt-skein-wallet-next)", dir: join(AGENT_ENV, "wt-skein-wallet-next") },
  { name: "swap (wt-open-exchange-next/apps/swap)", dir: join(AGENT_ENV, "wt-open-exchange-next/apps/swap") },
];
const present = SIBLINGS.filter((s) => { if (!existsSync(s.dir)) console.log(`skipped: ${s.dir} absent`); return existsSync(s.dir); });
// The swap app updated from a folder (OX_SWAP_APP_DIR): a copy of apps/swap, its version bumped.
const SWAP = join(AGENT_ENV, "wt-open-exchange-next/apps/swap");
const swapUpdate: typeof MADE = existsSync(SWAP)
  ? [{ name: "swap, version bumped (an update)", spec: { base: relative(ROOT, SWAP), files: [{ path: "etc/app.json", text: `${JSON.stringify({ ...JSON.parse(readFileSync(join(SWAP, "etc/app.json"), "utf8")), version: "9.9.9" }, null, 2)}\n` }] } }]
  : [];
if (present.length) await run(join(GEN, "readapp.json"), present, swapUpdate);

// GH4 (plan-go-host-g1-g2.md D "GH4", I.10): the loader's vectors, made by the Node host's own code
// (src/host/boot.ts, genesis.ts, plan.ts, manifest.ts, runtime/dispatch.ts), nothing under src/ edited.
//
//   - boot: images booted through Node's boot() on kernel.js over a MemoryStore (the worker's machine:
//     the kernel's own `put`, `append`, `putblock`, `has`, `tip`), the set written as a bundle (blocks in
//     CID byte order, pointers by name: the Go store's WriteBundle form) with the Booted report and the
//     warn lines; refusals as their texts. The trees it boots are made here under
//     host-go/testdata/images/trees/ (committed); the ones that need sibling worktrees (first-cut's
//     chain + overlay, Open Exchange's swap/token/discovery) go to host-go/testdata/gen/images/
//     (ignored), skipped with a line when absent.
//   - manifest: checkManifest over a corpus (manifest.test.ts's cases and more): problems, or the
//     manifest as installed (JSON) and its sources.
//   - rows / config: rowProblem, rowKey, rowApp; checkConfig.
//   - plan: planInstall / installRequests, an update, planUninstall / uninstallRequests, planRootRoute,
//     over instance views built here; refusals as texts.
//
//   node --experimental-strip-types --no-warnings host-go/fixtures/boot-vectors.ts
import { execFileSync } from "node:child_process";
import { existsSync, readFileSync, realpathSync } from "node:fs";
import * as fs from "node:fs/promises";
import { createServer } from "node:http";
import { dirname, join, relative, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { PrivateKey } from "@bsv/sdk";
import * as dagCbor from "@ipld/dag-cbor";
import { CID } from "multiformats/cid";
// @ts-ignore: the shim is plain JS
import { Kernel, MemoryStore } from "../../kernel-zig/web/kernel.js";
import { KernelSurface } from "../../src/host/kernel.ts";
import { boot, imageSource, namedImageSource, overlayImage, imageDir, MemBlocks, type BootSource } from "../../src/host/boot.ts";
import { checkConfig, type GenesisConfig } from "../../src/host/genesis.ts";
import { checkManifest, ManifestError } from "../../src/host/manifest.ts";
import { installRequests, planInstall, planRootRoute, planUninstall, uninstallRequests, type AppTree, type InstanceView, type Plan } from "../../src/host/plan.ts";
import { appIgnore, readApp } from "../../src/host/install.ts";
import { fold, rowApp, rowKey, rowProblem, type DispatchRow } from "../../src/runtime/dispatch.ts";
import { encode } from "../../src/runtime/cid.ts";
import { rawCid } from "../../src/runtime/programs.ts";
import { scan, defaultIgnore } from "../../src/dev/scan.ts";
import { Signer } from "../../src/host/signer.ts";
import type { Stamp } from "../../src/runtime/syscalls.ts";

const HERE = dirname(fileURLToPath(import.meta.url));
const ROOT = resolve(HERE, "../..");
const OUT = join(ROOT, "host-go/testdata/images");
const TREES = join(OUT, "trees");
const GEN = join(ROOT, "host-go/testdata/gen/images");
const AGENT_ENV = resolve(ROOT, "..");
const SDK = JSON.parse(readFileSync(join(ROOT, "node_modules/@bsv/sdk/package.json"), "utf8")).version as string;
console.log(`@bsv/sdk ${SDK}`);
if (SDK !== "2.8.6") throw new Error(`@bsv/sdk ${SDK}: these vectors are made with 2.8.6`);

const KERNEL_WASM = join(ROOT, "kernel-zig/zig-out/web/skein-kernel.wasm");
const MODULE = new WebAssembly.Module(readFileSync(KERNEL_WASM));
const STAMP: Stamp = [1764547200, 123000000];
const key = (n: number) => PrivateKey.fromHex(n.toString(16).padStart(64, "0"));
const OWNER = key(0x1001).toPublicKey().toString();
const IDENTITY = key(0x2002).toPublicKey().toString();
const STATUS = new Signer(key(0x3003)).providerKey("status").toPublicKey().toString();
const hex = (b: Uint8Array) => Buffer.from(b).toString("hex");
const rel = (p: string) => relative(ROOT, p);
const NEXT_APP = join(ROOT, "programs/test/next-app");
const DEFAULT_ROWS = JSON.parse(readFileSync(join(ROOT, "images/default/etc/routes.json"), "utf8")) as unknown[];
const ROOT_ROWS = [
  { kind: "request", path: "/ping", role: "user", handler: "next.main.handle" },
  { kind: "request", path: "/spend", role: "anyone", checks: ["next.main.pass"], recheck: "next.main.unspent", handler: "next.main.handle" },
];

// ---------------------------------------------------------------- a machine: kernel.js over a MemoryStore

class JsKernel extends KernelSurface {
  readonly o = { db: "mem", handle: "a", domain: "a.test" } as never;
  readonly k: InstanceType<typeof Kernel>;
  readonly mem: InstanceType<typeof MemoryStore>;
  constructor() {
    super();
    this.mem = new MemoryStore();
    this.k = new Kernel(MODULE, { stores: { 1: this.mem }, peers: { request: () => ({ error: "no wallet" }), notify: () => {} } });
    this.k.open(1);
  }
  get pid() { return undefined; }
  async call(op: string, v?: unknown): Promise<unknown> {
    const f = dagCbor.decode(this.k.call(dagCbor.encode({ op, v: v ?? null }))) as { ok?: unknown; error?: string };
    if (f.error !== undefined) throw new Error(String(f.error));
    return f.ok;
  }
  async running() {}
  async stop() {}
  async exited() {}
}

/** The set as the Go store's WriteBundle writes it: blocks in CID byte order, then the pointers by name. */
function bundleOf(s: InstanceType<typeof MemoryStore>): Uint8Array {
  const blocks = [...s.entries()].map(([c, b]: [Uint8Array, Uint8Array]) => [Buffer.from(c), Buffer.from(b)] as const).sort((a, b) => Buffer.compare(a[0], b[0]));
  const ptrs = [...(s.pointers as Map<string, Uint8Array>)].sort(([a], [b]) => Buffer.compare(Buffer.from(a), Buffer.from(b)));
  const parts: Buffer[] = [];
  const put = (b: Uint8Array) => { const n = Buffer.alloc(4); n.writeUInt32LE(b.length); parts.push(n, Buffer.from(b)); };
  for (const [c, b] of blocks) { put(c); put(b); }
  parts.push(Buffer.alloc(4));
  for (const [n, c] of ptrs) { put(Buffer.from(n, "utf8")); put(c); }
  return Buffer.concat(parts);
}

// ---------------------------------------------------------------- trees made here

async function writeTree(dir: string, files: Record<string, string | Uint8Array>) {
  await fs.rm(dir, { recursive: true, force: true });
  for (const [p, b] of Object.entries(files)) {
    await fs.mkdir(dirname(join(dir, p)), { recursive: true });
    await fs.writeFile(join(dir, p), b);
  }
}
const json = (v: unknown) => `${JSON.stringify(v, null, 2)}\n`;
const routes = (extra: unknown[] = []) => json([...DEFAULT_ROWS, ...extra]);
/** `to` relative to the tree directory `from` (an apps.json entry beside the image). */
const beside = (from: string, to: string) => relative(from, to);

const TARBALL_HOST = "skein-tarball.test";
const TARBALL_URL = `http://${TARBALL_HOST}/next.tgz`;

async function makeTrees(): Promise<{ nextTree: string }> {
  await fs.mkdir(TREES, { recursive: true });
  // The tarball (committed once: its bytes need not be reproducible, its tree is checked).
  const tgz = join(OUT, "next.tgz");
  if (!existsSync(tgz)) execFileSync("tar", ["-czf", tgz, "-C", join(ROOT, "programs/test"), "next-app"]);
  const nextTree = Buffer.from((await scan(new MemBlocks(), NEXT_APP, { ignore: appIgnore })).multihash.digest).toString("hex");
  const nextFiles = async (): Promise<Record<string, Uint8Array>> => ({
    "apps/next/etc/app.json": await fs.readFile(join(NEXT_APP, "etc/app.json")),
    "apps/next/bin/next.wasm": await fs.readFile(join(NEXT_APP, "bin/next.wasm")),
  });
  const t = (n: string) => join(TREES, n);
  await writeTree(t("next-inside"), {
    "etc/routes.json": routes(), "etc/config.json": json({ defaults: { fuelPerStep: "7", x: "y" } }),
    "etc/apps.json": json({ install: ["apps/next"] }), ...await nextFiles(),
  });
  await fs.chmod(join(t("next-inside"), "apps/next/bin/next.wasm"), 0o755);
  await writeTree(t("next-beside"), { "etc/routes.json": routes(), "etc/config.json": "{}", "etc/apps.json": json({ install: [beside(t("next-beside"), NEXT_APP)], routes: ROOT_ROWS }) });
  await writeTree(t("overlay-next"), { "etc/apps.json": json({ install: [beside(t("overlay-next"), NEXT_APP)], routes: ROOT_ROWS }) });
  await writeTree(t("overlay-root2"), { "etc/apps.json": json({ install: [], routes: [{ kind: "request", path: "/ping", role: "root", handler: "next.main.handle" }, { kind: "read", path: "/", prefix: true, role: "anyone", handler: "next.main.read", root: "www", n: 3 }] }), "www/index.html": "<p>hi</p>\n" });
  await writeTree(t("overlay-twice"), { "etc/apps.json": json({ install: [beside(t("overlay-twice"), NEXT_APP)] }) });
  await writeTree(t("overlay-collide"), { "README.md": "not the default image's README\n" });
  await writeTree(t("tarball"), { "etc/routes.json": routes(), "etc/apps.json": json({ install: [{ url: TARBALL_URL, hash: nextTree }] }) });
  await writeTree(t("r-hash"), { "etc/routes.json": routes(), "etc/apps.json": json({ install: [{ url: TARBALL_URL, hash: "0".repeat(40) }] }) });
  await writeTree(t("r-404"), { "etc/routes.json": routes(), "etc/apps.json": json({ install: [{ url: `http://${TARBALL_HOST}/gone.tgz`, hash: "1".repeat(40) }] }) });
  await writeTree(t("r-bin"), { "etc/routes.json": routes(), "bin/x.txt": "x\n" });
  await writeTree(t("r-gone"), { "etc/routes.json": routes(), "etc/dispatch.json": "[]\n" });
  await writeTree(t("r-noclaim"), { "etc/routes.json": json(DEFAULT_ROWS.slice(0, 4)) });
  await writeTree(t("r-twice"), { "etc/routes.json": routes(), "etc/apps.json": json({ install: [beside(t("r-twice"), NEXT_APP), `${beside(t("r-twice"), NEXT_APP)}/`] }) });
  await writeTree(t("r-notdir"), { "etc/routes.json": routes(), "etc/apps.json": json({ install: ["apps/none"] }) });
  await writeTree(t("r-noroutes"), { "etc/config.json": "{}" });
  await writeTree(t("r-row"), { "etc/routes.json": routes([{ kind: "request", path: "/x", role: "anyone", handler: "next.main.handle" }]) });
  await writeTree(t("r-rowtwice"), { "etc/routes.json": routes([DEFAULT_ROWS[0]]) });
  await writeTree(t("r-config"), { "etc/routes.json": routes(), "etc/config.json": json({ owner: "02" }) });
  await writeTree(t("r-config2"), { "etc/routes.json": routes(), "etc/config.json": json({ grants: { root: ["nope"] } }) });
  await writeTree(t("r-taken"), { "etc/routes.json": routes(), "etc/apps.json": json({ install: [beside(t("r-taken"), NEXT_APP)], routes: [{ kind: "request", path: "/next/user", role: "user", handler: "next.main.handle" }] }) });
  await writeTree(t("r-rootnoapp"), { "etc/routes.json": routes(), "etc/apps.json": json({ install: [], routes: [{ kind: "request", path: "/x", role: "user", handler: "other.main.handle" }] }) });
  await writeTree(t("r-manifest"), { "etc/routes.json": routes(), "etc/apps.json": json({ install: ["apps/bad"] }), "apps/bad/etc/app.json": json({ kind: "app", name: "Bad", version: "1", programs: { main: "bin/none.wasm" }, routes: [{ kind: "request", path: "/x", handler: "bad.x" }], handler: {} }) });
  await writeTree(t("r-appsjson"), { "etc/routes.json": routes(), "etc/apps.json": json({ install: [beside(t("r-appsjson"), NEXT_APP)], reads: [] }) });
  return { nextTree };
}

// ---------------------------------------------------------------- boot cases

type Src = { kind: "image"; dir: string } | { kind: "overlay"; dirs: string[] };
interface BootCase { name: string; src: Src; config: GenesisConfig; twice?: boolean; gen?: boolean }

async function sourceOf(s: Src): Promise<BootSource> {
  if (s.kind === "image") return await imageSource(s.dir);
  if (s.dirs.length === 1) return await namedImageSource({ overlay: s.dirs[0] });
  // Overlays over overlays (the merge's apps.json join): the default image's static part, then each.
  let st = await imageDir(join(ROOT, "images/default"));
  let merged: { root: CID; objects: import("../../src/host/boot.ts").Objects; apps: Record<string, CID> } = st;
  for (const d of s.dirs) merged = await overlayImage(merged, d);
  return { kind: "tree", root: merged.root, objects: merged.objects, apps: merged.apps };
}

const cfg = (o: Partial<GenesisConfig> & { owned?: boolean } = {}): GenesisConfig => {
  const { owned, ...rest } = o;
  return { identity: IDENTITY, handle: "a", domain: "a.test", network: "main", grants: { "chain.status": [STATUS], ...(owned ? { root: [OWNER] } : {}) }, ...rest };
};

async function runBoot(c: BootCase, outDir: string): Promise<Record<string, unknown>> {
  const k = new JsKernel();
  const warn: string[] = [];
  const config = { ...c.config, warn: (l: string) => warn.push(l) };
  const v: Record<string, unknown> = {
    name: c.name,
    src: c.src.kind === "image" ? { image: rel(c.src.dir) } : { overlays: c.src.dirs.map(rel) },
    config: { ...c.config }, time: STAMP,
  };
  try {
    const b = await boot(k, await sourceOf(c.src), config, STAMP);
    if (c.twice) await boot(k, await sourceOf(c.src), config, STAMP);
    v.booted = { entry: b.entry!.toString(), tree: b.tree!.toString(), objects: b.objects, programs: b.programs, ...(b.apps ? { apps: b.apps } : {}) };
    await fs.mkdir(outDir, { recursive: true });
    await fs.writeFile(join(outDir, `${c.name}.bundle`), bundleOf(k.mem));
    v.bundle = `${c.name}.bundle`;
  } catch (e) {
    v.error = (e as Error).message;
  }
  v.warn = warn;
  return v;
}

// ---------------------------------------------------------------- the tarball server

async function serveTarball(): Promise<() => void> {
  const tgz = await fs.readFile(join(OUT, "next.tgz"));
  const server = createServer((req, res) => {
    if (req.url === "/next.tgz") { res.writeHead(200, { "content-type": "application/gzip" }); res.end(tgz); return; }
    res.writeHead(404); res.end();
  });
  await new Promise<void>((r) => server.listen(0, "127.0.0.1", r));
  const port = (server.address() as { port: number }).port;
  const real = globalThis.fetch;
  // The image names a fixed URL (its text is in the image's tree); it is served by the local server.
  globalThis.fetch = ((input: string | URL | Request, init?: RequestInit) => {
    const u = new URL(String(input));
    if (u.hostname === TARBALL_HOST) { u.hostname = "127.0.0.1"; u.port = String(port); }
    return real(u, init);
  }) as typeof fetch;
  return () => { globalThis.fetch = real; server.close(); };
}

// ---------------------------------------------------------------- manifest, rows, config

function manifestCases(): Array<{ name: string; text: string; files: string[] }> {
  const files = ["bin/demo.wasm", "bin/engine.cid", "etc/app.json"];
  const base = () => ({
    kind: "app", name: "demo", version: "0.1.0",
    programs: { demo: "bin/demo.wasm" },
    provides: [{ interface: "demo.counter/1", functions: { get: { writes: false, args: {}, answer: { count: "int" } }, add: { writes: true, args: { by: "int", "note?": "string" } } } }],
    roles: { admin: "configures the demo" },
    routes: [
      { kind: "request", path: "/demo/call", role: "user", handler: "demo.call" },
      { kind: "request", path: "/demo/config", role: "demo.admin", handler: "demo.demo.config" },
      { kind: "request", path: "/demo/submit", role: "anyone", checks: ["chain.beef", "demo.admits"], recheck: "chain.unspent", handler: "demo.submit" },
      { kind: "read", path: "/demo/", prefix: true, role: "anyone", handler: "demo.page", root: "www" },
      { kind: "event", name: "demo", handler: "demo.event" },
      { kind: "event", name: "demo/deploy", checks: ["chain.beef"], handler: "demo.deploy" },
    ],
  });
  const out: Array<{ name: string; text: string; files: string[] }> = [];
  const add = (name: string, m: unknown) => out.push({ name, text: typeof m === "string" ? m : JSON.stringify(m), files });
  add("good", base());
  add("good indented", JSON.stringify(base(), null, 2));
  const route = (r: Record<string, unknown>) => ({ ...base(), routes: [r] });
  const rs: Array<Record<string, unknown>> = [
    { kind: "request", path: "/other/x", role: "user", handler: "demo.x" },
    { kind: "request", path: "/demox", role: "user", handler: "demo.x" },
    { kind: "event", name: "chain", handler: "demo.x" },
    { kind: "request", path: "/demo/x", role: "user", handler: "other.x" },
    { kind: "request", path: "/demo/x", handler: "demo.x" },
    { kind: "request", path: "/demo/x", role: "anyone", handler: "demo.x" },
    { kind: "read", path: "/demo/x", role: "anyone", checks: ["demo.c"], handler: "demo.x" },
    { kind: "event", name: "demo/x", role: "user", handler: "demo.x" },
    { kind: "request", path: "/demo/x", role: "demo.owner", handler: "demo.x" },
    { kind: "request", path: "/demo/x", role: "user", checks: ["demo.other.c"], handler: "demo.x" },
    { kind: "request", path: "/demo/../x", role: "user", handler: "demo.x" },
    { kind: "request", path: "/demo//x", role: "user", handler: "demo.x" },
    { kind: "request", path: "/demo/%2e/x", role: "user", handler: "demo.x" },
    { kind: "request", path: "/demo/a b", role: "user", handler: "demo.x" },
    { kind: "request", path: "/demo", role: "user", handler: "demo.x" },
    { kind: "box", path: "/demo/x", role: "user", handler: "demo.x" },
    { path: "/demo/x", role: "user", handler: "demo.x" },
    { kind: "event", name: "demo//x", handler: "demo.x" },
    { kind: "event", name: "demo/a\tb", handler: "demo.x" },
    { kind: "event", name: 5, handler: "demo.x" },
    { kind: "request", path: "/demo/x", role: "user", handler: "kernel.objects" },
    { kind: "request", path: "/demo/x", role: "user", handler: 7 },
    { kind: "request", path: "/demo/x", role: "user", prefix: "yes", handler: "demo.x" },
    { kind: "request", path: "/demo/x", role: "user", recheck: "nope", handler: "demo.x" },
    { kind: "request", path: "/demo/x", role: null, handler: "demo.x" },
    { kind: "request", path: "/demo/x", role: "chain.status", handler: "demo.x" },
    { kind: "request", path: "/demo/x", role: "user", handler: "demo.x", setting: { a: [1, 2.5, "x"] } },
    "not a row" as unknown as Record<string, unknown>,
  ];
  rs.forEach((r, i) => add(`route ${i}`, route(r)));
  for (const k of ["transport", "address", "filters", "filter", "program", "fn", "sender", "app"]) add(`route field ${k}`, route({ kind: "request", path: "/demo/x", role: "user", handler: "demo.x", [k]: "y" }));
  add("route twice", { ...base(), routes: [base().routes[0], base().routes[0]] });
  add("name Demo", { ...base(), name: "Demo" });
  for (const n of ["kernel", "grants", "root", "user", "anyone"]) add(`name ${n}`, { ...base(), name: n });
  add("name missing", { ...base(), name: undefined });
  add("version 1", { ...base(), version: "1" });
  add("version missing", { ...base(), version: undefined });
  add("programs nope", { ...base(), programs: { demo: "bin/nope.wasm" } });
  add("programs shell", { ...base(), programs: { demo: { code: "shell" } } });
  add("programs not a map", { ...base(), programs: ["bin/demo.wasm"] });
  add("programs bad role", { ...base(), programs: { Demo: "bin/demo.wasm" } });
  add("programs two", { ...base(), programs: { b: "bin/demo.wasm", a: "bin/engine.cid", "7": "bin/demo.wasm" } });
  add("provides bad interface", { ...base(), provides: [{ interface: "x", functions: {} }] });
  add("provides empty functions", { ...base(), provides: [{ interface: "x/1", functions: {} }] });
  add("provides bad fn", { ...base(), provides: [{ interface: "x/1", functions: { "1x": { writes: true }, y: { writes: "no" }, z: { writes: false, args: ["a", "b"], answer: { q: "nope" } } } }] });
  add("provides not a list", { ...base(), provides: {} });
  add("requires", { ...base(), requires: ["wallet.records/1", "bad", 3] });
  add("roles admin list", { ...base(), roles: { admin: ["config"] } });
  add("roles root", { ...base(), roles: { root: "x" } });
  add("roles not a map", { ...base(), roles: "admin" });
  for (const f of ["handler", "boxes", "heads", "filters", "start", "stop", "dispatch", "reads"]) add(`gone ${f}`, { ...base(), [f]: [] });
  add("calls good", { ...base(), calls: { signer: ["1/amm pool", "2/skein instance/self"], wallet: "*" }, services: ["signer"] });
  add("calls empty", { ...base(), calls: { signer: [] } });
  add("calls long", { ...base(), calls: { signer: ["x".repeat(257)] } });
  add("calls long unicode", { ...base(), calls: { signer: ["é".repeat(129)] } });
  add("calls not an app", { ...base(), calls: { "Not An App": ["x"] } });
  add("calls not a map", { ...base(), calls: ["x"] });
  add("services http", { ...base(), services: ["http"] });
  add("description number", { ...base(), description: 5 });
  add("config list", { ...base(), config: [1] });
  add("config ok", { ...base(), config: { a: { b: 1 }, "2": true, "1": null } });
  add("kind", { ...base(), kind: "lib" });
  add("extra field", { ...base(), homepage: "https://x", nested: { "10": 1, "9": 2, z: 3, a: 4 } });
  add("many problems", { kind: "x", name: "", version: 2, programs: 3, roles: 4, routes: 5, provides: 6, requires: 7, calls: 8, services: 9, config: 10, description: 11 });
  add("not an object", "[1, 2]");
  add("null", "null");
  add("unicode", { ...base(), description: "café   😀 \"q\" \\ \u0001", roles: { admin: "😀" } });
  add("dup key", `{"kind":"app","name":"demo","name":"demo","version":"0.1.0","programs":{"demo":"bin/demo.wasm"}}`);
  add("numbers", { ...base(), config: { a: 1.5, b: 1e21, c: 9007199254740993, d: -0, e: 1e-7, f: 123456789012 } });
  return out;
}

function manifestVectors() {
  return manifestCases().map((c) => {
    const has = (p: string) => c.files.includes(p);
    try {
      const k = checkManifest(JSON.parse(c.text), has);
      return { ...c, manifest: JSON.stringify(k.manifest), sources: Object.entries(k.sources).map(([role, s]) => ({ role, ...s })) };
    } catch (e) {
      if (e instanceof ManifestError) return { ...c, problems: e.problems, error: e.message };
      return { ...c, error: (e as Error).message };
    }
  });
}

function rowVectors() {
  const rows: unknown[] = [
    ...DEFAULT_ROWS, ...ROOT_ROWS,
    { kind: "request", path: "/x", role: "user", handler: "a.b" },
    { kind: "request", path: "/x", prefix: true, role: "user", handler: "a.b.c" },
    { kind: "request", path: "/x", prefix: false, role: "user", handler: "a.b" },
    { kind: "request", path: "/x", prefix: "y", role: "user", handler: "a.b" },
    { kind: "read", path: "/x", role: "anyone", handler: "a.b" },
    { kind: "read", path: "/x", role: "anyone", checks: ["a.c"], handler: "a.b" },
    { kind: "read", path: "/x", role: "anyone", recheck: "a.c", handler: "a.b" },
    { kind: "event", name: "chain", handler: "a.b" },
    { kind: "event", name: "chain", role: "user", handler: "a.b" },
    { kind: "event", name: "chain", path: "/x", handler: "a.b" },
    { kind: "event", name: "", handler: "a.b" },
    { kind: "event", name: "a b", handler: "a.b" },
    { kind: "event", name: "a b", handler: "a.b" },
    { kind: "event", handler: "a.b" },
    { kind: "request", path: "", role: "user", handler: "a.b" },
    { kind: "request", path: "/x", name: "n", role: "user", handler: "a.b" },
    { kind: "request", path: "/x", handler: "a.b" },
    { kind: "request", path: "/x", role: "admin", handler: "a.b" },
    { kind: "request", path: "/x", role: "a.Admin", handler: "a.b" },
    { kind: "request", path: "/x", role: "a.b.c", handler: "a.b" },
    { kind: "request", path: "/x", role: null, handler: "a.b" },
    { kind: "request", path: "/x", role: "user", checks: "a.b", handler: "a.b" },
    { kind: "request", path: "/x", role: "user", checks: ["a"], handler: "a.b" },
    { kind: "request", path: "/x", role: "user", checks: ["A.b"], handler: "a.b" },
    { kind: "request", path: "/x", role: "user", checks: ["a.b.c.d"], handler: "a.b" },
    { kind: "request", path: "/x", role: "user", recheck: "x", handler: "a.b" },
    { kind: "request", path: "/x", role: "user" },
    { kind: "request", path: "/x", role: "user", handler: 3 },
    { kind: "request", path: "/x", role: "user", handler: "kernel.nope" },
    { kind: "read", path: "/x", role: "root", handler: "kernel.route" },
    { kind: "request", path: "/x", role: "root", checks: ["a.b"], handler: "kernel.route" },
    { kind: "request", path: "/x", role: "user", handler: "kernel.route" },
    { kind: "request", path: "/x", role: "root", handler: "kernel.claim" },
    { kind: "request", path: "/x", role: "anyone", handler: "a.b" },
    { kind: "request", path: "/x", role: "anyone", checks: [], handler: "a.b" },
    { kind: "request", path: "/x", role: "user", handler: "a.b", transport: "http" },
    { kind: "request", path: "/x", role: "user", handler: "a.b", app: null },
    { kind: "nope" },
    { path: 5, kind: "request", role: "user", handler: "a.b" },
    [], null, "x", 5,
  ];
  return rows.map((r) => {
    const text = JSON.stringify(r);
    const isObj = !!r && typeof r === "object" && !Array.isArray(r);
    return { text, problem: rowProblem(r) ?? null, ...(isObj ? { key: rowKey(r as DispatchRow), app: rowApp(r as DispatchRow) ?? null } : {}) };
  });
}

function configVectors() {
  const texts = [
    "{}", "null", "[]", "5", '"x"',
    '{"defaults": {"a": "b", "fuelPerStep": "9"}}', '{"defaults": {"a": 1}}', '{"defaults": null}', '{"defaults": ["x", "y"]}', '{"defaults": []}',
    `{"grants": {"root": ["${OWNER}"], "x.y": ["${STATUS}", "${OWNER}"]}}`, '{"grants": {"root": "x"}}', '{"grants": {"root": ["02"]}}', `{"grants": [["${OWNER}"]]}`,
    '{"feeds": 1}', '{"jobs": 1}', '{"peers": 1}', '{"names": 1}', '{"collect": 1}', '{"owner": 1}', '{"libp2p": 1}', '{"scopes": 1}', '{"roles": 1}',
    '{"extra": 1, "more": 2, "defaults": {}}', '{"owner": null}',
  ];
  return texts.map((text) => {
    try {
      const c = checkConfig(JSON.parse(text));
      return { text, config: JSON.stringify(c) };
    } catch (e) { return { text, error: (e as Error).message }; }
  });
}

/** The JS text the loader leans on: JSON.parse → JSON.stringify (compact and indent 2), Number → String, UTF-8 decoding. */
function textVectors() {
  const nums = [0, -0, 1, -1, 0.1, 1.5, 1e21, 1e-7, 123e-9, 1e20, 123456789012345680000, 2 ** 53, 2 ** 53 + 2, -(2 ** 60), 5e-324, 1.7976931348623157e308, 0.000001, 1234.5678, 100, 1e6, 3.14159e-10];
  const json = [
    '{"b":1,"a":[1,{"z":null,"10":2,"2":3}],"c":"x\\u2028\\u0001\\"q\\\\é😀","":{},"e":[]}',
    '{"install":["../x",{"url":"http://h/x.tgz","hash":"aa"}],"routes":[{"kind":"read","path":"/","prefix":true,"n":1.5,"m":-0}]}',
    '[1e400, -1e400, 1E2, 0.5e-3, "\\ud83d\\ude00", "\\u00e9"]',
    '{"a":1,"a":2,"b":{"x":1},"b":3}',
  ];
  const utf8 = ["e282", "e28241", "f09f98", "f09f9841", "c0af", "eda080", "f4908080", "ff41", "efbbbf7b7d", "c3a9e282ac", "80", "f8888080"];
  return {
    numbers: nums.map((n) => ({ bits: Buffer.from(new Float64Array([n]).buffer).toString("hex"), text: String(n) })),
    json: json.map((t) => ({ text: t, compact: JSON.stringify(JSON.parse(t)), indent: JSON.stringify(JSON.parse(t), null, 2) })),
    utf8: utf8.map((h) => ({ hex: h, buffer: Buffer.from(h, "hex").toString("utf8"), decoder: new TextDecoder().decode(Buffer.from(h, "hex")) })),
  };
}

// ---------------------------------------------------------------- plan

/** Every block the plan vectors name, once: CID → hex (plan.json `blocks`). */
const BLOCKS = new Map<string, string>();
const table = (c: CID, b: Uint8Array): string => { const k = c.toString(); if (!BLOCKS.has(k)) BLOCKS.set(k, hex(b)); return k; };

/** A view over a MemBlocks store: the records put, the heads, the table folded from row ops. */
class View {
  mem = new MemBlocks();
  heads: Array<{ name: string; root: CID }> = [];
  dispatch: DispatchRow[] = [...DEFAULT_ROWS] as DispatchRow[];
  view(): InstanceView {
    const m = this.mem;
    return { store: { bytes: (c: CID) => m.bytes(c), has: (c: CID) => m.has(c), get: async (c: CID) => dagCbor.decode(await m.bytes(c)), putBlock: (c: CID, b: Uint8Array) => m.putBlock(c, b) } as never, identity: IDENTITY, heads: [...this.heads], dispatch: [...this.dispatch] };
  }
  put(v: unknown): CID { const e = encode(v); this.mem.map.set(e.cid.toString(), { cid: e.cid, bytes: e.bytes }); return e.cid; }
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

/** A copy of the test app named `name` at `dir` (plan.test.ts appCopy), its manifest passed through `edit`. */
async function appCopy(dir: string, name: string, edit: (m: Record<string, any>) => void = () => {}) {
  await fs.rm(dir, { recursive: true, force: true });
  await fs.cp(NEXT_APP, dir, { recursive: true });
  const m = JSON.parse(await fs.readFile(join(dir, "etc/app.json"), "utf8")) as Record<string, any>;
  const re = (x: unknown) => typeof x === "string" ? x.replace(/^(\/?)next([./]|$)/, `$1${name}$2`) : x;
  m.routes = (m.routes as Array<Record<string, unknown>>).map((r) => Object.fromEntries(Object.entries(r).map(([k, v]) => [k, Array.isArray(v) ? v.map(re) : re(v)])));
  m.name = name;
  edit(m);
  await fs.writeFile(join(dir, "etc/app.json"), `${JSON.stringify(m, null, 2)}\n`);
}

async function appTreeOf(dir: string): Promise<{ t: AppTree; dump: Record<string, unknown> }> {
  const t = await readApp(dir);
  // readApp's records come in the order a concurrent scan finished them: fixed here (by CID) so the vector is stable.
  t.records.sort((a, b) => (a.cid.toString() < b.cid.toString() ? -1 : a.cid.toString() > b.cid.toString() ? 1 : 0));
  const files: string[] = [];
  const walk = async (d: string, at: string) => { for (const e of await fs.readdir(d, { withFileTypes: true })) { const p = at ? `${at}/${e.name}` : e.name; if (appIgnore(p)) continue; if (e.isDirectory()) await walk(join(d, e.name), p); else if (e.isFile()) files.push(p); } };
  await walk(dir, "");
  const read: Record<string, string> = {};
  for (const p of files) { const b = t.read(p); if (b && (p.startsWith("bin/"))) read[p] = table(rawCid(b), b); }
  return { t, dump: { root: t.root.toString(), records: t.records.map((r) => table(r.cid, r.bytes)), manifest: await fs.readFile(join(dir, "etc/app.json"), "utf8"), files, read } };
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

async function planVectors(): Promise<unknown[]> {
  const work = join(GEN, "plan-work");
  await fs.rm(work, { recursive: true, force: true });
  const out: Array<Record<string, unknown>> = [];
  const v = new View();
  const modules: Record<string, Uint8Array> = {};
  const extra = { get: async (c: CID) => modules[c.toString()] };
  const rowsDump = (rows: Array<{ op: string; row: DispatchRow }>) => rows.map((r) => ({ op: r.op, row: hex(dagCbor.encode(r.row)) }));
  const install = async (name: string, dir: string, apply = true) => {
    const { t, dump } = await appTreeOf(dir);
    const rec: Record<string, unknown> = { name, op: "install", view: v.dump(), app: dump, modules: Object.values(modules).map((b) => table(rawCid(b), b)) };
    try {
      const p = await planInstall(t, v.view(), { modules: extra });
      rec.plan = planDump(p);
      if (apply) v.apply(p);
    } catch (e) { rec.error = (e as Error).message; }
    out.push(rec);
  };
  const uninstall = async (app: string) => {
    const rec: Record<string, unknown> = { name: `uninstall ${app}`, op: "uninstall", app, view: v.dump() };
    try {
      const p = await planUninstall(app, v.view());
      Object.assign(rec, { rows: rowsDump(p.rows), grants: p.grants.map((g) => hex(dagCbor.encode(g))), requests: uninstallRequests(p).map((r) => ({ path: r.path, body: hex(r.body) })) });
    } catch (e) { rec.error = (e as Error).message; }
    out.push(rec);
  };
  const root = async (name: string, op: "add" | "remove", row: unknown) => {
    const rec: Record<string, unknown> = { name, op: "root", rootOp: op, row: JSON.stringify(row), view: v.dump() };
    try { rec.rows = rowsDump((await planRootRoute(v.view(), op, row as DispatchRow)).rows); } catch (e) { rec.error = (e as Error).message; }
    out.push(rec);
  };
  // The image's root row naming the app (an Open Exchange swap page row).
  v.dispatch.push({ kind: "read", path: "/", prefix: true, role: "anyone", handler: "one.main.read" } as DispatchRow);
  await appCopy(join(work, "one"), "one", (m) => { m.calls = { signer: ["2/x"], wallet: "*" }; m.services = ["signer"]; m.provides = [{ interface: "one.api/1", functions: { get: { writes: false } } }]; m.config = { a: 1 }; });
  await install("install one", join(work, "one"));
  v.head("grants", v.put({ kind: "grants", roles: {}, calls: { one: { signer: ["2/x", "3/old"], wallet: ["*"] } }, services: { one: ["signer"] } }));
  await install("install one again (nothing changes)", join(work, "one"), false);
  await appCopy(join(work, "one-v2"), "one", (m) => {
    m.version = "0.2.0";
    m.routes = m.routes.filter((r: Record<string, unknown>) => r.path !== "/one/root");
    for (const r of m.routes) if (r.path === "/one/admin") r.role = "user";
    m.routes.push({ kind: "request", path: "/one/extra", role: "user", handler: "one.main.handle" });
    m.calls = { signer: ["2/x"] };
    m.provides = [{ interface: "one.api/1", functions: { get: { writes: false } } }];
  });
  await install("update one", join(work, "one-v2"));
  await appCopy(join(work, "two"), "two", (m) => { m.requires = ["one.api/1"]; m.routes.push({ kind: "request", path: "/two/c", role: "user", checks: ["one.main.pass"], handler: "two.main.handle" }); });
  await install("install two (requires one's interface; a check of one's)", join(work, "two"));
  const wasm = await fs.readFile(join(NEXT_APP, "bin/next.wasm"));
  await appCopy(join(work, "three"), "three", (m) => { m.programs = { main: "bin/three.cid" }; m.requires = ["nope.api/1"]; });
  await fs.writeFile(join(work, "three/bin/three.cid"), `  ${rawCid(wasm).toString()}\n`);
  await install("install three (requires what nothing provides)", join(work, "three"), false);
  await appCopy(join(work, "threeb"), "threeb", (m) => { m.programs = { main: "bin/three.cid" }; });
  await fs.writeFile(join(work, "threeb/bin/three.cid"), `\ufeff  ${rawCid(wasm).toString()}\n`);
  await install("install threeb (a program by CID the instance holds)", join(work, "threeb"));
  await appCopy(join(work, "four"), "four", (m) => { m.programs = { main: "bin/four.cid" }; });
  const fourMod = new Uint8Array([0, 0x61, 0x73, 0x6d, 1, 0, 0, 0, 9]);
  await fs.writeFile(join(work, "four/bin/four.cid"), `${rawCid(fourMod).toString()}\n`);
  await fs.writeFile(join(work, "four/bin/four.json"), JSON.stringify({ inputs: { a: "cid" }, description: "four's program", services: null }));
  await install("install four (module unknown)", join(work, "four"), false);
  modules[rawCid(fourMod).toString()] = fourMod;
  await install("install four (module from the host)", join(work, "four"));
  await appCopy(join(work, "fourb"), "fourb", (m) => { m.programs = { main: "bin/x.cid" }; });
  await fs.writeFile(join(work, "fourb/bin/x.cid"), "not a cid");
  await install("install fourb (not a CID)", join(work, "fourb"), false);
  await fs.writeFile(join(work, "fourb/bin/x.cid"), encode({ a: 1 }).cid.toString());
  await install("install fourb (not a raw CID)", join(work, "fourb"), false);
  v.dispatch.push({ kind: "request", path: "/five/x", role: "root", handler: "kernel.head" } as DispatchRow, { kind: "request", path: "/five/y", role: "user", handler: "one.main.handle" } as DispatchRow);
  await appCopy(join(work, "five"), "five", (m) => { m.routes.push({ kind: "request", path: "/five/x", role: "root", handler: "five.main.handle" }); });
  await install("install five (a root row's key)", join(work, "five"), false);
  await appCopy(join(work, "fiveb"), "fiveb", (m) => { m.name = "five"; m.routes = [{ kind: "request", path: "/five/y", role: "root", handler: "five.main.handle" }]; });
  await install("install five (another app's row's key)", join(work, "fiveb"), false);
  await appCopy(join(work, "six"), "six", (m) => { m.routes.push({ kind: "request", path: "/six/c", role: "user", checks: ["nobody.main.pass"], handler: "six.main.handle" }); });
  await install("install six (a check of no app)", join(work, "six"), false);
  await appCopy(join(work, "seven"), "seven", (m) => { m.routes.push({ kind: "request", path: "/seven/c", role: "user", checks: ["one.nope.pass", "one.constructor.x"], handler: "seven.main.handle" }); });
  await install("install seven (a check of no program)", join(work, "seven"), false);
  await appCopy(join(work, "eleven"), "eleven", (m) => { m.routes.push({ kind: "request", path: "/eleven/c", role: "user", checks: ["one.constructor.x"], handler: "eleven.main.handle" }); });
  await install("install eleven (a check naming Object.prototype's `constructor`: `in` finds it)", join(work, "eleven"), false);
  v.head("eight/app", v.put({ kind: "not an app" }));
  await appCopy(join(work, "eight"), "eight");
  await install("install eight (its head is another's)", join(work, "eight"), false);
  await appCopy(join(work, "nine"), "nine", (m) => { m.programs = { main: "bin/next.wasm", other: "bin/next.wasm" }; m.routes = [{ kind: "request", path: "/nine/x", role: "user", handler: "nine.main.handle" }, { kind: "request", path: "/nine/y", role: "user", checks: ["two.pass"], handler: "nine.other.handle" }]; });
  await install("install nine (a check naming a one-program app by <app>.<fn>)", join(work, "nine"));
  await appCopy(join(work, "ten"), "ten", (m) => { m.programs = { main: "bin/next.wasm", other: "bin/next.wasm" }; m.routes = [{ kind: "request", path: "/ten/y", role: "user", checks: ["nine.pass"], handler: "ten.other.handle" }]; });
  await install("install ten (a check naming a two-program app by <app>.<fn>)", join(work, "ten"), false);
  await fs.writeFile(join(work, "ten/bin/next.wasm"), "not wasm");
  await install("install ten (not wasm)", join(work, "ten"), false);
  await uninstall("one");
  await uninstall("none");
  await root("root add", "add", { kind: "request", path: "/ping", role: "user", checks: ["one.main.pass"], recheck: "two.main.unspent", handler: "one.main.handle" });
  await root("root add kernel", "add", { kind: "request", path: "/k", role: "root", handler: "kernel.head" });
  await root("root add no app", "add", { kind: "request", path: "/ping", role: "user", handler: "zzz.main.handle" });
  await root("root add no program", "add", { kind: "request", path: "/ping", role: "user", handler: "one.nope.handle" });
  await root("root add two programs", "add", { kind: "request", path: "/ping", role: "user", handler: "nine.handle" });
  await root("root add bad row", "add", { kind: "request", path: "/ping", handler: "one.main.handle" });
  await root("root remove", "remove", { kind: "read", path: "/", prefix: true, role: "anyone", handler: "x.y" });
  await root("root remove none", "remove", { kind: "request", path: "/none", role: "user", handler: "one.main.handle" });
  return out;
}

// ---------------------------------------------------------------- main

async function main() {
  const { nextTree } = await makeTrees();
  const t = (n: string) => join(TREES, n);
  const DEFAULT = join(ROOT, "images/default");
  const cases: BootCase[] = [
    { name: "default-unowned", src: { kind: "image", dir: DEFAULT }, config: cfg() },
    { name: "default-owned", src: { kind: "image", dir: DEFAULT }, config: cfg({ owned: true }) },
    { name: "default-regtest-defaults", src: { kind: "image", dir: DEFAULT }, config: cfg({ owned: true, network: "regtest", defaults: { walletNetwork: "test", z: "1" } }) },
    { name: "next-inside", src: { kind: "image", dir: t("next-inside") }, config: cfg({ owned: true, overrides: { fuelPerStep: "5" }, appConfig: { next: { a: 1, nested: { b: 2 }, list: [1, "x"] } } }) },
    { name: "next-beside", src: { kind: "image", dir: t("next-beside") }, config: cfg() },
    { name: "overlay-next", src: { kind: "overlay", dirs: [t("overlay-next")] }, config: cfg({ owned: true }) },
    { name: "overlay-two", src: { kind: "overlay", dirs: [t("overlay-next"), t("overlay-root2")] }, config: cfg({ owned: true }) },
    { name: "tarball", src: { kind: "image", dir: t("tarball") }, config: cfg({ owned: true }) },
    { name: "r-haslog", src: { kind: "image", dir: DEFAULT }, config: cfg(), twice: true },
    { name: "r-hash", src: { kind: "image", dir: t("r-hash") }, config: cfg({ owned: true }) },
    { name: "r-404", src: { kind: "image", dir: t("r-404") }, config: cfg({ owned: true }) },
    { name: "r-bin", src: { kind: "image", dir: t("r-bin") }, config: cfg({ owned: true }) },
    { name: "r-gone", src: { kind: "image", dir: t("r-gone") }, config: cfg({ owned: true }) },
    { name: "r-noclaim", src: { kind: "image", dir: t("r-noclaim") }, config: cfg() },
    { name: "r-noclaim-owned", src: { kind: "image", dir: t("r-noclaim") }, config: cfg({ owned: true }) },
    { name: "r-twice", src: { kind: "image", dir: t("r-twice") }, config: cfg({ owned: true }) },
    { name: "r-notdir", src: { kind: "image", dir: t("r-notdir") }, config: cfg({ owned: true }) },
    { name: "r-noroutes", src: { kind: "image", dir: t("r-noroutes") }, config: cfg({ owned: true }) },
    { name: "r-row", src: { kind: "image", dir: t("r-row") }, config: cfg({ owned: true }) },
    { name: "r-rowtwice", src: { kind: "image", dir: t("r-rowtwice") }, config: cfg({ owned: true }) },
    { name: "r-config", src: { kind: "image", dir: t("r-config") }, config: cfg({ owned: true }) },
    { name: "r-config2", src: { kind: "image", dir: t("r-config2") }, config: cfg({ owned: true }) },
    { name: "r-taken", src: { kind: "image", dir: t("r-taken") }, config: cfg({ owned: true }) },
    { name: "r-rootnoapp", src: { kind: "image", dir: t("r-rootnoapp") }, config: cfg({ owned: true }) },
    { name: "r-manifest", src: { kind: "image", dir: t("r-manifest") }, config: cfg({ owned: true }) },
    { name: "r-appsjson", src: { kind: "image", dir: t("r-appsjson") }, config: cfg({ owned: true }) },
    { name: "r-overlay-collide", src: { kind: "overlay", dirs: [t("overlay-collide")] }, config: cfg({ owned: true }) },
    { name: "r-overlay-both", src: { kind: "overlay", dirs: [t("overlay-next"), t("overlay-twice")] }, config: cfg({ owned: true }) },
    { name: "r-identity", src: { kind: "image", dir: DEFAULT }, config: cfg({ identity: "nope" }) },
  ];
  // Sibling worktrees: first-cut's image (the chain app + the overlay beside it) and Open Exchange's images.
  const CHAIN = join(AGENT_ENV, "wt-skein-chain-next"), OVERLAY = join(AGENT_ENV, "wt-skein-overlay-next");
  const gen: BootCase[] = [];
  if (existsSync(join(CHAIN, "bin/chain.wasm")) && existsSync(join(OVERLAY, "bin/overlay.wasm"))) {
    const d = join(GEN, "trees/first-cut");
    await writeTree(d, { "etc/routes.json": routes(), "etc/config.json": "{}", "etc/apps.json": json({ install: [beside(d, CHAIN), beside(d, OVERLAY)] }) });
    gen.push({ name: "first-cut", src: { kind: "image", dir: d }, config: cfg({ owned: true, network: "regtest" }), gen: true });
  } else console.log("first-cut: the chain app and the overlay worktrees are absent: skipped");
  const OX = join(AGENT_ENV, "wt-open-exchange-next/image");
  for (const n of ["swap", "token", "discovery"]) {
    if (existsSync(join(OX, n))) gen.push({ name: `ox-${n}`, src: { kind: "overlay", dirs: [realpathSync(join(OX, n))] }, config: cfg({ owned: true }), gen: true });
    else console.log(`ox-${n}: ${join(OX, n)} absent: skipped`);
  }

  const stop = await serveTarball();
  try {
    const bundles = join(OUT, "bundles");
    await fs.rm(bundles, { recursive: true, force: true });
    const boots = [];
    for (const c of cases) boots.push(await runBoot(c, bundles));
    await fs.writeFile(join(OUT, "boot.json"), `${JSON.stringify({ tarball: { host: TARBALL_HOST, file: "next.tgz", tree: nextTree }, cases: boots }, null, 1)}\n`);
    console.log(`${rel(join(OUT, "boot.json"))}: ${boots.length} cases (${boots.filter((b) => b.error).length} refusals)`);
    await fs.mkdir(GEN, { recursive: true });
    const genBoots = [];
    for (const c of gen) genBoots.push(await runBoot(c, join(GEN, "bundles")));
    await fs.writeFile(join(GEN, "boot.json"), `${JSON.stringify({ cases: genBoots }, null, 1)}\n`);
    console.log(`${rel(join(GEN, "boot.json"))}: ${genBoots.length} cases (${genBoots.filter((b) => b.error).map((b) => `${b.name}: ${b.error}`).join("; ") || "no refusals"})`);
  } finally { stop(); }

  const trees = [];
  for (const [d, ignore] of [[join(ROOT, "images/default"), "default"], [NEXT_APP, "app"], ...(await fs.readdir(TREES)).map((n) => [join(TREES, n), "default"])] as Array<[string, string]>) {
    trees.push({ dir: rel(d), ignore, tree: (await scan(new MemBlocks(), d, { ignore: ignore === "app" ? appIgnore : defaultIgnore })).toString() });
  }
  await fs.writeFile(join(OUT, "trees.json"), `${JSON.stringify(trees, null, 1)}\n`);
  const m = manifestVectors();
  await fs.writeFile(join(OUT, "manifest.json"), `${JSON.stringify(m, null, 1)}\n`);
  await fs.writeFile(join(OUT, "rows.json"), `${JSON.stringify(rowVectors(), null, 1)}\n`);
  await fs.writeFile(join(OUT, "config.json"), `${JSON.stringify(configVectors(), null, 1)}\n`);
  await fs.writeFile(join(OUT, "text.json"), `${JSON.stringify(textVectors(), null, 1)}\n`);
  const p = await planVectors();
  await fs.writeFile(join(OUT, "plan.json"), `${JSON.stringify({ blocks: Object.fromEntries(BLOCKS), steps: p }, null, 1)}\n`);
  console.log(`manifest ${m.length}, rows ${rowVectors().length}, config ${configVectors().length}, plan ${p.length} (${(p as Array<{ error?: string }>).filter((x) => x.error).length} refusals), trees ${trees.length}`);
}

await main();

// GH0's golden vectors (plan-go-host.md section D, GH0): what the Node host encodes, written for the Go
// host's tests to match byte for byte. Run from the repo root:
//
//   node --experimental-strip-types --no-warnings host-go/fixtures/golden.ts
//
// Writes host-go/testdata/cbor/*.json:
//   values.json   the codec corpus: {name, value, cbor (hex), cid}
//   records.json  what the host builds, through the Node host's own functions: request records with each
//                 signature scheme (none, brc104, signed) and the `signed` preimage, the events `chain`,
//                 `chain/proof` and `status`, the status service's REJECTED request, the frames the host
//                 sends the kernel, a genesis and its entry from images/default with the test app (born
//                 owned and unowned), and the install plan's records and requests
//   cids.json     CIDs of bytes (dag-cbor, raw, git-raw) and CID strings parsed and printed
//   trees.json    git tree ids of directories (scan.ts over tree.ts): images/default, the test app, the
//                 chain and overlay app worktrees beside this one, and a constructed tree of every kind
//   reject.json   bytes that are not strict DAG-CBOR, with what @ipld/dag-cbor does with each
//
// A value is written in a typed JSON form the Go tests read back: null, true/false, a JSON string (text),
// {"int": "<decimal>"}, {"float": <number>}, {"bytes": "<hex>"}, {"cid": "<string>"}, [..] (a list),
// {"map": {..}} (a map).
//
// Nothing here changes a file outside host-go/testdata/ (temporary directories under host-go/testdata/gen/).

import { execFileSync } from "node:child_process";
import { createHash } from "node:crypto";
import { existsSync } from "node:fs";
import * as fs from "node:fs/promises";
import { join, relative, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { PrivateKey, ProtoWallet } from "@bsv/sdk";
import * as dagCbor from "@ipld/dag-cbor";
import { base58btc } from "multiformats/bases/base58";
import { CID } from "multiformats/cid";
import { encode } from "../../src/runtime/cid.ts";
import { hashBlob } from "../../src/runtime/tree.ts";
import { scan, defaultIgnore } from "../../src/dev/scan.ts";
import { appIgnore, readApp } from "../../src/host/install.ts";
import { boot, imageSource, MemBlocks, rawCid, WASM_DIR, wasmDirObjects } from "../../src/host/boot.ts";
import { installRequests, planInstall, type InstanceView } from "../../src/host/plan.ts";
import { requestRecord } from "../../src/host/door.ts";
import { requestPayload, signedPreimage, signRequest, CLAIM_PATH } from "../../src/client/raw.ts";
import { proofOf, statusBodyOf } from "../../src/host/arc.ts";
import { statusOf, txCid } from "../../src/host/feeds.ts";
import { Signer } from "../../src/host/signer.ts";
import { CHAIN_EVENT, PROOF_EVENT, REJECTED_PATH } from "../../src/host/router.ts";
import type { GenesisConfig } from "../../src/host/genesis.ts";
import type { Stamp } from "../../src/runtime/syscalls.ts";

const HERE = fileURLToPath(new URL(".", import.meta.url));
const REPO = resolve(HERE, "../..");
const OUT = join(REPO, "host-go/testdata/cbor");
const GEN = join(REPO, "host-go/testdata/gen/golden");

const hex = (b: Uint8Array) => Buffer.from(b).toString("hex");
const unhex = (s: string) => Uint8Array.from(Buffer.from(s, "hex"));

// ---------------------------------------------------------------- the typed JSON form

function typed(v: unknown): unknown {
  if (v === null) return null;
  if (typeof v === "boolean" || typeof v === "string") return v;
  if (typeof v === "bigint") return { int: v.toString() };
  // cborg writes a number as an integer only when it is a safe integer; any other number is a float.
  if (typeof v === "number") return Number.isSafeInteger(v) ? { int: String(v) } : { float: v };
  if (v instanceof Uint8Array) return { bytes: hex(v) };
  const c = CID.asCID(v);
  if (c) return { cid: c.toString() };
  if (Array.isArray(v)) return v.map(typed);
  if (typeof v === "object") {
    const out: Record<string, unknown> = {};
    for (const [k, x] of Object.entries(v as Record<string, unknown>)) if (x !== undefined) out[k] = typed(x);
    return { map: out };
  }
  throw new Error(`no typed form for ${typeof v}`);
}

/** A vector: the value, its encoding by the host's encode (cid.ts), its CID. */
function vector(name: string, value: unknown, extra: Record<string, unknown> = {}) {
  const { cid, bytes } = encode(value);
  return { name, ...extra, value: typed(dagCbor.decode(bytes)), cbor: hex(bytes), cid: cid.toString() };
}

/** A vector of bytes the host built itself (not through cid.ts encode): checked to be what encode would write. */
function built(name: string, bytes: Uint8Array, extra: Record<string, unknown> = {}) {
  const v = vector(name, dagCbor.decode(bytes), extra);
  if (v.cbor !== hex(bytes)) throw new Error(`${name}: the host's bytes are not what encode writes`);
  return v;
}

// ---------------------------------------------------------------- values

function values() {
  const out = [];
  const ints: Array<number | bigint> = [0, 1, 23, 24, 255, 256, 65535, 65536, 4294967295, 4294967296, Number.MAX_SAFE_INTEGER,
    -1, -24, -25, -256, -257, -65536, -65537, -4294967296, -4294967297, -Number.MAX_SAFE_INTEGER,
    2n ** 63n - 1n, 2n ** 63n, 2n ** 64n - 1n, -(2n ** 63n), -(2n ** 63n) - 1n, -(2n ** 64n)];
  for (const i of ints) out.push(vector(`int ${i}`, i));
  for (const f of [1.5, -2.25, 0.1, 1e300, -5e-324, 3.141592653589793, 2 ** 53, -(2 ** 60)]) out.push(vector(`float ${f}`, f));
  for (const s of ["", "a", "é", "日本語", "😀", "x".repeat(23), "x".repeat(24), "y".repeat(255), "y".repeat(256), "z".repeat(65536)]) out.push(vector(`text ${s.length}`, s));
  for (const n of [0, 1, 23, 24, 255, 256]) out.push(vector(`bytes ${n}`, Uint8Array.from({ length: n }, (_, i) => i & 0xff)));
  out.push(vector("null", null), vector("true", true), vector("false", false));
  out.push(vector("list empty", []), vector("list nested", [1, [2, [3, []]], "x"]), vector("list 24", Array.from({ length: 24 }, (_, i) => i)));
  out.push(vector("map empty", {}));
  out.push(vector("map key order", { b: 1, a: 2, aa: 3, z: 4, "10": 5, "": 6, "é": 7, B: 8, ab: 9, aaa: 10, zz: 11 }));
  out.push(vector("map nested", { outer: { inner: { deep: [1, { x: true }] } }, list: [{ b: 1, a: 2 }] }));
  out.push(vector("map 24 keys", Object.fromEntries(Array.from({ length: 24 }, (_, i) => [`k${i}`, i]))));
  const dc = encode({ hello: "world" }).cid;
  out.push(vector("cid dag-cbor", dc));
  out.push(vector("cid raw", rawCid(new TextEncoder().encode("module"))));
  out.push(vector("cid git-raw", hashBlob(new TextEncoder().encode("hi\n")).cid));
  out.push(vector("cid bitcoin-tx", txCid("a".repeat(63) + "b")));
  out.push(vector("cid v0", CID.parse("QmbWqxBEKC3P8tqsKc98xmWNzrzDtRLMiMPL8wBuTGsMnR")));
  out.push(vector("mixed record", { kind: "x", cid: dc, list: [dc, new Uint8Array([1, 2, 3]), null, -1, 2n ** 64n - 1n], f: 0.5 }));
  return out;
}

// ---------------------------------------------------------------- records

const STAMP: Stamp = [1764547200, 123000000];
const key = (n: number) => PrivateKey.fromHex(n.toString(16).padStart(64, "0"));

async function records() {
  const out = [];
  const ownerKey = key(0x1001), instanceKey = key(0x2002);
  const owner = new ProtoWallet(ownerKey);
  const identity = instanceKey.toPublicKey().toString();
  const statusKey = new Signer(key(0x3003)).providerKey("status");
  const nonce = Uint8Array.from({ length: 16 }, (_, i) => i + 1);

  // Request records: no signature (a content-proven row), BRC-104, `signed`.
  const plain = requestRecord({
    method: "POST", path: "/@golden/next/proven", query: "?a=1&b=two",
    headers: { "content-type": "application/octet-stream", accept: "*/*", "x-bsv-topic": "tm_x", "user-agent": "golden", authorization: "Bearer t" },
    body: new TextEncoder().encode("a body"),
  });
  if ("problem" in plain) throw new Error(plain.problem);
  out.push(vector("request unsigned", plain.record));
  const brc = requestRecord({
    method: "POST", path: "/next/user", query: "",
    headers: {
      "content-type": "application/json", "x-bsv-auth-version": "0.1", "x-bsv-auth-identity-key": ownerKey.toPublicKey().toString().toUpperCase(),
      "x-bsv-auth-nonce": Buffer.from(nonce).toString("base64"), "x-bsv-auth-your-nonce": Buffer.from(nonce.slice().reverse()).toString("base64"),
      "x-bsv-auth-request-id": Buffer.alloc(32, 7).toString("base64"), "x-bsv-auth-signature": "3045022100" + "ab".repeat(32) + "0220" + "cd".repeat(32),
      "x-bsv-pay": "1",
    },
    body: new TextEncoder().encode("{\"x\":1}"),
  });
  if ("problem" in brc) throw new Error(brc.problem);
  out.push(vector("request brc104", brc.record));
  const payload = requestPayload("POST", "/next/root", { op: "set", n: 3, list: ["a", "b"] });
  const signed = await signRequest(owner, { recipient: identity, payload, nonce });
  out.push(vector("request signed", signed));
  const sig = signed.signature as { sender: Uint8Array; recipient: Uint8Array; nonce: Uint8Array };
  out.push(built("signed preimage", signedPreimage(sig.sender, sig.recipient, sig.nonce, signed.payload)));
  const claim = await signRequest(owner, { recipient: identity, payload: requestPayload("POST", CLAIM_PATH, { handle: "golden", domain: "golden.test" }), nonce });
  out.push(vector("request signed claim", claim));
  out.push(vector("request signed empty body", await signRequest(owner, { recipient: identity, payload: requestPayload("GET", "/next/read/x"), nonce })));

  // Events: the chain pointer event, Arcade's status as a record, a proof, the REJECTED status body and request.
  const txid = "4a5e1e4baab89f3a32518a88c31bc87f618f76673e2cc77ab2127b7afdeda33b";
  out.push(vector("event chain", { kind: "chain", root: encode({ kind: "chain-record", height: 812345 }).cid, height: 812345 }, { event: CHAIN_EVENT }));
  const mined = statusOf({ txid: txid.toUpperCase(), txStatus: "MINED", merklePath: "fe0102030405", blockHeight: 812345, blockHash: "00".repeat(32), extraInfo: "", status: 200 });
  if (typeof mined === "string") throw new Error(mined);
  out.push(vector("event status mined", mined));
  const proof = proofOf(mined);
  if (!proof) throw new Error("no proof");
  out.push(vector("event proof", proof, { event: PROOF_EVENT }));
  const rejected = statusOf({ txid, txStatus: "REJECTED", extraInfo: "double spend", status: 465 });
  if (typeof rejected === "string") throw new Error(rejected);
  out.push(vector("event status rejected", rejected));
  const body = statusBodyOf(rejected);
  out.push(vector("status body rejected", body));
  out.push(vector("status body seen", statusBodyOf({ txid, txStatus: "SEEN_ON_NETWORK", blockHeight: 5 })));
  // router.ts statusRequest: signed by the status service's key to REJECTED_PATH (the nonce fixed here).
  const statusReq = await signRequest(new ProtoWallet(statusKey), { recipient: identity, payload: { method: "POST", path: REJECTED_PATH, query: "", headers: { "content-type": "application/cbor" }, body: dagCbor.encode(body) }, nonce });
  out.push(vector("request status rejected", statusReq));

  // The frames the host sends the kernel (wasm-kernel.ts: encode({op, v: v ?? null})).
  const frame = (op: string, v?: unknown) => ({ op, v: v ?? null });
  out.push(vector("frame check request", frame("check", { request: signed, time: STAMP })));
  out.push(vector("frame check request base", frame("check", { request: plain.record, base: 7, time: STAMP })));
  out.push(vector("frame check event", frame("check", { event: { kind: "chain", root: encode({ h: 1 }).cid, height: 1 }, name: CHAIN_EVENT, time: STAMP })));
  out.push(vector("frame tip", frame("tip")));
  out.push(vector("frame head", frame("head", "next/app")));
  out.push(vector("frame putblock", frame("putblock", { cid: hashBlob(new TextEncoder().encode("x")).cid, bytes: hashBlob(new TextEncoder().encode("x")).object })));
  out.push(vector("frame call", frame("call", { program: encode({ p: 1 }).cid, fn: "read", arg: new Uint8Array([1, 2]), caller: ownerKey.toPublicKey().encode(true) as unknown as Uint8Array, now: 1764547200123 })));

  // A genesis and its entry: images/default with the test app inside it, through boot() (the loader) as
  // Router.bootRow does it (imageConfig: chain.status for the status key; root for an owner at birth).
  const img = join(GEN, "image");
  await fs.rm(img, { recursive: true, force: true });
  await fs.mkdir(join(img, "etc"), { recursive: true });
  await fs.cp(join(REPO, "images/default/etc/routes.json"), join(img, "etc/routes.json"));
  await fs.cp(join(REPO, "images/default/etc/config.json"), join(img, "etc/config.json"));
  await fs.cp(join(REPO, "programs/test/next-app"), join(img, "apps/next"), { recursive: true });
  await fs.writeFile(join(img, "etc/apps.json"), JSON.stringify({ install: ["apps/next"] }));
  for (const owned of [true, false]) {
    const blocks = new Map<string, { cid: CID; bytes: Uint8Array }>();
    let tip: CID | undefined;
    const putValue = (v: unknown) => { const e = encode(v); blocks.set(e.cid.toString(), { cid: e.cid, bytes: e.bytes }); return e.cid; };
    const k = {
      hasBlock: async (c: CID) => blocks.has(c.toString()),
      putBlock: async (c: CID, b: Uint8Array) => { blocks.set(c.toString(), { cid: c, bytes: b }); },
      store: {
        put: async (v: unknown) => putValue(v),
        get: async (c: CID) => dagCbor.decode(blocks.get(c.toString())!.bytes),
        log: { tip: async () => tip, append: async (e: unknown) => (tip = putValue(e)) },
      },
    };
    const c: GenesisConfig = {
      identity, handle: "golden", domain: "golden.test", network: "regtest",
      grants: { "chain.status": [statusKey.toPublicKey().toString()], ...(owned ? { root: [ownerKey.toPublicKey().toString()] } : {}) },
    };
    const b = await boot(k as never, await imageSource(img), c, STAMP);
    const entry = blocks.get(b.entry!.toString())!;
    const e = dagCbor.decode(entry.bytes) as { genesis: CID };
    const g = blocks.get(e.genesis.toString())!;
    const tag = owned ? "owned" : "unowned";
    out.push(built(`genesis ${tag}`, g.bytes));
    out.push(built(`genesis entry ${tag}`, entry.bytes));
    if (owned) {
      // The install at birth's records: every dag-cbor block the loader put (the program record, the app record).
      for (const x of [...blocks.values()].filter((x) => x.cid.code === 0x71 && !x.cid.equals(b.entry!) && !x.cid.equals(e.genesis))) {
        out.push(built(`birth record ${(dagCbor.decode(x.bytes) as { kind?: string }).kind ?? "?"} ${x.cid.toString().slice(-8)}`, x.bytes));
      }
    }
  }

  // The install plan of the test app into an instance holding the default image's rows only: its records and
  // root's requests (plan.ts installRequests: objects bundles, the head, the rows, the grants).
  const rows = JSON.parse(await fs.readFile(join(REPO, "images/default/etc/routes.json"), "utf8"));
  const mem = new MemBlocks();
  const view: InstanceView = {
    store: { bytes: (c: CID) => mem.bytes(c), has: (c: CID) => mem.has(c), get: async (c: CID) => dagCbor.decode(await mem.bytes(c)), putBlock: (c: CID, b: Uint8Array) => mem.putBlock(c, b) } as never,
    identity, heads: [], dispatch: rows,
  };
  const plan = await planInstall(await readApp(join(REPO, "programs/test/next-app")), view, { modules: wasmDirObjects(WASM_DIR) });
  for (const r of plan.records.filter((r) => r.cid.code === 0x71)) out.push(built(`plan record ${(dagCbor.decode(r.bytes) as { kind?: string }).kind ?? "?"} ${r.cid.toString().slice(-8)}`, r.bytes));
  installRequests(plan).forEach((r, i) => out.push(built(`plan request ${i} ${r.path}`, r.body, { path: r.path })));
  return out;
}

// ---------------------------------------------------------------- CIDs

function cids() {
  const of = [];
  for (const v of [{ hello: "world" }, [], { kind: "log", n: 0 }]) { const e = encode(v); of.push({ codec: "dag-cbor", input: hex(e.bytes), cid: e.cid.toString() }); }
  for (const s of ["", "module", "\0asm\x01\0\0\0"]) { const b = new TextEncoder().encode(s); of.push({ codec: "raw", input: hex(b), cid: rawCid(b).toString() }); }
  for (const s of ["", "hi\n"]) { const h = hashBlob(new TextEncoder().encode(s)); of.push({ codec: "git-raw", input: hex(h.object), cid: h.cid.toString() }); }
  const parse = [];
  const strings = [
    encode({ a: 1 }).cid.toString(),
    "QmbWqxBEKC3P8tqsKc98xmWNzrzDtRLMiMPL8wBuTGsMnR",
    encode({ a: 1 }).cid.toString(base58btc),
    txCid("4a5e1e4baab89f3a32518a88c31bc87f618f76673e2cc77ab2127b7afdeda33b").toString(),
    hashBlob(new Uint8Array()).cid.toString(),
  ];
  for (const s of strings) { const c = CID.parse(s); parse.push({ input: s, bytes: hex(c.bytes), string: c.toString() }); }
  return { of, parse };
}

// ---------------------------------------------------------------- trees

class Objects { has = async () => false; putBlock = async () => {}; bytes = async (): Promise<Uint8Array> => { throw new Error("no reads"); }; }

async function trees() {
  const out = [];
  const dirs: Array<[string, string, "default" | "app"]> = [
    ["images/default", "images/default", "default"],
    ["the test app", "programs/test/next-app", "app"],
    ["skein-chain next", "../wt-skein-chain-next", "app"],
    ["skein-overlay next", "../wt-skein-overlay-next", "app"],
  ];
  for (const [name, dir, ignore] of dirs) {
    const abs = resolve(REPO, dir);
    if (!existsSync(abs)) { console.log(`trees: ${dir}: absent, skipped`); continue; }
    const cid = await scan(new Objects(), abs, { ignore: ignore === "app" ? appIgnore : defaultIgnore });
    let commit: string | undefined;
    try { commit = execFileSync("git", ["-C", abs, "rev-parse", "HEAD"], { encoding: "utf8" }).trim(); } catch { commit = undefined; }
    out.push({ name, dir, ignore, cid: cid.toString(), ...(commit && !dir.startsWith("images") && !dir.startsWith("programs") ? { commit } : {}) });
  }
  // A constructed tree of every kind of entry: executable and plain files, a symbolic link, git's name order
  // (a directory sorts as if its name ended in "/"), empty directories (they vanish), ignored names.
  const files: Array<{ path: string; kind: "file" | "exec" | "link" | "dir"; data?: string; repeat?: number; target?: string }> = [
    { path: "foo.txt", kind: "file", data: hex(new TextEncoder().encode("foo\n")) },
    { path: "foo/bar", kind: "file", data: hex(new TextEncoder().encode("bar")) },
    { path: "foo0", kind: "file", data: "" },
    { path: "run.sh", kind: "exec", data: hex(new TextEncoder().encode("#!/bin/sh\necho hi\n")) },
    { path: "link", kind: "link", target: "foo/bar" },
    { path: "empty", kind: "dir" },
    { path: "deep/empty/er", kind: "dir" },
    { path: "日本/é.txt", kind: "file", data: hex(new TextEncoder().encode("unicode")) },
    { path: "node_modules/x", kind: "file", data: "00" },
    { path: "sub/.git", kind: "file", data: hex(new TextEncoder().encode("gitdir: elsewhere\n")) },
    { path: "zig-out/bin/x.wasm", kind: "file", data: "0061736d" },
    { path: ".zig-cache/h", kind: "file", data: "01" },
    { path: "zig-pkg/p", kind: "file", data: "02" },
    // Over scan.ts's 1 MiB streaming bound: `data` repeated `repeat` times.
    { path: "big.bin", kind: "file", data: hex(createHash("sha256").update("seed").digest()), repeat: 36000 },
  ];
  const at = join(GEN, "tree");
  await fs.rm(at, { recursive: true, force: true });
  for (const f of files) {
    const p = join(at, f.path);
    if (f.kind === "dir") { await fs.mkdir(p, { recursive: true }); continue; }
    await fs.mkdir(join(p, ".."), { recursive: true });
    if (f.kind === "link") { await fs.symlink(f.target!, p); continue; }
    await fs.writeFile(p, unhex(f.data!.repeat(f.repeat ?? 1)), { mode: f.kind === "exec" ? 0o755 : 0o644 });
    await fs.chmod(p, f.kind === "exec" ? 0o755 : 0o644);
  }
  for (const ignore of ["default", "app"] as const) {
    const cid = await scan(new Objects(), at, { ignore: ignore === "app" ? appIgnore : defaultIgnore });
    out.push({ name: `constructed (${ignore})`, files, ignore, cid: cid.toString() });
  }
  return out;
}

// ---------------------------------------------------------------- not strict DAG-CBOR

function reject() {
  const cases: Array<[string, string]> = [
    ["indefinite list", "9f01ff"],
    ["indefinite map", "bf6161 01ff"],
    ["indefinite text", "7f6161ff"],
    ["int not minimal (1 in 1 byte)", "1801"],
    ["int not minimal (23 in 2 bytes)", "190017"],
    ["negative not minimal", "3800"],
    ["length not minimal", "5801 00"],
    ["map keys unsorted", "a2616201616102"],
    ["map keys length-first violated", "a262616101616202"],
    ["map key twice", "a2616101616102"],
    ["map key not text", "a10101"],
    ["map key bytes", "a1416101"],
    ["float16", "f93e00"],
    ["float32", "fa3fc00000"],
    ["float64 NaN", "fb7ff8000000000000"],
    ["float64 infinity", "fb7ff0000000000000"],
    ["undefined", "f7"],
    ["simple value 16", "f0"],
    ["tag 1", "c11a514b67b0"],
    ["bignum tag 2", "c249010000000000000000"],
    ["tag 42 without the 0x00 prefix", "d82a5824" + "01711220" + "00".repeat(32)],
    ["tag 42 over text", "d82a6161"],
    ["tag 42 over a bad cid", "d82a4400017112"],
    ["trailing bytes", "0101"],
    ["truncated", "62 61"],
    ["text not utf-8", "62c328"],
  ];
  return cases.map(([name, h]) => {
    const b = unhex(h.replace(/ /g, ""));
    let js: string;
    try { const v = dagCbor.decode(b); js = `accepts: ${JSON.stringify(typed(v))}`; } catch (e) { js = `rejects: ${(e as Error).message}`; }
    return { name, cbor: hex(b), js };
  });
}

// ---------------------------------------------------------------- write

await fs.mkdir(OUT, { recursive: true });
const write = async (file: string, v: unknown) => {
  await fs.writeFile(join(OUT, file), `${JSON.stringify(v, null, 1)}\n`);
  console.log(`${relative(REPO, join(OUT, file))}: ${Array.isArray(v) ? `${v.length} vectors` : Object.entries(v as object).map(([k, x]) => `${k} ${(x as unknown[]).length}`).join(", ")}`);
};
await write("values.json", values());
await write("records.json", await records());
await write("cids.json", cids());
await write("trees.json", await trees());
await write("reject.json", reject());

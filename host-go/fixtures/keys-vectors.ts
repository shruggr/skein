// GH3's key vectors (plan-go-host-g1-g2.md D GH3): what the Node host's signer, server nonce and
// `signed` scheme make, for the Go host's tests to match byte for byte. Run from the repo root:
//
//   node --experimental-strip-types --no-warnings host-go/fixtures/keys-vectors.ts
//
// Writes host-go/testdata/keys/keys.json:
//   signers   Signer over fixed master keys and one-keys (signer.ts): per handle (a token id among
//             them) the identity, instance key, peer key and its peer ID (p2p.ts peerIdOf); the host
//             peer key; provider keys ("status", "http"); the wallet's identity and its answer to the
//             peer-key lookup by handle; refusals of bad handles
//   vars      signerOf / parseKey over settings (signer.ts, hostenv.ts): the key, or the refusal text;
//             a master.key made from the pinned random stream (its bytes)
//   signed    signRequest / signClaim with fixed nonces (raw.ts): the record and the preimage (dag-cbor)
//   nonces    createNonce with the 16 bytes pinned (crafted bytes: ASCII, ill-formed UTF-8, a BOM, …;
//             and the seeded stream), and verifyNonce of good, tampered and malformed nonces
//
// Every private key here is a test key made for this file: SHA-256 of a label. Nothing outside
// host-go/testdata/ is written (master.key files go to a temporary directory).

import "./pin-random.ts";
import { createHash } from "node:crypto";
import { mkdtempSync, readFileSync, rmSync, writeFileSync, mkdirSync } from "node:fs";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { PrivateKey, createNonce, verifyNonce } from "@bsv/sdk";
import * as dagCbor from "@ipld/dag-cbor";
import { Signer, signerOf } from "../../src/host/signer.ts";
import { parseKey } from "../../src/host/hostenv.ts";
import { peerIdOf } from "../../src/host/p2p.ts";
import { requestPayload, signedPreimage, signRequest, signClaim } from "../../src/client/raw.ts";

const sdkVersion = JSON.parse(readFileSync(new URL("../../node_modules/@bsv/sdk/package.json", import.meta.url), "utf8")).version;
console.log(`@bsv/sdk ${sdkVersion}`);
if (sdkVersion !== "2.8.6") throw new Error(`@bsv/sdk ${sdkVersion}: these vectors are made with 2.8.6 only`);

const HERE = fileURLToPath(new URL(".", import.meta.url));
const OUT = resolve(HERE, "../testdata/keys");
const seed = (globalThis as unknown as { __skeinSeed: (s: string) => void }).__skeinSeed;

const hex = (b: Uint8Array | number[]) => Buffer.from(b).toString("hex");
const testKey = (label: string) => PrivateKey.fromHex(createHash("sha256").update(`gh3 test key: ${label}`).digest("hex"));

// What a thrown error became, or the value.
async function attempt<T>(f: () => T | Promise<T>): Promise<{ ok: T } | { error: string }> {
  try { return { ok: await f() }; } catch (e) { return { error: (e as Error).message }; }
}

// ---------------------------------------------------------------- signers

const handles = [
  "a", "alice", "b", "next", "Alice", " spaced ", "ünïcödé", "😀",
  // a 1Color token id as an instance id (router: tm|ls_color_<id> → instance <id>)
  "3f9c2a7d1e0b4c5d6e7f8091a2b3c4d5e6f708192a3b4c5d6e7f8091a2b3c4d5_0",
  "x".repeat(800),
];
const badHandles = ["", "x".repeat(801), "😀".repeat(401)];

const signers: unknown[] = [];
for (const [mode, label] of [["master", "master 1"], ["master", "master 2"], ["onekey", "one 1"], ["onekey", "one 2"]] as const) {
  const key = testKey(label);
  const s = mode === "master" ? new Signer(key) : Signer.oneKey(key);
  const per: unknown[] = [];
  for (const h of handles) {
    const w = s.wallet(h);
    const lookup = await attempt(async () => (await w.getPublicKey({ protocolID: [2, "skein instance"], keyID: `libp2p:${h}`, counterparty: "self" })).publicKey);
    const lookupOther = await attempt(async () => (await w.getPublicKey({ protocolID: [2, "Skein Instance "], keyID: "libp2p:zz" })).publicKey);
    per.push({
      handle: h,
      identity: await attempt(() => s.identity(h)),
      instanceKey: await attempt(() => s.instanceKey(h).toHex()),
      peerKey: await attempt(() => s.peerKey(h).toHex()),
      peerId: await attempt(() => peerIdOf(s.peerKey(h)).toString()),
      walletIdentity: (await w.getPublicKey({ identityKey: true })).publicKey,
      peerLookup: lookup,
      peerLookupOther: lookupOther,
    });
  }
  const bad: unknown[] = [];
  for (const h of badHandles) {
    bad.push({ handle: h, instanceKey: await attempt(() => s.instanceKey(h).toHex()), peerKey: await attempt(() => s.peerKey(h).toHex()) });
  }
  signers.push({
    mode, key: key.toHex(), shared: !!s.shared,
    hostPeerKey: s.hostPeerKey().toHex(), hostPeerId: peerIdOf(s.hostPeerKey()).toString(),
    providers: Object.fromEntries(["status", "http", "cron", "agent proxy"].map((n) => [n, s.providerKey(n).toHex()])),
    handles: per, bad,
  });
}

// ---------------------------------------------------------------- vars (signerOf, parseKey)

const home = mkdtempSync(join(tmpdir(), "gh3-keys-"));
const keyFile = join(home, "one.key");
const keyFileText = `  ${testKey("file key").toHex()}  \n`;
writeFileSync(keyFile, keyFileText);
const wif = testKey("wif").toWif();
const varCases: Array<{ name: string; vars: Record<string, string>; seed?: string }> = [
  { name: "master hex", vars: { SKEIN_MASTER_KEY: testKey("master 1").toHex() } },
  { name: "master hex spaced", vars: { SKEIN_MASTER_KEY: `  ${testKey("master 2").toHex()}\n` } },
  { name: "master short", vars: { SKEIN_MASTER_KEY: "1" } },
  { name: "master spaced digits", vars: { SKEIN_MASTER_KEY: " 1 2 " } },
  { name: "master plus", vars: { SKEIN_MASTER_KEY: "+5" } },
  { name: "master minus", vars: { SKEIN_MASTER_KEY: "-1" } },
  { name: "master over n", vars: { SKEIN_MASTER_KEY: "fffffffffffffffffffffffffffffffebaaedce6af48a03bbfd25e8cd0364142" } },
  { name: "master bad", vars: { SKEIN_MASTER_KEY: "zz" } },
  { name: "master 0x", vars: { SKEIN_MASTER_KEY: "0x12" } },
  { name: "one hex", vars: { SKEIN_KEY: testKey("one 1").toHex() } },
  { name: "one file", vars: { SKEIN_KEY_FILE: keyFile } },
  { name: "one file missing", vars: { SKEIN_KEY_FILE: join(home, "nope.key") } },
  { name: "one and master", vars: { SKEIN_KEY: "1", SKEIN_MASTER_KEY: "2" } },
  { name: "one and master file", vars: { SKEIN_KEY_FILE: keyFile, SKEIN_MASTER_KEY_FILE: keyFile } },
  { name: "one both", vars: { SKEIN_KEY: "1", SKEIN_KEY_FILE: keyFile } },
  { name: "master file made", vars: {}, seed: "gh3 master.key 1" },
  { name: "master file made 2", vars: {}, seed: "gh3 master.key 2" },
  { name: "master file named", vars: { SKEIN_MASTER_KEY_FILE: "sub/dir/m.key" }, seed: "gh3 master.key 3" },
];
const vars: unknown[] = [];
for (const c of varCases) {
  const h = join(home, `home-${vars.length}`);
  const v = { ...c.vars };
  if (v.SKEIN_MASTER_KEY_FILE && !v.SKEIN_MASTER_KEY_FILE.startsWith("/")) v.SKEIN_MASTER_KEY_FILE = join(h, v.SKEIN_MASTER_KEY_FILE);
  if (c.seed) seed(c.seed);
  const r = await attempt(() => {
    const s = signerOf(v, h);
    return { shared: !!s.shared, key: s.master.toHex(), identityA: s.identity("a") };
  });
  let file: string | undefined;
  if (c.seed) file = readFileSync(v.SKEIN_MASTER_KEY_FILE ?? join(h, "master.key"), "utf8");
  vars.push({ name: c.name, vars: c.vars, seed: c.seed, result: r, file });
}
const parseCases = [
  testKey("parse 1").toHex(), testKey("parse 2").toHex().toUpperCase(), `\n ${testKey("parse 3").toHex()} \n`,
  wif, ` ${wif}\n`, testKey("wif u").toWif().slice(0, -1) + "1", "", "zz", "0".repeat(63), "0".repeat(64),
  "5HueCGU8rMjxEXxiPuD5BDku4MkFqeZyd4dZ1jvhTVqvbTLvyTJ", // an uncompressed WIF (refused)
];
const parse: unknown[] = [];
for (const t of parseCases) parse.push({ text: t, result: await attempt(() => parseKey(t, "/x/operator.key").toHex()) });
rmSync(home, { recursive: true, force: true });

// ---------------------------------------------------------------- signed

const signedOut: unknown[] = [];
const senders = [testKey("sender 1"), testKey("sender 2")];
const recipient = new Signer(testKey("master 1")).identity("a");
const payloads: Array<[string, Parameters<typeof requestPayload>]> = [
  ["grant", ["POST", "/kernel/grant", { key: "02".padEnd(66, "1"), role: "one.admin" }]],
  ["bytes", ["POST", "/next/proven", new Uint8Array([1, 2, 3])]],
  ["empty", ["GET", "/next/read", undefined, { query: "?a=1&b=%20", headers: { accept: "application/cbor" } }]],
  ["header wins", ["POST", "/x", { a: 1 }, { headers: { "content-type": "text/plain", "x-y": "z" } }]],
  ["unicode", ["PUT", "/ünï/😀", { "ü": ["😀", 2 ** 31, -1, true, null] }]],
];
for (const [i, s] of senders.entries()) {
  const w = new Signer(s).wallet("a");
  for (const [name, args] of payloads) {
    const nonce = createHash("sha256").update(`gh3 nonce ${i} ${name}`).digest().subarray(0, 16);
    const payload = requestPayload(...args);
    const rec = await signRequest(w, { recipient, payload, nonce: Uint8Array.from(nonce) });
    const sender = Uint8Array.from(Buffer.from((await w.getPublicKey({ identityKey: true })).publicKey, "hex"));
    const [method, path, body, o] = args;
    signedOut.push({
      sender: i, name, nonce: hex(nonce),
      args: { method, path, query: o?.query ?? "", headers: o?.headers ?? {}, body: body === undefined ? null : body instanceof Uint8Array ? { bytes: hex(body) } : { cbor: hex(dagCbor.encode(body)) } },
      payload: hex(dagCbor.encode(payload)),
      preimage: hex(signedPreimage(sender, Uint8Array.from(Buffer.from(recipient, "hex")), Uint8Array.from(nonce), payload)),
      record: hex(dagCbor.encode(rec)),
    });
  }
  for (const body of [{}, { handle: "alice" }, { domain: "example.com" }, { handle: "bob", domain: "b.example" }]) {
    seed(`gh3 claim ${i} ${JSON.stringify(body)}`);
    const rec = await signClaim(w, recipient, body);
    signedOut.push({ sender: i, name: `claim ${JSON.stringify(body)}`, claim: body, seed: `gh3 claim ${i} ${JSON.stringify(body)}`, record: hex(dagCbor.encode(rec)) });
  }
  seed(`gh3 request seeded ${i}`);
  const rec = await signRequest(w, { recipient, payload: requestPayload("POST", "/s", { n: i }) });
  signedOut.push({ sender: i, name: "seeded nonce", seed: `gh3 request seeded ${i}`, payloadArgs: ["POST", "/s", { n: i }], record: hex(dagCbor.encode(rec)) });
}

// ---------------------------------------------------------------- nonces

// createNonce draws its 16 bytes through Random → globalThis.crypto.getRandomValues; a queue of
// crafted values stands in for the stream for these.
const crafted: number[][] = [
  [...Buffer.from("0123456789abcdef")],
  [0xef, 0xbb, 0xbf, ...Buffer.from("BOM then ascii")].slice(0, 16),
  [0xef, 0xbb, 0xbf, 0xef, 0xbb, 0xbf, ...Buffer.from("two BOMs!!")],
  [0xff, 0xfe, 0xfd, 0xc0, 0xc1, 0xf5, 0xf8, 0x80, 0xbf, 0x00, 0x7f, 0xe0, 0x80, 0x80, 0xed, 0xa0],
  [0xe2, 0x82, 0x41, 0xf0, 0x9f, 0x98, 0x41, 0xc3, 0x28, 0xe0, 0x9f, 0x80, 0xf4, 0x90, 0x80, 0x80],
  [0xf0, 0x9f, 0x98, 0x80, 0xe2, 0x82, 0xac, 0xc3, 0xa9, 0x00, 0x00, 0xf0, 0x90, 0x80, 0xed, 0x9f],
  [0xc2, 0xf0, 0x9f, 0x98, 0xe2, 0x82, 0xf4, 0x8f, 0xbf, 0xbf, 0xf1, 0x80, 0x80, 0xe1, 0x80, 0xc2],
  Array(16).fill(0),
  Array(16).fill(0xff),
  Array(16).fill(0x80),
];
const realGRV = globalThis.crypto.getRandomValues;
const nonceWallets = [new Signer(testKey("master 1")).wallet("a"), Signer.oneKey(testKey("one 1")).wallet("a")];
const nonces: unknown[] = [];
for (const [wi, w] of nonceWallets.entries()) {
  for (const bytes of crafted) {
    Object.defineProperty(globalThis.crypto, "getRandomValues", {
      value: (a: Uint8Array) => { a.set(bytes); return a; }, configurable: true, writable: true,
    });
    const n = await createNonce(w);
    Object.defineProperty(globalThis.crypto, "getRandomValues", { value: realGRV, configurable: true, writable: true });
    nonces.push({ wallet: wi, first: hex(bytes), nonce: n, verify: await attempt(() => verifyNonce(n, w)) });
  }
  seed(`gh3 nonce stream ${wi}`);
  const stream: string[] = [];
  for (let i = 0; i < 64; i++) stream.push(await createNonce(w));
  nonces.push({ wallet: wi, seed: `gh3 nonce stream ${wi}`, stream });
  // verifyNonce of nonces that are not this wallet's, or not nonces
  const good = stream[0]!;
  const raw = Buffer.from(good, "base64");
  const tampered = Buffer.from(raw); tampered[40] ^= 1;
  const other = await createNonce(nonceWallets[1 - wi]!);
  for (const n of [tampered.toString("base64"), other, good.slice(0, -4), good + "AAAA", good.replace(/=+$/, ""), "", "!!!!",
    Buffer.alloc(48).toString("base64"), raw.subarray(0, 47).toString("base64"), "AB==", good.slice(0, -1) + (good.at(-1) === "A" ? "B" : "A")]) {
    nonces.push({ wallet: wi, check: n, verify: await attempt(() => verifyNonce(n, w)) });
  }
}

// ---------------------------------------------------------------- TextDecoder (the nonce key ID's decoding)

// 3000 byte strings of 1-24 bytes drawn mostly from UTF-8's lead and continuation bytes: what
// toUTF8 (new TextDecoder().decode) makes of each, as UTF-8.
const decode: Array<{ bytes: string; text: string }> = [];
{
  let x = 0x2545f491;
  const r = (n: number) => { x ^= x << 13; x >>>= 0; x ^= x >>> 17; x ^= x << 5; x >>>= 0; return x % n; };
  const pick = [0x00, 0x41, 0x7f, 0x80, 0x8f, 0x90, 0x9f, 0xa0, 0xbf, 0xc0, 0xc1, 0xc2, 0xdf, 0xe0, 0xe1, 0xec, 0xed, 0xee, 0xef, 0xf0, 0xf1, 0xf3, 0xf4, 0xf5, 0xf7, 0xf8, 0xfe, 0xff, 0xbb];
  for (let i = 0; i < 3000; i++) {
    const n = 1 + r(24);
    const b = Uint8Array.from({ length: n }, () => (r(4) === 0 ? r(256) : pick[r(pick.length)]!));
    if (i % 7 === 0 && n >= 3) b.set([0xef, 0xbb, 0xbf], 0);
    decode.push({ bytes: hex(b), text: hex(Buffer.from(new TextDecoder().decode(b), "utf8")) });
  }
}

mkdirSync(OUT, { recursive: true });
const out = { sdk: sdkVersion, signers, home, keyFileText, vars, parse, signed: signedOut, nonces, decode };
// the temporary home is "<home>" in the file (the Go test puts its own there): the file is the same every run
writeFileSync(join(OUT, "keys.json"), JSON.stringify(out, null, 1).replaceAll(home, "<home>") + "\n");
console.log(`${join(OUT, "keys.json")}: ${signers.length} signers × ${handles.length} handles, ${vars.length} vars, ${parse.length} parse, ${signedOut.length} signed, ${nonces.length} nonce records`);

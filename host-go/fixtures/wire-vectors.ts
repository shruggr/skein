// GH3's wallet-wire vectors (plan-go-host-g1-g2.md D GH3): request frames for each of the 28 calls,
// answered by the Node host's own wallets through @bsv/sdk 2.8.6's WalletWireProcessor — as the
// Node host answers the kernel's `wallet` import (wasm-kernel.ts:261-271) — for the Go host's
// Wallet.Wire to match byte for byte. Run from the repo root:
//
//   node --experimental-strip-types --no-warnings host-go/fixtures/wire-vectors.ts [--gen]
//
// The wallets: signer.ts's, over fixed test keys — a master-key host's wallet for "a" (a ProtoWallet
// behind keyWallet) and a one-key host's (OneKeyWallet: the peer-key lookup by handle). The frames:
//   valid      made by @bsv/sdk's WalletWireTransceiver from valid arguments, every call
//   invalid    built here: refusals of the frame (codes, lengths, flags, varints, UTF-8, points) and
//              of the arguments (validationHelpers.js), every call
//   mutated    the valid frames cut, flipped, grown and shrunk at positions from a seeded generator
//   kernel     the frames the kernel sent in GH1's recorded cases (testdata/kernel/*/frames.bin,
//              {t:"wallet"} records), answered here over the fixed keys
// Before each answer the random stream (fixtures/pin-random.ts) is reseeded with the vector's seed
// and the clock is fixed (Date: 2026-12-01T12:34:56.789Z), so encryption IVs, linkage-proof nonces
// and revelation times are the same in Go.
//
// Writes host-go/testdata/wallet/wire.json: {sdk, now, wallets: [{mode, key}], vectors: [{kind, name,
// frame (hex), answers: [{answer (hex)} | {throws}] per wallet, seed}]}. Every private key is a test
// key made for this file (SHA-256 of a label).

import "./pin-random.ts";
import { createHash } from "node:crypto";
import { existsSync, mkdirSync, readFileSync, readdirSync, writeFileSync } from "node:fs";
import { join, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { Beef, LockingScript, P2PKH, PrivateKey, ProtoWallet, Transaction, WalletWireProcessor, WalletWireTransceiver, Utils } from "@bsv/sdk";
import * as dagCbor from "@ipld/dag-cbor";
import { Signer } from "../../src/host/signer.ts";

const sdkVersion = JSON.parse(readFileSync(new URL("../../node_modules/@bsv/sdk/package.json", import.meta.url), "utf8")).version;
console.log(`@bsv/sdk ${sdkVersion}`);
if (sdkVersion !== "2.8.6") throw new Error(`@bsv/sdk ${sdkVersion}: these vectors are made with 2.8.6 only`);

const HERE = fileURLToPath(new URL(".", import.meta.url));
// `--gen`: a larger corpus (many more mutations) into testdata/gen/wallet (not committed; the Go
// test reads it when present)
const GEN = process.argv.includes("--gen");
const OUT = resolve(HERE, GEN ? "../testdata/gen/wallet" : "../testdata/wallet");
const KERNEL = resolve(HERE, "../testdata/kernel");
const reseed = (globalThis as unknown as { __skeinSeed: (s: string) => void }).__skeinSeed;

// the clock: every `new Date()` is NOW
const NOW = Date.UTC(2026, 11, 1, 12, 34, 56, 789);
const RealDate = Date;
class FixedDate extends RealDate {
  constructor(...a: unknown[]) {
    if (a.length === 0) super(NOW);
    else super(...(a as [number]));
  }
  static override now() { return NOW; }
}
globalThis.Date = FixedDate as DateConstructor;

const hex = (b: Uint8Array | number[]) => Buffer.from(b).toString("hex");
const sha = (s: string) => createHash("sha256").update(s).digest();
const testKey = (label: string) => PrivateKey.fromHex(sha(`gh3 test key: ${label}`).toString("hex"));

const masterKey = testKey("master 1"), oneKey = testKey("one 1");
const wallets = [new Signer(masterKey).wallet("a"), Signer.oneKey(oneKey).wallet("a")];
const walletInfo = [{ mode: "master", key: masterKey.toHex(), handle: "a" }, { mode: "onekey", key: oneKey.toHex(), handle: "a" }];
const processors = wallets.map((w) => new WalletWireProcessor(w));
const identity = [masterKey, oneKey].map((k) => new Signer(k).identity("a"));
const proto0 = new ProtoWallet(new Signer(masterKey).instanceKey("a"));

// ---------------------------------------------------------------- frames from the transceiver

class Capture extends Error {}
let captured: number[] = [];
const capture = new WalletWireTransceiver({ transmitToWallet: async (m: number[]) => { captured = m; throw new Capture(); } } as never);
async function frameOf(call: string, args: unknown, originator?: string): Promise<number[]> {
  captured = [];
  try { await (capture as unknown as Record<string, (a: unknown, o?: string) => Promise<unknown>>)[call]!(args, originator); }
  catch (e) { if (!(e instanceof Capture)) throw new Error(`${call}: the transceiver refused ${JSON.stringify(args)}: ${(e as Error).message}`); }
  return captured;
}

const pub = (label: string) => testKey(label).toPublicKey().toString();
const other = pub("other"), verifier = pub("verifier");
const txid = (n: number) => sha(`txid ${n}`).toString("hex");
const b64 = (n: number, len = 32) => Buffer.from(sha(`b64 ${n}`).subarray(0, len)).toString("base64");

type V = { kind: string; name: string; frame: number[] };
const vectors: V[] = [];
async function valid(name: string, call: string, args: unknown, originator?: string) {
  vectors.push({ kind: "valid", name: `${call} ${name}`, frame: await frameOf(call, args, originator) });
}

const protos: Array<[number, string]> = [[2, "skein instance"], [0, "hello world"], [1, "Mixed Case Name"], [2, "  padded name  "], [2, "abc12"],
  [2, "ends with protocol"], [2, "double  space"], [2, "ünïcödé name"], [2, "x".repeat(400)], [2, "specific linkage revelation 2 skein instance"]];
const keyIDs = ["1", "a", "libp2p:a", "libp2p:zz", "send", "ünï", "😀".repeat(200), "k".repeat(800), " spaced "];
const cps: Array<string | undefined> = [undefined, "self", "anyone", other, identity[0], identity[1]];

for (const [i, p] of protos.entries()) {
  for (const [j, k] of keyIDs.entries()) {
    if ((i + j) % 3 !== 0 && !(p[1] === "skein instance")) continue;
    for (const [c, cp] of cps.entries()) {
      if ((i + j + c) % 2 !== 0 && c > 2) continue;
      await valid(`${p[0]}/${p[1].slice(0, 20)} ${k.slice(0, 10)} ${cp?.slice(0, 8)}`, "getPublicKey", { protocolID: p, keyID: k, counterparty: cp });
    }
  }
}
await valid("identity", "getPublicKey", { identityKey: true });
await valid("identity privileged", "getPublicKey", { identityKey: true, privileged: true, privilegedReason: "because" });
await valid("forSelf", "getPublicKey", { protocolID: [2, "hello world"], keyID: "1", counterparty: other, forSelf: true });
await valid("forSelf false", "getPublicKey", { protocolID: [2, "hello world"], keyID: "1", counterparty: other, forSelf: false, seekPermission: false });
await valid("peer lookup forSelf", "getPublicKey", { protocolID: [2, "skein instance"], keyID: "libp2p:q", forSelf: true });
await valid("peer lookup anyone", "getPublicKey", { protocolID: [2, "skein instance"], keyID: "libp2p:q", counterparty: "anyone" });
await valid("peer lookup level 1", "getPublicKey", { protocolID: [1, "skein instance"], keyID: "libp2p:q" });
await valid("peer lookup case", "getPublicKey", { protocolID: [2, " SKEIN INSTANCE "], keyID: "libp2p:" });
await valid("originator", "getPublicKey", { identityKey: true }, "example.com");
await valid("originator port", "getPublicKey", { identityKey: true }, "Sub.Example.COM:8080");

const datas = [[], [0], [...Buffer.from("hello")], [...sha("d")], [...Buffer.alloc(300, 7)]];
for (const [i, p] of [[2, "hello world"], [0, "data sealing"], [2, "server hmac"], [1, "Mixed Case"]].entries() as Iterable<[number, [number, string]]>) {
  for (const [j, d] of datas.entries()) {
    const cp = cps[(i + j) % cps.length];
    const k = keyIDs[(i * 3 + j) % keyIDs.length]!;
    await valid(`${i}.${j}`, "encrypt", { protocolID: p, keyID: k, counterparty: cp, plaintext: d });
    await valid(`${i}.${j}`, "createHmac", { protocolID: p, keyID: k, counterparty: cp, data: d });
    await valid(`${i}.${j}`, "createSignature", { protocolID: p, keyID: k, counterparty: cp, data: d });
    // answers made with the master wallet, verified by both
    const { ciphertext } = await proto0.encrypt({ protocolID: p, keyID: k, counterparty: cp, plaintext: d });
    await valid(`${i}.${j}`, "decrypt", { protocolID: p, keyID: k, counterparty: cp, ciphertext });
    const bad = [...ciphertext]; bad[bad.length - 1] ^= 1;
    await valid(`${i}.${j} tampered`, "decrypt", { protocolID: p, keyID: k, counterparty: cp, ciphertext: bad });
    const { hmac } = await proto0.createHmac({ protocolID: p, keyID: k, counterparty: cp, data: d });
    await valid(`${i}.${j}`, "verifyHmac", { protocolID: p, keyID: k, counterparty: cp, data: d, hmac });
    const badHmac = [...hmac]; badHmac[0] ^= 1;
    await valid(`${i}.${j} bad`, "verifyHmac", { protocolID: p, keyID: k, counterparty: cp, data: d, hmac: badHmac });
    const { signature } = await proto0.createSignature({ protocolID: p, keyID: k, counterparty: cp, data: d });
    await valid(`${i}.${j}`, "verifySignature", { protocolID: p, keyID: k, counterparty: cp, data: d, signature });
    await valid(`${i}.${j} forSelf`, "verifySignature", { protocolID: p, keyID: k, counterparty: cp, data: d, signature, forSelf: true });
  }
}
await valid("short", "decrypt", { protocolID: [2, "hello world"], keyID: "1", ciphertext: [...Buffer.alloc(47)] });
await valid("48", "decrypt", { protocolID: [2, "hello world"], keyID: "1", ciphertext: [...Buffer.alloc(48)] });
await valid("big", "encrypt", { protocolID: [2, "hello world"], keyID: "1", plaintext: [...Buffer.alloc(70000, 3)] });
await valid("hash", "createSignature", { protocolID: [2, "hello world"], keyID: "1", hashToDirectlySign: [...sha("h")] });
await valid("hash ff", "createSignature", { protocolID: [2, "hello world"], keyID: "1", hashToDirectlySign: Array(32).fill(0xff) });
await valid("hash 0", "createSignature", { protocolID: [2, "hello world"], keyID: "1", hashToDirectlySign: Array(32).fill(0) });
{
  const { signature } = await proto0.createSignature({ protocolID: [2, "hello world"], keyID: "1", hashToDirectlySign: [...sha("h")] });
  await valid("hash", "verifySignature", { protocolID: [2, "hello world"], keyID: "1", hashToDirectlyVerify: [...sha("h")], signature, counterparty: "self" });
  // the same signature with s → n - s (high S): a canonical DER still
  const sig = (await import("@bsv/sdk")).Signature.fromDER(signature);
  const n = new (await import("@bsv/sdk")).BigNumber("fffffffffffffffffffffffffffffffebaaedce6af48a03bbfd25e8cd0364141", 16);
  const high = new (await import("@bsv/sdk")).Signature(sig.r, n.sub(sig.s)).toDER() as number[];
  await valid("high s", "verifySignature", { protocolID: [2, "hello world"], keyID: "1", hashToDirectlyVerify: [...sha("h")], signature: high, counterparty: "self" });
}
for (const [i, cp] of [other, verifier, identity[0], identity[1]].entries()) {
  await valid(`${i}`, "revealCounterpartyKeyLinkage", { counterparty: cp, verifier });
  await valid(`${i} privileged`, "revealCounterpartyKeyLinkage", { counterparty: cp, verifier: other, privileged: false, privilegedReason: "a reason" });
}
for (const [i, cp] of ["self", "anyone", other, identity[0]].entries()) {
  for (const p of [[2, "hello world"], [0, "Mixed Case"], [1, " padded"], [2, "x".repeat(400)]] as Array<[number, string]>) {
    await valid(`${i} ${p[1].slice(0, 12)}`, "revealSpecificKeyLinkage", { counterparty: cp, verifier, protocolID: p, keyID: "k1" });
  }
}

// the calls a key wallet does not have: valid arguments, so the wallet's refusal is what answers
const tx0 = new Transaction(1, [], [{ lockingScript: new P2PKH().lock(testKey("p2pkh").toAddress()), satoshis: 1000 }], 0);
const atomic = tx0.toAtomicBEEF();
const beef = new Beef(); beef.mergeTransaction(tx0);
const beefBin = beef.toBinary();
await valid("basic", "createAction", { description: "a description", outputs: [{ lockingScript: "76a914" + "00".repeat(20) + "88ac", satoshis: 1000, outputDescription: "an output", basket: "b1", tags: ["t1", "t2"], customInstructions: "ci" }], labels: ["l1"] });
await valid("full", "createAction", {
  description: "a description", inputBEEF: beefBin,
  inputs: [{ outpoint: `${txid(1)}.0`, inputDescription: "an input", unlockingScript: "00", sequenceNumber: 5 }, { outpoint: `${txid(2)}.3`, inputDescription: "another", unlockingScriptLength: 107 }],
  outputs: [{ lockingScript: "51", satoshis: 0, outputDescription: "zero out" }], lockTime: 9, version: 2, labels: ["a", "b"],
  options: { signAndProcess: false, acceptDelayedBroadcast: true, trustSelf: "known", knownTxids: [txid(3)], returnTXIDOnly: true, noSend: true, noSendChange: [`${txid(4)}.1`], sendWith: [txid(5)], randomizeOutputs: false },
});
await valid("empty", "createAction", { description: "remix change" });
await valid("basic", "signAction", { spends: { 0: { unlockingScript: "00" }, 3: { unlockingScript: "5151", sequenceNumber: 7 } }, reference: b64(1), options: { acceptDelayedBroadcast: false, returnTXIDOnly: true, noSend: false, sendWith: [txid(6)] } });
await valid("basic", "abortAction", { reference: b64(2) });
await valid("basic", "listActions", { labels: ["l1", "l2"], labelQueryMode: "all", includeLabels: true, includeInputs: false, limit: 5, offset: 2, seekPermission: false });
await valid("minimal", "listActions", { labels: [] });
await valid("payment", "internalizeAction", { tx: atomic, outputs: [{ outputIndex: 0, protocol: "wallet payment", paymentRemittance: { senderIdentityKey: other, derivationPrefix: b64(3, 10), derivationSuffix: b64(4, 10) } }], description: "a payment", labels: ["x"] });
await valid("basket", "internalizeAction", { tx: atomic, outputs: [{ outputIndex: 0, protocol: "basket insertion", insertionRemittance: { basket: "b", customInstructions: "c", tags: ["t"] } }], description: "insertion", seekPermission: false });
await valid("basic", "listOutputs", { basket: "b1", tags: ["t1"], tagQueryMode: "all", include: "locking scripts", includeCustomInstructions: true, includeTags: false, includeLabels: true, limit: 100, offset: 1, seekPermission: true });
await valid("minimal", "listOutputs", { basket: "default" });
await valid("basic", "relinquishOutput", { basket: "b1", output: `${txid(7)}.2` });
const certSig = (await proto0.createSignature({ protocolID: [2, "hello world"], keyID: "1", data: [1] })).signature;
await valid("direct", "acquireCertificate", { type: b64(5), certifier: other, acquisitionProtocol: "direct", fields: { name: "Alice", "10": "x", "2": "y" }, serialNumber: b64(6), revocationOutpoint: `${txid(8)}.0`, signature: hex(certSig), keyringRevealer: "certifier", keyringForSubject: { name: b64(7) } });
await valid("direct revealer", "acquireCertificate", { type: b64(5), certifier: other, acquisitionProtocol: "direct", fields: {}, serialNumber: b64(6), revocationOutpoint: `${txid(8)}.0`, signature: hex(certSig), keyringRevealer: verifier, keyringForSubject: {}, privileged: true, privilegedReason: "certs!" });
await valid("issuance", "acquireCertificate", { type: b64(5), certifier: other, acquisitionProtocol: "issuance", fields: { a: "1" }, certifierUrl: "https://certifier.example.com/" });
await valid("basic", "listCertificates", { certifiers: [other], types: [b64(8)], limit: 3, offset: 0 });
await valid("basic", "proveCertificate", { certificate: { type: b64(9), subject: identity[0], serialNumber: b64(10), certifier: other, revocationOutpoint: `${txid(9)}.1`, signature: hex(certSig), fields: { name: "x" } }, fieldsToReveal: ["name"], verifier });
await valid("basic", "relinquishCertificate", { type: b64(11), serialNumber: b64(12), certifier: other });
await valid("basic", "discoverByIdentityKey", { identityKey: other, limit: 2, offset: 1, seekPermission: false });
await valid("basic", "discoverByAttributes", { attributes: { name: "Alice", "7": "seven" }, limit: 9 });
for (const call of ["isAuthenticated", "waitForAuthentication", "getHeight", "getNetwork", "getVersion"]) await valid("", call, {});
await valid("", "getHeaderForHeight", { height: 800000 });

const validFrames = vectors.slice();

// ---------------------------------------------------------------- frames built by hand

class W {
  b: number[] = [];
  u8(v: number) { this.b.push(v & 255); return this; }
  i8(v: number) { return this.u8(v < 0 ? v + 256 : v); }
  bytes(x: ArrayLike<number> | string) { this.b.push(...(typeof x === "string" ? Buffer.from(x, "utf8") : Array.from(x))); return this; }
  vi(n: number | bigint) {
    const v = BigInt(n);
    if (v < 0n) return this.bytes(Array(9).fill(0xff));
    if (v < 0xfdn) return this.u8(Number(v));
    if (v <= 0xffffn) { const b = Buffer.alloc(3); b[0] = 0xfd; b.writeUInt16LE(Number(v), 1); return this.bytes(b); }
    if (v <= 0xffffffffn) { const b = Buffer.alloc(5); b[0] = 0xfe; b.writeUInt32LE(Number(v), 1); return this.bytes(b); }
    const b = Buffer.alloc(9); b[0] = 0xff; b.writeBigUInt64LE(v, 1); return this.bytes(b);
  }
  str(s: string | number[]) { const b = typeof s === "string" ? Buffer.from(s, "utf8") : s; return this.vi(b.length).bytes(b); }
}
const CALL: Record<string, number> = { createAction: 1, signAction: 2, abortAction: 3, listActions: 4, internalizeAction: 5, listOutputs: 6, relinquishOutput: 7, getPublicKey: 8, revealCounterpartyKeyLinkage: 9, revealSpecificKeyLinkage: 10, encrypt: 11, decrypt: 12, createHmac: 13, verifyHmac: 14, createSignature: 15, verifySignature: 16, acquireCertificate: 17, listCertificates: 18, proveCertificate: 19, relinquishCertificate: 20, discoverByIdentityKey: 21, discoverByAttributes: 22, isAuthenticated: 23, waitForAuthentication: 24, getHeight: 25, getHeaderForHeight: 26, getNetwork: 27, getVersion: 28 };
const head = (call: string, orig: string | number[] = "") => new W().u8(CALL[call]!).bytes(new W().str(orig).b.slice(0, 0)).u8(typeof orig === "string" ? Buffer.byteLength(orig) : orig.length).bytes(orig);
function inv(name: string, frame: W | number[]) { vectors.push({ kind: "invalid", name, frame: Array.isArray(frame) ? frame : frame.b }); }
// key-related params: level, name, keyID, counterparty, privileged, reason
type KP = { level?: number; name?: string | number[]; keyID?: string | number[]; cp?: number[] | number; priv?: number; reason?: number | string | number[] };
function kp(w: W, o: KP = {}) {
  w.u8(o.level ?? 2).str(o.name ?? "hello world").str(o.keyID ?? "1");
  if (typeof o.cp === "number") w.u8(o.cp); else if (o.cp) w.bytes(o.cp); else w.u8(11);
  w.i8(o.priv ?? -1);
  if (o.reason === undefined) w.i8(-1);
  else if (typeof o.reason === "number") w.i8(o.reason);
  else { const b = typeof o.reason === "string" ? Buffer.from(o.reason) : o.reason; w.i8(b.length).bytes(b); }
  return w;
}
const pt = (h: string) => [...Buffer.from(h, "hex")];
const P = "fffffffffffffffffffffffffffffffffffffffffffffffffffffffefffffc2f";
const badX = "0000000000000000000000000000000000000000000000000000000000000005"; // x³+7 = 132: no square root mod p? checked below either way

inv("empty", []);
for (const c of [0, 29, 100, 255]) inv(`call code ${c}`, [c, 0]);
inv("no originator length", [8]);
inv("originator 251", new W().u8(8).u8(251).bytes(Buffer.alloc(251, 97)));
inv("originator short", new W().u8(8).u8(5).bytes("ab"));
for (const o of ["example.com", "EXAMPLE.com:8080", " spaced.com ", "a:b:c", "a.com:99999", "a.com:", "bad_host.com", "-a.com", "a-.com", "a..com", ".a", "é.com", "\u0130.com", "localhost", "a".repeat(64) + ".com", "1.2.3.4", "a.com:0080", "x".repeat(250)]) {
  inv(`originator ${o.slice(0, 20)}`, kp(head("getPublicKey", o).u8(0)).i8(-1).i8(-1));
}
inv("originator invalid utf8", new W().u8(8).u8(2).bytes([0xc3, 0x28]).u8(1).i8(-1).i8(-1).i8(-1));
inv("originator BOM", new W().u8(8).u8(3).bytes([0xef, 0xbb, 0xbf]).u8(1).i8(-1).i8(-1).i8(-1));
// getPublicKey
const gpk = (o: KP, tail: number[] = [0xff, 0xff]) => kp(head("getPublicKey").u8(0), o).bytes(tail);
inv("identity flag 2", head("getPublicKey").u8(2));
inv("identity flag -1", head("getPublicKey").i8(-1));
inv("truncated after flag", head("getPublicKey").u8(0));
inv("identity trailing", head("getPublicKey").u8(1).i8(-1).i8(-1).i8(-1).u8(0));
inv("identity priv 2", head("getPublicKey").u8(1).i8(2));
inv("identity reason -5", head("getPublicKey").u8(1).i8(1).i8(-5));
inv("identity priv no reason", head("getPublicKey").u8(1).i8(1).i8(-1).i8(-1));
inv("identity reason short", head("getPublicKey").u8(1).i8(0).i8(3).bytes("abc").i8(-1));
inv("identity reason 51", head("getPublicKey").u8(1).i8(1).i8(51).bytes("r".repeat(51)).i8(-1));
inv("identity reason 50", head("getPublicKey").u8(1).i8(1).i8(50).bytes("r".repeat(50)).i8(-1));
inv("identity reason utf8", head("getPublicKey").u8(1).i8(1).i8(6).bytes([0x61, 0x62, 0x63, 0x64, 0xff, 0x65]).i8(-1));
inv("level 3", gpk({ level: 3 }));
inv("name short", gpk({ name: "abcd" }));
inv("name 401", gpk({ name: "n".repeat(401) }));
inv("name utf8", gpk({ name: [0x68, 0x65, 0x6c, 0x6c, 0xc0, 0x80] }));
inv("name BOM", gpk({ name: [0xef, 0xbb, 0xbf, ...Buffer.from("hello")] }));
inv("name BOM short", gpk({ name: [0xef, 0xbb, 0xbf, ...Buffer.from("hell")] }));
inv("keyID empty", gpk({ keyID: "" }));
inv("keyID 801", gpk({ keyID: "k".repeat(801) }));
inv("keyID BOM only", gpk({ keyID: [0xef, 0xbb, 0xbf] }));
inv("keyID BOM a", gpk({ keyID: [0xef, 0xbb, 0xbf, 0x61] }));
inv("keyID utf8", gpk({ keyID: [0x61, 0xed, 0xa0, 0x80] }));
inv("keyID overlong", gpk({ keyID: [0xc0, 0xaf] }));
inv("keyID 4-byte", gpk({ keyID: [0xf4, 0x90, 0x80, 0x80] }));
inv("cp flag 1", gpk({ cp: 1 }));
inv("cp flag 4", gpk({ cp: [4, ...Buffer.alloc(32, 1)] }));
inv("cp flag 13", gpk({ cp: [13, ...Buffer.alloc(32, 1)] }));
inv("cp short", head("getPublicKey").u8(0).u8(2).str("hello world").str("1").u8(2).bytes(Buffer.alloc(10)));
inv("cp invalid x", gpk({ cp: pt("02" + badX) }));
for (let x = 1; x < 12; x++) inv(`cp x ${x}`, gpk({ cp: pt("03" + x.toString(16).padStart(64, "0")) }));
inv("cp x = p", gpk({ cp: pt("02" + P) }));
inv("cp x > p", gpk({ cp: pt("02" + "ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff") }));
inv("cp x = p+1", gpk({ cp: pt("02" + "fffffffffffffffffffffffffffffffffffffffffffffffffffffffefffffc30") }));
inv("cp 0", gpk({ cp: 0 }));
inv("cp 12", gpk({ cp: 12 }));
inv("priv no reason", gpk({ priv: 1 }));
inv("priv 0 reason ok", gpk({ priv: 0, reason: "fine reason" }));
inv("reason -2", gpk({ reason: -2 }));
inv("reason -128", gpk({ reason: -128 }));
inv("forSelf 5", gpk({}, [5, 0xff]));
inv("seek 3", gpk({}, [0xff, 3]));
inv("trailing", gpk({}, [0xff, 0xff, 0]));
inv("missing seek", gpk({}, [0xff]));
inv("varint fd short", head("getPublicKey").u8(0).u8(2).bytes([0xfd, 0x05, 0x00]).bytes("hello"));
inv("varint fe short", head("getPublicKey").u8(0).u8(2).bytes([0xfe, 0x05, 0x00, 0x00, 0x00]).bytes("hello"));
inv("varint ff short", head("getPublicKey").u8(0).u8(2).bytes([0xff, 0x05, 0, 0, 0, 0, 0, 0, 0]).bytes("hello"));
inv("varint ff big", head("getPublicKey").u8(0).u8(2).bytes([0xff, 0, 0, 0, 0, 0, 0, 0x20, 0]));
inv("varint ff max", head("getPublicKey").u8(0).u8(2).bytes([0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff]));
inv("varint ff safe", head("getPublicKey").u8(0).u8(2).bytes([0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0x1f, 0x00]));
inv("varint fd 0x100", head("getPublicKey").u8(0).u8(2).bytes([0xfd, 0x00, 0x01]));
// symmetric and signature calls
for (const call of ["encrypt", "decrypt", "createHmac"]) {
  inv(`${call} no data`, kp(head(call)));
  inv(`${call} data short`, kp(head(call)).vi(5).bytes([1, 2]));
  inv(`${call} trailing`, kp(head(call)).vi(1).u8(1).i8(-1).u8(9));
  inv(`${call} keyID empty`, kp(head(call), { keyID: "" }).vi(1).u8(1).i8(-1));
  inv(`${call} name ends protocol`, kp(head(call), { name: "my protocol" }).vi(1).u8(1).i8(-1));
  inv(`${call} cp invalid`, kp(head(call), { cp: pt("02" + badX) }).vi(1).u8(1).i8(-1));
  inv(`${call} level 0 anyone`, kp(head(call), { level: 0, cp: 12 }).vi(1).u8(1).i8(-1));
}
inv("verifyHmac short", kp(head("verifyHmac")).bytes(Buffer.alloc(31)));
inv("verifyHmac no data", kp(head("verifyHmac")).bytes(Buffer.alloc(32)));
inv("createSignature flag 0", kp(head("createSignature")).u8(0));
inv("createSignature flag 3", kp(head("createSignature")).u8(3));
inv("createSignature hash short", kp(head("createSignature")).u8(2).bytes(Buffer.alloc(31)));
inv("createSignature no seek", kp(head("createSignature")).u8(1).vi(0));
const vs = (sig: number[], flag = 1, tail: number[] = [0, 0xff]) => kp(head("verifySignature")).i8(-1).str(sig).u8(flag).bytes(tail);
inv("verifySignature 73", vs([0x30, 71, ...Buffer.alloc(71)]));
inv("verifySignature 72 non-DER", vs(Array(72).fill(0x30)));
inv("verifySignature empty", vs([]));
inv("verifySignature r=0", vs([0x30, 6, 2, 1, 0, 2, 1, 1]));
inv("verifySignature padded", vs([0x30, 7, 2, 2, 0, 1, 2, 1, 1]));
inv("verifySignature negative", vs([0x30, 6, 2, 1, 0x81, 2, 1, 1]));
inv("verifySignature valid DER wrong", vs([0x30, 6, 2, 1, 1, 2, 1, 1]));
inv("verifySignature flag 9", vs([0x30, 6, 2, 1, 1, 2, 1, 1], 9));
inv("verifySignature forSelf 2", kp(head("verifySignature")).i8(2));
// reveal
inv("revealCounterparty short", head("revealCounterpartyKeyLinkage").i8(-1).i8(-1).bytes(pt(other)));
inv("revealCounterparty bad cp", head("revealCounterpartyKeyLinkage").i8(-1).i8(-1).bytes(pt("02" + badX)).bytes(pt(verifier)));
inv("revealCounterparty bad verifier", head("revealCounterpartyKeyLinkage").i8(-1).i8(-1).bytes(pt(other)).bytes(pt("05" + "11".repeat(32))));
inv("revealCounterparty cp x>p", head("revealCounterpartyKeyLinkage").i8(-1).i8(-1).bytes(pt("02" + "ff".repeat(32))).bytes(pt(verifier)));
inv("revealCounterparty priv", head("revealCounterpartyKeyLinkage").i8(1).i8(-1).bytes(pt(other)).bytes(pt(verifier)));
inv("revealSpecific no cp", kp(head("revealSpecificKeyLinkage"), { cp: 0 }).bytes(pt(verifier)));
inv("revealSpecific bad verifier", kp(head("revealSpecificKeyLinkage"), { cp: 12 }).bytes(pt("02" + badX)));
inv("revealSpecific name", kp(head("revealSpecificKeyLinkage"), { cp: 12, name: "  two  spaces" }).bytes(pt(verifier)));
// header-only calls
for (const call of ["isAuthenticated", "waitForAuthentication", "getHeight", "getNetwork", "getVersion"]) inv(`${call} trailing`, head(call).u8(0));
for (const h of [0, 1, 0xffffffff, 0x100000000]) inv(`getHeaderForHeight ${h}`, head("getHeaderForHeight").vi(h));
inv("getHeaderForHeight -1", head("getHeaderForHeight").vi(-1));
inv("getHeaderForHeight none", head("getHeaderForHeight"));

// createAction, by hand: description, beef, inputs, outputs, lockTime, version, labels, options
type CA = { desc?: string; beef?: number[] | null; inputs?: W | null; outputs?: W | null; lock?: number; ver?: number; labels?: string[] | null; opts?: W | null };
function ca(o: CA = {}) {
  const w = head("createAction").str(o.desc ?? "a description");
  if (o.beef) w.str(o.beef); else w.vi(-1);
  if (o.inputs) w.bytes(o.inputs.b); else w.vi(-1);
  if (o.outputs) w.bytes(o.outputs.b); else w.vi(-1);
  w.vi(o.lock ?? -1).vi(o.ver ?? -1);
  if (o.labels) { w.vi(o.labels.length); for (const l of o.labels) w.str(l); } else w.vi(-1);
  if (o.opts) w.u8(1).bytes(o.opts.b); else w.u8(0);
  return w;
}
const input = (t: string, idx: number, script: string | null, desc = "an input", seq = -1) => {
  const w = new W().bytes(pt(t)).vi(idx);
  if (script === null) w.vi(-1).vi(107); else w.str(pt(script));
  return w.str(desc).vi(seq);
};
const output = (script: string, sats: number | bigint, desc = "an output", basket: string | null = null, ci: string | null = null, tags: string[] | null = null) => {
  const w = new W().str(pt(script)).vi(sats).str(desc);
  if (basket === null) w.vi(-1); else w.str(basket);
  if (ci === null) w.vi(-1); else w.str(ci);
  if (tags === null) w.vi(-1); else { w.vi(tags.length); for (const t of tags) w.str(t); }
  return w;
};
const list = (items: W[]) => { const w = new W().vi(items.length); for (const i of items) w.bytes(i.b); return w; };
const opts = (o: { trust?: number; sendWith?: string[] | null; known?: number; noSendChange?: string[] } = {}) => {
  const w = new W().i8(-1).i8(-1).i8(o.trust ?? -1);
  if (o.known !== undefined) w.vi(o.known); else w.vi(-1);
  w.i8(-1).i8(-1);
  if (o.noSendChange) { w.vi(o.noSendChange.length); for (const n of o.noSendChange) w.bytes(pt(n)).vi(0); } else w.vi(-1);
  if (o.sendWith) { w.vi(o.sendWith.length); for (const t of o.sendWith) w.bytes(pt(t)); } else w.vi(-1);
  return w.i8(-1);
};
inv("ca desc short", ca({ desc: "abcd" }));
inv("ca desc 2001", ca({ desc: "d".repeat(2001) }));
inv("ca desc utf8", head("createAction").vi(2).bytes([0xc3, 0x28]));
inv("ca beef garbage", ca({ beef: [1, 2, 3] }));
inv("ca beef valid", ca({ beef: beefBin }));
inv("ca beef atomic", ca({ beef: atomic }));
inv("ca beef trailing", ca({ beef: [...beefBin, 0] }));
inv("ca beef v2 txid only", ca({ beef: [...new W().bytes([0x02, 0x00, 0xbe, 0xef]).vi(0).vi(1).u8(2).bytes(sha("t")).b] }));
inv("ca beef v2 txid dup", ca({ beef: [...new W().bytes([0x02, 0x00, 0xbe, 0xef]).vi(0).vi(2).u8(2).bytes(sha("t")).u8(2).bytes(sha("t")).b] }));
inv("ca beef bad version", ca({ beef: [...new W().bytes([0x03, 0x00, 0xbe, 0xef]).vi(0).vi(0).b] }));
inv("ca inputs none no outputs", ca({ inputs: list([]) }));
inv("ca input no script", ca({ inputs: list([input(txid(1), 0, null)]) }));
inv("ca input empty script", ca({ inputs: list([input(txid(1), 0, "")]) }));
inv("ca input desc short", ca({ inputs: list([input(txid(1), 0, "00", "abc")]) }));
inv("ca input seq big", ca({ inputs: list([input(txid(1), 0, "00", "an input", 0x100000000)]) }));
inv("ca input dup", ca({ inputs: list([input(txid(1), 0, "00"), input(txid(1), 0, "51")]) }));
inv("ca input index big", ca({ inputs: list([new W().bytes(sha("x")).vi(0x100000000)]) }));
inv("ca inputs count big", ca({ inputs: new W().vi(100001) }));
inv("ca inputs count over", ca({ inputs: new W().vi(500) }));
inv("ca output empty script", ca({ outputs: list([output("", 1)]) }));
inv("ca output sats", ca({ outputs: list([output("51", 2100000000000001n)]) }));
inv("ca output sats max", ca({ outputs: list([output("51", 2100000000000000n)]) }));
inv("ca output desc", ca({ outputs: list([output("51", 1, "four")]) }));
inv("ca output basket empty", ca({ outputs: list([output("51", 1, "an output", "   ")]) }));
inv("ca output basket 301", ca({ outputs: list([output("51", 1, "an output", "b".repeat(301))]) }));
inv("ca output basket İ", ca({ outputs: list([output("51", 1, "an output", "\u0130".repeat(100))]) }));
inv("ca output basket İ 150", ca({ outputs: list([output("51", 1, "an output", "\u0130".repeat(150))]) }));
inv("ca output tag empty", ca({ outputs: list([output("51", 1, "an output", null, "ci", ["ok", ""])]) }));
inv("ca output tag BOM", ca({ outputs: list([output("51", 1, "an output", null, null, ["\ufeff"])]) }));
inv("ca lock big", ca({ lock: 0x100000000 }));
inv("ca version big", ca({ ver: 0x100000000 }));
inv("ca label space", ca({ labels: ["ok", " "] }));
inv("ca label nbsp", ca({ labels: ["\u00a0x\u00a0"] }));
inv("ca label nel", ca({ labels: ["\u0085"] }));
inv("ca label feff", ca({ labels: ["\ufeff\ufeff"] }));
inv("ca opts present 2", head("createAction").str("a description").vi(-1).vi(-1).vi(-1).vi(-1).vi(-1).vi(-1).u8(2));
inv("ca trust 0", ca({ opts: opts({ trust: 0 }) }));
inv("ca trust 2", ca({ opts: opts({ trust: 2 }) }));
inv("ca sendWith dup", ca({ opts: opts({ sendWith: [txid(1), txid(1)] }) }));
inv("ca sendWith 1001", ca({ opts: new W().i8(-1).i8(-1).i8(-1).vi(-1).i8(-1).i8(-1).vi(-1).vi(1001) }));
inv("ca sendWith 1000 remix", ca({ opts: opts({ sendWith: Array.from({ length: 1000 }, (_, i) => txid(1000 + i)) }) }));
inv("ca sendWith 1000 new", ca({ outputs: list([output("51", 1)]), opts: opts({ sendWith: Array.from({ length: 1000 }, (_, i) => txid(3000 + i)) }) }));
inv("ca sendWith 999 new", ca({ outputs: list([output("51", 1)]), opts: opts({ sendWith: Array.from({ length: 999 }, (_, i) => txid(5000 + i)) }) }));
inv("ca knownTxids over", ca({ opts: opts({ known: 3 }) }));
inv("ca noSendChange", ca({ opts: opts({ noSendChange: [txid(1)] }) }));
inv("ca trailing", new W().bytes(ca().b).u8(0));
// signAction: spends, reference, options
const sa = (spends: Array<[number | bigint, string, number?]>, ref: number[] = [...sha("r")], o?: W) => {
  const w = head("signAction").vi(spends.length);
  for (const [i, s, q] of spends) w.vi(i).str(pt(s)).vi(q ?? -1);
  w.str(ref);
  if (o) w.u8(1).bytes(o.b); else w.u8(0);
  return w;
};
inv("sa order", sa([[5, ""], [2, ""], [7, "00"]]));
inv("sa big keys", sa([[4294967296, "00"], [4294967295, ""], [3, "00"]]));
inv("sa big key", sa([[4294967296, "00"]]));
inv("sa max key", sa([[4294967295, "00"]]));
inv("sa dup", sa([[1, "00"], [1, "00"]]));
inv("sa seq big", sa([[1, "00", 0x100000000]]));
inv("sa ref empty", sa([[1, "00"]], []));
inv("sa sendWith dup", sa([[1, "00"]], [1], new W().i8(-1).i8(-1).i8(-1).vi(2).bytes(sha("q")).bytes(sha("q"))));
inv("sa sendWith 1000", sa([[1, "00"]], [1], (() => { const w = new W().i8(-1).i8(-1).i8(-1).vi(1000); for (let i = 0; i < 1000; i++) w.bytes(pt(txid(7000 + i))); return w; })()));
inv("sa spends count", head("signAction").vi(100001));
inv("sa opts flag", sa([[1, "00"]], [1]).b.slice(0, -1).concat([3]));
inv("abortAction empty", head("abortAction"));
inv("abortAction one", head("abortAction").u8(7));
// listActions
const la = (labels: string[], mode = -1, limit = -1, offset = -1) => { const w = head("listActions").vi(labels.length); for (const l of labels) w.str(l); w.i8(mode); for (let i = 0; i < 6; i++) w.i8(-1); return w.vi(limit).vi(offset).i8(-1); };
inv("la mode 3", la([], 3));
inv("la mode 0", la([], 0));
inv("la limit 0", la([], 1, 0));
inv("la limit 10001", la([], 2, 10001));
inv("la limit 10000", la([], 2, 10000));
inv("la label long", la(["l".repeat(301)]));
inv("la label İ", la(["\u0130".repeat(101)]));
inv("la include flag", head("listActions").vi(0).i8(-1).i8(4));
// internalizeAction
const ia = (tx: number[], outs: W[], labels: string[] | null, desc = "a description") => {
  const w = head("internalizeAction").str(tx).vi(outs.length);
  for (const o of outs) w.bytes(o.b);
  if (labels) { w.vi(labels.length); for (const l of labels) w.str(l); } else w.vi(-1);
  return w.str(desc).i8(-1);
};
const pay = (sender: string, prefix: number[], suffix: number[]) => new W().vi(0).u8(1).bytes(pt(sender)).str(prefix).str(suffix);
const ins = (basket: string, ci: string | null, tags: string[] | number) => { const w = new W().vi(0).u8(2).str(basket); if (ci === null) w.vi(-1); else w.str(ci); if (typeof tags === "number") w.vi(tags); else { w.vi(tags.length); for (const t of tags) w.str(t); } return w; };
inv("ia ok", ia(atomic, [pay(other, [1], [2])], null));
inv("ia no outputs", ia(atomic, [], null));
inv("ia flag 3", head("internalizeAction").str(atomic).vi(1).vi(0).u8(3));
inv("ia prefix empty", ia(atomic, [pay(other, [], [2])], null));
inv("ia sender bad", ia(atomic, [pay("02" + badX, [1], [2])], null));
inv("ia sender x>p", ia(atomic, [pay("02" + "ff".repeat(32), [1], [2])], null));
inv("ia basket empty", ia(atomic, [ins("", null, [])], null));
inv("ia ci 1001", ia(atomic, [ins("b", "c".repeat(1001), [])], null));
inv("ia ci 1000", ia(atomic, [ins("b", "c".repeat(1000), [])], null));
inv("ia tags 0", ia(atomic, [ins("b", null, 0)], null));
inv("ia tags -1", ia(atomic, [ins("b", null, -1)], null));
inv("ia tag bad", ia(atomic, [ins("b", null, ["t", " "])], null));
inv("ia tx garbage", ia([1, 2, 3], [ins("b", null, [])], null));
inv("ia tx beef not atomic", ia(beefBin, [ins("b", null, [])], null));
inv("ia desc short", ia(atomic, [ins("b", null, [])], ["l"], "abc"));
inv("ia label bad", ia(atomic, [ins("b", null, [])], [""]));
{
  // an Atomic BEEF whose subject spends a transaction it does not carry
  const t1 = new Transaction(1, [{ sourceTXID: txid(42), sourceOutputIndex: 0, unlockingScript: LockingScript.fromHex("51"), sequence: 0xffffffff }] as never, [{ lockingScript: LockingScript.fromHex("51"), satoshis: 1 }], 0);
  const raw = t1.toBinary();
  const id = Utils.toArray(t1.id("hex"), "hex").reverse();
  const ab = new W().bytes([1, 1, 1, 1]).bytes(id).bytes([0x01, 0x00, 0xbe, 0xef]).vi(0).vi(1).bytes(raw).u8(0).b;
  inv("ia atomic missing dep", ia(ab, [ins("b", null, [])], null));
  const ab2 = new W().bytes([1, 1, 1, 1]).bytes(id).bytes([0x02, 0x00, 0xbe, 0xef]).vi(0).vi(2).u8(2).bytes(pt(txid(42)).reverse()).u8(0).bytes(raw).b;
  inv("ia atomic txid-only dep", ia(ab2, [ins("b", null, [])], null));
  const ab3 = new W().bytes([1, 1, 1, 1]).bytes(Buffer.alloc(32)).bytes([0x01, 0x00, 0xbe, 0xef]).vi(0).vi(1).bytes(raw).u8(0).b;
  inv("ia atomic wrong subject", ia(ab3, [ins("b", null, [])], null));
  // a BUMP proving t1 at offset 0 alone (tree height 1): a valid merkle path
  const bump = new W().vi(100).u8(1).vi(1).vi(0).u8(2).bytes(Utils.toArray(t1.id("hex"), "hex").reverse()).b;
  const ab4 = new W().bytes([1, 1, 1, 1]).bytes(id).bytes([0x01, 0x00, 0xbe, 0xef]).vi(1).bytes(bump).vi(1).bytes(raw).u8(1).vi(0).b;
  inv("ia atomic with bump", ia(ab4, [ins("b", null, [])], null));
  const bump2 = new W().vi(100).u8(2).vi(2).vi(0).u8(2).bytes(Utils.toArray(t1.id("hex"), "hex").reverse()).vi(1).u8(0).bytes(sha("sib")).vi(1).vi(1).u8(1).b;
  const ab5 = new W().bytes([1, 1, 1, 1]).bytes(id).bytes([0x01, 0x00, 0xbe, 0xef]).vi(1).bytes(bump2).vi(1).bytes(raw).u8(1).vi(0).b;
  inv("ia atomic bump h2", ia(ab5, [ins("b", null, [])], null));
  const bump3 = new W().vi(100).u8(2).vi(2).vi(0).u8(2).bytes(Utils.toArray(t1.id("hex"), "hex").reverse()).vi(0).u8(0).bytes(sha("sib")).vi(0).b;
  const ab6 = new W().bytes([1, 1, 1, 1]).bytes(id).bytes([0x01, 0x00, 0xbe, 0xef]).vi(1).bytes(bump3).vi(1).bytes(raw).u8(1).vi(0).b;
  inv("ia atomic bump dup offset", ia(ab6, [ins("b", null, [])], null));
  const bump4 = new W().vi(100).u8(1).vi(2).vi(0).u8(2).bytes(Utils.toArray(t1.id("hex"), "hex").reverse()).vi(1).u8(1).b;
  const ab7 = new W().bytes([1, 1, 1, 1]).bytes(id).bytes([0x01, 0x00, 0xbe, 0xef]).vi(1).bytes(bump4).vi(1).bytes(raw).u8(1).vi(0).b;
  inv("ia atomic bump duplicate leaf", ia(ab7, [ins("b", null, [])], null));
  const bump5 = new W().vi(100).u8(3).vi(1).vi(5).u8(2).bytes(Utils.toArray(t1.id("hex"), "hex").reverse()).vi(1).vi(3).u8(0).bytes(sha("s1")).vi(1).vi(0).u8(0).bytes(sha("s2")).b;
  const ab8 = new W().bytes([1, 1, 1, 1]).bytes(id).bytes([0x01, 0x00, 0xbe, 0xef]).vi(1).bytes(bump5).vi(1).bytes(raw).u8(1).vi(0).b;
  inv("ia atomic bump missing", ia(ab8, [ins("b", null, [])], null));
  inv("ca beef with bump", ca({ beef: ab4.slice(36) }));
  inv("ca beef bump h2", ca({ beef: ab5.slice(36) }));
  inv("ca beef bump empty", ca({ beef: new W().bytes([0x01, 0x00, 0xbe, 0xef]).vi(1).vi(1).u8(0).vi(0).b }));
  inv("ca beef bump 33", ca({ beef: new W().bytes([0x01, 0x00, 0xbe, 0xef]).vi(1).vi(1).u8(33).b }));
}
// listOutputs
const lo = (basket: string, tags: number | string[], tq = -1, inc = -1, limit = -1, offset = -1) => { const w = head("listOutputs").str(basket); if (typeof tags === "number") w.vi(tags); else { w.vi(tags.length); for (const t of tags) w.str(t); } return w.i8(tq).i8(inc).i8(-1).i8(-1).i8(-1).vi(limit).vi(offset).i8(-1); };
inv("lo tags 0", lo("b", 0));
inv("lo tag bad", lo("b", ["t", "   "]));
inv("lo basket empty", lo(" ", -1));
inv("lo tq 0", lo("b", -1, 0));
inv("lo inc 3", lo("b", -1, 1, 3));
inv("lo limit 0", lo("b", -1, 1, 2, 0));
inv("lo offset", lo("b", -1, 1, 2, 10, 5));
inv("relinquishOutput basket", head("relinquishOutput").str("").bytes(sha("o")).vi(0));
inv("relinquishOutput index", head("relinquishOutput").str("b").bytes(sha("o")).vi(0x100000000));
// certificates
const fields = (pairs: Array<[string | number[], string | number[]]>) => { const w = new W().vi(pairs.length); for (const [k, v] of pairs) w.str(k).str(v); return w; };
const acqD = (f: W, sig: number[], revealer: number[] | 11, keyring: Array<[string, number[]]>, priv = -1, reason?: string) => {
  const w = head("acquireCertificate").bytes(sha("type")).bytes(pt(other)).bytes(f.b).i8(priv);
  if (reason === undefined) w.i8(-1); else w.i8(Buffer.byteLength(reason)).bytes(reason);
  w.u8(1).bytes(sha("serial")).bytes(sha("rev")).vi(0).str(sig);
  if (revealer === 11) w.u8(11); else w.bytes(revealer);
  w.vi(keyring.length); for (const [k, v] of keyring) w.str(k).str(v);
  return w;
};
const acqI = (url: string | number[], f: W = fields([])) => head("acquireCertificate").bytes(sha("type")).bytes(pt(other)).bytes(f.b).i8(-1).i8(-1).u8(2).str(url);
inv("acq direct ok", acqD(fields([["name", "x"]]), [...certSig], 11, [["name", [1, 2]]]));
inv("acq direct empty sig", acqD(fields([]), [], 11, []));
inv("acq direct bad sig", acqD(fields([]), [0x30, 6, 2, 1, 1, 2, 1, 0], 11, []));
inv("acq direct bad revealer", acqD(fields([]), [...certSig], pt("02" + badX), []));
inv("acq direct revealer 4", acqD(fields([]), [...certSig], pt("04" + "11".repeat(32)), []));
inv("acq direct revealer x>p", acqD(fields([]), [...certSig], pt("02" + "ff".repeat(32)), []));
inv("acq direct keyring empty value", acqD(fields([]), [...certSig], 11, [["b", [1]], ["10", []], ["2", []]]));
inv("acq direct keyring dup", acqD(fields([]), [...certSig], 11, [["a", [1]], ["a", [2]]]));
inv("acq direct keyring proto", acqD(fields([]), [...certSig], 11, [["__proto__", [1]]]));
inv("acq direct priv", acqD(fields([]), [...certSig], 11, [], 1));
inv("acq direct reason short", acqD(fields([]), [...certSig], 11, [], 1, "abc"));
inv("acq fields dup", acqD(fields([["a", "1"], ["a", "2"]]), [...certSig], 11, []));
inv("acq fields empty key", acqD(fields([["", "1"]]), [...certSig], 11, []));
inv("acq fields long key", acqD(fields([["k".repeat(51), "1"]]), [...certSig], 11, []));
inv("acq fields constructor", acqD(fields([["ok", "1"], ["constructor", "1"]]), [...certSig], 11, []));
inv("acq fields utf8", acqD(fields([[[0xc3, 0x28], "1"]]), [...certSig], 11, []));
inv("acq flag 3", head("acquireCertificate").bytes(sha("type")).bytes(pt(other)).vi(0).i8(-1).i8(-1).u8(3));
inv("acq fields count", head("acquireCertificate").bytes(sha("type")).bytes(pt(other)).vi(1000));
inv("acq bad certifier", head("acquireCertificate").bytes(sha("type")).bytes(pt("02" + badX)).vi(0).i8(-1).i8(-1).u8(2).str("https://a.example.com"));
for (const url of ["", "https://certifier.example.com", "https://certifier.example.com/", "HTTPS://Certifier.Example.COM/path/", "http://a.com", "https://user@a.com", "https://:@a.com", "https://@a.com",
  "https://a:b@c.com", "https://a@@b.com", "https://a.com?x", "https://a.com?", "https://a.com#", "https://a.com#f", "https://localhost", "https://a.localhost", "https://127.0.0.1", "https://0x7f.1",
  "https://[::1]", "https://[::2]/", "https://[1:2:3:4:5:6:7:8]", "https://[1::2::3]", "https://[::ffff:1.2.3.4]", "https://[::1.2.3]", "https://[", "https://[]", "https://a", "https://a_b.com",
  "https://xn--nxasmq6b.com", "https://xn--a.com", "https://\u00c4\u00d6.com", "https://ab%41.com", "https://a%2e.com", "https://%zz.com", "https://a.com:99999", "https://a.com:65535", "https://a.com:65536",
  "https://a.com:", "https://a.com:0", "https://a.com:12ab", "https://a.com:443", "https:a.com", "https:\\\\a.com", "https:///a.com", "https://", "http://", "foo:bar", "foo", "foo://h:99999",
  "foo://[bad", "foo://a b", "mailto:x@y.com", "javascript:alert(1)", " https://a.com", "https://a.com ", "https://a.c\tom", "https://a .com", "https://a.com/\u0001", "\u0001https://a.com",
  "https://a..com", "https://a.com.", "https://-a.com", "https://a-.com", "https://1.2.3", "https://1.2.3.4.5", "https://a.0x", "https://a.09", "https://a.08.1", "https://a.0x1g", "https://256.1.1.1",
  "https://1.2.3.256", "https://4294967295", "https://4294967296", "https://a\u0000b.com", "https://ⓐ.com", "https://a\u3002com", "https://\uff21.com", "https://a.com%2F", "https://fa\u00df.de",
  "https://ab\u200d.com", "https://\u0661.com", "https://a.com/../b", "https://a.com\\path", "ftp://a.com", "ws://a.com", "file:///x", "file://host/x", "file://localhost/x", "file://C:/x",
  "file://[::1]/x", "file://a b/x", "https://" + "a".repeat(64) + ".com", "https://" + "a".repeat(63) + ".com", "https://a.com/" + "p".repeat(2040), "https://xn--ls8h.la", "https://xn--.com",
  "https://a.xn--", "https://\u{1F600}.com", "https://a.b.c.d.e.f.example", "https://a.com:08", "https://0", "https://0.0.0.0", "https://a.1", "https://a.0", "https://1a.com", "https://a.1a",
  "https://\u00e4.xn--a.com", "https://\u00e4.xn--.com", "https://\u00e4.xn--ls8h.la", "https://\u00e4-.com", "https://-\u00e4.com", "https://\u00e4--b.com", "https://ab--\u00e4.com",
  "https://\u00e4.a_b.com", "https://\u00e4.xn--zz.com", "https://\u00e4..com", "https://\u00e4.com.", "https://a\u0661.com", "https://\u05d0a.com", "https://\u05d0.com", "https://\u05d0.\u0661.com",
  "https://a\u200c.com", "https://\u00ad.com", "https://a\u00adb.com", "https://\u2488.com", "https://\u{E0001}a.com", "https://\u00e4.xn--abc-.com", "https://xn--a.com", "https://XN--A.com",
  "https://xn--mnchen-3yA.de", "https://m\u00fcnchen.de", "https://M\u00dcNCHEN.de", "https://\u0627\u0644\u0639\u0631\u0628\u064a\u0629.com", "https://\u4e2d\u6587.\u4e2d\u56fd",
  "https://\u0430\u0431\u0432.\u0440\u0444", "https://\ud55c\uad6d.kr", "https://\u0915\u094d\u200d.com", "https://a\u0300.com", "https://\u0300a.com", "https://\u00e4\u3002com.",
  "https://\uff41\uff42.\uff43\uff4f\uff4d", "https://\u2615.com", "https://\u00e4%2e.com", "https://%c3%a4.com", "https://%c3.com", "https://\u00e4:443", "https://\u00e4.1", "https://\u00e4.0x1",
  "https://\u0130.com", "https://ab\u00ad.com", "https://a\u200b.com", "https://a%00.com", "https://a%20b.com", "https://a%7f.com", "https://a%25.com", "https://exa%6Dple.com", "https://%e2%98%83.com"]) {
  inv(`acq url ${JSON.stringify(url).slice(0, 40)}`, acqI(url));
}
inv("acq url utf8", acqI([0x68, 0xff]));
inv("acq url 2049", acqI("https://a.com/" + "p".repeat(2035)));
const lc = (certs: string[], types: number, limit = -1, offset = -1, priv = -1) => { const w = head("listCertificates").vi(certs.length); for (const c of certs) w.bytes(pt(c)); w.vi(types); for (let i = 0; i < types; i++) w.bytes(sha(`t${i}`)); return w.vi(limit).vi(offset).i8(priv).i8(-1); };
inv("lc bad certifier", lc([other, "02" + badX], 1));
inv("lc limit 0", lc([], 0, 0));
inv("lc priv", lc([], 0, 5, 0, 1));
inv("lc count", head("listCertificates").vi(10));
const pc = (subject: string, sig: number[], f: W, reveal: Array<string | number[]>, ver: string, priv = -1) => { const w = head("proveCertificate").bytes(sha("type")).bytes(pt(subject)).bytes(sha("serial")).bytes(pt(other)).bytes(sha("rev")).vi(1).str(sig).bytes(f.b).vi(reveal.length); for (const r of reveal) w.str(r); return w.bytes(pt(ver)).i8(priv).i8(-1); };
inv("pc ok", pc(identity[0]!, [...certSig], fields([["name", "x"]]), ["name"], verifier));
inv("pc bad subject", pc("02" + badX, [...certSig], fields([]), [], verifier));
inv("pc empty sig", pc(identity[0]!, [], fields([]), [], verifier));
inv("pc reveal dup", pc(identity[0]!, [...certSig], fields([]), ["a", "a"], verifier));
inv("pc reveal long", pc(identity[0]!, [...certSig], fields([]), ["r".repeat(51)], verifier));
inv("pc reveal empty", pc(identity[0]!, [...certSig], fields([]), [""], verifier));
inv("pc reveal 101", head("proveCertificate").bytes(sha("type")).bytes(pt(other)).bytes(sha("serial")).bytes(pt(other)).bytes(sha("rev")).vi(1).vi(0).vi(0).vi(101));
inv("pc bad verifier", pc(identity[0]!, [...certSig], fields([]), [], "02" + badX));
inv("pc priv", pc(identity[0]!, [...certSig], fields([]), [], verifier, 1));
inv("pc fields proto", pc(identity[0]!, [...certSig], fields([["prototype", "x"]]), [], verifier));
inv("rc bad certifier", head("relinquishCertificate").bytes(sha("type")).bytes(sha("serial")).bytes(pt("02" + badX)));
inv("rc short", head("relinquishCertificate").bytes(sha("type")));
inv("dik bad key", head("discoverByIdentityKey").bytes(pt("02" + badX)).vi(-1).vi(-1).i8(-1));
inv("dik limit", head("discoverByIdentityKey").bytes(pt(other)).vi(10001).vi(-1).i8(-1));
const dba = (pairs: Array<[string, string]>, limit = -1) => { const w = head("discoverByAttributes").vi(pairs.length); for (const [k, v] of pairs) w.str(k).str(v); return w.vi(limit).vi(-1).i8(-1); };
inv("dba none", dba([]));
inv("dba 33", head("discoverByAttributes").vi(33));
inv("dba 32", dba(Array.from({ length: 32 }, (_, i) => [`k${i}`, "v"])));
inv("dba order", dba([["b", ""], ["10", ""], ["2", ""], ["a", ""]]));
inv("dba value 501", dba([["a", "v".repeat(501)]]));
inv("dba value 500", dba([["a", "v".repeat(500)]]));
inv("dba key 4294967295", dba([["x", "1"], ["4294967295", ""], ["4294967294", ""]]));
inv("dba dup", dba([["a", "1"], ["a", "2"]]));
inv("dba limit", dba([["a", "1"]], 0));

// ---------------------------------------------------------------- mutations of the valid frames

let rs = 0x9e3779b9;
const rnd = (n: number) => { rs ^= rs << 13; rs >>>= 0; rs ^= rs >>> 17; rs ^= rs << 5; rs >>>= 0; return rs % n; };
for (const v of validFrames) {
  const f = v.frame;
  // small frames get many mutations, large ones two (the file stays small enough to commit)
  const count = GEN ? (f.length <= 100000 ? 80 : 0) : f.length <= 300 ? 12 : f.length <= 5000 ? 2 : 0;
  for (let m = 0; m < count; m++) {
    const g = f.slice();
    const at = rnd(g.length);
    switch (m % 5) {
      case 0: g.length = at; break;
      case 1: g[at] = rnd(256); break;
      case 2: g.splice(at, 0, rnd(256)); break;
      case 3: g.splice(at, 1); break;
      case 4: g[at] = [0x00, 0xff, 0xfd, 0xfe, 0x80, 0x7f, 0x01, 0x0b, 0x0c][rnd(9)]!; break;
    }
    vectors.push({ kind: "mutated", name: `${v.name} #${m}`, frame: g });
  }
}

// ---------------------------------------------------------------- the frames the kernel sent (GH1's cases)

for (const c of readdirSync(KERNEL).sort()) {
  const file = join(KERNEL, c, "frames.bin");
  if (!existsSync(file)) continue;
  const b = readFileSync(file);
  for (let o = 0, k = 0; o < b.length;) {
    const n = b.readUInt32LE(o); o += 4;
    const r = dagCbor.decode(b.subarray(o, o + n)) as { t: string; req?: Uint8Array }; o += n;
    if (r.t === "wallet") vectors.push({ kind: "kernel", name: `${c} #${k++}`, frame: [...dagCbor.decode<Uint8Array>(r.req!)] });
  }
}

// ---------------------------------------------------------------- answers

const out: unknown[] = [];
const counts: Record<string, number> = {};
for (const [i, v] of vectors.entries()) {
  const seed = `gh3 wire ${i}`;
  const answers: unknown[] = [];
  for (const p of processors) {
    reseed(seed);
    try { answers.push({ answer: hex(await p.transmitToWallet(v.frame)) }); }
    catch (e) { answers.push({ throws: (e as Error).message }); }
  }
  out.push({ kind: v.kind, name: v.name, seed, frame: hex(v.frame), answers });
  counts[v.kind] = (counts[v.kind] ?? 0) + 1;
}
mkdirSync(OUT, { recursive: true });
writeFileSync(join(OUT, "wire.json"), JSON.stringify({ sdk: sdkVersion, now: new RealDate(NOW).toISOString(), wallets: walletInfo, vectors: out }) + "\n");
console.log(`${join(OUT, "wire.json")}: ${out.length} frames × ${wallets.length} wallets (${Object.entries(counts).map(([k, n]) => `${k} ${n}`).join(", ")})`);

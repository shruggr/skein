// GH6's BRC-103/104 vectors (plan-go-host-g1-g2.md D "GH6"): what the Node host's brc104.ts makes, for the Go
// `auth` package to match byte for byte. Run from the repo root, under the pinned random stream:
//
//   node --experimental-strip-types --no-warnings --import ./host-go/fixtures/pin-random.ts host-go/fixtures/auth-vectors.ts
//
// Writes host-go/testdata/auth/:
//   framing.json    requestPayload / responsePayload over a corpus (hex)
//   headers.json    brc104Headers (the problem, or the headers) and brc104Signature (dag-cbor hex) over header sets
//   handshake.json  handshake(sessions, "a", wallet, body) for a corpus of bodies — the random stream restarted
//                   (__skeinSeed) before each — the answer (status, headers, body hex) or the error thrown, and
//                   the session kept; the wallet: signer.ts Signer over a fixed master key, wallet("a") (and a
//                   one-key Signer)
//   reply.json      signReply over sessions × answers, the stream restarted before each; sessionGone()
//   sessions.json   a Sessions script (puts past 1024, a put again, gets, forget) and each step's result
//   base64.json     Buffer.from(s, "base64") over a corpus (the request id's and the nonces' decode)
//
// Only CALLS the Node host's functions; nothing under src/ is changed.

import { createHash } from "node:crypto";
import { readFileSync } from "node:fs";
import * as fs from "node:fs/promises";
import { join, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { PrivateKey } from "@bsv/sdk";
import { encode } from "../../src/runtime/cid.ts";
import { brc104Headers, brc104Signature, handshake, requestPayload, responsePayload, Sessions, sessionGone, signReply, type HttpAnswer } from "../../src/host/brc104.ts";
import { Signer } from "../../src/host/signer.ts";

const HERE = fileURLToPath(new URL(".", import.meta.url));
const REPO = resolve(HERE, "../..");
const OUT = join(REPO, "host-go/testdata/auth");

const sdk = JSON.parse(readFileSync(join(REPO, "node_modules/@bsv/sdk/package.json"), "utf8")).version as string;
console.log(`@bsv/sdk ${sdk}`);
if (sdk !== "2.8.6") { console.error(`the vectors are made with @bsv/sdk 2.8.6, not ${sdk}`); process.exit(1); }
const seed = (globalThis as { __skeinSeed?: (s: string) => void }).__skeinSeed;
if (!seed) { console.error("run with --import ./host-go/fixtures/pin-random.ts"); process.exit(1); }

const hex = (b: Uint8Array | number[]) => Buffer.from(b).toString("hex");
const utf8 = (s: string) => new TextEncoder().encode(s);
const testKey = (label: string) => PrivateKey.fromHex(createHash("sha256").update(`gh6 test key: ${label}`).digest("hex"));
const clientKey = testKey("client").toPublicKey().toString();
const answerOf = (a: HttpAnswer) => ({ status: a.status, headers: a.headers, body: hex(a.body) });

// ------------------------------------------------------------------- framing

const rid = Uint8Array.from({ length: 32 }, (_, i) => i);
const reqs = [
  { method: "POST", path: "/@a/next/user", query: "", headers: { "content-type": "application/json" }, body: utf8('{"hi":1}') },
  { method: "GET", path: "/x", query: "?a=1", headers: {}, body: new Uint8Array() },
  { method: "PUT", path: "", query: "", headers: { "Content-Type": "text/plain; charset=utf-8 ", "X-BSV-B": "2", "x-bsv-a": "1", "x-bsv-auth-nonce": "n", authorization: "Bearer x", accept: "*/*", "x-bsvx": "no" }, body: new Uint8Array([0]) },
  { method: "DELETE", path: "/ü", query: "?ü", headers: { "content-type": "  application/cbor ;x", "x-bsv-é": "é", "x-bsv-z": "", "x-bsv-": "e" }, body: new Uint8Array(300).fill(7) },
  { method: "P", path: "/".repeat(70000), query: "", headers: { "x-bsv-big": "v".repeat(253) }, body: new Uint8Array(70000).fill(1) },
  { method: "POST", path: "/a", query: "", headers: { "x-bsv-\u{10000}": "s", "x-bsv-￿": "b", "x-bsv-": "p" }, body: new Uint8Array() },
];
const framing = {
  requests: reqs.map((r) => ({ ...r, body: hex(r.body), payload: hex(requestPayload(rid, r.method, r.path, r.query, r.headers, r.body)) })),
  responses: [
    { status: 200, headers: { "content-type": "application/cbor" }, body: new Uint8Array([1, 2]) },
    { status: 204, headers: {}, body: new Uint8Array() },
    { status: 418, headers: { "X-BSV-Payment": "p", authorization: "a", "x-bsv-auth-x": "no", "x-bsv-a": "1", "content-type": "x" }, body: utf8("teapot") },
    { status: 70000, headers: { "x-bsv-\u{10000}": "s", "x-bsv-￿": "b" }, body: new Uint8Array(253).fill(9) },
  ].map((a) => ({ ...a, body: hex(a.body), payload: hex(responsePayload(rid, a.status, a.headers, a.body)) })),
};

// ------------------------------------------------------------------- the signature headers

const good = {
  "x-bsv-auth-version": "0.1", "x-bsv-auth-identity-key": clientKey.toUpperCase().replace(/^0/, "0"), "x-bsv-auth-nonce": "bm9uY2U=",
  "x-bsv-auth-your-nonce": "eW91cg==", "x-bsv-auth-request-id": Buffer.alloc(32, 7).toString("base64"), "x-bsv-auth-signature": "3006020101020101",
};
const headerSets: Array<[string, Record<string, string>]> = [
  ["good", good],
  ["no version", { ...good, "x-bsv-auth-version": "" }],
  ["no signature", (({ "x-bsv-auth-signature": _, ...r }) => r)(good)],
  ["bad key", { ...good, "x-bsv-auth-identity-key": "04" + "11".repeat(32) }],
  ["short key", { ...good, "x-bsv-auth-identity-key": "02" + "11".repeat(31) }],
  ["odd signature", { ...good, "x-bsv-auth-signature": "300" }],
  ["signature not hex", { ...good, "x-bsv-auth-signature": "zz" }],
  ["request id 31", { ...good, "x-bsv-auth-request-id": Buffer.alloc(31).toString("base64") }],
  ["request id 33", { ...good, "x-bsv-auth-request-id": Buffer.alloc(33).toString("base64") }],
  ["request id unpadded", { ...good, "x-bsv-auth-request-id": Buffer.alloc(32, 9).toString("base64").replace(/=+$/, "") }],
  ["request id url-safe", { ...good, "x-bsv-auth-request-id": Buffer.alloc(32, 0xfb).toString("base64url") }],
  ["request id with junk", { ...good, "x-bsv-auth-request-id": `!${Buffer.alloc(32, 5).toString("base64")}` }],
  ["request id early pad", { ...good, "x-bsv-auth-request-id": `AA==${Buffer.alloc(32, 5).toString("base64")}` }],
  ["upper-case signature", { ...good, "x-bsv-auth-signature": "ABCDEF" }],
];
const headers = headerSets.map(([name, h]) => {
  const r = brc104Headers(h);
  return { name, headers: h, ...("problem" in r ? { problem: r.problem } : { parsed: r, signature: hex(encode(brc104Signature(r)).bytes) }) };
});

// ------------------------------------------------------------------- the handshake

const master = testKey("master");
const one = testKey("one");
const wallets: Array<[string, Signer]> = [["master", new Signer(master)], ["onekey", Signer.oneKey(one)]];
const nonce = (n: number) => Buffer.from(Uint8Array.from({ length: n }, (_, i) => (i * 13 + 1) & 255)).toString("base64");
const ir = (o: Record<string, unknown>) => utf8(JSON.stringify({ version: "0.1", messageType: "initialRequest", ...o }));
const bodies: Array<[string, Uint8Array]> = [
  ["the stock initialRequest", ir({ identityKey: clientKey, initialNonce: nonce(32), requestedCertificates: { certifiers: [], types: {} } })],
  ["an upper-case identity key", ir({ identityKey: clientKey.toUpperCase(), initialNonce: nonce(32) })],
  ["a BOM before the JSON", new Uint8Array([0xef, 0xbb, 0xbf, ...ir({ identityKey: clientKey, initialNonce: nonce(32) })])],
  ["a nonce of 16 bytes", ir({ identityKey: clientKey, initialNonce: nonce(16) })],
  ["a nonce that is not base64", ir({ identityKey: clientKey, initialNonce: "!!not base64**" })],
  ["a url-safe nonce", ir({ identityKey: clientKey, initialNonce: Buffer.alloc(32, 0xfb).toString("base64url") })],
  ["a unicode nonce", ir({ identityKey: clientKey, initialNonce: "ü\u{1f600}" })],
  ["a nonce of 735 characters", ir({ identityKey: clientKey, initialNonce: "A".repeat(735) })],
  ["a nonce of 736 characters", ir({ identityKey: clientKey, initialNonce: "A".repeat(736) })],
  ["not JSON", utf8("{")],
  ["trailing data", utf8('{"messageType":"initialRequest"} x')],
  ["empty", new Uint8Array()],
  ["an array", utf8("[1]")],
  ["null", utf8("null")],
  ["a string", utf8('"initialRequest"')],
  ["another messageType", ir({ messageType: "general", identityKey: clientKey, initialNonce: nonce(32) })],
  ["no identity key", ir({ initialNonce: nonce(32) })],
  ["no nonce", ir({ identityKey: clientKey })],
  ["an empty nonce", ir({ identityKey: clientKey, initialNonce: "" })],
  ["a nonce that is a number", ir({ identityKey: clientKey, initialNonce: 5 })],
  ["an identity key 04", ir({ identityKey: "04" + "22".repeat(32), initialNonce: nonce(32) })],
  ["invalid UTF-8 around", new Uint8Array([...utf8('{"messageType":"initialRequest","identityKey":"'), ...utf8(clientKey), ...utf8('","initialNonce":"a'), 0xff, ...utf8('","x":"'), 0xc3, ...utf8('"}')])],
  ["duplicate keys", utf8(`{"messageType":"x","messageType":"initialRequest","identityKey":"${clientKey}","initialNonce":"${nonce(32)}"}`)],
  ["big numbers and nesting", utf8(`{"n":1e400,"m":[[[{}]]],"messageType":"initialRequest","identityKey":"${clientKey}","initialNonce":"${nonce(32)}"}`)],
];
const handshakes: unknown[] = [];
for (const [mode, signer] of wallets) {
  for (const [i, [name, body]] of bodies.entries()) {
    const s = `gh6 handshake ${mode} ${i}`;
    seed(s);
    const sessions = new Sessions();
    try {
      const a = await handshake(sessions, "a", signer.wallet("a"), body);
      const sn = a.status === 200 ? (JSON.parse(new TextDecoder().decode(a.body)) as { initialNonce: string }).initialNonce : undefined;
      handshakes.push({ mode, name, seed: s, body: hex(body), answer: answerOf(a), ...(sn ? { serverNonce: sn, session: sessions.get("a", sn) } : {}), size: sessions.size("a") });
    } catch (e) { handshakes.push({ mode, name, seed: s, body: hex(body), error: (e as Error).message, size: sessions.size("a") }); }
  }
}

// ------------------------------------------------------------------- the signed reply

const sessionsCorpus = [
  { client: clientKey, clientNonce: nonce(32) },
  { client: clientKey, clientNonce: "ü" },
  { client: testKey("other").toPublicKey().toString(), clientNonce: "A".repeat(700) },
];
const answers: HttpAnswer[] = [
  { status: 200, headers: { "content-type": "application/cbor" }, body: new Uint8Array([0xa1, 0x61, 0x61, 1]) },
  { status: 204, headers: {}, body: new Uint8Array() },
  { status: 418, headers: { "content-type": "application/json", "x-bsv-payment": "p", authorization: "z" }, body: utf8('{"status":"error"}') },
  { status: 503, headers: { "content-type": "application/json", "retry-after": "5" }, body: utf8("x") },
];
const rids = [Buffer.alloc(32, 3).toString("base64"), Buffer.alloc(32, 0xfb).toString("base64url")];
const replies: unknown[] = [];
for (const [mode, signer] of wallets) for (const [si, sess] of sessionsCorpus.entries()) for (const [ai, a] of answers.entries()) for (const [ri, r] of rids.entries()) {
  const s = `gh6 reply ${mode} ${si} ${ai} ${ri}`;
  seed(s);
  try {
    const out = await signReply(signer.wallet("a"), sess, r, a);
    replies.push({ mode, seed: s, session: sess, requestId: r, answer: answerOf(a), signed: answerOf(out) });
  } catch (e) { replies.push({ mode, seed: s, session: sess, requestId: r, answer: answerOf(a), error: (e as Error).message }); }
}

// ------------------------------------------------------------------- the sessions, base64

const steps: unknown[] = [];
const sx = new Sessions();
for (let i = 0; i < 1030; i++) sx.put("a", `n${i}`, { client: `c${i}`, clientNonce: `k${i}` });
steps.push({ do: "put a n0..n1029", size: sx.size("a"), n0: sx.get("a", "n0") ?? null, n5: sx.get("a", "n5") ?? null, n6: sx.get("a", "n6") ?? null, n1029: sx.get("a", "n1029") ?? null });
sx.put("a", "n6", { client: "again", clientNonce: "again" });
sx.put("a", "new", { client: "new", clientNonce: "new" });
steps.push({ do: "put n6 again, put new", size: sx.size("a"), n6: sx.get("a", "n6") ?? null, n7: sx.get("a", "n7") ?? null, new: sx.get("a", "new") ?? null });
sx.put("b", "n0", { client: "b", clientNonce: "b" });
sx.forget("a");
steps.push({ do: "put b n0, forget a", sizeA: sx.size("a"), sizeB: sx.size("b"), b0: sx.get("b", "n0") ?? null, a6: sx.get("a", "n6") ?? null });

const b64s = ["", "YWJj", "YWJ", "YW=Jj", "Y W J j", "YWJj====", "YWJjZA", "YWJjZA=", "-_-_", "+/+/", "YWJj!ZGVm", "=YWJj", "YQ==YWJj", "YQ=YWJj", "YWJjZ", "Y", "üYWJj", "YW\nJj", "AAAA".repeat(20)];
const base64 = b64s.map((s) => ({ in: s, out: Buffer.from(s, "base64").toString("hex") }));

await fs.mkdir(OUT, { recursive: true });
const write = (name: string, v: unknown) => fs.writeFile(join(OUT, name), `${JSON.stringify(v, null, 1)}\n`);
await write("framing.json", framing);
await write("headers.json", headers);
await write("handshake.json", { client: clientKey, master: master.toHex(), one: one.toHex(), cases: handshakes });
await write("reply.json", { replies, sessionGone: answerOf(sessionGone()) });
await write("sessions.json", steps);
await write("base64.json", base64);
console.log(`host-go/testdata/auth: framing ${framing.requests.length}+${framing.responses.length} · headers ${headers.length} · handshakes ${handshakes.length} · replies ${replies.length} · sessions ${steps.length} steps · base64 ${base64.length}`);

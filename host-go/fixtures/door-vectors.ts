// GK's door vectors (plan-go-host-g1-g2.md D "GK"): what the Node host's door.ts makes, written for the
// Go `door` package to match byte for byte. Run from the repo root:
//
//   node --experimental-strip-types --no-warnings host-go/fixtures/door-vectors.ts
//
// Writes host-go/testdata/door/:
//   records.json    requestRecord(payload) → the record's dag-cbor (hex), the payload headers, and the
//                   signature it carries (dag-cbor hex; what the Go caller hands door.Record)
//   http.json       httpOf(outcome) for every outcome kind, unavailable(description), answerHttp(answer):
//                   status, headers, body (hex)
//   stringify.json  JSON.stringify over a corpus (unicode, U+2028/2029, <>&, control characters, nested,
//                   numbers incl. 2^53, exponents, -0): the input in a typed form, the text's UTF-8 (hex)
//   answers.json    Answers over a script: notices before their waits (the last 256 kept), waits before
//                   their notices, two waits on one entry, a wait ended by its signal
//
// Only CALLS the Node host's functions (src/host/door.ts); nothing under src/ is changed.

import { readFileSync } from "node:fs";
import * as fs from "node:fs/promises";
import { join, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { CID } from "multiformats/cid";
import { encode } from "../../src/runtime/cid.ts";
import { Answers, answerHttp, httpOf, payloadHeaders, requestRecord, unavailable, type Outcome } from "../../src/host/door.ts";
import type { Answer, Answered } from "../../src/host/kernel.ts";

const HERE = fileURLToPath(new URL(".", import.meta.url));
const REPO = resolve(HERE, "../..");
const OUT = join(REPO, "host-go/testdata/door");

const sdk = JSON.parse(readFileSync(join(REPO, "node_modules/@bsv/sdk/package.json"), "utf8")).version as string;
console.log(`@bsv/sdk ${sdk}`);
if (sdk !== "2.8.6") { console.error(`the vectors are made with @bsv/sdk 2.8.6, not ${sdk}`); process.exit(1); }

const hex = (b: Uint8Array) => Buffer.from(b).toString("hex");
const utf8 = (s: string) => new TextEncoder().encode(s);
const entry = (n: number) => encode({ entry: n }).cid;

// ------------------------------------------------------------ request records

const KEY = "02" + "11".repeat(32);
const signedHeaders = {
  "x-bsv-auth-version": "0.1", "x-bsv-auth-identity-key": KEY.toUpperCase(), "x-bsv-auth-nonce": "bm9uY2U=",
  "x-bsv-auth-your-nonce": "eW91cg==", "x-bsv-auth-request-id": Buffer.alloc(32, 7).toString("base64"),
  "x-bsv-auth-signature": "3045022100" + "ab".repeat(32) + "0220" + "cd".repeat(32),
};
const payloads: Array<{ name: string; method: string; path: string; query: string; headers: Record<string, string>; body: Uint8Array }> = [
  { name: "get, no headers", method: "GET", path: "/@a/next/read", query: "", headers: {}, body: new Uint8Array() },
  { name: "post json", method: "POST", path: "/next/proven", query: "?x=1&y=%20", headers: { "content-type": "application/json", accept: "*/*", host: "a.localhost" }, body: utf8('{"a":1}') },
  { name: "the signed headers kept", method: "POST", path: "/@a/x", query: "", headers: { authorization: "Bearer t", "x-bsv-topic": "tm_x", "x-bsv-authz": "no", "x-bsv-": "e", "x-bsvx": "n", "user-agent": "u" }, body: utf8("ü") },
  { name: "mixed case names", method: "PUT", path: "/p", query: "", headers: { "Content-Type": "text/plain", "X-BSV-Payment": "p" }, body: new Uint8Array([0, 1, 2, 255]) },
  { name: "brc104 signed", method: "POST", path: "/@a/next/user", query: "?q", headers: { ...signedHeaders, "content-type": "application/octet-stream" }, body: new Uint8Array([9, 9]) },
  { name: "unicode path", method: "GET", path: "/@a/%C3%BC/ü", query: "?ü=1", headers: { "x-bsv-a": "ü " }, body: new Uint8Array() },
];
const records = payloads.map((p) => {
  const r = requestRecord(p);
  if ("problem" in r) throw new Error(`${p.name}: ${r.problem}`);
  return {
    name: p.name, method: p.method, path: p.path, query: p.query, headers: p.headers, body: hex(p.body),
    payloadHeaders: payloadHeaders(p.headers),
    signature: r.record.signature ? hex(encode(r.record.signature).bytes) : null,
    record: hex(encode(r.record).bytes),
  };
});

// ------------------------------------------------------------ HTTP answers

type OutcomeV = Record<string, unknown>;
const answerV = (a: Answer) => ({ status: a.status, ...(a.type !== undefined ? { type: a.type } : {}), ...(a.headers ? { headers: a.headers } : {}), body: hex(a.body) });
const outcomes: Array<{ name: string; outcome: Outcome }> = [
  { name: "refused, code and reason", outcome: { kind: "refused", refusal: { kind: "reject", status: 403, code: "ERR_NOT_ALLOWED", reason: "a role is needed: next.admin", fuel: 12 } } },
  { name: "refused, no code", outcome: { kind: "refused", refusal: { kind: "reject", status: 404, reason: "no route <here> & \"there\"", fuel: 0 } } },
  { name: "refused, no reason", outcome: { kind: "refused", refusal: { kind: "reject", status: 409, code: "ERR_SPENT", fuel: 3, principal: new Uint8Array([2, 3]) } } },
  { name: "refused, unicode", outcome: { kind: "refused", refusal: { kind: "reject", status: 503, code: "ERR_HALTED", reason: "the instance is stopped at entry #2    ü 🙂 \u0007", fuel: 0 } } },
  { name: "read, typed", outcome: { kind: "read", answer: { status: 200, type: "text/plain", body: utf8("hello") }, fuel: 7 } },
  { name: "read, headers and type", outcome: { kind: "read", answer: { status: 201, type: "application/cbor", headers: { "x-a": "1", "content-type": "overridden" }, body: new Uint8Array([1, 2]) }, fuel: 7 } },
  { name: "read, headers only", outcome: { kind: "read", answer: { status: 302, headers: { location: "/there" }, body: new Uint8Array() }, fuel: 0 } },
  { name: "committed, answer", outcome: { kind: "committed", entry: entry(1), state: "finished", thread: entry(2), answer: { status: 200, type: "application/json", body: utf8('{"ok":true}') } } },
  { name: "committed, errored", outcome: { kind: "committed", entry: entry(3), state: "errored", thread: entry(4) } },
  { name: "committed, no answer", outcome: { kind: "committed", entry: entry(5), state: "finished" } },
  { name: "committed, kernel", outcome: { kind: "committed", entry: entry(6), state: "kernel" } },
  { name: "gone", outcome: { kind: "gone", entry: entry(7) } },
];
const outcomeV = (o: Outcome): OutcomeV => {
  switch (o.kind) {
    case "refused": return { kind: o.kind, refusal: { status: o.refusal.status, ...(o.refusal.code !== undefined ? { code: o.refusal.code } : {}), ...(o.refusal.reason !== undefined ? { reason: o.refusal.reason } : {}), fuel: o.refusal.fuel, ...(o.refusal.principal ? { principal: hex(o.refusal.principal) } : {}) } };
    case "read": return { kind: o.kind, answer: answerV(o.answer), fuel: o.fuel };
    case "committed": return { kind: o.kind, entry: hex(o.entry.bytes), state: o.state, ...(o.thread ? { thread: hex(o.thread.bytes) } : {}), ...(o.answer ? { answer: answerV(o.answer) } : {}) };
    case "gone": return { kind: o.kind, entry: hex(o.entry.bytes) };
  }
};
const httpV = (a: { status: number; headers: Record<string, string>; body: Uint8Array }) => ({ status: a.status, headers: a.headers, body: hex(a.body) });
const http = {
  httpOf: outcomes.map(({ name, outcome }) => ({ name, outcome: outcomeV(outcome), http: httpV(httpOf(outcome)) })),
  unavailable: ["the host is stopping", "", "ü   <>& \"q\" \\ \n\t"].map((d) => ({ description: d, http: httpV(unavailable(d)) })),
  answerHttp: ([
    { status: 200, body: new Uint8Array() },
    { status: 418, type: "", headers: { "x-y": "z" }, body: utf8("t") },
    { status: 200, type: "text/html", headers: { "content-type": "a/b", "x-q": "1" }, body: utf8("<p>") },
  ] as Answer[]).map((a) => ({ answer: answerV(a), http: httpV(answerHttp(a)) })),
};

// ------------------------------------------------------------ JSON.stringify

// The typed form the Go test reads: {t: null|bool|num|str|arr|obj|bytes}; strings and keys as UTF-8 hex,
// numbers as the double's bits (hex), so nothing is lost on the way.
type T = { t: string; v?: unknown; kv?: Array<[string, T]> };
const bits = (n: number) => { const b = Buffer.alloc(8); b.writeDoubleBE(n); return b.toString("hex"); };
function typed(v: unknown): T {
  if (v === null) return { t: "null" };
  if (typeof v === "boolean") return { t: "bool", v };
  if (typeof v === "number") return { t: "num", v: bits(v) };
  if (typeof v === "string") return { t: "str", v: hex(utf8(v)) };
  if (v instanceof Uint8Array) return { t: "bytes", v: hex(v) };
  if (Array.isArray(v)) return { t: "arr", v: v.map(typed) };
  return { t: "obj", kv: Object.entries(v as Record<string, unknown>).map(([k, x]) => [hex(utf8(k)), typed(x)]) };
}
const corpus: unknown[] = [
  null, true, false, 0, -0, 1, -1, 42, 3.5, -0.000001, 0.0000001, 1e-7, 123e-20, 1e21, 1e20, 123456789012345680000, 2 ** 53, 2 ** 53 + 2, -(2 ** 53), 2 ** 64, 1.7976931348623157e308, 5e-324, 0.1 + 0.2, 1 / 3, 100, 1e6, 1.5e300, NaN, Infinity, -Infinity,
  "", "plain", "quote \" backslash \\ slash /", "<script>&amp;</script>", "  ", "ü é ß 中文 🙂", "\u0000\u0001\u0007\b\t\n\u000b\f\r\u001f\u007f\u0080", "😀",
  [], [1, "a", null, [true, {}]], {}, { b: 1, a: 2 }, { "2": "x", "1": "y", z: 0, "01": 1, "-1": 2, a: { nested: [1, { deep: "ü" }] } },
  { status: "error", code: "ERR_UNAVAILABLE", description: "not answered before the wait ended (entry bafy…): its thread goes on" },
  new Uint8Array([1, 2, 255]), [new Uint8Array([])],
];
const stringify = corpus.map((v) => ({ input: typed(v), json: hex(utf8(JSON.stringify(v))) }));

// ------------------------------------------------------------ Answers

const answered = (n: number): Answered => ({ entry: entry(n), thread: entry(100000 + n), state: "finished" });
async function answersScript(): Promise<unknown> {
  const out: Array<Record<string, unknown>> = [];
  const a = new Answers();
  const now = async <X>(p: Promise<X>): Promise<X | "pending"> => await Promise.race([p, new Promise<"pending">((r) => setImmediate(() => r("pending")))]);
  // 1. 300 notices with no wait: the last 256 kept; notice 10 again keeps its place (not moved last).
  for (let n = 1; n <= 300; n++) a.notice(answered(n));
  for (let n = 1; n <= 300; n++) {
    const got = await now(a.wait(entry(n)));
    out.push({ step: "early", n, kept: got !== "pending" && got !== undefined });
  }
  // 2. a notice set twice keeps its first place: 1..256 noticed, 1 again, 257 noticed → 1 evicted.
  const b = new Answers();
  for (let n = 1; n <= 256; n++) b.notice(answered(n));
  b.notice({ ...answered(1), state: "errored" });
  b.notice(answered(257));
  for (const n of [1, 2, 257]) { const got = await now(b.wait(entry(n))); out.push({ step: "again", n, kept: got !== "pending" && got !== undefined, state: got !== "pending" && got ? got.state : null }); }
  // 3. two waits on one entry, then its notice: both answered; it is not kept after.
  const c = new Answers();
  const w1 = c.wait(entry(9)), w2 = c.wait(entry(9));
  c.notice(answered(9));
  out.push({ step: "two waits", answered: [(await w1)?.state ?? null, (await w2)?.state ?? null] });
  out.push({ step: "after", kept: (await now(c.wait(entry(9)))) !== "pending" });
  // 4. a wait whose signal fires: undefined; its notice afterwards is kept (no wait left).
  const d = new Answers();
  const ac = new AbortController();
  const w3 = d.wait(entry(11), { signal: ac.signal });
  ac.abort();
  out.push({ step: "aborted", got: (await w3) ?? null });
  d.notice(answered(11));
  out.push({ step: "kept after abort", kept: (await now(d.wait(entry(11)))) !== "pending" });
  // 5. a signal already aborted: undefined at once; stop settled: undefined.
  const ac2 = new AbortController(); ac2.abort();
  out.push({ step: "aborted before", got: (await d.wait(entry(12), { signal: ac2.signal })) ?? null });
  out.push({ step: "stopped", got: (await d.wait(entry(13), { stop: Promise.resolve() })) ?? null });
  return out;
}

await fs.mkdir(OUT, { recursive: true });
const write = async (name: string, v: unknown) => { await fs.writeFile(join(OUT, name), JSON.stringify(v, null, 1) + "\n"); console.log(`${join("host-go/testdata/door", name)}: ${Array.isArray(v) ? v.length : Object.keys(v as object).length} entries`); };
await write("records.json", records);
await write("http.json", http);
await write("stringify.json", stringify);
await write("answers.json", await answersScript());
void CID;

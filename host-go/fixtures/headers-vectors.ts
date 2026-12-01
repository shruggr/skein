// GH7's header-source vectors (plan-go-host-g1-g2.md D GH7): what the Node host's headers-source.ts makes
// of an SSE event's data and of a stream URL, for the Go `headers` package to match. Run from the repo root:
//
//   node --experimental-strip-types --no-warnings host-go/fixtures/headers-vectors.ts
//
// Writes host-go/testdata/headers/vectors.json:
//   headersOf    data → the header bytes (hex) and the drop lines, over hex / JSON {header|raw|hex} /
//                chaintracks' fields (with and without `hash`, a wrong hash) / lists / {headers: [...]} /
//                whitespace / not JSON. A case marked `m5` has a negative `version`: Node drops it
//                (headers-source.ts:32-34), the Go host takes it (misfit M5) — `go` holds what Go must give.
//   fields       headerOfFields over objects: {raw} | {error} | {none: true}
//   history      historyOf over URLs: the history URL or null
// Headers are the regtest chain of headers.test.ts (fake-teranode.ts mineHeader over REGTEST_GENESIS).
// Only CALLS the Node host's functions; nothing under src/ is changed.

import { createHash } from "node:crypto";
import { mkdirSync, readFileSync, writeFileSync } from "node:fs";
import { join, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { headerOfFields, headersOf, historyOf } from "../../src/host/headers-source.ts";
import { mineHeader, REGTEST_GENESIS } from "../../src/host/fake-teranode.ts";

const HERE = fileURLToPath(new URL(".", import.meta.url));
const REPO = resolve(HERE, "../..");
const OUT = join(REPO, "host-go/testdata/headers");
const sdk = JSON.parse(readFileSync(join(REPO, "node_modules/@bsv/sdk/package.json"), "utf8")).version as string;
console.log(`@bsv/sdk ${sdk}`);
if (sdk !== "2.8.6") { console.error(`the vectors are made with @bsv/sdk 2.8.6, not ${sdk}`); process.exit(1); }

const sha256d = (b: Uint8Array) => createHash("sha256").update(createHash("sha256").update(b).digest()).digest();
const hex = (b: Uint8Array) => Buffer.from(b).toString("hex");
const display = (b: Uint8Array) => Buffer.from(b).reverse().toString("hex");
const chain: Uint8Array[] = [REGTEST_GENESIS];
while (chain.length < 6) chain.push(mineHeader(sha256d(chain.at(-1)!), chain.length));

const fields = (raw: Uint8Array, o: Record<string, unknown> = {}) => {
  const b = Buffer.from(raw);
  return { version: b.readInt32LE(0), previousHash: display(b.subarray(4, 36)), merkleRoot: display(b.subarray(36, 68)), time: b.readUInt32LE(68), bits: b.readUInt32LE(72), nonce: b.readUInt32LE(76), ...o };
};
/** A header like chain[n] but with `version` set (the bytes Go must give for a negative one). */
const withVersion = (raw: Uint8Array, v: number) => { const b = Buffer.from(raw); b.writeInt32LE(v, 0); return b; };

const headersOfCases: Array<{ data: string; headers: string[]; drops: string[]; m5?: true; go?: string[] }> = [];
const hof = (data: string, m5?: string[]) => {
  const drops: string[] = [];
  const hs = headersOf(data, (why) => drops.push(why)).map(hex);
  headersOfCases.push({ data, headers: hs, drops, ...(m5 ? { m5: true as const, go: m5 } : {}) });
};
const h1 = chain[1]!, h2 = chain[2]!, h3 = chain[3]!;
hof(hex(h1));
hof(`  ${hex(h1).toUpperCase()}\n`);
hof(JSON.stringify(hex(h1)));
hof(JSON.stringify({ header: hex(h1) }));
hof(JSON.stringify({ raw: hex(h1) }));
hof(JSON.stringify({ hex: hex(h1) }));
hof(JSON.stringify({ header: "zz", raw: hex(h2) }));
hof(JSON.stringify(fields(h2)));
hof(JSON.stringify(fields(h2, { height: 2, hash: display(sha256d(h2)) })));
hof(JSON.stringify(fields(h2, { height: 2, hash: display(sha256d(h2)).toUpperCase() })));
hof(JSON.stringify(fields(h2, { height: 2, hash: "00".repeat(32) })));
hof(JSON.stringify(fields(h2, { hash: 5 })));
hof(JSON.stringify(fields(h2, { height: null, hash: null })));
hof(JSON.stringify([hex(h1), fields(h2), { header: hex(h3) }, 7, null, [hex(h1)]]));
hof(JSON.stringify({ headers: [hex(h1), hex(h2)] }));
hof(JSON.stringify({ headers: "nope", header: hex(h3) }));
hof(JSON.stringify(fields(h2, { version: 1.5 })));
hof(JSON.stringify(fields(h2, { time: -1 })));
hof(JSON.stringify(fields(h2, { nonce: 4294967296 })));
hof(JSON.stringify(fields(h2, { bits: "1" })));
hof(JSON.stringify(fields(h2, { version: 0xffffffff })));
hof(JSON.stringify(fields(h2, { previousHash: "ab" })));
hof(JSON.stringify({ ...fields(h2), version: -2 }), [hex(withVersion(h2, -2))]);
hof(JSON.stringify({ ...fields(h2), version: -2147483648 }), [hex(withVersion(h2, -2147483648))]);
hof(JSON.stringify(fields(h2, { version: -2147483649 })));
hof("not json");
hof("");
hof("{}");
hof("[]");
hof("null");
hof(hex(h1).slice(2));
write();
await sseVectors();

/**
 * feeds.ts SseStream's parse (the reader the header source and the broadcaster share) over chunk
 * sequences, through its `fetch` option: the events handed over (in order), and the last id after.
 * Written to host-go/testdata/headers/sse.json.
 */
async function sseVectors(): Promise<void> {
  const { SseStream } = await import("../../src/host/feeds.ts");
  const enc = (s: string) => new TextEncoder().encode(s);
  const cases: Array<{ name: string; chunks: string[]; lastId?: string; events: unknown[]; after: string | null }> = [];
  const run = async (name: string, chunks: Uint8Array[], lastId?: string, fail?: string) => {
    const events: unknown[] = [];
    let ended!: () => void;
    const done = new Promise<void>((r) => { ended = r; });
    let calls = 0;
    const s: InstanceType<typeof SseStream> = new SseStream("http://x/events", async (ev) => { events.push(ev); if (fail && ev.data === fail) throw new Error("no"); }, {
      lastId,
      fetch: (async () => {
        if (calls++) return new Promise(() => {});
        return new Response(new ReadableStream({ start(c) { for (const ch of chunks) c.enqueue(ch); c.close(); } }), { status: 200 });
      }) as typeof fetch,
      log: (l) => { if (l.startsWith("closed")) { void s.stop(); ended(); } },
    });
    s.start();
    await done;
    cases.push({ name, chunks: chunks.map(hex), ...(lastId !== undefined ? { lastId } : {}), events, after: s.lastId ?? null });
  };
  await run("one event", [enc("data: a\n\n")]);
  await run("fields", [enc("id: 1\nevent: status\ndata: x\ndata:y\ndata\n: comment\nretry: 5\nfoo\n\n")]);
  await run("CRLF and CR", [enc("data: a\r\n\r\ndata: b\r\rid: 7\r\n\r\n")]);
  await run("a CR at a chunk's end", [enc("data: a\r"), enc("\ndata: b\n\n")]);
  await run("split everywhere", [..."id: 9\nevent: message\ndata: {\"txid\": 1}\n\n".split("").map(enc)]);
  await run("id-only event", [enc("id: 5\n\ndata: z\n\n")]);
  await run("empty id", [enc("id: 3\ndata: q\n\nid\ndata: r\n\n")]);
  await run("unfinished event", [enc("data: a\n\ndata: b\n")]);
  await run("resumed", [enc("data: a\n\n")], "41");
  await run("utf-8 split across chunks", [Uint8Array.from([0x64, 0x61, 0x74, 0x61, 0x3a, 0x20, 0xe2, 0x82]), Uint8Array.from([0xac, 0x0a, 0x0a])]);
  await run("invalid utf-8", [Uint8Array.from([0x64, 0x61, 0x74, 0x61, 0x3a, 0x20, 0xff, 0xe2, 0x28, 0xf0, 0x9f, 0x0a, 0x0a])]);
  await run("a BOM first", [Uint8Array.from([0xef, 0xbb, 0xbf, ...enc("data: bom\n\n")])]);
  await run("a handler that throws", [enc("id: 1\ndata: ok\n\nid: 2\ndata: bad\n\nid: 3\ndata: after\n\n")], undefined, "bad");
  await run("leading space kept after the first", [enc("data:  two\nevent:status\n\n")]);
  writeFileSync(join(OUT, "sse.json"), JSON.stringify(cases, null, 1) + "\n");
  console.log(`host-go/testdata/headers/sse.json: ${cases.length} cases`);
}

function write(): void {
  const fieldCases: Array<{ json: string; result: unknown }> = [];
  for (const o of [fields(h1), fields(h1, { hash: display(sha256d(h1)), height: 1 }), fields(h1, { hash: "x", height: "one" }), {}, fields(h1, { merkleRoot: 5 }), fields(h1, { version: 2 ** 31 })]) {
    const r = headerOfFields(o);
    fieldCases.push({ json: JSON.stringify(o), result: r === undefined ? { none: true } : r instanceof Error ? { error: r.message } : { raw: hex(r) } });
  }
  const history: Array<{ url: string; result: string | null }> = [];
  for (const u of [
    "http://127.0.0.1:8080/chaintracks/v2/tip/stream", "https://arcade.example/chaintracks/v2/tip/stream/", "https://h.example/v2/tip/stream?x=1&y=2",
    "http://H.Example:80/a/tip/stream", "https://h.example:443/tip/stream", "http://h.example/tip/streams", "http://h.example/stream", "not a url", "/v2/tip/stream",
    "http://h.example/v2/tip/stream#frag",
  ]) history.push({ url: u, result: historyOf(u) ?? null });
  mkdirSync(OUT, { recursive: true });
  writeFileSync(join(OUT, "vectors.json"), JSON.stringify({ chain: chain.map(hex), headersOf: headersOfCases, fields: fieldCases, history }, null, 1) + "\n");
  console.log(`host-go/testdata/headers/vectors.json: headersOf ${headersOfCases.length}, fields ${fieldCases.length}, history ${history.length}`);
}

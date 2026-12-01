// GH6's routing and dispatch vectors (plan-go-host-g1-g2.md D "GH6"): the Node host's HTTP half — router.ts
// target, overlayTarget and dispatch — over host.db rows that cover every routing branch, for the Go `front`
// package to match. No instance is started: the Router's own calls into its instances are replaced, on the
// object, by recorders —
//   hydrate(handle)     → {wallet: Signer(master).wallet(handle), identity}  (what forward uses of a load)
//   carryIn(h, arrival) → a read answer whose JSON body names the handle, the request record (dag-cbor hex)
//                         and the base: the kernel's input, visible in the answer
//   syncRows(handle)    → the fixture's sync rows;  rootsOf(row) → the fixture's root holders
//   events.read(h, q)   → one event whose record is the query read
// — so every branch of dispatch and forward runs as built (CORS aside: the handler's). Run from the repo root:
//
//   node --experimental-strip-types --no-warnings --import ./host-go/fixtures/pin-random.ts host-go/fixtures/front-vectors.ts
//
// Writes host-go/testdata/front/routing.json (configs: rows, origin, root instance; per config the target and
// overlayTarget decisions over a corpus, and dispatch answers — each request's stream restarted, sessions
// cleared, unless a case is a sequence) and host-go/testdata/events/events.json (eventsPath/eventsQuery/placeOf
// over a corpus, an EventStreams script, sseMessage, the decoded record's DAG-JSON).
// Nothing under src/ is changed.

import { createHash } from "node:crypto";
import { readFileSync } from "node:fs";
import * as fs from "node:fs/promises";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { PrivateKey } from "@bsv/sdk";
import * as dagCbor from "@ipld/dag-cbor";
import { CID } from "multiformats/cid";
import { HostDb } from "../../src/host/instances.ts";
import { Router, type RouterRequest } from "../../src/host/router.ts";
import { Signer } from "../../src/host/signer.ts";
import { EventStreams, eventsPath, eventsQuery, idOf, placeOf, sseMessage, type Delivered } from "../../src/host/events.ts";
import type { EventsQuery } from "../../src/runtime/index-store.ts";

const HERE = fileURLToPath(new URL(".", import.meta.url));
const REPO = resolve(HERE, "../..");

const sdk = JSON.parse(readFileSync(join(REPO, "node_modules/@bsv/sdk/package.json"), "utf8")).version as string;
console.log(`@bsv/sdk ${sdk}`);
if (sdk !== "2.8.6") { console.error(`the vectors are made with @bsv/sdk 2.8.6, not ${sdk}`); process.exit(1); }
const seed = (globalThis as { __skeinSeed?: (s: string) => void }).__skeinSeed;
if (!seed) { console.error("run with --import ./host-go/fixtures/pin-random.ts"); process.exit(1); }

const hex = (b: Uint8Array) => Buffer.from(b).toString("hex");
const utf8 = (s: string) => new TextEncoder().encode(s);
const testKey = (label: string) => PrivateKey.fromHex(createHash("sha256").update(`gh6 test key: ${label}`).digest("hex"));
const master = testKey("master");
const signer = new Signer(master);
const client = testKey("client").toPublicKey().toString();
const owner = testKey("owner").toPublicKey().toString();
const TOK = `${"ab".repeat(32)}_0`;
const TOK2 = `${"cd".repeat(32)}_1`;
const T = "bafyreigh2akiscaildcqabsyg3dfr6chu3fgpregiymsck7e7aqa4s52zy";

// ------------------------------------------------------------------- the host.db rows and the configs

const ROWS: Array<{ handle: string; status: string; topics?: string[]; identity?: boolean }> = [
  { handle: "a", status: "enabled", topics: ["tm_demo", "ls_demo"] },
  { handle: "b", status: "enabled", topics: ["tm_b"] },
  { handle: "c", status: "enabled", topics: ["tm_dup", "tm_c"] },
  { handle: "d", status: "enabled", topics: ["tm_dup"] },
  { handle: "off", status: "disabled", topics: ["tm_off"] },
  { handle: "noid", status: "enabled", identity: false },
  { handle: "swap", status: "enabled", topics: ["tm_swap"] },
  { handle: TOK, status: "enabled" },
  { handle: TOK2, status: "disabled" },
];
const ROOTS: Record<string, string[]> = { a: [owner], b: [], c: [client, owner], swap: [owner], [TOK]: [owner] };
const SYNC: Record<string, string[]> = { a: ["/overlay/sync"], [TOK]: ["/overlay/sync"] };
const CONFIGS = [
  { name: "plain", origin: undefined as string | undefined, port: 8100, rootInstance: undefined as string | undefined, instanceOrigin: undefined as string | undefined },
  { name: "root a", origin: undefined, port: 8100, rootInstance: "a", instanceOrigin: undefined },
  { name: "own label swap", origin: "https://swap.example.com", port: 8100, rootInstance: "swap", instanceOrigin: "https://{handle}.example.com" },
  { name: "own label not root", origin: "http://b.example.com:{port}", port: 9000, rootInstance: "a", instanceOrigin: undefined },
  { name: "root off", origin: undefined, port: 8100, rootInstance: "off", instanceOrigin: undefined },
];

// ------------------------------------------------------------------- the corpora

const hosts = ["127.0.0.1:8100", "a.localhost:8100", "A.localhost", "off.localhost", "b.localhost:1", "x.localhost", "localhost:8100", "swap.example.com",
  "b.example.com:9000", "a", "a.", "-a.localhost", "noid.localhost", `${TOK}.localhost`, "c.d.e", "[::1]:8100", "", "swap.localhost"];
const paths = ["/", "/@a", "/@a/", "/@a/x/y?q=1", "/@a%2Fb/x", "/@off/x", `/@${TOK}/x`, `/@${TOK2}/x`, "/@A/x", "/x", "/@b/../@a/z", "/@%61/x", "/@a?x"];
const targetCorpus: Array<{ host: string; target: string }> = [];
for (const host of hosts) for (const target of paths) targetCorpus.push({ host, target });
targetCorpus.push({ host: "127.0.0.1:8100", target: "/@%E0/x" }, { host: "127.0.0.1:8100", target: "/@%zz/x" });

const ON = [undefined, ["a"], ["a", "b"], [TOK], ["c", "d"], [], ["off"], ["swap", "a"]];
const overlayCorpus: Array<{ path: string; headers: Record<string, string>; body?: string }> = [
  { path: "/submit", headers: {} },
  { path: "/submit", headers: { "x-topics": "tm_demo" } },
  { path: "/submit", headers: { "x-topics": " tm_demo , ls_demo ,, " } },
  { path: "/submit", headers: { "x-topics": '["tm_demo","ls_demo"]' } },
  { path: "/submit", headers: { "x-topics": '["tm_demo",5,null,"tm_b"]' } },
  { path: "/submit", headers: { "x-topics": "[not json" } },
  { path: "/submit", headers: { "x-topics": '{"a":1}' } },
  { path: "/submit", headers: { "x-topics": "  " } },
  { path: "/submit", headers: { "x-topics": "tm_dup" } },
  { path: "/submit", headers: { "x-topics": "tm_demo,tm_b" } },
  { path: "/submit", headers: { "x-topics": "tm_demo,tm_nobody" } },
  { path: "/submit", headers: { "x-topics": "tm_nobody,ls_nobody2" } },
  { path: "/submit", headers: { "x-topics": "tm_nobody" } },
  { path: "/submit", headers: { "x-topics": `tm_color_${TOK}` } },
  { path: "/submit", headers: { "x-topics": `ls_color_${TOK},tm_color_${TOK}` } },
  { path: "/submit", headers: { "x-topics": `tm_color_${TOK2}` } },
  { path: "/submit", headers: { "x-topics": "tm_color_a" } },
  { path: "/submit", headers: { "x-topics": `tm_color_${TOK},tm_demo` } },
  { path: "/submit", headers: { "x-topics": "tm_off" } },
  { path: "/submit", headers: { "x-topics": " tm_demo " } },
  { path: "/submit", headers: { "x-topics": "tm_swap" } },
  { path: "/submit", headers: { "x-topics": "tm_c,tm_dup" } },
  { path: "/overlay/syncFrame", headers: { "x-topics": "tm_demo" } },
  { path: "/overlay/syncFrame", headers: { "x-topics": `tm_color_${TOK}` } },
  { path: "/lookup", headers: {}, body: JSON.stringify({ service: "ls_demo", query: {} }) },
  { path: "/lookup", headers: {}, body: JSON.stringify({ service: "ls_demo", topic: "tm_b" }) },
  { path: "/lookup", headers: {}, body: JSON.stringify({ service: "ls_demo", query: { topic: "tm_demo" } }) },
  { path: "/lookup", headers: {}, body: JSON.stringify({ service: 5, topic: ["x"], query: "q" }) },
  { path: "/lookup", headers: {}, body: "not json" },
  { path: "/lookup", headers: {}, body: "null" },
  { path: "/lookup", headers: {}, body: "[1]" },
  { path: "/lookup", headers: {}, body: "\ufeff" + JSON.stringify({ service: "ls_demo" }) },
  { path: "/lookup", headers: { "x-topics": "tm_b" }, body: JSON.stringify({ service: `ls_color_${TOK}` }) },
  { path: "/lookup", headers: {}, body: JSON.stringify({ service: "ls_nobody" }) },
];

// dispatch: single requests (each with its own stream and no sessions), then sequences.
type Req = { method: string; host: string; target: string; headers?: Record<string, string>; body?: string; bodyHex?: string };
const auth = (yourNonce: string, extra: Record<string, string> = {}) => ({
  "x-bsv-auth-version": "0.1", "x-bsv-auth-identity-key": client, "x-bsv-auth-nonce": "bm9uY2U=", "x-bsv-auth-your-nonce": yourNonce,
  "x-bsv-auth-request-id": Buffer.alloc(32, 7).toString("base64"), "x-bsv-auth-signature": "3006020101020101", ...extra,
});
const H = "127.0.0.1:8100";
const singles: Req[] = [
  { method: "GET", host: H, target: "/.well-known/skein-host" },
  { method: "POST", host: "a.localhost:8100", target: "/.well-known/skein-host" },
  { method: "GET", host: "a.localhost:8100", target: "/.well-known/skein-host?x" },
  { method: "GET", host: H, target: "/skeins?key=" + owner },
  { method: "GET", host: H, target: "/skeins?key=" + client },
  { method: "GET", host: H, target: "/skeins?key=nope" },
  { method: "GET", host: H, target: "/skeins" },
  { method: "POST", host: H, target: "/skeins?key=" + owner },
  { method: "GET", host: "swap.example.com", target: "/skeins?key=" + owner },
  { method: "GET", host: "a.localhost:8100", target: "/skeins?key=" + owner },
  { method: "POST", host: H, target: "/arc/callback", body: "{}" },
  { method: "POST", host: "swap.example.com", target: "/arc/callback", body: "{}" },
  { method: "GET", host: H, target: "/@a/.well-known/skein" },
  { method: "GET", host: "a.localhost:8100", target: "/.well-known/skein" },
  { method: "GET", host: "noid.localhost:8100", target: "/.well-known/skein" },
  { method: "GET", host: H, target: `/@${TOK}/.well-known/skein` },
  { method: "GET", host: H, target: "/@b/.well-known/skein" },
  { method: "GET", host: H, target: "/.well-known/skein" },
  { method: "POST", host: H, target: "/@a/.well-known/skein" },
  { method: "GET", host: H, target: "/@a/next/.live/tm_demo" },
  { method: "GET", host: H, target: "/@a/next%20x/.live/a%2Fb" },
  { method: "GET", host: H, target: "/@a/events/" },
  { method: "GET", host: H, target: "/@a/events/next/ping?after=1.2." + T + "&limit=5&latest=1" },
  { method: "GET", host: H, target: "/@a/events/next%2Fping?limit=0" },
  { method: "GET", host: H, target: "/@a/events/next//x" },
  { method: "GET", host: H, target: "/@a/events/%zz" },
  { method: "GET", host: H, target: "/@a/events", headers: { accept: "text/event-stream" } },
  { method: "GET", host: "a.localhost:8100", target: "/events/next/?latest=0" },
  { method: "POST", host: H, target: "/@a/events/" },
  { method: "GET", host: H, target: "/@a/next/read/thing?x=%20y&z" },
  { method: "POST", host: H, target: "/@a/next/proven", headers: { "content-type": "application/json", "x-bsv-topic": "t", authorization: "Bearer q", accept: "*/*" }, body: '{"a":1}' },
  { method: "POST", host: "a.localhost:8100", target: "/next/proven", body: "n" },
  { method: "PUT", host: H, target: "/@a/a/../b/./c/%2e%2e/d" },
  { method: "GET", host: H, target: "/@a" },
  { method: "GET", host: H, target: "/@a?q=1" },
  { method: "GET", host: H, target: "/@off/x" },
  { method: "GET", host: H, target: "/@nobody/x" },
  { method: "GET", host: H, target: "/x" },
  { method: "GET", host: "x.localhost:8100", target: "/x" },
  { method: "POST", host: H, target: "/@a/overlay/sync", body: "beef" },
  { method: "POST", host: H, target: "/@a/overlay/sync/x", body: "beef" },
  { method: "POST", host: H, target: "/@a/.well-known/auth", body: JSON.stringify({ version: "0.1", messageType: "initialRequest", identityKey: client, initialNonce: Buffer.alloc(32, 1).toString("base64") }) },
  { method: "GET", host: H, target: "/@a/.well-known/auth" },
  { method: "POST", host: H, target: "/@a/.well-known/auth", body: "x" },
  { method: "POST", host: H, target: "/.well-known/auth", body: "{}" },
  { method: "POST", host: H, target: "/@a/next/user", headers: auth("bm9uY2U=") },
  { method: "POST", host: H, target: "/@a/next/user", headers: { ...auth("bm9uY2U="), "x-bsv-auth-signature": "zz" } },
  { method: "POST", host: H, target: "/@a/next/user", headers: { "x-bsv-auth-version": "0.1" } },
  { method: "POST", host: H, target: "/submit", headers: { "x-topics": "tm_demo" }, body: "beef" },
  { method: "POST", host: H, target: "/submit", headers: { "x-topics": "tm_dup" }, body: "beef" },
  { method: "POST", host: H, target: "/submit", headers: { "x-topics": `tm_color_${TOK}` }, body: "beef" },
  { method: "POST", host: H, target: "/submit", body: "beef" },
  { method: "POST", host: "b.localhost:8100", target: "/submit", headers: { "x-topics": "tm_demo" }, body: "beef" },
  { method: "POST", host: "b.localhost:8100", target: "/submit", body: "beef" },
  { method: "POST", host: H, target: "/@b/submit", headers: { "x-topics": "tm_demo" }, body: "beef" },
  { method: "POST", host: H, target: "/lookup", body: JSON.stringify({ service: "ls_demo" }) },
  { method: "POST", host: H, target: "/overlay/syncFrame", headers: { "x-topics": "tm_demo" }, bodyHex: "a0" },
  { method: "POST", host: H, target: "/@x/syncFrame", headers: { "x-topics": "tm_demo" } },
  { method: "GET", host: H, target: "/submit", headers: { "x-topics": "tm_demo" } },
  { method: "POST", host: H, target: "/submit?x=1", headers: { "x-topics": "tm_demo" } },
  { method: "GET", host: "swap.example.com", target: "/x" },
  { method: "GET", host: "b.example.com:9000", target: "/.well-known/skein" },
  { method: "GET", host: H, target: "/@%E0/x" },
  { method: "OPTIONS", host: H, target: "/@a/x" },
];
type Step = { req: Req; forget?: boolean; nonceFrom?: number };
const sequences: Array<{ name: string; steps: Step[] }> = [
  { name: "a handshake, a request on its session, a forgotten session", steps: [
    { req: { method: "POST", host: H, target: "/@a/.well-known/auth", body: JSON.stringify({ version: "0.1", messageType: "initialRequest", identityKey: client, initialNonce: Buffer.alloc(32, 2).toString("base64") }) } },
    { req: { method: "POST", host: H, target: "/@a/next/user", headers: { "content-type": "application/json", "x-bsv-x": "y" }, body: '{"hi":1}' }, nonceFrom: 0 },
    { req: { method: "GET", host: "a.localhost:8100", target: "/next/read/thing" }, nonceFrom: 0 },
    { req: { method: "POST", host: H, target: "/@a/next/user", body: "z" }, nonceFrom: 0, forget: true },
  ] },
  { name: "a session at one instance is not another's", steps: [
    { req: { method: "POST", host: H, target: "/@a/.well-known/auth", body: JSON.stringify({ version: "0.1", messageType: "initialRequest", identityKey: client, initialNonce: Buffer.alloc(32, 3).toString("base64") }) } },
    { req: { method: "POST", host: H, target: "/@b/x" }, nonceFrom: 0 },
    { req: { method: "POST", host: "c.localhost", target: "/x", headers: { "x-bsv-auth-identity-key": owner } }, nonceFrom: 0 },
  ] },
];

// ------------------------------------------------------------------- run

const home = await fs.mkdtemp(join(tmpdir(), "gh6-front-"));
const out: unknown[] = [];
for (const cfg of CONFIGS) {
  const db = new HostDb(join(home, `${cfg.name}.db`));
  for (const [i, r] of ROWS.entries()) {
    // fixed stamps, one second apart: list() orders by created_at, then handle
    db.add(r.handle, { store: "sqlite:<home>/none.sqlite", status: r.status as "enabled", ...(r.identity === false ? {} : { identity: signer.identity(r.handle) }), ...(r.topics ? { topics: JSON.stringify(r.topics) } : {}) }, new Date(Date.UTC(2026, 0, 1, 0, 0, i)));
  }
  const router = new Router({
    db, walletFor: (row) => signer.wallet(row.handle), port: cfg.port, ...(cfg.origin ? { origin: cfg.origin } : {}), ...(cfg.instanceOrigin ? { instanceOrigin: cfg.instanceOrigin } : {}),
    ...(cfg.rootInstance ? { rootInstance: cfg.rootInstance } : {}), providerKeyFor: (n) => signer.providerKey(n), ledgerMs: 3_600_000,
  });
  const r = router as unknown as Record<string, unknown> & { events: EventStreams; sessions: Router["sessions"] };
  r.hydrate = async (h: string) => ({ wallet: signer.wallet(h), identity: signer.identity(h), row: db.get(h) });
  r.carryIn = async (h: string, a: { request: unknown; base?: number }) => ({ kind: "read", fuel: 0, answer: { status: 200, type: "application/json", body: utf8(JSON.stringify({ handle: h, record: hex(dagCbor.encode(a.request)), base: a.base ?? 0 })) } });
  r.syncRows = (h: string) => new Set(SYNC[h] ?? []);
  r.rootsOf = async (row: { handle: string }) => ROOTS[row.handle] ?? [];
  r.events.read = async (_h: string, q: EventsQuery): Promise<Delivered[]> => [{ id: `1.0.${T}`, event: "next/ping", data: JSON.stringify({ name: q.name, prefix: q.prefix ?? false, after: q.after ? idOf(q.after) : null, limit: q.limit ?? 0, latest: q.latest ?? false }) }];

  const target = targetCorpus.map(({ host, target }) => {
    try {
      const t = router.target(new URL(`http://${host}${target}`));
      return { host, target, ...(t ? { handle: t.handle, route: t.route, base: t.base } : { none: true }) };
    } catch (e) { return { host, target, error: (e as Error).message }; }
  });
  const overlay: unknown[] = [];
  for (const on of ON) for (const c of overlayCorpus) {
    const req: RouterRequest = { method: "POST", url: `http://${H}${c.path}`, headers: c.headers, body: utf8(c.body ?? "") };
    const o = router.overlayTarget(c.path, req, on ? { handles: () => on } : undefined);
    overlay.push({ on: on ?? null, ...c, ...o });
  }
  const answerOf = (a: { status: number; headers: Record<string, string>; body: Uint8Array }) => ({ status: a.status, headers: a.headers, body: hex(a.body) });
  const run = async (q: Req, on?: string[]) => {
    try {
      const a = await router.dispatch({ method: q.method, url: `http://${q.host}${q.target}`, headers: q.headers ?? {}, body: q.bodyHex ? Buffer.from(q.bodyHex, "hex") : utf8(q.body ?? "") }, on ? { handles: () => on } : undefined);
      return answerOf(a);
    } catch (e) { return { error: (e as Error).message }; }
  };
  const dispatch: unknown[] = [];
  for (const on of [undefined, ["a"], ["b", "c"], ["swap"]]) for (const [i, q] of singles.entries()) {
    const s = `gh6 dispatch ${cfg.name} ${on?.join(",") ?? "-"} ${i}`;
    seed(s);
    router.sessions.forget();
    dispatch.push({ on: on ?? null, seed: s, req: q, answer: await run(q, on) });
  }
  const seqs: unknown[] = [];
  for (const sq of sequences) {
    const s = `gh6 sequence ${cfg.name} ${sq.name}`;
    seed(s);
    router.sessions.forget();
    const answers: Array<{ status?: number; body?: string }> = [];
    const steps: unknown[] = [];
    for (const st of sq.steps) {
      if (st.forget) router.sessions.forget();
      let req = st.req;
      if (st.nonceFrom !== undefined) {
        const prev = answers[st.nonceFrom]!;
        const sn = prev.status === 200 ? (JSON.parse(Buffer.from(prev.body!, "hex").toString()) as { initialNonce: string }).initialNonce : "bm9uY2U=";
        req = { ...req, headers: { ...auth(sn), ...(req.headers ?? {}) } };
      }
      const a = await run(req) as { status?: number; body?: string };
      answers.push(a);
      steps.push({ forget: !!st.forget, req, answer: a });
    }
    seqs.push({ name: sq.name, seed: s, steps });
  }
  out.push({ config: cfg, rows: db.list().map((x) => ({ ...x })), roots: ROOTS, sync: SYNC, master: master.toHex(), target, overlay, dispatch, sequences: seqs });
  await router.stop();
  db.close();
}
await fs.rm(home, { recursive: true, force: true });
await fs.mkdir(join(REPO, "host-go/testdata/front"), { recursive: true });
await fs.writeFile(join(REPO, "host-go/testdata/front/routing.json"), `${JSON.stringify(out, null, 1)}\n`);

// ------------------------------------------------------------------- events

const routes = ["/events", "/events/", "/events/amm/pools", "/events/amm/pool/", "/events/amm/a%2Fb", "/events/amm//x", "/events/amm/a%20b", "/events/a%00", "/events/%zz",
  "/eventsx", "/amm/pools", "/events/a/", "/events//", "/events/%C3%BC/x", "/events/a%2F", "/events/a%2F%2Fb"];
const queries = ["", "limit=5&latest=1", "limit=0", "limit=05", "limit=99999999999999999999", "latest=yes", "latest=0", "latest=1&latest=0", "after=nonsense",
  `after=1.1.${T}`, `after=7.0.${T}&limit=2`, "after=", "after=1.2.3.4", `after=01.002.${T}`, "after=1.1.QmPZ9gcCEpqKTo6aq61g2nXGUhM4iCL3ewB6LDXZCtioEB",
  "after=1.1.zdpuAyvkgEDQm9TenwGkd5eNaosSxjgEYd8QatfPetgB1CdEZ", "after=1.1.f01711220abcd", "after=1.1.k2jmtxw8rjh1z69c6not6rgm6rgcrdi0n3vmhm8g5ru8m3kj8tjpfi2y",
  "after=1.1.bafyreigh2akiscaildcqabsyg3dfr6chu3fgpregiymsck7e7aqa4s52z", "limit=1&limit=x"];
const lasts = [undefined, "", "  ", `  9.1.${T}  `, "bad"];
const eventsQ: unknown[] = [];
const qOut = (q: EventsQuery) => ({ name: q.name, prefix: q.prefix ?? false, after: q.after ? { s: q.after.s, i: q.after.i, thread: hex(q.after.thread.bytes) } : null, limit: q.limit ?? 0, latest: q.latest ?? false });
for (const route of routes) for (const qs of route === "/events/amm/pool/" ? queries : ["", "limit=2"]) for (const last of route === "/events/amm/pool/" ? lasts : [undefined]) {
  const p = eventsPath(route);
  const q = eventsQuery(route, new URLSearchParams(qs), last);
  eventsQ.push({ route, query: qs, last: last ?? null, path: p === undefined ? null : "problem" in p ? { problem: p.problem } : p, q: q === undefined ? null : "problem" in q ? { problem: q.problem } : qOut(q) });
}
const places = [`7.1.${T}`, `7.2.1.${T}`, "1.1.QmPZ9gcCEpqKTo6aq61g2nXGUhM4iCL3ewB6LDXZCtioEB", "1.1.zdpuAyvkgEDQm9TenwGkd5eNaosSxjgEYd8QatfPetgB1CdEZ", "1.1.f01711220abcd",
  "1.1.k2jmtxw8rjh1z69c6not6rgm6rgcrdi0n3vmhm8g5ru8m3kj8tjpfi2y", `0.0.${T}`, `9007199254740993.1.${T}`, "1.1.b", "1.1.bafy", `-1.0.${T}`];
const placeV = places.map((id) => { const p = placeOf(id); return { id, place: p ? { s: p.s, i: p.i, thread: hex(p.thread.bytes), id: idOf(p) } : null }; });

// An EventStreams script (events.test.ts:37-58, extended): subscribe during a read, live events, a duplicate, an
// intention, another app's name, a prefix and an exact stream, a forget, a drop.
const thread = CID.parse(T);
// a live record reaches emitted decoded from the kernel's notice (dag-cbor): so here too
const rec = (event: string, value: number, app = "amm") => dagCbor.decode(dagCbor.encode({ kind: "event", event, app, value })) as Record<string, unknown>;
const got: string[] = [];
const streams = new EventStreams({ open: () => ({ bytes: async () => dagCbor.encode(rec("amm/price/a", 0)), events: () => [{ name: "amm/price/a", place: { s: 4, i: 0, thread }, record: thread }], close: () => {} }) });
const p1 = streams.subscribe("x", { name: "amm/price/", prefix: true }, (d) => got.push(`1 ${sseMessage(d)}`), () => got.push("1 end"));
streams.emitted("x", rec("amm/price/a", 1), { s: 5, i: 0, thread });
streams.emitted("x", rec("amm/price/a", 0), { s: 4, i: 0, thread }); // what the read gives too
const forget1 = await p1;
const forget2 = await streams.subscribe("x", { name: "amm/volume/a", prefix: false }, (d) => got.push(`2 ${sseMessage(d)}`), () => got.push("2 end"));
streams.emitted("x", rec("amm/price/a", 2), { s: 6, i: 0, thread });
streams.emitted("x", rec("amm/price/a", 2), { s: 6, i: 0, thread });
streams.emitted("x", rec("amm/volume/a", 3), { s: 7, i: 0, thread });
streams.emitted("x", rec("subscribe", 4), { s: 7, i: 1, thread });
streams.emitted("x", rec("amm/price/b", 5, "other"), { s: 7, i: 2, thread });
streams.emitted("x", dagCbor.decode(dagCbor.encode({ kind: "event", event: "\ufeffamm/price/c", app: "amm", "\ufeffk": "\ufeffv" })) as Record<string, unknown>, { s: 8, i: 0, thread });
streams.emitted("y", rec("amm/price/a", 9), { s: 1, i: 0, thread });
forget2();
streams.emitted("x", rec("amm/volume/a", 10), { s: 9, i: 0, thread });
streams.drop("x");
streams.emitted("x", rec("amm/price/a", 11), { s: 10, i: 0, thread });
void forget1;
await fs.mkdir(join(REPO, "host-go/testdata/events"), { recursive: true });
await fs.writeFile(join(REPO, "host-go/testdata/events/events.json"), `${JSON.stringify({ queries: eventsQ, places: placeV, script: got, read: { cid: T, record: hex(dagCbor.encode(rec("amm/price/a", 0))), live: [[1, "amm/price/a", 5, 0], [0, "amm/price/a", 4, 0], [2, "amm/price/a", 6, 0], [2, "amm/price/a", 6, 0], [3, "amm/volume/a", 7, 0], [4, "subscribe", 7, 1], [5, "amm/price/b", 7, 2, "other"]] } }, null, 1)}\n`);
console.log(`host-go/testdata/front/routing.json: ${CONFIGS.length} configs × (${targetCorpus.length} targets, ${overlay_count()} overlay, ${singles.length * 4} dispatch, ${sequences.length} sequences) · host-go/testdata/events/events.json: ${eventsQ.length} queries, ${placeV.length} places, ${got.length} stream lines`);
function overlay_count() { return ON.length * overlayCorpus.length; }

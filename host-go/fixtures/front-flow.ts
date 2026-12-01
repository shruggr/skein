// GH6's end-to-end capture (the brief's "exact request/answer pairs"): the Node host — a Router over a real
// instance (the test app, programs/test/next-app, through the wasm kernel), in a child process of its own under
// the pinned random stream — driven over HTTP by the stock AuthFetch of @bsv/sdk 2.8.6 and plain requests: the
// host's reads, content-proven, refused and read rows, the hostname form, the BRC-104 handshake and signed
// replies, a forgotten session (the plain 401, AuthFetch shaking hands again by itself), a forged session, the
// event index as JSON and as a stream with a live event, CORS. Fixed keys, a fixed clock, the host's stream
// restarted (seeded) when the flow starts. The child records, per exchange, the request as it came (method,
// target, raw headers, body), what the handler wrote (writeHead's status and headers, the body or the stream's
// chunks), and each arrival the router carried into the instance with its outcome. Run from the repo root:
//
//   node --experimental-strip-types --no-warnings --import ./host-go/fixtures/pin-random.ts host-go/fixtures/front-flow.ts
//
// → host-go/testdata/front/flow.json. The Go test replays each request through front.Handler over a fake host
// whose Carry checks the arrival byte for byte and returns the recorded outcome. Nothing under src/ is changed.

import { spawn } from "node:child_process";
import { createHash } from "node:crypto";
import { readFileSync } from "node:fs";
import * as fs from "node:fs/promises";
import { createServer, request as httpRequest, type IncomingMessage, type ServerResponse } from "node:http";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { AuthFetch, PrivateKey } from "@bsv/sdk";
import * as dagCbor from "@ipld/dag-cbor";

const HERE = fileURLToPath(new URL(".", import.meta.url));
const REPO = resolve(HERE, "../..");
const PORT = Number(process.env.GH6_FLOW_PORT ?? 47861);
const hex = (b: Uint8Array) => Buffer.from(b).toString("hex");
const testKey = (label: string) => PrivateKey.fromHex(createHash("sha256").update(`gh6 test key: ${label}`).digest("hex"));
const seed = (globalThis as { __skeinSeed?: (s: string) => void }).__skeinSeed;
if (!seed) { console.error("run with --import ./host-go/fixtures/pin-random.ts"); process.exit(1); }

if (process.argv[2] === "host") {
  // ------------------------------------------------------------------- the host (child)
  const home = process.argv[3]!;
  const { HostDb } = await import("../../src/host/instances.ts");
  const { Router } = await import("../../src/host/router.ts");
  const { Signer } = await import("../../src/host/signer.ts");
  const { imageTree, NEXT_APP } = await import("../../src/host/testhost.ts");
  const { imageSource } = await import("../../src/host/boot.ts");
  const { headerMap } = await import("../../src/host/door.ts");
  const signer = new Signer(testKey("master"));
  const owner = testKey("owner").toPublicKey().toString();
  const db = new HostDb(join(home, "host.db"));
  const router = new Router({
    db, walletFor: (row) => signer.wallet(row.handle), home, idleMs: 0, ledgerMs: 3_600_000, port: PORT,
    sqliteStore: join(home, "store.sqlite"), providerKeyFor: (n) => signer.providerKey(n), now: () => [1764547200, 0],
  });
  const img = await imageTree(join(home, "img"), { apps: [NEXT_APP], appRoutes: [
    { kind: "request", path: "/ping", role: "user", handler: "next.main.handle" },
    { kind: "request", path: "/spend", role: "anyone", checks: ["next.main.pass"], recheck: "next.main.unspent", handler: "next.main.handle" },
  ] });
  db.add("a", { store: `sqlite:${join(home, "store.sqlite")}`, identity: signer.identity("a") });
  await router.bootRow("a", await imageSource(img), { owner });
  await router.start();
  type Carry = { handle: string; record: string; base: number; outcome: unknown };
  type Exchange = { method: string; target: string; rawHeaders: string[]; headers: Record<string, string>; body: string; status?: number; answerHeaders?: Record<string, string>; chunks: string[]; carries: Carry[] };
  let log: Exchange[] = [];
  let current: Exchange | undefined;
  const r = router as unknown as Record<string, (...a: unknown[]) => Promise<Record<string, unknown>>>;
  const carryIn = r.carryIn!.bind(router);
  r.carryIn = async (h: unknown, arrival: unknown, signal: unknown) => {
    const a = arrival as { request: unknown; base?: number };
    const o = await carryIn(h, arrival, signal);
    const enc = (x: unknown): string => (x instanceof Uint8Array ? hex(x) : "");
    const answer = (x: Record<string, unknown> | undefined) => x ? { status: x.status, type: x.type ?? "", headers: x.headers ?? null, body: hex(x.body as Uint8Array) } : null;
    const refusal = o.refusal as Record<string, unknown> | undefined;
    current?.carries.push({ handle: h as string, record: hex(dagCbor.encode(a.request)), base: a.base ?? 0, outcome: {
      kind: o.kind, fuel: o.fuel ?? 0, principal: o.principal ? enc(o.principal) : "",
      refusal: refusal ? { status: refusal.status, code: refusal.code ?? "", reason: refusal.reason ?? "", principal: refusal.principal ? enc(refusal.principal) : "", fuel: refusal.fuel ?? 0 } : null,
      answer: answer(o.answer as Record<string, unknown> | undefined),
      entry: o.entry ? hex((o.entry as { bytes: Uint8Array }).bytes) : "", state: o.state ?? "", thread: o.thread ? hex((o.thread as { bytes: Uint8Array }).bytes) : "",
    } });
    return o;
  };
  const handle = router.handler();
  const server = createServer((req: IncomingMessage, res: ServerResponse) => {
    const url = req.url ?? "/";
    if (url.startsWith("/__")) {
      const chunks: Buffer[] = [];
      req.on("data", (c: Buffer) => chunks.push(c));
      req.on("end", () => {
        if (url === "/__forget") router.sessions.forget();
        if (url.startsWith("/__seed?")) seed(decodeURIComponent(url.slice("/__seed?".length)));
        if (url === "/__log") { const out = JSON.stringify(log); log = []; res.end(out); return; }
        if (url === "/__settled") { void router.settled().then(() => res.end("ok")); return; }
        res.end("ok");
      });
      return;
    }
    const ex: Exchange = { method: req.method ?? "", target: url, rawHeaders: [...req.rawHeaders], headers: headerMap(req.headers), body: "", chunks: [], carries: [] };
    const stream = /text\/event-stream/.test(req.headers.accept ?? "");
    log.push(ex);
    if (!stream) current = ex;
    const body: Buffer[] = [];
    req.on("data", (c: Buffer) => body.push(c));
    req.on("end", () => { ex.body = hex(Buffer.concat(body)); });
    const writeHead = res.writeHead.bind(res) as (s: number, h?: Record<string, string>) => ServerResponse;
    (res as unknown as { writeHead: unknown }).writeHead = (s: number, h?: Record<string, string>) => { ex.status = s; ex.answerHeaders = { ...(h ?? {}) }; return writeHead(s, h); };
    const write = res.write.bind(res) as (c: unknown) => boolean;
    (res as unknown as { write: unknown }).write = (c: unknown) => { ex.chunks.push(hex(Buffer.from(c as string))); return write(c); };
    const end = res.end.bind(res) as (c?: unknown) => ServerResponse;
    (res as unknown as { end: unknown }).end = (c?: unknown) => { if (c !== undefined) ex.chunks.push(hex(Buffer.from(c as Uint8Array))); return end(c); };
    handle(req, res);
  });
  server.keepAliveTimeout = 65_000;
  await new Promise<void>((ok) => server.listen(PORT, "127.0.0.1", () => ok()));
  console.log("ready");
  process.stdin.resume();
  process.stdin.on("end", async () => { server.closeAllConnections(); server.close(); await router.stop(); db.close(); process.exit(0); });
} else {
  // ------------------------------------------------------------------- the driver (parent)
  const sdk = JSON.parse(readFileSync(join(REPO, "node_modules/@bsv/sdk/package.json"), "utf8")).version as string;
  console.log(`@bsv/sdk ${sdk}`);
  if (sdk !== "2.8.6") { console.error(`the vectors are made with @bsv/sdk 2.8.6, not ${sdk}`); process.exit(1); }
  const { prefixedFetch } = await import("../../src/session-base.ts");
  const { ephemeralWallet } = await import("../../src/wallet.ts");
  const home = await fs.mkdtemp(join(tmpdir(), "gh6-flow-"));
  const child = spawn(process.execPath, ["--experimental-strip-types", "--no-warnings", "--import", "./host-go/fixtures/pin-random.ts", join(HERE, "front-flow.ts"), "host", home], { cwd: REPO, stdio: ["pipe", "pipe", "inherit"], env: { ...process.env, SKEIN_TEST_SEED: "gh6 flow host" } });
  await new Promise<void>((ok, fail) => { child.stdout!.on("data", (d: Buffer) => { if (d.toString().includes("ready")) ok(); }); child.once("exit", (c) => fail(new Error(`host exited ${c}`))); });
  const base = `http://127.0.0.1:${PORT}`;
  const admin = async (p: string) => (await fetch(`${base}${p}`, { method: "POST" })).text();
  const steps: Array<{ step: string; exchanges: unknown }> = [];
  const step = async (name: string, f: () => Promise<unknown>) => {
    await f();
    await admin("/__settled");
    steps.push({ step: name, exchanges: JSON.parse(await (await fetch(`${base}/__log`)).text()) });
  };
  const raw = (method: string, path: string, headers: Record<string, string>, body = ""): Promise<number> => new Promise((ok) => {
    const q = httpRequest({ host: "127.0.0.1", port: PORT, method, path, headers: { ...headers, "content-length": String(Buffer.byteLength(body)) } }, (res) => { res.resume(); res.on("end", () => ok(res.statusCode ?? 0)); });
    q.end(body);
  });
  const client = testKey("client");
  const af = new AuthFetch(ephemeralWallet(client), undefined, undefined, undefined, {}, prefixedFetch(`${base}/@a`));
  const owner = testKey("owner").toPublicKey().toString();
  const json = { "content-type": "application/json" };

  seed("gh6 flow client");
  await admin(`/__seed?${encodeURIComponent("gh6 flow host 1")}`);
  await step("skein-host", () => fetch(`${base}/.well-known/skein-host`));
  await step("the card at /@a", () => fetch(`${base}/@a/.well-known/skein`));
  await step("the card at a.localhost", () => raw("GET", "/.well-known/skein", { host: `a.localhost:${PORT}` }));
  await step("skeins of the owner", () => fetch(`${base}/skeins?key=${owner}`));
  await step("content-proven, passes", () => fetch(`${base}/@a/next/proven`, { method: "POST", body: "y" }));
  await step("content-proven, refused", () => fetch(`${base}/@a/next/refused`, { method: "POST", body: "x" }));
  await step("a read row", () => fetch(`${base}/@a/next/read/thing?x=1`));
  await step("no row", () => fetch(`${base}/@a/nope`));
  await step("no instance", () => fetch(`${base}/@b/x`));
  await step("the hostname form", () => raw("POST", "/next/proven", { host: `a.localhost:${PORT}` }, "n"));
  await step("unsigned at a user row", () => fetch(`${base}/@a/next/user`, { method: "POST", body: "z" }));
  await step("AuthFetch: the handshake and a request", () => af.fetch(`${base}/@a/next/user`, { method: "POST", headers: json, body: JSON.stringify({ hi: 1 }) }));
  await step("AuthFetch: a second request on the session", () => af.fetch(`${base}/@a/next/user`, { method: "POST", headers: json, body: JSON.stringify({ hi: 2 }) }));
  await step("AuthFetch: a ping (emits next/ping)", () => af.fetch(`${base}/@a/ping`, { method: "POST", headers: json, body: "{}" }));
  await admin("/__forget");
  await step("AuthFetch after the host forgot the session: 401, the handshake again, the request", () => af.fetch(`${base}/@a/next/user`, { method: "POST", headers: json, body: JSON.stringify({ hi: 3 }) }));
  await step("a forged session", () => fetch(`${base}/@a/next/user`, { method: "POST", headers: { "x-bsv-auth-version": "0.1", "x-bsv-auth-identity-key": client.toPublicKey().toString(), "x-bsv-auth-nonce": "bm9uY2U=", "x-bsv-auth-your-nonce": "bm9uY2U=", "x-bsv-auth-request-id": Buffer.alloc(32).toString("base64"), "x-bsv-auth-signature": "3006020101020101" }, body: "" }));
  await step("the event index", () => fetch(`${base}/@a/events/`));
  await step("the event index, latest", () => fetch(`${base}/@a/events/next/?latest=1`));
  await step("CORS preflight", () => fetch(`${base}/@a/x`, { method: "OPTIONS" }));
  await step("the handshake path, GET", () => fetch(`${base}/@a/.well-known/auth`));
  await step("a recheck at COMMIT", async () => { await fetch(`${base}/@a/spend`, { method: "POST", body: "1" }); await fetch(`${base}/@a/spend`, { method: "POST", body: "2" }); });
  await step("an event stream: the read, then a live event", async () => {
    const had = ((await (await fetch(`${base}/@a/events/next/`)).json()) as unknown[]).length;
    const ac = new AbortController();
    const r = await fetch(`${base}/@a/events/next/`, { headers: { accept: "text/event-stream" }, signal: ac.signal });
    const reader = r.body!.getReader();
    let text = "";
    const want = async (n: number) => { while ((text.match(/\n\n/g) ?? []).length < n) { const { value } = await reader.read(); text += new TextDecoder().decode(value); } };
    await want(had);
    await af.fetch(`${base}/@a/ping`, { method: "POST", headers: json, body: "{}" });
    await want(had + 1);
    ac.abort();
  });
  child.stdin!.end();
  await new Promise((r) => child.once("exit", r));
  await fs.rm(home, { recursive: true, force: true });
  const master = testKey("master").toHex();
  await fs.writeFile(join(REPO, "host-go/testdata/front/flow.json"), `${JSON.stringify({ port: PORT, master, owner, hostSeed: "gh6 flow host 1", steps }, null, 1)}\n`);
  const n = steps.reduce((a, s) => a + (s.exchanges as unknown[]).length, 0);
  console.log(`host-go/testdata/front/flow.json: ${steps.length} steps, ${n} exchanges`);
}

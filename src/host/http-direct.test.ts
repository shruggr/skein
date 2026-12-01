// HTTP over a direct connection between nodes (libp2p /http/1.1; David 2026-11-14, 2026-11-30: "the only
// difference from ordinary HTTP is the interface the host listens on"): the SAME request through the HTTP
// listener and through a direct connection gives the same routing decision, the same refusal codes and the
// same answer — reads, `/@<handle>` (its base), a content-proven request and a check's refusal, an unsigned
// request at a user row, the host's own read (/.well-known/skein), a BRC-104 request by the stock AuthFetch
// with its /.well-known/auth handshake and a forgotten session's 401, the bare-host topic routing (X-Topics).
// Then the interface's own rule (the planner's ruling on Q3, 2026-11-30): a node reaches only the instances it
// carries — an `off` instance is not reachable on a shared (one-key) node; a node carrying one instance answers
// as it by default.

import { test } from "node:test";
import assert from "node:assert/strict";
import { join } from "node:path";
import { AuthFetch, PrivateKey } from "@bsv/sdk";
import * as dagCbor from "@ipld/dag-cbor";
import { prefixedFetch } from "../session-base.ts";
import { ephemeralWallet } from "../wallet.ts";
import { peerHost } from "./p2p.ts";
import { imageTree, NEXT_APP, testHost } from "./testhost.ts";

const ROWS = [
  { kind: "request", path: "/ping", role: "user", handler: "next.main.handle" },
  // A public submit row at the image's root, as an overlay image names one (reached at the bare host by X-Topics).
  { kind: "request", path: "/submit", role: "anyone", checks: ["next.main.pass"], handler: "next.main.handle" },
];

type Host = Awaited<ReturnType<typeof testHost>>;

/** An instance with the test app and the root rows. */
async function withApp(h: Host, handle: string) {
  const img = await imageTree(join(h.home, `img-${handle}`), { apps: [NEXT_APP], appRoutes: ROWS });
  return await h.instance(handle, img);
}

/** What an answer says, for comparing: status, content-type, body (dag-cbor / JSON decoded). */
async function said(r: { status: number; headers: { get(k: string): string | null }; arrayBuffer(): Promise<ArrayBuffer> }) {
  const type = r.headers.get("content-type") ?? "";
  const b = new Uint8Array(await r.arrayBuffer());
  let body: unknown = Buffer.from(b).toString("hex");
  if (/cbor/.test(type)) body = dagCbor.decode(b);
  else if (/json/.test(type)) body = JSON.parse(new TextDecoder().decode(b));
  return { status: r.status, type, body };
}

/** Two hosts: h1 serving (its instances on libp2p nodes as `mode` says), h2 asking from its instance `b`'s node. */
async function pair(t: { after(f: () => unknown): void }, mode: true | "one-key") {
  const h1 = await testHost(t, { libp2p: mode });
  const h2 = await testHost(t, { libp2p: true });
  await h2.instance("b");
  await h2.router.start();
  await h2.router.p2p!.declare("b", { topics: [] });
  return { h1, h2 };
}

test("the same request through the HTTP listener and a direct connection: the same routing, refusals and answers (master-key: the instance's own node)", { timeout: 180_000 }, async (t) => {
  const { h1, h2 } = await pair(t, true);
  await withApp(h1, "a");
  h1.db.setTopics("a", ["tm_a"]);
  await h1.router.start();
  await h1.router.p2p!.declare("a", { topics: [] });
  const peerA = h1.router.p2p!.peerId("a");
  await h2.router.p2p!.connect("b", peerA, h1.router.p2p!.addrs("a"));
  const direct = (path: string, init: Record<string, unknown> = {}) => h2.router.p2p!.fetch("b", peerA, path, init);
  const listener = (path: string, init: RequestInit = {}) => fetch(`${h1.base}${path}`, init);

  const same: Array<[string, string, RequestInit?]> = [
    ["a read by /@a (its base)", "/@a/next/read/thing"],
    ["a read with a query", "/@a/next/read/thing?x=1&y=two"],
    ["a check's own refusal (418 ERR_NO), nothing written", "/@a/next/refused", { method: "POST", body: "x" }],
    ["an unsigned request at a user row (401)", "/@a/next/user", { method: "POST", body: "z" }],
    ["the host's own read", "/@a/.well-known/skein"],
    ["a malformed handshake", "/@a/.well-known/auth", { method: "POST", body: "{" }],
    ["the handshake path by GET (405)", "/@a/.well-known/auth"],
    ["a malformed BRC-104 header set (400 ERR_AUTH_MALFORMED)", "/@a/next/user", { method: "POST", headers: { "x-bsv-auth-version": "0.1" }, body: "" }],
    ["a session the host never held (401)", "/@a/next/user", { method: "POST", headers: { "x-bsv-auth-version": "0.1", "x-bsv-auth-identity-key": PrivateKey.fromRandom().toPublicKey().toString(), "x-bsv-auth-nonce": "bm9uY2U=", "x-bsv-auth-your-nonce": "bm9uY2U=", "x-bsv-auth-request-id": Buffer.alloc(32).toString("base64"), "x-bsv-auth-signature": "3006020101020101" }, body: "" }],
  ];
  const n0 = await h1.entries("a");
  for (const [what, path, init] of same) {
    const viaListener = await said(await listener(path, init));
    const viaDirect = await said(await direct(path, init as Record<string, unknown>));
    assert.deepEqual(viaDirect, viaListener, `${what}: the same answer both ways`);
  }
  assert.equal(await h1.entries("a"), n0, "none of these wrote anything, either way");
  // Content-proven: committed both ways (an entry each), the same row and the same record path.
  const k = (await h1.router.hydrate("a")).kernel;
  const last = async () => {
    const e = await k.store.get((await k.store.log.tip())!) as unknown as { request: unknown; door: { base?: number; row: { path: string } } };
    const { body: _body, ...payload } = (await k.store.get(e.request as never) as unknown as { payload: { path: string; query: string; body: Uint8Array } }).payload;
    return { row: e.door.row.path, base: e.door.base, payload };
  };
  assert.equal((await listener("/@a/next/proven", { method: "POST", body: "one" })).status, 200);
  const l1 = await last();
  assert.equal((await direct("/@a/next/proven", { method: "POST", body: "two" })).status, 200);
  const d1 = await last();
  assert.deepEqual(d1, l1, "the same row, base, and record (path as sent, query, the signed-set headers), the bodies aside");
  assert.equal(d1.base, 3, "the bytes of /@a");
  assert.equal(await h1.entries("a"), n0 + 2);
  // The bare-host topic routing: POST /submit with X-Topics reaches a, both ways.
  const sub = { method: "POST", headers: { "x-topics": "tm_a" }, body: "s" };
  const sl = await listener("/submit", sub);
  const sd = await direct("/submit", { ...sub, body: "t" });
  assert.deepEqual([sd.status, sl.status], [200, 200], "the topic's instance, both ways");
  assert.equal(await h1.entries("a"), n0 + 4);

  // BRC-104 by the stock AuthFetch, both ways, at /@a (the handshake at /@a/.well-known/auth): the same caller, scheme and session.
  const brc = async (base: string, through: typeof fetch) => {
    const key = PrivateKey.fromRandom();
    let handshakes = 0;
    const f = prefixedFetch(`${base}/@a`, (input, init) => { if (String(input instanceof Request ? input.url : input).endsWith("/.well-known/auth")) handshakes++; return through(input, init); });
    const af = new AuthFetch(ephemeralWallet(key), undefined, undefined, undefined, {}, f);
    const r = await af.fetch(`${base}/@a/next/user`, { method: "POST", headers: { "content-type": "application/json" }, body: JSON.stringify({ hi: 1 }) });
    const v = dagCbor.decode(new Uint8Array(await r.arrayBuffer())) as { path: string; caller: Uint8Array };
    const scheme = (await k.store.get((await k.store.log.tip())!) as unknown as { door: { scheme: string } }).door.scheme;
    // The host forgets the session (a restart): a 401 before the kernel, and AuthFetch shakes hands again by itself.
    h1.router.sessions.forget("a");
    const r2 = await af.fetch(`${base}/@a/next/user`, { method: "POST", headers: { "content-type": "application/json" }, body: JSON.stringify({ hi: 2 }) });
    return { status: r.status, path: v.path, callerIsKey: Buffer.from(v.caller).toString("hex") === key.toPublicKey().toString(), scheme, again: r2.status, handshakes };
  };
  const viaPeer = ((input: string | URL | Request, init?: RequestInit) => direct(String(input instanceof Request ? input.url : input).replace(/^http:\/\/[^/]+/, ""), init as Record<string, unknown>)) as unknown as typeof fetch;
  const bl = await brc(h1.base, (i, n) => globalThis.fetch(i, n));
  const bd = await brc(`http://${peerHost(peerA)}`, viaPeer);
  assert.deepEqual(bd, bl, "BRC-104: the same answers, the handshake and the re-handshake over the direct connection");
  assert.deepEqual(bl, { status: 200, path: "/next/user", callerIsKey: true, scheme: "brc104", again: 200, handshakes: 2 });

  // The node carries a alone: it answers as a by default (its own web address), as `a.<host>` does at the listener.
  const byDefault = await said(await direct("/next/read/thing"));
  const byName = await said(await h1.router.dispatch({ method: "GET", url: `http://a.localhost:${new URL(h1.base).port}/next/read/thing`, headers: {}, body: new Uint8Array() }).then((r) => ({ status: r.status, headers: { get: (x: string) => r.headers[x] ?? null }, arrayBuffer: async () => r.body.buffer.slice(r.body.byteOffset, r.body.byteOffset + r.body.byteLength) as ArrayBuffer })));
  assert.deepEqual(byDefault, byName, "the node's one instance by default = the instance's hostname");
  // The BRC-104 origin of the node itself (no /@a): the handshake at the node's /.well-known/auth is a's.
  const key = PrivateKey.fromRandom();
  const af = new AuthFetch(ephemeralWallet(key), undefined, undefined, undefined, {}, viaPeer);
  const r = await af.fetch(`http://${peerHost(peerA)}/next/user`, { method: "POST", headers: { "content-type": "application/json" }, body: "{}" });
  assert.equal(r.status, 200);
});

test("one-key: a shared node reaches only the instances it carries — `/@<h>` and X-Topics among them; an `off` instance not reachable over a direct connection (it is over the HTTP listener); no default with several", { timeout: 180_000 }, async (t) => {
  const { h1, h2 } = await pair(t, "one-key");
  for (const x of ["a", "c", "q"]) await withApp(h1, x);
  h1.db.setTopics("a", ["tm_a"]);
  h1.db.setTopics("c", ["tm_c"]);
  h1.db.setTopics("q", ["tm_q"]);
  h1.db.add("a", { libp2p: "on" });
  h1.db.add("c", { libp2p: "on" });
  h1.db.add("q", { libp2p: "off" });
  await h1.router.start();
  for (const x of ["a", "c", "q"]) await h1.router.hydrate(x);
  await h1.router.settled();
  const p = h1.router.p2p!;
  assert.deepEqual(p.handlesOn("a").sort(), ["a", "c"], "a and c share the host node; q (off) is not on it");
  assert.equal(p.peerId("a"), p.peerId("c"), "one peer ID");
  await h2.router.p2p!.connect("b", p.peerId("a"), p.addrs("a"));
  const direct = (path: string, init: Record<string, unknown> = {}) => h2.router.p2p!.fetch("b", p.peerId("a"), path, init);
  const listener = (path: string, init: RequestInit = {}) => fetch(`${h1.base}${path}`, init);

  for (const x of ["a", "c"]) assert.deepEqual(await said(await direct(`/@${x}/next/read/x`)), await said(await listener(`/@${x}/next/read/x`)), `/@${x}: the same both ways`);
  // X-Topics among the node's instances, as at the listener.
  const n0 = await h1.entries("c");
  assert.equal((await direct("/submit", { method: "POST", headers: { "x-topics": "tm_c" }, body: "1" })).status, 200);
  assert.equal(await h1.entries("c"), n0 + 1, "tm_c → c");
  // q is `off`: not on this node. By name: 404, not the listener's answer.
  const offDirect = await said(await direct("/@q/next/read/x"));
  assert.deepEqual(offDirect, { status: 404, type: "application/json", body: { status: "error", code: "ERR_NOT_FOUND", description: "no instance q on this node" } });
  assert.equal((await listener("/@q/next/read/x")).status, 200, "the HTTP listener serves q (the setting is about libp2p only)");
  // By its topic: q is no candidate on this node; the name maps to nothing here and the node carries two: the bare host's 404.
  const nq = await h1.entries("q");
  const byTopic = await said(await direct("/submit", { method: "POST", headers: { "x-topics": "tm_q" }, body: "2" }));
  assert.equal(byTopic.status, 404);
  assert.equal(await h1.entries("q"), nq, "nothing reached q");
  // No instance named, two on the node, no root instance: no default — the same 404 as the listener's bare host.
  assert.deepEqual(await said(await direct("/next/read/x")), await said(await listener("/next/read/x")), "no default with several: the bare host's answer");
});

// A request the host cannot parse is answered, never fatal (build-badreq, 2026-12-01; build-GH6 F1): raw requests
// on a loopback socket to the router's HTTP listener — a Host that makes no URL, a `/@` segment that is no URI
// component — with and without `Accept: text/event-stream`, and to the host page's server (roster.ts) with a
// target that makes no URL. Each is answered; nothing reaches the process as an uncaught exception or an
// unhandled rejection (the probe below, in this file only); the next ordinary request is served.
// The answers are the ones the listener's ordinary path gives (dispatch rejects → 500 ERR_INTERNAL with the
// error's text, + CORS), which is also what the Go host's handler (host-go/front/http.go) answers.

import { test } from "node:test";
import assert from "node:assert/strict";
import * as net from "node:net";
import type { AddressInfo } from "node:net";
import { serveRoster } from "./roster.ts";
import { testHost } from "./testhost.ts";

// ---- the probe: anything unhandled anywhere in this file's process (a listener here only; the host adds none)
const unhandled: string[] = [];
const onRejection = (e: unknown) => { unhandled.push(`unhandledRejection: ${(e as Error)?.stack ?? String(e)}`); };
const onException = (e: unknown) => { unhandled.push(`uncaughtException: ${(e as Error)?.stack ?? String(e)}`); };
process.on("unhandledRejection", onRejection);
process.on("uncaughtException", onException);
const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms));

/** One raw request on a fresh loopback socket: everything the server wrote until it closed or `ms` passed. */
function raw(port: number, bytes: string, ms = 3_000, whole?: (got: string) => boolean): Promise<string> {
  return new Promise((resolve, reject) => {
    const c = net.createConnection({ port, host: "127.0.0.1" });
    let got = "";
    const done = () => { clearTimeout(t); c.destroy(); resolve(got); };
    const t = setTimeout(done, ms);
    c.setEncoding("latin1");
    c.on("data", (d: string) => {
      got += d;
      if (whole) { if (whole(got)) done(); return; }
      // A whole answer — by its content-length, or chunked to its last chunk: done (the server keeps the connection alive).
      const head = got.indexOf("\r\n\r\n");
      if (head < 0) return;
      const len = /\r\ncontent-length: (\d+)/i.exec(got.slice(0, head));
      if (len ? got.length >= head + 4 + Number(len[1]) : /\r\ntransfer-encoding: chunked/i.test(got.slice(0, head)) && got.endsWith("\r\n0\r\n\r\n")) done();
    });
    c.on("end", done);
    c.on("error", (e) => { clearTimeout(t); reject(e); });
    c.write(bytes, "latin1");
  });
}
/** An answer's status, headers (lower-case names) and body. */
function parse(a: string) {
  const head = a.indexOf("\r\n\r\n");
  const lines = a.slice(0, head).split("\r\n");
  const headers: Record<string, string> = {};
  for (const l of lines.slice(1)) { const i = l.indexOf(":"); headers[l.slice(0, i).toLowerCase()] = l.slice(i + 1).trim(); }
  let body = a.slice(head + 4);
  if (/chunked/i.test(headers["transfer-encoding"] ?? "")) {
    let out = "", rest = body;
    for (;;) { const i = rest.indexOf("\r\n"); const n = parseInt(rest.slice(0, i), 16); if (!n) break; out += rest.slice(i + 2, i + 2 + n); rest = rest.slice(i + 2 + n + 2); }
    body = out;
  }
  return { status: Number(lines[0]!.split(" ")[1]), headers, body };
}
const CORS = { "access-control-allow-origin": "*", "access-control-allow-headers": "*", "access-control-allow-methods": "*", "access-control-expose-headers": "*" };
const SSE = "accept: text/event-stream\r\n";

test("the HTTP listener: a request whose Host or /@ segment makes no URL is answered, the process lives, the next request is served", { timeout: 120_000 }, async (t) => {
  const h = await testHost(t);
  await h.instance("a");
  const port = h.router.port;
  const ok = async (what: string) => {
    const r = parse(await raw(port, "GET /@a/.well-known/skein HTTP/1.1\r\nhost: 127.0.0.1\r\n\r\n", 30_000));
    assert.equal(r.status, 200, `${what}: the next ordinary request is served`);
  };
  await ok("before");
  const cases: Array<{ what: string; req: string; status: number; code: string; description: string }> = [
    // build-GH6 F1, the reproduction: the process ended (TypeError: Invalid URL, exit 1).
    { what: "event stream, Host 'a b'", req: `GET /x HTTP/1.1\r\nHost: a b\r\n${SSE}\r\n`, status: 500, code: "ERR_INTERNAL", description: "Invalid URL" },
    { what: "event stream at /@a/events, Host 'a b'", req: `GET /@a/events/ HTTP/1.1\r\nHost: a b\r\n${SSE}\r\n`, status: 500, code: "ERR_INTERNAL", description: "Invalid URL" },
    { what: "event stream, Host 'a%zz'", req: `GET /@a/events/ HTTP/1.1\r\nHost: a%zz\r\n${SSE}\r\n`, status: 500, code: "ERR_INTERNAL", description: "Invalid URL" },
    { what: "event stream, Host with a port out of range", req: `GET /@a/events/ HTTP/1.1\r\nHost: x:99999\r\n${SSE}\r\n`, status: 500, code: "ERR_INTERNAL", description: "Invalid URL" },
    // The same class, router.ts target: decodeURIComponent of the /@ segment threw inside the listener.
    { what: "event stream at /@%zz/events", req: `GET /@%zz/events/ HTTP/1.1\r\nHost: x\r\n${SSE}\r\n`, status: 500, code: "ERR_INTERNAL", description: "URI malformed" },
    // With a body (content-length): read, then answered on a connection that stays usable.
    { what: "event stream, Host 'a b', a body", req: `GET /x HTTP/1.1\r\nHost: a b\r\n${SSE}content-length: 3\r\n\r\nabc`, status: 500, code: "ERR_INTERNAL", description: "Invalid URL" },
    // The ordinary path, unchanged: it answered these before (dispatch rejects; the listener's catch writes 500).
    { what: "no event stream, Host 'a b'", req: "GET /x HTTP/1.1\r\nHost: a b\r\n\r\n", status: 500, code: "ERR_INTERNAL", description: "Invalid URL" },
    { what: "no event stream, /@%zz/events", req: "GET /@%zz/events/ HTTP/1.1\r\nHost: x\r\n\r\n", status: 500, code: "ERR_INTERNAL", description: "URI malformed" },
  ];
  for (const c of cases) {
    const t0 = Date.now();
    const from = unhandled.length;
    const r = parse(await raw(port, c.req));
    console.log(`  ${c.what} → ${r.status} ${r.body}`);
    assert.equal(r.status, c.status, `${c.what}: status`);
    for (const [k, v] of Object.entries(CORS)) assert.equal(r.headers[k], v, `${c.what}: ${k}`);
    assert.equal(r.headers["content-type"], "application/json", `${c.what}: content-type`);
    assert.deepEqual(JSON.parse(r.body), { status: "error", code: c.code, description: c.description }, `${c.what}: body`);
    await sleep(100);
    assert.deepEqual(unhandled.slice(from), [], `${c.what}: nothing unhandled`);
    await ok(`after ${c.what}`);
    console.log(`    (${Date.now() - t0} ms)`);
  }
  // Two on one kept-alive connection: the second is served after the first's error answer.
  const two = await raw(port, `GET /x HTTP/1.1\r\nHost: a b\r\n${SSE}\r\nGET /@a/.well-known/skein HTTP/1.1\r\nhost: 127.0.0.1\r\nconnection: close\r\n\r\n`, 30_000, () => false);
  assert.match(two, /^HTTP\/1\.1 500 [^]*HTTP\/1\.1 200 /, "a kept-alive connection: the error answer, then the next request's 200");
  // An event stream that does parse is still a stream.
  const s = await raw(port, `GET /@a/events/ HTTP/1.1\r\nhost: 127.0.0.1\r\n${SSE}\r\n`, 1_500);
  assert.match(s, /^HTTP\/1\.1 200 [^]*content-type: text\/event-stream/i, "a good event stream still streams");
  assert.deepEqual(unhandled, [], "nothing unhandled");
});

test("the host page's server (roster.ts): a target that makes no URL is answered 400, the process lives, the next request is served", async (t) => {
  const server = await serveRoster(0, async () => [], "127.0.0.1", async () => "<p>page</p>");
  t.after(() => new Promise<void>((r) => server.close(() => r())));
  const port = (server.address() as AddressInfo).port;
  const from = unhandled.length;
  // `//<host>/…` is a scheme-relative URL: its host is parsed, and `a%zz` is none.
  for (const target of ["//a%zz/", "//[/roster.json", "//x:99999/"]) {
    const r = parse(await raw(port, `GET ${target} HTTP/1.1\r\nHost: 127.0.0.1\r\n\r\n`));
    console.log(`  roster GET ${target} → ${r.status} ${JSON.stringify(r.body)}`);
    assert.equal(r.status, 400, `${target}: status`);
    assert.equal(r.headers["content-type"], "text/plain", `${target}: content-type`);
    assert.equal(r.headers["access-control-allow-origin"], "*", `${target}: CORS`);
    assert.equal(r.body, "Invalid URL\n", `${target}: body`);
  }
  await sleep(100);
  assert.deepEqual(unhandled.slice(from), [], "nothing unhandled");
  const r = parse(await raw(port, "GET /roster.json HTTP/1.1\r\nHost: 127.0.0.1\r\n\r\n"));
  assert.equal(r.status, 200, "the next request is served");
  assert.equal(r.body, "[]");
});

test("nothing unhandled in this file", async () => {
  await sleep(300);
  assert.deepEqual(unhandled, [], "nothing unhandled");
  process.off("unhandledRejection", onRejection);
  process.off("uncaughtException", onException);
});

// GH6's URL and header vectors (plan-go-host-g1-g2.md D "GH6"): what the Node host's HTTP handler makes of a
// request line and its headers, written for the Go `front` package to match. Run from the repo root:
//
//   node --experimental-strip-types --no-warnings host-go/fixtures/url-vectors.ts
//
// Writes host-go/testdata/front/:
//   url.json      `new URL("http://" + host + target)` (router.ts:1922, :1935) over a corpus: href, host,
//                 hostname, pathname, search and the searchParams entries — or the error's message
//   decode.json   decodeURIComponent (router.ts:1672, :1735; events.ts:73) over a corpus: the text or the error
//   params.json   new URLSearchParams(search) entries (eventsQuery's params, /skeins' key)
//   trim.json     String.prototype.trim (X-Topics, Last-Event-ID, content-type's media type)
//   wire.json     raw HTTP/1.1 requests sent on a socket to a Node `http` server whose handler answers with
//                 the method, req.url and headerMap(req.headers) (door.ts:52-58) — or Node's own refusal —
//                 and the URL the handler would build from them (router.ts:1935)
//
// Only CALLS Node's own functions (src/host/door.ts headerMap); nothing under src/ is changed.

import { readFileSync } from "node:fs";
import * as fs from "node:fs/promises";
import { createServer } from "node:http";
import { connect, type AddressInfo } from "node:net";
import { join, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { headerMap } from "../../src/host/door.ts";

const HERE = fileURLToPath(new URL(".", import.meta.url));
const REPO = resolve(HERE, "../..");
const OUT = join(REPO, "host-go/testdata/front");

const sdk = JSON.parse(readFileSync(join(REPO, "node_modules/@bsv/sdk/package.json"), "utf8")).version as string;
console.log(`@bsv/sdk ${sdk}`);
if (sdk !== "2.8.6") { console.error(`the vectors are made with @bsv/sdk 2.8.6, not ${sdk}`); process.exit(1); }

// Strings that are not valid UTF-16 cannot round-trip through JSON as text: every string is written as its
// UTF-16 code units (hex, 4 digits each) beside a readable copy.
const u16 = (s: string) => [...Array(s.length).keys()].map((i) => s.charCodeAt(i).toString(16).padStart(4, "0")).join("");

// ------------------------------------------------------------------- new URL

const hosts = [
  "127.0.0.1:8100", "a.localhost:8100", "A.LocalHost:8100", "a.b.c", "[::1]:8100", "[::FFFF:1.2.3.4]", "[1:2:3:4:5:6:7:8]",
  "[1::]", "[::]", "[0:0:0:0:0:0:0:1]", "[1:0:0:2:0:0:0:3]", "[1:0:0:0:2:0:0:3]", "[::1.2.3.4]", "[1::2::3]", "[g::1]", "[::1",
  "0x7f.1", "127.1", "1.2.3.4.", "999.1.1.1", "0300.0250.1.1", "1.2.3.09", "4294967295", "4294967296", "0x", "1.0x",
  "xn--a.com", "XN--A.COM", "\u00ff.localhost", "\u00e9.localhost:1", "a%2eb", "a%2Eb.localhost", "a b", "a:99999", "a:65535", "a:",
  "a:080", "", "@a", "user@a", "user:pw@a", "a@b@c", "m\u00fcnchen.de", "\uff21\uff22\uff23.com", "a..b", ".a", "a.", "localhost",
  "%41.com", "a%00b", "xn--", "xn--.com", "a\u00adb.com", "a<b", "a^b", "a|b", "a\\b", "a#b", "a?b", "a/b", "a%b",
  "a%zz", "_a.b", "a_b.localhost", "-a.localhost", "a-.localhost", "1.localhost", "foo.127.0.0.1", "a\u0000b", "a\u007fb",
  "a\u00a0b", "\u00df.de", "\u00e0.\u00e1", "token_0.localhost", "a.localhost:", "[::1]:", "[::1]x", "a:b:c",
];
const targets = [
  "/", "/@a", "/@a/", "/@a/x/y", "/@a%20b/x", "/@%C3%BC/x", "/@%zz/x", "/@%E0%A4/x", "/@a/.well-known/auth",
  "/a/../b", "/a/./b", "/a/%2e%2E/b", "/a/%2e/b", "/..", "/../a", "/a/b/..", "/a/b/../", "/a//b", "\\a\\b", "/a\\b",
  "/\u00fc", "/\u00e9\u00ff", "/a b", "/a\"b<>`{}", "/a?b=c&d", "/a?b c", "/a?\u00fc=1", "/a?'q'", "/a?\"<>`", "/a#frag",
  "/a?x#y", "/%", "/%2", "/%zz", "/a^b|c", "/a\tb", "/a\nb", "/a\u0000b", "/a\u007fb", "?x", "", "*", "//b/c", "///b",
  "/@a?x=1", "/events/a%2Fb", "/x?a=1&a=2&b&c=&=d&e=f=g&+h+=%20i&j=%zz&k=%C3", "/C:/x", "/a/.%2e/b", "/a/%2E%2e",
  "/a/%2e%2e%2f", "/a/b/%2e%2e", "/a/b/.", "/a/b/%2e", "/a/./", "/a/.", "/.", "/./", "/a/..%2f", "/~a/!$&'()*+,;=:@",
  "/a%2fb", "/@a/events/next%2fping", "/@a/events/a%20b", "/@a/x?y=%C3%BC#f", "/a?#", "/a?", "/a#", "/a/%7e",
  "/[a]", "/a{b}", "/@", "/@/", "/@@/x", "/@a@b/x", "/@token_0/x", "/a/b?c=d/../e", "/a?\u00ff", "http://x/y",
  "/a/\u2028b", "/\ud83d\ude00", "/a?\ud83d\ude00",
];
type UrlV = { host: string; target: string; hostU16: string; targetU16: string } & ({ ok: true; href: string; urlHost: string; hostname: string; pathname: string; search: string; params: string[][] } | { ok: false; error: string });
const urls: UrlV[] = [];
for (const host of hosts) for (const target of host === "a.localhost:8100" || host === "127.0.0.1:8100" ? targets : ["/", "/@a/x?y=1", "/a/../b"]) {
  const base = { host, target, hostU16: u16(host), targetU16: u16(target) };
  try {
    const u = new URL(`http://${host}${target}`);
    urls.push({ ...base, ok: true, href: u.href, urlHost: u.host, hostname: u.hostname, pathname: u.pathname, search: u.search, params: [...u.searchParams.entries()] });
  } catch (e) { urls.push({ ...base, ok: false, error: (e as Error).message }); }
}
// The origin's own label (router.ts ownLabel): any origin a host may be configured with.
const origins = ["http://127.0.0.1:8100", "http://id.skein.nexus", "https://swap.skein.nexus", "http://localhost:8100", "https://[::1]:8100",
  "http://a.b.c:{port}".replace("{port}", "0"), "ws://x.y", "foo://bar.baz/x", "foo:bar", "not a url", "http://1.2.3.4", "http://10.0.0.1.nip.io",
  "HTTPS://ID.Skein.Nexus/", "http://x", "file:///a/b", "http://ÿ.de", "https://user@h.example.com:443/p"];
const originV = origins.map((o) => { try { const u = new URL(o); return { origin: o, ok: true, hostname: u.hostname }; } catch (e) { return { origin: o, ok: false, error: (e as Error).message }; } });

// ------------------------------------------------------------------- decodeURIComponent, URLSearchParams, trim

const decodes = ["", "a", "%", "%2", "%zz", "%C3%BC", "%C3", "%E0%A4%A", "%E0%A4%A4", "%ED%A0%80", "%ED%9F%BF", "%EE%80%80", "%F4%90%80%80",
  "%F4%8F%BF%BF", "%C0%80", "%C1%BF", "%C2%80", "%E0%80%80", "%E0%9F%BF", "%F0%80%80%80", "%F0%9F%98%80", "%F8%88%80%80%80", "a%2Fb", "%25",
  "%2f", "plain \u00fc", "%FF", "%80", "%c3%bc", "%C3%BC%", "%%41", "%4", "%41%42%43", "%E2%80%A8", "%00", "+", "%2B", "a%20b", "%e2%82%ac",
  "%F0%9F%98", "%F0%9F%98%", "\ud83d\ude00", "%EF%BB%BF", "%C3%28", "%E2%28%A1", "%F0%28%8C%BC"];
const decodeV = decodes.map((s) => { try { const d = decodeURIComponent(s); return { in: s, inU16: u16(s), ok: true, out: d, outU16: u16(d) }; } catch (e) { return { in: s, inU16: u16(s), ok: false, error: (e as Error).message }; } });
const searches = ["", "?", "?a", "?a=", "?=b", "?a=1&a=2", "?a=1&&b=2", "?+a+=+b+", "?a%20b=c%2Bd", "?%zz=%", "?%C3%BC=%C3", "?a=b=c", "?&&&",
  "?a=%E0%A4%A", "?\u00fc=1", "?key=02ab", "?limit=5&latest=1&after=1.2.b", "?a;b=c", "?%00=%00", "?a=%ED%A0%80", "?%EF%BB%BFa=1"];
const paramV = searches.map((s) => ({ search: s, searchU16: u16(s), params: [...new URLSearchParams(s).entries()].map(([k, v]) => [u16(k), u16(v)]) }));
const trims = ["", " a ", "\t\n\r\v\f a \u00a0", "\ufeffa\ufeff", "\u2028a\u2029", "\u1680\u2000\u200a a \u202f\u205f\u3000", "\u200ba\u200b", "\u0085a\u0085", "a b", "\u180ea"];
const trimV = trims.map((s) => ({ inU16: u16(s), outU16: u16(s.trim()) }));

// ------------------------------------------------------------------- the wire

const raw = (lines: string[], body = "") => `${lines.join("\r\n")}\r\n\r\n${body}`;
const H = "Host: a.localhost:1";
const wireCorpus: Array<{ name: string; request: string }> = [
  { name: "plain", request: raw(["GET /@a/x?y=1 HTTP/1.1", H]) },
  { name: "mixed-case names, spaces around values", request: raw(["POST /x HTTP/1.1", H, "X-BSV-Thing:   v  ", "Content-Type: application/json ; charset=utf-8", "Content-Length: 2"], "{}") },
  { name: "duplicates of every known field", request: raw(["GET / HTTP/1.1", H, ...["Content-Type", "Authorization", "User-Agent", "Referer", "From", "Location", "Max-Forwards",
    "Retry-After", "ETag", "Last-Modified", "Server", "Age", "Expires", "If-Modified-Since", "If-Unmodified-Since", "Proxy-Authorization", "Accept", "Accept-Encoding",
    "Accept-Language", "Cookie", "Set-Cookie", "Cache-Control", "Connection", "Vary", "Via", "X-Topics", "X-BSV-A", "Last-Event-ID", "Upgrade", "Origin",
    "Content-Encoding", "Content-Language", "Content-Disposition", "Content-Range", "Range", "Pragma", "Warning", "WWW-Authenticate", "Link", "Date",
    "Host2", "Dnt", "Sec-WebSocket-Protocol", "Sec-WebSocket-Extensions", "If-Match", "If-None-Match", "Forwarded", "X-Forwarded-For", "Transfer-Encoding2", "Expect2"]
    .flatMap((n) => [`${n}: one`, `${n.toLowerCase()}: two`])]) },
  { name: "two Host headers", request: raw(["GET / HTTP/1.1", H, "Host: b.localhost"]) },
  { name: "empty values", request: raw(["GET / HTTP/1.1", H, "X-Empty:", "X-Empty2: ", "Authorization:"]) },
  { name: "latin1 bytes in a value and the target", request: raw(["GET /\u00e9\u00ff?q=\u00fc HTTP/1.1", H, "X-Topics: tm_\u00e9,\u00a0x\u00a0"]) },
  { name: "latin1 bytes in a value", request: raw(["GET /@a/x HTTP/1.1", H, "X-Topics: tm_\u00e9,\u00a0x\u00a0", "X-B: \u00ff\u0080"]) },
  { name: "absolute-form target", request: raw(["GET http://b.localhost:2/@a/x HTTP/1.1", H]) },
  { name: "no Host, HTTP/1.1", request: raw(["GET /x HTTP/1.1", "X-A: 1"]) },
  { name: "no Host, HTTP/1.0", request: raw(["GET /x HTTP/1.0", "X-A: 1"]) },
  { name: "empty Host", request: raw(["GET /@a/x HTTP/1.1", "Host:"]) },
  { name: "Host with a space", request: raw(["GET /x HTTP/1.1", "Host: a b"]) },
  { name: "Host with latin1", request: raw(["GET /x HTTP/1.1", "Host: \u00ff.localhost"]) },
  { name: "Host IPv6", request: raw(["GET /x HTTP/1.1", "Host: [::1]:8100"]) },
  { name: "a tab in a value", request: raw(["GET / HTTP/1.1", H, "X-A: a\tb"]) },
  { name: "obs-fold", request: raw(["GET / HTTP/1.1", H, "X-A: a", " b"]) },
  { name: "a space in a name", request: raw(["GET / HTTP/1.1", H, "X A: 1"]) },
  { name: "chunked body", request: raw(["POST /x HTTP/1.1", H, "Transfer-Encoding: chunked"], "2\r\nab\r\n0\r\n\r\n") },
  { name: "a percent escape that is bad", request: raw(["GET /@a/%zz/x?y=%zz HTTP/1.1", H]) },
  { name: "dot segments", request: raw(["GET /a/../@a/./x/%2e%2e/y HTTP/1.1", H]) },
  { name: "backslashes", request: raw(["GET /@a\\x\\y HTTP/1.1", H]) },
  { name: "a fragment", request: raw(["GET /@a/x#frag HTTP/1.1", H]) },
  { name: "unicode-ish target bytes", request: raw(["GET /@a/\u00c3\u00bc HTTP/1.1", H]) },
  { name: "a request target without a slash", request: raw(["GET ?x=1 HTTP/1.1", H]) },
  { name: "asterisk", request: raw(["OPTIONS * HTTP/1.1", H]) },
  { name: "lower-case method", request: raw(["get / HTTP/1.1", H]) },
  { name: "custom method", request: raw(["PROPFIND / HTTP/1.1", H]) },
  { name: "the BRC-104 headers", request: raw(["POST /@a/next/user HTTP/1.1", H, "X-Bsv-Auth-Version: 0.1", "x-bsv-auth-identity-key: 02AB", "x-bsv-auth-nonce: bm9uY2U=", "Content-Length: 0"]) },
  { name: "a control character in the target", request: raw(["GET /a\u0001b HTTP/1.1", H]) },
  { name: "a DEL in a value", request: raw(["GET / HTTP/1.1", H, "X-A: a\u007fb"]) },
  { name: "a NUL in a value", request: raw(["GET / HTTP/1.1", H, "X-A: a\u0000b"]) },
  { name: "Expect", request: raw(["POST /x HTTP/1.1", H, "Content-Length: 1", "Expect: 100-continue"], "a") },
  { name: "Content-Length and the body", request: raw(["POST /x HTTP/1.1", H, "Content-Length: 3"], "abc") },
  { name: "Upgrade", request: raw(["GET /x HTTP/1.1", H, "Connection: Upgrade", "Upgrade: websocket"]) },
  { name: "Connection close", request: raw(["GET /x HTTP/1.1", H, "Connection: close"]) },
  { name: "Proxy-Connection, TE, Trailer, Keep-Alive", request: raw(["GET /x HTTP/1.1", H, "Proxy-Connection: keep-alive", "TE: trailers", "Trailer: X-A", "Keep-Alive: timeout=5"]) },
];

const server = createServer((req, res) => {
  const chunks: Buffer[] = [];
  req.on("data", (c: Buffer) => chunks.push(c));
  req.on("end", () => {
    const host = req.headers.host;
    let url: Record<string, unknown>;
    try {
      const u = new URL(`http://${host ?? "127.0.0.1:1"}${req.url ?? "/"}`);
      url = { ok: true, hostname: u.hostname, pathname: u.pathname, search: u.search };
    } catch (e) { url = { ok: false, error: (e as Error).message }; }
    const m = headerMap(req.headers);
    const out = { method: req.method, urlU16: u16(req.url ?? ""), headers: Object.fromEntries(Object.entries(m).map(([k, v]) => [k, u16(v)])), body: Buffer.concat(chunks).toString("hex"), url };
    res.writeHead(200, { "content-type": "application/json" }).end(JSON.stringify(out));
  });
});
server.listen(0, "127.0.0.1");
await new Promise((r) => server.once("listening", r));
const port = (server.address() as AddressInfo).port;
const send = (request: string): Promise<string> => new Promise((resolve) => {
  const c = connect(port, "127.0.0.1");
  let got = Buffer.alloc(0);
  c.on("data", (d: Buffer) => { got = Buffer.concat([got, d]); });
  c.on("error", () => resolve(got.toString("latin1")));
  c.on("close", () => resolve(got.toString("latin1")));
  c.write(Buffer.from(request, "latin1"));
  setTimeout(() => c.end(), 300);
});
const wire: Array<{ name: string; request: string; status: number; answer?: unknown }> = [];
for (const w of wireCorpus) {
  const got = (await send(w.request)).replace(/^HTTP\/1\.1 100 Continue\r\n\r\n/, "");
  const status = Number(/^HTTP\/1\.[01] (\d{3})/.exec(got)?.[1] ?? 0);
  const body = got.split("\r\n\r\n").slice(1).join("\r\n\r\n");
  let answer: unknown;
  if (status === 200) { const j = body.indexOf("{"); answer = JSON.parse(body.slice(j, body.lastIndexOf("}") + 1)); }
  wire.push({ name: w.name, request: Buffer.from(w.request, "latin1").toString("hex"), status, ...(answer ? { answer } : {}) });
}
server.close();

await fs.mkdir(OUT, { recursive: true });
const write = (name: string, v: unknown) => fs.writeFile(join(OUT, name), `${JSON.stringify(v, null, 1)}\n`);
await write("url.json", { urls, origins: originV });
await write("decode.json", decodeV);
await write("params.json", paramV);
await write("trim.json", trimV);
await write("wire.json", wire);
console.log(`host-go/testdata/front: url ${urls.length} + ${originV.length} origins · decode ${decodeV.length} · params ${paramV.length} · trim ${trimV.length} · wire ${wire.length}`);

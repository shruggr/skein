// GH6's control-socket vectors (plan-go-host-g1-g2.md D "GH6"): the Node host's control.ts protocol, for the Go
// `control` package to match byte for byte. Run from the repo root:
//
//   node --experimental-strip-types --no-warnings host-go/fixtures/control-vectors.ts
//       → host-go/testdata/control/lines.json: raw request lines sent to listenControl with the stub handler
//         below, and each answer line (bytes, hex); controlRequest's results against it; the refusal of a
//         second listener; a socket left behind replaced
//   … control-vectors.ts serve <path>          listenControl(<path>) with the stub; prints "ready"; stdin closing stops it
//   … control-vectors.ts ask <path> <handle> <request hex> [timeout ms]
//                                               controlRequest's result as one JSON line
//
// The stub handler (the router's messageLocal stands behind it in the host): handle "fail" → throws "no
// instance fail"; handle "late" → answers after 300 ms; otherwise {entry: "bafy-<handle>", status: 200 +
// request length, body: the request bytes reversed}. Nothing under src/ is changed.

import { existsSync, readFileSync, writeFileSync } from "node:fs";
import * as fs from "node:fs/promises";
import { connect, createServer } from "node:net";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { closeControl, controlRequest, listenControl, type ControlHandler } from "../../src/host/control.ts";

const HERE = fileURLToPath(new URL(".", import.meta.url));
const REPO = resolve(HERE, "../..");

const stub: ControlHandler = {
  async message(handle, bytes) {
    if (handle === "fail") throw new Error("no instance fail");
    if (handle === "late") await new Promise((r) => setTimeout(r, 300));
    return { entry: `bafy-${handle}`, status: 200 + bytes.length, body: Uint8Array.from([...bytes].reverse()) };
  },
};

const mode = process.argv[2];
if (mode === "serve") {
  const path = process.argv[3]!;
  const server = await listenControl(path, stub);
  console.log("ready");
  process.stdin.resume();
  process.stdin.on("end", async () => { await closeControl(server, path); process.exit(0); });
} else if (mode === "ask") {
  const [path, handle, reqHex, ms] = process.argv.slice(3);
  try {
    const a = await controlRequest(path!, { op: "message", handle: handle!, request: Buffer.from(reqHex!, "hex").toString("base64") }, ms ? Number(ms) : undefined);
    console.log(JSON.stringify(a === undefined ? { none: true } : a));
  } catch (e) { console.log(JSON.stringify({ thrown: (e as Error).message })); }
} else {
  const sdk = JSON.parse(readFileSync(join(REPO, "node_modules/@bsv/sdk/package.json"), "utf8")).version as string;
  console.log(`@bsv/sdk ${sdk}`);
  if (sdk !== "2.8.6") { console.error(`the vectors are made with @bsv/sdk 2.8.6, not ${sdk}`); process.exit(1); }
  const dir = await fs.mkdtemp(join(tmpdir(), "gh6-ctl-"));
  const path = join(dir, "host.sock");
  const server = await listenControl(path, stub);
  const mode600 = ((await fs.stat(path)).mode & 0o777).toString(8);
  const send = (bytes: Buffer, chunks = 1): Promise<Buffer> => new Promise((resolve) => {
    const c = connect(path);
    let got = Buffer.alloc(0);
    c.on("data", (d: Buffer) => { got = Buffer.concat([got, d]); });
    c.on("close", () => resolve(got));
    c.on("error", () => resolve(got));
    c.on("connect", async () => {
      const step = Math.ceil(bytes.length / chunks);
      for (let i = 0; i < bytes.length; i += step) { c.write(bytes.subarray(i, i + step)); await new Promise((r) => setTimeout(r, 5)); }
      setTimeout(() => c.end(), 400);
    });
  });
  const line = (o: unknown) => Buffer.from(`${JSON.stringify(o)}\n`);
  const corpus: Array<[string, Buffer, number?]> = [
    ["a message", line({ op: "message", handle: "a", request: Buffer.from([1, 2, 3]).toString("base64") })],
    ["an empty request", line({ op: "message", handle: "a", request: "" })],
    ["lenient base64", line({ op: "message", handle: "a", request: "AQ ID!-_==zz" })],
    ["a failing handler", line({ op: "message", handle: "fail", request: "AA==" })],
    ["a late answer", line({ op: "message", handle: "late", request: "AA==" })],
    ["unicode handle", line({ op: "message", handle: "ü\u{1f600}", request: "AA==" })],
    ["key order and extra keys", line({ request: "AQ==", extra: 1, handle: "b", op: "message" })],
    ["in pieces", line({ op: "message", handle: "a", request: "AQIDBA==" }), 7],
    ["text after the line", Buffer.concat([line({ op: "message", handle: "a", request: "AQ==" }), Buffer.from("more\n")])],
    ["not JSON", Buffer.from("{\n")],
    ["a BOM", Buffer.concat([Buffer.from([0xef, 0xbb, 0xbf]), line({ op: "message", handle: "a", request: "AQ==" })])],
    ["invalid UTF-8", Buffer.concat([Buffer.from('{"op":"message","handle":"a'), Buffer.from([0xff]), Buffer.from('","request":"AQ=="}\n')])],
    ["null", Buffer.from("null\n")],
    ["an array", Buffer.from('["message"]\n')],
    ["another op", line({ op: "messages", handle: "a", request: "" })],
    ["no handle", line({ op: "message", request: "" })],
    ["an empty handle", line({ op: "message", handle: "", request: "" })],
    ["a number handle", line({ op: "message", handle: 5, request: "" })],
    ["no request", line({ op: "message", handle: "a" })],
    ["a request not text", line({ op: "message", handle: "a", request: [1] })],
    ["CRLF", Buffer.from(`${JSON.stringify({ op: "message", handle: "a", request: "AQ==" })}\r\n`)],
    ["trailing space", Buffer.from(`${JSON.stringify({ op: "message", handle: "a", request: "AQ==" })}   \n`)],
    ["no newline", Buffer.from(JSON.stringify({ op: "message", handle: "a", request: "AQ==" }))],
  ];
  const lines: unknown[] = [];
  for (const [name, bytes, chunks] of corpus) lines.push({ name, request: bytes.toString("hex"), chunks: chunks ?? 1, answer: (await send(bytes, chunks)).toString("hex") });
  // too long: a line past MAX_LINE (64 MiB) with no newline yet
  const big = Buffer.alloc((64 << 20) + 10, 0x61);
  const tooLong = (await send(big, 64)).toString("hex");
  const asks: unknown[] = [];
  for (const [handle, req, ms] of [["a", "010203", undefined], ["fail", "00", undefined], ["late", "00", 100], ["x", "", undefined]] as const) {
    try {
      const a = await controlRequest(path, { op: "message", handle, request: Buffer.from(req, "hex").toString("base64") }, ms);
      asks.push({ handle, request: req, ms: ms ?? null, answer: a === undefined ? { none: true } : a });
    } catch (e) { asks.push({ handle, request: req, ms: ms ?? null, answer: { thrown: (e as Error).message.replace(path, "<path>") } }); }
  }
  let second: string;
  try { await listenControl(path, stub); second = "listened"; } catch (e) { second = (e as Error).message.replace(path, "<path>"); }
  await closeControl(server, path);
  const gone = existsSync(path);
  const none = await controlRequest(path, { op: "message", handle: "a", request: "" });
  // a socket file left behind (no one listening): replaced
  const stale = createServer();
  await new Promise<void>((r) => stale.listen(path, () => r()));
  await new Promise<void>((r) => { stale.close(() => r()); });
  writeFileSync(join(dir, "probe"), "");
  const leftBehind = existsSync(path);
  let replaced: string;
  try { const s2 = await listenControl(path, stub); replaced = "listened"; await closeControl(s2, path); } catch (e) { replaced = (e as Error).message; }
  await fs.rm(dir, { recursive: true, force: true });
  await fs.mkdir(join(REPO, "host-go/testdata/control"), { recursive: true });
  await fs.writeFile(join(REPO, "host-go/testdata/control/lines.json"), `${JSON.stringify({ mode: mode600, lines, tooLong, asks, second, removedOnClose: !gone, noneAfterClose: none === undefined, leftBehind, replaced }, null, 1)}\n`);
  console.log(`host-go/testdata/control/lines.json: ${lines.length} lines, too long, ${asks.length} requests; second listener: ${second}; stale socket: ${leftBehind ? replaced : "(none left)"}`);
}

// GH7's fakes as one separate process (plan-go-host-g1-g2.md D GH7, G2 "[P] reuse the TypeScript fakes"):
// the Node host's own FakeArcade (src/host/fake-arcade.ts, imported unchanged) and the fake chaintracks of
// headers.test.ts:116-132 (lifted here: `/chaintracks/v2/tip/stream`, an SSE stream that says hello and
// stays open; `/chaintracks/v2/headers?height=&count=`, the first `served` headers of the chain as whole
// 80-byte headers), on loopback. Both hosts then talk to the same fake code the Node tests use.
//
//   node --experimental-strip-types --no-warnings host-go/fixtures/fakes.ts
//
// prints one JSON line {control, arcade: {url, events}, chaintracks: {stream, headers}} and then answers on
// its control port: POST / with a JSON body {op, ...}, a JSON answer ({error} with status 400 on a bad op).
//   mine    {n}               the chain: the regtest chain of n headers (fake-teranode.ts mineHeader over
//                             REGTEST_GENESIS, as headers.test.ts chainOf) → {headers: [hex]}
//   chain   {headers: [hex]}  the chain set to these headers, in order (G2: first-cut's own regtest chain)
//   serve   {count}           how many headers the history endpoint offers
//   stream  {data}            `data: <data>\n\n` written to every open tip stream → {streams}
//   emit    {txid, status}    FakeArcade.emit → {id}
//   webhook {txid}            FakeArcade.webhookBody → {body} (the body Arcade would post for its last status)
//   mode    {mode}            FakeArcade.mode ("ok" | "reject" | "busy")
//   answer  {answer|null}     FakeArcade.answer ({status, body}) or none
//   drop    {which?}          "arcade" (default): FakeArcade.drop(); "chaintracks": its tip streams ended
//   posts   {}                what the fakes saw: {posts: [hex], postHeaders, connects, gets, streams,
//                             asked (the chaintracks paths asked), tips (open tip streams), txs}
//   stop    {}                everything closed; the process exits
// Only CALLS the Node host's test fakes; nothing under src/ is changed.

import { createHash } from "node:crypto";
import { createServer, type ServerResponse } from "node:http";
import { FakeArcade } from "../../src/host/fake-arcade.ts";
import { mineHeader, REGTEST_GENESIS } from "../../src/host/fake-teranode.ts";

const sha256d = (b: Uint8Array) => createHash("sha256").update(createHash("sha256").update(b).digest()).digest();
const hex = (b: Uint8Array) => Buffer.from(b).toString("hex");

const arcade = await FakeArcade.start();

// The fake chaintracks (headers.test.ts:116-132).
let chain: Uint8Array[] = [];
let served = 0;
const tips: ServerResponse[] = [];
const asked: string[] = [];
const chaintracks = createServer((req, res) => {
  const u = new URL(req.url ?? "/", "http://x");
  asked.push(`${u.pathname}${u.search}`);
  if (u.pathname.endsWith("/tip/stream")) {
    res.writeHead(200, { "content-type": "text/event-stream" });
    res.write(": hello\n\n");
    tips.push(res);
    res.on("close", () => { const i = tips.indexOf(res); if (i >= 0) tips.splice(i, 1); });
    return;
  }
  if (u.pathname.endsWith("/headers")) {
    const from = Number(u.searchParams.get("height")), n = Number(u.searchParams.get("count"));
    return void res.writeHead(200, { "content-type": "application/octet-stream" }).end(Buffer.concat(chain.slice(from, Math.min(served, from + n))));
  }
  res.writeHead(404).end();
});
await new Promise<void>((r) => chaintracks.listen(0, "127.0.0.1", r));
const ctBase = `http://127.0.0.1:${(chaintracks.address() as { port: number }).port}/chaintracks/v2`;

const ops: Record<string, (a: Record<string, unknown>) => unknown> = {
  mine: (a) => {
    const n = Number(a.n);
    chain = [REGTEST_GENESIS];
    while (chain.length < n) chain.push(mineHeader(sha256d(chain.at(-1)!), chain.length));
    return { headers: chain.map(hex) };
  },
  chain: (a) => { chain = (a.headers as string[]).map((h) => new Uint8Array(Buffer.from(h, "hex"))); return { length: chain.length }; },
  serve: (a) => { served = Number(a.count); return {}; },
  stream: (a) => { for (const c of tips) c.write(`data: ${String(a.data)}\n\n`); return { streams: tips.length }; },
  emit: (a) => ({ id: arcade.emit(String(a.txid), a.status as Parameters<FakeArcade["emit"]>[1]) }),
  webhook: (a) => ({ body: arcade.webhookBody(String(a.txid)) }),
  mode: (a) => { arcade.mode = a.mode as FakeArcade["mode"]; return {}; },
  answer: (a) => { arcade.answer = (a.answer ?? undefined) as FakeArcade["answer"]; return {}; },
  drop: (a) => {
    if (a.which === "chaintracks") { for (const c of [...tips]) c.end(); tips.length = 0; } else arcade.drop();
    return {};
  },
  posts: () => ({
    posts: arcade.posts.map(hex), postHeaders: arcade.postHeaders, connects: arcade.connects.map((c) => c ?? null), gets: arcade.gets,
    streams: arcade.streams, asked, tips: tips.length, txs: Object.fromEntries([...arcade.txs].map(([k, v]) => [k, v])),
  }),
  stop: () => { setTimeout(() => void stop(), 10); return {}; },
};

async function stop(): Promise<void> {
  for (const c of tips) c.end();
  await arcade.close();
  chaintracks.closeAllConnections?.();
  chaintracks.close();
  control.closeAllConnections?.();
  control.close();
  process.exit(0);
}

const control = createServer(async (req, res) => {
  const parts: Buffer[] = [];
  for await (const c of req) parts.push(c as Buffer);
  let out: unknown;
  let status = 200;
  try {
    const a = JSON.parse(Buffer.concat(parts).toString("utf8") || "{}") as Record<string, unknown>;
    const f = ops[String(a.op)];
    if (!f) throw new Error(`no op ${String(a.op)}`);
    out = f(a);
  } catch (e) { status = 400; out = { error: (e as Error).message }; }
  res.writeHead(status, { "content-type": "application/json" }).end(JSON.stringify(out));
});
await new Promise<void>((r) => control.listen(0, "127.0.0.1", r));
process.stdin.on("end", () => void stop()); // the parent gone: stop
process.stdin.resume();
console.log(JSON.stringify({
  control: `http://127.0.0.1:${(control.address() as { port: number }).port}`,
  arcade: { url: arcade.url, events: arcade.eventsUrl },
  chaintracks: { stream: `${ctBase}/tip/stream`, headers: `${ctBase}/headers` },
}));

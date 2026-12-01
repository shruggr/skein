// A stub of the Go host's test control (test-only, GH11): what the adapter spawns as $SKEIN_GO_HOST_BIN when it is
// tested ALONE, before GH10's ops exist. `run` with SKEIN_HOME set: reads $SKEIN_HOME/host.env, listens on its
// SKEIN_ROUTER_PORT (127.0.0.1) and on $SKEIN_HOME/host.sock, and answers I.19 exactly (i19.ts) from canned data.
//
//   STUB_CANNED  a JSON file {"<op>": [answer, …]}: each op's answers in order, the last repeated; an answer
//                {"error": "…"} is {"ok": false, "error"}; a list op's answer is its list. No entry: {} (a list op: []).
//   Every request line is appended to $SKEIN_HOME/stub-requests.jsonl as {line, problem?} (problem: checkRequest's).
//   The environment it saw (SKEIN_* names and values) → $SKEIN_HOME/stub-env.json. `create` writes the row to
//   host.db (the TS HostDb), as the Go host's DB.Add does, so the adapter's file reads find it.
//   HTTP: GET /.well-known/skein-host; GET /@<h>/events/… → STUB_CANNED's "GET <path>" answer (default []),
//   each URL appended to $SKEIN_HOME/stub-http.jsonl.
//
// Usage (through a shell shim, as an executable): stub-host.ts run

import { appendFileSync, readFileSync, unlinkSync, writeFileSync, existsSync, chmodSync } from "node:fs";
import { createServer as createHttp } from "node:http";
import { createServer as createNet } from "node:net";
import { join } from "node:path";
import { HostDb } from "../../src/host/instances.ts";
import { checkRequest, LIST_OPS, type OpName } from "./i19.ts";

const home = process.env.SKEIN_HOME;
if (process.argv[2] !== "run" || !home) { console.error("usage: SKEIN_HOME=<home> stub-host.ts run"); process.exit(2); }
const env: Record<string, string> = {};
for (const l of readFileSync(join(home, "host.env"), "utf8").split("\n")) { const m = /^(SKEIN_[A-Z0-9_]+)=(.*)$/.exec(l); if (m) env[m[1]!] = m[2]!; }
const seen: Record<string, string> = {};
for (const [k, v] of Object.entries(process.env)) if (k.startsWith("SKEIN_")) seen[k] = v!;
writeFileSync(join(home, "stub-env.json"), JSON.stringify(seen));
const canned = (process.env.STUB_CANNED ? JSON.parse(readFileSync(process.env.STUB_CANNED, "utf8")) : {}) as Record<string, unknown[]>;
const used = new Map<string, number>();
const next = (key: string, dflt: unknown) => {
  const q = canned[key];
  if (!q?.length) return dflt;
  const i = used.get(key) ?? 0;
  used.set(key, i + 1);
  return q[Math.min(i, q.length - 1)];
};

const port = Number(env.SKEIN_ROUTER_PORT);
const http = createHttp((req, res) => {
  const url = req.url ?? "/";
  appendFileSync(join(home, "stub-http.jsonl"), JSON.stringify({ method: req.method, url }) + "\n");
  if (req.method === "GET" && url === "/.well-known/skein-host") { res.writeHead(200, { "content-type": "application/json" }); res.end(JSON.stringify({ origin: `http://127.0.0.1:${port}`, domain: "localhost" })); return; }
  if (req.method === "GET" && /^\/@[^/]+\/events(\/|$)/.test(url)) {
    const a = next(`GET ${url}`, []) as unknown;
    const err = a && typeof a === "object" && !Array.isArray(a) && "status" in a ? a as { status: number; body: string } : undefined;
    res.writeHead(err?.status ?? 200, { "content-type": "application/json" });
    res.end(err ? err.body : JSON.stringify(a));
    return;
  }
  res.writeHead(404); res.end("stub: not here");
});
await new Promise<void>((r) => http.listen(port, "127.0.0.1", () => r()));

const sock = join(home, "host.sock");
if (existsSync(sock)) unlinkSync(sock);
let db: HostDb | undefined;
const control = createNet((s) => {
  let buf = "";
  s.setEncoding("utf8");
  s.on("error", () => {});
  s.on("data", (d: string) => {
    buf += d;
    const nl = buf.indexOf("\n");
    if (nl < 0) return;
    const line = buf.slice(0, nl);
    let msg: unknown, problem: string | undefined;
    try { msg = JSON.parse(line); problem = checkRequest(msg); } catch { problem = "not JSON"; }
    appendFileSync(join(home, "stub-requests.jsonl"), JSON.stringify({ line, ...(problem ? { problem } : {}) }) + "\n");
    if (problem) { s.end(JSON.stringify({ ok: false, error: problem }) + "\n"); return; }
    const m = msg as Record<string, unknown> & { op: OpName };
    const a = next(m.op, LIST_OPS.has(m.op) ? [] : {}) as Record<string, unknown> | unknown[];
    if (!Array.isArray(a) && typeof a.error === "string") { s.end(JSON.stringify({ ok: false, error: a.error }) + "\n"); return; }
    if (m.op === "create") {
      db ??= new HostDb(join(home, "host.db"));
      db.add(m.handle as string, { store: `sqlite:${join(home, "store.sqlite")}`, identity: String((a as { identity?: unknown }).identity ?? "") });
    }
    s.end(JSON.stringify(LIST_OPS.has(m.op) ? { ok: true, result: a } : { ok: true, ...a }) + "\n");
  });
});
await new Promise<void>((r) => control.listen(sock, () => r()));
chmodSync(sock, 0o600);
console.log(`[router] control socket at ${sock}`);
console.log(`skein-host: router at http://127.0.0.1:${port} · an instance at http://<handle>.localhost:${port} (or /@<handle>)`);
console.log(`skein-host: network ${env.SKEIN_NETWORK ?? "main"} (SKEIN_NETWORK): every new genesis's defaults.walletNetwork, the chain app's network`);
for (const sig of ["SIGTERM", "SIGINT"] as const) process.once(sig, () => {
  console.log(`${sig}: stopping`);
  control.close(); http.close(); http.closeAllConnections();
  try { unlinkSync(sock); } catch { /* gone */ }
  db?.close();
  process.exit(0);
});

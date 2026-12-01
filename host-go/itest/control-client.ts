// The adapter's side of I.19 (i19.ts): one request, one JSON line each way on the Go host's host.sock.
// `testOp` is asynchronous; `testOpSync` blocks the caller (a worker thread carries the socket exchange while the
// caller waits on Atomics.wait) — for the Router members the tests call synchronously (holdersOf, p2p.peerId, …).

import { createConnection } from "node:net";
import { Worker } from "node:worker_threads";
import { LIST_OPS, type OpName, type Ops } from "./i19.ts";

/** The control socket's text when the Go host has no such op (GH6's socket before GH10's ops: it knows `message` only). */
const ONLY_MESSAGE = 'want {op: "message", handle, request}';

function lineOf(op: OpName, fields: object): string {
  return JSON.stringify({ op, ...fields });
}

function answerOf<K extends OpName>(op: K, sock: string, line: string): Ops[K]["out"] {
  let a: Record<string, unknown>;
  try { a = JSON.parse(line) as Record<string, unknown>; } catch { throw new Error(`${sock}: op ${op}: a malformed answer ${JSON.stringify(line.slice(0, 200))}`); }
  if (a.ok !== true) {
    const e = String(a.error ?? "refused");
    if (e === ONLY_MESSAGE) throw new Error(`op ${op}: this Go host has no test op ${op} (I.19, GH10; SKEIN_TEST_CONTROL=on): the control socket answered ${JSON.stringify(e)}`);
    throw new Error(e);
  }
  if (LIST_OPS.has(op)) {
    if (!Array.isArray(a.result)) throw new Error(`op ${op}: the answer carries no list under "result"`);
    return a.result as Ops[K]["out"];
  }
  const { ok: _ok, ...rest } = a;
  return rest as Ops[K]["out"];
}

/** One I.19 request to the host on `sock`; its answer (beside "ok", or the list), or the host's error thrown. */
export function testOp<K extends OpName>(sock: string, op: K, fields: Ops[K]["in"]): Promise<Ops[K]["out"]> {
  const line = lineOf(op, fields);
  return new Promise((resolve, reject) => {
    const c = createConnection(sock);
    const chunks: Buffer[] = [];
    let settled = false;
    c.on("connect", () => c.write(`${line}\n`));
    c.on("data", (d: Buffer) => chunks.push(d));
    c.on("end", () => {
      if (settled) return;
      settled = true;
      const text = Buffer.concat(chunks).toString("utf8");
      if (!text) { reject(new Error(`${sock}: op ${op}: the socket closed with no answer`)); return; }
      try { resolve(answerOf(op, sock, text.split("\n")[0]!)); } catch (e) { reject(e); }
    });
    c.on("error", (e) => { if (!settled) { settled = true; reject(new Error(`${sock}: op ${op}: ${e.message}`)); } });
  });
}

// ---- the synchronous form: a worker does the exchange, the caller waits.

const WORKER = `
const { parentPort } = require("node:worker_threads");
const net = require("node:net");
parentPort.on("message", ({ sab, sock, line }) => {
  const st = new Int32Array(sab, 0, 2), data = new Uint8Array(sab, 8);
  let done = false;
  const finish = (code, text) => {
    if (done) return; done = true;
    let b = Buffer.from(text, "utf8");
    if (b.length > data.length) { code = 2; b = Buffer.from("the answer is longer than " + data.length + " bytes"); }
    data.set(b); st[1] = b.length; Atomics.store(st, 0, code); Atomics.notify(st, 0);
  };
  const c = net.createConnection(sock), chunks = [];
  c.on("connect", () => c.write(line + "\\n"));
  c.on("data", (d) => chunks.push(d));
  c.on("end", () => finish(1, Buffer.concat(chunks).toString("utf8")));
  c.on("error", (e) => finish(2, e.message));
});
`;
let worker: Worker | undefined;
const SYNC_BYTES = 8 << 20;
const SYNC_WAIT_MS = 120_000;

/** testOp, blocking: for a Router member the tests call without `await`. */
export function testOpSync<K extends OpName>(sock: string, op: K, fields: Ops[K]["in"]): Ops[K]["out"] {
  if (!worker) { worker = new Worker(WORKER, { eval: true }); worker.unref(); }
  const sab = new SharedArrayBuffer(8 + SYNC_BYTES);
  const st = new Int32Array(sab, 0, 2);
  worker.postMessage({ sab, sock, line: lineOf(op, fields) });
  if (Atomics.wait(st, 0, 0, SYNC_WAIT_MS) === "timed-out") throw new Error(`${sock}: op ${op}: no answer in ${SYNC_WAIT_MS} ms`);
  const text = Buffer.from(new Uint8Array(sab, 8, st[1]!)).toString("utf8");
  if (Atomics.load(st, 0) !== 1) throw new Error(`${sock}: op ${op}: ${text}`);
  if (!text) throw new Error(`${sock}: op ${op}: the socket closed with no answer`);
  return answerOf(op, sock, text.split("\n")[0]!);
}

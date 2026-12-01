// I.19 — the Go host's test-only control ops (plan-go-host-g3-g5.md I.19), written once here as the meeting point of
// the TypeScript adapter (gotesthost.ts, GH11) and the Go side (compose/testops.go, GH10). Switched on by
// SKEIN_TEST_CONTROL=on; one JSON line each way on $SKEIN_HOME/host.sock:
//
//   {"op": <name>, …the op's fields}  →  {"ok": true, …the op's answer} | {"ok": false, "error": "…"}
//
// Bytes are base64 (standard alphabet, padded); records are their dag-cbor, base64. An op whose answer is a LIST
// (routes, holders, p2p-subscribers, frames) answers {"ok": true, "result": [ … ]}: I.19 writes those answers as bare
// lists, which do not spread into {"ok": true, …} — the key `result` is GH11's reading, to be confirmed in I.19
// (build-GH11.md "What I.19 lacks"). Every other answer's fields sit beside "ok".
//
// `checkRequest` is what the stub (stub-host.ts) refuses on: a field missing or of the wrong type, an unknown op.

export type B64 = string;

export interface Frame { handle: string; peer: string; method: string; path: string; query: string; topics: string; hex: string; status?: number; error?: string }

/** Each op: its request's fields → its answer (beside "ok", or under "result" for a list). */
export interface Ops {
  settled: { in: Record<string, never>; out: Record<string, never> };
  create: { in: { handle: string; dir: string; owner?: string; topics?: string[]; libp2p?: "on" | "off" }; out: { identity: string } };
  headers: { in: { raws: B64[]; at: number }; out: Record<string, never> };
  routes: { in: { handle: string }; out: Array<Record<string, unknown>> };
  holders: { in: { txid: string }; out: string[] };
  submit: { in: { handle: string; path: string; beef: B64 }; out: { verdict: "accept" | "reject" | "ignore"; reason?: string; code?: string; entry?: string } };
  local: { in: { handle: string; record: B64 }; out: { entry?: string; status: number; code?: string; reason?: string; body: B64 } };
  proof: { in: { handle: string; proof: B64 }; out: { taken: boolean; entry?: string } };
  status: { in: { handle: string; body: B64 }; out: { entry: string } };
  /** Router.admitEvent → Host.AdmitEvent: `event` the record's dag-cbor. Committed: {entry}; refused (nothing written): {refused: true, status, code?, reason?}. */
  event: { in: { handle: string; name: string; event: B64 }; out: { entry?: string; refused?: true; status?: number; code?: string; reason?: string } };
  catchup: { in: { handle: string }; out: { published: Array<{ topic: string; body: B64 }> } };
  "chain-tip": { in: { handle?: string }; out: { height: number; hash: string; root: string } };
  hydrate: { in: { handle: string }; out: Record<string, never> };
  "forget-sessions": { in: { handle: string }; out: Record<string, never> };
  p2p: { in: { handle: string }; out: { peerId: string; addrs: string[]; handlesOn: string[] } };
  "p2p-declare": { in: { handle: string; topics: string[] }; out: Record<string, never> };
  "p2p-connect": { in: { handle: string; peer: string; addrs: string[] }; out: Record<string, never> };
  "p2p-subscribers": { in: { handle: string; topic: string }; out: string[] };
  "p2p-fetch": { in: { handle: string; peer: string; method: string; url: string; headers: Record<string, string>; body: B64; stream?: boolean }; out: { status: number; headers: Record<string, string>; body?: B64; id?: string } };
  /** G3-INT: the rest of a `stream: true` answer's body, when it ends (or its error). */
  "p2p-fetch-body": { in: { id: string }; out: { body: B64 } };
  "sync-reconnect": { in: { handle: string; app: string; topic: string; peer: string }; out: Record<string, never> };
  frames: { in: { clear?: boolean }; out: Frame[] };
  fault: { in: { match: string; when: "before" | "after"; once: boolean }; out: Record<string, never> };
}
export type OpName = keyof Ops;

/** The ops whose answer is a list: carried under "result". */
export const LIST_OPS: ReadonlySet<OpName> = new Set<OpName>(["routes", "holders", "p2p-subscribers", "frames"]);

type Kind = "string" | "number" | "boolean" | "strings" | "object" | "on|off" | "before|after";
/** Each op's request fields: kind, and `?` when optional. */
export const FIELDS: { [K in OpName]: Record<string, `${Kind}` | `${Kind}?`> } = {
  settled: {},
  create: { handle: "string", dir: "string", owner: "string?", topics: "strings?", libp2p: "on|off?" },
  headers: { raws: "strings", at: "number" },
  routes: { handle: "string" },
  holders: { txid: "string" },
  submit: { handle: "string", path: "string", beef: "string" },
  local: { handle: "string", record: "string" },
  proof: { handle: "string", proof: "string" },
  status: { handle: "string", body: "string" },
  event: { handle: "string", name: "string", event: "string" },
  catchup: { handle: "string" },
  "chain-tip": { handle: "string?" },
  hydrate: { handle: "string" },
  "forget-sessions": { handle: "string" },
  p2p: { handle: "string" },
  "p2p-declare": { handle: "string", topics: "strings" },
  "p2p-connect": { handle: "string", peer: "string", addrs: "strings" },
  "p2p-subscribers": { handle: "string", topic: "string" },
  "p2p-fetch": { handle: "string", peer: "string", method: "string", url: "string", headers: "object", body: "string", stream: "boolean?" },
  "p2p-fetch-body": { id: "string" },
  "sync-reconnect": { handle: "string", app: "string", topic: "string", peer: "string" },
  frames: { clear: "boolean?" },
  fault: { match: "string", when: "before|after", once: "boolean" },
};

const B64_RE = /^[A-Za-z0-9+/]*={0,2}$/;
/** The base64 fields (bytes or a record's dag-cbor): checked as base64 by the stub. */
const B64_FIELDS: Partial<Record<OpName, string[]>> = { submit: ["beef"], local: ["record"], proof: ["proof"], status: ["body"], event: ["event"], "p2p-fetch": ["body"], headers: ["raws"] };

/** Why `msg` is not a request I.19 defines, or undefined when it is one (every field known, every kind right). */
export function checkRequest(msg: unknown): string | undefined {
  if (!msg || typeof msg !== "object" || Array.isArray(msg)) return "not a JSON object";
  const m = msg as Record<string, unknown>;
  const op = m.op;
  if (typeof op !== "string" || !(op in FIELDS)) return `no such op: ${JSON.stringify(op)}`;
  const spec = FIELDS[op as OpName] as Record<string, string>;
  for (const k of Object.keys(m)) if (k !== "op" && !(k in spec)) return `${op}: no field ${k}`;
  for (const [k, kind] of Object.entries(spec)) {
    const opt = kind.endsWith("?"), want = opt ? kind.slice(0, -1) : kind;
    const v = m[k];
    if (v === undefined) { if (opt) continue; return `${op}: ${k} missing`; }
    const ok = want === "string" ? typeof v === "string"
      : want === "number" ? typeof v === "number" && Number.isFinite(v)
      : want === "boolean" ? typeof v === "boolean"
      : want === "strings" ? Array.isArray(v) && v.every((x) => typeof x === "string")
      : want === "object" ? typeof v === "object" && v !== null && !Array.isArray(v) && Object.values(v).every((x) => typeof x === "string")
      : want === "on|off" ? v === "on" || v === "off"
      : want === "before|after" ? v === "before" || v === "after" : false;
    if (!ok) return `${op}: ${k} is not ${want}`;
  }
  for (const k of B64_FIELDS[op as OpName] ?? []) {
    const v = m[k];
    for (const s of Array.isArray(v) ? v : [v]) if (typeof s !== "string" || s.length % 4 !== 0 || !B64_RE.test(s)) return `${op}: ${k} is not base64`;
  }
  return undefined;
}

// Milestone G1's Node fixture host (plan-go-host-g1-g2.md G1): the Node host's Router built as testhost.ts
// builds one — host.db, the wasm kernel over ONE SQLite store, every wallet and the status service's key from
// the Signer over the config's master key, `now` the settable clock (RouterOptions.now) — listening on the
// given port, its control socket at <home>/host.sock, and on first start the config's instances created
// (`router.createInstance(handle, owner, {image, owned: true})`, the images from the driver's directory).
// Run under the pinned randomness (the driver gives SKEIN_TEST_SEED):
//
//   node --experimental-strip-types --no-warnings --import ./host-go/fixtures/pin-random.ts \
//     host-go/itest/nodehost.ts <config.json> <home> <port> <control port> <images dir>
//
// Its own test control port (the fixture's, not the host's; 127.0.0.1): GET /ready (the creates' results),
// POST /clock?ms=N, POST /settled, POST /stop (the router stopped, then the process ends), GET /tip?h=<handle>
// (the instance's log tip), GET /control-log (the control socket's requests and answers since the last call).
// Nothing under src/ is changed; the router's messageLocal is wrapped on the instance to record them.
// Milestone G2: the config's `defaults` (RouterOptions.genesis.defaults), and the chain services from the
// environment as cli.ts reads them — the broadcaster (hostArcConfig over SKEIN_ARC_URL / SKEIN_ARC_TOKEN /
// SKEIN_ARC_EVENTS_URL / SKEIN_ARC_CALLBACK_URL; none unless SKEIN_ARC_URL is set, so no network's default Arcade
// is ever dialled) and SKEIN_HEADERS_URL (RouterOptions.headersUrl); the control port's GET /chaintip,
// GET /holders?tx=, GET /state?h= (as itest/gohost).

import { readFileSync } from "node:fs";
import { createServer } from "node:http";
import { join } from "node:path";
import { PrivateKey } from "@bsv/sdk";
import * as dagCbor from "@ipld/dag-cbor";
import { hostArcConfig } from "../../src/host/arc.ts";
import { HostDb } from "../../src/host/instances.ts";
import { openSqliteSetStore } from "../../src/host/stores.ts";
import { fmt } from "../../src/runtime/cid.ts";
import { Router } from "../../src/host/router.ts";
import { Signer } from "../../src/host/signer.ts";
import { msStamp } from "../../src/runtime/syscalls.ts";

const [configPath, home, portText, controlText, imagesDir] = process.argv.slice(2);
if (!configPath || !home || !portText || !controlText || !imagesDir) {
  console.error("usage: nodehost.ts <config.json> <home> <port> <control port> <images dir>");
  process.exit(2);
}
if (!(globalThis as { __skeinSeed?: unknown }).__skeinSeed) { console.error("run with --import ./host-go/fixtures/pin-random.ts"); process.exit(2); }
// The stream restarted from its seed once every module is loaded: @noble/curves draws 80 bytes at import (its
// scalar multipliers' probeRandomBytes, reached through the router's imports) — library start-up, not the host.
(globalThis as unknown as { __skeinSeed(s: string): void }).__skeinSeed(process.env.SKEIN_TEST_SEED ?? "skein");
const cfg = JSON.parse(readFileSync(configPath, "utf8")) as {
  keys: Record<string, string>; t0: number; network: string; defaults?: Record<string, string>; idleMs: number; ledgerMs: number; bind: string[];
  instances: Array<{ handle: string; image: string }>;
};
const port = Number(portText);
let ms = cfg.t0;
const signer = new Signer(PrivateKey.fromHex(cfg.keys.master!));
const owner = PrivateKey.fromHex(cfg.keys.owner!).toPublicKey().toString();
const db = new HostDb(join(home, "host.db"));
const router = new Router({
  db, walletFor: (row) => signer.wallet(row.handle), providerKeyFor: (n) => signer.providerKey(n),
  home, sqliteStore: join(home, "store.sqlite"), imagesDir, idleMs: cfg.idleMs, ledgerMs: cfg.ledgerMs, port,
  network: cfg.network, now: () => msStamp(ms),
  ...(cfg.defaults ? { genesis: { defaults: cfg.defaults } } : {}),
  ...(process.env.SKEIN_ARC_URL ? { arc: hostArcConfig({ ...process.env, SKEIN_NETWORK: cfg.network }, home) } : {}),
  ...(process.env.SKEIN_HEADERS_URL ? { headersUrl: process.env.SKEIN_HEADERS_URL } : {}),
  log: (s, l) => { if (process.env.VERBOSE) console.log(`[${s}] ${l}`); },
});
type Logged = { handle: string; request: string; result: unknown };
let controlLog: Logged[] = [];
const r = router as unknown as { messageLocal(h: string, b: Uint8Array | Record<string, unknown>): Promise<{ entry?: { toString(): string }; answer: { status: number; body: Uint8Array } }> };
const messageLocal = r.messageLocal.bind(router);
r.messageLocal = async (h, b) => {
  // The router's own requests (the status service's: Router.statusRequest) hand in the record, not its bytes.
  const rec: Logged = { handle: h, request: Buffer.from(b instanceof Uint8Array ? b : dagCbor.encode(b)).toString("base64"), result: null };
  controlLog.push(rec);
  try {
    const x = await messageLocal(h, b);
    rec.result = { entry: x.entry ? x.entry.toString() : null, status: x.answer.status, body: Buffer.from(x.answer.body).toString("base64") };
    return x as never;
  } catch (e) {
    rec.result = { error: (e as Error).message };
    throw e;
  }
};

await router.listen(port, cfg.bind);
await router.listenControl(join(home, "host.sock"));
await router.start();
const created: Record<string, unknown> = {};
for (const i of cfg.instances) {
  if (db.get(i.handle)) { created[i.handle] = null; continue; }
  try { created[i.handle] = await router.createInstance(i.handle, owner, { image: i.image, owned: true }); } catch (e) { created[i.handle] = { error: (e as Error).message }; }
}
await router.settled();

let stopping = false;
const control = createServer((req, res) => {
  const u = new URL(req.url ?? "/", "http://x");
  const done = (v: unknown) => { res.setHeader("content-type", "application/json"); res.end(JSON.stringify(v)); };
  const go = async () => {
    switch (`${req.method} ${u.pathname}`) {
      case "GET /ready": return done({ created });
      case "POST /clock": ms = Number(u.searchParams.get("ms")); return done({ ms });
      case "POST /settled": await router.settled(); return done({ ok: true });
      case "GET /tip": {
        const k = (await router.hydrate(u.searchParams.get("h") ?? "")).kernel;
        return done({ tip: String((await k.store.log.tip()) ?? "") });
      }
      case "GET /chaintip": {
        const t = await (router as unknown as { hostTip(): Promise<{ height: number; hash: string } | undefined> }).hostTip();
        return done({ tip: t ? { height: t.height, hash: t.hash } : null });
      }
      case "GET /holders": return done({ holders: router.holdersOf(u.searchParams.get("tx") ?? "") });
      case "GET /state": {
        const s = openSqliteSetStore(join(home, "store.sqlite"), u.searchParams.get("h") ?? "") as ReturnType<typeof openSqliteSetStore> & { state(): { cid?: unknown; log?: unknown } };
        try {
          const st = s.state();
          if (!st.cid) return done({ tip: "", entries: 0, heads: {} });
          let entries = 0;
          for await (const _ of s.log.entries()) entries++;
          const heads: Record<string, string> = {};
          for (const x of s.heads()) heads[x.name] = fmt(x.root);
          return done({ tip: st.log ? fmt(st.log as never) : "", entries, heads });
        } finally { await s.close(); }
      }
      case "GET /control-log": { const l = controlLog; controlLog = []; return done(l); }
      case "POST /stop": {
        if (stopping) return done({ ok: true });
        stopping = true;
        await router.stop();
        db.close();
        done({ ok: true });
        control.close();
        setTimeout(() => process.exit(0), 50);
        return;
      }
      default: res.statusCode = 404; return done({ error: "no such" });
    }
  };
  go().catch((e) => { res.statusCode = 500; done({ error: (e as Error).message }); });
});
await new Promise<void>((ok) => control.listen(Number(controlText), "127.0.0.1", () => ok()));
console.log("ready");

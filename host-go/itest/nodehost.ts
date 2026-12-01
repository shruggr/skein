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

import { readFileSync } from "node:fs";
import { createServer } from "node:http";
import { join } from "node:path";
import { PrivateKey } from "@bsv/sdk";
import { HostDb } from "../../src/host/instances.ts";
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
  keys: Record<string, string>; t0: number; network: string; idleMs: number; ledgerMs: number; bind: string[];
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
  log: (s, l) => { if (process.env.VERBOSE) console.log(`[${s}] ${l}`); },
});
type Logged = { handle: string; request: string; result: unknown };
let controlLog: Logged[] = [];
const r = router as unknown as { messageLocal(h: string, b: Uint8Array): Promise<{ entry?: { toString(): string }; answer: { status: number; body: Uint8Array } }> };
const messageLocal = r.messageLocal.bind(router);
r.messageLocal = async (h, b) => {
  const rec: Logged = { handle: h, request: Buffer.from(b).toString("base64"), result: null };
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

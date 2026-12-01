// GH1 capture scenarios (plan-go-host.md D "GH1"): host runs that src/host's tests do not make, run
// under record.ts like them (`--test host-go/fixtures/scenarios.ts`). Nothing here asserts more than
// that the scenario happened; the fixtures are what they are for.
//   1. out of fuel: a host whose new genesis has a low fuelPerStep; a request whose handler step
//      (the test app's /ping) runs out of fuel, then one that needs no program.
//   2. halted: the kernel's chain-stage stand-in (kernel-zig/test/call/chain.wasm) installed as the
//      app `chain` (host-go/fixtures/apps/stage-chain), a row checked by chain.beef; a body starting
//      FAIL — its record step does not finish, the instance stops at that entry (500
//      ERR_CHAIN_STAGE); the next request refused 503 ERR_HALTED; a read still answered.
//   3. a trap: no existing test program offers one (next.zig, probe.zig, chain.zig, caller.zig fail
//      by exit status) — none is made here (the brief: no functions added to any program).
import { test } from "node:test";
import assert from "node:assert/strict";
import * as fs from "node:fs/promises";
import { dirname, join, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { imageTree, NEXT_APP, testHost, bodyOf } from "../../src/host/testhost.ts";

const HERE = dirname(fileURLToPath(import.meta.url));
type H = Awaited<ReturnType<typeof testHost>>;
/** A request's answer status and text (a non-2xx answer arrives as a thrown error). */
async function ask(h: H, path: string, body: unknown): Promise<string> {
  try { const r = await h.request("a", "POST", path, body); return `${r.answer.status} ${JSON.stringify(bodyOf(r.answer))}`; } catch (e) { return `refused: ${(e as Error).message}`; }
}
const ROOT = resolve(HERE, "../..");

test("out of fuel: the test app's handler step runs out of a low fuelPerStep", { timeout: 120_000 }, async (t) => {
  const h = await testHost(t, { genesis: { defaults: { fuelPerStep: "20000" } } });
  const img = await imageTree(join(h.home, "img"), { apps: [NEXT_APP], appRoutes: [{ kind: "request", path: "/ping", role: "user", handler: "next.main.handle" }] });
  await h.instance("a", img);
  await h.router.start();
  const r = await ask(h, "/ping", { n: 1 });
  console.log(`out of fuel: /ping answered ${r}`);
  assert.match(r, /fuel exhausted/);
  console.log(`out of fuel: then /next/read/x answered ${await ask(h, "/next/read/x", {})}`);
  await h.router.settled();
});

test("halted: the chain stage's record does not finish; the instance stops at that entry", { timeout: 120_000 }, async (t) => {
  const h = await testHost(t);
  const app = join(h.home, "stage-chain");
  await fs.cp(join(HERE, "apps/stage-chain"), app, { recursive: true });
  await fs.mkdir(join(app, "bin"), { recursive: true });
  await fs.copyFile(join(ROOT, "kernel-zig/test/call/chain.wasm"), join(app, "bin/chain.wasm"));
  const img = await imageTree(join(h.home, "img"), {
    apps: [NEXT_APP, app],
    appRoutes: [{ kind: "request", path: "/door1", role: "anyone", checks: ["chain.beef"], handler: "next.main.handle" }],
  });
  await h.instance("a", img);
  await h.router.start();
  const bytes = (s: string) => new TextEncoder().encode(s);
  console.log(`halted: BEEF-one answered ${await ask(h, "/door1", bytes("BEEF-one"))}`);
  const stop = await ask(h, "/door1", bytes("FAIL-two"));
  console.log(`halted: FAIL-two answered ${stop}`);
  assert.match(stop, /ERR_CHAIN_STAGE/);
  const after = await ask(h, "/door1", bytes("BEEF-three"));
  console.log(`halted: BEEF-three answered ${after}`);
  assert.match(after, /ERR_HALTED|503/);
  console.log(`halted: /next/read/x answered ${await ask(h, "/next/read/x", {})}`);
  await h.router.settled();
});

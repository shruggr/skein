// The install's plan on an update (plan.ts planInstall with an app installed): the rows the INSTALLED
// manifest declared are replaced by the new manifest's — kept, removed, added, changed — and every other
// row is left, even one whose handler names the app (an image's root row: Open Exchange's swap pages are
// the image's `/` read row → amm.config.serve). Through the real kernel behind a router (testhost.ts).

import { test } from "node:test";
import assert from "node:assert/strict";
import * as fs from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { rowKey } from "../runtime/dispatch.ts";
import { viewOf } from "../testapps.ts";
import { imageTree, NEXT_APP, testHost } from "./testhost.ts";

type Row = Record<string, unknown>;

/** A copy of the test app (programs/test/next-app) named `name` at `dir`, its manifest passed through `edit`. */
async function appCopy(dir: string, name: string, edit: (m: { version: string; routes: Row[] }) => void = () => {}): Promise<void> {
  await fs.cp(NEXT_APP, dir, { recursive: true });
  const m = JSON.parse(await fs.readFile(join(dir, "etc/app.json"), "utf8")) as { version: string; routes: Row[] } & Row;
  const re = (x: unknown) => typeof x === "string" ? x.replace(/^(\/?)next([./]|$)/, `$1${name}$2`) : x;
  m.routes = m.routes.map((r) => Object.fromEntries(Object.entries(r).map(([k, v]) => [k, Array.isArray(v) ? v.map(re) : re(v)])));
  edit(m);
  await fs.writeFile(join(dir, "etc/app.json"), `${JSON.stringify({ ...m, name }, null, 2)}\n`);
}

test("an update replaces the rows the installed manifest declared (kept, dropped, added, changed); an image's root row naming the app's handler is left and still routes", async (t) => {
  const work = await fs.mkdtemp(join(tmpdir(), "skein-plan-"));
  t.after(() => fs.rm(work, { recursive: true, force: true }));
  const image = join(work, "image");
  await appCopy(join(image, "apps/one"), "one");
  // Root's own row in the image (etc/apps.json `routes`), as Open Exchange's swap image serves its pages: `/` → the app's handler.
  const foreign = { kind: "read", path: "/", prefix: true, role: "anyone", handler: "one.main.read" };
  await imageTree(image, { apps: ["apps/one"], appRoutes: [foreign] });
  const h = await testHost(t);
  await h.instance("a", image);
  await h.router.hydrate("a");
  await h.router.settled();
  const get = (path: string) => h.router.dispatch({ method: "GET", url: `${h.base}/@a${path}`, headers: {}, body: new Uint8Array() });
  const table = async () => { const v = await viewOf(h.router, "a"); try { return v.dispatch; } finally { v.close(); } };
  const before = await table();
  assert.ok(before.some((r) => rowKey(r) === rowKey(foreign as never)), "the image's root row is in the table");
  assert.equal((await get("/")).status, 200, "the root row answers before the update");

  // The update: keeps /one/user, drops /one/root, adds /one/extra, changes /one/admin (its role).
  const v2 = join(work, "one-v2");
  await appCopy(v2, "one", (m) => {
    m.version = "0.2.0";
    m.routes = m.routes.filter((r) => r.path !== "/one/root");
    for (const r of m.routes) if (r.path === "/one/admin") r.role = "user";
    m.routes.push({ kind: "request", path: "/one/extra", role: "user", handler: "one.main.handle" });
  });
  const plan = await h.install("a", v2);
  const routeOps = plan.requests.filter((r) => r.path === "/kernel/route").map((r) => { const b = r.body as { op: string; row: Row }; return `${b.op} ${b.row.path ?? b.row.name}`; });
  assert.deepEqual(routeOps, ["remove /one/root", "add /one/admin", "add /one/extra"], "only the app's own rows move");

  const after = await table();
  const at = (path: string) => after.find((r) => r.path === path);
  assert.ok(at("/"), "the image's root row naming one.main.read survives");
  assert.equal(at("/one/root"), undefined, "the dropped row is gone (a request there now falls to the `/` prefix row)");
  assert.equal(at("/one/admin")?.role, "user", "the changed row is the new one");
  assert.ok(at("/one/extra") && at("/one/user"), "the added row and the kept row are there");
  assert.equal(after.length, before.length, "one row dropped, one added");
  assert.equal((await get("/")).status, 200, "the root row still routes after the update");
  assert.equal((await h.request("a", "POST", "/one/extra", "x")).answer.status, 200, "the added row routes");
});

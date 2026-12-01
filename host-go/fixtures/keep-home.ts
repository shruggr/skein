// GH2's fixture capture (plan-go-host.md D GH2, I.4): a `--import` preload that edits nothing under
// src/. It copies each test router's home — its shared store (`store.sqlite`: the router's
// `sqliteStore`, else `<home>/instances.db`) and its `host.db` — with node:sqlite's `backup()` into
// `$SKEIN_HOME_DIR/<test>/`, `<test>` = the test file's stem and the copy's number in that run
// (first-cut-1, first-cut-2, …), once per router:
//   - at `Router.prototype.stop`, when the store is still there (a router stopped inside a test);
//   - at the end of each test (a root `afterEach`, which node:test runs BEFORE the test's own `after`
//     hooks), for every router that listened and has not been copied: testhost.ts registers the home's
//     removal before the router's stop, so by the time `stop` runs there the home is gone.
//
//   SKEIN_HOME_DIR=host-go/testdata/store node --experimental-strip-types --no-warnings \
//     --import ./host-go/fixtures/keep-home.ts --test src/host/first-cut.test.ts

import { existsSync, mkdirSync, rmSync } from "node:fs";
import { basename, join, resolve } from "node:path";
import { backup, DatabaseSync } from "node:sqlite";
import { afterEach } from "node:test";
import { Router } from "../../src/host/router.ts";

const OUT = process.env.SKEIN_HOME_DIR;
const file = process.argv.find((a) => a.endsWith(".test.ts"));
const stem = file ? basename(file, ".test.ts") : "run";
let n = 0;
const live = new Set<Router>();
const kept = new WeakSet<Router>();

async function keep(r: Router): Promise<void> {
  if (kept.has(r)) return;
  const storePath = r.o.sqliteStore ?? join(r.o.home ?? ".", "instances.db");
  if (!existsSync(storePath)) return;
  kept.add(r);
  live.delete(r);
  const dir = resolve(OUT!, `${stem}-${++n}`);
  rmSync(dir, { recursive: true, force: true });
  mkdirSync(dir, { recursive: true });
  const src = new DatabaseSync(storePath, { readOnly: true });
  try { await backup(src, join(dir, "store.sqlite")); } finally { src.close(); }
  await backup(r.o.db.db, join(dir, "host.db"));
  process.stderr.write(`keep-home: ${storePath} → ${dir}\n`);
}

if (OUT) {
  const listen = Router.prototype.listen;
  Router.prototype.listen = function (this: Router, ...a: Parameters<Router["listen"]>) {
    live.add(this);
    return listen.apply(this, a);
  } as Router["listen"];
  const stop = Router.prototype.stop;
  Router.prototype.stop = async function (this: Router): Promise<void> {
    await keep(this);
    return stop.call(this);
  };
  afterEach(async () => { for (const r of [...live]) await keep(r); });
}

// The store format of issue #30 (src/runtime/index-store.ts): a whole instance written by the Zig
// kernel through a router (testhost.ts: an instance from the default image, a directory imported by
// the owner's messages) read back through the index: the maps derived here are the kernel's, root for
// root; the Store questions answer. Moved unchanged from src/runtime/index-store.test.ts (WP-N0): it
// runs the Node server host, so it runs with `npm run test:node-host`, not `npm test` (OUT-OF-DATE.md).

import { test } from "node:test";
import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import { existsSync } from "node:fs";
import * as fs from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { fileURLToPath } from "node:url";
import type { CID } from "multiformats/cid";
import { KERNEL_BIN } from "./kernel.ts";
import { planDeploy } from "../client/admin.ts";
import { testHost } from "./testhost.ts";
import { collect } from "../testkit.ts";
import { fmt } from "../runtime/cid.ts";
import { buildTree, derive, MAPS, storeSpec } from "../runtime/index-store.ts";
import { openStoreFile } from "./stores.ts";

type IndexStore = ReturnType<typeof openStoreFile> & { state(): { cid: CID; log: CID | null; cursor: number; roots: Record<string, CID | null> } };

test("index store: a store the kernel wrote — every map derived here is the kernel's; the Store answers", { skip: !existsSync(KERNEL_BIN) && "kernel-zig not built" }, async (t) => {
  const dir = await fs.mkdtemp(join(tmpdir(), "skein-index-store-"));
  t.after(() => fs.rm(dir, { recursive: true, force: true }));
  await fs.mkdir(join(dir, "tree/src"), { recursive: true });
  await fs.writeFile(join(dir, "tree/src/a.txt"), "alpha\n");
  await fs.writeFile(join(dir, "tree/README"), "hello\n");
  // A store (a set of the host's SQLite database: what skein-dev and SKEIN_DB read): an instance from the default
  // image (one loader, SPEC 8), the directory imported by root's requests (objects, then head main).
  const h = await testHost(t);
  const alpha = await h.instance("alpha");
  await h.router.start();
  const p = await planDeploy(join(dir, "tree"), { identity: alpha }, { only: [] });
  for (const r of p.requests) await h.request("alpha", "POST", r.path, r.body);
  await h.router.settled();
  const w = { store: storeSpec(h.db.get("alpha")!) };

  const ix = openStoreFile(w.store, { readOnly: true }) as unknown as IndexStore;
  t.after(() => ix.close());
  assert.ok("state" in ix, "a set with the state pointer gets the index reader");

  // The derivation (index.zig's, done here): the same root for every map.
  const st = ix.state();
  const d = await derive(ix);
  for (const m of MAPS) assert.equal(String(buildTree(d.pairs[m]).root), String(st.roots[m]), `map ${m}`);

  // The Store questions.
  const log = await collect(ix.log.entries());
  assert.ok(log[0]!.entry.genesis, "entry 0 is the genesis");
  // SPEC 2: every other entry is a request (root's: the import and the head), with its door.
  assert.ok(log.slice(1).every((e) => !!(e.entry as unknown as { request?: unknown; door?: unknown }).request && !!(e.entry as unknown as { door?: unknown }).door), "every other entry is a request record with its door");
  assert.ok(log.length >= 3, `the genesis, the import and the head (${log.length})`);
  assert.equal(fmt((await ix.log.tip())!), fmt(st.log!));
  assert.equal(fmt(log.at(-1)!.cid), fmt(st.log!));
  assert.equal(await ix.live.cursor.get(), log.length, "every entry processed");
  assert.deepEqual((await collect(ix.log.entries(3))).map((e) => fmt(e.cid)), log.slice(3).map((e) => fmt(e.cid)));
  const all = await collect(ix.edges.query({ kind: "thread" }));
  for (const th of all) {
    const history = await collect(ix.chains.history(th));
    assert.ok(history[0]!.equals(th) && history.at(-1)!.equals(await ix.chains.tip(th)), "a chain runs from its origin to its tip");
    assert.ok((await ix.chains.originOf(history.at(-1)!)).equals(th));
  }
  assert.equal((await collect(ix.edges.query({ kind: "thread", state: ["waiting"] }))).length, 0, "nothing waits");
  assert.ok((await ix.findByPrefix("")).length > 0);
  const one = all[0];

  void one;
  // (skein-dev reads a store FILE, SKEIN_DB; skein next has no store file per instance — every instance is a set of
  // the host's database — so skein-dev is not exercised here: not in the first cut.)
  void spawnSync; void fileURLToPath;
});

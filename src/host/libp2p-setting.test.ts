// The host's libp2p setting per instance (STATUS 4 Q1, David 2026-11-14: "entirely up to the host
// configuration. That doesn't mean every instance has a provider either"): host.db `libp2p` `on` (a node even
// with no topic), `off` (none, even when its apps declare topics), unset (a node when they subscribe, beacon
// or take liveness). Router.declareP2P over a Loaded stand-in (no kernel), real libp2p nodes on loopback.

import { test } from "node:test";
import assert from "node:assert/strict";
import * as fs from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { PrivateKey } from "@bsv/sdk";
import { ephemeralWallet } from "../wallet.ts";
import { HostDb } from "./instances.ts";
import { main } from "./cli.ts";
import { Router } from "./router.ts";
import { Signer } from "./signer.ts";
import { HTTP_PROTOCOL } from "./p2p.ts";

async function host(t: { after(f: () => unknown): void }, o: { oneKey?: boolean } = {}) {
  const home = await fs.mkdtemp(join(tmpdir(), "skein-libp2p-setting-"));
  t.after(() => fs.rm(home, { recursive: true, force: true }));
  const db = new HostDb(join(home, "host.db"));
  const signer = new Signer(PrivateKey.fromRandom(), o.oneKey);
  const r = new Router({
    db, walletFor: () => ephemeralWallet(PrivateKey.fromRandom()), home, idleMs: 0, ledgerMs: 60_000,
    peerKeyFor: (h: string) => signer.peerKey(h), ...(o.oneKey ? { hostPeerKey: signer.hostPeerKey() } : {}),
    libp2p: { listen: ["/ip4/127.0.0.1/tcp/0"], bootstrap: [], dht: "off", relays: [], mdns: false },
  });
  t.after(async () => { await r.close(); db.close(); });
  const lines: string[] = [];
  (r.o as { log?: (s: string, l: string) => void }).log = (s, l) => lines.push(`[${s}] ${l}`);
  /** declareP2P as a load and the membership events call it: the row as loaded, the apps' subscriptions / beacons. */
  const declare = (handle: string, libp2p: "on" | "off" | null, topics: string[] = [], first = true) => {
    db.add(handle, { store: `sqlite:${join(home, "store.sqlite")}`, libp2p });
    const l = { row: db.get(handle)!, subs: topics.map((topic) => ({ app: "ovl", topic })), beacons: [], live: [] };
    return (r as unknown as { declareP2P(l: unknown, first?: boolean): Promise<void> }).declareP2P(l, first);
  };
  return { r, db, declare, lines };
}

test("libp2p setting (STATUS 4 Q1): unset — a node only for declared topics; on — a node with no topic, serving HTTP on /http/1.1; off — no node though its apps declare a topic", async (t) => {
  const { r, declare, lines } = await host(t);
  await declare("plain", null);
  assert.equal(r.p2p!.node("plain"), undefined, "unset, no topic: no node (as before)");
  await declare("topical", null, ["tm_a"]);
  assert.deepEqual(r.p2p!.served("topical"), { topics: ["tm_a"] }, "unset, a topic: a node subscribed to it");
  await declare("wanted", "on");
  assert.ok(r.p2p!.node("wanted"), "on, no topic: a node");
  assert.deepEqual(r.p2p!.served("wanted"), { topics: [] }, "no subscriptions");
  assert.ok(r.p2p!.handledProtocols("wanted").includes(HTTP_PROTOCOL), "every node serves /http/1.1");
  await declare("refused", "off", ["tm_a"]);
  assert.equal(r.p2p!.node("refused"), undefined, "off, a topic: no node");
  assert.ok(lines.some((l) => l.includes("[refused] libp2p: off by the host's setting")), "one line says why");
  // on, then its apps' last topic unsubscribed: the node stays (an empty config, not dropped).
  await declare("wanted", "on", ["tm_b"], false);
  assert.deepEqual(r.p2p!.served("wanted")?.topics, ["tm_b"]);
  await declare("wanted", "on", [], false);
  assert.ok(r.p2p!.node("wanted"), "on: the node outlives its last topic");
  // unset, last topic gone: dropped (as before).
  await declare("topical", null, [], false);
  assert.equal(r.p2p!.node("topical"), undefined);
});

test("libp2p setting, one-key mode (signer.ts): `on` joins the shared host node as one more handle; `off` simply does not join it", async (t) => {
  const { r, declare } = await host(t, { oneKey: true });
  await declare("tok", null, ["tm_a"]);
  await declare("swap", "on");
  await declare("quiet", "off", ["tm_a"]);
  assert.equal(r.p2p!.nodeCount(), 1, "one node: every instance's peer key is the one key's");
  assert.deepEqual(r.p2p!.handlesOn("tok").sort(), ["swap", "tok"], "on: a handle on the shared node (a direct connection reaches it by /@swap/… or the bare-host rules among the node's instances)");
  assert.equal(r.p2p!.node("quiet"), undefined, "off: not joined");
});

test("libp2p setting in host.db and `skein-host add --libp2p on|off|\"\"`: the column (an old file migrated), refused values, \"\" back to the default", async (t) => {
  const home = await fs.mkdtemp(join(tmpdir(), "skein-libp2p-cli-"));
  t.after(() => fs.rm(home, { recursive: true, force: true }));
  const { DatabaseSync } = await import("node:sqlite");
  const old = new DatabaseSync(join(home, "host.db"));
  old.exec("CREATE TABLE instances (handle TEXT PRIMARY KEY, domain TEXT NOT NULL DEFAULT 'localhost', identity TEXT, store TEXT NOT NULL, tree TEXT, status TEXT NOT NULL DEFAULT 'enabled', created_at TEXT NOT NULL)");
  old.exec("INSERT INTO instances (handle, store, created_at) VALUES ('a', 'sqlite:x', '2026-11-30T00:00:00Z')");
  old.close();
  const err: string[] = [], out: string[] = [];
  const env = { vars: { HOME: home, SKEIN_HOME: home, SKEIN_MASTER_KEY: "33".repeat(32) }, out: (l: string) => out.push(l), err: (l: string) => err.push(l) };
  const col = () => { const db = new HostDb(join(home, "host.db"), { readOnly: true }); try { return db.get("a")!.libp2p; } finally { db.close(); } };
  assert.equal(await main(["add", "a", "--libp2p", "on"], env), 0, err.join("\n"));
  assert.equal(col(), "on");
  assert.equal(await main(["add", "a", "--libp2p", "off"], env), 0);
  assert.equal(col(), "off");
  assert.equal(await main(["add", "a", "--domain", "example.com"], env), 0);
  assert.equal(col(), "off", "another field: kept");
  assert.equal(await main(["add", "a", "--libp2p", ""], env), 0);
  assert.equal(col(), null, "\"\": the default rule");
  assert.equal(await main(["add", "a", "--libp2p", "yes"], env), 2);
  assert.match(err.at(-1)!, /--libp2p: on \| off \| ""/);
  const db = new HostDb(join(home, "host.db"));
  t.after(() => db.close());
  assert.throws(() => db.add("a", { libp2p: "always" as never }), /libp2p: on \| off/);
});

// GH9's wire capture (plan-go-host-g3-g5.md D GH9): a `--import` preload that edits nothing under src/.
// It wraps P2PHost.prototype.fetch and records every sync request a host sends to a peer (POST
// /<app>/syncFrame) with its answer: the URL as given, method, headers, the frame, the status and the
// answer frame. At exit it writes host-go/testdata/overlaysync/wire.json. Run with the two-host sync test:
//
//   node --experimental-strip-types --no-warnings --import ./host-go/fixtures/sync-wire.ts \
//     --test src/host/sync-instances.test.ts

import { writeFileSync } from "node:fs";
import { join, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { P2PHost } from "../../src/host/p2p.ts";

const OUT = join(resolve(fileURLToPath(new URL(".", import.meta.url)), "../.."), "host-go/testdata/overlaysync/wire.json");
const sent: Array<Record<string, unknown>> = [];
const hex = (b: Uint8Array) => Buffer.from(b).toString("hex");

const orig = P2PHost.prototype.fetch;
P2PHost.prototype.fetch = async function (this: P2PHost, handle, peer, url, init = {}) {
  const r = await orig.call(this, handle, peer, url, init);
  if (typeof url === "string" && url.endsWith("/syncFrame")) {
    const answer = new Uint8Array(await r.clone().arrayBuffer());
    sent.push({
      url, method: init.method ?? "GET",
      headers: Object.fromEntries(new Headers(init.headers as HeadersInit)),
      frame: hex(init.body as Uint8Array), status: r.status, answer: hex(answer),
    });
  }
  return r;
} as typeof orig;

process.on("exit", () => {
  if (!sent.length) return;
  writeFileSync(OUT, JSON.stringify(sent, null, 1) + "\n");
  process.stderr.write(`sync-wire: ${sent.length} requests → ${OUT}\n`);
});

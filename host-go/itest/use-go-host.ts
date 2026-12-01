// The --import preload that points skein's own reference tests at the Go host (plan-go-host-g3-g5.md D "GH11"):
// a resolve hook (node:module registerHooks) that answers every import of src/host/testhost.ts with
// host-go/itest/gotesthost.ts — except gotesthost.ts's own import of it (the Node kind delegates to it). Nothing under
// src/ is edited. SKEIN_TEST_HOSTS (go | node, comma-separated, per testHost() call) picks the host; with `node` only,
// every testHost() is testhost.ts's own.
//
//   SKEIN_GO_HOST_BIN=host-go/bin/skein-host-linux-amd64 SKEIN_TEST_HOSTS=go node --experimental-strip-types \
//     --no-warnings --import ./host-go/itest/use-go-host.ts --test src/host/first-cut.test.ts

import { registerHooks } from "node:module";

const REAL = new URL("../../src/host/testhost.ts", import.meta.url).href;
const GO = new URL("./gotesthost.ts", import.meta.url).href;

registerHooks({
  resolve(specifier, context, nextResolve) {
    const r = nextResolve(specifier, context);
    if (r.url === REAL && context.parentURL !== GO) return { ...r, url: GO, shortCircuit: true };
    return r;
  },
});

# Out of date on `next`

The Node server host in this folder (`skein-host`: the router, the wasm and native kernel drivers, the
stores, p2p, the feeds) is not kept working on `next`. It stops being updated here: step 1 moves the
server host to Go, and the kernel's imports and the chain app change under it. The working Node host
is the released line: tag v0.9.1 (as of 2026-12-01).

Nothing here is deleted or moved. Its tests are not in `npm test`; `npm run test:node-host` still runs
them, and their result is recorded, not required. Whether it is archived or deleted is decided later,
once the Go slice is proven and it is known which TypeScript pieces the browser runtime reuses.

The TypeScript kernel glue, `kernel-zig/web/` (`kernel.js`, `store.js`, `kernel.d.ts`), IS kept in step
with the kernel for the browser: `kernel-zig/web/kernel.test.js` (in `npm test`) checks it against the
current wasm.

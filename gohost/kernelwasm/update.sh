#!/usr/bin/env bash
# Rebuild the wasm kernel from kernel-zig (the release build: a plain `zig build wasm` is a debug build) and refresh the committed copy gohost/kernelwasm/skein-kernel.wasm.
# Run it in the same commit as any change to the kernel, to the SDK modules it imports (cid, cbor, mst, brc100) or to the SDK's bsvz pin (kernelwasm_test.go fails on a stale copy).
set -euo pipefail
here="$(cd "$(dirname "$0")" && pwd)"
root="$(cd "$here/../.." && pwd)"
(cd "$root/kernel-zig" && mise exec -- zig build wasm --release)
cp "$root/kernel-zig/zig-out/wasm/skein-kernel.wasm" "$here/skein-kernel.wasm"
sha256sum "$here/skein-kernel.wasm"

#!/usr/bin/env bash
# Rebuild the chain module (kernel-app section 6) from kernel-zig (the release build: a plain `zig build chain` is a debug build) and refresh the committed copy gohost/chainwasm/skein-chain.wasm.
# Run it in the same commit as any change to its sources (kernel-zig/src: chain_module.zig, chain_methods.zig; the SDK's chain module; the bsvz pin in the SDK's build.zig.zon; chainwasm_test.go fails on a stale copy).
set -euo pipefail
here="$(cd "$(dirname "$0")" && pwd)"
root="$(cd "$here/../.." && pwd)"
(cd "$root/kernel-zig" && mise exec -- zig build chain --release)
cp "$root/kernel-zig/zig-out/chain/skein-chain.wasm" "$here/skein-chain.wasm"
sha256sum "$here/skein-chain.wasm"

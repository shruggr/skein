#!/usr/bin/env bash
# Rebuild skein's signer (plan-ka-signer) from kernel-zig (the release build: a plain `zig build signer` is a debug build) and refresh the committed copy gohost/signerwasm/skein-signer.wasm.
# Run it in the same commit as any change to its sources (kernel-zig/src: signer_module.zig, signer_ops.zig; the SDK's brc100 module; the bsvz pin in the SDK's build.zig.zon; signerwasm_test.go fails on a stale copy).
set -euo pipefail
here="$(cd "$(dirname "$0")" && pwd)"
root="$(cd "$here/../.." && pwd)"
(cd "$root/kernel-zig" && mise exec -- zig build signer --release)
cp "$root/kernel-zig/zig-out/signer/skein-signer.wasm" "$here/skein-signer.wasm"
sha256sum "$here/skein-signer.wasm"

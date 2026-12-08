#!/usr/bin/env bash
# Rebuild the BRC-103/104 library module (WP-Z1) from kernel-zig (the release build: a plain `zig build auth` is a debug build) and refresh the committed copy gohost/authwasm/skein-auth.wasm.
# Run it in the same commit as any change to its sources (kernel-zig/src: auth_module.zig, auth.zig, authfetch.zig, signer.zig, door.zig, json.zig, log.zig; the SDK's lib/brc100.zig; the bsvz pin in the SDK's build.zig.zon; authwasm_test.go fails on a stale copy).
set -euo pipefail
here="$(cd "$(dirname "$0")" && pwd)"
root="$(cd "$here/../.." && pwd)"
(cd "$root/kernel-zig" && mise exec -- zig build auth --release)
cp "$root/kernel-zig/zig-out/auth/skein-auth.wasm" "$here/skein-auth.wasm"
sha256sum "$here/skein-auth.wasm"

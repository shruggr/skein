#!/usr/bin/env bash
# Rebuild the fuel compiler (kernel-app fuel stage) from kernel-zig (`zig build fuel`: always the ReleaseSafe build) and refresh the committed copy gohost/fuelwasm/skein-fuel.wasm.
# Run it in the same commit as any change to its sources (kernel-zig/src: fuel_module.zig, wasm_fuel.zig; fuelwasm_test.go fails on a stale copy). Its bytes are its name (the raw CID an instance's `kernel/fuel` declares): a change makes another compiler, and the kernel's build-time constant changes with it (gohost/kernelwasm/update.sh in the same commit).
set -euo pipefail
here="$(cd "$(dirname "$0")" && pwd)"
root="$(cd "$here/../.." && pwd)"
(cd "$root/kernel-zig" && mise exec -- zig build fuel)
cp "$root/kernel-zig/zig-out/fuel/skein-fuel.wasm" "$here/skein-fuel.wasm"
sha256sum "$here/skein-fuel.wasm"

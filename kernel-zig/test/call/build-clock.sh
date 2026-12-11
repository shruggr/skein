#!/usr/bin/env bash
# Build the in-step clock probe into clock.wasm (committed; the Go host's tests and src/runtime_test.zig run it).
set -euo pipefail
cd "$(dirname "$0")"
mise exec -- zig build-exe clock.zig -target wasm32-wasi -O ReleaseSmall -fstrip -femit-bin=clock.wasm
rm -f clock.wasm.o

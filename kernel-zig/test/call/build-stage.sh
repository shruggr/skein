#!/usr/bin/env bash
# Build the chain stage's two stand-ins into chain.wasm (the app `chain`) and caller.wasm (the app
# `caller`), committed; src/runtime_test.zig's chain-stage tests run them. As build-next.sh: over the
# SDK's dag-cbor codec as the kernel's build fetched it (kernel-zig/zig-pkg/skein_sdk-*).
set -euo pipefail
cd "$(dirname "$0")"
sdk=$(ls -d ../../zig-pkg/skein_sdk-* | head -1)
for app in chain caller; do
  mise exec -- zig build-exe -target wasm32-wasi -O ReleaseSmall -fstrip \
    --dep cbor -Mroot=$app.zig \
    --dep cid -Mcbor="$sdk/src/cbor.zig" \
    -Mcid="$sdk/src/cid.zig" \
    -femit-bin=$app.wasm
  rm -f $app.wasm.o
done

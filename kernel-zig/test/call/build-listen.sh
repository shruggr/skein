#!/usr/bin/env bash
# Build the second test app (design 2e) into listen.wasm (committed; src/runtime_test.zig runs it), over
# the SDK's dag-cbor codec as the kernel's build fetched it (kernel-zig/zig-pkg/skein_sdk-*), or,
# with none fetched, the path dependency build.zig.zon names (`.skein_sdk = .{ .path = … }`).
set -euo pipefail
cd "$(dirname "$0")"
sdk=$(ls -d ../../zig-pkg/skein_sdk-* 2>/dev/null | head -1 || true)
if [ -z "$sdk" ]; then
  sdk=../../$(sed -n 's/.*\.skein_sdk = .{ \.path = "\([^"]*\)".*/\1/p' ../../build.zig.zon)
fi
mise exec -- zig build-exe -target wasm32-wasi -O ReleaseSmall -fstrip \
  --dep cbor -Mroot=listen.zig \
  --dep cid -Mcbor="$sdk/src/cbor.zig" \
  -Mcid="$sdk/src/cid.zig" \
  -femit-bin=listen.wasm
rm -f listen.wasm.o

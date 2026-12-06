#!/usr/bin/env bash
# Build the chain slice's fixture app into bin/txstatus.wasm (committed; src/runtime_test.zig boots
# this folder, README.md says how a host does), over the SDK's dag-cbor codec as the kernel's build
# fetched it (kernel-zig/zig-pkg/skein_sdk-*), or, with none fetched, the path dependency
# build.zig.zon names — as ../build-next.sh.
set -euo pipefail
cd "$(dirname "$0")"
sdk=$(ls -d ../../../zig-pkg/skein_sdk-* 2>/dev/null | head -1 || true)
if [ -z "$sdk" ]; then
  sdk=../../../$(sed -n 's/.*\.skein_sdk = .{ \.path = "\([^"]*\)".*/\1/p' ../../../build.zig.zon)
fi
mkdir -p bin
mise exec -- zig build-exe -target wasm32-wasi -O ReleaseSmall -fstrip \
  --dep cbor -Mroot=txstatus.zig \
  --dep cid -Mcbor="$sdk/src/cbor.zig" \
  -Mcid="$sdk/src/cid.zig" \
  -femit-bin=bin/txstatus.wasm
rm -f bin/txstatus.wasm.o

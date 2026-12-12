#!/usr/bin/env bash
# Build the chain slice's fixture app into bin/txstatus.wasm (committed; src/runtime_test.zig boots
# this folder, README.md says how a host does), over the SDK's dag-cbor codec and its chain package
# (the BEEF's one shape: chain.record.Object) as the kernel's build fetched it
# (kernel-zig/zig-pkg/skein_sdk-*), or, with none fetched, the path dependency build.zig.zon names —
# as ../build-next.sh — and bsvz as the kernel's build fetched it (kernel-zig/zig-pkg/bsvz-*). And
# the BEEF type module the submit row names, bin/beef.wasm: the SDK's (`zig build beef`), copied.
set -euo pipefail
cd "$(dirname "$0")"
sdk=$(ls -d ../../../zig-pkg/skein_sdk-* 2>/dev/null | head -1 || true)
if [ -z "$sdk" ]; then
  sdk=../../../$(sed -n 's/.*\.skein_sdk = .{ \.path = "\([^"]*\)".*/\1/p' ../../../build.zig.zon)
fi
bsvz=$(ls -d ../../../zig-pkg/bsvz-* | head -1)
mkdir -p bin
mise exec -- zig build-exe -target wasm32-wasi -O ReleaseSmall -fstrip \
  --dep cbor --dep chain -Mroot=txstatus.zig \
  --dep cid -Mcbor="$sdk/src/cbor.zig" \
  --dep bsvz --dep mst -Mchain="$sdk/chain/src/lib.zig" \
  --dep cbor --dep cid -Mmst="$sdk/src/mst.zig" \
  --dep bsvz -Mcid="$sdk/src/cid.zig" \
  -Mbsvz="$bsvz/src/lib.zig" \
  -femit-bin=bin/txstatus.wasm
rm -f bin/txstatus.wasm.o
(cd "$sdk" && mise exec -- zig build beef)
cp "$sdk/zig-out/bin/beef.wasm" bin/beef.wasm

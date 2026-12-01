#!/usr/bin/env bash
# GH1's fixtures (plan-go-host.md D "GH1", I.4), from the repo root's kernel build
# (kernel-zig/zig-out/web/skein-kernel.wasm: `cd kernel-zig && mise exec -- zig build web --release`):
#   1. the Node host's tests (and host-go/fixtures/scenarios.ts) run under record.ts: frames.bin and the
#      bundles of every machine, one case per host database;
#   2. calls.ts replays every case on kernel.js (equal to the live run, else it stops) and writes
#      calls.bin, replays.json, kjs-timings.json; traps.bin and kernel.sha256 once;
#   3. a case of at most 3 MB (the plan: ~2 MB) goes to host-go/testdata/kernel/<case>/ (committed), a larger one to
#      host-go/testdata/gen/kernel/<case>/ (ignored; the Go tests skip it when absent).
# The sibling apps first-cut and sync-instances need (../wt-skein-chain-next, ../wt-skein-overlay-next,
# ../wt-skein-mandala-next, ../skein-amm) are read as those tests read them.
#
#   host-go/fixtures/capture-kernel.sh [test file…]
set -euo pipefail
cd "$(dirname "$0")/../.."
tests=("$@")
if [ ${#tests[@]} -eq 0 ]; then
  tests=(src/host/request.test.ts src/host/plan.test.ts src/host/first-cut.test.ts src/host/sync-instances.test.ts host-go/fixtures/scenarios.ts)
fi
raw=$(mktemp -d "${TMPDIR:-/tmp}/skein-gh1-capture-XXXXXX")
trap 'rm -rf "$raw"' EXIT
for t in "${tests[@]}"; do
  echo "== $t"
  SKEIN_RECORD_DIR="$raw" node --experimental-strip-types --no-warnings --import ./host-go/fixtures/record.ts --test "$t" 2>&1 | grep -E '^ℹ (tests|pass|fail)' || true
done
node --experimental-strip-types --no-warnings host-go/fixtures/calls.ts "$raw" | grep -v '^engine text'
small=host-go/testdata/kernel
big=host-go/testdata/gen/kernel
mkdir -p "$small" "$big"
cp "$raw/traps.bin" "$raw/kernel.sha256" "$small/"
cp "$raw/kernel.sha256" "$big/"
for d in "$raw"/*/; do
  name=$(basename "$d")
  size=$(du -sb "$d" | cut -f1)
  if [ "$size" -le 3000000 ]; then dest="$small/$name"; else dest="$big/$name"; fi
  rm -rf "$small/$name" "$big/$name"
  cp -r "$d" "$dest"
  echo "$name $size -> $dest"
done

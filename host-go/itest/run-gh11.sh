#!/usr/bin/env bash
# GH11 (plan-go-host-g3-g5.md D "GH11"): the adapter's own tests (alone, against the stub of I.19), its self-test (the
# real Go executable through first-cut's steps that need no I.19 op and no chain service, beside the Node host), the
# whole suite through the hook on the Node host (SKEIN_TEST_HOSTS=node: unchanged), and the typecheck with src.
# Run from anywhere; exits non-zero on any failure. The kernel must be built (kernel-zig: zig build web --release).
set -euo pipefail
REPO="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$REPO"
host-go/scripts/build.sh
case "$(uname -m)" in x86_64) ARCH=amd64 ;; aarch64|arm64) ARCH=arm64 ;; *) ARCH="$(uname -m)" ;; esac
export SKEIN_GO_HOST_BIN="$REPO/host-go/bin/skein-host-$(uname -s | tr '[:upper:]' '[:lower:]')-$ARCH"
NODE=(node --experimental-strip-types --no-warnings)
"${NODE[@]}" --test host-go/itest/gotesthost.test.ts
"${NODE[@]}" --test host-go/itest/selftest-go.test.ts
SKEIN_TEST_HOSTS=node "${NODE[@]}" --import ./host-go/itest/use-go-host.ts --test 'src/**/*.test.ts'
npx tsc --noEmit -p host-go/itest/tsconfig.json
echo "GH11 GREEN"

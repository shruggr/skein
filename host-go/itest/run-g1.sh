#!/usr/bin/env bash
# Milestone G1 (plan-go-host-g1-g2.md G1): the builds, the TypeScript driver against the Node host and the Go host
# (SQLite and Pebble), then go-sdk's own client against both hosts. Run from anywhere; exits non-zero on any difference.
set -euo pipefail
REPO="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$REPO"
host-go/scripts/build.sh
(cd host-go && mise exec -- go build -o bin/gohost ./itest/gohost)
node --experimental-strip-types --no-warnings --import ./host-go/fixtures/pin-random.ts host-go/itest/drive-g1.ts
(cd host-go && G1_GOCLIENT=1 mise exec -- go test -count=1 -v ./itest/goclient/...)

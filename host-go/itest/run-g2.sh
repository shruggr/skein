#!/usr/bin/env bash
# Milestone G2 (plan-go-host-g1-g2.md G2): the builds, then first-cut's single-node cases (both of its tests) through
# the real paths against the Node host and the Go host (SQLite and Pebble), the TypeScript fakes as a separate process
# (fixtures/fakes.ts, started by the driver per host run). Run from anywhere; exits non-zero on any difference or failed
# case. Needs the chain app and the overlay (SKEIN_CHAIN_DIR / SKEIN_OVERLAY_DIR, default the sibling `next` worktrees).
set -euo pipefail
REPO="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$REPO"
host-go/scripts/build.sh
(cd host-go && mise exec -- go build -o bin/gohost ./itest/gohost)
node --experimental-strip-types --no-warnings --import ./host-go/fixtures/pin-random.ts host-go/itest/drive-g2.ts

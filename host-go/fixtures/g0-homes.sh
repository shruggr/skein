#!/usr/bin/env bash
# G0-INT's "a Go-written set replayed by the Node side → the same report" (plan-go-host.md D G0-INT):
#   1. package kernel's TestCases over SQLite keeps each case's Go-written store and Go's replay
#      reports (host-go/testdata/gen/g0/go-homes/<case>/store.sqlite, go-replays.json);
#   2. fixtures/replay-home.ts replays every instance set of each on kernel.js and compares (exit 1 on
#      a difference); host-go/g0 TestGoHomes compares them again.
# And kernel.js's reports for the Node-written homes (testdata/store: committed; testdata/gen/homes:
# keep-home.ts's) that host-go/g0 TestNodeHomes replays into fresh Go sets.
#
#   host-go/fixtures/g0-homes.sh
set -euo pipefail
cd "$(dirname "$0")/../.."
homes=host-go/testdata/gen/g0/go-homes
rm -rf "$homes"
mkdir -p "$homes"
(cd host-go && SKEIN_GH1_ENGINES=sqlite SKEIN_GH1_NOTRACE=1 SKEIN_G0_HOMES="$PWD/testdata/gen/g0/go-homes" \
  mise exec -- go test ./kernel/ -run 'TestCases' -count=1 -timeout 60m)
node --experimental-strip-types --no-warnings host-go/fixtures/replay-home.ts "$homes"/*
node --experimental-strip-types --no-warnings host-go/fixtures/replay-home.ts --out host-go/testdata/g0/node-homes host-go/testdata/store/*
if [ -d host-go/testdata/gen/homes ]; then
  node --experimental-strip-types --no-warnings host-go/fixtures/replay-home.ts --out host-go/testdata/gen/g0/node-homes host-go/testdata/gen/homes/*
fi

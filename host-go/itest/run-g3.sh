#!/usr/bin/env bash
# Milestone G3 (plan-go-host-g3-g5.md G3): a Go host and a Node host interoperate, both ways — skein's own two-host
# tests through the --import hook, UNEDITED, in every host mix (SKEIN_TEST_HOSTS: per test, host 1 then host 2):
#   src/host/sync-instances.test.ts (both key modes), src/host/http-direct.test.ts, src/host/bad-request.test.ts (one
#   host: the mix's first), src/host/p2p-fetch-failures.test.ts
#   tests 8-9 (+ its closing check), and the restart case host-go/itest/sync-restart.test.ts (~4 min per key mode: real
#   120 s beats). Logs and SKEIN_TEST_DUMP state dumps under $G3_OUT (default: a temp directory). Exits non-zero on any
#   failure; prints one line per run.
#
#   host-go/itest/run-g3.sh [mix …]        (default mixes: node,node go,go go,node node,go)
set -uo pipefail
REPO="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$REPO"
OUT="${G3_OUT:-$(mktemp -d -t skein-g3-XXXXXX)}"
mkdir -p "$OUT"
export SKEIN_GO_HOST_BIN="${SKEIN_GO_HOST_BIN:-host-go/bin/skein-host-linux-amd64}"
[ -x "$SKEIN_GO_HOST_BIN" ] || host-go/scripts/build.sh
mixes=("$@")
[ ${#mixes[@]} -gt 0 ] || mixes=(node,node go,go go,node node,go)
rc=0
run() { # tag mix args…
  local tag=$1 mix=$2; shift 2
  SKEIN_TEST_HOSTS="$mix" SKEIN_TEST_DUMP="$OUT/dump-$tag-${mix/,/-}" VERBOSE=1 SYNC_SENT=1 \
    node --experimental-strip-types --no-warnings --import ./host-go/itest/use-go-host.ts "$@" > "$OUT/$tag-${mix/,/-}.log" 2>&1
  local r=$?
  [ $r -eq 0 ] || rc=1
  echo "$tag $mix: rc=$r $(grep -E '^ℹ (pass|fail)' "$OUT/$tag-${mix/,/-}.log" | tr '\n' ' ')"
}
for mix in "${mixes[@]}"; do
  run sync-instances "$mix" --test src/host/sync-instances.test.ts
  run http-direct "$mix" --test src/host/http-direct.test.ts
  run bad-request "$mix" --test src/host/bad-request.test.ts
  run fetch-failures-8-9 "$mix" --test-name-pattern="^a real host|^the server side|^nothing left" --test src/host/p2p-fetch-failures.test.ts
  run sync-restart "$mix" --test host-go/itest/sync-restart.test.ts
done
echo "logs and dumps: $OUT"
exit $rc

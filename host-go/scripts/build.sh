#!/usr/bin/env bash
# The single-file build of skein-host (plan-go-host.md section S).
#
#   host-go/scripts/build.sh [<goos>/<goarch> ...]     default: this machine's
#
# 1. Copies the wasm kernel in: kernel-zig/zig-out/web/skein-kernel.wasm → host-go/kernelwasm/
#    (go:embed cannot reach outside the module; build it first: cd kernel-zig && zig build web --release),
#    and the default image: images/default → host-go/imagesdefault/default (a fresh copy each run).
#    `go vet`, `go test` and `go build` of host-go need these copies.
# 2. Builds cmd/skein-host for each target into host-go/bin/skein-host-<goos>-<goarch>[.exe], stripped,
#    cgo on (wasmtime's static library and SQLite are C): this machine's own target with its C compiler,
#    every other with `zig cc` (mise's zig) — Linux against glibc 2.28, Windows against MinGW, macOS
#    against zig's libSystem — and zig's libunwind for Linux and Windows.
# 3. Runs this machine's binary (`version`) and checks it carries the kernel it copied.
#
# Prints each target's result and size; exits non-zero when any target failed.
set -uo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"   # host-go/
REPO="$(cd "$HERE/.." && pwd)"
KERNEL="$REPO/kernel-zig/zig-out/web/skein-kernel.wasm"
OUT="$HERE/bin"

if [[ ! -f "$KERNEL" ]]; then
  echo "build.sh: $KERNEL is missing: cd kernel-zig && mise exec -- zig build web --release" >&2
  exit 1
fi
cp "$KERNEL" "$HERE/kernelwasm/skein-kernel.wasm"
KSUM="$(sha256sum "$KERNEL" | cut -d' ' -f1)"
echo "kernel: $KERNEL sha256:$KSUM"
# The default image (GH4: imagesdefault embeds it).
rm -rf "$HERE/imagesdefault/default"
cp -R "$REPO/images/default" "$HERE/imagesdefault/default"
echo "default image: $REPO/images/default → $HERE/imagesdefault/default"

NATIVE="$(cd "$HERE" && mise exec -- go env GOOS)/$(cd "$HERE" && mise exec -- go env GOARCH)"
TARGETS=("$@")
[[ ${#TARGETS[@]} -eq 0 ]] && TARGETS=("$NATIVE")

VERSION="$(git -C "$REPO" describe --always --dirty 2>/dev/null || echo dev)"
ZIG="$(cd "$REPO" && mise which zig 2>/dev/null || true)"
mkdir -p "$OUT"

declare -a SUMMARY
failed=0
for t in "${TARGETS[@]}"; do
  goos="${t%/*}" goarch="${t#*/}"
  exe="$OUT/skein-host-$goos-$goarch"
  [[ "$goos" == windows ]] && exe="$exe.exe"
  cc="" ldflags=""
  if [[ "$t" != "$NATIVE" ]]; then
    # unwind: wasmtime's static library is Rust, whose std needs the unwinder (_Unwind_*); gcc links
    # libgcc_s by itself, zig cc links its own libunwind only when asked. (macOS: in libSystem.)
    case "$t" in
      linux/amd64) triple=x86_64-linux-gnu.2.28 ldflags=-lunwind ;;
      linux/arm64) triple=aarch64-linux-gnu.2.28 ldflags=-lunwind ;;
      windows/amd64) triple=x86_64-windows-gnu ldflags=-lunwind ;;
      darwin/amd64) triple=x86_64-macos ;;
      darwin/arm64) triple=aarch64-macos ;;
      *) echo "build.sh: $t: no cross C target known (wasmtime-go ships libwasmtime.a for linux/amd64, linux/arm64, darwin/amd64, darwin/arm64, windows/amd64)" >&2
         SUMMARY+=("$t FAILED (unknown target)"); failed=1; continue ;;
    esac
    if [[ -z "$ZIG" ]]; then
      echo "build.sh: $t: no zig (mise) for the cross C compiler" >&2
      SUMMARY+=("$t FAILED (no zig)"); failed=1; continue
    fi
    cc="$ZIG cc -target $triple"
  fi
  echo "== $t${cc:+ (CC=$cc)}"
  if (cd "$HERE" && env CGO_ENABLED=1 GOOS="$goos" GOARCH="$goarch" ${cc:+"CC=$cc"} ${ldflags:+"CGO_LDFLAGS=$ldflags"} \
        mise exec -- go build -trimpath -ldflags "-s -w -X main.version=$VERSION" -o "$exe" ./cmd/skein-host); then
    size="$(stat -c %s "$exe")"
    SUMMARY+=("$t built $exe $size bytes ($(( size / 1048576 )) MiB)")
  else
    SUMMARY+=("$t FAILED (see the output above)"); failed=1; continue
  fi
  if [[ "$t" == "$NATIVE" ]]; then
    out="$("$exe" version 2>&1)"; rc=$?
    echo "$out"
    if [[ $rc -ne 0 ]] || ! grep -q "kernel sha256:$KSUM " <<<"$out"; then
      SUMMARY+=("$t RUN FAILED: not the kernel sha256:$KSUM (exit $rc)"); failed=1
    else
      SUMMARY+=("$t ran: version printed, kernel sha256:$KSUM")
    fi
  fi
done

echo "== summary"
printf '%s\n' "${SUMMARY[@]}"
exit $failed

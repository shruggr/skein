# host-go — the Go host runtime

The skein host in Go, beside the Node host (`src/`) and the kernel (`kernel-zig/`): another host runtime
for the same wasm kernel. Its point is ONE EXECUTABLE per platform — the kernel, wasmtime and SQLite
compiled in. The plan is `plans/skein-next/plan-go-host.md` (agent-env); this folder is at milestone
G0: the module, the codecs, the build, and (from the other G0 packages) the kernel driver and the
store.

Module `github.com/shruggr/skein/host-go`, Go 1.27 through mise (`go = "1.27.2"` in the repo's
`mise.toml`); cgo on (wasmtime's static library, SQLite).

| package | what |
|---|---|
| `cbor` | strict DAG-CBOR `Encode`/`Decode`, `CID` (`Parse`, `String`, `OfDagCbor`, `OfRaw`, `OfGitRaw`), `TreeHash` (a directory's git tree id, as `src/dev/scan.ts` over `src/runtime/tree.ts`) |
| `kernelwasm` | the wasm kernel embedded (`Bytes()`; `SKEIN_KERNEL_WASM` names a file that replaces it) |
| `cmd/skein-host` | the executable; at G0 a stub: `skein-host version` prints its version, the embedded kernel's SHA-256, wasmtime's and SQLite's versions |

## Build

```sh
cd kernel-zig && mise exec -- zig build web --release && cd ..   # the kernel the binary embeds
host-go/scripts/build.sh                                          # this machine's target
host-go/scripts/build.sh linux/amd64 linux/arm64 windows/amd64 darwin/arm64 darwin/amd64
```

`build.sh` first copies `kernel-zig/zig-out/web/skein-kernel.wasm` into `kernelwasm/` (go:embed cannot
reach outside the module; the copy is not committed). **`go vet`, `go test` and `go build` need that
copy: run `build.sh` once in a fresh checkout.** Binaries go to `host-go/bin/`. Cross targets are built
with `zig cc` (mise's zig): Linux against glibc 2.28, Windows against MinGW. macOS does not link yet
(see the build log).

## Test

```sh
node --experimental-strip-types --no-warnings host-go/fixtures/golden.ts   # from the repo root
cd host-go && mise exec -- go vet ./... && mise exec -- go test ./cbor/... ./kernelwasm/...
```

`fixtures/golden.ts` writes `testdata/cbor/*.json` through the Node host's own functions (request records
of each signature scheme, the chain/proof/status events, kernel frames, a genesis and its entry, the
install plan's records, CIDs, tree ids, and inputs that are not strict DAG-CBOR); the Go tests match
every encoding byte for byte. The tree vectors of `../wt-skein-chain-next` and `../wt-skein-overlay-next`
(worktrees beside this one) are skipped when those are absent, and must be regenerated when they move.

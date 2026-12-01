// skein-host — the Go host runtime (plan-go-host.md section S). At G0 a stub: it embeds the wasm
// kernel and links wasmtime and SQLite, to prove the single executable builds and runs for each
// target. `skein-host version` prints its version, the embedded kernel's SHA-256, wasmtime's version
// (the kernel validated by it) and SQLite's.
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"runtime"
	"runtime/debug"

	"github.com/bytecodealliance/wasmtime-go/v51"
	"github.com/mattn/go-sqlite3"

	"github.com/shruggr/skein/host-go/kernelwasm"
)

// version is set by scripts/build.sh (-ldflags "-X main.version=…": the skein commit it was built at).
var version = "dev"

const wasmtimeModule = "github.com/bytecodealliance/wasmtime-go/v51"

func main() {
	if len(os.Args) != 2 || os.Args[1] != "version" {
		fmt.Fprintln(os.Stderr, "usage: skein-host version   (G0: the stub; the host comes in later milestones)")
		os.Exit(2)
	}
	if err := printVersion(); err != nil {
		fmt.Fprintln(os.Stderr, "skein-host:", err)
		os.Exit(1)
	}
}

func printVersion() error {
	k := kernelwasm.Bytes()
	sum := sha256.Sum256(k)
	from := "embedded"
	if p := os.Getenv(kernelwasm.Env); p != "" {
		from = kernelwasm.Env + "=" + p
	}
	// wasmtime linked and working: the kernel validated by it.
	if err := wasmtime.ModuleValidate(wasmtime.NewEngine(), k); err != nil {
		return fmt.Errorf("the kernel does not validate under wasmtime: %w", err)
	}
	wt := "unknown"
	if bi, ok := debug.ReadBuildInfo(); ok {
		for _, d := range bi.Deps {
			if d.Path == wasmtimeModule {
				wt = d.Version
			}
		}
	}
	lib, _, src := sqlite3.Version()
	fmt.Printf("skein-host %s (%s/%s, %s)\n", version, runtime.GOOS, runtime.GOARCH, runtime.Version())
	fmt.Printf("kernel sha256:%s %d bytes (%s; valid under wasmtime)\n", hex.EncodeToString(sum[:]), len(k), from)
	fmt.Printf("wasmtime %s (wasmtime-go)\n", wt)
	fmt.Printf("sqlite %s (%s)\n", lib, src)
	return nil
}

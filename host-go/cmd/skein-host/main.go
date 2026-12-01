// skein-host — the Go host runtime (plan-go-host.md section S). At G0 a stub: it embeds the wasm
// kernel and links wasmtime and SQLite, to prove the single executable builds and runs for each
// target. `skein-host version` prints its version, the embedded kernel's SHA-256, wasmtime's version
// (the kernel validated by it), SQLite's and Pebble's (a pointer written and read back in a
// temporary directory: the engine linked and working).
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
	"github.com/shruggr/skein/host-go/store/pebble"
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
	peb, err := pebbleWorks()
	if err != nil {
		return fmt.Errorf("pebble: %w", err)
	}
	lib, _, src := sqlite3.Version()
	fmt.Printf("skein-host %s (%s/%s, %s)\n", version, runtime.GOOS, runtime.GOARCH, runtime.Version())
	fmt.Printf("kernel sha256:%s %d bytes (%s; valid under wasmtime)\n", hex.EncodeToString(sum[:]), len(k), from)
	fmt.Printf("wasmtime %s (wasmtime-go)\n", wt)
	fmt.Printf("sqlite %s (%s)\n", lib, src)
	fmt.Printf("pebble %s (%s)\n", peb, "a pointer written and read back")
	return nil
}

// pebbleWorks: Pebble opened in a temporary directory, a pointer set and read back.
func pebbleWorks() (string, error) {
	dir, err := os.MkdirTemp("", "skein-host-pebble-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	e, err := pebble.Open(dir)
	if err != nil {
		return "", err
	}
	defer e.Close()
	s, err := e.Set("version", false)
	if err != nil {
		return "", err
	}
	if err := s.SetPointer("p", []byte{1, 2, 3}); err != nil {
		return "", err
	}
	if c, ok, err := s.Pointer("p"); err != nil || !ok || string(c) != "\x01\x02\x03" {
		return "", fmt.Errorf("the pointer read back as %x %v %v", c, ok, err)
	}
	return pebble.Version, nil
}

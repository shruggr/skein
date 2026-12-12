package chaintest

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
	"github.com/tetratelabs/wazero/imports/wasi_snapshot_preview1"
	"github.com/tetratelabs/wazero/sys"
)

// BeefTypeWasm: the BEEF type module (the SDK's, as the kernel's fixture beefsdk carries it:
// kernel-zig/test/call/beefsdk/bin/beef.wasm): its bytes.
func BeefTypeWasm(t testing.TB) []byte {
	t.Helper()
	_, here, _, _ := runtime.Caller(0)
	b, err := os.ReadFile(filepath.Join(filepath.Dir(here), "..", "..", "..", "kernel-zig", "test", "call", "beefsdk", "bin", "beef.wasm"))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// Object: the BEEF OBJECT a BEEF's wire bytes make, as dag-cbor — what the chain's check
// (`chain.check` {beef: <object>}) takes. Made by the SDK's BEEF type module itself (BeefTypeWasm):
// its `map` of the bytes, then its `hydrate` of what map answered, each run here as the kernel runs
// a type module (a WASI command whose only skein import is its input). Nothing of the BEEF's shape
// is written in Go. Bytes the type refuses fail the test.
func Object(t testing.TB, beef []byte) dagcbor.Raw {
	t.Helper()
	wasm := BeefTypeWasm(t)
	mapped, err := runType(wasm, dagcbor.MustEncode(map[string]any{"op": "map", "body": beef}))
	if err != nil {
		t.Fatal(err)
	}
	fs, err := dagcbor.Fields(mapped)
	if err != nil {
		t.Fatal(err)
	}
	if fs["refuse"] != nil {
		t.Fatalf("the BEEF type refuses the bytes: %x", []byte(fs["refuse"]))
	}
	hydrated, err := runType(wasm, dagcbor.MustEncode(map[string]any{"op": "hydrate", "stored": fs["stored"], "blocks": fs["blocks"]}))
	if err != nil {
		t.Fatal(err)
	}
	hs, err := dagcbor.Fields(hydrated)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(hs["bytes"], dagcbor.MustEncode(beef)) {
		t.Fatal("the BEEF type's hydrate does not give the bytes back")
	}
	return hs["object"]
}

// runType: one run of a type module on `in` (dag-cbor): its stdout.
func runType(wasm, in []byte) ([]byte, error) {
	ctx := context.Background()
	r := wazero.NewRuntime(ctx)
	defer r.Close(ctx)
	wasi_snapshot_preview1.MustInstantiate(ctx, r)
	var pending []byte
	write := func(m api.Module, b []byte, out, capacity uint32) int32 {
		if uint32(len(b)) <= capacity {
			m.Memory().Write(out, b)
		} else {
			pending = b
		}
		return int32(len(b))
	}
	_, err := r.NewHostModuleBuilder("skein").
		NewFunctionBuilder().WithFunc(func(_ context.Context, m api.Module, out, capacity uint32) int32 {
		return write(m, in, out, capacity)
	}).Export("input").
		NewFunctionBuilder().WithFunc(func(_ context.Context, m api.Module, out, capacity uint32) int32 {
		return write(m, pending, out, capacity)
	}).Export("take").
		NewFunctionBuilder().WithFunc(func(_ context.Context, m api.Module, out, capacity uint32) int32 {
		return write(m, nil, out, capacity)
	}).Export("error").
		Instantiate(ctx)
	if err != nil {
		return nil, err
	}
	var stdout, stderr bytes.Buffer
	_, err = r.InstantiateWithConfig(ctx, wasm, wazero.NewModuleConfig().WithStdout(&stdout).WithStderr(&stderr).WithName("type"))
	var exit *sys.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 0 {
		err = nil
	}
	if err != nil {
		return nil, errors.Join(err, errors.New(stderr.String()))
	}
	return stdout.Bytes(), nil
}

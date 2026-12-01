package kernelwasm

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

// The embedded kernel is the one kernel-zig built (kernel-zig/zig-out/web/skein-kernel.wasm).
func TestEmbeddedIsTheBuiltKernel(t *testing.T) {
	t.Setenv(Env, "")
	built, err := os.ReadFile("../../kernel-zig/zig-out/web/skein-kernel.wasm")
	if err != nil {
		t.Fatalf("no built kernel to compare with (cd kernel-zig && zig build web --release): %v", err)
	}
	if !bytes.Equal(Bytes(), built) {
		t.Fatal("the embedded kernel is not kernel-zig/zig-out/web/skein-kernel.wasm: run scripts/build.sh again")
	}
	if !bytes.HasPrefix(Bytes(), []byte("\x00asm")) {
		t.Fatal("not a wasm module")
	}
}

func TestOverride(t *testing.T) {
	p := filepath.Join(t.TempDir(), "k.wasm")
	if err := os.WriteFile(p, []byte("\x00asmother"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv(Env, p)
	if string(Bytes()) != "\x00asmother" {
		t.Fatal("SKEIN_KERNEL_WASM not honoured")
	}
	t.Setenv(Env, filepath.Join(t.TempDir(), "absent.wasm"))
	defer func() {
		if recover() == nil {
			t.Fatal("no panic for an unreadable SKEIN_KERNEL_WASM")
		}
	}()
	Bytes()
}

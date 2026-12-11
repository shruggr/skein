package fuel_test

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/shruggr/skein/gohost/engine/enginetest"
	"github.com/shruggr/skein/gohost/fuel"
	"github.com/shruggr/skein/gohost/fuelwasm"
)

// The kernel's test programs (kernel-zig/test/call, test/fuel).
func programs(t *testing.T) map[string][]byte {
	t.Helper()
	out := map[string][]byte{}
	for _, dir := range []string{"call", "fuel"} {
		p := filepath.Join("..", "..", "kernel-zig", "test", dir)
		es, err := os.ReadDir(p)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range es {
			if strings.HasSuffix(e.Name(), ".wasm") {
				b, err := os.ReadFile(filepath.Join(p, e.Name()))
				if err != nil {
					t.Fatal(err)
				}
				out[dir+"/"+e.Name()] = b
			}
		}
	}
	if len(out) < 3 {
		t.Fatalf("%d test programs", len(out))
	}
	return out
}

// skein's compiler counts every test program to code that compiles and exports its counter; the same
// code counts to the same bytes every time and on every backend (the kernel's own native test,
// kernel-zig/src/fuel_module_test.zig, shows those bytes are wasm_fuel's); its name is its raw CID.
func TestCountsTheTestPrograms(t *testing.T) {
	progs := programs(t)
	first := map[string][]byte{}
	for _, b := range enginetest.Backends() {
		t.Run(b.Name, func(t *testing.T) {
			rt := b.New()
			defer rt.Close()
			c, err := fuel.New(rt, fuelwasm.Bytes())
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			if !bytes.Equal(c.Name(), fuelwasm.CID()) || !bytes.Equal(c.Name(), fuel.RawCID(fuelwasm.Bytes())) {
				t.Fatalf("name %x, want %x", c.Name(), fuelwasm.CID())
			}
			for name, code := range progs {
				counted, refused, err := c.Count(code)
				if err != nil || refused != "" {
					t.Fatalf("%s: %v %q", name, err, refused)
				}
				again, _, _ := c.Count(code)
				if !bytes.Equal(counted, again) {
					t.Fatalf("%s: counted twice, two answers", name)
				}
				if f, ok := first[name]; ok && !bytes.Equal(f, counted) {
					t.Fatalf("%s: another backend counted other bytes", name)
				}
				first[name] = counted
				m, err := rt.Compile(counted)
				if err != nil {
					t.Fatalf("%s: the counted code does not compile: %v", name, err)
				}
				m.Close()
			}
		})
	}
}

// A module the compiler cannot count gets the compiler's refusal, a text; a compiler module that imports
// anything is refused.
func TestRefusals(t *testing.T) {
	for _, b := range enginetest.Backends() {
		t.Run(b.Name, func(t *testing.T) {
			rt := b.New()
			defer rt.Close()
			c, err := fuel.New(rt, fuelwasm.Bytes())
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			tagged := []byte{0, 0x61, 0x73, 0x6d, 1, 0, 0, 0, 1, 4, 1, 0x60, 0, 0, 13, 3, 1, 0, 0}
			if _, refused, err := c.Count(tagged); err != nil || refused != "a wasm feature the fuel compiler does not count (exceptions, GC, typed function references, memory64, components)" {
				t.Fatalf("%q %v", refused, err)
			}
			if _, refused, err := c.Count([]byte("not wasm")); err != nil || refused != "malformed module" {
				t.Fatalf("%q %v", refused, err)
			}
			if _, err := fuel.New(rt, enginetest.EmptyModule()); err == nil || !strings.Contains(err.Error(), "imports") {
				t.Fatalf("a compiler with an import: %v", err)
			}
		})
	}
}

package kernel

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/bytecodealliance/wasmtime-go/v51"

	"github.com/shruggr/skein/host-go/store"
)

func memEngine(t testing.TB) store.Engine {
	e, err := store.Open("mem:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.Close() })
	return e
}

// TestEngineTexts: the app engine's outcome and engine error for hand-built modules (the kernel's
// own trap cases, kernel-zig/src/tests.zig; two link failures) equal kernel.js's on V8
// (testdata/kernel/traps.bin, written by fixtures/calls.ts) — the trap translation (plan L.1).
func TestEngineTexts(t *testing.T) {
	wasm := kernelWasm(t)
	b, err := os.ReadFile(filepath.Join(caseRoots[0], "traps.bin"))
	if err != nil {
		t.Fatal(err)
	}
	vecs, err := readLp(b)
	if err != nil {
		t.Fatal(err)
	}
	e, err := NewEngine(wasm, EngineOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	for _, v := range vecs {
		i, err := e.newInstance(map[uint32]Store{}, Hooks{})
		if err != nil {
			t.Fatal(err)
		}
		mod := v["module"].([]byte)
		var code int32
		h := i.compile(mod, sum256(mod), nil)
		if h < 0 {
			code = -100
		} else if id, th := i.instantiate(i.st, h); th != nil {
			t.Fatalf("%s: instantiate threw %s", v["name"], th.msg)
		} else if id < 0 {
			code = -101
		} else {
			var th *thrown
			if code, th = i.run(i.st, id, false, v["entry"].(string)); th != nil {
				t.Fatalf("%s: run threw %s", v["name"], th.msg)
			}
		}
		want := v["error"].(string)
		if int64(code) != asInt(v["code"]) || i.engineErr != want {
			t.Errorf("%s: go %d %q, node %d %q", v["name"], code, i.engineErr, asInt(v["code"]), want)
		} else {
			t.Logf("%s: %d %q (equal)", v["name"], code, want)
		}
		i.Close()
	}
}

// TestEngineCompileText: plan L.6 — a module that fails to compile is described in wasmtime's
// words, not V8's (kernel.js hands the kernel `new WebAssembly.Module`'s CompileError message).
// Not equal by design; shown, so the difference is recognised.
func TestEngineCompileText(t *testing.T) {
	e, err := NewEngine(kernelWasm(t), EngineOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	i, err := e.newInstance(map[uint32]Store{}, Hooks{})
	if err != nil {
		t.Fatal(err)
	}
	defer i.Close()
	bad := []byte{0, 'a', 's', 'm', 1, 0, 0, 0, 0x01}
	if h := i.compile(bad, sum256(bad), nil); h != -1 {
		t.Fatalf("a malformed module compiled: %d", h)
	}
	t.Logf("wasmtime's text for a malformed module (V8 says a CompileError of its own): %q", i.engineErr)
}

// TestRelaxedSIMD: plan L.5 — every wasm module in the corpus (the raw blocks of every bundle)
// validated with relaxed SIMD off; one that needs it is reported.
func TestRelaxedSIMD(t *testing.T) {
	cfg := wasmtime.NewConfig()
	cfg.SetWasmRelaxedSIMD(false)
	eng := wasmtime.NewEngineWithConfig(cfg)
	defer eng.Close()
	seen := map[[32]byte]bool{}
	n, invalid := 0, 0
	for _, root := range caseRoots {
		_ = filepath.Walk(root, func(p string, fi os.FileInfo, err error) error {
			if err != nil || fi.IsDir() || !strings.HasSuffix(p, ".bundle") {
				return nil
			}
			b, err := os.ReadFile(p)
			if err != nil {
				return nil
			}
			blocks, _, err := parseBundle(b)
			if err != nil {
				return nil
			}
			for _, data := range blocks {
				if !bytes.HasPrefix(data, []byte{0, 'a', 's', 'm'}) {
					continue
				}
				sum := sum256(data)
				if seen[sum] {
					continue
				}
				seen[sum] = true
				n++
				if err := wasmtime.ModuleValidate(eng, data); err != nil {
					invalid++
					t.Errorf("module %x (%d bytes, in %s) does not validate without relaxed SIMD: %v", sum[:8], len(data), p, err)
				}
			}
			return nil
		})
	}
	if n == 0 {
		t.Fatal("no modules found")
	}
	t.Logf("relaxed-SIMD scan: %d distinct modules, %d need relaxed SIMD", n, invalid)
}

// TestSpikeFixture: the spike's proof (wt-skein-go-spike/gohost-spike/fixture: one captured COMMIT
// on the kernel of that time) re-run on this driver and wasmtime-go v51: the reply and the set
// after equal Node's. Skipped when the spike's worktree is not beside this one.
func TestSpikeFixture(t *testing.T) {
	dir := os.Getenv("SKEIN_GH1_SPIKE")
	if dir == "" {
		dir = "../../../wt-skein-go-spike"
	}
	fx := filepath.Join(dir, "gohost-spike/fixture")
	wasm, err := os.ReadFile(filepath.Join(dir, "kernel-zig/zig-out/web/skein-kernel.wasm"))
	if err != nil {
		t.Skipf("the spike is not here (%v)", err)
	}
	read := func(n string) []byte {
		b, err := os.ReadFile(filepath.Join(fx, n))
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	e, err := NewEngine(wasm, EngineOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	eng := memEngine(t)
	if err := store.ReadBundle(eng, "a", read("before.bundle")); err != nil {
		t.Fatal(err)
	}
	s, err := eng.Set("a", false)
	if err != nil {
		t.Fatal(err)
	}
	i, err := e.Open(s, Hooks{})
	if err != nil {
		t.Fatal(err)
	}
	defer i.Close()
	if _, err := i.Start(); err != nil {
		t.Fatal(err)
	}
	if _, err := i.Drain(); err != nil {
		t.Fatal(err)
	}
	reply, err := i.Call(read("frame.cbor"))
	if err != nil {
		t.Fatal(err)
	}
	if want := read("node-reply.cbor"); !bytes.Equal(reply, want) {
		t.Fatalf("the reply differs:\n  go:   %s\n  node: %s", hx(reply), hx(want))
	}
	want, _ := bundleContent(read("node-after.bundle"))
	got, err := (&engineSets{e: eng}).content("a")
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("the set after differs: %s", firstDiff(got, want))
	}
	t.Logf("the spike's COMMIT: reply and set equal to Node's (%d lines)", strings.Count(got, "\n"))
}

// TestRunner: calls through a Runner are taken one at a time in arrival order on its goroutine,
// answer as the Instance does, and nothing is taken after Stop.
func TestRunner(t *testing.T) {
	wasm := kernelWasm(t)
	dir := filepath.Join(caseRoots[0], "plan-1")
	b, err := os.ReadFile(filepath.Join(dir, "m2", "before.bundle"))
	if err != nil {
		t.Fatal(err)
	}
	e, err := NewEngine(wasm, EngineOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	e1, e2 := memEngine(t), memEngine(t)
	if err := store.ReadBundle(e1, "a", b); err != nil {
		t.Fatal(err)
	}
	if err := store.ReadBundle(e2, "a", b); err != nil {
		t.Fatal(err)
	}
	s1, _ := e1.Set("a", false)
	s2, _ := e2.Set("a", false)
	direct, err := e.Open(s1, Hooks{})
	if err != nil {
		t.Fatal(err)
	}
	defer direct.Close()
	want, err := direct.State()
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var order []int
	r, err := e.Run(s2, Hooks{})
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for k := 0; k < 20; k++ {
		k := k
		wg.Add(1)
		go func() {
			defer wg.Done()
			got, err := r.Do(func(i *Instance) ([]byte, error) {
				mu.Lock()
				order = append(order, k)
				mu.Unlock()
				return i.State()
			})
			if err != nil || !bytes.Equal(got, want) {
				t.Errorf("call %d: %v %s", k, err, hx(got))
			}
		}()
	}
	wg.Wait()
	if len(order) != 20 {
		t.Fatalf("%d calls ran", len(order))
	}
	if err := r.Stop(); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Do(func(i *Instance) ([]byte, error) { return nil, nil }); !errors.Is(err, ErrStopped) {
		t.Fatalf("after Stop: %v", err)
	}
	// Arrival order: calls queued while one runs are taken in the order they arrived.
	sb, _ := memEngine(t).Set("b", false)
	r2, err := e.Run(sb, Hooks{})
	if err != nil {
		t.Fatal(err)
	}
	gate, running := make(chan struct{}), make(chan struct{})
	go func() { _, _ = r2.Do(func(*Instance) ([]byte, error) { close(running); <-gate; return nil, nil }) }()
	<-running
	var seq []int
	var wg2 sync.WaitGroup
	for k := 0; k < 5; k++ {
		k := k
		wg2.Add(1)
		go func() {
			defer wg2.Done()
			_, _ = r2.Do(func(*Instance) ([]byte, error) { seq = append(seq, k); return nil, nil })
		}()
		for r2.Pending() != k+2 { // the gated job running, k+1 queued
			runtime.Gosched()
		}
	}
	close(gate)
	wg2.Wait()
	if fmt.Sprint(seq) != "[0 1 2 3 4]" {
		t.Fatalf("taken in %v", seq)
	}
	_ = r2.Stop()
}

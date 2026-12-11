package kernel

import (
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ipfs/go-cid"

	"github.com/shruggr/skein/gohost/engine/enginetest"
	"github.com/shruggr/skein/gohost/fuelwasm"
	"github.com/shruggr/skein/gohost/kernelwasm"
	"github.com/shruggr/skein/gohost/store"
	"github.com/shruggr/skein/gohost/store/mem"
)

// BenchmarkKernel: the engine path, on each backend, at 1, 2, 4, 8 goroutines (each goroutine its
// own Kernel and its own instance): compile the kernel, instantiate a kernel, a writer open + close,
// an empty program call, a real program call (kernel-zig/test/call/next.wasm `pass`, a 16 MiB
// memory). Every case reports ops/s (all goroutines together) beside ns/op.
//
//	go test -run '^$' -bench . -benchtime 2s ./kernel/              (wazero)
//	go test -tags wasmtime -run '^$' -bench . -benchtime 2s ./kernel/ (wazero and wasmtime)
func BenchmarkKernel(b *testing.B) {
	next := readFile(b, "kernel-zig/test/call/next.wasm")
	for _, be := range enginetest.Backends() {
		b.Run(be.Name, func(b *testing.B) {
			e, err := NewEngine(be.New(), kernelwasm.Bytes(), fuelwasm.Bytes())
			if err != nil {
				b.Fatal(err)
			}
			defer e.Close()
			for _, g := range []int{1, 2, 4, 8} {
				b.Run(fmt.Sprintf("compile/g=%d", g), func(b *testing.B) {
					par(b, g, func(int) func() {
						return func() {
							e2, err := NewEngine(be.New(), kernelwasm.Bytes(), fuelwasm.Bytes())
							if err != nil {
								panic(err)
							}
							e2.Close()
						}
					})
				})
				b.Run(fmt.Sprintf("instantiate/g=%d", g), func(b *testing.B) {
					par(b, g, func(int) func() {
						return func() {
							k, err := e.NewKernel()
							if err != nil {
								panic(err)
							}
							k.Discard()
						}
					})
				})
				b.Run(fmt.Sprintf("open-close/g=%d", g), func(b *testing.B) {
					s := mem.New()
					par(b, g, func(i int) func() {
						k, _ := opened(b, e, s, i, nil)
						k.Close()
						h := fmt.Sprint("i", i)
						return func() {
							w, _ := s.Writer(h)
							if err := k.Open(w, quiet); err != nil {
								panic(err)
							}
							if err := k.Close(); err != nil {
								panic(err)
							}
						}
					})
				})
				for _, prog := range []struct {
					name, fn string
					wasm     []byte
				}{{"call-empty", "f", enginetest.EmptyModule()}, {"call-next", "pass", next}} {
					b.Run(fmt.Sprintf("%s/g=%d", prog.name, g), func(b *testing.B) {
						s := mem.New()
						par(b, g, func(i int) func() {
							k, p := opened(b, e, s, i, prog.wasm)
							v := map[string]any{"program": p, "fn": prog.fn, "arg": []byte{}, "now": 1}
							return func() {
								r, err := k.CallProgram(v)
								if err != nil || r.Error != "" {
									panic(fmt.Sprint(err, r.Error))
								}
							}
						})
					})
				}
			}
		})
	}
}

// opened: a Kernel open as a writer on its own instance "i<i>" (with the program put, if any).
func opened(b *testing.B, e *Engine, s *mem.Engine, i int, wasm []byte) (*Kernel, cid.Cid) {
	k := newKernel(b, e)
	h := fmt.Sprint("i", i)
	w, _ := s.Writer(h)
	if err := k.Open(w, quiet); err != nil {
		b.Fatal(err)
	}
	if has, _ := store.Made(w); !has {
		genesis(b, k, h, []any{row}, nil)
	}
	var p cid.Cid
	if wasm != nil {
		p = putProgram(b, k, "p", wasm, nil)
		// One warm call (the first compiles the program for this Engine).
		if _, err := k.CallProgram(map[string]any{"program": p, "fn": "pass", "arg": []byte{}, "now": 1}); err != nil {
			b.Fatal(err)
		}
	}
	return k, p
}

// par: b.N operations shared by g goroutines, each with the op its setup made.
func par(b *testing.B, g int, setup func(i int) func()) {
	ops := make([]func(), g)
	for i := range ops {
		ops[i] = setup(i)
	}
	var left atomic.Int64
	left.Store(int64(b.N))
	var wg sync.WaitGroup
	b.ResetTimer()
	t := time.Now()
	for i := range ops {
		wg.Add(1)
		go func(op func()) {
			defer wg.Done()
			for left.Add(-1) >= 0 {
				op()
			}
		}(ops[i])
	}
	wg.Wait()
	el := time.Since(t)
	b.StopTimer()
	b.ReportMetric(float64(b.N)/el.Seconds(), "ops/s")
}

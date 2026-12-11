package kernel

import (
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shruggr/skein/gohost/engine/enginetest"
	"github.com/shruggr/skein/gohost/fuelwasm"
	"github.com/shruggr/skein/gohost/kernelwasm"
	"github.com/shruggr/skein/gohost/store"
	"github.com/shruggr/skein/gohost/store/mem"
	"github.com/shruggr/skein/gohost/testsupport/imagetest"
)

// BenchmarkKernel: the engine path, on each backend, at 1, 2, 4, 8 goroutines (each goroutine its
// own Kernel and its own instance): compile the kernel, instantiate a kernel, one call bound to the
// writer that answers at once (a 404: the store bound and unbound), an empty program run, a real
// program run (kernel-zig/test/call/next.wasm `read`, a 16 MiB memory) — each program run by a
// read row (plan-ka-stage5 D-8). Every case reports ops/s (all goroutines together) beside ns/op.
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
				b.Run(fmt.Sprintf("enter-refused/g=%d", g), func(b *testing.B) {
					s := mem.New()
					par(b, g, func(i int) func() {
						k, w := opened(b, e, s, i, nil, "")
						in := benchIn(b, "/nothing")
						return func() {
							r, err := k.Enter(w, in, nil, quiet)
							if err != nil || r.Response == nil || r.Response.Status != 404 {
								panic(fmt.Sprint(err, r))
							}
						}
					})
				})
				for _, prog := range []struct {
					name, fn string
					wasm     []byte
					want     int64
				}{{"call-empty", "f", enginetest.EmptyModule(), 500}, {"call-next", "read", next, 200}} {
					b.Run(fmt.Sprintf("%s/g=%d", prog.name, g), func(b *testing.B) {
						s := mem.New()
						par(b, g, func(i int) func() {
							k, w := opened(b, e, s, i, prog.wasm, prog.fn)
							in := benchIn(b, "/p")
							return func() {
								r, err := k.Enter(w, in, nil, quiet)
								if err != nil || r.Response == nil || r.Response.Status != prog.want {
									panic(fmt.Sprint(err, r))
								}
							}
						})
					})
				}
			}
		})
	}
}

// opened: a Kernel and the writer of its own instance "i<i>", made — with the program, if any, as
// the app "p" whose function fn the read row /p runs.
func opened(b *testing.B, e *Engine, s *mem.Engine, i int, wasm []byte, fn string) (*Kernel, store.Store) {
	k := newKernel(b, e)
	h := fmt.Sprint("i", i)
	w, _ := s.Writer(h)
	if has, _ := store.Made(w); !has {
		rows := []any{row}
		var apps []imagetest.App
		if wasm != nil {
			rows = append(rows, readRow("/p", "p.main."+fn))
			apps = append(apps, app1("p", "p", wasm))
		}
		made(b, k, w, spec(h, rows, apps...), quiet)
	}
	if wasm != nil {
		// One warm call (the first compiles the program for this Engine).
		if _, err := k.Enter(w, benchIn(b, "/p"), nil, quiet); err != nil {
			b.Fatal(err)
		}
	}
	return k, w
}

// benchIn: a GET of path, framed.
func benchIn(b *testing.B, path string) []byte {
	return frame(b, request("GET", path, nil), time.Unix(0, 1_000_000))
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

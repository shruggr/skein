package pool

import (
	"context"
	"fmt"
	"os"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shruggr/skein/gohost/engine/enginetest"
	"github.com/shruggr/skein/gohost/kernel"
	"github.com/shruggr/skein/gohost/fuelwasm"
	"github.com/shruggr/skein/gohost/kernelwasm"
	"github.com/shruggr/skein/gohost/store"
	"github.com/shruggr/skein/gohost/store/mem"
)

// BenchmarkPool: the pool's throughput, reported (not a gate), on each backend, over store/mem and
// store/pebble (a temp dir, real fsync), across 1, 100 and 1,000 instances, at 1, 2, 4, 8 goroutines
// (reads also 16), each goroutine taking instances round-robin:
//
//	read-head      View + `head` (the kernel only)
//	read-program   View + CHECK of a read row whose handler runs next.wasm
//	commit         the front's flow: View + CHECK of /c (a check and a handler in next.wasm), then
//	               Job + COMMIT
//	open-view      View with nothing in it (borrow, Store.View, open, close, give back)
//	open-job       Job with nothing in it (turn, slot, borrow, writer open, close)
//
// Then commit-size: commits across 1,000 instances on Pebble by 4 × GOMAXPROCS goroutines with
// Size at 1×, 2×, 4× GOMAXPROCS (a kernel waiting on a synced save holds a slot without a core).
// Each case reports ops/s and, after it, the pool's live kernels, the largest wasm memory among the
// idle ones (MiB) and the process RSS (MiB).
//
//	go test -run '^$' -bench BenchmarkPool -benchtime 1s ./pool/              (wazero)
//	go test -tags wasmtime -run '^$' -bench BenchmarkPool -benchtime 1s ./pool/ (both)
func BenchmarkPool(b *testing.B) {
	for _, be := range enginetest.Backends() {
		b.Run(be.Name, func(b *testing.B) {
			e, err := kernel.NewEngine(be.New(), kernelwasm.Bytes(), fuelwasm.Bytes())
			if err != nil {
				b.Fatal(err)
			}
			defer e.Close()
			for _, st := range []string{"mem", "pebble"} {
				b.Run(st, func(b *testing.B) {
					s := benchStore(b, st)
					made := 0
					for _, n := range []int{1, 100, 1000} {
						p, _ := newPool(b, e, s, Config{})
						for ; made < n; made++ {
							makeInstance(b, p, fmt.Sprint("i", made))
						}
						b.Run(fmt.Sprintf("inst=%d", n), func(b *testing.B) {
							for _, c := range benchCases {
								gs := []int{1, 2, 4, 8}
								if c.read {
									gs = append(gs, 16)
								}
								for _, g := range gs {
									b.Run(fmt.Sprintf("%s/g=%d", c.name, g), func(b *testing.B) {
										par(b, p, g, n, c.op)
									})
								}
							}
						})
						p.Close()
					}
					if st != "pebble" {
						return
					}
					for _, x := range []int{1, 2, 4} {
						size := x * runtime.GOMAXPROCS(0)
						b.Run(fmt.Sprintf("commit-size/inst=1000/size=%dx/g=%d", x, 4*runtime.GOMAXPROCS(0)), func(b *testing.B) {
							p, _ := newPool(b, e, s, Config{Size: size})
							defer p.Close()
							par(b, p, 4*runtime.GOMAXPROCS(0), 1000, opCommit)
						})
					}
				})
			}
		})
	}
}

// BenchmarkRecover: Recover over 1,000 instances (Pebble), GOMAXPROCS workers: with nothing to
// recover, and with a leftover entry in 10 of them (made before each round, outside the timer).
func BenchmarkRecover(b *testing.B) {
	for _, be := range enginetest.Backends() {
		b.Run(be.Name, func(b *testing.B) {
			e, err := kernel.NewEngine(be.New(), kernelwasm.Bytes(), fuelwasm.Bytes())
			if err != nil {
				b.Fatal(err)
			}
			defer e.Close()
			f := &faulty{Engine: benchStore(b, "pebble")}
			p, rec := newPool(b, e, f, Config{})
			const n = 1000
			for i := 0; i < n; i++ {
				makeInstance(b, p, fmt.Sprint("i", i))
			}
			for _, left := range []int{0, 10} {
				b.Run(fmt.Sprintf("inst=%d/leftovers=%d", n, left), func(b *testing.B) {
					for r := 0; r < b.N; r++ {
						b.StopTimer()
						for i := 0; i < left; i++ {
							h := fmt.Sprint("i", i*(n/left))
							ready := check(b, p, h, "/ping")
							f.set(failNth(h, 2, 2, errDisk), nil)
							p.Job(context.Background(), h, func(w *Writer) error { _, err := ready.in(w); return err })
							f.set(nil, nil)
						}
						before := len(rec.of(""))
						b.StartTimer()
						recoverAll(b, p, n)
						b.StopTimer()
						_ = before
						b.StartTimer()
					}
					b.ReportMetric(float64(b.Elapsed().Milliseconds())/float64(b.N), "ms/recover-all")
				})
			}
		})
	}
}

func recoverAll(b *testing.B, p *Pool, n int) {
	var next atomic.Int64
	var wg sync.WaitGroup
	for w := 0; w < runtime.GOMAXPROCS(0); w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := next.Add(1) - 1; i < int64(n); i = next.Add(1) - 1 {
				if err := p.Recover(context.Background(), fmt.Sprint("i", i)); err != nil {
					panic(err)
				}
			}
		}()
	}
	wg.Wait()
}

func benchStore(b *testing.B, kind string) store.Engine {
	if kind == "mem" {
		return mem.New()
	}
	return pebbleStore(b)
}

type benchCase struct {
	name string
	read bool
	op   func(b *testing.B, p *Pool, h string)
}

var benchCases = []benchCase{
	{"read-head", true, func(b *testing.B, p *Pool, h string) {
		must(p.View(context.Background(), h, func(c *Call) error {
			r, err := c.Op("head", "next/app")
			if err == nil && r.Error != "" {
				err = fmt.Errorf("%s", r.Error)
			}
			return err
		}))
	}},
	{"read-program", true, func(b *testing.B, p *Pool, h string) {
		must(p.View(context.Background(), h, func(c *Call) error {
			r, err := c.Check(request("/r", nil))
			if err == nil && r.Error != "" {
				err = fmt.Errorf("%s", r.Error)
			}
			return err
		}))
	}},
	{"commit", false, opCommit},
	{"open-view", true, func(b *testing.B, p *Pool, h string) {
		must(p.View(context.Background(), h, func(*Call) error { return nil }))
	}},
	{"open-job", false, func(b *testing.B, p *Pool, h string) {
		must(p.Job(context.Background(), h, func(*Writer) error { return nil }))
	}},
}

func opCommit(b *testing.B, p *Pool, h string) {
	ready := check(b, p, h, "/c")
	must(p.Job(context.Background(), h, func(w *Writer) error {
		c, err := ready.in(w)
		if err == nil && committed(c) == nil {
			err = fmt.Errorf("not committed: %+v", c)
		}
		return err
	}))
}

func must(err error) {
	if err != nil {
		panic(err)
	}
}

// par: b.N operations shared by g goroutines over n instances (round-robin); ops/s for all of them
// together, then the pool's state.
func par(b *testing.B, p *Pool, g, n int, op func(b *testing.B, p *Pool, h string)) {
	var left atomic.Int64
	left.Store(int64(b.N))
	var wg sync.WaitGroup
	b.ResetTimer()
	t := time.Now()
	for i := 0; i < g; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for j := i; left.Add(-1) >= 0; j += g {
				op(b, p, fmt.Sprint("i", j%n))
			}
		}(i)
	}
	wg.Wait()
	el := time.Since(t)
	b.StopTimer()
	b.ReportMetric(float64(b.N)/el.Seconds(), "ops/s")
	st := p.Stats()
	b.ReportMetric(float64(st.Live), "live")
	p.mu.Lock()
	maxMem := 0
	for _, k := range p.idle {
		if m := k.MemorySize(); m > maxMem {
			maxMem = m
		}
	}
	p.mu.Unlock()
	b.ReportMetric(float64(maxMem)/(1<<20), "maxmem-MiB")
	b.ReportMetric(rssMiB(), "rss-MiB")
}

func rssMiB() float64 {
	raw, err := os.ReadFile("/proc/self/statm")
	if err != nil {
		return 0
	}
	var size, res int
	fmt.Sscan(string(raw), &size, &res)
	return float64(res*os.Getpagesize()) / (1 << 20)
}

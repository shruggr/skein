package slice

import (
	"context"
	"fmt"
	"log/slog"
	"math/rand"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tetratelabs/wazero"

	"github.com/shruggr/skein/gohost/chain"
	"github.com/shruggr/skein/gohost/engine/enginetest"
	"github.com/shruggr/skein/gohost/kernel"
	"github.com/shruggr/skein/gohost/kernelwasm"
	"github.com/shruggr/skein/gohost/testsupport/apptest"
)

// The kernels the pool throws away (a measurement, SKEIN_E1_MEASURE): which flow makes a kernel pass
// the pool's memory bound, how large each kind of request leaves a fresh kernel, how often it happens
// under load and what it costs. Observed only through what the host already gives: the pool's Warn
// line on a discard past the bound (with the kernel's memory), Stats, and host.Config's KernelMemory.

// capture: a slog handler keeping the pool's "past the memory bound" lines (the kernel's memory).
type capture struct {
	mu  sync.Mutex
	mem []int64
}

func (c *capture) Enabled(context.Context, slog.Level) bool { return true }
func (c *capture) WithAttrs([]slog.Attr) slog.Handler       { return c }
func (c *capture) WithGroup(string) slog.Handler            { return c }
func (c *capture) Handle(_ context.Context, r slog.Record) error {
	if !strings.Contains(r.Message, "past the memory bound") {
		return nil
	}
	r.Attrs(func(a slog.Attr) bool {
		if a.Key == "memory" {
			c.mu.Lock()
			c.mem = append(c.mem, a.Value.Int64())
			c.mu.Unlock()
		}
		return true
	})
	return nil
}

// take: the memories logged since the last take.
func (c *capture) take() []int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := c.mem
	c.mem = nil
	return out
}

func mibs(xs []int64) string {
	var s []string
	for _, x := range xs {
		s = append(s, fmt.Sprintf("%.1f", float64(x)/(1<<20)))
	}
	return strings.Join(s, " ")
}

func BenchmarkE1Kernels(b *testing.B) {
	measuring(b)
	// Each program's own memory at instantiation (its memory section's minimum).
	ctx := context.Background()
	rt := wazero.NewRuntime(ctx)
	for _, app := range []string{apptest.Chain(b), apptest.Overlay(b)} {
		ws, _ := filepath.Glob(filepath.Join(app, "bin", "*.wasm"))
		for _, w := range ws {
			bs, _ := os.ReadFile(w)
			cm, err := rt.CompileModule(ctx, bs)
			if err != nil {
				b.Fatal(err)
			}
			mems := cm.ExportedMemories()
			for k, m := range cm.ImportedMemories() {
				mems[fmt.Sprint("import ", k)] = m
			}
			for _, m := range mems {
				max, has := m.Max()
				emitf(b, "E1KERNEL\tprogram %s: memory min %.1f MiB (max %v %.0f MiB)", filepath.Base(w), float64(m.Min())*65536/(1<<20), has, float64(max)*65536/(1<<20))
			}
		}
	}
	rt.Close(ctx)
	kb := kernelwasm.Bytes()
	for _, be := range enginetest.Backends() {
		b.Run(be.Name, func(b *testing.B) {
			name := be.Name
			// The cost of one kernel: instantiate (NewKernel) on a running engine.
			eng, err := kernel.NewEngine(be.New(), kb)
			if err != nil {
				b.Fatal(err)
			}
			t0 := time.Now()
			const nk = 50
			for i := 0; i < nk; i++ {
				k, err := eng.NewKernel()
				if err != nil {
					b.Fatal(err)
				}
				if i == 0 {
					emitf(b, "E1KERNEL\t%s a fresh kernel's memory: %.1f MiB", name, float64(k.MemorySize())/(1<<20))
				}
				k.Discard()
			}
			result(b, name, "kernel instantiate (NewKernel + Discard)", float64(time.Since(t0).Microseconds())/nk, "µs", fmt.Sprintf("mean of %d", nk))
			eng.Close()

			// A: a fresh kernel for every call (bound 1 B): each give-back logs the kernel's memory.
			{
				cp := &capture{}
				e := prepare(b, be, opts{home: filepath.Join(diskDir(b), "home")})
				e.cfg.Log = slog.New(cp)
				e.cfg.KernelMemory = 1
				e.start()
				e.overlays("ov1")
				o := e.outputs()
				cp.take()
				f, v := o.take()
				tk := e.token(f, v)
				e.submit("ov1", e.beef(tk))
				e.settle("ov1", time.Minute)
				emitf(b, "E1KERNEL\t%s A: one tm_demo submission, every kernel's memory at give-back (MiB, in order): %s", name, mibs(cp.take()))
				c := e.child(tk)
				e.submit("ov1", e.beef(c))
				e.settle("ov1", time.Minute)
				emitf(b, "E1KERNEL\t%s A: one tm_chain_demo child: %s", name, mibs(cp.take()))
				e.pointRead(b, "ov1", tk)
				emitf(b, "E1KERNEL\t%s A: one point lookup: %s", name, mibs(cp.take()))
				e.get("/@ov1/overlay/listTopicManagers")
				emitf(b, "E1KERNEL\t%s A: one listTopicManagers: %s", name, mibs(cp.take()))
				e.headers(e.mine(c))
				emitf(b, "E1KERNEL\t%s A: one header: %s", name, mibs(cp.take()))
				e.h.Chain().OfferProof(ctx, chain.Proof{Txid: hexID(c), Path: c.MerklePath.Bytes()})
				e.settle("ov1", time.Minute)
				emitf(b, "E1KERNEL\t%s A: one proof and its delivery: %s", name, mibs(cp.take()))
				e.stop()
			}

			// B: under load, at the default bound and at others: how many kernels pass each bound.
			for _, bound := range []int{0, 64 << 20, 96 << 20, 192 << 20, 256 << 20} {
				cp := &capture{}
				e := prepare(b, be, opts{home: filepath.Join(diskDir(b), "home"), wait: 10 * time.Minute})
				e.cfg.Log = slog.New(cp)
				e.cfg.KernelMemory = bound
				e.start()
				hs := names(100)
				e.overlays(hs...)
				o := e.outputs()
				rng := rand.New(rand.NewSource(2))
				gs := []int{1, 8, 16}
				if bound != 0 {
					gs = []int{16}
				}
				for _, g := range gs {
					toks, to := e.tokensFor(o, 200, hs, rng)
					s0 := e.h.Pool().Stats()
					cp.take()
					d, _ := e.burst(b, g, toks, to)
					s1 := e.h.Pool().Stats()
					ms := cp.take()
					sort.Slice(ms, func(i, j int) bool { return ms[i] < ms[j] })
					bl := "128 MiB (default)"
					if bound != 0 {
						bl = fmt.Sprintf("%d MiB", bound>>20)
					}
					made, disc := s1.Made-s0.Made, s1.Discarded-s0.Discarded
					var mm string
					if len(ms) > 0 {
						mm = fmt.Sprintf("memory at discard min %.1f / median %.1f / max %.1f MiB", float64(ms[0])/(1<<20), float64(ms[len(ms)/2])/(1<<20), float64(ms[len(ms)-1])/(1<<20))
					}
					emitf(b, "E1KERNEL\t%s B: bound %s, %d submitters, 200 submissions over 100 instances in %v: kernels made %d (%.1f/s), discarded %d: %d past the bound, %d with the idle stack full; nested borrows %d; %s",
						name, bl, g, d.Round(time.Millisecond), made, float64(made)/d.Seconds(), disc, len(ms), disc-len(ms), s1.Nested-s0.Nested, mm)
				}
				e.stop()
			}
		})
	}
}

func emitf(b *testing.B, f string, a ...any) { emit(b, fmt.Sprintf(f, a...)) }

// BenchmarkE1KernelRSS: the process memory one pooled kernel holds — RSS (after a GC) before and
// after the pool grew from a few kernels to many under concurrent lookups.
func BenchmarkE1KernelRSS(b *testing.B) {
	measuring(b)
	for _, be := range enginetest.Backends() {
		b.Run(be.Name, func(b *testing.B) {
			e := newEnv(b, be, opts{home: filepath.Join(diskDir(b), "home"), kernels: 32})
			e.overlays("ov1")
			f, v := e.outputs().take()
			tk := e.token(f, v)
			e.submit("ov1", e.beef(tk))
			e.settle("ov1", time.Minute)
			r0, l0 := settledRSS(), e.h.Pool().Stats().Live
			readRate(32, 2*time.Second, func(int, int) { e.pointRead(b, "ov1", tk) })
			r1, l1 := settledRSS(), e.h.Pool().Stats().Live
			emitf(b, "E1KERNEL\t%s RSS %.1f MiB with %d kernels live → %.1f MiB with %d after 32 concurrent lookups", be.Name, float64(r0)/(1<<20), l0, float64(r1)/(1<<20), l1)
			if l1 > l0 {
				result(b, be.Name, fmt.Sprintf("RSS per pooled kernel (Live %d → %d)", l0, l1), float64(r1-r0)/float64(l1-l0)/(1<<20), "MiB", "1 sample")
			}
			e.stop()
		})
	}
}

// BenchmarkE1Memory: the process memory idle with 1,000 instances, measured alone in its process
// (run one backend per process: -bench 'BenchmarkE1Memory/<backend>'): a home made with 1,000
// instances, the host stopped, started again, nothing served; RSS after a GC.
func BenchmarkE1Memory(b *testing.B) {
	measuring(b)
	for _, be := range enginetest.Backends() {
		b.Run(be.Name, func(b *testing.B) {
			base := settledRSS()
			e := newEnv(b, be, opts{home: filepath.Join(diskDir(b), "home")})
			e.overlays(names(1000)...)
			e.stop()
			e.start()
			r := settledRSS()
			st := e.h.Pool().Stats()
			result(b, be.Name, fmt.Sprintf("RSS idle with 1,000 instances, alone in its process (before the host: %.1f MiB; kernels live %d)", float64(base)/(1<<20), st.Live), float64(r)/(1<<20), "MiB", "1 sample")
			e.stop()
		})
	}
}

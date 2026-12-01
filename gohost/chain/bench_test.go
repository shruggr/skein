package chain

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/kernel"
	"github.com/shruggr/skein/gohost/pool"
	"github.com/shruggr/skein/gohost/store"
)

// timed: a store that notes when the node's writer is opened (the node's job has its turn and a
// slot by then), so the sink can time the node's commit.
type timed struct {
	store.Engine
	opened atomic.Int64
}

func (s *timed) Writer(set string) (store.Store, error) {
	if set == node {
		s.opened.Store(time.Now().UnixNano())
	}
	return s.Engine.Writer(set)
}

// BenchmarkRegister: registrations through the whole path (the instance's check on a view → the
// node's check on a nested view → the hand-off → the node's commit with its two synced saves), on
// Pebble (and store/mem, to show what the synced saves cost), at 1, 2, 4, 8 submitting goroutines (each through its own instance), and how one
// registration's time splits. Run:
//
//	SKEIN_CHAIN_DIR=… go test -run '^$' -bench BenchmarkRegister -benchtime 400x ./chain/
func BenchmarkRegister(b *testing.B) {
	es, names := allEngines(b)
	for i, e := range es {
		for _, kind := range []string{"pebble", "mem"} {
			for _, g := range []int{1, 2, 4, 8} {
				b.Run(fmt.Sprintf("%s/%s/g=%d", names[i], kind, g), func(b *testing.B) { benchRegister(b, e, kind, g) })
			}
		}
	}
}

func benchRegister(b *testing.B, e *kernel.Engine, kind string, g int) {
	ts := &timed{Engine: memStore()}
	if kind == "pebble" {
		ts.Engine = pebbleStore(b, b.TempDir())
	}
	b.Cleanup(func() { ts.Engine.Close() })
	v := newEnv(b, e, envOpt{st: ts, noBc: true})
	var commitNs, commits atomic.Int64
	// The node's commit: from its writer's open to the sink's call (inside the job).
	v.sinkHook = func(h string, ns []pool.Notice) {
		if h == node && len(ns) > 0 {
			if o := ts.opened.Load(); o > 0 {
				commitNs.Add(time.Now().UnixNano() - o)
				commits.Add(1)
			}
		}
	}
	hs := make([]string, g)
	for i := range hs {
		hs[i] = fmt.Sprintf("ov%d", i)
		v.instance(hs[i])
	}
	// Funding: blocks of one transaction of 64 outputs each, every output spent once.
	n := b.N
	var raws [][]byte
	var bodies [][]byte
	for len(bodies) < n {
		f := v.chain.fund(64)
		raws = append(raws, v.chain.mine(f))
		for j := 0; j < 64 && len(bodies) < n; j++ {
			bodies = append(bodies, beefOf(b, v.chain.spend(f, uint32(j), 900)))
		}
	}
	v.headers(raws...)
	v.answerNs.Store(0)
	v.answers.Store(0)
	commitNs.Store(0)
	commits.Store(0)

	var next atomic.Int64
	var viewNs, handNs atomic.Int64
	var wg sync.WaitGroup
	b.ResetTimer()
	start := time.Now()
	for w := 0; w < g; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				i := next.Add(1) - 1
				if i >= int64(n) {
					return
				}
				ctx2, tk := v.svc.Tickets(context.Background())
				t0 := time.Now()
				var ho []byte
				err := v.p.View(ctx2, hs[w], func(c *pool.Call) error {
					r, err := c.Check(request("/submit", bodies[i]))
					if err != nil {
						return err
					}
					ho = handoffField(r)
					return nil
				})
				t1 := time.Now()
				if err != nil || ho == nil {
					b.Error("no hand-off", err)
					tk.Drop()
					return
				}
				regs, err := tk.HandOff(context.Background(), ho)
				t2 := time.Now()
				if err != nil || len(regs) != 1 || committed(regs[0].Committed) == nil {
					b.Error("not committed", err)
					return
				}
				viewNs.Add(int64(t1.Sub(t0)))
				handNs.Add(int64(t2.Sub(t1)))
			}
		}()
	}
	wg.Wait()
	el := time.Since(start)
	b.StopTimer()
	per := func(x int64) float64 { return float64(x) / float64(n) / 1e3 }
	nodeCheck := per(v.answerNs.Load())
	commit := float64(commitNs.Load()) / float64(max(commits.Load(), 1)) / 1e3
	b.ReportMetric(float64(n)/el.Seconds(), "regs/s")
	b.ReportMetric(per(viewNs.Load())-nodeCheck, "inst-check-µs")
	b.ReportMetric(nodeCheck, "node-check-µs")
	b.ReportMetric(per(handNs.Load())-commit, "node-wait-µs")
	b.ReportMetric(commit, "node-commit-µs")
}

// handoffField: the `handoff` of a CHECK's {ok}, or nil.
func handoffField(r kernel.Reply) []byte {
	if r.Error != "" {
		return nil
	}
	fs, err := dagcbor.Fields(r.OK)
	if err != nil {
		return nil
	}
	return fs["handoff"]
}

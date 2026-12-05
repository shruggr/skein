package deliver

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/shruggr/skein/gohost/chain"
	"github.com/shruggr/skein/gohost/store/pebble"
	"github.com/shruggr/skein/gohost/testsupport/chaintest"
)

// BenchmarkDeliver (reported, not a gate; run with -benchtime 1x): events delivered per second to
// 1, 10, 100 watchers on Pebble (b.TempDir(): set TMPDIR to measure a real disk), and the cost of one
// delivery split into the marker read, the node read, the blocks and the job.
//
//   - live: one transaction registered by each of N watchers, mined, then its proof offered — ONE node
//     commit, N `mined` events; the time from OfferProof's return until all N are settled.
//   - start: K events per watcher made while delivery is not wired, then a new Deliverer's Resume; the
//     time until every watcher is idle.
//   - behind: one page read from the start of a watcher B events behind, at Page 32, 128, 512.
func BenchmarkDeliver(b *testing.B) {
	engines, names := allEngines(b)
	for i, e := range engines {
		for _, n := range []int{1, 10, 100} {
			b.Run(fmt.Sprintf("%s/live/watchers=%d", names[i], n), func(b *testing.B) {
				v := newEnv(b, e, envOpt{st: benchStore(b), size: 16})
				hs := watchers(v, n)
				v.start()
				rounds := map[int]int{1: 20, 10: 10, 100: 3}[n]
				var total time.Duration
				before := v.current().cost.snapshot()
				for r := 0; r < rounds; r++ {
					f := v.funded(1)
					tx := v.chain.Spend(f, 0, 900, nil)
					for _, h := range hs {
						evs := v.register(h, "/submit", tx)
						v.wait(evs, Delivered)
					}
					v.headers(v.chain.Mine(tx))
					start := time.Now()
					if _, err := v.svc.OfferProof(context.Background(), chain.Proof{Txid: tx.TxID().String(), Path: tx.MerklePath.Bytes()}); err != nil {
						b.Fatal(err)
					}
					waitAll(v, hs)
					total += time.Since(start)
				}
				events := float64(rounds * n)
				b.ReportMetric(events/total.Seconds(), "events/s")
				v.current().cost.snapshot().since(before).report(b)
			})
			b.Run(fmt.Sprintf("%s/start/watchers=%d", names[i], n), func(b *testing.B) {
				v := newEnv(b, e, envOpt{st: benchStore(b), size: 16})
				hs := watchers(v, n)
				v.start()
				k := map[int]int{1: 20, 10: 20, 100: 5}[n]
				txs := v.spends(n * k)
				v.noH7.Store(true)
				for j, tx := range txs {
					v.register(hs[j%n], "/submit", tx)
				}
				v.noH7.Store(false)
				v.current().Close()
				d, err := New(Config{Pool: v.p, Store: v.f, Node: node, Log: quiet})
				if err != nil {
					b.Fatal(err)
				}
				v.mu.Lock()
				v.dl = d
				v.mu.Unlock()
				start := time.Now()
				if err := d.Resume(context.Background()); err != nil {
					b.Fatal(err)
				}
				if !v.settledAll(5 * time.Minute) {
					b.Fatal("not settled")
				}
				el := time.Since(start)
				b.ReportMetric(float64(n*k)/el.Seconds(), "events/s")
				d.cost.snapshot().report(b)
			})
		}
		for _, behind := range []int{1000, 2000} {
			b.Run(fmt.Sprintf("%s/behind=%d", names[i], behind), func(b *testing.B) {
				v := newEnv(b, e, envOpt{st: benchStore(b), size: 16})
				v.instanceRows("ov", oneRows, true)
				v.start()
				v.noH7.Store(true)
				f := v.funded(behind)
				for j := 0; j < behind; j++ {
					v.register("ov", "/submit", v.chain.Spend(f, uint32(j), 900, nil))
				}
				w := &watcher{addr: chain.WatchAddress("ov", "next/svc"), handle: "ov", name: "next/svc"}
				for _, page := range []int{32, 128, 512} {
					v.current().cfg.Page = page
					const reps = 5
					start := time.Now()
					for r := 0; r < reps; r++ {
						rows, err := v.current().page(w, nil)
						if err != nil || len(rows) != page {
							b.Fatalf("%d rows, %v", len(rows), err)
						}
					}
					per := time.Since(start) / reps
					pages := (behind + page - 1) / page
					b.ReportMetric(float64(per.Microseconds()), fmt.Sprintf("µs/page@%d", page))
					b.ReportMetric(float64((per * time.Duration(pages)).Milliseconds()), fmt.Sprintf("ms-catch-up@%d", page))
				}
			})
		}
	}
}

func watchers(v *env, n int) []string {
	hs := make([]string, n)
	for i := range hs {
		hs[i] = fmt.Sprintf("w%03d", i)
		v.instanceRows(hs[i], oneRows, true)
	}
	return hs
}

// waitAll: every watcher has settled the newest event the node holds for it.
func waitAll(v *env, hs []string) {
	var wg sync.WaitGroup
	for _, h := range hs {
		wg.Add(1)
		go func(h string) {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			if r, err := v.current().WaitLatest(ctx, chain.WatchAddress(h, "next/svc")); err != nil || r.Outcome != Delivered {
				v.t.Errorf("%s: %+v %v", h, r, err)
			}
		}(h)
	}
	wg.Wait()
}

type costSnap struct{ marker, page, blocks, job, markers, pages, offers int64 }

func (c *costs) snapshot() costSnap {
	return costSnap{c.marker.Load(), c.page.Load(), c.blocks.Load(), c.job.Load(), c.markers.Load(), c.pages.Load(), c.offers.Load()}
}

func (s costSnap) since(o costSnap) costSnap {
	return costSnap{s.marker - o.marker, s.page - o.page, s.blocks - o.blocks, s.job - o.job, s.markers - o.markers, s.pages - o.pages, s.offers - o.offers}
}

func (s costSnap) report(b *testing.B) {
	us := func(ns, n int64) float64 {
		if n == 0 {
			return 0
		}
		return float64(ns) / float64(n) / 1e3
	}
	b.ReportMetric(us(s.marker, s.markers), "µs/marker")
	b.ReportMetric(us(s.page, s.pages), "µs/page")
	b.ReportMetric(us(s.blocks, s.offers), "µs/blocks")
	b.ReportMetric(us(s.job, s.offers), "µs/job")
	b.ReportMetric(float64(s.pages)/float64(max(s.offers, 1)), "pages/offer")
}

var _ = chaintest.BEEF

// benchStore: Pebble in b.TempDir() (TMPDIR decides the disk), closed after the host and before the
// directory is removed.
func benchStore(b *testing.B) *pebble.Engine {
	db := pebbleStore(b, b.TempDir())
	b.Cleanup(func() { db.Close() })
	return db
}

package slice

import (
	"context"
	"fmt"
	"os"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/ipfs/go-cid"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/engine/enginetest"
	"github.com/shruggr/skein/gohost/kernel"
	"github.com/shruggr/skein/gohost/pool"
)

// The measured run (plan-chain-instance.md 5.4): instances committing transactions and receiving
// deliveries at once.
const (
	measureInstances = 8 // txstatus instances
	measureWorkers   = 2 // submitters per instance
)

// TestCommitsMeasure: SKEIN_COMMITS_MEASURE=N transactions per instance, 8 txstatus instances on a
// fresh home under /var/tmp (pebble), the host as host.Start makes it. Each instance is sent its N
// BEEFs over HTTP (2 at a time); every submit states the transaction's status fact (pending) and
// subscribes the instance to it, so the follower delivers it. Meanwhile one miner takes the submitted
// transactions one by one: a header over a block holding it, then its proof, so its fact moves to
// mined and is delivered again. Reported, not gated: commits a second (submits answered 200),
// deliveries a second (event entries landed in the instances' logs), refusals (submits not answered
// 200, by status and code), the pool's reruns (a CHECK run again after a lost condition), header and
// proof writes made. The transactions are built before the clock starts.
func TestCommitsMeasure(t *testing.T) {
	n, _ := strconv.Atoi(os.Getenv("SKEIN_COMMITS_MEASURE"))
	if n <= 0 {
		t.Skip("SKEIN_COMMITS_MEASURE=N (transactions per instance) runs this measurement")
	}
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		e := newEnv(t, b, opts{disk: true, app: tsApp})
		handles := make([]string, measureInstances)
		for i := range handles {
			handles[i] = fmt.Sprintf("m%d", i)
		}
		e.overlays(handles...)

		// The transactions and their BEEFs, before the clock.
		type job struct {
			h    string
			tx   *transaction.Transaction
			beef []byte
		}
		o := e.outputs()
		jobs := make([][]job, len(handles))
		for i, h := range handles {
			for k := 0; k < n; k++ {
				f, vout := o.take()
				tx := e.plain(f, vout)
				jobs[i] = append(jobs[i], job{h, tx, e.beef(tx)})
			}
		}
		base := make([]int64, len(handles))
		for i, h := range handles {
			base[i] = e.tipN(h)
		}
		reruns0 := e.h.Pool().Stats().Reruns
		t.Logf("%d transactions built; instances at n %v", n*len(handles), base)

		var (
			ok       = make([]atomic.Int64, len(handles))
			refusals sync.Map // "status code" → *atomic.Int64
			mined    = make(chan *transaction.Transaction, n*len(handles))
			fails    atomic.Int64
		)
		refused := func(key string) {
			v, _ := refusals.LoadOrStore(key, new(atomic.Int64))
			v.(*atomic.Int64).Add(1)
		}

		// The miner: a header over each submitted transaction, then its proof.
		var headersMade, proofsMade atomic.Int64
		minerDone := make(chan struct{})
		go func() {
			defer close(minerDone)
			ctx := context.Background()
			for tx := range mined {
				raw := e.c.Mine(tx)
				if _, err := e.h.Chain().TakeHeaders(ctx, 0, [][]byte{raw}); err != nil {
					t.Errorf("headers: %v", err)
					fails.Add(1)
					continue
				}
				headersMade.Add(1)
				if err := e.h.Chain().OfferProof(ctx, *tx.TxID(), tx.MerklePath.Bytes()); err != nil {
					t.Errorf("proof %s: %v", hexID(tx), err)
					fails.Add(1)
					continue
				}
				proofsMade.Add(1)
			}
		}()

		start := time.Now()
		var wg sync.WaitGroup
		for i := range handles {
			work := make(chan job)
			for w := 0; w < measureWorkers; w++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for j := range work {
						r, err := e.do(context.Background(), "POST", "/@"+j.h+"/txstatus/submit", "application/octet-stream", j.beef)
						if err != nil {
							t.Errorf("%s submit: %v", j.h, err)
							fails.Add(1)
							continue
						}
						if r.status == 200 {
							ok[i].Add(1)
							mined <- j.tx
							continue
						}
						var code string
						if m, err := dagcbor.Map(r.body); err == nil {
							code, _ = m["code"].(string)
						}
						refused(fmt.Sprintf("%d %s", r.status, code))
					}
				}()
			}
			go func(js []job) {
				for _, j := range js {
					work <- j
				}
				close(work)
			}(jobs[i])
		}
		wg.Wait()
		submitted := time.Since(start)
		close(mined)
		<-minerDone
		mineEnd := time.Since(start)

		// Deliveries: the instances' entries past the base, less their commits. Drained: no change for 2 s.
		delivered := func() int64 {
			var d int64
			for i, h := range handles {
				d += e.tipN(h) - base[i] - ok[i].Load()
			}
			return d
		}
		atEnd := delivered()
		last, lastAt := atEnd, time.Since(start)
		for {
			time.Sleep(200 * time.Millisecond)
			d := delivered()
			if d != last {
				last, lastAt = d, time.Since(start)
				continue
			}
			if time.Since(start)-lastAt > 2*time.Second || time.Since(start) > mineEnd+5*time.Minute {
				break
			}
		}
		var commits int64
		for i := range ok {
			commits += ok[i].Load()
		}
		var rs []string
		refusals.Range(func(k, v any) bool {
			rs = append(rs, fmt.Sprintf("%s ×%d", k, v.(*atomic.Int64).Load()))
			return true
		})
		sort.Strings(rs)
		t.Logf("MEASURE %s: %d instances × %d transactions, %d submitters each", b.Name, len(handles), n, measureWorkers)
		t.Logf("MEASURE commits: %d in %v (%.1f/s)", commits, submitted.Round(time.Millisecond), float64(commits)/submitted.Seconds())
		t.Logf("MEASURE deliveries: %d by the end of the submits and proofs (%v), %d in all by %v (%.1f/s over that time)",
			atEnd, mineEnd.Round(time.Millisecond), last, lastAt.Round(time.Millisecond), float64(last)/lastAt.Seconds())
		t.Logf("MEASURE headers and proofs written: %d, %d (the miner, after the submits it was handed; done at %v)",
			headersMade.Load(), proofsMade.Load(), mineEnd.Round(time.Millisecond))
		t.Logf("MEASURE refusals (submits not answered 200): %v; reruns (pool): %d; transport or chain errors: %d",
			rs, e.h.Pool().Stats().Reruns-reruns0, fails.Load())
	})
}

// tipN: instance h's log tip's position (the genesis 0; read from the tip back by `prev`).
func (e *env) tipN(h string) int64 {
	e.t.Helper()
	n := int64(-1)
	e.view(h, func(c *pool.Call, ok func(kernel.Reply, error) any) {
		for x := ok(c.Op("tip", nil)); x != nil; n++ {
			x = ok(c.Op("get", x.(cid.Cid))).(map[string]any)["prev"]
		}
	})
	return n
}

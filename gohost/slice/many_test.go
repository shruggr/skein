package slice

import (
	"fmt"
	"math/rand"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/transaction"

	"github.com/shruggr/skein/gohost/engine/enginetest"
)

// idle: nothing is left for an idle instance: no queue, no kernel borrowed, kernels bounded by the
// pool's size (not by the number of instances), goroutines back to the count taken at base.
func (e *env) idle(base, size int) {
	e.t.Helper()
	e.quiet()
	e.client.CloseIdleConnections()
	var st any
	eventually(e.t, 10*time.Second, "back to idle", func() bool {
		s := e.h.Pool().Stats()
		st = s
		return s.Queues == 0 && s.Live == s.Idle && s.Live <= size && runtime.NumGoroutine() <= base+10
	})
	e.t.Logf("idle: stats %+v, goroutines %d (base %d)", st, runtime.NumGoroutine(), base)
}

// C4: many instances in one store, many submitters at once.
func TestManyInstances(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		n, g, m := pick(100, 1000), pick(16, 64), pick(128, 1000)
		e := newEnv(t, b, opts{wait: 5 * time.Minute})
		base := runtime.NumGoroutine()
		t0 := time.Now()
		hs := names(n)
		e.overlays(hs...)
		t.Logf("%d instances made in %v", n, time.Since(t0))
		// Distinct roots, every header taken before the load.
		o := e.outputs()
		toks := make([]*transaction.Transaction, m)
		to := make([]string, m)
		rng := rand.New(rand.NewSource(int64(m)))
		for i := range toks {
			f, v := o.take()
			toks[i] = e.token(f, v)
			to[i] = hs[rng.Intn(n)]
		}
		beefs := make([][]byte, m)
		for i := range beefs {
			beefs[i] = e.beef(toks[i])
		}
		nN, bc := e.tipN(node), e.rec.count()
		work := make(chan int)
		errs := make(chan error, m)
		var wg sync.WaitGroup
		t0 = time.Now()
		for k := 0; k < g; k++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := range work {
					r, err := e.do(t.Context(), "POST", "/@"+to[i]+"/overlay/submit", "application/octet-stream", beefs[i])
					if err != nil {
						errs <- err
						continue
					}
					if r.status != 200 || !has(r.body, `"tm_demo":{"outputsToAdmit":[0]`) {
						errs <- fmt.Errorf("token %d to %s: %s", i, to[i], r)
					}
				}
			}()
		}
		for i := 0; i < m; i++ {
			work <- i
		}
		close(work)
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Fatal(err)
		}
		t.Logf("%d submissions by %d submitters over %d instances in %v", m, g, n, time.Since(t0))

		if got := e.rec.count() - bc; got != m {
			t.Fatalf("%d broadcasts, want %d", got, m)
		}
		if regs := e.registers(e.entriesAfter(node, nN)); len(regs) != m {
			t.Fatalf("%d register entries at the node, want %d", len(regs), m)
		}
		where := map[string]bool{}
		for i, tk := range toks {
			where[to[i]] = true
			if v, _ := e.verdict(to[i], tk); v != "admitted" {
				t.Fatalf("token %d in %s: %q", i, to[i], v)
			}
		}
		for _, h := range hs {
			e.exactly(h) // instances without a submission: no event, no marker
			if !where[h] && len(e.nodeEvents(h)) != 0 {
				t.Fatalf("%s got events it never registered", h)
			}
		}
		e.idle(base, runtime.GOMAXPROCS(0))
	})
}

func has(b []byte, sub string) bool { return strings.Contains(string(b), sub) }

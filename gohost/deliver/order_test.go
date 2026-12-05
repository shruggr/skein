package deliver

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shruggr/skein/gohost/chain"
	"github.com/shruggr/skein/gohost/kernel"
	"github.com/shruggr/skein/gohost/pool"
	"github.com/shruggr/skein/gohost/testsupport/chaintest"
)

// hold: a Job on h that keeps h's turn until release is called.
func (v *env) hold(h string) (release func()) {
	v.t.Helper()
	in, out := make(chan struct{}), make(chan struct{})
	go v.p.Job(context.Background(), h, func(*pool.Writer) error {
		close(in)
		<-out
		return nil
	})
	<-in
	var once sync.Once
	return func() { once.Do(func() { close(out) }) }
}

// 20 registrations to one watcher while its turn is held: delivered, once each, in the node's order.
func TestOrder(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		v := newEnv(t, e, envOpt{})
		v.instance("ov", true)
		v.start()
		txs := v.spends(20)
		release := v.hold("ov")
		var evs []chain.Emit
		for _, tx := range txs {
			evs = append(evs, v.register("ov", "/submit", tx)...)
		}
		if got := v.doors("ov", "next/svc"); len(got) != 0 {
			t.Fatalf("delivered while the turn was held: %v", got)
		}
		release()
		v.wait(evs, Delivered)
		if got := v.exactly("ov", "next/svc"); len(got) != 20 {
			t.Fatalf("%d", len(got))
		}
	})
}

// Paging (Page 4), one loop: 20 events read as five full pages and one empty one; 18 as four full
// pages and a short one, which ends the loop with no further read (M11).
func TestPaging(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		for _, n := range []int{20, 18} {
			v := newEnv(t, e, envOpt{page: 4})
			v.instance("ov", true)
			v.start()
			txs := v.spends(n)
			v.noH7.Store(true) // no wake-up: the Wait below starts the one loop
			var evs []chain.Emit
			for _, tx := range txs {
				evs = append(evs, v.register("ov", "/submit", tx)...)
			}
			v.noH7.Store(false)
			pages := v.current().cost.pages.Load()
			v.wait(evs, Delivered)
			if !v.settledAll(10 * time.Second) {
				t.Fatal("a loop still runs")
			}
			if got := v.exactly("ov", "next/svc"); len(got) != n {
				t.Fatalf("%d of %d", len(got), n)
			}
			want := int64(n/4 + 1) // full pages, then the empty (20) or short (18) one that ends the loop
			if read := v.current().cost.pages.Load() - pages; read != want {
				t.Fatalf("%d events: %d pages read, want %d", n, read, want)
			}
			v.close()
		}
	})
}

// THE PLACE PROOF, through the real node: every event of one watcher a later node commit saves has a
// higher place than every event of that watcher saved before — across registrations, a commit that
// emits two events to the same watcher (the record step's `mined` and the handler's new watch), a
// proof, and a reorg. The sink's order, the node's index order and the delivered order agree.
func TestPlaces(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		v := newEnv(t, e, envOpt{})
		v.instance("ov", true)
		v.start()
		addr := chain.WatchAddress("ov", "next/svc")
		var commits [][]chain.Emit
		// 1. f (mined) and t1 registered: one event.
		f := v.funded(2)
		t1 := v.chain.Spend(f, 0, 900, nil)
		commits = append(commits, v.register("ov", "/submit", t1))
		// 2. another registration: one event.
		u := v.chain.Spend(f, 1, 900, nil)
		commits = append(commits, v.register("ov", "/submit", u))
		// 3. t1 mined; then t2 (spending t1) registered with a BEEF that proves t1: the record step
		// tells ov t1 is mined, the handler tells it t2 is watched — two events in ONE commit.
		v.headers(v.chain.Mine(t1))
		t2 := v.chain.Spend(t1, 0, 800, nil)
		two := v.register("ov", "/submit", t2)
		if len(two) != 2 {
			t.Fatalf("one commit, %d events to ov (want 2): %+v", len(two), two)
		}
		commits = append(commits, two)
		// 4. t2 mined and its proof offered: one event, from a commit that is not a registration.
		hdr := v.chain.Height()
		v.headers(v.chain.Mine(t2))
		if _, err := v.svc.OfferProof(context.Background(), chain.Proof{Txid: t2.TxID().String(), Path: t2.MerklePath.Bytes()}); err != nil {
			t.Fatal(err)
		}
		// 5. a reorg: a longer branch from below t2's block (two empty blocks) — ov hears t2 again.
		before := len(v.emits(addr))
		v.chain.Fork(hdr)
		v.headersFrom(hdr+1, v.chain.Empty(), v.chain.Empty())
		reorged := len(v.emits(addr)) > before
		all := v.emits(addr)
		for i := 1; i < len(all); i++ {
			if order(*all[i-1].Place, *all[i].Place) >= 0 {
				t.Fatalf("emit %d at %v is not above emit %d at %v", i, *all[i].Place, i-1, *all[i-1].Place)
			}
		}
		for k := 1; k < len(commits); k++ {
			prev, cur := commits[k-1], commits[k]
			if order(*prev[len(prev)-1].Place, *cur[0].Place) >= 0 {
				t.Fatalf("commit %d's first event %v is not above commit %d's last %v", k, *cur[0].Place, k-1, *prev[len(prev)-1].Place)
			}
		}
		if order(*two[0].Place, *two[1].Place) >= 0 || two[0].Place.S >= two[1].Place.S {
			t.Fatalf("two events of one commit: %v then %v", *two[0].Place, *two[1].Place)
		}
		idx := v.nodeEvents(addr)
		if len(idx) != len(all) {
			t.Fatalf("the index holds %d, the sink saw %d", len(idx), len(all))
		}
		for i := range idx {
			if order(idx[i], *all[i].Place) != 0 {
				t.Fatalf("index %d %v, sink %v", i, idx[i], *all[i].Place)
			}
		}
		v.wait(all, Delivered)
		v.exactly("ov", "next/svc")
		t.Logf("%d events to one watcher over %d registrations, a proof and a reorg (reorg told: %v)", len(all), len(commits), reorged)
		if !reorged {
			t.Fatal("the reorg told ov nothing")
		}
	})
}

// M11: `woken` is cleared BEFORE the node view is opened. An event saved after the loop's view was
// opened — its wake-up arriving before the loop's end check — is delivered by that loop, with no other
// wake-up. (Moving the clear after the read makes this test fail: the wake-up is erased.)
func TestWokenBeforeRead(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		v := newEnv(t, e, envOpt{})
		v.instanceRows("ov", oneRows, true) // one callback: one loop
		txs := v.spends(2)
		// E1 registered before the start: the start's pass wakes ov.
		v.register("ov", "/submit", txs[0])
		var views atomic.Int32
		var fired atomic.Bool
		v.f.setView(func(set string) {
			if set != node {
				return
			}
			// The pass's own view of the node (its routes) is the 1st; ov's loop's page is the 2nd.
			if views.Add(1) != 2 || !fired.CompareAndSwap(false, true) {
				return
			}
			done := make(chan struct{})
			go func() { // E2 saved and its wake-up sent while the page's view is open at E1's state
				defer close(done)
				v.register("ov", "/submit", txs[1])
			}()
			<-done
		})
		v.start()
		eventually(t, 10*time.Second, "both events delivered by the loop the start woke", func() bool {
			return len(v.doors("ov", "next/svc")) == 2
		})
		v.f.setView(nil)
		if !fired.Load() {
			t.Fatal("the page view was not reached")
		}
		v.exactly("ov", "next/svc")
	})
}

var _ = chaintest.BEEF

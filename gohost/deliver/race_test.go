package deliver

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shruggr/skein/gohost/chain"
	"github.com/shruggr/skein/gohost/kernel"
)

// R1: many watchers at once — 64 instances, 16 goroutines registering 320 distinct transactions to
// random instances: every event delivered exactly once, every marker the node's newest place.
func TestManyWatchers(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		v := newEnv(t, e, envOpt{size: 16})
		const nInst, nGo, nTx = 64, 16, 320
		hs := make([]string, nInst)
		for i := range hs {
			hs[i] = fmt.Sprintf("w%02d", i)
			v.instanceRows(hs[i], oneRows, true)
		}
		v.start()
		txs := v.spends(nTx)
		var next atomic.Int32
		var wg sync.WaitGroup
		for g := 0; g < nGo; g++ {
			wg.Add(1)
			go func(seed int64) {
				defer wg.Done()
				r := rand.New(rand.NewSource(seed))
				for {
					i := int(next.Add(1)) - 1
					if i >= nTx {
						return
					}
					h := hs[r.Intn(nInst)]
					evs := v.register(h, "/submit", txs[i])
					v.wait(evs, Delivered)
				}
			}(int64(g))
		}
		wg.Wait()
		if !v.settledAll(30 * time.Second) {
			t.Fatal("a loop still runs")
		}
		total := 0
		for _, h := range hs {
			total += len(v.exactly(h, "next/svc"))
		}
		if total != nTx {
			t.Fatalf("%d delivered, %d registered", total, nTx)
		}
	})
}

// R2: one slow watcher does not hold another: A's turn held (its events wait); B, C, D keep receiving
// and committing; A delivers all of its own once released.
func TestSlowWatcher(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		v := newEnv(t, e, envOpt{})
		for _, h := range []string{"A", "B", "C", "D"} {
			v.instanceRows(h, oneRows, true)
		}
		v.start()
		txs := v.spends(20)
		release := v.hold("A")
		var aEvs []chain.Emit
		for i := 0; i < 5; i++ {
			aEvs = append(aEvs, v.register("A", "/submit", txs[i])...)
		}
		var wg sync.WaitGroup
		for k, h := range []string{"B", "C", "D"} {
			wg.Add(1)
			go func(k int, h string) {
				defer wg.Done()
				for i := 0; i < 5; i++ {
					evs := v.register(h, "/submit", txs[5+k*5+i])
					v.wait(evs, Delivered)
				}
			}(k, h)
		}
		wg.Wait()
		if n := len(v.doors("A", "next/svc")); n != 0 {
			t.Fatalf("A got %d while held", n)
		}
		release()
		v.wait(aEvs, Delivered)
		for _, h := range []string{"A", "B", "C", "D"} {
			if n := len(v.exactly(h, "next/svc")); n != 5 {
				t.Fatalf("%s: %d", h, n)
			}
		}
	})
}

// R3: a stop mid-stream and a start deliver exactly the missing ones: registrations go on while the
// Deliverer is closed; the host (pool, Pebble) is stopped and started again: every node event is
// logged once across both runs.
func TestStopMidStream(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		s := newStopped(t, e, 0)
		const nInst, nTx = 16, 96
		hs := make([]string, nInst)
		for i := range hs {
			hs[i] = fmt.Sprintf("w%02d", i)
			s.v.instanceRows(hs[i], oneRows, true)
		}
		s.v.start()
		txs := s.v.spends(nTx)
		var next atomic.Int32
		var wg sync.WaitGroup
		for g := 0; g < 8; g++ {
			wg.Add(1)
			go func(seed int64) {
				defer wg.Done()
				r := rand.New(rand.NewSource(seed))
				for {
					i := int(next.Add(1)) - 1
					if i >= nTx {
						return
					}
					if i == nTx/2 {
						s.v.current().Close() // the delivery side stops; the node goes on
					}
					s.v.register(hs[r.Intn(nInst)], "/submit", txs[i])
				}
			}(int64(g))
		}
		wg.Wait()
		v := s.restart(0)
		if !v.settledAll(30 * time.Second) {
			t.Fatal("a loop still runs")
		}
		total := 0
		for _, h := range hs {
			total += len(v.exactly(h, "next/svc"))
		}
		if total != nTx {
			t.Fatalf("%d delivered, %d registered", total, nTx)
		}
	})
}

// R4: Waits racing wake-ups and a loop's end (each answered once, none lost), then Close with waiters
// whose watcher's turn is held: every one answered ErrClosed, no loop left.
func TestWaitRaces(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		v := newEnv(t, e, envOpt{})
		v.instanceRows("ov", oneRows, true)
		v.start()
		evs := v.register("ov", "/submit", v.spends(1)[0])
		v.wait(evs, Delivered)
		addr, place := evs[0].Address, *evs[0].Place
		d := v.current()
		var wg sync.WaitGroup
		var answered atomic.Int32
		for i := 0; i < 1000; i++ {
			wg.Add(2)
			go func() {
				defer wg.Done()
				r, err := d.Wait(context.Background(), addr, place)
				if err != nil || r.Outcome != Delivered {
					t.Errorf("%+v %v", r, err)
				}
				answered.Add(1)
			}()
			go func() { defer wg.Done(); d.wake(addr, "ov", "next/svc") }()
		}
		wg.Wait()
		if answered.Load() != 1000 {
			t.Fatalf("%d answered", answered.Load())
		}
		// Waiters on a held watcher, then Close.
		tx := v.spends(1)[0]
		release := v.hold("ov")
		defer release()
		pending := v.register("ov", "/submit", tx)
		errs := make(chan error, 10)
		for i := 0; i < 10; i++ {
			go func() {
				_, err := d.Wait(context.Background(), addr, *pending[0].Place)
				errs <- err
			}()
		}
		time.Sleep(50 * time.Millisecond)
		d.Close()
		for i := 0; i < 10; i++ {
			if err := <-errs; !errors.Is(err, ErrClosed) {
				t.Fatalf("%v", err)
			}
		}
		d.mu.Lock()
		left := len(d.ws)
		d.mu.Unlock()
		if left != 0 {
			t.Fatalf("%d watchers left", left)
		}
	})
}

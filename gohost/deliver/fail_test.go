package deliver

import (
	"bytes"
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ipfs/go-cid"

	"github.com/shruggr/skein/gohost/chain"
	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/internal/chaintest"
	"github.com/shruggr/skein/gohost/kernel"
	"github.com/shruggr/skein/gohost/store"
)

// M5, case A: an emit that never reaches the Deliverer (the sink wired without it for one node
// commit), then a later live event of the same watcher: both delivered, in order, once each.
func TestMissedWakeUp(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		v := newEnv(t, e, envOpt{})
		v.instance("ov", true)
		v.start()
		txs := v.spends(2)
		v.noH7.Store(true)
		lost := v.register("ov", "/submit", txs[0])
		v.noH7.Store(false)
		live := v.register("ov", "/submit", txs[1])
		v.wait(live, Delivered)
		got := v.exactly("ov", "next/svc")
		if len(got) != 2 || order(got[0], *lost[0].Place) != 0 || order(got[1], *live[0].Place) != 0 {
			t.Fatalf("%v", got)
		}
	})
}

// M5, case A′: the same with no later event: nothing is delivered until something wakes the watcher
// (a missed wake-up only delays); a Wait does, and it is delivered once.
func TestMissedWakeUpAlone(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		v := newEnv(t, e, envOpt{})
		v.instance("ov", true)
		v.start()
		tx := v.spends(1)[0]
		v.noH7.Store(true)
		lost := v.register("ov", "/submit", tx)
		v.noH7.Store(false)
		time.Sleep(200 * time.Millisecond)
		if got := v.doors("ov", "next/svc"); len(got) != 0 {
			t.Fatalf("delivered with no wake-up: %v", got)
		}
		v.wait(lost, Delivered)
		v.exactly("ov", "next/svc")
	})
}

// M5, case B: the node's kernel dies after the save that made a watcher's event durable and before
// its outbox was handed over (a store read failing in the same kick, after the processed save): the
// event is in the node's index but never reaches the sink. The pool's `failed` notice reaches the
// Deliverer and its pass wakes every watcher: the event is delivered; a later live event of that
// watcher follows it, in order. Without the `failed` notice it waits for the next wake-up.
func TestFailedNotice(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		for _, withFailed := range []bool{true, false} {
			v := newEnv(t, e, envOpt{})
			v.instance("ov1", true)
			v.start()
			v.noFailed.Store(!withFailed)
			txs := v.spends(2)
			// The node's 2nd pointer-moving save of the registration's COMMIT (the processed state)
			// arms a failure of the node writer's next store read.
			var saves atomic.Int32
			var armed atomic.Bool
			v.f.setSave(func(set string) error {
				if set == node && saves.Add(1) == 2 {
					armed.Store(true)
				}
				return nil
			})
			v.f.setGet(func(set string, writer bool, _ []byte) ([]byte, error) {
				if set == node && writer && armed.Load() {
					return nil, errDisk
				}
				return nil, nil
			})
			regs := v.submit("ov1", "/submit", chaintest.BEEF(t, txs[0]))
			v.f.setSave(nil)
			v.f.setGet(nil)
			if len(regs) != 1 || !errors.Is(regs[0].Err, kernel.ErrDead) {
				t.Fatalf("R1: %+v", regs)
			}
			addr := chain.WatchAddress("ov1", "next/svc")
			if n := len(v.nodeEvents(addr)); n != 1 {
				t.Fatalf("the node holds %d events for ov1", n)
			}
			if n := len(v.emits(addr)); n != 0 {
				t.Fatalf("ov1's event reached the sink (%d): the outbox was handed over", n)
			}
			if withFailed {
				eventually(t, 10*time.Second, "ov1's event delivered by the pass", func() bool { return len(v.doors("ov1", "next/svc")) == 1 })
			} else {
				time.Sleep(300 * time.Millisecond)
				if n := len(v.doors("ov1", "next/svc")); n != 0 {
					t.Fatalf("delivered with no wake-up: %d", n)
				}
			}
			live := v.register("ov1", "/submit", txs[1])
			v.wait(live, Delivered)
			if got := v.exactly("ov1", "next/svc"); len(got) != 2 {
				t.Fatalf("%v", got)
			}
			v.close()
		}
	})
}

// The watcher's ENTRY save refused twice (the pool's one retry too): ErrNotAppended, nothing at the
// watcher; the Deliverer retries after its back-off; delivered once.
func TestEntrySaveFails(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		v := newEnv(t, e, envOpt{})
		v.instance("ov", true)
		v.start()
		tx := v.spends(1)[0]
		v.f.setSave(failNth("ov", 1, 2, store.ErrPointerMoved))
		evs := v.register("ov", "/submit", tx)
		v.wait(evs, Delivered)
		v.f.setSave(nil)
		v.exactly("ov", "next/svc")
		if n := v.current().cost.retries.Load(); n < 1 {
			t.Fatalf("%d retries", n)
		}
	})
}

// The watcher's PROCESSED save fails: ERR_APPENDED — committed (the entry and the marker), never
// offered again; a new start offers nothing.
func TestProcessedSaveFails(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		v := newEnv(t, e, envOpt{})
		v.instance("ov", true)
		v.start()
		tx := v.spends(1)[0]
		v.f.setSave(failNth("ov", 2, 1, errDisk))
		evs := v.register("ov", "/submit", tx)
		v.wait(evs, Delivered)
		v.f.setSave(nil)
		v.exactly("ov", "next/svc")
		if n := v.current().cost.offers.Load(); n != 1 {
			t.Fatalf("offered %d times", n)
		}
		v.renew()
		if !v.settledAll(10 * time.Second) {
			t.Fatal("a loop still runs")
		}
		if n := v.current().cost.offers.Load(); n != 0 {
			t.Fatalf("offered %d times after the start", n)
		}
		v.exactly("ov", "next/svc")
	})
}

// A store read failing inside the watcher's job kills its kernel (kernel.ErrDead): retried; delivered
// once.
func TestKernelDies(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		v := newEnv(t, e, envOpt{})
		v.instance("ov", true)
		v.start()
		tx := v.spends(1)[0]
		v.noH7.Store(true)
		evs := v.register("ov", "/submit", tx)
		v.noH7.Store(false)
		var armed atomic.Bool
		armed.Store(true)
		v.f.setGet(func(set string, writer bool, _ []byte) ([]byte, error) {
			if set == "ov" && writer && armed.CompareAndSwap(true, false) {
				return nil, errDisk
			}
			return nil, nil
		})
		v.wait(evs, Delivered)
		v.f.setGet(nil)
		if armed.Load() {
			t.Fatal("the job's store read never failed")
		}
		v.exactly("ov", "next/svc")
		if n := v.current().cost.retries.Load(); n < 1 {
			t.Fatalf("%d retries", n)
		}
	})
}

// The node's set unreadable for a while (its page view's kernel dies; its blocks cannot be read):
// retried with the back-off, holding no turn while it waits; delivered once.
func TestStoreFails(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		v := newEnv(t, e, envOpt{})
		v.instance("ov", true)
		v.start()
		tx := v.spends(1)[0]
		v.noH7.Store(true)
		evs := v.register("ov", "/submit", tx)
		v.noH7.Store(false)
		var failing atomic.Bool
		failing.Store(true)
		v.f.setGet(func(set string, writer bool, _ []byte) ([]byte, error) {
			if set == node && !writer && failing.Load() {
				return nil, errDisk
			}
			return nil, nil
		})
		done := make(chan Result, 1)
		go func() { done <- v.wait(evs, Delivered) }()
		eventually(t, 10*time.Second, "two retries", func() bool { return v.current().cost.retries.Load() >= 2 })
		if q := v.p.Stats().Queues; q != 0 {
			t.Fatalf("%d queues held while waiting to retry", q)
		}
		failing.Store(false)
		<-done
		v.f.setGet(nil)
		v.exactly("ov", "next/svc")
	})
}

// A defect (a carried block whose bytes are not its CID's: the watcher's CHECK answers invalid) PARKS
// the watcher until the next start: Wait says Stopped, later wake-ups are ignored; a new start
// delivers everything from the marker.
func TestPark(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		v := newEnv(t, e, envOpt{})
		v.instance("ov", true)
		v.start()
		txs := v.spends(2)
		v.noH7.Store(true)
		evs := v.register("ov", "/submit", txs[0])
		v.noH7.Store(false)
		rec, _ := dagcbor.Map(evs[0].Message)
		bad := map[string]bool{}
		for _, b := range rec["blocks"].([]any) {
			bad[string(b.(cid.Cid).Bytes())] = true
		}
		v.f.setGet(func(set string, writer bool, c []byte) ([]byte, error) {
			if set == node && !writer && bad[string(c)] {
				return []byte("not the transaction"), nil
			}
			return nil, nil
		})
		r := v.wait(evs, Stopped)
		v.f.setGet(nil)
		if r.Reason == "" || !bytes.Contains([]byte(r.Reason), []byte("hash")) {
			t.Fatalf("%+v", r)
		}
		later := v.register("ov", "/submit", txs[1])
		time.Sleep(200 * time.Millisecond)
		if n := len(v.doors("ov", "next/svc")); n != 0 {
			t.Fatalf("a parked watcher got %d", n)
		}
		if r := v.wait(later, Stopped); r.Outcome != Stopped {
			t.Fatal(r)
		}
		v.renew()
		v.wait(later, Delivered)
		v.exactly("ov", "next/svc")
	})
}

// A node event for a handle with no instance record (a set that is not an instance): parked, no job.
func TestNotInstance(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		v := newEnv(t, e, envOpt{})
		v.instance("ghost", false)
		v.start()
		evs := v.register("ghost", "/submit", v.spends(1)[0])
		r := v.wait(evs, Stopped)
		if !bytes.Contains([]byte(r.Reason), []byte("not an instance")) {
			t.Fatalf("%+v", r)
		}
		if n := v.current().cost.offers.Load(); n != 0 || len(v.doors("ghost", "next/svc")) != 0 {
			t.Fatalf("offered %d", n)
		}
	})
}

// Wait's other answers: a place the node holds no event at (ErrNoEvent); ctx expiry while the
// watcher's turn is held; before Resume; after Close.
func TestWait(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		v := newEnv(t, e, envOpt{})
		v.instance("ov", true)
		addr := chain.WatchAddress("ov", "next/svc")
		if _, err := v.current().Wait(context.Background(), addr, chain.Place{S: 1}); !errors.Is(err, ErrNotStarted) {
			t.Fatal(err)
		}
		v.start()
		evs := v.register("ov", "/submit", v.spends(1)[0])
		v.wait(evs, Delivered)
		v.wait(evs, Delivered) // settled earlier: from the marker
		far := *evs[0].Place
		far.S += 1000
		if _, err := v.current().Wait(context.Background(), addr, far); !errors.Is(err, ErrNoEvent) {
			t.Fatalf("%v", err)
		}
		tx := v.spends(1)[0]
		release := v.hold("ov")
		pending := v.register("ov", "/submit", tx)
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		if _, err := v.current().Wait(ctx, addr, *pending[0].Place); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal(err)
		}
		cancel()
		release()
		v.wait(pending, Delivered)
		if _, err := v.current().Wait(context.Background(), "nope", far); err == nil {
			t.Fatal("a bad address waited")
		}
		v.current().Close()
		if _, err := v.current().Wait(context.Background(), addr, far); !errors.Is(err, ErrClosed) {
			t.Fatal(err)
		}
	})
}

// WaitLatest (H6's ERR_KNOWN note): one instance registers one transaction twice at once — one
// commits, the other is refused ERR_KNOWN with no event of its own; WaitLatest returns only once
// the first's event has committed at the watcher. A watcher the node never told: Nothing.
func TestWaitLatest(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		v := newEnv(t, e, envOpt{})
		v.instance("ov", true)
		v.start()
		addr := chain.WatchAddress("ov", "next/svc")
		if r, err := v.current().WaitLatest(context.Background(), addr); err != nil || r.Outcome != Nothing {
			t.Fatalf("%+v %v", r, err)
		}
		tx := v.spends(1)[0]
		release := v.hold("ov")
		type out struct{ regs []chain.Registration }
		ch := make(chan out, 2)
		for i := 0; i < 2; i++ {
			go func() { ch <- out{v.submit("ov", "/submit", chaintest.BEEF(t, tx))} }()
		}
		a, b := <-ch, <-ch
		known := 0
		for _, o := range []out{a, b} {
			if len(o.regs[0].Events) == 0 {
				known++
			}
		}
		if known != 1 {
			t.Fatalf("%d registrations without an event", known)
		}
		done := make(chan Result, 1)
		go func() {
			r, err := v.current().WaitLatest(context.Background(), addr)
			if err != nil {
				t.Error(err)
			}
			done <- r
		}()
		select {
		case r := <-done:
			t.Fatalf("answered before the delivery could run: %+v", r)
		case <-time.After(100 * time.Millisecond):
		}
		release()
		if r := <-done; r.Outcome != Delivered {
			t.Fatalf("%+v", r)
		}
		if n := len(v.doors("ov", "next/svc")); n != 1 {
			t.Fatalf("%d", n)
		}
	})
}

// After every watcher got its events: no map entry, no goroutine above the baseline, no queue.
func TestIdleHoldsNothing(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		v := newEnv(t, e, envOpt{})
		const n = 50
		hs := make([]string, n)
		for i := range hs {
			hs[i] = "w" + string(rune('A'+i%26)) + string(rune('a'+i/26))
			v.instanceRows(hs[i], oneRows, true)
		}
		v.start()
		if !v.settledAll(10 * time.Second) {
			t.Fatal("the start's loops still run")
		}
		base := goroutines()
		txs := v.spends(n)
		var last [][]chain.Emit
		for i, h := range hs {
			last = append(last, v.register(h, "/submit", txs[i]))
		}
		for _, evs := range last {
			v.wait(evs, Delivered)
		}
		if !v.settledAll(10 * time.Second) {
			t.Fatal("a loop still runs")
		}
		d := v.current()
		d.mu.Lock()
		left := len(d.ws)
		d.mu.Unlock()
		if left != 0 || v.p.Stats().Queues != 0 {
			t.Fatalf("%d watchers, %d queues held", left, v.p.Stats().Queues)
		}
		eventually(t, 5*time.Second, "goroutines back to the baseline", func() bool { return goroutines() <= base })
		for _, h := range hs {
			v.exactly(h, "next/svc")
		}
	})
}

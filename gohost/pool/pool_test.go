package pool

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ipfs/go-cid"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/kernel"
	"github.com/shruggr/skein/gohost/store"
	"github.com/shruggr/skein/gohost/store/mem"
)

// The flows a caller uses: a read, a refusal, READY then a commit, a hand-off-free event job.
func TestFlows(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		eachStore(t, func(t *testing.T, s store.Engine) {
			p, rec := newPool(t, e, s, Config{})
			makeInstance(t, p, "a")
			// A read: the read row answers at CHECK.
			if err := p.View(context.Background(), "a", func(c *Call) error {
				r := asMap(t, ok(t)(c.Check(request("/r", nil))))
				if r["read"] == nil {
					t.Fatalf("%v", r)
				}
				if len(c.At()) == 0 || c.Handle() != "a" {
					t.Fatal("At/Handle")
				}
				// A refusal: no row.
				f := asMap(t, ok(t)(c.Check(request("/nothing", nil))))
				if asMap(t, f["refused"])["status"] != int64(404) {
					t.Fatalf("%v", f)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			before := logLen(t, p, "a")
			c := commit(t, p, "a", "/c")
			if committed(c)["answer"] == nil || c.Appended.Defined() {
				t.Fatalf("%+v", c)
			}
			if logLen(t, p, "a") != before+1 {
				t.Fatal("one entry")
			}
			// An emit reaches the sink, in the commit's job.
			commit(t, p, "a", "/ping")
			if len(rec.of("a", "emit")) != 1 {
				t.Fatalf("%v", rec.of("a", ""))
			}
			// A view of a set with no state.
			if err := p.View(context.Background(), "nobody", func(*Call) error { return nil }); !errors.Is(err, ErrNoState) {
				t.Fatal(err)
			}
			st := p.Stats()
			if st.Queues != 0 || st.Live != st.Idle {
				t.Fatalf("%+v", st)
			}
		})
	})
}

// Many views of one instance while it commits: every view answers at its own state; a view of an
// instance whose turn is held completes (reads never wait for commits).
func TestViewsWhileCommitting(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		eachStore(t, func(t *testing.T, s store.Engine) {
			p, _ := newPool(t, e, s, Config{Size: 8})
			makeInstance(t, p, "a")
			done := make(chan struct{})
			var wg sync.WaitGroup
			var views atomic.Int64
			for g := 0; g < 8; g++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for {
						select {
						case <-done:
							return
						default:
						}
						err := p.View(context.Background(), "a", func(c *Call) error {
							st := asMap(t, ok(t)(c.Op("state", nil)))
							if !bytes.Equal(st["state"].(cid.Cid).Bytes(), c.At()) {
								t.Errorf("a view answers at %v, opened at %x", st["state"], c.At())
							}
							if r := asMap(t, ok(t)(c.Check(request("/r", nil)))); r["read"] == nil {
								t.Errorf("%v", r)
							}
							return nil
						})
						if err != nil {
							t.Error(err)
							return
						}
						views.Add(1)
					}
				}()
			}
			for i := 0; i < 40; i++ {
				commit(t, p, "a", "/c")
			}
			// The turn held: a view still completes.
			hold, held := make(chan struct{}), make(chan struct{})
			go p.Job(context.Background(), "a", func(*Writer) error { close(held); <-hold; return nil })
			<-held
			n := views.Load()
			eventually(t, "views while the turn is held", func() bool { return views.Load() > n+8 })
			close(hold)
			close(done)
			wg.Wait()
		})
	})
}

// Jobs of one instance run strictly in the order they reached its queue, one at a time.
func TestCommitsInOrder(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		p, _ := newPool(t, e, mem.New("node"), Config{Size: 8})
		makeInstance(t, p, "a")
		const n = 50
		readies := make([]dagcbor.Raw, n)
		for i := range readies {
			readies[i] = check(t, p, "a", "/c")
		}
		hold, held := make(chan struct{}), make(chan struct{})
		go p.Job(context.Background(), "a", func(*Writer) error { close(held); <-hold; return nil })
		<-held
		var order []int
		var inflight atomic.Int32
		var wg sync.WaitGroup
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				err := p.Job(context.Background(), "a", func(w *Writer) error {
					if inflight.Add(1) != 1 {
						t.Error("two jobs of one instance at once")
					}
					defer inflight.Add(-1)
					order = append(order, i)
					c, err := w.Commit(readies[i])
					if err == nil && committed(c) == nil {
						t.Errorf("%d: %+v", i, c)
					}
					return err
				})
				if err != nil {
					t.Error(err)
				}
			}(i)
			eventually(t, "queued", func() bool { return p.waiting("a") == i+1 })
		}
		close(hold)
		wg.Wait()
		for i, x := range order {
			if x != i {
				t.Fatalf("order %v", order)
			}
		}
		if logLen(t, p, "a") != n+1 || p.Stats().Queues != 0 {
			t.Fatal("log or queue")
		}
	})
}

// Jobs of different instances overlap in time.
func TestInstancesOverlap(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		p, _ := newPool(t, e, mem.New("node"), Config{Size: 2})
		makeInstance(t, p, "a")
		makeInstance(t, p, "b")
		inA, inB := make(chan struct{}), make(chan struct{})
		var wg sync.WaitGroup
		run := func(h string, mine, other chan struct{}) {
			defer wg.Done()
			err := p.Job(context.Background(), h, func(*Writer) error {
				close(mine)
				select {
				case <-other:
					return nil
				case <-time.After(10 * time.Second):
					return errors.New("the other instance's job never ran beside this one")
				}
			})
			if err != nil {
				t.Error(err)
			}
		}
		wg.Add(2)
		go run("a", inA, inB)
		go run("b", inB, inA)
		wg.Wait()
	})
}

// A real pointer move between the pool's open and its save: the store answers ErrPointerMoved, the
// same READY is committed once more on a fresh writer, after the other writer's entry.
func TestPointerMovedRetry(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		eachStore(t, func(t *testing.T, s store.Engine) {
			f := &faulty{Engine: s}
			p, _ := newPool(t, e, f, Config{})
			makeInstance(t, p, "a")
			ready := check(t, p, "a", "/c")
			before := logLen(t, p, "a")
			var once sync.Once
			saves := 0
			f.set(func(set string) error {
				if set != "a" {
					return nil
				}
				saves++
				once.Do(func() {
					// Another writer, outside the pool, commits first.
					k, err := e.NewKernel()
					if err != nil {
						t.Fatal(err)
					}
					defer k.Discard()
					w, _ := s.Writer("a")
					if err := k.Open(w, kernel.Peers{Notify: func(string, []byte) {}}); err != nil {
						t.Fatal(err)
					}
					r, err := k.Check(request("/c", nil))
					if c := asMap(t, ok(t)(k.Commit(readyOf(t, r, err)))); c["committed"] == nil {
						t.Fatalf("%v", c)
					}
					k.Close()
				})
				return nil
			}, nil)
			var c Committed
			if err := p.Job(context.Background(), "a", func(w *Writer) error {
				var err error
				c, err = w.Commit(ready)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			f.set(nil, nil)
			if committed(c) == nil || logLen(t, p, "a") != before+2 {
				t.Fatalf("%+v, log %d → %d", c, before, logLen(t, p, "a"))
			}
			// The pool's first save was refused (the store's own compare), then its retry saved twice.
			if saves != 3 {
				t.Fatalf("%d pointer-moving saves", saves)
			}
		})
	})
}

// A pointer moved at every attempt: ErrNotAppended after exactly two; nothing of it in the log.
func TestNotAppendedTwice(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		f := &faulty{Engine: mem.New("node")}
		p, rec := newPool(t, e, f, Config{})
		makeInstance(t, p, "a")
		ready := check(t, p, "a", "/ping")
		before := logLen(t, p, "a")
		var refused atomic.Int32
		f.set(func(set string) error {
			if set == "a" {
				refused.Add(1)
				return store.ErrPointerMoved
			}
			return nil
		}, nil)
		err := p.Job(context.Background(), "a", func(w *Writer) error {
			_, err := w.Commit(ready)
			return err
		})
		f.set(nil, nil)
		if !errors.Is(err, ErrNotAppended) || refused.Load() != 2 {
			t.Fatalf("%v; %d refused", err, refused.Load())
		}
		if logLen(t, p, "a") != before || len(rec.of("a", "emit")) != 0 {
			t.Fatal("something of it was written or emitted")
		}
		commit(t, p, "a", "/c") // the instance goes on
	})
}

// ERR_APPENDED: the processed state's save fails. Never committed again; one Drain on a fresh writer
// processes it at once (its emit reaches the sink). With the drain failing too: Appended and the
// error; the next job's COMMIT processes it first.
func TestAppended(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		eachStore(t, func(t *testing.T, s store.Engine) {
			f := &faulty{Engine: s}
			p, rec := newPool(t, e, f, Config{})
			makeInstance(t, p, "a")
			job := func(ready dagcbor.Raw) (Committed, error) {
				var c Committed
				err := p.Job(context.Background(), "a", func(w *Writer) error {
					var err error
					c, err = w.Commit(ready)
					return err
				})
				return c, err
			}
			before := logLen(t, p, "a")
			ready := check(t, p, "a", "/ping")
			f.set(failNth("a", 2, 1, errDisk), nil)
			c, err := job(ready)
			f.set(nil, nil)
			if err != nil || !c.Appended.Defined() || c.Reply.Failed == nil || c.Reply.Failed.Code != kernel.FailedAppended {
				t.Fatalf("%+v %v", c, err)
			}
			if len(rec.of("a", "emit")) != 1 || logLen(t, p, "a") != before+1 {
				t.Fatal("the drain did not process it, or it was committed twice")
			}
			if st := stateOf(t, p, "a"); st["cursor"] != before+1 {
				t.Fatalf("%v", st)
			}
			// The drain fails too.
			ready = check(t, p, "a", "/ping")
			f.set(failNth("a", 2, 2, errDisk), nil)
			c, err = job(ready)
			f.set(nil, nil)
			if err == nil || !c.Appended.Defined() || len(rec.of("a", "emit")) != 1 {
				t.Fatalf("%+v %v", c, err)
			}
			commit(t, p, "a", "/c") // its COMMIT processes the leftover first
			if len(rec.of("a", "emit")) != 2 || logLen(t, p, "a") != before+3 {
				t.Fatal("the leftover was not processed by the next writer")
			}
			// A COMMIT that processes a leftover (its save and emit done) and then fails its own
			// append (ERR_NOT_APPENDED): the leftover's emit still reaches the sink, once.
			ready = check(t, p, "a", "/ping")
			f.set(failNth("a", 2, 2, errDisk), nil)
			if _, err := job(ready); err == nil {
				t.Fatal("no failure")
			}
			f.set(nil, nil)
			ready = check(t, p, "a", "/c")
			f.set(failNth("a", 2, 1, store.ErrPointerMoved), nil)
			c, err = job(ready)
			f.set(nil, nil)
			if err != nil || committed(c) == nil || len(rec.of("a", "emit")) != 3 || logLen(t, p, "a") != before+5 {
				t.Fatalf("%+v %v: %d emits, log %d", c, err, len(rec.of("a", "emit")), logLen(t, p, "a")-before)
			}
		})
	})
}

// A kernel killed mid-call (a store read fails inside the kernel): discarded, never reused; the
// instance's next job and view work; the one slot was freed.
func TestKernelDies(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		f := &faulty{Engine: mem.New("node")}
		p, _ := newPool(t, e, f, Config{Size: 1})
		makeInstance(t, p, "a")
		ready := check(t, p, "a", "/c")
		fail := func(set string) error {
			if set == "a" {
				return errDisk
			}
			return nil
		}
		gone := p.Stats().Discarded
		err := p.Job(context.Background(), "a", func(w *Writer) error {
			f.set(nil, fail)
			defer f.set(nil, nil)
			_, err := w.Commit(ready)
			return err
		})
		if !errors.Is(err, kernel.ErrDead) || p.Stats().Discarded != gone+1 {
			t.Fatalf("%v %+v", err, p.Stats())
		}
		err = p.View(context.Background(), "a", func(c *Call) error {
			f.set(nil, fail)
			defer f.set(nil, nil)
			_, err := c.Check(request("/r", nil))
			return err
		})
		if !errors.Is(err, kernel.ErrDead) || p.Stats().Discarded != gone+2 {
			t.Fatalf("%v %+v", err, p.Stats())
		}
		commit(t, p, "a", "/c")
		if st := p.Stats(); st.Live != st.Idle || st.Idle != 1 {
			t.Fatalf("%+v", st)
		}
	})
}

// brokenStore: every Writer and View fails.
type brokenStore struct{ store.Engine }

func (brokenStore) Writer(string) (store.Store, error) { return nil, errDisk }
func (brokenStore) View(string) (store.View, error)    { return nil, errDisk }

// The store fails at the open: the error; the kernel goes back unopened (not discarded).
func TestStoreFails(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		p, _ := newPool(t, e, brokenStore{mem.New("node")}, Config{Size: 1})
		if err := p.Job(context.Background(), "a", func(*Writer) error { return nil }); !errors.Is(err, errDisk) {
			t.Fatal(err)
		}
		if err := p.View(context.Background(), "a", func(*Call) error { return nil }); !errors.Is(err, errDisk) {
			t.Fatal(err)
		}
		if st := p.Stats(); st.Discarded != 0 || st.Idle != 1 || st.Made != 1 || st.Queues != 0 {
			t.Fatalf("%+v", st)
		}
	})
}

// Cancelled while queued, while waiting for a slot, between frames.
func TestCancel(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		p, _ := newPool(t, e, mem.New("node"), Config{Size: 1})
		makeInstance(t, p, "a")
		// Queued, then cancelled: never runs; the job behind it runs after the holder.
		hold, held := make(chan struct{}), make(chan struct{})
		go p.Job(context.Background(), "a", func(*Writer) error { close(held); <-hold; return nil })
		<-held
		ctx, cancel := context.WithCancel(context.Background())
		bErr := make(chan error)
		go func() {
			bErr <- p.Job(ctx, "a", func(*Writer) error { t.Error("a cancelled job ran"); return nil })
		}()
		eventually(t, "B queued", func() bool { return p.waiting("a") == 1 })
		cancel()
		if err := <-bErr; !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		cRan := make(chan struct{})
		go p.Job(context.Background(), "a", func(*Writer) error { close(cRan); return nil })
		eventually(t, "C queued", func() bool { return p.waiting("a") == 1 })
		close(hold)
		<-cRan
		eventually(t, "no queue", func() bool { return p.Stats().Queues == 0 })

		// Waiting for the one slot, then cancelled.
		hold, held = make(chan struct{}), make(chan struct{})
		go p.View(context.Background(), "a", func(*Call) error { close(held); <-hold; return nil })
		<-held
		ctx, cancel = context.WithTimeout(context.Background(), 20*time.Millisecond)
		if err := p.View(ctx, "a", func(*Call) error { return nil }); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal(err)
		}
		cancel()
		close(hold)

		// Cancelled between the check and the commit: the commit is not started; nothing written.
		ready := check(t, p, "a", "/c")
		before := logLen(t, p, "a")
		ctx, cancel = context.WithCancel(context.Background())
		err := p.Job(ctx, "a", func(w *Writer) error {
			cancel()
			_, err := w.Commit(ready)
			return err
		})
		if !errors.Is(err, context.Canceled) || logLen(t, p, "a") != before {
			t.Fatal(err)
		}
	})
}

// The turn granted at the moment its waiter gives up is handed on, never lost.
func TestGrantedWhileCancelling(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		p, _ := newPool(t, e, mem.New("node"), Config{})
		for i := 0; i < 1000; i++ {
			if err := p.acquire(context.Background(), "q"); err != nil { // the holder
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			got := make(chan error)
			go func() { got <- p.acquire(ctx, "q") }()
			eventually(t, "queued", func() bool { return p.waiting("q") == 1 })
			go p.release("q")
			cancel()
			if err := <-got; err == nil {
				p.release("q")
			}
			done := make(chan struct{})
			go func() {
				if err := p.acquire(context.Background(), "q"); err == nil {
					p.release("q")
				}
				close(done)
			}()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatalf("round %d: the turn was lost", i)
			}
			if p.waiting("q") != -1 {
				t.Fatalf("round %d: a queue is left", i)
			}
		}
	})
}

// Nested borrows never wait (the outer call holds the only slot), stop at depth 1, and stay within
// 2 × Size kernels under load.
func TestNested(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		var pp atomic.Pointer[Pool]
		var maxLive atomic.Int64
		var kept atomic.Pointer[Asker]
		var innerReason atomic.Value
		chain := func(ctx context.Context, from *Asker, v []byte) ([]byte, error) {
			kept.Store(from)
			if from.Handle() != "a" {
				t.Errorf("asked by %q", from.Handle())
			}
			err := from.View(ctx, "a", func(c *Call) error {
				l := int64(pp.Load().Stats().Live)
				for m := maxLive.Load(); l > m && !maxLive.CompareAndSwap(m, l); m = maxLive.Load() {
				}
				if err := from.View(ctx, "a", func(*Call) error { return nil }); !errors.Is(err, ErrNested) {
					t.Errorf("depth 2: %v", err)
				}
				// The nested kernel has no chain peer.
				r := asMap(t, ok(t)(c.Check(request("/state", nil))))
				innerReason.Store(asMap(t, r["refused"])["reason"])
				return nil
			})
			if err != nil {
				return nil, err
			}
			return dagcbor.Encode(map[string]any{"root": nil})
		}
		p, _ := newPool(t, e, mem.New("node"), Config{Size: 1, Chain: chain})
		pp.Store(p)
		makeInstance(t, p, "a")
		outer := func() {
			p := pp.Load()
			if err := p.View(context.Background(), "a", func(c *Call) error {
				r := asMap(t, ok(t)(c.Check(request("/state", nil))))
				if f := asMap(t, r["refused"]); f["status"] != int64(418) || f["reason"] != "root null" {
					t.Errorf("%v", r)
				}
				return nil
			}); err != nil {
				t.Error(err)
			}
		}
		outer()
		if r, _ := innerReason.Load().(string); !strings.Contains(r, "no chain") {
			t.Fatalf("the nested kernel's chain: %q", r)
		}
		if err := kept.Load().View(context.Background(), "a", func(*Call) error { return nil }); !errors.Is(err, ErrDone) {
			t.Fatal(err)
		}
		// Under load: Size 2, 32 goroutines.
		p2, _ := newPool(t, e, p.cfg.Store, Config{Size: 2, Chain: chain})
		pp.Store(p2)
		maxLive.Store(0)
		var wg sync.WaitGroup
		for g := 0; g < 32; g++ {
			wg.Add(1)
			go func() { defer wg.Done(); outer() }()
		}
		wg.Wait()
		if st := p2.Stats(); maxLive.Load() > 4 || st.Live > 4 || st.Nested != 32 {
			t.Fatalf("max live %d, %+v", maxLive.Load(), st)
		}
	})
}

// The sink sees every notice of one instance in the kernel's order, with jobs from many goroutines;
// an `answered` for a waiting thread comes in the job that woke it.
func TestNoticesInOrder(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		p, rec := newPool(t, e, mem.New("node"), Config{Size: 4})
		makeInstance(t, p, "a")
		var wg sync.WaitGroup
		const g, n = 8, 10
		for i := 0; i < g; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for j := 0; j < n; j++ {
					commit(t, p, "a", "/ping")
				}
			}()
		}
		wg.Wait()
		emits := rec.of("a", "emit")
		if len(emits) != g*n {
			t.Fatalf("%d emits", len(emits))
		}
		last := int64(-1)
		for _, x := range emits {
			m, err := dagcbor.Map(x.V)
			if err != nil {
				t.Fatal(err)
			}
			pl := asMap(t, m["place"])
			at := pl["s"].(int64)*1000 + pl["i"].(int64)
			if at <= last {
				t.Fatalf("out of order: %v after %d", pl, last)
			}
			last = at
		}
		// answered: a thread that waits, woken by a later /ping.
		w := committed(commit(t, p, "a", "/await"))
		if w["state"] != "waiting" {
			t.Fatalf("%v", w)
		}
		commit(t, p, "a", "/ping")
		ans := rec.of("a", "answered")
		if len(ans) != 1 {
			t.Fatalf("%d answered", len(ans))
		}
		m, _ := dagcbor.Map(ans[0].V)
		if !m["thread"].(cid.Cid).Equals(w["thread"].(cid.Cid)) {
			t.Fatalf("%v", m)
		}
	})
}

// The memory bound: a small one discards a kernel that ran a 16 MiB program; the default keeps a
// kernel that runs one program nested in another.
func TestMemoryBound(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		s := mem.New("node")
		p, _ := newPool(t, e, s, Config{Size: 1, MaxMemory: 20 << 20})
		ps := makeInstance(t, p, "a")
		call := func(p *Pool, prog cid.Cid, fn string, arg []byte) {
			if err := p.View(context.Background(), "a", func(c *Call) error {
				r := asMap(t, ok(t)(c.Op("call", map[string]any{"program": prog, "fn": fn, "arg": arg, "now": 1})))
				if r["ok"] != true {
					t.Errorf("%v", r)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}
		gone := p.Stats().Discarded
		call(p, ps.next, "pass", []byte{})
		if st := p.Stats(); st.Discarded != gone+1 || st.Idle != 0 {
			t.Fatalf("%+v", st)
		}
		p2, _ := newPool(t, e, s, Config{Size: 1})
		for i := 0; i < 20; i++ {
			call(p2, ps.probe, "nest", ps.probe.Bytes())
			call(p2, ps.next, "pass", []byte{})
		}
		if st := p2.Stats(); st.Discarded != 0 || st.Made != 1 {
			t.Fatalf("%+v", st)
		}
	})
}

// Thousands of instances touched once each leave no queue, no goroutine, no kernel beyond the idle.
func TestThousandsLeaveNothing(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		p, _ := newPool(t, e, mem.New("node"), Config{Size: 8})
		base := runtime.NumGoroutine()
		const n, g = 2000, 32
		var wg sync.WaitGroup
		for w := 0; w < g; w++ {
			wg.Add(1)
			go func(w int) {
				defer wg.Done()
				for i := w; i < n; i += g {
					h := fmt.Sprint("i", i)
					makeInstance(t, p, h)
					if err := p.View(context.Background(), h, func(c *Call) error {
						_, err := c.Op("tip", nil)
						return err
					}); err != nil {
						t.Error(err)
					}
				}
			}(w)
		}
		wg.Wait()
		eventually(t, "goroutines back", func() bool { return runtime.NumGoroutine() <= base })
		if st := p.Stats(); st.Queues != 0 || st.Idle > 8 || st.Live != st.Idle || len(p.queues) != 0 {
			t.Fatalf("%+v", st)
		}
	})
}

// Recover: a leftover a failed commit left (its drain failing too) is processed by a new pool's
// Recover; its emit reaches that pool's sink.
func TestRecover(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		s := pebbleStore(t)
		f := &faulty{Engine: s}
		p, _ := newPool(t, e, f, Config{})
		makeInstance(t, p, "a")
		ready := check(t, p, "a", "/ping")
		f.set(failNth("a", 2, 2, errDisk), nil)
		var c Committed
		err := p.Job(context.Background(), "a", func(w *Writer) error {
			var err error
			c, err = w.Commit(ready)
			return err
		})
		f.set(nil, nil)
		if err == nil || !c.Appended.Defined() {
			t.Fatalf("%+v %v", c, err)
		}
		p.Close()
		p2, rec := newPool(t, e, s, Config{})
		if st := stateOf(t, p2, "a"); st["cursor"] == logLen(t, p2, "a") {
			t.Fatal("no leftover")
		}
		if err := p2.Recover(context.Background(), "a"); err != nil {
			t.Fatal(err)
		}
		if st := stateOf(t, p2, "a"); st["cursor"] != logLen(t, p2, "a") || len(rec.of("a", "emit")) != 1 {
			t.Fatalf("%v %v", st, rec.of("a", ""))
		}
	})
}

// Headers: the header holder on host/chain's queue.
func TestHeaders(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		p, _ := newPool(t, e, mem.New("node"), Config{})
		var inflight atomic.Int32
		var wg sync.WaitGroup
		for i := 0; i < 4; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				err := p.Headers(context.Background(), "regtest", func(w *Writer) error {
					if inflight.Add(1) != 1 {
						t.Error("two header jobs at once")
					}
					defer inflight.Add(-1)
					if w.Handle() != store.ChainSet {
						t.Error(w.Handle())
					}
					if v := ok(t)(w.Op("chain", nil)); v != nil {
						t.Errorf("%v", v)
					}
					if _, err := w.Commit(dagcbor.Raw{0xf6}); err == nil {
						t.Error("Commit on the holder")
					}
					return nil
				})
				if err != nil {
					t.Error(err)
				}
			}()
		}
		wg.Wait()
	})
}

// A panic in fn: raised to the caller; the kernel discarded; the instance's next job runs.
func TestPanic(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		p, _ := newPool(t, e, mem.New("node"), Config{Size: 1})
		makeInstance(t, p, "a")
		gone := p.Stats().Discarded
		func() {
			defer func() {
				if recover() != "boom" {
					t.Fatal("the panic was not raised")
				}
			}()
			p.Job(context.Background(), "a", func(*Writer) error { panic("boom") })
		}()
		if st := p.Stats(); st.Discarded != gone+1 || st.Queues != 0 {
			t.Fatalf("%+v", st)
		}
		commit(t, p, "a", "/c")
	})
}

// Close: waits for a running job, refuses new calls, discards the idle kernels.
func TestClose(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		p, _ := newPool(t, e, mem.New("node"), Config{})
		makeInstance(t, p, "a")
		hold, held := make(chan struct{}), make(chan struct{})
		ran := make(chan error)
		go func() {
			ran <- p.Job(context.Background(), "a", func(*Writer) error { close(held); <-hold; return nil })
		}()
		<-held
		closed := make(chan struct{})
		go func() { p.Close(); close(closed) }()
		eventually(t, "closed to new calls", func() bool {
			return errors.Is(p.View(context.Background(), "a", func(*Call) error { return nil }), ErrClosed)
		})
		select {
		case <-closed:
			t.Fatal("Close did not wait for the running job")
		default:
		}
		close(hold)
		if err := <-ran; err != nil {
			t.Fatal(err)
		}
		<-closed
		if st := p.Stats(); st.Live != 0 || st.Idle != 0 {
			t.Fatalf("%+v", st)
		}
	})
}

// Writer.Op refuses the frames that are Commit's and Recover's; a Call or Writer kept past its fn
// answers ErrDone.
func TestMisuse(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		p, _ := newPool(t, e, mem.New("node"), Config{})
		makeInstance(t, p, "a")
		var kw *Writer
		p.Job(context.Background(), "a", func(w *Writer) error {
			for _, op := range []string{"commit", "start", "drain", "restore"} {
				if _, err := w.Op(op, nil); err == nil {
					t.Errorf("Op(%q) allowed", op)
				}
			}
			kw = w
			return nil
		})
		if _, err := kw.Op("tip", nil); !errors.Is(err, ErrDone) {
			t.Fatal(err)
		}
		var kc *Call
		p.View(context.Background(), "a", func(c *Call) error { kc = c; return nil })
		if _, err := kc.Op("tip", nil); !errors.Is(err, ErrDone) {
			t.Fatal(err)
		}
	})
}

// The `failed` notice: after a WRITER frame that answered K2's `failed` (one per attempt, after that
// frame's own notices) or whose kernel died; never for a view, never for a frame that worked.
func TestFailedNotice(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		f := &faulty{Engine: mem.New("node")}
		p, rec := newPool(t, e, f, Config{})
		makeInstance(t, p, "a")
		failed := func() int { return len(rec.of("a", "failed")) }
		job := func(ready dagcbor.Raw) error {
			return p.Job(context.Background(), "a", func(w *Writer) error {
				_, err := w.Commit(ready)
				return err
			})
		}
		// A frame that works: none.
		commit(t, p, "a", "/ping")
		if failed() != 0 {
			t.Fatal("a failed notice for a commit that worked")
		}
		// ERR_NOT_APPENDED twice: one per attempt.
		ready := check(t, p, "a", "/ping")
		f.set(func(set string) error {
			if set == "a" {
				return store.ErrPointerMoved
			}
			return nil
		}, nil)
		err := job(ready)
		f.set(nil, nil)
		if !errors.Is(err, ErrNotAppended) || failed() != 2 {
			t.Fatalf("%v; %d failed notices", err, failed())
		}
		// ERR_APPENDED: one, from the failed COMMIT frame (the drain after it works).
		ready = check(t, p, "a", "/ping")
		f.set(failNth("a", 2, 1, errDisk), nil)
		if err := job(ready); err != nil {
			t.Fatal(err)
		}
		f.set(nil, nil)
		if failed() != 3 {
			t.Fatalf("%d failed notices", failed())
		}
		// A leftover processed (its emit durable) and then this COMMIT's own save refused: the
		// leftover's emit, THEN the failed notice, in one sink call's order.
		ready = check(t, p, "a", "/ping")
		f.set(failNth("a", 2, 2, errDisk), nil)
		if err := job(ready); err == nil {
			t.Fatal("no failure")
		}
		f.set(nil, nil)
		if failed() != 5 { // the COMMIT and its drain both failed
			t.Fatalf("%d failed notices", failed())
		}
		ready = check(t, p, "a", "/c")
		f.set(failNth("a", 2, 1, store.ErrPointerMoved), nil)
		if err := job(ready); err != nil {
			t.Fatal(err)
		}
		f.set(nil, nil)
		all := rec.of("a", "")
		var lastEmit, lastFailed int
		for i, n := range all {
			switch n.Op {
			case "emit":
				lastEmit = i
			case "failed":
				lastFailed = i
			}
		}
		if failed() != 6 || lastFailed < lastEmit {
			t.Fatalf("%d failed notices; the leftover's emit at %d, the failed notice at %d", failed(), lastEmit, lastFailed)
		}
		// A kernel dying inside a COMMIT: one.
		ready = check(t, p, "a", "/c")
		die := func(set string) error {
			if set == "a" {
				return errDisk
			}
			return nil
		}
		err = p.Job(context.Background(), "a", func(w *Writer) error {
			f.set(nil, die)
			defer f.set(nil, nil)
			_, err := w.Commit(ready)
			return err
		})
		if !errors.Is(err, kernel.ErrDead) || failed() != 7 {
			t.Fatalf("%v; %d failed notices", err, failed())
		}
		// A view whose kernel dies: none.
		err = p.View(context.Background(), "a", func(c *Call) error {
			f.set(nil, die)
			defer f.set(nil, nil)
			_, err := c.Check(request("/r", nil))
			return err
		})
		if !errors.Is(err, kernel.ErrDead) || failed() != 7 {
			t.Fatalf("%v; %d failed notices", err, failed())
		}
		if n := rec.of("a", "failed")[0]; n.V != nil {
			t.Fatalf("a failed notice carries %x", n.V)
		}
	})
}

// ------------------------------------------------------------------ WP-K9: what an open costs

// readCounter: every Get through a writer or a view, counted.
type readCounter struct {
	store.Engine
	gets atomic.Int64
}

func (r *readCounter) Writer(set string) (store.Store, error) {
	w, err := r.Engine.Writer(set)
	if err != nil {
		return nil, err
	}
	return &countedStore{Store: w, n: &r.gets}, nil
}

func (r *readCounter) View(set string) (store.View, error) {
	v, err := r.Engine.View(set)
	if err != nil {
		return nil, err
	}
	return &countedView{View: v, n: &r.gets}, nil
}

type countedStore struct {
	store.Store
	n *atomic.Int64
}

func (s *countedStore) Get(c []byte) ([]byte, bool, error) { s.n.Add(1); return s.Store.Get(c) }

type countedView struct {
	store.View
	n *atomic.Int64
}

func (v *countedView) Get(c []byte) ([]byte, bool, error) { v.n.Add(1); return v.View.Get(c) }

// TestOpenReadsDoNotGrow (WP-K9): an empty Job (the writer open and close), a view's CHECK and a
// Recover read the same number of blocks with 1 log entry and with 2,000 (within the log map's
// depth): no open reads the whole log, no start reads every resting thread.
func TestOpenReadsDoNotGrow(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		rc := &readCounter{Engine: mem.New("node")}
		p, _ := newPool(t, e, rc, Config{Size: 1})
		const h = "k9"
		makeInstance(t, p, h)
		ctx := context.Background()
		reads := func() (job, view, recover int64) {
			g := rc.gets.Load()
			if err := p.Job(ctx, h, func(*Writer) error { return nil }); err != nil {
				t.Fatal(err)
			}
			job, g = rc.gets.Load()-g, rc.gets.Load()
			check(t, p, h, "/c")
			view, g = rc.gets.Load()-g, rc.gets.Load()
			if err := p.Recover(ctx, h); err != nil {
				t.Fatal(err)
			}
			return job, view, rc.gets.Load() - g
		}
		j0, v0, r0 := reads()
		err := p.Job(ctx, h, func(w *Writer) error {
			for i := 0; i < 2000; i++ {
				r, err := w.Check(request("/ping", []byte{}))
				if _, err := w.Commit(readyOf(t, r, err)); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if n := logLen(t, p, h); n < 2000 {
			t.Fatalf("log %d", n)
		}
		j1, v1, r1 := reads()
		t.Logf("reads at 1 / 2,000 entries: job %d / %d, view CHECK %d / %d, Recover %d / %d", j0, j1, v0, v1, r0, r1)
		// The allowance is the maps' depth: from 1 entry to 2,000 each map a path crosses gains up to 2
		// levels (the job: the log map; a CHECK: ~4 maps; a Recover: log, chains, resting, log again).
		if j1 > j0+3 || v1 > v0+8 || r1 > r0+10 {
			t.Fatalf("reads grew with the log: job %d → %d, view CHECK %d → %d, Recover %d → %d", j0, j1, v0, v1, r0, r1)
		}
	})
}

// TestEventsPageReadsDoNotGrow (WP-S2): an `events` page of one on a view — from the start, and past
// `after` — reads the same number of blocks with 100 events of the name and with 2,000 (within the
// map's depth): a page costs the page, not the name's history.
func TestEventsPageReadsDoNotGrow(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		rc := &readCounter{Engine: mem.New("node")}
		p, _ := newPool(t, e, rc, Config{Size: 1})
		const h = "s2"
		makeInstance(t, p, h)
		ctx := context.Background()
		grow := func(n int) {
			if err := p.Job(ctx, h, func(w *Writer) error {
				for i := 0; i < n; i++ {
					r, err := w.Check(request("/ping", []byte{}))
					if _, err := w.Commit(readyOf(t, r, err)); err != nil {
						return err
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}
		// Each read on a fresh view (a cold cache: every block it needs comes from the store).
		cold := func(q map[string]any) ([]any, int64) {
			var got []any
			var n int64
			if err := p.View(ctx, h, func(c *Call) error {
				g := rc.gets.Load()
				got = ok(t)(c.Op("events", q)).([]any)
				n = rc.gets.Load() - g
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			return got, n
		}
		reads := func() (first, past int64) {
			page, f := cold(map[string]any{"name": "next/ping", "limit": 1})
			if len(page) != 1 {
				t.Fatalf("a page of %d", len(page))
			}
			next, pa := cold(map[string]any{"name": "next/ping", "limit": 1, "after": asMap(t, page[0])["place"]})
			if len(next) != 1 {
				t.Fatalf("past after: %d", len(next))
			}
			return f, pa
		}
		grow(100)
		f0, p0 := reads()
		grow(1900)
		f1, p1 := reads()
		t.Logf("reads of a page of one at 100 / 2,000 events: from the start %d / %d, past after %d / %d", f0, f1, p0, p1)
		if f1 > f0+3 || p1 > p0+3 {
			t.Fatalf("a page's reads grew with the name's events: %d → %d, %d → %d", f0, f1, p0, p1)
		}
	})
}

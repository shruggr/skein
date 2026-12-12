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

	"github.com/shruggr/skein/gohost/kernel"
	"github.com/shruggr/skein/gohost/store"
	"github.com/shruggr/skein/gohost/store/mem"
)

// The flows a caller uses: a read (a response from the view pass, nothing written), a refusal, a
// request's view pass then its job, its handler's due call.
func TestFlows(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		eachStore(t, func(t *testing.T, s store.Engine) {
			p, rec := newPool(t, e, s, Config{})
			makeInstance(t, p, "a")
			before := logLen(t, p, "a")
			// A read: the read row answers at the view pass; no job.
			if r, err := enter(t, p, "a", request("/r", nil)); err != nil || r.Response == nil || r.Response.Status != 200 || r.Wrote || r.Thread.Defined() {
				t.Fatalf("%+v %v", r, err)
			}
			// A refusal: no row.
			if r, err := enter(t, p, "a", request("/nothing", nil)); err != nil || refusedOf(r)["status"] != int64(404) || r.Wrote {
				t.Fatalf("%+v %s %v", r, bodyOf(r.Response), err)
			}
			if logLen(t, p, "a") != before {
				t.Fatal("a read or a refusal was written")
			}
			if err := p.Job(context.Background(), "a", func(w *Writer) error {
				if w.Handle() != "a" {
					t.Fatal("Handle")
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			c := commit(t, p, "a", "/c")
			if answered(t, p, "a", c) == nil {
				t.Fatalf("%+v", c)
			}
			if logLen(t, p, "a") != before+1 {
				t.Fatal("one entry")
			}
			// An app's fact is saved and reported, by the handler's due call; and every step (stage S2):
			// /ping's commit step and its handler's, each under kernel/thread/<its thread>, the latest
			// its record ending done; the response read from the thread's newest step.
			pc := threadOf(commit(t, p, "a", "/ping"))
			if len(rec.emits("a")) != 1 {
				t.Fatalf("%v", rec.of("a"))
			}
			pf, k := factOf(rec.facts("a"), pc)
			fm := rec.record(t, "a", pf)
			end, _ := rec.kernelOf(t, "a", fm)["end"].(map[string]any)
			if th, _ := fm["thread"].(cid.Cid); k != 2 || !th.Equals(pc) || end["done"] == nil {
				t.Fatalf("%d %v", k, fm)
			}
			if a, _ := answerOf(t, p, "a", pc)["answer"].(map[string]any); a["status"] == nil {
				t.Fatalf("%v", a)
			}
			// A view of a set with no state.
			if err := p.View(context.Background(), "nobody", func(store.View) error { return nil }); !errors.Is(err, ErrNoState) {
				t.Fatal(err)
			}
			if _, err := enter(t, p, "nobody", request("/r", nil)); !errors.Is(err, ErrNoState) {
				t.Fatal(err)
			}
			st := p.Stats()
			if st.Queues != 0 || st.Live != st.Idle {
				t.Fatalf("%+v", st)
			}
		})
	})
}

// Many views of one instance while it writes — store views (the host's reads by name) and view
// passes (a read route) — every view answers at its own state; while the instance's turn is held,
// views and view passes complete (reads never wait for writes).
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
						err := p.View(context.Background(), "a", func(v store.View) error {
							// One snapshot while the writer writes: the newest admission processed, or
							// (between its job and its handler's due call, each a job of its own) saved
							// and not yet.
							if n, done := logLenOf(t, v), processedOf(t, v); done != n && done != n-1 {
								t.Errorf("a view at %d entries with %d processed", n, done)
							}
							return nil
						})
						if err != nil {
							t.Error(err)
							return
						}
						if r, err := enter(t, p, "a", request("/r", nil)); err != nil || r.Response == nil || r.Response.Status != 200 {
							t.Errorf("%+v %v", r, err)
							return
						}
						views.Add(1)
					}
				}()
			}
			for i := 0; i < 40; i++ {
				commit(t, p, "a", "/c")
			}
			// The turn held: views and view passes still complete.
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
		p, _ := newPool(t, e, mem.New(), Config{Size: 8})
		makeInstance(t, p, "a")
		const n = 50
		readies := make([]pend, n)
		for i := range readies {
			readies[i] = passOf(t, p, "a", "/c")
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
					c, err := readies[i].in(w)
					if err == nil && !committed(c) {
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
		p, _ := newPool(t, e, mem.New(), Config{Size: 2})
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

// Another writer writes between the pool's view pass and its job's write (kernel-app stage 4): no
// slot to take — the pool's write lands at once after the other's (no refusal, no call again), both
// admitted.
func TestAnotherWriterFirstBothLand(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		eachStore(t, func(t *testing.T, s store.Engine) {
			f := &faulty{Engine: s}
			p, _ := newPool(t, e, f, Config{})
			makeInstance(t, p, "a")
			ready := passOf(t, p, "a", "/c")
			before := logLen(t, p, "a")
			var once sync.Once
			saves := 0
			f.set(func(set string) error {
				if set != "a" {
					return nil
				}
				saves++
				once.Do(func() {
					// Another writer, outside the pool's queue (on the store beneath), writes first.
					w, err := s.Writer("a")
					if err != nil {
						t.Fatal(err)
					}
					other := &Writer{p: p, ctx: context.Background(), handle: "a", st: w}
					x := request("/c", nil)
					if c, err := other.Enter(x.a, x.at); err != nil || !committed(c) || !c.Wrote {
						t.Fatalf("%+v %v", c, err)
					}
				})
				return nil
			}, nil)
			var c Entered
			if err := p.Job(context.Background(), "a", func(w *Writer) error {
				var err error
				c, err = ready.in(w)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			f.set(nil, nil)
			if !committed(c) || c.Reruns != 0 || logLen(t, p, "a") != before+2 {
				t.Fatalf("%+v, admitted %d → %d", c, before, logLen(t, p, "a"))
			}
			// The pool's job wrote its admitting step alone: its handler's step is the due service's
			// call, a job of its own.
			if saves != 1 {
				t.Fatalf("%d saves", saves)
			}
		})
	})
}

// A job's write fails (a store error): nothing of it written or emitted, ErrNotAppended (no second
// attempt); the instance goes on, the same view pass's step written again lands once.
func TestFailedWriteWritesNothing(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		eachStore(t, func(t *testing.T, s store.Engine) {
			f := &faulty{Engine: s}
			p, rec := newPool(t, e, f, Config{})
			makeInstance(t, p, "a")
			job := func(ready pend) (Entered, error) {
				var c Entered
				err := p.Job(context.Background(), "a", func(w *Writer) error {
					var err error
					c, err = ready.in(w)
					return err
				})
				return c, err
			}
			before := logLen(t, p, "a")
			ready := passOf(t, p, "a", "/ping")
			f.set(failNth("a", 1, 1, errDisk), nil)
			_, err := job(ready)
			f.set(nil, nil)
			if !errors.Is(err, ErrNotAppended) || len(rec.emits("a")) != 0 || logLen(t, p, "a") != before {
				t.Fatalf("%v: %d emits, log %d", err, len(rec.emits("a")), logLen(t, p, "a")-before)
			}
			c, err := job(ready)
			if err != nil || !committed(c) {
				t.Fatalf("%+v %v", c, err)
			}
			if err := runDue(p, "a"); err != nil { // its handler's step: the due service's call
				t.Fatal(err)
			}
			if len(rec.emits("a")) != 1 || logLen(t, p, "a") != before+1 {
				t.Fatal("not committed once")
			}
			if got := processed(t, p, "a"); got != before+1 {
				t.Fatalf("processed %d", got)
			}
		})
	})
}

// A kernel killed mid-call (a store read fails inside the kernel): discarded, never reused — in a
// job (a call on the writer) and in a view pass; the instance's next request works; the one slot was
// freed.
func TestKernelDies(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		f := &faulty{Engine: mem.New()}
		p, _ := newPool(t, e, f, Config{Size: 1})
		makeInstance(t, p, "a")
		// The host's own read of the instance's kernel (`kernel/code`, its record's answer kept:
		// pool.codeOf) comes before the kernel runs; one call first, so the read that fails below is
		// the kernel's.
		if _, err := enter(t, p, "a", request("/r", nil)); err != nil {
			t.Fatal(err)
		}
		fail := func(set string) error {
			if set == "a" {
				return errDisk
			}
			return nil
		}
		gone := p.Stats().Discarded
		x := request("/c", nil)
		err := p.Job(context.Background(), "a", func(w *Writer) error {
			f.set(nil, fail)
			defer f.set(nil, nil)
			_, err := w.Enter(x.a, x.at)
			return err
		})
		if !errors.Is(err, kernel.ErrDead) || p.Stats().Discarded != gone+1 {
			t.Fatalf("%v %+v", err, p.Stats())
		}
		f.set(nil, fail)
		_, err = enter(t, p, "a", request("/r", nil))
		f.set(nil, nil)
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

// The store fails at the open: the error; no kernel is borrowed (a job and a view open no kernel; a
// view pass opens its view before it borrows), none discarded.
func TestStoreFails(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		p, _ := newPool(t, e, brokenStore{mem.New()}, Config{Size: 1})
		if err := p.Job(context.Background(), "a", func(*Writer) error { return nil }); !errors.Is(err, errDisk) {
			t.Fatal(err)
		}
		if err := p.View(context.Background(), "a", func(store.View) error { return nil }); !errors.Is(err, errDisk) {
			t.Fatal(err)
		}
		if _, err := enter(t, p, "a", request("/r", nil)); !errors.Is(err, errDisk) {
			t.Fatal(err)
		}
		if st := p.Stats(); st.Discarded != 0 || st.Idle != 0 || st.Made != 0 || st.Queues != 0 {
			t.Fatalf("%+v", st)
		}
	})
}

// Cancelled while queued, while waiting for a slot.
func TestCancel(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		p, _ := newPool(t, e, mem.New(), Config{Size: 1})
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

		// Waiting for the one slot (held by a job of another set), then cancelled: a view pass.
		hold, held = make(chan struct{}), make(chan struct{})
		go p.Job(context.Background(), "b", func(*Writer) error { close(held); <-hold; return nil })
		<-held
		ctx, cancel = context.WithTimeout(context.Background(), 20*time.Millisecond)
		if _, err := p.Enter(ctx, "a", request("/r", nil).a, time.Now()); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal(err)
		}
		cancel()
		close(hold)
	})
}

// Cancelled between the view pass and the job's write: the write is not started; nothing written.
func TestCancelBetweenPassAndWrite(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		p, _ := newPool(t, e, mem.New(), Config{Size: 1})
		makeInstance(t, p, "a")
		ready := passOf(t, p, "a", "/c")
		before := logLen(t, p, "a")
		ctx, cancel := context.WithCancel(context.Background())
		err := p.Job(ctx, "a", func(w *Writer) error {
			cancel()
			_, err := ready.in(w)
			return err
		})
		if !errors.Is(err, context.Canceled) || logLen(t, p, "a") != before {
			t.Fatalf("a job whose context is done wrote: %v, admitted %d → %d", err, before, logLen(t, p, "a"))
		}
	})
}

// The turn granted at the moment its waiter gives up is handed on, never lost.
func TestGrantedWhileCancelling(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		p, _ := newPool(t, e, mem.New(), Config{})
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

// The store reports every fact of one instance in the kernel's order, with jobs from many goroutines;
// each step stated (stage S2: under kernel/step and kernel/thread/<its thread>, its statements
// beside it); a waiting thread's next step is the due service's call once the signing thread it
// waits on ended (D2; each step a job of its own). Then each instance's steps hold the step invariant
// (ruling 8).
func TestSavesInOrder(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		ik := newKey(t)
		wl, _ := counted(t, e, ik)
		p, rec := newPool(t, e, mem.New(), Config{Size: 4, Wallet: wl})
		makeInstance(t, p, "a")
		before := len(rec.of("a"))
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
		// Per /ping: its commit step (kernel/step, kernel/thread/<T>, kernel/request/ping) and its
		// handler's step (kernel/step, kernel/thread/<T>, next/ping).
		facts := rec.of("a")[before:]
		steps := 0
		for _, f := range facts {
			if strings.HasPrefix(f.Name, "kernel/thread/") {
				steps++
			}
		}
		if len(facts) != 6*g*n || steps != 2*g*n {
			t.Fatalf("%d facts, %d steps of threads", len(facts), steps)
		}
		// Saves in order: every version (the step number and position, tick ‖ i, index.zig events) of
		// a save after every version of the save before (inside one save the kernel puts its keys in no set order,
		// plan-host-events.md 6e).
		var last []byte
		for _, sv := range rec.saves("a") {
			var lo, hi []byte
			for _, f := range sv {
				at := f.Version
				if lo == nil || bytes.Compare(at, lo) < 0 {
					lo = at
				}
				if hi == nil || bytes.Compare(at, hi) > 0 {
					hi = at
				}
			}
			if last != nil && bytes.Compare(lo, last) <= 0 {
				t.Fatalf("out of order: a save from %x after one to %x", lo, last)
			}
			last = hi
		}
		// answered: a thread that waits on a signing thread, woken by its end (the due service's calls).
		makeSigner(t, p, "s", ik)
		w := threadOf(commitSigned(t, p, "s", signedTo(t, newKey(t), ik, "/sign", sigRequest(t, []byte("x")))))
		if _, k := factOf(rec.facts("s"), w); k != 3 {
			t.Fatalf("%d steps of the woken thread (its commit step, its handler's, its step on the outcome)", k)
		}
		stepInvariant(t, p, "a")
		stepInvariant(t, p, "s")
	})
}

// nestRows: the test rows and /nest, whose handler step (next's `callref`) calls the function its
// body names in the VM: one program nested in another.
var nestRows = append(append([]any{}, rows...),
	map[string]any{"kind": "request", "path": "/nest", "role": "anyone", "checks": []any{"next.main.pass"}, "handler": "next.main.callref"},
)

// The memory bound: a small one discards a kernel that ran a 16 MiB program (next.wasm, through the
// read route /r); the default keeps a kernel that runs one program nested in another (/nest: next's
// step calling probe's `echo`).
func TestMemoryBound(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		s := mem.New()
		p, _ := newPool(t, e, s, Config{Size: 1, MaxMemory: 20 << 20})
		makeInstanceWith(t, p, "a", nestRows)
		read := func(p *Pool) {
			t.Helper()
			if r, err := enter(t, p, "a", request("/r", nil)); err != nil || r.Response == nil || r.Response.Status != 200 {
				t.Fatalf("%+v %s %v", r, bodyOf(r.Response), err)
			}
		}
		gone := p.Stats().Discarded
		read(p)
		if st := p.Stats(); st.Discarded != gone+1 || st.Idle != 0 {
			t.Fatalf("%+v", st)
		}
		p2, _ := newPool(t, e, s, Config{Size: 1})
		for i := 0; i < 20; i++ {
			// Each its own request (its query), its body the function called in the VM.
			x := requestOf(map[string]any{"kind": "request", "payload": map[string]any{"method": "POST", "path": "/nest", "query": fmt.Sprint("n=", i), "headers": map[string]any{}, "body": []byte("probe.echo")}})
			c, err := enter(t, p2, "a", x)
			if err != nil || !committed(c) {
				t.Fatalf("%+v %s %v", c, bodyOf(c.Response), err)
			}
			a := answered(t, p2, "a", c)
			if body, _ := a["body"].([]byte); a["status"] != int64(200) || asMap(t, mustDecode(t, body))["out"] == nil {
				t.Fatalf("the nested call: %v", a)
			}
			read(p2)
		}
		if st := p2.Stats(); st.Discarded != 0 || st.Made != 1 {
			t.Fatalf("%+v", st)
		}
	})
}

// Thousands of instances touched once each leave no queue, no goroutine, no kernel beyond the idle.
func TestThousandsLeaveNothing(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		p, _ := newPool(t, e, mem.New(), Config{Size: 8})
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
					if err := p.View(context.Background(), h, func(v store.View) error {
						_, _, err := store.Latest(v, "kernel/head/next/app")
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

// A panic in fn: raised to the caller; the queue released (a job holds no kernel: none discarded);
// the instance's next job runs.
func TestPanic(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		p, _ := newPool(t, e, mem.New(), Config{Size: 1})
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
		if st := p.Stats(); st.Discarded != gone || st.Queues != 0 {
			t.Fatalf("%+v", st)
		}
		commit(t, p, "a", "/c")
	})
}

// Close: waits for a running job, refuses new calls, discards the idle kernels.
func TestClose(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		p, _ := newPool(t, e, mem.New(), Config{})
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
			return errors.Is(p.View(context.Background(), "a", func(store.View) error { return nil }), ErrClosed)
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

// A Writer kept past its fn answers ErrDone.
func TestMisuse(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		p, _ := newPool(t, e, mem.New(), Config{})
		makeInstance(t, p, "a")
		var kw *Writer
		p.Job(context.Background(), "a", func(w *Writer) error { kw = w; return nil })
		x := request("/c", nil)
		if _, err := kw.Enter(x.a, x.at); !errors.Is(err, ErrDone) {
			t.Fatal(err)
		}
	})
}

// ------------------------------------------------------------------ WP-K9: what an open costs

// readCounter: every Get through a writer or a view, counted, and every key a Keys read answered.
type readCounter struct {
	store.Engine
	gets atomic.Int64
	keys atomic.Int64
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
	return &countedView{View: v, n: &r.gets, k: &r.keys}, nil
}

type countedStore struct {
	store.Store
	n *atomic.Int64
}

func (s *countedStore) Get(c []byte) ([]byte, bool, error) { s.n.Add(1); return s.Store.Get(c) }

// Hold and Chain: store.Conditional, passed on (a call's reads are its write's conditions).
func (s *countedStore) Step(st store.Step) error { return s.Store.(store.Conditional).Step(st) }

func (s *countedStore) Hold(rs ...store.Range) error { return s.Store.(store.Conditional).Hold(rs...) }

func (s *countedStore) Chain(p store.ChainPart) error { return s.Store.(store.Conditional).Chain(p) }

type countedView struct {
	store.View
	n, k *atomic.Int64
}

func (v *countedView) Get(c []byte) ([]byte, bool, error) { v.n.Add(1); return v.View.Get(c) }

func (v *countedView) Keys(lo, hi []byte, limit int, reverse bool) ([]store.KV, error) {
	kvs, err := v.View.Keys(lo, hi, limit, reverse)
	v.k.Add(int64(len(kvs)))
	return kvs, err
}

// TestOpenReadsDoNotGrow (WP-K9): an empty Job (the writer open and close) and a view pass of a
// request read the same number of blocks with 1 log entry and with 2,000 (within the maps' depth): no
// open reads the whole log.
func TestOpenReadsDoNotGrow(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		rc := &readCounter{Engine: mem.New()}
		p, _ := newPool(t, e, rc, Config{Size: 1})
		const h = "k9"
		makeInstance(t, p, h)
		ctx := context.Background()
		reads := func() (job, view int64) {
			g := rc.gets.Load()
			if err := p.Job(ctx, h, func(*Writer) error { return nil }); err != nil {
				t.Fatal(err)
			}
			job, g = rc.gets.Load()-g, rc.gets.Load()
			passOf(t, p, h, "/c")
			return job, rc.gets.Load() - g
		}
		j0, v0 := reads()
		err := p.Job(ctx, h, func(w *Writer) error {
			for i := 0; i < 2000; i++ {
				x := request("/ping", []byte(fmt.Sprint(bodies.Add(1)))) // each its own request
				if _, err := w.Enter(x.a, x.at); err != nil {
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
		j1, v1 := reads()
		t.Logf("reads at 1 / 2,000 entries: job %d / %d, view pass %d / %d", j0, j1, v0, v1)
		// The allowance is the maps' depth: from 1 entry to 2,000 each map a path crosses gains up to 2
		// levels (the job: the log map; a pass: ~4 maps).
		if j1 > j0+3 || v1 > v0+8 {
			t.Fatalf("reads grew with the log: job %d → %d, view pass %d → %d", j0, j1, v0, v1)
		}
	})
}

// TestEventsPageReadsDoNotGrow (WP-S2; plan-ka-stage5 commit 1: the host's reads by name): the
// newest and the oldest version of a name, each read on a fresh view (store.Latest, store.First),
// read the same number of blocks and keys with 100 versions of the name and with 2,000: a read by
// name costs its one version, not the name's history.
func TestEventsPageReadsDoNotGrow(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		rc := &readCounter{Engine: mem.New()}
		p, _ := newPool(t, e, rc, Config{Size: 1})
		const h = "s2"
		makeInstance(t, p, h)
		ctx := context.Background()
		grow := func(n int) {
			if err := p.Job(ctx, h, func(w *Writer) error {
				for i := 0; i < n; i++ {
					x := request("/ping", []byte(fmt.Sprint(bodies.Add(1)))) // each its own request
					if _, err := w.Enter(x.a, x.at); err != nil {
						return err
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if err := runDue(p, h); err != nil { // the handlers' steps (each writes next/ping)
				t.Fatal(err)
			}
		}
		// Each read on a fresh view (a cold cache: every block and key it needs comes from the store).
		cold := func(read func(v store.View) (store.FactAt, bool, error)) int64 {
			var n int64
			if err := p.View(ctx, h, func(v store.View) error {
				g := rc.gets.Load() + rc.keys.Load()
				_, found, err := read(v)
				if err == nil && !found {
					err = errors.New("no version of next/ping")
				}
				n = rc.gets.Load() + rc.keys.Load() - g
				return err
			}); err != nil {
				t.Fatal(err)
			}
			return n
		}
		reads := func() (newest, oldest int64) {
			return cold(func(v store.View) (store.FactAt, bool, error) { return store.Latest(v, "next/ping") }),
				cold(func(v store.View) (store.FactAt, bool, error) { return store.First(v, "next/ping") })
		}
		grow(100)
		l0, f0 := reads()
		grow(1900)
		l1, f1 := reads()
		t.Logf("reads of one version at 100 / 2,000 versions: the newest %d / %d, the oldest %d / %d", l0, l1, f0, f1)
		if l1 > l0 || f1 > f0 {
			t.Fatalf("a read by name grew with the name's versions: %d → %d, %d → %d", l0, l1, f0, f1)
		}
	})
}

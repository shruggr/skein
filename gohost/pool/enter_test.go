package pool

import (
	"bytes"
	"encoding/hex"
	"sync/atomic"
	"testing"

	"github.com/ipfs/go-cid"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/kernel"
	"github.com/shruggr/skein/gohost/store"
)

// The one entry point (plan-ka-stage5 section 0, 7.2 New): a request's view pass beside every other
// call; only an answer with a step becomes a writer job, which writes that pass's buffer and step held
// to what it read, and calls the kernel again (the same arrival bytes and time) only when a read
// changed. Every race here is run from TWO WRITERS THAT SHARE NO QUEUE — two pools over one store
// (secondPool), or two writers below the queue (below) — and the test fixes the interleaving itself,
// stated above each test.

// secondPool: another pool over p's engine and store (p's Config): its own queues, so its jobs and
// p's share no queue (two hosts over one store). The store keeps one save report (store.Engine.OnSave
// sets it, the last set wins): q's saves are reported to p's recorder, which runDue reads for either
// pool (one due service).
func secondPool(t testing.TB, p *Pool) *Pool {
	t.Helper()
	q, err := New(p.cfg)
	if err != nil {
		t.Fatal(err)
	}
	rec, _ := recorders.Load(p)
	recorders.Store(q, rec)
	t.Cleanup(func() { q.Close(); recorders.Delete(q) })
	return q
}

// clientOn: the bytes of the answer thread th ended with — its newest step (store.ThreadStep) ended,
// the block its `client` links — read on a view of h through p (what the front hands the caller).
func clientOn(t testing.TB, p *Pool, h string, th cid.Cid) []byte {
	t.Helper()
	var out []byte
	onView(t, p, h, func(v store.View) {
		st, found, err := store.ThreadStep(v, th)
		if err != nil || !found || !st.Ended || !st.Client.Defined() {
			t.Fatalf("thread %s has no answer: %+v %v %v", th, st, found, err)
		}
		b, ok, err := v.Get(st.Client.Bytes())
		if err != nil || !ok {
			t.Fatalf("the answer block %s: %v %v", st.Client, ok, err)
		}
		out = b
	})
	return out
}

// stepCount: how many steps h's set holds (kernel/step's versions), on a view.
func stepCount(t testing.TB, p *Pool, h string) int {
	t.Helper()
	var n int
	onView(t, p, h, func(v store.View) { n = len(versionsOf(t, v, store.StepFact)) })
	return n
}

// cborCode: the `code` of a handler's dag-cbor answer body ({code}), "" when none.
func cborCode(t testing.TB, a map[string]any) string {
	t.Helper()
	b, _ := a["body"].([]byte)
	if len(b) == 0 {
		return ""
	}
	c, _ := asMap(t, mustDecode(t, b))["code"].(string)
	return c
}

// ------------------------------------------------------------------ 7.2-1: race (b)

// 7.2-1 (plan-ka-stage5 2.2), race (b): the same unsigned request x entered on two pools over one
// store. THE INTERLEAVING (fixed by the test): p1.Enter(x) makes its view pass and its job; inside
// that job's write — its reads held, not landed (watched's before hook) — p2.Enter(x) runs whole: its
// view pass (no thread T yet: both passes are made before either write) and its job's write, which
// lands T's admitting step. Then p1's write goes on: refused, its read of kernel/thread/<T> changed;
// its call again inside its job, the same arrival bytes and time, answers {commit: {thread: T}} with
// no step: Reruns 1, Wrote false, nothing written. After the due calls (runDue), both callers' answers
// are the same bytes, the block ThreadStep(T).Client links.
// (The queue-based "a pass made before the first was written" part of TestSameRequestOneThread, and
// its two-writers part, are folded into this test; that test keeps the copy entered after T landed.)
func TestIdenticalUnsignedTwiceAtOnce(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		eachStore(t, func(t *testing.T, s store.Engine) {
			ws := &watched{Engine: s}
			p1, _ := newPool(t, e, ws, Config{})
			p2 := secondPool(t, p1)
			makeInstance(t, p1, "a")
			if err := runDue(p1, "a"); err != nil {
				t.Fatal(err)
			}
			x := request("/ping", []byte("same"))
			n := logLen(t, p1, "a")
			from := ws.count()
			var c2 Entered
			var afterFirst string
			fired := false
			ws.setBefore(func(set string) {
				if set != "a" || fired {
					return
				}
				fired = true
				var err error
				if c2, err = enter(t, p2, "a", x); err != nil {
					t.Fatal(err)
				}
				afterFirst = dump(t, s, "a")
			})
			c1, err := enter(t, p1, "a", x)
			ws.setBefore(nil)
			if err != nil {
				t.Fatal(err)
			}
			if !fired || !committed(c2) || !c2.Wrote || c2.Reruns != 0 {
				t.Fatalf("the first write (p2): %+v", c2)
			}
			th := threadOf(c2)
			if !committed(c1) || c1.Wrote || c1.Reruns != 1 || !c1.Thread.Equals(th) {
				t.Fatalf("the second write (p1): %+v, want {thread: %s}, Reruns 1, nothing written", c1, th)
			}
			// p2's write landed; p1's was refused on its read of T's steps; p1's call again built no
			// step, so no third write.
			cs := ws.since(from)
			if len(cs) != 2 || cs[0].err != nil {
				t.Fatalf("%d commits, want 2 (p2's, p1's refused): %+v", len(cs), cs)
			}
			refusedOn(t, cs[1].err, store.ThreadFacts+th.String())
			if logLen(t, p1, "a") != n+1 {
				t.Fatalf("log %d, want %d", logLen(t, p1, "a"), n+1)
			}
			if dump(t, s, "a") != afterFirst {
				t.Fatal("the refused copy wrote something")
			}
			if err := runDue(p1, "a"); err != nil {
				t.Fatal(err)
			}
			a1, a2 := clientOn(t, p1, "a", th), clientOn(t, p2, "a", th)
			if !bytes.Equal(a1, a2) {
				t.Fatalf("the two callers' answers differ: %x, %x", a1, a2)
			}
			if m, err := dagcbor.Map(a1); err != nil || m["status"] != int64(200) {
				t.Fatalf("the answer: %v %v", m, err)
			}
			wantOneThread(t, p1, "a", th)
		})
	})
}

// ------------------------------------------------------------------ 7.2-2: race (a)

// 7.2-2 (plan-ka-stage5 2.1), race (a): two /spend (guardRows: the row check next.main.unspent; the
// handler reads next/spent/v first, D-19) on two pools over one store. TestSpendRaceTwoWriters is
// the overlap case (both handler passes made before either handler write); these are the others.
//
// "admitted, then handlers in turn" (2.1 step 3 (i), step 4). THE INTERLEAVING: p1.Enter(x); inside
// its write (held, not landed) p2.Enter(y) runs whole (its pass reads next/spent absent; its write
// lands first). x's write then lands with no rerun (y's admitting step changed nothing x read). Both
// admitted, neither handler run. Then the test makes the due calls itself, x's (on p1), then y's (on
// p2): x's handler writes next/spent/v and answers 200; y's handler, at its FIRST run, reads it and
// answers 409 {code: ERR_SPENT} — one commit for y's due call, none refused.
//
// "the spend landed before y's write" (2.1 step 3 (ii)). THE INTERLEAVING: p2.Enter(y): its view pass
// reads next/spent absent; inside its write (held, not landed) x is admitted AND x's handler lands on
// p1 (p1.Enter(x), p1.Due(Tx)). y's write is then refused on next/spent (refusedOn); its call again
// in its job answers 409 ERR_SPENT from the `unspent` check (a response): y is never admitted,
// nothing of y written.
func TestSpendRacing(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		eachStore(t, func(t *testing.T, s store.Engine) {
			t.Run("admitted-then-handlers-in-turn", func(t *testing.T) {
				ws := &watched{Engine: s}
				p1, _ := newPool(t, e, ws, Config{})
				p2 := secondPool(t, p1)
				makeInstanceWith(t, p1, "a", guardRows)
				if err := runDue(p1, "a"); err != nil {
					t.Fatal(err)
				}
				x, y := request("/spend", []byte("x")), request("/spend", []byte("y"))
				var cy Entered
				fired := false
				ws.setBefore(func(set string) {
					if set != "a" || fired {
						return
					}
					fired = true
					var err error
					if cy, err = enter(t, p2, "a", y); err != nil {
						t.Fatal(err)
					}
				})
				cx, err := enter(t, p1, "a", x)
				ws.setBefore(nil)
				if err != nil || !fired {
					t.Fatalf("%v (hook fired %v)", err, fired)
				}
				for _, c := range []Entered{cx, cy} {
					if !committed(c) || !c.Wrote || c.Reruns != 0 {
						t.Fatalf("an admitting write: %+v", c)
					}
				}
				tx, ty := threadOf(cx), threadOf(cy)
				for _, th := range []cid.Cid{tx, ty} {
					if a := answerOf(t, p1, "a", th)["answer"]; a != nil {
						t.Fatalf("%s answered at its admission: %v", th, a)
					}
				}
				onView(t, p1, "a", func(v store.View) {
					if n := len(versionsOf(t, v, "kernel/head/next/spent")); n != 0 {
						t.Fatalf("next/spent written before any handler ran: %d", n)
					}
				})
				// The due calls, held until now, made in turn: x's, then y's.
				if d, err := p1.Due(t.Context(), "a", tx, tick()); err != nil || !d.Stepped {
					t.Fatalf("x's handler: %+v %v", d, err)
				}
				from := ws.count()
				if d, err := p2.Due(t.Context(), "a", ty, tick()); err != nil || !d.Stepped {
					t.Fatalf("y's handler: %+v %v", d, err)
				}
				if cs := ws.since(from); len(cs) != 1 || cs[0].err != nil {
					t.Fatalf("y's due call: %d commits, want 1 (decided at its first run): %+v", len(cs), cs)
				}
				ax, _ := answerOf(t, p1, "a", tx)["answer"].(map[string]any)
				if ax["status"] != int64(200) {
					t.Fatalf("x: %v", ax)
				}
				ay, _ := answerOf(t, p2, "a", ty)["answer"].(map[string]any)
				if ay["status"] != int64(409) || cborCode(t, ay) != "ERR_SPENT" {
					t.Fatalf("y: %v", ay)
				}
				// each caller's answer is its thread's ending step's client
				if m, _ := dagcbor.Map(clientOn(t, p1, "a", tx)); m["status"] != int64(200) {
					t.Fatalf("x's client: %v", m)
				}
				if m, _ := dagcbor.Map(clientOn(t, p2, "a", ty)); m["status"] != int64(409) {
					t.Fatalf("y's client: %v", m)
				}
				spentOnce(t, p1, "a")
				wantOneThread(t, p1, "a", tx)
				wantOneThread(t, p1, "a", ty)
			})
			t.Run("spent-before-the-write", func(t *testing.T) {
				ws := &watched{Engine: s}
				p1, _ := newPool(t, e, ws, Config{})
				p2 := secondPool(t, p1)
				makeInstanceWith(t, p1, "b", guardRows)
				if err := runDue(p1, "b"); err != nil {
					t.Fatal(err)
				}
				x, y := request("/spend", []byte("x")), request("/spend", []byte("y"))
				n := logLen(t, p1, "b")
				from := ws.count()
				var cx Entered
				var afterX string
				fired := false
				ws.setBefore(func(set string) {
					if set != "b" || fired {
						return
					}
					fired = true
					var err error
					if cx, err = enter(t, p1, "b", x); err != nil || !committed(cx) || !cx.Wrote {
						t.Fatalf("x: %+v %v", cx, err)
					}
					if d, err := p1.Due(t.Context(), "b", threadOf(cx), tick()); err != nil || !d.Stepped {
						t.Fatalf("x's handler: %+v %v", d, err)
					}
					afterX = dump(t, s, "b")
				})
				cy, err := enter(t, p2, "b", y)
				ws.setBefore(nil)
				if err != nil || !fired {
					t.Fatalf("%v (hook fired %v)", err, fired)
				}
				// x's admitting write, x's handler's write, y's write refused; y's call again built no step.
				cs := ws.since(from)
				if len(cs) != 3 || cs[0].err != nil || cs[1].err != nil {
					t.Fatalf("%d commits, want 3 (x's, x's handler's, y's refused): %+v", len(cs), cs)
				}
				refusedOn(t, cs[2].err, "next/spent")
				ref := refusedOf(cy)
				if cy.Wrote || cy.Reruns != 1 || cy.Thread.Defined() || ref == nil || ref["status"] != int64(409) || ref["code"] != "ERR_SPENT" {
					t.Fatalf("y: %+v %v", cy, ref)
				}
				if logLen(t, p1, "b") != n+1 {
					t.Fatalf("log %d, want %d: y admitted", logLen(t, p1, "b"), n+1)
				}
				if dump(t, s, "b") != afterX {
					t.Fatal("y's refused write left something")
				}
				if ax, _ := answerOf(t, p1, "b", threadOf(cx))["answer"].(map[string]any); ax["status"] != int64(200) {
					t.Fatalf("x: %v", ax)
				}
				spentOnce(t, p1, "b")
				wantOneThread(t, p1, "b", threadOf(cx))
			})
		})
	})
}

// ------------------------------------------------------------------ 7.2-3

// splitReads: a store.Engine whose reads (Get, Has, Key, Keys) are counted apart: through its writers,
// and through its views.
type splitReads struct {
	store.Engine
	writer, view atomic.Int64
}

func (r *splitReads) Writer(set string) (store.Writer, error) {
	w, err := r.Engine.Writer(set)
	if err != nil {
		return nil, err
	}
	return &splitStore{Writer: w, n: &r.writer}, nil
}

func (r *splitReads) View(set string) (store.View, error) {
	v, err := r.Engine.View(set)
	if err != nil {
		return nil, err
	}
	return &splitView{View: v, n: &r.view}, nil
}

type splitStore struct {
	store.Writer
	n *atomic.Int64
}

func (s *splitStore) Get(c []byte) ([]byte, bool, error) { s.n.Add(1); return s.Writer.Get(c) }
func (s *splitStore) Has(c []byte) (bool, error)         { s.n.Add(1); return s.Writer.Has(c) }
func (s *splitStore) Key(k []byte) ([]byte, bool, error) { s.n.Add(1); return s.Writer.Key(k) }
func (s *splitStore) Keys(lo, hi []byte, limit int, reverse bool) ([]store.KV, error) {
	s.n.Add(1)
	return s.Writer.Keys(lo, hi, limit, reverse)
}

type splitView struct {
	store.View
	n *atomic.Int64
}

func (v *splitView) Get(c []byte) ([]byte, bool, error) { v.n.Add(1); return v.View.Get(c) }
func (v *splitView) Has(c []byte) (bool, error)         { v.n.Add(1); return v.View.Has(c) }
func (v *splitView) Key(k []byte) ([]byte, bool, error) { v.n.Add(1); return v.View.Key(k) }
func (v *splitView) Keys(lo, hi []byte, limit int, reverse bool) ([]store.KV, error) {
	v.n.Add(1)
	return v.View.Keys(lo, hi, limit, reverse)
}

// 7.2-3 (plan-ka-stage5 section 0 3a, C-1): a request whose view pass built a step, nothing changed
// in between: Pool.Enter's job writes THAT pass's step — Wrote, Reruns 0, one step more — and makes no
// second kernel call: during the Enter the writer's store is read 0 times (every kernel read went
// through the view: > 0). The handler's due call (Pool.Due) is then a separate job and a separate
// call: it reads the writer (> 0) and writes one step more, ending the thread with its answer.
func TestViewPassCommitsWithoutSecondCall(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		eachStore(t, func(t *testing.T, s store.Engine) {
			rs := &splitReads{Engine: s}
			p, _ := newPool(t, e, rs, Config{})
			makeInstance(t, p, "a")
			if err := runDue(p, "a"); err != nil {
				t.Fatal(err)
			}
			steps := stepCount(t, p, "a")
			w0, v0 := rs.writer.Load(), rs.view.Load()
			c, err := enter(t, p, "a", request("/ping", []byte("one call")))
			w1, v1 := rs.writer.Load(), rs.view.Load()
			if err != nil || !committed(c) || !c.Wrote || c.Reruns != 0 {
				t.Fatalf("%+v %v", c, err)
			}
			if w1-w0 != 0 || v1-v0 == 0 {
				t.Fatalf("the Enter read the writer %d times, the view %d times: want 0 and > 0", w1-w0, v1-v0)
			}
			if got := stepCount(t, p, "a"); got != steps+1 {
				t.Fatalf("%d steps, want %d", got, steps+1)
			}
			if endedOn(t, p, "a", threadOf(c)) {
				t.Fatal("the handler ran inside the request's job")
			}
			w2 := rs.writer.Load()
			if d, err := p.Due(t.Context(), "a", threadOf(c), tick()); err != nil || !d.Stepped {
				t.Fatalf("the handler's due call: %+v %v", d, err)
			}
			if rs.writer.Load()-w2 == 0 {
				t.Fatal("the due call made no kernel call on the writer")
			}
			if got := stepCount(t, p, "a"); got != steps+2 {
				t.Fatalf("%d steps, want %d", got, steps+2)
			}
			if a, _ := answerOf(t, p, "a", threadOf(c))["answer"].(map[string]any); a["status"] != int64(200) {
				t.Fatalf("the answer: %v", a)
			}
		})
	})
}

// ------------------------------------------------------------------ 7.2-5

// 7.2-5 (plan-ka-stage5 section 0 step 2, C-1): Pool.Enter on the read row /r answers the kernel's
// response from its view pass — 200, Wrote false, no thread — and queues no job: the pool has no
// queue for the instance while the pass reads (checked at every read, from the store's read hook)
// nor after; the store reports no save, no Commit is made, the set's keys are unchanged.
func TestReadOnlyRouteWritesNothing(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		eachStore(t, func(t *testing.T, s store.Engine) {
			f := &faulty{Engine: s}
			ws := &watched{Engine: f}
			p, rec := newPool(t, e, ws, Config{})
			makeInstance(t, p, "a")
			if err := runDue(p, "a"); err != nil {
				t.Fatal(err)
			}
			saves, commits, keys := len(rec.saves("a")), ws.count(), dump(t, s, "a")
			var reads, queued atomic.Int32
			f.set(nil, func(set string) error {
				if set == "a" {
					reads.Add(1)
					if p.waiting("a") != -1 {
						queued.Add(1)
					}
				}
				return nil
			})
			c, err := enter(t, p, "a", request("/r", nil))
			f.set(nil, nil)
			if err != nil || c.Response == nil || c.Response.Status != 200 || c.Wrote || c.Thread.Defined() || c.Reruns != 0 {
				t.Fatalf("%+v %s %v", c, bodyOf(c.Response), err)
			}
			if reads.Load() == 0 || queued.Load() != 0 || p.waiting("a") != -1 || p.Stats().Queues != 0 {
				t.Fatalf("%d reads, %d with a queue; waiting %d after", reads.Load(), queued.Load(), p.waiting("a"))
			}
			if len(rec.saves("a")) != saves || ws.count() != commits || dump(t, s, "a") != keys {
				t.Fatalf("written: saves %d → %d, commits %d → %d", saves, len(rec.saves("a")), commits, ws.count())
			}
		})
	})
}

// ------------------------------------------------------------------ 7.2-6

// absentIn: the blocks of bs that s does not hold.
func absentIn(t testing.TB, s store.Engine, h string, bs []store.KV) [][]byte {
	t.Helper()
	v, err := s.View(h)
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()
	var out [][]byte
	for _, b := range bs {
		ok, err := v.Has(b.Key)
		if err != nil {
			t.Fatal(err)
		}
		if !ok {
			out = append(out, b.Key)
		}
	}
	return out
}

// stillAbsent: none of the blocks ks is in h's set.
func stillAbsent(t testing.TB, s store.Engine, h string, ks [][]byte) {
	t.Helper()
	v, err := s.View(h)
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()
	for _, k := range ks {
		if ok, err := v.Has(k); err != nil || ok {
			c, _ := cid.Cast(k)
			t.Fatalf("the dropped block %s was written (%v)", c, err)
		}
	}
}

// 7.2-6 (plan-ka-stage5 C-5): the call's write buffer is dropped with every answer that writes
// nothing, and a refused write's buffer is not written by its rerun.
//   - (a) a {response} and (b) a {commit: {thread}}: Pool.Enter writes nothing — the set's keys
//     unchanged, and every block the pass put (its Entered.Writes.Blocks: the same arrival's view
//     pass, made by the test beside the Enter, the same bytes) that the store did not hold before is
//     not in it after. The responses: the read /r and a /spend refused at its `unspent` check; the
//     thread: a request entered again after it landed. Each of these passes puts nothing (the kernel
//     decides them before it puts anything; so is a /txstatus/submit the chain refuses at the view
//     pass): the test asserts that too (filled false), so a kernel that starts putting there is
//     seen, and then its blocks are checked absent.
//   - (c) a pass whose write is refused and whose rerun writes a step: the due call of a /pings
//     handler (it states next/ping and answers with every version of next/ping it read: its answer
//     block depends on what it read). THE INTERLEAVING: /pings is admitted (its handler due); its
//     due call is passed by hand on a writer below the queue (wb); a /ping and its handler's due call
//     land on the pool's queue (another writer, no shared queue: next/ping restated); wb's write of
//     its pass is refused on next/ping; the rerun is made by hand on wb (its call, then
//     Writer.Commit, written) so the test has both calls' Entered: every block the refused pass put
//     that was not in the store just before its write, and that the rerun did not put again, is not
//     in the store. (Neither a route change between the pass and the write, TestGuardAnyRouteChange's,
//     nor a ping racing for one version gives such a block: there the rerun, or the other writer,
//     puts the very blocks the refused pass put.)
func TestBufferDropped(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		eachStore(t, func(t *testing.T, s store.Engine) {
			p, _ := newPool(t, e, s, Config{})
			makeInstanceWith(t, p, "a", guardRows)
			if err := runDue(p, "a"); err != nil {
				t.Fatal(err)
			}
			nothingWritten := func(name, h string, x arrival, filled bool, want func(c Entered) bool) {
				t.Helper()
				r := passOn(t, p, h, x)
				if r.Step != nil {
					t.Fatalf("%s: the pass built a step: %+v", name, r.Out)
				}
				t.Logf("%s: the pass put %d blocks, %d keys", name, len(r.Writes.Blocks), len(r.Writes.Keys))
				if filled != (len(r.Writes.Blocks) > 0) {
					t.Fatalf("%s: the pass put %d blocks", name, len(r.Writes.Blocks))
				}
				gone := absentIn(t, s, h, r.Writes.Blocks)
				if len(gone) != len(r.Writes.Blocks) {
					t.Fatalf("%s: %d of the pass's %d blocks were in the store before", name, len(r.Writes.Blocks)-len(gone), len(r.Writes.Blocks))
				}
				keys := dump(t, s, h)
				c, err := enter(t, p, h, x)
				if err != nil || !want(c) {
					t.Fatalf("%s: %+v %s %v", name, c, bodyOf(c.Response), err)
				}
				if dump(t, s, h) != keys {
					t.Fatalf("%s: written", name)
				}
				stillAbsent(t, s, h, gone)
			}
			// (a) a read
			nothingWritten("read", "a", request("/r", nil), false, func(c Entered) bool {
				return c.Response != nil && c.Response.Status == 200 && !c.Wrote
			})
			// (a) a request refused at its check: a spend landed, the next refused by `unspent`
			commit(t, p, "a", "/spend")
			nothingWritten("refused at its check", "a", request("/spend", []byte("late")), false, func(c Entered) bool {
				ref := refusedOf(c)
				return ref != nil && ref["code"] == "ERR_SPENT" && !c.Wrote
			})
			// (b) the same request again, after it landed: its thread, no step
			first, err := enter(t, p, "a", request("/ping", []byte("again")))
			if err != nil || !first.Wrote {
				t.Fatalf("%+v %v", first, err)
			}
			if err := runDue(p, "a"); err != nil {
				t.Fatal(err)
			}
			nothingWritten("its thread", "a", request("/ping", []byte("again")), false, func(c Entered) bool {
				return committed(c) && !c.Wrote && c.Thread.Equals(first.Thread) && c.Reruns == 0
			})
			// (c) a refused write, a rerun that writes: a /pings handler's due call
			makeInstanceWith(t, p, "c", pingsRows)
			commit(t, p, "c", "/ping") // next/ping version 1
			var tp cid.Cid
			below(t, p, "c", func(w *Writer) { tp = commitAlone(t, w, request("/pings", []byte("a"))) })
			due := arrival{map[string]any{"due": tp}, tick()}
			below(t, p, "c", func(wb *Writer) {
				e1, err := wb.p.call(wb.ctx, wb.handle, wb.st, due.in(t), nil, nil)
				if err != nil || e1.Step == nil {
					t.Fatalf("the handler's pass: %+v %v", e1.Out, err)
				}
				// The restatement, on the pool's queue: a /ping and its handler's due call.
				r, err := enter(t, p, "c", request("/ping", []byte("R")))
				if err != nil || !r.Wrote {
					t.Fatalf("/ping: %+v %v", r, err)
				}
				if d, err := p.Due(t.Context(), "c", r.Thread, tick()); err != nil || !d.Stepped {
					t.Fatalf("/ping's handler: %+v %v", d, err)
				}
				gone := absentIn(t, s, "c", e1.Writes.Blocks)
				refusedOn(t, wb.Commit(e1), "next/ping")
				e2, err := wb.p.call(wb.ctx, wb.handle, wb.st, due.in(t), nil, nil)
				if err != nil || e2.Step == nil {
					t.Fatalf("the rerun: %+v %s %v", e2.Out, bodyOf(e2.Response), err)
				}
				if err := wb.Commit(e2); err != nil {
					t.Fatalf("the rerun's write: %v", err)
				}
				again := map[string]bool{}
				for _, b := range e2.Writes.Blocks {
					again[string(b.Key)] = true
				}
				var dropped [][]byte
				for _, k := range gone {
					if !again[string(k)] {
						dropped = append(dropped, k)
					}
				}
				t.Logf("refused pass: %d blocks, %d not in the store before its write; rerun: %d; the refused pass's alone: %d", len(e1.Writes.Blocks), len(gone), len(e2.Writes.Blocks), len(dropped))
				if len(dropped) == 0 {
					t.Fatal("every block the refused pass put is the rerun's too: the check is empty")
				}
				stillAbsent(t, s, "c", dropped)
			})
			if !endedOn(t, p, "c", tp) {
				t.Fatal("/pings did not end")
			}
		})
	})
}

// ------------------------------------------------------------------ race (e): a ping's version

// pingRows: the test rows, /follow (next.wasm: states the subscription its body names) and the
// request row /heard (a delivery's route: a delivery is passed in as a request to it).
var pingRows = append(append([]any{}, rows...),
	map[string]any{"kind": "request", "path": "/follow", "role": "anyone", "checks": []any{"next.main.pass"}, "handler": "next.main.handle"},
	map[string]any{"kind": "request", "path": "/heard", "role": "anyone", "checks": []any{"next.main.pass"}, "handler": "next.main.event"},
)

// following: instance h of pingRows, next/ping stated once (version 1), and h following its own
// next/ping with the route /heard (/follow's step stated the subscription).
func following(t testing.TB, p *Pool, h string) {
	t.Helper()
	makeInstanceWith(t, p, h, pingRows)
	commit(t, p, h, "/ping")
	body := dagcbor.MustEncode(map[string]any{"source": h, "fact": "next/ping", "route": "/heard"})
	if c, err := enter(t, p, h, request("/follow", body)); err != nil || !committed(c) {
		t.Fatalf("/follow: %+v %v", c, err)
	}
	if err := runDue(p, h); err != nil {
		t.Fatal(err)
	}
}

// deliveryOf: the delivery of h's next/ping, its version nth (from 0; -1 the latest), to h's route
// /heard — the `sub` answer {from: "sub", name: "kernel/srv/sub/<h>/next/ping", body: {route,
// version, record}}, the version and record read from h's set on the host's side, as follow hands it.
func deliveryOf(t testing.TB, s store.Engine, h string, nth int) arrival {
	t.Helper()
	v, err := s.View(h)
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()
	p := store.FactPrefix("next/ping", true)
	rows, err := v.Keys(p, append(store.FactPrefix("next/ping", false), 1), 0, false)
	if err != nil || len(rows) == 0 {
		t.Fatalf("next/ping: %d %v", len(rows), err)
	}
	if nth < 0 {
		nth = len(rows) - 1
	}
	x, err := dagcbor.Decode(rows[nth].Value)
	if err != nil {
		t.Fatal(err)
	}
	b, ok, err := v.Get(x.(cid.Cid).Bytes())
	if err != nil || !ok {
		t.Fatalf("the record: %v %v", ok, err)
	}
	body := map[string]any{"route": "/heard", "version": bytes.Clone(rows[nth].Key[len(p):]), "record": dagcbor.Raw(b)}
	return arrival{map[string]any{"answer": map[string]any{"from": "sub", "name": "kernel/srv/sub/" + h + "/next/ping", "body": body}}, tick()}
}

// takenFact: the name of a route's taken mark, `kernel/taken/<source>/<fact, hex>/<route, hex>`, as
// the kernel states it.
func takenFact(source, fact, route string) string {
	return "kernel/taken/" + source + "/" + hex.EncodeToString([]byte(fact)) + "/" + hex.EncodeToString([]byte(route))
}

// Race (e) for a delivery (plan-ka-no-cross-read): instance a's route /heard (a follows its own
// next/ping) handed versions of the fact, each pass on its own writer below the queue (two writers
// sharing no queue), both passes made at one state. THE INTERLEAVING: pass on wa, pass on wb, wa's
// write lands (it takes its version), then wb's write: refused — the route's taken mark
// `kernel/taken/a/…` it read changed — and its call again, the same arrival and time, decides:
//   - "same version": v1 on both: 409 ERR_NOT_NEWER, nothing written;
//   - "newer second": v2 on wa, v3 on wb: the call again takes v3, written (Reruns 1);
//   - "older second": v5 on wa, v4 on wb: v4 is older than the version taken: 409, nothing written.
//
// The versions taken: v1, v2, v3, v5, each once.
func TestPingRacing(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		eachStore(t, func(t *testing.T, s store.Engine) {
			ws := &watched{Engine: s}
			p, _ := newPool(t, e, ws, Config{})
			following(t, p, "a")
			taken := takenFact("a", "next/ping", "/heard")
			race := func(name string, nx, ny int, want func(c Entered) bool) {
				t.Helper()
				x, y := deliveryOf(t, s, "a", nx), deliveryOf(t, s, "a", ny)
				below(t, p, "a", func(wa *Writer) {
					below(t, p, "a", func(wb *Writer) {
						rx, ry := passW(t, wa, x), passW(t, wb, y)
						commitW(t, wa, x, rx)
						n, keys := logLen(t, p, "a"), dump(t, s, "a")
						from := ws.count()
						c, err := commitIn(wb, y, ry)
						if err != nil || !want(c) {
							t.Fatalf("%s: %+v %s %v", name, c, bodyOf(c.Response), err)
						}
						cs := ws.since(from)
						if len(cs) == 0 {
							t.Fatalf("%s: no commit", name)
						}
						refusedOn(t, cs[0].err, taken)
						if !c.Wrote && (len(cs) != 1 || logLen(t, p, "a") != n || dump(t, s, "a") != keys) {
							t.Fatalf("%s: the refused delivery wrote something", name)
						}
					})
				})
			}
			notNewer := func(c Entered) bool {
				return !c.Wrote && c.Reruns == 1 && c.Response != nil && c.Response.Code() == "ERR_NOT_NEWER"
			}
			race("same version", 0, 0, notNewer)
			commit(t, p, "a", "/ping") // version 2: a new request of its own (commit's body)
			commit(t, p, "a", "/ping") // version 3
			race("newer second", 1, 2, func(c Entered) bool { return c.Wrote && c.Reruns == 1 && committed(c) })
			commit(t, p, "a", "/ping") // version 4
			commit(t, p, "a", "/ping") // version 5
			race("older second", 4, 3, notNewer)
			onView(t, p, "a", func(v store.View) {
				if n := len(versionsOf(t, v, taken)); n != 4 {
					t.Fatalf("%s taken %d times, want 4 (v1, v2, v3, v5: each once)", taken, n)
				}
			})
		})
	})
}

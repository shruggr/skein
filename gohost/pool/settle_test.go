package pool

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/ipfs/go-cid"

	"github.com/shruggr/skein/gohost/kernel"
	"github.com/shruggr/skein/gohost/store"
)

// Kernel-app stage 3, Part B (plan-ka-stage3 B.10): the store settles the one step a write hands it
// — the next tick, the newest step its parent — and holds what the write read. Another writer's
// step alone refuses nothing; a read the write depends on that changed refuses it, and it runs again.

// watched: a store.Engine whose writers record, per Commit, the reads the batch held (store.
// Conditional.Hold: what the write read) and what the Commit answered. before, when set, is called
// before each Commit of a set: the batch has read and not landed, so a test runs another writer's
// work there.
type watched struct {
	store.Engine
	mu      sync.Mutex
	before  func(set string)
	commits []seen
}

// seen: one Commit of a set: the reads it held, and its answer.
type seen struct {
	set  string
	held []store.Range
	err  error
}

func (w *watched) setBefore(f func(set string)) {
	w.mu.Lock()
	w.before = f
	w.mu.Unlock()
}

// since: the Commits recorded from n on.
func (w *watched) since(n int) []seen {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]seen(nil), w.commits[n:]...)
}

func (w *watched) count() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.commits)
}

func (w *watched) Writer(set string) (store.Store, error) {
	s, err := w.Engine.Writer(set)
	if err != nil {
		return nil, err
	}
	return &watchedStore{Store: s, w: w, set: set}, nil
}

type watchedStore struct {
	store.Store
	w    *watched
	set  string
	held []store.Range
}

func (s *watchedStore) Begin() error { s.held = nil; return s.Store.Begin() }

func (s *watchedStore) Rollback() error { s.held = nil; return s.Store.Rollback() }

func (s *watchedStore) Commit() error {
	s.w.mu.Lock()
	before := s.w.before
	s.w.mu.Unlock()
	if before != nil {
		before(s.set)
	}
	err := s.Store.Commit()
	s.w.mu.Lock()
	s.w.commits = append(s.w.commits, seen{set: s.set, held: s.held, err: err})
	s.w.mu.Unlock()
	s.held = nil
	return err
}

// Step, Hold and Chain: store.Conditional, passed on (Hold recorded).
func (s *watchedStore) Step(st store.Step) error { return s.Store.(store.Conditional).Step(st) }

func (s *watchedStore) Hold(rs ...store.Range) error {
	s.held = append(s.held, rs...)
	return s.Store.(store.Conditional).Hold(rs...)
}

func (s *watchedStore) Chain(p store.ChainPart) error {
	return s.Store.(store.Conditional).Chain(p)
}

// commitAlone: CHECK and COMMIT of x on the writer, its job's follow-on not made (as a crash right
// after its write leaves it): the thread it opened is due.
func commitAlone(t testing.TB, c *call, w *Writer, x map[string]any) cid.Cid {
	t.Helper()
	ready, err := readyIn(checkW(t, w, x))
	if err != nil {
		t.Fatal(err)
	}
	r, err := c.frame(false, func() (kernel.Reply, error) { return c.k.Commit(ready) })
	if err != nil || r.Error != "" {
		t.Fatalf("%v %q", err, r.Error)
	}
	return threadOf(Committed{Reply: r})
}

// stepRow: thread's newest step row {name, version, record: the settled step, id}, on a view of h.
func stepRow(t testing.TB, p *Pool, h string, thread cid.Cid) map[string]any {
	t.Helper()
	var out map[string]any
	if err := p.View(context.Background(), h, func(c *Call) error {
		rows, _ := ok(t)(c.Op("events", map[string]any{"name": ThreadFacts + thread.String()})).([]any)
		for _, r := range rows {
			if m := asMap(t, r); asMap(t, m["version"])["i"] == int64(0) {
				out = m
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if out == nil {
		t.Fatalf("no step of %s", thread)
	}
	return out
}

// parentChain: on a view of h, the settled steps form one chain — kernel/step's rows at ticks 1..N,
// each step's tick its row's, its parent the step before (the first has none); walked by `parent`
// from the newest, the chain reaches the first in N steps.
func parentChain(t testing.TB, p *Pool, h string) {
	t.Helper()
	if err := p.View(context.Background(), h, func(c *Call) error {
		rows, _ := ok(t)(c.Op("events", map[string]any{"name": store.StepFact})).([]any)
		if len(rows) == 0 {
			t.Fatal("no step")
		}
		for i, r := range rows {
			m := asMap(t, r)
			rec := asMap(t, m["record"])
			if rec["tick"] != int64(i+1) || asMap(t, m["version"])["tick"] != int64(i+1) {
				t.Fatalf("step %d: tick %v at %v", i, rec["tick"], m["version"])
			}
			parent, has := rec["parent"]
			if i == 0 && has {
				t.Fatalf("the first step has a parent: %v", parent)
			}
			if i > 0 && parent != asMap(t, rows[i-1])["id"] {
				t.Fatalf("step %d: parent %v, the step before %v", i+1, parent, asMap(t, rows[i-1])["id"])
			}
		}
		n, at := 1, asMap(t, rows[len(rows)-1])["id"]
		for {
			rec := asMap(t, ok(t)(c.Op("get", at)))
			parent, has := rec["parent"]
			if !has {
				break
			}
			at, n = parent, n+1
		}
		if n != len(rows) || at != asMap(t, rows[0])["id"] {
			t.Fatalf("the parent walk: %d steps to %v; %d steps from %v", n, at, len(rows), asMap(t, rows[0])["id"])
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// refusedOn: err is the store's refusal of a read of the writer's own keys whose key names name.
func refusedOn(t testing.TB, err error, name string) {
	t.Helper()
	var r *store.Refused
	if !errors.As(err, &r) || !r.Own || !bytes.Contains(r.Key, []byte(name)) {
		t.Fatalf("commit: %v, want refused: a read of %s changed", err, name)
	}
}

// B.10 1: two due calls of two threads raced — B's write lands while A's has read and not landed:
// both land, A's not refused and not run again (one Commit each), at consecutive ticks; A's step
// the child of B's.
func TestSettleDisjointRaced(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		eachStore(t, func(t *testing.T, s store.Engine) {
			ws := &watched{Engine: s}
			p, rec := newPool(t, e, ws, Config{})
			makeInstance(t, p, "a")
			emits := len(rec.emits("a"))
			var ta, tb cid.Cid
			below(t, p, "a", func(c *call, w *Writer) {
				ta = commitAlone(t, c, w, request("/ping", []byte("A")))
				tb = commitAlone(t, c, w, request("/ping", []byte("B")))
			})
			from := ws.count()
			var dA, dB map[string]any
			below(t, p, "a", func(ca *call, _ *Writer) {
				below(t, p, "a", func(cb *call, _ *Writer) {
					fired := false
					ws.setBefore(func(set string) {
						if set != "a" || fired {
							return
						}
						fired = true
						dB = dueW(t, cb, tb)
					})
					dA = dueW(t, ca, ta)
					ws.setBefore(nil)
				})
			})
			for _, d := range []map[string]any{dA, dB} {
				if d["stepped"] != true || d["state"] != "finished" {
					t.Fatalf("a handler's due call: %v", d)
				}
			}
			cs := ws.since(from)
			if len(cs) != 2 || cs[0].err != nil || cs[1].err != nil {
				t.Fatalf("%d commits: %+v", len(cs), cs)
			}
			sa, sb := stepRow(t, p, "a", ta), stepRow(t, p, "a", tb)
			ra, rb := asMap(t, sa["record"]), asMap(t, sb["record"])
			if ra["tick"] != rb["tick"].(int64)+1 || ra["parent"] != sb["id"] {
				t.Fatalf("A's step %v (parent %v), B's %v (%v)", ra["tick"], ra["parent"], rb["tick"], sb["id"])
			}
			if got := len(rec.emits("a")) - emits; got != 2 {
				t.Fatalf("%d handler facts", got)
			}
			stepInvariant(t, p, "a")
			parentChain(t, p, "a")
		})
	})
}

// B.10 2: an unbroken parent chain after a mixed run — the genesis, commits with their handlers, a
// read, a raced pair of due calls.
func TestSettleParentChain(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		eachStore(t, func(t *testing.T, s store.Engine) {
			ws := &watched{Engine: s}
			p, _ := newPool(t, e, ws, Config{})
			makeInstance(t, p, "a")
			parentChain(t, p, "a")
			commit(t, p, "a", "/ping")
			commit(t, p, "a", "/c")
			var ta, tb cid.Cid
			below(t, p, "a", func(c *call, w *Writer) {
				ta = commitAlone(t, c, w, request("/ping", []byte("A")))
				tb = commitAlone(t, c, w, request("/c", []byte("B")))
			})
			below(t, p, "a", func(ca *call, _ *Writer) {
				below(t, p, "a", func(cb *call, _ *Writer) {
					fired := false
					ws.setBefore(func(set string) {
						if set != "a" || fired {
							return
						}
						fired = true
						dueW(t, cb, tb)
					})
					dueW(t, ca, ta)
					ws.setBefore(nil)
				})
			})
			commit(t, p, "a", "/ping")
			parentChain(t, p, "a")
		})
	})
}

// B.10 3: two due calls for one thread — the second's write has read the thread's newest step when
// the first lands: the store refuses it on kernel/thread/<T>; it runs again, finds nothing due and
// writes nothing. One handler step, one fact.
func TestSettleSameThreadRefused(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		eachStore(t, func(t *testing.T, s store.Engine) {
			ws := &watched{Engine: s}
			p, rec := newPool(t, e, ws, Config{})
			makeInstance(t, p, "a")
			emits, before := len(rec.emits("a")), len(rec.of("a"))
			var ta cid.Cid
			below(t, p, "a", func(c *call, w *Writer) {
				ta = commitAlone(t, c, w, request("/ping", []byte("A")))
			})
			from := ws.count()
			var first, second map[string]any
			below(t, p, "a", func(ca *call, _ *Writer) {
				below(t, p, "a", func(cb *call, _ *Writer) {
					fired := false
					ws.setBefore(func(set string) {
						if set != "a" || fired {
							return
						}
						fired = true
						first = dueW(t, cb, ta)
					})
					second = dueW(t, ca, ta)
					ws.setBefore(nil)
				})
			})
			if first["stepped"] != true || first["state"] != "finished" {
				t.Fatalf("the first due call: %v", first)
			}
			if second["stepped"] != false {
				t.Fatalf("the second due call: %v", second)
			}
			cs := ws.since(from)
			if len(cs) != 2 || cs[0].err != nil {
				t.Fatalf("%d commits: %+v", len(cs), cs)
			}
			refusedOn(t, cs[1].err, ThreadFacts+ta.String())
			if _, k := factOf(rec.of("a")[before:], ta); k != 2 {
				t.Fatalf("%d steps of the thread (its commit step, its handler's)", k)
			}
			if got := len(rec.emits("a")) - emits; got != 1 {
				t.Fatalf("%d handler facts", got)
			}
			stepInvariant(t, p, "a")
			parentChain(t, p, "a")
		})
	})
}

// pingsRows: the test rows and /pings (its handler states next/ping, then reads next/ping).
var pingsRows = append(append([]any{}, rows...),
	map[string]any{"kind": "request", "path": "/pings", "role": "anyone", "checks": []any{"next.main.pass"}, "handler": "next.main.handle"},
)

// B.10 4: a fact's version is the one the store stamped at the settle, and that is what a later
// read is held by: a step reading next/ping holds Got = [key(next/ping, tick, 1)], the tick its
// stating step settled at. A restatement while a reader's write is open refuses it on next/ping;
// it runs again and lands, holding both versions.
func TestSettleStampedVersionNoted(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		eachStore(t, func(t *testing.T, s store.Engine) {
			ws := &watched{Engine: s}
			p, _ := newPool(t, e, ws, Config{})
			makeInstanceWith(t, p, "a", pingsRows)
			commit(t, p, "a", "/ping")
			// versions: next/ping's keys as the index holds them, from the versions the reads answer.
			versions := func() [][]byte {
				var out [][]byte
				if err := p.View(context.Background(), "a", func(c *Call) error {
					rows, _ := ok(t)(c.Op("events", map[string]any{"name": "next/ping"})).([]any)
					for _, r := range rows {
						v := asMap(t, asMap(t, r)["version"])
						out = append(out, store.InstanceFactKey("next/ping", v["tick"].(int64), v["i"].(int64)))
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				return out
			}
			x := versions()
			if len(x) != 1 {
				t.Fatalf("%d versions of next/ping", len(x))
			}
			// heldOn: what a Commit's reads of all of next/ping held (by its name's key prefix, no
			// limit: /pings reads every row; its `latest` read is held too, by the newest alone).
			heldOn := func(c seen) [][]byte {
				var got [][]byte
				for _, r := range c.held {
					if r.Own && r.Limit == 0 && bytes.HasPrefix(r.Lo, store.FactPrefix("next/ping", true)) {
						got = append(got, r.Got...)
					}
				}
				return got
			}
			want := func(got [][]byte, keys ...[]byte) {
				t.Helper()
				if len(got) != len(keys) {
					t.Fatalf("held %x, want %x", got, keys)
				}
				for i := range keys {
					if !bytes.Equal(got[i], keys[i]) {
						t.Fatalf("held %x, want %x", got, keys)
					}
				}
			}
			below(t, p, "a", func(c *call, w *Writer) {
				tp := commitAlone(t, c, w, request("/pings", []byte("a")))
				from := ws.count()
				if d := dueW(t, c, tp); d["stepped"] != true || d["state"] != "finished" {
					t.Fatalf("/pings: %v", d)
				}
				cs := ws.since(from)
				if len(cs) != 1 || cs[0].err != nil {
					t.Fatalf("%d commits: %+v", len(cs), cs)
				}
				want(heldOn(cs[0]), x...)
				x = versions() // and the one /pings stated
			})
			below(t, p, "a", func(cb *call, wb *Writer) {
				below(t, p, "a", func(cc *call, wc *Writer) {
					tp := commitAlone(t, cb, wb, request("/pings", []byte("b")))
					from := ws.count()
					fired := false
					ws.setBefore(func(set string) {
						if set != "a" || fired {
							return
						}
						fired = true
						r := request("/ping", []byte("R")) // landed with its handler's step: the restatement
						landW(t, cc, wc, r, checkW(t, wc, r))
					})
					if d := dueW(t, cb, tp); d["stepped"] != true || d["state"] != "finished" {
						t.Fatalf("/pings again: %v", d)
					}
					ws.setBefore(nil)
					cs := ws.since(from)
					var mine []seen
					for _, c := range cs {
						if heldOn(c) != nil {
							mine = append(mine, c)
						}
					}
					if len(mine) != 2 {
						t.Fatalf("%d commits reading next/ping: %+v", len(mine), cs)
					}
					refusedOn(t, mine[0].err, "next/ping")
					want(heldOn(mine[0]), x...)
					if mine[1].err != nil {
						t.Fatal(mine[1].err)
					}
					// The rerun holds the restatement too: every version but its own (the newest).
					all := versions()
					if len(all) != len(x)+2 {
						t.Fatalf("%d versions of next/ping, %d before", len(all), len(x))
					}
					want(heldOn(mine[1]), all[:len(all)-1]...)
				})
			})
			parentChain(t, p, "a")
		})
	})
}

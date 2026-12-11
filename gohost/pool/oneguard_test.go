package pool

import (
	"context"
	"log/slog"
	"sync/atomic"
	"testing"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/ipfs/go-cid"

	"github.com/shruggr/skein/gohost/chain"
	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/kernel"
	"github.com/shruggr/skein/gohost/signed"
	"github.com/shruggr/skein/gohost/store"
	"github.com/shruggr/skein/gohost/store/mem"
	"github.com/shruggr/skein/gohost/testsupport/chaintest"
)

// One guard (design-agreed-2026-12-05 section 2b-2; plan-one-guard.md G1-G3): what a call read —
// the instance's own keys, noted by the host as another source's are — is its write's condition
// (plan-ka-stage5 section 0: the view pass's reads held by the job's write; a due call's by its
// own). Different reads do not conflict.

// guardRows: the test instance's rows and the kernel operations, roles and checks these tests need.
var guardRows = append(append([]any{}, rows...),
	map[string]any{"kind": "request", "path": "/claim", "role": "user", "handler": "kernel.claim"},
	map[string]any{"kind": "request", "path": "/kernel/grant", "role": "root", "handler": "kernel.grant"},
	map[string]any{"kind": "request", "path": "/kernel/route", "role": "root", "handler": "kernel.route"},
	map[string]any{"kind": "request", "path": "/user", "role": "user", "handler": "next.main.handle"},
	map[string]any{"kind": "request", "path": "/user2", "role": "user", "handler": "next.main.handle"},
	map[string]any{"kind": "request", "path": "/admin", "role": "next.admin", "handler": "next.main.handle"},
	map[string]any{"kind": "request", "path": "/spend", "role": "anyone", "checks": []any{"next.main.unspent"}, "handler": "next.main.handle"},
)

// below: fn with a writer of h opened past h's queue. Test only: the host runs an instance's jobs
// single file; this is how a test has two writers on one instance (each call on it borrows its own
// kernel, as in a job).
func below(t testing.TB, p *Pool, h string, fn func(w *Writer)) {
	t.Helper()
	st, err := p.cfg.Store.Writer(h)
	if err != nil {
		t.Fatal(err)
	}
	w := &Writer{p: p, ctx: context.Background(), handle: h, st: st}
	defer func() { w.done = true }()
	fn(w)
}

// signedReq: a `signed` request arrival from k to the test instance (identity), as a host service
// hands one in (gohost/signed).
func signedReq(t testing.TB, k *ec.PrivateKey, path string, body []byte) arrival {
	t.Helper()
	w, err := wallet.NewCompletedProtoWallet(k)
	if err != nil {
		t.Fatal(err)
	}
	if body == nil {
		body = []byte{}
	}
	payload := map[string]any{"method": "POST", "path": path, "query": "", "headers": map[string]any{}, "body": body}
	sig, err := signed.Signature(context.Background(), w, identity, payload)
	if err != nil {
		t.Fatal(err)
	}
	return requestOf(map[string]any{"kind": "request", "payload": payload, "signature": sig})
}

func newKey(t testing.TB) *ec.PrivateKey {
	t.Helper()
	k, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// checkW: a pass of x on the writer w (one call over the writer's store, nothing written), which
// built a step; its answer.
func checkW(t testing.TB, w *Writer, x arrival) kernel.Entered {
	t.Helper()
	e, err := w.p.call(w.ctx, w.handle, w.st, x.in(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	if e.Step == nil {
		t.Fatalf("the pass built no step: %+v", e.Out)
	}
	return e
}

// commitW: the write of the pass e of x on w (commitIn); written, or the test fails.
func commitW(t testing.TB, w *Writer, x arrival, e kernel.Entered) Entered {
	t.Helper()
	c, err := commitIn(w, x, e)
	if err != nil || !committed(c) {
		t.Fatalf("%+v %v", c, err)
	}
	return c
}

// enterW: x on the writer w (Writer.Enter: its call and write); written, or the test fails.
func enterW(t testing.TB, w *Writer, x arrival) Entered {
	t.Helper()
	c, err := w.Enter(x.a, x.at)
	if err != nil || !committed(c) || !c.Wrote {
		t.Fatalf("%+v %v", c, err)
	}
	return c
}

// landW: commitW, then its handler's step — the thread's due call on the same writer, as the host's
// due service makes it (a job of its own; here, below the queue, the test makes it).
func landW(t testing.TB, w *Writer, x arrival, e kernel.Entered) Entered {
	t.Helper()
	out := commitW(t, w, x, e)
	if d := dueW(t, w, threadOf(out)); !d.Stepped {
		t.Fatalf("the handler's due call: %+v", d)
	}
	return out
}

// admittedOf: the admitting step of thread th (its first settled step: its first
// `kernel/thread/<th>` fact), read on a view of h.
func admittedOf(t testing.TB, p *Pool, h string, th cid.Cid) store.SettledStep {
	t.Helper()
	var out store.SettledStep
	onView(t, p, h, func(v store.View) {
		f, found, err := store.First(v, ThreadFacts+th.String())
		if err != nil || !found {
			t.Fatalf("no step of %s: %v", th, err)
		}
		if out, err = store.ReadStep(v, f.Record); err != nil {
			t.Fatal(err)
		}
	})
	return out
}

// prevOf: the parent of thread th's admitting step (the newest step when it landed).
func prevOf(t testing.TB, p *Pool, h string, th cid.Cid) cid.Cid {
	t.Helper()
	return admittedOf(t, p, h, th).Parent
}

// tickOf: the tick of thread th's admitting step.
func tickOf(t testing.TB, p *Pool, h string, th cid.Cid) int64 {
	t.Helper()
	return admittedOf(t, p, h, th).Tick
}

// tipOn: the newest settled step, on a view of h.
func tipOn(t testing.TB, p *Pool, h string) cid.Cid {
	t.Helper()
	return latestOf(t, p, h, store.StepFact).Record
}

// wantOneChain: h's settled steps form one chain (kernel-app stage 4: the store settles tick and
// parent): ticks 1, 2, … with no gap, the first with no parent, each other's parent the step one
// tick below.
func wantOneChain(t testing.TB, p *Pool, h string) {
	t.Helper()
	onView(t, p, h, func(v store.View) {
		prev := cid.Undef
		for i, f := range versionsOf(t, v, store.StepFact) {
			if f.Tick != int64(i+1) {
				t.Fatalf("step %d at tick %d", i, f.Tick)
			}
			st, err := store.ReadStep(v, f.Record)
			if err != nil {
				t.Fatal(err)
			}
			if !st.Parent.Equals(prev) {
				t.Fatalf("the step at tick %d: parent %v, want %v", i+1, st.Parent, prev)
			}
			prev = f.Record
		}
	})
}

// dueW: the due call for th on a writer below the pool (kernel-app stage 3: the due service's call,
// made on that writer: its call and write, again until written).
func dueW(t testing.TB, w *Writer, th cid.Cid) DueOut {
	t.Helper()
	d, err := w.due(th, tick())
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// commitSigned: the front's flow for a signed request: Pool.Enter (its view pass, then its job),
// then the due service's calls (runDue), each its own job; what the arrival came to.
func commitSigned(t testing.TB, p *Pool, h string, x arrival) Entered {
	t.Helper()
	c, err := enter(t, p, h, x)
	if err != nil {
		t.Fatal(err)
	}
	if err := runDue(p, h); err != nil {
		t.Fatal(err)
	}
	return c
}

// claimed: an instance of guardRows claimed by root (its first request).
func claimed(t testing.TB, p *Pool, h string) *ec.PrivateKey {
	t.Helper()
	makeInstanceWith(t, p, h, guardRows)
	root := newKey(t)
	if c := commitSigned(t, p, h, signedReq(t, root, "/claim", nil)); !committed(c) {
		t.Fatalf("the claim: %+v %s", c, bodyOf(c.Response))
	}
	return root
}

// 2b-2: "two requests that read different facts never conflict". Two signed requests from two
// keys, passed at one state (each reads its own replay key), written one after the other: both
// written, ZERO reruns.
func TestGuardDifferentFactsNoRerun(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		eachStore(t, func(t *testing.T, s store.Engine) {
			p, _ := newPool(t, e, s, Config{})
			claimed(t, p, "a")
			x, y := signedReq(t, newKey(t), "/user", []byte("x")), signedReq(t, newKey(t), "/user", []byte("y"))
			rx, ry := checkOn(t, p, "a", x), checkOn(t, p, "a", y)
			if len(rx.Reads) == 0 {
				t.Fatal("the pass's own reads were not noted")
			}
			for _, a := range []struct {
				arr arrival
				r   kernel.Entered
			}{{x, rx}, {y, ry}} {
				c, err := commitOn(t, p, "a", a.arr, a.r)
				if err != nil || !committed(c) || c.Reruns != 0 {
					t.Fatalf("%+v %v", c, err)
				}
			}
		})
	})
}

// 2b-2, one step at a time: two /spend passed together (the row check `unspent` reads next/spent:
// absent for both) are both admitted — the first's handler has not run when the second is written,
// so nothing the second's pass read changed (no rerun; the check is an early refusal that promises
// nothing). The handlers decide: one writes next/spent and answers 200, the other reads it and
// answers 409 ERR_SPENT, writing nothing; next/spent is written once. Which is which: the due calls
// run in the order told (runDue), x's write saved first, so x's handler runs first — this test fixes
// that order.
func TestGuardSameFactHandlerRefuses(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		eachStore(t, func(t *testing.T, s store.Engine) {
			p, _ := newPool(t, e, s, Config{})
			makeInstanceWith(t, p, "a", guardRows)
			// Two requests (each its own body; the same request twice is one thread, kernel-app stage 1).
			x, y := request("/spend", []byte("x")), request("/spend", []byte("y"))
			rx, ry := checkOn(t, p, "a", x), checkOn(t, p, "a", y)
			cx, err := commitOn(t, p, "a", x, rx)
			if err != nil || !committed(cx) || cx.Reruns != 0 {
				t.Fatalf("%+v %v", cx, err)
			}
			cy, err := commitOn(t, p, "a", y, ry)
			if err != nil || !committed(cy) || cy.Reruns != 0 {
				t.Fatalf("%+v %v", cy, err)
			}
			if ax := answered(t, p, "a", cx); ax["status"] != int64(200) {
				t.Fatalf("x: %v", ax)
			}
			ay := answered(t, p, "a", cy)
			if ay["status"] != int64(409) || asMap(t, mustDecode(t, ay["body"].([]byte)))["code"] != "ERR_SPENT" {
				t.Fatalf("y: %v", ay)
			}
			spentOnce(t, p, "a")
		})
	})
}

// spentOnce: next/spent written once — its head moved once (`kernel/head/next/spent`).
func spentOnce(t testing.TB, p *Pool, h string) {
	t.Helper()
	onView(t, p, h, func(v store.View) {
		if n := len(versionsOf(t, v, "kernel/head/next/spent")); n != 1 {
			t.Fatalf("next/spent written %d times", n)
		}
	})
}

// 2b-2: a role removed between a pass and its write: the grants key the pass read changed; the
// rerun refuses (403); nothing written.
func TestGuardRoleRemoved(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		p, _ := newPool(t, e, mem.New(), Config{})
		root := claimed(t, p, "a")
		admin := newKey(t)
		grant := func(op string) {
			body := dagcbor.MustEncode(map[string]any{"op": op, "role": "next.admin", "principal": admin.PubKey().Compressed()})
			if c := commitSigned(t, p, "a", signedReq(t, root, "/kernel/grant", body)); !committed(c) {
				t.Fatalf("grant %s: %+v %s", op, c, bodyOf(c.Response))
			}
		}
		grant("add")
		arr := signedReq(t, admin, "/admin", nil)
		r := checkOn(t, p, "a", arr)
		grant("remove")
		n := logLen(t, p, "a")
		c, err := commitOn(t, p, "a", arr, r)
		if err != nil || c.Reruns != 1 {
			t.Fatalf("%+v %v", c, err)
		}
		if ref := refusedOf(c); ref == nil || ref["status"] != int64(403) {
			t.Fatalf("%+v %s", c, bodyOf(c.Response))
		}
		if logLen(t, p, "a") != n {
			t.Fatal("written")
		}
	})
}

// 2b-2 and P7: a route changed between a pass and its write (a statement under `kernel/route/`,
// the range the pass read once, came in): removed — the rerun finds no row (404); changed in place
// to role root — the rerun's gate refuses (403). Nothing written.
func TestGuardRouteChanged(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		p, _ := newPool(t, e, mem.New(), Config{})
		root := claimed(t, p, "a")
		route := func(op string, row map[string]any) {
			body := dagcbor.MustEncode(map[string]any{"op": op, "row": row})
			if c := commitSigned(t, p, "a", signedReq(t, root, "/kernel/route", body)); !committed(c) {
				t.Fatalf("route %s: %+v %s", op, c, bodyOf(c.Response))
			}
		}
		for _, tc := range []struct {
			path, op string
			row      map[string]any
			status   int64
		}{
			{"/user2", "remove", map[string]any{"kind": "request", "path": "/user2", "role": "user", "handler": "next.main.handle"}, 404},
			{"/user", "add", map[string]any{"kind": "request", "path": "/user", "role": "root", "handler": "next.main.handle"}, 403},
		} {
			arr := signedReq(t, newKey(t), tc.path, nil)
			r := checkOn(t, p, "a", arr)
			route(tc.op, tc.row)
			n := logLen(t, p, "a")
			c, err := commitOn(t, p, "a", arr, r)
			if err != nil || c.Reruns != 1 {
				t.Fatalf("%s: %+v %v", tc.path, c, err)
			}
			if ref := refusedOf(c); ref == nil || ref["status"] != tc.status {
				t.Fatalf("%s: %+v %s", tc.path, c, bodyOf(c.Response))
			}
			if logLen(t, p, "a") != n {
				t.Fatalf("%s: written", tc.path)
			}
		}
	})
}

// 2b-2: what a pass read of the route table is the whole table — a change to ANY row between a
// pass and its write fails it (one rerun; the rerun passes and writes); a route command that changes
// nothing (the same row added again) changes nothing a pass read: no rerun.
func TestGuardAnyRouteChange(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		p, _ := newPool(t, e, mem.New(), Config{})
		root := claimed(t, p, "a")
		route := func(op string, row map[string]any) {
			body := dagcbor.MustEncode(map[string]any{"op": op, "row": row})
			if c := commitSigned(t, p, "a", signedReq(t, root, "/kernel/route", body)); !committed(c) {
				t.Fatalf("route %s: %+v %s", op, c, bodyOf(c.Response))
			}
		}
		elsewhere := map[string]any{"kind": "request", "path": "/elsewhere", "role": "user", "handler": "next.main.handle"}
		arr := signedReq(t, newKey(t), "/user", nil)
		r := checkOn(t, p, "a", arr)
		route("add", elsewhere)
		c, err := commitOn(t, p, "a", arr, r)
		if err != nil || c.Reruns != 1 || !committed(c) {
			t.Fatalf("another row added: %+v %v", c, err)
		}
		arr = signedReq(t, newKey(t), "/user", nil)
		r = checkOn(t, p, "a", arr)
		route("add", elsewhere)
		c, err = commitOn(t, p, "a", arr, r)
		if err != nil || c.Reruns != 0 || !committed(c) {
			t.Fatalf("a route command that changes nothing: %+v %v", c, err)
		}
	})
}

// 2b-2 ("the installed programs, heads"): a pass that resolved an app's function read the app's
// install. The app reinstalled (root's `head` moving `next/app` to another record) between the pass
// and its write: one rerun, which passes and writes. The install set again to the record it names
// changes nothing a pass read: no rerun.
func TestGuardAppReinstalled(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		p, _ := newPool(t, e, mem.New(), Config{})
		makeInstanceWith(t, p, "a", guardRows)
		root := newKey(t)
		if c := commitSigned(t, p, "a", signedReq(t, root, "/claim", nil)); !committed(c) {
			t.Fatalf("the claim: %+v", c)
		}
		// v2: the installed app record with one field more, put into the instance's store (the
		// test's own block; the kernel's `put` op is gone).
		var v2 cid.Cid
		if err := p.Job(context.Background(), "a", func(w *Writer) error {
			app := readMap(t, w.st, latestOn(t, w.st, "kernel/head/next/app").Record)
			app["description"] = "v2"
			b := dagcbor.MustEncode(app)
			var err error
			if v2, err = (cid.V1Builder{Codec: cid.DagCBOR, MhType: 0x12}).Sum(b); err != nil {
				return err
			}
			return w.st.Put(v2.Bytes(), b)
		}); err != nil {
			t.Fatal(err)
		}
		install := func() {
			body := dagcbor.MustEncode(map[string]any{"name": "next/app", "tree": v2})
			if c := commitSigned(t, p, "a", signedReq(t, root, "/kernel/head", body)); !committed(c) {
				t.Fatalf("head: %+v %s", c, bodyOf(c.Response))
			}
		}
		arr := request("/c", []byte("reinstalled"))
		r := checkOn(t, p, "a", arr)
		install()
		c, err := commitOn(t, p, "a", arr, r)
		if err != nil || c.Reruns != 1 || !committed(c) {
			t.Fatalf("reinstalled: %+v %v", c, err)
		}
		arr = request("/c", []byte("set again"))
		r = checkOn(t, p, "a", arr)
		install()
		c, err = commitOn(t, p, "a", arr, r)
		if err != nil || c.Reruns != 0 || !committed(c) {
			t.Fatalf("set again: %+v %v", c, err)
		}
	})
}

// 2b-2, P5 and D-5/D-10: two identical signed requests racing (both passed before either is
// written): one admitted; the other's write is refused (its read of the request's unique fact
// changed) and its call again answers 409 ERR_REPLAYED (one rerun); nothing written. Passed again,
// the same ERR_REPLAYED at the view pass.
func TestGuardIdenticalSignedRacing(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		eachStore(t, func(t *testing.T, s store.Engine) {
			p, _ := newPool(t, e, s, Config{})
			claimed(t, p, "a")
			arr := signedReq(t, newKey(t), "/user", []byte("once"))
			r1, r2 := checkOn(t, p, "a", arr), checkOn(t, p, "a", arr)
			if c, err := commitOn(t, p, "a", arr, r1); err != nil || !committed(c) {
				t.Fatalf("%+v %v", c, err)
			}
			n := logLen(t, p, "a")
			c, err := commitOn(t, p, "a", arr, r2)
			if err != nil {
				t.Fatal(err)
			}
			ref := refusedOf(c)
			if ref == nil || ref["status"] != int64(409) || ref["code"] != "ERR_REPLAYED" || c.Reruns != 1 {
				t.Fatalf("%+v %v", c, ref)
			}
			if logLen(t, p, "a") != n {
				t.Fatal("the duplicate was written")
			}
			if ref := refusalOf(passOn(t, p, "a", arr).Response); ref["code"] != "ERR_REPLAYED" {
				t.Fatalf("%v", ref)
			}
		})
	})
}

// 2b-2, one step at a time: a second claim that arrives after the first claim's step landed (root
// granted, the claim row removed) is refused at its view pass — the row is gone (404 ERR_NOT_FOUND)
// — and nothing is written. (Two claims admitted before either step runs: the claim step decides,
// kernel-zig runtime_test "plan-ka-onestep 9"; no raced claim test here.)
func TestGuardSecondClaimRefused(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		eachStore(t, func(t *testing.T, s store.Engine) {
			p, _ := newPool(t, e, s, Config{})
			makeInstanceWith(t, p, "a", guardRows)
			kx := newKey(t)
			cx := commitSigned(t, p, "a", signedReq(t, kx, "/claim", nil))
			if ax := answered(t, p, "a", cx); ax["status"] != int64(200) {
				t.Fatalf("the first claim: %v", ax)
			}
			n := logLen(t, p, "a")
			r := passOn(t, p, "a", signedReq(t, newKey(t), "/claim", nil))
			ref := refusalOf(r.Response)
			if r.Step != nil || ref == nil || ref["status"] != int64(404) || ref["code"] != "ERR_NOT_FOUND" {
				t.Fatalf("the second claim's pass: %+v %v", r.Out, ref)
			}
			if logLen(t, p, "a") != n {
				t.Fatal("the second claim was written")
			}
		})
	})
}

// 2b-2 and G2/G3 (kernel-app stage 4): two writers on one instance (below the pool's queue), each
// passing its request on itself at the same state: both land at once, no rerun (they read nothing
// of each other), each handler ran once by its due call on its writer (step lines: three commits,
// three times a plain commit's; one emit each), the admitting steps in commit order (the first's
// parent the newest step before it), every arrival processed in both writers (each reads the store
// as it holds it) and on a view; the first writer then goes on past the second.
func TestGuardTwoWritersOneState(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		eachStore(t, func(t *testing.T, s store.Engine) {
			lines := &stepLines{}
			p, rec := newPool(t, e, s, Config{Log: slog.New(lines)})
			makeInstance(t, p, "a")
			before := lines.count()
			commit(t, p, "a", "/ping")
			plain := lines.count() - before
			n, tip := logLen(t, p, "a"), tipOn(t, p, "a")
			emits := len(rec.emits("a"))
			var ea, eb, e3 cid.Cid
			below(t, p, "a", func(a *Writer) {
				below(t, p, "a", func(b *Writer) {
					xa, xb := request("/ping", []byte("a")), request("/ping", []byte("b"))
					ra, rb := checkW(t, a, xa), checkW(t, b, xb)
					ca := landW(t, a, xa, ra)
					cb := landW(t, b, xb, rb)
					if ca.Reruns != 0 || cb.Reruns != 0 {
						t.Fatalf("reruns %d/%d", ca.Reruns, cb.Reruns)
					}
					ea, eb = threadOf(ca), threadOf(cb)
					// each writer reads the store as it holds it (no pointer of its own): both see both
					if processedOf(t, a.st) != n+2 || processedOf(t, b.st) != n+2 {
						t.Fatalf("processed %d, %d", processedOf(t, a.st), processedOf(t, b.st))
					}
					x3 := request("/ping", []byte("a3"))
					c3 := landW(t, a, x3, checkW(t, a, x3))
					if c3.Reruns != 0 {
						t.Fatalf("%+v", c3)
					}
					e3 = threadOf(c3)
					if processedOf(t, a.st) != n+3 {
						t.Fatalf("processed %d", processedOf(t, a.st))
					}
				})
			})
			if !prevOf(t, p, "a", ea).Equals(tip) || tickOf(t, p, "a", eb) <= tickOf(t, p, "a", ea) || tickOf(t, p, "a", e3) <= tickOf(t, p, "a", eb) {
				t.Fatal("the admitting steps are not in commit order")
			}
			if logLen(t, p, "a") != n+3 || processed(t, p, "a") != n+3 {
				t.Fatalf("log %d, processed %d", logLen(t, p, "a"), processed(t, p, "a"))
			}
			// The second admitting step lands right after the first's two steps (its admitting step,
			// then its handler's, by its due call), its parent that handler step: one chain, no gap.
			if tickOf(t, p, "a", eb) != tickOf(t, p, "a", ea)+2 {
				t.Fatalf("admitting steps at ticks %d and %d", tickOf(t, p, "a", ea), tickOf(t, p, "a", eb))
			}
			wantOneChain(t, p, "a")
			if got := len(rec.emits("a")) - emits; got != 3 {
				t.Fatalf("%d emits", got)
			}
			if got := lines.count() - before - plain; got != 3*plain {
				t.Fatalf("%d step lines for three commits (one plain commit: %d)", got, plain)
			}
		})
	})
}

// 2b-2 (kernel-app stage 4): a writer stale across several foreign writes: its write lands at once,
// after the last (its admitting step's parent the newest step), its handler run once, no call
// again.
func TestGuardStaleWriter(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		eachStore(t, func(t *testing.T, s store.Engine) {
			p, rec := newPool(t, e, s, Config{})
			makeInstance(t, p, "a")
			below(t, p, "a", func(w *Writer) {
				x := request("/ping", []byte("late"))
				r := checkW(t, w, x)
				for i := 0; i < 3; i++ {
					commit(t, p, "a", "/c")
				}
				last, n, emits := tipOn(t, p, "a"), logLen(t, p, "a"), len(rec.emits("a"))
				c := commitW(t, w, x, r)
				if c.Reruns != 0 {
					t.Fatalf("reruns %d", c.Reruns)
				}
				if !prevOf(t, p, "a", threadOf(c)).Equals(last) || logLen(t, p, "a") != n+1 {
					t.Fatal("not after the last foreign step")
				}
				if d := dueW(t, w, threadOf(c)); !d.Stepped { // its handler: its due call
					t.Fatalf("%+v", d)
				}
				if len(rec.emits("a")) != emits+1 || processed(t, p, "a") != n+1 {
					t.Fatalf("%d emits, processed %d", len(rec.emits("a"))-emits, processed(t, p, "a"))
				}
			})
		})
	})
}

// G3: two due calls for one entry's thread (written, its handler not yet run; the due service's
// calls) on two writers: the first's due call processes it (one write, one emit); the second finds
// nothing due (its call reads the thread's newest step, the first's: plan-ka-stage3 B.7 — had it
// read before the first landed, that read changed and its write is refused): nothing written (the
// store's keys unchanged), no fact reported; its next write lands after the newest step.
func TestGuardTwoProcessors(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		eachStore(t, func(t *testing.T, s store.Engine) {
			f := &faulty{Engine: s}
			p, rec := newPool(t, e, f, Config{})
			makeInstance(t, p, "a")
			// The admitting step alone: the thread is due.
			var th cid.Cid
			below(t, p, "a", func(w *Writer) {
				th = threadOf(enterW(t, w, request("/ping", nil)))
			})
			n := logLen(t, p, "a")
			emits := len(rec.emits("a"))
			var saves atomic.Int32
			below(t, p, "a", func(wb *Writer) {
				below(t, p, "a", func(wc *Writer) {
					dueW(t, wb, th)
					if len(rec.emits("a")) != emits+1 || processed(t, p, "a") != n {
						t.Fatalf("the first processor: %d emits, processed %d", len(rec.emits("a"))-emits, processed(t, p, "a"))
					}
					keys := dump(t, s, "a")
					f.set(func(set string) error {
						if set == "a" {
							saves.Add(1)
						}
						return nil
					}, nil)
					if d := dueW(t, wc, th); d.Stepped {
						t.Fatalf("the second processor stepped: %+v", d)
					}
					f.set(nil, nil)
					if saves.Load() > 1 || dump(t, s, "a") != keys {
						t.Fatalf("the second processor: %d saves, keys changed %v", saves.Load(), dump(t, s, "a") != keys)
					}
					if len(rec.emits("a")) != emits+1 {
						t.Fatal("the second processor saved a fact")
					}
					if got := processedOf(t, wc.st); got != n {
						t.Fatalf("processed %d", got)
					}
					tip := tipOn(t, p, "a")
					x := request("/c", nil)
					c := landW(t, wc, x, checkW(t, wc, x))
					if c.Reruns != 0 || !prevOf(t, p, "a", threadOf(c)).Equals(tip) {
						t.Fatalf("%+v", c)
					}
				})
			})
			if logLen(t, p, "a") != n+1 || processed(t, p, "a") != n+1 {
				t.Fatalf("log %d, processed %d", logLen(t, p, "a"), processed(t, p, "a"))
			}
		})
	})
}

// Kernel-app stage 3, A.9 3: two requests' steps interleave, each handler's step lands exactly once.
// Two writers at one state: A's admitting step lands (its handler not run); B's, on the other
// writer, lands at once (no rerun) and B's handler's due call on B's writer runs it; then A's
// handler's due call on A's writer runs A's handler (B's steps changed nothing it read; its step
// takes the next tick). Each thread: its commit step and its handler's, once; each handler's fact
// stated once; a due call again for either writes nothing.
func TestInterleavedHandlersOnce(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		eachStore(t, func(t *testing.T, s store.Engine) {
			p, rec := newPool(t, e, s, Config{})
			makeInstance(t, p, "a")
			emits, before := len(rec.emits("a")), len(rec.of("a"))
			var ta, tb cid.Cid
			below(t, p, "a", func(wa *Writer) {
				below(t, p, "a", func(wb *Writer) {
					xa, xb := request("/ping", []byte("A")), request("/ping", []byte("B"))
					ra, rb := checkW(t, wa, xa), checkW(t, wb, xb)
					ta = threadOf(commitW(t, wa, xa, ra))
					cb := landW(t, wb, xb, rb)
					if cb.Reruns != 0 {
						t.Fatalf("%+v", cb)
					}
					tb = threadOf(cb)
					if d := dueW(t, wa, ta); !d.Stepped || !endedOn(t, p, "a", ta) {
						t.Fatalf("A's handler: %+v", d)
					}
					for _, th := range []cid.Cid{ta, tb} {
						if d := dueW(t, wa, th); d.Stepped {
							t.Fatalf("again: %+v", d)
						}
					}
				})
			})
			fs := rec.of("a")[before:]
			if _, k := factOf(fs, ta); k != 2 {
				t.Fatalf("%d steps of A's thread", k)
			}
			if _, k := factOf(fs, tb); k != 2 {
				t.Fatalf("%d steps of B's thread", k)
			}
			if got := len(rec.emits("a")) - emits; got != 2 {
				t.Fatalf("%d handler facts", got)
			}
			stepInvariant(t, p, "a")
		})
	})
}

// countingChain: the chain service, its one host function's calls counted (kernel.beef's chain.check).
type countingChain struct {
	Chain
	asked atomic.Int32
}

func (c *countingChain) Check(ctx context.Context, v []byte, pending *store.ChainPart) ([]byte, *store.ChainPart, error) {
	c.asked.Add(1)
	return c.Chain.Check(ctx, v, pending)
}

// 2b-2 and P6 (kernel-app stage 4): another writer's write alone does NOT run the call again. Two
// submits of two transactions on one instance, each passed on its own writer at the same state (two
// passes ran kernel.beef); the second written after the first, at once — no rerun, no third check;
// both on the chain.
func TestGuardNoCheckAgain(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		eachStore(t, func(t *testing.T, s store.Engine) {
			var cc *countingChain
			svc, p, _, ch, fund := chainEnv(t, e, s, 2, func(svc *chain.Service) Chain { cc = &countingChain{Chain: svc}; return cc }, Config{})
			bootTxstatus(t, p, s, "ts")
			a, b := ch.Spend(fund, 0, 900, nil), ch.Spend(fund, 1, 900, nil)
			xa, xb := request("/txstatus/submit", chaintest.BEEF(t, a)), request("/txstatus/submit", chaintest.BEEF(t, b))
			below(t, p, "ts", func(wb *Writer) {
				rb := checkW(t, wb, xb)
				below(t, p, "ts", func(wa *Writer) {
					if c := commitW(t, wa, xa, checkW(t, wa, xa)); c.Reruns != 0 {
						t.Fatalf("%+v", c)
					}
				})
				asked := cc.asked.Load()
				if asked != 2 {
					t.Fatalf("the chain asked %d times by two passes", asked)
				}
				c := commitW(t, wb, xb, rb)
				if c.Reruns != 0 || cc.asked.Load() != asked {
					t.Fatalf("reruns %d; the chain asked %d times", c.Reruns, cc.asked.Load())
				}
			})
			if statusOf(t, svc, a) == nil || statusOf(t, svc, b) == nil {
				t.Fatal("not both on the chain")
			}
		})
	})
}

// Kernel-app stage 4 (§4.3 1): an instance runs from its first step alone. Made from its image (one
// write), its set holds the first step's fact keys and the index's format key, nothing else: no
// pointer, no log; one step, tick 1, no parent, method kernel.genesis. A request then round-trips
// (its view pass, its job, its due call) and answers; its admitting step lands at tick 2 after the
// first.
func TestRunsFromFirstStepAlone(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		eachStore(t, func(t *testing.T, s store.Engine) {
			p, _ := newPool(t, e, s, Config{})
			makeInstance(t, p, "a")
			w, err := s.Writer("a")
			if err != nil {
				t.Fatal(err)
			}
			kvs, err := w.Keys(nil, nil, 0, false)
			if err != nil {
				t.Fatal(err)
			}
			format := 0
			for _, kv := range kvs {
				switch {
				case string(kv.Key) == "mformat":
					format++
				case kv.Key[0] == 'v' && len(kv.Key) > 17 && kv.Key[len(kv.Key)-17] == 0:
					if tick, _, err := store.ParseInstanceVersion(kv.Key[len(kv.Key)-16:]); err != nil || tick != 1 {
						t.Fatalf("a fact key of no first step: %q", kv.Key)
					}
				default:
					t.Fatalf("a key that is neither a fact's nor the format's: %q", kv.Key)
				}
			}
			if format != 1 {
				t.Fatalf("%d format keys", format)
			}
			first := tipOn(t, p, "a")
			onView(t, p, "a", func(v store.View) {
				steps := versionsOf(t, v, store.StepFact)
				st := readMap(t, v, steps[0].Record)
				if _, has := st["parent"]; len(steps) != 1 || has || kernelPartOf(t, v, st)["method"] != "kernel.genesis" {
					t.Fatalf("the first step: %d steps, %v", len(steps), st)
				}
			})
			c := commit(t, p, "a", "/ping")
			if a, _ := answerOf(t, p, "a", threadOf(c))["answer"].(map[string]any); a["status"] != int64(200) {
				t.Fatalf("the request's answer: %v", a)
			}
			if tickOf(t, p, "a", threadOf(c)) != 2 || !prevOf(t, p, "a", threadOf(c)).Equals(first) {
				t.Fatal("the request's admitting step is not right after the first step")
			}
			wantOneChain(t, p, "a")
		})
	})
}

// One step at a time (plan-ka-onestep 4; plan-ka-stage5 7.2 New 10): a request is not behind
// another's handler. A's Pool.Enter returns with A's thread due (no answer: its handler has not
// run); B's Pool.Enter then writes B's admitting step while A's handler is still not run (the test
// holds the due calls). The due service's calls (runDue), each a job of its own, then run both
// handlers, A's first (its thread told first); both are answered; each thread has its commit step
// and its handler's step, once.
func TestRequestNotBehindHandler(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		eachStore(t, func(t *testing.T, s store.Engine) {
			p, _ := newPool(t, e, s, Config{})
			makeInstance(t, p, "a")
			if err := runDue(p, "a"); err != nil {
				t.Fatal(err)
			}
			x, y := request("/ping", []byte("A")), request("/ping", []byte("B"))
			ca, err := enter(t, p, "a", x)
			if err != nil || !committed(ca) || !ca.Wrote || ca.Reruns != 0 {
				t.Fatalf("A: %+v %v", ca, err)
			}
			ta := threadOf(ca)
			if a := answerOf(t, p, "a", ta)["answer"]; a != nil {
				t.Fatalf("A answered at its admission: %v", a)
			}
			cb, err := enter(t, p, "a", y)
			if err != nil || !committed(cb) || !cb.Wrote || cb.Reruns != 0 {
				t.Fatalf("B: %+v %v", cb, err)
			}
			tb := threadOf(cb)
			for _, th := range []cid.Cid{ta, tb} {
				if a := answerOf(t, p, "a", th)["answer"]; a != nil {
					t.Fatalf("%s answered before the due service ran: %v", th, a)
				}
			}
			if err := runDue(p, "a"); err != nil {
				t.Fatal(err)
			}
			for _, th := range []cid.Cid{ta, tb} {
				if a, _ := answerOf(t, p, "a", th)["answer"].(map[string]any); a["status"] != int64(200) {
					t.Fatalf("%s: %v", th, a)
				}
				wantOneThread(t, p, "a", th)
			}
			// A's handler step first: its tick before B's.
			if ha, hb := handlerTick(t, p, "a", ta), handlerTick(t, p, "a", tb); ha >= hb {
				t.Fatalf("handler steps at ticks A %d, B %d", ha, hb)
			}
		})
	})
}

// handlerTick: the tick of thread th's second own step (its handler's, after its commit step).
func handlerTick(t testing.TB, p *Pool, h string, th cid.Cid) int64 {
	t.Helper()
	var ticks []int64
	onView(t, p, h, func(v store.View) {
		for _, f := range versionsOf(t, v, ThreadFacts+th.String()) {
			if f.I == 0 {
				ticks = append(ticks, f.Tick)
			}
		}
	})
	if len(ticks) != 2 {
		t.Fatalf("thread %s: %d steps", th, len(ticks))
	}
	return ticks[1]
}

// One step at a time, two writers on one store with no shared queue (below): two /spend are
// admitted; on two writers, B's handler's due call reads next/spent absent, and A's handler's due
// call lands before B's write (next/spent written, 200); B's write is refused because a read it
// holds changed (the step's reads are held at its write) — not by any queue. The host calls again,
// the same arrival and time, on the store as it holds it: B answers 409 {code: ERR_SPENT}, written
// as B's ending step. next/spent written once; each thread's handler step once.
func TestSpendRaceTwoWriters(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		eachStore(t, func(t *testing.T, s store.Engine) {
			ws := &watched{Engine: s}
			p, _ := newPool(t, e, ws, Config{})
			makeInstanceWith(t, p, "a", guardRows)
			if err := runDue(p, "a"); err != nil {
				t.Fatal(err)
			}
			x, y := request("/spend", []byte("x")), request("/spend", []byte("y"))
			cx, err := enter(t, p, "a", x)
			if err != nil || !committed(cx) || !cx.Wrote {
				t.Fatalf("%+v %v", cx, err)
			}
			cy, err := enter(t, p, "a", y)
			if err != nil || !committed(cy) || !cy.Wrote || cy.Reruns != 0 {
				t.Fatalf("%+v %v", cy, err)
			}
			tx, ty := threadOf(cx), threadOf(cy)
			below(t, p, "a", func(wa *Writer) {
				below(t, p, "a", func(wb *Writer) {
					// B's handler step runs on wb and reads next/spent absent; just before its write,
					// A's handler's due call lands on wa (writes next/spent).
					from := ws.count()
					fired := false
					ws.setBefore(func(set string) {
						if set != "a" || fired {
							return
						}
						fired = true
						if d := dueW(t, wa, tx); !d.Stepped || !endedOn(t, p, "a", tx) {
							t.Fatalf("A's handler: %+v", d)
						}
					})
					if d := dueW(t, wb, ty); !d.Stepped || !endedOn(t, p, "a", ty) {
						t.Fatalf("B's handler: %+v", d)
					}
					ws.setBefore(nil)
					// A's write; B's, refused on its read of next/spent; B's again, landed.
					cs := ws.since(from)
					if len(cs) != 3 || cs[0].err != nil || cs[2].err != nil {
						t.Fatalf("%d commits, want 3 (A's, B's refused, B's again): %+v", len(cs), cs)
					}
					refusedOn(t, cs[1].err, "next/spent")
				})
			})
			if a, _ := answerOf(t, p, "a", tx)["answer"].(map[string]any); a["status"] != int64(200) {
				t.Fatalf("x: %v", a)
			}
			ay, _ := answerOf(t, p, "a", ty)["answer"].(map[string]any)
			if ay["status"] != int64(409) || asMap(t, mustDecode(t, ay["body"].([]byte)))["code"] != "ERR_SPENT" {
				t.Fatalf("y: %v", ay)
			}
			spentOnce(t, p, "a")
			wantOneThread(t, p, "a", tx)
			wantOneThread(t, p, "a", ty)
		})
	})
}

package pool

import (
	"context"
	"log/slog"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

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

// One guard (design-agreed-2026-12-05 section 2b-2; plan-one-guard.md G1-G3): what a check read —
// the instance's own keys, noted by the host as another source's are — is its commit's condition,
// as is what the write itself reads (kernel-app stage 3 B.7); the `log` pointer is the slot.
// Different reads do not conflict.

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

// below: fn on a writer of h opened past h's commit queue. Test only: the host runs an instance's
// jobs single file; this is how a test has two writers on one instance.
func below(t testing.TB, p *Pool, h string, fn func(c *call, w *Writer)) {
	t.Helper()
	open := p.openWriter(h)
	if err := p.with(context.Background(), h, true, open, func(c *call) error {
		c.reopen = open
		fn(c, &Writer{c})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// signedReq: a `signed` request arrival from k to the test instance (identity), as a host service
// hands one in (gohost/signed).
func signedReq(t testing.TB, k *ec.PrivateKey, path string, body []byte) map[string]any {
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
	n := clock.Add(1)
	return map[string]any{"request": map[string]any{"kind": "request", "payload": payload, "signature": sig},
		"time": []any{int64(1764547200) + n/1000000, (n % 1000000) * 1000}}
}

func newKey(t testing.TB) *ec.PrivateKey {
	t.Helper()
	k, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// checkW: CHECK of arrival on the writer w; its answer (a READY).
func checkW(t testing.TB, w *Writer, arrival any) kernel.Reply {
	t.Helper()
	r, err := w.Check(arrival)
	readyOf(t, r, err)
	return r
}

// commitW: COMMIT on w; committed, or the test fails.
func commitW(t testing.TB, w *Writer, arrival any, r kernel.Reply) Committed {
	t.Helper()
	c, err := w.Commit(arrival, r)
	if err != nil || committed(c) == nil {
		t.Fatalf("%+v %v", c, err)
	}
	return c
}

// landW: commitW, then its handler's step — the thread's due call on the same writer, as the host's
// due service makes it (a job of its own; here, below the queue, the test makes it).
func landW(t testing.TB, c *call, w *Writer, arrival any, r kernel.Reply) Committed {
	t.Helper()
	out := commitW(t, w, arrival, r)
	if d := dueW(t, c, threadOf(out)); d["stepped"] != true {
		t.Fatalf("the handler's due call: %v", d)
	}
	return out
}

// refusedOf: the {refused} of an answer, or nil.
func refusedOf(c Committed) map[string]any {
	v, err := c.Reply.Value()
	if err != nil {
		return nil
	}
	m, _ := v.(map[string]any)
	x, _ := m["refused"].(map[string]any)
	return x
}

// admittedOf: the admitting step of thread th (its first settled step: the row of its first
// `kernel/thread/<th>` fact), read on a view of h — its CID, its record and its tick.
func admittedOf(t testing.TB, p *Pool, h string, th cid.Cid) (cid.Cid, map[string]any, int64) {
	t.Helper()
	var id cid.Cid
	var rec map[string]any
	var tick int64
	if err := p.View(context.Background(), h, func(c *Call) error {
		rows := ok(t)(c.Op("events", map[string]any{"name": ThreadFacts + th.String(), "limit": 1})).([]any)
		r := asMap(t, rows[0])
		id, rec, tick = r["id"].(cid.Cid), asMap(t, r["record"]), asMap(t, r["version"])["tick"].(int64)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return id, rec, tick
}

// prevOf: the parent of thread th's admitting step (the newest step when it landed).
func prevOf(t testing.TB, p *Pool, h string, th cid.Cid) cid.Cid {
	t.Helper()
	_, rec, _ := admittedOf(t, p, h, th)
	return rec["parent"].(cid.Cid)
}

// tickOf: the tick of thread th's admitting step.
func tickOf(t testing.TB, p *Pool, h string, th cid.Cid) int64 {
	t.Helper()
	_, _, tick := admittedOf(t, p, h, th)
	return tick
}

// tipOn: the newest settled step, on a view of h.
func tipOn(t testing.TB, p *Pool, h string) cid.Cid {
	t.Helper()
	var out cid.Cid
	if err := p.View(context.Background(), h, func(c *Call) error {
		rows := ok(t)(c.Op("events", map[string]any{"name": "kernel/step", "latest": true})).([]any)
		out = asMap(t, rows[0])["id"].(cid.Cid)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

// wantOneChain: h's settled steps form one chain (kernel-app stage 4: the store settles tick and
// parent): ticks 1, 2, … with no gap, the first with no parent, each other's parent the step one
// tick below.
func wantOneChain(t testing.TB, p *Pool, h string) {
	t.Helper()
	if err := p.View(context.Background(), h, func(c *Call) error {
		var prev any
		for i, x := range ok(t)(c.Op("events", map[string]any{"name": "kernel/step"})).([]any) {
			r := asMap(t, x)
			if tick := asMap(t, r["version"])["tick"].(int64); tick != int64(i+1) {
				t.Fatalf("step %d at tick %d", i, tick)
			}
			if parent := asMap(t, r["record"])["parent"]; !reflect.DeepEqual(parent, prev) {
				t.Fatalf("the step at tick %d: parent %v, want %v", i+1, parent, prev)
			}
			prev = r["id"]
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// threadOf: the thread a committed request opened.
func threadOf(c Committed) cid.Cid { return committed(c)["thread"].(cid.Cid) }

// dueW: the `due` op for th on a writer below the pool (kernel-app stage 3: the due service's call,
// made on that writer); the kernel's answer.
func dueW(t testing.TB, c *call, th cid.Cid) map[string]any {
	t.Helper()
	r, err := c.frame(false, func() (kernel.Reply, error) {
		return c.k.Op("due", map[string]any{"thread": th, "time": Stamp(time.Now())})
	})
	if err != nil || r.Error != "" {
		t.Fatalf("%v %q", err, r.Error)
	}
	v, err := r.Value()
	if err != nil {
		t.Fatal(err)
	}
	return v.(map[string]any)
}

// commitSigned: the front's flow for a signed request: CHECK on a view, COMMIT in a job, then the
// due service's calls (runDue), each its own job; the COMMIT's outcome.
func commitSigned(t testing.TB, p *Pool, h string, arrival any) Committed {
	t.Helper()
	c, err := commitOn(t, p, h, arrival, checkOn(t, p, h, arrival))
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
	if c := commitSigned(t, p, h, signedReq(t, root, "/claim", nil)); committed(c) == nil {
		t.Fatalf("the claim: %+v", c)
	}
	return root
}

// 2b-2: "two requests that read different facts never conflict". Two signed requests from two
// keys, checked at one tip (each reads its own replay key), committed one after the other: both
// written, ZERO reruns, nothing placed again.
func TestGuardDifferentFactsNoRerun(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		eachStore(t, func(t *testing.T, s store.Engine) {
			p, _ := newPool(t, e, s, Config{})
			claimed(t, p, "a")
			x, y := signedReq(t, newKey(t), "/user", []byte("x")), signedReq(t, newKey(t), "/user", []byte("y"))
			rx, ry := checkOn(t, p, "a", x), checkOn(t, p, "a", y)
			if len(rx.Reads) == 0 {
				t.Fatal("the check's own reads were not noted")
			}
			for _, a := range []struct {
				arr any
				r   kernel.Reply
			}{{x, rx}, {y, ry}} {
				c, err := commitOn(t, p, "a", a.arr, a.r)
				if err != nil || committed(c) == nil || c.Reruns != 0 {
					t.Fatalf("%+v %v", c, err)
				}
			}
		})
	})
}

// 2b-2, one step at a time: two /spend checked together (the row check `unspent` reads next/spent:
// absent for both) are both admitted — the first's handler has not run when the second commits, so
// nothing the second's CHECK read changed (no rerun; the check is an early refusal that promises
// nothing). The handlers decide: one writes next/spent and answers 200, the other reads it and
// answers 409 ERR_SPENT, writing nothing; next/spent is written once. Which is which: the due calls
// run in the order told (runDue), x's COMMIT saved first, so x's handler runs first — this test fixes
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
			if err != nil || committed(cx) == nil || cx.Reruns != 0 {
				t.Fatalf("%+v %v", cx, err)
			}
			cy, err := commitOn(t, p, "a", y, ry)
			if err != nil || committed(cy) == nil || cy.Reruns != 0 {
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
	if err := p.View(context.Background(), h, func(c *Call) error {
		if rows, _ := ok(t)(c.Op("events", map[string]any{"name": "kernel/head/next/spent"})).([]any); len(rows) != 1 {
			t.Fatalf("next/spent written %d times", len(rows))
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// 2b-2: a role removed between a check and its commit: the grants key the check read changed; the
// rerun refuses (403); nothing written.
func TestGuardRoleRemoved(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		p, _ := newPool(t, e, mem.New(), Config{})
		root := claimed(t, p, "a")
		admin := newKey(t)
		grant := func(op string) {
			body := dagcbor.MustEncode(map[string]any{"op": op, "role": "next.admin", "principal": admin.PubKey().Compressed()})
			if c := commitSigned(t, p, "a", signedReq(t, root, "/kernel/grant", body)); committed(c) == nil {
				t.Fatalf("grant %s: %+v", op, c)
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
			t.Fatalf("%+v", c)
		}
		if logLen(t, p, "a") != n {
			t.Fatal("written")
		}
	})
}

// 2b-2 and P7: a route changed between a check and its commit (a statement under `kernel/route/`,
// the range the check read once, came in): removed — the rerun finds no row (404); changed in place to role root —
// the rerun's gate refuses (403). Nothing written.
func TestGuardRouteChanged(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		p, _ := newPool(t, e, mem.New(), Config{})
		root := claimed(t, p, "a")
		route := func(op string, row map[string]any) {
			body := dagcbor.MustEncode(map[string]any{"op": op, "row": row})
			if c := commitSigned(t, p, "a", signedReq(t, root, "/kernel/route", body)); committed(c) == nil {
				t.Fatalf("route %s: %+v", op, c)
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
				t.Fatalf("%s: %+v", tc.path, c)
			}
			if logLen(t, p, "a") != n {
				t.Fatalf("%s: written", tc.path)
			}
		}
	})
}

// 2b-2: what a check read of the route table is the whole table — a change to ANY row between a
// check and its commit fails it (one rerun; the rerun passes and commits); a route command that changes
// nothing (the same row added again) changes nothing a check read: no rerun.
func TestGuardAnyRouteChange(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		p, _ := newPool(t, e, mem.New(), Config{})
		root := claimed(t, p, "a")
		route := func(op string, row map[string]any) {
			body := dagcbor.MustEncode(map[string]any{"op": op, "row": row})
			if c := commitSigned(t, p, "a", signedReq(t, root, "/kernel/route", body)); committed(c) == nil {
				t.Fatalf("route %s: %+v", op, c)
			}
		}
		elsewhere := map[string]any{"kind": "request", "path": "/elsewhere", "role": "user", "handler": "next.main.handle"}
		arr := signedReq(t, newKey(t), "/user", nil)
		r := checkOn(t, p, "a", arr)
		route("add", elsewhere)
		c, err := commitOn(t, p, "a", arr, r)
		if err != nil || c.Reruns != 1 || committed(c) == nil {
			t.Fatalf("another row added: %+v %v", c, err)
		}
		arr = signedReq(t, newKey(t), "/user", nil)
		r = checkOn(t, p, "a", arr)
		route("add", elsewhere)
		c, err = commitOn(t, p, "a", arr, r)
		if err != nil || c.Reruns != 0 || committed(c) == nil {
			t.Fatalf("a route command that changes nothing: %+v %v", c, err)
		}
	})
}

// 2b-2 ("the installed programs, heads"): a check that resolved an app's function read the app's
// install. The app reinstalled (root's `head` moving `next/app` to another record) between the check
// and its commit: one rerun, which passes and commits. The install set again to the record it names
// changes nothing a check read: no rerun.
func TestGuardAppReinstalled(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		p, _ := newPool(t, e, mem.New(), Config{})
		ps := makeInstanceWith(t, p, "a", guardRows)
		root := newKey(t)
		if c := commitSigned(t, p, "a", signedReq(t, root, "/claim", nil)); committed(c) == nil {
			t.Fatalf("the claim: %+v", c)
		}
		var v2 cid.Cid
		if err := p.Job(context.Background(), "a", func(w *Writer) error {
			v2 = ok(t)(w.Op("put", map[string]any{"kind": "app", "name": "next", "programs": map[string]any{"main": ps.next}, "description": "v2"})).(cid.Cid)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		install := func() {
			body := dagcbor.MustEncode(map[string]any{"name": "next/app", "tree": v2})
			if c := commitSigned(t, p, "a", signedReq(t, root, "/kernel/head", body)); committed(c) == nil {
				t.Fatalf("head: %+v", c)
			}
		}
		arr := request("/c", []byte("reinstalled"))
		r := checkOn(t, p, "a", arr)
		install()
		c, err := commitOn(t, p, "a", arr, r)
		if err != nil || c.Reruns != 1 || committed(c) == nil {
			t.Fatalf("reinstalled: %+v %v", c, err)
		}
		arr = request("/c", []byte("set again"))
		r = checkOn(t, p, "a", arr)
		install()
		c, err = commitOn(t, p, "a", arr, r)
		if err != nil || c.Reruns != 0 || committed(c) == nil {
			t.Fatalf("set again: %+v %v", c, err)
		}
	})
}

// 2b-2 and P5: two identical signed requests racing (both checked before either is written): one
// admitted; the other is refused at its COMMIT by the log's own duplicate check (409
// "duplicate-envelope"), which runs before the store reads the conditions again; nothing written.
// Checked again, the kernel's ERR_REPLAYED.
func TestGuardIdenticalSignedRacing(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		eachStore(t, func(t *testing.T, s store.Engine) {
			p, _ := newPool(t, e, s, Config{})
			claimed(t, p, "a")
			arr := signedReq(t, newKey(t), "/user", []byte("once"))
			r1, r2 := checkOn(t, p, "a", arr), checkOn(t, p, "a", arr)
			if c, err := commitOn(t, p, "a", arr, r1); err != nil || committed(c) == nil {
				t.Fatalf("%+v %v", c, err)
			}
			n := logLen(t, p, "a")
			c, err := commitOn(t, p, "a", arr, r2)
			if err != nil {
				t.Fatal(err)
			}
			ref := refusedOf(c)
			if ref == nil || ref["status"] != int64(409) || ref["code"] != "duplicate-envelope" || c.Reruns != 0 {
				t.Fatalf("%+v %v", c, ref)
			}
			if logLen(t, p, "a") != n {
				t.Fatal("the duplicate was written")
			}
			var again kernel.Reply
			if err := p.View(context.Background(), "a", func(v *Call) (err error) { again, err = v.Check(arr); return err }); err != nil {
				t.Fatal(err)
			}
			if ref := asMap(t, asMap(t, ok(t)(again, nil))["refused"]); ref["code"] != "ERR_REPLAYED" {
				t.Fatalf("%v", ref)
			}
		})
	})
}

// 2b-2, one step at a time: a second claim that arrives after the first claim's step landed (root
// granted, the claim row removed) is refused at CHECK — the row is gone (404 ERR_NOT_FOUND) — and
// nothing is written. (Two claims admitted before either step runs: the claim step decides,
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
			var r kernel.Reply
			if err := p.View(context.Background(), "a", func(c *Call) (err error) {
				r, err = c.Check(signedReq(t, newKey(t), "/claim", nil))
				return err
			}); err != nil {
				t.Fatal(err)
			}
			v, err := r.Value()
			ref, _ := asMap(t, v)["refused"].(map[string]any)
			if err != nil || ref == nil || ref["status"] != int64(404) || ref["code"] != "ERR_NOT_FOUND" {
				t.Fatalf("the second claim's CHECK: %v %v", v, err)
			}
			if logLen(t, p, "a") != n {
				t.Fatal("the second claim was written")
			}
		})
	})
}

// 2b-2 and G2/G3 (kernel-app stage 4): two writers on one instance (below the pool's queue), each
// checking its request on itself at the same state: both land at once, no rerun (they read nothing
// of each other: there is no slot), each handler ran once by its due call on its writer (step lines: three commits, three times a
// plain commit's; one emit each), the admitting steps in commit order (the first's parent the
// newest step before it), every arrival processed in both writers (each reads the store as it
// holds it) and on a view; the first writer then goes on past the second.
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
			below(t, p, "a", func(kca *call, a *Writer) {
				below(t, p, "a", func(kcb *call, b *Writer) {
					xa, xb := request("/ping", []byte("a")), request("/ping", []byte("b"))
					ra, rb := checkW(t, a, xa), checkW(t, b, xb)
					ca := landW(t, kca, a, xa, ra)
					cb := landW(t, kcb, b, xb, rb)
					if ca.Reruns != 0 || cb.Reruns != 0 {
						t.Fatalf("reruns %d/%d", ca.Reruns, cb.Reruns)
					}
					ea, eb = threadOf(ca), threadOf(cb)
					// each writer reads the store as it holds it (no pointer of its own): both see both
					if processedOf(t, a) != n+2 || processedOf(t, b) != n+2 {
						t.Fatalf("processed %d, %d", processedOf(t, a), processedOf(t, b))
					}
					x3 := request("/ping", []byte("a3"))
					c3 := landW(t, kca, a, x3, checkW(t, a, x3))
					if c3.Reruns != 0 {
						t.Fatalf("%+v", c3)
					}
					e3 = threadOf(c3)
					if processedOf(t, a) != n+3 {
						t.Fatalf("processed %d", processedOf(t, a))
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

// 2b-2 (kernel-app stage 4): a writer stale across several foreign commits: its COMMIT lands at
// once, after the last (its admitting step's parent the newest step), its handler run once, no
// check again.
func TestGuardStaleWriter(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		eachStore(t, func(t *testing.T, s store.Engine) {
			p, rec := newPool(t, e, s, Config{})
			makeInstance(t, p, "a")
			below(t, p, "a", func(kc *call, w *Writer) {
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
				if d := dueW(t, kc, threadOf(c)); d["stepped"] != true { // its handler: its due call
					t.Fatalf("%v", d)
				}
				if len(rec.emits("a")) != emits+1 || processed(t, p, "a") != n+1 {
					t.Fatalf("%d emits, processed %d", len(rec.emits("a"))-emits, processed(t, p, "a"))
				}
			})
		})
	})
}

// G3: two due calls for one entry's thread (committed, its handler not yet run; the due service's
// calls): both writers open
// at the same position; the first's due call processes it (one write, one emit); the second finds
// nothing due (its write reads the thread's newest step, the first's: plan-ka-stage3 B.7 — had it
// read before the first landed, that read changed and its write is refused): nothing written
// (the store's keys unchanged), no fact reported; it took in the new position and goes on (its next
// commit lands after the newest step).
func TestGuardTwoProcessors(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		eachStore(t, func(t *testing.T, s store.Engine) {
			f := &faulty{Engine: s}
			p, rec := newPool(t, e, f, Config{})
			makeInstance(t, p, "a")
			// The COMMIT alone: the thread is due.
			var th cid.Cid
			below(t, p, "a", func(c *call, w *Writer) {
				ready, err := readyIn(checkW(t, w, request("/ping", nil)))
				if err != nil {
					t.Fatal(err)
				}
				r, err := c.frame(false, func() (kernel.Reply, error) { return c.k.Commit(ready) })
				if err != nil || r.Error != "" {
					t.Fatalf("%v %q", err, r.Error)
				}
				th = threadOf(Committed{Reply: r})
			})
			n := logLen(t, p, "a")
			emits := len(rec.emits("a"))
			var saves atomic.Int32
			start := func(c *call) { dueW(t, c, th) }
			below(t, p, "a", func(cb *call, _ *Writer) {
				below(t, p, "a", func(cc *call, wc *Writer) {
					start(cb)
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
					start(cc)
					f.set(nil, nil)
					if saves.Load() > 1 || dump(t, s, "a") != keys {
						t.Fatalf("the second processor: %d saves, keys changed %v", saves.Load(), dump(t, s, "a") != keys)
					}
					if len(rec.emits("a")) != emits+1 {
						t.Fatal("the second processor saved a fact")
					}
					if got := processedOf(t, wc); got != n {
						t.Fatalf("processed %d", got)
					}
					tip := tipOn(t, p, "a")
					x := request("/c", nil)
					c := landW(t, cc, wc, x, checkW(t, wc, x))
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
// Two writers at one position: A's COMMIT lands (its handler not run); B's COMMIT, on the other
// writer, lands at once (no rerun) and B's handler's due call on B's writer runs it; then A's
// handler's due call on A's writer runs A's handler (B's steps changed nothing it read; its step
// takes the next tick). Each thread: its commit step and its handler's, once;
// each handler's fact stated once; a due call again for either writes nothing.
func TestInterleavedHandlersOnce(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		eachStore(t, func(t *testing.T, s store.Engine) {
			p, rec := newPool(t, e, s, Config{})
			makeInstance(t, p, "a")
			emits, before := len(rec.emits("a")), len(rec.of("a"))
			var ta, tb cid.Cid
			below(t, p, "a", func(ca *call, wa *Writer) {
				below(t, p, "a", func(cbk *call, wb *Writer) {
					xa, xb := request("/ping", []byte("A")), request("/ping", []byte("B"))
					ra, rb := checkW(t, wa, xa), checkW(t, wb, xb)
					ready, err := readyIn(ra)
					if err != nil {
						t.Fatal(err)
					}
					r, err := ca.frame(false, func() (kernel.Reply, error) { return ca.k.Commit(ready) })
					if err != nil || r.Error != "" {
						t.Fatalf("%v %q", err, r.Error)
					}
					ta = threadOf(Committed{Reply: r})
					cb := landW(t, cbk, wb, xb, rb)
					if cb.Reruns != 0 {
						t.Fatalf("%+v", cb)
					}
					tb = threadOf(cb)
					if d := dueW(t, ca, ta); d["stepped"] != true || d["state"] != "finished" {
						t.Fatalf("A's handler: %v", d)
					}
					for _, th := range []cid.Cid{ta, tb} {
						if d := dueW(t, ca, th); d["stepped"] != false {
							t.Fatalf("again: %v", d)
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

// 2b-2 and P6 (kernel-app stage 4): another writer's COMMIT alone does NOT run the check again. Two
// submits of two transactions on one instance, each checked on its own writer at the same state (two
// checks ran kernel.beef); the second written after the first, at once — no rerun, no third check;
// both on the chain.
func TestGuardNoCheckAgain(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		eachStore(t, func(t *testing.T, s store.Engine) {
			var cc *countingChain
			svc, p, _, ch, fund := chainEnv(t, e, s, 2, func(svc *chain.Service) Chain { cc = &countingChain{Chain: svc}; return cc }, Config{})
			bootTxstatus(t, p, s, "ts")
			a, b := ch.Spend(fund, 0, 900, nil), ch.Spend(fund, 1, 900, nil)
			xa, xb := request("/txstatus/submit", chaintest.BEEF(t, a)), request("/txstatus/submit", chaintest.BEEF(t, b))
			below(t, p, "ts", func(_ *call, wb *Writer) {
				rb := checkW(t, wb, xb)
				below(t, p, "ts", func(_ *call, wa *Writer) {
					if c := commitW(t, wa, xa, checkW(t, wa, xa)); c.Reruns != 0 {
						t.Fatalf("%+v", c)
					}
				})
				asked := cc.asked.Load()
				if asked != 2 {
					t.Fatalf("the chain asked %d times by two checks", asked)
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
// (CHECK, COMMIT, its due call) and answers; its admitting step lands at tick 2 after the first.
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
			if err := p.View(context.Background(), "a", func(c *Call) error {
				rows := ok(t)(c.Op("events", map[string]any{"name": "kernel/step"})).([]any)
				st := asMap(t, asMap(t, rows[0])["record"])
				if _, has := st["parent"]; len(rows) != 1 || has || asMap(t, ok(t)(c.Op("get", st["kernel"])))["method"] != "kernel.genesis" {
					t.Fatalf("the first step: %d steps, %v", len(rows), st)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			c := commit(t, p, "a", "/ping")
			if err := p.View(context.Background(), "a", func(v *Call) error {
				a, _ := asMap(t, ok(t)(v.Op("answer", threadOf(c))))["answer"].(map[string]any)
				if a["status"] != int64(200) {
					t.Fatalf("the request's answer: %v", a)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if tickOf(t, p, "a", threadOf(c)) != 2 || !prevOf(t, p, "a", threadOf(c)).Equals(first) {
				t.Fatal("the request's admitting step is not right after the first step")
			}
			wantOneChain(t, p, "a")
		})
	})
}

// One step at a time (plan-ka-onestep 4): a request is not behind another's handler. A's COMMIT job
// returns with A's thread due (no answer: its handler has not run); B's COMMIT job then lands while
// A's handler is still not run. The due service's calls (runDue), each a job of its own, run both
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
			ca, err := commitOn(t, p, "a", x, checkOn(t, p, "a", x))
			if err != nil || committed(ca) == nil || ca.Reruns != 0 {
				t.Fatalf("A: %+v %v", ca, err)
			}
			ta := threadOf(ca)
			if a := answerOf(t, p, "a", ta)["answer"]; a != nil {
				t.Fatalf("A answered at its COMMIT: %v", a)
			}
			cb, err := commitOn(t, p, "a", y, checkOn(t, p, "a", y))
			if err != nil || committed(cb) == nil || cb.Reruns != 0 {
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
	if err := p.View(context.Background(), h, func(c *Call) error {
		for _, x := range ok(t)(c.Op("events", map[string]any{"name": ThreadFacts + th.String()})).([]any) {
			v := asMap(t, asMap(t, x)["version"])
			if v["i"] == int64(0) {
				ticks = append(ticks, v["tick"].(int64))
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(ticks) != 2 {
		t.Fatalf("thread %s: %d steps", th, len(ticks))
	}
	return ticks[1]
}

// One step at a time, two writers on one store with no shared queue (below): two /spend are
// admitted; on two writers opened at the same position, B's handler's due call reads next/spent
// absent, and A's handler's due call lands before B's write (next/spent written, 200); B's write is
// refused because a read it holds changed (the due batch opens before the step runs: the step's reads are held at its
// write) — not by any queue. The kernel runs that one call again on the store as it holds it: B
// answers 409 {code: ERR_SPENT}. next/spent written once; each thread's handler step once.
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
			cx, err := commitOn(t, p, "a", x, checkOn(t, p, "a", x))
			if err != nil || committed(cx) == nil {
				t.Fatalf("%+v %v", cx, err)
			}
			cy, err := commitOn(t, p, "a", y, checkOn(t, p, "a", y))
			if err != nil || committed(cy) == nil || cy.Reruns != 0 {
				t.Fatalf("%+v %v", cy, err)
			}
			tx, ty := threadOf(cx), threadOf(cy)
			below(t, p, "a", func(ca *call, _ *Writer) {
				below(t, p, "a", func(cb *call, _ *Writer) {
					// B's handler step runs on cb and reads next/spent absent; just before its write,
					// A's handler's due call lands on ca (writes next/spent).
					from := ws.count()
					fired := false
					ws.setBefore(func(set string) {
						if set != "a" || fired {
							return
						}
						fired = true
						if d := dueW(t, ca, tx); d["stepped"] != true || d["state"] != "finished" {
							t.Fatalf("A's handler: %v", d)
						}
					})
					if d := dueW(t, cb, ty); d["stepped"] != true || d["state"] != "finished" {
						t.Fatalf("B's handler: %v", d)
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

package slice

import (
	"bytes"
	"context"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/transaction"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/engine/enginetest"
)

// async: the submission sent on its own goroutine; its answer on the channel.
func (e *env) async(h string, beef []byte) <-chan reply {
	ch := make(chan reply, 1)
	go func() {
		r, err := e.do(context.Background(), "POST", "/@"+h+"/overlay/submit", "application/octet-stream", beef)
		if err != nil {
			r = reply{status: -1, body: []byte(err.Error())}
		}
		ch <- r
	}()
	return ch
}

// syncedOf: /overlay/synced's verdict for the BEEF's subject.
func (e *env) syncedOf(h string, beef []byte) string {
	e.t.Helper()
	r := e.post("/@"+h+"/overlay/synced", beef)
	m, err := dagcbor.Map(r.body)
	if r.status != 200 || err != nil {
		e.t.Fatalf("/overlay/synced: %s", r)
	}
	v, _ := m["verdict"].(string)
	return v
}

// changedTxids: the txids of every change of the node's events for h's watcher.
func (e *env) changedTxids(h string) []string {
	var out []string
	for _, r := range e.nodeEvents(h) {
		for _, c := range r.record["changes"].([]any) {
			out = append(out, c.(map[string]any)["txid"].(string))
		}
	}
	return out
}

func index(xs []string, x string) int {
	for i, y := range xs {
		if y == x {
			return i
		}
	}
	return -1
}

// C3: a parent and its child (tm_chain_demo) in every order (a)-(e), repeated with random delays.
func TestOrders(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		e := newEnv(t, b, opts{wait: 5 * time.Minute})
		e.overlays("ov1", "ov2")
		rng := seeded(t)
		o := e.outputs()
		// The delay unit: the median of three submissions on this machine (so 0-2u overlaps or not).
		var ds []time.Duration
		for i := 0; i < 3; i++ {
			f, v := o.take()
			r := e.submit("ov2", e.beef(e.token(f, v)))
			if r.status != 200 {
				t.Fatalf("warm-up: %s", r)
			}
			ds = append(ds, r.got.Sub(r.sent))
		}
		sort.Slice(ds, func(i, j int) bool { return ds[i] < ds[j] })
		u := ds[1]
		delay := func() { time.Sleep(time.Duration(rng.Int63n(int64(2*u) + 1))) }
		t.Logf("delay unit %v", u)

		root := func() (*transaction.Transaction, *transaction.Transaction) {
			f, v := o.take()
			p := e.token(f, v)
			return p, e.child(p)
		}
		parentSteak := func(r reply) {
			t.Helper()
			s := steakOf(t, r)
			if !s.admits("tm_demo", 0) || !s.admits("tm_chain_demo", 0) {
				t.Fatalf("the parent's STEAK: %s", r)
			}
		}
		childSteak := func(r reply) {
			t.Helper()
			s := steakOf(t, r)
			if !s.admits("tm_chain_demo", 0) || len(s["tm_chain_demo"].CoinsToRetain) != 1 || s["tm_chain_demo"].CoinsToRetain[0] != 0 || len(s["tm_demo"].OutputsToAdmit) != 0 {
				t.Fatalf("the child's STEAK: %s", r)
			}
		}
		inOrder := func(h string, p, c *transaction.Transaction) {
			t.Helper()
			vp, pp := e.verdict(h, p)
			vc, pc := e.verdict(h, c)
			if vp != "admitted" || vc != "admitted" || !less(pp, pc) {
				t.Fatalf("%s: parent %q at %v, child %q at %v", h, vp, pp, vc, pc)
			}
			ids := e.changedTxids(h)
			if ip, ic := index(ids, hexID(p)), index(ids, hexID(c)); ip < 0 || ic < 0 || ip > ic {
				t.Fatalf("%s: the node told the child before the parent (%d, %d)", h, ip, ic)
			}
		}
		count := map[string]int{}
		reps := pick(5, 100)
		for rep := 0; rep < reps; rep++ {
			// (a) parent then child, the child sent after a random delay without waiting.
			{
				p, c := root()
				ev0 := len(e.nodeEvents("ov1"))
				chP := e.async("ov1", e.beef(p))
				delay()
				rc := e.submit("ov1", e.beef(c))
				rp := <-chP
				parentSteak(rp)
				childSteak(rc)
				e.settle("ov1", time.Minute)
				inOrder("ov1", p, c)
				switch len(e.nodeEvents("ov1")) - ev0 {
				case 1:
					count["a: the child's registration carried the parent"]++
				case 2:
					count["a: parent, then child"]++
				default:
					t.Fatalf("(a): %d events", len(e.nodeEvents("ov1"))-ev0)
				}
			}
			// (b) the child whose BEEF carries the parent, neither known: one event, one callback.
			{
				p, c := root()
				ev0, n0 := len(e.nodeEvents("ov1")), e.tipN("ov1")
				twice := rep%2 == 1
				var ch2 <-chan reply
				if twice {
					ch2 = e.async("ov1", e.beef(c))
				}
				rc := e.submit("ov1", e.beef(c))
				childSteak(rc)
				if twice {
					if r2 := <-ch2; r2.status != 200 || !bytes.Equal(r2.body, rc.body) {
						t.Fatalf("(b) twice: %s / %s", rc, r2)
					}
				}
				e.settle("ov1", time.Minute)
				if len(e.nodeEvents("ov1")) != ev0+1 || e.tipN("ov1") != n0+1 {
					t.Fatalf("(b): %d events, %d entries, want 1 and 1", len(e.nodeEvents("ov1"))-ev0, e.tipN("ov1")-n0)
				}
				parentSteak(e.post("/@ov1/overlay/submitted", e.beef(p)))
				inOrder("ov1", p, c)
			}
			// (c) the child alone, its parent unknown to the node: refused, nothing recorded.
			{
				p, c := root()
				nN, nO, bc := e.tipN(node), e.tipN("ov1"), e.rec.count()
				h := errorOf(t, e.submit("ov1", e.alone(c)), 400, "ERR_BEEF")
				if !strings.Contains(h.Description, "MissingInput") {
					t.Fatalf("(c): %s", h.Description)
				}
				if e.tipN(node) != nN || e.tipN("ov1") != nO || e.rec.count() != bc {
					t.Fatal("(c): a refused child left something")
				}
				if r := e.post("/@ov1/overlay/submitted", e.alone(c)); r.status != 404 {
					t.Fatalf("(c) submitted: %s", r)
				}
				// The race: the child alone sent while the parent's registration is in flight. The
				// node's check refuses it (400, nothing recorded) if the parent is not held yet; else it
				// is recorded after the parent, so ov1 hears the parent first and admits both.
				chP := e.async("ov1", e.beef(p))
				delay()
				rc := e.submit("ov1", e.alone(c))
				parentSteak(<-chP)
				if rc.status == 400 {
					errorOf(t, rc, 400, "ERR_BEEF")
					count["c: the child reached the node before its parent"]++
					rc = e.submit("ov1", e.alone(c))
				} else {
					count["c: the child after its parent"]++
				}
				childSteak(rc)
				e.settle("ov1", time.Minute)
				inOrder("ov1", p, c)
			}
			// (d) the parent through ov2, the child (carrying it) through ov1.
			{
				p, c := root()
				chP := e.async("ov2", e.beef(p))
				delay()
				rc := e.submit("ov1", e.beef(c))
				parentSteak(<-chP)
				childSteak(rc)
				e.settle("ov1", time.Minute)
				e.settle("ov2", time.Minute)
				inOrder("ov1", p, c)
				if v, _ := e.verdict("ov2", p); v != "admitted" {
					t.Fatalf("(d) ov2: %q", v)
				}
				if index(e.changedTxids("ov2"), hexID(c)) >= 0 {
					t.Fatal("(d): ov2 heard the child it never registered")
				}
			}
			// (e) a child whose topic-level parent ov1 has not admitted: undecided, then released.
			{
				p, c := root()
				parentSteak(e.submit("ov2", e.beef(p)))
				rc := e.submit("ov1", e.alone(c))
				if s := steakOf(t, rc); !s.empty() {
					t.Fatalf("(e) undecided: %s", rc)
				}
				if v, _ := e.verdict("ov1", c); v != "undecided" {
					t.Fatalf("(e): verdict %q", v)
				}
				if v := e.syncedOf("ov1", e.alone(c)); v != "undecided" {
					t.Fatalf("(e): synced %q", v)
				}
				delay()
				parentSteak(e.submit("ov1", e.beef(p)))
				eventually(t, time.Minute, "(e): the child released", func() bool { v, _ := e.verdict("ov1", c); return v == "admitted" })
				if v := e.syncedOf("ov1", e.alone(c)); v != "admitted" {
					t.Fatalf("(e): synced %q", v)
				}
				childSteak(e.post("/@ov1/overlay/submitted", e.alone(c)))
				ids := e.changedTxids("ov1")
				nP, nC := 0, 0
				for _, x := range ids {
					if x == hexID(p) {
						nP++
					}
					if x == hexID(c) {
						nC++
					}
				}
				if nP != 1 || nC != 1 {
					t.Fatalf("(e): ov1 heard the parent %d and the child %d times", nP, nC)
				}
			}
		}
		t.Logf("orders seen: %v", count)
		// Logged, not required: with the parent sent first, the node recorded the parent first in
		// every one of 200 full repetitions (the child's check verifies two transactions).
		e.exactly("ov1")
		e.exactly("ov2")
		e.quiet()
	})
}

// C3 (c), made deterministic (the defect WP-O3 fixed, wp/E1-build.md): the child alone sent while
// its parent's callback is still pending at ov1 (ov1's commit turn held). The gate passes it (the
// overlay has not heard the parent: undecided, not refused); the node records it after the parent;
// while ov1 has not heard them the host answers 202 after its answer wait (H8); once the turn is
// free ov1 hears the parent first, then the child, and a resend is answered from the overlay.
func TestChildWhileParentPending(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		e := newEnv(t, b, opts{wait: 5 * time.Minute, answer: 2 * time.Second})
		e.overlays("ov1")
		f := e.fund(4)
		p := e.token(f, 0)
		c := e.child(p)
		ho := e.hold("ov1")
		nO := e.tipN("ov1")
		chP := e.async("ov1", e.beef(p))
		eventually(t, time.Minute, "the parent recorded at the node", func() bool { return e.fact(node, "chain/tx/"+hexID(p)) != nil })
		rc := e.submit("ov1", e.alone(c))
		if rc.status != 202 || !has(rc.body, "ov1 has not heard it yet") {
			t.Fatalf("the child alone while its parent's callback is pending: %s", rc)
		}
		if e.fact(node, "chain/tx/"+hexID(c)) == nil {
			t.Fatal("the child was not recorded at the node")
		}
		if r := <-chP; r.status != 202 {
			t.Fatalf("the parent while the turn is held: %s", r)
		}
		if e.tipN("ov1") != nO {
			t.Fatal("ov1 committed while its turn was held")
		}
		ho.release()
		e.settle("ov1", time.Minute)
		s := steakOf(t, e.submit("ov1", e.beef(p))) // ERR_KNOWN at the node → answered from the overlay
		if !s.admits("tm_chain_demo", 0) {
			t.Fatalf("the parent: %v", s)
		}
		s = steakOf(t, e.submit("ov1", e.alone(c)))
		if !s.admits("tm_chain_demo", 0) {
			t.Fatalf("the child: %v", s)
		}
		vp, pp := e.verdict("ov1", p)
		vc, pc := e.verdict("ov1", c)
		if vp != "admitted" || vc != "admitted" || !less(pp, pc) {
			t.Fatalf("parent %q at %v, child %q at %v", vp, pp, vc, pc)
		}
		if ids := e.changedTxids("ov1"); index(ids, hexID(p)) > index(ids, hexID(c)) {
			t.Fatal("ov1 heard the child before the parent")
		}
		e.exactly("ov1")
		e.quiet()
	})
}

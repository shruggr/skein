package slice

import (
	"bytes"
	"context"
	"sort"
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
		unknown := func(r reply, p *transaction.Transaction) {
			t.Helper()
			if h := errorOf(t, r, 422, "ERR_NOT_ADMITTED"); h.Description != "Unknown: tm_chain_demo: MissingParents: "+hexID(p) {
				t.Fatalf("want unknown naming the parent, got %q", h.Description)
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
			// (c) the child alone, its parent unknown to the node: refused as unknown by the overlay's
			// check, nothing recorded anywhere; admitted once its parent has been heard.
			{
				p, c := root()
				nN, nO, bc := e.tipN(node), e.tipN("ov1"), e.rec.count()
				unknown(e.submit("ov1", e.alone(c)), p)
				if e.tipN(node) != nN || e.tipN("ov1") != nO || e.rec.count() != bc {
					t.Fatal("(c): a refused child left something")
				}
				if r := e.post("/@ov1/overlay/submitted", e.alone(c)); r.status != 404 {
					t.Fatalf("(c) submitted: %s", r)
				}
				// The race: the child alone sent while the parent's registration is in flight. The
				// check passes it only when ov1 has heard the parent; else it is refused unknown with
				// nothing recorded, and sent again after the parent's answer it is admitted.
				chP := e.async("ov1", e.beef(p))
				delay()
				rc := e.submit("ov1", e.alone(c))
				parentSteak(<-chP)
				if rc.status == 422 {
					unknown(rc, p)
					count["c: the child refused unknown, sent again"]++
					rc = e.submit("ov1", e.alone(c))
				} else {
					count["c: the child after its parent heard"]++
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
			// (e) a child whose topic-level parent ov1 has not heard (the parent went through ov2):
			// refused unknown, nothing recorded anywhere; admitted at once after ov1 hears the parent.
			{
				p, c := root()
				parentSteak(e.submit("ov2", e.beef(p)))
				nN, nO, bc := e.tipN(node), e.tipN("ov1"), e.rec.count()
				unknown(e.submit("ov1", e.alone(c)), p)
				if e.tipN(node) != nN || e.tipN("ov1") != nO || e.rec.count() != bc || e.fact(node, "chain/tx/"+hexID(c)) != nil {
					t.Fatal("(e): a refused child left something")
				}
				if v, _ := e.verdict("ov1", c); v != "" {
					t.Fatalf("(e): a verdict %q on a refused child", v)
				}
				for _, path := range []string{"/@ov1/overlay/submitted", "/@ov1/overlay/synced"} {
					if r := e.post(path, e.alone(c)); r.status != 404 {
						t.Fatalf("(e) %s: %s", path, r)
					}
				}
				delay()
				parentSteak(e.submit("ov1", e.beef(p)))
				childSteak(e.submit("ov1", e.alone(c)))
				if v, _ := e.verdict("ov1", c); v != "admitted" {
					t.Fatalf("(e): verdict %q", v)
				}
				if v := e.syncedOf("ov1", e.alone(c)); v != "admitted" {
					t.Fatalf("(e): synced %q", v)
				}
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

// C3 (c), made deterministic: the child alone sent while its parent's callback is still pending at
// ov1 (ov1's commit turn held). The overlay has not heard the parent, so its check refuses the child
// as unknown and nothing is recorded, not at the node either; the parent is answered 202 after the
// host's answer wait (H8); once the turn is free and ov1 has heard the parent, the child alone is
// admitted.
func TestChildWhileParentPending(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		e := newEnv(t, b, opts{wait: 5 * time.Minute, answer: 2 * time.Second})
		e.overlays("ov1")
		f := e.fund(4)
		p := e.token(f, 0)
		c := e.child(p)
		ho := e.hold("ov1")
		nO := e.tipN("ov1")
		b0 := e.rec.count()
		chP := e.async("ov1", e.beef(p))
		// The parent's fact is readable as soon as the node's commit lands; its broadcast is handed over
		// after that, in the same turn. Both are waited for, so the counts below are taken at rest.
		eventually(t, time.Minute, "the parent recorded at the node and handed to the broadcaster", func() bool {
			return e.fact(node, "chain/tx/"+hexID(p)) != nil && e.rec.count() == b0+1
		})
		nN, bc := e.tipN(node), e.rec.count()
		if h := errorOf(t, e.submit("ov1", e.alone(c)), 422, "ERR_NOT_ADMITTED"); h.Description != "Unknown: tm_chain_demo: MissingParents: "+hexID(p) {
			t.Fatalf("the child alone while its parent's callback is pending: %q", h.Description)
		}
		if e.fact(node, "chain/tx/"+hexID(c)) != nil {
			t.Fatal("a child refused unknown has a fact at the node")
		}
		if n := e.tipN(node); n != nN {
			t.Fatalf("a child refused unknown: the node's tip moved from %d to %d", nN, n)
		}
		if n := e.rec.count(); n != bc {
			t.Fatalf("a child refused unknown: broadcasts went from %d to %d", bc, n)
		}
		if r := <-chP; r.status != 202 || !has(r.body, "ov1 has not heard it yet") {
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

package slice

import (
	"bytes"
	"context"
	"os"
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

// wpO3: the cases that wait for WP-O3 (the overlay's gate must never refuse what its callback
// would hold: wp/E1-build.md) run only with SKEIN_E1_WPO3=1 until that fix is merged.
func wpO3(t *testing.T) {
	if os.Getenv("SKEIN_E1_WPO3") != "1" {
		t.Skip("waits for WP-O3: the overlay's gate refuses 422 a child whose parent the node holds but this instance has not admitted (TestReproGateHeldParent); set SKEIN_E1_WPO3=1 to run")
	}
}

// C3: a parent and its child (tm_chain_demo) in every order, repeated with random delays: (a), (b),
// (d) and the first half of (c).
func TestOrders(t *testing.T) { orders(t, false) }

// C3 (c)'s race (the child alone sent while its parent's registration is in flight) and (e) (a
// child whose topic-level parent this instance has not admitted: undecided, then released).
func TestOrdersAfterO3(t *testing.T) {
	wpO3(t)
	orders(t, true)
}

func orders(t *testing.T, afterO3 bool) {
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
			if !afterO3 {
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
			if !afterO3 {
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
				var rc reply
				if !afterO3 {
					// The first half: the parent answered (so admitted in ov1), then the child alone.
					parentSteak(e.submit("ov1", e.beef(p)))
					rc = e.submit("ov1", e.alone(c))
				} else {
					// The race: the child alone sent while the parent's registration is in flight.
					chP := e.async("ov1", e.beef(p))
					delay()
					rc = e.submit("ov1", e.alone(c))
					parentSteak(<-chP)
					if rc.status == 400 {
						count["c: the child reached the node before its parent"]++
						rc = e.submit("ov1", e.alone(c))
					} else {
						count["c: the child after its parent"]++
					}
				}
				childSteak(rc)
				e.settle("ov1", time.Minute)
				inOrder("ov1", p, c)
			}
			// (d) the parent through ov2, the child (carrying it) through ov1.
			if !afterO3 {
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
			if afterO3 {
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
		if full() && !afterO3 {
			for _, k := range []string{"a: the child's registration carried the parent", "a: parent, then child"} {
				if count[k] == 0 {
					t.Errorf("never seen in %d repetitions: %s", reps, k)
				}
			}
		}
		e.exactly("ov1")
		e.exactly("ov2")
		e.quiet()
	})
}

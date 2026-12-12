package chain_test

import (
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/store"
	"github.com/shruggr/skein/gohost/store/pebble"
	"github.com/shruggr/skein/gohost/testsupport/chaintest"
)

// plan-ka-chain 8: the chain call `submit` from a handler (txstatus's /txstatus/make, make2 and
// makefail), end to end through the pool: the view pass on a view, the job's write in a job, the thread's due calls.

// make2Body: txstatus's make2 body, dag-cbor {beefs: [bytes]}.
func make2Body(beefs ...[]byte) []byte {
	bs := make([]any, len(beefs))
	for i, b := range beefs {
		bs[i] = b
	}
	return dagcbor.MustEncode(map[string]any{"beefs": bs})
}

// answersOf: make2's answers, each {txid} or {status, code, reason} (the chain's refusal).
func answersOf(t testing.TB, body map[string]any) []map[string]any {
	t.Helper()
	xs, _ := body["answers"].([]any)
	out := make([]map[string]any, len(xs))
	for i, x := range xs {
		out[i], _ = x.(map[string]any)
	}
	return out
}

func refusedCode(m map[string]any) string {
	r, _ := m["refused"].(map[string]any)
	c, _ := r["code"].(string)
	return c
}

// 8.6 test 1: a handler's submit and a route's kernel.beef hand the chain the same BEEF and get the
// same half. Two hosts over fresh stores of the same chain: one admits A through the kernel.beef
// row, the other through /txstatus/make, whose handler submits it. The chain areas after are the
// same, and so is the follow fact's {txid, version, status}. At the chain package: the service's
// Check with nothing pending and the view pass frame's Reply.Chain for the same BEEF are the same part.
func TestSubmitSameHalfAsRoute(t *testing.T) {
	eachEnv(t, func(t *testing.T, e *env) {
		var base store.Engine = memStore(t)
		if _, ok := e.base.(*pebble.Engine); ok {
			p := pebbleStore(t, filepath.Join(t.TempDir(), "db2"))
			t.Cleanup(func() { p.Close() })
			base = p
		}
		e2 := newEnv(t, e.eng, base)
		e2.c = e.c
		f := e.c.Fund(1)
		from := e.c.Height() + 1
		raw := e.c.Mine(f)
		e.headers(from, raw)
		e2.headers(from, raw)
		a := e.c.Spend(f, 0, 900, nil)

		_, half, err := e.s.Check(e.ctx, dagcbor.MustEncode(map[string]any{"beef": chaintest.Object(t, beefOf(t, a))}), nil)
		if err != nil || half == nil {
			t.Fatalf("%v %v", half, err)
		}
		x := e.check("x", beefOf(t, a))
		if !reflect.DeepEqual(*half, *x.e.Half) {
			t.Fatalf("the service's half and the view pass frame's differ:\n%+v\n%+v", *half, *x.e.Half)
		}
		r, err := e.commitOf("x", x)
		if err != nil {
			t.Fatal(err)
		}
		wantCommitted(t, r, a)

		r2, err := e2.post("x", "/txstatus/make", beefOf(t, a))
		if st, body := handled(t, r2, err); st != 200 || body["txid"] != a.TxID().String() {
			t.Fatalf("make: %d %v", st, body)
		}
		if k1, k2 := e.chainKeys(), e2.chainKeys(); k1 != k2 {
			t.Fatalf("the chain areas differ:\nroute:\n%s\nhandler:\n%s", k1, k2)
		}
		if !e.holds(a) || !e2.holds(a) {
			t.Fatal("A's bytes not held")
		}
		fa, fb := e.follows("x", a), e2.follows("x", a)
		if len(fa) != 1 || len(fb) != 1 {
			t.Fatalf("follow facts: %v, %v", fa, fb)
		}
		for _, k := range []string{"txid", "version", "status"} {
			if !reflect.DeepEqual(fa[0][k], fb[0][k]) {
				t.Fatalf("the follow fact's %s: %v, %v", k, fa[0][k], fb[0][k])
			}
		}
	})
}

// 8.6 test 2, end to end: one step submits A, then B spending A's output (B names A by txid alone:
// it is checked over A's half). Both land in the step's one write, with two follow facts. Then the
// same for C and D, but another instance spends C's input before the step's write lands — the test
// puts that write there itself (chainedOnce: before the first write of x that carries a chain half);
// nothing else orders it. The write is refused (the chain's condition lost) and the handler runs
// again: C is ERR_SPENT and D ERR_HELD; neither lands and no follow fact is stated.
func TestTwoSubmitsInOneStep(t *testing.T) {
	eachEnv(t, func(t *testing.T, e *env) {
		f := e.funded(2)
		a := e.c.Spend(f, 0, 900, nil)
		b := e.c.Spend(a, 0, 800, nil)
		r, err := e.post("x", "/txstatus/make2", make2Body(beefOf(t, a), txidOnly(t, b, a)))
		st, body := handled(t, r, err)
		as := answersOf(t, body)
		if st != 200 || len(as) != 2 || as[0]["txid"] != a.TxID().String() || as[1]["txid"] != b.TxID().String() {
			t.Fatalf("make2: %d %v", st, body)
		}
		for _, tx := range []*transaction.Transaction{a, b} {
			if !e.holds(tx) || len(e.follows("x", tx)) != 1 {
				t.Fatalf("%s: held %v, follows %v", tx.TxID(), e.holds(tx), e.follows("x", tx))
			}
			e.wantStatus(tx, "pending")
		}
		e.wantOutput(a, 0, "spent", b)

		c := e.c.Spend(f, 1, 900, nil)
		d := e.c.Spend(c, 0, 800, nil)
		other := e.c.Spend(f, 1, 700, nil)
		e.boot("y")
		e.st.chainedOnce("x", func() error { e.mustCommit("y", beefOf(t, other), other); return nil })
		r, err = e.post("x", "/txstatus/make2", make2Body(beefOf(t, c), txidOnly(t, d, c)))
		st, body = handled(t, r, err)
		as = answersOf(t, body)
		if st != 200 || len(as) != 2 || refusedCode(as[0]) != "ERR_SPENT" || refusedCode(as[1]) != "ERR_HELD" {
			t.Fatalf("make2 after the other spend: %d %v", st, body)
		}
		for _, tx := range []*transaction.Transaction{c, d} {
			if e.holds(tx) || len(e.follows("x", tx)) != 0 || e.status(tx) != "" {
				t.Fatalf("%s landed", tx.TxID())
			}
		}
		e.wantOutput(f, 1, "spent", other)
	})
}

// 8.6 test 3: a handler's submit whose write is refused runs again and does no script work twice.
// The step's write is refused once as a store refuses a write whose conditions' reads changed
// (store.ErrRefused: the test answers x's first write that carries a chain half so, chainedOnce);
// the due call runs the step again (-3). The scripts were run once (`verified` names A once); the
// first run's check and the rerun's each asked `validated` (no, then yes); the rerun's half is the one that lands, once: x
// follows A once, at the chain's first version.
func TestSubmitRerunNoScriptWorkTwice(t *testing.T) {
	eachEnv(t, func(t *testing.T, e *env) {
		f := e.funded(1)
		a := e.c.Spend(f, 0, 900, nil)
		e.boot("x")
		e.sw.noted()
		refused := false
		e.st.chainedOnce("x", func() error { refused = true; return store.ErrRefused })
		r, err := e.post("x", "/txstatus/make", beefOf(t, a))
		if st, body := handled(t, r, err); st != 200 || body["txid"] != a.TxID().String() || !refused {
			t.Fatalf("make: %d %v (refused once: %v)", st, body, refused)
		}
		verified, asked, parts := e.sw.noted()
		sameIDs(t, "verified", verified, a)
		if n := len(slices.DeleteFunc(slices.Clone(asked), func(h chainhash.Hash) bool { return h != *a.TxID() })); len(parts) != 2 || n != 2 || !e.s.Validated(*a.TxID()) {
			t.Fatalf("%d halves handed back (want the first run's and the rerun's), validated asked %v", len(parts), asked)
		}
		fs := e.follows("x", a)
		if len(fs) != 1 || fs[0]["status"] != "pending" || fs[0]["version"] != int64(1) {
			t.Fatalf("x follows A: %v", fs)
		}
		e.wantStatus(a, "pending")
		if !e.holds(a) {
			t.Fatal("A not held")
		}
	})
}

// 8.6 test 6 (M-15): a handler that submits and then fails. Its step is written failed, the chain
// area holds nothing of the BEEF, no follow fact is stated; the same BEEF submitted again lands.
func TestFailedStepLandsNothingInTheChain(t *testing.T) {
	eachEnv(t, func(t *testing.T, e *env) {
		f := e.funded(1)
		a := e.c.Spend(f, 0, 900, nil)
		e.boot("x")
		before := e.chainKeys()
		r, err := e.post("x", "/txstatus/makefail", beefOf(t, a))
		if st, _ := handled(t, r, err); st == 200 {
			t.Fatal("makefail answered 200")
		}
		if after := e.chainKeys(); after != before {
			t.Fatalf("the failed step wrote the chain area:\n%s\nwas\n%s", after, before)
		}
		if e.holds(a) || e.status(a) != "" || len(e.follows("x", a)) != 0 {
			t.Fatal("the failed step's chain call landed")
		}
		r, err = e.post("x", "/txstatus/make", beefOf(t, a))
		if st, _ := handled(t, r, err); st != 200 || !e.holds(a) || len(e.follows("x", a)) != 1 {
			t.Fatalf("make after: %d", st)
		}
	})
}

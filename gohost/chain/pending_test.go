package chain_test

import (
	"errors"
	"testing"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/store"
	"github.com/shruggr/skein/gohost/testsupport/chaintest"
)

// checkWith: the chain's one host function over the BEEF object a BEEF's bytes make (the BEEF type's,
// chaintest.Object), with the frame's pending half → the pass (nil: refused), the refusal's code, the
// half.
func (e *env) checkWith(beef []byte, pending *store.ChainPart) (pass map[string]any, code string, half *store.ChainPart) {
	e.t.Helper()
	ans, half, err := e.s.Check(e.ctx, dagcbor.MustEncode(map[string]any{"beef": chaintest.Object(e.t, beef)}), pending)
	if err != nil {
		e.t.Fatal(err)
	}
	m, err := dagcbor.Map(ans)
	if err != nil {
		e.t.Fatal(err)
	}
	if r, ok := m["refused"].(map[string]any); ok {
		c, _ := r["code"].(string)
		if half != nil {
			e.t.Fatalf("a refusal (%s) with a half", c)
		}
		return nil, c, nil
	}
	p, _ := m["pass"].(map[string]any)
	if p == nil || half == nil {
		e.t.Fatalf("neither a pass with its half nor a refusal: %v", m)
	}
	return p, "", half
}

func join(t testing.TB, earlier, later *store.ChainPart) *store.ChainPart {
	t.Helper()
	j, err := store.JoinChain(earlier, later)
	if err != nil {
		t.Fatal(err)
	}
	return j
}

// plan-ka-chain 8.2 (the unit part of 8.6 test 2): several BEEFs in one frame. A later call is
// worked out over the chain with the frame's earlier halves on top: B, naming A by txid alone, is
// refused alone (A is not held) and passes over A's half; their joined half lands in one write, A
// and B together, B spending A's output. A second spender of A's input over A's half is ERR_SPENT;
// A again over its own half is the same pass and records nothing new. Two halves merely concatenated
// would never land: every condition is checked against the committed state before any put.
func TestSeveralBEEFsInOneFrame(t *testing.T) {
	eachEnv(t, func(t *testing.T, e *env) {
		f := e.funded(1)
		a := e.c.Spend(f, 0, 900, nil)
		b := e.c.Spend(a, 0, 800, nil)
		a2 := e.c.Spend(f, 0, 700, nil) // a double spend of A's input

		passA, _, halfA := e.checkWith(beefOf(t, a), nil)
		if _, code, _ := e.checkWith(txidOnly(t, b, a), nil); code != "ERR_HELD" {
			t.Fatalf("B alone: %q, want ERR_HELD", code)
		}
		passB, _, halfB := e.checkWith(txidOnly(t, b, a), halfA)
		if passB["status"] != "pending" {
			t.Fatalf("B over A: %v", passB)
		}
		if _, code, _ := e.checkWith(beefOf(t, a2), halfA); code != "ERR_SPENT" {
			t.Fatalf("A's input spent again over A: %q, want ERR_SPENT", code)
		}
		again, _, halfAA := e.checkWith(beefOf(t, a), halfA)
		if again["version"] != passA["version"] || again["status"] != passA["status"] || len(halfAA.Puts) != 0 {
			t.Fatalf("A twice: %v then %v, the second half puts %d", passA, again, len(halfAA.Puts))
		}

		naive := &store.ChainPart{
			Conds: append(append([]store.Cond(nil), halfA.Conds...), halfB.Conds...),
			Puts:  append(append([]store.KV(nil), halfA.Puts...), halfB.Puts...),
		}
		if err := e.base.ChainCommit(*naive); !errors.Is(err, store.ErrRefused) {
			t.Fatalf("the halves concatenated: %v, want refused", err)
		}
		if e.holds(a) || e.holds(b) {
			t.Fatal("a refused write recorded something")
		}

		j := join(t, join(t, nil, halfA), halfB)
		j = join(t, j, halfAA)
		if err := e.base.ChainCommit(*j); err != nil {
			t.Fatal(err)
		}
		e.wantStatus(a, "pending")
		e.wantStatus(b, "pending")
		e.wantOutput(f, 0, "spent", a)
		e.wantOutput(a, 0, "spent", b)
	})
}

// All or nothing (8.2): the joined half of A and B is refused whole when another writer spends A's
// input first — neither A nor B is recorded; worked out again from the new state, A is ERR_SPENT and
// B (naming A by txid alone) ERR_HELD.
func TestSeveralBEEFsLandTogetherOrNotAtAll(t *testing.T) {
	eachEnv(t, func(t *testing.T, e *env) {
		f := e.funded(1)
		a := e.c.Spend(f, 0, 900, nil)
		b := e.c.Spend(a, 0, 800, nil)
		other := e.c.Spend(f, 0, 700, nil)

		_, _, halfA := e.checkWith(beefOf(t, a), nil)
		_, _, halfB := e.checkWith(txidOnly(t, b, a), halfA)
		j := join(t, halfA, halfB)

		_, _, halfO := e.checkWith(beefOf(t, other), nil)
		if err := e.base.ChainCommit(*halfO); err != nil {
			t.Fatal(err)
		}
		if err := e.base.ChainCommit(*j); !errors.Is(err, store.ErrRefused) {
			t.Fatalf("the frame's half after another spent A's input: %v, want refused", err)
		}
		if e.holds(a) || e.holds(b) {
			t.Fatal("a refused frame's half recorded something")
		}
		if _, code, _ := e.checkWith(beefOf(t, a), nil); code != "ERR_SPENT" {
			t.Fatalf("A again: %q, want ERR_SPENT", code)
		}
		if _, code, _ := e.checkWith(txidOnly(t, b, a), nil); code != "ERR_HELD" {
			t.Fatalf("B again: %q, want ERR_HELD", code)
		}
	})
}

// JoinChain (A-12): a later condition on a key the earlier half writes is met by that write and
// goes; one it can never meet fails the join (the host's defect: never a write that cannot land);
// every other condition stays; blocks once.
func TestJoinChain(t *testing.T) {
	k1, k2, k3 := []byte("k1"), []byte("k2"), []byte("k3")
	earlier := &store.ChainPart{
		Conds:  []store.Cond{{Key: k1, Absent: true}},
		Puts:   []store.KV{{Key: k1, Value: []byte("one")}},
		Blocks: []store.KV{{Key: []byte("b"), Value: []byte("x")}},
	}
	later := &store.ChainPart{
		Conds:  []store.Cond{{Key: k1, Want: []byte("one")}, {Key: k2, Absent: true}, {Key: k3, Want: []byte("c")}},
		Puts:   []store.KV{{Key: k2, Value: []byte("two")}},
		Blocks: []store.KV{{Key: []byte("b"), Value: []byte("x")}, {Key: []byte("c"), Value: []byte("y")}},
	}
	j := join(t, earlier, later)
	if len(j.Conds) != 3 || string(j.Conds[0].Key) != "k1" || string(j.Conds[1].Key) != "k2" || string(j.Conds[2].Key) != "k3" {
		t.Fatalf("conditions %v", j.Conds)
	}
	if len(j.Puts) != 2 || len(j.Blocks) != 2 {
		t.Fatalf("puts %d, blocks %d", len(j.Puts), len(j.Blocks))
	}
	if len(earlier.Conds) != 1 || len(later.Conds) != 3 {
		t.Fatal("a part was changed")
	}
	for _, bad := range []store.Cond{{Key: k1, Want: []byte("other")}, {Key: k1, Absent: true}} {
		if _, err := store.JoinChain(earlier, &store.ChainPart{Conds: []store.Cond{bad}}); !errors.Is(err, store.ErrJoin) {
			t.Fatalf("%v: %v, want ErrJoin", bad, err)
		}
	}
	if x := join(t, nil, later); len(x.Conds) != 3 {
		t.Fatal("nothing earlier: the later half as it is")
	}
	if x := join(t, earlier, nil); x != earlier {
		t.Fatal("nothing later: the earlier half")
	}
}

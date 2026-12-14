package host

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/ipfs/go-cid"

	"github.com/shruggr/skein/gohost/chain"
	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/engine/enginetest"
	"github.com/shruggr/skein/gohost/store"
	"github.com/shruggr/skein/gohost/testsupport/chaintest"
)

// THE CHAIN SLICE through the whole host (plan-chain-slice-go.md; design-agreed-2026-12-05): the
// fixture app txstatus, every request over HTTP. A submit is checked by the chain in its view pass and
// its half joined in its job's write; the instance follows the transaction (the chain app's
// chain/tx/<txid>, a typed BEEF); the follow fact reaches a service on the instances' follow facts (as
// the broadcaster); the chain's proof is delivered by the chain-status service to the chain app's
// proof row, which restates the follow fact with it. A spend of the same output after the first
// spend is proven: the chain's refusal, the first kept.
func TestChainSlice(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		v := newEnv(t, b, opt{})
		v.txstatus("ts")
		f := v.chain.Fund(1)
		v.headers(v.chain.Mine(f))
		tx := v.chain.Spend(f, 0, 900, nil)
		r := v.post("/@ts/txstatus/submit", chaintest.BEEF(t, tx))
		if m, err := dagcbor.Map(r.body); r.status != 200 || err != nil || m["txid"] != tx.TxID().String() {
			t.Fatalf("%s", r)
		}
		v.wantStatus("ts", *tx.TxID(), followed)
		if got, err := v.h.Store().Holders(store.ChainTxPrefix + tx.TxID().String()); err != nil || len(got) != 1 || got[0] != "ts" {
			t.Fatalf("following: %v %v", got, err)
		}
		if v.recorded() != 1 {
			t.Fatalf("%d broadcasts", v.recorded())
		}
		v.headers(v.chain.Mine(tx))
		if err := v.h.Chain().OfferProof(context.Background(), *tx.TxID(), tx.MerklePath.Bytes()); err != nil {
			t.Fatal(err)
		}
		v.wantStatus("ts", *tx.TxID(), proven)
		// A spend of the same output now: the chain's refusal, as the kernel gave it; the first kept.
		wantErr(t, v.post("/@ts/txstatus/submit", chaintest.BEEF(t, v.chain.Spend(f, 0, 800, nil))), 409, "ERR_SPENT")
		v.wantStatus("ts", *tx.TxID(), proven)
	})
}

// race: each (instance, BEEF) submitted over HTTP at once, every view pass made before any job's write (the
// instances' turns held until all are waiting); the answers in order.
func (v *env) race(subs ...[2]any) []reply {
	v.t.Helper()
	var releases []func()
	seen := map[string]bool{}
	for _, s := range subs {
		if h := s[0].(string); !seen[h] {
			seen[h] = true
			releases = append(releases, hold(v.t, v, h))
		}
	}
	got := make([]reply, len(subs))
	var wg sync.WaitGroup
	for i, s := range subs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got[i], _ = v.do(context.Background(), "POST", "/@"+s[0].(string)+"/txstatus/submit", s[1].([]byte), nil)
		}()
	}
	time.Sleep(time.Second) // every view pass made: each request waits for its instance's turn
	for _, r := range releases {
		r()
	}
	wg.Wait()
	return got
}

// held: whether the chain holds txid.
func (v *env) held(txid chainhash.Hash) bool {
	v.t.Helper()
	_, err := v.h.Chain().Tx(context.Background(), txid)
	if errors.Is(err, chain.ErrUnknown) {
		return false
	}
	if err != nil {
		v.t.Fatal(err)
	}
	return true
}

func (v *env) broadcasts(txid chainhash.Hash) int {
	v.recorded()
	v.rec.mu.Lock()
	defer v.rec.mu.Unlock()
	n := 0
	for _, x := range v.rec.got {
		if x == txid {
			n++
		}
	}
	return n
}

// Races through the host, each view pass made before any job's write (design-agreed-2026-12-05 2b): two
// different BEEFs spending one output, neither proven → both written (the chain refuses only a spend of
// an output whose spender is proven): the chain holds both, each broadcast once, each instance follows
// its own. One BEEF at two instances → both written, the chain holds it, one broadcast. Two BEEFs
// sharing a parent the chain did not hold → both written, the parent held, broadcast once.
func TestChainRaces(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		v := newEnv(t, b, opt{})
		v.txstatus("ts")
		v.txstatus("tu")
		f := v.chain.Fund(3)
		v.headers(v.chain.Mine(f))

		// Two spends of one output.
		a, x := v.chain.Spend(f, 0, 900, nil), v.chain.Spend(f, 0, 800, nil)
		got := v.race([2]any{"ts", chaintest.BEEF(t, a)}, [2]any{"tu", chaintest.BEEF(t, x)})
		txs, hs := []*transaction.Transaction{a, x}, []string{"ts", "tu"}
		for i, r := range got {
			if r.status != 200 {
				t.Fatalf("spend %d: %s", i, r)
			}
		}
		for i, tx := range txs {
			if !v.held(*tx.TxID()) || v.broadcasts(*tx.TxID()) != 1 {
				t.Fatalf("spend %d: held %v, broadcast %d times", i, v.held(*tx.TxID()), v.broadcasts(*tx.TxID()))
			}
			if m := v.statusOf(hs[i], *tx.TxID()); m["submitted"] != true {
				t.Fatalf("spend %d: its instance did not record it: %v", i, m)
			}
			v.wantStatus(hs[i], *tx.TxID(), followed)
		}

		// One BEEF at two instances.
		one := v.chain.Spend(f, 1, 900, nil)
		bo := chaintest.BEEF(t, one)
		for i, r := range v.race([2]any{"ts", bo}, [2]any{"tu", bo}) {
			if r.status != 200 {
				t.Fatalf("instance %d: %s", i, r)
			}
		}
		if !v.held(*one.TxID()) || v.broadcasts(*one.TxID()) != 1 {
			t.Fatalf("the chain holds it: %v, broadcast %d times", v.held(*one.TxID()), v.broadcasts(*one.TxID()))
		}
		v.wantStatus("ts", *one.TxID(), followed)
		v.wantStatus("tu", *one.TxID(), followed)

		// Two BEEFs sharing a parent the chain did not hold.
		p := v.chain.Spend(f, 2, 400, nil)
		p.AddOutput(&transaction.TransactionOutput{Satoshis: 400, LockingScript: v.chain.Lock})
		if err := p.Sign(); err != nil {
			t.Fatal(err)
		}
		c1, c2 := v.chain.Spend(p, 0, 300, nil), v.chain.Spend(p, 1, 300, nil)
		for i, r := range v.race([2]any{"ts", chaintest.BEEF(t, c1)}, [2]any{"tu", chaintest.BEEF(t, c2)}) {
			if r.status != 200 {
				t.Fatalf("child %d: %s", i, r)
			}
		}
		if !v.held(*p.TxID()) || v.broadcasts(*p.TxID()) != 1 {
			t.Fatalf("the parent: held %v, %d broadcasts", v.held(*p.TxID()), v.broadcasts(*p.TxID()))
		}
		v.wantStatus("ts", *c1.TxID(), followed)
		v.wantStatus("tu", *c2.TxID(), followed)
	})
}

// The chain's own block 0 (David, 2026-12-07) is read by an instance's view pass as any header is: the
// fixture app's peek reads `chain/header/height/0000000000` from the source chain, the fact a new home's
// chain stated (its value the header block's CID); then height 1, taken after it, the same way.
func TestBlock0BySource(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		v := newEnv(t, b, opt{})
		v.txstatus("ta")
		peek := func(height uint32) cid.Cid {
			t.Helper()
			name := chain.HeightName(height)
			if r := v.post("/@ta/txstatus/peek", dagcbor.MustEncode(map[string]any{"source": store.ChainSource, "name": name})); r.status != 200 {
				t.Fatalf("peek %s: %s", name, r)
			}
			r := v.get("/@ta/txstatus/peeked/" + store.ChainSource + "/" + name)
			m, err := dagcbor.Map(r.body)
			if r.status != 200 || err != nil {
				t.Fatalf("peeked %s: %s", name, r)
			}
			c, ok := m["cid"].(cid.Cid)
			if m["name"] != name || m["source"] != store.ChainSource || !ok {
				t.Fatalf("peeked %s: %v", name, m)
			}
			return c
		}
		g, err := chainhash.NewHashFromHex("0f9188f13cb7b2c71f2a335e3a4fc328bf5beb436012afca590b1a11466e2206")
		if err != nil {
			t.Fatal(err)
		}
		if b0 := peek(0); b0 != chain.HeaderCID(*g) {
			t.Fatalf("block 0: %s", b0)
		}
		raw := v.chain.Empty()
		v.headers(raw)
		if b1 := peek(1); b1 != chain.HeaderCID(chainhash.DoubleHashH(raw)) {
			t.Fatalf("header 1: %s", b1)
		}
	})
}

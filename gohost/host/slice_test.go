package host

import (
	"bytes"
	"context"
	"strings"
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
// its half joined in its job's write; the instance follows the transaction (kernel/chain/tx/<txid>); the
// chain's change (mined) is delivered by the chain status service; the pending transaction reaches a
// service on the chain's facts (as the broadcaster).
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
		v.wantStatus("ts", *tx.TxID(), "pending")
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
		v.wantStatus("ts", *tx.TxID(), "mined")
		// A spend of the same output now: the chain's refusal, as the kernel gave it.
		wantErr(t, v.post("/@ts/txstatus/submit", chaintest.BEEF(t, v.chain.Spend(f, 0, 800, nil))), 409, "ERR_SPENT")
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

// versions: how many versions of txid's status fact the chain holds.
func (v *env) versions(txid chainhash.Hash) int {
	v.t.Helper()
	vs, err := v.h.Chain().Versions(chain.TxName(txid))
	if err != nil {
		v.t.Fatal(err)
	}
	return len(vs)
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
// different BEEFs spending one output → one written; the other's job's write is refused, its view pass again
// refuses with the chain's reject naming the spender, and nothing of it is anywhere. One BEEF at two
// instances → both written, the chain holds it once, one broadcast. Two BEEFs sharing a parent the
// chain did not hold → both written, the parent held once.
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
		win, lose := 0, 1
		if got[0].status != 200 {
			win, lose = 1, 0
		}
		txs, hs := []*transaction.Transaction{a, x}, []string{"ts", "tu"}
		if got[win].status != 200 {
			t.Fatalf("no winner: %v", got)
		}
		wantErr(t, got[lose], 409, "ERR_SPENT")
		if _, _, d := hostErr(t, got[lose]); !strings.Contains(d, txs[win].TxID().String()) {
			t.Fatalf("the refusal does not name the spender: %s", got[lose])
		}
		if v.versions(*txs[lose].TxID()) != 0 || v.broadcasts(*txs[lose].TxID()) != 0 {
			t.Fatal("the chain holds the loser")
		}
		if m := v.statusOf(hs[lose], *txs[lose].TxID()); m["submitted"] == true {
			t.Fatalf("the loser's instance recorded it: %v", m)
		}
		lv, _ := v.h.Store().View(hs[lose])
		if ok, _ := lv.Has(rawCID(chaintest.BEEF(t, txs[lose])).Bytes()); ok {
			t.Fatal("the loser's BEEF block was written")
		}
		lv.Close()
		v.wantStatus(hs[win], *txs[win].TxID(), "pending")

		// One BEEF at two instances.
		one := v.chain.Spend(f, 1, 900, nil)
		bo := chaintest.BEEF(t, one)
		for i, r := range v.race([2]any{"ts", bo}, [2]any{"tu", bo}) {
			if r.status != 200 {
				t.Fatalf("instance %d: %s", i, r)
			}
		}
		if v.versions(*one.TxID()) != 1 || v.broadcasts(*one.TxID()) != 1 {
			t.Fatalf("the chain holds it in %d versions, broadcast %d times", v.versions(*one.TxID()), v.broadcasts(*one.TxID()))
		}
		v.wantStatus("ts", *one.TxID(), "pending")
		v.wantStatus("tu", *one.TxID(), "pending")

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
		if v.versions(*p.TxID()) != 1 || v.broadcasts(*p.TxID()) != 1 {
			t.Fatalf("the parent: %d versions, %d broadcasts", v.versions(*p.TxID()), v.broadcasts(*p.TxID()))
		}
		v.wantStatus("ts", *c1.TxID(), "pending")
		v.wantStatus("tu", *c2.TxID(), "pending")
	})
}

// A view pass that read ANOTHER instance's fact, through the whole host (the fixture app's /txstatus/say
// on ta and /txstatus/peek on tb: tb's view pass reads ta's fact through the one read with a source, a
// condition of tb's commit). Nothing changed: answered, the newest recorded. ta says again between
// tb's view pass and tb's job's write (tb's turn held meanwhile): tb's commit loses the condition, its view pass
// runs again, and its entry records the NEWER version.
func TestPeekRace(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		v := newEnv(t, b, opt{})
		v.txstatus("ta")
		v.txstatus("tb")
		const name = "txstatus/said/x"
		say := func(n int64) {
			t.Helper()
			if r := v.post("/@ta/txstatus/say", dagcbor.MustEncode(map[string]any{"name": name, "value": n})); r.status != 200 {
				t.Fatalf("say %d: %s", n, r)
			}
		}
		peekBody := dagcbor.MustEncode(map[string]any{"source": "ta", "name": name})
		peeked := func() map[string]any {
			t.Helper()
			r := v.get("/@tb/txstatus/peeked/ta/" + name)
			m, err := dagcbor.Map(r.body)
			if r.status != 200 || err != nil {
				t.Fatalf("peeked: %s", r)
			}
			return m
		}
		// Nothing changed between the view pass and the job's write.
		say(1)
		r := v.post("/@tb/txstatus/peek", peekBody)
		a1, err := dagcbor.Map(r.body)
		if r.status != 200 || err != nil {
			t.Fatalf("peek: %s", r)
		}
		m := peeked()
		v1, _ := m["version"].([]byte)
		if rec, _ := m["record"].(map[string]any); rec["value"] != int64(1) || !bytes.Equal(v1, a1["version"].([]byte)) {
			t.Fatalf("plain: %v", m)
		}

		// ta says again between tb's view pass and tb's job's write.
		release := hold(t, v, "tb")
		got := make(chan reply, 1)
		// `/txstatus/peek` polls ta's state: the same request again would be the first peek's thread
		// (kernel-app stage 1), so this peek carries a field the app ignores, `n`.
		peek2 := dagcbor.MustEncode(map[string]any{"source": "ta", "name": name, "n": 2})
		go func() { r, _ := v.do(context.Background(), "POST", "/@tb/txstatus/peek", peek2, nil); got <- r }()
		time.Sleep(time.Second) // tb's view pass made: the request waits for tb's turn
		say(2)
		release()
		r = <-got
		a2, err := dagcbor.Map(r.body)
		if r.status != 200 || err != nil {
			t.Fatalf("peek: %s", r)
		}
		m = peeked()
		v2, _ := m["version"].([]byte)
		if rec, _ := m["record"].(map[string]any); rec["value"] != int64(2) || !bytes.Equal(v2, a2["version"].([]byte)) || bytes.Compare(v2, v1) <= 0 {
			t.Fatalf("after the rerun: %v (the first version %x)", m, v1)
		}
	})
}

// The chain's own block 0 (David, 2026-12-07) is read by an instance's view pass as any header is: the
// fixture app's peek reads `chain/header/0000000000` from the source chain, the fact a new home's chain
// stated; then header 1, taken after it, the same way.
func TestBlock0BySource(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		v := newEnv(t, b, opt{})
		v.txstatus("ta")
		peek := func(height uint32) map[string]any {
			t.Helper()
			name := chain.HeaderName(height)
			if r := v.post("/@ta/txstatus/peek", dagcbor.MustEncode(map[string]any{"source": store.ChainSource, "name": name})); r.status != 200 {
				t.Fatalf("peek %s: %s", name, r)
			}
			r := v.get("/@ta/txstatus/peeked/" + store.ChainSource + "/" + name)
			m, err := dagcbor.Map(r.body)
			if r.status != 200 || err != nil {
				t.Fatalf("peeked %s: %s", name, r)
			}
			rec, _ := m["record"].(map[string]any)
			if rec["event"] != name || rec["height"] != int64(height) {
				t.Fatalf("peeked %s: %v", name, m)
			}
			return rec
		}
		b0 := peek(0)
		if b0["hash"] != "0f9188f13cb7b2c71f2a335e3a4fc328bf5beb436012afca590b1a11466e2206" {
			t.Fatalf("block 0: %v", b0)
		}
		v.headers(v.chain.Empty())
		b1 := peek(1)
		if b1["hash"] == b0["hash"] {
			t.Fatalf("header 1: %v", b1)
		}
	})
}

// Stage S2 through the whole host: every step of a thread is a fact another instance reads by source.
// ta's /txstatus/say finishes; tb's /txstatus/peek reads ta's kernel/thread/<that thread> (its latest
// step) through the one read with a source and records it: the step record — its thread, what it
// stated, its end done by link (the answer itself not in it) — and tb holds no copy of ta's thread.
func TestPeekThreadFact(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		v := newEnv(t, b, opt{})
		v.txstatus("ta")
		v.txstatus("tb")
		const said = "txstatus/said/thread-fact"
		if r := v.post("/@ta/txstatus/say", dagcbor.MustEncode(map[string]any{"name": said, "value": int64(7)})); r.status != 200 || !bytes.Contains(r.body, []byte(said)) {
			t.Fatalf("say: %s", r)
		}
		var name string
		var thread cid.Cid
		if err := v.h.Pool().View(context.Background(), "ta", func(s store.View) error {
			// the newest kernel/thread/ fact (by version): the say thread's ending step
			fs, err := store.Under(s, "kernel/thread/")
			if err != nil || len(fs) == 0 {
				t.Fatalf("kernel/thread/: %v %v", fs, err)
			}
			last := fs[0]
			for _, f := range fs[1:] {
				if f.Tick > last.Tick || f.Tick == last.Tick && f.I > last.I {
					last = f
				}
			}
			name = last.Name
			// The row as the host reads it by name (the kernel's `events` op is gone; the shape an app's
			// own facts lookup answers, {name, version, record, id}, is pinned in kernel-zig
			// runtime_test.zig "runtime stage B (7.3.5)"): its name, its version (tick, place 0: a
			// step, not a marker) and the record it links — the thread's newest step.
			if !last.Record.Defined() || last.Tick < 1 || last.I != 0 {
				t.Fatalf("an own row is {name, version (tick, place 0), record}: %+v", last)
			}
			var err2 error
			if thread, err2 = cid.Decode(strings.TrimPrefix(name, "kernel/thread/")); err2 != nil {
				t.Fatalf("%s: %v", name, err2)
			}
			if st, ok, err := store.ThreadStep(s, thread); err != nil || !ok || !st.CID.Equals(last.Record) || st.Tick != last.Tick || !st.Ended {
				t.Fatalf("the row's record is not the thread's newest step: %+v %+v %v", st, last, err)
			}
			if has, err := s.Has(thread.Bytes()); err != nil || !has {
				t.Fatalf("ta holds no record of its thread: %v", err)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if r := v.post("/@tb/txstatus/peek", dagcbor.MustEncode(map[string]any{"source": "ta", "name": name})); r.status != 200 {
			t.Fatalf("peek: %s", r)
		}
		r := v.get("/@tb/txstatus/peeked/ta/" + name)
		m, err := dagcbor.Map(r.body)
		if r.status != 200 || err != nil {
			t.Fatalf("peeked: %s", r)
		}
		// The settled step (plan-ka-stage3 B.2): its thread, ended, its facts, its kernel part's link.
		rec, _ := m["record"].(map[string]any)
		stated, _ := rec["facts"].([]any)
		kc, isLink := rec["kernel"].(cid.Cid)
		if th, _ := rec["thread"].(cid.Cid); !th.Equals(thread) || !isLink || !kc.Defined() || rec["ended"] != true || len(stated) != 1 || stated[0].(map[string]any)["name"] != said {
			t.Fatalf("the fact tb read: %v", rec)
		}
		if err := v.h.Pool().View(context.Background(), "tb", func(s store.View) error {
			has, err := s.Has(thread.Bytes())
			if err != nil {
				t.Fatalf("has: %v", err)
			}
			if has {
				t.Fatal("tb holds ta's thread")
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	})
}

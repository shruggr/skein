package chain_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"

	"github.com/bsv-blockchain/go-sdk/block"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/ipfs/go-cid"

	"github.com/shruggr/skein/gohost/chain"
	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/kernel"
	"github.com/shruggr/skein/gohost/pool"
	"github.com/shruggr/skein/gohost/store"
	"github.com/shruggr/skein/gohost/testsupport/chaintest"
)

// The facts in the kernel's events layout, as the module makes them: v ‖ name ‖ 0 ‖ 8-byte version →
// the record CID (DAG-CBOR, tag 42), the record {kind: event, event: <name>, app: chain, …}; every
// version kept, in order. A header fact {height, hash, header: <bitcoin-block CID>, root: <the root
// node's CID>}, the header's bytes a block under its link; the tip {height, hash}. A header write's
// owed note is gone once its follow-on is written.
func TestFactLayout(t *testing.T) {
	eachEnv(t, func(t *testing.T, e *env) {
		raws := [][]byte{e.c.Empty(), e.c.Empty()}
		e.headers(0, raws...)
		v, err := e.base.ChainView()
		if err != nil {
			t.Fatal(err)
		}
		defer v.Close()
		// The tip's versions: 1 at block 0 (Start), 2 at the run's last header.
		k := append(append([]byte{'v'}, "chain/tip"...), 0)
		hi := append(append([]byte(nil), k[:len(k)-1]...), 1)
		rows, err := v.Keys(k, hi, 0, false)
		if err != nil || len(rows) != 2 {
			t.Fatalf("the tip's versions: %d %v", len(rows), err)
		}
		want := binary.BigEndian.AppendUint64(append([]byte(nil), k...), 2)
		if !bytes.Equal(rows[1].Key, want) || !bytes.Equal(store.FactKey(chain.TipName, 2), want) {
			t.Fatalf("the tip's key %x, want %x", rows[1].Key, want)
		}
		record := func(val []byte) (cid.Cid, map[string]any) {
			t.Helper()
			c, err := dagcbor.Decode(val)
			if err != nil {
				t.Fatal(err)
			}
			b, ok, err := v.Get(c.(cid.Cid).Bytes())
			if err != nil || !ok {
				t.Fatalf("the record block: %v %v", ok, err)
			}
			m, err := dagcbor.Map(b)
			if err != nil {
				t.Fatal(err)
			}
			return c.(cid.Cid), m
		}
		_, m := record(rows[1].Value)
		last, _ := block.NewHeaderFromBytes(raws[1])
		if m["kind"] != "event" || m["event"] != chain.TipName || m["app"] != chain.App || m["height"] != int64(2) || m["hash"] != last.Hash().String() {
			t.Fatalf("the tip's record %v", m)
		}
		// The header fact at 2: its record, its links, its header block.
		if chain.HeaderName(2) != "chain/header/0000000002" {
			t.Fatal(chain.HeaderName(2))
		}
		val, ok, err := v.Key(store.FactKey(chain.HeaderName(2), 1))
		if err != nil || !ok {
			t.Fatalf("the header fact at 2: %v %v", ok, err)
		}
		_, m = record(val)
		if m["kind"] != "event" || m["event"] != chain.HeaderName(2) || m["app"] != chain.App || m["height"] != int64(2) || m["hash"] != last.Hash().String() {
			t.Fatalf("the header's record %v", m)
		}
		hl, _ := m["header"].(cid.Cid)
		rl, _ := m["root"].(cid.Cid)
		if !hl.Equals(chain.HeaderCID(last.Hash())) || !rl.Equals(chain.NodeCID(last.MerkleRoot)) {
			t.Fatalf("the header's links %v %v", hl, rl)
		}
		if raw, ok, err := v.Get(hl.Bytes()); err != nil || !ok || !bytes.Equal(raw, raws[1]) {
			t.Fatalf("the header block: %v %v", ok, err)
		}
		if n, err := e.s.Owed(); err != nil || n != 0 {
			t.Fatalf("owed notes left: %d %v", n, err)
		}
		e.headers(0, e.c.Empty())
		vs, err := e.s.Versions(chain.TipName)
		if err != nil || len(vs) != 3 || vs[0].Version != 1 || vs[2].Version != 3 {
			t.Fatalf("versions %v %v", vs, err)
		}
		if h, _ := vs[0].Uint("height"); h != 0 {
			t.Fatalf("the first tip %v", vs[0].Fields)
		}
		if h, _ := vs[2].Uint("height"); h != 3 {
			t.Fatalf("the latest tip %v", vs[2].Fields)
		}
	})
}

// The chain holds its own block 0 (David, 2026-12-07): a new chain is made for a named network, its
// block 0 stated as every header (HeaderName(0)) and the tip at it, by the module at Start; from then
// on the stored block 0 says the network; another network named is refused and writes nothing; a
// store with no chain and no network named is refused and writes nothing.
func TestBlock0(t *testing.T) {
	want := map[chain.Network]string{
		chain.Main:    "000000000019d6689c085ae165831e934ff763ae46a2a6c172b3f1b60a8ce26f",
		chain.Test:    "000000000933ea01ad0ee984209779baaec3ced90fa3f408719526f8d77f4943",
		chain.Regtest: chaintest.RegtestGenesis,
	}
	keys := func(st store.Engine) int {
		v, err := st.ChainView()
		if err != nil {
			t.Fatal(err)
		}
		defer v.Close()
		rows, err := v.Keys(nil, []byte{0xff}, 0, false)
		if err != nil {
			t.Fatal(err)
		}
		return len(rows)
	}
	eachEngine(t, func(t *testing.T, eng *kernel.Engine) {
		for _, n := range []chain.Network{chain.Main, chain.Test, chain.Regtest} {
			t.Run(string(n), func(t *testing.T) {
				e := &env{t: t, ctx: context.Background(), eng: eng, c: chaintest.New(t), booted: map[string]bool{}}
				e.openPool(memStore(t))
				st := e.st
				if _, err := chain.New(chain.Config{Store: st}); !errors.Is(err, chain.ErrNetwork) {
					t.Fatalf("no chain, no network: %v", err)
				}
				if _, err := chain.New(chain.Config{Store: st, Network: "mainnet"}); !errors.Is(err, chain.ErrNetwork) {
					t.Fatalf("not a network: %v", err)
				}
				if k := keys(st); k != 0 {
					t.Fatalf("a refused New wrote %d keys", k)
				}
				var fired []string
				s, err := e.start(chain.Config{Store: st, Network: n, Fired: func(ns []string) { fired = append(fired, ns...) }})
				if err != nil || s.Network() != n {
					t.Fatalf("New and Start: %v %v", s, err)
				}
				if fmt.Sprint(fired) != fmt.Sprint([]string{chain.HeaderName(0), chain.TipName}) {
					t.Fatalf("fired %v", fired)
				}
				if chain.HeaderName(0) != "chain/header/0000000000" {
					t.Fatal(chain.HeaderName(0))
				}
				r, err := s.Latest(chain.HeaderName(0))
				if err != nil || r == nil || r.Text("hash") != want[n] || r.Version != 1 {
					t.Fatalf("block 0's fact: %v %v", r, err)
				}
				if h, ok := r.Uint("height"); !ok || h != 0 {
					t.Fatalf("block 0's height %v", r.Fields)
				}
				hl, _ := r.Link("header")
				raw, ok, err := func() (b []byte, ok bool, err error) {
					v, err := st.ChainView()
					if err != nil {
						return nil, false, err
					}
					defer v.Close()
					return v.Get(hl.Bytes())
				}()
				if err != nil || !ok {
					t.Fatalf("block 0's block: %v %v", ok, err)
				}
				if g, err := block.NewHeaderFromBytes(raw); err != nil || g.Hash().String() != want[n] {
					t.Fatalf("block 0's block is not the genesis: %v", err)
				}
				if tp := s.Tip(); tp.Height != 0 || tp.Hash.String() != want[n] {
					t.Fatalf("a fresh chain's tip %+v", tp)
				}
				before := keys(st)
				// Opened again: none named → the stored one; the same named → it; another → refused.
				if s2, err := e.start(chain.Config{Store: st}); err != nil || s2.Network() != n {
					t.Fatalf("again with none: %v", err)
				}
				if _, err := e.start(chain.Config{Store: st, Network: n}); err != nil {
					t.Fatalf("again with %s: %v", n, err)
				}
				for _, o := range []chain.Network{chain.Main, chain.Test, chain.Regtest} {
					if o == n {
						continue
					}
					if _, err := e.start(chain.Config{Store: st, Network: o}); !errors.Is(err, chain.ErrNetwork) {
						t.Fatalf("a %s chain opened for %s: %v", n, o, err)
					}
				}
				if k := keys(st); k != before {
					t.Fatalf("the opens wrote: %d keys, were %d", k, before)
				}
				// Block 0 itself offered again is known.
				s, _ = e.start(chain.Config{Store: st})
				if r, err := s.TakeHeaders(e.ctx, 0, [][]byte{raw}); err != nil || r.Known != 1 || r.Added != 0 {
					t.Fatalf("block 0 again: %+v %v", r, err)
				}
			})
		}
	})
	// Headers 1.. attach to the stored block 0 (regtest: the test chain's).
	eachEnv(t, func(t *testing.T, e *env) {
		r, err := e.s.Latest(chain.HeaderName(0))
		if err != nil || r == nil {
			t.Fatal(r, err)
		}
		hl, _ := r.Link("header")
		v, _ := e.base.ChainView()
		g, _, _ := v.Get(hl.Bytes())
		v.Close()
		h1, h2 := e.c.Empty(), e.c.Empty()
		if r := e.headers(0, g, h1, h2); r.Known != 1 || r.Added != 2 || r.Tip != 2 {
			t.Fatalf("block 0 and a run after it %+v", r)
		}
		if f, err := e.s.Latest(chain.HeaderName(1)); err != nil || f == nil {
			t.Fatalf("header 1: %v", err)
		}
		hd, _ := block.NewHeaderFromBytes(h1)
		if hd.PrevHash.String() != chaintest.RegtestGenesis {
			t.Fatal("header 1 does not name block 0")
		}
	})
}

func TestHeaders(t *testing.T) {
	eachEnv(t, func(t *testing.T, e *env) {
		h1, h2, h3 := e.c.Empty(), e.c.Empty(), e.c.Empty()
		if r := e.headers(0, h1, h2, h3); r.Added != 3 || r.Tip != 3 {
			t.Fatalf("first run %+v", r)
		}
		if r := e.headers(1, h1, h2, h3); r.Known != 3 || r.Added != 0 {
			t.Fatalf("known %+v", r)
		}
		if _, err := e.s.TakeHeaders(e.ctx, 9, [][]byte{e.c.Empty()}); !errors.Is(err, chain.ErrUnconnected) {
			t.Fatalf("a run above the tip: %v", err)
		}
		bad := append([]byte(nil), h1...)
		binary.LittleEndian.PutUint32(bad[72:76], 0x03000001) // its bits: a target of 1, not met
		if _, err := e.s.TakeHeaders(e.ctx, 1, [][]byte{bad}); !errors.Is(err, chain.ErrHeader) {
			t.Fatalf("a bad header: %v", err)
		}
		if _, err := e.s.TakeHeaders(e.ctx, 1, [][]byte{h2, h1}); !errors.Is(err, chain.ErrHeader) {
			t.Fatalf("a run that does not link: %v", err)
		}
		// A branch from 1 as heavy as ours: ignored; heavier: taken, the replaced heights counted.
		e.c.Fork(1)
		f2, f3 := e.c.Empty(), e.c.Empty()
		if r := e.headers(2, f2, f3); r.Ignored != 2 || r.Tip != 3 {
			t.Fatalf("an equal branch %+v", r)
		}
		f4 := e.c.Empty()
		if r := e.headers(2, f2, f3, f4); r.Added != 3 || r.Replaced != 2 || r.Tip != 4 {
			t.Fatalf("a heavier branch %+v", r)
		}
		if tp := e.s.Tip(); tp.Height != 4 {
			t.Fatalf("tip %+v", tp)
		}
	})
}

// A submit's one write: the instance's entry and the chain part land together; the parent's proof is
// recorded, the spend is the output's fact, the new transaction is pending and handed to the
// broadcaster only after the save.
func TestCommit(t *testing.T) {
	eachEnv(t, func(t *testing.T, e *env) {
		f := e.funded(2)
		s := e.c.Spend(f, 0, 900, nil)
		x := e.check("a", beefOf(t, s))
		if _, ref := answerOf(x.reply); ref != nil {
			t.Fatalf("the check: %v", ref)
		}
		if len(e.broadcasts()) != 0 {
			t.Fatal("broadcast before any save")
		}
		n := e.logLen("a")
		r, err := e.commitOf("a", x)
		if err != nil {
			t.Fatal(err)
		}
		wantCommitted(t, r, s)
		if e.logLen("a") != n+1 {
			t.Fatal("the instance's entry was not written")
		}
		e.wantStatus(f, "mined")
		e.wantStatus(s, "pending")
		e.wantOutput(f, 0, "spent", s)
		sameIDs(t, "broadcast", e.broadcasts(), s)
		if !slices.Contains(e.firedNames(), chain.TxName(*s.TxID())) {
			t.Fatalf("fired %v", e.firedNames())
		}
		raw, err := e.s.Tx(e.ctx, *s.TxID())
		if err != nil || !bytes.Equal(raw.Bytes(), s.Bytes()) || raw.Inputs[0].SourceTransaction == nil {
			t.Fatalf("the held transaction: %v", err)
		}
		// The same BEEF again (another instance): already claimed by this same transaction.
		e.mustCommit("b", beefOf(t, s), s)
		e.wantStatus(s, "pending")
		if v, _ := e.s.Versions(chain.TxName(*s.TxID())); len(v) != 1 {
			t.Fatalf("%d versions of the status after the same BEEF twice", len(v))
		}
		// Another spend of the same output: the chain's refusal, nothing written.
		s2 := e.c.Spend(f, 0, 800, nil)
		e.boot("c")
		nc := e.logLen("c")
		r, err = e.commit("c", beefOf(t, s2))
		wantRefusal(t, r, err, "ERR_SPENT")
		if e.logLen("c") != nc || e.status(s2) != "" || e.holds(s2) {
			t.Fatal("a refused spend was written")
		}
		// A BEEF that does not verify.
		bad := e.c.Spend(f, 1, 900, nil)
		bad.Inputs[0].UnlockingScript = s2.Inputs[0].UnlockingScript
		r, err = e.commit("c", beefOf(t, bad))
		wantRefusal(t, r, err, "ERR_BEEF")
		r, err = e.commit("c", []byte("not a beef"))
		wantRefusal(t, r, err, "ERR_BEEF")
		if e.logLen("c") != nc {
			t.Fatal("a refused BEEF was written")
		}
	})
}

// G3: a commit naming a transaction is ONE write — the instance's entry with the chain's part — or
// nothing: a save that fails writes neither (no chain key, no block, no status, no hand-off); the save
// that lands writes both at once (before it neither is there; the chain's part is no write of its own:
// no Engine.ChainCommit).
func TestCommitIsOneWrite(t *testing.T) {
	eachEnv(t, func(t *testing.T, e *env) {
		f := e.funded(1)
		e.mustCommit("a", beefOf(t, f), f)
		s := e.c.Spend(f, 0, 900, nil)
		n := e.logLen("a")
		keys := e.chainKeys()
		commits := e.st.commits()
		e.st.setSave(func(set string) error {
			if set == "a" {
				return errDisk
			}
			return nil
		})
		_, err := e.commit("a", beefOf(t, s))
		e.st.setSave(nil)
		if !errors.Is(err, pool.ErrNotAppended) {
			t.Fatalf("a save that failed: %v", err)
		}
		if e.logLen("a") != n || e.chainKeys() != keys || e.status(s) != "" || e.holds(s) || len(e.broadcasts()) != 0 {
			t.Fatal("a commit whose save failed wrote something")
		}
		logOf := func() []byte {
			v, err := e.base.View("a")
			if err != nil {
				t.Fatal(err)
			}
			defer v.Close()
			p, _, _ := v.Pointer("log")
			return p
		}
		was := logOf()
		var during struct {
			log    []byte
			holds  bool
			status string
		}
		e.st.saveOnce("a", func() { during.log, during.holds, during.status = logOf(), e.holds(s), e.status(s) })
		e.mustCommit("a", beefOf(t, s), s)
		e.st.setSave(nil)
		if !bytes.Equal(during.log, was) || during.holds || during.status != "" {
			t.Fatalf("before the save: log moved %v, the chain holds it %v, status %q", !bytes.Equal(during.log, was), during.holds, during.status)
		}
		if bytes.Equal(logOf(), was) || !e.holds(s) || e.status(s) != "pending" || e.logLen("a") != n+1 {
			t.Fatal("after the save: not both written")
		}
		if e.st.commits() != commits {
			t.Fatalf("the commit made %d chain writes of its own", e.st.commits()-commits)
		}
	})
}

var errDisk = errors.New("disk on fire")

// G6: the module's reads add no store.Range to a commit's conditions (they are not the CHECK's reads
// of other sources): a CHECK of a submit notes no chain read, and chain facts written between its
// CHECK and its COMMIT — another transaction's commit, a new block, a fact of its own — refuse
// nothing: it is committed first time.
func TestModuleReadsAreNotChainRanges(t *testing.T) {
	eachEnv(t, func(t *testing.T, e *env) {
		f := e.funded(2)
		e.mustCommit("a", beefOf(t, f), f)
		a, b := e.c.Spend(f, 0, 900, nil), e.c.Spend(f, 1, 900, nil)
		x := e.check("a", beefOf(t, a))
		for _, r := range x.reply.Reads {
			if r.Source == store.ChainSource {
				t.Fatalf("a CHECK noted a chain read: %+v", r)
			}
		}
		e.mustCommit("b", beefOf(t, b), b)
		e.headers(e.c.Height()+1, e.c.Empty())
		rec := dagcbor.MustEncode(map[string]any{"kind": "event", "event": "chain/test/x", "app": "chain"})
		c, err := cid.V1Builder{Codec: cid.DagCBOR, MhType: 0x12}.Sum(rec)
		if err != nil {
			t.Fatal(err)
		}
		k := store.FactKey("chain/test/x", 1)
		if err := e.st.ChainCommit(store.ChainPart{Conds: []store.Cond{{Key: k, Absent: true}}, Puts: []store.KV{{Key: k, Value: dagcbor.MustEncode(c)}}, Blocks: []store.KV{{Key: c.Bytes(), Value: rec}}}); err != nil {
			t.Fatal(err)
		}
		r, err := e.commitOf("a", x)
		if err != nil {
			t.Fatal(err)
		}
		wantCommitted(t, r, a)
		if r.c.Reruns != 0 || r.c.Placed != 0 {
			t.Fatalf("refused by unrelated chain writes: %d reruns, %d placed", r.c.Reruns, r.c.Placed)
		}
		e.wantStatus(a, "pending")
		e.wantStatus(b, "pending")
	})
}

// Two spends of one output, each checked before either is saved: exactly one save holds; the other
// loses the chain's condition at the store (its COMMIT's part was made before the first landed: the
// kernel's `again`, one rerun), its CHECK again refuses ERR_SPENT, and nothing of it is written
// anywhere or broadcast.
func TestCommitRace(t *testing.T) {
	eachEnv(t, func(t *testing.T, e *env) {
		f := e.funded(1)
		s1, s2 := e.c.Spend(f, 0, 900, nil), e.c.Spend(f, 0, 800, nil)
		x1, x2 := e.check("a", beefOf(t, s1)), e.check("b", beefOf(t, s2))
		n := e.logLen("b")
		e.st.saveOnce("b", func() {
			if r, err := e.commitOf("a", x1); err != nil || r.refused != nil || r.c.Reruns != 0 {
				t.Errorf("the first save: %+v %v", r, err)
			}
		})
		r, err := e.commitOf("b", x2)
		e.st.setSave(nil)
		wantRefusal(t, r, err, "ERR_SPENT")
		if r.c.Reruns != 1 {
			t.Fatalf("the second save: %d reruns, want 1 (the store's refusal)", r.c.Reruns)
		}
		if e.logLen("b") != n || e.status(s2) != "" || e.holds(s2) {
			t.Fatal("the refused save wrote something")
		}
		e.wantOutput(f, 0, "spent", s1)
		sameIDs(t, "broadcast", e.broadcasts(), s1)
		// Many at once, each on an instance of its own: exactly one wins.
		g := e.funded(1)
		var xs []checked
		var txs []*transaction.Transaction
		for i := range 8 {
			s := e.c.Spend(g, 0, uint64(900-i), nil)
			txs = append(txs, s)
			xs = append(xs, e.check(fmt.Sprint("r", i), beefOf(t, s)))
		}
		var wg sync.WaitGroup
		var won sync.Map
		for i := range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				r, err := e.commitOf(fmt.Sprint("r", i), xs[i])
				switch {
				case err == nil && r.refused == nil:
					won.Store(i, true)
				case err == nil && r.code() == "ERR_SPENT":
				default:
					t.Errorf("claimant %d: %v %v", i, r.refused, err)
				}
			}()
		}
		wg.Wait()
		var winners []int
		won.Range(func(k, _ any) bool { winners = append(winners, k.(int)); return true })
		if len(winners) != 1 {
			t.Fatalf("%d claimants won one output", len(winners))
		}
		for i, s := range txs {
			if i != winners[0] && (e.status(s) != "" || e.holds(s)) {
				t.Fatalf("loser %d was written", i)
			}
		}
		e.wantOutput(g, 0, "spent", txs[winners[0]])
	})
}

// The same new transaction saved by two instances at once (the second's part made before the first
// landed): both saves hold (an output already claimed by this same transaction; no rerun), one status
// fact, one hand-off to the broadcaster.
func TestCommitSameTransactionRace(t *testing.T) {
	eachEnv(t, func(t *testing.T, e *env) {
		f := e.funded(1)
		s := e.c.Spend(f, 0, 900, nil)
		x1, x2 := e.check("a", beefOf(t, s)), e.check("b", beefOf(t, s))
		e.st.saveOnce("b", func() {
			if r, err := e.commitOf("a", x1); err != nil || r.refused != nil {
				t.Errorf("the first save: %+v %v", r, err)
			}
		})
		r, err := e.commitOf("b", x2)
		e.st.setSave(nil)
		if err != nil {
			t.Fatal(err)
		}
		wantCommitted(t, r, s)
		if r.c.Reruns != 0 {
			t.Fatalf("the same transaction's second save: %d reruns", r.c.Reruns)
		}
		if v, _ := e.s.Versions(chain.TxName(*s.TxID())); len(v) != 1 {
			t.Fatalf("%d status versions", len(v))
		}
		sameIDs(t, "hand-offs", e.broadcasts(), s)
	})
}

// A proof (the proof half of the old TestRejectAndProof; a rejection is the chain instance's, tested
// in the host): a child named with its held parent by txid alone is taken; a merkle path of the
// parent, once its header is ours, makes it mined; the child stays pending; a proof of one not held is
// ErrUnknown, a bad path ErrProof.
func TestOfferProof(t *testing.T) {
	eachEnv(t, func(t *testing.T, e *env) {
		f := e.funded(2)
		s := e.c.Spend(f, 0, 900, nil)
		e.mustCommit("a", beefOf(t, s), s)
		c := e.c.Spend(s, 0, 800, nil)
		e.mustCommit("a", txidOnly(t, c, s), c)
		e.wantStatus(c, "pending")
		e.headers(e.c.Height()+1, e.c.Mine(s))
		e.wantStatus(s, "pending") // the header alone: its proof not held
		if err := e.s.OfferProof(e.ctx, *s.TxID(), s.MerklePath.Bytes()); err != nil {
			t.Fatal(err)
		}
		e.wantStatus(s, "mined")
		e.wantStatus(c, "pending")
		e.wantOutput(f, 0, "spent", s)
		e.wantOutput(s, 0, "spent", c)
		if err := e.s.OfferProof(e.ctx, chainhash.Hash{1}, s.MerklePath.Bytes()); !errors.Is(err, chain.ErrUnknown) {
			t.Fatalf("proof of one not held: %v", err)
		}
		if err := e.s.OfferProof(e.ctx, *c.TxID(), s.MerklePath.Bytes()); !errors.Is(err, chain.ErrProof) {
			t.Fatalf("a path that does not cover it: %v", err)
		}
		if err := e.s.OfferProof(e.ctx, *c.TxID(), []byte{1, 2, 3}); !errors.Is(err, chain.ErrProof) {
			t.Fatalf("a malformed path: %v", err)
		}
	})
}

// A double spend is proven: a transaction mined elsewhere arrives proven by its BEEF, spending what
// a held pending one spends: never refused; it is mined, the other lost to it (the old "rejected,
// double-spent").
func TestProvenDoubleSpend(t *testing.T) {
	eachEnv(t, func(t *testing.T, e *env) {
		f := e.funded(1)
		s := e.c.Spend(f, 0, 900, nil)
		e.mustCommit("a", beefOf(t, s), s)
		w := e.c.Spend(f, 0, 800, nil)
		e.headers(e.c.Height()+1, e.c.Mine(w))
		e.mustCommit("b", beefOf(t, w), w)
		e.wantStatus(w, "mined")
		rs := e.wantStatus(s, "lost")
		if by, _ := rs.Link("by"); !by.Equals(chain.TxCID(*w.TxID())) {
			t.Fatalf("s %v", rs.Fields)
		}
		e.wantOutput(f, 0, "spent", w)
	})
}

// A reorg: what was mined under a replaced header goes back (pending, reorged) and is broadcast
// again; a commit whose part relied on a header replaced before it landed loses that condition at the
// store (one rerun) and its CHECK again refuses its BEEF (its BUMP's root is no longer ours).
func TestReorg(t *testing.T) {
	eachEnv(t, func(t *testing.T, e *env) {
		f := e.funded(2)
		base := e.c.Height()
		s := e.c.Spend(f, 0, 900, nil)
		e.mustCommit("a", beefOf(t, s), s)
		e.headers(base+1, e.c.Mine(s))
		if err := e.s.OfferProof(e.ctx, *s.TxID(), s.MerklePath.Bytes()); err != nil {
			t.Fatal(err)
		}
		e.wantStatus(s, "mined")
		g := e.c.Spend(f, 1, 900, nil)
		e.headers(base+2, e.c.Mine(g))
		x := e.check("b", beefOf(t, g))
		before := len(e.broadcasts())
		e.st.saveOnce("b", func() {
			e.c.Fork(base)
			if _, err := e.s.TakeHeaders(e.ctx, base+1, [][]byte{e.c.Empty(), e.c.Empty(), e.c.Empty()}); err != nil {
				t.Error(err)
			}
		})
		r, err := e.commitOf("b", x)
		e.st.setSave(nil)
		wantRefusal(t, r, err, "ERR_BEEF")
		if r.c.Reruns != 1 {
			t.Fatalf("a save relying on a replaced header: %d reruns, want 1", r.c.Reruns)
		}
		e.wantStatus(g, "")
		e.wantReorged(s)
		sameIDs(t, "broadcast after the reorg", e.broadcasts()[before:], s)
	})
}

// A save that marks a transaction mined relies on its header still being on our best chain even when
// the chain held its proof already (another transaction's path named it): its part (naming it mined)
// made before that header is replaced, saved after, is refused.
func TestCommitMinedOnHeldProofReliesOnItsHeader(t *testing.T) {
	eachEnv(t, func(t *testing.T, e *env) {
		f := e.funded(2)
		base := e.c.Height()
		s, g := e.c.Spend(f, 0, 900, nil), e.c.Spend(f, 1, 900, nil)
		e.headers(base+1, e.c.MineTogether(s, g))
		e.mustCommit("a", beefOf(t, s), s) // s's path names g too: g's proof is held, g is not
		root, _ := g.MerklePath.ComputeRoot(g.TxID())
		if p, err := e.s.Latest(fmt.Sprintf("chain/proven/%s/%s", g.TxID(), root)); err != nil || p == nil {
			t.Fatalf("g's proof is not held: %v", err)
		}
		e.wantStatus(g, "")
		x := e.check("b", beefOf(t, g))
		e.sw.noted()
		e.st.saveOnce("b", func() {
			_, _, parts := e.sw.noted()
			if len(parts) != 1 || !slices.Contains(parts[0], chain.TxName(*g.TxID())) {
				t.Errorf("g's part names %v", parts)
			}
			e.c.Fork(base)
			if _, err := e.s.TakeHeaders(e.ctx, base+1, [][]byte{e.c.Empty(), e.c.Empty()}); err != nil {
				t.Error(err)
			}
		})
		r, err := e.commitOf("b", x)
		e.st.setSave(nil)
		wantRefusal(t, r, err, "ERR_BEEF")
		if r.c.Reruns != 1 {
			t.Fatalf("a save marking g mined under a replaced header: %d reruns, want 1", r.c.Reruns)
		}
		e.wantStatus(g, "")
	})
}

// A part made while a transaction's held proof is under a root that is not ours yet says pending, and
// relies on the header at that height being still absent: whichever lands first, the transaction ends
// mined once that header is ours — the part first: the header's follow-on mines it; the header first
// (taken between the part and its save): the save loses that condition, and the CHECK and COMMIT
// again say mined.
func TestPartBeforeHeaderNeverLeavesProvenPending(t *testing.T) {
	for _, partFirst := range []bool{true, false} {
		t.Run(fmt.Sprintf("part first %v", partFirst), func(t *testing.T) {
			eachEnv(t, func(t *testing.T, e *env) {
				f := e.funded(2)
				e.mustCommit("a", beefOf(t, f), f)
				base := e.c.Height()
				s, g := e.c.Spend(f, 0, 900, nil), e.c.Spend(f, 1, 900, nil)
				beefS, beefG := txidOnly(t, s, f), txidOnly(t, g, f) // no proofs in them
				raw := e.c.MineTogether(s, g)                        // not taken yet
				e.mustCommit("a", beefS, s)
				if err := e.s.OfferProof(e.ctx, *s.TxID(), s.MerklePath.Bytes()); err != nil {
					t.Fatal(err) // s's path names g: g's proof is held under a root not ours yet
				}
				x := e.check("b", beefG)
				if partFirst {
					r, err := e.commitOf("b", x)
					if err != nil {
						t.Fatal(err)
					}
					wantCommitted(t, r, g)
					e.wantStatus(g, "pending")
					e.headers(base+1, raw)
				} else {
					e.st.saveOnce("b", func() {
						if _, err := e.s.TakeHeaders(e.ctx, base+1, [][]byte{raw}); err != nil {
							t.Error(err)
						}
					})
					r, err := e.commitOf("b", x)
					e.st.setSave(nil)
					if err != nil {
						t.Fatal(err)
					}
					wantCommitted(t, r, g)
					if r.c.Reruns != 1 {
						t.Fatalf("a part relying on an absent header, saved after it was taken: %d reruns, want 1", r.c.Reruns)
					}
					vs, _ := e.s.Versions(chain.TxName(*g.TxID()))
					if len(vs) != 1 {
						t.Fatalf("g: %d status versions (the refused part's pending landed?)", len(vs))
					}
				}
				e.wantStatus(g, "mined")
				e.wantStatus(s, "mined")
			})
		})
	}
}

// The reorg's guarantee: a header write states only headers; a save that marks a transaction mined
// relies on its header, so it lands before the header write — and the follow-on sends it back — or
// not at all (its part made before the header write, saved after: the store refuses it, one rerun);
// a part made after the header write reads the chain as it stands and never says mined under the
// replaced header.
func TestReorgRevertsCommitLandedDuringIt(t *testing.T) {
	for _, when := range []string{"before the header write", "part before, save after", "between the write and its follow-on"} {
		t.Run(when, func(t *testing.T) {
			eachEnv(t, func(t *testing.T, e *env) {
				f := e.funded(2)
				base := e.c.Height()
				g := e.c.Spend(f, 1, 900, nil)
				e.headers(base+1, e.c.Mine(g))
				x := e.check("a", beefOf(t, g)) // g proven by its BEEF at base+1
				var r result
				var err error
				ran := false
				commit := func() { ran = true; r, err = e.commitOf("a", x) }
				reorg := func() chain.HeadersResult {
					e.c.Fork(base)
					res, err := e.s.TakeHeaders(e.ctx, base+1, [][]byte{e.c.Empty(), e.c.Empty(), e.c.Empty()})
					if err != nil {
						t.Error(err)
					}
					return res
				}
				switch when {
				case "before the header write":
					e.st.at(1, commit, nil)
				case "between the write and its follow-on":
					e.st.at(2, commit, nil)
				case "part before, save after":
					e.st.saveOnce("a", func() {
						if res := reorg(); res.Replaced != 1 || res.Tip != base+3 {
							t.Errorf("reorg %+v", res)
						}
					})
					commit()
					e.st.setSave(nil)
				}
				if when != "part before, save after" {
					if res := reorg(); res.Replaced != 1 || res.Tip != base+3 {
						t.Fatalf("reorg %+v", res)
					}
				}
				if !ran {
					t.Fatal("the save did not run during the reorg")
				}
				switch when {
				case "before the header write":
					wantCommitted(t, r, g)
					if r.c.Reruns != 0 {
						t.Fatalf("a save before the header write: %d reruns", r.c.Reruns)
					}
					e.wantReorged(g)
				case "part before, save after":
					wantRefusal(t, r, err, "ERR_BEEF")
					if r.c.Reruns != 1 {
						t.Fatalf("a save after the header write: %d reruns, want 1", r.c.Reruns)
					}
					e.wantStatus(g, "")
				default:
					// The part made after the header write, from the chain as it stands: g's BUMP proves
					// nothing on our chain now and its BEEF carries no parent (go-sdk stops at a proven
					// transaction), so the module refuses it at COMMIT (ERR_HELD); no store race.
					wantRefusal(t, r, err, "ERR_HELD")
					if r.c.Reruns != 0 {
						t.Fatalf("%d reruns", r.c.Reruns)
					}
					e.wantStatus(g, "")
				}
				vs, _ := e.s.Versions(chain.TxName(*g.TxID()))
				for _, v := range vs {
					if h, _ := v.Uint("height"); v.Text("status") == "mined" && when != "before the header write" {
						t.Fatalf("g mined at %d under a replaced header: %v", h, v.Fields)
					}
				}
			})
		})
	}
}

// A follow-on that fails (the header write landed) stays owed: in this process it is written before the
// next header write; a stop there leaves it to the next start — mined under a replaced header: back;
// proven under a taken one: mined.
func TestOwedFollowOnIsWritten(t *testing.T) {
	for _, restart := range []bool{false, true} {
		t.Run(fmt.Sprintf("restart %v", restart), func(t *testing.T) {
			eachEnv(t, func(t *testing.T, e *env) {
				f := e.funded(2)
				e.mustCommit("a", beefOf(t, f), f)
				base := e.c.Height()
				g := e.c.Spend(f, 0, 900, nil)
				k := e.c.Spend(f, 1, 900, nil)
				e.headers(base+1, e.c.Mine(g))
				e.mustCommit("a", beefOf(t, g), g) // g mined at base+1
				e.mustCommit("a", txidOnly(t, k, f), k)
				e.c.Fork(base)
				forkRaw := e.c.Mine(k)
				if err := e.s.OfferProof(e.ctx, *k.TxID(), k.MerklePath.Bytes()); err != nil {
					t.Fatal(err) // k's proof held under the fork's root at base+1, not ours yet
				}
				e.wantStatus(g, "mined")
				e.wantStatus(k, "pending")
				e.st.at(2, nil, errHooked) // the follow-on's write fails
				if _, err := e.s.TakeHeaders(e.ctx, base+1, [][]byte{forkRaw, e.c.Empty()}); !errors.Is(err, errHooked) {
					t.Fatalf("the reorg: %v", err)
				}
				if tp := e.s.Tip(); tp.Height != base+2 {
					t.Fatalf("the headers were not taken: %+v", tp)
				}
				e.wantStatus(g, "mined") // owed
				e.wantStatus(k, "pending")
				if n, _ := e.s.Owed(); n != 1 {
					t.Fatalf("%d owed notes", n)
				}
				if restart {
					e.s = e.service()
				} else {
					e.headers(base+3, e.c.Empty())
				}
				e.wantReorged(g)
				e.wantStatus(k, "mined")
				if n, _ := e.s.Owed(); n != 0 {
					t.Fatalf("%d owed notes", n)
				}
			})
		})
	}
}

// G9: a header write whose follow-on did not run leaves the owed note in the chain area — o ‖
// "follow" ‖ 0 ‖ the tip fact's new version → {replaced, taken: [{height, root}]} — and a new service
// over the same store (a stop, then a start) writes the follow-on at Start and deletes the note.
func TestOwedNoteSurvivesStop(t *testing.T) {
	eachEnv(t, func(t *testing.T, e *env) {
		f := e.funded(1)
		base := e.c.Height()
		g := e.c.Spend(f, 0, 900, nil)
		e.headers(base+1, e.c.Mine(g))
		e.mustCommit("a", beefOf(t, g), g)
		e.wantStatus(g, "mined")
		gRoot, _ := g.MerklePath.ComputeRoot(g.TxID())
		e.c.Fork(base)
		r1, r2 := e.c.Empty(), e.c.Empty()
		e.st.at(2, nil, errHooked) // the follow-on's write fails: a stop before it
		if _, err := e.s.TakeHeaders(e.ctx, base+1, [][]byte{r1, r2}); !errors.Is(err, errHooked) {
			t.Fatalf("the reorg: %v", err)
		}
		if n, err := e.s.Owed(); err != nil || n != 1 {
			t.Fatalf("%d owed notes %v", n, err)
		}
		tips, _ := e.s.Versions(chain.TipName)
		key := chain.OwedKey(tips[len(tips)-1].Version)
		if want := binary.BigEndian.AppendUint64(append([]byte{'o'}, "follow\x00"...), tips[len(tips)-1].Version); !bytes.Equal(key, want) {
			t.Fatalf("the note's key %x, want %x", key, want)
		}
		note := func() ([]byte, bool) {
			v, err := e.base.ChainView()
			if err != nil {
				t.Fatal(err)
			}
			defer v.Close()
			b, ok, err := v.Key(key)
			if err != nil {
				t.Fatal(err)
			}
			return b, ok
		}
		b, ok := note()
		if !ok {
			t.Fatal("no note at its key")
		}
		m, err := dagcbor.Map(b)
		if err != nil {
			t.Fatal(err)
		}
		rep, _ := m["replaced"].([]any)
		tak, _ := m["taken"].([]any)
		if len(rep) != 1 || len(tak) != 2 {
			t.Fatalf("the note %v", m)
		}
		at := func(x any) (int64, []byte) {
			y, _ := x.(map[string]any)
			h, _ := y["height"].(int64)
			r, _ := y["root"].([]byte)
			return h, r
		}
		if h, r := at(rep[0]); h != int64(base+1) || !bytes.Equal(r, gRoot[:]) {
			t.Fatalf("replaced %v", rep)
		}
		hd1, _ := block.NewHeaderFromBytes(r1)
		hd2, _ := block.NewHeaderFromBytes(r2)
		if h, r := at(tak[0]); h != int64(base+1) || !bytes.Equal(r, hd1.MerkleRoot[:]) {
			t.Fatalf("taken %v", tak)
		}
		if h, r := at(tak[1]); h != int64(base+2) || !bytes.Equal(r, hd2.MerkleRoot[:]) {
			t.Fatalf("taken %v", tak)
		}
		e.wantStatus(g, "mined") // owed
		// The stop: a new service over the same store; its Start writes the follow-on.
		e.s = e.service()
		if n, err := e.s.Owed(); err != nil || n != 0 {
			t.Fatalf("%d owed notes after the start %v", n, err)
		}
		if _, ok := note(); ok {
			t.Fatal("the note was not deleted")
		}
		e.wantReorged(g)
	})
}

// A commit that relied on a lower header is not disturbed by new blocks on the tip: nothing it relies
// on is the tip (the blocks taken between its part and its save; no rerun).
func TestNewBlockDoesNotRefuseInFlightCommit(t *testing.T) {
	eachEnv(t, func(t *testing.T, e *env) {
		f := e.funded(4)
		e.mustCommit("a", beefOf(t, f), f)
		refused := 0
		for i := range 4 {
			g := e.c.Spend(f, uint32(i), 900, nil)
			if i%2 == 0 {
				e.headers(e.c.Height()+1, e.c.Mine(g)) // proven under a header we hold: mined
			}
			h := fmt.Sprint("p", i) // an instance of its own: only the chain can refuse it
			x := e.check(h, beefOf(t, g))
			e.st.saveOnce(h, func() { // new blocks on the tip meanwhile
				if _, err := e.s.TakeHeaders(e.ctx, e.c.Height()+1, [][]byte{e.c.Empty(), e.c.Empty()}); err != nil {
					t.Error(err)
				}
			})
			r, err := e.commitOf(h, x)
			e.st.setSave(nil)
			if err != nil {
				t.Fatal(err)
			}
			wantCommitted(t, r, g)
			refused += r.c.Reruns
			if i%2 == 0 {
				e.wantStatus(g, "mined")
			} else {
				e.wantStatus(g, "pending")
			}
		}
		if refused != 0 {
			t.Fatalf("%d of 4 in-flight commits refused by new blocks on the tip", refused)
		}
	})
}

// A heavier but shorter branch leaves our chain with no header above its tip: a commit that relied on
// a header there is refused (one rerun; its BUMP then proves nothing on our chain), a transaction
// mined there is put back by the follow-on, memory equals the store (and after a restart), and the
// chain grows back over those heights.
func TestShorterBranchDropsHeadersAboveItsTip(t *testing.T) {
	eachEnv(t, func(t *testing.T, e *env) {
		f := e.funded(2)
		e.mustCommit("a", beefOf(t, f), f)
		base := e.c.Height()
		g, k := e.c.Spend(f, 0, 900, nil), e.c.Spend(f, 1, 900, nil)
		e.headers(base+1, e.c.Empty(), e.c.Empty(), e.c.MineTogether(g, k)) // g and k at base+3
		e.mustCommit("a", beefOf(t, g), g)
		e.wantStatus(g, "mined")
		x := e.check("b", beefOf(t, k)) // in flight: k mined at base+3
		e.st.saveOnce("b", func() {
			e.c.Fork(base + 1)
			if r, err := e.s.TakeHeaders(e.ctx, base+2, [][]byte{e.c.Harder(0x1f7fffff)}); err != nil || r.Replaced != 2 || r.Tip != base+2 {
				t.Errorf("a heavier, shorter branch %+v %v", r, err)
			}
		})
		r, err := e.commitOf("b", x)
		e.st.setSave(nil)
		wantRefusal(t, r, err, "ERR_BEEF")
		if r.c.Reruns != 1 {
			t.Fatalf("a commit relying on the header above the new tip: %d reruns, want 1", r.c.Reruns)
		}
		e.wantStatus(k, "")
		e.wantReorged(g)
		memEqualsStore(t, e)
		e.s = e.service()
		memEqualsStore(t, e)
		if r := e.headers(base+3, e.c.Empty(), e.c.Empty()); r.Added != 2 || r.Tip != base+4 {
			t.Fatalf("growing back %+v", r)
		}
		if v, _ := chain.Mem(e.s).At(base + 3); v != 3 { // the header, "no header", the header
			t.Fatalf("the fact at base+3 is at version %d", v)
		}
		memEqualsStore(t, e)
		// Its BUMP is not our chain's: refused (as go-sdk and ts-sdk refuse a root not the chain's);
		// without it, the chain holds its proof under a root not ours: pending.
		r, err = e.commit("b", beefOf(t, k))
		wantRefusal(t, r, err, "ERR_BEEF")
		k.MerklePath = nil
		e.mustCommit("b", txidOnly(t, k, f), k)
		e.wantStatus(k, "pending")
	})
}

// Only a successful save is fired and broadcast; on start the pending are handed over again.
func TestBroadcastAfterSaveAndRefill(t *testing.T) {
	eachEnv(t, func(t *testing.T, e *env) {
		f := e.funded(2)
		s := e.c.Spend(f, 0, 900, nil)
		e.boot("a")
		e.st.setSave(func(set string) error {
			if set == "a" {
				return errDisk // the instance's save fails
			}
			return nil
		})
		_, err := e.commit("a", beefOf(t, s))
		e.st.setSave(nil)
		if !errors.Is(err, pool.ErrNotAppended) {
			t.Fatalf("a save that failed: %v", err)
		}
		if len(e.broadcasts()) != 0 || e.status(s) != "" || slices.Contains(e.firedNames(), chain.TxName(*s.TxID())) {
			t.Fatal("an unsaved transaction was broadcast, fired or written")
		}
		e.mustCommit("a", beefOf(t, s), s)
		s2 := e.c.Spend(f, 1, 900, nil)
		e.mustCommit("a", beefOf(t, s2), s2)
		var mu sync.Mutex
		var got []chainhash.Hash
		s3, err := e.start(chain.Config{Store: e.st, Broadcast: func(h chainhash.Hash) { mu.Lock(); got = append(got, h); mu.Unlock() }})
		if err != nil {
			t.Fatal(err)
		}
		n, err := s3.Refill(e.ctx)
		if err != nil || n != 2 {
			t.Fatalf("refill: %d %v", n, err)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(got) != 2 {
			t.Fatalf("refilled %v", got)
		}
	})
}

// Two different BEEFs carrying the same parent the chain does not hold yet, saved at once (the
// second's part made before the first landed): both written (no rerun), the parent held once.
func TestCommitSharedFreshParentRace(t *testing.T) {
	eachEnv(t, func(t *testing.T, e *env) {
		f := e.funded(1)
		p := e.c.Spend(f, 0, 900, nil)
		p.AddOutput(&transaction.TransactionOutput{Satoshis: 50, LockingScript: e.c.Lock})
		if err := p.Sign(); err != nil {
			t.Fatal(err)
		}
		c1, c2 := e.c.Spend(p, 0, 800, nil), e.c.Spend(p, 1, 40, nil)
		x1, x2 := e.check("a", beefOf(t, c1)), e.check("b", beefOf(t, c2))
		e.st.saveOnce("b", func() {
			if r, err := e.commitOf("a", x1); err != nil || r.refused != nil {
				t.Errorf("the first: %+v %v", r, err)
			}
		})
		r, err := e.commitOf("b", x2)
		e.st.setSave(nil)
		if err != nil {
			t.Fatal(err)
		}
		wantCommitted(t, r, c2)
		if r.c.Reruns != 0 {
			t.Fatalf("the second BEEF with the same fresh parent: %d reruns", r.c.Reruns)
		}
		for _, x := range []*transaction.Transaction{p, c1, c2} {
			if v, _ := e.s.Versions(chain.TxName(*x.TxID())); len(v) != 1 {
				t.Fatalf("%s: %d status versions", x.TxID(), len(v))
			}
		}
		e.wantOutput(f, 0, "spent", p)
		e.wantOutput(p, 0, "spent", c1)
		e.wantOutput(p, 1, "spent", c2)
	})
}

// The cache of validated txids (design-agreed-2026-12-05 section 2b, Q-F): a transaction's script work
// is done once — the module reports it verified, and a second check of it asks the set and reports
// nothing verified again — and every state check still runs on a hit: a spend of an output the chain
// now holds spent is refused even though its script work passed. A transaction that does not verify
// is never remembered.
func TestValidatedCache(t *testing.T) {
	eachEnv(t, func(t *testing.T, e *env) {
		f := e.funded(2)
		a, b := e.c.Spend(f, 0, 900, nil), e.c.Spend(f, 0, 800, nil)
		e.boot("x")
		e.sw.noted()
		e.check("x", beefOf(t, b))
		verified, _, _ := e.sw.noted()
		if !slices.Contains(verified, *b.TxID()) || !e.s.Validated(*b.TxID()) {
			t.Fatalf("the first check verified %v", verified)
		}
		x := e.check("x", beefOf(t, b))
		if _, ref := answerOf(x.reply); ref != nil {
			t.Fatal(ref)
		}
		verified, asked, _ := e.sw.noted()
		if slices.Contains(verified, *b.TxID()) || !slices.Contains(asked, *b.TxID()) {
			t.Fatalf("a hit verified again: verified %v, asked %v", verified, asked)
		}
		e.mustCommit("y", beefOf(t, a), a)
		e.sw.noted()
		r, err := e.commit("x", beefOf(t, b))
		wantRefusal(t, r, err, "ERR_SPENT")
		if verified, _, _ := e.sw.noted(); slices.Contains(verified, *b.TxID()) {
			t.Fatal("a hit verified again")
		}
		bad := e.c.Spend(f, 1, 700, nil)
		bad.Inputs[0].UnlockingScript = a.Inputs[0].UnlockingScript // another transaction's signature: the script fails
		r, err = e.commit("x", beefOf(t, bad))
		wantRefusal(t, r, err, "ERR_BEEF")
		if e.s.Validated(*bad.TxID()) {
			t.Fatal("a transaction that does not verify was remembered")
		}
	})
}

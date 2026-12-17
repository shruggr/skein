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
// the value's CID (DAG-CBOR, tag 42); every version kept, in order. The tip names its dag-cbor record
// {kind: event, event: chain/tip, app: chain, height, hash}; a header taken is named by its
// bitcoin-block CID, its 80 bytes the block, under chain/header/height/<height>,
// chain/header/hash/<hash> and chain/header/root/<root>.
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
		link := func(val []byte) cid.Cid {
			t.Helper()
			c, err := dagcbor.Decode(val)
			if err != nil {
				t.Fatal(err)
			}
			l, ok := c.(cid.Cid)
			if !ok {
				t.Fatalf("a fact's value is not a link: %v", c)
			}
			return l
		}
		tc := link(rows[1].Value)
		b, ok, err := v.Get(tc.Bytes())
		if err != nil || !ok || tc.Type() != cid.DagCBOR {
			t.Fatalf("the tip's record block %s: %v %v", tc, ok, err)
		}
		m, err := dagcbor.Map(b)
		if err != nil {
			t.Fatal(err)
		}
		last, _ := block.NewHeaderFromBytes(raws[1])
		if m["kind"] != "event" || m["event"] != chain.TipName || m["app"] != chain.App || m["height"] != int64(2) || m["hash"] != last.Hash().String() || len(m) != 5 {
			t.Fatalf("the tip's record %v", m)
		}
		// The header at 2: its three facts, each naming its bitcoin-block CID; its block its bytes.
		if chain.HeightName(2) != "chain/header/height/0000000002" {
			t.Fatal(chain.HeightName(2))
		}
		if chain.HashName(last.Hash()) != "chain/header/hash/"+last.Hash().String() || chain.RootName(last.MerkleRoot) != "chain/header/root/"+last.MerkleRoot.String() {
			t.Fatal(chain.HashName(last.Hash()), chain.RootName(last.MerkleRoot))
		}
		for _, name := range []string{chain.HeightName(2), chain.HashName(last.Hash()), chain.RootName(last.MerkleRoot)} {
			val, ok, err := v.Key(store.FactKey(name, 1))
			if err != nil || !ok {
				t.Fatalf("%s: %v %v", name, ok, err)
			}
			if hl := link(val); !hl.Equals(chain.HeaderCID(last.Hash())) || hl.Prefix().Codec != chain.CodecBitcoinBlock {
				t.Fatalf("%s names %s, want the header's bitcoin-block CID", name, hl)
			}
			if r, err := e.s.Latest(name); err != nil || r == nil || r.Version != 1 || r.Fields != nil {
				t.Fatalf("%s: %v %v", name, r, err)
			}
		}
		if raw, ok, err := v.Get(chain.HeaderCID(last.Hash()).Bytes()); err != nil || !ok || !bytes.Equal(raw, raws[1]) {
			t.Fatalf("the header block: %v %v", ok, err)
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
// block 0 stated as every header (its height, hash and root facts) and the tip at it, by the module at Start; from then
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
				s, err := e.start(chain.Config{Store: st, Network: n})
				if err != nil || s.Network() != n {
					t.Fatalf("New and Start: %v %v", s, err)
				}
				gh, err := chainhash.NewHashFromHex(want[n])
				if err != nil {
					t.Fatal(err)
				}
				if chain.HeightName(0) != "chain/header/height/0000000000" {
					t.Fatal(chain.HeightName(0))
				}
				r, err := s.Latest(chain.HeightName(0))
				if err != nil || r == nil || !r.CID.Equals(chain.HeaderCID(*gh)) || r.Version != 1 {
					t.Fatalf("block 0's fact: %v %v", r, err)
				}
				hl := r.CID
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
				g, err := block.NewHeaderFromBytes(raw)
				if err != nil || g.Hash().String() != want[n] {
					t.Fatalf("block 0's block is not the genesis: %v", err)
				}
				if fired := e.firedNames(); fmt.Sprint(fired) != fmt.Sprint([]string{chain.HashName(*gh), chain.RootName(g.MerkleRoot), chain.HeightName(0), chain.TipName}) {
					t.Fatalf("reported %v", fired)
				}
				for _, name := range []string{chain.HashName(*gh), chain.RootName(g.MerkleRoot)} {
					if r, err := s.Latest(name); err != nil || r == nil || !r.CID.Equals(hl) {
						t.Fatalf("%s: %v %v", name, r, err)
					}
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
		r, err := e.s.Latest(chain.HeightName(0))
		if err != nil || r == nil {
			t.Fatal(r, err)
		}
		g, err := e.s.Block(r.CID)
		if err != nil || g == nil {
			t.Fatal(g, err)
		}
		h1, h2 := e.c.Empty(), e.c.Empty()
		if r := e.headers(0, g, h1, h2); r.Known != 1 || r.Added != 2 || r.Tip != 2 {
			t.Fatalf("block 0 and a run after it %+v", r)
		}
		hd, _ := block.NewHeaderFromBytes(h1)
		if f, err := e.s.Latest(chain.HeightName(1)); err != nil || f == nil || !f.CID.Equals(chain.HeaderCID(hd.Hash())) {
			t.Fatalf("header 1: %v", err)
		}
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

// A submit's one write: the instance's entry and the chain part land together; the parent's proof
// (carried in the BEEF) is recorded, the new transaction held, unproven, and followed by the instance
// (chain/tx/<txid>, a typed BEEF), told to the broadcaster only after the save. A second spend of the
// same output while its first spender is unproven lands too (both are recorded; the proof decides);
// once a spender is proven, another spend of that output is the chain's refusal, nothing written.
func TestCommit(t *testing.T) {
	eachEnv(t, func(t *testing.T, e *env) {
		f := e.funded(2)
		fh := e.c.Height()
		s := e.c.Spend(f, 0, 900, nil)
		x := e.check("a", beefOf(t, s))
		if ref := refusedOf(x); ref != nil {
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
		e.wantProven(f, fh)
		e.wantUnproven(s)
		if !e.holds(s) {
			t.Fatal("s is not held")
		}
		e.wantSpend(f, 0, nil) // its spender unproven: no spend fact
		e.wantFollows("a", s)
		sameIDs(t, "broadcast", e.broadcasts(), s)
		if !slices.Contains(e.firedNames(), chain.ProofTxName(*f.TxID())) {
			t.Fatalf("fired %v", e.firedNames())
		}
		raw, err := e.s.Tx(e.ctx, *s.TxID())
		if err != nil || !bytes.Equal(raw.Bytes(), s.Bytes()) || raw.Inputs[0].SourceTransaction == nil {
			t.Fatalf("the held transaction: %v", err)
		}
		// The same BEEF again (another instance): it follows it too; nothing restated in the chain.
		e.mustCommit("b", beefOf(t, s), s)
		e.wantFollows("b", s)
		if v, _ := e.s.Versions(chain.ProofTxName(*f.TxID())); len(v) != 1 {
			t.Fatalf("%d versions of the parent's proof after the same BEEF twice", len(v))
		}
		// Another spend of the same output, its first spender unproven: it lands too.
		s2 := e.c.Spend(f, 0, 800, nil)
		e.mustCommit("c", beefOf(t, s2), s2)
		if !e.holds(s2) {
			t.Fatal("the second spender is not held")
		}
		e.wantFollows("c", s2)
		e.wantSpend(f, 0, nil)
		sameIDs(t, "broadcast", e.broadcasts(), s, s2)
		// s proven (its header, then its proof): a third spend of that output is the chain's refusal.
		e.headers(e.c.Height()+1, e.c.Mine(s))
		if err := e.s.OfferProof(e.ctx, *s.TxID(), s.MerklePath.Bytes()); err != nil {
			t.Fatal(err)
		}
		e.wantProven(s, e.c.Height())
		e.wantSpend(f, 0, s)
		s3 := e.c.Spend(f, 0, 700, nil)
		e.boot("d")
		nd := e.logLen("d")
		r, err = e.commit("d", beefOf(t, s3))
		wantRefusal(t, r, err, "ERR_SPENT")
		if e.logLen("d") != nd || e.holds(s3) || len(e.follows("d", s3)) != 0 {
			t.Fatal("a refused spend was written")
		}
		// A BEEF that does not verify.
		nc := e.logLen("c")
		bad := e.c.Spend(f, 1, 900, nil)
		bad.Inputs[0].UnlockingScript = s2.Inputs[0].UnlockingScript
		r, err = e.commit("c", beefOf(t, bad))
		wantRefusal(t, r, err, "ERR_BEEF")
		r, err = e.commit("c", []byte("not a beef"))
		wantRefusal(t, r, err, "ERR_BEEF")
		if e.logLen("c") != nc || e.holds(bad) {
			t.Fatal("a refused BEEF was written")
		}
	})
}

// G3: a commit naming a transaction is ONE write — the instance's entry with the chain's part — or
// nothing: a save that fails writes neither (no chain key, no block, no follow fact, no hand-off); the save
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
		if e.logLen("a") != n || e.chainKeys() != keys || e.followsIn("a", s) || e.holds(s) {
			t.Fatal("a commit whose save failed wrote something")
		}
		sameIDs(t, "told", e.broadcasts()) // nothing of s (f is proven: not the broadcaster's)
		logOf := func() []byte {
			v, err := e.base.View("a")
			if err != nil {
				t.Fatal(err)
			}
			defer v.Close()
			kvs, _ := v.Keys(append([]byte("vkernel/step"), 0), append([]byte("vkernel/step"), 1), 1, true)
			if len(kvs) == 0 {
				return nil
			}
			return kvs[0].Key // the newest step's key: a write that lands moves it
		}
		was := logOf()
		var during struct {
			log     []byte
			holds   bool
			follows bool
		}
		e.st.saveOnce("a", func() { during.log, during.holds, during.follows = logOf(), e.holds(s), e.followsIn("a", s) })
		e.mustCommit("a", beefOf(t, s), s)
		e.st.setSave(nil)
		if !bytes.Equal(during.log, was) || during.holds || during.follows {
			t.Fatalf("before the save: log moved %v, the chain holds it %v, followed %v", !bytes.Equal(during.log, was), during.holds, during.follows)
		}
		if bytes.Equal(logOf(), was) || !e.holds(s) || !e.followsIn("a", s) || e.logLen("a") != n+1 {
			t.Fatal("after the save: not both written")
		}
		if e.st.commits() != commits {
			t.Fatalf("the commit made %d chain writes of its own", e.st.commits()-commits)
		}
	})
}

var errDisk = errors.New("disk on fire")

// G6: the module's reads add no store.Range to a commit's conditions (a Range is a read of the
// instance's own keys; the chain area is read by no instance): chain facts written between a
// submit's view pass and its job's write — another transaction's commit, a new block, a fact of its own — refuse
// nothing: it is committed first time.
func TestModuleReadsAreNotChainRanges(t *testing.T) {
	eachEnv(t, func(t *testing.T, e *env) {
		f := e.funded(2)
		e.mustCommit("a", beefOf(t, f), f)
		a, b := e.c.Spend(f, 0, 900, nil), e.c.Spend(f, 1, 900, nil)
		x := e.check("a", beefOf(t, a))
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
		if r.c.Reruns != 0 {
			t.Fatalf("refused by unrelated chain writes: %d reruns", r.c.Reruns)
		}
		for _, x := range []struct {
			h  string
			tx *transaction.Transaction
		}{{"a", a}, {"b", b}} {
			if !e.holds(x.tx) || e.proven(x.tx) {
				t.Fatalf("%s: held %v, proven %v", x.tx.TxID(), e.holds(x.tx), e.proven(x.tx))
			}
			e.wantFollows(x.h, x.tx)
		}
	})
}

// Two spends of one output, each checked before either is saved (the second's part made before the
// first landed): neither spender is proven, so both saves hold (no rerun: an unproven spend is no
// condition of another), both are held and followed, both told to the broadcaster, and the chain names
// no spender of the output (the proof decides).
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
		if err != nil {
			t.Fatal(err)
		}
		wantCommitted(t, r, s2)
		if r.c.Reruns != 0 {
			t.Fatalf("the second save: %d reruns, want 0 (an unproven rival is no condition)", r.c.Reruns)
		}
		if e.logLen("b") != n+1 || !e.holds(s1) || !e.holds(s2) {
			t.Fatal("not both written")
		}
		e.wantFollows("a", s1)
		e.wantFollows("b", s2)
		e.wantSpend(f, 0, nil)
		sameIDs(t, "broadcast", e.broadcasts(), s1, s2)
		// Many at once, each on an instance of its own: every one lands.
		g := e.funded(1)
		var xs []checked
		var txs []*transaction.Transaction
		for i := range 8 {
			s := e.c.Spend(g, 0, uint64(900-i), nil)
			txs = append(txs, s)
			xs = append(xs, e.check(fmt.Sprint("r", i), beefOf(t, s)))
		}
		var wg sync.WaitGroup
		for i := range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				r, err := e.commitOf(fmt.Sprint("r", i), xs[i])
				if err != nil || r.refused != nil {
					t.Errorf("claimant %d: %v %v", i, r.refused, err)
				}
			}()
		}
		wg.Wait()
		for i, s := range txs {
			if !e.holds(s) {
				t.Fatalf("claimant %d was not written", i)
			}
			e.wantFollows(fmt.Sprint("r", i), s)
		}
		e.wantSpend(g, 0, nil)
	})
}

// The same new transaction saved by two instances at once (the second's part made before the first
// landed): both saves hold (the same writes made twice land as one: no rerun), the parent's proof
// stated once, both instances follow it, one hand-off to the broadcaster.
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
		if v, _ := e.s.Versions(chain.ProofTxName(*f.TxID())); len(v) != 1 {
			t.Fatalf("%d versions of the parent's proof", len(v))
		}
		if !e.holds(s) || e.proven(s) {
			t.Fatal("s is not held, unproven")
		}
		e.wantFollows("a", s)
		e.wantFollows("b", s)
		sameIDs(t, "hand-offs", e.broadcasts(), s)
	})
}

// A proof (the proof half of the old TestRejectAndProof; a rejection is the chain instance's, tested
// in the host): a child named with its held parent by txid alone is taken; a merkle path of the
// parent, once its header is ours, proves it (chain/proof/tx/<txid> and its spends); the child stays
// unproven (no spend fact of the parent's output); a proof of one not held is ErrUnknown, a bad path
// ErrProof.
func TestOfferProof(t *testing.T) {
	eachEnv(t, func(t *testing.T, e *env) {
		f := e.funded(2)
		s := e.c.Spend(f, 0, 900, nil)
		e.mustCommit("a", beefOf(t, s), s)
		c := e.c.Spend(s, 0, 800, nil)
		e.mustCommit("a", txidOnly(t, c, s), c)
		e.wantUnproven(c)
		e.wantFollows("a", c)
		e.headers(e.c.Height()+1, e.c.Mine(s))
		e.wantUnproven(s) // the header alone: its proof not held
		e.wantSpend(f, 0, nil)
		if err := e.s.OfferProof(e.ctx, *s.TxID(), s.MerklePath.Bytes()); err != nil {
			t.Fatal(err)
		}
		e.wantProven(s, e.c.Height())
		e.wantUnproven(c)
		e.wantSpend(f, 0, s)
		e.wantSpend(s, 0, nil)
		if b, err := e.s.Bump(e.ctx, *s.TxID()); err != nil || !bytes.Equal(b, s.MerklePath.Bytes()) {
			t.Fatalf("the BUMP proving s: %x %v", b, err)
		}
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

// A header write's save is reported with memory moved: s's proof recorded under its root first, the
// header's write states chain/proof/tx/<s>; the store reports that save on the committing goroutine,
// before the write returns. At that moment memory either holds the header or is held for the write
// (a reader waits), never readable without it; and the BUMP a reader told of the save asks for then
// (the chain-status service's proof message) is s's.
func TestHeaderSaveReportedWithMemoryMoved(t *testing.T) {
	eachEnv(t, func(t *testing.T, e *env) {
		f := e.funded(1)
		s := e.c.Spend(f, 0, 900, nil)
		e.mustCommit("a", beefOf(t, s), s)
		raw := e.c.Mine(s) // not taken yet
		height := e.c.Height()
		if err := e.s.OfferProof(e.ctx, *s.TxID(), s.MerklePath.Bytes()); err != nil {
			t.Fatal(err)
		}
		e.wantUnproven(s)
		name := chain.ProofTxName(*s.TxID())
		bumped := make(chan []byte, 1)
		var once sync.Once
		e.base.OnSave(func(sv store.Save) {
			for _, fa := range sv.Facts {
				if !fa.Chain || fa.Name != name {
					continue
				}
				once.Do(func() {
					if header, readable := chain.HeaderNow(e.s, height); readable && !header {
						t.Errorf("the save of %s reported with memory readable and no header at %d", name, height)
					}
					go func() {
						b, err := e.s.Bump(e.ctx, *s.TxID())
						if err != nil {
							t.Error(err)
						}
						bumped <- b
					}()
				})
			}
		})
		e.headers(height, raw)
		if b := <-bumped; !bytes.Equal(b, s.MerklePath.Bytes()) {
			t.Fatalf("the BUMP asked for at the save's report: %x", b)
		}
		e.wantProven(s, height)
	})
}

// A double spend is proven: a transaction mined elsewhere arrives proven by its BEEF, spending what
// a held unproven one spends: never refused; it is proven and names the output's spender; the
// unproven one stays held, unproven; a new spend of that output now is the chain's refusal.
func TestProvenDoubleSpend(t *testing.T) {
	eachEnv(t, func(t *testing.T, e *env) {
		f := e.funded(1)
		s := e.c.Spend(f, 0, 900, nil)
		e.mustCommit("a", beefOf(t, s), s)
		w := e.c.Spend(f, 0, 800, nil)
		e.headers(e.c.Height()+1, e.c.Mine(w))
		e.mustCommit("b", beefOf(t, w), w)
		e.wantProven(w, e.c.Height())
		e.wantSpend(f, 0, w)
		if !e.holds(s) || e.proven(s) {
			t.Fatal("s is not held, unproven")
		}
		s3 := e.c.Spend(f, 0, 700, nil)
		r, err := e.commit("c", beefOf(t, s3))
		wantRefusal(t, r, err, "ERR_SPENT")
		if e.holds(s3) || len(e.follows("c", s3)) != 0 {
			t.Fatal("a refused spend was written")
		}
	})
}

// A reorg: what was proven under a replaced header goes stale (its chain/proof/tx/<txid> and the spend
// it proved the zero hash, in the header write itself); a commit whose part relied on a header replaced
// before it landed loses that condition at the store (one rerun) and its view pass again refuses its
// BEEF (its BUMP's root is no longer ours).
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
		e.wantProven(s, base+1)
		e.wantSpend(f, 0, s)
		g := e.c.Spend(f, 1, 900, nil)
		e.headers(base+2, e.c.Mine(g))
		x := e.check("b", beefOf(t, g))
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
		if e.holds(g) || e.proven(g) || len(e.follows("b", g)) != 0 {
			t.Fatal("g was written")
		}
		e.wantStale(s)
		e.wantSpendZero(f, 0)
		if !e.holds(s) {
			t.Fatal("s is no longer held")
		}
	})
}

// A save that proves a transaction relies on its header still being on our best chain: s and g mined
// together; s's BEEF proves s (g, not held, gets no proof fact from s's path); g's own BEEF's part
// (proving g) made before that header is replaced, saved after, is refused: one rerun, and its view
// pass again refuses its BUMP.
func TestCommitMinedOnHeldProofReliesOnItsHeader(t *testing.T) {
	eachEnv(t, func(t *testing.T, e *env) {
		f := e.funded(2)
		base := e.c.Height()
		s, g := e.c.Spend(f, 0, 900, nil), e.c.Spend(f, 1, 900, nil)
		e.headers(base+1, e.c.MineTogether(s, g))
		e.mustCommit("a", beefOf(t, s), s)
		e.wantProven(s, base+1)
		root, _ := g.MerklePath.ComputeRoot(g.TxID())
		if p, err := e.s.Latest(proofRootName(*root, *g.TxID())); err != nil || p != nil {
			t.Fatalf("g, not held, has a proof under its root: %v %v", p, err)
		}
		e.wantUnproven(g)
		e.sw.noted()
		x := e.check("b", beefOf(t, g)) // its half handed back with the check, riding the save
		e.st.saveOnce("b", func() {
			_, _, parts := e.sw.noted()
			if len(parts) != 1 || !slices.Contains(parts[0], chain.ProofTxName(*g.TxID())) || !slices.Contains(parts[0], chain.SpendName(*f.TxID(), 1)) {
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
			t.Fatalf("a save proving g under a replaced header: %d reruns, want 1", r.c.Reruns)
		}
		if e.holds(g) || e.proven(g) {
			t.Fatal("g was written")
		}
		e.wantStale(s)
	})
}

// A held transaction's proof from another's path, and its header: whichever lands first, it ends
// proven once both are ours. s and g are held unproven (BEEFs naming their parent by txid alone); s's
// path covers g. The proof first: each held transaction it covers recorded under its root, not ours
// yet (neither proven); the header's write then proves both. The header first: the proof's write
// proves both at once. A part made meanwhile (k, spending g's output, its check before the header and
// its save after) relies on no header: it lands first time, unproven, and g ends proven.
func TestPartBeforeHeaderNeverLeavesProvenPending(t *testing.T) {
	for _, proofFirst := range []bool{true, false} {
		t.Run(fmt.Sprintf("proof first %v", proofFirst), func(t *testing.T) {
			eachEnv(t, func(t *testing.T, e *env) {
				f := e.funded(2)
				e.mustCommit("a", beefOf(t, f), f)
				base := e.c.Height()
				s, g := e.c.Spend(f, 0, 900, nil), e.c.Spend(f, 1, 900, nil)
				e.mustCommit("a", txidOnly(t, s, f), s) // not mined yet: no proofs in them
				e.mustCommit("a", txidOnly(t, g, f), g)
				raw := e.c.MineTogether(s, g) // not taken yet
				root, _ := s.MerklePath.ComputeRoot(s.TxID())
				offer := func() {
					t.Helper()
					if err := e.s.OfferProof(e.ctx, *s.TxID(), s.MerklePath.Bytes()); err != nil {
						t.Fatal(err)
					}
				}
				k := e.c.Spend(g, 0, 800, nil)
				x := e.check("a", txidOnly(t, k, g)) // a holds g: it may name it by txid alone
				if proofFirst {
					offer()
					for _, tx := range []*transaction.Transaction{s, g} {
						if p, err := e.s.Latest(proofRootName(*root, *tx.TxID())); err != nil || p == nil {
							t.Fatalf("%s: no proof under the root not ours yet: %v", tx.TxID(), err)
						}
						e.wantUnproven(tx)
					}
				}
				e.st.saveOnce("a", func() {
					if _, err := e.s.TakeHeaders(e.ctx, base+1, [][]byte{raw}); err != nil {
						t.Error(err)
					}
				})
				r, err := e.commitOf("a", x)
				e.st.setSave(nil)
				if err != nil {
					t.Fatal(err)
				}
				wantCommitted(t, r, k)
				if r.c.Reruns != 0 {
					t.Fatalf("a part relying on no header, saved after one was taken: %d reruns", r.c.Reruns)
				}
				if !proofFirst {
					e.wantUnproven(s) // the header alone
					e.wantUnproven(g)
					offer()
				}
				e.wantProven(s, base+1)
				e.wantProven(g, base+1)
				e.wantSpend(f, 0, s)
				e.wantSpend(f, 1, g)
				e.wantUnproven(k)
				e.wantSpend(g, 0, nil)
			})
		})
	}
}

// The reorg's guarantee: a save that proves a transaction relies on its header, so it lands before the
// header write — and that write states its proof stale — or not at all (its half made at the view pass,
// before the header write, saved after: the store refuses it, one rerun, and the view pass again reads
// the chain as it stands and never proves it under the replaced header).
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
					e.wantFollows("a", g)
					e.wantStale(g)
					e.wantSpendZero(f, 1)
				default:
					// The half was made at the view pass, before the header write; its save, after it,
					// relies on the replaced header: refused, one rerun, and the view pass again, from the
					// chain as it stands, refuses g's BUMP (its root is no header of ours now).
					wantRefusal(t, r, err, "ERR_BEEF")
					if r.c.Reruns != 1 {
						t.Fatalf("a save after the header write: %d reruns, want 1", r.c.Reruns)
					}
					if e.holds(g) || len(e.follows("a", g)) != 0 {
						t.Fatal("g was written")
					}
					if vs, _ := e.s.Versions(chain.ProofTxName(*g.TxID())); len(vs) != 0 {
						t.Fatalf("g proven under a replaced header: %v", vs)
					}
				}
				e.wantUnproven(g)
			})
		})
	}
}

// A follow-on that fails (the header write landed) stays owed: in this process it is written before the
// next header write; a stop there leaves it to the next start. k's proof under the fork's root is
// recorded between the header method's reads and its write (so the write does not prove it); g's
// proof under the replaced root, recorded before, the write itself states stale. The owed follow-on
// proves k.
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
				e.mustCommit("a", beefOf(t, g), g) // g proven at base+1
				e.mustCommit("a", txidOnly(t, k, f), k)
				e.c.Fork(base)
				forkRaw := e.c.Mine(k)
				e.wantProven(g, base+1)
				e.wantUnproven(k)
				ctx := chain.AfterOp(e.ctx, "headers", func() {
					// between the header method's reads and its write: k's proof, under the fork's root
					// at base+1 (not ours yet: recorded under it only); then, after the header write,
					// the follow-on's write fails
					if err := e.s.OfferProof(e.ctx, *k.TxID(), k.MerklePath.Bytes()); err != nil {
						t.Error(err)
					}
					e.st.at(2, nil, errHooked)
				})
				if _, err := e.s.TakeHeaders(ctx, base+1, [][]byte{forkRaw, e.c.Empty()}); !errors.Is(err, errHooked) {
					t.Fatalf("the reorg: %v", err)
				}
				if tp := e.s.Tip(); tp.Height != base+2 {
					t.Fatalf("the headers were not taken: %+v", tp)
				}
				e.wantStale(g)
				e.wantUnproven(k) // owed
				if n, _ := e.s.Owed(); n != 1 {
					t.Fatalf("%d owed notes", n)
				}
				if restart {
					e.s = e.service()
				} else {
					e.headers(base+3, e.c.Empty())
				}
				e.wantStale(g)
				e.wantProven(k, base+1)
				e.wantSpend(f, 1, k)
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
		e.wantProven(g, base+1)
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
		e.wantStale(g) // the header write's own
		// The stop: a new service over the same store; its Start writes the follow-on.
		e.s = e.service()
		if n, err := e.s.Owed(); err != nil || n != 0 {
			t.Fatalf("%d owed notes after the start %v", n, err)
		}
		if _, ok := note(); ok {
			t.Fatal("the note was not deleted")
		}
		e.wantStale(g)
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
				e.wantProven(g, g.MerklePath.BlockHeight)
				e.wantSpend(f, uint32(i), g)
			} else {
				e.wantUnproven(g)
				e.wantSpend(f, uint32(i), nil)
			}
			e.wantFollows(h, g)
		}
		if refused != 0 {
			t.Fatalf("%d of 4 in-flight commits refused by new blocks on the tip", refused)
		}
	})
}

// A heavier but shorter branch leaves our chain with no header above its tip (the bitcoin-block zero
// hash at those heights): a commit that relied on a header there is refused (one rerun; its BUMP then
// proves nothing on our chain), a transaction proven there goes stale in the same write, memory equals
// the store (and after a restart), and the chain grows back over those heights.
func TestShorterBranchDropsHeadersAboveItsTip(t *testing.T) {
	eachEnv(t, func(t *testing.T, e *env) {
		f := e.funded(2)
		e.mustCommit("a", beefOf(t, f), f)
		base := e.c.Height()
		g, k := e.c.Spend(f, 0, 900, nil), e.c.Spend(f, 1, 900, nil)
		e.headers(base+1, e.c.Empty(), e.c.Empty(), e.c.MineTogether(g, k)) // g and k at base+3
		e.mustCommit("a", beefOf(t, g), g)
		e.wantProven(g, base+3)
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
		if e.holds(k) || len(e.follows("b", k)) != 0 {
			t.Fatal("k was written")
		}
		e.wantStale(g)
		e.wantSpendZero(f, 0)
		if r, err := e.s.Latest(chain.HeightName(base + 3)); err != nil || r == nil || !r.CID.Equals(chain.ZeroBlock) {
			t.Fatalf("the fact above the new tip: %v %v, want the bitcoin-block zero hash", r, err)
		}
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
		// without it, held and unproven (g's path covered k when k was not held: no proof of k kept).
		r, err = e.commit("b", beefOf(t, k))
		wantRefusal(t, r, err, "ERR_BEEF")
		k.MerklePath = nil
		e.mustCommit("a", txidOnly(t, k, f), k) // a holds f: it may name it by txid alone
		e.wantUnproven(k)
		e.wantFollows("a", k)
	})
}

// Only a successful save is reported (the store's report: what the broadcaster and the followers are
// told): a failed save of a transaction reports nothing of it (no chain/tx, no proof of its parent);
// the same transaction saved reports its chain/tx.
func TestReportedOnlyAfterSave(t *testing.T) {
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
		if len(e.broadcasts()) != 0 || e.holds(s) || e.followsIn("a", s) || slices.Contains(e.firedNames(), chain.ProofTxName(*f.TxID())) {
			t.Fatal("an unsaved transaction was reported or written")
		}
		e.mustCommit("a", beefOf(t, s), s)
		sameIDs(t, "reported followed", e.broadcasts(), s)
		if !slices.Contains(e.firedNames(), chain.ProofTxName(*f.TxID())) {
			t.Fatalf("fired %v", e.firedNames())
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
			if !e.holds(x) || e.proven(x) {
				t.Fatalf("%s: held %v, proven %v", x.TxID(), e.holds(x), e.proven(x))
			}
		}
		if v, _ := e.s.Versions(chain.ProofTxName(*f.TxID())); len(v) != 1 {
			t.Fatalf("%d versions of f's proof", len(v))
		}
		e.wantFollows("a", c1)
		e.wantFollows("b", c2)
		e.wantSpend(f, 0, nil)
		e.wantSpend(p, 0, nil)
		e.wantSpend(p, 1, nil)
	})
}

// The cache of validated txids (design-agreed-2026-12-05 section 2b, Q-F): a transaction's script work
// is done once — the module reports it verified, and a second check of it asks the set and reports
// nothing verified again — and every state check still runs on a hit: a spend of an output whose
// spender the chain now holds proven is refused even though its script work passed. A transaction
// that does not verify is never remembered.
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
		if ref := refusedOf(x); ref != nil {
			t.Fatal(ref)
		}
		verified, asked, _ := e.sw.noted()
		if slices.Contains(verified, *b.TxID()) || !slices.Contains(asked, *b.TxID()) {
			t.Fatalf("a hit verified again: verified %v, asked %v", verified, asked)
		}
		e.headers(e.c.Height()+1, e.c.Mine(a))
		e.mustCommit("y", beefOf(t, a), a) // a proven: f.0's spender
		e.wantSpend(f, 0, a)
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

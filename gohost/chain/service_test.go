package chain

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	"github.com/bsv-blockchain/go-sdk/block"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/ipfs/go-cid"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/store"
	"github.com/shruggr/skein/gohost/store/mem"
	"github.com/shruggr/skein/gohost/store/pebble"
	"github.com/shruggr/skein/gohost/testsupport/chaintest"
)

// env: a chain service over a fresh store (both engines), a regtest chain made in the test, and what
// the service fired and handed to the broadcaster.
type env struct {
	t   *testing.T
	ctx context.Context
	st  store.Engine
	s   *Service
	c   *chaintest.Chain

	mu    sync.Mutex
	bc    []chainhash.Hash
	fired []string
	tip   map[string][]byte // each instance's log tip
}

func eachEngine(t *testing.T, f func(t *testing.T, e *env)) {
	for _, name := range []string{"mem", "pebble"} {
		t.Run(name, func(t *testing.T) {
			var st store.Engine
			if name == "mem" {
				st = mem.New()
			} else {
				p, err := pebble.Open(filepath.Join(t.TempDir(), "db"), pebble.Options{})
				if err != nil {
					t.Fatal(err)
				}
				st = p
			}
			t.Cleanup(func() { st.Close() })
			f(t, newEnv(t, st))
		})
	}
}

func newEnv(t *testing.T, st store.Engine) *env {
	e := &env{t: t, ctx: context.Background(), st: st, c: chaintest.New(t), tip: map[string][]byte{}}
	e.s = e.service()
	return e
}

func (e *env) service() *Service {
	s, err := New(Config{Store: e.st, Network: Regtest,
		Broadcast: func(h chainhash.Hash) { e.mu.Lock(); e.bc = append(e.bc, h); e.mu.Unlock() },
		Fired:     func(n []string) { e.mu.Lock(); e.fired = append(e.fired, n...); e.mu.Unlock() }})
	if err != nil {
		e.t.Fatal(err)
	}
	return s
}

func (e *env) broadcasts() []chainhash.Hash {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]chainhash.Hash(nil), e.bc...)
}

func (e *env) headers(from uint32, raws ...[]byte) HeadersResult {
	e.t.Helper()
	r, err := e.s.TakeHeaders(e.ctx, from, raws)
	if err != nil {
		e.t.Fatal(err)
	}
	return r
}

// funded: a funding transaction of n outputs, mined in the next block, the header taken.
func (e *env) funded(n int) *transaction.Transaction {
	e.t.Helper()
	f := e.c.Fund(n)
	e.headers(e.c.Height()+1, e.c.Mine(f))
	return f
}

func (e *env) status(tx *transaction.Transaction) string {
	e.t.Helper()
	r, err := e.s.Status(e.ctx, *tx.TxID())
	if err != nil {
		e.t.Fatal(err)
	}
	if r == nil {
		return ""
	}
	return r.text("status")
}

func (e *env) wantStatus(tx *transaction.Transaction, want string) *Record {
	e.t.Helper()
	r, err := e.s.Status(e.ctx, *tx.TxID())
	if err != nil {
		e.t.Fatal(err)
	}
	got := ""
	if r != nil {
		got = r.text("status")
	}
	if got != want {
		e.t.Fatalf("%s: status %q, want %q (%v)", tx.TxID(), got, want, r)
	}
	return r
}

func (e *env) wantOutput(src *transaction.Transaction, vout uint32, state string, by *transaction.Transaction) {
	e.t.Helper()
	r, err := e.s.Latest(OutputName(*src.TxID(), vout))
	if err != nil {
		e.t.Fatal(err)
	}
	if r == nil || r.text("state") != state || r.text("spentBy") != by.TxID().String() {
		e.t.Fatalf("output %s.%d: %v, want %s by %s", src.TxID(), vout, r, state, by.TxID())
	}
}

// entry: an open batch of instance h moving its log to a new entry.
func (e *env) entry(h string) store.Store {
	e.t.Helper()
	w, err := e.st.Writer(h)
	if err != nil {
		e.t.Fatal(err)
	}
	body := []byte(fmt.Sprintf("%s entry %d", h, len(e.tip[h])))
	c := cid.NewCidV1(cid.Raw, append([]byte{0}, body...)).Bytes()
	w.Begin()
	w.Put(c, body)
	w.SetPointer("log", c, e.tip[h])
	return w
}

// commit: the submit's one write at instance h: its entry and what the BEEF commits to the chain.
func (e *env) commit(h string, beef []byte) (*Prepared, *Refusal, error) {
	w := e.entry(h)
	tip, _, _ := w.Pointer("log")
	p, r, err := joinCommit(e.ctx, e.s, w, beef)
	if r == nil && err == nil {
		e.tip[h] = tip
	}
	return p, r, err
}

// joinCommit: the pool's join (pool/join.go) over a bare writer: the part added, the batch committed,
// and on success Saved.
func joinCommit(ctx context.Context, s *Service, w store.Store, beef []byte) (*Prepared, *Refusal, error) {
	p, r, err := s.Part(ctx, beef)
	if r != nil || err != nil {
		w.Rollback()
		return nil, r, err
	}
	if err := w.(store.Conditional).Chain(p.Part); err != nil {
		w.Rollback()
		return nil, nil, err
	}
	if err := w.Commit(); err != nil {
		return nil, nil, err
	}
	s.Saved(p)
	return p, nil, nil
}

func (e *env) mustCommit(h string, beef []byte) *Prepared {
	e.t.Helper()
	p, r, err := e.commit(h, beef)
	if r != nil || err != nil {
		e.t.Fatalf("commit at %s: %v %v", h, r, err)
	}
	return p
}

func (e *env) logTip(h string) []byte {
	e.t.Helper()
	v, err := e.st.View(h)
	if err != nil {
		e.t.Fatal(err)
	}
	defer v.Close()
	p, _, _ := v.Pointer("log")
	return p
}

func beefOf(t *testing.T, tx *transaction.Transaction) []byte { return chaintest.BEEF(t, tx) }

// txidOnly: tx's Atomic BEEF with each of the named transactions by txid alone.
func txidOnly(t *testing.T, tx *transaction.Transaction, held ...*transaction.Transaction) []byte {
	t.Helper()
	b, err := transaction.NewBeefFromTransaction(tx)
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range held {
		b.MakeTxidOnly(h.TxID())
	}
	out, err := b.AtomicBytes(tx.TxID())
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func wantRefusal(t *testing.T, r *Refusal, err error, code string) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	if r == nil || r.Code != code {
		t.Fatalf("refusal %v, want %s", r, code)
	}
}

func sameIDs(t *testing.T, what string, got []chainhash.Hash, want ...*transaction.Transaction) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s: %v, want %d", what, got, len(want))
	}
	for i := range got {
		if !got[i].IsEqual(want[i].TxID()) {
			t.Fatalf("%s[%d]: %s, want %s", what, i, got[i], want[i].TxID())
		}
	}
}

// The facts in the kernel's events layout: v ‖ name ‖ 0 ‖ 8-byte version → the record CID (DAG-CBOR),
// the record {kind: event, event, app: chain, …}; every version kept, in order.
func TestFactLayout(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *env) {
		raws := [][]byte{e.c.Empty(), e.c.Empty()}
		e.headers(0, raws...)
		v, err := e.st.ChainView()
		if err != nil {
			t.Fatal(err)
		}
		defer v.Close()
		// The tip's versions: 1 at block 0 (New), 2 at the run's last header.
		k := append(append([]byte{'v'}, TipName...), 0)
		rows, err := v.Keys(k, succ(k), 0, false)
		if err != nil || len(rows) != 2 {
			t.Fatalf("the tip's versions: %d %v", len(rows), err)
		}
		if want := binary.BigEndian.AppendUint64(append([]byte(nil), k...), 2); !bytes.Equal(rows[1].Key, want) {
			t.Fatalf("the tip's key %x, want %x", rows[1].Key, want)
		}
		c, err := dagcbor.Decode(rows[1].Value)
		if err != nil {
			t.Fatal(err)
		}
		b, ok, err := v.Get(c.(cid.Cid).Bytes())
		if err != nil || !ok {
			t.Fatalf("the record block: %v %v", ok, err)
		}
		m, _ := dagcbor.Map(b)
		if m["kind"] != "event" || m["event"] != TipName || m["app"] != App || m["height"] != int64(2) {
			t.Fatalf("the record %v", m)
		}
		e.headers(0, e.c.Empty())
		vs, err := e.s.Versions(TipName)
		if err != nil || len(vs) != 3 || vs[0].Version != 1 || vs[2].Version != 3 {
			t.Fatalf("versions %v %v", vs, err)
		}
		if h, _ := vs[0].uint("height"); h != 0 {
			t.Fatalf("the first tip %v", vs[0].Fields)
		}
		if h, _ := vs[2].uint("height"); h != 3 {
			t.Fatalf("the latest tip %v", vs[2].Fields)
		}
	})
}

// The chain holds its own block 0 (David, 2026-12-07): a new chain is made for a named network, its
// block 0 stated as every header (HeaderName(0)) and the tip at it; from then on the stored block 0
// says the network; another network named is refused and writes nothing; a store with no chain and
// no network named is refused and writes nothing.
func TestBlock0(t *testing.T) {
	want := map[Network]string{
		Main:    "000000000019d6689c085ae165831e934ff763ae46a2a6c172b3f1b60a8ce26f",
		Test:    "000000000933ea01ad0ee984209779baaec3ced90fa3f408719526f8d77f4943",
		Regtest: "0f9188f13cb7b2c71f2a335e3a4fc328bf5beb436012afca590b1a11466e2206",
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
	for _, n := range []Network{Main, Test, Regtest} {
		t.Run(string(n), func(t *testing.T) {
			st := mem.New()
			defer st.Close()
			if _, err := New(Config{Store: st}); !errors.Is(err, ErrNetwork) {
				t.Fatalf("no chain, no network: %v", err)
			}
			if _, err := New(Config{Store: st, Network: "mainnet"}); !errors.Is(err, ErrNetwork) {
				t.Fatalf("not a network: %v", err)
			}
			if k := keys(st); k != 0 {
				t.Fatalf("a refused New wrote %d keys", k)
			}
			var fired []string
			s, err := New(Config{Store: st, Network: n, Fired: func(ns []string) { fired = append(fired, ns...) }})
			if err != nil || s.Network() != n {
				t.Fatalf("New: %v %v", s, err)
			}
			if fmt.Sprint(fired) != fmt.Sprint([]string{HeaderName(0), TipName}) {
				t.Fatalf("fired %v", fired)
			}
			if HeaderName(0) != "chain/header/0000000000" {
				t.Fatal(HeaderName(0))
			}
			r, err := s.Latest(HeaderName(0))
			if err != nil || r == nil || r.text("hash") != want[n] || r.Version != 1 {
				t.Fatalf("block 0's fact: %v %v", r, err)
			}
			if h, _ := r.uint("height"); h != 0 {
				t.Fatalf("block 0's height %v", r.Fields)
			}
			raw, ok, err := func() (b []byte, ok bool, err error) {
				v, err := st.ChainView()
				if err != nil {
					return nil, false, err
				}
				defer v.Close()
				return v.Get(r.Fields["header"].(cid.Cid).Bytes())
			}()
			g, _ := n.genesis()
			if err != nil || !ok || !bytes.Equal(raw, g.Bytes()) {
				t.Fatalf("block 0's block: %v %v", ok, err)
			}
			if tp := s.Tip(); tp.Height != 0 || tp.Hash.String() != want[n] {
				t.Fatalf("a fresh chain's tip %+v", tp)
			}
			before := keys(st)
			// Opened again: none named → the stored one; the same named → it; another → refused.
			if s2, err := New(Config{Store: st}); err != nil || s2.Network() != n {
				t.Fatalf("again with none: %v", err)
			}
			if _, err := New(Config{Store: st, Network: n}); err != nil {
				t.Fatalf("again with %s: %v", n, err)
			}
			for _, o := range []Network{Main, Test, Regtest} {
				if o == n {
					continue
				}
				if _, err := New(Config{Store: st, Network: o}); !errors.Is(err, ErrNetwork) {
					t.Fatalf("a %s chain opened for %s: %v", n, o, err)
				}
			}
			if k := keys(st); k != before {
				t.Fatalf("the opens wrote: %d keys, were %d", k, before)
			}
			// Block 0 itself offered again is known; the run after it attaches.
			if r, err := s.TakeHeaders(context.Background(), 0, [][]byte{g.Bytes()}); err != nil || r.Known != 1 || r.Added != 0 {
				t.Fatalf("block 0 again: %+v %v", r, err)
			}
		})
	}
	// Headers 1.. attach to the stored block 0 (regtest: the test chain's).
	eachEngine(t, func(t *testing.T, e *env) {
		g, _ := Regtest.genesis()
		h1, h2 := e.c.Empty(), e.c.Empty()
		if r := e.headers(0, g.Bytes(), h1, h2); r.Known != 1 || r.Added != 2 || r.Tip != 2 {
			t.Fatalf("block 0 and a run after it %+v", r)
		}
		f, err := e.s.Latest(HeaderName(1))
		if err != nil || f == nil {
			t.Fatalf("header 1: %v", err)
		}
		hd, _ := block.NewHeaderFromBytes(h1)
		if !hd.PrevHash.IsEqual(ptr(g.Hash())) {
			t.Fatal("header 1 does not name block 0")
		}
	})
}

func TestHeaders(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *env) {
		h1, h2, h3 := e.c.Empty(), e.c.Empty(), e.c.Empty()
		if r := e.headers(0, h1, h2, h3); r.Added != 3 || r.Tip != 3 {
			t.Fatalf("first run %+v", r)
		}
		if r := e.headers(1, h1, h2, h3); r.Known != 3 || r.Added != 0 {
			t.Fatalf("known %+v", r)
		}
		if _, err := e.s.TakeHeaders(e.ctx, 9, [][]byte{e.c.Empty()}); !errors.Is(err, ErrUnconnected) {
			t.Fatalf("a run above the tip: %v", err)
		}
		bad := append([]byte(nil), h1...)
		binary.LittleEndian.PutUint32(bad[72:76], 0x03000001) // its bits: a target of 1, not met
		if _, err := e.s.TakeHeaders(e.ctx, 1, [][]byte{bad}); !errors.Is(err, ErrHeader) {
			t.Fatalf("a bad header: %v", err)
		}
		if _, err := e.s.TakeHeaders(e.ctx, 1, [][]byte{h2, h1}); !errors.Is(err, ErrHeader) {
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
	eachEngine(t, func(t *testing.T, e *env) {
		f := e.funded(2)
		s := e.c.Spend(f, 0, 900, nil)
		id, r, err := e.s.Validate(e.ctx, beefOf(t, s))
		if r != nil || err != nil || !id.IsEqual(s.TxID()) {
			t.Fatalf("validate: %s %v %v", id, r, err)
		}
		if len(e.broadcasts()) != 0 {
			t.Fatal("broadcast before any save")
		}
		p := e.mustCommit("a", beefOf(t, s))
		if !bytes.Equal(e.logTip("a"), e.tip["a"]) {
			t.Fatal("the instance's entry was not written")
		}
		e.wantStatus(f, "mined")
		e.wantStatus(s, "pending")
		e.wantOutput(f, 0, "spent", s)
		sameIDs(t, "broadcast", e.broadcasts(), s)
		if len(p.Fired) == 0 {
			t.Fatal("nothing fired")
		}
		raw, err := e.s.Tx(e.ctx, *s.TxID())
		if err != nil || !bytes.Equal(raw.Bytes(), s.Bytes()) || raw.Inputs[0].SourceTransaction == nil {
			t.Fatalf("the held transaction: %v", err)
		}
		// The same BEEF again (another instance): already claimed by this same transaction.
		e.mustCommit("b", beefOf(t, s))
		e.wantStatus(s, "pending")
		if v, _ := e.s.Versions(TxName(*s.TxID())); len(v) != 1 {
			t.Fatalf("%d versions of the status after the same BEEF twice", len(v))
		}
		// Another spend of the same output: the chain's refusal, nothing written.
		s2 := e.c.Spend(f, 0, 800, nil)
		_, r, err = e.s.Validate(e.ctx, beefOf(t, s2))
		wantRefusal(t, r, err, "ERR_SPENT")
		_, r, err = e.commit("c", beefOf(t, s2))
		wantRefusal(t, r, err, "ERR_SPENT")
		if e.logTip("c") != nil || e.status(s2) != "" {
			t.Fatal("a refused spend was written")
		}
		// A BEEF that does not verify.
		bad := e.c.Spend(f, 1, 900, nil)
		bad.Inputs[0].UnlockingScript = s2.Inputs[0].UnlockingScript
		_, r, err = e.s.Validate(e.ctx, beefOf(t, bad))
		wantRefusal(t, r, err, "ERR_BEEF")
		_, r, err = e.s.Validate(e.ctx, []byte("not a beef"))
		wantRefusal(t, r, err, "ERR_BEEF")
	})
}

// Two spends of one output, each checked before either is saved: exactly one save holds; the other is
// refused by the store, and nothing of it is written anywhere or broadcast.
func TestCommitRace(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *env) {
		f := e.funded(1)
		s1, s2 := e.c.Spend(f, 0, 900, nil), e.c.Spend(f, 0, 800, nil)
		p1, r1, err1 := e.s.Part(e.ctx, beefOf(t, s1))
		p2, r2, err2 := e.s.Part(e.ctx, beefOf(t, s2))
		if r1 != nil || r2 != nil || err1 != nil || err2 != nil {
			t.Fatalf("parts: %v %v %v %v", r1, r2, err1, err2)
		}
		w1, w2 := e.entry("a"), e.entry("b")
		w1.(store.Conditional).Chain(p1.Part)
		w2.(store.Conditional).Chain(p2.Part)
		if err := w1.Commit(); err != nil {
			t.Fatal(err)
		}
		e.s.Saved(p1)
		if err := w2.Commit(); !errors.Is(err, store.ErrRefused) {
			t.Fatalf("the second spend's save: %v", err)
		}
		if e.logTip("b") != nil || e.status(s2) != "" {
			t.Fatal("the refused save wrote something")
		}
		e.wantOutput(f, 0, "spent", s1)
		sameIDs(t, "broadcast", e.broadcasts(), s1)
		// Many at once, through the one call: exactly one wins.
		g := e.funded(1)
		var wg sync.WaitGroup
		var won sync.Map
		for i := 0; i < 8; i++ {
			wg.Add(1)
			s := e.c.Spend(g, 0, uint64(900-i), nil)
			beef := beefOf(t, s)
			go func() {
				defer wg.Done()
				w, _ := e.st.Writer(fmt.Sprint("r", i))
				w.Begin()
				c := cid.NewCidV1(cid.Raw, []byte{byte(i)}).Bytes()
				w.Put(c, []byte{byte(i)})
				w.SetPointer("log", c, nil)
				_, r, err := joinCommit(e.ctx, e.s, w, beef)
				switch {
				case r == nil && err == nil:
					won.Store(i, true)
				case r != nil && r.Code == "ERR_SPENT", errors.Is(err, store.ErrRefused):
				default:
					t.Errorf("claimant %d: %v %v", i, r, err)
				}
			}()
		}
		wg.Wait()
		n := 0
		won.Range(func(any, any) bool { n++; return true })
		if n != 1 {
			t.Fatalf("%d claimants won one output", n)
		}
	})
}

// The same new transaction saved by two instances at once: both saves hold (an output already
// claimed by this same transaction), one status fact, one hand-off to the broadcaster.
func TestCommitSameTransactionRace(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *env) {
		f := e.funded(1)
		s := e.c.Spend(f, 0, 900, nil)
		p1, _, err1 := e.s.Part(e.ctx, beefOf(t, s))
		p2, _, err2 := e.s.Part(e.ctx, beefOf(t, s))
		if err1 != nil || err2 != nil {
			t.Fatal(err1, err2)
		}
		w1, w2 := e.entry("a"), e.entry("b")
		w1.(store.Conditional).Chain(p1.Part)
		w2.(store.Conditional).Chain(p2.Part)
		if err := w1.Commit(); err != nil {
			t.Fatal(err)
		}
		if err := w2.Commit(); err != nil {
			t.Fatalf("the same transaction's second save: %v", err)
		}
		if v, _ := e.s.Versions(TxName(*s.TxID())); len(v) != 1 {
			t.Fatalf("%d status versions", len(v))
		}
		e.s.Saved(p1)
		e.s.Saved(p2)
		e.mu.Lock()
		n := len(e.bc)
		e.mu.Unlock()
		if n != 1 {
			t.Fatalf("%d hand-offs", n)
		}
	})
}

// A child named with its held parent by txid alone; the parent rejected (an attestation): the child
// follows, input-rejected; a proof of the parent overrides the attestation, the child is revived
// and broadcast again. A commit relying on a parent rejected after its part was made is refused.
func TestRejectAndProof(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *env) {
		f := e.funded(2)
		s := e.c.Spend(f, 0, 900, nil)
		e.mustCommit("a", beefOf(t, s))
		c := e.c.Spend(s, 0, 800, nil)
		beefC := txidOnly(t, c, s)
		if _, r, err := e.s.Validate(e.ctx, beefC); r != nil || err != nil {
			t.Fatalf("a child of a held parent named by txid alone: %v %v", r, err)
		}
		e.mustCommit("a", beefC)
		e.wantStatus(c, "pending")
		// A part made, then its parent rejected: the save is refused.
		g := e.c.Spend(f, 1, 900, nil)
		e.mustCommit("a", beefOf(t, g))
		gc := e.c.Spend(g, 0, 800, nil)
		pg, r, err := e.s.Part(e.ctx, txidOnly(t, gc, g))
		if r != nil || err != nil {
			t.Fatal(r, err)
		}
		if ok, err := e.s.Reject(e.ctx, *g.TxID(), "REJECTED"); err != nil || !ok {
			t.Fatalf("reject g: %v %v", ok, err)
		}
		w := e.entry("z")
		w.(store.Conditional).Chain(pg.Part)
		if err := w.Commit(); !errors.Is(err, store.ErrRefused) {
			t.Fatalf("a save relying on a parent rejected since: %v", err)
		}
		_, r, err = e.s.Validate(e.ctx, txidOnly(t, gc, g))
		wantRefusal(t, r, err, "ERR_HELD")
		// The attestation and its cascade.
		before := len(e.broadcasts())
		if ok, err := e.s.Reject(e.ctx, *s.TxID(), "REJECTED"); err != nil || !ok {
			t.Fatalf("reject s: %v %v", ok, err)
		}
		rs := e.wantStatus(s, "rejected")
		if rs.text("reason") != "REJECTED" {
			t.Fatalf("s %v", rs.Fields)
		}
		rc := e.wantStatus(c, "rejected")
		if rc.text("reason") != "input-rejected" || rc.text("by") != s.TxID().String() {
			t.Fatalf("c %v", rc.Fields)
		}
		e.wantOutput(f, 0, "rolledBack", s)
		// The proof overrides it.
		e.headers(e.c.Height()+1, e.c.Mine(s))
		if err := e.s.OfferProof(e.ctx, *s.TxID(), s.MerklePath.Bytes()); err != nil {
			t.Fatal(err)
		}
		e.wantStatus(s, "mined")
		e.wantStatus(c, "pending")
		e.wantOutput(f, 0, "spent", s)
		sameIDs(t, "broadcast after the proof", e.broadcasts()[before:], c)
		// Never rejected again: proven.
		if ok, _ := e.s.Reject(e.ctx, *s.TxID(), "REJECTED"); ok {
			t.Fatal("a proven transaction rejected")
		}
		if _, err := e.s.Reject(e.ctx, chainhash.Hash{1}, "REJECTED"); !errors.Is(err, ErrUnknown) {
			t.Fatalf("reject of one not held: %v", err)
		}
		if err := e.s.OfferProof(e.ctx, chainhash.Hash{1}, s.MerklePath.Bytes()); !errors.Is(err, ErrUnknown) {
			t.Fatalf("proof of one not held: %v", err)
		}
	})
}

// A double spend is proven: a transaction mined elsewhere arrives proven by its BEEF, spending what
// a held pending one spends: never refused; it is mined, the other rejected double-spent by it.
func TestProvenDoubleSpend(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *env) {
		f := e.funded(1)
		s := e.c.Spend(f, 0, 900, nil)
		e.mustCommit("a", beefOf(t, s))
		w := e.c.Spend(f, 0, 800, nil)
		e.headers(e.c.Height()+1, e.c.Mine(w))
		if _, r, err := e.s.Validate(e.ctx, beefOf(t, w)); r != nil || err != nil {
			t.Fatalf("a proven spend: %v %v", r, err)
		}
		e.mustCommit("b", beefOf(t, w))
		e.wantStatus(w, "mined")
		rs := e.wantStatus(s, "rejected")
		if rs.text("reason") != "double-spent" || rs.text("by") != w.TxID().String() {
			t.Fatalf("s %v", rs.Fields)
		}
		e.wantOutput(f, 0, "spent", w)
	})
}

// A reorg: what was mined under a replaced header is seen (reorged) and broadcast again; a part
// relying on a header replaced since is refused.
func TestReorg(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *env) {
		f := e.funded(2)
		base := e.c.Height()
		s := e.c.Spend(f, 0, 900, nil)
		e.mustCommit("a", beefOf(t, s))
		e.headers(base+1, e.c.Mine(s))
		if err := e.s.OfferProof(e.ctx, *s.TxID(), s.MerklePath.Bytes()); err != nil {
			t.Fatal(err)
		}
		e.wantStatus(s, "mined")
		// A transaction proven by its BEEF at the next height: its part made, then that header replaced.
		g := e.c.Spend(f, 1, 900, nil)
		e.headers(base+2, e.c.Mine(g))
		pg, r, err := e.s.Part(e.ctx, beefOf(t, g))
		if r != nil || err != nil {
			t.Fatal(r, err)
		}
		before := len(e.broadcasts())
		e.c.Fork(base)
		e.headers(base+1, e.c.Empty(), e.c.Empty(), e.c.Empty())
		rs := e.wantStatus(s, "seen")
		if rs.text("reason") != "reorged" {
			t.Fatalf("s %v", rs.Fields)
		}
		sameIDs(t, "broadcast after the reorg", e.broadcasts()[before:], s)
		w := e.entry("b")
		w.(store.Conditional).Chain(pg.Part)
		if err := w.Commit(); !errors.Is(err, store.ErrRefused) {
			t.Fatalf("a save relying on a replaced header: %v", err)
		}
	})
}

// A save that marks a transaction mined relies on its header still being on our best chain even when
// the chain held its proof already (another transaction's path named it): a part made before that header
// is replaced is refused.
func TestCommitMinedOnHeldProofReliesOnItsHeader(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *env) {
		f := e.funded(2)
		base := e.c.Height()
		s, g := e.c.Spend(f, 0, 900, nil), e.c.Spend(f, 1, 900, nil)
		e.headers(base+1, e.c.MineTogether(s, g))
		e.mustCommit("a", beefOf(t, s)) // s's path names g too: g's proof is held, g is not
		if err := e.s.read(func(tx *txn) error {
			p, err := e.s.provenAt(tx, *g.TxID())
			if err == nil && p == nil {
				err = errors.New("g's proof is not held")
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
		pg, r, err := e.s.Part(e.ctx, beefOf(t, g))
		if r != nil || err != nil {
			t.Fatal(r, err)
		}
		if !slices.Contains(pg.Fired, TxName(*g.TxID())) {
			t.Fatalf("g's part names %v", pg.Fired)
		}
		e.c.Fork(base)
		e.headers(base+1, e.c.Empty(), e.c.Empty())
		w := e.entry("b")
		w.(store.Conditional).Chain(pg.Part)
		if err := w.Commit(); !errors.Is(err, store.ErrRefused) {
			t.Fatalf("a save marking g mined under a replaced header: %v", err)
		}
		if st := e.status(g); st != "" {
			t.Fatalf("g: %q", st)
		}
	})
}

// A part made while a transaction's held proof is under a root that is not ours yet says pending, and
// relies on the header at that height being still absent: whichever lands first, the transaction ends
// mined once that header is ours — the part first: the header's follow-on mines it; the header first:
// the part is refused, and made again it says mined.
func TestPartBeforeHeaderNeverLeavesProvenPending(t *testing.T) {
	for _, partFirst := range []bool{true, false} {
		t.Run(fmt.Sprintf("part first %v", partFirst), func(t *testing.T) {
			eachEngine(t, func(t *testing.T, e *env) {
				f := e.funded(2)
				e.mustCommit("a", beefOf(t, f))
				base := e.c.Height()
				s, g := e.c.Spend(f, 0, 900, nil), e.c.Spend(f, 1, 900, nil)
				beefS, beefG := txidOnly(t, s, f), txidOnly(t, g, f) // no proofs in them
				raw := e.c.MineTogether(s, g)                        // not taken yet
				e.mustCommit("a", beefS)
				if err := e.s.OfferProof(e.ctx, *s.TxID(), s.MerklePath.Bytes()); err != nil {
					t.Fatal(err) // s's path names g: g's proof is held under a root not ours yet
				}
				pg, r, err := e.s.Part(e.ctx, beefG)
				if r != nil || err != nil {
					t.Fatal(r, err)
				}
				save := func() error {
					w := e.entry("b")
					w.(store.Conditional).Chain(pg.Part)
					return w.Commit()
				}
				if partFirst {
					if err := save(); err != nil {
						t.Fatal(err)
					}
					e.wantStatus(g, "pending")
					e.headers(base+1, raw)
				} else {
					e.headers(base+1, raw)
					if err := save(); !errors.Is(err, store.ErrRefused) {
						t.Fatalf("a part relying on an absent header, saved after it was taken: %v", err)
					}
					e.wantStatus(g, "")
					e.mustCommit("b", beefG)
				}
				e.wantStatus(g, "mined")
				e.wantStatus(s, "mined")
			})
		})
	}
}

// hooked: an engine whose n-th chain write alone (the service's own: Engine.ChainCommit) from now
// first runs before; then, with err, returns it instead of writing (land: after writing); then, when
// it wrote and succeeded, runs after.
type hooked struct {
	store.Engine
	n             int
	before, after func()
	err           error
	land          bool
}

var errHooked = errors.New("hooked: the write failed")

func (h *hooked) at(n int, before func(), err error) {
	h.n, h.before, h.after, h.err, h.land = n, before, nil, err, false
}

func (h *hooked) ChainCommit(p store.ChainPart) error {
	if h.n == 0 {
		return h.Engine.ChainCommit(p)
	}
	if h.n--; h.n > 0 {
		return h.Engine.ChainCommit(p)
	}
	if h.before != nil {
		h.before()
	}
	if h.err != nil && !h.land {
		return h.err
	}
	if err := h.Engine.ChainCommit(p); err != nil {
		return err
	}
	if h.err != nil {
		return h.err
	}
	if h.after != nil {
		h.after()
	}
	return nil
}

func hookedEnv(t *testing.T, e *env) *hooked {
	h := &hooked{Engine: e.st}
	e.st = h
	e.s = e.service()
	return h
}

// The reorg's guarantee: a header write states only headers; a save that marks a transaction mined
// relies on its header, so it lands either before the header write — and the follow-on sends it back —
// or not at all (refused after the header write, before the follow-on).
func TestReorgRevertsCommitLandedDuringIt(t *testing.T) {
	for _, n := range []int{1, 2} { // before the header write; between it and the follow-on
		t.Run(fmt.Sprintf("before write %d", n), func(t *testing.T) {
			eachEngine(t, func(t *testing.T, e *env) {
				h := hookedEnv(t, e)
				f := e.funded(2)
				base := e.c.Height()
				g := e.c.Spend(f, 1, 900, nil)
				e.headers(base+1, e.c.Mine(g))
				pg, r, err := e.s.Part(e.ctx, beefOf(t, g)) // g proven by its BEEF at base+1: mined
				if r != nil || err != nil {
					t.Fatal(r, err)
				}
				var saved error
				ran := false
				h.at(n, func() {
					ran = true
					w := e.entry("a")
					w.(store.Conditional).Chain(pg.Part)
					saved = w.Commit()
				}, nil)
				e.c.Fork(base)
				if r := e.headers(base+1, e.c.Empty(), e.c.Empty(), e.c.Empty()); r.Replaced != 1 || r.Tip != base+3 {
					t.Fatalf("reorg %+v", r)
				}
				if !ran {
					t.Fatal("the save did not run during the reorg")
				}
				if n == 1 {
					if saved != nil {
						t.Fatalf("a save before the header write: %v", saved)
					}
					if rs := e.wantStatus(g, "seen"); rs.text("reason") != "reorged" {
						t.Fatalf("g %v", rs.Fields)
					}
				} else {
					if !errors.Is(saved, store.ErrRefused) {
						t.Fatalf("a save after the header write: %v, want refused", saved)
					}
					e.wantStatus(g, "")
				}
			})
		})
	}
}

// A follow-on that fails (the header write landed) stays owed: in this process it is written before the
// next header write; a stop there leaves it to the next start, whose pass brings every held
// transaction in line — mined under a replaced header: back; proven under a taken one: mined.
func TestOwedFollowOnIsWritten(t *testing.T) {
	for _, restart := range []bool{false, true} {
		t.Run(fmt.Sprintf("restart %v", restart), func(t *testing.T) {
			eachEngine(t, func(t *testing.T, e *env) {
				h := hookedEnv(t, e)
				f := e.funded(2)
				e.mustCommit("a", beefOf(t, f))
				base := e.c.Height()
				g := e.c.Spend(f, 0, 900, nil)
				k := e.c.Spend(f, 1, 900, nil)
				e.headers(base+1, e.c.Mine(g))
				e.mustCommit("a", beefOf(t, g)) // g mined at base+1
				e.mustCommit("a", txidOnly(t, k, f))
				e.c.Fork(base)
				forkRaw := e.c.Mine(k)
				if err := e.s.OfferProof(e.ctx, *k.TxID(), k.MerklePath.Bytes()); err != nil {
					t.Fatal(err) // k's proof held under the fork's root at base+1, not ours yet
				}
				e.wantStatus(g, "mined")
				e.wantStatus(k, "pending")
				h.at(2, nil, errHooked) // the follow-on's write fails
				if _, err := e.s.TakeHeaders(e.ctx, base+1, [][]byte{forkRaw, e.c.Empty()}); !errors.Is(err, errHooked) {
					t.Fatalf("the reorg: %v", err)
				}
				if tp := e.s.Tip(); tp.Height != base+2 {
					t.Fatalf("the headers were not taken: %+v", tp)
				}
				e.wantStatus(g, "mined") // owed
				e.wantStatus(k, "pending")
				if restart {
					e.s = e.service()
				} else {
					e.headers(base+3, e.c.Empty())
				}
				if rs := e.wantStatus(g, "seen"); rs.text("reason") != "reorged" {
					t.Fatalf("g %v", rs.Fields)
				}
				e.wantStatus(k, "mined")
			})
		})
	}
}

// A commit that relied on a lower header is not disturbed by new blocks on the tip: nothing it relies
// on is the tip.
func TestNewBlockDoesNotRefuseInFlightCommit(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *env) {
		f := e.funded(4)
		e.mustCommit("a", beefOf(t, f))
		refused := 0
		for i := range 4 {
			g := e.c.Spend(f, uint32(i), 900, nil)
			if i%2 == 0 {
				e.headers(e.c.Height()+1, e.c.Mine(g)) // proven under a header we hold: mined
			}
			pg, r, err := e.s.Part(e.ctx, beefOf(t, g))
			if r != nil || err != nil {
				t.Fatal(r, err)
			}
			e.headers(e.c.Height()+1, e.c.Empty(), e.c.Empty()) // new blocks on the tip meanwhile
			w := e.entry(fmt.Sprint("p", i))                    // an instance of its own: only the chain can refuse it
			w.(store.Conditional).Chain(pg.Part)
			if err := w.Commit(); errors.Is(err, store.ErrRefused) {
				refused++
			} else if err != nil {
				t.Fatal(err)
			}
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
// a header there is refused, a transaction mined there is put back by the follow-on, memory equals the
// store (and after a restart), and the chain grows back over those heights.
func TestShorterBranchDropsHeadersAboveItsTip(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *env) {
		f := e.funded(2)
		e.mustCommit("a", beefOf(t, f))
		base := e.c.Height()
		g, k := e.c.Spend(f, 0, 900, nil), e.c.Spend(f, 1, 900, nil)
		e.headers(base+1, e.c.Empty(), e.c.Empty(), e.c.MineTogether(g, k)) // g and k at base+3
		e.mustCommit("a", beefOf(t, g))
		e.wantStatus(g, "mined")
		pk, r, err := e.s.Part(e.ctx, beefOf(t, k)) // in flight: k mined at base+3
		if r != nil || err != nil {
			t.Fatal(r, err)
		}
		e.c.Fork(base + 1)
		if r := e.headers(base+2, e.c.Harder(0x1f7fffff)); r.Replaced != 2 || r.Tip != base+2 {
			t.Fatalf("a heavier, shorter branch %+v", r)
		}
		w := e.entry("b")
		w.(store.Conditional).Chain(pk.Part)
		if err := w.Commit(); !errors.Is(err, store.ErrRefused) {
			t.Fatalf("a commit relying on the header above the new tip: %v", err)
		}
		e.wantStatus(k, "")
		if rs := e.wantStatus(g, "seen"); rs.text("reason") != "reorged" {
			t.Fatalf("g %v", rs.Fields)
		}
		memEqualsStore(t, e)
		e.s = e.service()
		memEqualsStore(t, e)
		if r := e.headers(base+3, e.c.Empty(), e.c.Empty()); r.Added != 2 || r.Tip != base+4 {
			t.Fatalf("growing back %+v", r)
		}
		if v := e.s.mem.hs[base+3].version; v != 3 { // the header, "no header", the header
			t.Fatalf("the fact at base+3 is at version %d", v)
		}
		memEqualsStore(t, e)
		e.mustCommit("b", beefOf(t, k)) // its proof is not our chain's: pending
		e.wantStatus(k, "pending")
	})
}

// Only a successful save is fired and broadcast; on start the pending and seen are handed over again.
func TestBroadcastAfterSaveAndRefill(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *env) {
		f := e.funded(2)
		s := e.c.Spend(f, 0, 900, nil)
		w := e.entry("a")
		w.SetPointer("log", []byte("x"), []byte("not the tip")) // the instance's own safeguard fails
		if _, _, err := joinCommit(e.ctx, e.s, w, beefOf(t, s)); !errors.Is(err, store.ErrPointerMoved) {
			t.Fatalf("a save whose log moved: %v", err)
		}
		if len(e.broadcasts()) != 0 || e.status(s) != "" {
			t.Fatal("an unsaved transaction was broadcast or written")
		}
		e.mustCommit("a", beefOf(t, s))
		s2 := e.c.Spend(f, 1, 900, nil)
		e.mustCommit("a", beefOf(t, s2))
		e2 := &env{t: t, ctx: e.ctx, st: e.st, c: e.c, tip: e.tip}
		e2.s = e2.service()
		n, err := e2.s.Refill(e.ctx)
		if err != nil || n != 2 {
			t.Fatalf("refill: %d %v", n, err)
		}
		got := e2.broadcasts()
		if len(got) != 2 {
			t.Fatalf("refilled %v", got)
		}
	})
}

// Two different BEEFs carrying the same parent the chain does not hold yet, saved at once: both
// written, the parent held once.
func TestCommitSharedFreshParentRace(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *env) {
		f := e.funded(1)
		p := e.c.Spend(f, 0, 900, nil)
		p.AddOutput(&transaction.TransactionOutput{Satoshis: 50, LockingScript: e.c.Lock})
		if err := p.Sign(); err != nil {
			t.Fatal(err)
		}
		c1, c2 := e.c.Spend(p, 0, 800, nil), e.c.Spend(p, 1, 40, nil)
		p1, r1, err1 := e.s.Part(e.ctx, beefOf(t, c1))
		p2, r2, err2 := e.s.Part(e.ctx, beefOf(t, c2))
		if r1 != nil || r2 != nil || err1 != nil || err2 != nil {
			t.Fatalf("parts: %v %v %v %v", r1, r2, err1, err2)
		}
		w1, w2 := e.entry("a"), e.entry("b")
		w1.(store.Conditional).Chain(p1.Part)
		w2.(store.Conditional).Chain(p2.Part)
		if err := w1.Commit(); err != nil {
			t.Fatal(err)
		}
		if err := w2.Commit(); err != nil {
			t.Fatalf("the second BEEF with the same fresh parent: %v", err)
		}
		for _, x := range []*transaction.Transaction{p, c1, c2} {
			if v, _ := e.s.Versions(TxName(*x.TxID())); len(v) != 1 {
				t.Fatalf("%s: %d status versions", x.TxID(), len(v))
			}
		}
		e.wantOutput(f, 0, "spent", p)
		e.wantOutput(p, 0, "spent", c1)
		e.wantOutput(p, 1, "spent", c2)
	})
}

// The cache of validated txids (design-agreed-2026-12-05 section 2b): a transaction's script work is
// done once — a second check of it runs no spv.Verify — and every state check still runs on a hit: a
// spend of an output the chain now holds spent is refused even though its script work passed. A
// transaction that does not verify is never remembered.
func TestValidatedCache(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *env) {
		f := e.funded(2)
		a, b := e.c.Spend(f, 0, 900, nil), e.c.Spend(f, 0, 800, nil)
		if _, r, err := e.s.Validate(e.ctx, beefOf(t, b)); r != nil || err != nil {
			t.Fatal(r, err)
		}
		n := e.s.verifies.Load()
		if _, r, err := e.s.Validate(e.ctx, beefOf(t, b)); r != nil || err != nil || e.s.verifies.Load() != n {
			t.Fatalf("%v %v: %d verifies, want %d", r, err, e.s.verifies.Load(), n)
		}
		e.mustCommit("x", beefOf(t, a))
		_, r, err := e.s.Validate(e.ctx, beefOf(t, b))
		wantRefusal(t, r, err, "ERR_SPENT")
		if e.s.verifies.Load() != n {
			t.Fatal("a hit verified again")
		}
		bad := e.c.Spend(f, 1, 700, nil)
		bad.Inputs[0].UnlockingScript = bad.Inputs[0].UnlockingScript.Slice(0, 1) // the signature cut: the txid changes, the script fails
		_, r, err = e.s.Validate(e.ctx, beefOf(t, bad))
		wantRefusal(t, r, err, "ERR_BEEF")
		if e.s.seen.has(*bad.TxID()) {
			t.Fatal("a transaction that does not verify was remembered")
		}
	})
}

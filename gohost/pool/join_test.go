package pool

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/ipfs/go-cid"

	"github.com/shruggr/skein/gohost/chain"
	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/kernel"
	"github.com/shruggr/skein/gohost/store"
	"github.com/shruggr/skein/gohost/testsupport/chaintest"
	"github.com/shruggr/skein/gohost/testsupport/imagetest"
)

// bootTxstatus: instance h made from the default image with the chain slice's fixture app txstatus
// (kernel-zig/test/call/txstatus) installed, through Pool.Image (the {image} arrival, its given
// side the walked blobs and the boot input object).
func bootTxstatus(t testing.TB, p *Pool, s store.Engine, h string) {
	t.Helper()
	given := map[string][]byte{}
	img := walk(t, given, filepath.Join(root, "images", "default"))
	img = append(img, map[string]any{"path": "etc/apps.json", "mode": "100644", "blob": gitBlob(given, []byte(`{"install": ["../txstatus"]}`))})
	img, kern := imagetest.WithKernel(given, img) // the shipped kernel, as the stock host adds it
	app := walk(t, given, filepath.Join(root, "kernel-zig", "test", "call", "txstatus"))
	out, err := p.Image(context.Background(), h, kern, given, bootInput(t, given, img, map[string]any{"../txstatus": app}, h), time.Unix(1764547200, 0))
	if err != nil || !out.Wrote {
		t.Fatalf("not made: %+v %s %v", out, bodyOf(out.Response), err)
	}
}

// chainEnv: a chain service on s (regtest), its module on e's runtime, and a pool over it (its Chain
// the service, or what wrap makes of it), the chain started (block 0 written); a chain made in the
// test, one funding transaction of n outputs mined and its header taken.
func chainEnv(t testing.TB, e *kernel.Engine, s store.Engine, n int, wrap func(*chain.Service) Chain, c Config) (*chain.Service, *Pool, *recorder, *chaintest.Chain, *transaction.Transaction) {
	t.Helper()
	svc, err := chain.New(chain.Config{Store: s, Network: chain.Regtest, Runtime: e.Runtime()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { svc.Close() })
	c.Chain = svc
	if wrap != nil {
		c.Chain = wrap(svc)
	}
	p, rec := newPool(t, e, s, c)
	ctx := context.Background()
	if err := svc.Start(ctx); err != nil {
		t.Fatal(err)
	}
	ch := chaintest.New(t)
	f := ch.Fund(n)
	if _, err := svc.TakeHeaders(ctx, ch.Height()+1, [][]byte{ch.Mine(f)}); err != nil {
		t.Fatal(err)
	}
	return svc, p, rec, ch, f
}

func statusOf(t testing.TB, svc *chain.Service, tx *transaction.Transaction) any {
	t.Helper()
	r, err := svc.Status(context.Background(), *tx.TxID())
	if err != nil {
		t.Fatal(err)
	}
	if r == nil {
		return nil
	}
	return r.Fields["status"]
}

// The chain at the pool (kernel-app section 6; design-agreed-2026-12-05 section 2b; plan-ka-stage5
// section 0): the fixture app's submit is checked in its call (kernel.beef: the chain's one host
// function, its whole half kept with the call) and its write is ONE write of the admitting step and
// that half (the join). A second spend of the same output, passed before the first was written,
// loses the chain's condition at its write (the output its half read unspent is spent): refused,
// its call runs again and the chain, reading as it stands, refuses it with ERR_SPENT naming the
// spender; nothing of its call is written, its transaction's blocks included; the chain holds
// nothing of it. A transaction the chain already holds spent is refused at the view pass. The
// chain's fact of the first is there to read by name.
func TestJoin(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		eachStore(t, func(t *testing.T, s store.Engine) {
			ctx := context.Background()
			svc, p, _, c, f := chainEnv(t, e, s, 1, nil, Config{})
			bootTxstatus(t, p, s, "ts")
			a, b := c.Spend(f, 0, 900, nil), c.Spend(f, 0, 800, nil)
			ba, bb := chaintest.BEEF(t, a), chaintest.BEEF(t, b)
			n0 := logLen(t, p, "ts")
			var ca, cb Entered
			if err := p.Job(ctx, "ts", func(w *Writer) error {
				aa, ab := request("/txstatus/submit", ba), request("/txstatus/submit", bb)
				ra := checkW(t, w, aa)
				rb := checkW(t, w, ab)
				var err error
				if ca, err = commitIn(w, aa, ra); err != nil {
					return err
				}
				cb, err = commitIn(w, ab, rb)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			ans := answered(t, p, "ts", ca)
			if ans["status"] != int64(200) {
				t.Fatalf("%v", ans)
			}
			if body := asMap(t, mustDecode(t, ans["body"].([]byte))); body["txid"] != a.TxID().String() {
				t.Fatalf("%v", body)
			}
			// b's half read the output unspent; a spent it: b's write lost that condition (refused),
			// its call ran again and the chain refused it, ERR_SPENT naming a.
			ref := refusedOf(cb)
			if cb.Reruns != 1 || ref["status"] != int64(409) || ref["code"] != "ERR_SPENT" || !strings.Contains(ref["reason"].(string), a.TxID().String()) {
				t.Fatalf("%d reruns: %v", cb.Reruns, ref)
			}
			if n := logLen(t, p, "ts"); n != n0+1 {
				t.Fatalf("log %d, want %d", n, n0+1)
			}
			// The whole call dropped, blocks included; the chain holds nothing of b.
			v, err := s.View("ts")
			if err != nil {
				t.Fatal(err)
			}
			defer v.Close()
			if ok, _ := v.Has(chain.TxCID(*a.TxID()).Bytes()); !ok {
				t.Fatal("the committed submit's transaction is not in the instance")
			}
			if ok, _ := v.Has(chain.TxCID(*b.TxID()).Bytes()); ok {
				t.Fatal("the refused submit's transaction was written")
			}
			cv, err := s.ChainView()
			if err != nil {
				t.Fatal(err)
			}
			defer cv.Close()
			if ok, _ := cv.Has(chain.TxCID(*a.TxID()).Bytes()); !ok {
				t.Fatal("the chain does not hold the committed transaction")
			}
			if ok, _ := cv.Has(chain.TxCID(*b.TxID()).Bytes()); ok {
				t.Fatal("the chain holds the refused transaction")
			}
			if st := statusOf(t, svc, a); st != "pending" {
				t.Fatalf("a: %v", st)
			}
			if st := statusOf(t, svc, b); st != nil {
				t.Fatalf("b: %v", st)
			}
			// Now the chain holds a: a spend of the same output is refused at the view pass.
			if r := passOn(t, p, "ts", request("/txstatus/submit", bb)); refusalOf(r.Response)["code"] != "ERR_SPENT" {
				t.Errorf("%+v %s", r.Out, bodyOf(r.Response))
			}
			// The chain's fact of a, read by name on the chain's committed state.
			name := chain.TxName(*a.TxID())
			kvs, err := cv.Keys(store.FactPrefix(name, true), append(store.FactPrefix(name, false), 1), 1, true)
			if err != nil || len(kvs) != 1 {
				t.Fatalf("%s: %d versions %v", name, len(kvs), err)
			}
			if rec := readMap(t, cv, mustDecode(t, kvs[0].Value).(cid.Cid)); rec["status"] != "pending" {
				t.Errorf("%v", rec)
			}
		})
	})
}

// testHalf: a chain half as the chain's one host function hands it (the store's conditions): one new
// fact, version 1 of chain/test/<n>, its record a block.
func testHalf(t testing.TB, n string) *store.ChainPart {
	t.Helper()
	rec := dagcbor.MustEncode(map[string]any{"kind": "event", "event": "chain/test/" + n, "app": "chain"})
	c, err := cid.V1Builder{Codec: cid.DagCBOR, MhType: 0x12}.Sum(rec)
	if err != nil {
		t.Fatal(err)
	}
	k := store.FactKey("chain/test/"+n, 1)
	return &store.ChainPart{
		Conds:  []store.Cond{{Key: k, Absent: true}},
		Puts:   []store.KV{{Key: k, Value: dagcbor.MustEncode(c)}},
		Blocks: []store.KV{{Key: c.Bytes(), Value: rec}},
	}
}

// The half rides the write of the call that worked it out (plan-ka-stage5 section 0, C-4): a call's
// Entered with a chain half is written with it (Writer.Commit: the step, held to its reads, and the
// half); one with no half carries none; an answer with no step writes nothing, its half included.
func TestJoinHalfOnlyAdmitting(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		eachStore(t, func(t *testing.T, s store.Engine) {
			p, _ := newPool(t, e, s, Config{})
			makeInstance(t, p, "a")
			held := func(n string) bool {
				v, err := s.ChainView()
				if err != nil {
					t.Fatal(err)
				}
				defer v.Close()
				_, ok, err := v.Key(store.FactKey("chain/test/"+n, 1))
				if err != nil {
					t.Fatal(err)
				}
				return ok
			}
			write := func(x arrival, half *store.ChainPart) {
				t.Helper()
				e := passOn(t, p, "a", x)
				if e.Half != nil {
					t.Fatalf("a call that asked no chain has a half: %+v", e.Half)
				}
				e.Half = half
				if err := p.Job(context.Background(), "a", func(w *Writer) error { return w.Commit(e) }); err != nil {
					t.Fatal(err)
				}
			}
			// An answer with no step (a read): nothing written, its half neither.
			write(request("/r", nil), testHalf(t, "r"))
			if held("r") {
				t.Fatal("an answer with no step wrote its half")
			}
			// A step with no half: written alone.
			write(request("/c", []byte("no half")), nil)
			// A step with its call's half: written with it.
			write(request("/c", []byte("a half")), testHalf(t, "x"))
			if !held("x") {
				t.Fatal("the step's write did not carry its call's half")
			}
		})
	})
}

func mustDecode(t testing.TB, b []byte) any {
	t.Helper()
	v, err := dagcbor.Decode(b)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

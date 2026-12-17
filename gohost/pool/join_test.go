package pool

import (
	"context"
	"errors"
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

// bootTxstatus: instance h made from the default image with the chain app
// (kernel-zig/test/boot/chain) and the chain slice's fixture app txstatus
// (kernel-zig/test/call/txstatus) installed, through Pool.Image (the {image} arrival, its given
// side the walked blobs and the boot input object).
func bootTxstatus(t testing.TB, p *Pool, s store.Engine, h string) {
	t.Helper()
	given := map[string][]byte{}
	img := walk(t, given, filepath.Join(root, "images", "default"))
	img = append(img, map[string]any{"path": "etc/apps.json", "mode": "100644", "blob": gitBlob(given, []byte(`{"install": ["../chain", "../txstatus"]}`))})
	img, kern := imagetest.WithKernel(given, img) // the shipped kernel, as the stock host adds it
	chainApp := walk(t, given, filepath.Join(root, "kernel-zig", "test", "boot", "chain"))
	app := walk(t, given, filepath.Join(root, "kernel-zig", "test", "call", "txstatus"))
	out, err := p.Image(context.Background(), h, kern, given, bootInput(t, given, img, map[string]any{"../chain": chainApp, "../txstatus": app}, h), time.Unix(1764547200, 0))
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

// heldBy: whether the chain area holds tx (its block, written by an admitting step's half).
func heldBy(t testing.TB, svc *chain.Service, tx *transaction.Transaction) bool {
	t.Helper()
	_, err := svc.Tx(context.Background(), *tx.TxID())
	if errors.Is(err, chain.ErrUnknown) {
		return false
	}
	if err != nil {
		t.Fatal(err)
	}
	return true
}

// provenOn: whether tx is proven on the chain's best chain (a stored proof of it has the root of our
// header at its height).
func provenOn(t testing.TB, svc *chain.Service, tx *transaction.Transaction) bool {
	t.Helper()
	ok, err := svc.Proven(context.Background(), *tx.TxID())
	if err != nil {
		t.Fatal(err)
	}
	return ok
}

// The chain at the pool (kernel-app section 6; design-agreed-2026-12-05 section 2b; plan-ka-stage5
// section 0): the fixture app's submit is checked in its call (the chain app's check chain.beef: the
// chain's one host function, its whole half kept with the call) and its write is ONE write of the
// admitting step and that half (the join). A second spend of the same output, passed before the
// first was written: written too, no rerun — the chain refuses no unproven rival; both transactions
// are in the instance and in the chain area, neither proven, no spend fact stated for the output.
// Once the first is mined and its proof taken, the output's spend fact names it (read by name on
// the chain's committed state) and a third spend of the output is refused at the view pass with
// ERR_SPENT naming it.
func TestJoin(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		eachStore(t, func(t *testing.T, s store.Engine) {
			ctx := context.Background()
			svc, p, _, c, f := chainEnv(t, e, s, 1, nil, Config{})
			bootTxstatus(t, p, s, "ts")
			// The funding transaction recorded first: the two spends' BEEFs both carry it, and a step
			// states chain/tx/<f> only when it changes (its read a condition of its write).
			recorded(t, p, "ts", f)
			a, b, x := c.Spend(f, 0, 900, nil), c.Spend(f, 0, 800, nil), c.Spend(f, 0, 700, nil)
			ba, bb := chaintest.BEEF(t, a), chaintest.BEEF(t, b)
			n0 := logLen(t, p, "ts")
			var ca, cb Entered
			if err := p.Job(ctx, "ts", func(w *Writer) error {
				aa, ab := request("/txstatus/submit", ba), request("/txstatus/submit", bb)
				ra := passW(t, w, aa)
				rb := passW(t, w, ab)
				var err error
				if ca, err = commitIn(w, aa, ra); err != nil {
					return err
				}
				cb, err = commitIn(w, ab, rb)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			for _, x := range []struct {
				c  Entered
				tx *transaction.Transaction
			}{{ca, a}, {cb, b}} {
				if !committed(x.c) || x.c.Reruns != 0 {
					t.Fatalf("%s: %+v %s", x.tx.TxID(), x.c, bodyOf(x.c.Response))
				}
				ans := answered(t, p, "ts", x.c)
				if ans["status"] != int64(200) {
					t.Fatalf("%v", ans)
				}
				if body := asMap(t, mustDecode(t, ans["body"].([]byte))); body["txid"] != x.tx.TxID().String() {
					t.Fatalf("%v", body)
				}
			}
			if n := logLen(t, p, "ts"); n != n0+2 {
				t.Fatalf("log %d, want %d", n, n0+2)
			}
			v, err := s.View("ts")
			if err != nil {
				t.Fatal(err)
			}
			defer v.Close()
			cv, err := s.ChainView()
			if err != nil {
				t.Fatal(err)
			}
			defer cv.Close()
			for _, tx := range []*transaction.Transaction{a, b} {
				if ok, _ := v.Has(chain.TxCID(*tx.TxID()).Bytes()); !ok {
					t.Fatalf("%s is not in the instance", tx.TxID())
				}
				if ok, _ := cv.Has(chain.TxCID(*tx.TxID()).Bytes()); !ok || !heldBy(t, svc, tx) {
					t.Fatalf("the chain does not hold %s", tx.TxID())
				}
				if provenOn(t, svc, tx) {
					t.Fatalf("%s proven", tx.TxID())
				}
				if fs, err := store.Under(v, store.ChainTxPrefix+tx.TxID().String()); err != nil || len(fs) != 1 {
					t.Fatalf("%s's follow fact: %d %v", tx.TxID(), len(fs), err)
				}
			}
			spend := chain.SpendName(*f.TxID(), 0)
			if r, err := svc.Latest(spend); err != nil || r != nil {
				t.Fatalf("a spend fact of unproven spenders: %+v %v", r, err)
			}
			// a mined, its proof taken: the spend fact names a; a further spend is refused at the
			// view pass, ERR_SPENT naming a.
			if _, err := svc.TakeHeaders(ctx, c.Height()+1, [][]byte{c.Mine(a)}); err != nil {
				t.Fatal(err)
			}
			if err := svc.OfferProof(ctx, *a.TxID(), a.MerklePath.Bytes()); err != nil {
				t.Fatal(err)
			}
			if !provenOn(t, svc, a) || provenOn(t, svc, b) {
				t.Fatal("a not proven, or b proven")
			}
			cv2, err := s.ChainView()
			if err != nil {
				t.Fatal(err)
			}
			defer cv2.Close()
			kvs, err := cv2.Keys(store.FactPrefix(spend, true), append(store.FactPrefix(spend, false), 1), 1, true)
			if err != nil || len(kvs) != 1 {
				t.Fatalf("%s: %d versions %v", spend, len(kvs), err)
			}
			if got := mustDecode(t, kvs[0].Value).(cid.Cid); !got.Equals(chain.TxCID(*a.TxID())) {
				t.Fatalf("%s names %s, want a", spend, got)
			}
			r := passOn(t, p, "ts", request("/txstatus/submit", chaintest.BEEF(t, x)))
			if ref := refusalOf(r.Response); ref["code"] != "ERR_SPENT" || !strings.Contains(ref["reason"].(string), a.TxID().String()) {
				t.Errorf("%+v %s", r.Out, bodyOf(r.Response))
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

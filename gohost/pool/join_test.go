package pool

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/ipfs/go-cid"

	"github.com/shruggr/skein/gohost/chain"
	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/kernel"
	"github.com/shruggr/skein/gohost/store"
	"github.com/shruggr/skein/gohost/testsupport/chaintest"
)

// bootTxstatus: instance h made from the default image with the chain slice's fixture app txstatus
// (kernel-zig/test/call/txstatus) installed.
func bootTxstatus(t testing.TB, p *Pool, s store.Engine, h string) {
	t.Helper()
	src, err := s.Writer("boot/" + h)
	if err != nil {
		t.Fatal(err)
	}
	img := walk(t, src, filepath.Join(root, "images", "default"))
	img = append(img, map[string]any{"path": "etc/apps.json", "mode": "100644", "blob": gitBlob(t, src, []byte(`{"install": ["../txstatus"]}`))})
	app := walk(t, src, filepath.Join(root, "kernel-zig", "test", "call", "txstatus"))
	ans, err := p.Boot(context.Background(), h, src, bootArgs(img, map[string]any{"../txstatus": app}, h))
	if err != nil {
		t.Fatal(err)
	}
	if m, _ := dagcbor.Map(ans); m["genesis"] == nil {
		t.Fatalf("not made: %v", m)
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

// The chain at the pool (kernel-app section 6; design-agreed-2026-12-05 section 2b): the fixture app's
// submit is checked in its CHECK (kernel.beef: the chain's one host function, its whole half kept
// with the call) and its COMMIT is ONE write of the admitting step and that half (the join). A second
// spend of the same output, checked before the first committed, loses the chain's condition at its
// COMMIT (the output its half read unspent is spent): `again`, its CHECK runs again and the chain,
// reading as it stands, refuses it with ERR_SPENT naming the spender; nothing of its batch is
// written, its transaction's blocks included; the chain holds nothing of it; the kernel stays the
// writer. A transaction the chain already holds spent is refused at the CHECK. The kernel reads the chain's fact through the one read (`events` with source
// `chain`) on a view.
func TestJoin(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		eachStore(t, func(t *testing.T, s store.Engine) {
			ctx := context.Background()
			svc, p, _, c, f := chainEnv(t, e, s, 1, nil, Config{})
			bootTxstatus(t, p, s, "ts")
			a, b := c.Spend(f, 0, 900, nil), c.Spend(f, 0, 800, nil)
			ba, bb := chaintest.BEEF(t, a), chaintest.BEEF(t, b)
			n0 := logLen(t, p, "ts")
			var ca, cb Committed
			if err := p.Job(ctx, "ts", func(w *Writer) error {
				aa, ab := request("/txstatus/submit", ba), request("/txstatus/submit", bb)
				ra, err := w.Check(aa)
				if err != nil {
					return err
				}
				rb, err := w.Check(ab)
				if err != nil {
					return err
				}
				if ca, err = w.Commit(aa, ra); err != nil {
					return err
				}
				cb, err = w.Commit(ab, rb)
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
			// b's half read the output unspent; a spent it: b's write lost that condition (-3 →
			// `again`), its CHECK ran again and the chain refused it, ERR_SPENT naming a.
			ref := asMap(t, asMap(t, mustDecode(t, cb.Reply.OK))["refused"])
			if cb.Reruns != 1 || ref["status"] != int64(409) || ref["code"] != "ERR_SPENT" || !strings.Contains(ref["reason"].(string), a.TxID().String()) {
				t.Fatalf("%d reruns: %v", cb.Reruns, ref)
			}
			if n := logLen(t, p, "ts"); n != n0+1 {
				t.Fatalf("log %d, want %d", n, n0+1)
			}
			// The whole batch dropped, blocks included; the chain holds nothing of b.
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
			// Now the chain holds a: a spend of the same output is refused at the CHECK.
			if err := p.View(ctx, "ts", func(c *Call) error {
				r := asMap(t, ok(t)(c.Check(request("/txstatus/submit", bb))))
				if code := asMap(t, r["refused"])["code"]; code != "ERR_SPENT" {
					t.Errorf("%v", r)
				}
				// The one read: the chain's fact of a, by the kernel.
				rows := ok(t)(c.Op("events", map[string]any{"source": "chain", "name": chain.TxName(*a.TxID()), "latest": true})).([]any)
				if len(rows) != 1 || asMap(t, asMap(t, rows[0])["record"])["status"] != "pending" {
					t.Errorf("%v", rows)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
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

// The half rides only the admitting write (a COMMIT's): a write that is not one takes none, and is
// written without it; the admitting write lands with it.
func TestJoinHalfOnlyAdmitting(t *testing.T) {
	eachStore(t, func(t *testing.T, s store.Engine) {
		block := cid.NewCidV1(cid.Raw, []byte("\x00block")).Bytes()
		held := func() bool {
			v, err := s.ChainView()
			if err != nil {
				t.Fatal(err)
			}
			defer v.Close()
			_, ok, err := v.Key(store.FactKey("chain/test/x", 1))
			if err != nil {
				t.Fatal(err)
			}
			return ok
		}
		try := func(admitting bool) error {
			w, err := s.Writer("x")
			if err != nil {
				t.Fatal(err)
			}
			j := &joined{Store: w, c: &call{p: &Pool{}, ctx: context.Background()}}
			j.Begin()
			j.Put(block, []byte("b"))
			j.half, j.admitting = testHalf(t, "x"), admitting // Writer.commit sets both
			return j.Commit()
		}
		if err := try(false); err != nil {
			t.Fatal(err)
		}
		if held() {
			t.Fatal("a write that is not the admitting step's carried the half")
		}
		if err := try(true); err != nil {
			t.Fatal(err)
		}
		if !held() {
			t.Fatal("the admitting write did not carry the half")
		}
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

package pool

import (
	"context"
	"errors"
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
	if m, _ := dagcbor.Map(ans); m["entry"] == nil {
		t.Fatalf("not made: %v", m)
	}
}

// chainEnv: a chain service on s (regtest), a chain made in the test, one funding transaction of n
// outputs mined and its header taken.
func chainEnv(t testing.TB, s store.Engine, n int) (*chain.Service, *chaintest.Chain, *transaction.Transaction) {
	t.Helper()
	svc, err := chain.New(chain.Config{Store: s, Network: chain.Regtest})
	if err != nil {
		t.Fatal(err)
	}
	c := chaintest.New(t)
	f := c.Fund(n)
	if _, err := svc.TakeHeaders(context.Background(), c.Height()+1, [][]byte{c.Mine(f)}); err != nil {
		t.Fatal(err)
	}
	return svc, c, f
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

// The chain slice at the pool (plan-chain-slice-answers.md boundary 1-4; design-agreed-2026-12-05
// section 2b): the fixture app's submit is validated in its CHECK (the `chain` request) and its COMMIT
// is ONE write of the entry and the chain's part (the join). A second spend of the same output,
// checked before the first committed, loses the chain's condition at its COMMIT (the store's
// ErrRefused, the kernel's -3 → `again`): nothing of its batch is written, its BEEF block included;
// its CHECK runs again inside the turn and refuses with the chain's reject naming the spender; the
// chain holds nothing of it; the kernel stays the writer (no `failed` notice: its save rolled back in
// place). A transaction the chain already holds spent is
// refused at the CHECK. The kernel reads the chain's fact through the one read (`events` with source
// `chain`) on a view.
func TestJoin(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		eachStore(t, func(t *testing.T, s store.Engine) {
			ctx := context.Background()
			svc, c, f := chainEnv(t, s, 1)
			p, rec := newPool(t, e, s, Config{Chain: svc})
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
			ans := asMap(t, committed(ca)["answer"])
			if ans["status"] != int64(200) {
				t.Fatalf("%v", ans)
			}
			if body := asMap(t, mustDecode(t, ans["body"].([]byte))); body["txid"] != a.TxID().String() {
				t.Fatalf("%v", body)
			}
			// b's commit lost the chain's condition (the store's -3): the kernel answered `again`, the
			// CHECK ran again inside the turn, and its answer is the truth: the chain's reject naming a.
			ref := asMap(t, asMap(t, mustDecode(t, cb.Reply.OK))["refused"])
			if cb.Reruns != 1 || ref["status"] != int64(409) || ref["code"] != "ERR_SPENT" || !strings.Contains(ref["reason"].(string), a.TxID().String()) {
				t.Fatalf("%d reruns: %v", cb.Reruns, ref)
			}
			if n := logLen(t, p, "ts"); n != n0+1 {
				t.Fatalf("log %d, want %d", n, n0+1)
			}
			if got := len(rec.of("ts", "failed")); got != 0 { // `again` rolled back in place: no emit was lost
				t.Fatalf("%d failed notices", got)
			}
			// The whole batch dropped, blocks included; the chain holds nothing of b.
			v, err := s.View("ts")
			if err != nil {
				t.Fatal(err)
			}
			defer v.Close()
			if ok, _ := v.Has(rawCID(ba).Bytes()); !ok {
				t.Fatal("the committed submit's BEEF block is not in the instance")
			}
			if ok, _ := v.Has(rawCID(bb).Bytes()); ok {
				t.Fatal("the refused submit's BEEF block was written")
			}
			cv, err := s.ChainView()
			if err != nil {
				t.Fatal(err)
			}
			defer cv.Close()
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

// The join's faults are the store's -1, never the chain's -3, and write nothing: a batch naming a
// transaction that does not move `log`; a BEEF block not in the batch; a pool with no chain service.
func TestJoinFaults(t *testing.T) {
	eachStore(t, func(t *testing.T, s store.Engine) {
		svc, c, f := chainEnv(t, s, 1)
		beef := chaintest.BEEF(t, c.Spend(f, 0, 900, nil))
		bc := rawCID(beef).Bytes()
		try := func(ch Chain, moveLog, put bool) error {
			w, err := s.Writer("x")
			if err != nil {
				t.Fatal(err)
			}
			j := &joined{Store: w, c: &call{p: &Pool{cfg: Config{Chain: ch}}, ctx: context.Background()}}
			j.Begin()
			if put {
				j.Put(bc, beef)
			}
			if err := j.ChainTx(bc); err != nil {
				t.Fatal(err)
			}
			if moveLog {
				entry := cid.NewCidV1(cid.Raw, bc[4:]).Bytes()
				j.Put(entry, []byte("e"))
				j.SetPointer("log", entry, nil)
			}
			return j.Commit()
		}
		for _, x := range []struct {
			ch         Chain
			moved, put bool
			want       error
		}{
			{svc, false, true, ErrTxNotLogged},
			{svc, true, false, ErrNoBeef},
			{nil, true, true, ErrNoChain},
		} {
			if err := try(x.ch, x.moved, x.put); !errors.Is(err, x.want) || errors.Is(err, store.ErrRefused) {
				t.Fatalf("%v, want %v", err, x.want)
			}
			v, _ := s.View("x")
			if p, ok, _ := v.Pointer("log"); ok {
				t.Fatalf("written: log %x", p)
			}
			if ok, _ := v.Has(bc); ok {
				t.Fatal("the BEEF block was written")
			}
			v.Close()
		}
		// And the join itself: the same batch moving log is written with the chain's part.
		if err := try(svc, true, true); err != nil {
			t.Fatal(err)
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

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

// chainEnv: a chain service on s (regtest) and a pool over it (its Chain the service, or what wrap
// makes of it), the chain module started (block 0 written through the pool's skein_chain); a chain
// made in the test, one funding transaction of n outputs mined and its header taken.
func chainEnv(t testing.TB, e *kernel.Engine, s store.Engine, n int, wrap func(*chain.Service) Chain, c Config) (*chain.Service, *Pool, *recorder, *chaintest.Chain, *transaction.Transaction) {
	t.Helper()
	svc, err := chain.New(chain.Config{Store: s, Network: chain.Regtest})
	if err != nil {
		t.Fatal(err)
	}
	c.Chain = svc
	if wrap != nil {
		c.Chain = wrap(svc)
	}
	p, rec := newPool(t, e, s, c)
	ctx := context.Background()
	if err := svc.Start(ctx, p.Chain); err != nil {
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

// The chain module at the pool (plan-chain-module.md 5.2.4-5.2.5; design-agreed-2026-12-05 section
// 2b): the fixture app's submit is checked in its CHECK (chain.beef: the module in the kernel over the
// host's reads) and its COMMIT is ONE write of the entry and the chain's part (the join). A second
// spend of the same output, checked before the first committed, loses the chain's condition at its
// COMMIT: the module's recording there reads the chain as it stands and refuses it with ERR_SPENT
// naming the spender; nothing of its batch is written, its transaction's blocks included; the chain
// holds nothing of it; the kernel stays the writer (no `failed` notice). A transaction the chain already holds spent is
// refused at the CHECK. The kernel reads the chain's fact through the one read (`events` with source
// `chain`) on a view.
func TestJoin(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		eachStore(t, func(t *testing.T, s store.Engine) {
			ctx := context.Background()
			svc, p, rec, c, f := chainEnv(t, e, s, 1, nil, Config{})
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
			// b's COMMIT records it with the module over the chain as it stands: a spent the output, so
			// the module refuses it there, with ERR_SPENT naming a (no rerun: the store's lost condition,
			// -3 → `again`, is TestRerunStore's race).
			ref := asMap(t, asMap(t, mustDecode(t, cb.Reply.OK))["refused"])
			if cb.Reruns != 0 || ref["status"] != int64(409) || ref["code"] != "ERR_SPENT" || !strings.Contains(ref["reason"].(string), a.TxID().String()) {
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

// testPart: a chain part as the module writes one: one new fact (version 1 of chain/test/<n>), its
// record a block.
func testPart(t testing.TB, n string) []byte {
	t.Helper()
	rec := dagcbor.MustEncode(map[string]any{"kind": "event", "event": "chain/test/" + n, "app": "chain"})
	c, err := cid.V1Builder{Codec: cid.DagCBOR, MhType: 0x12}.Sum(rec)
	if err != nil {
		t.Fatal(err)
	}
	return dagcbor.MustEncode(map[string]any{
		"writes":    []any{map[string]any{"name": "chain/test/" + n, "base": 0, "cid": c}},
		"relied":    []any{},
		"blocks":    []any{map[string]any{"cid": c, "bytes": rec}},
		"broadcast": []any{},
	})
}

// The join's faults are the store's -1, never the chain's -3, and write nothing: a batch carrying a
// chain part that does not move `log`; a second part on one batch; a pool with no chain.
func TestJoinFaults(t *testing.T) {
	eachStore(t, func(t *testing.T, s store.Engine) {
		svc, err := chain.New(chain.Config{Store: s, Network: chain.Regtest})
		if err != nil {
			t.Fatal(err)
		}
		part := testPart(t, "x")
		try := func(ch Chain, moveLog, twice bool) error {
			w, err := s.Writer("x")
			if err != nil {
				t.Fatal(err)
			}
			j := &joined{Store: w, c: &call{p: &Pool{cfg: Config{Chain: ch}}, ctx: context.Background()}}
			j.Begin()
			if err := j.ChainPart(part); err != nil {
				t.Fatal(err)
			}
			if twice {
				if err := j.ChainPart(part); !errors.Is(err, ErrPartNamed) {
					t.Fatalf("a second part: %v", err)
				}
				j.Rollback()
				return ErrPartNamed
			}
			if moveLog {
				entry := cid.NewCidV1(cid.Raw, []byte("\x00entry")).Bytes()
				j.Put(entry, []byte("e"))
				j.SetPointer("log", entry, nil)
			}
			return j.Commit()
		}
		for _, x := range []struct {
			ch           Chain
			moved, twice bool
			want         error
		}{
			{svc, false, false, ErrTxNotLogged},
			{svc, true, true, ErrPartNamed},
			{nil, true, false, ErrNoChain},
		} {
			if err := try(x.ch, x.moved, x.twice); !errors.Is(err, x.want) || errors.Is(err, store.ErrRefused) {
				t.Fatalf("%v, want %v", err, x.want)
			}
			v, _ := s.View("x")
			if p, ok, _ := v.Pointer("log"); ok {
				t.Fatalf("written: log %x", p)
			}
			v.Close()
			if r, _ := svc.Latest("chain/test/x"); r != nil {
				t.Fatal("the chain part was written")
			}
		}
		// And the join itself: the same batch moving log is written with the chain's part.
		if err := try(svc, true, false); err != nil {
			t.Fatal(err)
		}
		if r, _ := svc.Latest("chain/test/x"); r == nil || r.Version != 1 {
			t.Fatalf("the chain part: %+v", r)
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

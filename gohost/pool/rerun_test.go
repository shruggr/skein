package pool

import (
	"context"
	"encoding/binary"
	"errors"
	"strings"
	"testing"

	"github.com/ipfs/go-cid"

	"github.com/shruggr/skein/gohost/chain"
	"github.com/shruggr/skein/gohost/kernel"
	"github.com/shruggr/skein/gohost/store"
	"github.com/shruggr/skein/gohost/store/mem"
	"github.com/shruggr/skein/gohost/testsupport/chaintest"
)

// No recheck (design-agreed-2026-12-05 section 2b): a commit is one conditional write; when it loses
// (the kernel's `again`), the CHECK runs again on the same arrival inside the writer's turn, and its
// answer is the truth.

// checkOn: CHECK of arrival on a view of h; its answer (a READY).
func checkOn(t testing.TB, p *Pool, h string, arrival any) kernel.Reply {
	t.Helper()
	var r kernel.Reply
	if err := p.View(context.Background(), h, func(c *Call) (err error) {
		r, err = c.Check(arrival)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	readyOf(t, r, nil)
	return r
}

// commitOn: COMMIT of a checked arrival in a job of h.
func commitOn(t testing.TB, p *Pool, h string, arrival any, checked kernel.Reply) (Committed, error) {
	t.Helper()
	var out Committed
	err := p.Job(context.Background(), h, func(w *Writer) (err error) {
		out, err = w.Commit(arrival, checked)
		return err
	})
	return out, err
}

// The log head moved since the CHECK (another request committed first): exactly one rerun, then
// written.
func TestRerunHead(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		s := mem.New()
		p, _ := newPool(t, e, s, Config{})
		makeInstance(t, p, "a")
		a := request("/ping", []byte("x"))
		r := checkOn(t, p, "a", a)
		commit(t, p, "a", "/ping")
		n := logLen(t, p, "a")
		c, err := commitOn(t, p, "a", a, r)
		if err != nil || committed(c) == nil || c.Reruns != 1 {
			t.Fatalf("%+v %v", c, err)
		}
		if logLen(t, p, "a") != n+1 {
			t.Fatal("not written once")
		}
	})
}

// The store refuses every commit (its -3: the kernel's `again`, kind store): MaxReruns reruns, then
// ErrContended — an ErrNotAppended, the front's "nothing was recorded; send it again" — nothing
// written, and the kernel still serves the next request.
func TestRerunBound(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		f := &faulty{Engine: mem.New()}
		p, rec := newPool(t, e, f, Config{Size: 1})
		makeInstance(t, p, "a")
		a := request("/ping", nil)
		r := checkOn(t, p, "a", a)
		n := logLen(t, p, "a")
		saves := 0
		f.set(func(set string) error {
			if set == "a" {
				saves++
				return &store.Refused{Key: []byte("k")}
			}
			return nil
		}, nil)
		_, err := commitOn(t, p, "a", a, r)
		f.set(nil, nil)
		if !errors.Is(err, ErrContended) || !errors.Is(err, ErrNotAppended) || saves != MaxReruns+1 {
			t.Fatalf("%v after %d saves", err, saves)
		}
		if logLen(t, p, "a") != n {
			t.Fatal("a lost commit was written")
		}
		if got := len(rec.of("a", "failed")); got != 0 {
			t.Fatalf("%d failed notices", got)
		}
		commit(t, p, "a", "/ping")
	})
}

// Two different BEEFs spending one output, each checked on its own instance before either is
// written: the first written; the second's COMMIT loses the chain's condition (`again`, kind store),
// its CHECK again refuses with the chain's reject naming the spender, nothing of it anywhere.
func TestRerunStore(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		eachStore(t, func(t *testing.T, s store.Engine) {
			svc, c, f := chainEnv(t, s, 1)
			p, _ := newPool(t, e, s, Config{Chain: svc})
			bootTxstatus(t, p, s, "ts")
			bootTxstatus(t, p, s, "tu")
			a, b := c.Spend(f, 0, 900, nil), c.Spend(f, 0, 800, nil)
			aa, ab := request("/txstatus/submit", chaintest.BEEF(t, a)), request("/txstatus/submit", chaintest.BEEF(t, b))
			ra, rb := checkOn(t, p, "ts", aa), checkOn(t, p, "tu", ab)
			if ca, err := commitOn(t, p, "ts", aa, ra); err != nil || committed(ca) == nil || ca.Reruns != 0 {
				t.Fatalf("%+v %v", ca, err)
			}
			n := logLen(t, p, "tu")
			cb, err := commitOn(t, p, "tu", ab, rb)
			if err != nil {
				t.Fatal(err)
			}
			ref := asMap(t, asMap(t, mustDecode(t, cb.Reply.OK))["refused"])
			if cb.Reruns != 1 || ref["code"] != "ERR_SPENT" || !strings.Contains(ref["reason"].(string), a.TxID().String()) {
				t.Fatalf("%d reruns: %v", cb.Reruns, ref)
			}
			if logLen(t, p, "tu") != n || statusOf(t, svc, b) != nil {
				t.Fatal("the loser was written")
			}
			v, _ := s.View("tu")
			defer v.Close()
			if ok, _ := v.Has(rawCID(chaintest.BEEF(t, b)).Bytes()); ok {
				t.Fatal("the loser's BEEF block was written")
			}
		})
	})
}

// A ping whose fact moved again between its CHECK and its COMMIT: the CHECK's read of the chain's
// fact is the write's condition, lost at the COMMIT (`again`, kind store); the CHECK again reads the
// newest version, and the entry records it.
func TestRerunPing(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		eachStore(t, func(t *testing.T, s store.Engine) {
			ctx := context.Background()
			svc, c, f := chainEnv(t, s, 1)
			p, _ := newPool(t, e, s, Config{Chain: svc})
			bootTxstatus(t, p, s, "ts")
			tx := c.Spend(f, 0, 900, nil)
			sub := request("/txstatus/submit", chaintest.BEEF(t, tx))
			if cs, err := commitOn(t, p, "ts", sub, checkOn(t, p, "ts", sub)); err != nil || committed(cs) == nil {
				t.Fatalf("%+v %v", cs, err)
			}
			fact := chain.TxName(*tx.TxID())
			ping := map[string]any{"name": "txstatus/status", "event": map[string]any{"source": store.ChainSource, "fact": fact}, "time": request("", nil)["time"]}
			r := checkOn(t, p, "ts", ping)
			if len(r.Reads) == 0 {
				t.Fatal("the ping's CHECK noted no read of the chain")
			}
			// The fact moves: mined.
			if _, err := svc.TakeHeaders(ctx, c.Height()+1, [][]byte{c.Mine(tx)}); err != nil {
				t.Fatal(err)
			}
			if err := svc.OfferProof(ctx, *tx.TxID(), tx.MerklePath.Bytes()); err != nil {
				t.Fatal(err)
			}
			cp, err := commitOn(t, p, "ts", ping, r)
			if err != nil || committed(cp) == nil || cp.Reruns != 1 {
				t.Fatalf("%+v %v", cp, err)
			}
			latest, err := svc.Latest(fact)
			if err != nil {
				t.Fatal(err)
			}
			if err := p.View(ctx, "ts", func(c *Call) error {
				rows := ok(t)(c.Op("events", map[string]any{"name": "txstatus/status/" + tx.TxID().String(), "latest": true})).([]any)
				rec := asMap(t, asMap(t, rows[0])["record"])
				fc, _ := rec["fact"].(cid.Cid)
				ver, _ := rec["version"].([]byte)
				if len(rows) != 1 || rec["status"] != "mined" || !fc.Equals(latest.CID) || len(ver) != 8 || binary.BigEndian.Uint64(ver) != latest.Version {
					t.Errorf("%v, want the chain's newest %s", rec, latest.CID)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	})
}

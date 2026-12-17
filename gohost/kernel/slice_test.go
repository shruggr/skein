package kernel

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/transaction"

	"github.com/shruggr/skein/gohost/chain"
	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/store"
	"github.com/shruggr/skein/gohost/testsupport/chaintest"
)

// The chain slice through the embedded kernel (plan-chain-slice-answers.md boundary 1-4, 6-9).

// lastStepKey: the key of a store's newest `kernel/step` fact (nil: none) — what a write that lands
// moves on.
func lastStepKey(s store.Store) []byte {
	kvs, _ := s.Keys(append([]byte("vkernel/step"), 0), append([]byte("vkernel/step"), 1), 1, true)
	if len(kvs) == 0 {
		return nil
	}
	return kvs[0].Key
}

// chainOn: a chain service on se (regtest), its module on the engine's runtime, started (block 0
// written).
func chainOn(t *testing.T, e *Engine, se store.Engine) *chain.Service {
	t.Helper()
	svc, err := chain.New(chain.Config{Store: se, Network: chain.Regtest, Runtime: e.rt})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { svc.Close() })
	if err := svc.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	return svc
}

// bootTxstatus: instance h from the default image with the chain app and the fixture app txstatus
// (its {image} call written), its due threads run.
func bootTxstatus(t *testing.T, k *Kernel, se store.Engine, h string) {
	t.Helper()
	given := map[string][]byte{}
	img := image(t, given, `{"install": ["../chain", "../txstatus"]}`)
	chainApp := walk(t, given, root+"/kernel-zig/test/boot/chain")
	app := walk(t, given, root+"/kernel-zig/test/call/txstatus")
	in := bootInput(given, img, map[string]any{"../chain": chainApp, "../txstatus": app}, h)
	w := mustWriter(t, se, h)
	if e, _, err := run(k, w, frame(t, map[string]any{"image": in}, time.Unix(1764547200, 0)), given, quiet, 4); err != nil || e.Step == nil {
		t.Fatalf("%+v %v", e, err)
	}
	runDue(t, k, w, quiet, 0)
}

// at: the time of the n-th arrival.
func at(n int64) time.Time { return time.Unix(1764547300+n, 0) }

func post(path string, body []byte) map[string]any { return request("POST", path, body) }

// The fixture app txstatus (kernel-zig/test/call/txstatus) over the chain app through the embedded
// kernel: a submit's call runs the chain app's check chain.beef (the chain's one host function,
// chain.check: the chain module run by the host); the half it kept rides its write (Entered.Half). A
// second spend of an output another instance's unproven spend of it holds, its call made before that
// spend was written: both written, no rerun (the chain refuses no unproven rival). Two calls made at
// one tip reading different facts both write (design 2b-2). The admitting step recorded the
// transaction, chain/tx/<txid> = its bitcoin-tx block (read back as its bytes); after a proof the
// chain's proof message (POST /chain/proof/<txid>/<v>, the BUMP the chain holds, as the chain-status
// service enters it) is checked by the chain app's check with the chain and its handler states
// chain/proof/<txid> (the BUMP), chain/root/<root> and chain/height/<n>, chain/tx unchanged (txstatus's
// `on` hears nothing); the same message again is its thread.
func TestSubmitAndFollow(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *Engine) {
		eachStore(t, func(t *testing.T, se store.Engine) {
			ctx := context.Background()
			svc := chainOn(t, e, se)
			c := chaintest.New(t)
			f := c.Fund(3)
			if _, err := svc.TakeHeaders(ctx, c.Height()+1, [][]byte{c.Mine(f)}); err != nil {
				t.Fatal(err)
			}
			a, b := c.Spend(f, 0, 900, nil), c.Spend(f, 0, 800, nil)
			d, x := c.Spend(f, 1, 900, nil), c.Spend(f, 2, 900, nil)
			ba, bb, bd, bx := chaintest.BEEF(t, a), chaintest.BEEF(t, b), chaintest.BEEF(t, d), chaintest.BEEF(t, x)
			k := newKernel(t, e)
			bootTxstatus(t, k, se, "ts")
			bootTxstatus(t, k, se, "other")
			peers := Peers{Notify: quiet.Notify, ChainCheck: func(v []byte, pending *store.ChainPart) ([]byte, *store.ChainPart, error) {
				return svc.Check(ctx, v, pending)
			}}
			ts, other := mustWriter(t, se, "ts"), mustWriter(t, se, "other")
			// viewPass: a call over a view of h (the pool's view pass): its answer, a step built, and
			// the arrival's bytes.
			type viewPass struct {
				Entered
				in []byte
			}
			view := func(k *Kernel, h string, arrival any, n int64) viewPass {
				t.Helper()
				v := mustView(t, se, h)
				defer v.Close()
				in := frame(t, arrival, at(n))
				r, err := k.Enter(v, in, nil, peers)
				if err != nil || r.Step == nil {
					t.Fatalf("no step: %+v %v %v", r, refusalOf(r.Response), err)
				}
				return viewPass{r, in}
			}
			// job: a view pass's write on the writer w, as the pool's job makes it (pool.Pool.Enter):
			// written; refused (a read changed) → the call again on the writer, the same bytes, and
			// how often it ran again.
			job := func(k *Kernel, w store.Writer, p viewPass) (Entered, int) {
				t.Helper()
				err := write(w, p.Entered)
				if err == nil {
					return p.Entered, 0
				}
				if !errors.Is(err, store.ErrRefused) {
					t.Fatal(err)
				}
				e, n, err := run(k, w, p.in, nil, peers, 3)
				if err != nil {
					t.Fatal(err)
				}
				return e, n + 1
			}
			tipOf := func(h string) []byte {
				v := mustView(t, se, h)
				defer v.Close()
				return lastStepKey(v)
			}
			// a's call on the other instance (its own kernel, k2); b's call on ts, both spending f:0. a is
			// written first; b's write lands too: no rerun (an unproven rival is no refusal).
			k2 := newKernel(t, e)
			ra := view(k2, "other", post("/txstatus/submit", ba), 2)
			rb := view(k, "ts", post("/txstatus/submit", bb), 1)
			if wa, n := job(k2, other, ra); n != 0 || wa.Half == nil {
				t.Fatalf("a's write: %d reruns, half %+v", n, wa.Half)
			}
			if wb, n := job(k, ts, rb); n != 0 || wb.Half == nil {
				t.Fatalf("b's write: %d reruns, half %+v", n, wb.Half)
			}
			// Each half carried its transaction's block; the chain holds both.
			for _, x := range []struct {
				p  viewPass
				tx *transaction.Transaction
			}{{ra, a}, {rb, b}} {
				carried := false
				for _, kv := range x.p.Half.Blocks {
					carried = carried || bytes.Equal(kv.Key, chain.TxCID(*x.tx.TxID()).Bytes())
				}
				if !carried {
					t.Fatalf("%s's half: %+v", x.tx.TxID(), x.p.Half)
				}
				if _, err := svc.Tx(ctx, *x.tx.TxID()); err != nil {
					t.Fatalf("the chain does not hold %s: %v", x.tx.TxID(), err)
				}
			}
			// Two calls made at one tip, reading different facts (two transactions): both written,
			// neither refused (design 2b-2: a write between a call and its write is no condition).
			rd, rx := view(k, "ts", post("/txstatus/submit", bd), 4), view(k, "ts", post("/txstatus/submit", bx), 5)
			if _, n := job(k, ts, rd); n != 0 {
				t.Fatalf("d: %d reruns", n)
			}
			tip := tipOf("ts")
			if _, n := job(k, ts, rx); n != 0 || bytes.Equal(tipOf("ts"), tip) {
				t.Fatalf("x: %d reruns", n)
			}
			runDue(t, k, ts, peers, 0)

			read := func(n int64) map[string]any {
				t.Helper()
				v := mustView(t, se, "ts")
				defer v.Close()
				r := pass(t, k, v, request("GET", "/txstatus/tx/"+d.TxID().String(), nil), at(n), peers)
				if r.Response == nil || r.Response.Status != 200 {
					t.Fatalf("%+v", r)
				}
				body, err := dagcbor.Decode(r.Response.Body)
				if err != nil {
					t.Fatal(err)
				}
				return asMap(t, body)
			}
			// chain/tx/<d>: one statement, the transaction (read back as its bytes).
			if fs, err := store.Under(mustView(t, se, "ts"), store.ChainTxPrefix+d.TxID().String()); err != nil || len(fs) != 1 {
				t.Fatalf("%d %v", len(fs), err)
			}
			if got := read(7); got["submitted"] != true || got["followed"] != "tx" || got["heard"] != nil {
				t.Fatalf("%v", got)
			}
			// Mined: the header, then the proof (its fact chain/proof/tx/<d> stated); the proof message
			// entered as the chain-status service enters it.
			if _, err := svc.TakeHeaders(ctx, c.Height()+1, [][]byte{c.Mine(d)}); err != nil {
				t.Fatal(err)
			}
			if err := svc.OfferProof(ctx, *d.TxID(), d.MerklePath.Bytes()); err != nil {
				t.Fatal(err)
			}
			pf, err := svc.Latest(chain.ProofTxName(*d.TxID()))
			if err != nil || pf == nil {
				t.Fatalf("no proof fact: %v", err)
			}
			bump, err := svc.Bump(ctx, *d.TxID())
			if err != nil || bump == nil {
				t.Fatalf("no BUMP: %v", err)
			}
			msg := post(fmt.Sprintf("/chain/proof/%s/%d", d.TxID(), pf.Version), bump)
			if r := enter(t, k, ts, msg, at(10), peers); r.Step == nil {
				t.Fatalf("%+v %v", r, refusalOf(r.Response))
			}
			runDue(t, k, ts, peers, 0)
			if fs, err := store.Under(mustView(t, se, "ts"), store.ChainTxPrefix+d.TxID().String()); err != nil || len(fs) != 1 {
				t.Fatalf("chain/tx after the proof: %d %v", len(fs), err)
			}
			for _, name := range []string{"chain/proof/" + d.TxID().String(), "chain/root/", fmt.Sprintf("chain/height/%010d", c.Height())} {
				if fs, err := store.Under(mustView(t, se, "ts"), name); err != nil || len(fs) != 1 {
					t.Fatalf("%s after the proof: %d %v", name, len(fs), err)
				}
			}
			if got := read(11); got["followed"] != "tx" || got["heard"] != nil {
				t.Fatalf("%v", got)
			}
			// The same message again: its thread, nothing written.
			if again := enter(t, k, ts, msg, at(12), peers); again.Step != nil || again.Response != nil || !again.Thread.Defined() {
				t.Fatalf("%+v", again)
			}
		})
	})
}

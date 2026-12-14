package chain_test

import (
	"fmt"
	"testing"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/ipfs/go-cid"

	"github.com/shruggr/skein/gohost/chain"
	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/store"
)

// plan-ka-stage5 7.2-4, race (c); the test of the Passed note (A-2, gohost/store/passed.go): a front
// request on the production path (pool.Pool.Enter: the view pass, then one job), whose write is
// refused because a fact its pass read changed, runs again inside the job with the SAME arrival and
// the SAME time, and the scripts its pass ran are not run again — the arrival's note answers the
// rerun's `validated`, not the host's shared set (turned off here: chain.KeepValidated 0).
//
// The interleaving the test fixes:
//  1. setup: s and g held, unproven (BEEFs naming their parent by txid alone, before they were mined:
//     no proof recorded), then mined together, the header taken. k spends g's output: a fresh spend, its scripts never run;
//     its BEEF carries g with g's own path (g flagged).
//  2. Pool.Enter of the submit of k at instance b. The VIEW PASS: chain.check runs k's scripts
//     (`verified` k: into the arrival's note; the shared set keeps nothing); k's half records k and
//     proves g by g's path: chain/proof/root/<root>/<g> naming that path's BUMP record (absent when
//     read). The pass builds a step: one job.
//  3. The job's write of the pass's step (Writer.Commit): inside its Commit, before the store commits
//     (the env's save hook, saveOnce), the chain service takes s's proof (OfferProof: the chain area's
//     own writes; not the pool's queue) — a path of the same block flagging s alone, so another BUMP
//     record: it covers g (held), so g is recorded and proven under the same root by that record.
//  4. The write is refused (its half's write of g's root fact finds another record there). Inside the
//     job the arrival runs again on the writer with the same bytes and time: chain.check asks
//     `validated` k — the note says yes, no scripts run — and k's half now finds g proven (nothing of
//     g written); written. Reruns 1.
func TestRerunSameArrivalSameTimeScriptsOnce(t *testing.T) {
	eachEnv(t, func(t *testing.T, e *env) {
		f := e.funded(2)
		e.mustCommit("a", beefOf(t, f), f)
		base := e.c.Height()
		s, g := e.c.Spend(f, 0, 900, nil), e.c.Spend(f, 1, 900, nil)
		e.mustCommit("a", txidOnly(t, s, f), s) // not mined yet: no proofs in them
		e.mustCommit("a", txidOnly(t, g, f), g)
		e.headers(base+1, e.c.MineTogether(s, g))
		e.wantUnproven(s)
		e.wantUnproven(g)
		yes := true
		pathS := transaction.NewMerklePath(base+1, [][]*transaction.PathElement{{
			{Offset: 0, Hash: s.TxID(), Txid: &yes}, {Offset: 1, Hash: g.TxID()},
		}}) // the same block, s alone flagged: another BUMP record under the same root
		k := e.c.Spend(g, 0, 800, nil)
		beefK := beefOf(t, k) // k, and g with its own path
		e.boot("b")
		chain.KeepValidated(e.s, 0) // the shared validated set off: only the note can say yes
		e.sw.noted()

		var passVerified, passAsked [][]chainhash.Hash
		took := false
		e.st.saveOnce("b", func() {
			v, a, _ := e.sw.noted() // what the view pass asked and reported
			passVerified, passAsked = append(passVerified, v), append(passAsked, a)
			if err := e.s.OfferProof(e.ctx, *s.TxID(), pathS.Bytes()); err != nil {
				t.Error(err)
				return
			}
			took = true
		})
		x := submit(beefK)
		out, err := e.p.Enter(e.ctx, "b", x.a, x.at)
		e.st.setSave(nil)
		if err != nil {
			t.Fatal(err)
		}
		if !took {
			t.Fatal("s's proof was not taken between the view pass and the job's write")
		}
		if !out.Wrote || out.Response != nil || out.Reruns != 1 {
			t.Fatalf("the submit: wrote %v, response %v, %d reruns; want written after 1 rerun", out.Wrote, out.Response, out.Reruns)
		}

		// The scripts ran once: the pass reported k verified; the rerun asked `validated` k and
		// reported nothing verified (with the shared set off, a second `verified` k would mean the
		// scripts ran again).
		rerunVerified, rerunAsked, _ := e.sw.noted()
		sameIDs(t, "the view pass's verified", passVerified[0], k)
		if countOf(passAsked[0], k) != 1 {
			t.Fatalf("the view pass asked validated %v, want k once", passAsked[0])
		}
		sameIDs(t, "the rerun's verified", rerunVerified)
		if countOf(rerunAsked, k) != 1 {
			t.Fatalf("the rerun asked validated %v, want k once", rerunAsked)
		}
		if e.s.Validated(*k.TxID()) {
			t.Fatal("the shared validated set holds k (it was to keep nothing)")
		}

		// The written admitting step is the rerun's: its kernel part's `at` is the arrival's time (ms)
		// and its request record is the arrival's record — the same arrival, the same time.
		rec := x.a.(map[string]any)["request"].(map[string]any)["record"]
		if err := e.p.View(e.ctx, "b", func(v store.View) error {
			fa, ok, err := store.First(v, store.ThreadFacts+out.Thread.String())
			if err != nil || !ok || fa.I != 0 {
				t.Fatalf("the thread's first step: %+v %v %v", fa, ok, err)
			}
			st, err := store.ReadStep(v, fa.Record)
			if err != nil {
				return err
			}
			b, ok, err := v.Get(st.Kernel.Bytes())
			if err != nil || !ok {
				t.Fatalf("the kernel part: %v %v", ok, err)
			}
			k, err := dagcbor.Map(b)
			if err != nil {
				return err
			}
			if k["method"] != "kernel.commit" || st.At != x.at.UnixMilli() {
				t.Fatalf("the admitting step: method %v, at %v; want kernel.commit at %d", k["method"], st.At, x.at.UnixMilli())
			}
			// The stored request is the one its door built, its body as the row's type mapped it (format
			// 38: no `received`; the stored record's hash is the thread's): its method, path, query and
			// headers the arrival's.
			dc, ok := k["door"].(cid.Cid)
			ac, req := st.Arrival["request"].(cid.Cid)
			if !ok || !req || k["request"] != nil {
				t.Fatalf("the kernel part names no door, or the arrival no request record: %v %v", k, st.Arrival)
			}
			db, ok, err := v.Get(dc.Bytes())
			if err != nil || !ok {
				t.Fatalf("the door: %v %v", ok, err)
			}
			door, err := dagcbor.Map(db)
			if err != nil {
				return err
			}
			if _, has := door["received"]; has {
				t.Fatalf("the door names a record received: %v", door)
			}
			sb, ok, err := v.Get(ac.Bytes())
			if err != nil || !ok {
				t.Fatalf("the stored request: %v %v", ok, err)
			}
			stored, err := dagcbor.Map(sb)
			if err != nil {
				return err
			}
			sp, _ := stored["payload"].(map[string]any)
			ap, _ := rec.(map[string]any)["payload"].(map[string]any)
			for _, f := range []string{"method", "path", "query", "headers"} {
				if fmt.Sprint(sp[f]) != fmt.Sprint(ap[f]) {
					t.Fatalf("the stored request's %s %v, the arrival's %v", f, sp[f], ap[f])
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		r, err := e.settled("b", out)
		if err != nil {
			t.Fatal(err)
		}
		wantCommitted(t, r, k)
		vs, _ := e.s.Versions(chain.ProofTxName(*g.TxID()))
		if len(vs) != 1 {
			t.Fatalf("g: %d versions of its proof (the refused part's landed?)", len(vs))
		}
		g.MerklePath = pathS // proven by s's path's record
		e.wantProven(g, base+1)
		e.wantUnproven(k)
		e.wantFollows("b", k)
	})
}

// countOf: how often hs names tx.
func countOf(hs []chainhash.Hash, tx *transaction.Transaction) int {
	n := 0
	for _, h := range hs {
		if h.IsEqual(tx.TxID()) {
			n++
		}
	}
	return n
}

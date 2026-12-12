package chain_test

import (
	"testing"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/ipfs/go-cid"
	mh "github.com/multiformats/go-multihash"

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
//  1. setup (as TestPartBeforeHeaderNeverLeavesProvenPending, the header first): s mined with g in a
//     block whose header is NOT taken yet; s's proof held, so g's proof is held under a root not ours
//     yet. g is a fresh spend: its scripts were never run.
//  2. Pool.Enter of the submit of g at instance b. The VIEW PASS: chain.check runs g's scripts
//     (`verified` g: into the arrival's note; the shared set keeps nothing); g's half says pending,
//     relying on the header at that height being absent. The pass builds a step: one job.
//  3. The job's write of the pass's step (Writer.Commit): inside its Commit, before the store commits
//     (the env's save hook, saveOnce), the chain service takes that header (TakeHeaders: the chain
//     area's own writes; not the pool's queue).
//  4. The write is refused (its half's condition on the absent header fails). Inside the job the
//     arrival runs again on the writer with the same bytes and time: chain.check asks `validated` g —
//     the note says yes, no scripts run — and g's half now says mined; written. Reruns 1.
func TestRerunSameArrivalSameTimeScriptsOnce(t *testing.T) {
	eachEnv(t, func(t *testing.T, e *env) {
		f := e.funded(2)
		e.mustCommit("a", beefOf(t, f), f)
		base := e.c.Height()
		s, g := e.c.Spend(f, 0, 900, nil), e.c.Spend(f, 1, 900, nil)
		beefS, beefG := txidOnly(t, s, f), txidOnly(t, g, f) // no proofs in them
		raw := e.c.MineTogether(s, g)                        // not taken yet
		e.mustCommit("a", beefS, s)
		if err := e.s.OfferProof(e.ctx, *s.TxID(), s.MerklePath.Bytes()); err != nil {
			t.Fatal(err) // s's path names g: g's proof is held under a root not ours yet
		}
		e.boot("b")
		chain.KeepValidated(e.s, 0) // the shared validated set off: only the note can say yes
		e.sw.noted()

		var passVerified, passAsked [][]chainhash.Hash
		took := false
		e.st.saveOnce("b", func() {
			v, a, _ := e.sw.noted() // what the view pass asked and reported
			passVerified, passAsked = append(passVerified, v), append(passAsked, a)
			if _, err := e.s.TakeHeaders(e.ctx, base+1, [][]byte{raw}); err != nil {
				t.Error(err)
				return
			}
			took = true
		})
		x := submit(beefG)
		out, err := e.p.Enter(e.ctx, "b", x.a, x.at)
		e.st.setSave(nil)
		if err != nil {
			t.Fatal(err)
		}
		if !took {
			t.Fatal("the header was not taken between the view pass and the job's write")
		}
		if !out.Wrote || out.Response != nil || out.Reruns != 1 {
			t.Fatalf("the submit: wrote %v, response %v, %d reruns; want written after 1 rerun", out.Wrote, out.Response, out.Reruns)
		}

		// The scripts ran once: the pass reported g verified; the rerun asked `validated` g and
		// reported nothing verified (with the shared set off, a second `verified` g would mean the
		// scripts ran again).
		rerunVerified, rerunAsked, _ := e.sw.noted()
		sameIDs(t, "the view pass's verified", passVerified[0], g)
		if countOf(passAsked[0], g) != 1 {
			t.Fatalf("the view pass asked validated %v, want g once", passAsked[0])
		}
		sameIDs(t, "the rerun's verified", rerunVerified)
		if countOf(rerunAsked, g) != 1 {
			t.Fatalf("the rerun asked validated %v, want g once", rerunAsked)
		}
		if e.s.Validated(*g.TxID()) {
			t.Fatal("the shared validated set holds g (it was to keep nothing)")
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
			// A kernel.beef request's record is stored with its body replaced by the BEEF's envelope
			// (scheduler.zig chainCheck, KF3); the record as received is named by its hash, the
			// door's `received`: it must be the hash of the arrival's record.
			dc, ok := k["door"].(cid.Cid)
			if _, req := st.Arrival["request"].(cid.Cid); !ok || !req || k["request"] != nil {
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
			want, err := cid.Prefix{Version: 1, Codec: cid.DagCBOR, MhType: mh.SHA2_256, MhLength: -1}.Sum(dagcbor.MustEncode(rec))
			if err != nil {
				return err
			}
			if got, ok := door["received"].(cid.Cid); !ok || !got.Equals(want) {
				t.Fatalf("the record received %v, want the arrival's %s", door["received"], want)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		r, err := e.settled("b", out)
		if err != nil {
			t.Fatal(err)
		}
		wantCommitted(t, r, g)
		vs, _ := e.s.Versions(chain.TxName(*g.TxID()))
		if len(vs) != 1 {
			t.Fatalf("g: %d status versions (the refused part's pending landed?)", len(vs))
		}
		e.wantStatus(g, "mined")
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

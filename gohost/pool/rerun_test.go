package pool

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/ipfs/go-cid"

	"github.com/shruggr/skein/gohost/chain"
	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/kernel"
	"github.com/shruggr/skein/gohost/store"
	"github.com/shruggr/skein/gohost/store/mem"
	"github.com/shruggr/skein/gohost/testsupport/chaintest"
)

// No recheck (design-agreed-2026-12-05 sections 2b, 2b-2; plan-ka-stage5 section 0): a pass's step is
// written in ONE conditional write, its conditions what the pass read; when one is lost (the
// store's refusal), the call runs again on the same arrival and time inside the writer's job, and
// its answer is the truth. Another write landing between the pass and the job's write is no
// condition.

// The instance moved since the view pass (another request, reading other facts, committed first): no
// rerun (design 2b-2: a moved step alone does not rerun a call), written once after it.
func TestNoRerunForAnotherCommit(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		s := mem.New()
		p, _ := newPool(t, e, s, Config{})
		makeInstance(t, p, "a")
		a := request("/ping", []byte("x"))
		r := passWithStep(t, p, "a", a)
		commit(t, p, "a", "/ping")
		n := logLen(t, p, "a")
		c, err := commitOn(t, p, "a", a, r)
		if err != nil || !committed(c) || c.Reruns != 0 {
			t.Fatalf("%+v %v", c, err)
		}
		if logLen(t, p, "a") != n+1 {
			t.Fatal("not written once")
		}
	})
}

// The store refuses every write (a read changed: store.ErrRefused): MaxReruns reruns, then
// ErrContended — an ErrNotAppended, the front's "nothing was recorded; send it again" — nothing
// written, and the pool still serves the next request.
func TestRerunBound(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		f := &faulty{Engine: mem.New()}
		p, _ := newPool(t, e, f, Config{Size: 1})
		makeInstance(t, p, "a")
		a := request("/ping", nil)
		r := passWithStep(t, p, "a", a)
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
			t.Fatal("a lost write was written")
		}
		commit(t, p, "a", "/ping")
	})
}

// Two different BEEFs spending one output, each passed on its own instance before either is
// written; the second's pass records it with the module (the output unspent as it reads) and,
// before its write lands, the first is written: the second's write loses the chain's condition (the
// store's refusal), its call again refuses with the module's ERR_SPENT naming the spender, nothing
// of it anywhere.
func TestRerunStore(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		eachStore(t, func(t *testing.T, s store.Engine) {
			fs := &faulty{Engine: s}
			svc, p, _, c, f := chainEnv(t, e, fs, 1, nil, Config{Size: 4})
			bootTxstatus(t, p, fs, "ts")
			bootTxstatus(t, p, fs, "tu")
			a, b := c.Spend(f, 0, 900, nil), c.Spend(f, 0, 800, nil)
			aa, ab := request("/txstatus/submit", chaintest.BEEF(t, a)), request("/txstatus/submit", chaintest.BEEF(t, b))
			ra, rb := passWithStep(t, p, "ts", aa), passWithStep(t, p, "tu", ab)
			n := logLen(t, p, "tu")
			var once sync.Once
			fs.set(func(set string) error {
				if set == "tu" {
					once.Do(func() {
						if ca, err := commitOn(t, p, "ts", aa, ra); err != nil || !committed(ca) || ca.Reruns != 0 {
							t.Errorf("%+v %v", ca, err)
						}
					})
				}
				return nil
			}, nil)
			cb, err := commitOn(t, p, "tu", ab, rb)
			fs.set(nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			ref := refusedOf(cb)
			if cb.Reruns != 1 || ref["code"] != "ERR_SPENT" || !strings.Contains(ref["reason"].(string), a.TxID().String()) {
				t.Fatalf("%d reruns: %v", cb.Reruns, ref)
			}
			if logLen(t, p, "tu") != n || statusOf(t, svc, b) != nil || statusOf(t, svc, a) != "pending" {
				t.Fatal("the loser was written, or the winner not")
			}
			v, _ := s.View("tu")
			defer v.Close()
			if ok, _ := v.Has(chain.TxCID(*b.TxID()).Bytes()); ok {
				t.Fatal("the loser's transaction was written")
			}
		})
	})
}

// Race (e) (plan-ka-chain 2.5; plan-ka-stage5 7.2): two chain status answers of one followed
// transaction {answer: {from: "chain", name: "kernel/chain/tx/<txid>", body}}, each passed on its own
// writer below the queue (two deliveries on two writers sharing no queue), both against the same
// version of the follow fact. THE INTERLEAVING: pass on wa, pass on wb, wa's write lands (it takes
// its version), then wb's write: refused — the follow fact its call read changed (watched,
// refusedOn) — and its call again, the same arrival and time, decides:
//   - "later first": the later word (version v+1, rejected) lands first; the mined word's (v, its
//     proof) call again reads v+1: 409 ERR_NOT_NEWER, nothing of it written;
//   - "next lands": the mined word (v) lands first; the later word's call again reads v and takes
//     v+1: written (one rerun);
//   - "same twice": the same mined word delivered twice: one answer, one thread (kernel-zig
//     scheduler.zig statusRead reads the answer's thread before the follow fact): wb's write is
//     refused on its read of kernel/thread/<T> (the follow fact it read changed too; the store names
//     the first changed read it holds), and its call again finds T written: {commit: {thread: T}},
//     nothing written.
//
// This is what lets the old already_taken re-check go: the follow fact's read held by the write
// decides.
func TestRerunStatus(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		eachStore(t, func(t *testing.T, s store.Engine) {
			ctx := context.Background()
			ws := &watched{Engine: s}
			svc, p, _, c, f := chainEnv(t, e, ws, 3, nil, Config{})
			for i, tc := range []string{"later first", "next lands", "same twice"} {
				h := fmt.Sprintf("ts%d", i)
				bootTxstatus(t, p, ws, h)
				tx := c.Spend(f, uint32(i), 900, nil)
				sub := request("/txstatus/submit", chaintest.BEEF(t, tx))
				if cs, err := commitOn(t, p, h, sub, passWithStep(t, p, h, sub)); err != nil || !committed(cs) {
					t.Fatalf("%s: %+v %v", tc, cs, err)
				}
				if _, err := svc.TakeHeaders(ctx, c.Height()+1, [][]byte{c.Mine(tx)}); err != nil {
					t.Fatal(err)
				}
				if err := svc.OfferProof(ctx, *tx.TxID(), tx.MerklePath.Bytes()); err != nil {
					t.Fatal(err)
				}
				name := store.ChainTxPrefix + tx.TxID().String()
				answer := func(body any) arrival {
					return arrival{map[string]any{"answer": map[string]any{"from": "chain", "name": name, "body": body}}, tick()}
				}
				// mined, its proof: the chain's own body.
				b1, err := svc.StatusBody(ctx, *tx.TxID(), nil)
				if err != nil || b1 == nil {
					t.Fatalf("%v %v", b1, err)
				}
				// a later word, no proof: the same body a version on.
				later, err := dagcbor.Map(b1)
				if err != nil {
					t.Fatal(err)
				}
				v, _ := later["version"].(int64)
				later["version"] = v + 1
				rec := later["record"].(map[string]any)
				rec["status"] = "rejected"
				delete(rec, "height")
				delete(later, "proof")
				var x, y arrival
				switch tc {
				case "later first":
					x, y = answer(later), answer(b1)
				case "next lands":
					x, y = answer(b1), answer(later)
				case "same twice":
					x, y = answer(b1), answer(b1)
				}
				below(t, p, h, func(wa *Writer) {
					below(t, p, h, func(wb *Writer) {
						rx, ry := passW(t, wa, x), passW(t, wb, y)
						if len(ry.Reads) == 0 {
							t.Fatalf("%s: the status's pass noted no read", tc)
						}
						cx := commitW(t, wa, x, rx)
						n, keys := logLen(t, p, h), dump(t, s, h)
						from := ws.count()
						cy, err := commitIn(wb, y, ry)
						if err != nil {
							t.Fatalf("%s: %v", tc, err)
						}
						cs := ws.since(from)
						if len(cs) == 0 {
							t.Fatalf("%s: no write", tc)
						}
						if tc == "same twice" {
							// both reads changed; the store names the first it holds: the answer's thread
							refusedOn(t, cs[0].err, store.ThreadFacts+cx.Thread.String())
						} else {
							refusedOn(t, cs[0].err, name)
						}
						if cy.Reruns != 1 {
							t.Fatalf("%s: %+v", tc, cy)
						}
						switch tc {
						case "later first":
							if cy.Wrote || cy.Response == nil || cy.Response.Code() != "ERR_NOT_NEWER" {
								t.Fatalf("%s: %+v %s", tc, cy, bodyOf(cy.Response))
							}
						case "next lands":
							if !cy.Wrote || !committed(cy) || len(cs) != 2 || cs[1].err != nil {
								t.Fatalf("%s: %+v %s; writes %+v", tc, cy, bodyOf(cy.Response), cs)
							}
						case "same twice":
							if cy.Wrote || !committed(cy) || !cy.Thread.Equals(cx.Thread) {
								t.Fatalf("%s: %+v %s, want {thread: %s}", tc, cy, bodyOf(cy.Response), cx.Thread)
							}
						}
						if !cy.Wrote && (len(cs) != 1 || logLen(t, p, h) != n || dump(t, s, h) != keys) {
							t.Fatalf("%s: the refused answer wrote something", tc)
						}
					})
				})
				want := map[string]any{"later first": "rejected", "next lands": "rejected", "same twice": "mined"}[tc]
				onView(t, p, h, func(v2 store.View) {
					got := readMap(t, v2, latestOn(t, v2, name).Record)
					if got["status"] != want {
						t.Errorf("%s: %v, want status %v", tc, got, want)
					}
				})
			}
		})
	})
}

// What a signing step states is reported only after its save (Q-T6), and a rerun gets the same
// answer (kernel-app stage 8): a request waits on a signing thread whose due write (the third save:
// the commit, the handler's step, the signing step, each its own job) loses a condition (the
// store's refusal) — the host calls again in the same job, the wallet is asked again, and the
// landed step's frame is the wallet's first answer, byte for byte — or fails (a disk error): that
// due call answers the error, nothing of the step is reported, the thread stays due, and the due
// service's call made again lands it once. For each call a signing step makes: getPublicKey,
// createHMAC, createSignature, decrypt, and encrypt (plan-ka-signer: its number the step's own draw,
// so the run again draws the same number and answers the same bytes).
func TestRerunAnswersAfterSave(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		for _, c := range []struct {
			name  string
			fail  func() func(string) error
			asked int64
		}{
			{"again-store-once", func() func(string) error { return failNth("a", 3, 1, &store.Refused{Key: []byte("k")}) }, 2},
			{"failed-save-once", func() func(string) error { return failNth("a", 3, 1, errDisk) }, 1},
		} {
			t.Run(c.name, func(t *testing.T) {
				ik, client := newKey(t), newKey(t)
				for name, frame := range keyRequests(t, ik, client) {
					f := &faulty{Engine: mem.New()}
					wl, asked := counted(t, e, ik)
					p, rec := newPool(t, e, f, Config{Size: 1, Wallet: wl})
					makeSigner(t, p, "a", ik)
					var want []byte
					if name != "encrypt" {
						want = answerOn(t, wl, frame)
					}
					asked.Store(0)
					emits := len(rec.emits("a"))
					f.set(c.fail(), nil)
					arr := signedTo(t, client, ik, "/sign", frame)
					out, err := commitOn(t, p, "a", arr, passWithStep(t, p, "a", arr))
					if err != nil {
						t.Fatalf("%s: %v", name, err)
					}
					dueErr := runDue(p, "a")
					f.set(nil, nil)
					if (dueErr != nil) != (c.asked == 1) {
						t.Fatalf("%s: the due calls: %v", name, dueErr)
					}
					th := threadOf(out)
					st := signingThreadOf(t, rec, "a", th)
					wantAsked := c.asked
					if c.asked == 1 { // the failed save: nothing of the step; due again, it lands once
						if _, n := factOf(rec.facts("a"), st); n != 0 {
							t.Fatalf("%s: a step never saved reported %d steps", name, n)
						}
						if err := runDue(p, "a"); err != nil {
							t.Fatalf("%s: %v", name, err)
						}
						wantAsked = 2
					}
					if _, n := factOf(rec.facts("a"), st); n != 1 {
						t.Fatalf("%s: %d steps of the signing thread", name, n)
					}
					if asked.Load() != wantAsked {
						t.Fatalf("%s: the wallet was asked %d times", name, asked.Load())
					}
					if name == "encrypt" { // each run asked the wallet, drew the same number, answered the same bytes
						answers, draws := asked.all()
						if int64(len(answers)) != wantAsked || int64(len(draws)) != wantAsked {
							t.Fatalf("encrypt: %d answers, %d draws", len(answers), len(draws))
						}
						for i := range answers {
							if !bytes.Equal(answers[i], answers[0]) || !bytes.Equal(draws[i], draws[0]) {
								t.Fatalf("encrypt: run %d answered %x (draw %x), the first %x (draw %x)", i, answers[i], draws[i], answers[0], draws[0])
							}
						}
						want = answers[0]
					}
					d := doneOf(t, p, "a", lastStep(t, p, "a", st))
					if string(d["frame"].([]byte)) != string(want) {
						t.Fatalf("%s: the landed frame %x, the wallet's first answer %x", name, d["frame"], want)
					}
					if m := rec.kernelOf(t, "a", lastStep(t, p, "a", th)); asMap(t, m["end"])["done"] == nil {
						t.Fatalf("%s: the waiter: %v", name, m)
					}
					if len(rec.emits("a")) != emits {
						t.Fatalf("%s: app facts", name)
					}
				}
			})
		}
	})
}

// A pass that read ANOTHER instance's fact (the fixture app's /txstatus/peek: B reads A's fact
// through the one read with a source): the read is a condition of B's write. Nothing changed: one
// call, written. A said again between B's pass and B's write: B's write loses the condition (the
// store's refusal), the call runs again, and B's step records the NEWER version.
func TestRerunPeek(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		eachStore(t, func(t *testing.T, s store.Engine) {
			p, _ := newPool(t, e, s, Config{})
			bootTxstatus(t, p, s, "a")
			bootTxstatus(t, p, s, "b")
			const name = "txstatus/said/x"
			say := func(v int64) {
				t.Helper()
				r := request("/txstatus/say", dagcbor.MustEncode(map[string]any{"name": name, "value": v}))
				if c, err := commitOn(t, p, "a", r, passWithStep(t, p, "a", r)); err != nil || !committed(c) {
					t.Fatalf("say %d: %+v %v", v, c, err)
				}
				if err := runDue(p, "a"); err != nil { // its handler's step says it
					t.Fatal(err)
				}
			}
			peek := request("/txstatus/peek", dagcbor.MustEncode(map[string]any{"source": "a", "name": name}))
			peeked := func() map[string]any {
				if err := runDue(p, "b"); err != nil { // the peek's handler step records what it peeked
					t.Fatal(err)
				}
				var out map[string]any
				onView(t, p, "b", func(v store.View) { out = readMap(t, v, latestOn(t, v, "txstatus/peeked/a/"+name).Record) })
				return out
			}

			// Nothing changed between the pass and the write: one call, written.
			say(1)
			r := passWithStep(t, p, "b", peek)
			if len(r.Reads) == 0 {
				t.Fatal("the peek's pass noted no read of a")
			}
			c, err := commitOn(t, p, "b", peek, r)
			if err != nil || !committed(c) || c.Reruns != 0 {
				t.Fatalf("%+v %v", c, err)
			}
			a1 := latestOf(t, p, "a", name).Record
			got := peeked()
			v1, _ := got["version"].([]byte)
			if asMap(t, got["record"])["value"] != int64(1) || !got["cid"].(cid.Cid).Equals(a1) || len(v1) == 0 {
				t.Fatalf("plain: %v, a's latest %s", got, a1)
			}

			// A says again between B's pass and B's write. (`/txstatus/peek` polls a's state: the same
			// request again is the first peek's thread, kernel-app stage 1 — this peek carries a field
			// the app ignores, `n`, to be a request of its own.)
			peek2 := request("/txstatus/peek", dagcbor.MustEncode(map[string]any{"source": "a", "name": name, "n": int64(2)}))
			r = passWithStep(t, p, "b", peek2)
			say(2)
			a2 := latestOf(t, p, "a", name).Record
			n := logLen(t, p, "b")
			c, err = commitOn(t, p, "b", peek2, r)
			if err != nil || !committed(c) || c.Reruns != 1 {
				t.Fatalf("%+v %v", c, err)
			}
			if logLen(t, p, "b") != n+1 {
				t.Fatal("not one entry")
			}
			got = peeked()
			v2, _ := got["version"].([]byte)
			if asMap(t, got["record"])["value"] != int64(2) || !got["cid"].(cid.Cid).Equals(a2) || bytes.Compare(v2, v1) <= 0 {
				t.Fatalf("after the rerun: %v, a's newer %s (the first peek's version %x)", got, a2, v1)
			}
		})
	})
}

// Kernel-app stage 1: the same unsigned request twice is one thread, handled once. Entered after the
// first was written: its view pass answers {commit: {thread}} naming it (no step built, no check
// run), and Pool.Enter queues no job — no rerun, nothing written. One entry. (The race — both passes
// made before either write, on two pools sharing no queue — is TestIdenticalUnsignedTwiceAtOnce.)
func TestSameRequestOneThread(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		eachStore(t, func(t *testing.T, s store.Engine) {
			p, _ := newPool(t, e, s, Config{})
			makeInstance(t, p, "a")
			x := request("/ping", []byte("same"))
			n := logLen(t, p, "a")
			c, err := enter(t, p, "a", x)
			if err != nil || !committed(c) || !c.Wrote {
				t.Fatalf("%+v %v", c, err)
			}
			th := threadOf(c)
			if r := passOn(t, p, "a", x); r.Step != nil || r.Response != nil || !r.Thread.Equals(th) {
				t.Fatalf("want {thread: %s}: %+v", th, r.Out)
			}
			keys := dump(t, s, "a")
			c2, err := enter(t, p, "a", request("/ping", []byte("same")))
			if err != nil || c2.Reruns != 0 || c2.Wrote || !committed(c2) || !c2.Thread.Equals(th) {
				t.Fatalf("want {thread: %s}, nothing written: %+v %v", th, c2, err)
			}
			if logLen(t, p, "a") != n+1 || dump(t, s, "a") != keys {
				t.Fatalf("log %d, want %d: the same request logged twice", logLen(t, p, "a"), n+1)
			}
			wantOneThread(t, p, "a", th)
		})
	})
}

// wantOneThread: once the due service has run what is due (runDue), thread th of h has one
// admitting step (`kernel.commit`, its first, place 0) and its handler ran once (one more step of its
// own, place 0).
func wantOneThread(t testing.TB, p *Pool, h string, th cid.Cid) {
	t.Helper()
	if err := runDue(p, h); err != nil {
		t.Fatal(err)
	}
	onView(t, p, h, func(v store.View) {
		var methods []any
		for _, f := range versionsOf(t, v, store.ThreadFacts+th.String()) {
			if f.I != 0 {
				continue // a marker naming th
			}
			methods = append(methods, kernelPartOf(t, v, readMap(t, v, f.Record))["method"])
		}
		if len(methods) != 2 || methods[0] != "kernel.commit" || methods[1] == "kernel.commit" {
			t.Fatalf("thread %s: steps %v, want its admitting step and one handler step", th, methods)
		}
	})
}

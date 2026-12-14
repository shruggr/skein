package pool

import (
	"bytes"
	"errors"
	"sync"
	"testing"

	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/ipfs/go-cid"

	"github.com/shruggr/skein/gohost/chain"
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
// before its write lands, the first is written: the second's write lands too, no rerun (the chain
// refuses no unproven rival; an unproven spend states no condition the first could break). Both
// transactions are in the chain area and in their own instance; neither is proven.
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
			if !committed(cb) || !cb.Wrote || cb.Reruns != 0 {
				t.Fatalf("%+v %s", cb, bodyOf(cb.Response))
			}
			if logLen(t, p, "tu") != n+1 || !heldBy(t, svc, a) || !heldBy(t, svc, b) || provenOn(t, svc, a) || provenOn(t, svc, b) {
				t.Fatal("not both written, or one proven")
			}
			for h, tx := range map[string]*transaction.Transaction{"ts": a, "tu": b} {
				v, _ := s.View(h)
				ok, _ := v.Has(chain.TxCID(*tx.TxID()).Bytes())
				v.Close()
				if !ok {
					t.Fatalf("%s's transaction not in %s", tx.TxID(), h)
				}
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

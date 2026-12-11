package pool

import (
	"bytes"
	"context"
	"errors"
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

// No recheck (design-agreed-2026-12-05 sections 2b, 2b-2): a commit's write 1 (its entry) is one
// conditional write, its conditions what the CHECK read; when one is lost (the kernel's `again`, kind
// store), the CHECK runs again on the same arrival inside the writer's turn, and its answer is the
// truth. Another commit landing between the check and the COMMIT is no condition.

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

// The log moved since the CHECK (another request, reading other facts, committed first): no rerun
// (design 2b-2: a moved slot alone does not rerun a check), written once after it.
func TestNoRerunForAnotherCommit(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		s := mem.New()
		p, _ := newPool(t, e, s, Config{})
		makeInstance(t, p, "a")
		a := request("/ping", []byte("x"))
		r := checkOn(t, p, "a", a)
		commit(t, p, "a", "/ping")
		n := logLen(t, p, "a")
		c, err := commitOn(t, p, "a", a, r)
		if err != nil || committed(c) == nil || c.Reruns != 0 {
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
		p, _ := newPool(t, e, f, Config{Size: 1})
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
		commit(t, p, "a", "/ping")
	})
}

// Two different BEEFs spending one output, each checked on its own instance before either is
// written; the second's COMMIT records it with the module (the output unspent as it reads) and, before
// its write lands, the first is written: the second's write loses the chain's condition (`again`, kind
// store), its CHECK again refuses with the module's ERR_SPENT naming the spender, nothing of it
// anywhere.
func TestRerunStore(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		eachStore(t, func(t *testing.T, s store.Engine) {
			fs := &faulty{Engine: s}
			svc, p, _, c, f := chainEnv(t, e, fs, 1, nil, Config{Size: 4})
			bootTxstatus(t, p, fs, "ts")
			bootTxstatus(t, p, fs, "tu")
			a, b := c.Spend(f, 0, 900, nil), c.Spend(f, 0, 800, nil)
			aa, ab := request("/txstatus/submit", chaintest.BEEF(t, a)), request("/txstatus/submit", chaintest.BEEF(t, b))
			ra, rb := checkOn(t, p, "ts", aa), checkOn(t, p, "tu", ab)
			n := logLen(t, p, "tu")
			var once sync.Once
			fs.set(func(set string) error {
				if set == "tu" {
					once.Do(func() {
						if ca, err := commitOn(t, p, "ts", aa, ra); err != nil || committed(ca) == nil || ca.Reruns != 0 {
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
			ref := asMap(t, asMap(t, mustDecode(t, cb.Reply.OK))["refused"])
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

// Two statuses of one followed transaction checked against the same version of the follow fact
// (plan-ka-chain 2.5): the one committed first is taken; the other's COMMIT reads the follow fact
// again in its own write (it makes the fact's next content from it) and refuses it, 409
// ERR_NOT_NEWER, nothing of it written.
func TestRerunStatus(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		eachStore(t, func(t *testing.T, s store.Engine) {
			ctx := context.Background()
			svc, p, _, c, f := chainEnv(t, e, s, 1, nil, Config{})
			bootTxstatus(t, p, s, "ts")
			tx := c.Spend(f, 0, 900, nil)
			sub := request("/txstatus/submit", chaintest.BEEF(t, tx))
			if cs, err := commitOn(t, p, "ts", sub, checkOn(t, p, "ts", sub)); err != nil || committed(cs) == nil {
				t.Fatalf("%+v %v", cs, err)
			}
			if _, err := svc.TakeHeaders(ctx, c.Height()+1, [][]byte{c.Mine(tx)}); err != nil {
				t.Fatal(err)
			}
			if err := svc.OfferProof(ctx, *tx.TxID(), tx.MerklePath.Bytes()); err != nil {
				t.Fatal(err)
			}
			name := store.ChainTxPrefix + tx.TxID().String()
			answer := func(body any) map[string]any {
				return map[string]any{"answer": map[string]any{"from": "chain", "name": name, "body": body}, "time": request("", nil)["time"]}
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
			a1, a2 := answer(b1), answer(later)
			r1 := checkOn(t, p, "ts", a1)
			if len(r1.Reads) == 0 {
				t.Fatal("the status's CHECK noted no read")
			}
			if c2, err := commitOn(t, p, "ts", a2, checkOn(t, p, "ts", a2)); err != nil || committed(c2) == nil {
				t.Fatalf("%+v %v", c2, err)
			}
			c1, err := commitOn(t, p, "ts", a1, r1)
			if err != nil || c1.Reruns != 0 || refusedOf(c1)["code"] != "ERR_NOT_NEWER" {
				t.Fatalf("%+v %v", c1, err)
			}
			if err := p.View(ctx, "ts", func(c *Call) error {
				rows := ok(t)(c.Op("events", map[string]any{"name": name, "latest": true})).([]any)
				got := asMap(t, asMap(t, rows[0])["record"])
				if len(rows) != 1 || got["status"] != "rejected" || got["version"] != v+1 {
					t.Errorf("%v, want the later status", got)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	})
}

// What a signing step states is reported only after its save (Q-T6), and a rerun gets the same
// answer (kernel-app stage 8): a request waits on a signing thread whose due write (the third save:
// the commit, the handler's step, the signing step, each its own job) loses a condition (`again`,
// kind store) — the kernel runs the step again in the same call, the wallet is asked again, and the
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
					out, err := commitOn(t, p, "a", arr, checkOn(t, p, "a", arr))
					if err != nil {
						t.Fatalf("%s: %v", name, err)
					}
					dueErr := runDue(p, "a")
					f.set(nil, nil)
					if (dueErr != nil) != (c.asked == 1) {
						t.Fatalf("%s: the due calls: %v", name, dueErr)
					}
					th := committed(out)["thread"].(cid.Cid)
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

// latestOf: the latest event of name in h's index ({name, place, cid, record}).
// ownRecordCID: the CID of an instance's own fact row's record (dag-cbor, sha2-256): the row names
// no `cid` since format 27 (a source row still does: what the peek records); since runtime stage B
// (objects) its `id` is that CID.
func ownRecordCID(t testing.TB, row map[string]any) cid.Cid {
	t.Helper()
	if _, named := row["cid"]; named || len(row) != 4 {
		t.Fatalf("an own row is {name, place, record, id}: %v", row)
	}
	c, err := cid.V1Builder{Codec: cid.DagCBOR, MhType: 0x12}.Sum(dagcbor.MustEncode(row["record"]))
	if err != nil {
		t.Fatal(err)
	}
	if id, _ := row["id"].(cid.Cid); !id.Equals(c) {
		t.Fatalf("an own row's id is its record's CID: %v", row)
	}
	return c
}

func latestOf(t testing.TB, p *Pool, h, name string) map[string]any {
	t.Helper()
	var out map[string]any
	if err := p.View(context.Background(), h, func(c *Call) error {
		rows := ok(t)(c.Op("events", map[string]any{"name": name, "latest": true})).([]any)
		if len(rows) != 1 {
			t.Fatalf("%s at %s: %v", name, h, rows)
		}
		out = asMap(t, rows[0])
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

// A CHECK that read ANOTHER instance's fact (the fixture app's /txstatus/peek: B reads A's fact
// through the one read with a source): the read is a condition of B's commit. Nothing changed:
// one CHECK, written. A said again between B's CHECK and B's COMMIT: B's commit loses the condition
// (`again`, kind store), its CHECK runs again, and B's entry records the NEWER version.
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
				if c, err := commitOn(t, p, "a", r, checkOn(t, p, "a", r)); err != nil || committed(c) == nil {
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
				return latestOf(t, p, "b", "txstatus/peeked/a/"+name)
			}

			// Nothing changed between the CHECK and the COMMIT: one CHECK, written.
			say(1)
			r := checkOn(t, p, "b", peek)
			if len(r.Reads) == 0 {
				t.Fatal("the peek's CHECK noted no read of a")
			}
			c, err := commitOn(t, p, "b", peek, r)
			if err != nil || committed(c) == nil || c.Reruns != 0 {
				t.Fatalf("%+v %v", c, err)
			}
			a1 := ownRecordCID(t, latestOf(t, p, "a", name))
			got := asMap(t, peeked()["record"])
			v1, _ := got["version"].([]byte)
			if asMap(t, got["record"])["value"] != int64(1) || !got["cid"].(cid.Cid).Equals(a1) || len(v1) == 0 {
				t.Fatalf("plain: %v, a's latest %s", got, a1)
			}

			// A says again between B's CHECK and B's COMMIT. (`/txstatus/peek` polls a's state: the same
			// request again is the first peek's thread, kernel-app stage 1 — this peek carries a field
			// the app ignores, `n`, to be a request of its own.)
			peek2 := request("/txstatus/peek", dagcbor.MustEncode(map[string]any{"source": "a", "name": name, "n": int64(2)}))
			r = checkOn(t, p, "b", peek2)
			say(2)
			a2 := ownRecordCID(t, latestOf(t, p, "a", name))
			n := logLen(t, p, "b")
			c, err = commitOn(t, p, "b", peek2, r)
			if err != nil || committed(c) == nil || c.Reruns != 1 {
				t.Fatalf("%+v %v", c, err)
			}
			if logLen(t, p, "b") != n+1 {
				t.Fatal("not one entry")
			}
			got = asMap(t, peeked()["record"])
			v2, _ := got["version"].([]byte)
			if asMap(t, got["record"])["value"] != int64(2) || !got["cid"].(cid.Cid).Equals(a2) || bytes.Compare(v2, v1) <= 0 {
				t.Fatalf("after the rerun: %v, a's newer %s (the first peek's version %x)", got, a2, v1)
			}
		})
	})
}

// Kernel-app stage 1: the same unsigned request twice is one thread, handled once. Checked after
// the first committed, the CHECK answers {thread} naming it (no READY, no check run); a READY made
// before the first committed is answered {thread} by its COMMIT, nothing written. One entry.
func TestSameRequestOneThread(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		eachStore(t, func(t *testing.T, s store.Engine) {
			p, _ := newPool(t, e, s, Config{})
			makeInstance(t, p, "a")
			x := request("/ping", []byte("same"))
			early := checkOn(t, p, "a", x)
			n := logLen(t, p, "a")
			c, err := commitOn(t, p, "a", x, early)
			if err != nil || committed(c) == nil {
				t.Fatalf("%+v %v", c, err)
			}
			th, _ := committed(c)["thread"].(cid.Cid)
			threadIn := func(r kernel.Reply) cid.Cid {
				t.Helper()
				m, err := dagcbor.Map(r.OK)
				got, _ := m["thread"].(cid.Cid)
				if err != nil || len(m) != 1 || !got.Equals(th) {
					t.Fatalf("want {thread: %s}: %v %v", th, m, err)
				}
				return got
			}
			// After: the CHECK names the thread.
			var r kernel.Reply
			if err := p.View(context.Background(), "a", func(c *Call) (err error) { r, err = c.Check(x); return err }); err != nil {
				t.Fatal(err)
			}
			threadIn(r)
			// Before: the READY made before the first committed — its COMMIT names the thread.
			c2, err := commitOn(t, p, "a", x, early)
			if err != nil || c2.Reruns != 0 {
				t.Fatalf("%+v %v", c2, err)
			}
			threadIn(c2.Reply)
			if logLen(t, p, "a") != n+1 {
				t.Fatalf("log %d, want %d: the same request logged twice", logLen(t, p, "a"), n+1)
			}
			wantOneThread(t, p, "a", th)

			// Raced on two writers (§4.3 4): both CHECK the same request at one state; A commits, then
			// B's COMMIT answers {thread: T} (at most one rerun), nothing written.
			x2 := request("/ping", []byte("raced"))
			var t2 cid.Cid
			below(t, p, "a", func(_ *call, wa *Writer) {
				below(t, p, "a", func(_ *call, wb *Writer) {
					ra, rb := checkW(t, wa, x2), checkW(t, wb, x2)
					t2 = threadOf(commitW(t, wa, x2, ra))
					m := logLen(t, p, "a")
					cb, err := wb.Commit(x2, rb)
					m2, _ := dagcbor.Map(cb.Reply.OK)
					if got, _ := m2["thread"].(cid.Cid); err != nil || cb.Reruns > 1 || len(m2) != 1 || !got.Equals(t2) {
						t.Fatalf("want {thread: %s}: %+v %v", t2, cb, err)
					}
					if logLen(t, p, "a") != m {
						t.Fatal("the second copy was written")
					}
				})
			})
			wantOneThread(t, p, "a", t2)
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
	if err := p.View(context.Background(), h, func(c *Call) error {
		var methods []any
		for _, x := range ok(t)(c.Op("events", map[string]any{"name": ThreadFacts + th.String()})).([]any) {
			r := asMap(t, x)
			if asMap(t, r["version"])["i"] != int64(0) {
				continue // a marker naming th
			}
			methods = append(methods, asMap(t, ok(t)(c.Op("get", asMap(t, r["record"])["kernel"])))["method"])
		}
		if len(methods) != 2 || methods[0] != "kernel.commit" || methods[1] == "kernel.commit" {
			t.Fatalf("thread %s: steps %v, want its admitting step and one handler step", th, methods)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

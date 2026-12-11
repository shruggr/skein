package pool

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/ipfs/go-cid"

	"github.com/shruggr/skein/gohost/kernel"
	"github.com/shruggr/skein/gohost/store/mem"
)

// noSignFacts: no `kernel/sign/` fact (the old request for the host) was ever reported.
func noSignFacts(t testing.TB, rec *recorder, h string) {
	t.Helper()
	for _, f := range rec.of(h) {
		if strings.HasPrefix(f.Name, "kernel/sign/") {
			t.Fatalf("a %s fact", f.Name)
		}
	}
}

// Stage 8 "a sign inside a kernel thread with no host round trip": a request whose handler signs and
// waits is answered by the due service's calls alone (its handler's step, the signing thread's, the
// waiter's next, each a job of its own) — the signing thread's one step `kernel.sign` asked the wallet
// once and ended done with go-sdk's frame, verified; nothing came back in from outside, no
// `kernel/sign/` fact was stated.
func TestSignStepNoRoundTrip(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		ik := newKey(t)
		wl, asked := counted(t, ik)
		p, rec := newPool(t, e, mem.New(), Config{Wallet: wl})
		makeSigner(t, p, "a", ik)
		data := []byte("the signed bytes")
		admitted := func() int64 { return logLen(t, p, "a") }
		before := admitted()
		c := commitSigned(t, p, "a", signedTo(t, newKey(t), ik, "/sign", sigRequest(t, data)))
		ans := asMap(t, mustDecode(t, answered(t, p, "a", c)["body"].([]byte)))
		if ans["state"] != "finished" {
			t.Fatalf("%v", ans)
		}
		wantFrame, _ := counted(t, ik)
		want := wantFrame(context.Background(), "a", sigRequest(t, data))
		res := asMap(t, ans["result"])
		if string(res["frame"].([]byte)) != string(want) || res["check"] != "verified" {
			t.Fatalf("%v", res)
		}
		if asked.Load() != 1 {
			t.Fatalf("the wallet was asked %d times", asked.Load())
		}
		s := signingThreadOf(t, rec, "a", committed(c)["thread"].(cid.Cid))
		if _, n := factOf(rec.facts("a"), s); n != 1 {
			t.Fatalf("%d steps of the signing thread", n)
		}
		if m := rec.kernelOf(t, "a", lastStep(t, p, "a", s)); m["method"] != "kernel.sign" {
			t.Fatalf("%v", m)
		}
		noSignFacts(t, rec, "a")
		if admitted() != before+1 {
			t.Fatalf("%d arrivals admitted, want the client's one", admitted()-before)
		}
		stepInvariant(t, p, "a")
	})
}

// Stage 8 (M-7) "a host with no wallet is the host's fault": the signing step's due call fails and
// writes nothing (the waiter still waiting, the signing thread with no step): the kernel dies of it
// and that due call answers the error (the COMMIT and the handler's step, each its own job, written
// before it; the host's due service makes it again after a back-off); a pool whose host has a wallet,
// over the same store, steps it once, and the waiter's due call after it.
func TestSignNoWalletIsHostFault(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		s := mem.New()
		ik := newKey(t)
		p, rec := newPool(t, e, s, Config{})
		makeSigner(t, p, "a", ik)
		arrival := signedTo(t, newKey(t), ik, "/sign", sigRequest(t, []byte("x")))
		c, err := commitOn(t, p, "a", arrival, checkOn(t, p, "a", arrival))
		if err != nil || committed(c) == nil {
			t.Fatalf("the COMMIT's job: %+v %v", c, err)
		}
		if err := runDue(p, "a"); err == nil || !strings.Contains(err.Error(), "answers no wallet") {
			t.Fatalf("the due calls: %v", err)
		}
		th := committed(c)["thread"].(cid.Cid)
		st := signingThreadOf(t, rec, "a", th)
		if _, n := factOf(rec.facts("a"), st); n != 0 {
			t.Fatalf("a host with no wallet wrote %d steps of the signing thread", n)
		}
		if _, err := p.Due(context.Background(), "a", st, time.Now()); err == nil {
			t.Fatal("a due call with no wallet: no error")
		}
		if _, n := factOf(rec.facts("a"), st); n != 0 {
			t.Fatalf("%d steps of the signing thread", n)
		}
		p.Close()
		wl, asked := counted(t, ik)
		q, rq := newPool(t, e, s, Config{Wallet: wl})
		if out, err := q.Due(context.Background(), "a", st, time.Now()); err != nil || !out.Stepped {
			t.Fatalf("%v %v", out, err)
		}
		if asked.Load() != 1 {
			t.Fatalf("the wallet was asked %d times", asked.Load())
		}
		if err := runDue(q, "a"); err != nil { // the waiter's step: the due call its marker tells
			t.Fatal(err)
		}
		if m := rq.kernelOf(t, "a", lastStep(t, q, "a", th)); asMap(t, m["end"])["done"] == nil {
			t.Fatalf("the waiter: %v", m)
		}
	})
}

package pool

import (
	"context"
	"errors"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/bsv-blockchain/go-sdk/wallet/substrates"
	"strings"
	"sync/atomic"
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
		wl, asked := counted(t, e, ik)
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
		oracle, _ := counted(t, e, ik)
		want := answerOn(t, oracle, sigRequest(t, data))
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
		wl, asked := counted(t, e, ik)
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

// encFrame: go-sdk's encrypt frame from ik's instance to client ([2, "certificate field encryption"],
// key "f1"), over pt.
func encFrame(t testing.TB, client *ec.PrivateKey, pt string) []byte {
	return frameOf(t, func(w *substrates.WalletWireTransceiver) {
		_, _ = w.Encrypt(context.Background(), wallet.EncryptArgs{EncryptionArgs: wallet.EncryptionArgs{ProtocolID: wallet.Protocol{SecurityLevel: 2, Protocol: "certificate field encryption"},
			KeyID: "f1", Counterparty: wallet.Counterparty{Type: wallet.CounterpartyTypeOther, Counterparty: client.PubKey()}}, Plaintext: []byte(pt)}, "")
	})
}

// clientReads: client's decryption of ct, made by ik's instance under encFrame's derivation (go-sdk).
func clientReads(t testing.TB, client, ik *ec.PrivateKey, ct []byte) string {
	t.Helper()
	cw, err := wallet.NewCompletedProtoWallet(client)
	if err != nil {
		t.Fatal(err)
	}
	r, err := cw.Decrypt(context.Background(), wallet.DecryptArgs{EncryptionArgs: wallet.EncryptionArgs{ProtocolID: wallet.Protocol{SecurityLevel: 2, Protocol: "certificate field encryption"},
		KeyID: "f1", Counterparty: wallet.Counterparty{Type: wallet.CounterpartyTypeOther, Counterparty: ik.PubKey()}}, Ciphertext: ct}, "")
	if err != nil {
		t.Fatal(err)
	}
	return string(r.Plaintext)
}

// plan-ka-signer "two launches, two numbers": a handler that signs one encrypt frame four times
// launches four signing threads; each draws from its own step's stream, so the four ciphertexts have
// four different IVs, and the client decrypts each. Nothing here rests on the order the due service
// runs the four signing threads in: each one's number is its own thread's.
func TestFourEncryptsFourNumbers(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		ik, client := newKey(t), newKey(t)
		wl, asked := counted(t, e, ik)
		p, _ := newPool(t, e, mem.New(), Config{Wallet: wl})
		makeSigner(t, p, "a", ik)
		c := commitSigned(t, p, "a", signedTo(t, client, ik, "/four", encFrame(t, client, "a field key")))
		ans := asMap(t, mustDecode(t, answered(t, p, "a", c)["body"].([]byte)))
		os, _ := ans["outcomes"].([]any)
		if len(os) != 4 {
			t.Fatalf("%v", ans)
		}
		ivs := map[string]bool{}
		for _, o := range os {
			f := asMap(t, asMap(t, o)["value"])["frame"].([]byte)
			if f[0] != 0 || clientReads(t, client, ik, f[1:]) != "a field key" {
				t.Fatalf("%x", f)
			}
			ivs[string(f[1:33])] = true
		}
		if len(ivs) != 4 || asked.Load() != 4 {
			t.Fatalf("%d IVs, the wallet asked %d times", len(ivs), asked.Load())
		}
	})
}

// plan-ka-signer: a draw that fails is the host's fault: the signing step's due call fails (the
// kernel copy is discarded) and writes nothing (no step of the signing thread); the thread stays due,
// and the due call made again (its draw working) lands it once, with the bytes the step's own number
// gives — the client decrypts them.
func TestFailingDrawIsHostFault(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		ik, client := newKey(t), newKey(t)
		wl, _ := counted(t, e, ik)
		var failing atomic.Bool
		failing.Store(true)
		flaky := func(ctx context.Context, h string, f []byte, draw func(int) ([]byte, error)) ([]byte, error) {
			if failing.Load() {
				draw = func(int) ([]byte, error) { return nil, errors.New("the draw failed") }
			}
			return wl(ctx, h, f, draw)
		}
		p, rec := newPool(t, e, mem.New(), Config{Wallet: flaky})
		makeSigner(t, p, "a", ik)
		arrival := signedTo(t, client, ik, "/sign", encFrame(t, client, "a field key"))
		c, err := commitOn(t, p, "a", arrival, checkOn(t, p, "a", arrival))
		if err != nil || committed(c) == nil {
			t.Fatalf("the COMMIT's job: %+v %v", c, err)
		}
		if err := runDue(p, "a"); err == nil {
			t.Fatal("a failing draw: the due calls answered no error")
		}
		th := committed(c)["thread"].(cid.Cid)
		st := signingThreadOf(t, rec, "a", th)
		if _, n := factOf(rec.facts("a"), st); n != 0 {
			t.Fatalf("a failing draw wrote %d steps of the signing thread", n)
		}
		failing.Store(false)
		if err := runDue(p, "a"); err != nil {
			t.Fatal(err)
		}
		if _, n := factOf(rec.facts("a"), st); n != 1 {
			t.Fatalf("%d steps of the signing thread", n)
		}
		f := doneOf(t, p, "a", lastStep(t, p, "a", st))["frame"].([]byte)
		if f[0] != 0 || clientReads(t, client, ik, f[1:]) != "a field key" {
			t.Fatalf("%x", f)
		}
	})
}

package pool

import (
	"context"
	"errors"
	"testing"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/bsv-blockchain/go-sdk/wallet/substrates"
	"github.com/ipfs/go-cid"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/kernel"
	"github.com/shruggr/skein/gohost/signed"
	"github.com/shruggr/skein/gohost/store"
)

// Design 6 (plan-signing-thread.md): a step's key work is a signing thread; the host answers it with a
// `signed` POST /kernel/sign from the instance's own key. These tests play the host by hand.

// signRows: the test program's `sign` (answering {thread} at once: `nowait`; any proven sender), a
// request that waits on a thread named by its body (`awaitthread`) and the answer's row.
var signRows = []any{
	map[string]any{"kind": "request", "path": "/sign-nowait", "role": "user", "handler": "next.main.sign", "nowait": true},
	map[string]any{"kind": "request", "path": "/awaitthread", "role": "user", "handler": "next.main.awaitthread"},
	map[string]any{"kind": "request", "path": "/kernel/sign", "role": "user", "handler": "kernel.sign"},
}

// makeSigner: an instance h of the test program whose app holds the kernel service `signer`, its
// identity ik's public key.
func makeSigner(t testing.TB, p *Pool, h string, ik *ec.PrivateKey) {
	t.Helper()
	next := readFile(t, "kernel-zig/test/call/next.wasm")
	err := p.Job(context.Background(), h, func(w *Writer) error {
		put := func(v any) cid.Cid { return ok(t)(w.Op("put", v)).(cid.Cid) }
		ok(t)(w.Op("putblock", map[string]any{"cid": rawCID(next), "bytes": next}))
		prog := put(map[string]any{"kind": "program", "name": "next", "app": "next", "code": map[string]any{"wasm": rawCID(next)}, "inputs": map[string]any{}, "services": []any{}, "description": ""})
		app := put(map[string]any{"kind": "app", "name": "next", "programs": map[string]any{"main": prog}})
		g := put(map[string]any{"kind": "genesis", "identity": ik.PubKey().Compressed(), "handle": h, "routes": signRows,
			"heads": map[string]any{"next/app": app}, "services": map[string]any{"next": []any{"signer"}}})
		ok(t)(w.Op("append", map[string]any{"kind": "log", "prev": nil, "time": []any{1, 0}, "genesis": g}))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Recover(context.Background(), h); err != nil {
		t.Fatal(err)
	}
}

// captured: a wallet wire that keeps the request frame go-sdk's client makes (and answers nothing).
type captured struct{ frame []byte }

func (c *captured) TransmitToWallet(_ context.Context, m []byte) ([]byte, error) {
	c.frame = m
	return nil, errors.New("captured")
}

// sigRequest: go-sdk's createSignature frame under [2, "certificate signature"], key "k1",
// counterparty anyone, over data.
func sigRequest(t testing.TB, data []byte) []byte {
	t.Helper()
	c := &captured{}
	_, _ = (&substrates.WalletWireTransceiver{Wire: c}).CreateSignature(context.Background(), wallet.CreateSignatureArgs{EncryptionArgs: wallet.EncryptionArgs{
		ProtocolID: wallet.Protocol{SecurityLevel: wallet.SecurityLevelEveryAppAndCounterparty, Protocol: "certificate signature"},
		KeyID:      "k1", Counterparty: wallet.Counterparty{Type: wallet.CounterpartyTypeAnyone}}, Data: data}, "")
	if c.frame == nil {
		t.Fatal("go-sdk made no frame")
	}
	return c.frame
}

// signedTo: a `signed` request arrival from `from` to the instance whose identity is to's public key.
func signedTo(t testing.TB, from, to *ec.PrivateKey, path string, body []byte) map[string]any {
	t.Helper()
	w, err := wallet.NewCompletedProtoWallet(from)
	if err != nil {
		t.Fatal(err)
	}
	payload := map[string]any{"method": "POST", "path": path, "query": "", "headers": map[string]any{}, "body": body}
	sig, err := signed.Signature(context.Background(), w, to.PubKey().Compressed(), payload)
	if err != nil {
		t.Fatal(err)
	}
	n := clock.Add(1)
	return map[string]any{"request": map[string]any{"kind": "request", "payload": payload, "signature": sig},
		"time": []any{int64(1764547200) + n/1000000, (n % 1000000) * 1000}}
}

// handIn: the host's answer for the signing thread s, signed by ik (the instance's own key) to the
// instance: POST /kernel/sign {thread, frame}.
func handIn(t testing.TB, ik *ec.PrivateKey, s cid.Cid, frame []byte) map[string]any {
	t.Helper()
	return signedTo(t, ik, ik, "/kernel/sign", dagcbor.MustEncode(map[string]any{"thread": s, "frame": frame}))
}

// waitOnSigning (D2): on the signer instance h (makeSigner, its key ik) a signing thread st
// (/sign-nowait) and a request that waits on it (/awaitthread): the waiting request's commit, st, and
// the hand-in that answers st (go-sdk's answer, signed by ik) for the test to commit when it chooses.
func waitOnSigning(t testing.TB, p *Pool, h string, ik *ec.PrivateKey) (w map[string]any, st cid.Cid, answer map[string]any) {
	t.Helper()
	data := []byte("the waited-on bytes")
	launched := commitSigned(t, p, h, signedTo(t, newKey(t), ik, "/sign-nowait", sigRequest(t, data)))
	st = asMap(t, mustDecode(t, asMap(t, committed(launched)["answer"])["body"].([]byte)))["thread"].(cid.Cid)
	w = committed(commitSigned(t, p, h, signedTo(t, newKey(t), ik, "/awaitthread", st.Bytes())))
	if w["state"] != "waiting" {
		t.Fatalf("the request on the signing thread: %v", w)
	}
	wl, err := wallet.NewCompletedProtoWallet(ik)
	if err != nil {
		t.Fatal(err)
	}
	frame, err := substrates.NewWalletWireProcessor(wl).TransmitToWallet(context.Background(), sigRequest(t, data))
	if err != nil || len(frame) == 0 || frame[0] != 0 {
		t.Fatalf("go-sdk's answer: %x %v", frame, err)
	}
	return w, st, handIn(t, ik, st, frame)
}

// design 6, S3 / 2b-2 "the signing thread is waiting" is a condition of the answer's commit: two answers
// for one signing thread, both checked while it waits (both READY), committed one after the other — the
// first ends the thread (done: its frame, verified); the second's condition (its check's read of the thread's
// chain tip) is lost, its check runs again and refuses it (409 ERR_NOT_WAITING): one answer is written.
func TestSignTwoAnswersSecondReruns(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		eachStore(t, func(t *testing.T, s store.Engine) {
			p, _ := newPool(t, e, s, Config{})
			ik := newKey(t)
			makeSigner(t, p, "a", ik)
			data := []byte("the certificate's bytes")
			launched := commitSigned(t, p, "a", signedTo(t, newKey(t), ik, "/sign-nowait", sigRequest(t, data)))
			ans := asMap(t, committed(launched)["answer"])
			st := asMap(t, mustDecode(t, ans["body"].([]byte)))["thread"].(cid.Cid)
			w, err := wallet.NewCompletedProtoWallet(ik)
			if err != nil {
				t.Fatal(err)
			}
			frame, err := substrates.NewWalletWireProcessor(w).TransmitToWallet(context.Background(), sigRequest(t, data))
			if err != nil || len(frame) == 0 || frame[0] != 0 {
				t.Fatalf("go-sdk's answer: %x %v", frame, err)
			}
			x, y := handIn(t, ik, st, frame), handIn(t, ik, st, frame)
			rx, ry := checkOn(t, p, "a", x), checkOn(t, p, "a", y)
			cx, err := commitOn(t, p, "a", x, rx)
			if err != nil || committed(cx) == nil || cx.Reruns != 0 {
				t.Fatalf("the first answer: %+v %v", cx, err)
			}
			// The hand-in opens no thread (its commit step is the signing thread's next): no answer of
			// its own; the signing thread's latest step ends done, verified.
			if hc := committed(cx); hc["thread"] != nil || hc["answer"] != nil || hc["state"] != "none" {
				t.Fatalf("the first answer's reply: %v", hc)
			}
			if done := doneOf(t, p, "a", lastStep(t, p, "a", st)); done["check"] != "verified" {
				t.Fatalf("the first answer's outcome: %v", done)
			}
			n := logLen(t, p, "a")
			cy, err := commitOn(t, p, "a", y, ry)
			if err != nil || cy.Reruns != 1 {
				t.Fatalf("the second answer: %+v %v", cy, err)
			}
			if ref := refusedOf(cy); ref == nil || ref["status"] != int64(409) || ref["code"] != "ERR_NOT_WAITING" {
				t.Fatalf("the second answer: %v", ref)
			}
			if logLen(t, p, "a") != n {
				t.Fatal("the second answer was written")
			}
		})
	})
}

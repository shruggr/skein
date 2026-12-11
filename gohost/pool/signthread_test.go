package pool

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/bsv-blockchain/go-sdk/wallet/substrates"
	"github.com/ipfs/go-cid"

	"github.com/shruggr/skein/gohost/kernel"
	"github.com/shruggr/skein/gohost/signed"
	"github.com/shruggr/skein/gohost/store"
)

// Design 6 (plan-signing-thread.md) and kernel-app stage 8 (plan-ka-wallet.md): a step's key work is
// a signing thread whose one step, `kernel.sign`, asks the instance's wallet mid-step (the pool's
// Config.Wallet). These tests give the pool the host's wallet — skein's signer over the instance's
// key, on the Engine's runtime, drawing from the asking kernel (keys.Keys.Call) — counted.

// signRows: the test program's `sign` (waits on the signing thread, method `signed`; any proven
// sender), the same answering {thread} at once (`nowait`), a request that waits on a thread named
// by its body (`awaitthread`), and `four` (signs its body four times, waits on the four).
var signRows = []any{
	map[string]any{"kind": "request", "path": "/sign", "role": "user", "handler": "next.main.sign"},
	map[string]any{"kind": "request", "path": "/sign-nowait", "role": "user", "handler": "next.main.sign", "nowait": true},
	map[string]any{"kind": "request", "path": "/awaitthread", "role": "user", "handler": "next.main.awaitthread"},
	map[string]any{"kind": "request", "path": "/four", "role": "user", "handler": "next.main.four"},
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
		ok(t)(w.Op("image", map[string]any{"image": g, "time": []any{1, 0}}))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// asked: a wallet's calls (the embedded count), its answers and the draws it got, in order.
type asked struct {
	atomic.Int64
	mu      sync.Mutex
	answers [][]byte
	draws   [][]byte
}

func (a *asked) all() ([][]byte, [][]byte) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([][]byte(nil), a.answers...), append([][]byte(nil), a.draws...)
}

// walletFn: pool.Config.Wallet's type.
type walletFn = func(context.Context, string, []byte, func(int) ([]byte, error)) ([]byte, error)

// counted: the instance's wallet as the host gives it (Config.Wallet, keys.Keys.Call): skein's signer
// over ik on e's runtime, its draw the asking kernel's; every frame counted, every answer and draw
// kept.
func counted(t testing.TB, e *kernel.Engine, ik *ec.PrivateKey) (walletFn, *asked) {
	t.Helper()
	sg := signers[e]
	if sg == nil {
		t.Fatal("no signer for the engine")
	}
	key := ik.Serialize()
	n := &asked{}
	return func(_ context.Context, _ string, frame []byte, draw func(int) ([]byte, error)) ([]byte, error) {
		n.Add(1)
		var got []byte
		var d Draw
		if draw != nil {
			d = func(k int) ([]byte, error) {
				b, err := draw(k)
				got = b
				return b, err
			}
		}
		out, err := sg.Answer(key, frame, d, nil)
		n.mu.Lock()
		n.answers = append(n.answers, out)
		if got != nil {
			n.draws = append(n.draws, got)
		}
		n.mu.Unlock()
		return out, err
	}, n
}

// Draw: the signer's draw (signer.Draw).
type Draw = func(n int) ([]byte, error)

// answerOn: wl's answer to frame with no kernel to draw from (the deterministic calls).
func answerOn(t testing.TB, wl walletFn, frame []byte) []byte {
	t.Helper()
	out, err := wl(context.Background(), "a", frame, nil)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// captured: a wallet wire that keeps the request frame go-sdk's client makes (and answers nothing).
type captured struct{ frame []byte }

func (c *captured) TransmitToWallet(_ context.Context, m []byte) ([]byte, error) {
	c.frame = m
	return nil, errors.New("captured")
}

// frameOf: the request frame go-sdk's client makes for the call f makes.
func frameOf(t testing.TB, f func(w *substrates.WalletWireTransceiver)) []byte {
	t.Helper()
	c := &captured{}
	f(&substrates.WalletWireTransceiver{Wire: c})
	if c.frame == nil {
		t.Fatal("go-sdk made no frame")
	}
	return c.frame
}

var certSig = wallet.Protocol{SecurityLevel: wallet.SecurityLevelEveryAppAndCounterparty, Protocol: "certificate signature"}

// sigRequest: go-sdk's createSignature frame under [2, "certificate signature"], key "k1",
// counterparty anyone, over data.
func sigRequest(t testing.TB, data []byte) []byte {
	t.Helper()
	return frameOf(t, func(w *substrates.WalletWireTransceiver) {
		_, _ = w.CreateSignature(context.Background(), wallet.CreateSignatureArgs{EncryptionArgs: wallet.EncryptionArgs{
			ProtocolID: certSig, KeyID: "k1", Counterparty: wallet.Counterparty{Type: wallet.CounterpartyTypeAnyone}}, Data: data}, "")
	})
}

// keyRequests: go-sdk's frames for the key work a signing step does — getPublicKey, createHMAC,
// createSignature, decrypt (of client's encryption to ik) and encrypt (to client) — by name.
func keyRequests(t testing.TB, ik, client *ec.PrivateKey) map[string][]byte {
	t.Helper()
	ctx := context.Background()
	other := wallet.Counterparty{Type: wallet.CounterpartyTypeOther, Counterparty: client.PubKey()}
	enc := wallet.EncryptionArgs{ProtocolID: certSig, KeyID: "k1", Counterparty: other}
	cw, err := wallet.NewCompletedProtoWallet(client)
	if err != nil {
		t.Fatal(err)
	}
	ct, err := cw.Encrypt(ctx, wallet.EncryptArgs{EncryptionArgs: wallet.EncryptionArgs{ProtocolID: certSig, KeyID: "k1",
		Counterparty: wallet.Counterparty{Type: wallet.CounterpartyTypeOther, Counterparty: ik.PubKey()}}, Plaintext: []byte("a field")}, "")
	if err != nil {
		t.Fatal(err)
	}
	return map[string][]byte{
		"getPublicKey": frameOf(t, func(w *substrates.WalletWireTransceiver) {
			_, _ = w.GetPublicKey(ctx, wallet.GetPublicKeyArgs{EncryptionArgs: enc}, "")
		}),
		"createHMAC": frameOf(t, func(w *substrates.WalletWireTransceiver) {
			_, _ = w.CreateHMAC(ctx, wallet.CreateHMACArgs{EncryptionArgs: enc, Data: []byte("d")}, "")
		}),
		"createSignature": sigRequest(t, []byte("the signed bytes")),
		"decrypt": frameOf(t, func(w *substrates.WalletWireTransceiver) {
			_, _ = w.Decrypt(ctx, wallet.DecryptArgs{EncryptionArgs: enc, Ciphertext: ct.Ciphertext}, "")
		}),
		"encrypt": frameOf(t, func(w *substrates.WalletWireTransceiver) {
			_, _ = w.Encrypt(ctx, wallet.EncryptArgs{EncryptionArgs: enc, Plaintext: []byte("a field key")}, "")
		}),
	}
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

// signingThreadOf: the signing thread a request thread's handler step awaited (its second step).
func signingThreadOf(t testing.TB, rec *recorder, h string, thread cid.Cid) cid.Cid {
	t.Helper()
	var steps []store.Fact
	for _, f := range rec.facts(h) {
		if threadOfFact(f).Equals(thread) {
			steps = append(steps, f)
		}
	}
	if len(steps) < 2 {
		t.Fatalf("%d steps of %s", len(steps), thread)
	}
	m := rec.kernelOf(t, h, rec.record(t, h, steps[1]))
	wait := asMap(t, asMap(t, m["end"])["continue"])["wait"].([]any)
	return wait[0].(cid.Cid)
}

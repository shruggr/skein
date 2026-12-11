package host

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/bsv-blockchain/go-sdk/wallet/substrates"
	"github.com/ipfs/go-cid"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/front"
	"github.com/shruggr/skein/gohost/pool"
	"github.com/shruggr/skein/gohost/signed"
)

// Design 6 (plan-signing-thread.md) and kernel-app stage 8 (plan-ka-wallet.md): a step's key work is a
// signing thread whose one step asks the instance's wallet (keys.Keys.Call) mid-step.

// signRows: the test program's `sign` (awaits its signing thread; any proven sender).
var signRows = []any{
	map[string]any{"kind": "request", "path": "/sign", "role": "user", "handler": "next.main.sign"},
}

// waitRows (D2): a request whose own step starts a signing thread and waits on it — the fixture's
// fieldsrun on /fieldsrun-sign, its body the frame (anyone, the check `pass`), answered {n: 2, note:
// the body} once the thread has ended.
var waitRows = []any{
	map[string]any{"kind": "request", "path": "/fieldsrun-sign", "role": "anyone", "checks": []any{"next.main.pass"}, "handler": "next.main.fieldsrun"},
}

// stillRows: a request that waits on the thread its body names (anyone, the check `pass`), and
// root's kernel.objects — what keeps a request waiting with no answer coming (stillThread).
var stillRows = []any{
	map[string]any{"kind": "request", "path": "/awaitthread", "role": "anyone", "checks": []any{"next.main.pass"}, "handler": "next.main.awaitthread"},
	map[string]any{"kind": "request", "path": "/kernel/objects", "role": "root", "handler": "kernel.objects"},
}

// waitFrame: the body of a request on waitRows: go-sdk's createSignature frame.
var waitFrame = sigFrame([]byte("w"))

// waitApp: an instance h of waitRows, started.
func (v *env) waitApp(h string) { v.signAppWith(h, waitRows, nil) }

// stillApp: an instance h of stillRows, started, and the body of a request on /awaitthread that waits
// with no answer coming: the CID of a thread opening root stored as an object (kernel.objects) and
// nothing names in a `kernel/thread/<it>` fact — a thread of the instance that is never due, so the
// request's thread waiting on it never ends (nothing waits for an answer from outside since stage 8;
// a test that needs a request in flight waits on this).
func (v *env) stillApp(h string) []byte {
	v.t.Helper()
	root, err := ec.NewPrivateKey()
	if err != nil {
		v.t.Fatal(err)
	}
	id := v.signAppWith(h, stillRows, map[string]any{"root": []any{root.PubKey().Compressed()}})
	opening := dagcbor.MustEncode(map[string]any{"kind": "thread", "note": "never due"})
	c, err := cid.V1Builder{Codec: cid.DagCBOR, MhType: 0x12}.Sum(opening)
	if err != nil {
		v.t.Fatal(err)
	}
	body := dagcbor.MustEncode(map[string]any{"records": []any{map[string]any{"cid": c, "bytes": opening}}})
	if r := v.signedPostBy(root, h, id, "/kernel/objects", body); r.status != http.StatusOK {
		v.t.Fatalf("storing the opening: %s", r)
	}
	return c.Bytes()
}

// waited: r is the answer of a request on waitRows: 200 {n: 2, note: waitFrame}.
func waited(t testing.TB, r reply) {
	t.Helper()
	m, err := dagcbor.Map(r.body)
	if r.status != http.StatusOK || err != nil || m["n"] != int64(2) {
		t.Fatalf("the waiting request's answer: %s %v", r, m)
	}
	if note, _ := m["note"].([]byte); !bytes.Equal(note, waitFrame) {
		t.Fatalf("the waiting request's answer: %v", m)
	}
}

// signApp: an instance h of the test program whose app holds the kernel service `signer`, its identity
// the host's key for h (keys.Keys.Wallet), started; that identity.
func (v *env) signApp(h string) []byte { return v.signAppWith(h, signRows, nil) }

// signAppWith: signApp with rows and the genesis's starting grants (nil: none).
func (v *env) signAppWith(h string, rows []any, grants map[string]any) []byte {
	t := v.t
	t.Helper()
	wasm, err := os.ReadFile(filepath.Join(root, "kernel-zig", "test", "call", "next.wasm"))
	if err != nil {
		t.Fatal(err)
	}
	iw, err := v.h.Keys().Wallet(h)
	if err != nil {
		t.Fatal(err)
	}
	id, err := iw.GetPublicKey(context.Background(), wallet.GetPublicKeyArgs{IdentityKey: true}, "")
	if err != nil {
		t.Fatal(err)
	}
	ok := okv(t)
	v.h.setRunning(h, true, nil)
	err = v.h.Pool().Job(context.Background(), h, func(w *pool.Writer) error {
		put := func(x any) cid.Cid { return ok(w.Op("put", x)).(cid.Cid) }
		ok(w.Op("putblock", map[string]any{"cid": rawCID(wasm), "bytes": wasm}))
		prog := put(map[string]any{"kind": "program", "name": "next", "app": "next", "code": map[string]any{"wasm": rawCID(wasm)}, "inputs": map[string]any{}, "services": []any{}, "description": ""})
		app := put(map[string]any{"kind": "app", "name": "next", "programs": map[string]any{"main": prog}})
		gen := map[string]any{"kind": "genesis", "identity": id.PublicKey.Compressed(), "handle": h, "routes": rows,
			"heads": map[string]any{"next/app": app}, "services": map[string]any{"next": []any{"signer"}}}
		if grants != nil {
			gen["grants"] = grants
		}
		g := put(gen)
		ok(w.Op("image", map[string]any{"image": g, "time": []any{1, 0}}))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	v.h.setRunning(h, false, nil)
	if err := v.h.StartInstance(context.Background(), h); err != nil {
		t.Fatal(err)
	}
	v.started = append(v.started, h)
	return id.PublicKey.Compressed()
}

// signedPost: a `signed` POST of body to path of the instance h (identity recipient) from a fresh key,
// handed in through ServeRecord from the test's goroutine: the answer.
func (v *env) signedPost(h string, recipient []byte, path string, body []byte) reply {
	v.t.Helper()
	k, err := ec.NewPrivateKey()
	if err != nil {
		v.t.Fatal(err)
	}
	return v.signedPostBy(k, h, recipient, path, body)
}

// signedPostBy: signedPost from the key k.
func (v *env) signedPostBy(k *ec.PrivateKey, h string, recipient []byte, path string, body []byte) reply {
	v.t.Helper()
	w, err := wallet.NewCompletedProtoWallet(k)
	if err != nil {
		v.t.Fatal(err)
	}
	hs := map[string]string{"content-type": "application/octet-stream"}
	rec := front.Record{Method: http.MethodPost, Path: path, Headers: hs, Body: body}
	if rec.Signature, err = signed.Signature(context.Background(), w, recipient, rec.Payload()); err != nil {
		v.t.Fatal(err)
	}
	rw := httptest.NewRecorder()
	v.h.Front().ServeRecord(context.Background(), rw, h, 0, rec)
	return reply{rw.Code, rw.Header(), rw.Body.Bytes()}
}

// frameWire: a wallet wire that keeps the request frame go-sdk's client makes (and answers nothing).
type frameWire struct{ frame []byte }

func (c *frameWire) TransmitToWallet(_ context.Context, m []byte) ([]byte, error) {
	c.frame = m
	return nil, context.Canceled
}

var signArgs = wallet.EncryptionArgs{
	ProtocolID: wallet.Protocol{SecurityLevel: wallet.SecurityLevelEveryAppAndCounterparty, Protocol: "certificate signature"},
	KeyID:      "k1", Counterparty: wallet.Counterparty{Type: wallet.CounterpartyTypeAnyone}}

// sigFrame: go-sdk's createSignature request frame (signArgs) over data.
func sigFrame(data []byte) []byte {
	fw := &frameWire{}
	_, _ = (&substrates.WalletWireTransceiver{Wire: fw}).CreateSignature(context.Background(), wallet.CreateSignatureArgs{EncryptionArgs: signArgs, Data: data}, "")
	return fw.frame
}

// answerOf: the kernel's `answer` of the thread th of h: {state, answer?}.
func (v *env) answerOf(h string, th cid.Cid) map[string]any {
	v.t.Helper()
	var out map[string]any
	if err := v.h.Pool().View(context.Background(), h, func(c *pool.Call) error {
		x, _ := okv(v.t)(c.Op("answer", th)).(map[string]any)
		out = x
		return nil
	}); err != nil {
		v.t.Fatal(err)
	}
	return out
}

// until: f true within 20 s, or the test fails naming what.
func until(t testing.TB, what string, f func() bool) {
	t.Helper()
	for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if f() {
			return
		}
	}
	t.Fatalf("not within 20 s: %s", what)
}

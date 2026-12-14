package host

import (
	"bytes"
	"context"
	"encoding/hex"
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
	"github.com/shruggr/skein/gohost/signed"
	"github.com/shruggr/skein/gohost/store"
	"github.com/shruggr/skein/gohost/testsupport/imagetest"
)

// Design 6 (plan-signing-thread.md) and kernel-app stage 8 (plan-ka-wallet.md): a step's key work is a
// signing thread whose one step asks the instance's wallet (keys.Keys.Call) mid-step.

// signRows: the test program's `sign` (awaits its signing thread; any proven sender).
var signRows = []any{
	map[string]any{"kind": "request", "path": "/sign", "role": "user", "handler": "next.main.sign"},
}

// waitRows (D2): a request whose own step starts a signing thread and waits on it — the fixture's
// fieldsrun on /fieldsrun-sign, its body the frame (anyone, the check `pass`, the brc104 door: BRC-104
// clients and plain requests reach it), answered {n: 2, note: the body} once the thread has ended.
var waitRows = []any{
	map[string]any{"kind": "request", "door": "kernel.brc104", "path": "/fieldsrun-sign", "role": "anyone", "checks": []any{"next.main.pass"}, "handler": "next.main.fieldsrun"},
}

// stillRows: a request that waits on the thread its body names (anyone, the check `pass`, the brc104
// door), and root's kernel.objects — what keeps a request waiting with no answer coming (stillThread).
var stillRows = []any{
	map[string]any{"kind": "request", "door": "kernel.brc104", "path": "/awaitthread", "role": "anyone", "checks": []any{"next.main.pass"}, "handler": "next.main.awaitthread"},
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
	id := v.signAppWith(h, stillRows, map[string][]string{"root": {hex.EncodeToString(root.PubKey().Compressed())}})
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

// signAppWith: signApp with rows (and the handshake's) and the image's starting grants ({role:
// [identity key hex]}; nil: none): the app `next` holding the service `signer`, made by the {image}
// arrival (imagetest).
func (v *env) signAppWith(h string, rows []any, grants map[string][]string) []byte {
	t := v.t
	t.Helper()
	wasm, err := os.ReadFile(filepath.Join(root, "kernel-zig", "test", "call", "next.wasm"))
	if err != nil {
		t.Fatal(err)
	}
	id, err := v.h.Keys().Identity(h)
	if err != nil {
		t.Fatal(err)
	}
	app := imagetest.Next(wasm)
	app.Services = []string{"signer"}
	rows = append([]any{handshakeRow}, rows...)
	im := imagetest.MustBuild(t, imagetest.Spec{Rows: rows, Apps: []imagetest.App{app}, Grants: grants, Identity: id, Handle: h})
	v.h.setRunning(h, true, nil)
	out, err := v.h.Pool().Image(context.Background(), h, im.Kernel, im.Given, im.Input, time.Unix(1, 0))
	if err != nil {
		t.Fatal(err)
	}
	if !out.Wrote {
		t.Fatalf("%s not made: %+v", h, out.Response)
	}
	v.h.setRunning(h, false, nil)
	if err := v.h.StartInstance(context.Background(), h); err != nil {
		t.Fatal(err)
	}
	v.started = append(v.started, h)
	return id
}

// signedPost: a POST of body to path of the instance h signed for the default door (counterparty the
// instance's identity) from a fresh key,
// handed in through ServeRecord from the test's goroutine: the answer.
func (v *env) signedPost(h string, counterparty []byte, path string, body []byte) reply {
	v.t.Helper()
	k, err := ec.NewPrivateKey()
	if err != nil {
		v.t.Fatal(err)
	}
	return v.signedPostBy(k, h, counterparty, path, body)
}

// signedPostBy: signedPost from the key k.
func (v *env) signedPostBy(k *ec.PrivateKey, h string, counterparty []byte, path string, body []byte) reply {
	v.t.Helper()
	w, err := wallet.NewCompletedProtoWallet(k)
	if err != nil {
		v.t.Fatal(err)
	}
	hs := map[string]string{"content-type": "application/octet-stream"}
	rec := front.Record{Method: http.MethodPost, Path: path, Headers: hs, Body: body}
	if rec.Signature, err = signed.Signature(context.Background(), w, counterparty, rec.Payload()); err != nil {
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

// answerOf: the thread th of h as its newest step left it (store.ThreadStep): {ended, answer?} —
// answer the client's answer of an ended thread (its `client`, decoded); nil: no step.
func (v *env) answerOf(h string, th cid.Cid) map[string]any {
	v.t.Helper()
	var out map[string]any
	if err := v.h.Pool().View(context.Background(), h, func(s store.View) error {
		st, ok, err := store.ThreadStep(s, th)
		if err != nil || !ok {
			return err
		}
		out = map[string]any{"ended": st.Ended}
		if st.Ended && st.Client.Defined() {
			out["answer"] = getMap(v.t, s, st.Client)
		}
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

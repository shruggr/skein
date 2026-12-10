package host

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/bsv-blockchain/go-sdk/wallet/serializer"
	"github.com/bsv-blockchain/go-sdk/wallet/substrates"
	"github.com/ipfs/go-cid"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/engine/enginetest"
	"github.com/shruggr/skein/gohost/front"
	"github.com/shruggr/skein/gohost/pool"
	"github.com/shruggr/skein/gohost/signed"
)

// Design 6 (plan-signing-thread.md): a step's key work is a signing thread the host answers.

// signRows: the test program's `sign` (awaits its signing thread; any proven sender) and the row the
// host's answers come in at.
var signRows = []any{
	map[string]any{"kind": "request", "path": "/sign", "role": "user", "handler": "next.main.sign"},
	map[string]any{"kind": "request", "path": SignPath, "role": "user", "handler": "kernel.sign"},
}

// waitRows (D2: a request is held only by a thread answered from outside, a signing thread): a
// request whose own step starts a signing thread and waits on it — the fixture's fieldsrun on
// /fieldsrun-sign, its body the frame (anyone, the check `pass`), answered {n: 2, note: the body} once
// the thread is answered — and the row the host's answers come in at.
var waitRows = []any{
	map[string]any{"kind": "request", "path": "/fieldsrun-sign", "role": "anyone", "checks": []any{"next.main.pass"}, "handler": "next.main.fieldsrun"},
	map[string]any{"kind": "request", "path": SignPath, "role": "user", "handler": "kernel.sign"},
}

// waitFrame: the body of a request on waitRows: go-sdk's createSignature frame.
var waitFrame = sigFrame([]byte("w"))

// waitApp: an instance h of waitRows, started: the host's own answerer answers its signing threads.
func (v *env) waitApp(h string) { v.signAppWith(h, waitRows, nil) }

// waitAppNoRow: an instance h of waitRows without the /kernel/sign row — the answerer's hand-in is
// refused (404) and tried again after a back-off, so a request on it stays waiting — and a root
// that may add the row (addSignRow): its identity and the root.
func (v *env) waitAppNoRow(h string) ([]byte, *ec.PrivateKey) {
	v.t.Helper()
	root, err := ec.NewPrivateKey()
	if err != nil {
		v.t.Fatal(err)
	}
	rows := []any{waitRows[0], map[string]any{"kind": "request", "path": "/kernel/route", "role": "root", "handler": "kernel.route"}}
	return v.signAppWith(h, rows, map[string]any{"root": []any{root.PubKey().Compressed()}}), root
}

// addSignRow: root adds h's /kernel/sign row (waitAppNoRow): the answerer's next try answers.
func (v *env) addSignRow(h string, id []byte, root *ec.PrivateKey) {
	v.t.Helper()
	add := dagcbor.MustEncode(map[string]any{"op": "add", "row": waitRows[1]})
	if r := v.signedPostBy(root, h, id, "/kernel/route", add); r.status != http.StatusOK {
		v.t.Fatalf("adding the row: %s", r)
	}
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
		ok(w.Op("append", map[string]any{"kind": "log", "prev": nil, "n": 0, "time": []any{1, 0}, "genesis": g}))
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

// design 6, S1 + S3 end to end, "the host answers a signing thread with the instance's own key, off the
// notice path" (now: off the tool's goroutine): a request whose step signs (createSignature,
// counterparty anyone) and awaits the signing thread is answered — the kernel's fact `kernel/sign/<S>` reached the host's answerer, which read S's
// frame, answered it with the instance's wallet and handed the answer in as a `signed` POST /kernel/sign
// from the instance's key; the kernel verified it (check: verified), ended S finished and resumed the
// request's thread, whose answer is S's outcome. The signature verifies (go-sdk) as the instance's under
// counterparty anyone. The hand-in is made off the tool's goroutine (one per thread in flight), so the
// service is never held by a hand-in waiting on the instance's turn — this answer arriving at all,
// under -race, is the proof.
func TestSignThreadAnsweredByTheHost(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		v := newEnv(t, b, opt{answerWait: 20 * time.Second})
		id := v.signApp("sg")
		data := []byte("the certificate's bytes")
		fw := &frameWire{}
		_, _ = (&substrates.WalletWireTransceiver{Wire: fw}).CreateSignature(context.Background(), wallet.CreateSignatureArgs{EncryptionArgs: signArgs, Data: data}, "")
		r := v.signedPost("sg", id, "/sign", fw.frame)
		if r.status != http.StatusOK {
			t.Fatalf("POST /sign: %s", r)
		}
		x, err := dagcbor.Map(r.body)
		if err != nil {
			t.Fatalf("%s: %v", r, err)
		}
		res, _ := x["result"].(map[string]any)
		if x["state"] != "finished" || res["check"] != "verified" {
			t.Fatalf("the signing thread's outcome: %v", x)
		}
		frame, _ := res["frame"].([]byte)
		raw, err := serializer.ReadResultFrame(frame)
		if err != nil {
			t.Fatalf("the answer frame %x: %v", frame, err)
		}
		sig, err := serializer.DeserializeCreateSignatureResult(raw)
		if err != nil {
			t.Fatalf("the answer frame %x: %v", frame, err)
		}
		// Anyone verifies it against the instance's identity key.
		pub, err := ec.PublicKeyFromBytes(id)
		if err != nil {
			t.Fatal(err)
		}
		anyone, err := wallet.NewProtoWallet(wallet.ProtoWalletArgs{Type: wallet.ProtoWalletArgsTypeAnyone})
		if err != nil {
			t.Fatal(err)
		}
		vargs := signArgs
		vargs.Counterparty = wallet.Counterparty{Type: wallet.CounterpartyTypeOther, Counterparty: pub}
		ok, err := anyone.VerifySignature(context.Background(), wallet.VerifySignatureArgs{EncryptionArgs: vargs, Data: data, Signature: sig.Signature}, "")
		if err != nil || !ok.Valid {
			t.Fatalf("the signature does not verify as the instance's: %v", err)
		}
		// The thread is answered once: the second hand-in of the same answer is refused.
		th, _ := x["thread"].(cid.Cid)
		w, err := v.h.Keys().Wallet("sg")
		if err != nil {
			t.Fatal(err)
		}
		body := dagcbor.MustEncode(map[string]any{"thread": th, "frame": frame})
		rec := front.Record{Method: http.MethodPost, Path: SignPath, Headers: map[string]string{"content-type": "application/cbor"}, Body: body}
		if rec.Signature, err = signed.Signature(context.Background(), w, id, rec.Payload()); err != nil {
			t.Fatal(err)
		}
		rw := httptest.NewRecorder()
		v.h.Front().ServeRecord(context.Background(), rw, "sg", 0, rec)
		if rw.Code != http.StatusConflict {
			t.Fatalf("a second answer: %d %s", rw.Code, rw.Body)
		}
	})
}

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

// sgRoute: a signing app whose image has no /kernel/sign row (the hand-in refused 404) and a root
// that may add it; its identity, the root, and a request's signing thread left waiting.
func (v *env) sgNoRow(t *testing.T) (id []byte, root *ec.PrivateKey, th cid.Cid) {
	root, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	rows := []any{signRows[0], map[string]any{"kind": "request", "path": "/kernel/route", "role": "root", "handler": "kernel.route"}}
	id = v.signAppWith("sg", rows, map[string]any{"root": []any{root.PubKey().Compressed()}})
	r := v.signedPost("sg", id, "/sign", sigFrame([]byte("d")))
	if r.status != http.StatusAccepted {
		t.Fatalf("POST /sign: %s", r)
	}
	var acc struct{ Thread string }
	if err := json.Unmarshal(r.body, &acc); err != nil {
		t.Fatal(err)
	}
	if th, err = cid.Decode(acc.Thread); err != nil {
		t.Fatal(err)
	}
	return id, root, th
}

// wantSignFinished: the request's thread th finished with the signing thread's verified outcome.
func (v *env) wantSignFinished(t *testing.T, th cid.Cid) {
	until(t, "the request's thread finished", func() bool { return v.answerOf("sg", th)["state"] == "finished" })
	ans, _ := v.answerOf("sg", th)["answer"].(map[string]any)
	x, err := dagcbor.Map(ans["body"].([]byte))
	if err != nil {
		t.Fatal(err)
	}
	if x["state"] != "finished" || x["result"].(map[string]any)["check"] != "verified" {
		t.Fatalf("the signing thread's outcome: %v", x)
	}
}

// design 6, S5/S6 "no timeout; a restart asks again" (plan-host-events.md 5.3): a signing thread whose
// answer was not taken (the image had no /kernel/sign row: the hand-in refused 404) stays waiting, and
// so does the request that awaits it — nothing times out, and its save stays below the signing
// service's progress. A restart tells it again (refused again). Root adds the row: the answerer's next
// try answers it, the signing thread ends finished and the request's thread with it.
func TestSignThreadAskedAgainAtAStart(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		logs := &logBuf{}
		v := newEnv(t, b, opt{answerWait: 300 * time.Millisecond, log: logs.logger()})
		id, root, th := v.sgNoRow(t)
		refused := func() int { return strings.Count(logs.String(), "the hand-in got 404") }
		until(t, "the answerer's hand-in refused", func() bool { return refused() > 0 })
		if a := v.answerOf("sg", th); a["state"] != "waiting" {
			t.Fatalf("the request's thread: %v", a)
		}
		if p, low := v.h.Tool().Progress("sign"), v.h.Store().Low(); p >= low {
			t.Fatalf("the signing service's progress %d at Low() %d: an unanswered thread was done", p, low)
		}
		v.stop()
		n := refused()
		v.start()
		until(t, "the restart's hand-in refused", func() bool { return refused() > n })
		if a := v.answerOf("sg", th); a["state"] != "waiting" {
			t.Fatalf("the request's thread: %v", a)
		}
		add := dagcbor.MustEncode(map[string]any{"op": "add", "row": signRows[1]})
		if r := v.signedPostBy(root, "sg", id, "/kernel/route", add); r.status != http.StatusOK {
			t.Fatalf("adding the row: %s", r)
		}
		v.wantSignFinished(t, th)
	})
}

// plan-host-events.md 5.3: a signing thread of an instance stopped before it was answered is kept for
// the instance's start (one number kept, no row per thread) and answered at that start, in the same
// process.
func TestSignThreadOfAStoppedInstance(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		logs := &logBuf{}
		v := newEnv(t, b, opt{answerWait: 300 * time.Millisecond, log: logs.logger()})
		id, root, th := v.sgNoRow(t)
		refused := func() int { return strings.Count(logs.String(), "the hand-in got 404") }
		until(t, "the answerer backing off", func() bool { return refused() >= 4 }) // the next try ≥ 1.6 s away
		add := dagcbor.MustEncode(map[string]any{"op": "add", "row": signRows[1]})
		if r := v.signedPostBy(root, "sg", id, "/kernel/route", add); r.status != http.StatusOK {
			t.Fatalf("adding the row: %s", r)
		}
		if err := v.h.StopInstance(context.Background(), "sg"); err != nil {
			t.Fatal(err)
		}
		kept := func() bool {
			_, ok, err := v.h.Store().Record([]byte("hsign\x00ssg"))
			if err != nil {
				t.Fatal(err)
			}
			return ok
		}
		until(t, "the thread kept for the instance's start", kept)
		low := v.h.Store().Low()
		until(t, "the signing service's progress past the thread", func() bool { return v.h.Tool().Progress("sign") >= low })
		if err := v.h.StartInstance(context.Background(), "sg"); err != nil {
			t.Fatal(err)
		}
		v.wantSignFinished(t, th)
		until(t, "the kept number let go", func() bool { return !kept() })
	})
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

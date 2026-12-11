package host

import (
	"context"
	"net/http"
	"testing"
	"time"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/bsv-blockchain/go-sdk/wallet/serializer"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/engine/enginetest"
	"github.com/shruggr/skein/gohost/pool"
)

// eventsUnder: the facts of h under the name prefix (the kernel's `events` op on a view).
func (v *env) eventsUnder(h, prefix string) []any {
	v.t.Helper()
	var out []any
	if err := v.h.Pool().View(context.Background(), h, func(c *pool.Call) error {
		out, _ = okv(v.t)(c.Op("events", map[string]any{"prefix": prefix})).([]any)
		return nil
	}); err != nil {
		v.t.Fatal(err)
	}
	return out
}

// Kernel-app stage 8, end to end, "a sign inside a kernel thread with no host round trip": a request
// whose step signs (createSignature, counterparty anyone) and awaits the signing thread is answered —
// the signing thread's one step asked the instance's wallet (keys.Keys.Call) mid-step, the kernel
// verified the answer (check: verified) and resumed the request's thread. The signature verifies
// (go-sdk) as the instance's under counterparty anyone. Nothing went out and came back: the store
// holds no `kernel/sign/` fact and no request but the client's was admitted (the host has no signing
// service: host/sign.go is gone).
func TestSignThreadInTheKernel(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		v := newEnv(t, b, opt{answerWait: 20 * time.Second})
		id := v.signApp("sg")
		commits := len(v.eventsUnder("sg", "kernel/request/"))
		data := []byte("the certificate's bytes")
		r := v.signedPost("sg", id, "/sign", sigFrame(data))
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
		if fs := v.eventsUnder("sg", "kernel/sign/"); len(fs) != 0 {
			t.Fatalf("kernel/sign/ facts: %v", fs)
		}
		if n := len(v.eventsUnder("sg", "kernel/request/")); n != commits+1 {
			t.Fatalf("%d requests admitted, want the client's one", n-commits)
		}
	})
}

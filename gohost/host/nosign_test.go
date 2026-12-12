package host

import (
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/wallet/serializer"
	"github.com/ipfs/go-cid"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/engine/enginetest"
	"github.com/shruggr/skein/gohost/store"
)

// madeSignature: the DER signature in a wallet answer (a dag-cbor byte string holding the BRC-100
// result frame of a createSignature), or nil.
func madeSignature(ans []byte) []byte {
	x, err := dagcbor.Decode(ans)
	frame, ok := x.([]byte)
	if err != nil || !ok {
		return nil
	}
	return signatureOfFrame(frame)
}

// signatureOfFrame: the DER signature a createSignature result frame carries, or nil.
func signatureOfFrame(frame []byte) []byte {
	raw, err := serializer.ReadResultFrame(frame)
	if err != nil {
		return nil
	}
	r, err := serializer.DeserializeCreateSignatureResult(raw)
	if err != nil || r.Signature == nil {
		return nil
	}
	return r.Signature.Serialize()
}

// landedSignatures: every signature made with h's key that h's landed steps keep — a handled
// brc104 answer's part (`client.signature.signature`), a handshake's initialResponse (the
// kernel.session step's `client` body), a signing step's answer frame (kernel.sign's end {frame}).
func (v *env) landedSignatures(h string) map[string]bool {
	v.t.Helper()
	out := map[string]bool{}
	v.onStore(h, func(s store.View) error {
		for _, row := range versionsOf(v.t, s, store.StepFact) {
			st, err := store.ReadStep(s, row.Record)
			if err != nil {
				return err
			}
			if st.Client.Defined() {
				cl := getMap(v.t, s, st.Client)
				if part, ok := cl["signature"].(map[string]any); ok {
					if sig, ok := part["signature"].([]byte); ok {
						out[hex.EncodeToString(sig)] = true
					}
				}
				var ir struct {
					MessageType string
					Signature   []int
				}
				if b, ok := cl["body"].([]byte); ok && json.Unmarshal(b, &ir) == nil && ir.MessageType == "initialResponse" {
					der := make([]byte, len(ir.Signature))
					for i, x := range ir.Signature {
						der[i] = byte(x)
					}
					out[hex.EncodeToString(der)] = true
				}
			}
			kp := getMap(v.t, s, st.Kernel)
			if end, ok := kp["end"].(map[string]any); ok {
				if done, ok := end["done"].(cid.Cid); ok {
					if res, ok := getMapOpt(s, done); ok {
						if f, ok := res["frame"].([]byte); ok {
							if sig := signatureOfFrame(f); sig != nil {
								out[hex.EncodeToString(sig)] = true
							}
						}
					}
				}
			}
		}
		return nil
	})
	return out
}

// getMapOpt: the dag-cbor map stored at c, if it is one.
func getMapOpt(s store.View, c cid.Cid) (map[string]any, bool) {
	b, ok, err := s.Get(c.Bytes())
	if err != nil || !ok {
		return nil, false
	}
	m, err := dagcbor.Map(b)
	return m, err == nil
}

// 7.3-10 NO SIGNATURE WITH AN INSTANCE'S KEY OUTSIDE A STEP. Every wallet answer any module of the
// host was handed (the kernel's `wallet` requests: the door's getPublicKey, the handshake's and a
// signing step's createSignature; the BRC-104 module's, asked by the kernel's brc104.sign) is
// recorded at the engine; a session of traffic — handshakes at three instances, handled signed
// requests, a signing thread, refusals (no row, a replay, a bad signature, no session), a read, a
// timeout, a restart and a request on the old session after it — and at the end every signature made
// is one a LANDED step keeps. (No write was refused in this sequential traffic: no run's signature
// went with a refused write.) getPublicKey frames are counted apart.
func TestNoSignatureOutsideAStep(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		seen := newSignSeen()
		v := newEnv(t, seen.backend(b), opt{answerWait: time.Second, listen: freeAddr(t)}) // one origin across the restart
		v.app("app", true)
		v.waitApp("sg")
		still := v.stillApp("st")
		c := v.client()
		for i := 0; i < 2; i++ {
			if r := c.fetch(t, "POST", v.at("app", "/ping"), "application/octet-stream", []byte{byte(i)}); r.status != 200 || !signedReply(r) {
				t.Fatalf("ping: %s", r)
			}
		}
		if r := c.fetch(t, "GET", v.at("app", "/read"), "", nil); r.status != 200 || signedReply(r) {
			t.Fatalf("read: %s", r)
		}
		if r := c.fetch(t, "POST", v.at("app", "/nowhere"), "application/octet-stream", []byte("n")); r.status != 404 || signedReply(r) {
			t.Fatalf("no row: %s", r)
		}
		ping := c.cap.last(t, "/ping")
		wantErr(t, v.again(t, ping, nil), 409, "ERR_REPLAYED")
		wantErr(t, v.again(t, ping, func(h http.Header) { h.Set("X-Bsv-Auth-Nonce", base64.StdEncoding.EncodeToString(make([]byte, 32))) }), 401, "ERR_AUTH_FAILED")
		wantErr(t, v.again(t, ping, func(h http.Header) {
			h.Set("X-Bsv-Auth-Your-Nonce", base64.StdEncoding.EncodeToString(make([]byte, 48)))
		}), 401, "ERR_SESSION")
		if r := c.fetch(t, "POST", v.at("sg", "/fieldsrun-sign"), "application/octet-stream", waitFrame); r.status != 200 || !signedReply(r) {
			t.Fatalf("a signing thread: %s", r)
		}
		wantErr(t, c.fetch(t, "POST", v.at("st", "/awaitthread"), "application/octet-stream", still), 504, "ERR_TIMEOUT")
		v.stop()
		v.start()
		if r := c.fetch(t, "POST", v.at("app", "/ping"), "application/octet-stream", []byte("after")); r.status != 200 || !signedReply(r) {
			t.Fatalf("ping on the old session after a restart: %s", r)
		}

		made, keys := seen.walletSignatures()
		if len(made) < 6 || keys == 0 {
			t.Fatalf("%d signatures, %d getPublicKey frames: the traffic made too few", len(made), keys)
		}
		t.Logf("%d signatures made with an instance's key, %d getPublicKey frames", len(made), keys)
		landed := map[string]bool{}
		for _, h := range []string{"app", "sg", "st"} {
			for s := range v.landedSignatures(h) {
				landed[s] = true
			}
		}
		for _, s := range made {
			if !landed[hex.EncodeToString(s)] {
				t.Errorf("a signature made with an instance's key is in no landed step: %x", s)
			}
		}
	})
}

// freeAddr: a loopback address with a port free now (a host restarted on it keeps its origin).
func freeAddr(t testing.TB) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().String()
}

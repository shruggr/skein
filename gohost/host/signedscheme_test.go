package host

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"strings"
	"testing"
	"time"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/ipfs/go-cid"
	mh "github.com/multiformats/go-multihash"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/engine/enginetest"
	"github.com/shruggr/skein/gohost/front"
	"github.com/shruggr/skein/gohost/kernel"
	"github.com/shruggr/skein/gohost/pool"
	"github.com/shruggr/skein/gohost/signed"
)

// certifierSign: what a host service (the certifier) does to hand a request in under the `signed`
// scheme (SPEC 2; kernel-zig/src/door.zig signed): go-sdk's wallet over its key signs, under
// [2, "metanet handles envelope"], key "send", counterparty anyone, the dag-cbor of {sender,
// recipient?, nonce, payload: rec.Payload()} (recipient nil: none named). It returns the record with
// its signature and the preimage it signed.
func certifierSign(t testing.TB, k *ec.PrivateKey, recipient []byte, rec front.Record) (front.Record, []byte) {
	t.Helper()
	w, err := wallet.NewCompletedProtoWallet(k)
	if err != nil {
		t.Fatal(err)
	}
	nonce := make([]byte, 32)
	rand.Read(nonce)
	sender := k.PubKey().Compressed()
	pm := map[string]any{"sender": sender, "nonce": nonce, "payload": rec.Payload()}
	if recipient != nil {
		pm["recipient"] = recipient
	}
	pre, err := dagcbor.Encode(pm)
	if err != nil {
		t.Fatal(err)
	}
	res, err := w.CreateSignature(context.Background(), wallet.CreateSignatureArgs{
		EncryptionArgs: wallet.EncryptionArgs{
			ProtocolID:   wallet.Protocol{SecurityLevel: wallet.SecurityLevelEveryAppAndCounterparty, Protocol: "metanet handles envelope"},
			KeyID:        "send",
			Counterparty: wallet.Counterparty{Type: wallet.CounterpartyTypeAnyone},
		},
		Data: pre,
	}, "")
	if err != nil {
		t.Fatal(err)
	}
	sm := map[string]any{"scheme": "signed", "sender": sender, "nonce": nonce, "signature": res.Signature.Serialize()}
	if recipient != nil {
		sm["recipient"] = recipient
	}
	rec.Signature = dagcbor.MustEncode(sm)
	return rec, pre
}

// withSig: rec with its `signed` signature map changed by f.
func withSig(t testing.TB, rec front.Record, f func(m map[string]any)) front.Record {
	t.Helper()
	m, err := dagcbor.Map(rec.Signature)
	if err != nil {
		t.Fatal(err)
	}
	f(m)
	rec.Signature = dagcbor.MustEncode(m)
	return rec
}

// H2: a `signed` record handed in through ServeRecord, signed by go-sdk exactly as a certifier
// service would:
//   - go-sdk's CreateSignature with counterparty anyone verifies under the kernel's own check (the
//     genuine record is admitted, door scheme `signed`, the sender its principal);
//   - Go's dag-cbor preimage is byte-equal to the kernel's signedPreimage: the logged door's `unique`
//     is the CID of {scheme, sender, data: <the preimage>} (door.zig replayKey), and equals the one
//     computed here from the Go bytes;
//   - changed signature bytes (another valid signature over other data; one byte flipped) and another
//     recipient: the kernel's 401, nothing logged;
//   - admitted once: the same record again, the kernel's 409 ERR_REPLAYED;
//   - answers as HTTP where comparable: a signed read = the unsigned HTTP read; the signed /ping = the
//     same /ping sent over HTTP by go-sdk's authhttp with the same key (brc104), both naming it.
func TestServeRecordSignedScheme(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		v := newEnv(t, b, opt{})
		v.app("app", true)
		k, _ := ec.NewPrivateKey()
		ping := front.Record{Method: "POST", Path: "/@app/ping", Headers: map[string]string{"content-type": "application/octet-stream"}, Body: []byte("hi")}

		// A signed read: the same answer as the unsigned read over HTTP.
		read, _ := certifierSign(t, k, v.identity("app"), front.Record{Method: "GET", Path: "/@app/read"})
		sameAnswer(t, "signed read", v.rawAt("GET", "/@app/read", "example.com", nil, nil), v.handIn("example.com", read))

		good, pre := certifierSign(t, k, v.identity("app"), ping)
		tip := v.tipOf("app")
		// Changed signature bytes: another valid signature (over other data); one byte flipped.
		other, _ := certifierSign(t, k, v.identity("app"), front.Record{Method: "POST", Path: "/@app/ping", Body: []byte("other")})
		os, _ := dagcbor.Map(other.Signature)
		for what, bad := range map[string]front.Record{
			"another signature": withSig(t, good, func(m map[string]any) { m["signature"] = os["signature"] }),
			"a byte flipped": withSig(t, good, func(m map[string]any) {
				s := append([]byte(nil), m["signature"].([]byte)...)
				s[len(s)-5] ^= 1
				m["signature"] = s
			}),
		} {
			r := v.handIn("example.com", bad)
			wantErr(t, r, 401, "ERR_AUTH_FAILED")
			if _, _, desc := hostErr(t, r); !strings.Contains(desc, "does not verify") {
				t.Fatalf("%s: %s", what, r)
			}
		}
		// Another recipient (the record re-signed, addressed to the sender itself).
		r := v.handIn("example.com", func() front.Record { x, _ := certifierSign(t, k, k.PubKey().Compressed(), ping); return x }())
		wantErr(t, r, 401, "ERR_AUTH_FAILED")
		if _, _, desc := hostErr(t, r); !strings.Contains(desc, "another key") {
			t.Fatalf("recipient: %s", r)
		}
		if v.tipOf("app") != tip {
			t.Fatal("a refused signed record was logged")
		}

		// The genuine record: admitted; the door; the replay key = the CID over the Go preimage.
		r = v.handIn("example.com", good)
		if r.status != 200 {
			t.Fatalf("the genuine signed record: %s", r)
		}
		d := v.tipDoor("app")
		if d["scheme"] != "signed" || !bytes.Equal(d["principal"].([]byte), k.PubKey().Compressed()) {
			t.Fatalf("door %v", d)
		}
		key := dagcbor.MustEncode(map[string]any{"scheme": "signed", "sender": k.PubKey().Compressed(), "data": pre})
		sum := sha256.Sum256(key)
		mhash, _ := mh.Encode(sum[:], mh.SHA2_256)
		want := cid.NewCidV1(cid.DagCBOR, mhash)
		if got, _ := d["unique"].(cid.Cid); !got.Equals(want) {
			t.Fatalf("the kernel's replay key %v, the Go preimage's %v: the preimages differ (Go preimage %x)", d["unique"], want, pre)
		}
		// Admitted once.
		r = v.handIn("example.com", good)
		wantErr(t, r, 409, "ERR_REPLAYED")
		if _, _, desc := hostErr(t, r); !strings.Contains(desc, "admitted already") {
			t.Fatalf("not the kernel's refusal: %s", r)
		}

		// Comparable over HTTP: the same /ping by go-sdk's authhttp with the same key (brc104).
		w, _ := wallet.NewCompletedProtoWallet(k)
		c := newClient(k, w, dialer(v.h.Addr().String()))
		h := c.fetch(t, "POST", v.at("app", "/ping"), "application/octet-stream", []byte("hi"))
		if h.status != 200 || !bytes.Equal(h.body, v.signedPingBody(t, k)) {
			t.Fatalf("over HTTP %s", h)
		}
	})
}

// signedPingBody: the answer body of one more `signed` /ping by k (a fresh nonce).
func (v *env) signedPingBody(t testing.TB, k *ec.PrivateKey) []byte {
	t.Helper()
	rec, _ := certifierSign(t, k, v.identity("app"), front.Record{Method: "POST", Path: "/@app/ping", Headers: map[string]string{"content-type": "application/octet-stream"}, Body: []byte("hi")})
	r := v.handIn("example.com", rec)
	if r.status != 200 {
		t.Fatalf("signed ping: %s", r)
	}
	if m, err := dagcbor.Map(r.body); err != nil || !bytes.Equal(m["caller"].([]byte), k.PubKey().Compressed()) {
		t.Fatalf("signed ping's answer does not name its sender: %v %v", m, err)
	}
	return r.body
}

// A `signed` statement that names no recipient (kernel-zig door.zig signed): ONE statement verified
// alike by every instance it reaches — entered as is at two instances (as a host service enters a
// record: pool.Writer.Enter, base 0), admitted once at each, the same key at each (the CID over the
// preimage with no recipient), the same record again at either 409 ERR_REPLAYED; a recipient added
// after signing does not verify (the two preimages differ). signed.Signature with no recipient makes
// that shape.
func TestSignedStatementNoRecipient(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		v := newEnv(t, b, opt{})
		v.app("app", true)
		v.app("app2", true)
		k, _ := ec.NewPrivateKey()
		w, _ := wallet.NewCompletedProtoWallet(k)
		payload := map[string]any{"method": "POST", "path": "/ping", "query": "", "headers": map[string]any{"content-type": "application/octet-stream"}, "body": []byte("hi")}
		raw, err := signed.Signature(context.Background(), w, nil, payload)
		if err != nil {
			t.Fatal(err)
		}
		sig, _ := dagcbor.Map(raw)
		if _, named := sig["recipient"]; named {
			t.Fatalf("no recipient asked, one named: %v", sig)
		}
		pre := dagcbor.MustEncode(map[string]any{"sender": k.PubKey().Compressed(), "nonce": sig["nonce"], "payload": payload})
		key := dagcbor.MustEncode(map[string]any{"scheme": "signed", "sender": k.PubKey().Compressed(), "data": pre})
		sum := sha256.Sum256(key)
		mhash, _ := mh.Encode(sum[:], mh.SHA2_256)
		want := cid.NewCidV1(cid.DagCBOR, mhash)
		enter := func(h string, s map[string]any) *kernel.Response {
			t.Helper()
			var resp *kernel.Response
			err := v.h.Pool().Job(context.Background(), h, func(pw *pool.Writer) error {
				e, err := pw.Enter(map[string]any{"request": map[string]any{"record": map[string]any{"kind": "request", "payload": payload, "signature": s}}}, time.Now())
				resp = e.Response
				return err
			})
			if err != nil {
				t.Fatal(err)
			}
			return resp
		}
		for _, h := range []string{"app", "app2"} {
			if r := enter(h, sig); r != nil {
				t.Fatalf("%s: the statement refused: %d %s", h, r.Status, r.Code())
			}
			d := v.tipDoor(h)
			if d["scheme"] != "signed" || !bytes.Equal(d["principal"].([]byte), k.PubKey().Compressed()) {
				t.Fatalf("%s: door %v", h, d)
			}
			if got, _ := d["unique"].(cid.Cid); !got.Equals(want) {
				t.Fatalf("%s: the replay key %v, want %v", h, d["unique"], want)
			}
			if r := enter(h, sig); r == nil || r.Status != 409 || r.Code() != "ERR_REPLAYED" {
				t.Fatalf("%s: the statement again: %v", h, r)
			}
		}
		added := map[string]any{}
		for k2, x := range sig {
			added[k2] = x
		}
		added["recipient"] = v.identity("app")
		if r := enter("app", added); r == nil || r.Status != 401 || r.Code() != "ERR_AUTH_FAILED" {
			t.Fatalf("a recipient added after signing: %v", r)
		}
	})
}

package host

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"strings"
	"testing"

	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/ipfs/go-cid"
	mh "github.com/multiformats/go-multihash"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/engine/enginetest"
	"github.com/shruggr/skein/gohost/front"
)

// certifierSign: what a host service (the certifier) does to hand a request in under the `signed`
// scheme (SPEC 2; kernel-zig/src/door.zig signed): go-sdk's wallet over its key signs, under
// [2, "metanet handles envelope"], key "send", counterparty anyone, the dag-cbor of {sender,
// recipient, nonce, payload: rec.Payload()}. It returns the record with its signature and the
// preimage it signed.
func certifierSign(t testing.TB, k *ec.PrivateKey, recipient []byte, rec front.Record) (front.Record, []byte) {
	t.Helper()
	w, err := wallet.NewCompletedProtoWallet(k)
	if err != nil {
		t.Fatal(err)
	}
	nonce := make([]byte, 32)
	rand.Read(nonce)
	sender := k.PubKey().Compressed()
	pre, err := dagcbor.Encode(map[string]any{"sender": sender, "recipient": recipient, "nonce": nonce, "payload": rec.Payload()})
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
	rec.Signature = dagcbor.MustEncode(map[string]any{"scheme": "signed", "sender": sender, "recipient": recipient,
		"nonce": nonce, "signature": res.Signature.Serialize()})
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
		v := newEnv(t, b, opt{noNode: true})
		v.app("app", true)
		k, _ := ec.NewPrivateKey()
		ping := front.Record{Method: "POST", Path: "/@app/ping", Headers: map[string]string{"content-type": "application/octet-stream"}, Body: []byte("hi")}

		// A signed read: the same answer as the unsigned read over HTTP.
		read, _ := certifierSign(t, k, identity, front.Record{Method: "GET", Path: "/@app/read"})
		sameAnswer(t, "signed read", v.rawAt("GET", "/@app/read", "example.com", nil, nil), v.handIn("example.com", read))

		good, pre := certifierSign(t, k, identity, ping)
		tip := v.tipOf("app")
		// Changed signature bytes: another valid signature (over other data); one byte flipped.
		other, _ := certifierSign(t, k, identity, front.Record{Method: "POST", Path: "/@app/ping", Body: []byte("other")})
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
		d := v.tipEntry("app")["door"].(map[string]any)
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
		c := &client{key: k, af: authhttp.New(w, authhttp.WithHttpClientTransport(dialer(v.h.Addr().String())), authhttp.WithoutLogging())}
		h := c.fetch(t, "POST", v.at("app", "/ping"), "application/octet-stream", []byte("hi"))
		if h.status != 200 || !bytes.Equal(h.body, v.signedPingBody(t, k)) {
			t.Fatalf("over HTTP %s", h)
		}
	})
}

// signedPingBody: the answer body of one more `signed` /ping by k (a fresh nonce).
func (v *env) signedPingBody(t testing.TB, k *ec.PrivateKey) []byte {
	t.Helper()
	rec, _ := certifierSign(t, k, identity, front.Record{Method: "POST", Path: "/@app/ping", Headers: map[string]string{"content-type": "application/octet-stream"}, Body: []byte("hi")})
	r := v.handIn("example.com", rec)
	if r.status != 200 {
		t.Fatalf("signed ping: %s", r)
	}
	if m, err := dagcbor.Map(r.body); err != nil || !bytes.Equal(m["caller"].([]byte), k.PubKey().Compressed()) {
		t.Fatalf("signed ping's answer does not name its sender: %v %v", m, err)
	}
	return r.body
}

package host

import (
	"bytes"
	"context"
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

// certifierSign: what a host service (the certifier) does to hand a request in at the kernel's
// default door (SPEC 2; kernel-zig/src/door.zig signed): package signed's signature part from k
// toward counterparty (nil: anyone), over the dag-cbor of rec.Payload(). It returns the record with
// its signature part and the bytes signed.
func certifierSign(t testing.TB, k *ec.PrivateKey, counterparty []byte, rec front.Record) (front.Record, []byte) {
	t.Helper()
	w, err := wallet.NewCompletedProtoWallet(k)
	if err != nil {
		t.Fatal(err)
	}
	if rec.Signature, err = signed.Signature(context.Background(), w, counterparty, rec.Payload()); err != nil {
		t.Fatal(err)
	}
	data, err := dagcbor.Encode(rec.Payload())
	if err != nil {
		t.Fatal(err)
	}
	return rec, data
}

// replayKey: the default door's replay key (kernel-zig/src/door.zig signedReplayKey) computed in Go
// from a signature part and the bytes it signed: the CID of {scheme: "signed", sender, protocol,
// keyID, counterparty, data}.
func replayKey(t testing.TB, part map[string]any, data []byte) cid.Cid {
	t.Helper()
	key := dagcbor.MustEncode(map[string]any{"scheme": "signed", "sender": part["sender"], "protocol": part["protocol"],
		"keyID": part["keyID"], "counterparty": part["counterparty"], "data": data})
	sum := sha256.Sum256(key)
	mhash, _ := mh.Encode(sum[:], mh.SHA2_256)
	return cid.NewCidV1(cid.DagCBOR, mhash)
}

// withSig: rec with its signature part changed by f.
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

// H2: a record signed for the default door handed in through ServeRecord (rows /sping, /sread: no
// door named), signed by go-sdk exactly as a certifier service would (package signed):
//   - counterparty the instance's identity key: the instance's wallet derives the sender's key and
//     the kernel verifies (the genuine record is admitted, door scheme `kernel.signed`, the sender its
//     principal);
//   - Go's dag-cbor of the payload is byte-equal to the kernel's signedData: the logged door's
//     `unique` (door.zig signedReplayKey) equals the one computed here from the Go bytes;
//   - changed signature bytes (another valid signature over other data; one byte flipped) and another
//     counterparty: the kernel's 401, nothing logged;
//   - admitted once: the same record again, the kernel's 409 ERR_REPLAYED;
//   - answers as HTTP where comparable: a signed read = the unsigned HTTP read; the signed /sping = the
//     same row's answer to /ping sent over HTTP by go-sdk's authhttp with the same key (brc104), both
//     naming it.
func TestServeRecordSignedScheme(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		v := newEnv(t, b, opt{})
		v.app("app", true)
		k, _ := ec.NewPrivateKey()
		ping := front.Record{Method: "POST", Path: "/@app/sping", Headers: map[string]string{"content-type": "application/octet-stream"}, Body: []byte("hi")}

		// A signed read: the same answer as the unsigned read over HTTP.
		read, _ := certifierSign(t, k, v.identity("app"), front.Record{Method: "GET", Path: "/@app/sread"})
		sameAnswer(t, "signed read", v.rawAt("GET", "/@app/sread", "example.com", nil, nil), v.handIn("example.com", read))

		good, pre := certifierSign(t, k, v.identity("app"), ping)
		tip := v.tipOf("app")
		// Changed signature bytes: another valid signature (over other data); one byte flipped.
		other, _ := certifierSign(t, k, v.identity("app"), front.Record{Method: "POST", Path: "/@app/sping", Body: []byte("other")})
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
		// Another counterparty (the record re-signed toward the sender itself).
		r := v.handIn("example.com", func() front.Record { x, _ := certifierSign(t, k, k.PubKey().Compressed(), ping); return x }())
		wantErr(t, r, 401, "ERR_AUTH_FAILED")
		if _, _, desc := hostErr(t, r); !strings.Contains(desc, "another key") {
			t.Fatalf("counterparty: %s", r)
		}
		if v.tipOf("app") != tip {
			t.Fatal("a refused signed record was logged")
		}

		// The genuine record: admitted; the door; the replay key = the CID over the Go bytes.
		r = v.handIn("example.com", good)
		if r.status != 200 {
			t.Fatalf("the genuine signed record: %s", r)
		}
		d := v.tipDoor("app")
		if d["scheme"] != "kernel.signed" || !bytes.Equal(d["principal"].([]byte), k.PubKey().Compressed()) {
			t.Fatalf("door %v", d)
		}
		gp, _ := dagcbor.Map(good.Signature)
		want := replayKey(t, gp, pre)
		if got, _ := d["unique"].(cid.Cid); !got.Equals(want) {
			t.Fatalf("the kernel's replay key %v, the Go bytes' %v: the signed bytes differ (Go %x)", d["unique"], want, pre)
		}
		// Admitted once.
		r = v.handIn("example.com", good)
		wantErr(t, r, 409, "ERR_REPLAYED")
		if _, _, desc := hostErr(t, r); !strings.Contains(desc, "admitted already") {
			t.Fatalf("not the kernel's refusal: %s", r)
		}

		// Comparable over HTTP: /ping (the same handler at the brc104 door) by go-sdk's authhttp with the same key.
		w, _ := wallet.NewCompletedProtoWallet(k)
		c := newClient(k, w, dialer(v.h.Addr().String()))
		// The same handler's answer names the same sender and body (the paths differ: /ping, /sping).
		h := c.fetch(t, "POST", v.at("app", "/ping"), "application/octet-stream", []byte("hi"))
		hm, err := dagcbor.Map(h.body)
		sm, _ := dagcbor.Map(v.signedPingBody(t, k))
		if h.status != 200 || err != nil || !bytes.Equal(hm["caller"].([]byte), sm["caller"].([]byte)) || !bytes.Equal(hm["body"].([]byte), sm["body"].([]byte)) {
			t.Fatalf("over HTTP %s", h)
		}
	})
}

// signedPingBody: the answer body of one more signed /sping by k (a fresh key ID).
func (v *env) signedPingBody(t testing.TB, k *ec.PrivateKey) []byte {
	t.Helper()
	rec, _ := certifierSign(t, k, v.identity("app"), front.Record{Method: "POST", Path: "/@app/sping", Headers: map[string]string{"content-type": "application/octet-stream"}, Body: []byte("hi")})
	r := v.handIn("example.com", rec)
	if r.status != 200 {
		t.Fatalf("signed ping: %s", r)
	}
	if m, err := dagcbor.Map(r.body); err != nil || !bytes.Equal(m["caller"].([]byte), k.PubKey().Compressed()) {
		t.Fatalf("signed ping's answer does not name its sender: %v %v", m, err)
	}
	return r.body
}

// A statement signed toward anyone (kernel-zig door.zig signed, counterparty "anyone"): ONE
// statement verified alike by every instance it reaches with public keys alone — entered as is at
// two instances (as a host service enters a record: pool.Writer.Enter, base 0), admitted once at
// each, the same key at each, the same record again at either 409 ERR_REPLAYED; the counterparty
// changed after signing to the instance's key does not verify. signed.Signature with no counterparty
// makes that shape.
func TestSignedStatementAnyone(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		v := newEnv(t, b, opt{})
		v.app("app", true)
		v.app("app2", true)
		k, _ := ec.NewPrivateKey()
		w, _ := wallet.NewCompletedProtoWallet(k)
		payload := map[string]any{"method": "POST", "path": "/sping", "query": "", "headers": map[string]any{"content-type": "application/octet-stream"}, "body": []byte("hi")}
		raw, err := signed.Signature(context.Background(), w, nil, payload)
		if err != nil {
			t.Fatal(err)
		}
		sig, _ := dagcbor.Map(raw)
		if sig["counterparty"] != "anyone" || len(sig) != 5 {
			t.Fatalf("no counterparty asked: %v", sig)
		}
		want := replayKey(t, sig, dagcbor.MustEncode(payload))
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
			if d["scheme"] != "kernel.signed" || !bytes.Equal(d["principal"].([]byte), k.PubKey().Compressed()) {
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
		added["counterparty"] = v.identity("app")
		if r := enter("app", added); r == nil || r.Status != 401 || r.Code() != "ERR_AUTH_FAILED" {
			t.Fatalf("the counterparty changed after signing: %v", r)
		}
	})
}

package auth_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/bsv-blockchain/go-sdk/auth/authpayload"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/wallet"

	"github.com/shruggr/skein/gohost/auth"
	"github.com/shruggr/skein/gohost/authwasm"
	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/engine/enginetest"
	"github.com/shruggr/skein/gohost/keys"
	"github.com/shruggr/skein/gohost/signer"
	"github.com/shruggr/skein/gohost/signerwasm"
)

var protocol = wallet.Protocol{SecurityLevel: wallet.SecurityLevelEveryAppAndCounterparty, Protocol: "auth message signature"}

// fixture: the module on one backend, over keys in master mode (the host's own), and a client key.
type fixture struct {
	m      *auth.Module
	keys   *keys.Keys
	client *ec.PrivateKey
}

func each(t *testing.T, f func(t *testing.T, x *fixture)) {
	for _, b := range enginetest.Backends() {
		t.Run(b.Name, func(t *testing.T) {
			rt := b.New()
			t.Cleanup(func() { rt.Close() })
			master, _ := ec.PrivateKeyFromHex(strings.Repeat("11", 32))
			sg, err := signer.New(rt, signerwasm.Bytes())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { sg.Close() })
			k, err := keys.Master(master, "", 0, sg)
			if err != nil {
				t.Fatal(err)
			}
			m, err := auth.New(rt, authwasm.Bytes(), k.Answer)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { m.Close() })
			client, _ := ec.NewPrivateKey()
			f(t, &fixture{m: m, keys: k, client: client})
		})
	}
}

func (x *fixture) identity(t *testing.T, handle string) *ec.PublicKey {
	b, err := x.keys.Identity(handle)
	if err != nil {
		t.Fatal(err)
	}
	pk, err := ec.PublicKeyFromBytes(b)
	if err != nil {
		t.Fatal(err)
	}
	return pk
}

func random32() (r [auth.MessageNonceLen]byte) {
	rand.Read(r[:])
	return
}

// A request's headers gathered into the record's signature, the dag-cbor the module made.
func TestRequest(t *testing.T) {
	each(t, func(t *testing.T, x *fixture) {
		pk := x.client.PubKey()
		r, err := x.m.Request(context.Background(), map[string]string{
			"x-bsv-auth-version": "0.1", "x-bsv-auth-identity-key": pk.ToDERHex(), "x-bsv-auth-nonce": "n1",
			"x-bsv-auth-your-nonce": "ours", "x-bsv-auth-request-id": base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32)),
			"x-bsv-auth-signature": "3006020101020102", "content-type": "application/cbor"})
		if err != nil || r.Refused != nil {
			t.Fatal(err, r.Refused)
		}
		if r.Session != "ours" || r.Nonce != "n1" || !bytes.Equal(r.Peer, pk.Compressed()) {
			t.Fatalf("%+v", r)
		}
		sig, err := dagcbor.Map(r.Signature)
		if err != nil {
			t.Fatal(err)
		}
		want := map[string]any{"scheme": "brc104", "version": "0.1", "identityKey": pk.Compressed(), "nonce": "n1", "yourNonce": "ours",
			"requestId": base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32)), "signature": []byte{0x30, 6, 2, 1, 1, 2, 1, 2}}
		if fmt.Sprint(sig) != fmt.Sprint(want) {
			t.Fatalf("signature %v", sig)
		}
		// The record embeds it as the module made it.
		rec, _ := dagcbor.Encode(map[string]any{"signature": r.Signature})
		back, _ := dagcbor.Map(rec)
		if fmt.Sprint(back["signature"]) != fmt.Sprint(want) {
			t.Fatalf("embedded %v", back)
		}
		bad, err := x.m.Request(context.Background(), map[string]string{"x-bsv-auth-version": "0.1"})
		if err != nil || bad.Refused == nil || bad.Refused.Code != "ERR_AUTH_MALFORMED" {
			t.Fatalf("%v %+v", err, bad)
		}
	})
}

// The reply's signature: go-sdk's wallet verifies it for the client over go-sdk's own reply framing
// (authpayload.FromResponse), key ID "<nonce> <their initialNonce>".
func TestReplySignature(t *testing.T) {
	each(t, func(t *testing.T, x *fixture) {
		ctx := context.Background()
		rid := bytes.Repeat([]byte{9}, 32)
		in := auth.ReplyIn{RequestID: base64.StdEncoding.EncodeToString(rid), Status: 201,
			Headers: map[string]string{"X-Bsv-Topic": "t", "content-type": "application/cbor", "Authorization": "a"},
			Body:    []byte("hello"), Peer: x.client.PubKey().Compressed(), PeerNonce: "their-nonce", Random: random32()}
		hs, err := x.m.Reply(ctx, "ov", in)
		if err != nil {
			t.Fatal(err)
		}
		inst := x.identity(t, "ov")
		if len(hs) != 6 || hs["x-bsv-auth-version"] != "0.1" || hs["x-bsv-auth-identity-key"] != inst.ToDERHex() ||
			hs["x-bsv-auth-nonce"] != base64.StdEncoding.EncodeToString(in.Random[:]) || hs["x-bsv-auth-your-nonce"] != "their-nonce" ||
			hs["x-bsv-auth-request-id"] != in.RequestID {
			t.Fatalf("%v", hs)
		}
		payload, err := authpayload.FromResponse(rid, authpayload.SimplifiedHttpResponse{StatusCode: 201,
			Header: http.Header{"X-Bsv-Topic": {"t"}, "Content-Type": {"application/cbor"}, "Authorization": {"a"}}, Body: []byte("hello")})
		if err != nil {
			t.Fatal(err)
		}
		sb, _ := hex.DecodeString(hs["x-bsv-auth-signature"])
		ds, err := ec.ParseSignature(sb)
		if err != nil {
			t.Fatal(err)
		}
		cw, _ := wallet.NewCompletedProtoWallet(x.client)
		v, err := cw.VerifySignature(ctx, wallet.VerifySignatureArgs{Data: payload, Signature: ds,
			EncryptionArgs: wallet.EncryptionArgs{ProtocolID: protocol, KeyID: hs["x-bsv-auth-nonce"] + " their-nonce",
				Counterparty: wallet.Counterparty{Type: wallet.CounterpartyTypeOther, Counterparty: inst}}}, "")
		if err != nil || !v.Valid {
			t.Fatalf("the client's check: %v %+v", err, v)
		}
		// The host's defects are errors.
		in.Status = 42
		if _, err := x.m.Reply(ctx, "ov", in); err == nil || !strings.Contains(err.Error(), "want 100-599") {
			t.Fatal(err)
		}
	})
}

// A wallet failure (a handle go-sdk refuses as a key ID) is the call's error, naming the wallet's text.
func TestWalletFailure(t *testing.T) {
	each(t, func(t *testing.T, x *fixture) {
		_, err := x.m.Reply(context.Background(), "", auth.ReplyIn{RequestID: base64.StdEncoding.EncodeToString(make([]byte, 32)), Status: 200,
			Peer: x.client.PubKey().Compressed(), PeerNonce: "AAAA", Random: random32()})
		if err == nil || !strings.Contains(err.Error(), "reply: the wallet's identity key:") {
			t.Fatal(err)
		}
	})
}

func TestConcurrent(t *testing.T) {
	each(t, func(t *testing.T, x *fixture) {
		var wg sync.WaitGroup
		errs := make(chan error, 64)
		for i := 0; i < 64; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				h := fmt.Sprintf("i%d", i%8)
				hs, err := x.m.Reply(context.Background(), h, auth.ReplyIn{RequestID: base64.StdEncoding.EncodeToString(make([]byte, 32)), Status: 200,
					Peer: x.client.PubKey().Compressed(), PeerNonce: "AAAA", Random: random32()})
				if err == nil && len(hs) != 6 {
					err = fmt.Errorf("headers %v", hs)
				}
				errs <- err
			}(i)
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Fatal(err)
			}
		}
	})
}

// Signer.Answer (plan-ka-brc104 A-3, the session door): the kernel's {peer, peer_nonce, request_id,
// status, headers, body} signed for the instance: {version, identityKey, nonce, signature}, the
// signature the module's reply over the stated answer under key ID "<nonce> <peer_nonce>" (as
// TestReplySignature); an input without the client's initialNonce is an error naming its shape.
func TestSignerAnswer(t *testing.T) {
	each(t, func(t *testing.T, x *fixture) {
		ctx := context.Background()
		peer := x.client.PubKey().Compressed()
		sg := &auth.Signer{M: x.m}
		rid := bytes.Repeat([]byte{9}, 32)
		in := map[string]any{"peer": peer, "peer_nonce": "their-nonce", "request_id": base64.StdEncoding.EncodeToString(rid),
			"status": int64(201), "headers": map[string]any{"x-bsv-topic": "t", "content-type": "application/cbor"}, "body": []byte("hello")}
		out, err := sg.Answer(ctx, "ov", dagcbor.MustEncode(in))
		if err != nil {
			t.Fatal(err)
		}
		m, err := dagcbor.Map(out)
		if err != nil {
			t.Fatal(err)
		}
		inst := x.identity(t, "ov")
		id, _ := m["identityKey"].([]byte)
		nonce, _ := m["nonce"].(string)
		sb, _ := m["signature"].([]byte)
		if len(m) != 4 || m["version"] != "0.1" || !bytes.Equal(id, inst.Compressed()) || nonce == "" || len(sb) == 0 {
			t.Fatalf("%v", m)
		}
		payload, err := authpayload.FromResponse(rid, authpayload.SimplifiedHttpResponse{StatusCode: 201,
			Header: http.Header{"X-Bsv-Topic": {"t"}, "Content-Type": {"application/cbor"}}, Body: []byte("hello")})
		if err != nil {
			t.Fatal(err)
		}
		ds, err := ec.ParseSignature(sb)
		if err != nil {
			t.Fatal(err)
		}
		cw, _ := wallet.NewCompletedProtoWallet(x.client)
		v, err := cw.VerifySignature(ctx, wallet.VerifySignatureArgs{Data: payload, Signature: ds,
			EncryptionArgs: wallet.EncryptionArgs{ProtocolID: protocol, KeyID: nonce + " their-nonce",
				Counterparty: wallet.Counterparty{Type: wallet.CounterpartyTypeOther, Counterparty: inst}}}, "")
		if err != nil || !v.Valid {
			t.Fatalf("the client's check: %v %+v", err, v)
		}
		// Each answer draws its own nonce.
		again, err := sg.Answer(ctx, "ov", dagcbor.MustEncode(in))
		if a2, _ := dagcbor.Map(again); err != nil || a2["nonce"] == nonce {
			t.Fatalf("the second answer: %v %v", a2, err)
		}
		// No client initialNonce: an error naming the shape.
		delete(in, "peer_nonce")
		if _, err := sg.Answer(ctx, "ov", dagcbor.MustEncode(in)); err == nil || !strings.Contains(err.Error(), "want {peer: bytes(33), peer_nonce") {
			t.Fatalf("%v", err)
		}
	})
}

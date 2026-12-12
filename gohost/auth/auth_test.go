package auth_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/auth/authpayload"
	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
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

func random48() (r [auth.SessionNonceLen]byte) {
	rand.Read(r[:])
	return
}

func initialRequest(key *ec.PublicKey, nonce string) []byte {
	b, _ := json.Marshal(map[string]any{"version": "0.1", "messageType": "initialRequest", "identityKey": key.ToDERHex(),
		"initialNonce": nonce, "requestedCertificates": map[string]any{"certifiers": []any{}, "types": map[string]any{}}})
	return b
}

// The handshake answer: the instance's identity (the wallet's, keys' key for the handle), our nonce =
// base64 of the given random, and a signature go-sdk's wallet verifies for the client.
func TestHandshakeSignature(t *testing.T) {
	each(t, func(t *testing.T, x *fixture) {
		ctx := context.Background()
		theirs := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0xab}, 48))
		rnd := random48()
		h, err := x.m.Handshake(ctx, "ov", initialRequest(x.client.PubKey(), theirs), rnd)
		if err != nil {
			t.Fatal(err)
		}
		if h.Refused != nil || h.Answer.Status != 200 || h.Answer.Type != "application/json" {
			t.Fatalf("%+v %+v", h.Refused, h.Answer)
		}
		ours := base64.StdEncoding.EncodeToString(rnd[:])
		if h.Session.Nonce != ours || h.Session.PeerNonce != theirs || !bytes.Equal(h.Session.Peer, x.client.PubKey().Compressed()) {
			t.Fatalf("session %+v", h.Session)
		}
		var resp struct {
			Version, MessageType, IdentityKey, InitialNonce, YourNonce string
			Signature                                                  []byte
		}
		var raw map[string]any
		json.Unmarshal(h.Answer.Body, &raw)
		sig := []byte{}
		for _, n := range raw["signature"].([]any) {
			sig = append(sig, byte(n.(float64)))
		}
		json.Unmarshal(h.Answer.Body, &resp)
		inst := x.identity(t, "ov")
		if resp.Version != "0.1" || resp.MessageType != "initialResponse" || resp.IdentityKey != inst.ToDERHex() || resp.InitialNonce != ours || resp.YourNonce != theirs {
			t.Fatalf("answer %s", h.Answer.Body)
		}
		// The client's check (go-sdk peer.go handleInitialResponse): over theirs ‖ ours, key ID
		// "<theirs> <ours>", counterparty the instance.
		cw, _ := wallet.NewCompletedProtoWallet(x.client)
		tb, _ := base64.StdEncoding.DecodeString(theirs)
		ds, err := ec.ParseSignature(sig)
		if err != nil {
			t.Fatal(err)
		}
		v, err := cw.VerifySignature(ctx, wallet.VerifySignatureArgs{Data: append(tb, rnd[:]...), Signature: ds,
			EncryptionArgs: wallet.EncryptionArgs{ProtocolID: protocol, KeyID: theirs + " " + ours,
				Counterparty: wallet.Counterparty{Type: wallet.CounterpartyTypeOther, Counterparty: inst}}}, "")
		if err != nil || !v.Valid {
			t.Fatalf("the client's check: %v %+v", err, v)
		}
		// Another handle answers with another key.
		h2, _ := x.m.Handshake(ctx, "other", initialRequest(x.client.PubKey(), theirs), rnd)
		if bytes.Equal(h2.Answer.Body, h.Answer.Body) {
			t.Fatal("two instances answered alike")
		}
	})
}

func TestHandshakeRefused(t *testing.T) {
	each(t, func(t *testing.T, x *fixture) {
		for _, c := range []struct{ body, code string }{
			{"{", "ERR_AUTH_MALFORMED"},
			{`{"version":"0.1","messageType":"certificateRequest"}`, "ERR_AUTH_UNSUPPORTED"},
			{`{"version":"0.1","messageType":"initialRequest","identityKey":"02","initialNonce":"AAAA"}`, "ERR_AUTH_MALFORMED"},
		} {
			h, err := x.m.Handshake(context.Background(), "ov", []byte(c.body), random48())
			if err != nil || h.Refused == nil || h.Refused.Status != 400 || h.Refused.Code != c.code || h.Answer != nil || h.Session != nil {
				t.Fatalf("%s: %v %+v", c.body, err, h)
			}
		}
	})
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
		_, err := x.m.Handshake(context.Background(), "", initialRequest(x.client.PubKey(), "AAAA"), random48())
		if err == nil || !strings.Contains(err.Error(), "handshake: the wallet's identity key:") {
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
				hs, err := x.m.Handshake(context.Background(), h, initialRequest(x.client.PubKey(), "AAAA"), random48())
				if err == nil && hs.Answer == nil {
					err = fmt.Errorf("no answer")
				}
				if err == nil {
					_, err = x.m.Reply(context.Background(), h, auth.ReplyIn{RequestID: base64.StdEncoding.EncodeToString(make([]byte, 32)), Status: 200,
						Peer: x.client.PubKey().Compressed(), PeerNonce: "AAAA", Random: random32()})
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

// ---------------------------------------------------------------- the stock go-sdk client

// server: a test-only HTTP server around the module (WP-H9 builds the host's): the handshake at
// /.well-known/auth, sessions in a map, every other request gathered by the module, looked up, and
// answered "hello" with a reply signed by the module. The request's signature is not checked here
// (the kernel's, through the record; kernel-zig/src/auth.zig tests that round trip).
func server(t *testing.T, m *auth.Module, handle string) *httptest.Server {
	var mu sync.Mutex
	sessions := map[string]*auth.Session{}
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		if r.URL.Path == "/.well-known/auth" {
			body, _ := io.ReadAll(r.Body)
			h, err := m.Handshake(ctx, handle, body, random48())
			if err != nil {
				http.Error(w, err.Error(), 500)
				return
			}
			if h.Refused != nil {
				http.Error(w, h.Refused.Reason, h.Refused.Status)
				return
			}
			mu.Lock()
			sessions[h.Session.Nonce] = h.Session
			mu.Unlock()
			w.Header().Set("Content-Type", h.Answer.Type)
			w.WriteHeader(h.Answer.Status)
			w.Write(h.Answer.Body)
			return
		}
		hs := map[string]string{}
		for k, v := range r.Header {
			hs[strings.ToLower(k)] = strings.Join(v, ", ")
		}
		req, err := m.Request(ctx, hs)
		if err != nil || req.Refused != nil {
			http.Error(w, "malformed", 400)
			return
		}
		mu.Lock()
		s := sessions[req.Session]
		mu.Unlock()
		if s == nil || !bytes.Equal(s.Peer, req.Peer) {
			http.Error(w, "no session", 401)
			return
		}
		out := map[string]string{"x-bsv-topic": "t1", "content-type": "text/plain"}
		ah, err := m.Reply(ctx, handle, auth.ReplyIn{RequestID: hs["x-bsv-auth-request-id"], Status: 200, Headers: out,
			Body: []byte("hello"), Peer: s.Peer, PeerNonce: s.PeerNonce, Random: random32()})
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		for k, v := range out {
			w.Header().Set(k, v)
		}
		for k, v := range ah {
			w.Header().Set(k, v)
		}
		w.WriteHeader(200)
		w.Write([]byte("hello"))
	}))
}

// go-sdk's own client (authhttp.AuthFetch, its Peer and transport) takes the module's handshake
// answer and verifies the module's signed reply: a request through it succeeds only if both verify.
func TestGoSDKClient(t *testing.T) {
	each(t, func(t *testing.T, x *fixture) {
		srv := server(t, x.m, "ov")
		defer srv.Close()
		cw, _ := wallet.NewCompletedProtoWallet(x.client)
		af := authhttp.New(cw, authhttp.WithoutLogging())
		for i := 0; i < 2; i++ { // the second on the same session
			resp, err := af.Fetch(context.Background(), srv.URL+"/read", &authhttp.SimplifiedFetchRequestOptions{Method: "GET",
				Headers: map[string]string{"x-bsv-topic": "q"}})
			if err != nil {
				t.Fatal(err)
			}
			b, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != 200 || string(b) != "hello" || resp.Header.Get("x-bsv-topic") != "t1" {
				t.Fatalf("%d %q %v", resp.StatusCode, b, resp.Header)
			}
		}
		// A reply signed by another instance's key is refused by the client.
		srv2 := server(t, x.m, "ov")
		defer srv2.Close()
		bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/.well-known/auth" {
				srv2.Config.Handler.ServeHTTP(w, r)
				return
			}
			rec := httptest.NewRecorder()
			srv2.Config.Handler.ServeHTTP(rec, r)
			for k, v := range rec.Header() {
				w.Header()[k] = v
			}
			w.Header().Set("x-bsv-topic", "changed") // a signed header altered after signing
			w.WriteHeader(rec.Code)
			w.Write(rec.Body.Bytes())
		}))
		defer bad.Close()
		af2 := authhttp.New(cw, authhttp.WithoutLogging())
		if resp, err := af2.Fetch(context.Background(), bad.URL+"/read", &authhttp.SimplifiedFetchRequestOptions{Method: "GET"}); err == nil || !strings.Contains(err.Error(), "signature") {
			if err != nil {
				t.Fatalf("an altered reply refused, but not for its signature: %v", err)
			}
			resp.Body.Close()
			t.Fatalf("an altered reply accepted: %d", resp.StatusCode)
		}
	})
}

// ---------------------------------------------------------------- the stock TypeScript client

// NodeModulesEnv names a node_modules directory holding @bsv/sdk (the browser clients' SDK). Unset:
// TestTSClient is SKIPPED, naming it. Set but unusable (no `node` on PATH, no SDK, a failing client):
// the test FAILS (the rule of gohost/testsupport/apptest).
const NodeModulesEnv = "SKEIN_NODE_MODULES"

// The stock TypeScript client (@bsv/sdk AuthFetch, its Peer and SimplifiedFetchTransport) takes the
// module's handshake answer and verifies the module's signed replies, twice on one session.
func TestTSClient(t *testing.T) {
	dir := os.Getenv(NodeModulesEnv)
	if dir == "" {
		t.Skipf("%s is not set: set it to a node_modules directory holding @bsv/sdk to run this test", NodeModulesEnv)
	}
	node, err := exec.LookPath("node")
	if err != nil {
		t.Fatalf("%s=%s but no node on PATH: %v", NodeModulesEnv, dir, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "@bsv", "sdk", "package.json")); err != nil {
		t.Fatalf("%s=%s: no @bsv/sdk there: %v", NodeModulesEnv, dir, err)
	}
	each(t, func(t *testing.T, x *fixture) {
		srv := server(t, x.m, "ov")
		defer srv.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		out, err := exec.CommandContext(ctx, node, filepath.Join("testdata", "authfetch.mjs"), srv.URL, dir).CombinedOutput()
		if err != nil {
			t.Fatalf("the TypeScript client: %v\n%s", err, out)
		}
		var lines []string
		for _, l := range strings.Split(string(out), "\n") {
			if strings.HasPrefix(l, "200 ") || strings.HasPrefix(l, "4") || strings.HasPrefix(l, "5") {
				lines = append(lines, l)
			}
		}
		if len(lines) != 2 || lines[0] != "200 hello t1" || lines[1] != "200 hello t1" {
			t.Fatalf("the TypeScript client said:\n%s", out)
		}
	})
}

// Signer.Answer (plan-ka-brc104 A-3): the kernel's {session, peer, request_id, status, headers, body}
// signed on the instance's session: {version, identityKey, nonce, signature}, the signature the
// module's reply over the stated answer under key ID "<nonce> <the client's initialNonce>" (as
// TestReplySignature); an unknown session is an error naming it.
func TestSignerAnswer(t *testing.T) {
	each(t, func(t *testing.T, x *fixture) {
		ctx := context.Background()
		ses := auth.NewSessions(0, 0, 0)
		peer := x.client.PubKey().Compressed()
		if err := ses.Add("ov", auth.Session{Nonce: "our-nonce", Peer: peer, PeerNonce: "their-nonce"}); err != nil {
			t.Fatal(err)
		}
		sg := &auth.Signer{M: x.m, S: ses}
		rid := bytes.Repeat([]byte{9}, 32)
		in := map[string]any{"session": "our-nonce", "peer": peer, "request_id": base64.StdEncoding.EncodeToString(rid),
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
		// No such session: an error naming it.
		in["session"] = "other"
		if _, err := sg.Answer(ctx, "ov", dagcbor.MustEncode(in)); err == nil || !strings.Contains(err.Error(), "no live session") {
			t.Fatalf("%v", err)
		}
	})
}

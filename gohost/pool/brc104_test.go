package pool

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"testing"

	"github.com/bsv-blockchain/go-sdk/auth/authpayload"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/ipfs/go-cid"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/kernel"
	"github.com/shruggr/skein/gohost/store"
	"github.com/shruggr/skein/gohost/store/mem"
	"github.com/shruggr/skein/gohost/testsupport/imagetest"
)

// plan-ka-brc104 (7.3 items 2 and 5): a brc104 request's answer is signed by the kernel's call
// `brc104.sign` to the host's signer (Config.BRC104), here a counting stub.

// signCall: one call of the stub signer — what the kernel handed it and the nonce it answered.
type signCall struct {
	in    map[string]any
	nonce string
	sig   []byte
}

// brcSigner: a stub of the host's signer (Config.BRC104): a fixed part {version, identityKey: id,
// signature} with a nonce of its own per call ("n1", "n2", …); every call kept, in order.
type brcSigner struct {
	id    []byte
	mu    sync.Mutex
	calls []signCall
}

func (s *brcSigner) sign(_ context.Context, _ string, v []byte) ([]byte, error) {
	in, err := dagcbor.Map(v)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	n := len(s.calls) + 1
	c := signCall{in: in, nonce: fmt.Sprintf("n%d", n), sig: []byte{0x30, byte(n)}}
	s.calls = append(s.calls, c)
	s.mu.Unlock()
	return dagcbor.Encode(map[string]any{"version": "0.1", "identityKey": s.id, "nonce": c.nonce, "signature": c.sig})
}

func (s *brcSigner) all() []signCall {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]signCall(nil), s.calls...)
}

// of: the calls made for the request whose requestId is rid, in order.
func (s *brcSigner) of(rid string) []signCall {
	var out []signCall
	for _, c := range s.all() {
		if c.in["request_id"] == rid {
			out = append(out, c)
		}
	}
	return out
}

// brcRows: the handshake (`kernel.session`), /spend (the check `unspent`; the handler reads
// next/spent/v and writes it, or answers 409 ERR_SPENT when it is there) and /ping, for any proven
// sender or none.
// /spend names the brc104 door; /ping none (the default door: a signature part).
var brcRows = []any{
	map[string]any{"kind": "request", "path": "/.well-known/auth", "role": "anyone", "handler": "kernel.session"},
	map[string]any{"kind": "request", "path": "/spend", "role": "anyone", "door": "kernel.brc104", "checks": []any{"next.main.unspent"}, "handler": "next.main.handle"},
	map[string]any{"kind": "request", "path": "/ping", "role": "anyone", "checks": []any{"next.main.pass"}, "handler": "next.main.handle"},
}

func rand32(t testing.TB) []byte {
	t.Helper()
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return b
}

// shake: from's handshake with instance h (an unsigned POST /.well-known/auth, its step run): the
// session's nonce, the instance's (base64) — the yourNonce of from's requests.
func shake(t testing.TB, p *Pool, h string, from *ec.PrivateKey) string {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"version": "0.1", "messageType": "initialRequest", "identityKey": from.PubKey().ToDERHex(),
		"initialNonce": base64.StdEncoding.EncodeToString(rand32(t)), "requestedCertificates": map[string]any{"certifiers": []any{}, "types": map[string]any{}}})
	out, err := enter(t, p, h, request("/.well-known/auth", body))
	if err != nil || !committed(out) {
		t.Fatalf("the handshake: %+v %v", out, err)
	}
	if err := runDue(p, h); err != nil {
		t.Fatal(err)
	}
	a, _ := answerOf(t, p, h, out.Thread)["answer"].(map[string]any)
	b, _ := a["body"].([]byte)
	var r struct{ InitialNonce string }
	if err := json.Unmarshal(b, &r); err != nil || r.InitialNonce == "" {
		t.Fatalf("the handshake's answer: %v %q %v", a, b, err)
	}
	return r.InitialNonce
}

// brc104To: a brc104 request record from `from` to the instance whose identity is to's public key, as
// a stock client signs it (go-sdk: BRC-104's request payload, authpayload.FromHTTPRequest; its
// BRC-42 child toward the instance, [2, "auth message signature"], key ID "<nonce> <yourNonce>") and
// as the host hands it in, its x-bsv-auth-* headers among its headers (the row's brc104 door reads
// them): POST path, content-type application/octet-stream, body. Its
// requestId (base64), the signer's request_id. your: the session's nonce (shake).
func brc104To(t testing.TB, from, to *ec.PrivateKey, your, path string, body []byte) (arrival, string) {
	t.Helper()
	return brc104Typed(t, from, to, your, path, "application/octet-stream", body)
}

// brc104Typed: brc104To with the body's content type.
func brc104Typed(t testing.TB, from, to *ec.PrivateKey, your, path, ctype string, body []byte) (arrival, string) {
	t.Helper()
	ctx := context.Background()
	rid := rand32(t)
	nonce := base64.StdEncoding.EncodeToString(rand32(t))
	req, err := http.NewRequest(http.MethodPost, "http://a.localhost"+path, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", ctype)
	data, err := authpayload.FromHTTPRequest(rid, req)
	if err != nil {
		t.Fatal(err)
	}
	w, err := wallet.NewCompletedProtoWallet(from)
	if err != nil {
		t.Fatal(err)
	}
	s, err := w.CreateSignature(ctx, wallet.CreateSignatureArgs{EncryptionArgs: wallet.EncryptionArgs{
		ProtocolID:   wallet.Protocol{SecurityLevel: wallet.SecurityLevelEveryAppAndCounterparty, Protocol: "auth message signature"},
		KeyID:        nonce + " " + your,
		Counterparty: wallet.Counterparty{Type: wallet.CounterpartyTypeOther, Counterparty: to.PubKey()},
	}, Data: data}, "")
	if err != nil {
		t.Fatal(err)
	}
	r := base64.StdEncoding.EncodeToString(rid)
	hs := map[string]any{"content-type": ctype, "x-bsv-auth-version": "0.1", "x-bsv-auth-identity-key": from.PubKey().ToDERHex(),
		"x-bsv-auth-nonce": nonce, "x-bsv-auth-your-nonce": your, "x-bsv-auth-request-id": r,
		"x-bsv-auth-signature": hex.EncodeToString(s.Signature.Serialize())}
	payload := map[string]any{"method": "POST", "path": path, "query": "", "headers": hs, "body": body}
	return requestOf(map[string]any{"kind": "request", "payload": payload}), r
}

// partOf: the signature part of thread th's ending step's `client` on a view of h (nil: none), and
// that client's status.
func partOf(t testing.TB, p *Pool, h string, th cid.Cid) (map[string]any, any) {
	t.Helper()
	a, ok := answerOf(t, p, h, th)["answer"].(map[string]any)
	if !ok {
		t.Fatalf("thread %s has no answer", th)
	}
	part, _ := a["signature"].(map[string]any)
	return part, a["status"]
}

// 7.3-5 A RERUN ASKS AGAIN (plan-ka-brc104 3.2). Two brc104 /spend requests X and Y, both admitted;
// then their handlers' due calls on TWO WRITERS below the queue (sharing no queue). THE INTERLEAVING:
// X's ending step runs on wa — it reads next/spent/v (absent), writes it, answers 200 and asks the
// signer (call 1, nonce n1) — and, before its write lands, Y's ending step runs on wb and lands (it
// read next/spent/v absent too, wrote it, asked the signer: call 2); X's write is then refused (the
// read of next/spent changed), and X's call runs again on wa: it reads next/spent, answers 409
// ERR_SPENT, and asks the signer AGAIN (call 3, nonce n3), and lands. The signer was asked twice for
// X; the landed `client` of X carries the SECOND answer (n3, over the 409 it states); run 1's answer
// went with its refused write. The admissions asked nothing.
func TestBRC104RerunAsksAgain(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		eachStore(t, func(t *testing.T, s store.Engine) {
			ws := &watched{Engine: s}
			ik, client := newKey(t), newKey(t)
			wl, _ := counted(t, e, ik)
			sg := &brcSigner{id: ik.PubKey().Compressed()}
			p, _ := newPool(t, e, ws, Config{Wallet: wl, BRC104: sg.sign})
			makeImage(t, p, "a", imagetest.Spec{Rows: brcRows, Apps: []imagetest.App{imagetest.Next(readFile(t, "kernel-zig/test/call/next.wasm"))},
				Identity: ik.PubKey().Compressed(), Handle: "a"})
			your := shake(t, p, "a", client)
			x, rx := brc104To(t, client, ik, your, "/spend", []byte("x"))
			y, ry := brc104To(t, client, ik, your, "/spend", []byte("y"))
			var tx, ty cid.Cid
			below(t, p, "a", func(w *Writer) {
				tx, ty = commitAlone(t, w, x), commitAlone(t, w, y)
			})
			if n := len(sg.all()); n != 0 {
				t.Fatalf("the admissions asked the signer %d times", n)
			}
			from := ws.count()
			below(t, p, "a", func(wa *Writer) {
				below(t, p, "a", func(wb *Writer) {
					fired := false
					ws.setBefore(func(set string) {
						if set != "a" || fired {
							return
						}
						fired = true
						if d := dueW(t, wb, ty); !d.Stepped {
							t.Errorf("Y's ending step: %+v", d)
						}
					})
					if d := dueW(t, wa, tx); !d.Stepped {
						t.Fatalf("X's ending step: %+v", d)
					}
					ws.setBefore(nil)
				})
			})
			cs := ws.since(from)
			if len(cs) != 3 || cs[0].err != nil || cs[2].err != nil {
				t.Fatalf("%d commits: %+v", len(cs), cs)
			}
			refusedOn(t, cs[1].err, "next/spent")
			xs, ys := sg.of(rx), sg.of(ry)
			if len(xs) != 2 || len(ys) != 1 || len(sg.all()) != 3 {
				t.Fatalf("the signer asked %d times for X, %d for Y, %d in all", len(xs), len(ys), len(sg.all()))
			}
			if xs[0].in["status"] != int64(200) || xs[1].in["status"] != int64(409) || ys[0].in["status"] != int64(200) {
				t.Fatalf("the answers handed to the signer: X %v, %v; Y %v", xs[0].in["status"], xs[1].in["status"], ys[0].in["status"])
			}
			part, status := partOf(t, p, "a", tx)
			if status != int64(409) || part == nil || part["nonce"] != xs[1].nonce || !bytes.Equal(part["signature"].([]byte), xs[1].sig) ||
				part["requestId"] != rx || part["scheme"] != "brc104" {
				t.Fatalf("X's landed client: status %v, part %v; the second answer's nonce %s", status, part, xs[1].nonce)
			}
			if part, status := partOf(t, p, "a", ty); status != int64(200) || part == nil || part["nonce"] != ys[0].nonce {
				t.Fatalf("Y's landed client: status %v, part %v", status, part)
			}
			spentOnce(t, p, "a")
		})
	})
}

// 7.3-2 (Go): NO SIGNER CALL FOR AN UNSIGNED OR A `signed` REQUEST: each ends (its handler's step) with
// a `client` that has no signature part, and the signer was asked zero times; an unsigned read's
// response carries none either.
func TestBRC104NoCallUnsigned(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		sg := &brcSigner{id: identity}
		p, _ := newPool(t, e, mem.New(), Config{BRC104: sg.sign})
		makeInstance(t, p, "a")
		for name, c := range map[string]Entered{
			"unsigned": commit(t, p, "a", "/ping"),
			"signed":   commitSigned(t, p, "a", signedReq(t, newKey(t), "/ping", []byte("s"))),
		} {
			if !committed(c) {
				t.Fatalf("%s: %+v %s", name, c, bodyOf(c.Response))
			}
			if !endedOn(t, p, "a", c.Thread) {
				t.Fatalf("%s: not ended", name)
			}
			if part, status := partOf(t, p, "a", c.Thread); part != nil || status != int64(200) {
				t.Fatalf("%s: the client: status %v, part %v", name, status, part)
			}
		}
		r, err := enter(t, p, "a", arrival{map[string]any{"request": map[string]any{"record": map[string]any{"kind": "request",
			"payload": map[string]any{"method": "GET", "path": "/r", "query": "", "headers": map[string]any{}, "body": []byte{}}}}}, tick()})
		if err != nil || r.Response == nil || r.Response.Status != 200 || r.Response.Signature != nil {
			t.Fatalf("the unsigned read: %+v %v", r.Response, err)
		}
		if n := len(sg.all()); n != 0 {
			t.Fatalf("the signer was asked %d times", n)
		}
	})
}

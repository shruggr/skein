package auth

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"

	"github.com/shruggr/skein/host-go/door"
	"github.com/shruggr/skein/host-go/internal/js"
	"github.com/shruggr/skein/host-go/keys"
	"github.com/shruggr/skein/host-go/wallet"
)

func problem(status int, code, description string) door.HTTPAnswer {
	return door.JSON(status, door.Obj{{K: "status", V: "error"}, {K: "code", V: code}, {K: "description", V: description}})
}

// internal is the answer Node's handler writes when the request's promise rejects (router.ts:1950): 500
// ERR_INTERNAL with the error's text — what a wallet failure in the handshake or a reply's signature comes to.
func internal(err error) door.HTTPAnswer { return problem(500, "ERR_INTERNAL", err.Error()) }

// jsonParse is JSON.parse over the body as TextDecoder reads it (lossy UTF-8, a leading BOM dropped).
func jsonParse(body []byte) (any, bool) {
	d := json.NewDecoder(bytes.NewReader([]byte(wallet.DecodeLossy(body))))
	d.UseNumber()
	var v any
	if err := d.Decode(&v); err != nil {
		return nil, false
	}
	if _, err := d.Token(); err != io.EOF {
		return nil, false
	}
	return v, true
}

// Handshake is BRC-103's initialRequest → initialResponse, answered for the instance whose signer is w
// (brc104.ts:155-172): the server nonce made by keys.CreateNonce from rnd (16 bytes) under the instance's
// key, the response signed as the instance over clientNonce ‖ serverNonce (key `<clientNonce>
// <serverNonce>`, counterparty the client), the session kept in s. The body JSON as Node writes it (the
// signature a number array). Nothing logged.
func Handshake(s *Sessions, handle string, w *wallet.Wallet, body []byte, rnd io.Reader) door.HTTPAnswer {
	if rnd == nil {
		rnd = rand.Reader
	}
	v, ok := jsonParse(body)
	if !ok {
		return problem(400, "ERR_BAD_REQUEST", "the handshake is a JSON AuthMessage")
	}
	m, _ := v.(map[string]any)
	if m == nil || m["messageType"] != "initialRequest" {
		return problem(400, "ERR_BAD_REQUEST", "this host takes the initialRequest here (no certificates are requested or sent)")
	}
	client, _ := m["identityKey"].(string)
	client = jsLower(client)
	clientNonce, _ := m["initialNonce"].(string)
	if !keyRe.MatchString(client) || clientNonce == "" {
		return problem(400, "ERR_BAD_REQUEST", "an initialRequest names identityKey and initialNonce")
	}
	serverNonce, err := keys.CreateNonce(w, rnd)
	if err != nil {
		return internal(err)
	}
	data := append(js.Base64(clientNonce), js.Base64(serverNonce)...)
	sig, err := w.CreateSignature(authProtocol, clientNonce+" "+serverNonce, client, data)
	if err != nil {
		return internal(err)
	}
	s.Put(handle, serverNonce, Session{Client: client, ClientNonce: clientNonce})
	nums := make([]int, len(sig))
	for i, b := range sig {
		nums[i] = int(b)
	}
	return door.JSON(200, door.Obj{
		{K: "version", V: Version}, {K: "messageType", V: "initialResponse"}, {K: "identityKey", V: w.IdentityKey()},
		{K: "initialNonce", V: serverNonce}, {K: "yourNonce", V: clientNonce},
		{K: "requestedCertificates", V: door.Obj{{K: "certifiers", V: []any{}}, {K: "types", V: door.Obj{}}}},
		{K: "signature", V: nums},
	})
}

// jsLower: toLowerCase where it decides whether a text is an identity key (only ASCII letters can make one).
func jsLower(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + 32
		}
	}
	return string(b)
}

// SessionGone is the plain 401 for a session the host does not hold: no x-bsv-auth headers, so the stock
// client shakes hands again (brc104.ts:175-177).
func SessionGone() door.HTTPAnswer {
	return problem(401, "ERR_SESSION_NOT_FOUND", "the session is not known here (shake hands again)")
}

// SignReply signs a on the request's session (brc104.ts:184-196): x-bsv-auth-version, -identity-key (the
// instance), -nonce (base64 of 32 bytes from rnd), -your-nonce (the client's handshake nonce), -request-id
// (the request's), -signature (hex) over ResponsePayload with key `<nonce> <clientNonce>`, counterparty the
// client.
func SignReply(w *wallet.Wallet, s Session, requestID string, a door.HTTPAnswer, rnd io.Reader) door.HTTPAnswer {
	if rnd == nil {
		rnd = rand.Reader
	}
	nb := make([]byte, 32)
	if _, err := io.ReadFull(rnd, nb); err != nil {
		return internal(err)
	}
	nonce := base64.StdEncoding.EncodeToString(nb)
	data := ResponsePayload(js.Base64(requestID), a.Status, a.Headers, a.Body)
	sig, err := w.CreateSignature(authProtocol, nonce+" "+s.ClientNonce, s.Client, data)
	if err != nil {
		return internal(err)
	}
	h := map[string]string{}
	for k, v := range a.Headers {
		h[k] = v
	}
	h["x-bsv-auth-version"] = Version
	h["x-bsv-auth-identity-key"] = w.IdentityKey()
	h["x-bsv-auth-nonce"] = nonce
	h["x-bsv-auth-your-nonce"] = s.ClientNonce
	h["x-bsv-auth-request-id"] = requestID
	h["x-bsv-auth-signature"] = hex.EncodeToString(sig)
	return door.HTTPAnswer{Status: a.Status, Headers: h, Body: a.Body}
}

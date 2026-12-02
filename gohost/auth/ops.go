package auth

import (
	"context"
	"fmt"

	"github.com/shruggr/skein/gohost/dagcbor"
)

// Refusal: the client's request is malformed (the module's `refused`): answer it with this status,
// code and reason. Nothing else was done.
type Refusal struct {
	Status int
	Code   string
	Reason string
}

// Answer: an HTTP answer the module made.
type Answer struct {
	Status int
	Type   string
	Body   []byte
}

// Session: what the host keeps of a handshake (BRC-103 §5.3): our session nonce (the key a signed
// request names in x-bsv-auth-your-nonce), the client's identity key, and the client's initialNonce
// (what a reply names in x-bsv-auth-your-nonce and signs under).
type Session struct {
	Nonce     string
	Peer      []byte
	PeerNonce string
}

// Handshake: the answer to POST /.well-known/auth and the session to keep, or a refusal.
type Handshake struct {
	Answer  *Answer
	Session *Session
	Refused *Refusal
}

// Request: a signed request's x-bsv-auth-* headers gathered, or a refusal.
type Request struct {
	// Signature: the request record's `signature` (kernel-zig/src/log.zig brc104), dag-cbor as the
	// module made it: embed it in the record as it is.
	Signature dagcbor.Raw
	// Session: the server nonce the request names (x-bsv-auth-your-nonce); Peer: its identity key;
	// Nonce: its own message nonce (x-bsv-auth-nonce).
	Session string
	Peer    []byte
	Nonce   string
	Refused *Refusal
}

// ReplyIn: what a signed reply is made from.
type ReplyIn struct {
	RequestID string                // the request's x-bsv-auth-request-id, as received
	Status    int                   // 100-599, as it will be written
	Headers   map[string]string     // every header that will be written (the module signs the x-bsv-* and authorization ones)
	Body      []byte                // the body as it will be written
	Peer      []byte                // the session's client key (33 bytes)
	PeerNonce string                // the session's client initialNonce
	Random    [MessageNonceLen]byte // the reply's nonce (32 random bytes)
}

// SessionNonceLen and MessageNonceLen: the bytes of the server's session nonce (the handshake's
// random) and of a reply's nonce (ReplyIn.Random) — the clients' rules: @bsv/sdk 2.8.6 refuses any
// other length (dist/esm/src/auth/AuthMessageValidation.js:291, :313 for the session nonce, :312 for
// a message nonce); go-sdk makes its own so (auth/utils/create_nonce.go:17,44: 16 random ‖ a 32-byte
// HMAC; auth/peer.go:275 RandomBase64(32)). Ours are random bytes only: no HMAC.
const (
	SessionNonceLen = 48
	MessageNonceLen = 32
)

// Handshake answers an initialRequest (the POST body as received) for the instance `handle`: the
// module asks the wallet for the instance's identity key and its signature. random: the server's
// session nonce (48 random bytes; SessionNonceLen).
func (m *Module) Handshake(ctx context.Context, handle string, body []byte, random [SessionNonceLen]byte) (Handshake, error) {
	if body == nil {
		body = []byte{}
	}
	ok, err := m.call(ctx, handle, m.wallet, "handshake", map[string]any{"body": body, "random": random[:]})
	if err != nil {
		return Handshake{}, err
	}
	fs, err := dagcbor.Fields(ok)
	if err != nil {
		return Handshake{}, fmt.Errorf("auth: handshake: the answer: %w", err)
	}
	if r, isRefusal, err := refusalOf(fs); isRefusal || err != nil {
		return Handshake{Refused: r}, err
	}
	a, err := dagcbor.Map(fs["answer"])
	if err != nil {
		return Handshake{}, fmt.Errorf("auth: handshake: the answer: %w", err)
	}
	s, err := dagcbor.Map(fs["session"])
	if err != nil {
		return Handshake{}, fmt.Errorf("auth: handshake: the session: %w", err)
	}
	h := Handshake{Answer: &Answer{}, Session: &Session{}}
	st, _ := a["status"].(int64)
	h.Answer.Status = int(st)
	h.Answer.Type, _ = a["type"].(string)
	h.Answer.Body, _ = a["body"].([]byte)
	h.Session.Nonce, _ = s["nonce"].(string)
	h.Session.Peer, _ = s["peer"].([]byte)
	h.Session.PeerNonce, _ = s["peer_nonce"].(string)
	if h.Answer.Status == 0 || h.Answer.Body == nil || h.Session.Nonce == "" || len(h.Session.Peer) != 33 || h.Session.PeerNonce == "" {
		return Handshake{}, fmt.Errorf("auth: handshake: an answer of another shape")
	}
	return h, nil
}

// Request gathers a request's x-bsv-auth-* headers (names lower-cased; other headers are ignored)
// into the record's brc104 signature. No key work, no check of the signature (the kernel's).
func (m *Module) Request(ctx context.Context, headers map[string]string) (Request, error) {
	hs := make(map[string]any, len(headers))
	for k, v := range headers {
		hs[k] = v
	}
	ok, err := m.call(ctx, "", nil, "request", map[string]any{"headers": hs})
	if err != nil {
		return Request{}, err
	}
	fs, err := dagcbor.Fields(ok)
	if err != nil {
		return Request{}, fmt.Errorf("auth: request: the answer: %w", err)
	}
	if r, isRefusal, err := refusalOf(fs); isRefusal || err != nil {
		return Request{Refused: r}, err
	}
	r := Request{Signature: fs["signature"]}
	for k, dst := range map[string]*string{"session": &r.Session, "nonce": &r.Nonce} {
		x, err := dagcbor.Decode(fs[k])
		if err != nil {
			return Request{}, fmt.Errorf("auth: request: %s: %w", k, err)
		}
		*dst, _ = x.(string)
	}
	x, err := dagcbor.Decode(fs["peer"])
	if err != nil {
		return Request{}, fmt.Errorf("auth: request: peer: %w", err)
	}
	r.Peer, _ = x.([]byte)
	if r.Signature == nil || r.Session == "" || r.Nonce == "" || len(r.Peer) != 33 {
		return Request{}, fmt.Errorf("auth: request: an answer of another shape")
	}
	return r, nil
}

// Reply signs a reply for the instance `handle` on a session: the six x-bsv-auth-* headers to write
// beside the reply's own.
func (m *Module) Reply(ctx context.Context, handle string, in ReplyIn) (map[string]string, error) {
	hs := make(map[string]any, len(in.Headers))
	for k, v := range in.Headers {
		hs[k] = v
	}
	body := in.Body
	if body == nil {
		body = []byte{}
	}
	ok, err := m.call(ctx, handle, m.wallet, "reply", map[string]any{
		"request_id": in.RequestID, "status": int64(in.Status), "headers": hs, "body": body,
		"peer": in.Peer, "peer_nonce": in.PeerNonce, "random": in.Random[:],
	})
	if err != nil {
		return nil, err
	}
	fs, err := dagcbor.Fields(ok)
	if err != nil {
		return nil, fmt.Errorf("auth: reply: the answer: %w", err)
	}
	h, err := dagcbor.Map(fs["headers"])
	if err != nil {
		return nil, fmt.Errorf("auth: reply: the headers: %w", err)
	}
	out := make(map[string]string, len(h))
	for k, v := range h {
		s, isText := v.(string)
		if !isText {
			return nil, fmt.Errorf("auth: reply: header %s is not text", k)
		}
		out[k] = s
	}
	return out, nil
}

// refusalOf: the `refused` of an answer, if it has one.
func refusalOf(fs map[string]dagcbor.Raw) (*Refusal, bool, error) {
	raw, ok := fs["refused"]
	if !ok {
		return nil, false, nil
	}
	r, err := dagcbor.Map(raw)
	if err != nil {
		return nil, true, fmt.Errorf("auth: a refusal: %w", err)
	}
	st, _ := r["status"].(int64)
	code, _ := r["code"].(string)
	reason, _ := r["reason"].(string)
	return &Refusal{Status: int(st), Code: code, Reason: reason}, true, nil
}

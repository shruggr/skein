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

// ReplyIn: what a signed reply is made from.
type ReplyIn struct {
	RequestID string                // the request's x-bsv-auth-request-id, as received
	Status    int                   // 100-599, as it will be written
	Headers   map[string]string     // every header that will be written (the module signs the x-bsv-* and authorization ones)
	Body      []byte                // the body as it will be written
	Peer      []byte                // the request's client key (33 bytes)
	PeerNonce string                // the client's initialNonce (its session's, as the kernel hands it)
	Random    [MessageNonceLen]byte // the reply's nonce (32 random bytes)
}

// MessageNonceLen: the bytes of a reply's nonce (ReplyIn.Random) — the clients' rule: @bsv/sdk 2.8.6
// refuses any other length (dist/esm/src/auth/AuthMessageValidation.js:312); go-sdk makes its own so
// (auth/peer.go:275 RandomBase64(32)).
const MessageNonceLen = 32

// Reply signs a reply for the instance `handle` to a client's request on its session: the six
// x-bsv-auth-* headers its answer is written with.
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

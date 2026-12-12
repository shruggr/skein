package auth

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"

	"github.com/shruggr/skein/gohost/dagcbor"
)

// Signer: the host's signer of the kernel's answers to brc104 requests — the kernel's named call
// `brc104.sign` (skein_peer.request; plan-ka-brc104 2.1, A-3). It finds the request's session (Find),
// draws the reply's message nonce, and signs through the same module, wallet and key as every BRC-104
// reply (Module.Reply). The client's initialNonce stays here: it never enters the kernel.
type Signer struct {
	M *Module
	S *Sessions
}

// Answer: the kernel's dag-cbor {session, peer, request_id, status, headers, body} — the request's
// yourNonce (OUR session nonce), its identity key, its request ID, and the answer as stated — signed on
// that session of the instance `handle`; → dag-cbor {version, identityKey: bytes(33), nonce,
// signature: bytes}. No live session, a module refusal or a wallet failure: an error naming it (the
// kernel states the answer without a signature: C-2 (a)).
func (s *Signer) Answer(ctx context.Context, handle string, v []byte) ([]byte, error) {
	m, err := dagcbor.Map(v)
	if err != nil {
		return nil, fmt.Errorf("brc104.sign: %w", err)
	}
	session, _ := m["session"].(string)
	peer, _ := m["peer"].([]byte)
	rid, _ := m["request_id"].(string)
	status, _ := m["status"].(int64)
	body, _ := m["body"].([]byte)
	hm, _ := m["headers"].(map[string]any)
	if session == "" || len(peer) != 33 || rid == "" {
		return nil, errors.New("brc104.sign: want {session, peer: bytes(33), request_id, status, headers, body}")
	}
	hs := make(map[string]string, len(hm))
	for k, x := range hm {
		t, ok := x.(string)
		if !ok {
			return nil, fmt.Errorf("brc104.sign: header %s is not text", k)
		}
		hs[k] = t
	}
	se, ok := s.S.Find(handle, session, peer)
	if !ok {
		return nil, errors.New("brc104.sign: no live session of this instance names this x-bsv-auth-your-nonce for this identity key")
	}
	var rnd [MessageNonceLen]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return nil, fmt.Errorf("brc104.sign: the reply's nonce: %w", err)
	}
	out, err := s.M.Reply(ctx, handle, ReplyIn{RequestID: rid, Status: int(status), Headers: hs, Body: body,
		Peer: se.Peer, PeerNonce: se.PeerNonce, Random: rnd})
	if err != nil {
		return nil, fmt.Errorf("brc104.sign: %w", err)
	}
	id, err := hex.DecodeString(out["x-bsv-auth-identity-key"])
	if err != nil {
		return nil, fmt.Errorf("brc104.sign: the identity key: %w", err)
	}
	sig, err := hex.DecodeString(out["x-bsv-auth-signature"])
	if err != nil {
		return nil, fmt.Errorf("brc104.sign: the signature: %w", err)
	}
	return dagcbor.Encode(map[string]any{"version": out["x-bsv-auth-version"], "identityKey": id,
		"nonce": out["x-bsv-auth-nonce"], "signature": sig})
}

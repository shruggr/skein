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
// `brc104.sign` (skein_peer.request; plan-ka-brc104 2.1, A-3), asked only while a handled thread's
// ending step is built. It draws the reply's message nonce and signs through the same module, wallet
// and key as every BRC-104 reply (Module.Reply). The session is the instance's fact: the kernel hands
// the client's initialNonce from it.
type Signer struct {
	M *Module
}

// Answer: the kernel's dag-cbor {peer, peer_nonce, request_id, status, headers, body} — the request's
// identity key, the client's initialNonce (its session's), its request ID, and the answer as stated —
// signed for the instance `handle`; → dag-cbor {version, identityKey: bytes(33), nonce, signature:
// bytes}. A module refusal or a wallet failure: an error naming it (the kernel states the answer
// without a signature).
func (s *Signer) Answer(ctx context.Context, handle string, v []byte) ([]byte, error) {
	m, err := dagcbor.Map(v)
	if err != nil {
		return nil, fmt.Errorf("brc104.sign: %w", err)
	}
	peer, _ := m["peer"].([]byte)
	peerNonce, _ := m["peer_nonce"].(string)
	rid, _ := m["request_id"].(string)
	status, _ := m["status"].(int64)
	body, _ := m["body"].([]byte)
	hm, _ := m["headers"].(map[string]any)
	if len(peer) != 33 || peerNonce == "" || rid == "" {
		return nil, errors.New("brc104.sign: want {peer: bytes(33), peer_nonce, request_id, status, headers, body}")
	}
	hs := make(map[string]string, len(hm))
	for k, x := range hm {
		t, ok := x.(string)
		if !ok {
			return nil, fmt.Errorf("brc104.sign: header %s is not text", k)
		}
		hs[k] = t
	}
	var rnd [MessageNonceLen]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return nil, fmt.Errorf("brc104.sign: the reply's nonce: %w", err)
	}
	out, err := s.M.Reply(ctx, handle, ReplyIn{RequestID: rid, Status: int(status), Headers: hs, Body: body,
		Peer: peer, PeerNonce: peerNonce, Random: rnd})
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

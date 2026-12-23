package host

// A REJECTION. The broadcaster is told by its network that a transaction is rejected. That is its word,
// which no one can check, so it is signed once, with the broadcaster's own service key
// (keys.Keys.ServiceWallet(BroadcastKeyID): the provider derivation, key ID `broadcast`), as the request
// every instance holding the transaction is handed: POST /chain/rejected/<txid hex>, dag-cbor {txid,
// reason}, addressed to anyone. The chain-status service (gohost/chain/status) keeps it and delivers it.
// Each instance decides whom it trusts to say so: its chain app's row names the role chain.status, which
// the host grants to the broadcaster's key when it makes the instance (hosting.go), and root to any
// other with /kernel/grant.

import (
	"context"
	"encoding/hex"
	"fmt"
	"net/http"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/wallet"

	chainstatus "github.com/shruggr/skein/gohost/chain/status"
	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/front"
	"github.com/shruggr/skein/gohost/signed"
)

const (
	// BroadcastKeyID: the key ID of the broadcaster's own service key (keys.ProviderKey).
	BroadcastKeyID = "broadcast"
	// RejectRole: the role the chain app's row /chain/rejected/ names, granted to the broadcaster's key
	// at every make.
	RejectRole = "chain.status"
)

// BroadcastKey: the broadcaster's own service key's identity (33 bytes, compressed).
func (h *Host) BroadcastKey(ctx context.Context) ([]byte, error) {
	w, err := h.ks.ServiceWallet(BroadcastKeyID)
	if err != nil {
		return nil, err
	}
	id, err := w.GetPublicKey(ctx, wallet.GetPublicKeyArgs{IdentityKey: true}, "")
	if err != nil {
		return nil, err
	}
	return id.PublicKey.Compressed(), nil
}

// bornGrants: the grants every instance the host makes is born with: RejectRole to the broadcaster's
// key; root, when given (hex), too.
func (h *Host) bornGrants(ctx context.Context, root string) (map[string][]string, error) {
	k, err := h.BroadcastKey(ctx)
	if err != nil {
		return nil, fmt.Errorf("host: the broadcaster's key: %w", err)
	}
	g := map[string][]string{RejectRole: {hex.EncodeToString(k)}}
	if root != "" {
		g["root"] = []string{root}
	}
	return g, nil
}

// Reject: the broadcaster's rejection of txid (its status word, reason), signed with the broadcaster's
// own key and given to the chain-status service. nil: it is kept, and goes to every instance holding
// the transaction.
func (h *Host) Reject(ctx context.Context, txid chainhash.Hash, reason string) error {
	w, err := h.ks.ServiceWallet(BroadcastKeyID)
	if err != nil {
		return err
	}
	body, err := dagcbor.Encode(map[string]any{"txid": txid.String(), "reason": reason})
	if err != nil {
		return err
	}
	rec := front.Record{Method: http.MethodPost, Path: chainstatus.RejectPath + txid.String(), Headers: map[string]string{"content-type": "application/cbor"}, Body: body}
	sig, err := signed.Signature(ctx, w, nil, rec.Payload())
	if err != nil {
		return fmt.Errorf("signing the rejection: %w", err)
	}
	b, err := dagcbor.Encode(map[string]any{"kind": "request", "payload": rec.Payload(), "signature": sig})
	if err != nil {
		return err
	}
	return h.cs.Reject(txid, b)
}

// Rejected: the reason of the latest rejection of txid the host was given (Reject); false: none.
func (h *Host) Rejected(txid chainhash.Hash) (string, bool, error) {
	b, err := h.cs.Rejection(txid)
	if err != nil || b == nil {
		return "", false, err
	}
	rec, err := dagcbor.Map(b)
	if err != nil {
		return "", false, fmt.Errorf("host: the rejection of %s: %w", txid, err)
	}
	pl, _ := rec["payload"].(map[string]any)
	raw, _ := pl["body"].([]byte)
	body, err := dagcbor.Map(raw)
	if err != nil {
		return "", false, fmt.Errorf("host: the rejection of %s: its body: %w", txid, err)
	}
	reason, _ := body["reason"].(string)
	return reason, true, nil
}

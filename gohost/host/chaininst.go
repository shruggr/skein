package host

// THE CHAIN INSTANCE (plan-chain-instance.md section 11). An ordinary instance whose handle is
// `chain` (store.ChainSource names the chain's own records as a source; the instance's own log is
// nobody's source). Its image (gohost/chainimage) installs the chain app and the signer app, and the
// chain app's INTAKE row POST /chain/reject (role chain.status, handler chain.reject): a rejection is
// a signed request to it from the broadcaster; the chain app makes it into ONE statement — the request
// POST /chain/rejected/<txid hex>, signed through the signer app with the instance's own key,
// addressed to anyone — and states it as `chain/rejected/<txid hex>`; the chain-status service
// (gohost/chain/status) hands that record as it is to every follower of the transaction, where the
// chain app's row /chain/rejected/ (role chain.status, granted to this instance's key at each make,
// hosting.go makeFrom) takes it.
//
// The stock host makes it at a home's first start the way it makes the host instance (hosting.go):
// from its embedded image, which carries the claim row and no root, so it is born UNCLAIMED and whoever
// claims it is root — the host instance's root and claim exactly. The one difference: the make grants
// chain.status to the broadcaster's own service key (keys.Keys.ServiceWallet(BroadcastKeyID): the
// provider derivation, key ID `broadcast`). Root grants the role to other keys with /kernel/grant. A
// later start runs it. Made by hand from the same image, it is the same instance; the
// role is then root's to grant. The host app's create refuses the handle `chain`: the host makes it.

import (
	"context"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/wallet"

	"github.com/shruggr/skein/gohost/chainimage"
	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/front"
	"github.com/shruggr/skein/gohost/signed"
	"github.com/shruggr/skein/gohost/store"
)

const (
	// ChainInstance: the handle the host makes the chain instance under (the same name as
	// store.ChainSource, the chain's records as a source). Every use of the instance names it by this.
	ChainInstance = store.ChainSource
	// BroadcastKeyID: the key ID of the broadcaster's own service key (keys.ProviderKey).
	BroadcastKeyID = "broadcast"
	// RejectPath: the chain instance's intake row (the chain app's chain.reject, its image's row).
	RejectPath = "/chain/reject"
	// RejectRole: the role its row names, granted to the broadcaster's key at its make; and the role
	// of the followers' row /chain/rejected/, granted to the chain instance's key at every make.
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

// startChainInstance: the chain instance made when it is not (unclaimed, chain.status granted to the
// broadcaster's key), else run.
func (h *Host) startChainInstance(ctx context.Context) error {
	made, err := h.m.Made(ChainInstance)
	if err != nil {
		return fmt.Errorf("host: the chain instance: %w", err)
	}
	if made {
		if err := h.run(ctx, ChainInstance); err != nil {
			return fmt.Errorf("host: not started: the chain instance: %w", err)
		}
		return nil
	}
	k, err := h.BroadcastKey(ctx)
	if err != nil {
		return fmt.Errorf("host: the broadcaster's key: %w", err)
	}
	if _, err := h.m.Make(ctx, ChainInstance, chainimage.Image(), map[string][]string{RejectRole: {hex.EncodeToString(k)}}); err != nil {
		return fmt.Errorf("host: booting the chain instance: %w", err)
	}
	h.log.Info("host: the chain instance booted", "handle", ChainInstance)
	return nil
}

// Reject: the broadcaster's rejection of txid (its status word, reason) to the chain instance: the
// request POST /chain/reject, dag-cbor {txid, reason}, signed with the broadcaster's own key and
// addressed to the chain instance, handed in as any signed request (the kernel checks the signature
// and the role). → the HTTP status and body of its answer: 200 the statement made and stated.
func (h *Host) Reject(ctx context.Context, txid chainhash.Hash, reason string) (int, []byte, error) {
	w, err := h.ks.ServiceWallet(BroadcastKeyID)
	if err != nil {
		return 0, nil, err
	}
	id, err := h.ks.Identity(ChainInstance)
	if err != nil {
		return 0, nil, fmt.Errorf("the chain instance's identity key: %w", err)
	}
	body, err := dagcbor.Encode(map[string]any{"txid": txid.String(), "reason": reason})
	if err != nil {
		return 0, nil, err
	}
	rec := front.Record{Method: http.MethodPost, Path: RejectPath, Headers: map[string]string{"content-type": "application/cbor"}, Body: body}
	if rec.Signature, err = signed.Signature(ctx, w, id, rec.Payload()); err != nil {
		return 0, nil, fmt.Errorf("signing the rejection: %w", err)
	}
	rw := httptest.NewRecorder()
	h.fr.ServeRecord(ctx, rw, ChainInstance, 0, rec)
	return rw.Code, rw.Body.Bytes(), nil
}

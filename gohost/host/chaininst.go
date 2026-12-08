package host

// THE CHAIN INSTANCE (plan-chain-module.md 5.4, Q-I). An ordinary instance, handle `feedback` (never
// `chain`: that is the reserved source name of the chain area, store.ChainSource), its app
// `feedback` (gohost/chainimage), its one row POST /reject (role feedback.status, check chain.reject):
// a rejection is a signed request to it, and its COMMIT records chain/tx/<txid> rejected — the chain
// module's part in the write that saves the entry, the request's record the statement it links.
//
// The stock host makes it at a home's first start the way it makes the host instance (hosting.go):
// from its embedded image, which carries the claim row and no root, so it is born UNCLAIMED and whoever
// claims it is root — the host instance's root and claim exactly. The one difference: the make grants
// feedback.status to the broadcaster's own service key (keys.Keys.ServiceWallet(BroadcastKeyID): the
// provider derivation, key ID `broadcast`). Root grants the role to other keys with /kernel/grant. A
// later start runs it (its Recover). Made by hand from the same image (skein create), it is the same
// instance; the role is then root's to grant.

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/wallet"

	"github.com/shruggr/skein/gohost/chainimage"
	"github.com/shruggr/skein/gohost/front"
	"github.com/shruggr/skein/gohost/signed"
)

const (
	// ChainInstance: the handle the host makes the chain instance under (not store.ChainSource: a
	// source named `chain` is the chain area). Every use of the instance names it by this.
	ChainInstance = "feedback"
	// BroadcastKeyID: the key ID of the broadcaster's own service key (keys.ProviderKey).
	BroadcastKeyID = "broadcast"
	// RejectPath: the chain instance's rejection row.
	RejectPath = "/reject"
	// RejectRole: the role its row names, granted to the broadcaster's key at the make.
	RejectRole = "feedback.status"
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

// startChainInstance: the chain instance made when it is not (unclaimed, feedback.status granted to
// the broadcaster's key), else run.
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
// request POST /reject {txid, reason}, signed with the broadcaster's own key, handed in as any signed
// request (the kernel checks the signature and the role). → the HTTP status and body of its answer:
// 200 recorded; 404 ERR_UNKNOWN not held; 409 ERR_PROVEN it or a descendant is proven.
func (h *Host) Reject(ctx context.Context, txid chainhash.Hash, reason string) (int, []byte, error) {
	w, err := h.ks.ServiceWallet(BroadcastKeyID)
	if err != nil {
		return 0, nil, err
	}
	iw, err := h.ks.Wallet(ChainInstance)
	if err != nil {
		return 0, nil, err
	}
	id, err := iw.GetPublicKey(ctx, wallet.GetPublicKeyArgs{IdentityKey: true}, "")
	if err != nil {
		return 0, nil, fmt.Errorf("the chain instance's identity key: %w", err)
	}
	body, err := json.Marshal(map[string]string{"txid": txid.String(), "reason": reason})
	if err != nil {
		return 0, nil, err
	}
	rec := front.Record{Method: http.MethodPost, Path: RejectPath, Headers: map[string]string{"content-type": "application/json"}, Body: body}
	if rec.Signature, err = signed.Signature(ctx, w, id.PublicKey.Compressed(), rec.Payload()); err != nil {
		return 0, nil, fmt.Errorf("signing the rejection: %w", err)
	}
	rw := httptest.NewRecorder()
	h.fr.ServeRecord(ctx, rw, ChainInstance, 0, rec)
	return rw.Code, rw.Body.Bytes(), nil
}

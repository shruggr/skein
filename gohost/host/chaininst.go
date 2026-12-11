package host

// THE CHAIN INSTANCE (plan-chain-instance.md section 11). An ordinary instance whose handle is
// `chain` (store.ChainSource names the chain's own records as a source; the instance's own log is
// nobody's source): the kernel honours its row POST /kernel/reject (handler kernel.reject, role
// chain.status, gohost/chainimage) only in the instance of that handle. A rejection is a signed request
// to it; its CHECK hands it to the chain's one host function (chain.check {reject}), whose half —
// chain/tx/<txid> rejected, the request's record the statement it links — rides the write of its
// admitting step.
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
	// ChainInstance: the handle the host makes the chain instance under, the one the kernel honours
	// kernel.reject in (the same name as store.ChainSource, the chain's records as a source). Every
	// use of the instance names it by this.
	ChainInstance = store.ChainSource
	// BroadcastKeyID: the key ID of the broadcaster's own service key (keys.ProviderKey).
	BroadcastKeyID = "broadcast"
	// RejectPath: the chain instance's rejection row (kernel.reject).
	RejectPath = "/kernel/reject"
	// RejectRole: the role its row names, granted to the broadcaster's key at the make.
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
// request POST /kernel/reject, dag-cbor {txid, reason}, signed with the broadcaster's own key, handed
// in as any signed request (the kernel checks the signature and the role). → the HTTP status and body of its answer:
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
	body, err := dagcbor.Encode(map[string]any{"txid": txid.String(), "reason": reason})
	if err != nil {
		return 0, nil, err
	}
	rec := front.Record{Method: http.MethodPost, Path: RejectPath, Headers: map[string]string{"content-type": "application/cbor"}, Body: body}
	if rec.Signature, err = signed.Signature(ctx, w, id.PublicKey.Compressed(), rec.Payload()); err != nil {
		return 0, nil, fmt.Errorf("signing the rejection: %w", err)
	}
	rw := httptest.NewRecorder()
	h.fr.ServeRecord(ctx, rw, ChainInstance, 0, rec)
	return rw.Code, rw.Body.Bytes(), nil
}

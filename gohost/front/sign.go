package front

import (
	"context"
	"crypto/rand"
	"errors"

	"github.com/bsv-blockchain/go-sdk/wallet"

	"github.com/shruggr/skein/gohost/dagcbor"
)

// Sign: rec as a `signed` request (SPEC 2: a host service handing a request in; ServeRecord's
// contract) from the identity key of w to the instance whose identity key is recipient (33 bytes,
// compressed): go-sdk's CreateSignature under [2, "metanet handles envelope"], key "send",
// counterparty anyone, over the dag-cbor of {sender, recipient, nonce, payload: rec.Payload()},
// nonce 32 fresh random bytes. The answer is rec with its Signature set — {scheme: "signed",
// sender, recipient, nonce, signature} — for ServeRecord. Nothing is checked here: the kernel's check
// verifies the signature and refuses a replay, and the row's role decides whether the sender may
// call it. (The onboard certifier signs its records the same way, skein-onboard server/certify.)
func Sign(ctx context.Context, w *wallet.CompletedProtoWallet, recipient []byte, rec Record) (Record, error) {
	if w == nil || len(recipient) != 33 {
		return rec, errors.New("front: Sign wants a wallet and the recipient's 33-byte identity key")
	}
	id, err := w.GetPublicKey(ctx, wallet.GetPublicKeyArgs{IdentityKey: true}, "")
	if err != nil {
		return rec, err
	}
	from := id.PublicKey.Compressed()
	nonce := make([]byte, 32)
	if _, err := rand.Read(nonce); err != nil {
		return rec, err
	}
	pre, err := dagcbor.Encode(map[string]any{"sender": from, "recipient": recipient, "nonce": nonce, "payload": rec.Payload()})
	if err != nil {
		return rec, err
	}
	sig, err := w.CreateSignature(ctx, wallet.CreateSignatureArgs{EncryptionArgs: wallet.EncryptionArgs{
		ProtocolID: wallet.Protocol{SecurityLevel: wallet.SecurityLevelEveryAppAndCounterparty, Protocol: "metanet handles envelope"},
		KeyID:      "send", Counterparty: wallet.Counterparty{Type: wallet.CounterpartyTypeAnyone}}, Data: pre}, "")
	if err != nil {
		return rec, err
	}
	if rec.Signature, err = dagcbor.Encode(map[string]any{"scheme": "signed", "sender": from, "recipient": recipient,
		"nonce": nonce, "signature": sig.Signature.Serialize()}); err != nil {
		return rec, err
	}
	return rec, nil
}

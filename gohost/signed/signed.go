// Package signed makes the `signature` of a `signed` request (SPEC 2: a host service handing a
// request in; front.ServeRecord's contract; kernel-zig door.zig signedPreimage): the sender signs,
// with go-sdk's CreateSignature under [2, "metanet handles envelope"], key "send", counterparty
// anyone, the dag-cbor of {sender, recipient?, nonce, payload} — recipient the instance's identity
// key (absent: a statement any instance it reaches verifies alike), nonce 32 fresh random bytes,
// payload exactly the record's {method, path, query, headers, body} (front.Record.Payload).
// Nothing is checked here: the kernel's check verifies the signature
// and refuses a replay; the row's role decides whether the sender may call it. (The onboard
// certifier signs its records the same way, skein-onboard server/certify.)
package signed

import (
	"context"
	"crypto/rand"
	"errors"

	"github.com/bsv-blockchain/go-sdk/wallet"

	"github.com/shruggr/skein/gohost/dagcbor"
)

// Signature: the record's `signature`, dag-cbor {scheme: "signed", sender, recipient?, nonce,
// signature}, from w's identity key to the instance whose identity key is recipient (33 bytes,
// compressed; nil: no recipient, the field left out of the preimage and the signature), over
// payload. w: any go-sdk wallet.
func Signature(ctx context.Context, w wallet.Interface, recipient []byte, payload map[string]any) (dagcbor.Raw, error) {
	if w == nil || (recipient != nil && len(recipient) != 33) {
		return nil, errors.New("signed: want a wallet and the recipient's 33-byte identity key (or none)")
	}
	id, err := w.GetPublicKey(ctx, wallet.GetPublicKeyArgs{IdentityKey: true}, "")
	if err != nil {
		return nil, err
	}
	from := id.PublicKey.Compressed()
	nonce := make([]byte, 32)
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	pm := map[string]any{"sender": from, "nonce": nonce, "payload": payload}
	if recipient != nil {
		pm["recipient"] = recipient
	}
	pre, err := dagcbor.Encode(pm)
	if err != nil {
		return nil, err
	}
	sig, err := w.CreateSignature(ctx, wallet.CreateSignatureArgs{EncryptionArgs: wallet.EncryptionArgs{
		ProtocolID: wallet.Protocol{SecurityLevel: wallet.SecurityLevelEveryAppAndCounterparty, Protocol: "metanet handles envelope"},
		KeyID:      "send", Counterparty: wallet.Counterparty{Type: wallet.CounterpartyTypeAnyone}}, Data: pre}, "")
	if err != nil {
		return nil, err
	}
	out := map[string]any{"scheme": "signed", "sender": from, "nonce": nonce, "signature": sig.Signature.Serialize()}
	if recipient != nil {
		out["recipient"] = recipient
	}
	return dagcbor.Encode(out)
}

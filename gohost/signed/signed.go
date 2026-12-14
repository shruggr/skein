// Package signed makes the signature part of a request for the kernel's default door, `kernel.signed`
// (SPEC 2: a host service handing a request in; front.ServeRecord's contract; kernel-zig/src/door.zig
// signedPart, signed): the sender signs, with go-sdk's CreateSignature under [2, "metanet handles
// envelope"], a fresh key ID (32 random bytes, base64) and the counterparty given — anyone, or a
// key (the instance's identity key: the instance's wallet derives the sender's key to verify) — the
// dag-cbor of the payload exactly as the record carries it, {method, path, query, headers, body}
// (front.Record.Payload). Nothing is checked here: the row's door verifies the signature and refuses
// a replay; the row's role decides whether the sender may call it.
package signed

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/wallet"

	"github.com/shruggr/skein/gohost/dagcbor"
)

// Protocol: the protocol the host's senders sign under.
var Protocol = wallet.Protocol{SecurityLevel: wallet.SecurityLevelEveryAppAndCounterparty, Protocol: "metanet handles envelope"}

// Signature: the record's signature part, dag-cbor {sender, protocol: [2, "metanet handles
// envelope"], keyID, counterparty, signature}, from w's identity key over payload's dag-cbor.
// counterparty: nil — "anyone" (any instance verifies it with public keys alone); else a 33-byte
// compressed key, the instance's identity key (only that instance verifies it). w: any go-sdk wallet.
func Signature(ctx context.Context, w wallet.Interface, counterparty []byte, payload map[string]any) (dagcbor.Raw, error) {
	if w == nil || (counterparty != nil && len(counterparty) != 33) {
		return nil, errors.New("signed: want a wallet and the counterparty's 33-byte key (or none: anyone)")
	}
	id, err := w.GetPublicKey(ctx, wallet.GetPublicKeyArgs{IdentityKey: true}, "")
	if err != nil {
		return nil, err
	}
	from := id.PublicKey.Compressed()
	random := make([]byte, 32)
	if _, err := rand.Read(random); err != nil {
		return nil, err
	}
	keyID := base64.StdEncoding.EncodeToString(random)
	data, err := dagcbor.Encode(payload)
	if err != nil {
		return nil, err
	}
	cp := wallet.Counterparty{Type: wallet.CounterpartyTypeAnyone}
	var cpField any = "anyone"
	if counterparty != nil {
		k, err := ec.PublicKeyFromBytes(counterparty)
		if err != nil {
			return nil, err
		}
		cp = wallet.Counterparty{Type: wallet.CounterpartyTypeOther, Counterparty: k}
		cpField = counterparty
	}
	sig, err := w.CreateSignature(ctx, wallet.CreateSignatureArgs{EncryptionArgs: wallet.EncryptionArgs{
		ProtocolID: Protocol, KeyID: keyID, Counterparty: cp}, Data: data}, "")
	if err != nil {
		return nil, err
	}
	return dagcbor.Encode(map[string]any{
		"sender": from, "protocol": []any{int64(Protocol.SecurityLevel), Protocol.Protocol}, "keyID": keyID,
		"counterparty": cpField, "signature": sig.Signature.Serialize(),
	})
}

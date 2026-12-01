// Package signed is the `signed` request scheme (src/client/raw.ts:20-64, SPEC.md section 2): a
// request record signed outside any session —
//
//	{kind: "request", payload: {method, path, query, headers, body},
//	 signature: {scheme: "signed", sender, recipient, nonce, signature}}
//
// signed BRC-169's way ([2, "metanet handles envelope"], key "send", counterparty anyone) over the
// dag-cbor of {sender, recipient, nonce, payload}; recipient the instance's identity key. The
// kernel checks it (kernel-zig door.zig `signed`); the nonce makes two like requests two.
package signed

import (
	"crypto/rand"
	"encoding/hex"
	"io"

	"github.com/shruggr/skein/host-go/cbor"
	"github.com/shruggr/skein/host-go/wallet"
)

// messageProtocol and messageKeyID: what a `signed` request is signed under.
var messageProtocol = wallet.Protocol{Level: 2, Name: "metanet handles envelope"}

const messageKeyID = "send"

// ClaimPath is the kernel's claim row's path (images/default etc/routes.json).
const ClaimPath = "/kernel/claim"

// Payload is raw.ts requestPayload: body []byte as it is; nil (JavaScript's undefined) empty; any
// other value dag-cbor encoded, with content-type application/cbor (a header of the same name in
// headers wins, as the object spread lets it).
func Payload(method, path string, body any, query string, headers map[string]string) map[string]any {
	var b []byte
	isCbor := false
	switch v := body.(type) {
	case nil:
		b = []byte{}
	case []byte:
		b = v
		if b == nil {
			b = []byte{}
		}
	default:
		enc, err := cbor.Encode(v)
		if err != nil {
			panic(err)
		}
		b, isCbor = enc, true
	}
	h := map[string]any{}
	if isCbor {
		h["content-type"] = "application/cbor"
	}
	for k, v := range headers {
		h[k] = v
	}
	return map[string]any{"method": method, "path": path, "query": query, "headers": h, "body": b}
}

// Preimage is raw.ts signedPreimage: dag-cbor {sender, recipient, nonce, payload}.
func Preimage(sender, recipient, nonce []byte, payload map[string]any) []byte {
	b, err := cbor.Encode(map[string]any{"sender": sender, "recipient": recipient, "nonce": nonce, "payload": payload})
	if err != nil {
		panic(err)
	}
	return b
}

// Request is raw.ts signRequest: the record signed by w (its identity key the sender) to the
// instance recipient (33 bytes). nonce nil: 16 bytes from rand (nil: crypto/rand). The payload is
// round-tripped through dag-cbor first, as raw.ts:49 does.
func Request(w *wallet.Wallet, recipient []byte, payload map[string]any, nonce []byte, rnd io.Reader) (map[string]any, error) {
	sender, err := hex.DecodeString(w.IdentityKey())
	if err != nil {
		return nil, err
	}
	if nonce == nil {
		if rnd == nil {
			rnd = rand.Reader
		}
		nonce = make([]byte, 16)
		if _, err := io.ReadFull(rnd, nonce); err != nil {
			return nil, err
		}
	}
	enc, err := cbor.Encode(payload)
	if err != nil {
		return nil, err
	}
	dec, err := cbor.Decode(enc)
	if err != nil {
		return nil, err
	}
	p, _ := dec.(map[string]any)
	sig, err := w.CreateSignature(messageProtocol, messageKeyID, "anyone", Preimage(sender, recipient, nonce, p))
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"kind":    "request",
		"payload": p,
		"signature": map[string]any{
			"scheme": "signed", "sender": sender, "recipient": recipient, "nonce": nonce, "signature": sig,
		},
	}, nil
}

// Claim is raw.ts signClaim: POST /kernel/claim, body dag-cbor {handle?, domain?} ("" leaves a field
// out), signed by w to recipient.
func Claim(w *wallet.Wallet, recipient []byte, handle, domain string, rnd io.Reader) (map[string]any, error) {
	body := map[string]any{}
	if handle != "" {
		body["handle"] = handle
	}
	if domain != "" {
		body["domain"] = domain
	}
	return Request(w, recipient, Payload("POST", ClaimPath, body, "", nil), nil, rnd)
}

package keys

import (
	"crypto/rand"
	"encoding/base64"
	"errors"
	"io"
	"regexp"

	"github.com/shruggr/skein/host-go/wallet"
)

// serverHmac is createNonce's protocol, [2, "server hmac"].
var serverHmac = wallet.Protocol{Level: 2, Name: "server hmac"}

// CreateNonce is @bsv/sdk 2.8.6 createNonce (auth/utils/createNonce.js:14-20) exactly: 16 bytes
// from rand (nil: crypto/rand); their HMAC by the wallet under [2, "server hmac"], counterparty
// self, key ID = the 16 bytes decoded as TextDecoder decodes them (WHATWG UTF-8, U+FFFD for an
// ill-formed sequence — what the kernel verifies with); base64(bytes ‖ hmac). go-sdk's
// auth/utils.CreateNonce keys the HMAC with the raw bytes as a Go string and makes other bytes.
func CreateNonce(w *wallet.Wallet, rnd io.Reader) (string, error) {
	if rnd == nil {
		rnd = rand.Reader
	}
	first := make([]byte, 16)
	if _, err := io.ReadFull(rnd, first); err != nil {
		return "", err
	}
	mac, err := w.CreateHmac(serverHmac, wallet.DecodeLossy(first), "self", first)
	if err != nil {
		return "", err
	}
	if len(mac) != 32 {
		return "", errors.New("Wallet returned an invalid 32-byte nonce HMAC.")
	}
	return base64.StdEncoding.EncodeToString(append(first, mac...)), nil
}

var canonicalBase64 = regexp.MustCompile(`^(?:[A-Za-z0-9+/]{4})*(?:[A-Za-z0-9+/]{2}==|[A-Za-z0-9+/]{3}=)?$`)

// VerifyNonce is @bsv/sdk verifyNonce: false for anything that is not the canonical base64 of 48
// bytes; otherwise the wallet's verifyHmac of the first 16 under the same key ID — which, as
// ProtoWallet.verifyHmac does, fails with "HMAC is not valid" when the HMAC does not match (the
// TypeScript function throws there; here the error is returned).
func VerifyNonce(w *wallet.Wallet, nonce string) (bool, error) {
	if !canonicalBase64.MatchString(nonce) {
		return false, nil
	}
	b, err := base64.StdEncoding.DecodeString(nonce)
	if err != nil || len(b) != 48 || base64.StdEncoding.EncodeToString(b) != nonce {
		return false, nil
	}
	return w.VerifyHmac(serverHmac, wallet.DecodeLossy(b[:16]), "self", b[:16], b[16:])
}

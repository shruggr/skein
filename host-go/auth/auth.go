// Package auth is BRC-103/104 at the host (src/host/brc104.ts, byte for byte): the instance holds no session
// table. The host answers the ONE handshake for an instance (POST /.well-known/auth at its origin) with the
// stock @bsv/sdk self-checking nonce under the instance's key (keys.CreateNonce), the initial response
// signed as the instance; it keeps the client's handshake nonce in memory only (per instance, 1024
// sessions, the oldest evicted), and signs each reply on that session. A signed request on a session the
// host no longer holds is answered 401 before the kernel is asked (a plain 401: the stock AuthFetch takes it
// as a stale session and shakes hands again). Nothing of a session is logged. The kernel checks every signed
// request itself (the server nonce as the instance's, the signature); the host verifies nothing.
//
// Not go-sdk's authpayload (its header rules differ: prefix `x-bsv` without the dash, no trim of
// content-type, multi-values refused) and not go-bsv-middleware (it signs on the client's most recent
// session and answers another 401).
package auth

import (
	"encoding/hex"
	"regexp"
	"strings"

	"github.com/shruggr/skein/host-go/internal/js"
	"github.com/shruggr/skein/host-go/wallet"
)

// The BRC-104 constants (brc104.ts:20-25).
const (
	Protocol      = "auth message signature"
	Version       = "0.1"
	HandshakePath = "/.well-known/auth"
	MaxSessions   = 1024
)

var authProtocol = wallet.Protocol{Level: 2, Name: Protocol}

var keyRe = regexp.MustCompile(`^0[23][0-9a-f]{64}$`)
var hexRe = regexp.MustCompile(`^(?:[0-9a-fA-F]{2})+$`)

// Headers are a signed request's x-bsv-auth-* headers, gathered (log.zig's brc104 signature).
type Headers struct{ Version, IdentityKey, Nonce, YourNonce, RequestID, Signature string }

// IsSigned: whether a request carries BRC-104 headers (a name starting x-bsv-auth-, any case).
func IsSigned(h map[string]string) bool {
	for k := range h {
		if strings.HasPrefix(strings.ToLower(k), "x-bsv-auth-") {
			return true
		}
	}
	return false
}

// Parse gathers the x-bsv-auth-* headers (lower-case names, as HeaderMap gives them), or names the
// problem in Node's words (brc104.ts:104-112).
func Parse(h map[string]string) (Headers, string) {
	get := func(k string) string { return h["x-bsv-auth-"+k] }
	a := Headers{Version: get("version"), IdentityKey: get("identity-key"), Nonce: get("nonce"), YourNonce: get("your-nonce"), RequestID: get("request-id"), Signature: get("signature")}
	if a.Version == "" || a.IdentityKey == "" || a.Nonce == "" || a.YourNonce == "" || a.RequestID == "" || a.Signature == "" {
		return Headers{}, "a BRC-104 request names x-bsv-auth-version, -identity-key, -nonce, -your-nonce, -request-id and -signature"
	}
	if !keyRe.MatchString(strings.ToLower(a.IdentityKey)) {
		return Headers{}, "x-bsv-auth-identity-key: not an identity key (33 bytes, hex)"
	}
	if !hexRe.MatchString(a.Signature) {
		return Headers{}, "x-bsv-auth-signature: not hex"
	}
	if len(js.Base64(a.RequestID)) != 32 {
		return Headers{}, "x-bsv-auth-request-id: not 32 bytes (base64)"
	}
	a.IdentityKey = strings.ToLower(a.IdentityKey)
	return a, ""
}

// Signature is the request record's `signature` for a BRC-104 request (brc104.ts:115-120).
func Signature(a Headers) map[string]any {
	id, _ := hex.DecodeString(a.IdentityKey)
	sig, _ := hex.DecodeString(a.Signature)
	return map[string]any{
		"scheme": "brc104", "version": a.Version, "identityKey": id,
		"nonce": a.Nonce, "yourNonce": a.YourNonce, "requestId": a.RequestID, "signature": sig,
	}
}

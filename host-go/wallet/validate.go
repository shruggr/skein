package wallet

// The argument checks @bsv/sdk 2.8.6 runs before a call reaches the wallet (validationHelpers.js,
// WalletArgumentValidation.js), over the arguments as the wire processor builds them: the same
// checks in the same order, so the first refusal — WERR_INVALID_PARAMETER's text — is the same.
// Checks that cannot fail on arguments read off the wire (a record's shape, an array's density)
// are left out; each function says which it is.

import (
	"encoding/hex"
	"math/big"
	"regexp"
	"strconv"
	"strings"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

const maxUint32 = 0xffffffff

func ok(e *Error) error {
	if e == nil {
		return nil
	}
	return e
}

// validateStringLength(s, name, min, max) — byte lengths of the UTF-8; min/max < 0: none.
func vStringLength(s, name string, min, max int) *Error {
	n := len(s)
	if min >= 0 && n < min {
		return werrInvalid(name, "at least "+strconv.Itoa(min)+" length.")
	}
	if max >= 0 && n > max {
		return werrInvalid(name, "no more than "+strconv.Itoa(max)+" length.")
	}
	return nil
}

func vOptStringLength(s *string, name string, min, max int) *Error {
	if s == nil {
		return nil
	}
	return vStringLength(*s, name, min, max)
}

// validateIdentifier: trimmed, lowercased, then its byte length.
func vIdentifier(s, name string, min, max int) *Error {
	return vStringLength(jsLower(jsTrim(s)), name, min, max)
}

// validateInteger(v, name, defaultValue, min, max) over a value read off the wire (always a safe
// integer). v nil: undefined.
func vInteger(v *int64, name string, hasDefault bool, min, max *int64) *Error {
	if v == nil {
		if hasDefault {
			return nil
		}
		return werrInvalid(name, "a valid integer")
	}
	if min != nil && *v < *min {
		return werrInvalid(name, "at least "+strconv.FormatInt(*min, 10)+" length.")
	}
	if max != nil && *v > *max {
		return werrInvalid(name, "no more than "+strconv.FormatInt(*max, 10)+" length.")
	}
	return nil
}

func i64(v int64) *int64 { return &v }

var (
	normalizedHexRe = regexp.MustCompile(`^[0-9a-f]+$`)
	hexRe           = regexp.MustCompile(`^[0-9A-Fa-f]+$`)
)

// validateHexString: trimmed; even length; hex; char-length bounds (< 0: none). Returns the
// lowercased string.
func vHex(s, name string, min, max int) (string, *Error) {
	s = jsTrim(s)
	if n := utf16Len(s); n%2 == 1 {
		return "", werrInvalid(name, "even length, not "+strconv.Itoa(n)+".")
	}
	norm := normalizedHexRe.MatchString(s)
	if !norm && !hexRe.MatchString(s) {
		return "", werrInvalid(name, "hexadecimal string.")
	}
	if min >= 0 && len(s) < min {
		return "", werrInvalid(name, "at least "+strconv.Itoa(min)+" length.")
	}
	if max >= 0 && len(s) > max {
		return "", werrInvalid(name, "no more than "+strconv.Itoa(max)+" length.")
	}
	return strings.ToLower(s), nil
}

func vOptHex(s *string, name string) *Error {
	if s == nil {
		return nil
	}
	_, e := vHex(*s, name, -1, -1)
	return e
}

// validateBase64String: trimmed, non-empty, the alphabet, padding only at the end, the decoded
// length's bounds (< 0: none).
func vBase64(s, name string, min, max int) *Error {
	bad := func() *Error { return werrInvalid(name, "valid base64 string") }
	s = jsTrim(s)
	if s == "" {
		return bad()
	}
	// countBase64Padding walks UTF-16 positions (codePointAt): one position per unit
	units := []rune{}
	for _, r := range s {
		if r > 0xFFFF {
			units = append(units, r, 0) // a surrogate pair is two positions, neither in the alphabet
		} else {
			units = append(units, r)
		}
	}
	L := len(units)
	pad := 0
	for i, c := range units {
		letter := c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z'
		digit := c >= '0' && c <= '9'
		if letter || digit || c == '+' || c == '/' {
			continue
		}
		if c != '=' || i < L-2 {
			return bad()
		}
		pad++
	}
	if pad > 2 {
		return bad()
	}
	if pad > 0 && L%4 != 0 {
		return bad()
	}
	if mod := L % 4; mod != 0 && mod != 4-pad {
		return bad()
	}
	bytes := (L - pad) * 3 / 4
	if min >= 0 && bytes < min {
		return werrInvalid(name, "at least "+strconv.Itoa(min)+" bytes")
	}
	if max >= 0 && bytes > max {
		return werrInvalid(name, "no more than "+strconv.Itoa(max)+" bytes")
	}
	return nil
}

func vOptBase64(s *string, name string, min, max int) *Error {
	if s == nil {
		return nil
	}
	return vBase64(*s, name, min, max)
}

var compressedRe = regexp.MustCompile(`(?i)^0[23][0-9a-f]{64}$`)

var fieldPrime, _ = new(big.Int).SetString("fffffffffffffffffffffffffffffffffffffffffffffffffffffffefffffc2f", 16)

// isValidCompressedPublicKey (Secp256k1Validation.js): the form, x < p, and x on the curve.
func isValidCompressedPublicKey(v string) bool {
	if !compressedRe.MatchString(v) {
		return false
	}
	x, _ := new(big.Int).SetString(v[2:], 16)
	if x.Cmp(fieldPrime) >= 0 {
		return false
	}
	sq := new(big.Int).Exp(x, big.NewInt(3), fieldPrime)
	sq.Add(sq, big.NewInt(7)).Mod(sq, fieldPrime)
	e := new(big.Int).Add(fieldPrime, big.NewInt(1))
	e.Rsh(e, 2)
	y := new(big.Int).Exp(sq, e, fieldPrime)
	y.Mul(y, y).Mod(y, fieldPrime)
	return y.Cmp(sq) == 0
}

// isCanonicalDERSignature (Secp256k1Validation.js).
func isCanonicalDERSignature(b []byte) bool {
	if len(b) < 8 || len(b) > 72 || b[0] != 0x30 || int(b[1]) != len(b)-2 {
		return false
	}
	off := 2
	n := ec.S256().N
	for i := 0; i < 2; i++ {
		if off >= len(b) || b[off] != 0x02 {
			return false
		}
		off++
		if off >= len(b) {
			return false
		}
		l := int(b[off])
		off++
		if l < 1 || l > 33 || off+l > len(b) {
			return false
		}
		first := b[off]
		if first&0x80 != 0 || l > 1 && first == 0 && b[off+1]&0x80 == 0 {
			return false
		}
		s := new(big.Int).SetBytes(b[off : off+l])
		if s.Sign() == 0 || s.Cmp(n) >= 0 {
			return false
		}
		off += l
	}
	return off == len(b)
}

func vPublicKey(v, name string) *Error {
	enc, e := vHex(v, name, 66, 66)
	if e != nil {
		return e
	}
	if !isValidCompressedPublicKey(enc) {
		return werrInvalid(name, "a valid compressed secp256k1 public key")
	}
	return nil
}

func vCounterparty(v, name string) *Error {
	if v == "self" || v == "anyone" {
		return nil
	}
	return vPublicKey(v, name)
}

func vProtocol(p Protocol) *Error {
	lv := int64(p.Level)
	if e := vInteger(&lv, "protocolID[0]", false, i64(0), i64(2)); e != nil {
		return e
	}
	return vStringLength(p.Name, "protocolID[1]", 5, 400)
}

// validatePrivilege(value, includeSeekPermission): the booleans cannot fail off the wire.
func vPrivilege(privileged *bool, reason *string) *Error {
	if e := vOptStringLength(reason, "privilegedReason", 5, 50); e != nil {
		return e
	}
	if privileged != nil && *privileged && reason == nil {
		return werrInvalid("privilegedReason", "a value when 'privileged' is true")
	}
	return nil
}

func vSignatureHex(s, name string) *Error {
	enc, e := vHex(s, name, -1, -1)
	if e != nil {
		return e
	}
	b, _ := hex.DecodeString(enc)
	if !isCanonicalDERSignature(b) {
		return werrInvalid(name, "a canonical DER-encoded ECDSA signature")
	}
	return nil
}

// --- the key-related calls (validateGetPublicKeyArgs … validateVerifySignatureArgs) ----------------

// validateEncryptionArgs: protocol, keyID 1-800, counterparty, privilege.
func vEncryption(a *kargs) *Error {
	if !a.hasProtocol {
		return werrInvalid("protocolID", "a [securityLevel, protocolName] tuple")
	}
	if e := vProtocol(a.protocol); e != nil {
		return e
	}
	if !a.hasKeyID {
		return werrInvalid("keyID", "a string")
	}
	if e := vStringLength(a.keyID, "keyID", 1, 800); e != nil {
		return e
	}
	if a.counterparty != nil {
		if e := vCounterparty(*a.counterparty, "counterparty"); e != nil {
			return e
		}
	}
	return vPrivilege(a.privileged, a.privilegedReason)
}

func validateGetPublicKey(a *kargs) error {
	if a.identityKey {
		if a.hasProtocol {
			if e := vProtocol(a.protocol); e != nil {
				return e
			}
		}
		if a.hasKeyID {
			if e := vStringLength(a.keyID, "keyID", 1, 800); e != nil {
				return e
			}
		}
		if a.counterparty != nil {
			if e := vCounterparty(*a.counterparty, "counterparty"); e != nil {
				return e
			}
		}
		return ok(vPrivilege(a.privileged, a.privilegedReason))
	}
	return ok(vEncryption(a))
}

// encrypt, decrypt, createHmac: the encryption arguments, then the bytes (always bytes off the wire).
func validateEncryptionData(a *kargs, _ string, _ []byte) error { return ok(vEncryption(a)) }

func validateVerifyHmac(a *kargs) error {
	if e := vEncryption(a); e != nil {
		return e
	}
	if len(a.hmac) != 32 {
		return werrInvalid("hmac", "exactly 32 bytes")
	}
	return nil
}

// validateExclusiveDataAndHash
func vDataOrHash(a *kargs, hashField string) *Error {
	if a.hasData == a.hasHash {
		return werrInvalid("data, "+hashField, "exactly one value")
	}
	if a.hasHash && len(a.hash) != 32 {
		return werrInvalid(hashField, "exactly 32 bytes")
	}
	return nil
}

func validateSignatureArgs(a *kargs, hashField string) error {
	if e := vEncryption(a); e != nil {
		return e
	}
	return ok(vDataOrHash(a, hashField))
}

func validateVerifySignature(a *kargs) error {
	if e := vEncryption(a); e != nil {
		return e
	}
	if e := vDataOrHash(a, "hashToDirectlyVerify"); e != nil {
		return e
	}
	if len(a.signature) > 72 {
		return werrInvalid("signature", "at most 72 bytes")
	}
	if !isCanonicalDERSignature(a.signature) {
		return werrInvalid("signature", "a canonical DER-encoded ECDSA signature")
	}
	return nil
}

func validateRevealCounterparty(a *kargs) error {
	cp := ""
	if a.counterparty != nil {
		cp = *a.counterparty
	}
	if e := vPublicKey(cp, "counterparty"); e != nil {
		return e
	}
	if e := vPublicKey(a.verifier, "verifier"); e != nil {
		return e
	}
	return ok(vPrivilege(a.privileged, a.privilegedReason))
}

func validateRevealSpecific(a *kargs) error {
	if a.counterparty == nil {
		return werrInvalid("counterparty", "a hexadecimal string")
	}
	if e := vCounterparty(*a.counterparty, "counterparty"); e != nil {
		return e
	}
	if e := vPublicKey(a.verifier, "verifier"); e != nil {
		return e
	}
	if e := vProtocol(a.protocol); e != nil {
		return e
	}
	if e := vStringLength(a.keyID, "keyID", 1, 800); e != nil {
		return e
	}
	return ok(vPrivilege(a.privileged, a.privilegedReason))
}

// validateOriginator (validationHelpers.js): a DNS hostname with an optional port.
var originatorPartRe = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]*[a-z0-9])?$`)
var portRe = regexp.MustCompile(`^\d{1,5}$`)

func vOriginator(s string) *Error {
	s = jsLower(jsTrim(s))
	if e := vStringLength(s, "originator", 1, 250); e != nil {
		return e
	}
	bad := werrInvalid("originator", "a canonical DNS hostname with an optional port")
	host := s
	if sep := strings.LastIndex(s, ":"); sep != -1 {
		if strings.Index(s, ":") != sep {
			return bad
		}
		port := s[sep+1:]
		if !portRe.MatchString(port) {
			return bad
		}
		if n, _ := strconv.Atoi(port); n > 65535 {
			return bad
		}
		host = s[:sep]
	}
	if e := vStringLength(host, "originator hostname", 1, 250); e != nil {
		return e
	}
	for _, part := range strings.Split(host, ".") {
		if e := vStringLength(part, "originator part", 1, 63); e != nil {
			return e
		}
		if !originatorPartRe.MatchString(part) {
			return bad
		}
	}
	return nil
}

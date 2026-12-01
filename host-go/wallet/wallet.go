// Package wallet is the Go host's wallet over one private key: the Node host's keyWallet
// (src/wallet.ts:46-54, a Proxy over @bsv/sdk 2.8.6's ProtoWallet whose other calls reject) and,
// in one-key mode, signer.ts's OneKeyWallet (:83-104, the peer-key lookup by handle). It answers
// the kernel's `wallet` import the way the Node host does — WalletWireProcessor.transmitToWallet
// byte for byte (wire.go), error frames included — and it signs for the host (CreateSignature,
// PublicKey, CreateHmac for the server nonce).
//
// The arithmetic is go-sdk's (primitives/ec: BRC-42 children, shared secrets, RFC 6979 low-S
// signatures); everything that decides an answer's bytes or its error text is written here after
// the TypeScript: the key deriver's invoice-number rules (KeyDeriver.js), the symmetric key's
// minimal-byte HMAC key, the argument checks (validate.go), the wire's parsing (wire.go). The only
// randomness drawn is from Options.Rand: the 32-byte IV of each encryption and the Schnorr nonce
// of a counterparty linkage proof, in the order @bsv/sdk draws them.
package wallet

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"io"
	"math/big"
	"regexp"
	"strconv"
	"strings"
	"time"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

// Protocol is a BRC-43 protocol ID: [security level, protocol name].
type Protocol struct {
	Level int
	Name  string
}

// Options configures a Wallet.
type Options struct {
	// PeerLookup, when set, is the one-key host's peer key (signer.ts OneKeyWallet): the answer to
	// getPublicKey([2, "skein instance"], "libp2p:<any handle>", self).
	PeerLookup *ec.PublicKey
	// Rand is where the wallet's randomness comes from (encryption IVs, linkage-proof nonces).
	// nil: crypto/rand.
	Rand io.Reader
}

// Wallet is a ProtoWallet over one key, as the Node host holds one per instance.
type Wallet struct {
	key      *ec.PrivateKey
	identity string
	peer     *ec.PublicKey
	rand     io.Reader
	now      func() time.Time // revealCounterpartyKeyLinkage's revelationTime (tests pin it)
}

// New is the wallet over k.
func New(k *ec.PrivateKey, o Options) *Wallet {
	r := o.Rand
	if r == nil {
		r = rand.Reader
	}
	return &Wallet{key: k, identity: pubHex(k.PubKey()), peer: o.PeerLookup, rand: r, now: time.Now}
}

// pubHex is PublicKey.toString(): compressed, hex; "00" for the point at infinity.
func pubHex(p *ec.PublicKey) string {
	if p.X == nil || p.X.Sign() == 0 && p.Y.Sign() == 0 {
		return "00"
	}
	return hex.EncodeToString(p.Compressed())
}

// IdentityKey is the wallet's identity key, compressed, hex.
func (w *Wallet) IdentityKey() string { return w.identity }

// counterparty of the Go calls: "" is JavaScript's undefined (the call's default applies).
func optCP(cp string) *string {
	if cp == "" {
		return nil
	}
	return &cp
}

// CreateSignature is ProtoWallet.createSignature({protocolID, keyID, counterparty, data}): the DER
// of an RFC 6979, low-S signature over SHA-256(data) by the derived key; counterparty "" = anyone.
func (w *Wallet) CreateSignature(protocol Protocol, keyID string, counterparty string, data []byte) ([]byte, error) {
	a := &kargs{hasProtocol: true, protocol: protocol, hasKeyID: true, keyID: keyID, counterparty: optCP(counterparty), data: data, hasData: true}
	sig, err := w.createSignature(a)
	if err != nil {
		return nil, err
	}
	return sig, nil
}

// PublicKey is ProtoWallet.getPublicKey({protocolID, keyID, counterparty, forSelf}) (with the
// one-key peer lookup when set): the derived public key, compressed, hex; counterparty "" = self.
func (w *Wallet) PublicKey(protocol Protocol, keyID, counterparty string, forSelf bool) (string, error) {
	a := &kargs{hasProtocol: true, protocol: protocol, hasKeyID: true, keyID: keyID, counterparty: optCP(counterparty)}
	if forSelf {
		t := true
		a.forSelf = &t
	}
	return w.getPublicKey(a)
}

// CreateHmac is ProtoWallet.createHmac({protocolID, keyID, counterparty, data}); counterparty "" =
// self. (Used by keys.CreateNonce, as @bsv/sdk createNonce calls the wallet.)
func (w *Wallet) CreateHmac(protocol Protocol, keyID, counterparty string, data []byte) ([]byte, error) {
	return w.createHmac(&kargs{hasProtocol: true, protocol: protocol, hasKeyID: true, keyID: keyID, counterparty: optCP(counterparty), data: data, hasData: true})
}

// VerifyHmac is ProtoWallet.verifyHmac: true, or the error ProtoWallet throws ("HMAC is not valid"
// when it does not match).
func (w *Wallet) VerifyHmac(protocol Protocol, keyID, counterparty string, data, mac []byte) (bool, error) {
	if err := w.verifyHmac(&kargs{hasProtocol: true, protocol: protocol, hasKeyID: true, keyID: keyID, counterparty: optCP(counterparty), data: data, hasData: true, hmac: mac}); err != nil {
		return false, err
	}
	return true, nil
}

// kargs: a call's arguments as the wire processor builds the JavaScript object (absent fields are
// undefined).
type kargs struct {
	identityKey      bool
	hasProtocol      bool
	protocol         Protocol
	hasKeyID         bool
	keyID            string
	counterparty     *string
	forSelf          *bool
	privileged       *bool
	privilegedReason *string
	seekPermission   *bool

	data, hash         []byte
	hasData, hasHash   bool
	plaintext          []byte
	ciphertext         []byte
	hmac               []byte
	signature          []byte
	verifier           string
	counterpartyNeeded bool // reveal: counterparty is required
}

// --- ProtoWallet (ProtoWallet.js), the calls keyWallet lets through -----------------------------

func (w *Wallet) getPublicKey(a *kargs) (string, error) {
	if w.peer != nil && peerLookup(a) {
		// OneKeyWallet: answered before the ProtoWallet's own checks run (signer.ts:100-103)
		return hex.EncodeToString(w.peer.Compressed()), nil
	}
	if err := validateGetPublicKey(a); err != nil {
		return "", err
	}
	if a.identityKey {
		return w.identity, nil
	}
	if !a.hasProtocol || !a.hasKeyID || a.keyID == "" {
		return "", jsError("protocolID and keyID are required if identityKey is false or undefined.")
	}
	cp := "self"
	if a.counterparty != nil {
		cp = *a.counterparty
	}
	pub, err := w.derivePublicKey(a.protocol, a.keyID, cp, a.forSelf != nil && *a.forSelf)
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(pub.Compressed()), nil
}

// peerLookup (signer.ts:83-87): getPublicKey of [2, "skein instance"], `libp2p:<handle>`, self.
func peerLookup(a *kargs) bool {
	if a.identityKey || !a.hasProtocol || !a.hasKeyID || !strings.HasPrefix(a.keyID, "libp2p:") {
		return false
	}
	return a.protocol.Level == 2 && jsTrim(jsLower(a.protocol.Name)) == "skein instance" && (a.counterparty == nil || *a.counterparty == "self")
}

func (w *Wallet) symmetric(a *kargs) ([]byte, error) {
	cp := "self"
	if a.counterparty != nil {
		cp = *a.counterparty
	}
	return w.deriveSymmetricKey(a.protocol, a.keyID, cp)
}

func (w *Wallet) encrypt(a *kargs) ([]byte, error) {
	if err := validateEncryptionData(a, "plaintext", a.plaintext); err != nil {
		return nil, err
	}
	key, err := w.symmetric(a)
	if err != nil {
		return nil, err
	}
	return w.seal(key, a.plaintext)
}

func (w *Wallet) decrypt(a *kargs) ([]byte, error) {
	if err := validateEncryptionData(a, "ciphertext", a.ciphertext); err != nil {
		return nil, err
	}
	key, err := w.symmetric(a)
	if err != nil {
		return nil, err
	}
	return open(key, a.ciphertext)
}

func (w *Wallet) createHmac(a *kargs) ([]byte, error) {
	if err := validateEncryptionData(a, "data", a.data); err != nil {
		return nil, err
	}
	key, err := w.symmetric(a)
	if err != nil {
		return nil, err
	}
	return hmacSHA256(minimal(key), a.data), nil
}

func (w *Wallet) verifyHmac(a *kargs) error {
	if err := validateVerifyHmac(a); err != nil {
		return err
	}
	key, err := w.symmetric(a)
	if err != nil {
		return err
	}
	if subtle.ConstantTimeCompare(hmacSHA256(minimal(key), a.data), a.hmac) != 1 {
		return jsError("HMAC is not valid") // e.code = 'ERR_INVALID_HMAC': not numeric
	}
	return nil
}

func (w *Wallet) createSignature(a *kargs) ([]byte, error) {
	if err := validateSignatureArgs(a, "hashToDirectlySign"); err != nil {
		return nil, err
	}
	digest := a.hash
	if !a.hasHash {
		h := sha256.Sum256(a.data)
		digest = h[:]
	}
	cp := "anyone"
	if a.counterparty != nil {
		cp = *a.counterparty
	}
	key, err := w.derivePrivateKey(a.protocol, a.keyID, cp)
	if err != nil {
		return nil, err
	}
	sig, err := key.Sign(digest)
	if err != nil {
		return nil, jsError(err.Error())
	}
	return sig.Serialize(), nil
}

func (w *Wallet) verifySignature(a *kargs) error {
	if err := validateVerifySignature(a); err != nil {
		return err
	}
	digest := a.hash
	if !a.hasHash {
		h := sha256.Sum256(a.data)
		digest = h[:]
	}
	cp := "self"
	if a.counterparty != nil {
		cp = *a.counterparty
	}
	pub, err := w.derivePublicKey(a.protocol, a.keyID, cp, a.forSelf != nil && *a.forSelf)
	if err != nil {
		return err
	}
	sig, err := ec.ParseDERSignature(a.signature)
	if err != nil {
		return jsError(err.Error())
	}
	if !sig.Verify(digest, pub) {
		return jsError("Signature is not valid") // e.code = 'ERR_INVALID_SIGNATURE': not numeric
	}
	return nil
}

// revealCounterpartyKeyLinkage (ProtoWallet.js): prover, verifier, counterparty, revelationTime,
// encryptedLinkage, encryptedLinkageProof.
type counterpartyLinkage struct {
	prover, verifier, counterparty   string
	revelationTime                   string
	encryptedLinkage, encryptedProof []byte
}

func (w *Wallet) revealCounterpartyKeyLinkage(a *kargs) (*counterpartyLinkage, error) {
	if err := validateRevealCounterparty(a); err != nil {
		return nil, err
	}
	cp := *a.counterparty
	// KeyDeriver.revealCounterpartySecret
	other, err := w.normalizeCounterparty(cp)
	if err != nil {
		return nil, err
	}
	self := w.key.PubKey()
	bySelf, err := w.deriveChild(self, "test")
	if err != nil {
		return nil, err
	}
	byOther, err := w.deriveChild(other, "test")
	if err != nil {
		return nil, err
	}
	if bySelf.D.Cmp(byOther.D) == 0 {
		return nil, jsError("Counterparty secrets cannot be revealed for counterparty=self.")
	}
	shared, err := w.sharedSecret(w.key, other)
	if err != nil {
		return nil, err
	}
	linkage := shared.Compressed()
	// Schnorr.generateProof(rootKey, rootKey.pub, counterparty, linkage point)
	r, err := w.randomScalar()
	if err != nil {
		return nil, err
	}
	n := ec.S256().N
	R := scalarBase(r)
	SPrime := other.Mul(r)
	msg := append(append(append(append(append([]byte{}, self.Compressed()...), other.Compressed()...), shared.Compressed()...), SPrime.Compressed()...), R.Compressed()...)
	eh := sha256.Sum256(msg)
	e := new(big.Int).Mod(new(big.Int).SetBytes(eh[:]), n)
	z := new(big.Int).Mul(e, w.key.D)
	z.Add(z, r).Mod(z, n)
	proof := append(append(append([]byte{}, R.Compressed()...), SPrime.Compressed()...), pad32(z)...)
	revelationTime := w.now().UTC().Format("2006-01-02T15:04:05.000Z")
	key, err := w.deriveSymmetricKey(Protocol{2, "counterparty linkage revelation"}, revelationTime, a.verifier)
	if err != nil {
		return nil, err
	}
	el, err := w.seal(key, linkage)
	if err != nil {
		return nil, err
	}
	ep, err := w.seal(key, proof)
	if err != nil {
		return nil, err
	}
	return &counterpartyLinkage{prover: w.identity, verifier: a.verifier, counterparty: cp, revelationTime: revelationTime, encryptedLinkage: el, encryptedProof: ep}, nil
}

type specificLinkage struct {
	prover, verifier, counterparty   string
	protocol                         Protocol
	keyID                            string
	encryptedLinkage, encryptedProof []byte
}

func (w *Wallet) revealSpecificKeyLinkage(a *kargs) (*specificLinkage, error) {
	if err := validateRevealSpecific(a); err != nil {
		return nil, err
	}
	cp := *a.counterparty
	// KeyDeriver.revealSpecificSecret
	other, err := w.normalizeCounterparty(cp)
	if err != nil {
		return nil, err
	}
	shared, err := w.sharedSecret(w.key, other)
	if err != nil {
		return nil, err
	}
	invoice, err := computeInvoiceNumber(a.protocol, a.keyID)
	if err != nil {
		return nil, err
	}
	linkage := hmacSHA256(shared.Compressed(), []byte(invoice))
	rp := Protocol{2, "specific linkage revelation " + strconv.Itoa(a.protocol.Level) + " " + a.protocol.Name}
	key, err := w.deriveSymmetricKey(rp, a.keyID, a.verifier)
	if err != nil {
		return nil, err
	}
	el, err := w.seal(key, linkage)
	if err != nil {
		return nil, err
	}
	ep, err := w.seal(key, []byte{0})
	if err != nil {
		return nil, err
	}
	out := cp
	switch cp {
	case "self":
		out = w.identity
	case "anyone":
		out = hex.EncodeToString(anyonePub().Compressed())
	}
	return &specificLinkage{prover: w.identity, verifier: a.verifier, counterparty: out, protocol: a.protocol, keyID: a.keyID, encryptedLinkage: el, encryptedProof: ep}, nil
}

// --- KeyDeriver (KeyDeriver.js) ------------------------------------------------------------------

func anyonePub() *ec.PublicKey { return scalarBase(big.NewInt(1)) }

func scalarBase(k *big.Int) *ec.PublicKey {
	x, y := ec.S256().ScalarBaseMult(k.Bytes())
	return &ec.PublicKey{Curve: ec.S256(), X: x, Y: y}
}

func (w *Wallet) normalizeCounterparty(cp string) (*ec.PublicKey, error) {
	switch cp {
	case "self":
		return w.key.PubKey(), nil
	case "anyone":
		return anyonePub(), nil
	}
	return publicKeyFromString(cp)
}

// publicKeyFromString is PublicKey.fromString (Point.fromDER over the hex).
func publicKeyFromString(s string) (*ec.PublicKey, error) {
	b, err := hex.DecodeString(s)
	if err != nil {
		return nil, jsError("Invalid point")
	}
	return pointFromDER(b)
}

// pointFromDER is Point.fromDER: compressed 02/03 (x reduced mod p, as Point.fromX does) or
// uncompressed 04/06/07; "Invalid point" / "Unknown point format" / "Point string value is wrong
// length".
func pointFromDER(b []byte) (*ec.PublicKey, error) {
	curve := ec.S256()
	p := curve.Params().P
	if len(b) == 65 && (b[0] == 4 || b[0] == 6 || b[0] == 7) {
		if b[0] == 6 && b[64]%2 != 0 || b[0] == 7 && b[64]%2 != 1 {
			return nil, jsError("Point string value is wrong length")
		}
		x, y := new(big.Int).SetBytes(b[1:33]), new(big.Int).SetBytes(b[33:])
		if x.Cmp(p) >= 0 || y.Cmp(p) >= 0 || !curve.IsOnCurve(x, y) {
			return nil, jsError("Invalid point")
		}
		return &ec.PublicKey{Curve: curve, X: x, Y: y}, nil
	}
	if len(b) == 33 && (b[0] == 2 || b[0] == 3) {
		x := new(big.Int).Mod(new(big.Int).SetBytes(b[1:]), p)
		y2 := new(big.Int).Exp(x, big.NewInt(3), p)
		y2.Add(y2, big.NewInt(7)).Mod(y2, p)
		y := new(big.Int).ModSqrt(y2, p)
		if y == nil {
			return nil, jsError("Invalid point")
		}
		if y.Bit(0) != uint(b[0]&1) {
			y.Sub(p, y)
		}
		return &ec.PublicKey{Curve: curve, X: x, Y: y}, nil
	}
	return nil, jsError("Unknown point format")
}

var protocolNameRe = regexp.MustCompile(`^[a-z0-9 ]+$`)

// computeInvoiceNumber is KeyDeriver.computeInvoiceNumber: "<level>-<name lowercased, trimmed>-<keyID>"
// and its refusals.
func computeInvoiceNumber(p Protocol, keyID string) (string, error) {
	if p.Level < 0 || p.Level > 2 {
		return "", jsError("Protocol security level must be 0, 1, or 2")
	}
	name := jsTrim(jsLower(p.Name))
	if utf16Len(keyID) > 800 {
		return "", jsError("Key IDs must be 800 characters or less")
	}
	if utf16Len(keyID) < 1 {
		return "", jsError("Key IDs must be 1 character or more")
	}
	if n := utf16Len(name); n > 400 {
		if strings.HasPrefix(name, "specific linkage revelation ") {
			if n > 430 {
				return "", jsError("Specific linkage revelation protocol names must be 430 characters or less")
			}
		} else {
			return "", jsError("Protocol names must be 400 characters or less")
		}
	}
	if utf16Len(name) < 5 {
		return "", jsError("Protocol names must be 5 characters or more")
	}
	if strings.Contains(name, "  ") {
		return "", jsError(`Protocol names cannot contain multiple consecutive spaces ("  ")`)
	}
	if !protocolNameRe.MatchString(name) {
		return "", jsError("Protocol names can only contain letters, numbers and spaces")
	}
	if strings.HasSuffix(name, " protocol") {
		return "", jsError(`No need to end your protocol name with " protocol"`)
	}
	return strconv.Itoa(p.Level) + "-" + name + "-" + keyID, nil
}

// sharedSecret is PrivateKey.deriveSharedSecret: pub · priv, refused for a point not on the curve.
func (w *Wallet) sharedSecret(priv *ec.PrivateKey, pub *ec.PublicKey) (*ec.PublicKey, error) {
	if pub.X == nil || !ec.S256().IsOnCurve(pub.X, pub.Y) {
		return nil, jsError("Public key not valid for ECDH secret derivation")
	}
	return pub.Mul(priv.D), nil
}

// deriveChild is PrivateKey.deriveChild (BRC-42) with the root key.
func (w *Wallet) deriveChild(pub *ec.PublicKey, invoice string) (*ec.PrivateKey, error) {
	return deriveChild(w.key, pub, invoice)
}

func deriveChild(priv *ec.PrivateKey, pub *ec.PublicKey, invoice string) (*ec.PrivateKey, error) {
	if pub.X == nil || !ec.S256().IsOnCurve(pub.X, pub.Y) {
		return nil, jsError("Public key not valid for ECDH secret derivation")
	}
	k, err := priv.DeriveChild(pub, invoice)
	if err != nil {
		return nil, jsError(err.Error())
	}
	return k, nil
}

// deriveChildPublic is PublicKey.deriveChild: pub + HMAC(shared(priv, pub), invoice)·G.
func deriveChildPublic(pub *ec.PublicKey, priv *ec.PrivateKey, invoice string) (*ec.PublicKey, error) {
	if pub.X == nil || !ec.S256().IsOnCurve(pub.X, pub.Y) {
		return nil, jsError("Public key not valid for ECDH secret derivation")
	}
	k, err := pub.DeriveChild(priv, invoice)
	if err != nil {
		return nil, jsError(err.Error())
	}
	return k, nil
}

func (w *Wallet) derivePrivateKey(p Protocol, keyID, cp string) (*ec.PrivateKey, error) {
	other, err := w.normalizeCounterparty(cp)
	if err != nil {
		return nil, err
	}
	invoice, err := computeInvoiceNumber(p, keyID)
	if err != nil {
		return nil, err
	}
	return w.deriveChild(other, invoice)
}

func (w *Wallet) derivePublicKey(p Protocol, keyID, cp string, forSelf bool) (*ec.PublicKey, error) {
	other, err := w.normalizeCounterparty(cp)
	if err != nil {
		return nil, err
	}
	invoice, err := computeInvoiceNumber(p, keyID)
	if err != nil {
		return nil, err
	}
	if forSelf {
		k, err := w.deriveChild(other, invoice)
		if err != nil {
			return nil, err
		}
		return k.PubKey(), nil
	}
	return deriveChildPublic(other, w.key, invoice)
}

// deriveSymmetricKey is KeyDeriver.deriveSymmetricKey: the x coordinate of the derived private key
// times the derived public key — returned as its minimal big-endian bytes (a BigNumber's).
func (w *Wallet) deriveSymmetricKey(p Protocol, keyID, cp string) ([]byte, error) {
	pub, err := w.derivePublicKey(p, keyID, cp, false)
	if err != nil {
		return nil, err
	}
	priv, err := w.derivePrivateKey(p, keyID, cp)
	if err != nil {
		return nil, err
	}
	s, err := w.sharedSecret(priv, pub)
	if err != nil {
		return nil, err
	}
	return s.X.Bytes(), nil
}

// minimal is BigNumber.toArray() of a symmetric key: its big-endian bytes without leading zeros,
// [0] for zero — the HMAC key createHmac uses (a 31-byte x is a 31-byte key, not a 32-byte one).
func minimal(k []byte) []byte {
	for len(k) > 1 && k[0] == 0 {
		k = k[1:]
	}
	if len(k) == 0 {
		return []byte{0}
	}
	return k
}

func pad32(v *big.Int) []byte {
	out := make([]byte, 32)
	v.FillBytes(out)
	return out
}

func hmacSHA256(key, data []byte) []byte {
	m := hmac.New(sha256.New, key)
	m.Write(data)
	return m.Sum(nil)
}

// seal is SymmetricKey.encrypt: AES-256-GCM, the key as 32 bytes, a 32-byte IV from Rand;
// IV ‖ ciphertext ‖ 16-byte tag.
func (w *Wallet) seal(key, plaintext []byte) ([]byte, error) {
	iv := make([]byte, 32)
	if _, err := io.ReadFull(w.rand, iv); err != nil {
		return nil, jsError(err.Error())
	}
	return sealWithIV(key, iv, plaintext), nil
}

func gcm(key []byte) cipher.AEAD {
	k := make([]byte, 32)
	copy(k[32-len(key):], key)
	block, err := aes.NewCipher(k)
	if err != nil {
		panic(err)
	}
	g, err := cipher.NewGCMWithNonceSize(block, 32)
	if err != nil {
		panic(err)
	}
	return g
}

func sealWithIV(key, iv, plaintext []byte) []byte {
	return gcm(key).Seal(append([]byte{}, iv...), iv, plaintext, nil)
}

// open is SymmetricKey.decrypt: "Ciphertext too short", "Decryption failed!".
func open(key, msg []byte) ([]byte, error) {
	if len(msg) < 48 {
		return nil, jsError("Ciphertext too short")
	}
	out, err := gcm(key).Open(nil, msg[:32], msg[32:], nil)
	if err != nil {
		return nil, jsError("Decryption failed!")
	}
	if out == nil {
		out = []byte{}
	}
	return out, nil
}

// randomScalar is PrivateKey.fromRandom: 32 bytes from Rand, reduced mod n.
func (w *Wallet) randomScalar() (*big.Int, error) {
	b := make([]byte, 32)
	if _, err := io.ReadFull(w.rand, b); err != nil {
		return nil, jsError(err.Error())
	}
	return new(big.Int).Mod(new(big.Int).SetBytes(b), ec.S256().N), nil
}

// DerivePrivateKey is KeyDeriver(root).derivePrivateKey(protocol, keyID, counterparty): the BRC-42
// child of root for the BRC-43 invoice number, with KeyDeriver's refusals. The host's signer
// derives its instance, peer and service keys with it (signer.ts).
func DerivePrivateKey(root *ec.PrivateKey, protocol Protocol, keyID, counterparty string) (*ec.PrivateKey, error) {
	return (&Wallet{key: root}).derivePrivateKey(protocol, keyID, counterparty)
}

package wallet

// The wallet wire: @bsv/sdk 2.8.6 WalletWireProcessor.transmitToWallet over this wallet, byte for
// byte — the request frame (call code, originator, parameters) parsed with the processor's own
// refusals, the arguments checked as validateWalletArgs checks them, the call made as keyWallet
// makes it (ProtoWallet's nine calls; every other call rejects, which the processor answers
// "Wallet operation failed"), the result frame 0 ‖ data, and on any failure the error frame the
// processor writes (WalletWireProcessor.js:1809-1824): the code byte, varint + the message's UTF-8
// cut at 4096 bytes, varint 0 (no stack). go-sdk's processor is not used: it answers a failure
// with a Go error and no frame (wallet_wire_processor.go:93-96).

import (
	"encoding/base64"
	"encoding/hex"
	"strconv"
)

// maxFrame is MAX_WALLET_WIRE_FRAME_BYTES: a longer request is refused before it is read.
const maxFrame = 256 * 1024 * 1024

const maxWireItems = 100_000 // MAX_WIRE_COLLECTION_ITEMS

const (
	maxSendWith      = 1000 // MAXIMUM_SEND_WITH_TRANSACTIONS
	maxRevealFields  = 100  // MAXIMUM_CERTIFICATE_REVEAL_FIELDS
	maxDiscoverAttrs = 32   // MAXIMUM_DISCOVERY_ATTRIBUTES
)

var callNames = [...]string{"", "createAction", "signAction", "abortAction", "listActions", "internalizeAction",
	"listOutputs", "relinquishOutput", "getPublicKey", "revealCounterpartyKeyLinkage", "revealSpecificKeyLinkage",
	"encrypt", "decrypt", "createHmac", "verifyHmac", "createSignature", "verifySignature", "acquireCertificate",
	"listCertificates", "proveCertificate", "relinquishCertificate", "discoverByIdentityKey", "discoverByAttributes",
	"isAuthenticated", "waitForAuthentication", "getHeight", "getHeaderForHeight", "getNetwork", "getVersion"}

// Wire answers one wallet-wire request frame as the Node host's WalletWireProcessor does. A frame
// longer than maxFrame is refused by transmitToWallet before any frame is written: nil.
func (w *Wallet) Wire(frame []byte) []byte {
	if len(frame) > maxFrame {
		return nil
	}
	return w.process(frame)
}

func (w *Wallet) process(frame []byte) (out []byte) {
	defer func() {
		if v := recover(); v != nil {
			t, isThrown := v.(thrown)
			if !isThrown {
				panic(v)
			}
			out = errorFrame(t.err)
		}
	}()
	p := &proc{w: w, r: &reader{b: frame}}
	return p.run()
}

func errorFrame(e *jsErr) []byte {
	msg := []byte(e.Message)
	if len(msg) > 4096 {
		msg = msg[:4096]
	}
	out := []byte{frameCode(e)}
	out = appendVarint(out, uint64(len(msg)))
	out = append(out, msg...)
	return appendVarint(out, 0)
}

type proc struct {
	w    *Wallet
	r    *reader
	call string
}

func must(err error) {
	if err != nil {
		throw(asJS(err))
	}
}

// invoke is #invokeWallet: an explicit wallet error passes; anything else is "Wallet operation failed".
func invoke(err error) {
	if err == nil {
		return
	}
	if e, isErr := err.(*jsErr); isErr && e.explicit && e.Code >= codeUnsupportedAction && e.Code <= codeAbortRefused {
		throw(e)
	}
	throw(walletFailed)
}

// unsupported: keyWallet's Proxy rejects every call a ProtoWallet does not have (src/wallet.ts:51).
func unsupported() { invoke(jsError("ephemeral wallet: is not supported")) }

func ok0(data ...[]byte) []byte {
	out := []byte{0}
	for _, d := range data {
		out = append(out, d...)
	}
	return out
}

func (p *proc) run() []byte {
	r := p.r
	code := r.readUInt8()
	if code == 0 || code >= len(callNames) {
		throwf("Invalid call code: %d", code)
	}
	p.call = callNames[code]
	ol := r.readUInt8()
	if ol > 250 {
		throwf("Invalid originator length: expected at most 250 bytes, received %d", ol)
	}
	orig, err := decodeStrict(r.read(int64(ol)))
	must(err)
	if orig != "" {
		if e := vOriginator(orig); e != nil {
			throw(e)
		}
	}
	switch p.call {
	case "createAction":
		p.createAction()
	case "signAction":
		p.signAction()
	case "abortAction":
		p.abortAction()
	case "listActions":
		p.listActions()
	case "internalizeAction":
		p.internalizeAction()
	case "listOutputs":
		p.listOutputs()
	case "relinquishOutput":
		p.relinquishOutput()
	case "getPublicKey":
		return p.getPublicKey()
	case "encrypt", "decrypt", "createHmac":
		return p.symmetricCall()
	case "verifyHmac":
		return p.verifyHmac()
	case "createSignature":
		return p.createSignature()
	case "verifySignature":
		return p.verifySignature()
	case "isAuthenticated", "waitForAuthentication", "getHeight", "getNetwork", "getVersion":
		p.consumed()
		unsupported() // validateNoArgs({}) cannot fail
	case "getHeaderForHeight":
		h := p.r.readVarIntNumStrict(false)
		p.requireInteger(h, "getHeaderForHeight height", 1, maxUint32)
		p.consumed()
		unsupported()
	case "revealCounterpartyKeyLinkage":
		return p.revealCounterparty()
	case "revealSpecificKeyLinkage":
		return p.revealSpecific()
	case "acquireCertificate":
		p.acquireCertificate()
	case "listCertificates":
		p.listCertificates()
	case "proveCertificate":
		p.proveCertificate()
	case "relinquishCertificate":
		p.relinquishCertificate()
	case "discoverByIdentityKey":
		p.discoverByIdentityKey()
	case "discoverByAttributes":
		p.discoverByAttributes()
	}
	panic("unreachable: every unsupported call throws")
}

// --- the processor's private readers (WalletWireProcessor.js:20-200, 1846-1962) -------------------

func (p *proc) consumed() {
	if !p.r.eof() {
		throwf("Wallet Wire %s request contains trailing data", p.call)
	}
}

func (p *proc) str(n int64) string {
	s, err := decodeStrict(p.r.read(n))
	must(err)
	return s
}

// a varint length (unsigned) then that many bytes as UTF-8
func (p *proc) lenStr() string { return p.str(p.r.readVarIntNumStrict(false)) }

func (p *proc) hexN(n int64) string { return hex.EncodeToString(p.r.read(n)) }

func (p *proc) b64N(n int64) string { return base64.StdEncoding.EncodeToString(p.r.read(n)) }

func (p *proc) boolFlag(name string) bool {
	f := p.r.readInt8()
	if f != 0 && f != 1 {
		throwf("Invalid %s flag: expected 0 or 1, received %d", name, f)
	}
	return f == 1
}

func (p *proc) optBool(name string) *bool {
	f := p.r.readInt8()
	switch f {
	case -1:
		return nil
	case 0, 1:
		v := f == 1
		return &v
	}
	throwf("Invalid %s flag: expected -1, 0, or 1, received %d", name, f)
	return nil
}

func (p *proc) optInt8Length(name string) *int64 {
	l := p.r.readInt8()
	if l == -1 {
		return nil
	}
	if l < 0 {
		throwf("Invalid %s length: expected -1 or 0–127, received %d", name, l)
	}
	v := int64(l)
	return &v
}

func (p *proc) collection(length int64, name string, maximum int64, minBytes int64) int64 {
	if length < 0 || length > maximum {
		throwf("Invalid %s length: expected 0 through %d, received %d", name, maximum, length)
	}
	if length > int64(p.r.remaining())/minBytes {
		throwf("Invalid %s length: exceeds the remaining Wallet Wire frame", name)
	}
	return length
}

func (p *proc) optList(length int64, name string, maximum, minBytes int64) (int64, bool) {
	if length == -1 {
		return 0, false
	}
	return p.collection(length, name, maximum, minBytes), true
}

func (p *proc) requireInteger(v int64, name string, min, max int64) int64 {
	if v < min || v > max {
		throwf("Invalid %s: expected an integer from %d to %d, received %d", name, min, max, v)
	}
	return v
}

func (p *proc) outpoint() string {
	txid := p.hexN(32)
	idx := p.requireInteger(p.r.readVarIntNumStrict(false), "outpoint index", 0, maxUint32)
	return txid + "." + strconv.FormatInt(idx, 10)
}

func (p *proc) protocolID() Protocol {
	lv := p.r.readUInt8()
	if lv > 2 {
		throwf("Invalid security level: expected 0, 1, or 2, received %d", lv)
	}
	return Protocol{Level: lv, Name: p.lenStr()}
}

// #decodeCounterparty: 11 self, 12 anyone, 0 undefined, else a compressed key (Point.fromDER).
func (p *proc) counterparty() *string {
	f := p.r.readUInt8()
	var s string
	switch f {
	case 11:
		s = "self"
	case 12:
		s = "anyone"
	case 0:
		return nil
	default:
		b := append([]byte{byte(f)}, p.r.read(32)...)
		if _, err := pointFromDER(b); err != nil {
			throw(asJS(err))
		}
		s = hex.EncodeToString(b)
	}
	return &s
}

func (p *proc) privileged(a *kargs) {
	a.privileged = p.optBool("privileged")
	if l := p.optInt8Length("privilegedReason"); l != nil {
		s := p.str(*l)
		a.privilegedReason = &s
	}
}

func (p *proc) keyRelated() *kargs {
	a := &kargs{hasProtocol: true, hasKeyID: true}
	a.protocol = p.protocolID()
	a.keyID = p.lenStr()
	a.counterparty = p.counterparty()
	p.privileged(a)
	return a
}

func (p *proc) optVarint() *int64 {
	v := p.r.readVarIntNumStrict(true)
	if v >= 0 {
		return &v
	}
	return nil
}

// recordKey is #assertRecordKey.
func recordKey(key, recordName string) {
	if n := len(key); n < 1 || n > 50 {
		throwf("Invalid %s key length: expected 1–50 bytes, received %d", recordName, n)
	}
	if key == "__proto__" || key == "constructor" || key == "prototype" {
		throwf("Unsafe %s key: %s", recordName, key)
	}
}

// stringRecord reads `count` (key, value) pairs into a Map (#setUniqueWireEntry) and returns
// Object.fromEntries of it (#recordFromWireEntries): the keys checked in insertion order, the entries
// in the order the object's keys come back.
func (p *proc) stringRecord(count int64, dupName, recordName string, value func() string) []entry[string] {
	var es []entry[string]
	seen := map[string]bool{}
	for i := int64(0); i < count; i++ {
		k := p.lenStr()
		v := value()
		if seen[k] {
			throwf("Duplicate %s key: %s", dupName, k)
		}
		seen[k] = true
		es = append(es, entry[string]{k, v})
	}
	for _, e := range es {
		recordKey(e.key, recordName)
	}
	return jsKeyOrder(es)
}

// --- the calls ------------------------------------------------------------------------------------

func (p *proc) getPublicKey() []byte {
	r := p.r
	a := &kargs{}
	if p.boolFlag("identityKey") {
		a.identityKey = true
		p.privileged(a)
	} else {
		a = p.keyRelated()
		a.forSelf = p.optBool("forSelf")
	}
	a.seekPermission = p.optBool("seekPermission")
	p.consumed()
	must(validateGetPublicKey(a))
	pub, err := p.w.getPublicKey(a)
	invoke(err)
	_ = r
	b, _ := hex.DecodeString(pub)
	return ok0(b)
}

func (p *proc) symmetricCall() []byte {
	a := p.keyRelated()
	data := p.r.read(p.r.readVarIntNumStrict(false))
	a.seekPermission = p.optBool("seekPermission")
	p.consumed()
	var out []byte
	var err error
	switch p.call {
	case "encrypt":
		a.plaintext = data
		must(validateEncryptionData(a, "plaintext", data))
		out, err = p.w.encrypt(a)
	case "decrypt":
		a.ciphertext = data
		must(validateEncryptionData(a, "ciphertext", data))
		out, err = p.w.decrypt(a)
	default:
		a.data, a.hasData = data, true
		must(validateEncryptionData(a, "data", data))
		out, err = p.w.createHmac(a)
	}
	invoke(err)
	return ok0(out)
}

func (p *proc) verifyHmac() []byte {
	a := p.keyRelated()
	a.hmac = p.r.read(32)
	a.data, a.hasData = p.r.read(p.r.readVarIntNumStrict(false)), true
	a.seekPermission = p.optBool("seekPermission")
	p.consumed()
	must(validateVerifyHmac(a))
	invoke(p.w.verifyHmac(a))
	return ok0()
}

func (p *proc) dataOrHash(a *kargs, call string) {
	switch f := p.r.readUInt8(); f {
	case 1:
		a.data, a.hasData = p.r.read(p.r.readVarIntNumStrict(false)), true
	case 2:
		a.hash, a.hasHash = p.r.read(32), true
	default:
		throwf("Invalid %s data type flag: expected 1 or 2, received %d", call, f)
	}
}

func (p *proc) createSignature() []byte {
	a := p.keyRelated()
	p.dataOrHash(a, "createSignature")
	a.seekPermission = p.optBool("seekPermission")
	p.consumed()
	must(validateSignatureArgs(a, "hashToDirectlySign"))
	sig, err := p.w.createSignature(a)
	invoke(err)
	return ok0(sig)
}

func (p *proc) verifySignature() []byte {
	a := p.keyRelated()
	a.forSelf = p.optBool("forSelf")
	a.signature = p.r.read(p.r.readVarIntNumStrict(false))
	p.dataOrHash(a, "verifySignature")
	a.seekPermission = p.optBool("seekPermission")
	p.consumed()
	must(validateVerifySignature(a))
	invoke(p.w.verifySignature(a))
	return ok0()
}

func (p *proc) revealCounterparty() []byte {
	a := &kargs{}
	p.privileged(a)
	cp := p.hexN(33)
	a.counterparty = &cp
	a.verifier = p.hexN(33)
	p.consumed()
	must(validateRevealCounterparty(a))
	res, err := p.w.revealCounterpartyKeyLinkage(a)
	invoke(err)
	var o writer
	o.u8(0)
	for _, k := range []string{res.prover, res.verifier, res.counterparty} {
		b, _ := hex.DecodeString(k)
		o.write(b)
	}
	o.varint(uint64(len(res.revelationTime)))
	o.write([]byte(res.revelationTime))
	o.varint(uint64(len(res.encryptedLinkage)))
	o.write(res.encryptedLinkage)
	o.varint(uint64(len(res.encryptedProof)))
	o.write(res.encryptedProof)
	return o.b
}

func (p *proc) revealSpecific() []byte {
	a := p.keyRelated()
	a.verifier = p.hexN(33)
	p.consumed()
	if a.counterparty == nil {
		// validateCounterparty(undefined): validateHexString's first refusal
		throw(werrInvalid("counterparty", "a hexadecimal string"))
	}
	must(validateRevealSpecific(a))
	res, err := p.w.revealSpecificKeyLinkage(a)
	invoke(err)
	var o writer
	o.u8(0)
	for _, k := range []string{res.prover, res.verifier, res.counterparty} {
		b, _ := hex.DecodeString(k)
		o.write(b)
	}
	o.u8(res.protocol.Level)
	o.varint(uint64(len(res.protocol.Name)))
	o.write([]byte(res.protocol.Name))
	o.varint(uint64(len(res.keyID)))
	o.write([]byte(res.keyID))
	o.varint(uint64(len(res.encryptedLinkage)))
	o.write(res.encryptedLinkage)
	o.varint(uint64(len(res.encryptedProof)))
	o.write(res.encryptedProof)
	o.u8(0) // proofType
	return o.b
}

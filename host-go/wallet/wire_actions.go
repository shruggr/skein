package wallet

// The wire calls a key wallet does not have (actions, outputs, certificates, discovery): each is
// parsed and checked exactly as the processor parses and checks it — so a malformed or invalid
// request gets the processor's own refusal — and then rejected as keyWallet rejects it ("Wallet
// operation failed", code 1). Argument checks: validationHelpers.js, in the order of its object
// literals.

import "strconv"

// --- createAction (WalletWireProcessor.js:238-458; validateCreateActionArgs) -----------------------

type caInput struct {
	outpoint        string
	unlockingScript *string
	scriptLength    *int64
	description     string
	sequence        *int64
}

type caOutput struct {
	lockingScript      string
	satoshis           int64
	description        string
	basket             *string
	customInstructions *string
	tags               []string
}

func (p *proc) createAction() {
	r := p.r
	description := p.lenStr()
	var inputBEEF []byte
	hasBEEF := false
	if l := r.readVarIntNumStrict(true); l >= 0 {
		inputBEEF, hasBEEF = r.read(l), true
	}
	var inputs []caInput
	if n := r.readVarIntNumStrict(true); n >= 0 {
		p.collection(n, "createAction inputs", maxWireItems, 1)
		for i := int64(0); i < n; i++ {
			var in caInput
			in.outpoint = p.outpoint()
			if l := r.readVarIntNumStrict(true); l >= 0 {
				s := p.hexN(l)
				in.unlockingScript = &s
			} else {
				v := r.readVarIntNumStrict(false)
				in.scriptLength = &v
			}
			in.description = p.lenStr()
			in.sequence = p.optVarint()
			inputs = append(inputs, in)
		}
	}
	var outputs []caOutput
	if n := r.readVarIntNumStrict(true); n >= 0 {
		p.collection(n, "createAction outputs", maxWireItems, 1)
		for i := int64(0); i < n; i++ {
			var o caOutput
			o.lockingScript = p.hexN(r.readVarIntNumStrict(false))
			o.satoshis = r.readVarIntNumStrict(false)
			o.description = p.lenStr()
			if l := r.readVarIntNumStrict(true); l >= 0 {
				s := p.str(l)
				o.basket = &s
			}
			if l := r.readVarIntNumStrict(true); l >= 0 {
				s := p.str(l)
				o.customInstructions = &s
			}
			if t := r.readVarIntNumStrict(true); t >= 0 {
				p.collection(t, "createAction output tags", maxWireItems, 1)
				for j := int64(0); j < t; j++ {
					o.tags = append(o.tags, p.lenStr())
				}
			}
			outputs = append(outputs, o)
		}
	}
	lockTime := p.optVarint()
	version := p.optVarint()
	var labels []string
	if n := r.readVarIntNumStrict(true); n >= 0 {
		p.collection(n, "createAction labels", maxWireItems, 1)
		for i := int64(0); i < n; i++ {
			labels = append(labels, p.lenStr())
		}
	}
	var signAndProcess *bool
	var noSendChange, sendWith []string
	var trustSelf int
	if p.boolFlag("optionsPresent") {
		signAndProcess = p.optBool("signAndProcess")
		p.optBool("acceptDelayedBroadcast")
		switch f := r.readInt8(); f {
		case -1, 1:
			trustSelf = f
		default:
			throwf("Invalid trustSelf flag: expected -1 or 1, received %d", f)
		}
		_ = trustSelf
		if n := r.readVarIntNumStrict(true); n >= 0 {
			p.collection(n, "createAction knownTxids", maxWireItems, 32)
			for i := int64(0); i < n; i++ {
				p.hexN(32)
			}
		}
		p.optBool("returnTXIDOnly")
		p.optBool("noSend")
		if n := r.readVarIntNumStrict(true); n >= 0 {
			p.collection(n, "createAction noSendChange", maxWireItems, 33)
			for i := int64(0); i < n; i++ {
				noSendChange = append(noSendChange, p.outpoint())
			}
		}
		if n, set := p.optList(r.readVarIntNumStrict(true), "sendWith", maxSendWith, 32); set {
			sendWith = []string{}
			for i := int64(0); i < n; i++ {
				sendWith = append(sendWith, p.hexN(32))
			}
		}
		p.optBool("randomizeOutputs")
	}
	p.consumed()

	// validateCreateActionArgs
	must(ok(vStringLength(description, "description", 5, 2000)))
	for _, in := range inputs {
		if in.unlockingScript == nil && in.scriptLength == nil {
			throw(werrInvalid("unlockingScript, unlockingScriptLength", "at least one valid value."))
		}
		must(ok(vOptHex(in.unlockingScript, "unlockingScript")))
		// unlockingScriptLength: a non-negative safe integer either way
		must(ok(vStringLength(in.description, "inputDescription", 5, 2000)))
		must(ok(vInteger(in.sequence, "sequenceNumber", true, i64(0), i64(maxUint32))))
	}
	for _, o := range outputs {
		_, e := vHex(o.lockingScript, "lockingScript", -1, -1)
		must(ok(e))
		if o.satoshis < 0 || o.satoshis > 2100000000000000 {
			throw(werrInvalid("satoshis", "a valid number of satoshis"))
		}
		must(ok(vStringLength(o.description, "outputDescription", 5, 2000)))
		if o.basket != nil {
			must(ok(vIdentifier(*o.basket, "basket", 1, 300)))
		}
		// customInstructions: any string
		for _, t := range o.tags {
			must(ok(vIdentifier(t, "tag", 1, 300)))
		}
	}
	must(ok(vInteger(lockTime, "lockTime", true, i64(0), i64(maxUint32))))
	must(ok(vInteger(version, "version", true, i64(0), i64(maxUint32))))
	for _, l := range labels {
		must(ok(vIdentifier(l, "label", 1, 300)))
	}
	// options: trustSelf is undefined or 'known'; knownTxids and noSendChange are well formed
	vSendWith(sendWith)
	if hasBEEF {
		if !beefParses(inputBEEF) {
			throw(werrInvalid("inputBEEF", "a complete, exactly framed BEEF envelope"))
		}
	}
	seen := map[string]bool{}
	for _, in := range inputs {
		if seen[in.outpoint] {
			throw(werrInvalid("inputs", "unique input outpoints"))
		}
		seen[in.outpoint] = true
	}
	isSendWith := len(sendWith) > 0
	isRemix := !isSendWith && len(inputs) == 0 && len(outputs) == 0
	isNewTx := isRemix || len(inputs) > 0 || len(outputs) > 0
	if isNewTx && len(sendWith) >= maxSendWith {
		throw(werrInvalid("sendWith", "at most "+strconv.Itoa(maxSendWith-1)+" transaction IDs when the new transaction joins the broadcast set"))
	}
	_, _ = signAndProcess, noSendChange
	unsupported()
}

// validateSendWith: each a txid (always, off the wire), unique.
func vSendWith(sendWith []string) {
	seen := map[string]bool{}
	for _, t := range sendWith {
		if seen[t] {
			throw(werrInvalid("sendWith", "unique transaction IDs"))
		}
		seen[t] = true
	}
}

// --- signAction (:528-628; validateSignActionArgs) -------------------------------------------------

func (p *proc) signAction() {
	r := p.r
	count := p.collection(r.readVarIntNumStrict(false), "signAction spends", maxWireItems, 1)
	type spend struct {
		script   string
		sequence *int64
	}
	var spends []entry[spend]
	seen := map[int64]bool{}
	for i := int64(0); i < count; i++ {
		idx := r.readVarIntNumStrict(false)
		var s spend
		s.script = p.hexN(r.readVarIntNumStrict(false))
		s.sequence = p.optVarint()
		if seen[idx] {
			throwf("Duplicate signAction spends key: %d", idx)
		}
		seen[idx] = true
		spends = append(spends, entry[spend]{strconv.FormatInt(idx, 10), s})
	}
	reference := p.b64N(r.readVarIntNumStrict(false))
	var sendWith []string
	if p.boolFlag("optionsPresent") {
		p.optBool("acceptDelayedBroadcast")
		p.optBool("returnTXIDOnly")
		p.optBool("noSend")
		if n, set := p.optList(r.readVarIntNumStrict(true), "sendWith", maxSendWith, 32); set {
			sendWith = []string{}
			for i := int64(0); i < n; i++ {
				sendWith = append(sendWith, p.hexN(32))
			}
		}
	}
	p.consumed()

	for _, e := range jsKeyOrder(spends) {
		k := e.key
		idx, _ := strconv.ParseInt(k, 10, 64)
		must(ok(vInteger(&idx, "spends key", false, i64(0), i64(maxUint32))))
		_, he := vHex(e.val.script, "spends."+k+".unlockingScript", -1, -1)
		must(ok(he))
		if e.val.sequence != nil {
			must(ok(vInteger(e.val.sequence, "spends."+k+".sequenceNumber", false, i64(0), i64(maxUint32))))
		}
	}
	must(ok(vBase64(reference, "reference", -1, -1)))
	vSendWith(sendWith)
	if len(sendWith) >= maxSendWith {
		throw(werrInvalid("sendWith", "at most "+strconv.Itoa(maxSendWith-1)+" transaction IDs when the signed transaction joins the broadcast set"))
	}
	unsupported()
}

// --- abortAction (:629-649) ---------------------------------------------------------------------

func (p *proc) abortAction() {
	reference := p.b64N(int64(p.r.remaining()))
	p.consumed()
	must(ok(vBase64(reference, "reference", -1, -1)))
	unsupported()
}

// --- listActions (:650-857; validateListActionsArgs) ----------------------------------------------

func (p *proc) listActions() {
	r := p.r
	n := p.collection(r.readVarIntNumStrict(false), "listActions labels", maxWireItems, 1)
	var labels []string
	for i := int64(0); i < n; i++ {
		labels = append(labels, p.lenStr())
	}
	switch f := r.readInt8(); f {
	case -1, 1, 2:
	default:
		throwf("Invalid labelQueryMode flag: expected -1, 1, or 2, received %d", f)
	}
	for _, name := range []string{"includeLabels", "includeInputs", "includeInputSourceLockingScripts",
		"includeInputUnlockingScripts", "includeOutputs", "includeOutputLockingScripts"} {
		p.optBool(name)
	}
	limit := p.optVarint()
	offset := p.optVarint()
	p.optBool("seekPermission")
	p.consumed()
	for _, l := range labels {
		must(ok(vIdentifier(l, "label", 1, 300)))
	}
	must(ok(vInteger(limit, "limit", true, i64(1), i64(10000))))
	must(ok(vInteger(offset, "offset", true, i64(0), nil)))
	unsupported()
}

// --- internalizeAction (:858-946; validateInternalizeActionArgs) ----------------------------------

func (p *proc) internalizeAction() {
	r := p.r
	tx := r.read(r.readVarIntNumStrict(false))
	n := p.collection(r.readVarIntNumStrict(false), "internalizeAction outputs", maxWireItems, 1)
	type out struct {
		payment                bool
		prefix, suffix, sender string
		basket                 string
		customInstructions     *string
		tags                   []string
	}
	var outs []out
	for i := int64(0); i < n; i++ {
		var o out
		r.readVarIntNumStrict(false) // outputIndex: a non-negative integer
		switch f := r.readUInt8(); f {
		case 1:
			o.payment = true
			o.sender = p.hexN(33)
			o.prefix = p.b64N(r.readVarIntNumStrict(false))
			o.suffix = p.b64N(r.readVarIntNumStrict(false))
		case 2:
			o.basket = p.lenStr()
			if l := r.readVarIntNumStrict(true); l >= 0 {
				s := p.str(l)
				o.customInstructions = &s
			}
			if t := r.readVarIntNumStrict(true); t > 0 {
				p.collection(t, "internalizeAction output tags", maxWireItems, 1)
				for j := int64(0); j < t; j++ {
					o.tags = append(o.tags, p.lenStr())
				}
			}
		default:
			throwf("Invalid internalizeAction protocol flag: expected 1 or 2, received %d", f)
		}
		outs = append(outs, o)
	}
	var labels []string
	if l := r.readVarIntNumStrict(true); l >= 0 {
		p.collection(l, "internalizeAction labels", maxWireItems, 1)
		for i := int64(0); i < l; i++ {
			labels = append(labels, p.lenStr())
		}
	}
	description := p.lenStr()
	p.optBool("seekPermission")
	p.consumed()

	for _, o := range outs {
		if o.payment {
			must(ok(vBase64(o.prefix, "derivationPrefix", -1, -1)))
			must(ok(vBase64(o.suffix, "derivationSuffix", -1, -1)))
			must(ok(vPublicKey(o.sender, "senderIdentityKey")))
		} else {
			must(ok(vIdentifier(o.basket, "basket", 1, 300)))
			must(ok(vOptStringLength(o.customInstructions, "customInstructions", 0, 1000)))
			for _, t := range o.tags {
				must(ok(vIdentifier(t, "tag", 1, 300)))
			}
		}
	}
	must(ok(vStringLength(description, "description", 5, 2000)))
	for _, l := range labels {
		must(ok(vIdentifier(l, "label", 1, 300)))
	}
	if !atomicBeefParses(tx) {
		throw(werrInvalid("tx", "a complete, exactly framed Atomic BEEF transaction"))
	}
	if len(outs) < 1 {
		throw(werrInvalid("outputs", "at least one output to internalize from the transaction"))
	}
	unsupported()
}

// --- listOutputs (:947-1098; validateListOutputsArgs) ---------------------------------------------

func (p *proc) listOutputs() {
	r := p.r
	basket := p.lenStr()
	var tags []string
	if t := r.readVarIntNumStrict(true); t > 0 {
		p.collection(t, "listOutputs tags", maxWireItems, 1)
		for i := int64(0); i < t; i++ {
			tags = append(tags, p.lenStr())
		}
	}
	switch f := r.readInt8(); f {
	case 1, 2, -1:
	default:
		throwf("Invalid tagQueryMode flag: expected -1, 1, or 2, received %d", f)
	}
	switch f := r.readInt8(); f {
	case 1, 2, -1:
	default:
		throwf("Invalid include flag: expected -1, 1, or 2, received %d", f)
	}
	p.optBool("includeCustomInstructions")
	p.optBool("includeTags")
	p.optBool("includeLabels")
	limit := p.optVarint()
	offset := p.optVarint()
	p.optBool("seekPermission")
	p.consumed()
	must(ok(vIdentifier(basket, "basket", 1, 300)))
	for _, t := range tags {
		must(ok(vIdentifier(t, "tag", 1, 300)))
	}
	must(ok(vInteger(limit, "limit", true, i64(1), i64(10000))))
	must(ok(vInteger(offset, "offset", true, nil, nil)))
	unsupported()
}

// --- relinquishOutput (:1099-1119) ----------------------------------------------------------------

func (p *proc) relinquishOutput() {
	basket := p.lenStr()
	p.outpoint()
	p.consumed()
	must(ok(vIdentifier(basket, "basket", 1, 300)))
	// output: a well-formed outpoint
	unsupported()
}

// --- acquireCertificate (:1447-1536; validateAcquire{Direct,Issuance}CertificateArgs) --------------

func (p *proc) acquireCertificate() {
	r := p.r
	typ := p.b64N(32)
	certifier := p.hexN(33)
	n := p.collection(r.readVarIntNumStrict(false), "acquireCertificate fields", maxWireItems, 2)
	fields := p.stringRecord(n, "certificate fields", "certificate fields", p.lenStr)
	a := &kargs{}
	p.privileged(a)
	var direct bool
	switch f := r.readUInt8(); f {
	case 1:
		direct = true
	case 2:
	default:
		throwf("Invalid acquisitionProtocol flag: expected 1 or 2, received %d", f)
	}
	var serial, signature, revealer, url string
	var keyring []entry[string]
	if direct {
		serial = p.b64N(32)
		p.outpoint()
		signature = p.hexN(r.readVarIntNumStrict(false))
		if id := r.readUInt8(); id == 11 {
			revealer = "certifier"
		} else {
			b := append([]byte{byte(id)}, r.read(32)...)
			if _, err := pointFromDER(b); err != nil {
				throw(asJS(err))
			}
			revealer = hexOf(b)
		}
		k := p.collection(r.readVarIntNumStrict(false), "acquireCertificate keyringForSubject", maxWireItems, 2)
		keyring = p.stringRecord(k, "subject keyring", "subject keyring", func() string { return p.b64N(r.readVarIntNumStrict(false)) })
	} else {
		url = p.lenStr()
	}
	p.consumed()

	must(ok(vPrivilege(a.privileged, a.privilegedReason)))
	if direct {
		// serialNumber, revocationOutpoint, keyringRevealer, keyringForSubject: always present
		if signature == "" {
			throw(werrInvalid("signature", `valid when acquisitionProtocol is "direct"`))
		}
		must(ok(vBase64(typ, "type", 32, 32)))
		must(ok(vBase64(serial, "serialNumber", 32, 32)))
		must(ok(vPublicKey(certifier, "certifier")))
		// revocationOutpoint: well formed; fields: names 1-50 (already), values any string
		must(ok(vSignatureHex(signature, "signature")))
		if revealer != "certifier" {
			must(ok(vPublicKey(revealer, "keyringRevealer")))
		}
		for _, e := range keyring {
			must(ok(vStringLength(e.key, "keyringForSubject field name", 1, 50)))
			must(ok(vBase64(e.val, "keyringForSubject field value", -1, -1)))
		}
	} else {
		if url == "" {
			throw(werrInvalid("certifierUrl", `valid when acquisitionProtocol is "issuance"`))
		}
		must(ok(vBase64(typ, "type", 32, 32)))
		must(ok(vPublicKey(certifier, "certifier")))
		must(ok(vCertifierURL(url)))
	}
	_ = fields
	unsupported()
}

func hexOf(b []byte) string {
	const digits = "0123456789abcdef"
	out := make([]byte, 2*len(b))
	for i, c := range b {
		out[2*i], out[2*i+1] = digits[c>>4], digits[c&15]
	}
	return string(out)
}

// --- listCertificates (:1537-1624; validateListCertificatesArgs) -----------------------------------

func (p *proc) listCertificates() {
	r := p.r
	nc := p.collection(r.readVarIntNumStrict(false), "listCertificates certifiers", maxWireItems, 33)
	var certifiers []string
	for i := int64(0); i < nc; i++ {
		certifiers = append(certifiers, p.hexN(33))
	}
	nt := p.collection(r.readVarIntNumStrict(false), "listCertificates types", maxWireItems, 32)
	for i := int64(0); i < nt; i++ {
		p.b64N(32) // always a 32-byte base64 value
	}
	limit := p.optVarint()
	offset := p.optVarint()
	a := &kargs{}
	p.privileged(a)
	p.consumed()
	must(ok(vPrivilege(a.privileged, a.privilegedReason)))
	for _, c := range certifiers {
		must(ok(vPublicKey(c, "certifiers")))
	}
	must(ok(vInteger(limit, "limit", true, i64(1), i64(10000))))
	must(ok(vInteger(offset, "offset", true, i64(0), nil)))
	unsupported()
}

// --- proveCertificate (:1625-1700; validateProveCertificateArgs) ----------------------------------

func (p *proc) proveCertificate() {
	r := p.r
	p.b64N(32) // type
	subject := p.hexN(33)
	p.b64N(32) // serialNumber
	certifier := p.hexN(33)
	p.outpoint()
	signature := p.hexN(r.readVarIntNumStrict(false))
	n := p.collection(r.readVarIntNumStrict(false), "proveCertificate fields", maxWireItems, 2)
	p.stringRecord(n, "certificate fields", "certificate fields", p.lenStr)
	nr := p.collection(r.readVarIntNumStrict(false), "proveCertificate fieldsToReveal", maxRevealFields, 1)
	var reveal []string
	for i := int64(0); i < nr; i++ {
		reveal = append(reveal, p.lenStr())
	}
	verifier := p.hexN(33)
	a := &kargs{}
	p.privileged(a)
	p.consumed()
	must(ok(vPrivilege(a.privileged, a.privilegedReason)))
	// fields: names 1-50 (already), values any string; type and serialNumber: 32 bytes
	must(ok(vPublicKey(certifier, "certificate.certifier")))
	must(ok(vPublicKey(subject, "certificate.subject")))
	must(ok(vSignatureHex(signature, "certificate.signature")))
	for _, f := range reveal {
		must(ok(vStringLength(f, "fieldsToReveal "+f, 1, 50)))
	}
	must(ok(vPublicKey(verifier, "verifier")))
	seen := map[string]bool{}
	for _, f := range reveal {
		if seen[f] {
			throw(werrInvalid("fieldsToReveal", "unique field names"))
		}
		seen[f] = true
	}
	unsupported()
}

// --- relinquishCertificate (:1701-1724) -----------------------------------------------------------

func (p *proc) relinquishCertificate() {
	p.b64N(32)
	p.b64N(32)
	certifier := p.hexN(33)
	p.consumed()
	must(ok(vPublicKey(certifier, "certifier")))
	unsupported()
}

// --- discoverByIdentityKey / discoverByAttributes (:1725-1800) -------------------------------------

func (p *proc) discoverByIdentityKey() {
	key := p.hexN(33)
	limit := p.optVarint()
	offset := p.optVarint()
	p.optBool("seekPermission")
	p.consumed()
	must(ok(vPublicKey(key, "identityKey")))
	must(ok(vInteger(limit, "limit", true, i64(1), i64(10000))))
	must(ok(vInteger(offset, "offset", true, i64(0), nil)))
	unsupported()
}

func (p *proc) discoverByAttributes() {
	r := p.r
	n := p.collection(r.readVarIntNumStrict(false), "discoverByAttributes attributes", maxDiscoverAttrs, 2)
	attrs := p.stringRecord(n, "attributes", "attributes", p.lenStr)
	limit := p.optVarint()
	offset := p.optVarint()
	p.optBool("seekPermission")
	p.consumed()
	if len(attrs) < 1 || len(attrs) > maxDiscoverAttrs {
		throw(werrInvalid("attributes", "an object containing 1-"+strconv.Itoa(maxDiscoverAttrs)+" fields"))
	}
	for _, e := range attrs {
		must(ok(vStringLength(e.key, "field name "+e.key, 1, 50)))
		must(ok(vStringLength(e.val, "attributes."+e.key, 1, 500)))
	}
	must(ok(vInteger(limit, "limit", true, i64(1), i64(10000))))
	must(ok(vInteger(offset, "offset", true, i64(0), nil)))
	unsupported()
}

package host

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"sort"
	"strconv"
	"unicode/utf16"

	"github.com/shruggr/skein/host-go/cbor"
	"github.com/shruggr/skein/host-go/door"
	"github.com/shruggr/skein/host-go/machine"
	"github.com/shruggr/skein/host-go/signed"
	"github.com/shruggr/skein/host-go/wallet"
)

// The chain app's rows and codes the host speaks to (router.ts:2007-2016).
const (
	proofEvent     = "chain/proof"     // a merkle proof event (chain.proof checks it)
	earlyProofCode = "ERR_EARLY_PROOF" // the proof check's refusal of a proof whose header is not held yet
	rejectedPath   = "/chain/rejected" // the rejected row (role chain.status)
	statusRole     = "chain.status"    // the role the status service key is granted at birth (StatusGrant)
)

// MessageLocal is a request signed outside the host (router.ts:603-617: the client `skein` with the
// operator's key over the control socket; an application host's own root requests), handed to the
// instance as it is: rec the request record's dag-cbor. CHECK then COMMIT in order (Serial), then its
// answer. Refused (nothing written): *door.Refused. Committed with an answer of status ≥ 400: the entry
// and the answer, and an error naming them.
func (h *Host) MessageLocal(handle string, rec []byte) (entry []byte, ans machine.Answer, err error) {
	if _, ok := h.Row(handle); !ok {
		return nil, machine.Answer{}, fmt.Errorf("no instance %s", handle)
	}
	v, err := cbor.Decode(rec)
	if err != nil {
		return nil, machine.Answer{}, errors.New("the request is not dag-cbor")
	}
	return h.messageRecord(handle, v)
}

// messageRecord is messageLocal over a decoded record (the host's own: the claim, the status request).
func (h *Host) messageRecord(handle string, v any) ([]byte, machine.Answer, error) {
	if _, ok := h.Row(handle); !ok {
		return nil, machine.Answer{}, fmt.Errorf("no instance %s", handle)
	}
	r, _ := v.(map[string]any)
	if r == nil || r["kind"] != "request" || !truthy(r["payload"]) {
		return nil, machine.Answer{}, errors.New(`not a request record ({kind: "request", payload, signature?})`)
	}
	var o door.Outcome
	err := h.Serial(handle, func() error {
		var err error
		o, err = h.carryIn(context.Background(), handle, machine.Arrival{Request: r})
		return err
	})
	if err != nil {
		return nil, machine.Answer{}, err
	}
	switch o.Kind {
	case "refused":
		return nil, machine.Answer{}, &door.Refused{Answer: o.Refusal}
	case "read":
		return nil, *o.Answer, nil
	case "gone":
		return nil, machine.Answer{}, fmt.Errorf("not answered before the host stopped (entry %s)", cbor.CID(o.Entry))
	}
	var a machine.Answer
	if o.Answer != nil {
		a = *o.Answer
	} else {
		a = machine.Answer{Status: 204, Body: []byte{}}
		if o.State == "errored" {
			a.Status = 500
		}
	}
	if a.Status >= 400 {
		return o.Entry, a, fmt.Errorf("%d %s (entry %s)", a.Status, answerText(a), cbor.CID(o.Entry))
	}
	return o.Entry, a, nil
}

// truthy: a JavaScript value's truthiness, for the values a decoded record holds.
func truthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case string:
		return x != ""
	case int64:
		return x != 0
	case float64:
		return x != 0 && x == x
	}
	return true
}

// Verdict is what a BEEF handed to a row came to, for the carrier (router.ts:627-637): accept
// (committed), reject (refused 4xx: the sender's fault), ignore (refused otherwise, or not taken); a
// refusal's code carried.
type Verdict struct {
	Verdict, Reason, Code string
	Entry                 []byte
}

// SubmitBeef hands beef to the instance's row at path as a content-proven request (router.ts:627-637):
// the body just the BEEF, no signature, not queued.
func (h *Host) SubmitBeef(handle, path string, beef []byte) Verdict {
	if _, ok := h.Row(handle); !ok {
		return Verdict{Verdict: "ignore", Reason: "no instance " + handle + " here"}
	}
	if beef == nil {
		beef = []byte{}
	}
	rec := map[string]any{"kind": "request", "payload": map[string]any{
		"method": "POST", "path": path, "query": "", "headers": map[string]any{"content-type": "application/octet-stream"}, "body": beef,
	}}
	o, err := h.carryIn(context.Background(), handle, machine.Arrival{Request: rec})
	if err != nil {
		return Verdict{Verdict: "ignore", Reason: err.Error()}
	}
	switch o.Kind {
	case "refused":
		v := Verdict{Verdict: "ignore", Reason: o.Refusal.Reason, Code: o.Refusal.Code}
		if o.Refusal.Status < 500 {
			v.Verdict = "reject"
		}
		if v.Reason == "" {
			v.Reason = fmt.Sprintf("refused (%d)", o.Refusal.Status)
		}
		return v
	case "read":
		return Verdict{Verdict: "ignore", Reason: path + " is a read row"}
	}
	return Verdict{Verdict: "accept", Entry: o.Entry}
}

// StatusRequest is the host's status service (router.ts:644-649): a request signed by the status
// service's own key (Keys.ProviderKey("status"); its nonce from Options.Rand) to the chain app's
// rejected row, body dag-cbor body, handed in as MessageLocal hands one. The entry.
func (h *Host) StatusRequest(handle string, body map[string]any) ([]byte, error) {
	row, ok := h.Row(handle)
	if !ok || row.Identity == nil || *row.Identity == "" {
		return nil, errors.New("its identity is not known yet")
	}
	recipient, err := hex.DecodeString(*row.Identity)
	if err != nil {
		return nil, err
	}
	b, err := cbor.Encode(body)
	if err != nil {
		return nil, err
	}
	payload := map[string]any{"method": "POST", "path": rejectedPath, "query": "", "headers": map[string]any{"content-type": "application/cbor"}, "body": b}
	r, err := signed.Request(h.statusSigner(), recipient, payload, nil, h.rand)
	if err != nil {
		return nil, err
	}
	entry, _, err := h.messageRecord(handle, r)
	return entry, err
}

func (h *Host) statusSigner() *wallet.Wallet {
	h.statusOnce.Do(func() { h.statusWallet = wallet.New(h.o.Keys.ProviderKey("status"), wallet.Options{Rand: h.rand}) })
	return h.statusWallet
}

// StatusKey is the status service's identity key (hex): the key a genesis grants chain.status
// (ImageConfig, when StatusGrant).
func (h *Host) StatusKey() string {
	return h.statusSigner().IdentityKey()
}

// answerText is router.ts answerText: an answer's body for an error line — dag-cbor decoded and
// written as JSON.stringify writes it (bytes as hex, a CID as {"/": …}, a bigint as a number), else
// its text, the first 300 UTF-16 units.
func answerText(a machine.Answer) string {
	if v, err := cbor.Decode(a.Body); err == nil {
		return string(door.Stringify(jsValue(v)))
	}
	u := utf16.Encode([]rune(wallet.DecodeLossy(a.Body)))
	if len(u) > 300 {
		u = u[:300]
	}
	return string(utf16.Decode(u))
}

// jsValue: a decoded dag-cbor value as JSON.stringify sees the JavaScript value @ipld/dag-cbor makes
// of it, through answerText's replacer.
func jsValue(v any) any {
	switch x := v.(type) {
	case map[string]any:
		o := door.Obj{}
		for _, k := range jsKeys(x) {
			o = append(o, door.KV{K: k, V: jsValue(x[k])})
		}
		return o
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = jsValue(e)
		}
		return out
	case cbor.CID:
		return door.Obj{{K: "/", V: x.String()}}
	case []byte:
		return hex.EncodeToString(x)
	case int64:
		return float64(x)
	case uint64:
		return float64(x)
	case *big.Int:
		f, _ := new(big.Float).SetInt(x).Float64()
		return f
	}
	return v
}

// jsKeys: a decoded map's keys in the order a JavaScript object made from it lists them: array
// indices ascending, then the rest in dag-cbor order (length, then bytes).
func jsKeys(m map[string]any) []string {
	var idx, rest []string
	for k := range m {
		if isIndex(k) {
			idx = append(idx, k)
		} else {
			rest = append(rest, k)
		}
	}
	sort.Slice(idx, func(i, j int) bool {
		a, _ := strconv.ParseUint(idx[i], 10, 64)
		b, _ := strconv.ParseUint(idx[j], 10, 64)
		return a < b
	})
	sort.Slice(rest, func(i, j int) bool {
		if len(rest[i]) != len(rest[j]) {
			return len(rest[i]) < len(rest[j])
		}
		return rest[i] < rest[j]
	})
	return append(idx, rest...)
}

func isIndex(k string) bool {
	if k == "" || (len(k) > 1 && k[0] == '0') {
		return false
	}
	n, err := strconv.ParseUint(k, 10, 64)
	return err == nil && n < 1<<32-1
}

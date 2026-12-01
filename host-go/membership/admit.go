package membership

import (
	"regexp"
	"strconv"

	"github.com/shruggr/skein/host-go/cbor"
)

// AdmitBody is sync.ts admitBody (FIXED; skein-overlay gossip.zig admitBody): dag-cbor {kind: "admit", txid,
// topics: {<topic>: {outputsToAdmit, coinsToRetain}}}. The Node host publishes one topic per body; `topics`
// carries them as given ([0] outputsToAdmit, [1] coinsToRetain).
func AdmitBody(txid string, topics map[string][2][]int64) []byte {
	ts := map[string]any{}
	for t, s := range topics {
		ts[t] = map[string]any{"outputsToAdmit": ints(s[0]), "coinsToRetain": ints(s[1])}
	}
	b, err := cbor.Encode(map[string]any{"kind": "admit", "txid": txid, "topics": ts})
	if err != nil {
		panic(err)
	}
	return b
}

func ints(xs []int64) []any {
	out := make([]any, len(xs))
	for i, x := range xs {
		out[i] = x
	}
	return out
}

var hex64 = regexp.MustCompile(`^[0-9a-f]{64}$`)

// AdmitOf is sync.ts admitOf: an `admit` announcement naming `topic` → its txid; ok false when the body is not one.
func AdmitOf(topic string, body []byte) (txid string, ok bool) {
	v, err := cbor.Decode(body)
	if err != nil {
		return "", false
	}
	m, isMap := v.(map[string]any)
	if !isMap {
		return "", false
	}
	t, _ := m["txid"].(string)
	if m["kind"] != "admit" || !hex64.MatchString(t) {
		return "", false
	}
	if !jsIn(topic, m["topics"]) {
		return "", false
	}
	return t, true
}

// objectProto: the names `in` finds on every plain object (Object.prototype's).
var objectProto = map[string]bool{"constructor": true, "toString": true, "toLocaleString": true, "valueOf": true,
	"hasOwnProperty": true, "isPrototypeOf": true, "propertyIsEnumerable": true, "__proto__": true,
	"__defineGetter__": true, "__defineSetter__": true, "__lookupGetter__": true, "__lookupSetter__": true}

// jsIn is sync.ts's `topic in m.topics` after its object check, for what dag-cbor decodes: a map's own key or an
// Object.prototype name; an array's index or `length` (or a prototype name). Anything else (null, text, a
// number) fails the check before `in`. Byte strings and CIDs (objects there too) are taken as having no topic.
func jsIn(k string, v any) bool {
	switch x := v.(type) {
	case map[string]any:
		_, own := x[k]
		return own || objectProto[k]
	case []any:
		if i, err := strconv.Atoi(k); err == nil && strconv.Itoa(i) == k && i >= 0 && i < len(x) {
			return true
		}
		return k == "length" || objectProto[k]
	}
	return false
}

// TopicCID is p2p.ts topicCid (FIXED; go-libp2p's nsToCid): CIDv1, codec raw, sha2-256 of the topic's UTF-8.
func TopicCID(topic string) []byte {
	return []byte(cbor.OfRaw([]byte(topic)))
}

package membership

import (
	"crypto/sha256"
	"encoding/hex"
	"math"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/shruggr/skein/host-go/cbor"
)

// Beacon is one app's beacon on a topic (p2p.ts Beacon, #126): a new beat every `Every` ms (≥ 1000) carrying Body.
type Beacon struct {
	App, Topic string
	Every      int64
	Body       []byte
}

// BeaconOn and Unbeacon are the two beacon events (p2p.ts BeaconEvent).
type BeaconOn struct{ Beacon Beacon }
type Unbeacon struct{ App, Topic string }

// number reads a record's number as JavaScript sees what @ipld/dag-cbor decodes: an integer (int64; uint64 is a
// BigInt there, Number() of it), or a float.
func number(v any) (float64, bool) {
	switch x := v.(type) {
	case int64:
		return float64(x), true
	case uint64:
		return float64(x), true
	case float64:
		return x, true
	}
	return 0, false
}

// BeaconEvent is p2p.ts beaconEvent: a `beacon` / `unbeacon` record → BeaconOn | Unbeacon, or why not.
func BeaconEvent(rec map[string]any) (ev any, refused string) {
	event, _ := rec["event"].(string)
	if rec["kind"] != "event" || (event != "beacon" && event != "unbeacon") {
		return nil, "not a beacon or unbeacon event"
	}
	app, ok := appOf(rec)
	if !ok {
		return nil, "it names no app (its program record is not installed): ignored"
	}
	t, present := rec["topic"]
	topic, isText := t.(string)
	if !isText || !IsTopic(topic) {
		return nil, jsonText(t, present) + " is not a topic"
	}
	if event == "unbeacon" {
		return Unbeacon{App: app, Topic: topic}, ""
	}
	every, ok := number(rec["every"])
	if !ok || math.IsInf(every, 0) || math.IsNaN(every) || every < 1000 {
		return nil, "a beacon beats every second or slower (`every`, ms)"
	}
	body, ok := rec["body"].([]byte)
	if !ok {
		return nil, "a beacon has a body (bytes)"
	}
	// JS keeps `every` as the number it is (setInterval truncates a fraction): the Go beacon carries it whole.
	return BeaconOn{Beacon: Beacon{App: app, Topic: topic, Every: int64(every), Body: body}}, ""
}

// FoldBeacons is p2p.ts foldBeacons: a beacon replaces the app's own on the topic, an unbeacon removes it.
func FoldBeacons(evs []any, into []Beacon) []Beacon {
	for _, e := range evs {
		switch x := e.(type) {
		case BeaconOn:
			if i := indexBeacon(into, x.Beacon.App, x.Beacon.Topic); i >= 0 {
				into[i] = x.Beacon
			} else {
				into = append(into, x.Beacon)
			}
		case Unbeacon:
			if i := indexBeacon(into, x.App, x.Topic); i >= 0 {
				into = append(into[:i:i], into[i+1:]...)
			}
		}
	}
	return into
}

func indexBeacon(s []Beacon, app, topic string) int {
	for i, x := range s {
		if x.App == app && x.Topic == topic {
			return i
		}
	}
	return -1
}

// Beat is a beacon beat read from a frame (p2p.ts BeaconBeat): its body, its time (ms), its sender (the
// instance's identity key, 33 bytes), its signature; From is the peer that published it (set by the receiver).
type Beat struct {
	Body      []byte
	At        int64
	Sender    []byte
	Signature []byte
	From      string
}

// SenderHex is the sender as liveness keys it (hex).
func (b Beat) SenderHex() string { return hex.EncodeToString(b.Sender) }

// BeaconPreimage is p2p.ts beaconPreimage (FIXED): dag-cbor {kind: "beacon", topic, body, at, sender}.
func BeaconPreimage(topic string, body []byte, at int64, sender []byte) []byte {
	b, err := cbor.Encode(map[string]any{"kind": "beacon", "topic": topic, "body": nonNil(body), "at": at, "sender": nonNil(sender)})
	if err != nil {
		panic(err) // text, bytes and an integer always encode
	}
	return b
}

// BeaconFrame is p2p.ts beaconFrame (FIXED): dag-cbor {body, at, sender, signature}, the signature `sign`'s over
// BeaconPreimage (the instance's: [2, "metanet handles envelope"] / "send" / anyone, over its sha256).
func BeaconFrame(topic string, body []byte, at int64, sender []byte, sign func([]byte) ([]byte, error)) ([]byte, error) {
	sig, err := sign(BeaconPreimage(topic, body, at, sender))
	if err != nil {
		return nil, err
	}
	return cbor.Encode(map[string]any{"body": nonNil(body), "at": at, "sender": nonNil(sender), "signature": nonNil(sig)})
}

func nonNil(b []byte) []byte {
	if b == nil {
		return []byte{}
	}
	return b
}

// ParseBeat is p2p.ts beaconBeat: a beat read from a frame on `topic`, its signature checked against its
// sender; or why it is not one (Node's texts).
func ParseBeat(topic string, frame []byte) (Beat, string) {
	v, err := cbor.Decode(frame)
	if err != nil {
		return Beat{}, "not dag-cbor"
	}
	const want = "want {body: bytes, at: int, sender: bytes(33), signature: bytes}"
	var m map[string]any
	switch x := v.(type) {
	case map[string]any:
		m = x
	case []any, []byte, cbor.CID: // objects in JavaScript: past the map check, then nothing in them
		return Beat{}, want
	default:
		return Beat{}, "not a map"
	}
	body, okB := m["body"].([]byte)
	atV := m["at"]
	_, okA := jsNumber(atV)
	sender, okS := m["sender"].([]byte)
	sig, okG := m["signature"].([]byte)
	if !okB || !okA || !okS || len(sender) != 33 || !okG {
		return Beat{}, want
	}
	pre, err := cbor.Encode(map[string]any{"kind": "beacon", "topic": topic, "body": body, "at": atV, "sender": sender})
	if err != nil || !VerifyAnyone(sender, pre, sig) {
		return Beat{}, "the signature is not the sender's"
	}
	at, _ := number(atV)
	return Beat{Body: body, At: int64(at), Sender: sender, Signature: sig}, ""
}

// jsNumber: `typeof at === "number"` for what dag-cbor decodes — an int64 inside JavaScript's safe range (a
// larger one is a BigInt there) or a float. (A fractional `at` is signed over as the float it is; neither host
// writes one: Beat.At carries its integer part.)
func jsNumber(v any) (float64, bool) {
	switch x := v.(type) {
	case int64:
		if x > 1<<53-1 || x < -(1<<53-1) {
			return 0, false
		}
		return float64(x), true
	case float64:
		return x, true
	}
	return 0, false
}

// The beat's signing protocol (client/raw.ts MESSAGE_PROTOCOL, MESSAGE_KEY_ID).
const messageInvoice = "2-metanet handles envelope-send"

// VerifyAnyone is runtime/identity.ts verifyAnyone for the beat's protocol: a DER signature over sha256(data)
// by the "anyone" key of the sender's identity key (its BRC-42 child under the private key 1); false on any
// failure.
func VerifyAnyone(identity, data, der []byte) bool {
	pub, err := ec.ParsePubKey(identity)
	if err != nil {
		return false
	}
	one, _ := ec.PrivateKeyFromBytes([]byte{1})
	child, err := pub.DeriveChild(one, messageInvoice)
	if err != nil {
		return false
	}
	sig, err := ec.ParseDERSignature(der)
	if err != nil {
		return false
	}
	h := sha256.Sum256(data)
	return sig.Verify(h[:], child)
}

// Package membership is the pure part of the Go host's libp2p (I.14): the instance's membership events as the
// kernel records them (subscribe / unsubscribe, beacon / unbeacon, liveness / unliveness — p2p.ts:338-510,
// liveness.ts:30-70) read and folded in log order (EmittedEvents), the beacon beat's frame (#126), the overlay's
// admit announcement (sync.ts:150-175) and a topic's rendezvous CID. A leaf: `host` and `p2p` both import it.
package membership

import (
	"math"
	"sort"
	"strconv"
	"strings"

	"github.com/shruggr/skein/host-go/cbor"
)

// Subscription is one app's subscription to a topic (p2p.ts Subscription).
type Subscription struct{ App, Topic string }

// Subscribe and Unsubscribe are the two subscription events (p2p.ts SubscriptionEvent).
type Subscribe struct{ Sub Subscription }
type Unsubscribe struct{ App, Topic string }

// IsTopic is p2p.ts isTopic: text, not empty, no whitespace (JavaScript's \s) or NUL, not a /protocol.
func IsTopic(t string) bool {
	if t == "" || strings.HasPrefix(t, "/") {
		return false
	}
	for _, r := range t {
		if r == 0 || jsSpace(r) {
			return false
		}
	}
	return true
}

// jsSpace is JavaScript's \s: WhiteSpace and LineTerminator.
func jsSpace(r rune) bool {
	switch r {
	case '\t', '\n', '\v', '\f', '\r', ' ', 0xA0, 0x1680, 0x2028, 0x2029, 0x202F, 0x205F, 0x3000, 0xFEFF:
		return true
	}
	return r >= 0x2000 && r <= 0x200A
}

// jsonText is JSON.stringify of a decoded record value, for a refusal's text (absent → "undefined").
func jsonText(v any, present bool) string {
	if !present {
		return "undefined"
	}
	var b strings.Builder
	stringify(&b, v)
	return b.String()
}

// stringify writes v as JSON.stringify writes what @ipld/dag-cbor decodes it to: a byte string is a
// Uint8Array ({"0":…}), a CID its toJSON ({"/":"<cid>"}), a map's keys integer-like first (ascending), then
// the rest in the order they were decoded (dag-cbor's: length-first, then bytewise).
func stringify(b *strings.Builder, v any) {
	switch x := v.(type) {
	case nil:
		b.WriteString("null")
	case bool:
		if x {
			b.WriteString("true")
		} else {
			b.WriteString("false")
		}
	case int64:
		b.WriteString(strconv.FormatInt(x, 10))
	case uint64:
		b.WriteString(strconv.FormatUint(x, 10)) // JS: a BigInt (JSON.stringify throws); not reached by a topic check
	case float64:
		if math.IsInf(x, 0) || math.IsNaN(x) {
			b.WriteString("null")
		} else {
			b.WriteString(cbor.JSNumber(x))
		}
	case string:
		quote(b, x)
	case []byte:
		b.WriteByte('{')
		for i, c := range x {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString(`"` + strconv.Itoa(i) + `":` + strconv.Itoa(int(c)))
		}
		b.WriteByte('}')
	case cbor.CID:
		b.WriteString(`{"/":`)
		quote(b, x.String())
		b.WriteByte('}')
	case []any:
		b.WriteByte('[')
		for i, e := range x {
			if i > 0 {
				b.WriteByte(',')
			}
			stringify(b, e)
		}
		b.WriteByte(']')
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Slice(keys, func(i, j int) bool {
			ii, iok := arrayIndex(keys[i])
			ji, jok := arrayIndex(keys[j])
			switch {
			case iok && jok:
				return ii < ji
			case iok != jok:
				return iok
			case len(keys[i]) != len(keys[j]):
				return len(keys[i]) < len(keys[j])
			}
			return keys[i] < keys[j]
		})
		b.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				b.WriteByte(',')
			}
			quote(b, k)
			b.WriteByte(':')
			stringify(b, x[k])
		}
		b.WriteByte('}')
	default:
		b.WriteString("null")
	}
}

// arrayIndex: a key JavaScript orders first (a canonical array index).
func arrayIndex(k string) (uint64, bool) {
	if k == "" || len(k) > 10 || (len(k) > 1 && k[0] == '0') {
		return 0, false
	}
	n, err := strconv.ParseUint(k, 10, 64)
	return n, err == nil && n < 1<<32-1
}

// quote is JSON.stringify's string form (well-formed: a lone surrogate cannot occur in Go's UTF-8 text).
func quote(b *strings.Builder, s string) {
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\b':
			b.WriteString(`\b`)
		case '\f':
			b.WriteString(`\f`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			if r < 0x20 {
				b.WriteString(`\u00`)
				b.WriteByte("0123456789abcdef"[r>>4])
				b.WriteByte("0123456789abcdef"[r&15])
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
}

// eventHead reads what every membership event has: kind "event", the event's name (one of `on`/`off`), the
// app (the kernel's), the topic. refused: p2p.ts's text.
func appOf(rec map[string]any) (string, bool) {
	a, ok := rec["app"].(string)
	return a, ok && a != ""
}

// SubscriptionEvent is p2p.ts subscriptionEvent: a `subscribe` / `unsubscribe` record → Subscribe |
// Unsubscribe, or why it is not one this host follows.
func SubscriptionEvent(rec map[string]any) (ev any, refused string) {
	event, _ := rec["event"].(string)
	if rec["kind"] != "event" || (event != "subscribe" && event != "unsubscribe") {
		return nil, "not a subscribe or unsubscribe event"
	}
	app, ok := appOf(rec)
	if !ok {
		return nil, "it names no app (its program record is not installed): ignored"
	}
	t, present := rec["topic"]
	topic, isText := t.(string)
	if !isText || !IsTopic(topic) {
		return nil, jsonText(t, present) + " is not a topic (text, no space; a /protocol is not subscribed)"
	}
	if event == "unsubscribe" {
		return Unsubscribe{App: app, Topic: topic}, ""
	}
	return Subscribe{Sub: Subscription{App: app, Topic: topic}}, ""
}

// FoldSubscriptions is p2p.ts foldSubscriptions: in order, keyed by (app, topic).
func FoldSubscriptions(evs []any, into []Subscription) []Subscription {
	for _, e := range evs {
		switch x := e.(type) {
		case Subscribe:
			if i := indexSub(into, x.Sub.App, x.Sub.Topic); i >= 0 {
				into[i] = x.Sub
			} else {
				into = append(into, x.Sub)
			}
		case Unsubscribe:
			if i := indexSub(into, x.App, x.Topic); i >= 0 {
				into = append(into[:i:i], into[i+1:]...)
			}
		}
	}
	return into
}

func indexSub(s []Subscription, app, topic string) int {
	for i, x := range s {
		if x.App == app && x.Topic == topic {
			return i
		}
	}
	return -1
}

// SubscribedTopics is p2p.ts subscribedTopics: each topic once, in order.
func SubscribedTopics(s []Subscription) []string {
	out := []string{}
	seen := map[string]bool{}
	for _, x := range s {
		if !seen[x.Topic] {
			seen[x.Topic] = true
			out = append(out, x.Topic)
		}
	}
	return out
}

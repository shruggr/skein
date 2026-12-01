package host

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"

	"github.com/shruggr/skein/host-go/cbor"
)

// What an instance's steps hand the host (providers.ts Emits): once a step is committed the kernel
// hands each emit over ({message, body, transport, address, place?}) and the host acts on it by name.

// topicEvents: the events the libp2p node's wiring takes (providers.ts TOPIC_EVENTS).
var topicEvents = map[string]bool{"subscribe": true, "unsubscribe": true, "beacon": true, "unbeacon": true, "liveness": true, "unliveness": true}

// deliver is Emits.deliver (providers.ts:52-69): every fact with its place to the event streams and the
// host's own followers (the holder map, the announcement number); a broadcast event to the
// broadcaster (none: a line); a membership event to the libp2p node's wiring (topicEvent; no libp2p: a line).
func (h *Host) deliver(handle string, out map[string]any) {
	if h.emitsStopped.Load() || out == nil {
		return
	}
	m, _ := out["message"].(map[string]any)
	if m == nil {
		h.say(handle, "router: emit: no message")
		return
	}
	if p, ok := out["place"].(map[string]any); ok && m["kind"] == "event" {
		if _, ok := m["event"].(string); ok {
			place := Place{S: num(p["s"]), I: num(p["i"])}
			if t, ok := p["thread"].(cbor.CID); ok {
				place.Thread = []byte(t)
			}
			if h.o.Followers != nil {
				h.o.Followers.Emitted(handle, m, place)
			}
			h.followFact(handle, m, place)
		}
	}
	address, _ := out["address"].(string)
	if address == "broadcast" && m["kind"] == "broadcast" {
		if h.o.Broadcast == nil {
			h.say(handle, "broadcast: this host has no Arcade (SKEIN_ARC_URL): dropped")
			return
		}
		body, _ := out["body"].([]byte)
		beef, _ := m["beef"].([]byte)
		h.o.Broadcast.Enqueue(handle, body, beef)
		return
	}
	if topicEvents[address] && m["kind"] == "event" && m["event"] == address {
		if h.o.P2P == nil {
			h.say(handle, address+": this host has no libp2p node: ignored")
			return
		}
		h.topicEvent(handle, m)
	}
}

func num(v any) int64 {
	switch x := v.(type) {
	case int64:
		return x
	case uint64:
		return int64(x)
	case float64:
		return int64(x)
	}
	return 0
}

// HeldAnswer is an answer as the requester gets it (router.ts:735-758, rule 10): one carrying a signed
// transaction (a dag-cbor map whose `tx` is a transaction's bytes) is held until THIS host's broadcast
// of it is taken (then the body as it is) or refused as invalid (then {ok: false, reason: "rejected",
// detail}); ctx the requester's connection (done: the body as it is). No broadcaster: never released
// but by ctx (a line). An answer carrying none goes at once. No timeout.
func (h *Host) HeldAnswer(ctx context.Context, handle string, body []byte) []byte {
	txid, ok := signedTxOf(body)
	if !ok {
		return body
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if h.o.Broadcast == nil {
		h.say(handle, txid[:8]+": an answer held on this host's broadcast, and this host has no Arcade: never released")
		<-ctx.Done()
		return body
	}
	taken, reason, ok := h.o.Broadcast.Taken(ctx, txid)
	if !ok || taken {
		return body
	}
	h.say(handle, fmt.Sprintf("%s: refused by Arcade (%s): the held answer is a refusal", txid[:8], reason))
	b, err := cbor.Encode(map[string]any{"ok": false, "reason": "rejected", "detail": reason})
	if err != nil {
		return body
	}
	return b
}

// signedTxOf (router.ts:241-247): the txid of the transaction a dag-cbor answer's `tx` holds; false for
// anything else. Transaction.fromBinary's reading: a raw transaction, no trailing bytes; the txid the
// hash of those bytes.
func signedTxOf(body []byte) (string, bool) {
	v, err := cbor.Decode(body)
	if err != nil {
		return "", false
	}
	m, _ := v.(map[string]any)
	tx, _ := m["tx"].([]byte)
	if len(tx) == 0 {
		return "", false
	}
	if !rawTx(tx) {
		return "", false
	}
	a := sha256.Sum256(tx)
	d := sha256.Sum256(a[:])
	for i, j := 0, len(d)-1; i < j; i, j = i+1, j-1 {
		d[i], d[j] = d[j], d[i]
	}
	return hex.EncodeToString(d[:]), true
}

// rawTx: whether b reads as Transaction.fromBinary reads a transaction (@bsv/sdk 2.8.6,
// Transaction.js:359-423): version, inputs, outputs, lock time, CompactSize counts in their canonical
// form (readVarIntNumStrict), every read within the bytes, an amount within 2^53 - 1, nothing after.
func rawTx(b []byte) bool {
	p := 0
	take := func(n uint64) bool {
		if uint64(len(b)-p) < n {
			return false
		}
		p += int(n)
		return true
	}
	varint := func() (uint64, bool) {
		if p >= len(b) {
			return 0, false
		}
		first := b[p]
		p++
		var n, min uint64
		var size int
		switch first {
		case 0xfd:
			size, min = 2, 0xfd
		case 0xfe:
			size, min = 4, 0x10000
		case 0xff:
			size, min = 8, 0x100000000
		default:
			return uint64(first), true
		}
		if len(b)-p < size {
			return 0, false
		}
		for i := size - 1; i >= 0; i-- {
			n = n<<8 | uint64(b[p+i])
		}
		p += size
		if n < min || n > 1<<53-1 {
			return 0, false
		}
		return n, true
	}
	if !take(4) {
		return false
	}
	ins, ok := varint()
	if !ok {
		return false
	}
	for i := uint64(0); i < ins; i++ {
		if !take(36) {
			return false
		}
		n, ok := varint()
		if !ok || !take(n) || !take(4) {
			return false
		}
	}
	outs, ok := varint()
	if !ok {
		return false
	}
	for i := uint64(0); i < outs; i++ {
		if len(b)-p < 8 {
			return false
		}
		var sats uint64
		for j := 7; j >= 0; j-- {
			sats = sats<<8 | uint64(b[p+j])
		}
		p += 8
		if sats > 1<<53-1 {
			return false
		}
		n, ok := varint()
		if !ok || !take(n) {
			return false
		}
	}
	return take(4) && p == len(b)
}

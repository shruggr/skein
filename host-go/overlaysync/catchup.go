package overlaysync

// The mined history (sync.ts:373-482): the locator, then the peer's admitted lists above the agreed
// height by ranges spread across the agreeing peers, each block checked against our chain state's
// header before any transaction is fetched; per block, each txid we do not list: held by the chain
// app → one proof, else fetched through the per-txid announced entry, block by block in height order.

import (
	"fmt"
	"math"
	"math/big"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"github.com/shruggr/skein/host-go/cbor"
	"github.com/shruggr/skein/host-go/internal/js"
)

// tipRef: the tip a beat named (height, anchor hex).
type tipRef struct {
	height float64
	anchor string
}

type rng struct {
	from, to float64
	peer     string
}

// catchUp: catch topic up from peer — the locator, then the pulls. tip: the tip its beat named (the
// ranges spread across the peers whose last beat names the same); nil (a start): that peer alone. →
// whether every range was taken.
func (s *Sync) catchUp(handle, app, topic, peer string, tip *tipRef) (bool, error) {
	mine, err := s.anchors(handle, app, topic, nil)
	if err != nil {
		return false, err
	}
	l, err := listOf(mine, "mine", "anchors", "map")
	if err != nil {
		return false, err
	}
	locator := make([]any, 0, len(l))
	for _, x := range l {
		if x == nil {
			return false, typeErrorRead(nil, "height")
		}
		h, err := jsonValue(prop(x, "height"))
		if err != nil {
			return false, err
		}
		a, ok := prop(x, "anchor").(string)
		if !ok {
			return false, bufferFromError(prop(x, "anchor"))
		}
		locator = append(locator, map[string]any{"height": h, "anchor": bufferFromHex(a)})
	}
	frame, err := locatorFrame(topic, locator)
	if err != nil {
		return false, err
	}
	answer, err := s.ask(handle, peer, "locator", topic, frame)
	if err != nil {
		return false, err
	}
	to, okT := jsNumber(prop(answer, "tipHeight"))
	genesis, okG := jsNumber(prop(answer, "genesisHeight"))
	if !okT || !okG {
		return true, nil
	}
	// The peer's numbers size the work below: each a height, the agreed one not above its tip.
	for _, k := range []string{"genesisHeight", "tipHeight", "agreedHeight"} {
		if v, ok := jsNumber(prop(answer, k)); ok && !isHeight(v) {
			return false, fmt.Errorf("%s: locator: %s %s is not a height", peer, k, jsNumString(v))
		}
	}
	agreed, okA := jsNumber(prop(answer, "agreedHeight"))
	if okA && agreed > to {
		return false, fmt.Errorf("%s: locator: agreedHeight %s is above tipHeight %s", peer, jsNumString(agreed), jsNumString(to))
	}
	from := genesis
	if okA {
		from = agreed + 1
	}
	if from > to {
		return true, nil
	}
	// No range planned above what we can check: our own header tip.
	top, err := s.headerTip(handle, from, to)
	if err != nil {
		return false, err
	}
	if top < from {
		s.say(handle, fmt.Sprintf("%s: no header of ours at %s yet: %s's %s..%s left for its next changed beat", topic, jsNumString(from), peer, jsNumString(from), jsNumString(to)))
		return false, nil
	}
	// The peers whose last beat has the same tip anchor: the ranges are spread across them.
	agreeing := []string{peer}
	if tip != nil {
		self := s.o.Self(handle)
		for _, b := range s.o.Beats(handle, topic+live) {
			if b.From == peer || b.From == self || s.isDropped(handle, b.From) {
				continue
			}
			t, ok := beatFields(b.Body, true)
			if !ok {
				continue
			}
			h, okh := jsNumber(prop(t.v, "tipHeight"))
			a, oka := jsBytes(prop(t.v, "tipAnchor"))
			if okh && h == tip.height && oka && fmt.Sprintf("%x", a) == tip.anchor {
				agreeing = append(agreeing, b.From)
			}
		}
	}
	s.say(handle, fmt.Sprintf("%s: agreed with %s through %s; pulling %s..%s from %d peer(s)", topic, peer, jsNumString(from-1), jsNumString(from), jsNumString(top), len(agreeing)))
	if top < to {
		s.say(handle, fmt.Sprintf("%s: no header of ours above %s yet: %s's %s..%s left for its next changed beat", topic, jsNumString(top), peer, jsNumString(top+1), jsNumString(to)))
	}
	span := float64(s.o.RangeHeights)
	if span == 0 {
		span = 1000
	}
	var ranges []rng
	for h, i := from, 0; h <= top; h, i = h+span, i+1 {
		ranges = append(ranges, rng{h, math.Min(top, h+span-1), agreeing[i%len(agreeing)]})
	}
	lists := make([][]any, len(ranges))
	failed := make([]bool, len(ranges))
	var wg sync.WaitGroup
	for i, r := range ranges {
		wg.Add(1)
		go func() {
			defer wg.Done()
			blocks, err := s.pullRange(handle, topic, r.peer, r.from, r.to)
			if err != nil {
				s.say(handle, fmt.Sprintf("%s: %s..%s from %s: %s", topic, jsNumString(r.from), jsNumString(r.to), r.peer, err))
				failed[i] = true
				return
			}
			lists[i] = blocks
		}()
	}
	wg.Wait()
	whole := top == to
	for i, r := range ranges {
		if failed[i] {
			whole = false
			continue
		}
		blocks := lists[i]
		ok, err := s.checked(handle, topic, r.peer, blocks)
		if err != nil {
			return false, err
		}
		if !ok {
			whole = false
			continue
		}
		ours, err := s.oursIn(handle, app, topic, r)
		if err != nil {
			return false, err
		}
		for _, b := range blocks {
			// A transaction the peer lists mined here and we do not list: held by the chain app → its
			// own path cut from the block's BUMP, one proof event; not held → fetched and submitted
			// through the announced entry. No wait for it to land.
			var mp *merklePath
			var lacking []any
			for _, t := range txidsOf(prop(b, "txids")) {
				if !ours[hashable(t)] {
					lacking = append(lacking, t)
				}
			}
			for _, t := range lacking {
				if s.isStopped() {
					return whole, nil
				}
				held, err := s.holdsTx(handle, t)
				if err != nil {
					return false, err
				}
				if held {
					var path []byte
					if mp == nil {
						bump, _ := prop(b, "bump").(string)
						mp, err = bumpFromHex(bump)
					}
					if err == nil {
						var c *merklePath
						if c, err = mp.cut(t); err == nil {
							path = c.toBinary()
						}
					}
					if err != nil {
						// The block checked: a path we fail to cut is not the peer lying. This one
						// skipped; the rest go on.
						s.say(handle, fmt.Sprintf("%s: %s's path at %s not cut (%s): skipped", topic, jsString(t), jsString(prop(b, "height")), err))
						continue
					}
					txid, _ := t.(string)
					if err := s.o.Proof(handle, txid, path); err != nil {
						s.say(handle, fmt.Sprintf("%s: %s's proof at %s: %s", topic, txid, jsString(prop(b, "height")), err))
					}
					continue
				}
				txid, _ := t.(string)
				if w := s.announce(handle, app, topic, txid, r.peer); w != nil {
					w()
				}
			}
		}
	}
	return whole, nil
}

// isHeight: a block height — an integer 0..2^32-1 (our headers are keyed by a u32).
func isHeight(v float64) bool { return v == math.Trunc(v) && v >= 0 && v <= math.MaxUint32 }

// headerTip: the highest height in from-1..to we hold a header for (the chain state's headers run
// unbroken up to its tip): to when we hold it (one read), else found by halving (at most 32 reads);
// from-1: none in the range.
func (s *Sync) headerTip(handle string, from, to float64) (float64, error) {
	h, err := s.header(handle, to)
	if err != nil {
		return 0, err
	}
	if h != nil {
		return to, nil
	}
	lo, hi := from-1, to
	for hi-lo > 1 {
		mid := lo + math.Floor((hi-lo)/2)
		h, err := s.header(handle, mid)
		if err != nil {
			return 0, err
		}
		if h != nil {
			lo = mid
		} else {
			hi = mid
		}
	}
	return lo, nil
}

// oursIn: the txids our overlay lists mined in r (fn `admitted`, every page).
func (s *Sync) oursIn(handle, app, topic string, r rng) (map[any]bool, error) {
	ours := map[any]bool{}
	h := r.from
	for {
		page, err := s.local(handle, app, "admitted", url.Values{"topic": {topic}, "fromHeight": {jsNumString(h)}, "toHeight": {jsNumString(r.to)}})
		if err != nil {
			return nil, err
		}
		if page == nil {
			return nil, typeErrorRead(nil, "blocks")
		}
		bl, ok := prop(page, "blocks").([]any)
		if !ok {
			return nil, fmt.Errorf("page.blocks is not iterable")
		}
		for _, b := range bl {
			if b == nil {
				return nil, typeErrorRead(nil, "txids")
			}
			ts, ok := prop(b, "txids").([]any)
			if !ok {
				return nil, fmt.Errorf("b.txids is not iterable")
			}
			for _, t := range ts {
				ours[hashable(t)] = true
			}
		}
		next, ok := jsNumber(prop(page, "nextHeight"))
		if !ok || next > r.to {
			return ours, nil
		}
		h = next
	}
}

// pullRange: the peer's admitted lists for from..to, every page.
func (s *Sync) pullRange(handle, topic, peer string, from, to float64) ([]any, error) {
	out := []any{}
	for h, more := from, true; more && h <= to; {
		frame, err := admittedFrame(topic, h, to)
		if err != nil {
			return nil, err
		}
		a, err := s.ask(handle, peer, "admitted", topic, frame)
		if err != nil {
			return nil, err
		}
		switch bl := prop(a, "blocks").(type) {
		case nil, undef:
		case []any:
			out = append(out, bl...)
		default:
			return nil, fmt.Errorf("Spread syntax requires ...iterable[Symbol.iterator] to be a function")
		}
		next, ok := jsNumber(prop(a, "nextHeight"))
		if ok && next <= h {
			return nil, fmt.Errorf("nextHeight does not advance")
		}
		// An integer, or the pages of one range are not bounded by its heights.
		if ok && !isHeight(next) {
			return nil, fmt.Errorf("nextHeight %s is not a height", jsNumString(next))
		}
		h, more = next, ok
	}
	return out, nil
}

// checked: each block against our headers before any transaction is fetched: its hash ours at its
// height, the BUMP at that height and every listed txid in it with our merkle root. A failure drops
// the peer; a height we hold no header for yet stops the range.
func (s *Sync) checked(handle, topic, peer string, blocks []any) (bool, error) {
	for _, b := range blocks {
		if b == nil {
			return false, typeErrorRead(nil, "height")
		}
		height := prop(b, "height")
		h, err := s.header(handle, height)
		if err != nil {
			return false, err
		}
		if h == nil {
			s.say(handle, fmt.Sprintf("%s: no header of ours at %s yet: %s's range left for its next changed beat", topic, jsString(height), peer))
			return false, nil
		}
		why, err := s.problem(handle, b)
		if err != nil {
			return false, err
		}
		if why == "" {
			continue
		}
		s.say(handle, fmt.Sprintf("%s: %s's list at %s: %s; peer dropped", topic, peer, jsString(height), why))
		s.mu.Lock()
		if s.dropped[handle] == nil {
			s.dropped[handle] = map[string]bool{}
		}
		s.dropped[handle][peer] = true
		s.mu.Unlock()
		return false, nil
	}
	return true, nil
}

func (s *Sync) problem(handle string, b any) (string, error) {
	height := prop(b, "height")
	h, err := s.header(handle, height)
	if err != nil {
		return "", err
	}
	if h == nil {
		return "no header of ours at that height", nil
	}
	if bh := prop(b, "blockHash"); bh != h.Hash {
		return fmt.Sprintf("block %s is not ours (%s)", jsString(bh), h.Hash), nil
	}
	tx := prop(b, "txids")
	switch x := tx.(type) {
	case undef, nil:
		return "", typeErrorRead(x, "length")
	case []any:
		if len(x) == 0 {
			return "no txids", nil
		}
	case string:
		if x == "" {
			return "no txids", nil
		}
	case []byte:
		if len(x) == 0 {
			return "no txids", nil
		}
	default:
		return "no txids", nil
	}
	bump, ok := prop(b, "bump").(string)
	if !ok {
		return "a BUMP that does not parse: Invalid hex string", nil
	}
	mp, err := bumpFromHex(bump)
	if err != nil {
		return "a BUMP that does not parse: " + err.Error(), nil
	}
	if bh, ok := jsNumber(height); !ok || bh != float64(mp.BlockHeight) {
		return fmt.Sprintf("a BUMP at %d", mp.BlockHeight), nil
	}
	for _, t := range txidsOf(tx) {
		ts, isStr := t.(string)
		root, err := mp.computeRoot(ts, isStr)
		if err != nil {
			return fmt.Sprintf("%s is not in its BUMP", jsString(t)), nil
		}
		if root != h.Root {
			return fmt.Sprintf("%s's root is not our header's", jsString(t)), nil
		}
	}
	return "", nil
}

// txidsOf: for-of over a block's txids (an array's elements; a string's characters; a byte array's
// numbers).
func txidsOf(v any) []any {
	switch x := v.(type) {
	case []any:
		return x
	case string:
		var out []any
		for _, r := range x {
			out = append(out, string(r))
		}
		return out
	case []byte:
		out := make([]any, len(x))
		for i, b := range x {
			out[i] = int64(b)
		}
		return out
	}
	return nil
}

// hashable: a value as a Set key (SameValueZero for the kinds a list carries; a number by its value
// whatever its CBOR or JSON form).
func hashable(v any) any {
	if f, ok := jsNumber(v); ok {
		return f
	}
	switch v.(type) {
	case string, bool, nil, undef:
		return v
	}
	return &v // an object: equal only to itself
}

// jsonValue: a JSON value as dag-cbor writes it (a number as jsNum; undefined refused).
func jsonValue(v any) (any, error) {
	switch x := v.(type) {
	case undef:
		return nil, fmt.Errorf("`undefined` is not supported by the IPLD Data Model and cannot be encoded")
	case float64:
		return jsNum(x), nil
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			var err error
			if out[i], err = jsonValue(e); err != nil {
				return nil, err
			}
		}
		return out, nil
	case map[string]any:
		out := map[string]any{}
		for k, e := range x {
			var err error
			if out[k], err = jsonValue(e); err != nil {
				return nil, err
			}
		}
		return out, nil
	}
	return v, nil
}

// bufferFromError: Buffer.from(x, "hex") refusing x that is no string.
func bufferFromError(x any) error {
	const pre = "The first argument must be of type string or an instance of Buffer, ArrayBuffer, or Array or an Array-like Object. Received "
	switch v := x.(type) {
	case undef:
		return fmt.Errorf("%sundefined", pre)
	case nil:
		return fmt.Errorf("%snull", pre)
	case float64:
		return fmt.Errorf("%stype number (%s)", pre, jsNumString(v))
	case int64:
		return fmt.Errorf("%stype number (%d)", pre, v)
	case bool:
		return fmt.Errorf("%stype boolean (%t)", pre, v)
	}
	return fmt.Errorf("%san instance of Object", pre)
}

// ---------------------------------------------------------------- the chain state's reads

// chainHeader: the router's `header` (router.ts:397-402) — the instance's set (none: no header), then
// ChainHeader at the height as Buffer.writeUInt32BE takes it.
func (s *Sync) chainHeader(handle string, height any) (*Header, error) {
	if s.o.Read == nil {
		return nil, nil
	}
	g, err := s.o.Read(handle)
	if err != nil || g == nil {
		return nil, err
	}
	n, err := uint32Of(height)
	if err != nil {
		return nil, err
	}
	h, ok, err := ChainHeader(g, n)
	if err != nil || !ok {
		return nil, err
	}
	return &h, nil
}

// chainHolds: the router's `holdsTx` (router.ts:390-395).
func (s *Sync) chainHolds(handle string, txid any) (bool, error) {
	if s.o.Read == nil {
		return false, nil
	}
	g, err := s.o.Read(handle)
	if err != nil || g == nil {
		return false, err
	}
	t, ok := txid.(string)
	if !ok {
		return false, bufferFromError(txid)
	}
	return ChainHolds(g, t)
}

// uint32Of: Buffer.prototype.writeUInt32BE's reading of a value (`+value`; NaN writes 0; out of
// [0, 2^32-1] refused with Node's text).
func uint32Of(v any) (uint32, error) {
	f, err := toNumber(v)
	if err != nil {
		return 0, err
	}
	if math.IsNaN(f) {
		return 0, nil
	}
	if f > math.MaxUint32 || f < 0 {
		received := jsNumString(f)
		if f == math.Trunc(f) && math.Abs(f) > 1<<32 && !math.IsInf(f, 0) {
			received = numericalSeparator(received)
		}
		return 0, fmt.Errorf("The value of \"value\" is out of range. It must be >= 0 and <= 4294967295. Received %s", received)
	}
	return uint32(math.Trunc(f)), nil
}

// toNumber: JavaScript's unary + over a decoded value (a BigInt refused, as `+` refuses it).
func toNumber(v any) (float64, error) {
	if f, ok := jsNumber(v); ok {
		return f, nil
	}
	switch x := v.(type) {
	case nil:
		return 0, nil
	case bool:
		if x {
			return 1, nil
		}
		return 0, nil
	case int64, uint64, fmt.Stringer:
		if _, cid := v.(cbor.CID); !cid {
			return 0, fmt.Errorf("Cannot convert a BigInt value to a number")
		}
		return stringToNumber(jsString(v)), nil
	case string:
		return stringToNumber(x), nil
	case []any, []byte:
		return stringToNumber(jsString(v)), nil
	}
	return math.NaN(), nil
}

var decimalLiteral = regexp.MustCompile(`^[+-]?([0-9]+\.?[0-9]*|\.[0-9]+)([eE][+-]?[0-9]+)?$`)

// stringToNumber: JavaScript's StringToNumber.
func stringToNumber(s string) float64 {
	t := js.Trim(s)
	if t == "" {
		return 0
	}
	switch t {
	case "Infinity", "+Infinity":
		return math.Inf(1)
	case "-Infinity":
		return math.Inf(-1)
	}
	if len(t) > 2 && t[0] == '0' {
		base := 0
		switch t[1] {
		case 'x', 'X':
			base = 16
		case 'o', 'O':
			base = 8
		case 'b', 'B':
			base = 2
		}
		if base != 0 {
			n, ok := new(big.Int).SetString(t[2:], base)
			if !ok || strings.ContainsAny(t[2:], "_+-") {
				return math.NaN()
			}
			f, _ := new(big.Float).SetInt(n).Float64()
			return f
		}
	}
	if !decimalLiteral.MatchString(t) {
		return math.NaN()
	}
	f, _ := strconv.ParseFloat(t, 64) // an overflow gives ±Inf, as JavaScript does
	return f
}

// numericalSeparator: Node's addNumericalSeparator (groups of three from the right, "_").
func numericalSeparator(s string) string {
	i := len(s)
	start := 0
	if s[0] == '-' {
		start = 1
	}
	res := ""
	for ; i >= start+4; i -= 3 {
		res = "_" + s[i-3:i] + res
	}
	return s[:i] + res
}

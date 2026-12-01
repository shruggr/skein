package images

// JavaScript's JSON as the Node loader uses it: JSON.parse into values that keep an object's key
// order (JS own-property order: array-index keys ascending, then the others in insertion order; a
// key given twice keeps its first place and its last value), JSON.stringify of them (compact, and
// with an indent of 2 for the merged etc/apps.json, boot.ts:422), JS number text, String(x), the
// WHATWG UTF-8 decoding Buffer.toString("utf8") and TextDecoder do, and the turn of a JSON value
// into the value @ipld/dag-cbor encodes (a safe integer is an integer, any other number a float).
//
// A JSON value here is nil, bool, float64, string, []any or *jsObj. Values decoded from dag-cbor
// (map[string]any, int64, cbor.CID, []byte) are read by the same helpers.

import (
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/shruggr/skein/host-go/cbor"
)

// jsObj is a JS object from JSON.parse (or built by the loader): its keys in own-property order.
type jsObj struct {
	keys []string
	m    map[string]any
}

func newObj() *jsObj { return &jsObj{m: map[string]any{}} }

func (o *jsObj) get(k string) (any, bool) {
	if o == nil {
		return nil, false
	}
	v, ok := o.m[k]
	return v, ok
}

// set keeps an existing key's place (as an assignment to an own property does).
func (o *jsObj) set(k string, v any) {
	if _, ok := o.m[k]; !ok {
		o.keys = append(o.keys, k)
	}
	o.m[k] = v
}

func (o *jsObj) del(k string) {
	if _, ok := o.m[k]; !ok {
		return
	}
	delete(o.m, k)
	for i, x := range o.keys {
		if x == k {
			o.keys = append(o.keys[:i:i], o.keys[i+1:]...)
			break
		}
	}
}

// Keys in JS own-property order: canonical array indices (< 2^32-1) ascending, then insertion order.
func (o *jsObj) Keys() []string {
	if o == nil {
		return nil
	}
	var idx []string
	var rest []string
	for _, k := range o.keys {
		if isArrayIndex(k) {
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
	return append(idx, rest...)
}

// clone is `{...o}`: a shallow copy.
func (o *jsObj) clone() *jsObj {
	c := newObj()
	for _, k := range o.Keys() {
		c.set(k, o.m[k])
	}
	return c
}

func isArrayIndex(k string) bool {
	if k == "" || len(k) > 10 || (len(k) > 1 && k[0] == '0') {
		return false
	}
	n, err := strconv.ParseUint(k, 10, 64)
	return err == nil && n < 4294967295
}

// ---------------------------------------------------------------- reading values of either kind

// field is v[k] when v is an object (a JSON object or a decoded dag-cbor map).
func field(v any, k string) (any, bool) {
	switch x := v.(type) {
	case *jsObj:
		return x.get(k)
	case map[string]any:
		y, ok := x[k]
		return y, ok
	}
	return nil, false
}

// isMap is manifest.ts isMap: an object that is not an array (nor bytes, which the loader never meets as a map).
func isMap(v any) bool {
	switch x := v.(type) {
	case *jsObj:
		return x != nil
	case map[string]any:
		return x != nil
	}
	return false
}

// keysOf is Object.keys: a JSON object's order, a decoded dag-cbor map's (DAG-CBOR order: length, then bytes).
func keysOf(v any) []string {
	switch x := v.(type) {
	case *jsObj:
		return x.Keys()
	case map[string]any:
		ks := make([]string, 0, len(x))
		for k := range x {
			ks = append(ks, k)
		}
		sortCborKeys(ks)
		return ks
	}
	return nil
}

func sortCborKeys(ks []string) {
	sort.Slice(ks, func(i, j int) bool {
		if len(ks[i]) != len(ks[j]) {
			return len(ks[i]) < len(ks[j])
		}
		return ks[i] < ks[j]
	})
}

func str(v any) (string, bool) { s, ok := v.(string); return s, ok }

// ---------------------------------------------------------------- JSON.parse

type jsonParser struct {
	s   []byte
	pos int
}

// ParseJSON is JSON.parse(text) into the values the loader reads (an object keeps its key order, a
// number is a float64). Its syntax-error texts are Go's own (V8's are engine texts).
func ParseJSON(text string) (any, error) { return parseJSON(text) }

func parseJSON(text string) (any, error) {
	p := &jsonParser{s: []byte(text)}
	p.ws()
	v, err := p.value(0)
	if err != nil {
		return nil, err
	}
	p.ws()
	if p.pos != len(p.s) {
		return nil, p.fail("unexpected non-whitespace character after JSON")
	}
	return v, nil
}

func (p *jsonParser) fail(what string) error {
	if p.pos >= len(p.s) {
		return errors.New("Unexpected end of JSON input")
	}
	return fmt.Errorf("%s at position %d", what, utf16Len(string(p.s[:p.pos])))
}

func (p *jsonParser) ws() {
	for p.pos < len(p.s) {
		switch p.s[p.pos] {
		case ' ', '\t', '\n', '\r':
			p.pos++
		default:
			return
		}
	}
}

func (p *jsonParser) value(depth int) (any, error) {
	if p.pos >= len(p.s) {
		return nil, p.fail("")
	}
	switch c := p.s[p.pos]; {
	case c == '{':
		p.pos++
		o := newObj()
		p.ws()
		if p.pos < len(p.s) && p.s[p.pos] == '}' {
			p.pos++
			return o, nil
		}
		for {
			p.ws()
			if p.pos >= len(p.s) || p.s[p.pos] != '"' {
				return nil, p.fail("expected property name or '}'")
			}
			k, err := p.str()
			if err != nil {
				return nil, err
			}
			p.ws()
			if p.pos >= len(p.s) || p.s[p.pos] != ':' {
				return nil, p.fail("expected ':' after property name")
			}
			p.pos++
			p.ws()
			v, err := p.value(depth + 1)
			if err != nil {
				return nil, err
			}
			o.set(k, v)
			p.ws()
			if p.pos < len(p.s) && p.s[p.pos] == ',' {
				p.pos++
				continue
			}
			if p.pos < len(p.s) && p.s[p.pos] == '}' {
				p.pos++
				return o, nil
			}
			return nil, p.fail("expected ',' or '}' after property value")
		}
	case c == '[':
		p.pos++
		a := []any{}
		p.ws()
		if p.pos < len(p.s) && p.s[p.pos] == ']' {
			p.pos++
			return a, nil
		}
		for {
			p.ws()
			v, err := p.value(depth + 1)
			if err != nil {
				return nil, err
			}
			a = append(a, v)
			p.ws()
			if p.pos < len(p.s) && p.s[p.pos] == ',' {
				p.pos++
				continue
			}
			if p.pos < len(p.s) && p.s[p.pos] == ']' {
				p.pos++
				return a, nil
			}
			return nil, p.fail("expected ',' or ']' after array element")
		}
	case c == '"':
		return p.str()
	case c == 't':
		return p.word("true", true)
	case c == 'f':
		return p.word("false", false)
	case c == 'n':
		return p.word("null", nil)
	case c == '-' || (c >= '0' && c <= '9'):
		return p.num()
	}
	return nil, p.fail(fmt.Sprintf("unexpected token %q", rune(p.s[p.pos])))
}

func (p *jsonParser) word(w string, v any) (any, error) {
	if strings.HasPrefix(string(p.s[p.pos:]), w) {
		p.pos += len(w)
		return v, nil
	}
	return nil, p.fail("unexpected token")
}

func (p *jsonParser) num() (any, error) {
	start := p.pos
	if p.s[p.pos] == '-' {
		p.pos++
	}
	digits := func() int {
		n := 0
		for p.pos < len(p.s) && p.s[p.pos] >= '0' && p.s[p.pos] <= '9' {
			p.pos++
			n++
		}
		return n
	}
	if p.pos < len(p.s) && p.s[p.pos] == '0' {
		p.pos++
	} else if digits() == 0 {
		return nil, p.fail("no number after minus sign")
	}
	if p.pos < len(p.s) && p.s[p.pos] == '.' {
		p.pos++
		if digits() == 0 {
			return nil, p.fail("unterminated fractional number")
		}
	}
	if p.pos < len(p.s) && (p.s[p.pos] == 'e' || p.s[p.pos] == 'E') {
		p.pos++
		if p.pos < len(p.s) && (p.s[p.pos] == '+' || p.s[p.pos] == '-') {
			p.pos++
		}
		if digits() == 0 {
			return nil, p.fail("exponent part is missing a number")
		}
	}
	f, err := strconv.ParseFloat(string(p.s[start:p.pos]), 64)
	if err != nil && !errors.Is(err, strconv.ErrRange) {
		return nil, p.fail("bad number")
	}
	return f, nil // out of range: ±Infinity or 0, as JS reads it
}

func (p *jsonParser) str() (string, error) {
	p.pos++ // the quote
	var b strings.Builder
	for {
		if p.pos >= len(p.s) {
			return "", p.fail("unterminated string")
		}
		c := p.s[p.pos]
		switch {
		case c == '"':
			p.pos++
			return b.String(), nil
		case c < 0x20:
			return "", p.fail("bad control character in string literal")
		case c == '\\':
			p.pos++
			if p.pos >= len(p.s) {
				return "", p.fail("unterminated string")
			}
			e := p.s[p.pos]
			p.pos++
			switch e {
			case '"', '\\', '/':
				b.WriteByte(e)
			case 'b':
				b.WriteByte('\b')
			case 'f':
				b.WriteByte('\f')
			case 'n':
				b.WriteByte('\n')
			case 'r':
				b.WriteByte('\r')
			case 't':
				b.WriteByte('\t')
			case 'u':
				r, ok := p.hex4()
				if !ok {
					return "", p.fail("bad Unicode escape")
				}
				if utf16.IsSurrogate(r) && r < 0xdc00 && p.pos+6 <= len(p.s) && p.s[p.pos] == '\\' && p.s[p.pos+1] == 'u' {
					save := p.pos
					p.pos += 2
					if r2, ok := p.hex4(); ok && r2 >= 0xdc00 && r2 <= 0xdfff {
						b.WriteRune(utf16.DecodeRune(r, r2))
						continue
					}
					p.pos = save
				}
				// A lone surrogate: dag-cbor (TextEncoder) writes it as U+FFFD; so is it held here.
				b.WriteRune(r)
			default:
				p.pos--
				return "", p.fail("bad escaped character")
			}
		default:
			b.WriteByte(c)
			p.pos++
		}
	}
}

func (p *jsonParser) hex4() (rune, bool) {
	if p.pos+4 > len(p.s) {
		return 0, false
	}
	n, err := strconv.ParseUint(string(p.s[p.pos:p.pos+4]), 16, 32)
	if err != nil {
		return 0, false
	}
	p.pos += 4
	return rune(n), true
}

// ---------------------------------------------------------------- JSON.stringify

// stringify is JSON.stringify(v) (indent "" compact, or "  "). ok false: undefined (no value).
func stringify(v any, indent string) string {
	var b strings.Builder
	writeJSON(&b, v, indent, "")
	return b.String()
}

func writeJSON(b *strings.Builder, v any, indent, cur string) {
	switch x := v.(type) {
	case nil:
		b.WriteString("null")
	case bool:
		if x {
			b.WriteString("true")
		} else {
			b.WriteString("false")
		}
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			b.WriteString("null")
		} else {
			b.WriteString(jsNumber(x))
		}
	case int64:
		b.WriteString(jsNumber(float64(x)))
	case int:
		b.WriteString(jsNumber(float64(x)))
	case string:
		writeJSONString(b, x)
	case []any:
		if len(x) == 0 {
			b.WriteString("[]")
			return
		}
		inner := cur + indent
		b.WriteByte('[')
		for i, e := range x {
			if i > 0 {
				b.WriteByte(',')
			}
			if indent != "" {
				b.WriteString("\n" + inner)
			}
			writeJSON(b, e, indent, inner)
		}
		if indent != "" {
			b.WriteString("\n" + cur)
		}
		b.WriteByte(']')
	case *jsObj, map[string]any:
		ks := keysOf(x)
		if len(ks) == 0 {
			b.WriteString("{}")
			return
		}
		inner := cur + indent
		b.WriteByte('{')
		for i, k := range ks {
			if i > 0 {
				b.WriteByte(',')
			}
			if indent != "" {
				b.WriteString("\n" + inner)
			}
			writeJSONString(b, k)
			b.WriteByte(':')
			if indent != "" {
				b.WriteByte(' ')
			}
			e, _ := field(x, k)
			writeJSON(b, e, indent, inner)
		}
		if indent != "" {
			b.WriteString("\n" + cur)
		}
		b.WriteByte('}')
	case cbor.CID:
		// a CID's toJSON: {"/": "<base32>"}
		b.WriteString(`{"/":`)
		writeJSONString(b, x.String())
		b.WriteByte('}')
	case []byte:
		// a Uint8Array: {"0": n, …}
		o := newObj()
		for i, c := range x {
			o.set(strconv.Itoa(i), float64(c))
		}
		writeJSON(b, o, indent, cur)
	default:
		b.WriteString("null")
	}
}

// writeJSONString is JSON.stringify of a string (well-formed: the escapes JS writes, nothing else).
func writeJSONString(b *strings.Builder, s string) {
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
				fmt.Fprintf(b, `\u%04x`, r)
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
}

// jsonText is JSON.stringify(v) as a template literal prints it ("undefined" when absent).
func jsonText(v any, present bool) string {
	if !present {
		return "undefined"
	}
	return stringify(v, "")
}

// jsNumber is Number.prototype.toString() (ECMA-262 Number::toString, radix 10).
func jsNumber(f float64) string {
	if f == 0 {
		return "0"
	}
	if math.IsNaN(f) {
		return "NaN"
	}
	if math.IsInf(f, 1) {
		return "Infinity"
	}
	if math.IsInf(f, -1) {
		return "-Infinity"
	}
	sign := ""
	if f < 0 {
		sign = "-"
		f = -f
	}
	e := strconv.FormatFloat(f, 'e', -1, 64) // d.ddddde±xx, shortest round trip
	mant, exp, _ := strings.Cut(e, "e")
	digits := strings.Replace(mant, ".", "", 1)
	x, _ := strconv.Atoi(exp)
	k := len(digits)
	n := x + 1
	switch {
	case k <= n && n <= 21:
		return sign + digits + strings.Repeat("0", n-k)
	case 0 < n && n <= 21:
		return sign + digits[:n] + "." + digits[n:]
	case -6 < n && n <= 0:
		return sign + "0." + strings.Repeat("0", -n) + digits
	}
	es := "+"
	if n-1 < 0 {
		es = "-"
	}
	ae := n - 1
	if ae < 0 {
		ae = -ae
	}
	if k == 1 {
		return sign + digits + "e" + es + strconv.Itoa(ae)
	}
	return sign + digits[:1] + "." + digits[1:] + "e" + es + strconv.Itoa(ae)
}

// jsString is String(v) for the values rows and manifests hold.
func jsString(v any, present bool) string {
	if !present {
		return "undefined"
	}
	switch x := v.(type) {
	case nil:
		return "null"
	case string:
		return x
	case bool:
		if x {
			return "true"
		}
		return "false"
	case float64:
		return jsNumber(x)
	case int64:
		return strconv.FormatInt(x, 10)
	case []any:
		parts := make([]string, len(x))
		for i, e := range x {
			if e != nil {
				parts[i] = jsString(e, true)
			}
		}
		return strings.Join(parts, ",")
	case cbor.CID:
		return x.String()
	case []byte:
		parts := make([]string, len(x))
		for i, c := range x {
			parts[i] = strconv.Itoa(int(c))
		}
		return strings.Join(parts, ",")
	}
	return "[object Object]"
}

// ---------------------------------------------------------------- to dag-cbor values

const maxSafe = 1<<53 - 1

// plain turns a JSON value into what @ipld/dag-cbor encodes for it: an object a map, a number that
// is a safe integer an int64 (cborg; -0 is 0), any other a float64.
func plain(v any) any {
	switch x := v.(type) {
	case *jsObj:
		m := make(map[string]any, len(x.m))
		for k, e := range x.m {
			m[k] = plain(e)
		}
		return m
	case map[string]any:
		m := make(map[string]any, len(x))
		for k, e := range x {
			m[k] = plain(e)
		}
		return m
	case []any:
		a := make([]any, len(x))
		for i, e := range x {
			a[i] = plain(e)
		}
		return a
	case float64:
		if x == math.Trunc(x) && math.Abs(x) <= maxSafe {
			return int64(x)
		}
		return x
	}
	return v
}

// roundTrip is JSON.parse(JSON.stringify(v)) for the loader's values (plan.ts:224): what is JSON
// stays as it is; Go values given by a caller (an app's config at birth) become what JS would hold.
func roundTrip(v any) any {
	switch x := v.(type) {
	case nil, bool, string:
		return x
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return nil
		}
		return x
	case int:
		return float64(x)
	case int64:
		return float64(x)
	case uint64:
		return float64(x)
	case int32:
		return float64(x)
	case uint32:
		return float64(x)
	case float32:
		return float64(x)
	case []any:
		a := make([]any, len(x))
		for i, e := range x {
			a[i] = roundTrip(e)
		}
		return a
	case []string:
		a := make([]any, len(x))
		for i, e := range x {
			a[i] = e
		}
		return a
	case *jsObj:
		o := newObj()
		for _, k := range x.Keys() {
			o.set(k, roundTrip(x.m[k]))
		}
		return o
	case map[string]any:
		o := newObj()
		for _, k := range keysOf(x) {
			o.set(k, roundTrip(x[k]))
		}
		return o
	case cbor.CID:
		o := newObj()
		o.set("/", x.String())
		return o
	case []byte:
		o := newObj()
		for i, c := range x {
			o.set(strconv.Itoa(i), float64(c))
		}
		return o
	}
	return nil
}

// ---------------------------------------------------------------- text

// decodeUTF8 is WHATWG UTF-8 decode (Buffer.toString("utf8"), TextDecoder): each maximal subpart of
// an ill-formed sequence is one U+FFFD. bom: strip a leading byte-order mark (TextDecoder does,
// Buffer.toString does not).
func decodeUTF8(b []byte, bom bool) string {
	if bom && len(b) >= 3 && b[0] == 0xef && b[1] == 0xbb && b[2] == 0xbf {
		b = b[3:]
	}
	if utf8.Valid(b) {
		return string(b)
	}
	var out strings.Builder
	need, seen := 0, 0
	var cp rune
	lower, upper := byte(0x80), byte(0xbf)
	for i := 0; i < len(b); {
		c := b[i]
		if need == 0 {
			switch {
			case c <= 0x7f:
				out.WriteByte(c)
			case c >= 0xc2 && c <= 0xdf:
				need, cp = 1, rune(c&0x1f)
			case c >= 0xe0 && c <= 0xef:
				if c == 0xe0 {
					lower = 0xa0
				}
				if c == 0xed {
					upper = 0x9f
				}
				need, cp = 2, rune(c&0xf)
			case c >= 0xf0 && c <= 0xf4:
				if c == 0xf0 {
					lower = 0x90
				}
				if c == 0xf4 {
					upper = 0x8f
				}
				need, cp = 3, rune(c&0x7)
			default:
				out.WriteRune(utf8.RuneError)
			}
			i++
			continue
		}
		if c < lower || c > upper {
			need, seen, cp = 0, 0, 0
			lower, upper = 0x80, 0xbf
			out.WriteRune(utf8.RuneError)
			continue // the byte is read again
		}
		lower, upper = 0x80, 0xbf
		cp = cp<<6 | rune(c&0x3f)
		seen++
		i++
		if seen == need {
			out.WriteRune(cp)
			need, seen, cp = 0, 0, 0
		}
	}
	if need != 0 {
		out.WriteRune(utf8.RuneError)
	}
	return out.String()
}

// utf16Len is a string's .length.
func utf16Len(s string) int {
	n := 0
	for _, r := range s {
		if r >= 0x10000 {
			n += 2
		} else {
			n++
		}
	}
	return n
}

// lessUTF16 is JS's default sort order of strings (UTF-16 code units).
func lessUTF16(a, b string) bool {
	ua, ub := utf16.Encode([]rune(a)), utf16.Encode([]rune(b))
	for i := 0; i < len(ua) && i < len(ub); i++ {
		if ua[i] != ub[i] {
			return ua[i] < ub[i]
		}
	}
	return len(ua) < len(ub)
}

// jsSpace is JS RegExp \s.
func jsSpace(r rune) bool {
	switch r {
	case '\t', '\n', '\v', '\f', '\r', ' ', 0xa0, 0x1680, 0x2028, 0x2029, 0x202f, 0x205f, 0x3000, 0xfeff:
		return true
	}
	return r >= 0x2000 && r <= 0x200a
}

// jsTrim is String.prototype.trim.
func jsTrim(s string) string { return strings.TrimFunc(s, jsSpace) }

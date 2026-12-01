package headers

// headers-source.ts:31-83: the header forms an SSE event carries (hex, JSON with header/raw/hex,
// chaintracks' fields, a list of those) and the history endpoint beside a chaintracks tip stream.

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/shruggr/skein/host-go/door"
)

const size = 80

var zero = strings.Repeat("0", 64)

var (
	hex160 = regexp.MustCompile(`^[0-9a-fA-F]{160}$`)
	hex64  = regexp.MustCompile(`^[0-9a-fA-F]{64}$`)
	tipEnd = regexp.MustCompile(`/tip/stream/?$`)
)

// HeaderOfFields: the 80 bytes of a header given as chaintracks' JSON fields (Arcade's tip stream) —
// version, previousHash, merkleRoot (display order: reversed into raw), time, bits, nonce — and, with
// `hash`, checked against their sha256d (:31-46). ok false: not that form. A `hash` that does not
// match: (nil, an error saying so, true).
//
// Misfit M5 (plan-go-host-g1-g2.md M5): `version` is the header's int32 — a negative one is taken
// (written as its two's complement) where Node's u32 check drops the header; the instance's chain code
// judges the header, not the source. Every value Node takes is taken alike.
func HeaderOfFields(o map[string]any) ([]byte, error, bool) {
	ver, okv := intIn(o["version"], -(1 << 31), 0xffffffff)
	prev, okp := hashField(o["previousHash"])
	root, okr := hashField(o["merkleRoot"])
	tm, okt := intIn(o["time"], 0, 0xffffffff)
	bits, okb := intIn(o["bits"], 0, 0xffffffff)
	nonce, okn := intIn(o["nonce"], 0, 0xffffffff)
	if !okv || !okp || !okr || !okt || !okb || !okn {
		return nil, nil, false
	}
	raw := make([]byte, 0, size)
	raw = binary.LittleEndian.AppendUint32(raw, uint32(ver))
	raw = append(raw, reverse(prev)...)
	raw = append(raw, reverse(root)...)
	raw = binary.LittleEndian.AppendUint32(raw, uint32(tm))
	raw = binary.LittleEndian.AppendUint32(raw, uint32(bits))
	raw = binary.LittleEndian.AppendUint32(raw, uint32(nonce))
	if h, has := o["hash"]; has {
		want := hashOf(raw)
		if s, isStr := h.(string); !isStr || strings.ToLower(s) != want {
			height := "?"
			if x, ok := o["height"]; ok && x != nil {
				height = jsString(x)
			}
			return nil, fmt.Errorf("header %s: its hash %s is not its fields' (%s): dropped", height, jsString(h), want), true
		}
	}
	return raw, nil, true
}

// HeadersOf: the header bytes out of one SSE event's data (:53-72): hex, JSON with header/raw/hex,
// chaintracks' fields (HeaderOfFields), or an array of those (or {headers: [...]}). A header whose
// `hash` is not its fields' is left out, and drop told why.
func HeadersOf(data string, drop func(string)) [][]byte {
	t := jsTrim(data)
	if hex160.MatchString(t) {
		b, _ := hex.DecodeString(t)
		return [][]byte{b}
	}
	v, err := parseJSON([]byte(t))
	if err != nil {
		return [][]byte{}
	}
	one := func(x any) []byte {
		if s, ok := x.(string); ok {
			return hexHeader(s)
		}
		var o map[string]any
		switch y := x.(type) {
		case map[string]any:
			o = y
		case []any:
			o = map[string]any{} // an array: an object with none of the fields
		default:
			return nil
		}
		for _, k := range []string{"header", "raw", "hex"} {
			if h := hexHeader(o[k]); h != nil {
				return h
			}
		}
		raw, ferr, _ := HeaderOfFields(o)
		if ferr != nil {
			if drop != nil {
				drop(ferr.Error())
			}
			return nil
		}
		return raw
	}
	var list []any
	switch y := v.(type) {
	case []any:
		list = y
	case map[string]any:
		if hs, ok := y["headers"].([]any); ok {
			list = hs
		} else {
			list = []any{v}
		}
	default:
		list = []any{v}
	}
	out := [][]byte{}
	for _, x := range list {
		if h := one(x); h != nil {
			out = append(out, h)
		}
	}
	return out
}

// HistoryOf: the history endpoint beside a chaintracks tip stream (`…/tip/stream` → `…/headers`, the
// query dropped), if the URL is one (:76-83).
func HistoryOf(feed string) (string, bool) {
	u, err := url.Parse(feed)
	if err != nil || u.Scheme == "" || (u.Host == "" && u.Opaque != "") {
		return "", false
	}
	u.Scheme = strings.ToLower(u.Scheme)
	u.Host = strings.ToLower(u.Host)
	if p := u.Port(); (p == "80" && (u.Scheme == "http" || u.Scheme == "ws")) || (p == "443" && (u.Scheme == "https" || u.Scheme == "wss")) {
		u.Host = strings.TrimSuffix(u.Host, ":"+p)
	}
	path := u.EscapedPath()
	if path == "" {
		path = "/"
	}
	if !tipEnd.MatchString(path) {
		return "", false
	}
	path = tipEnd.ReplaceAllString(path, "/headers")
	if p, err := url.PathUnescape(path); err == nil {
		u.Path, u.RawPath = p, path
	}
	u.RawQuery, u.ForceQuery = "", false
	return u.String(), true
}

// ---------------------------------------------------------------- helpers

func hexHeader(x any) []byte {
	s, ok := x.(string)
	if !ok || !hex160.MatchString(s) {
		return nil
	}
	b, _ := hex.DecodeString(s)
	return b
}

func hashField(x any) ([]byte, bool) {
	s, ok := x.(string)
	if !ok || !hex64.MatchString(s) {
		return nil, false
	}
	b, _ := hex.DecodeString(s)
	return b, true
}

// intIn: a JSON number that is an integer in [lo, hi].
func intIn(x any, lo, hi int64) (int64, bool) {
	switch n := x.(type) {
	case int64:
		return n, n >= lo && n <= hi
	case float64:
		if n != math.Trunc(n) || n < float64(lo) || n > float64(hi) {
			return 0, false
		}
		return int64(n), true
	}
	return 0, false
}

func reverse(b []byte) []byte {
	out := make([]byte, len(b))
	for i := range b {
		out[len(b)-1-i] = b[i]
	}
	return out
}

func sha256d(b []byte) []byte {
	a := sha256.Sum256(b)
	c := sha256.Sum256(a[:])
	return c[:]
}

// hashOf: a header's hash, display hex (teranode.ts:99).
func hashOf(raw []byte) string { return hex.EncodeToString(reverse(sha256d(raw))) }

// prevOf: a header's parent's hash, display hex (teranode.ts:101).
func prevOf(raw []byte) string { return hex.EncodeToString(reverse(raw[4:36])) }

// parseJSON is JSON.parse: a number is a JavaScript number (an int64 when it is an integer a double
// holds exactly, |n| ≤ 2^53-1; else a float64).
func parseJSON(b []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	var more any
	if err := dec.Decode(&more); !errors.Is(err, io.EOF) {
		return nil, errors.New("trailing data")
	}
	return jsNumbers(v), nil
}

func jsNumbers(v any) any {
	switch x := v.(type) {
	case json.Number:
		f, _ := strconv.ParseFloat(string(x), 64)
		if f == math.Trunc(f) && math.Abs(f) <= 1<<53-1 {
			return int64(f)
		}
		return f
	case map[string]any:
		for k, y := range x {
			x[k] = jsNumbers(y)
		}
	case []any:
		for i, y := range x {
			x[i] = jsNumbers(y)
		}
	}
	return v
}

// jsString is JavaScript's String(v) for a JSON value.
func jsString(v any) string {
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
	case int64:
		return strconv.FormatInt(x, 10)
	case float64:
		switch {
		case math.IsInf(x, 1):
			return "Infinity"
		case math.IsInf(x, -1):
			return "-Infinity"
		}
		return string(door.Stringify(x))
	case []any:
		parts := make([]string, len(x))
		for i, y := range x {
			if y != nil {
				parts[i] = jsString(y)
			}
		}
		return strings.Join(parts, ",")
	}
	return "[object Object]"
}

// jsTrim is String.prototype.trim: WhiteSpace and LineTerminator code points off both ends.
func jsTrim(s string) string {
	return strings.TrimFunc(s, func(r rune) bool {
		switch r {
		case '\t', '\n', '\v', '\f', '\r', ' ', 0xA0, 0x1680, 0x2028, 0x2029, 0x202F, 0x205F, 0x3000, 0xFEFF:
			return true
		}
		return r >= 0x2000 && r <= 0x200A
	})
}

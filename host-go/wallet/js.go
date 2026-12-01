package wallet

// JavaScript's string rules, where the Node host's answer depends on them: TextDecoder (WHATWG
// UTF-8, the BOM dropped), String.prototype.trim and toLowerCase, a string's length in UTF-16
// units, and the order an object's own keys come back in. @bsv/sdk 2.8.6 is written over these;
// a Go answer equal to its answer byte for byte has to be written over them too.

import (
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
)

// The message V8's TextDecoder (fatal) throws on bytes that are not UTF-8.
const msgNotUTF8 = "The encoded data was not valid for encoding utf-8"

// decodeStrict is `new TextDecoder('utf-8', {fatal: true}).decode(b)` (@bsv/sdk toUTF8Strict): the
// text, a leading byte-order mark dropped; not UTF-8 → the TypeError's message. Go's utf8.Valid
// accepts exactly WHATWG's well-formed UTF-8 (no surrogates, no overlong forms, ≤ U+10FFFF).
func decodeStrict(b []byte) (string, error) {
	if !utf8.Valid(b) {
		return "", jsError(msgNotUTF8)
	}
	s := string(b)
	return strings.TrimPrefix(s, "\uFEFF"), nil
}

// DecodeLossy is `new TextDecoder().decode(b)` (@bsv/sdk toUTF8): WHATWG UTF-8 decode with
// replacement — one U+FFFD per maximal subpart of an ill-formed sequence (Encoding Standard §8.1.1),
// a leading byte-order mark dropped. The kernel decodes a server nonce's key ID the same way
// (kernel-zig door.zig cbor.utf8Fix).
func DecodeLossy(b []byte) string {
	var out strings.Builder
	needed, seen := 0, 0
	var cp rune
	lower, upper := byte(0x80), byte(0xBF)
	for i := 0; i < len(b); i++ {
		c := b[i]
		if needed == 0 {
			switch {
			case c <= 0x7F:
				out.WriteByte(c)
			case c >= 0xC2 && c <= 0xDF:
				needed, cp = 1, rune(c&0x1F)
			case c >= 0xE0 && c <= 0xEF:
				if c == 0xE0 {
					lower = 0xA0
				}
				if c == 0xED {
					upper = 0x9F
				}
				needed, cp = 2, rune(c&0x0F)
			case c >= 0xF0 && c <= 0xF4:
				if c == 0xF0 {
					lower = 0x90
				}
				if c == 0xF4 {
					upper = 0x8F
				}
				needed, cp = 3, rune(c&0x07)
			default:
				out.WriteRune(utf8.RuneError)
			}
			continue
		}
		if c < lower || c > upper {
			needed, seen, cp = 0, 0, 0
			lower, upper = 0x80, 0xBF
			out.WriteRune(utf8.RuneError)
			i-- // the byte is processed again
			continue
		}
		lower, upper = 0x80, 0xBF
		cp = cp<<6 | rune(c&0x3F)
		seen++
		if seen == needed {
			out.WriteRune(cp)
			needed, seen, cp = 0, 0, 0
		}
	}
	if needed != 0 {
		out.WriteRune(utf8.RuneError)
	}
	return strings.TrimPrefix(out.String(), "\uFEFF")
}

// jsSpace: the code points String.prototype.trim (and the regex class \s) remove — ECMAScript's
// WhiteSpace and LineTerminator. Not Go's unicode.IsSpace: that has U+0085 and lacks U+FEFF.
func jsSpace(r rune) bool {
	switch r {
	case '\t', '\n', '\v', '\f', '\r', ' ', 0xA0, 0x1680, 0x2028, 0x2029, 0x202F, 0x205F, 0x3000, 0xFEFF:
		return true
	}
	return r >= 0x2000 && r <= 0x200A
}

// jsTrim is String.prototype.trim.
func jsTrim(s string) string { return strings.TrimFunc(s, jsSpace) }

// jsLower is String.prototype.toLowerCase: Unicode's simple lowercase mapping plus its one
// unconditional special case, U+0130 → "i̇" (Go's ToLower maps it to "i"). The conditional
// final sigma (Σ → ς) is not applied: it never changes a length or an ASCII comparison.
func jsLower(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r == 0x130 {
			b.WriteString("i̇")
			continue
		}
		b.WriteRune(unicode.ToLower(r))
	}
	return b.String()
}

// utf16Len is a JavaScript string's `.length`.
func utf16Len(s string) int {
	n := 0
	for _, r := range s {
		if r > 0xFFFF {
			n += 2
		} else {
			n++
		}
	}
	return n
}

// isArrayIndex: a property key V8 keeps as an integer index — the canonical decimal form of an
// integer up to 2^32 - 2. Such keys come back first, ascending; the others in insertion order.
func isArrayIndex(k string) bool {
	if k == "" || len(k) > 10 || (len(k) > 1 && k[0] == '0') {
		return false
	}
	var v uint64
	for i := 0; i < len(k); i++ {
		if k[i] < '0' || k[i] > '9' {
			return false
		}
		v = v*10 + uint64(k[i]-'0')
	}
	return v <= 4294967294
}

// jsKeyOrder is the order of Object.keys over an object built by Object.fromEntries(entries).
func jsKeyOrder[V any](entries []entry[V]) []entry[V] {
	var idx, rest []entry[V]
	for _, e := range entries {
		if isArrayIndex(e.key) {
			idx = append(idx, e)
		} else {
			rest = append(rest, e)
		}
	}
	sort.SliceStable(idx, func(i, j int) bool { return indexLess(idx[i].key, idx[j].key) })
	return append(idx, rest...)
}

func indexLess(a, b string) bool {
	if len(a) != len(b) {
		return len(a) < len(b)
	}
	return a < b
}

// entry is one key and value of a record read off the wire, in the order read.
type entry[V any] struct {
	key string
	val V
}

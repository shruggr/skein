// Package js is JavaScript's own semantics where the Node host's answers depend on them: decodeURIComponent,
// String.prototype.trim, Buffer.from(s, "base64") (shared by front, auth, events and control).
package js

import (
	"errors"
	"strings"
	"unicode/utf8"
)

// ErrURIMalformed is decodeURIComponent's failure; its text is V8's ("URI malformed").
var ErrURIMalformed = errors.New("URI malformed")

func hexVal(c byte) (byte, bool) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', true
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10, true
	case c >= 'A' && c <= 'F':
		return c - 'A' + 10, true
	}
	return 0, false
}

// DecodeURIComponent is JavaScript's decodeURIComponent: every %XX sequence decoded as UTF-8; a
// malformed escape or byte sequence (overlong, a surrogate, past U+10FFFF) is ErrURIMalformed.
func DecodeURIComponent(s string) (string, error) {
	if strings.IndexByte(s, '%') < 0 {
		return s, nil
	}
	var b strings.Builder
	octet := func(i int) (byte, bool) {
		if i+2 >= len(s) || s[i] != '%' {
			return 0, false
		}
		h, ok1 := hexVal(s[i+1])
		l, ok2 := hexVal(s[i+2])
		if !ok1 || !ok2 {
			return 0, false
		}
		return h<<4 | l, true
	}
	for i := 0; i < len(s); i++ {
		if s[i] != '%' {
			b.WriteByte(s[i])
			continue
		}
		v, ok := octet(i)
		if !ok {
			return "", ErrURIMalformed
		}
		i += 2
		if v < 0x80 {
			b.WriteByte(v)
			continue
		}
		n := 0
		for m := byte(0x80); v&m != 0; m >>= 1 {
			n++
		}
		if n == 1 || n > 4 {
			return "", ErrURIMalformed
		}
		oct := []byte{v}
		for j := 1; j < n; j++ {
			i++
			if i >= len(s) {
				return "", ErrURIMalformed
			}
			w, ok := octet(i)
			if !ok || w&0xC0 != 0x80 {
				return "", ErrURIMalformed
			}
			i += 2
			oct = append(oct, w)
		}
		r, size := utf8.DecodeRune(oct)
		if r == utf8.RuneError && size <= 1 || size != len(oct) {
			return "", ErrURIMalformed
		}
		b.WriteRune(r)
	}
	return b.String(), nil
}

// jsSpace: JavaScript's WhiteSpace and LineTerminator (what String.prototype.trim removes).
func jsSpace(r rune) bool {
	switch r {
	case '\t', '\n', '\v', '\f', '\r', ' ', 0xA0, 0x1680, 0x2028, 0x2029, 0x202F, 0x205F, 0x3000, 0xFEFF:
		return true
	}
	return r >= 0x2000 && r <= 0x200A
}

// Trim is String.prototype.trim.
func Trim(s string) string { return strings.TrimFunc(s, jsSpace) }

// b64: the standard alphabet and the URL-safe one, as Node's decoder takes both.
var b64 = func() [256]int8 {
	var t [256]int8
	for i := range t {
		t[i] = -1
	}
	for i, c := range "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/" {
		t[c] = int8(i)
	}
	t['-'], t['_'] = 62, 63
	return t
}()

// Base64 is Buffer.from(s, "base64"): characters outside the alphabets skipped, the first '=' ends the
// input, the bits left over after the last whole byte dropped.
func Base64(s string) []byte {
	out := make([]byte, 0, len(s)*3/4)
	var acc uint32
	n := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '=' {
			break
		}
		v := b64[c]
		if v < 0 {
			continue
		}
		acc = acc<<6 | uint32(v)
		n++
		if n == 4 {
			out = append(out, byte(acc>>16), byte(acc>>8), byte(acc))
			acc, n = 0, 0
		}
	}
	switch n {
	case 2:
		out = append(out, byte(acc>>4))
	case 3:
		out = append(out, byte(acc>>10), byte(acc>>2))
	}
	return out
}

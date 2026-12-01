package door

import (
	"math"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

// JSON text exactly as JavaScript's JSON.stringify writes the host's own bodies: an object's keys in
// the order built (Obj), no HTML escaping, U+2028/U+2029 raw, numbers as JavaScript prints them
// (Number.prototype.toString), the control characters as JSON.stringify escapes them.

// Obj is a JSON object with its keys in order (a JavaScript object literal's order).
type Obj []KV

// KV is one key of an Obj.
type KV struct {
	K string
	V any
}

// Stringify is JSON.stringify(v). Accepted: nil (null), bool, every integer kind and float (a
// JavaScript number: an integer beyond 2^53 is the nearest double; NaN and the infinities are null),
// string (invalid UTF-8 read as U+FFFD), Obj, map[string]T (keys in JavaScript's order: array
// indices ascending, then the others sorted, since a Go map has no insertion order), slices and
// arrays (a []byte as JSON.stringify writes a Uint8Array: {"0":…,"1":…}), pointers (nil: null).
// Anything else is null.
func Stringify(v any) []byte {
	var b strings.Builder
	write(&b, reflect.ValueOf(v))
	return []byte(b.String())
}

func write(b *strings.Builder, v reflect.Value) {
	if !v.IsValid() {
		b.WriteString("null")
		return
	}
	switch x := v.Interface().(type) {
	case Obj:
		b.WriteByte('{')
		for i, kv := range x {
			if i > 0 {
				b.WriteByte(',')
			}
			quote(b, kv.K)
			b.WriteByte(':')
			write(b, reflect.ValueOf(kv.V))
		}
		b.WriteByte('}')
		return
	case []byte:
		b.WriteByte('{')
		for i, c := range x {
			if i > 0 {
				b.WriteByte(',')
			}
			quote(b, strconv.Itoa(i))
			b.WriteByte(':')
			b.WriteString(strconv.Itoa(int(c)))
		}
		b.WriteByte('}')
		return
	}
	switch v.Kind() {
	case reflect.Interface, reflect.Pointer:
		if v.IsNil() {
			b.WriteString("null")
			return
		}
		write(b, v.Elem())
	case reflect.Bool:
		if v.Bool() {
			b.WriteString("true")
		} else {
			b.WriteString("false")
		}
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		b.WriteString(number(float64(v.Int())))
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		b.WriteString(number(float64(v.Uint())))
	case reflect.Float32, reflect.Float64:
		f := v.Float()
		if math.IsNaN(f) || math.IsInf(f, 0) {
			b.WriteString("null")
			return
		}
		b.WriteString(number(f))
	case reflect.String:
		quote(b, v.String())
	case reflect.Slice, reflect.Array:
		if v.Kind() == reflect.Slice && v.IsNil() && v.Type().Elem().Kind() == reflect.Uint8 {
			b.WriteString("{}")
			return
		}
		b.WriteByte('[')
		for i := 0; i < v.Len(); i++ {
			if i > 0 {
				b.WriteByte(',')
			}
			write(b, v.Index(i))
		}
		b.WriteByte(']')
	case reflect.Map:
		if v.Type().Key().Kind() != reflect.String {
			b.WriteString("null")
			return
		}
		keys := make([]string, 0, v.Len())
		for _, k := range v.MapKeys() {
			keys = append(keys, k.String())
		}
		sortKeys(keys)
		b.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				b.WriteByte(',')
			}
			quote(b, k)
			b.WriteByte(':')
			write(b, v.MapIndex(reflect.ValueOf(k).Convert(v.Type().Key())))
		}
		b.WriteByte('}')
	default:
		b.WriteString("null")
	}
}

// sortKeys: a JavaScript object's own-key order for keys whose insertion order is unknown — the
// array indices (canonical integers below 2^32-1) ascending, then the rest in byte order.
func sortKeys(keys []string) {
	idx := func(k string) (uint64, bool) {
		if k == "" || (len(k) > 1 && k[0] == '0') {
			return 0, false
		}
		n, err := strconv.ParseUint(k, 10, 32)
		if err != nil || n >= 1<<32-1 {
			return 0, false
		}
		return n, true
	}
	sort.SliceStable(keys, func(i, j int) bool {
		a, ai := idx(keys[i])
		c, ci := idx(keys[j])
		switch {
		case ai && ci:
			return a < c
		case ai != ci:
			return ai
		}
		return keys[i] < keys[j]
	})
}

// quote: JSON.stringify's QuoteJSONString.
func quote(b *strings.Builder, s string) {
	const hexd = "0123456789abcdef"
	b.WriteByte('"')
	for i := 0; i < len(s); {
		r, n := utf8.DecodeRuneInString(s[i:])
		i += n
		switch {
		case r == '"':
			b.WriteString(`\"`)
		case r == '\\':
			b.WriteString(`\\`)
		case r == '\b':
			b.WriteString(`\b`)
		case r == '\f':
			b.WriteString(`\f`)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case r < 0x20:
			b.WriteString(`\u00`)
			b.WriteByte(hexd[r>>4])
			b.WriteByte(hexd[r&0xf])
		default:
			b.WriteRune(r) // utf8.RuneError for an invalid byte: U+FFFD
		}
	}
	b.WriteByte('"')
}

// number is JavaScript's Number.prototype.toString() of f (radix 10; ECMA-262 Number::toString).
func number(f float64) string {
	if math.IsNaN(f) {
		return "NaN"
	}
	if math.IsInf(f, 1) {
		return "Infinity"
	}
	if math.IsInf(f, -1) {
		return "-Infinity"
	}
	if f == 0 {
		return "0"
	}
	sign := ""
	if f < 0 {
		sign, f = "-", -f
	}
	// The shortest digits that read back as f, and n: f = 0.digits × 10^n.
	e := strconv.FormatFloat(f, 'e', -1, 64) // d.ddde±XX
	mant, exp, _ := strings.Cut(e, "e")
	digits := strings.Replace(mant, ".", "", 1)
	x, _ := strconv.Atoi(exp)
	n := x + 1
	k := len(digits)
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
	ex := n - 1
	if ex < 0 {
		ex = -ex
	}
	if k == 1 {
		return sign + digits + "e" + es + strconv.Itoa(ex)
	}
	return sign + digits[:1] + "." + digits[1:] + "e" + es + strconv.Itoa(ex)
}

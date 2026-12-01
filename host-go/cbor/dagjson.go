package cbor

// DAG-JSON exactly as @ipld/dag-json 11 (cborg/json 6) encodes a record the Node host decoded from DAG-CBOR
// (events.ts dataOf): what an event's `record` / SSE `data` is. The rules, as that encoder has them:
//   - a map's keys in JavaScript string order (UTF-16 code units: cborg's mapSorter compares tokens by
//     their text), no space anywhere;
//   - a string as JSON.stringify writes it;
//   - an integer in decimal — and so a float that is a safe integer (a JavaScript number keeps no float-ness:
//     1.0 is 1, -0 is 0); any other float as Number#toString writes it, with ".0" added when that has no
//     '.', 'e' or 'E' (2^53 → 9007199254740992.0);
//   - bytes {"/":{"bytes":"<base64, standard alphabet, no padding>"}}, a link {"/":"<CID text>"}.

import (
	"encoding/base64"
	"errors"
	"fmt"
	"math"
	"math/big"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

// EncodeDagJSON is @ipld/dag-json's encode of v (a value as Decode gives it, or built of the same kinds).
func EncodeDagJSON(v any) ([]byte, error) {
	var b strings.Builder
	if err := dagJSON(&b, v, 0); err != nil {
		return nil, err
	}
	return []byte(b.String()), nil
}

func dagJSON(b *strings.Builder, v any, depth int) error {
	if depth > 10000 {
		return errors.New("dag-json: too deep")
	}
	switch x := v.(type) {
	case nil:
		b.WriteString("null")
	case bool:
		if x {
			b.WriteString("true")
		} else {
			b.WriteString("false")
		}
	case string:
		jsonQuote(b, x)
	case int:
		b.WriteString(strconv.FormatInt(int64(x), 10))
	case int64:
		b.WriteString(strconv.FormatInt(x, 10))
	case uint64:
		b.WriteString(strconv.FormatUint(x, 10))
	case *big.Int:
		b.WriteString(x.String())
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return errors.New("dag-json: NaN and the infinities are not in the IPLD data model")
		}
		if x == math.Trunc(x) && math.Abs(x) <= 1<<53-1 {
			b.WriteString(strconv.FormatInt(int64(x), 10))
			return nil
		}
		s := JSNumber(x)
		b.WriteString(s)
		if !strings.ContainsAny(s, ".eE") {
			b.WriteString(".0")
		}
	case CID:
		b.WriteString(`{"/":`)
		jsonQuote(b, x.String())
		b.WriteString("}")
	case []byte:
		b.WriteString(`{"/":{"bytes":`)
		jsonQuote(b, base64.RawStdEncoding.EncodeToString(x))
		b.WriteString("}}")
	case []any:
		b.WriteByte('[')
		for i, e := range x {
			if i > 0 {
				b.WriteByte(',')
			}
			if err := dagJSON(b, e, depth+1); err != nil {
				return err
			}
		}
		b.WriteByte(']')
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Slice(keys, func(i, j int) bool { return utf16Less(keys[i], keys[j]) })
		b.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				b.WriteByte(',')
			}
			jsonQuote(b, k)
			b.WriteByte(':')
			if err := dagJSON(b, x[k], depth+1); err != nil {
				return err
			}
		}
		b.WriteByte('}')
	default:
		// other Go kinds: through the generic form Encode accepts
		rv := reflect.ValueOf(v)
		g, err := generic(rv, 0)
		if err != nil {
			return err
		}
		if reflect.TypeOf(g) == reflect.TypeOf(v) {
			return fmt.Errorf("dag-json: %T is not in the IPLD data model", v)
		}
		return dagJSON(b, normalize(g), depth)
	}
	return nil
}

// normalize: generic's output (what Encode hands the wire encoder) into Decode's kinds.
func normalize(v any) any {
	raw, err := encMode.Marshal(v)
	if err != nil {
		return v
	}
	d, err := Decode(raw)
	if err != nil {
		return v
	}
	return d
}

// utf16Less: JavaScript's string order (UTF-16 code units).
func utf16Less(a, b string) bool {
	ua, ub := utf16.Encode([]rune(a)), utf16.Encode([]rune(b))
	for i := 0; i < len(ua) && i < len(ub); i++ {
		if ua[i] != ub[i] {
			return ua[i] < ub[i]
		}
	}
	return len(ua) < len(ub)
}

// jsonQuote: JSON.stringify of a string (valid UTF-8 in; nothing escaped beyond what JSON.stringify escapes).
func jsonQuote(b *strings.Builder, s string) {
	b.WriteByte('"')
	for i := 0; i < len(s); {
		r, n := utf8.DecodeRuneInString(s[i:])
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
			fmt.Fprintf(b, `\u%04x`, r)
		default:
			b.WriteString(s[i : i+n])
		}
		i += n
	}
	b.WriteByte('"')
}

// JSNumber is JavaScript's Number#toString(10) of a finite number.
func JSNumber(f float64) string {
	if f == 0 {
		return "0"
	}
	if f < 0 {
		return "-" + JSNumber(-f)
	}
	e := strconv.FormatFloat(f, 'e', -1, 64) // d[.ddd]e±XX, the shortest digits
	mant, exp, _ := strings.Cut(e, "e")
	digits := strings.Replace(mant, ".", "", 1)
	x, _ := strconv.Atoi(exp)
	k, n := len(digits), x+1
	switch {
	case k <= n && n <= 21:
		return digits + strings.Repeat("0", n-k)
	case 0 < n && n <= 21:
		return digits[:n] + "." + digits[n:]
	case -6 < n && n <= 0:
		return "0." + strings.Repeat("0", -n) + digits
	}
	sign := "+"
	if n-1 < 0 {
		sign = "-"
	}
	ex := strconv.Itoa(abs(n - 1))
	if k == 1 {
		return digits + "e" + sign + ex
	}
	return digits[:1] + "." + digits[1:] + "e" + sign + ex
}

func abs(i int) int {
	if i < 0 {
		return -i
	}
	return i
}

// Package cbor is strict DAG-CBOR for the Go host: the encoding every record the host builds must
// match byte for byte with the Node host's (@ipld/dag-cbor through src/runtime/cid.ts), the CIDs it
// computes, and git tree hashing (src/runtime/tree.ts with src/dev/scan.ts).
//
// The rules (DAG-CBOR): definite lengths only; map keys are text, sorted length-first then bytewise,
// never twice; integers in their smallest form; tag 42 (a CID, its bytes after a 0x00 prefix) is
// the only tag; floats only when the value is one, always 64-bit, never NaN or an infinity; no
// undefined. The wire work is github.com/fxamacker/cbor/v2's; this package fixes its options, maps
// CIDs to tag 42, and refuses on decode anything that would not encode back to the same bytes.
package cbor

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"math/big"
	"reflect"
	"unicode/utf8"

	fx "github.com/fxamacker/cbor/v2"
)

const tagCID = 42

var (
	encMode fx.EncMode
	decMode fx.DecMode

	minInt64  = big.NewInt(math.MinInt64)
	maxUint64 = new(big.Int).SetUint64(math.MaxUint64)
	// The smallest CBOR negative integer: -2^64.
	minCborInt = new(big.Int).Neg(new(big.Int).Lsh(big.NewInt(1), 64))
)

func init() {
	var err error
	encMode, err = fx.EncOptions{
		Sort:          fx.SortLengthFirst,
		ShortestFloat: fx.ShortestFloatNone,
		NaNConvert:    fx.NaNConvertReject,
		InfConvert:    fx.InfConvertReject,
		BigIntConvert: fx.BigIntConvertShortest,
		IndefLength:   fx.IndefLengthForbidden,
		NilContainers: fx.NilContainerAsEmpty,
		TagsMd:        fx.TagsAllowed,
	}.EncMode()
	if err != nil {
		panic(err)
	}
	decMode, err = fx.DecOptions{
		DupMapKey:   fx.DupMapKeyEnforcedAPF,
		IndefLength: fx.IndefLengthForbidden,
		TagsMd:      fx.TagsAllowed,
		IntDec:      fx.IntDecConvertNone,
		BigIntDec:   fx.BigIntDecodePointer,
		BignumTag:   fx.BignumTagForbidden,
		// Text keys only: a byte-string key is an error.
		MapKeyByteString: fx.MapKeyByteStringForbidden,
		DefaultMapType:   reflect.TypeOf(map[string]any(nil)),
		UTF8:             fx.UTF8RejectInvalid,
		NaN:              fx.NaNDecodeForbidden,
		Inf:              fx.InfDecodeForbidden,
		// The decoder's own bounds set to their widest: the host sets no limits of its own.
		MaxNestedLevels:  65535,
		MaxArrayElements: 2147483647,
		MaxMapPairs:      2147483647,
	}.DecMode()
	if err != nil {
		panic(err)
	}
}

// Encode is the strict DAG-CBOR encoding of v. Accepted: nil, bool, every Go integer kind, *big.Int
// and big.Int in [-2^64, 2^64-1], float32/float64 (finite; written as 64-bit), string (valid UTF-8),
// []byte (a byte string; nil is empty), CID (tag 42), and slices, arrays and maps with string keys
// of any of these (pointers followed, a nil one is null).
func Encode(v any) ([]byte, error) {
	g, err := generic(reflect.ValueOf(v), 0)
	if err != nil {
		return nil, err
	}
	return encMode.Marshal(g)
}

// Decode reads one strict DAG-CBOR item and nothing after it. Values come back as nil, bool, int64
// (uint64 above math.MaxInt64, *big.Int below math.MinInt64), float64, string, []byte, CID,
// []any and map[string]any. Input that is not exactly the encoding Encode would write for the
// value (unsorted keys, a non-minimal integer, a 16- or 32-bit float, undefined, another tag…) is
// refused.
func Decode(b []byte) (any, error) {
	var raw any
	if err := decMode.Unmarshal(b, &raw); err != nil {
		return nil, err
	}
	v, err := fromWire(raw, 0)
	if err != nil {
		return nil, err
	}
	again, err := Encode(v)
	if err != nil {
		return nil, fmt.Errorf("cbor: not dag-cbor: %w", err)
	}
	if !bytes.Equal(again, b) {
		return nil, errors.New("cbor: not canonical dag-cbor (key order, integer or length form, float width, or undefined)")
	}
	return v, nil
}

var (
	typeCID    = reflect.TypeOf(CID(nil))
	typeBytes  = reflect.TypeOf([]byte(nil))
	typeBigInt = reflect.TypeOf(big.Int{})
)

// generic turns v into the values fxamacker writes as DAG-CBOR: a CID becomes tag 42, every other
// kind is checked and normalised.
func generic(v reflect.Value, depth int) (any, error) {
	if depth > 65535 {
		return nil, errors.New("cbor: nested too deeply")
	}
	if !v.IsValid() {
		return nil, nil
	}
	if v.Type() == typeCID {
		c := v.Bytes()
		if _, err := fromBytes(c); err != nil {
			return nil, fmt.Errorf("cbor: a CID that is not one: %w", err)
		}
		content := make([]byte, 1+len(c))
		copy(content[1:], c)
		return fx.Tag{Number: tagCID, Content: content}, nil
	}
	if v.Type() == typeBigInt {
		b := v.Interface().(big.Int)
		return bigInt(&b)
	}
	switch v.Kind() {
	case reflect.Interface, reflect.Pointer:
		if v.IsNil() {
			return nil, nil
		}
		if v.Kind() == reflect.Pointer && v.Type().Elem() == typeBigInt {
			return bigInt(v.Interface().(*big.Int))
		}
		return generic(v.Elem(), depth+1)
	case reflect.Bool:
		return v.Bool(), nil
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return v.Int(), nil
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return v.Uint(), nil
	case reflect.Float32, reflect.Float64:
		f := v.Float()
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return nil, errors.New("cbor: NaN and the infinities are not in the IPLD data model")
		}
		return f, nil
	case reflect.String:
		s := v.String()
		if !utf8.ValidString(s) {
			return nil, errors.New("cbor: a string that is not valid UTF-8")
		}
		return s, nil
	case reflect.Slice, reflect.Array:
		if v.Type().Elem().Kind() == reflect.Uint8 {
			if v.Kind() == reflect.Slice {
				b := v.Bytes()
				if b == nil {
					b = []byte{}
				}
				return b, nil
			}
			b := make([]byte, v.Len())
			reflect.Copy(reflect.ValueOf(b), v)
			return b, nil
		}
		out := make([]any, v.Len())
		for i := range out {
			x, err := generic(v.Index(i), depth+1)
			if err != nil {
				return nil, err
			}
			out[i] = x
		}
		return out, nil
	case reflect.Map:
		if v.Type().Key().Kind() != reflect.String {
			return nil, fmt.Errorf("cbor: a map key must be a string, not %s", v.Type().Key())
		}
		out := make(map[string]any, v.Len())
		it := v.MapRange()
		for it.Next() {
			k := it.Key().String()
			if !utf8.ValidString(k) {
				return nil, errors.New("cbor: a map key that is not valid UTF-8")
			}
			x, err := generic(it.Value(), depth+1)
			if err != nil {
				return nil, err
			}
			out[k] = x
		}
		return out, nil
	}
	return nil, fmt.Errorf("cbor: %s is not in the IPLD data model", v.Type())
}

func bigInt(b *big.Int) (any, error) {
	if b == nil {
		return nil, nil
	}
	if b.Cmp(minCborInt) < 0 || b.Cmp(maxUint64) > 0 {
		return nil, fmt.Errorf("cbor: %s is outside a CBOR integer's range", b)
	}
	if b.IsInt64() {
		return b.Int64(), nil
	}
	if b.IsUint64() {
		return b.Uint64(), nil
	}
	return new(big.Int).Set(b), nil
}

// fromWire maps fxamacker's values onto Decode's: tag 42 to a CID (refusing any other tag), and
// integers to int64 where they fit.
func fromWire(v any, depth int) (any, error) {
	switch x := v.(type) {
	case nil, bool, string, int64, float64:
		return x, nil
	case uint64:
		if x <= math.MaxInt64 {
			return int64(x), nil
		}
		return x, nil
	case *big.Int:
		if x.Cmp(minInt64) >= 0 {
			return x.Int64(), nil
		}
		return x, nil
	case []byte:
		return x, nil
	case []any:
		for i, e := range x {
			y, err := fromWire(e, depth+1)
			if err != nil {
				return nil, err
			}
			x[i] = y
		}
		return x, nil
	case map[string]any:
		for k, e := range x {
			y, err := fromWire(e, depth+1)
			if err != nil {
				return nil, err
			}
			x[k] = y
		}
		return x, nil
	case fx.Tag:
		if x.Number != tagCID {
			return nil, fmt.Errorf("cbor: tag %d (DAG-CBOR has only tag 42)", x.Number)
		}
		b, ok := x.Content.([]byte)
		if !ok {
			return nil, errors.New("cbor: tag 42 does not hold a byte string")
		}
		if len(b) == 0 || b[0] != 0 {
			return nil, errors.New("cbor: tag 42 without its 0x00 prefix")
		}
		c, err := fromBytes(b[1:])
		if err != nil {
			return nil, fmt.Errorf("cbor: tag 42: %w", err)
		}
		return c, nil
	}
	return nil, fmt.Errorf("cbor: %T is not in the IPLD data model", v)
}

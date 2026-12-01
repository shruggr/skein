// Package dagcbor is strict DAG-CBOR for the Go host: the frames to and from the wasm kernel, the
// arguments of skein_boot, the chain service's maps. The wire work is github.com/fxamacker/cbor/v2's
// with fixed options; CIDs are github.com/ipfs/go-cid's. This package enforces the DAG-CBOR rules and
// nothing else:
//
//   - definite lengths only;
//   - map keys are text strings, unique, sorted length-first then bytewise;
//   - integers in their shortest form;
//   - floats are 64-bit, never NaN or an infinity;
//   - the only tag is 42: a byte string 0x00 ‖ CID that go-cid accepts;
//   - no undefined and no simple values other than false, true, null; text is valid UTF-8.
//
// Decode reads exactly one item, nothing after it, and refuses bytes that are not exactly what
// Encode writes for the value (decode, encode again, compare): non-canonical input is refused, never
// normalised. Integers are exact (int64, uint64 above it, *big.Int beyond); keys sort by bytes.
package dagcbor

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"math/big"
	"reflect"
	"unicode/utf8"

	fx "github.com/fxamacker/cbor/v2"
	"github.com/ipfs/go-cid"
)

const tagCID = 42

// Raw is a value already encoded as DAG-CBOR (e.g. a READY the kernel made, handed back to it):
// Encode embeds it as it is.
type Raw []byte

var (
	encMode fx.EncMode
	decMode fx.DecMode

	maxUint64  = new(big.Int).SetUint64(math.MaxUint64)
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
		DupMapKey:        fx.DupMapKeyEnforcedAPF,
		IndefLength:      fx.IndefLengthForbidden,
		TagsMd:           fx.TagsAllowed,
		IntDec:           fx.IntDecConvertNone,
		BigIntDec:        fx.BigIntDecodePointer,
		BignumTag:        fx.BignumTagForbidden,
		MapKeyByteString: fx.MapKeyByteStringForbidden,
		DefaultMapType:   reflect.TypeOf(map[string]any(nil)),
		UTF8:             fx.UTF8RejectInvalid,
		NaN:              fx.NaNDecodeForbidden,
		Inf:              fx.InfDecodeForbidden,
		MaxNestedLevels:  65535,
		MaxArrayElements: 2147483647,
		MaxMapPairs:      2147483647,
	}.DecMode()
	if err != nil {
		panic(err)
	}
}

// Encode is the DAG-CBOR encoding of v. Accepted: nil, bool, every Go integer kind, *big.Int in
// [-2^64, 2^64-1], float64/float32 (finite; written as 64-bit), string (valid UTF-8), []byte (a byte
// string), cid.Cid (tag 42), Raw (as it is), and slices and string-keyed maps of these (pointers
// followed, nil is null).
func Encode(v any) ([]byte, error) {
	g, err := wire(reflect.ValueOf(v), 0)
	if err != nil {
		return nil, err
	}
	return encMode.Marshal(g)
}

// MustEncode: Encode for values the caller builds itself; it panics on a value outside the data model.
func MustEncode(v any) []byte {
	b, err := Encode(v)
	if err != nil {
		panic(err)
	}
	return b
}

// Decode reads one strict DAG-CBOR item. Values: nil, bool, int64 (uint64 above math.MaxInt64,
// *big.Int below math.MinInt64), float64, string, []byte, cid.Cid, []any, map[string]any.
func Decode(b []byte) (any, error) {
	var raw any
	if err := decMode.Unmarshal(b, &raw); err != nil {
		return nil, fmt.Errorf("dagcbor: %w", err)
	}
	v, err := fromWire(raw)
	if err != nil {
		return nil, err
	}
	again, err := Encode(v)
	if err != nil {
		return nil, fmt.Errorf("dagcbor: not in the data model: %w", err)
	}
	if !bytes.Equal(again, b) {
		return nil, errors.New("dagcbor: not canonical DAG-CBOR (key order, integer or length form, float width, or a simple value)")
	}
	return v, nil
}

// Map: Decode of a map.
func Map(b []byte) (map[string]any, error) {
	v, err := Decode(b)
	if err != nil {
		return nil, err
	}
	m, ok := v.(map[string]any)
	if !ok {
		return nil, errors.New("dagcbor: not a map")
	}
	return m, nil
}

// Fields splits a strict DAG-CBOR map into its values' own encodings, by key (a value is Raw:
// handed on without being decoded and encoded again).
func Fields(b []byte) (map[string]Raw, error) {
	if _, err := Decode(b); err != nil {
		return nil, err
	}
	var m map[string]fx.RawMessage
	if err := decMode.Unmarshal(b, &m); err != nil {
		return nil, fmt.Errorf("dagcbor: not a map: %w", err)
	}
	out := make(map[string]Raw, len(m))
	for k, v := range m {
		out[k] = Raw(v)
	}
	return out, nil
}

var (
	typeCID = reflect.TypeOf(cid.Cid{})
	typeRaw = reflect.TypeOf(Raw(nil))
	typeBig = reflect.TypeOf(big.Int{})
)

// wire: v as the values fxamacker writes as DAG-CBOR (a CID as tag 42), checked.
func wire(v reflect.Value, depth int) (any, error) {
	if depth > 65535 {
		return nil, errors.New("dagcbor: nested too deeply")
	}
	if !v.IsValid() {
		return nil, nil
	}
	switch v.Type() {
	case typeCID:
		c := v.Interface().(cid.Cid)
		if !c.Defined() {
			return nil, errors.New("dagcbor: an undefined CID")
		}
		return fx.Tag{Number: tagCID, Content: append([]byte{0}, c.Bytes()...)}, nil
	case typeRaw:
		return fx.RawMessage(v.Bytes()), nil
	case typeBig:
		b := v.Interface().(big.Int)
		return bigInt(&b)
	}
	switch v.Kind() {
	case reflect.Interface, reflect.Pointer:
		if v.IsNil() {
			return nil, nil
		}
		if v.Kind() == reflect.Pointer && v.Type().Elem() == typeBig {
			return bigInt(v.Interface().(*big.Int))
		}
		return wire(v.Elem(), depth+1)
	case reflect.Bool:
		return v.Bool(), nil
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return v.Int(), nil
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return v.Uint(), nil
	case reflect.Float32, reflect.Float64:
		f := v.Float()
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return nil, errors.New("dagcbor: NaN and the infinities are not in the data model")
		}
		return f, nil
	case reflect.String:
		s := v.String()
		if !utf8.ValidString(s) {
			return nil, errors.New("dagcbor: text that is not valid UTF-8")
		}
		return s, nil
	case reflect.Slice, reflect.Array:
		if v.Type().Elem().Kind() == reflect.Uint8 {
			b := make([]byte, v.Len())
			reflect.Copy(reflect.ValueOf(b), v)
			return b, nil
		}
		out := make([]any, v.Len())
		for i := range out {
			x, err := wire(v.Index(i), depth+1)
			if err != nil {
				return nil, err
			}
			out[i] = x
		}
		return out, nil
	case reflect.Map:
		if v.Type().Key().Kind() != reflect.String {
			return nil, fmt.Errorf("dagcbor: a map key must be text, not %s", v.Type().Key())
		}
		out := make(map[string]any, v.Len())
		it := v.MapRange()
		for it.Next() {
			k := it.Key().String()
			if !utf8.ValidString(k) {
				return nil, errors.New("dagcbor: a map key that is not valid UTF-8")
			}
			x, err := wire(it.Value(), depth+1)
			if err != nil {
				return nil, err
			}
			out[k] = x
		}
		return out, nil
	}
	return nil, fmt.Errorf("dagcbor: %s is not in the data model", v.Type())
}

func bigInt(b *big.Int) (any, error) {
	if b == nil {
		return nil, nil
	}
	if b.Cmp(minCborInt) < 0 || b.Cmp(maxUint64) > 0 {
		return nil, fmt.Errorf("dagcbor: %s is outside a CBOR integer's range", b)
	}
	if b.IsInt64() {
		return b.Int64(), nil
	}
	if b.IsUint64() {
		return b.Uint64(), nil
	}
	return new(big.Int).Set(b), nil
}

// fromWire: fxamacker's decoded values as Decode's (tag 42 → cid.Cid; any other tag refused).
func fromWire(v any) (any, error) {
	switch x := v.(type) {
	case nil, bool, string, int64, float64:
		return x, nil
	case uint64:
		if x <= math.MaxInt64 {
			return int64(x), nil
		}
		return x, nil
	case *big.Int:
		if x.IsInt64() {
			return x.Int64(), nil
		}
		return x, nil
	case []byte:
		return x, nil
	case []any:
		for i, e := range x {
			y, err := fromWire(e)
			if err != nil {
				return nil, err
			}
			x[i] = y
		}
		return x, nil
	case map[string]any:
		for k, e := range x {
			y, err := fromWire(e)
			if err != nil {
				return nil, err
			}
			x[k] = y
		}
		return x, nil
	case fx.Tag:
		if x.Number != tagCID {
			return nil, fmt.Errorf("dagcbor: tag %d (DAG-CBOR has only tag 42)", x.Number)
		}
		b, ok := x.Content.([]byte)
		if !ok || len(b) == 0 || b[0] != 0 {
			return nil, errors.New("dagcbor: tag 42 is not a byte string 0x00 ‖ CID")
		}
		c, err := cid.Cast(b[1:])
		if err != nil {
			return nil, fmt.Errorf("dagcbor: tag 42: %w", err)
		}
		return c, nil
	}
	return nil, fmt.Errorf("dagcbor: %T is not in the data model", v)
}

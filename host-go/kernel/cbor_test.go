package kernel

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
)

// A small dag-cbor reader and writer for the fixtures' records (I.4) — the tests' own, so the
// package needs no codec. Values: map[string]any, []any, []byte, string, int64, uint64 (above
// int64), float64, bool, nil, cidLink.

type cidLink []byte

func cborDecode(b []byte) (any, error) {
	v, n, err := cborItem(b)
	if err != nil {
		return nil, err
	}
	if n != len(b) {
		return nil, errors.New("cbor: trailing bytes")
	}
	return v, nil
}

func cborHead(b []byte) (major byte, arg uint64, n int, err error) {
	if len(b) == 0 {
		return 0, 0, 0, errors.New("cbor: short")
	}
	major, info := b[0]>>5, b[0]&31
	switch {
	case info < 24:
		return major, uint64(info), 1, nil
	case info == 24 && len(b) >= 2:
		return major, uint64(b[1]), 2, nil
	case info == 25 && len(b) >= 3:
		return major, uint64(binary.BigEndian.Uint16(b[1:])), 3, nil
	case info == 26 && len(b) >= 5:
		return major, uint64(binary.BigEndian.Uint32(b[1:])), 5, nil
	case info == 27 && len(b) >= 9:
		return major, binary.BigEndian.Uint64(b[1:]), 9, nil
	}
	return 0, 0, 0, fmt.Errorf("cbor: head %#x", b[0])
}

func cborItem(b []byte) (any, int, error) {
	major, arg, n, err := cborHead(b)
	if err != nil {
		return nil, 0, err
	}
	switch major {
	case 0:
		if arg > math.MaxInt64 {
			return arg, n, nil
		}
		return int64(arg), n, nil
	case 1:
		return -1 - int64(arg), n, nil
	case 2, 3:
		if uint64(len(b)-n) < arg {
			return nil, 0, errors.New("cbor: short string")
		}
		s := b[n : n+int(arg)]
		if major == 2 {
			return clone(s), n + int(arg), nil
		}
		return string(s), n + int(arg), nil
	case 4:
		out := make([]any, 0, arg)
		for k := uint64(0); k < arg; k++ {
			v, m, err := cborItem(b[n:])
			if err != nil {
				return nil, 0, err
			}
			out = append(out, v)
			n += m
		}
		return out, n, nil
	case 5:
		out := make(map[string]any, arg)
		for k := uint64(0); k < arg; k++ {
			kv, m, err := cborItem(b[n:])
			if err != nil {
				return nil, 0, err
			}
			n += m
			v, m, err := cborItem(b[n:])
			if err != nil {
				return nil, 0, err
			}
			n += m
			ks, ok := kv.(string)
			if !ok {
				return nil, 0, errors.New("cbor: a non-string key")
			}
			out[ks] = v
		}
		return out, n, nil
	case 6:
		v, m, err := cborItem(b[n:])
		if err != nil {
			return nil, 0, err
		}
		if arg == 42 {
			bs, _ := v.([]byte)
			if len(bs) > 0 {
				bs = bs[1:] // the multibase identity prefix
			}
			return cidLink(bs), n + m, nil
		}
		return v, n + m, nil
	case 7:
		switch b[0] & 31 {
		case 20:
			return false, 1, nil
		case 21:
			return true, 1, nil
		case 22, 23:
			return nil, 1, nil
		case 25:
			return float64(halfFloat(uint16(arg))), n, nil
		case 26:
			return float64(math.Float32frombits(uint32(arg))), n, nil
		case 27:
			return math.Float64frombits(arg), n, nil
		}
	}
	return nil, 0, fmt.Errorf("cbor: item %#x", b[0])
}

func halfFloat(h uint16) float32 {
	sign := uint32(h>>15) << 31
	exp := uint32(h>>10) & 0x1f
	frac := uint32(h & 0x3ff)
	switch exp {
	case 0:
		f := float32(frac) / 1024 * float32(math.Pow(2, -14))
		if sign != 0 {
			return -f
		}
		return f
	case 0x1f:
		return math.Float32frombits(sign | 0x7f800000 | frac<<13)
	}
	return math.Float32frombits(sign | (exp+112)<<23 | frac<<13)
}

// cborText: the head and bytes of a text string.
func cborText(s string) []byte {
	return append(cborHeadBytes(3, uint64(len(s))), s...)
}

func cborHeadBytes(major byte, n uint64) []byte {
	switch {
	case n < 24:
		return []byte{major<<5 | byte(n)}
	case n < 1<<8:
		return []byte{major<<5 | 24, byte(n)}
	case n < 1<<16:
		return binary.BigEndian.AppendUint16([]byte{major<<5 | 25}, uint16(n))
	case n < 1<<32:
		return binary.BigEndian.AppendUint32([]byte{major<<5 | 26}, uint32(n))
	}
	return binary.BigEndian.AppendUint64([]byte{major<<5 | 27}, n)
}

// The worker's own replies (wasm-worker.ts), as @ipld/dag-cbor encodes them.
var okNull = []byte{0xa1, 0x62, 'o', 'k', 0xf6}

func errorReply(msg string) []byte {
	return append([]byte{0xa1, 0x65, 'e', 'r', 'r', 'o', 'r'}, cborText(msg)...)
}

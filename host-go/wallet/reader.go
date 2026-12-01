package wallet

import (
	"encoding/binary"
	"math"
)

// reader is @bsv/sdk's ReaderUint8Array as the wire processor uses it (ReaderUint8Array.js,
// readVarIntNumStrict.js): every refusal is the same text. Reads throw (see errors.go).
type reader struct {
	b   []byte
	pos int
}

const maxSafeInteger = 1<<53 - 1

func (r *reader) need(n int64) {
	if n < 0 || n > maxSafeInteger || int64(r.pos)+n > int64(len(r.b)) {
		throw(jsError("ReaderUint8Array read exceeds available data"))
	}
}

func (r *reader) eof() bool      { return r.pos >= len(r.b) }
func (r *reader) remaining() int { return len(r.b) - r.pos }
func (r *reader) rest() []byte   { return r.read(int64(len(r.b) - r.pos)) }
func (r *reader) readUInt8() int { r.need(1); v := r.b[r.pos]; r.pos++; return int(v) }
func (r *reader) readInt8() int {
	v := r.readUInt8()
	if v&0x80 != 0 {
		return v - 0x100
	}
	return v
}
func (r *reader) read(n int64) []byte {
	r.need(n)
	out := append([]byte{}, r.b[r.pos:r.pos+int(n)]...)
	r.pos += int(n)
	return out
}

// readVarIntNumStrict: a canonical Bitcoin varint; signed: 2^64-1 is -1.
func (r *reader) readVarIntNumStrict(signed bool) int64 {
	first := r.readUInt8()
	switch {
	case first < 0xfd:
		return int64(first)
	case first == 0xfd:
		r.need(2)
		v := binary.LittleEndian.Uint16(r.b[r.pos:])
		r.pos += 2
		if v < 0xfd {
			throw(jsError("non-canonical varInt"))
		}
		return int64(v)
	case first == 0xfe:
		r.need(4)
		v := binary.LittleEndian.Uint32(r.b[r.pos:])
		r.pos += 4
		if v <= 0xffff {
			throw(jsError("non-canonical varInt"))
		}
		return int64(v)
	}
	r.need(8)
	v := binary.LittleEndian.Uint64(r.b[r.pos:])
	r.pos += 8
	if v <= math.MaxUint32 {
		throw(jsError("non-canonical varInt"))
	}
	if signed && v == math.MaxUint64 {
		return -1
	}
	if v > maxSafeInteger {
		throw(jsError("number too large to retain precision - use readVarIntBn"))
	}
	return int64(v)
}

// writer is WriterUint8Array as the processor writes answers.
type writer struct{ b []byte }

func (w *writer) u8(v int)        { w.b = append(w.b, byte(v)) }
func (w *writer) write(p []byte)  { w.b = append(w.b, p...) }
func (w *writer) varint(n uint64) { w.b = appendVarint(w.b, n) }

func appendVarint(b []byte, n uint64) []byte {
	switch {
	case n < 0xfd:
		return append(b, byte(n))
	case n <= 0xffff:
		return binary.LittleEndian.AppendUint16(append(b, 0xfd), uint16(n))
	case n <= 0xffffffff:
		return binary.LittleEndian.AppendUint32(append(b, 0xfe), uint32(n))
	}
	return binary.LittleEndian.AppendUint64(append(b, 0xff), n)
}

package pool

import (
	"errors"
	"fmt"

	"github.com/ipfs/go-cid"

	"github.com/shruggr/skein/gohost/dagcbor"
)

// Emit: the kernel's `emit` notice decoded (kernel-zig/src/wasm.zig pEmit): what a step emitted,
// handed over after the save that made it. Nothing inside Message or Body is read here.
type Emit struct {
	// Address: the event's name (a fact's name: `<app>/…`).
	Address string
	// Message: the event record as the kernel stored it.
	Message dagcbor.Raw
	// Body: bytes the kernel read from the store for it; empty otherwise.
	Body []byte
	// Place: the event's place {s, i, thread} in the emitting instance's order; nil when none.
	Place *Place
}

// Place: an event's place: the step number s of the update listing it, its index i in that update's
// `emitted`, the thread's origin.
type Place struct {
	S, I   int64
	Thread cid.Cid
}

// DecodeEmit: an `emit` notice's value {message, body, transport, address, place?}.
func DecodeEmit(v []byte) (Emit, error) {
	fs, err := dagcbor.Fields(v)
	if err != nil {
		return Emit{}, fmt.Errorf("pool: an emit notice: %w", err)
	}
	var e Emit
	addr, err := dagcbor.Decode(fs["address"])
	if s, ok := addr.(string); err == nil && ok {
		e.Address = s
	} else {
		return Emit{}, errors.New("pool: an emit notice names no address")
	}
	if fs["message"] == nil {
		return Emit{}, errors.New("pool: an emit notice carries no message")
	}
	e.Message = fs["message"]
	if b := fs["body"]; b != nil {
		v, err := dagcbor.Decode(b)
		body, ok := v.([]byte)
		if err != nil || !ok {
			return Emit{}, errors.New("pool: an emit notice's body is not bytes")
		}
		e.Body = body
	}
	if p := fs["place"]; p != nil {
		m, err := dagcbor.Map(p)
		if err != nil {
			return Emit{}, fmt.Errorf("pool: an emit notice's place: %w", err)
		}
		si, oki := m["s"].(int64)
		ii, okj := m["i"].(int64)
		th, okt := m["thread"].(cid.Cid)
		if !oki || !okj || !okt {
			return Emit{}, errors.New("pool: an emit notice's place is not {s, i, thread}")
		}
		e.Place = &Place{S: si, I: ii, Thread: th}
	}
	return e, nil
}

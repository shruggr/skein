package chain

import (
	"errors"
	"fmt"

	"github.com/ipfs/go-cid"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/pool"
)

// Emit: the kernel's `emit` notice decoded (kernel-zig/src/web.zig pEmit): what a step emitted,
// handed over after the save that made it. Nothing inside Message or Body is read here.
type Emit struct {
	// Address: "broadcast", or the event's name (e.g. "chain/watch/ov/overlay/chain").
	Address string
	// Message: the event record as the kernel stored it.
	Message dagcbor.Raw
	// Body: a broadcast's raw transaction bytes (read by the kernel from the store); empty otherwise.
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
		return Emit{}, fmt.Errorf("chain: an emit notice: %w", err)
	}
	var e Emit
	addr, err := dagcbor.Decode(fs["address"])
	if s, ok := addr.(string); err == nil && ok {
		e.Address = s
	} else {
		return Emit{}, errors.New("chain: an emit notice names no address")
	}
	if fs["message"] == nil {
		return Emit{}, errors.New("chain: an emit notice carries no message")
	}
	e.Message = fs["message"]
	if b := fs["body"]; b != nil {
		v, err := dagcbor.Decode(b)
		body, ok := v.([]byte)
		if err != nil || !ok {
			return Emit{}, errors.New("chain: an emit notice's body is not bytes")
		}
		e.Body = body
	}
	if p := fs["place"]; p != nil {
		m, err := dagcbor.Map(p)
		if err != nil {
			return Emit{}, fmt.Errorf("chain: an emit notice's place: %w", err)
		}
		si, oki := m["s"].(int64)
		ii, okj := m["i"].(int64)
		th, okt := m["thread"].(cid.Cid)
		if !oki || !okj || !okt {
			return Emit{}, errors.New("chain: an emit notice's place is not {s, i, thread}")
		}
		e.Place = &Place{S: si, I: ii, Thread: th}
	}
	return e, nil
}

// Broadcaster: where the node's broadcasts go. Broadcast is called inside the node's commit turn,
// after the save that recorded the transaction is durable, in the node's order; it MUST NOT block
// (a broadcaster that does network work queues its own) and must not call the pool. Its error is
// logged; the node's record is not touched.
type Broadcaster interface {
	Broadcast(b Broadcast) error
}

// Broadcast: one transaction the node recorded and left unproven.
type Broadcast struct {
	Tx   cid.Cid // its bitcoin-tx CID (the broadcast record's tx)
	Raw  []byte  // the raw transaction (the notice's body)
	Beef []byte  // its Atomic BEEF, as the chain app gave it (the record's beef); nil when none
}

// collector: the watch events of one register commit.
type collector struct {
	address string
	events  []Emit
}

func (s *Service) collect(c *collector) {
	s.mu.Lock()
	s.cur = c
	s.mu.Unlock()
}

// Notices: the pool's sink calls this with every notice (H8 wires the one sink to call it). It
// acts only on the node's: each `broadcast` emit goes to the Broadcaster; each emit addressed to
// the watcher of the register commit running now (HandOff, inside the node's turn) is copied into
// that Registration's Events. It never blocks and never calls the pool; it alters nothing (the
// same notices go on to delivery).
func (s *Service) Notices(handle string, ns []pool.Notice) {
	if handle != s.node {
		return
	}
	for _, n := range ns {
		if n.Op != "emit" {
			continue
		}
		e, err := DecodeEmit(n.V)
		if err != nil {
			s.log.Warn("chain: a node notice not understood", "error", err)
			continue
		}
		if e.Address == "broadcast" {
			s.broadcast(e)
			continue
		}
		s.mu.Lock()
		if s.cur != nil && s.cur.address == e.Address {
			s.cur.events = append(s.cur.events, e)
		}
		s.mu.Unlock()
	}
}

func (s *Service) broadcast(e Emit) {
	fs, err := dagcbor.Fields(e.Message)
	if err != nil {
		s.log.Warn("chain: a broadcast record not understood", "error", err)
		return
	}
	v, _ := dagcbor.Decode(fs["tx"])
	tx, ok := v.(cid.Cid)
	if !ok {
		s.log.Warn("chain: a broadcast record names no transaction")
		return
	}
	b := Broadcast{Tx: tx, Raw: e.Body}
	if raw := fs["beef"]; raw != nil {
		if v, err := dagcbor.Decode(raw); err == nil {
			b.Beef, _ = v.([]byte)
		}
	}
	if s.bc == nil {
		s.log.Info("chain: broadcast (no broadcaster: sent nowhere)", "tx", tx)
		return
	}
	if err := s.bc.Broadcast(b); err != nil {
		s.log.Warn("chain: a broadcast failed; the node's record stays as it is", "tx", tx, "error", err)
	}
}

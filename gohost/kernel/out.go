package kernel

import (
	"errors"
	"fmt"

	"github.com/ipfs/go-cid"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/store"
)

// Out: what one call answered (kernel-zig/src/scheduler.zig enterOutValue): {commit: {thread,
// batch?}} — Thread, and Step the one step the call built (dag-cbor {thread, facts, ended, client?,
// kernel}; nil: none, the thread followed) — or {response} (Response: an answer for the client,
// nothing built).
type Out struct {
	Thread   cid.Cid
	Step     []byte
	Response *Response
}

// Entered: one call's answer with what the host keeps of the call (plan-ka-stage5 section 5): the
// reads it made (its own store's keys and other sources' facts: the write's conditions), the chain's
// half (the write's, with it), and what it put (Writes). They leave the Kernel with the answer.
type Entered struct {
	Out
	Reads  []store.Range
	Half   *store.ChainPart
	Writes Writes
}

// Writes: what one call put — blocks (Key: the CID's bytes) and keys, each in put order — written
// with the call's step, or not at all.
type Writes struct {
	Blocks []store.KV
	Keys   []store.KV
}

// buffer: the call's puts, readable by the call (imports.go storeGet, storeHas, keyGet).
type buffer struct {
	blocks, keys map[string][]byte
	order        Writes
}

func (b *buffer) putBlock(c, data []byte) {
	if _, ok := b.blocks[string(c)]; ok {
		return
	}
	if b.blocks == nil {
		b.blocks = map[string][]byte{}
	}
	b.blocks[string(c)] = data
	b.order.Blocks = append(b.order.Blocks, store.KV{Key: c, Value: data})
}

func (b *buffer) putKey(k, v []byte) {
	if b.keys == nil {
		b.keys = map[string][]byte{}
	}
	b.keys[string(k)] = v
	b.order.Keys = append(b.order.Keys, store.KV{Key: k, Value: v})
}

func (b buffer) writes() Writes { return b.order }

func parseOut(b []byte) (Out, error) {
	m, err := dagcbor.Fields(b)
	if err != nil || len(m) != 1 {
		return Out{}, fmt.Errorf("an enter answer that is not {commit} or {response}: %v", err)
	}
	if raw, ok := m["response"]; ok {
		r, err := ParseResponse(raw)
		if err != nil {
			return Out{}, fmt.Errorf("an enter answer's response: %w", err)
		}
		return Out{Response: &r}, nil
	}
	raw, ok := m["commit"]
	if !ok {
		return Out{}, errors.New("an enter answer that is not {commit} or {response}")
	}
	c, err := dagcbor.Fields(raw)
	if err != nil {
		return Out{}, fmt.Errorf("an enter answer's commit: %w", err)
	}
	tv, err := dagcbor.Decode(c["thread"])
	t, ok := tv.(cid.Cid)
	if err != nil || !ok {
		return Out{}, errors.New("an enter answer's commit names no thread")
	}
	out := Out{Thread: t}
	if s, ok := c["batch"]; ok {
		out.Step = []byte(s)
	}
	return out, nil
}

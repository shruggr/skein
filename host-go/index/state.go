// Package index reads the kernel's index of a set without the kernel (plan-go-host.md GH2; the read
// half of src/runtime/index-store.ts): the `state` pointer → the state record {kind: "skein-state",
// log, cursor, heads, index: {<map>: <root>}}, whose maps are Merkle search trees. The pointer is
// read on every call, so a reader beside a live kernel follows it. Read only.
//
// Keys (index-store.ts): numbers 8-byte big-endian with the sign bit flipped; binary CIDs; strings
// uvarint-length-prefixed.
package index

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
)

// Pointer is the state pointer's name (kernel-zig/src/index.zig POINTER).
const Pointer = "state"

// StateKind is the state record's kind (index.zig STATE_KIND).
const StateKind = "skein-state"

// Store is what the reader needs of a set (a store.Set or kernel.Store has it).
type Store interface {
	Get([]byte) ([]byte, bool, error)
	Pointer(string) ([]byte, bool, error)
}

// Reader reads one set's index. One goroutine at a time.
type Reader struct {
	s     Store
	last  *state
	nodes map[string]*node
}

// Open: a reader over s.
func Open(s interface {
	Get([]byte) ([]byte, bool, error)
	Pointer(string) ([]byte, bool, error)
}) *Reader {
	return &Reader{s: s, nodes: map[string]*node{}}
}

// Entry is one log entry: its number and its CID.
type Entry struct {
	N   int64
	CID []byte
}

type state struct {
	cid    []byte
	log    []byte
	cursor int64
	roots  map[string][]byte
}

// Maps: the index's maps (index-store.ts MAPS).
var Maps = []string{"log", "unique", "chains", "updates", "threads", "resting", "sleepers", "awaits", "edges", "heads", "events", "on"}

// ErrNoState: the set has no state pointer (the kernel has not committed).
var ErrNoState = errors.New("index: no state pointer")

func (r *Reader) state() (*state, error) {
	c, ok, err := r.s.Pointer(Pointer)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, ErrNoState
	}
	if r.last != nil && bytes.Equal(r.last.cid, c) {
		return r.last, nil
	}
	b, ok, err := r.s.Get(c)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("%w: the state record %x", ErrNotFound, c)
	}
	v, err := decode(b)
	if err != nil {
		return nil, fmt.Errorf("index: the state record %x: %w", c, err)
	}
	m, ok := v.(map[string]any)
	if !ok || m["kind"] != StateKind {
		return nil, fmt.Errorf("index: %x is not a state record", c)
	}
	idx, _ := m["index"].(map[string]any)
	st := &state{cid: c, log: cidOf(m["log"]), roots: map[string][]byte{}}
	switch x := m["cursor"].(type) {
	case uint64:
		st.cursor = int64(x)
	case int64:
		st.cursor = x
	}
	for _, name := range Maps {
		if name == "heads" {
			st.roots[name] = cidOf(m["heads"])
		} else {
			st.roots[name] = cidOf(idx[name])
		}
	}
	r.last = st
	return st, nil
}

func (r *Reader) root(name string) ([]byte, error) {
	st, err := r.state()
	if err != nil {
		return nil, err
	}
	return st.roots[name], nil
}

// Tip: the log's last entry (the state record's `log`); ok false for an empty log.
func (r *Reader) Tip() ([]byte, bool, error) {
	st, err := r.state()
	if err != nil {
		return nil, false, err
	}
	return st.log, st.log != nil, nil
}

// Log: every entry, in order (the `log` map: be64(n) → entry CID).
func (r *Reader) Log() ([]Entry, error) {
	root, err := r.root("log")
	if err != nil {
		return nil, err
	}
	var out []Entry
	err = r.walk(root, nil, nil, func(k []byte, v any) error {
		c := cidOf(v)
		if len(k) != 8 || c == nil {
			return fmt.Errorf("index: a log entry %x is not be64 → CID", k)
		}
		out = append(out, Entry{N: readBe64(k), CID: c})
		return nil
	})
	return out, err
}

// Head: the tree a named head names; ok false if it never moved.
func (r *Reader) Head(name string) ([]byte, bool, error) {
	root, err := r.root("heads")
	if err != nil {
		return nil, false, err
	}
	v, ok, err := r.lookup(root, strKey(name))
	if !ok || err != nil {
		return nil, false, err
	}
	c := cidOf(v)
	return c, c != nil, nil
}

// Heads: every head's name and tree.
func (r *Reader) Heads() (map[string][]byte, error) {
	root, err := r.root("heads")
	if err != nil {
		return nil, err
	}
	out := map[string][]byte{}
	err = r.walk(root, nil, nil, func(k []byte, v any) error {
		name, err := readStrKey(k)
		if err != nil {
			return err
		}
		out[name] = cidOf(v)
		return nil
	})
	return out, err
}

func be64(n int64) []byte {
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], uint64(n)^(1<<63))
	return b[:]
}

func readBe64(b []byte) int64 { return int64(binary.BigEndian.Uint64(b) ^ (1 << 63)) }

func strKey(s string) []byte {
	return append(binary.AppendUvarint(nil, uint64(len(s))), s...)
}

func readStrKey(b []byte) (string, error) {
	n, used := binary.Uvarint(b)
	if used <= 0 || uint64(len(b)-used) < n {
		return "", fmt.Errorf("index: a string key %x", b)
	}
	return string(b[used : used+int(n)]), nil
}

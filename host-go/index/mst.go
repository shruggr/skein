package index

import (
	"bytes"
	"errors"
	"fmt"
	"reflect"

	"github.com/fxamacker/cbor/v2"
)

// The kernel's maps are Merkle search trees of dag-cbor nodes [left, [[key, value, right]…]]
// (kernel-zig/src/index.zig; the SDK's mst.zig), read here as src/runtime/index-store.ts Trees.

var dec = func() cbor.DecMode {
	m, err := cbor.DecOptions{
		DefaultMapType:  reflect.TypeOf(map[string]any(nil)),
		MaxNestedLevels: 256,
	}.DecMode()
	if err != nil {
		panic(err)
	}
	return m
}()

// decode: a dag-cbor block as Go values (maps map[string]any, CIDs cbor.Tag 42).
func decode(b []byte) (any, error) {
	var v any
	if err := dec.Unmarshal(b, &v); err != nil {
		return nil, err
	}
	return v, nil
}

// cidOf: a dag-cbor link (tag 42: a 0x00 then the binary CID) as the binary CID; nil for anything else.
func cidOf(v any) []byte {
	t, ok := v.(cbor.Tag)
	if !ok || t.Number != 42 {
		return nil
	}
	b, ok := t.Content.([]byte)
	if !ok || len(b) < 2 || b[0] != 0 {
		return nil
	}
	return append([]byte(nil), b[1:]...)
}

// ErrNotFound: a block the index names is not in the store.
var ErrNotFound = errors.New("index: block not found")

type entry struct {
	key   []byte
	value any
	right []byte
}

type node struct {
	left    []byte
	entries []entry
}

func (r *Reader) node(c []byte) (*node, error) {
	if n, ok := r.nodes[string(c)]; ok {
		return n, nil
	}
	b, ok, err := r.s.Get(c)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("%w: %x", ErrNotFound, c)
	}
	v, err := decode(b)
	if err != nil {
		return nil, fmt.Errorf("index: node %x: %w", c, err)
	}
	a, ok := v.([]any)
	if !ok || len(a) != 2 {
		return nil, fmt.Errorf("index: node %x is not [left, entries]", c)
	}
	es, ok := a[1].([]any)
	if !ok {
		return nil, fmt.Errorf("index: node %x: entries are not a list", c)
	}
	n := &node{left: cidOf(a[0])}
	for _, x := range es {
		e, ok := x.([]any)
		if !ok || len(e) != 3 {
			return nil, fmt.Errorf("index: node %x: an entry is not [key, value, right]", c)
		}
		k, ok := e[0].([]byte)
		if !ok {
			return nil, fmt.Errorf("index: node %x: a key is not bytes", c)
		}
		n.entries = append(n.entries, entry{key: k, value: e[1], right: cidOf(e[2])})
	}
	if len(r.nodes) > 20_000 {
		r.nodes = map[string]*node{}
	}
	r.nodes[string(c)] = n
	return n, nil
}

// lookup: the value under key, or ok false.
func (r *Reader) lookup(root, key []byte) (any, bool, error) {
	for c := root; c != nil; {
		n, err := r.node(c)
		if err != nil {
			return nil, false, err
		}
		i := 0
		for i < len(n.entries) && bytes.Compare(n.entries[i].key, key) < 0 {
			i++
		}
		if i < len(n.entries) && bytes.Equal(n.entries[i].key, key) {
			return n.entries[i].value, true, nil
		}
		if i == 0 {
			c = n.left
		} else {
			c = n.entries[i-1].right
		}
	}
	return nil, false, nil
}

// bound: a range's end; nil means none (an empty key is a bound, as in index-store.ts).
type bound = *[]byte

// walk: entries with lo <= key < hi, in key order (index-store.ts Trees.range).
func (r *Reader) walk(root []byte, lo, hi bound, fn func(k []byte, v any) error) error {
	if root == nil {
		return nil
	}
	n, err := r.node(root)
	if err != nil {
		return err
	}
	es := n.entries
	for j := 0; j <= len(es); j++ {
		gap := n.left
		if j > 0 {
			gap = es[j-1].right
		}
		loOk := j == len(es) || lo == nil || bytes.Compare(*lo, es[j].key) < 0
		hiOk := j == 0 || hi == nil || bytes.Compare(es[j-1].key, *hi) < 0
		if loOk && hiOk {
			if err := r.walk(gap, lo, hi, fn); err != nil {
				return err
			}
		}
		if j == len(es) {
			break
		}
		k := es[j].key
		if hi != nil && bytes.Compare(k, *hi) >= 0 {
			break
		}
		if lo == nil || bytes.Compare(k, *lo) >= 0 {
			if err := fn(k, es[j].value); err != nil {
				return err
			}
		}
	}
	return nil
}

// succ: the least key after every key with prefix p; nil when there is none.
func succ(p []byte) bound {
	b := append([]byte(nil), p...)
	for i := len(b) - 1; i >= 0; i-- {
		if b[i] != 0xff {
			b[i]++
			b = b[:i+1]
			return &b
		}
	}
	return nil
}

func (r *Reader) prefixed(root, p []byte, fn func(k []byte, v any) error) error {
	lo := append([]byte{}, p...)
	return r.walk(root, &lo, succ(p), fn)
}

package storetest

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"math/rand/v2"
	"reflect"
	"sort"

	"github.com/fxamacker/cbor/v2"
	"github.com/shruggr/skein/host-go/index"
	"github.com/shruggr/skein/host-go/store"
)

// A stream of kernel-shaped commits for the crash and open-time tests: each step puts its content
// blocks and its log entry straight to the store (as the kernel does: index.zig puts records outside a
// batch), then ONE batch with the index's nodes (the log map and the heads map, Merkle search trees as
// index.zig keeps them), the state record and the `state` pointer (index.zig writeState). So the index
// reader reads it like a kernel's set: Tip, Log, Heads.

var enc = func() cbor.EncMode {
	m, err := cbor.EncOptions{Sort: cbor.SortLengthFirst}.EncMode()
	if err != nil {
		panic(err)
	}
	return m
}()

var dec = func() cbor.DecMode {
	m, err := cbor.DecOptions{DefaultMapType: reflect.TypeOf(map[string]any(nil))}.DecMode()
	if err != nil {
		panic(err)
	}
	return m
}()

func link(c []byte) any {
	if c == nil {
		return nil
	}
	return cbor.Tag{Number: 42, Content: append([]byte{0}, c...)}
}

func unlink(v any) []byte {
	t, ok := v.(cbor.Tag)
	if !ok || t.Number != 42 {
		return nil
	}
	b, _ := t.Content.([]byte)
	if len(b) < 1 {
		return nil
	}
	return b[1:]
}

// dagCbor: a value's dag-cbor bytes and its CIDv1 (dag-cbor 0x71, sha2-256).
func dagCbor(v any) (cid, data []byte) {
	data, err := enc.Marshal(v)
	if err != nil {
		panic(err)
	}
	d := sha256.Sum256(data)
	return append([]byte{0x01, 0x71, 0x12, 0x20}, d[:]...), data
}

func be64(n int64) []byte {
	var b [8]byte
	u := uint64(n) ^ (1 << 63)
	for i := 7; i >= 0; i-- {
		b[i] = byte(u)
		u >>= 8
	}
	return b[:]
}

func strKey(s string) []byte {
	var out []byte
	v := uint64(len(s))
	for v >= 0x80 {
		out = append(out, byte(v)|0x80)
		v >>= 7
	}
	return append(append(out, byte(v)), s...)
}

// level: sha2-256(key)'s leading zero 5-bit groups (index-store.ts level).
func level(key []byte) int {
	d := sha256.Sum256(key)
	bit := 0
	for bit < 255 && (d[bit>>3]>>(7-(bit&7)))&1 == 0 {
		bit++
	}
	return bit / 5
}

type kv struct {
	k []byte
	v []byte // a CID
}

// buildTree: the canonical tree of these pairs (index-store.ts buildTree): its root and its nodes.
func buildTree(pairs []kv, put func(cid, data []byte)) []byte {
	sort.Slice(pairs, func(i, j int) bool { return bytes.Compare(pairs[i].k, pairs[j].k) < 0 })
	lv := make([]int, len(pairs))
	for i, p := range pairs {
		lv[i] = level(p.k)
	}
	var mk func(from, to int) []byte
	mk = func(from, to int) []byte {
		if from >= to {
			return nil
		}
		top := -1
		for i := from; i < to; i++ {
			top = max(top, lv[i])
		}
		var at []int
		for i := from; i < to; i++ {
			if lv[i] == top {
				at = append(at, i)
			}
		}
		left := mk(from, at[0])
		es := make([]any, len(at))
		for j, i := range at {
			end := to
			if j+1 < len(at) {
				end = at[j+1]
			}
			es[j] = []any{pairs[i].k, link(pairs[i].v), link(mk(i+1, end))}
		}
		c, d := dagCbor([]any{link(left), es})
		put(c, d)
		return c
	}
	return mk(0, len(pairs))
}

// writer: the stream's state in one process.
type writer struct {
	s     store.Set
	log   []kv // be64(n) → entry CID
	prev  []byte
	n     int64
	rng   *rand.Rand
	put   map[string]bool // index nodes put by this process (skipped next time)
	state []byte
}

// newWriter: continue the stream a set holds (read back through the index reader).
func newWriter(s store.Set, seed uint64) (*writer, error) {
	w := &writer{s: s, rng: rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15)), put: map[string]bool{}}
	r := index.Open(s)
	log, err := r.Log()
	if errors.Is(err, index.ErrNoState) {
		return w, nil
	}
	if err != nil {
		return nil, err
	}
	for _, e := range log {
		w.log = append(w.log, kv{be64(e.N), e.CID})
	}
	w.n = int64(len(log))
	if len(log) > 0 {
		w.prev = log[len(log)-1].CID
	}
	w.state, _, err = s.Pointer(index.Pointer)
	return w, err
}

// prepare: the next step's content and entry, put straight to the store; returns the batch to write.
func (w *writer) prepare() (blocks []kv2, stateCID []byte, err error) {
	var content []any
	var last []byte
	for k := 0; k < 1+w.rng.IntN(6); k++ {
		b := make([]byte, 64+w.rng.IntN(16<<10))
		for i := range b {
			b[i] = byte(w.rng.Uint32())
		}
		c := RawCID(b)
		if err := w.s.Put(c, b); err != nil {
			return nil, nil, err
		}
		content = append(content, link(c))
		last = c
	}
	ec, ed := dagCbor(map[string]any{"kind": "entry", "n": w.n, "prev": link(w.prev), "content": content})
	if err := w.s.Put(ec, ed); err != nil {
		return nil, nil, err
	}
	w.log = append(w.log, kv{be64(w.n), ec})
	var nodes []kv2
	collect := func(c, d []byte) {
		if !w.put[string(c)] {
			nodes = append(nodes, kv2{c, d})
		}
	}
	logRoot := buildTree(append([]kv(nil), w.log...), collect)
	headsRoot := buildTree([]kv{{strKey("main"), last}, {strKey("entry"), ec}}, collect)
	sc, sd := dagCbor(map[string]any{"kind": index.StateKind, "log": link(ec), "cursor": w.n, "heads": link(headsRoot),
		"index": map[string]any{"log": link(logRoot)}})
	nodes = append(nodes, kv2{sc, sd})
	w.prev = ec
	w.n++
	return nodes, sc, nil
}

type kv2 struct{ cid, data []byte }

// commit: the batch of index nodes, the state record, the pointer (index.zig writeState).
func (w *writer) commit(nodes []kv2, stateCID []byte) error {
	if err := w.s.Begin(); err != nil {
		return err
	}
	for _, x := range nodes {
		if err := w.s.Put(x.cid, x.data); err != nil {
			w.s.Rollback()
			return err
		}
	}
	if err := w.s.SetPointer(index.Pointer, stateCID); err != nil {
		w.s.Rollback()
		return err
	}
	if err := w.s.Commit(); err != nil {
		return err
	}
	for _, x := range nodes {
		w.put[string(x.cid)] = true
	}
	w.state = stateCID
	return nil
}

// verifying: a set whose every block read is checked against its CID (sha2-256).
type verifying struct{ s store.Set }

func (v verifying) Get(c []byte) ([]byte, bool, error) {
	b, ok, err := v.s.Get(c)
	if !ok || err != nil {
		return b, ok, err
	}
	if len(c) < 36 || c[len(c)-34] != 0x12 || c[len(c)-33] != 0x20 {
		return nil, false, fmt.Errorf("%x: not a sha2-256 CID", c)
	}
	if d := sha256.Sum256(b); !bytes.Equal(d[:], c[len(c)-32:]) {
		return nil, false, fmt.Errorf("%x: the stored bytes do not hash to the CID", c)
	}
	return b, true, nil
}

func (v verifying) Pointer(n string) ([]byte, bool, error) { return v.s.Pointer(n) }

// verifyStream: everything the state pointer reaches through the index is present and hashes to its
// CID — the log from the tip back to entry 0 (each entry's content and its prev link), the heads.
// Returns the pointer (nil: none) and the number of entries.
func verifyStream(s store.Set) ([]byte, int, error) {
	p, ok, err := s.Pointer(index.Pointer)
	if err != nil || !ok {
		return nil, 0, err
	}
	v := verifying{s}
	if _, ok, err := v.Get(p); err != nil || !ok {
		return p, 0, fmt.Errorf("the state record %x: present %v, %v", p, ok, err)
	}
	r := index.Open(v)
	log, err := r.Log()
	if err != nil {
		return p, 0, fmt.Errorf("the log: %w", err)
	}
	var prev []byte
	for i, e := range log {
		if e.N != int64(i) {
			return p, 0, fmt.Errorf("log entry %d numbered %d", i, e.N)
		}
		b, ok, err := v.Get(e.CID)
		if err != nil || !ok {
			return p, 0, fmt.Errorf("entry %d %x: present %v, %v", i, e.CID, ok, err)
		}
		var m map[string]any
		if err := dec.Unmarshal(b, &m); err != nil {
			return p, 0, err
		}
		if !bytes.Equal(unlink(m["prev"]), prev) {
			return p, 0, fmt.Errorf("entry %d: prev %x, want %x", i, unlink(m["prev"]), prev)
		}
		for _, c := range m["content"].([]any) {
			if _, ok, err := v.Get(unlink(c)); err != nil || !ok {
				return p, 0, fmt.Errorf("entry %d: content %x: present %v, %v", i, unlink(c), ok, err)
			}
		}
		prev = e.CID
	}
	tip, ok, err := r.Tip()
	if err != nil || !ok || !bytes.Equal(tip, prev) {
		return p, 0, fmt.Errorf("the tip %x (%v, %v) is not the last entry %x", tip, ok, err, prev)
	}
	heads, err := r.Heads()
	if err != nil {
		return p, 0, fmt.Errorf("the heads: %w", err)
	}
	if len(heads) != 2 || !bytes.Equal(heads["entry"], tip) {
		return p, 0, fmt.Errorf("the heads: %d, entry %x", len(heads), heads["entry"])
	}
	for name, c := range heads {
		if _, ok, err := v.Get(c); err != nil || !ok {
			return p, 0, fmt.Errorf("head %s %x: present %v, %v", name, c, ok, err)
		}
	}
	return p, len(log), nil
}

package kernel

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
)

// memSet: a test-only Store (GH2's `mem:` engine replaces it after G0-INT) — kernel.js's
// MemoryStore with the Node host's chain exception, as fixtures/calls.ts replays on: reads see the
// batch, the set's blocks, then the chain set's; a Put of a CID it can read is a success that
// changes nothing.
type memSet struct {
	name     string
	blocks   map[string][]byte
	ptrs     map[string][]byte
	tx       *memBatch
	chain    *memSet
	readOnly bool
}

type memBatch struct {
	blocks map[string][]byte
	ptrs   map[string][]byte
}

var _ Store = (*memSet)(nil)

func newMemSet(name string, chain *memSet) *memSet {
	return &memSet{name: name, blocks: map[string][]byte{}, ptrs: map[string][]byte{}, chain: chain}
}

func (s *memSet) get(cid []byte) ([]byte, bool) {
	k := string(cid)
	if s.tx != nil {
		if b, ok := s.tx.blocks[k]; ok {
			return b, true
		}
	}
	if b, ok := s.blocks[k]; ok {
		return b, true
	}
	if s.chain != nil {
		return s.chain.get(cid)
	}
	return nil, false
}

func (s *memSet) Get(cid []byte) ([]byte, bool, error) {
	b, ok := s.get(cid)
	return clone(b), ok, nil
}
func (s *memSet) Has(cid []byte) (bool, error) { _, ok := s.get(cid); return ok, nil }
func (s *memSet) Put(cid, data []byte) error {
	if s.readOnly {
		return fmt.Errorf("memSet %s: read-only", s.name)
	}
	if _, ok := s.get(cid); ok {
		return nil
	}
	if s.tx != nil {
		s.tx.blocks[string(cid)] = clone(data)
	} else {
		s.blocks[string(cid)] = clone(data)
	}
	return nil
}
func (s *memSet) Pointer(name string) ([]byte, bool, error) {
	if s.tx != nil {
		if c, ok := s.tx.ptrs[name]; ok {
			return clone(c), true, nil
		}
	}
	c, ok := s.ptrs[name]
	return clone(c), ok, nil
}
func (s *memSet) SetPointer(name string, cid []byte) error {
	if s.readOnly {
		return fmt.Errorf("memSet %s: read-only", s.name)
	}
	if s.tx != nil {
		s.tx.ptrs[name] = clone(cid)
	} else {
		s.ptrs[name] = clone(cid)
	}
	return nil
}
func (s *memSet) Begin() error {
	s.tx = &memBatch{blocks: map[string][]byte{}, ptrs: map[string][]byte{}}
	return nil
}
func (s *memSet) Commit() error {
	t := s.tx
	s.tx = nil
	if t == nil {
		return nil
	}
	for k, v := range t.blocks {
		s.blocks[k] = v
	}
	for k, v := range t.ptrs {
		s.ptrs[k] = v
	}
	return nil
}
func (s *memSet) Rollback() error { s.tx = nil; return nil }
func (s *memSet) ReadOnly() bool  { return s.readOnly }

// readOnlyView: a replay's source — the set's committed data, read-only (calls.ts: a read-only
// SetStore over copies of the final set's maps).
func (s *memSet) readOnlyView() *memSet {
	v := newMemSet(s.name, s.chain)
	for k, b := range s.blocks {
		v.blocks[k] = b
	}
	for k, c := range s.ptrs {
		v.ptrs[k] = c
	}
	v.readOnly = true
	return v
}

// ------------------------------------------------------------ bundles (kernel.js readBundle / I.2)

func loadBundle(s *memSet, b []byte) error {
	i := 0
	u32 := func() (int, error) {
		if i+4 > len(b) {
			return 0, fmt.Errorf("bundle: short at %d", i)
		}
		v := int(binary.LittleEndian.Uint32(b[i:]))
		i += 4
		return v, nil
	}
	for {
		cn, err := u32()
		if err != nil {
			return err
		}
		if cn == 0 {
			break
		}
		cid := string(b[i : i+cn])
		i += cn
		bn, err := u32()
		if err != nil {
			return err
		}
		s.blocks[cid] = clone(b[i : i+bn])
		i += bn
	}
	for i < len(b) {
		nn, err := u32()
		if err != nil {
			return err
		}
		name := string(b[i : i+nn])
		i += nn
		cn, err := u32()
		if err != nil {
			return err
		}
		s.ptrs[name] = clone(b[i : i+cn])
		i += cn
	}
	return nil
}

// content: what a bundle of the set holds — its blocks and the chain set's together, its pointers
// (calls.ts contentOf), one line each, sorted.
func (s *memSet) content() string {
	blocks := map[string][]byte{}
	for k, v := range s.blocks {
		blocks[k] = v
	}
	if s.chain != nil {
		for k, v := range s.chain.blocks {
			blocks[k] = v
		}
	}
	return contentLines(blocks, s.ptrs)
}

func contentLines(blocks, ptrs map[string][]byte) string {
	keys := make([]string, 0, len(blocks))
	for k := range blocks {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var sb strings.Builder
	for _, k := range keys {
		fmt.Fprintf(&sb, "%x:%x\n", k, blocks[k])
	}
	sb.WriteString("--\n")
	names := make([]string, 0, len(ptrs))
	for n := range ptrs {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		fmt.Fprintf(&sb, "%s=%x\n", n, ptrs[n])
	}
	return sb.String()
}

func bundleContent(b []byte) (string, error) {
	s := newMemSet("", nil)
	if err := loadBundle(s, b); err != nil {
		return "", err
	}
	return s.content(), nil
}

// firstDiff: where two contents part (a line of each).
func firstDiff(a, b string) string {
	al, bl := strings.Split(a, "\n"), strings.Split(b, "\n")
	for k := 0; k < len(al) || k < len(bl); k++ {
		var x, y string
		if k < len(al) {
			x = al[k]
		}
		if k < len(bl) {
			y = bl[k]
		}
		if x != y {
			return fmt.Sprintf("line %d: go %.160s | node %.160s", k, x, y)
		}
	}
	return "equal"
}

// codecOf: a binary CID's codec (kernel.js codecOf).
func codecOf(cid []byte) uint64 {
	i := 0
	varint := func() uint64 {
		var x uint64
		var sh uint
		for i < len(cid) {
			c := cid[i]
			i++
			x |= uint64(c&0x7f) << sh
			if c&0x80 == 0 {
				return x
			}
			sh += 7
		}
		return x
	}
	varint()
	return varint()
}

func hx(b []byte) string {
	if b == nil {
		return "null"
	}
	s := hex.EncodeToString(b)
	if len(s) > 400 {
		return s[:400] + "…"
	}
	return s
}

var _ = bytes.Equal

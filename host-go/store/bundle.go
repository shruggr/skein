package store

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"sort"
)

// The kernel.js bundle (KZ web/kernel.js readBundle/writeBundle): [u32le len][cid][u32le len][bytes]…
// [u32le 0], then [u32le len][name][u32le len][cid]… to the end.

type block struct{ cid, data []byte }

func entriesOf(s Set) ([]block, error) {
	var out []block
	err := s.Entries(func(cid, data []byte) error {
		out = append(out, block{cid, data})
		return nil
	})
	return out, err
}

// WriteBundle: a set's blocks AND the chain set's (what it reads through the chain exception), in
// CID byte order, each once; then its pointers, in name order.
func WriteBundle(e Engine, set string) ([]byte, error) {
	s, err := e.Set(set, true)
	if err != nil {
		return nil, err
	}
	own, err := entriesOf(s)
	if err != nil {
		return nil, err
	}
	all := own
	if set != ChainSet {
		cs, err := e.Set(ChainSet, true)
		if err != nil {
			return nil, err
		}
		chain, err := entriesOf(cs)
		if err != nil {
			return nil, err
		}
		all = make([]block, 0, len(own)+len(chain))
		i, j := 0, 0
		for i < len(own) || j < len(chain) {
			switch {
			case j == len(chain) || (i < len(own) && bytes.Compare(own[i].cid, chain[j].cid) < 0):
				all = append(all, own[i])
				i++
			case i == len(own) || bytes.Compare(own[i].cid, chain[j].cid) > 0:
				all = append(all, chain[j])
				j++
			default:
				all = append(all, own[i])
				i, j = i+1, j+1
			}
		}
	}
	pl, ok := s.(pointerLister)
	if !ok {
		return nil, fmt.Errorf("store: set %q cannot list its pointers", set)
	}
	ptrs, err := pl.Pointers()
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(ptrs))
	for n := range ptrs {
		names = append(names, n)
	}
	sort.Strings(names)

	var buf bytes.Buffer
	put := func(b []byte) {
		var n [4]byte
		binary.LittleEndian.PutUint32(n[:], uint32(len(b)))
		buf.Write(n[:])
		buf.Write(b)
	}
	for _, b := range all {
		put(b.cid)
		put(b.data)
	}
	buf.Write([]byte{0, 0, 0, 0})
	for _, n := range names {
		put([]byte(n))
		put(ptrs[n])
	}
	return buf.Bytes(), nil
}

var errBundle = errors.New("store: a truncated bundle")

// ReadBundle: a bundle into a writable set, in one batch — its blocks, then its pointers.
func ReadBundle(e Engine, set string, b []byte) error {
	i := 0
	next := func() ([]byte, error) {
		if len(b)-i < 4 {
			return nil, errBundle
		}
		n := int(binary.LittleEndian.Uint32(b[i:]))
		i += 4
		if len(b)-i < n {
			return nil, errBundle
		}
		v := b[i : i+n]
		i += n
		return v, nil
	}
	var blocks []block
	for {
		if len(b)-i < 4 {
			return errBundle
		}
		if binary.LittleEndian.Uint32(b[i:]) == 0 {
			i += 4
			break
		}
		c, err := next()
		if err != nil {
			return err
		}
		d, err := next()
		if err != nil {
			return err
		}
		blocks = append(blocks, block{c, d})
	}
	type ptr struct {
		name string
		cid  []byte
	}
	var ptrs []ptr
	for i < len(b) {
		n, err := next()
		if err != nil {
			return err
		}
		c, err := next()
		if err != nil {
			return err
		}
		ptrs = append(ptrs, ptr{string(n), c})
	}
	s, err := e.Set(set, false)
	if err != nil {
		return err
	}
	if err := s.Begin(); err != nil {
		return err
	}
	for _, x := range blocks {
		if err := s.Put(x.cid, x.data); err != nil {
			s.Rollback()
			return err
		}
	}
	for _, p := range ptrs {
		if err := s.SetPointer(p.name, p.cid); err != nil {
			s.Rollback()
			return err
		}
	}
	return s.Commit()
}

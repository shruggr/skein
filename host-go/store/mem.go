package store

import (
	"sort"
	"sync"
)

// memEngine is "mem:": every block once, each set's members and pointers, in memory (tests). The
// layout is the other engines' (blocks once per engine, set membership, per-set pointers).
type memEngine struct {
	mu       sync.RWMutex
	blocks   map[string][]byte
	members  map[string]map[string]struct{}
	pointers map[string]map[string][]byte
}

// newMem is a fresh "mem:" engine.
func newMem() Engine {
	return &memEngine{blocks: map[string][]byte{}, members: map[string]map[string]struct{}{}, pointers: map[string]map[string][]byte{}}
}

func (e *memEngine) Set(name string, readOnly bool) (Set, error) {
	return &memSet{e: e, name: name, ro: readOnly}, nil
}

func (e *memEngine) Sets() ([]string, error) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	seen := map[string]bool{}
	for s, m := range e.members {
		if len(m) > 0 {
			seen[s] = true
		}
	}
	for s, m := range e.pointers {
		if len(m) > 0 {
			seen[s] = true
		}
	}
	out := make([]string, 0, len(seen))
	for s := range seen {
		out = append(out, s)
	}
	sort.Strings(out)
	return out, nil
}

func (e *memEngine) Close() error { return nil }

// batch: a set's buffered writes (reads see them; Commit applies them, Rollback drops them).
type batch struct {
	blocks   map[string][]byte
	pointers map[string][]byte
}

func newBatch() *batch { return &batch{blocks: map[string][]byte{}, pointers: map[string][]byte{}} }

func (b *batch) empty() bool { return b == nil || (len(b.blocks) == 0 && len(b.pointers) == 0) }

func clone(b []byte) []byte { return append([]byte(nil), b...) }

type memSet struct {
	e    *memEngine
	name string
	ro   bool
	tx   *batch
}

func (s *memSet) holds(k string) bool {
	if _, ok := s.e.members[s.name][k]; ok {
		return true
	}
	if s.name != ChainSet {
		_, ok := s.e.members[ChainSet][k]
		return ok
	}
	return false
}

func (s *memSet) Get(cid []byte) ([]byte, bool, error) {
	k := string(cid)
	if s.tx != nil {
		if v, ok := s.tx.blocks[k]; ok {
			return clone(v), true, nil
		}
	}
	s.e.mu.RLock()
	defer s.e.mu.RUnlock()
	if !s.holds(k) {
		return nil, false, nil
	}
	return clone(s.e.blocks[k]), true, nil
}

func (s *memSet) Has(cid []byte) (bool, error) {
	k := string(cid)
	if s.tx != nil {
		if _, ok := s.tx.blocks[k]; ok {
			return true, nil
		}
	}
	s.e.mu.RLock()
	defer s.e.mu.RUnlock()
	return s.holds(k), nil
}

func (s *memSet) Put(cid, data []byte) error {
	if s.ro {
		return ErrReadOnly
	}
	k := string(cid)
	if s.tx != nil {
		if _, ok := s.tx.blocks[k]; !ok {
			s.e.mu.RLock()
			stored, had := s.e.blocks[k]
			s.e.mu.RUnlock()
			if had {
				data = stored // a block's bytes never change
			}
			s.tx.blocks[k] = clone(data)
		}
		return nil
	}
	s.apply(&batch{blocks: map[string][]byte{k: data}})
	return nil
}

func (s *memSet) Pointer(name string) ([]byte, bool, error) {
	if s.tx != nil {
		if v, ok := s.tx.pointers[name]; ok {
			return clone(v), true, nil
		}
	}
	s.e.mu.RLock()
	defer s.e.mu.RUnlock()
	v, ok := s.e.pointers[s.name][name]
	if !ok {
		return nil, false, nil
	}
	return clone(v), true, nil
}

func (s *memSet) SetPointer(name string, cid []byte) error {
	if s.ro {
		return ErrReadOnly
	}
	if s.tx != nil {
		s.tx.pointers[name] = clone(cid)
		return nil
	}
	s.apply(&batch{pointers: map[string][]byte{name: cid}})
	return nil
}

func (s *memSet) Begin() error { s.tx = newBatch(); return nil }

func (s *memSet) Commit() error {
	t := s.tx
	s.tx = nil
	if t.empty() {
		return nil
	}
	s.apply(t)
	return nil
}

func (s *memSet) Rollback() error { s.tx = nil; return nil }

func (s *memSet) ReadOnly() bool { return s.ro }

func (s *memSet) apply(t *batch) {
	s.e.mu.Lock()
	defer s.e.mu.Unlock()
	m := s.e.members[s.name]
	if m == nil && len(t.blocks) > 0 {
		m = map[string]struct{}{}
		s.e.members[s.name] = m
	}
	for k, v := range t.blocks {
		if _, ok := s.e.blocks[k]; !ok {
			s.e.blocks[k] = clone(v)
		}
		m[k] = struct{}{}
	}
	p := s.e.pointers[s.name]
	if p == nil && len(t.pointers) > 0 {
		p = map[string][]byte{}
		s.e.pointers[s.name] = p
	}
	for n, c := range t.pointers {
		p[n] = clone(c)
	}
}

func (s *memSet) Entries(fn func(cid, data []byte) error) error {
	s.e.mu.RLock()
	keys := make([]string, 0, len(s.e.members[s.name]))
	for k := range s.e.members[s.name] {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	data := make([][]byte, len(keys))
	for i, k := range keys {
		data[i] = clone(s.e.blocks[k])
	}
	s.e.mu.RUnlock()
	for i, k := range keys {
		if err := fn([]byte(k), data[i]); err != nil {
			return err
		}
	}
	return nil
}

// Pointers: the set's committed pointers (WriteBundle).
func (s *memSet) Pointers() (map[string][]byte, error) {
	s.e.mu.RLock()
	defer s.e.mu.RUnlock()
	out := map[string][]byte{}
	for n, c := range s.e.pointers[s.name] {
		out[n] = clone(c)
	}
	return out, nil
}

// Package mem is the in-memory store engine for tests: the same contract as store/pebble (the
// conformance suite in store/storetest runs on both). Blocks once, each set's members and
// pointers, host records; one lock. Nothing is lost, so every committed pointer is durable.
package mem

import (
	"bytes"
	"sort"
	"strings"
	"sync"

	"github.com/shruggr/skein/gohost/store"
)

// Engine is an in-memory database.
type Engine struct {
	node string

	mu       sync.RWMutex
	blocks   map[string][]byte
	members  map[string]map[string]struct{}
	pointers map[string]map[string][]byte
	records  map[string][]byte
}

// New: an empty engine; node is the install's node handle (the view gate reads it).
func New(node string) *Engine {
	if err := store.CheckName(node); err != nil {
		panic("mem.New: the node handle: " + err.Error())
	}
	return &Engine{
		node:     node,
		blocks:   map[string][]byte{},
		members:  map[string]map[string]struct{}{},
		pointers: map[string]map[string][]byte{},
		records:  map[string][]byte{},
	}
}

func (e *Engine) Close() error { return nil }

func clone(b []byte) []byte {
	if b == nil {
		return nil
	}
	return append([]byte{}, b...)
}

func (e *Engine) fallbacks(set string, view bool) []string {
	switch {
	case set == store.ChainSet:
		return nil
	case view && set != e.node:
		return []string{e.node, store.ChainSet}
	default:
		return []string{store.ChainSet}
	}
}

// holdsLocked: with e.mu held.
func (e *Engine) holdsLocked(set string, fb []string, k string) bool {
	if _, ok := e.members[set][k]; ok {
		return true
	}
	for _, f := range fb {
		if _, ok := e.members[f][k]; ok {
			return true
		}
	}
	return false
}

func (e *Engine) pointer(set, name string) ([]byte, bool) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	v, ok := e.pointers[set][name]
	return clone(v), ok
}

func (e *Engine) Writer(set string) (store.Store, error) {
	if err := store.CheckName(set); err != nil {
		return nil, err
	}
	return &writer{e: e, set: set, fb: e.fallbacks(set, false)}, nil
}

func (e *Engine) View(set string) (store.View, error) {
	if err := store.CheckName(set); err != nil {
		return nil, err
	}
	at, _ := e.pointer(set, "state")
	return &view{e: e, set: set, fb: e.fallbacks(set, true), at: at}, nil
}

func (e *Engine) Record(k []byte) ([]byte, bool, error) {
	if err := store.CheckRecordKey(k); err != nil {
		return nil, false, err
	}
	e.mu.RLock()
	defer e.mu.RUnlock()
	v, ok := e.records[string(k)]
	return clone(v), ok, nil
}

func (e *Engine) PutRecords(recs ...store.KV) error {
	for _, r := range recs {
		if err := store.CheckRecordKey(r.Key); err != nil {
			return err
		}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, r := range recs {
		e.records[string(r.Key)] = append([]byte{}, r.Value...)
	}
	return nil
}

func (e *Engine) DeleteRecords(keys ...[]byte) error {
	for _, k := range keys {
		if err := store.CheckRecordKey(k); err != nil {
			return err
		}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, k := range keys {
		delete(e.records, string(k))
	}
	return nil
}

func (e *Engine) ScanRecords(prefix []byte, fn func(k, v []byte) error) error {
	if err := store.CheckRecordKey(prefix); err != nil {
		return err
	}
	e.mu.RLock()
	var keys []string
	for k := range e.records {
		if strings.HasPrefix(k, string(prefix)) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	vals := make([][]byte, len(keys))
	for i, k := range keys {
		vals[i] = clone(e.records[k])
	}
	e.mu.RUnlock()
	for i, k := range keys {
		if err := fn([]byte(k), vals[i]); err != nil {
			return err
		}
	}
	return nil
}

func (e *Engine) DeleteSet(set string) error {
	if err := store.CheckName(set); err != nil {
		return err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, ok := e.records[string(store.InstanceKey(set))]; ok {
		return store.ErrInstance
	}
	delete(e.members, set)
	delete(e.pointers, set)
	return nil
}

// view: read only, at the committed (here: durable) `state`.
type view struct {
	e   *Engine
	set string
	fb  []string
	at  []byte
}

func (v *view) At() []byte { return clone(v.at) }

func (v *view) Get(cid []byte) ([]byte, bool, error) {
	k := string(cid)
	v.e.mu.RLock()
	defer v.e.mu.RUnlock()
	if !v.e.holdsLocked(v.set, v.fb, k) {
		return nil, false, nil
	}
	return clone(v.e.blocks[k]), true, nil
}

func (v *view) Has(cid []byte) (bool, error) {
	v.e.mu.RLock()
	defer v.e.mu.RUnlock()
	return v.e.holdsLocked(v.set, v.fb, string(cid)), nil
}

func (v *view) Pointer(name string) ([]byte, bool, error) {
	if name == "state" {
		return v.At(), v.at != nil, nil
	}
	c, ok := v.e.pointer(v.set, name)
	return c, ok, nil
}

func (v *view) Put([]byte, []byte) error                { return store.ErrReadOnly }
func (v *view) Begin() error                            { return store.ErrReadOnly }
func (v *view) Rollback() error                         { return nil }
func (v *view) Commit() error                           { return store.ErrReadOnly }
func (v *view) SetPointer(string, []byte, []byte) error { return store.ErrReadOnly }

// batch: a writer's buffered writes.
type batch struct {
	blocks   map[string][]byte
	order    []string // pointer names in first-set order
	pointers map[string][]byte
	expected map[string][]byte
	bad      bool
}

type writer struct {
	e   *Engine
	set string
	fb  []string
	tx  *batch
}

func (w *writer) Get(cid []byte) ([]byte, bool, error) {
	k := string(cid)
	if w.tx != nil {
		if d, ok := w.tx.blocks[k]; ok {
			return clone(d), true, nil
		}
	}
	w.e.mu.RLock()
	defer w.e.mu.RUnlock()
	if !w.e.holdsLocked(w.set, w.fb, k) {
		return nil, false, nil
	}
	return clone(w.e.blocks[k]), true, nil
}

func (w *writer) Has(cid []byte) (bool, error) {
	if w.tx != nil {
		if _, ok := w.tx.blocks[string(cid)]; ok {
			return true, nil
		}
	}
	w.e.mu.RLock()
	defer w.e.mu.RUnlock()
	return w.e.holdsLocked(w.set, w.fb, string(cid)), nil
}

func (w *writer) Put(cid, data []byte) error {
	k := string(cid)
	if w.tx != nil {
		if _, ok := w.tx.blocks[k]; !ok {
			w.e.mu.RLock()
			stored, had := w.e.blocks[k]
			w.e.mu.RUnlock()
			if had {
				data = stored
			}
			w.tx.blocks[k] = clone(data)
		}
		return nil
	}
	w.e.mu.Lock()
	defer w.e.mu.Unlock()
	w.applyBlocksLocked(map[string][]byte{k: data})
	return nil
}

func (w *writer) applyBlocksLocked(blocks map[string][]byte) {
	if len(blocks) == 0 {
		return
	}
	m := w.e.members[w.set]
	if m == nil {
		m = map[string]struct{}{}
		w.e.members[w.set] = m
	}
	for k, d := range blocks {
		if _, ok := w.e.blocks[k]; !ok {
			w.e.blocks[k] = clone(d)
		}
		m[k] = struct{}{}
	}
}

func (w *writer) Pointer(name string) ([]byte, bool, error) {
	if w.tx != nil {
		if c, ok := w.tx.pointers[name]; ok {
			return clone(c), true, nil
		}
	}
	c, ok := w.e.pointer(w.set, name)
	return c, ok, nil
}

func (w *writer) Begin() error {
	w.tx = &batch{blocks: map[string][]byte{}, pointers: map[string][]byte{}, expected: map[string][]byte{}}
	return nil
}

func (w *writer) Rollback() error { w.tx = nil; return nil }

func (w *writer) SetPointer(name string, cid, expected []byte) error {
	if w.tx == nil {
		return store.ErrNoBatch
	}
	if len(expected) == 0 {
		expected = nil
	}
	if cur, ok := w.tx.pointers[name]; ok {
		if !bytes.Equal(cur, expected) {
			w.tx.bad = true
		}
	} else {
		w.tx.order = append(w.tx.order, name)
		w.tx.expected[name] = clone(expected)
	}
	w.tx.pointers[name] = clone(cid)
	return nil
}

func (w *writer) Commit() error {
	t := w.tx
	w.tx = nil
	if t == nil {
		return nil
	}
	w.e.mu.Lock()
	defer w.e.mu.Unlock()
	if t.bad {
		return store.ErrPointerMoved
	}
	for _, n := range t.order {
		cur, ok := w.e.pointers[w.set][n]
		exp := t.expected[n]
		if (exp == nil) == ok || (ok && !bytes.Equal(cur, exp)) {
			return store.ErrPointerMoved
		}
	}
	w.applyBlocksLocked(t.blocks)
	if len(t.order) > 0 {
		p := w.e.pointers[w.set]
		if p == nil {
			p = map[string][]byte{}
			w.e.pointers[w.set] = p
		}
		for _, n := range t.order {
			p[n] = clone(t.pointers[n])
		}
	}
	return nil
}

var (
	_ store.Engine = (*Engine)(nil)
	_ store.Store  = (*writer)(nil)
	_ store.View   = (*view)(nil)
)

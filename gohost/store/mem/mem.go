// Package mem is the in-memory store engine for tests: the same contract as store/pebble (the
// conformance suite in store/storetest runs on both). Blocks once, each set's members,
// pointers and index keys, the chain area's members and keys, host records; one lock. Nothing is
// lost, so every committed pointer is durable. A chain part's conditions are checked under the one
// lock, with the set's pointers. The save index (store.go's THE SAVE INDEX) is kept under the same
// lock: a save takes its number, and its entries and name keys are added, in the critical section
// that applies it; it is reported after the lock is let go, then its number leaves flight. Nothing
// here fails after the checks, so every number taken is reported. A replay (store.go) takes none.
package mem

import (
	"bytes"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/ipfs/go-cid"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/store"
)

// Engine is an in-memory database.
type Engine struct {
	mu       sync.RWMutex
	blocks   map[string][]byte
	members  map[string]map[string]struct{}
	pointers map[string]map[string][]byte
	keys     map[string]map[string][]byte
	records  map[string][]byte

	chainMembers map[string]struct{}
	chainKeys    map[string][]byte

	next    uint64                         // the number the next save takes
	flight  map[uint64]struct{}            // numbers taken and not yet decided
	report  func(store.Save)               // OnSave's
	saves   []store.Save                   // the entries, in number order (Record cid.Undef)
	holders map[string]map[string]struct{} // the name keys: name → sets
}

// New: an empty engine.
func New() *Engine {
	return &Engine{
		blocks:   map[string][]byte{},
		members:  map[string]map[string]struct{}{},
		pointers: map[string]map[string][]byte{},
		keys:     map[string]map[string][]byte{},
		records:  map[string][]byte{},

		chainMembers: map[string]struct{}{},
		chainKeys:    map[string][]byte{},

		next:    1,
		flight:  map[uint64]struct{}{},
		holders: map[string]map[string]struct{}{},
	}
}

func (e *Engine) Close() error { return nil }

func clone(b []byte) []byte {
	if b == nil {
		return nil
	}
	return append([]byte{}, b...)
}

// holdsLocked: with e.mu held.
func (e *Engine) holdsLocked(set string, k string) bool {
	_, ok := e.members[set][k]
	return ok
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
	return &writer{e: e, set: set}, nil
}

func (e *Engine) View(set string) (store.View, error) {
	if err := store.CheckName(set); err != nil {
		return nil, err
	}
	return &view{e: e, set: set}, nil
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
	delete(e.members, set)
	delete(e.pointers, set)
	delete(e.keys, set)
	return nil
}

// keyRange: the sorted keys of m in [lo, hi) (hi nil: no bound), at most limit (0: all).
func keyRange(m map[string][]byte, lo, hi []byte, limit int, reverse bool) []store.KV {
	var ks []string
	for k := range m {
		if k < string(lo) || (hi != nil && k >= string(hi)) {
			continue
		}
		ks = append(ks, k)
	}
	sort.Strings(ks)
	if reverse {
		for i, j := 0, len(ks)-1; i < j; i, j = i+1, j-1 {
			ks[i], ks[j] = ks[j], ks[i]
		}
	}
	if limit > 0 && len(ks) > limit {
		ks = ks[:limit]
	}
	out := make([]store.KV, 0, len(ks))
	for _, k := range ks {
		out = append(out, store.KV{Key: []byte(k), Value: clone(m[k])})
	}
	return out
}

// view: read only; its pointers and its keys copied at the first such read (the snapshot).
type view struct {
	e   *Engine
	set string

	mu       sync.Mutex
	taken    bool
	closed   bool
	pointers map[string][]byte
	keys     map[string][]byte
}

func (v *view) snapshot() (map[string][]byte, map[string][]byte, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.closed {
		return nil, nil, errClosed
	}
	if !v.taken {
		v.e.mu.RLock()
		v.pointers = map[string][]byte{}
		for n, c := range v.e.pointers[v.set] {
			v.pointers[n] = clone(c)
		}
		v.keys = map[string][]byte{}
		for k, x := range v.e.keys[v.set] {
			v.keys[k] = clone(x)
		}
		v.e.mu.RUnlock()
		v.taken = true
	}
	return v.pointers, v.keys, nil
}

var errClosed = errors.New("mem: the view is closed")

func (v *view) Close() error {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.closed, v.pointers, v.keys = true, nil, nil
	return nil
}

func (v *view) Key(k []byte) ([]byte, bool, error) {
	_, ks, err := v.snapshot()
	if err != nil {
		return nil, false, err
	}
	x, ok := ks[string(k)]
	return clone(x), ok, nil
}

func (v *view) Keys(lo, hi []byte, limit int, reverse bool) ([]store.KV, error) {
	_, ks, err := v.snapshot()
	if err != nil {
		return nil, err
	}
	return keyRange(ks, lo, hi, limit, reverse), nil
}

func (v *view) PutKey([]byte, []byte) error { return store.ErrReadOnly }
func (v *view) DeleteKey([]byte) error      { return store.ErrReadOnly }
func (v *view) ClearKeys() error            { return store.ErrReadOnly }
func (v *view) Replay() error               { return store.ErrReadOnly }

func (v *view) Get(cid []byte) ([]byte, bool, error) {
	k := string(cid)
	v.e.mu.RLock()
	defer v.e.mu.RUnlock()
	if !v.e.holdsLocked(v.set, k) {
		return nil, false, nil
	}
	return clone(v.e.blocks[k]), true, nil
}

func (v *view) Has(cid []byte) (bool, error) {
	v.e.mu.RLock()
	defer v.e.mu.RUnlock()
	return v.e.holdsLocked(v.set, string(cid)), nil
}

func (v *view) Pointer(name string) ([]byte, bool, error) {
	ps, _, err := v.snapshot()
	if err != nil {
		return nil, false, err
	}
	c, ok := ps[name]
	return clone(c), ok, nil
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
	keyOps   []keyOp // in order
	chain    store.ChainPart
	reads    []store.Range
	replay   bool // a replay (Replay): no save of it is counted
}

// keyOp: a put (del false), a delete, or a clear of the set's keys.
type keyOp struct {
	k, v       []byte
	del, clear bool
}

type writer struct {
	e   *Engine
	set string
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
	if !w.e.holdsLocked(w.set, k) {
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
	return w.e.holdsLocked(w.set, string(cid)), nil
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

func (w *writer) Key(k []byte) ([]byte, bool, error) {
	w.e.mu.RLock()
	defer w.e.mu.RUnlock()
	x, ok := w.e.keys[w.set][string(k)]
	return clone(x), ok, nil
}

func (w *writer) Keys(lo, hi []byte, limit int, reverse bool) ([]store.KV, error) {
	w.e.mu.RLock()
	defer w.e.mu.RUnlock()
	return keyRange(w.e.keys[w.set], lo, hi, limit, reverse), nil
}

func (w *writer) keyOp(op keyOp) error {
	if w.tx == nil {
		return store.ErrNoBatch
	}
	w.tx.keyOps = append(w.tx.keyOps, op)
	return nil
}

func (w *writer) PutKey(k, v []byte) error { return w.keyOp(keyOp{k: clone(k), v: clone(v)}) }
func (w *writer) DeleteKey(k []byte) error { return w.keyOp(keyOp{k: clone(k), del: true}) }
func (w *writer) ClearKeys() error         { return w.keyOp(keyOp{clear: true}) }

func (w *writer) Begin() error {
	w.tx = &batch{blocks: map[string][]byte{}, pointers: map[string][]byte{}, expected: map[string][]byte{}}
	return nil
}

func (w *writer) Rollback() error { w.tx = nil; return nil }

// Replay: store.Store.
func (w *writer) Replay() error {
	if w.tx == nil {
		return store.ErrNoBatch
	}
	w.tx.replay = true
	return nil
}

// Chain: store.Conditional.
func (w *writer) Chain(p store.ChainPart) error {
	if w.tx == nil {
		return store.ErrNoBatch
	}
	c := cloneChain(p)
	w.tx.chain.Conds = append(w.tx.chain.Conds, c.Conds...)
	w.tx.chain.Puts = append(w.tx.chain.Puts, c.Puts...)
	w.tx.chain.Dels = append(w.tx.chain.Dels, c.Dels...)
	w.tx.chain.Blocks = append(w.tx.chain.Blocks, c.Blocks...)
	return nil
}

// Hold: store.Conditional.
func (w *writer) Hold(rs ...store.Range) error {
	if w.tx == nil {
		return store.ErrNoBatch
	}
	for _, r := range rs {
		r.Lo = clone(r.Lo)
		if r.Hi != nil {
			r.Hi = clone(r.Hi)
		}
		w.tx.reads = append(w.tx.reads, r)
	}
	return nil
}

// checkReadsLocked: with e.mu held, every read relied on by a writer of set, read again from the
// committed keys: its own (Own), another set's or the chain area's. A read of another source not
// inside one fact: store.ErrNotOneFact (as the Pebble engine: no fact to hold it by).
func (e *Engine) checkReadsLocked(set string, rs []store.Range) error {
	for _, r := range rs {
		if !r.Own {
			if _, ok := store.FactOf(r); !ok {
				return fmt.Errorf("%w: %s from %q", store.ErrNotOneFact, r.Source, r.Lo)
			}
		}
	}
	for _, r := range rs {
		m := e.keys[r.Source]
		switch {
		case r.Own:
			m = e.keys[set]
		case r.Source == store.ChainSource:
			m = e.chainKeys
		}
		if store.Digest(keyRange(m, r.Lo, r.Hi, r.Limit, r.Reverse)) != r.Digest {
			if r.Own {
				return &store.Refused{Own: true, Key: clone(r.Lo)}
			}
			return &store.Refused{Source: r.Source, Key: clone(r.Lo)}
		}
	}
	return nil
}

func cloneChain(p store.ChainPart) store.ChainPart {
	var out store.ChainPart
	for _, c := range p.Conds {
		out.Conds = append(out.Conds, store.Cond{Key: clone(c.Key), Want: clone(c.Want), Absent: c.Absent})
	}
	for _, kv := range p.Puts {
		out.Puts = append(out.Puts, store.KV{Key: clone(kv.Key), Value: append([]byte{}, kv.Value...)})
	}
	for _, k := range p.Dels {
		out.Dels = append(out.Dels, clone(k))
	}
	for _, kv := range p.Blocks {
		out.Blocks = append(out.Blocks, store.KV{Key: clone(kv.Key), Value: append([]byte{}, kv.Value...)})
	}
	return out
}

// checkChainLocked: with e.mu held, every condition against the chain keys.
func (e *Engine) checkChainLocked(p store.ChainPart) error {
	for _, c := range p.Conds {
		cur, ok := e.chainKeys[string(c.Key)]
		if !c.Holds(cur, ok) {
			return &store.Refused{Key: clone(c.Key)}
		}
	}
	return nil
}

// applyChainLocked: with e.mu held, the part's blocks and keys.
func (e *Engine) applyChainLocked(p store.ChainPart) {
	for _, kv := range p.Blocks {
		k := string(kv.Key)
		if _, ok := e.blocks[k]; !ok {
			e.blocks[k] = clone(kv.Value)
		}
		e.chainMembers[k] = struct{}{}
	}
	for _, kv := range p.Puts {
		e.chainKeys[string(kv.Key)] = append([]byte{}, kv.Value...)
	}
	for _, k := range p.Dels {
		delete(e.chainKeys, string(k))
	}
}

// ChainCommit: store.Engine.
func (e *Engine) ChainCommit(p store.ChainPart) error {
	p = cloneChain(p)
	e.mu.Lock()
	if err := e.checkChainLocked(p); err != nil {
		e.mu.Unlock()
		return err
	}
	s := e.saveLocked(factsOf("", nil, p.Puts))
	e.applyChainLocked(p)
	e.mu.Unlock()
	e.told(s)
	return nil
}

// ChainView: store.Engine.
func (e *Engine) ChainView() (store.View, error) { return &chainView{e: e}, nil }

// chainView: the chain area; its keys copied at its first read (the snapshot), its block gate read
// under the lock (blocks and memberships are never removed).
type chainView struct {
	e *Engine

	mu     sync.Mutex
	taken  bool
	closed bool
	keys   map[string][]byte
	member map[string]struct{}
}

func (v *chainView) snapshot() (map[string][]byte, map[string]struct{}, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.closed {
		return nil, nil, errClosed
	}
	if !v.taken {
		v.e.mu.RLock()
		v.keys = make(map[string][]byte, len(v.e.chainKeys))
		for k, x := range v.e.chainKeys {
			v.keys[k] = x // values are replaced, never changed in place
		}
		v.member = make(map[string]struct{}, len(v.e.chainMembers))
		for k := range v.e.chainMembers {
			v.member[k] = struct{}{}
		}
		v.e.mu.RUnlock()
		v.taken = true
	}
	return v.keys, v.member, nil
}

func (v *chainView) Close() error {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.closed, v.keys, v.member = true, nil, nil
	return nil
}

func (v *chainView) Has(cid []byte) (bool, error) {
	_, m, err := v.snapshot()
	if err != nil {
		return false, err
	}
	_, ok := m[string(cid)]
	return ok, nil
}

func (v *chainView) Get(cid []byte) ([]byte, bool, error) {
	_, m, err := v.snapshot()
	if err != nil {
		return nil, false, err
	}
	if _, ok := m[string(cid)]; !ok {
		return nil, false, nil
	}
	v.e.mu.RLock()
	defer v.e.mu.RUnlock()
	return clone(v.e.blocks[string(cid)]), true, nil
}

func (v *chainView) Key(k []byte) ([]byte, bool, error) {
	ks, _, err := v.snapshot()
	if err != nil {
		return nil, false, err
	}
	x, ok := ks[string(k)]
	return clone(x), ok, nil
}

func (v *chainView) Keys(lo, hi []byte, limit int, reverse bool) ([]store.KV, error) {
	ks, _, err := v.snapshot()
	if err != nil {
		return nil, err
	}
	return keyRange(ks, lo, hi, limit, reverse), nil
}

func (v *chainView) Pointer(string) ([]byte, bool, error)    { return nil, false, nil }
func (v *chainView) Put([]byte, []byte) error                { return store.ErrReadOnly }
func (v *chainView) Begin() error                            { return store.ErrReadOnly }
func (v *chainView) Rollback() error                         { return nil }
func (v *chainView) Commit() error                           { return store.ErrReadOnly }
func (v *chainView) SetPointer(string, []byte, []byte) error { return store.ErrReadOnly }
func (v *chainView) PutKey([]byte, []byte) error             { return store.ErrReadOnly }
func (v *chainView) DeleteKey([]byte) error                  { return store.ErrReadOnly }
func (v *chainView) ClearKeys() error                        { return store.ErrReadOnly }
func (v *chainView) Replay() error                           { return store.ErrReadOnly }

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
	s, err := w.commitLocked(t)
	w.e.mu.Unlock()
	if err != nil {
		return err
	}
	w.e.told(s)
	return nil
}

// commitLocked: with e.mu held, t checked and applied; its save (nil: it put no fact).
func (w *writer) commitLocked(t *batch) (*saved, error) {
	if t.bad {
		return nil, store.ErrPointerMoved
	}
	for _, n := range t.order {
		cur, ok := w.e.pointers[w.set][n]
		exp := t.expected[n]
		if (exp == nil) == ok || (ok && !bytes.Equal(cur, exp)) {
			return nil, store.ErrPointerMoved
		}
	}
	if err := w.e.checkReadsLocked(w.set, t.reads); err != nil {
		return nil, err
	}
	if err := w.e.checkChainLocked(t.chain); err != nil {
		return nil, err
	}
	var s *saved
	if !t.replay { // a replay: no save of it counted
		s = w.e.saveLocked(factsOf(w.set, t.keyOps, t.chain.Puts))
	}
	w.e.applyChainLocked(t.chain)
	w.applyBlocksLocked(t.blocks)
	if len(t.keyOps) > 0 {
		ks := w.e.keys[w.set]
		if ks == nil {
			ks = map[string][]byte{}
			w.e.keys[w.set] = ks
		}
		for _, op := range t.keyOps {
			switch {
			case op.clear:
				ks = map[string][]byte{}
				w.e.keys[w.set] = ks
			case op.del:
				delete(ks, string(op.k))
			default:
				ks[string(op.k)] = op.v
			}
		}
	}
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
	return s, nil
}

// saved: a save taken under e.mu, to report once the lock is let go.
type saved struct {
	save   store.Save // Record set
	report func(store.Save)
}

// fact: a save's fact and its key's value (the record's link, for the report).
type fact struct {
	store.Fact
	value []byte
}

// factsOf: a save's facts in put order: the set's fact keys its key operations leave put (a put
// keeps the place of its first put, the last value wins; a delete or a clear drops what was put
// before it), then the chain part's puts that are fact keys (an owed note is none).
func factsOf(set string, ops []keyOp, chain []store.KV) []fact {
	var puts []store.KV
	at := map[string]int{}
	for _, op := range ops {
		switch {
		case op.clear:
			puts, at = nil, map[string]int{}
		case op.del:
			if i, ok := at[string(op.k)]; ok {
				puts[i].Key = nil
				delete(at, string(op.k))
			}
		default:
			if _, ok := store.FactName(op.k); !ok {
				continue
			}
			if i, ok := at[string(op.k)]; ok {
				puts[i].Value = op.v
				continue
			}
			at[string(op.k)] = len(puts)
			puts = append(puts, store.KV{Key: op.k, Value: op.v})
		}
	}
	var out []fact
	add := func(isChain bool, source string, kv store.KV) {
		name, ok := store.FactName(kv.Key)
		if !ok {
			return
		}
		out = append(out, fact{store.Fact{Chain: isChain, Source: source, Name: name, Version: clone(kv.Key[1+len(name)+1:])}, kv.Value})
	}
	for _, kv := range puts {
		if kv.Key != nil {
			add(false, set, kv)
		}
	}
	for _, kv := range chain {
		add(true, store.ChainSource, kv)
	}
	return out
}

// saveLocked: with e.mu held and every check passed, a save of facts: its number taken (in flight),
// its entries and name keys added. nil: no fact, no save.
func (e *Engine) saveLocked(facts []fact) *saved {
	if len(facts) == 0 {
		return nil
	}
	n := e.next
	e.next++
	e.flight[n] = struct{}{}
	entry := store.Save{Number: n, Facts: make([]store.Fact, len(facts))}
	s := &saved{save: store.Save{Number: n, Facts: make([]store.Fact, len(facts))}, report: e.report}
	for i, f := range facts {
		entry.Facts[i] = f.Fact
		s.save.Facts[i] = f.Fact
		s.save.Facts[i].Version = clone(f.Version)
		s.save.Facts[i].Record = recordOf(f.value)
		if !f.Chain && strings.HasPrefix(f.Name, store.SrvPrefix) {
			m := e.holders[f.Name]
			if m == nil {
				m = map[string]struct{}{}
				e.holders[f.Name] = m
			}
			m[f.Source] = struct{}{}
		}
	}
	e.saves = append(e.saves, entry)
	return s
}

// recordOf: a fact key's value as the record's CID (a dag-cbor link), or cid.Undef.
func recordOf(v []byte) cid.Cid {
	if x, err := dagcbor.Decode(v); err == nil {
		if c, ok := x.(cid.Cid); ok {
			return c
		}
	}
	return cid.Undef
}

// told: s reported (if a report function was set), then its number out of flight.
func (e *Engine) told(s *saved) {
	if s == nil {
		return
	}
	if s.report != nil {
		s.report(s.save)
	}
	e.mu.Lock()
	delete(e.flight, s.save.Number)
	e.mu.Unlock()
}

// OnSave: store.Engine.
func (e *Engine) OnSave(fn func(store.Save)) {
	e.mu.Lock()
	e.report = fn
	e.mu.Unlock()
}

// Low: store.Engine.
func (e *Engine) Low() uint64 {
	e.mu.RLock()
	defer e.mu.RUnlock()
	low := e.next
	for n := range e.flight {
		if n < low {
			low = n
		}
	}
	return low
}

// Saves: store.Engine.
func (e *Engine) Saves(from uint64, fn func(store.Save) error) error {
	e.mu.RLock()
	i := sort.Search(len(e.saves), func(i int) bool { return e.saves[i].Number >= from })
	out := make([]store.Save, 0, len(e.saves)-i)
	for _, s := range e.saves[i:] {
		c := store.Save{Number: s.Number, Facts: make([]store.Fact, len(s.Facts))}
		for j, f := range s.Facts {
			c.Facts[j] = f
			c.Facts[j].Version = clone(f.Version)
		}
		out = append(out, c)
	}
	e.mu.RUnlock()
	for _, s := range out {
		if err := fn(s); err != nil {
			return err
		}
	}
	return nil
}

// Holders: store.Engine.
func (e *Engine) Holders(name string) ([]string, error) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	var out []string
	for set := range e.holders[name] {
		out = append(out, set)
	}
	sort.Strings(out)
	return out, nil
}

var (
	_ store.Engine      = (*Engine)(nil)
	_ store.Store       = (*writer)(nil)
	_ store.View        = (*view)(nil)
	_ store.View        = (*chainView)(nil)
	_ store.Conditional = (*writer)(nil)
)

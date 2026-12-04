// Package pebble is the store engine over one Pebble database per install
// (github.com/cockroachdb/pebble/v2, approved by David 2026-12-01 as the one store). One process
// opens it: Pebble's Open takes an fcntl lock on the directory's LOCK file (pebble open.go
// LockDirectory; vfs/file_lock_unix.go), refused to any other process and to a second open in
// this one.
//
// Keys (step1-plan.md A2):
//
//	b ‖ cid                  → the block's bytes (once per database; never overwritten or deleted)
//	m ‖ set ‖ 0x00 ‖ cid     → empty: the set holds the block
//	p ‖ set ‖ 0x00 ‖ name    → the pointer's CID
//	x ‖ set ‖ 0x00 ‖ key     → the set's index key's value (plan-facts-index R-d)
//	any other first byte     → a host record (store.CheckRecordKey), e.g. i ‖ handle
//
// What is synced, and what Pebble guarantees (v2.1.7):
//   - A Put outside a batch is its own Pebble batch committed with pebble.NoSync. Such a write sits
//     in Pebble's in-process WAL buffer, not yet in the OS: "If false, and the process or machine
//     crashes, then a recent write may be lost. This is due to the recently written data being
//     buffered inside the process running Pebble" (options.go, WriteOptions.Sync). So a process kill
//     as well as a power loss can lose the latest unsynced writes.
//   - A batch that moves a pointer is committed with pebble.Sync: it returns once the WAL is synced
//     through its record, and the WAL writer flushes in order, so "any record written to the
//     LogWriter to this point will be flushed to the OS and synced to disk" (record/log_writer.go,
//     SyncRecordGeneralized).
//   - Batches are written to the one WAL in sequence-number order ("Batches need to be written to
//     the WAL in sequence number order", commit.go); a batch is one checksummed WAL record, all or
//     nothing; on open the newest WAL's torn tail is dropped (open.go replayWAL) and memtables flush
//     oldest first. So what survives a crash is always every write up to some point: a prefix.
//
// Hence a pointer is never durable without every block written before it — the blocks its state
// reaches. And because Pebble shows a commit to readers before its fsync ("waiting for the WAL sync
// after ratcheting the visible sequence number allows another goroutine to read committed data
// before the WAL has synced", commit.go), views are opened at the DURABLE pointer: the value the
// engine records per set only after the Sync of the batch that moved it has returned. A view's
// other pointers and its keys are read from a Pebble snapshot taken while holding the set's commit
// lock (which every batch that moves a pointer or changes a key holds through its Sync), so a view
// never sees a write of its set whose Sync has not returned.
//
// Open: Pebble reads the MANIFEST and replays only the WALs not yet flushed (at most
// MemTableStopWritesThreshold memtables of MemTableSize: about 8 MB here); no compaction is waited
// for. Open then flushes the memtable (db.Flush: synced sstables, synced MANIFEST), so every value
// visible after open is on disk and may be taken as durable. Nothing is scanned per set.
package pebble

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"sync"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/bloom"
	"github.com/cockroachdb/pebble/v2/vfs"

	"github.com/shruggr/skein/gohost/store"
)

// The bounds on what an open replays (see the package comment).
const (
	memTableSize       = 4 << 20
	memTableStopWrites = 2
)

// BloomBitsPerKey: the bloom filter on every level's tables (Options.Levels[0].FilterPolicy,
// inherited by L1+; "One such implementation is bloom.FilterPolicy(10)", options.go
// LevelOptions.FilterPolicy). It covers every key; it is for the point reads that usually miss: a
// Put asking whether b‖cid is stored, a gate falling back from a set's own member row.
const BloomBitsPerKey = 10

// Options: the install's node handle (the view gate reads it), a filesystem (nil: the disk;
// tests pass Pebble's crashable in-memory FS or its errorfs wrapper), and the size of Pebble's block
// cache in bytes (0: Pebble's default, 8 MB, options.go CacheSize). The cache is filled as blocks are
// read, so it takes at most CacheSize and only what reads filled (research F §4.4, §6: 8 MB held
// almost nothing of a node's working set; 256 MB held it at ~15 MB).
type Options struct {
	Node      string
	FS        vfs.FS
	CacheSize int64
}

// Engine is one Pebble database.
type Engine struct {
	db   *pebble.DB
	node string

	mu   sync.Mutex
	sets map[string]*setState
}

// setState: one set's lock (the compare and the move of its pointers) and its durable pointers.
type setState struct {
	commit sync.Mutex // held through compare, Sync commit and the durable update
	dmu    sync.Mutex
	// durable: name → value as last synced; an absent name has not been loaded yet (a loaded absent
	// pointer is a present entry with ok false).
	durable map[string]durable
}

type durable struct {
	cid []byte
	ok  bool
}

type quiet struct{}

func (quiet) Infof(string, ...any)      {}
func (quiet) Errorf(f string, a ...any) { fmt.Fprintf(os.Stderr, "pebble: "+f+"\n", a...) }
func (quiet) Fatalf(f string, a ...any) { panic(fmt.Sprintf("pebble: "+f, a...)) }

// Open opens (and makes) the database in dir.
func Open(dir string, o Options) (*Engine, error) {
	if err := store.CheckName(o.Node); err != nil {
		return nil, fmt.Errorf("pebble %s: the node handle: %w", dir, err)
	}
	po := &pebble.Options{
		FormatMajorVersion:          pebble.FormatNewest,
		MemTableSize:                memTableSize,
		MemTableStopWritesThreshold: memTableStopWrites,
		Logger:                      quiet{},
		FS:                          o.FS,
		CacheSize:                   o.CacheSize,
	}
	po.Levels[0].FilterPolicy = bloom.FilterPolicy(BloomBitsPerKey)
	db, err := pebble.Open(dir, po)
	if err != nil {
		return nil, fmt.Errorf("pebble %s: %w", dir, err)
	}
	if err := db.Flush(); err != nil {
		db.Close()
		return nil, fmt.Errorf("pebble %s: flush at open: %w", dir, err)
	}
	return &Engine{db: db, node: o.Node, sets: map[string]*setState{}}, nil
}

func (e *Engine) Close() error { return e.db.Close() }

func key(tag byte, parts ...[]byte) []byte {
	n := 1
	for _, p := range parts {
		n += len(p)
	}
	k := make([]byte, 0, n)
	k = append(k, tag)
	for _, p := range parts {
		k = append(k, p...)
	}
	return k
}

var sep = []byte{0}

func memberKey(set string, cid []byte) []byte { return key('m', []byte(set), sep, cid) }
func blockKey(cid []byte) []byte              { return key('b', cid) }
func pointerKey(set, name string) []byte      { return key('p', []byte(set), sep, []byte(name)) }
func indexKey(set string, k []byte) []byte    { return key('x', []byte(set), sep, k) }

// succ: the least key after every key with prefix p.
func succ(p []byte) []byte {
	b := append([]byte(nil), p...)
	for i := len(b) - 1; i >= 0; i-- {
		if b[i] != 0xff {
			b[i]++
			return b[:i+1]
		}
	}
	return nil
}

// getter: the DB, or a writer's open batch (which reads through to the DB).
type getter interface {
	Get([]byte) ([]byte, interface{ Close() error }, error)
}

type dbGetter struct{ db *pebble.DB }

func (g dbGetter) Get(k []byte) ([]byte, interface{ Close() error }, error) {
	v, c, err := g.db.Get(k)
	return v, c, err
}

type snapGetter struct{ s *pebble.Snapshot }

func (g snapGetter) Get(k []byte) ([]byte, interface{ Close() error }, error) {
	v, c, err := g.s.Get(k)
	return v, c, err
}

type batchGetter struct{ b *pebble.Batch }

func (g batchGetter) Get(k []byte) ([]byte, interface{ Close() error }, error) {
	v, c, err := g.b.Get(k)
	return v, c, err
}

func get(r getter, k []byte) ([]byte, bool, error) {
	v, c, err := r.Get(k)
	if errors.Is(err, pebble.ErrNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	out := append([]byte{}, v...)
	c.Close()
	return out, true, nil
}

func has(g getter, k []byte) (bool, error) {
	v, c, err := g.Get(k)
	if errors.Is(err, pebble.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	_ = v
	c.Close()
	return true, nil
}

// iterReader: the DB or a snapshot (never a writer's batch: a key read is of the committed keys).
type iterReader interface {
	NewIter(o *pebble.IterOptions) (*pebble.Iterator, error)
}

// keys: set's index keys in [lo, hi) (hi nil: to the set's end), at most limit (0: all).
func keys(r iterReader, set string, lo, hi []byte, limit int, reverse bool) ([]store.KV, error) {
	p := key('x', []byte(set), sep)
	lower := append(append([]byte(nil), p...), lo...)
	upper := succ(p)
	if hi != nil {
		upper = append(append([]byte(nil), p...), hi...)
	}
	if bytes.Compare(lower, upper) >= 0 {
		return nil, nil
	}
	it, err := r.NewIter(&pebble.IterOptions{LowerBound: lower, UpperBound: upper})
	if err != nil {
		return nil, err
	}
	defer it.Close()
	var out []store.KV
	ok := it.First()
	if reverse {
		ok = it.Last()
	}
	for ; ok; ok = func() bool {
		if reverse {
			return it.Prev()
		}
		return it.Next()
	}() {
		out = append(out, store.KV{Key: append([]byte(nil), it.Key()[len(p):]...), Value: append([]byte{}, it.Value()...)})
		if limit > 0 && len(out) == limit {
			break
		}
	}
	return out, it.Error()
}

// fallbacks: the sets a store id reads after its own (store.go's table).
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

func (e *Engine) state(set string) *setState {
	e.mu.Lock()
	defer e.mu.Unlock()
	s := e.sets[set]
	if s == nil {
		s = &setState{durable: map[string]durable{}}
		e.sets[set] = s
	}
	return s
}

// loadLocked: the durable value of set's pointer name, read from the database at first use. Called
// with s.dmu held. Every move goes through Commit, which loads before it writes and records after
// its Sync, and Open flushed what it replayed: so a value read here is on disk.
func (e *Engine) loadLocked(s *setState, set, name string) (durable, error) {
	if d, ok := s.durable[name]; ok {
		return d, nil
	}
	v, ok, err := get(dbGetter{e.db}, pointerKey(set, name))
	if err != nil {
		return durable{}, err
	}
	d := durable{cid: v, ok: ok}
	s.durable[name] = d
	return d, nil
}

func (e *Engine) durablePointer(set, name string) ([]byte, bool, error) {
	s := e.state(set)
	s.dmu.Lock()
	defer s.dmu.Unlock()
	d, err := e.loadLocked(s, set, name)
	if err != nil {
		return nil, false, err
	}
	if !d.ok {
		return nil, false, nil
	}
	return append([]byte(nil), d.cid...), true, nil
}

// Writer: a writer of set.
func (e *Engine) Writer(set string) (store.Store, error) {
	if err := store.CheckName(set); err != nil {
		return nil, err
	}
	return &writer{reader: reader{e: e, set: set, fb: e.fallbacks(set, false)}}, nil
}

// View: a view of set at its durable `state`.
func (e *Engine) View(set string) (store.View, error) {
	if err := store.CheckName(set); err != nil {
		return nil, err
	}
	at, _, err := e.durablePointer(set, "state")
	if err != nil {
		return nil, err
	}
	return &view{reader: reader{e: e, set: set, fb: e.fallbacks(set, true)}, at: at}, nil
}

// reader: the gated block reads of one store id.
type reader struct {
	e   *Engine
	set string
	fb  []string
}

func (r *reader) holds(g getter, cid []byte) (bool, error) {
	ok, err := has(g, memberKey(r.set, cid))
	if ok || err != nil {
		return ok, err
	}
	for _, f := range r.fb {
		ok, err := has(g, memberKey(f, cid))
		if ok || err != nil {
			return ok, err
		}
	}
	return false, nil
}

func (r *reader) get(g getter, cid []byte) ([]byte, bool, error) {
	ok, err := r.holds(g, cid)
	if !ok || err != nil {
		return nil, false, err
	}
	v, ok, err := get(g, blockKey(cid))
	if err == nil && !ok {
		return nil, false, fmt.Errorf("pebble: set %q holds %x but no block is stored", r.set, cid)
	}
	return v, ok, err
}

// view: a read-only store id at a durable `state`; its other pointers and its keys from one snapshot
// taken at the first such read, under the set's commit lock.
type view struct {
	reader
	at []byte

	mu     sync.Mutex
	snap   *pebble.Snapshot
	closed bool
}

func (v *view) At() []byte { return append([]byte(nil), v.at...) }

var errClosed = errors.New("pebble: the view is closed")

func (v *view) snapshot() (*pebble.Snapshot, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.closed {
		return nil, errClosed
	}
	if v.snap == nil {
		s := v.e.state(v.set)
		s.commit.Lock()
		v.snap = v.e.db.NewSnapshot()
		s.commit.Unlock()
	}
	return v.snap, nil
}

// Close releases the snapshot, if one was taken.
func (v *view) Close() error {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.closed = true
	if v.snap == nil {
		return nil
	}
	err := v.snap.Close()
	v.snap = nil
	return err
}

func (v *view) Key(k []byte) ([]byte, bool, error) {
	sn, err := v.snapshot()
	if err != nil {
		return nil, false, err
	}
	return get(snapGetter{sn}, indexKey(v.set, k))
}

func (v *view) Keys(lo, hi []byte, limit int, reverse bool) ([]store.KV, error) {
	sn, err := v.snapshot()
	if err != nil {
		return nil, err
	}
	return keys(sn, v.set, lo, hi, limit, reverse)
}

func (v *view) PutKey([]byte, []byte) error { return store.ErrReadOnly }
func (v *view) DeleteKey([]byte) error      { return store.ErrReadOnly }
func (v *view) ClearKeys() error            { return store.ErrReadOnly }

func (v *view) Get(cid []byte) ([]byte, bool, error) { return v.get(dbGetter{v.e.db}, cid) }
func (v *view) Has(cid []byte) (bool, error)         { return v.holds(dbGetter{v.e.db}, cid) }
func (v *view) Put([]byte, []byte) error             { return store.ErrReadOnly }
func (v *view) Begin() error                         { return store.ErrReadOnly }
func (v *view) Rollback() error                      { return nil }
func (v *view) Commit() error                        { return store.ErrReadOnly }

func (v *view) SetPointer(string, []byte, []byte) error { return store.ErrReadOnly }

// Pointer: `state` is the value the view was opened at; any other name as the snapshot holds it.
func (v *view) Pointer(name string) ([]byte, bool, error) {
	if name == "state" {
		if v.at == nil {
			return nil, false, nil
		}
		return v.At(), true, nil
	}
	sn, err := v.snapshot()
	if err != nil {
		return nil, false, err
	}
	return get(snapGetter{sn}, pointerKey(v.set, name))
}

// move: one pointer move of a batch.
type move struct {
	cid, expected []byte
}

// writer: a store id that writes its set. One goroutine at a time.
type writer struct {
	reader
	tx    *pebble.Batch
	moves map[string]*move
	order []string
	bad   bool // a second SetPointer of a name did not expect the batch's own value
	keyed bool // the batch changes index keys
}

func (w *writer) g() getter {
	if w.tx != nil {
		return batchGetter{w.tx}
	}
	return dbGetter{w.e.db}
}

func (w *writer) Get(cid []byte) ([]byte, bool, error) { return w.get(w.g(), cid) }
func (w *writer) Has(cid []byte) (bool, error)         { return w.holds(w.g(), cid) }

// put: the block (if not stored yet: its bytes never change) and the set's membership, into b.
func (w *writer) put(b *pebble.Batch, g getter, cid, data []byte) error {
	stored, err := has(g, blockKey(cid))
	if err != nil {
		return err
	}
	if !stored {
		if err := b.Set(blockKey(cid), data, nil); err != nil {
			return err
		}
	}
	return b.Set(memberKey(w.set, cid), nil, nil)
}

func (w *writer) Put(cid, data []byte) error {
	if w.tx != nil {
		return w.put(w.tx, batchGetter{w.tx}, cid, data)
	}
	b := w.e.db.NewBatch()
	defer b.Close()
	if err := w.put(b, dbGetter{w.e.db}, cid, data); err != nil {
		return err
	}
	return b.Commit(pebble.NoSync)
}

func (w *writer) Pointer(name string) ([]byte, bool, error) {
	return get(w.g(), pointerKey(w.set, name))
}

// Key: the committed value (never the open batch).
func (w *writer) Key(k []byte) ([]byte, bool, error) {
	return get(dbGetter{w.e.db}, indexKey(w.set, k))
}

// Keys: the committed keys (never the open batch).
func (w *writer) Keys(lo, hi []byte, limit int, reverse bool) ([]store.KV, error) {
	return keys(w.e.db, w.set, lo, hi, limit, reverse)
}

func (w *writer) PutKey(k, v []byte) error {
	if w.tx == nil {
		return store.ErrNoBatch
	}
	w.keyed = true
	return w.tx.Set(indexKey(w.set, k), v, nil)
}

func (w *writer) DeleteKey(k []byte) error {
	if w.tx == nil {
		return store.ErrNoBatch
	}
	w.keyed = true
	return w.tx.Delete(indexKey(w.set, k), nil)
}

func (w *writer) ClearKeys() error {
	if w.tx == nil {
		return store.ErrNoBatch
	}
	w.keyed = true
	p := key('x', []byte(w.set), sep)
	return w.tx.DeleteRange(p, succ(p), nil)
}

func (w *writer) Begin() error {
	w.Rollback()
	w.tx = w.e.db.NewIndexedBatch()
	return nil
}

func (w *writer) Rollback() error {
	if w.tx != nil {
		w.tx.Close()
	}
	w.tx, w.moves, w.order, w.bad, w.keyed = nil, nil, nil, false, false
	return nil
}

func (w *writer) SetPointer(name string, cid, expected []byte) error {
	if w.tx == nil {
		return store.ErrNoBatch
	}
	if len(expected) == 0 {
		expected = nil
	}
	if w.moves == nil {
		w.moves = map[string]*move{}
	}
	if m := w.moves[name]; m != nil {
		if !bytes.Equal(m.cid, expected) {
			w.bad = true
		}
		m.cid = append([]byte(nil), cid...)
	} else {
		w.moves[name] = &move{cid: append([]byte(nil), cid...), expected: append([]byte(nil), expected...)}
		if expected == nil {
			w.moves[name].expected = nil
		}
		w.order = append(w.order, name)
	}
	return w.tx.Set(pointerKey(w.set, name), cid, nil)
}

func (w *writer) Commit() error {
	t, moves, order, bad, keyed := w.tx, w.moves, w.order, w.bad, w.keyed
	w.tx, w.moves, w.order, w.bad, w.keyed = nil, nil, nil, false, false
	if t == nil {
		return nil
	}
	defer t.Close()
	if t.Empty() {
		return nil
	}
	if len(order) == 0 && !keyed {
		return t.Commit(pebble.NoSync)
	}
	s := w.e.state(w.set)
	s.commit.Lock()
	defer s.commit.Unlock()
	// Load the durable values first: a view loading after this point finds them loaded and never
	// reads the value this batch is about to make visible before its Sync.
	s.dmu.Lock()
	for _, n := range order {
		if _, err := w.e.loadLocked(s, w.set, n); err != nil {
			s.dmu.Unlock()
			return err
		}
	}
	s.dmu.Unlock()
	if bad {
		return store.ErrPointerMoved
	}
	for _, n := range order {
		cur, ok, err := get(dbGetter{w.e.db}, pointerKey(w.set, n))
		if err != nil {
			return err
		}
		exp := moves[n].expected
		if (exp == nil) == ok || (ok && !bytes.Equal(cur, exp)) {
			return store.ErrPointerMoved
		}
	}
	if err := t.Commit(pebble.Sync); err != nil {
		return err
	}
	s.dmu.Lock()
	for _, n := range order {
		s.durable[n] = durable{cid: moves[n].cid, ok: true}
	}
	s.dmu.Unlock()
	return nil
}

// Record: a host record's committed value.
func (e *Engine) Record(k []byte) ([]byte, bool, error) {
	if err := store.CheckRecordKey(k); err != nil {
		return nil, false, err
	}
	return get(dbGetter{e.db}, k)
}

// PutRecords: one synced write.
func (e *Engine) PutRecords(recs ...store.KV) error {
	for _, r := range recs {
		if err := store.CheckRecordKey(r.Key); err != nil {
			return err
		}
	}
	if len(recs) == 0 {
		return nil
	}
	b := e.db.NewBatch()
	defer b.Close()
	for _, r := range recs {
		if err := b.Set(r.Key, r.Value, nil); err != nil {
			return err
		}
	}
	return b.Commit(pebble.Sync)
}

// DeleteRecords: one synced write removing the records.
func (e *Engine) DeleteRecords(keys ...[]byte) error {
	for _, k := range keys {
		if err := store.CheckRecordKey(k); err != nil {
			return err
		}
	}
	if len(keys) == 0 {
		return nil
	}
	b := e.db.NewBatch()
	defer b.Close()
	for _, k := range keys {
		if err := b.Delete(k, nil); err != nil {
			return err
		}
	}
	return b.Commit(pebble.Sync)
}

// ScanRecords: every host record with the prefix, in key order.
func (e *Engine) ScanRecords(prefix []byte, fn func(k, v []byte) error) error {
	if err := store.CheckRecordKey(prefix); err != nil {
		return err
	}
	it, err := e.db.NewIter(&pebble.IterOptions{LowerBound: prefix, UpperBound: succ(prefix)})
	if err != nil {
		return err
	}
	defer it.Close()
	for ok := it.First(); ok; ok = it.Next() {
		if err := fn(append([]byte(nil), it.Key()...), append([]byte(nil), it.Value()...)); err != nil {
			return err
		}
	}
	return it.Error()
}

// DeleteSet: the set's member, pointer and key rows, in one synced write (block bytes stay); refused
// for a set with a host record (an instance).
func (e *Engine) DeleteSet(set string) error {
	if err := store.CheckName(set); err != nil {
		return err
	}
	s := e.state(set)
	s.commit.Lock()
	defer s.commit.Unlock()
	if ok, err := has(dbGetter{e.db}, store.InstanceKey(set)); err != nil {
		return err
	} else if ok {
		return store.ErrInstance
	}
	b := e.db.NewBatch()
	defer b.Close()
	for _, tag := range []byte{'m', 'p', 'x'} {
		p := key(tag, []byte(set), sep)
		if err := b.DeleteRange(p, succ(p), nil); err != nil {
			return err
		}
	}
	if err := b.Commit(pebble.Sync); err != nil {
		return err
	}
	s.dmu.Lock()
	s.durable = map[string]durable{}
	s.dmu.Unlock()
	return nil
}

var (
	_ store.Engine = (*Engine)(nil)
	_ store.Store  = (*writer)(nil)
	_ store.View   = (*view)(nil)
)

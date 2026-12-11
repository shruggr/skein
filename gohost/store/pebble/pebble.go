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
//	c ‖ m ‖ cid              → empty: the chain area holds the block (plan-chain-slice-go.md A2)
//	c ‖ x ‖ key              → the chain area's key's value
//	n ‖ be64(number) ‖ be32(k) → entry k of save number (store.go's THE SAVE INDEX): dag-cbor
//	                           {a: "x" (a set's fact) | "c" (a chain fact), s: source, f: name, v: version},
//	                           s, f and v byte strings
//	w ‖ name ‖ 0x00 ‖ set    → empty: set put a fact named name (a store.SrvPrefix name)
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
// Hence a pointer is never durable without every block written before it — the blocks its log
// reaches. A failed WAL write or sync is sticky: every later sync gets the error and nothing more is
// written (record/log_writer.go), so no write lands on top of a write that was lost.
//
// Reads read the database as it is: a view (a set's, or the chain area's) takes a Pebble snapshot at
// its first read with no lock. Pebble shows a commit to readers before its fsync ("waiting for the
// WAL sync after ratcheting the visible sequence number allows another goroutine to read committed
// data before the WAL has synced", commit.go); a view may see such a write (plan-chain-instance.md
// 7.1: "We read the database, not the disk").
//
// HOLDS (plan-chain-instance.md section 8; store.go's FACTS). A batch that moves a pointer, changes a
// key, carries a chain part or relies on a read takes, in this order: (1) its own set's commit lock
// (only that set's writers and DeleteSet take it: the pointer compare-and-move and the own reads'
// compare with no other writer of the set between); (2) one RWMutex per fact it touches, sorted by
// the fact's key prefix, each once — exclusive for a fact it writes (a set key `v‖name‖0…` it puts
// or deletes; a chain key its part puts or deletes), shared for one it only relied on (a Range of
// another source inside one fact; a chain condition it does not write); a chain key that is no fact
// (an owed note) is its own unit. It compares, writes, Syncs, and only then lets go: no write of a
// fact it compared lands between its compare and its write. A ChainCommit takes (2) only. A batch
// carrying a chain part always takes this synced path.
//
// THE SAVE INDEX (store.go). The counter, its in-flight numbers and the report function live in the
// Engine under seq, a lock held only to take a number, to let one leave flight, or to read Low: never
// across a write. A save takes its number with its holds taken and every compare passed, puts its
// entries and name keys into its own batch, commits it (synced), then, on success, reports it and
// only then lets the number leave flight; on a failed commit the number leaves flight unreported.
// Open continues the counter after the last entry's number (the last `n` key: one seek).
//
// Open: Pebble reads the MANIFEST and replays only the WALs not yet flushed (at most
// MemTableStopWritesThreshold memtables of MemTableSize: about 8 MB here); no compaction is waited
// for. Open then flushes the memtable (db.Flush: synced sstables, synced MANIFEST), so every value
// visible after open is on disk and may be taken as durable. Nothing is scanned per set.
package pebble

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/bloom"
	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/ipfs/go-cid"

	"github.com/shruggr/skein/gohost/dagcbor"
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

// Options: a filesystem (nil: the disk;
// tests pass Pebble's crashable in-memory FS or its errorfs wrapper), and the size of Pebble's block
// cache in bytes (0: Pebble's default, 8 MB, options.go CacheSize). The cache is filled as blocks are
// read, so it takes at most CacheSize and only what reads filled (research F §4.4, §6: 8 MB held
// almost nothing of a node's working set; 256 MB held it at ~15 MB).
type Options struct {
	FS        vfs.FS
	CacheSize int64
}

// Engine is one Pebble database.
type Engine struct {
	db *pebble.DB

	mu    sync.Mutex
	sets  map[string]*setState
	units map[string]*unitLock // per fact held or waited for (under mu), by its key prefix

	// The save index's counter (the package comment's THE SAVE INDEX), under seq.
	seq    sync.Mutex
	next   uint64              // the number the next save takes
	flight map[uint64]struct{} // numbers taken and not yet decided
	report func(store.Save)    // OnSave's
}

// unitLock: one fact's hold (exclusive: a write of it; shared: a reliance on it) and how many hold
// or wait for it.
type unitLock struct {
	sync.RWMutex
	n int
}

// setState: one set's lock, held by a writer of that set through a keyed or pointer-moving batch's
// compare and Sync commit, and by DeleteSet.
type setState struct {
	commit sync.Mutex
}

type quiet struct{}

func (quiet) Infof(string, ...any)      {}
func (quiet) Errorf(f string, a ...any) { fmt.Fprintf(os.Stderr, "pebble: "+f+"\n", a...) }
func (quiet) Fatalf(f string, a ...any) { panic(fmt.Sprintf("pebble: "+f, a...)) }

// Open opens (and makes) the database in dir.
func Open(dir string, o Options) (*Engine, error) {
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
	next, err := nextSave(db)
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("pebble %s: the save index at open: %w", dir, err)
	}
	return &Engine{db: db, sets: map[string]*setState{}, units: map[string]*unitLock{}, next: next, flight: map[uint64]struct{}{}}, nil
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
func chainMemberKey(cid []byte) []byte        { return key('c', []byte{'m'}, cid) }
func chainKey(k []byte) []byte                { return key('c', []byte{'x'}, k) }

var chainKeyPrefix = []byte{'c', 'x'}

// The save index's keys (the package comment).
const (
	saveTag   = 'n'
	nameTag   = 'w'
	saveKeyLn = 1 + 8 + 4
)

func saveKey(n uint64, k uint32) []byte {
	b := binary.BigEndian.AppendUint64([]byte{saveTag}, n)
	return binary.BigEndian.AppendUint32(b, k)
}

func nameKey(name, set string) []byte { return key(nameTag, []byte(name), sep, []byte(set)) }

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
	return keysUnder(r, key('x', []byte(set), sep), lo, hi, limit, reverse)
}

// keysUnder: the keys under prefix p in [p‖lo, p‖hi), p stripped.
func keysUnder(r iterReader, p, lo, hi []byte, limit int, reverse bool) ([]store.KV, error) {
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

func (e *Engine) state(set string) *setState {
	e.mu.Lock()
	defer e.mu.Unlock()
	s := e.sets[set]
	if s == nil {
		s = &setState{}
		e.sets[set] = s
	}
	return s
}

// Writer: a writer of set.
func (e *Engine) Writer(set string) (store.Store, error) {
	if err := store.CheckName(set); err != nil {
		return nil, err
	}
	return &writer{reader: reader{e: e, set: set}}, nil
}

// View: a view of set: its pointers and keys at one snapshot, taken at its first such read.
func (e *Engine) View(set string) (store.View, error) {
	if err := store.CheckName(set); err != nil {
		return nil, err
	}
	return &view{reader: reader{e: e, set: set}}, nil
}

// reader: the gated block reads of one store id.
type reader struct {
	e   *Engine
	set string
}

func (r *reader) holds(g getter, cid []byte) (bool, error) {
	return has(g, memberKey(r.set, cid))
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

// view: a read-only store id; its pointers and its keys from one snapshot of the database as it is,
// taken at the first such read (no lock).
type view struct {
	reader

	mu     sync.Mutex
	snap   *pebble.Snapshot
	closed bool
}

var errClosed = errors.New("pebble: the view is closed")

func (v *view) snapshot() (*pebble.Snapshot, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.closed {
		return nil, errClosed
	}
	if v.snap == nil {
		v.snap = v.e.db.NewSnapshot()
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

func (v *view) Get(cid []byte) ([]byte, bool, error) { return v.get(dbGetter{v.e.db}, cid) }
func (v *view) Has(cid []byte) (bool, error)         { return v.holds(dbGetter{v.e.db}, cid) }
func (v *view) Put([]byte, []byte) error             { return store.ErrReadOnly }
func (v *view) Begin() error                         { return store.ErrReadOnly }
func (v *view) Rollback() error                      { return nil }
func (v *view) Commit() error                        { return store.ErrReadOnly }

func (v *view) SetPointer(string, []byte, []byte) error { return store.ErrReadOnly }

// Pointer: as the snapshot holds it.
func (v *view) Pointer(name string) ([]byte, bool, error) {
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
	bad   bool            // a second SetPointer of a name did not expect the batch's own value
	keyed bool            // the batch changes index keys
	chain store.ChainPart // the chain part (store.Conditional), checked and written at Commit
	reads []store.Range   // the reads relied on (store.Conditional), checked at Commit
	facts map[string]bool // the set's facts the batch writes (by key prefix): held exclusive at Commit
	puts  []store.KV      // the fact keys the batch puts, in put order (the save index); Key nil: deleted again
	putAt map[string]int  // a fact key in puts → its place
	step  *store.Step     // the step the batch settles at Commit (store.Conditional.Step)
}

// putFact: the batch puts key k; a fact's key keeps the place of its first put (the last value wins).
func (w *writer) putFact(k, v []byte) {
	if _, ok := store.FactName(k); !ok {
		return
	}
	if i, ok := w.putAt[string(k)]; ok {
		w.puts[i].Value = clone(v)
		return
	}
	if w.putAt == nil {
		w.putAt = map[string]int{}
	}
	w.putAt[string(k)] = len(w.puts)
	w.puts = append(w.puts, store.KV{Key: clone(k), Value: clone(v)})
}

// dropFact: the batch deletes key k: a put of it earlier in the batch is no fact put.
func (w *writer) dropFact(k []byte) {
	if i, ok := w.putAt[string(k)]; ok {
		w.puts[i].Key = nil
		delete(w.putAt, string(k))
	}
}

// wrote: the batch writes key k of the set; a fact's key marks the fact held exclusive at Commit.
func (w *writer) wrote(k []byte) {
	if name, ok := store.FactName(k); ok {
		if w.facts == nil {
			w.facts = map[string]bool{}
		}
		w.facts[setFactUnit(w.set, name)] = true
	}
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
	w.wrote(k)
	w.putFact(k, v)
	return w.tx.Set(indexKey(w.set, k), v, nil)
}

func (w *writer) DeleteKey(k []byte) error {
	if w.tx == nil {
		return store.ErrNoBatch
	}
	w.keyed = true
	w.wrote(k)
	w.dropFact(k)
	return w.tx.Delete(indexKey(w.set, k), nil)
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
	w.tx, w.moves, w.order, w.bad, w.keyed, w.chain, w.reads, w.facts = nil, nil, nil, false, false, store.ChainPart{}, nil, nil
	w.puts, w.putAt, w.step = nil, nil, nil
	return nil
}

// Hold: store.Conditional.
func (w *writer) Hold(rs ...store.Range) error {
	if w.tx == nil {
		return store.ErrNoBatch
	}
	for _, r := range rs {
		r.Lo, r.Hi = clone(r.Lo), cloneHi(r.Hi)
		w.reads = append(w.reads, r)
	}
	return nil
}

func clone(b []byte) []byte { return append([]byte{}, b...) }

// cloneHi: nil stays nil (no upper bound).
func cloneHi(b []byte) []byte {
	if b == nil {
		return nil
	}
	return clone(b)
}

// Step: store.Conditional — the step settled at Commit; its facts held exclusive there.
func (w *writer) Step(s store.Step) error {
	if w.tx == nil {
		return store.ErrNoBatch
	}
	if w.step != nil {
		return store.ErrOneStep
	}
	for _, n := range s.Names() {
		w.wrote(store.FactPrefix(n, true))
	}
	w.step = &s
	return nil
}

// Chain: store.Conditional.
func (w *writer) Chain(p store.ChainPart) error {
	if w.tx == nil {
		return store.ErrNoBatch
	}
	w.chain.Conds = append(w.chain.Conds, cloneConds(p.Conds)...)
	w.chain.Puts = append(w.chain.Puts, cloneKVs(p.Puts)...)
	w.chain.Dels = append(w.chain.Dels, cloneKeys(p.Dels)...)
	w.chain.Blocks = append(w.chain.Blocks, cloneKVs(p.Blocks)...)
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
	t, moves, order, bad, keyed, part, holds, facts, puts, step := w.tx, w.moves, w.order, w.bad, w.keyed, w.chain, w.reads, w.facts, w.puts, w.step
	w.tx, w.moves, w.order, w.bad, w.keyed, w.chain, w.reads, w.facts = nil, nil, nil, false, false, store.ChainPart{}, nil, nil
	w.puts, w.putAt, w.step = nil, nil, nil
	if t == nil {
		return nil
	}
	defer t.Close()
	chained := !part.Empty()
	if t.Empty() && !chained && len(holds) == 0 && step == nil {
		return nil
	}
	if len(order) == 0 && !keyed && !chained && len(holds) == 0 && step == nil {
		return t.Commit(pebble.NoSync)
	}
	units, err := unitsOf(part, holds, facts)
	if err != nil {
		return err
	}
	s := w.e.state(w.set)
	s.commit.Lock()
	defer s.commit.Unlock()
	defer w.e.lockUnits(units)()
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
	for _, r := range holds {
		var rows []store.KV
		var err error
		switch {
		case r.Own:
			rows, err = keys(w.e.db, w.set, r.Lo, r.Hi, r.Limit, r.Reverse)
		case r.Source == store.ChainSource:
			rows, err = keysUnder(w.e.db, chainKeyPrefix, r.Lo, r.Hi, r.Limit, r.Reverse)
		default:
			rows, err = keys(w.e.db, r.Source, r.Lo, r.Hi, r.Limit, r.Reverse)
		}
		if err != nil {
			return err
		}
		if !r.Holds(rows) {
			if r.Own {
				return &store.Refused{Own: true, Key: clone(r.Lo)}
			}
			return &store.Refused{Source: r.Source, Key: clone(r.Lo)}
		}
	}
	if chained {
		if err := w.e.addChain(t, part); err != nil {
			return err
		}
	}
	if step != nil {
		// SETTLE (store/step.go): after the newest committed step, under the set's commit lock.
		lo, hi := store.NewestStepRange()
		rows, err := keys(w.e.db, w.set, lo, hi, 1, true)
		if err != nil {
			return err
		}
		var newest *store.KV
		if len(rows) == 1 {
			newest = &rows[0]
		}
		st, err := store.Settle(newest, *step)
		if err != nil {
			return err
		}
		if err := w.put(t, batchGetter{t}, st.CID.Bytes(), st.Block); err != nil {
			return err
		}
		for _, kv := range st.Puts {
			if err := t.Set(indexKey(w.set, kv.Key), kv.Value, nil); err != nil {
				return err
			}
			puts = append(puts, store.KV{Key: clone(kv.Key), Value: clone(kv.Value)})
		}
	}
	return w.e.save(t, factsOf(w.set, puts, part.Puts))
}

// unit: one fact's hold (its lock name: the Pebble key prefix of the fact's keys) and its mode.
type unit struct {
	name string
	excl bool
}

// setFactUnit, chainUnit: the lock names. A set's fact `x‖set‖0‖v‖name‖0`; a chain fact
// `c‖x‖v‖name‖0`; a chain key that is no fact (an owed note): its whole key. Distinct by
// construction (a set may be called `chain`).
func setFactUnit(set, name string) string { return string(indexKey(set, store.FactPrefix(name, true))) }

func chainUnit(k []byte) string {
	if name, ok := store.FactName(k); ok {
		return string(chainKey(store.FactPrefix(name, true)))
	}
	return string(chainKey(k))
}

// unitsOf: a commit's holds, sorted by name, each once: exclusive for each fact it writes (the set's
// facts its batch writes; a chain key its part puts or deletes), shared for each it only relied on (a
// chain condition it does not write; a Range of another source inside one fact). An own read takes
// none (the set's commit lock holds it); a Range of another source not inside one fact:
// store.ErrNotOneFact.
func unitsOf(p store.ChainPart, holds []store.Range, facts map[string]bool) ([]unit, error) {
	mode := map[string]bool{}
	for n := range facts {
		mode[n] = true
	}
	for _, kv := range p.Puts {
		mode[chainUnit(kv.Key)] = true
	}
	for _, k := range p.Dels {
		mode[chainUnit(k)] = true
	}
	for _, c := range p.Conds {
		if n := chainUnit(c.Key); !mode[n] {
			mode[n] = false
		}
	}
	for _, r := range holds {
		if r.Own {
			continue
		}
		name, ok := store.FactOf(r)
		if !ok {
			return nil, fmt.Errorf("%w: %s from %q", store.ErrNotOneFact, r.Source, r.Lo)
		}
		n := setFactUnit(r.Source, name)
		if r.Source == store.ChainSource {
			n = string(chainKey(store.FactPrefix(name, true)))
		}
		if !mode[n] {
			mode[n] = false
		}
	}
	out := make([]unit, 0, len(mode))
	for n, x := range mode {
		out = append(out, unit{n, x})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].name < out[j].name })
	return out, nil
}

// lockUnits takes every hold in us, in order (exclusive or shared); the answer releases them (after
// the Sync).
func (e *Engine) lockUnits(us []unit) func() {
	held := make([]*unitLock, len(us))
	e.mu.Lock()
	for i, u := range us {
		l := e.units[u.name]
		if l == nil {
			l = &unitLock{}
			e.units[u.name] = l
		}
		l.n++
		held[i] = l
	}
	e.mu.Unlock()
	for i, l := range held {
		if us[i].excl {
			l.Lock()
		} else {
			l.RLock()
		}
	}
	return func() {
		for i, l := range held {
			if us[i].excl {
				l.Unlock()
			} else {
				l.RUnlock()
			}
		}
		e.mu.Lock()
		for i, u := range us {
			if held[i].n--; held[i].n == 0 {
				delete(e.units, u.name)
			}
		}
		e.mu.Unlock()
	}
}

// addChain: with the part's holds taken, checks every condition against the committed chain keys
// (*store.Refused at the first that fails) and puts the part into b.
func (e *Engine) addChain(b *pebble.Batch, p store.ChainPart) error {
	for _, c := range p.Conds {
		cur, ok, err := get(dbGetter{e.db}, chainKey(c.Key))
		if err != nil {
			return err
		}
		if !c.Holds(cur, ok) {
			return &store.Refused{Key: append([]byte(nil), c.Key...)}
		}
	}
	for _, kv := range p.Blocks {
		stored, err := has(dbGetter{e.db}, blockKey(kv.Key))
		if err != nil {
			return err
		}
		if !stored {
			if err := b.Set(blockKey(kv.Key), kv.Value, nil); err != nil {
				return err
			}
		}
		if err := b.Set(chainMemberKey(kv.Key), nil, nil); err != nil {
			return err
		}
	}
	for _, kv := range p.Puts {
		if err := b.Set(chainKey(kv.Key), kv.Value, nil); err != nil {
			return err
		}
	}
	for _, k := range p.Dels {
		if err := b.Delete(chainKey(k), nil); err != nil {
			return err
		}
	}
	return nil
}

// ChainCommit: store.Engine.
func (e *Engine) ChainCommit(p store.ChainPart) error {
	if p.Empty() {
		return nil
	}
	p = store.ChainPart{Conds: cloneConds(p.Conds), Puts: cloneKVs(p.Puts), Dels: cloneKeys(p.Dels), Blocks: cloneKVs(p.Blocks)}
	units, err := unitsOf(p, nil, nil)
	if err != nil {
		return err
	}
	defer e.lockUnits(units)()
	b := e.db.NewBatch()
	defer b.Close()
	if err := e.addChain(b, p); err != nil {
		return err
	}
	return e.save(b, factsOf("", nil, p.Puts))
}

func cloneConds(cs []store.Cond) []store.Cond {
	out := make([]store.Cond, len(cs))
	for i, c := range cs {
		out[i] = store.Cond{Key: append([]byte(nil), c.Key...), Want: append([]byte(nil), c.Want...), Absent: c.Absent}
	}
	return out
}

func cloneKeys(ks [][]byte) [][]byte {
	out := make([][]byte, len(ks))
	for i, k := range ks {
		out[i] = append([]byte(nil), k...)
	}
	return out
}

func cloneKVs(kvs []store.KV) []store.KV {
	out := make([]store.KV, len(kvs))
	for i, kv := range kvs {
		out[i] = store.KV{Key: append([]byte(nil), kv.Key...), Value: append([]byte{}, kv.Value...)}
	}
	return out
}

// ChainView: store.Engine.
func (e *Engine) ChainView() (store.View, error) { return &chainView{e: e}, nil }

// chainView: the chain area at one snapshot of the database as it is, taken at its first read
// (no lock); its keys and its block gate both read that snapshot.
type chainView struct {
	e *Engine

	mu     sync.Mutex
	snap   *pebble.Snapshot
	closed bool
}

func (v *chainView) snapshot() (*pebble.Snapshot, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.closed {
		return nil, errClosed
	}
	if v.snap == nil {
		v.snap = v.e.db.NewSnapshot()
	}
	return v.snap, nil
}

func (v *chainView) Close() error {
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

func (v *chainView) Has(cid []byte) (bool, error) {
	sn, err := v.snapshot()
	if err != nil {
		return false, err
	}
	return has(snapGetter{sn}, chainMemberKey(cid))
}

func (v *chainView) Get(cid []byte) ([]byte, bool, error) {
	sn, err := v.snapshot()
	if err != nil {
		return nil, false, err
	}
	if ok, err := has(snapGetter{sn}, chainMemberKey(cid)); !ok || err != nil {
		return nil, false, err
	}
	d, ok, err := get(snapGetter{sn}, blockKey(cid))
	if err == nil && !ok {
		return nil, false, fmt.Errorf("pebble: the chain area holds %x but no block is stored", cid)
	}
	return d, ok, err
}

func (v *chainView) Key(k []byte) ([]byte, bool, error) {
	sn, err := v.snapshot()
	if err != nil {
		return nil, false, err
	}
	return get(snapGetter{sn}, chainKey(k))
}

func (v *chainView) Keys(lo, hi []byte, limit int, reverse bool) ([]store.KV, error) {
	sn, err := v.snapshot()
	if err != nil {
		return nil, err
	}
	return keysUnder(sn, chainKeyPrefix, lo, hi, limit, reverse)
}

func (v *chainView) Pointer(string) ([]byte, bool, error)    { return nil, false, nil }
func (v *chainView) Put([]byte, []byte) error                { return store.ErrReadOnly }
func (v *chainView) Begin() error                            { return store.ErrReadOnly }
func (v *chainView) Rollback() error                         { return nil }
func (v *chainView) Commit() error                           { return store.ErrReadOnly }
func (v *chainView) SetPointer(string, []byte, []byte) error { return store.ErrReadOnly }
func (v *chainView) PutKey([]byte, []byte) error             { return store.ErrReadOnly }
func (v *chainView) DeleteKey([]byte) error                  { return store.ErrReadOnly }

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

// DeleteSet: the set's member, pointer and key rows, in one synced write (block bytes stay; the
// save index's entries and name keys stay: they are permanent).
func (e *Engine) DeleteSet(set string) error {
	if err := store.CheckName(set); err != nil {
		return err
	}
	s := e.state(set)
	s.commit.Lock()
	defer s.commit.Unlock()
	b := e.db.NewBatch()
	defer b.Close()
	for _, tag := range []byte{'m', 'p', 'x'} {
		p := key(tag, []byte(set), sep)
		if err := b.DeleteRange(p, succ(p), nil); err != nil {
			return err
		}
	}
	return b.Commit(pebble.Sync)
}

// fact: a save's fact and its key's value (the record's link, for the report).
type fact struct {
	store.Fact
	value []byte
}

// factsOf: a save's facts in put order: the set's fact keys (puts; none deleted again), then the
// chain part's puts that are fact keys (an owed note is none).
func factsOf(set string, puts, chain []store.KV) []fact {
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

// save: b, with its holds taken and every compare passed, written (synced). With facts it is a
// save: it takes a number, its entries and name keys go into b, and once b is written it is
// reported, then its number leaves flight; a failed write's number leaves flight unreported.
func (e *Engine) save(b *pebble.Batch, facts []fact) error {
	if len(facts) == 0 {
		return b.Commit(pebble.Sync)
	}
	n, report := e.take()
	err := index(b, n, facts)
	if err == nil {
		err = b.Commit(pebble.Sync)
	}
	if err == nil && report != nil {
		report(saveOf(n, facts))
	}
	e.decided(n)
	return err
}

// index: save n's entries, and its name keys, into b.
func index(b *pebble.Batch, n uint64, facts []fact) error {
	for k, f := range facts {
		area := "x"
		if f.Chain {
			area = "c"
		}
		v, err := dagcbor.Encode(map[string]any{"a": area, "s": []byte(f.Source), "f": []byte(f.Name), "v": f.Version})
		if err != nil {
			return err
		}
		if err := b.Set(saveKey(n, uint32(k)), v, nil); err != nil {
			return err
		}
		if !f.Chain && strings.HasPrefix(f.Name, store.SrvPrefix) {
			if err := b.Set(nameKey(f.Name, f.Source), nil, nil); err != nil {
				return err
			}
		}
	}
	return nil
}

// saveOf: the report of save n: its facts in order, each with the record its key points at.
func saveOf(n uint64, facts []fact) store.Save {
	s := store.Save{Number: n, Facts: make([]store.Fact, len(facts))}
	for i, f := range facts {
		s.Facts[i] = f.Fact
		s.Facts[i].Record = recordOf(f.value)
	}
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

// take: the next number, now in flight, and the report function.
func (e *Engine) take() (uint64, func(store.Save)) {
	e.seq.Lock()
	defer e.seq.Unlock()
	n := e.next
	e.next++
	e.flight[n] = struct{}{}
	return n, e.report
}

// decided: number n leaves flight.
func (e *Engine) decided(n uint64) {
	e.seq.Lock()
	delete(e.flight, n)
	e.seq.Unlock()
}

// OnSave: store.Engine.
func (e *Engine) OnSave(fn func(store.Save)) {
	e.seq.Lock()
	e.report = fn
	e.seq.Unlock()
}

// Low: store.Engine.
func (e *Engine) Low() uint64 {
	e.seq.Lock()
	defer e.seq.Unlock()
	low := e.next
	for n := range e.flight {
		if n < low {
			low = n
		}
	}
	return low
}

// nextSave: the number after the last entry's (1: none).
func nextSave(db *pebble.DB) (uint64, error) {
	it, err := db.NewIter(&pebble.IterOptions{LowerBound: []byte{saveTag}, UpperBound: []byte{saveTag + 1}})
	if err != nil {
		return 0, err
	}
	defer it.Close()
	if !it.Last() {
		return 1, it.Error()
	}
	k := it.Key()
	if len(k) != saveKeyLn {
		return 0, fmt.Errorf("pebble: not a save index key: %x", k)
	}
	return binary.BigEndian.Uint64(k[1:9]) + 1, nil
}

// Saves: store.Engine.
func (e *Engine) Saves(from uint64, fn func(store.Save) error) error {
	it, err := e.db.NewIter(&pebble.IterOptions{LowerBound: saveKey(from, 0), UpperBound: []byte{saveTag + 1}})
	if err != nil {
		return err
	}
	defer it.Close()
	var cur *store.Save
	for ok := it.First(); ok; ok = it.Next() {
		k := it.Key()
		if len(k) != saveKeyLn {
			return fmt.Errorf("pebble: not a save index key: %x", k)
		}
		f, err := parseEntry(it.Value())
		if err != nil {
			return fmt.Errorf("pebble: save index entry %x: %w", k, err)
		}
		n := binary.BigEndian.Uint64(k[1:9])
		if cur != nil && cur.Number != n {
			if err := fn(*cur); err != nil {
				return err
			}
			cur = nil
		}
		if cur == nil {
			cur = &store.Save{Number: n}
		}
		cur.Facts = append(cur.Facts, f)
	}
	if err := it.Error(); err != nil {
		return err
	}
	if cur != nil {
		return fn(*cur)
	}
	return nil
}

// parseEntry: an entry's value (index's).
func parseEntry(v []byte) (store.Fact, error) {
	m, err := dagcbor.Map(v)
	if err != nil {
		return store.Fact{}, err
	}
	a, _ := m["a"].(string)
	s, sok := m["s"].([]byte)
	f, fok := m["f"].([]byte)
	ver, vok := m["v"].([]byte)
	if (a != "x" && a != "c") || !sok || !fok || !vok || len(m) != 4 {
		return store.Fact{}, errors.New("not {a, s, f, v}")
	}
	return store.Fact{Chain: a == "c", Source: string(s), Name: string(f), Version: ver}, nil
}

// Holders: store.Engine.
func (e *Engine) Holders(name string) ([]string, error) {
	p := key(nameTag, []byte(name), sep)
	it, err := e.db.NewIter(&pebble.IterOptions{LowerBound: p, UpperBound: succ(p)})
	if err != nil {
		return nil, err
	}
	defer it.Close()
	var out []string
	for ok := it.First(); ok; ok = it.Next() {
		out = append(out, string(it.Key()[len(p):]))
	}
	return out, it.Error()
}

var (
	_ store.Engine      = (*Engine)(nil)
	_ store.Store       = (*writer)(nil)
	_ store.View        = (*view)(nil)
	_ store.View        = (*chainView)(nil)
	_ store.Conditional = (*writer)(nil)
)

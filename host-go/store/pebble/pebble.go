// Package pebble is the RocksDB-kind engine ("pebble:<dir>"): github.com/cockroachdb/pebble/v2, a Go
// LSM store of RocksDB's design (David 2026-11-30: "pebble is likely fine"). One directory per host,
// opened by one process. Keys (plan-go-host.md B3):
//
//	b<cid>              → the block's bytes (each block once per engine)
//	m<set> 0x00 <cid>   → empty: the set holds the block
//	p<set> 0x00 <name>  → the pointer's CID
//
// A set's batch is one Pebble indexed batch (reads see it), committed whole.
//
// Durability (David, 2026-11-30: never point at data that was not saved; lose at most the last
// operation): every write goes through the WAL, which Pebble appends in commit order and replays as
// a prefix (a torn tail of the last WAL is dropped). A commit that moves a pointer is written with
// pebble.Sync: it returns once the WAL is fsynced through its own record, so every write before it
// (the blocks the kernel put straight to the store, written pebble.NoSync) is durable with it.
// Writes that move no pointer are NoSync: a power loss can lose them only together with every later
// write, so what a durable pointer names is never lost. A process kill loses nothing written (the
// WAL is in the OS's buffers).
//
// Open: Pebble replays the WALs not yet flushed (at most MemTableStopWritesThreshold memtables of
// MemTableSize: about 8 MB here) and reads the MANIFEST; no compaction runs before it serves.
package pebble

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"sort"

	"github.com/cockroachdb/pebble/v2"
)

// chainSet is store.ChainSet (this package does not import store; a test checks they agree).
const chainSet = "host/chain"

// ErrReadOnly is store.ErrReadOnly's text (a write to a read-only set).
var ErrReadOnly = errors.New("store: the set is read only")

// The bounds on what an open replays (see the package comment).
const (
	memTableSize       = 4 << 20
	memTableStopWrites = 2
)

// Engine: one Pebble database, every set a slice of it.
type Engine struct {
	db *pebble.DB
}

type quiet struct{}

func (quiet) Infof(string, ...any)      {}
func (quiet) Errorf(f string, a ...any) { fmt.Fprintf(os.Stderr, "pebble: "+f+"\n", a...) }
func (quiet) Fatalf(f string, a ...any) { panic(fmt.Sprintf("pebble: "+f, a...)) }

// Version names the library.
const Version = "github.com/cockroachdb/pebble/v2 v2.1.7"

// Open opens (and makes) the database in dir.
func Open(dir string) (*Engine, error) {
	db, err := pebble.Open(dir, &pebble.Options{
		FormatMajorVersion:          pebble.FormatNewest,
		MemTableSize:                memTableSize,
		MemTableStopWritesThreshold: memTableStopWrites,
		Logger:                      quiet{},
	})
	if err != nil {
		return nil, fmt.Errorf("pebble %s: %w", dir, err)
	}
	return &Engine{db: db}, nil
}

func (e *Engine) Set(name string, readOnly bool) (*Set, error) {
	return &Set{e: e, name: name, ro: readOnly}, nil
}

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

// Sets: every set that holds a block or a pointer, in name order (one seek per set).
func (e *Engine) Sets() ([]string, error) {
	seen := map[string]bool{}
	for _, tag := range []byte{'m', 'p'} {
		it, err := e.db.NewIter(&pebble.IterOptions{LowerBound: []byte{tag}, UpperBound: []byte{tag + 1}})
		if err != nil {
			return nil, err
		}
		for ok := it.First(); ok; {
			k := it.Key()[1:]
			z := bytes.IndexByte(k, 0)
			if z < 0 {
				ok = it.Next()
				continue
			}
			s := string(k[:z])
			seen[s] = true
			ok = it.SeekGE(key(tag, []byte(s), []byte{1}))
		}
		if err := it.Close(); err != nil {
			return nil, err
		}
	}
	out := make([]string, 0, len(seen))
	for s := range seen {
		out = append(out, s)
	}
	sort.Strings(out)
	return out, nil
}

func (e *Engine) Close() error { return e.db.Close() }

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

type ioCloser = interface{ Close() error }

// Set is one set of the database (store.Set, kernel.Store). One goroutine at a time.
type Set struct {
	e    *Engine
	name string
	ro   bool
	tx   *pebble.Batch // the open batch (nil: none; a read-only set never has one)
	sync bool          // the open batch moves a pointer: committed with pebble.Sync
}

// getter: the DB, or a set's open batch (which reads through to the DB).
type getter interface {
	Get([]byte) ([]byte, ioCloser, error)
}

type dbGetter struct{ db *pebble.DB }

func (g dbGetter) Get(k []byte) ([]byte, ioCloser, error) { return g.db.Get(k) }

type batchGetter struct{ b *pebble.Batch }

func (g batchGetter) Get(k []byte) ([]byte, ioCloser, error) { return g.b.Get(k) }

func (s *Set) r() getter {
	if s.tx != nil {
		return batchGetter{s.tx}
	}
	return dbGetter{s.e.db}
}

func has(g getter, k []byte) (bool, error) {
	_, ok, err := get(g, k)
	return ok, err
}

func (s *Set) holds(g getter, cid []byte) (bool, error) {
	ok, err := has(g, memberKey(s.name, cid))
	if ok || err != nil || s.name == chainSet {
		return ok, err
	}
	return has(g, memberKey(chainSet, cid))
}

func (s *Set) Get(cid []byte) ([]byte, bool, error) {
	g := s.r()
	ok, err := s.holds(g, cid)
	if !ok || err != nil {
		return nil, false, err
	}
	v, ok, err := get(g, blockKey(cid))
	if err == nil && !ok {
		return nil, false, fmt.Errorf("pebble: set %q holds %x but no block is stored", s.name, cid)
	}
	return v, ok, err
}

func (s *Set) Has(cid []byte) (bool, error) { return s.holds(s.r(), cid) }

// put: the block (if not stored yet: its bytes never change) and the set's membership, into w.
func (s *Set) put(w *pebble.Batch, g getter, cid, data []byte) error {
	stored, err := has(g, blockKey(cid))
	if err != nil {
		return err
	}
	if !stored {
		if err := w.Set(blockKey(cid), data, nil); err != nil {
			return err
		}
	}
	return w.Set(memberKey(s.name, cid), nil, nil)
}

func (s *Set) Put(cid, data []byte) error {
	if s.ro {
		return ErrReadOnly
	}
	if s.tx != nil {
		return s.put(s.tx, batchGetter{s.tx}, cid, data)
	}
	w := s.e.db.NewBatch()
	defer w.Close()
	if err := s.put(w, dbGetter{s.e.db}, cid, data); err != nil {
		return err
	}
	return w.Commit(pebble.NoSync)
}

func (s *Set) Pointer(name string) ([]byte, bool, error) { return get(s.r(), pointerKey(s.name, name)) }

func (s *Set) SetPointer(name string, cid []byte) error {
	if s.ro {
		return ErrReadOnly
	}
	if s.tx != nil {
		s.sync = true
		return s.tx.Set(pointerKey(s.name, name), cid, nil)
	}
	return s.e.db.Set(pointerKey(s.name, name), cid, pebble.Sync)
}

func (s *Set) Begin() error {
	s.Rollback()
	if !s.ro {
		s.tx = s.e.db.NewIndexedBatch()
	}
	return nil
}

func (s *Set) Commit() error {
	t, sync := s.tx, s.sync
	s.tx, s.sync = nil, false
	if t == nil {
		return nil
	}
	defer t.Close()
	if t.Empty() {
		return nil
	}
	if sync {
		return t.Commit(pebble.Sync)
	}
	return t.Commit(pebble.NoSync)
}

func (s *Set) Rollback() error {
	if s.tx != nil {
		s.tx.Close()
	}
	s.tx, s.sync = nil, false
	return nil
}

func (s *Set) ReadOnly() bool { return s.ro }

// Entries: every block the set holds (not the chain set's), in CID byte order.
func (s *Set) Entries(fn func(cid, data []byte) error) error {
	p := key('m', []byte(s.name), sep)
	it, err := s.e.db.NewIter(&pebble.IterOptions{LowerBound: p, UpperBound: succ(p)})
	if err != nil {
		return err
	}
	defer it.Close()
	g := dbGetter{s.e.db}
	for ok := it.First(); ok; ok = it.Next() {
		cid := append([]byte(nil), it.Key()[len(p):]...)
		v, found, err := get(g, blockKey(cid))
		if err != nil {
			return err
		}
		if !found {
			return fmt.Errorf("pebble: set %q holds %x but no block is stored", s.name, cid)
		}
		if err := fn(cid, v); err != nil {
			return err
		}
	}
	return it.Error()
}

// Pointers: the set's committed pointers.
func (s *Set) Pointers() (map[string][]byte, error) {
	p := key('p', []byte(s.name), sep)
	it, err := s.e.db.NewIter(&pebble.IterOptions{LowerBound: p, UpperBound: succ(p)})
	if err != nil {
		return nil, err
	}
	defer it.Close()
	out := map[string][]byte{}
	for ok := it.First(); ok; ok = it.Next() {
		out[string(it.Key()[len(p):])] = append([]byte(nil), it.Value()...)
	}
	return out, it.Error()
}

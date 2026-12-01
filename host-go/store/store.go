// Package store is the host's storage: one Engine per host, an instance a Set of it (plan-go-host.md
// B3, I.2). The kernel does the storage work itself (its index, its log, its state record: all blocks)
// over a key→bytes backend with named pointers and a batch; an engine is a thin adapter to that.
//
// A Set is the store the kernel sees (I.1, kernel.Store: the same nine methods, satisfied
// structurally, this package does not import kernel) plus Entries. Semantics (the Node host's
// src/host/store-sqlite.ts, kernel-zig/web/kernel.js MemoryStore):
//   - Get/Has/Pointer see the open batch first, then the committed data.
//   - Reads fall back to the ChainSet's blocks unless the set IS the chain set (the chain exception);
//     writes go to the set itself. Pointers are the set's own.
//   - Put/SetPointer inside a batch are buffered; outside a batch they are written at once.
//   - Put of a CID already present is a success and changes no bytes (the set then holds it too).
//   - Begin opens a new batch (an open one is dropped); Commit writes the whole batch atomically (an
//     empty or absent batch is a success); Rollback drops it.
//   - A read-only Set: ReadOnly() is true; Put/SetPointer return ErrReadOnly and write nothing.
//   - Returned slices belong to the caller. A Set is used by one goroutine at a time.
//
// Engines: "mem:" (this package, tests), "sqlite:<file>" (store/sqlite), "pebble:<dir>"
// (store/pebble). Open picks one by its spec.
package store

import "errors"

// ChainSet is the host's header chain set: every set reads its blocks (the chain exception); only the
// host's chain holder writes it.
const ChainSet = "host/chain"

// Set is kernel.Store (I.1, the same nine methods) plus Entries.
type Set interface {
	Get(cid []byte) ([]byte, bool, error)
	Has(cid []byte) (bool, error)
	Put(cid, data []byte) error
	Pointer(name string) ([]byte, bool, error)
	SetPointer(name string, cid []byte) error
	Begin() error
	Commit() error
	Rollback() error
	ReadOnly() bool
	// Entries calls fn for every block this set holds (not the chain set's), in CID byte order.
	Entries(fn func(cid, data []byte) error) error
}

// Engine is one host's storage. Sets of one Engine may be used from different goroutines at once
// (each Set by one goroutine); a read-only Set beside a writing one sees committed data only.
type Engine interface {
	// Set: reads fall back to ChainSet unless name == ChainSet (the chain exception); writes go to name.
	Set(name string, readOnly bool) (Set, error)
	Sets() ([]string, error)
	Close() error
}

// ErrReadOnly: a write to a read-only Set.
var ErrReadOnly = errors.New("store: the set is read only")

// pointerLister: what WriteBundle needs beyond Set — the set's committed pointers. Every engine's
// sets have it (an exported method of their concrete types; not part of Set).
type pointerLister interface {
	Pointers() (map[string][]byte, error)
}

package store_test

import (
	"github.com/shruggr/skein/host-go/store"
	"github.com/shruggr/skein/host-go/store/pebble"
	"github.com/shruggr/skein/host-go/store/sqlite"
)

// kernelStore is plan-go-host.md I.1's kernel.Store, copied to the letter (package kernel is GH1's;
// G0-INT checks `var _ kernel.Store = store.Set(nil)` against the real one).
type kernelStore interface {
	Get(cid []byte) (data []byte, ok bool, err error)
	Has(cid []byte) (bool, error)
	Put(cid, data []byte) error
	Pointer(name string) (cid []byte, ok bool, err error)
	SetPointer(name string, cid []byte) error
	Begin() error
	Commit() error
	Rollback() error
	ReadOnly() bool
}

var (
	_ kernelStore = store.Set(nil)
	_ store.Set   = (*sqlite.Set)(nil)
	_ store.Set   = (*pebble.Set)(nil)
)

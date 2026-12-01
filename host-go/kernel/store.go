package kernel

// Store is one set as the kernel's skein_store imports see it (KZ src/web_store.zig:15-27).
// Semantics (NH store-sqlite.ts:46-111, KZ web/kernel.js:39-80):
//   - Get/Has/Pointer see the open batch first, then the committed data.
//   - Put/SetPointer inside a batch are buffered; outside a batch they are written at once.
//   - Put of a CID already present is a success and changes nothing.
//   - Begin opens a new batch (an open one is dropped); Commit writes the whole batch atomically
//     (an empty or absent batch is a success); Rollback drops it.
//   - A read-only store: ReadOnly() is true and the shim never calls Put/SetPointer/Commit on it
//     (it answers the kernel -1); nothing is written.
//   - Returned slices belong to the caller. Any error is a host failure: the shim traps the
//     kernel ("kernel fault"), the frame's reply is {error}.
//   - Not safe for concurrent use: one goroutine (the instance's) at a time.
type Store interface {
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

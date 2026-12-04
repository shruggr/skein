// Package store is the Go host's storage (step1-plan.md A2, wp/H2-plan.md): one database per
// install, shared by every instance. Blocks are named by their content and stored once; a SET (one
// per instance, its handle) lists the blocks it holds and has named pointers — an instance's one
// pointer is `state`. The kernel does the storage work itself (its index, log and state record are
// all blocks) over the nine skein_store imports (kernel-zig/src/web_store.zig); a Store is one
// store id those imports reach.
//
// Store ids, and what each reads (in order) and writes:
//
//	Writer(h), h an instance   its open batch, h, ChainSet              h's blocks and pointers
//	Writer(node)               its open batch, node, ChainSet           the node's
//	Writer(ChainSet)           its open batch, ChainSet                 ChainSet's (the header chain holder)
//	Writer(other, e.g. scratch) its open batch, the set, ChainSet       the set's
//	View(h), h an instance     h, the node, ChainSet                    nothing (ErrReadOnly)
//	View(node)                 node, ChainSet                           nothing
//	View(ChainSet)             ChainSet                                 nothing
//
// Pointers are always the set's own. A writer's Pointer answers its open batch, else the set's
// committed value. A view is opened at the set's DURABLE `state`: the last value whose save has
// been synced to disk (never one a crash could still lose); View.At and View.Pointer("state")
// answer it for the view's whole life.
//
// A pointer moves only inside a batch, "from expected to cid only if it is still expected": the
// compare and the write are made atomic by the store's own lock per set, so two writers of one set
// cannot both win. A stale expected → ErrPointerMoved, and nothing of that batch is written.
//
// The index operations (plan-facts-index R-b): each set also has ordered KEYS of its own (the
// kernel's index), read by Key and Keys and written by PutKey, DeleteKey and ClearKeys. Reads read
// the committed keys (a view: at its snapshot), never the open batch; writes go into the open batch
// (outside one: ErrNoBatch) and land with it, all or nothing. ClearKeys clears the set's keys only:
// never a block, a membership or a pointer.
//
// A view reads its pointers and keys from one snapshot of the engine, taken at its first pointer or
// key read and released by Close; blocks need none (they never change).
//
// Host records (instance records and the like) live in the same database under keys whose first
// byte is none of the block, member, pointer and key tags.
package store

import "errors"

// ChainSet is the header chain holder's set: every set reads its blocks (the 11-30 chain
// exception, kept for block headers only); only the chain holder writes it.
const ChainSet = "host/chain"

var (
	// ErrPointerMoved: a pointer the batch moves no longer holds its expected value; nothing of the
	// batch was written (the kernel's commit import answers -2).
	ErrPointerMoved = errors.New("store: a pointer moved")
	// ErrReadOnly: a write through a view.
	ErrReadOnly = errors.New("store: a view writes nothing")
	// ErrNoBatch: SetPointer or a key write outside Begin … Commit.
	ErrNoBatch = errors.New("store: no batch is open")
	// ErrBadName: a set name that is empty or holds a 0x00 byte.
	ErrBadName = errors.New("store: a set name is not empty and holds no 0x00 byte")
	// ErrNotRecord: a host record key that is empty or starts with a block, member, pointer or key tag.
	ErrNotRecord = errors.New("store: not a host record key")
	// ErrInstance: DeleteSet of a set that has a host record (InstanceKey(set)): an instance.
	ErrInstance = errors.New("store: the set is an instance (it has a host record): not deleted")
)

// Store is one store id as the kernel's skein_store imports see it. A Store made by Writer is used
// by one goroutine at a time; one made by View may be used by any number at once.
type Store interface {
	// Get: the block, read through the id's gate. The slice is the caller's.
	Get(cid []byte) (data []byte, ok bool, err error)
	// Has: the gate's membership answer.
	Has(cid []byte) (bool, error)
	// Put: the block (its bytes stored once per database; a CID already stored keeps its bytes) and
	// the set's membership. Inside a batch it is buffered; outside it is written at once, unsynced.
	Put(cid, data []byte) error
	// Pointer: a writer's open batch first, then the committed value; a view's `state` is At().
	Pointer(name string) (cid []byte, ok bool, err error)
	// Begin opens a batch (an open one is dropped).
	Begin() error
	// Rollback drops the open batch (none: nothing happens).
	Rollback() error
	// SetPointer records a move of `name` to cid inside the open batch, to be made only if the
	// pointer still holds expected when the batch commits; expected nil or empty: it must not exist.
	SetPointer(name string, cid, expected []byte) error
	// Commit writes the whole batch or nothing: nil; ErrPointerMoved; another error. Synced when a
	// pointer moves or a key changes, unsynced otherwise. No batch, or an empty one: nil.
	Commit() error

	// Key: the set's index key k as committed (a view: at its snapshot); never the open batch.
	Key(k []byte) (v []byte, ok bool, err error)
	// Keys: the set's index keys in [lo, hi) in key order (reverse: from the last), at most limit
	// (0: all); hi nil: no upper bound. As committed (a view: at its snapshot).
	Keys(lo, hi []byte, limit int, reverse bool) ([]KV, error)
	// PutKey sets k to v in the open batch.
	PutKey(k, v []byte) error
	// DeleteKey deletes k in the open batch (an absent key: nothing).
	DeleteKey(k []byte) error
	// ClearKeys deletes every index key of the set in the open batch (puts after it in the batch
	// stay). Blocks, memberships and pointers are untouched.
	ClearKeys() error
}

// View is a store id fixed at a set's durable `state` pointer.
type View interface {
	Store
	// At: the durable `state` value the view was opened at; nil: the set had none.
	At() []byte
	// Close releases the view's snapshot (if it took one). The view is not used after.
	Close() error
}

// KV is one host record.
type KV struct{ Key, Value []byte }

// Engine is one install's database. Every method is safe for concurrent use.
type Engine interface {
	// Writer: a writer of set (costs nothing).
	Writer(set string) (Store, error)
	// View: a view of set at its durable `state`.
	View(set string) (View, error)
	// Record: a host record's committed value.
	Record(key []byte) (value []byte, ok bool, err error)
	// PutRecords writes the records in one synced write.
	PutRecords(recs ...KV) error
	// DeleteRecords removes the records in one synced write (a key with no record: nothing).
	DeleteRecords(keys ...[]byte) error
	// ScanRecords calls fn for every host record whose key starts with prefix, in key order.
	ScanRecords(prefix []byte, fn func(key, value []byte) error) error
	// DeleteSet removes the set's memberships, pointers and keys (block bytes stay: nothing collects
	// unreferenced blocks in step 1). Allowed on any set WITHOUT a host record (InstanceKey(set)):
	// a scratch set, or a set left by a failed boot or by a crash between a boot and the host
	// writing the instance's record. A set with a host record is an instance: ErrInstance.
	DeleteSet(set string) error
	Close() error
}

// InstanceKey: the key of an instance's record, 'i' ‖ handle.
func InstanceKey(handle string) []byte { return append([]byte{'i'}, handle...) }

// CheckName: a set name is not empty and holds no 0x00.
func CheckName(set string) error {
	if set == "" {
		return ErrBadName
	}
	for i := 0; i < len(set); i++ {
		if set[i] == 0 {
			return ErrBadName
		}
	}
	return nil
}

// CheckRecordKey: a host record key is not empty and does not start with 'b', 'm', 'p' or 'x'.
func CheckRecordKey(key []byte) error {
	if len(key) == 0 {
		return ErrNotRecord
	}
	switch key[0] {
	case 'b', 'm', 'p', 'x':
		return ErrNotRecord
	}
	return nil
}

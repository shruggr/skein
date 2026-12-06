// Package store is the Go host's storage (step1-plan.md A2, wp/H2-plan.md): one database per
// install, shared by every instance. Blocks are named by their content and stored once; a SET (one
// per instance, its handle) lists the blocks it holds, has named pointers — an instance's `log` (the
// log's tip) and the signer's recorded answers (`signer/…`) — and ordered index keys. The kernel does
// the storage work itself (its log entries are blocks; its index is the set's keys) over the
// fourteen skein_store imports (kernel-zig/src/web_store.zig); a Store is one store id those
// imports reach.
//
// Store ids, and what each reads (in order) and writes:
//
//	Writer(h), h an instance   its open batch, h                        h's blocks and pointers
//	Writer(node)               its open batch, node                     the node's
//	Writer(other, e.g. scratch) its open batch, the set                 the set's
//	View(h), h an instance     h, the node                              nothing (ErrReadOnly)
//	View(node)                 node                                     nothing
//
// (plan-facts-index step 3: there is no header chain holder's set any more; the node keeps its
// headers itself.)
//
// Pointers are always the set's own. A writer's Pointer answers its open batch, else the set's
// committed value.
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
// key read and released by Close; blocks need none (they never change). The snapshot never holds a
// write whose sync has not returned (a crash could still lose it).
//
// Host records (instance records and the like) live in the same database under keys whose first
// byte is none of the block, member, pointer, key and chain tags.
//
// THE CHAIN AREA (plan-chain-slice-go.md A2-A7; design-agreed-2026-12-05 sections 2, 3): one more
// space beside the sets, owned by the host's chain service. It holds blocks (its own membership) and
// ordered keys, like a set, and no pointers. It is written only with a ChainPart: either added to a
// set writer's open batch (Conditional.Chain: "commit these writes if these keys still hold these
// values", the instance's entry and the chain part in ONE synced write) or on its own
// (Engine.ChainCommit). A condition that no longer holds refuses the whole write with an error that
// is ErrRefused (a *Refused naming the key); nothing of the batch, set or chain, is written. Commits
// touching different chain keys do not wait on each other except through the sync. A chain view
// (Engine.ChainView) reads one snapshot that never holds a chain write whose sync has not returned.
//
// Source (boundary item 1, plan-chain-slice-answers.md): a read-only view of another instance's
// committed state (by handle) or of the chain area (the reserved name ChainSource).
package store

import (
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
)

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
	// ErrRefused: a condition no longer holds — a chain condition, or a read of another source
	// (Range); nothing of the batch was written (the kernel's commit import answers -3). The error is
	// a *Refused naming it.
	ErrRefused = errors.New("store: refused by the chain")
)

// Refused: the chain condition that failed (errors.Is(err, ErrRefused)).
type Refused struct {
	Source string // "" a chain condition; else the Range's source (a set, or ChainSource)
	Key    []byte // the chain key whose value was not the one relied on; a Range: its Lo
}

func (r *Refused) Error() string {
	if r.Source != "" {
		return fmt.Sprintf("store: a read of %s from %q changed", r.Source, r.Key)
	}
	return fmt.Sprintf("store: refused by the chain at key %q", r.Key)
}
func (r *Refused) Is(err error) bool { return err == ErrRefused }

// Cond: a chain key the write relies on. Absent with no Want: the key must not exist. Absent with a
// Want: the key must not exist or must hold Want (design-agreed-2026-12-05 section 2: "unclaimed or
// already claimed by this same transaction"; Want is then not empty). Not Absent: the key must hold
// Want.
type Cond struct {
	Key    []byte
	Want   []byte
	Absent bool
}

// Holds: whether a key's committed value (ok: it exists) meets the condition.
func (c Cond) Holds(cur []byte, ok bool) bool {
	switch {
	case !ok:
		return c.Absent
	case c.Absent && c.Want == nil:
		return false
	default:
		return string(cur) == string(c.Want)
	}
}

// ChainPart: what a write commits to the chain area: the conditions it relies on, the keys it puts
// (Puts: chain keys and values) and the blocks it adds (Blocks: Key = the CID, Value = the bytes).
type ChainPart struct {
	Conds  []Cond
	Puts   []KV
	Blocks []KV
}

// Empty: no conditions, no puts, no blocks.
func (p ChainPart) Empty() bool { return len(p.Conds) == 0 && len(p.Puts) == 0 && len(p.Blocks) == 0 }

// Range: a read of another source a write relies on (design-agreed-2026-12-05 section 2b: "commit
// these writes if what the check read is unchanged"): Keys(Lo, Hi, Limit, Reverse) of Source — a
// set's name, or ChainSource for the chain area's keys — answered rows whose Digest is Digest. At the
// commit the same Keys are read again from the committed state; a different digest refuses the
// write (ErrRefused). A single key's read (Key) is the range [k, k‖0x00) with Limit 1.
type Range struct {
	Source  string
	Lo, Hi  []byte // Hi nil: no upper bound
	Limit   int    // 0: all
	Reverse bool
	Digest  [32]byte
}

// Digest: the digest of a Keys answer: SHA-256 over u32be(len k) ‖ k ‖ u32be(len v) ‖ v per row,
// in the order given.
func Digest(rows []KV) [32]byte {
	h := sha256.New()
	var n [4]byte
	for _, r := range rows {
		binary.BigEndian.PutUint32(n[:], uint32(len(r.Key)))
		h.Write(n[:])
		h.Write(r.Key)
		binary.BigEndian.PutUint32(n[:], uint32(len(r.Value)))
		h.Write(n[:])
		h.Write(r.Value)
	}
	var out [32]byte
	h.Sum(out[:0])
	return out
}

// KeyRange: the range a single key's read (Key) is: [k, k‖0x00), Limit 1.
func KeyRange(source string, k []byte, v []byte, ok bool) Range {
	r := Range{Source: source, Lo: append([]byte(nil), k...), Hi: append(append([]byte(nil), k...), 0), Limit: 1}
	if ok {
		r.Digest = Digest([]KV{{Key: k, Value: v}})
	} else {
		r.Digest = Digest(nil)
	}
	return r
}

// Conditional is a set writer whose open batch can carry conditions: the chain's part and reads of
// other sources. Its Commit takes, in this order, the commit lock of the writer's set and of every
// set a Range names (sorted by name, each once: two writers that read each other's sets take them in
// the same order), then the chain area's lock — exclusive when a Range names the chain, else shared
// with the lock of each chain key the part names (sorted) — checks its pointers, then every Range
// (read again from the committed state), then every chain condition, and writes the set's writes and
// the chain part in one synced write, or nothing (ErrPointerMoved, or ErrRefused).
type Conditional interface {
	// Chain adds p to the open batch (outside one: ErrNoBatch); called again, the parts add up.
	Chain(p ChainPart) error
	// Hold adds the reads rs to the open batch's conditions (outside one: ErrNoBatch).
	Hold(rs ...Range) error
}

// ChainSource: the reserved source name of the chain area.
const ChainSource = "chain"

// Source: a read-only view of a source's committed state: the chain area (name ChainSource) or the
// set of that handle.
func Source(e Engine, name string) (View, error) {
	if name == ChainSource {
		return e.ChainView()
	}
	return e.View(name)
}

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
	// Pointer: a writer's open batch first, then the committed value; a view's at its snapshot.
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

// View is a read-only store id whose pointers and keys stay at one snapshot of its set.
type View interface {
	Store
	// Close releases the view's snapshot (if it took one). The view is not used after.
	Close() error
}

// KV is one host record.
type KV struct{ Key, Value []byte }

// Engine is one install's database. Every method is safe for concurrent use.
type Engine interface {
	// Writer: a writer of set (costs nothing).
	Writer(set string) (Store, error)
	// View: a view of set (its snapshot taken at its first pointer or key read).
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
	// ChainView: a read-only view of the chain area: its keys, and the blocks it holds. Its snapshot
	// (taken at its first read) never holds a chain write whose sync has not returned. No pointers.
	ChainView() (View, error)
	// ChainCommit writes p to the chain area alone, in one synced write, if every condition holds;
	// else ErrRefused (a *Refused) and nothing.
	ChainCommit(p ChainPart) error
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

// CheckRecordKey: a host record key is not empty and does not start with 'b', 'm', 'p', 'x' or 'c'
// (the chain area).
func CheckRecordKey(key []byte) error {
	if len(key) == 0 {
		return ErrNotRecord
	}
	switch key[0] {
	case 'b', 'm', 'p', 'x', 'c':
		return ErrNotRecord
	}
	return nil
}

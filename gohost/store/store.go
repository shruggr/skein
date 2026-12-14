// Package store is the Go host's storage (step1-plan.md A2, wp/H2-plan.md): one database per
// install, shared by every instance. Blocks are named by their content and stored once; a SET (one
// per instance, its handle) lists the blocks it holds and has ordered index keys. The kernel does
// the storage work itself (its records are blocks; its facts and index are the set's keys) over the
// skein_store imports (kernel-zig/src/wasm_store.zig); a Store is one store id those imports reach.
// An instance is its settled steps (Made: a `kernel/step` key); nothing else marks it.
//
// A store id (a Writer or a View of a set) reads the set's own blocks and keys only; a writer writes
// the set's. The chain area is read through a view of its own (Engine.ChainView); no instance reads
// another's set (an instance's facts reach a subscriber only as deliveries, gohost/follow).
//
// The index operations (plan-facts-index R-b): each set also has ordered KEYS of its own (the
// kernel's index), read by Key and Keys and written by PutKey. Reads read
// the committed keys (a view: at its snapshot), never the open batch; writes go into the open batch
// (outside one: ErrNoBatch) and land with it, all or nothing.
//
// A view reads its keys from one snapshot of the engine, taken at its first key read and released by
// Close; blocks need none (they never change). It reads the database as it
// is: a write it sees may not be synced yet. A write whose sync fails fails every later write (the
// engine's log is one, in order), so nothing is ever written on top of a write that was lost.
//
// Host records (the broadcaster's queue, a product's markers and the like) live in the same database
// under keys whose first byte is none of the block, member, key, chain and save index tags
// (CheckRecordKey).
//
// THE CHAIN AREA (plan-chain-slice-go.md A2-A7; design-agreed-2026-12-05 sections 2, 3): one more
// space beside the sets, owned by the host's chain service. It holds blocks (its own membership) and
// ordered keys, like a set. It is written only with a ChainPart: either added to a
// set writer's open batch (Writer.Chain: "commit these writes if these keys still hold these
// values", the instance's entry and the chain part in ONE synced write) or on its own
// (Engine.ChainCommit). A condition that no longer holds refuses the whole write with an error that
// is ErrRefused (a *Refused naming the key); nothing of the batch, set or chain, is written. A chain
// view (Engine.ChainView) reads one snapshot of the database as it is, as a set's view does.
//
// FACTS (the kernel's events layout, kernel-zig/src/index.zig Map.events): a key
// `v ‖ name ‖ 0x00 ‖ version` is a version of the fact `name`, in a set's keys and in the chain
// area's alike; a fact's keys are only ever added (a version is never changed or deleted, but by a
// whole set's DeleteSet). A commit's HOLDS are per chain fact (plan-chain-instance.md
// section 8): exclusive on each chain fact it writes (its chain part's puts and deletes), shared on
// each it only relied on (a Range of the chain area inside one fact, a chain condition it does not
// write), from its compare through its synced write. So no other write of a fact it compared lands
// between its compare and its write, and nothing wider than the facts is held. A set's own facts
// take no hold: its commit lock covers them, and no other set reads them. A Range of any source
// but the chain area is an error.
//
// THE SAVE INDEX (plan-host-events.md sections 2 and 9). A SAVE is a set writer's Commit or a
// ChainCommit that puts at least one fact version. It takes ONE number from the engine's counter,
// after its holds are taken and its compares and chain conditions have passed, before its batch is
// written; a refused save, and a commit that puts no fact, takes none. In the same batch as its facts
// it writes one ENTRY per fact version it puts — the set's fact keys in put order, then its chain
// part's fact keys in order; nothing for a delete, a put the same batch deleted again, or
// a key that is no fact's — and, for each set fact whose name starts with SrvPrefix, ChainTxPrefix or
// ChainSpendPrefix (Named), a NAME KEY naming the set (Holders). Entries and name keys are permanent: nothing
// deletes them, DeleteSet leaves them. Numbers start at 1; an open continues after the highest
// stored. Taking a number is a short lock on the counter: no save waits on another save's write.
//
// A number is IN FLIGHT from its taking until its save is decided: written and then reported
// (OnSave), or failed (nothing reported; a failed write fails every later write, so nothing is
// written after it). Low is the lowest number in flight, or the next number when none is: every
// number below it is decided. A reader of the index reads the database as it is and may see a save
// still in flight; what is decided is only what lies below Low.
package store

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"

	"github.com/ipfs/go-cid"
)

var (
	// ErrReadOnly: a write through a view.
	ErrReadOnly = errors.New("store: a view writes nothing")
	// ErrNoBatch: a key write, a condition or a step outside Begin … Commit.
	ErrNoBatch = errors.New("store: no batch is open")
	// ErrBadName: a set name that is empty or holds a 0x00 byte.
	ErrBadName = errors.New("store: a set name is not empty and holds no 0x00 byte")
	// ErrNotRecord: a host record key that is empty or starts with a block, member, key, chain or
	// save index tag.
	ErrNotRecord = errors.New("store: not a host record key")
	// ErrRefused: a read the write depends on changed — a chain condition, or a read of the chain
	// area or of the writer's own keys (Range); nothing of the batch was written. The error is a
	// *Refused naming it.
	ErrRefused = errors.New("store: refused by the chain")
	// ErrNotOneFact: a commit holds a read of the chain area that is not inside one fact (FactOf):
	// there is no fact to hold it by. A caller's fault; nothing written.
	ErrNotOneFact = errors.New("store: a held read of another source is not of one fact")
	// ErrOneStep: a second step handed to one batch (a batch settles one step).
	ErrOneStep = errors.New("store: a batch settles one step")
)

// Refused: the read that changed (errors.Is(err, ErrRefused)).
type Refused struct {
	Source string // "" a chain condition, or (Own) the writer's own read; else the Range's source (ChainSource)
	Own    bool   // a read of the writer's own set (Range.Own)
	Key    []byte // the chain key whose value was not the one relied on; a Range: its Lo
}

func (r *Refused) Error() string {
	if r.Own {
		return fmt.Sprintf("store: a read of the writer's own keys from %q changed", r.Key)
	}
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
// (Puts: chain keys and values), the keys it deletes (Dels: the chain's owed follow-on notes,
// plan-chain-module.md Q-C1; a delete of an absent key is nothing) and the blocks it adds (Blocks:
// Key = the CID, Value = the bytes).
type ChainPart struct {
	Conds  []Cond
	Puts   []KV
	Dels   [][]byte
	Blocks []KV
}

// Empty: no conditions, no puts, no deletes, no blocks.
func (p ChainPart) Empty() bool {
	return len(p.Conds) == 0 && len(p.Puts) == 0 && len(p.Dels) == 0 && len(p.Blocks) == 0
}

// ErrJoin: a later chain half of a frame has a condition on a key an earlier half of the same frame
// writes that the earlier write can never meet. A half worked out over the earlier ones (the chain's
// pending read) never has one: it is the host's defect, and the call that made it fails.
var ErrJoin = errors.New("store: a chain half's condition the frame's earlier half can never meet")

// JoinChain: the half of a later chain call of a frame added to the frame's half so far (earlier; nil:
// none) — one part for one write (plan-ka-chain 8.2). Every condition is checked against the
// committed state before any put of the write; a later half worked out over the earlier ones reads
// their writes as if committed, so a condition of it on a key the earlier half writes is met by that
// write and goes (or, wanting what that write is not, the join fails: ErrJoin). Every other condition
// stays, the earlier half's included. Puts and deletes follow each other in call order; each block
// once. Neither part is changed.
func JoinChain(earlier, later *ChainPart) (*ChainPart, error) {
	if later == nil {
		return earlier, nil
	}
	if earlier == nil {
		earlier = &ChainPart{}
	}
	out := &ChainPart{
		Conds: append([]Cond(nil), earlier.Conds...),
		Puts:  append([]KV(nil), earlier.Puts...),
		Dels:  append([][]byte(nil), earlier.Dels...),
	}
	// What the earlier half leaves each key it writes holding (absent: deleted).
	type after struct {
		v  []byte
		ok bool
	}
	wrote := map[string]after{}
	for _, kv := range earlier.Puts {
		wrote[string(kv.Key)] = after{kv.Value, true}
	}
	for _, k := range earlier.Dels {
		wrote[string(k)] = after{nil, false}
	}
	for _, c := range later.Conds {
		if w, ok := wrote[string(c.Key)]; ok {
			if !c.Holds(w.v, w.ok) {
				return nil, fmt.Errorf("%w: key %x", ErrJoin, c.Key)
			}
			continue
		}
		out.Conds = append(out.Conds, c)
	}
	out.Puts = append(out.Puts, later.Puts...)
	out.Dels = append(out.Dels, later.Dels...)
	seen := map[string]bool{}
	for _, b := range append(append([]KV(nil), earlier.Blocks...), later.Blocks...) {
		if !seen[string(b.Key)] {
			seen[string(b.Key)] = true
			out.Blocks = append(out.Blocks, b)
		}
	}
	return out, nil
}

// Range: a read a write relies on, noted as what it found (design-agreed-2026-12-05 section 2b-2;
// kernel-app-agreed-2026-12-10 section 3: "its version was x"): the query Keys(Lo, Hi, Limit,
// Reverse) — of the writer's own set (Own) or of the chain area (Source: ChainSource; any other
// Source is an error at the commit: no instance reads another) — and Got, the keys it answered, in the order answered: each a fact's key
// `v ‖ name ‖ 0 ‖ version`, a name and a version (none: nothing was there). A read by name of the
// newest version (Reverse, Limit 1, inside the fact) is "its newest version was x" or "there was
// none"; a range or prefix read is the names and versions it returned. At the commit the same Keys
// are read again from the committed state; another list of keys refuses the write (ErrRefused): a
// new name under it, a newer version of a name it returned, a name gone. A version of a fact never
// changes once written, so its value is not compared. A single key's read (Key) is the range
// [k, k‖0x00) with Limit 1. A read of the chain area must lie inside one fact (FactOf; else
// ErrNotOneFact): it is held by that fact. An own read may be of any keys: the writer's own set lock
// holds it.
type Range struct {
	Own     bool // a read of the writer's own set (Source empty)
	Source  string
	Lo, Hi  []byte // Hi nil: no upper bound
	Limit   int    // 0: all
	Reverse bool
	Got     [][]byte // the keys the read answered, in order
}

// Found: the keys of a Keys answer, in order (what a read is noted by).
func Found(rows []KV) [][]byte {
	out := make([][]byte, len(rows))
	for i, r := range rows {
		out[i] = append([]byte(nil), r.Key...)
	}
	return out
}

// Holds: rows, the same read made again, answer the keys the read found, in the same order.
func (r Range) Holds(rows []KV) bool {
	if len(rows) != len(r.Got) {
		return false
	}
	for i, x := range rows {
		if !bytes.Equal(x.Key, r.Got[i]) {
			return false
		}
	}
	return true
}

// KeyRange: the range a single key's read (Key) is: [k, k‖0x00), Limit 1; Got the key when it was
// there (ok), else none.
func KeyRange(source string, k []byte, ok bool) Range {
	r := Range{Source: source, Lo: append([]byte(nil), k...), Hi: append(append([]byte(nil), k...), 0), Limit: 1}
	if ok {
		r.Got = [][]byte{append([]byte(nil), k...)}
	}
	return r
}

// Writer is a set writer (Engine.Writer): a Store whose open batch can carry conditions — the chain's
// part and reads (its own, of other sources) — and the step it settles (step.go). Its Commit takes the commit lock of the
// writer's own set, then its holds (the package comment's FACTS: one per fact, sorted, each once; the
// step's facts exclusive), then checks every Range (read again from the committed
// state: its keys), then every chain condition, then SETTLES the step (Settle, after the newest
// committed `kernel/step`), and writes the set's writes, the settled step and the chain part in one
// synced write, or nothing (ErrRefused or ErrNotOneFact).
type Writer interface {
	Store
	// Chain adds p to the open batch (outside one: ErrNoBatch); called again, the parts add up.
	Chain(p ChainPart) error
	// Hold adds the reads rs to the open batch's conditions (outside one: ErrNoBatch).
	Hold(rs ...Range) error
	// Step: the one step the open batch settles at its commit (outside one: ErrNoBatch; a second:
	// ErrOneStep).
	Step(s Step) error
}

// ChainSource: the reserved source name of the chain area.
const ChainSource = "chain"

// Made: whether the set s reads holds an instance — a settled step, a `kernel/step` fact key
// (`v‖kernel/step‖0x00‖…`; kernel-app stage 4: an instance is its steps), as committed (a view: at
// its snapshot). One key read.
func Made(s Store) (bool, error) {
	lo := append([]byte("vkernel/step"), 0)
	hi := append([]byte("vkernel/step"), 1)
	kvs, err := s.Keys(lo, hi, 1, false)
	return len(kvs) > 0, err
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
	// Begin opens a batch (an open one is dropped).
	Begin() error
	// Rollback drops the open batch (none: nothing happens).
	Rollback() error
	// Commit writes the whole batch or nothing: nil, or an error. Synced when a key changes,
	// unsynced otherwise. No batch, or an empty one: nil.
	Commit() error

	// Key: the set's index key k as committed (a view: at its snapshot); never the open batch.
	Key(k []byte) (v []byte, ok bool, err error)
	// Keys: the set's index keys in [lo, hi) in key order (reverse: from the last), at most limit
	// (0: all); hi nil: no upper bound. As committed (a view: at its snapshot).
	Keys(lo, hi []byte, limit int, reverse bool) ([]KV, error)
	// PutKey sets k to v in the open batch.
	PutKey(k, v []byte) error
}

// View is a read-only store id whose keys stay at one snapshot of its set.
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
	Writer(set string) (Writer, error)
	// View: a view of set (its snapshot taken at its first key read).
	View(set string) (View, error)
	// Record: a host record's committed value.
	Record(key []byte) (value []byte, ok bool, err error)
	// PutRecords writes the records in one synced write.
	PutRecords(recs ...KV) error
	// DeleteRecords removes the records in one synced write (a key with no record: nothing).
	DeleteRecords(keys ...[]byte) error
	// ScanRecords calls fn for every host record whose key starts with prefix, in key order.
	ScanRecords(prefix []byte, fn func(key, value []byte) error) error
	// DeleteSet removes the set's memberships and keys (block bytes stay: nothing collects
	// unreferenced blocks in step 1): a scratch set, or a removed instance's.
	DeleteSet(set string) error
	// ChainView: a read-only view of the chain area: its keys, and the blocks it holds, at one
	// snapshot of the database as it is (taken at its first read).
	ChainView() (View, error)
	// ChainCommit writes p to the chain area alone, in one synced write, if every condition holds;
	// else ErrRefused (a *Refused) and nothing.
	ChainCommit(p ChainPart) error
	Close() error

	// The save index (the package comment's THE SAVE INDEX).

	// OnSave sets the report: fn is called once for every save that took a number, on the
	// committing goroutine, after its batch is written and before its number leaves flight, with
	// the save's number and its facts in order (Record set). Set it before the first write; nil:
	// nothing is called. fn must not block (the Pebble engine calls it while the save still holds
	// its facts). Reports of different saves may come in any order.
	OnSave(fn func(Save))
	// Low: the lowest number in flight, or the next number when none is. Every number below it is
	// decided: saved and reported, or failed.
	Low() uint64
	// Saves calls fn for each save in the index whose number is from or more, in number order, its
	// facts in put order (Record cid.Undef: an entry names the fact key, not its value); an error
	// from fn ends the scan and is returned. It reads the database as it is: a save at or above Low
	// may be there and is not decided yet.
	Saves(from uint64, fn func(Save) error) error
	// Holders: every set holding a name key for exactly name (a set that put a fact of that name,
	// Named names only), in key order; none: nil.
	Holders(name string) ([]string, error)
}

// SrvPrefix: the names of the requests made through the kernel's general service call
// (plan-host-events.md 9.2, `kernel/srv/<service>/<path>`). A set fact under it gets a name key.
const SrvPrefix = "kernel/srv/"

// ChainTxPrefix: the names of an instance's follow facts, `chain/tx/<txid hex>` (the chain app's
// fact: a BEEF of the transaction, or zeros). A set fact under it gets a name key, so the chain's
// messages find every instance following a transaction.
const ChainTxPrefix = "chain/tx/"

// ChainSpendPrefix: the names of an instance's proven spends, `chain/spend/<txid hex>.<vout>` (the
// chain app's fact: the spender's ID, or zeros). A set fact under it gets a name key, so a stale proof
// of the spender reaches every instance holding the spend.
const ChainSpendPrefix = "chain/spend/"

// Named: whether a set fact of this name gets a name key (Holders): a service request (SrvPrefix),
// a follow fact (ChainTxPrefix) or a proven spend (ChainSpendPrefix).
func Named(name string) bool {
	return strings.HasPrefix(name, SrvPrefix) || strings.HasPrefix(name, ChainTxPrefix) || strings.HasPrefix(name, ChainSpendPrefix)
}

// Fact: one entry of the save index, a fact version a save put.
type Fact struct {
	Chain   bool   // a chain fact (Source is ChainSource); else a set's fact (Source is the set)
	Source  string // the set's handle, or ChainSource
	Name    string
	Version []byte // the version bytes of its key `v ‖ name ‖ 0x00 ‖ version`
	// Record: in a report, the record the fact key points at (its value, a dag-cbor link; cid.Undef
	// when the value is no link). Saves leaves it cid.Undef.
	Record cid.Cid
}

// Save: one save's number and its facts, in put order.
type Save struct {
	Number uint64
	Facts  []Fact
}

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

// CheckRecordKey: a host record key is not empty and does not start with 'b', 'm', 'x', 'c' (the
// chain area), 'n' or 'w' (the save index's entries and name keys).
func CheckRecordKey(key []byte) error {
	if len(key) == 0 {
		return ErrNotRecord
	}
	switch key[0] {
	case 'b', 'm', 'x', 'c', 'n', 'w':
		return ErrNotRecord
	}
	return nil
}

// The facts' key layout (the package comment's FACTS; kernel-zig/src/index.zig Map.events): one
// parser for a set's keys and the chain area's.
const factTag = 'v'

// FactKey: the key of version `version` (8 bytes, big-endian: the chain's counter) of fact name.
func FactKey(name string, version uint64) []byte {
	k := make([]byte, 0, 1+len(name)+1+8)
	k = append(k, factTag)
	k = append(k, name...)
	k = append(k, 0)
	return binary.BigEndian.AppendUint64(k, version)
}

// FactPrefix: the keys of every version of one fact (exact) or of every fact a prefix starts.
func FactPrefix(name string, exact bool) []byte {
	k := append([]byte{factTag}, name...)
	if exact {
		k = append(k, 0)
	}
	return k
}

// ParseFactKey: a chain fact key's name and its 8-byte version.
func ParseFactKey(k []byte) (string, uint64, error) {
	if len(k) < 1+1+8 || k[0] != factTag || k[len(k)-9] != 0 {
		return "", 0, fmt.Errorf("store: not a fact key: %x", k)
	}
	return string(k[1 : len(k)-9]), binary.BigEndian.Uint64(k[len(k)-8:]), nil
}

// FactName: the fact a key is a version of (a name holds no 0x00 byte; the version may), or false.
func FactName(k []byte) (string, bool) {
	if len(k) < 3 || k[0] != factTag {
		return "", false
	}
	z := bytes.IndexByte(k[1:], 0)
	if z <= 0 {
		return "", false
	}
	return string(k[1 : 1+z]), true
}

// FactOf: the one fact a read lies inside — its Lo inside the fact's keys `v‖name‖0…`, and its Hi
// inside them too or their end `v‖name‖1` — or false (a read across facts, or unbounded).
func FactOf(r Range) (string, bool) {
	name, ok := FactName(r.Lo)
	if !ok || r.Hi == nil {
		return "", false
	}
	p := FactPrefix(name, true)
	end := append(FactPrefix(name, false), 1)
	if bytes.HasPrefix(r.Hi, p) || bytes.Equal(r.Hi, end) {
		return name, true
	}
	return "", false
}

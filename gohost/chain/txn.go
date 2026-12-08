package chain

import (
	"bytes"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/ipfs/go-cid"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/store"
)

// txn: one read of the chain area (a chain view: one snapshot) and the chain part being made from it.
// Reads see the part's own writes. Every fact it writes is conditioned on what the snapshot held: the
// version read is still the latest (its key still holds that record, the next version is absent), so
// the store refuses the part if any fact it changes was changed since.
//
// A txn of the service's own write (guard: Service.write) also relies on EVERY read it decides from
// (design-agreed-2026-12-05 section 2b): each fact it reads is pinned as rely pins it, and each range it
// scans (latestUnder, spenders) is held as a read of the chain area (reads, given to ChainCommit). An
// instance's commit races it on the same keys; whichever lands first, the other is refused and made
// again from a fresh read.
type txn struct {
	v    store.View
	part store.ChainPart

	guard bool          // the service's own write: every read is a condition
	reads []store.Range // the ranges of the chain area it scanned (guard)

	facts   map[string]*factState // the facts read or written, by name
	blocks  map[string][]byte     // blocks put (by CID bytes)
	spends  map[string]struct{}   // spends index keys put
	written []string              // the names written, in order
	order   map[string]bool       // names in written

	changed   []chainhash.Hash // transactions whose status changed, in order (settle)
	broadcast []Handoff        // transactions to hand to the broadcaster after the save, in order
	bcast     map[chainhash.Hash]bool
}

// factState: a fact as the txn knows it: the base version read from the snapshot and its record
// CID, and the versions written on top.
type factState struct {
	base    uint64
	baseCID []byte // the value at the base version (nil: none)
	latest  *Record
	wrote   uint64 // versions written by this txn
	pinned  bool   // conditioned on (rely or a write)
}

// rely: the part relies on the fact as read: its latest version still the latest, holding the same
// record (or still none). → the latest as read.
func (t *txn) rely(name string) (*Record, error) {
	f, err := t.state(name)
	if err != nil {
		return nil, err
	}
	t.pin(name, f)
	return f.latest, nil
}

// pin: the part relies on the fact's base version (read, not yet written) still being the latest.
func (t *txn) pin(name string, f *factState) {
	if !f.pinned && f.wrote == 0 {
		f.pinned = true
		if f.base > 0 {
			t.part.Conds = append(t.part.Conds, store.Cond{Key: FactKey(name, f.base), Want: f.baseCID})
		}
		t.part.Conds = append(t.part.Conds, store.Cond{Key: FactKey(name, f.base+1), Absent: true})
	}
}

// scanned: a range of the chain area read (as answered: rows), held when the txn guards its reads.
func (t *txn) scanned(lo, hi []byte, rows []store.KV) {
	if t.guard {
		t.reads = append(t.reads, store.Range{Source: store.ChainSource, Lo: lo, Hi: hi, Digest: store.Digest(rows)})
	}
}

// Handoff: a transaction for the broadcaster, at the version of its status fact that asked for it.
type Handoff struct {
	Txid    chainhash.Hash
	Version uint64
}

// wantBroadcast: the transaction is handed to the broadcaster after the save, at version.
func (t *txn) wantBroadcast(txid chainhash.Hash, version uint64) {
	if !t.bcast[txid] {
		t.bcast[txid] = true
		t.broadcast = append(t.broadcast, Handoff{txid, version})
	}
}

func newTxn(e store.Engine) (*txn, error) {
	v, err := e.ChainView()
	if err != nil {
		return nil, err
	}
	return &txn{v: v, facts: map[string]*factState{}, blocks: map[string][]byte{}, spends: map[string]struct{}{},
		order: map[string]bool{}, bcast: map[chainhash.Hash]bool{}}, nil
}

func (t *txn) close() { t.v.Close() }

// readRecord: the record a fact key's value names.
func (t *txn) readRecord(name string, version uint64, val []byte) (*Record, error) {
	cv, err := dagcbor.Decode(val)
	if err != nil {
		return nil, fmt.Errorf("chain: the value of %s#%d: %w", name, version, err)
	}
	c, ok := cv.(cid.Cid)
	if !ok {
		return nil, fmt.Errorf("chain: the value of %s#%d is no CID", name, version)
	}
	b, ok, err := t.get(c)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("chain: the record of %s#%d (%s) is not held", name, version, c)
	}
	m, err := dagcbor.Map(b)
	if err != nil {
		return nil, fmt.Errorf("chain: the record of %s#%d: %w", name, version, err)
	}
	return &Record{Name: name, Version: version, CID: c, Fields: m}, nil
}

// get: a block the chain holds (the part's own first).
func (t *txn) get(c cid.Cid) ([]byte, bool, error) {
	if b, ok := t.blocks[string(c.Bytes())]; ok {
		return b, true, nil
	}
	return t.v.Get(c.Bytes())
}

// state: the fact's state, read from the snapshot at first use.
func (t *txn) state(name string) (*factState, error) {
	if f := t.facts[name]; f != nil {
		return f, nil
	}
	p := factPrefix(name, true)
	rows, err := t.v.Keys(p, succ(p), 1, true)
	if err != nil {
		return nil, err
	}
	f := &factState{}
	if len(rows) == 1 {
		_, ver, err := parseFactKey(rows[0].Key)
		if err != nil {
			return nil, err
		}
		r, err := t.readRecord(name, ver, rows[0].Value)
		if err != nil {
			return nil, err
		}
		f.base, f.baseCID, f.latest = ver, rows[0].Value, r
	}
	t.facts[name] = f
	if t.guard {
		t.pin(name, f)
	}
	return f, nil
}

// latest: the latest version of a fact, or nil.
func (t *txn) latest(name string) (*Record, error) {
	f, err := t.state(name)
	if err != nil {
		return nil, err
	}
	return f.latest, nil
}

// latestUnder: the latest version of every fact a prefix starts, in name order.
func (t *txn) latestUnder(prefix string) ([]*Record, error) {
	p := factPrefix(prefix, false)
	rows, err := t.v.Keys(p, succ(p), 0, false)
	if err != nil {
		return nil, err
	}
	t.scanned(p, succ(p), rows)
	names := map[string]bool{}
	for _, r := range rows {
		n, _, err := parseFactKey(r.Key)
		if err != nil {
			return nil, err
		}
		names[n] = true
	}
	for n, f := range t.facts {
		if f.latest != nil && strings.HasPrefix(n, prefix) {
			names[n] = true
		}
	}
	sorted := make([]string, 0, len(names))
	for n := range names {
		sorted = append(sorted, n)
	}
	sort.Strings(sorted)
	out := make([]*Record, 0, len(sorted))
	for _, n := range sorted {
		r, err := t.latest(n)
		if err != nil {
			return nil, err
		}
		if r != nil {
			out = append(out, r)
		}
	}
	return out, nil
}

// emit: a new version of the fact, unless its latest says the same: → whether written.
func (t *txn) emit(name string, fields map[string]any) (bool, error) {
	f, err := t.state(name)
	if err != nil {
		return false, err
	}
	if f.latest != nil && same(f.latest.Fields, fields) {
		return false, nil
	}
	c, b := record(name, fields)
	val := dagcbor.MustEncode(c)
	next := f.base + f.wrote + 1
	if f.wrote == 0 && !f.pinned {
		f.pinned = true
		if f.base > 0 {
			t.part.Conds = append(t.part.Conds, store.Cond{Key: FactKey(name, f.base), Want: f.baseCID})
		}
		// The first version this part writes: absent, or already this very record (the same write
		// made by a commit that raced this one: an idempotent restatement).
		t.part.Conds = append(t.part.Conds, store.Cond{Key: FactKey(name, next), Absent: true, Want: val})
	} else if f.wrote > 0 {
		t.part.Conds = append(t.part.Conds, store.Cond{Key: FactKey(name, next), Absent: true})
	}
	t.part.Puts = append(t.part.Puts, store.KV{Key: FactKey(name, next), Value: val})
	t.putBlock(c, b)
	m, err := dagcbor.Map(b)
	if err != nil {
		return false, err
	}
	f.wrote++
	f.latest = &Record{Name: name, Version: next, CID: c, Fields: m}
	if !t.order[name] {
		t.order[name] = true
		t.written = append(t.written, name)
	}
	return true, nil
}

// putBlock: a block into the chain area.
func (t *txn) putBlock(c cid.Cid, b []byte) {
	k := string(c.Bytes())
	if _, ok := t.blocks[k]; ok {
		return
	}
	t.blocks[k] = b
	t.part.Blocks = append(t.part.Blocks, store.KV{Key: c.Bytes(), Value: b})
}

// putSpend: spender spends txid:vout (the spends index).
func (t *txn) putSpend(txid chainhash.Hash, vout uint32, spender chainhash.Hash) {
	k := spendKey(txid, vout, spender)
	if _, ok := t.spends[string(k)]; ok {
		return
	}
	t.spends[string(k)] = struct{}{}
	t.part.Puts = append(t.part.Puts, store.KV{Key: k, Value: []byte{}})
}

// spenders: the transactions the index says spend keys under p (an outpoint, or a txid: every
// output of it), the part's own included; once each, in txid byte order.
func (t *txn) spenders(p []byte) ([]chainhash.Hash, error) {
	full := append([]byte{tagSpends}, p...)
	rows, err := t.v.Keys(full, succ(full), 0, false)
	if err != nil {
		return nil, err
	}
	t.scanned(full, succ(full), rows)
	seen := map[chainhash.Hash]bool{}
	var out []chainhash.Hash
	add := func(k []byte) {
		var h chainhash.Hash
		copy(h[:], k[len(k)-32:])
		if !seen[h] {
			seen[h] = true
			out = append(out, h)
		}
	}
	for _, r := range rows {
		add(r.Key)
	}
	for k := range t.spends {
		if bytes.HasPrefix([]byte(k), full) {
			add([]byte(k))
		}
	}
	sort.Slice(out, func(i, j int) bool { return bytes.Compare(out[i][:], out[j][:]) < 0 })
	return out, nil
}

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

// errRetry: the part was refused because the chain moved under it; made again from a fresh read.
var errRetry = errors.New("chain: the chain moved; read again")

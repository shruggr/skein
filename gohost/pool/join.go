package pool

import (
	"bytes"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/ipfs/go-cid"

	"github.com/shruggr/skein/gohost/store"
)

// The kernel store's two chain halves on the host: the one read of another source
// (skein_store.source) and the commit carrying the chain module's part (skein_store.chain_part,
// commit -3).

// source: Peers.Source — a view of the committed state of the chain (store.ChainSource) or
// of an instance by its handle; nil when no instance has that handle (no `log`).
func (p *Pool) source(name string) (store.View, error) {
	v, err := store.Source(p.cfg.Store, name)
	if err != nil {
		return nil, err
	}
	if name == store.ChainSource {
		return v, nil
	}
	if _, ok, err := v.Pointer("log"); err != nil || !ok {
		v.Close()
		return nil, err
	}
	return v, nil
}

// Errors of a batch that carries a chain part (the commit answers -1: a fault, not the chain's word).
var (
	// ErrNoChain: a batch carries a chain part on a pool with no chain.
	ErrNoChain = errors.New("pool: this host has no chain")
	// ErrTxNotLogged: a batch carries a chain part and does not move log (the chain's part goes only
	// with the write of an entry).
	ErrTxNotLogged = errors.New("pool: a batch carries a chain part and does not move log")
	// ErrPartNamed: a second chain part on one batch.
	ErrPartNamed = errors.New("pool: a batch carries one chain part")
)

// joined: a writer's store id as the kernel holds it. A batch that carries the chain module's part
// (skein_store.chain_part) is committed with it — the part turned into the store's conditions
// (Config.Chain.Part) — or not at all: one write (a COMMIT's), and a lost condition is the
// store's (ErrRefused: the kernel's -3; nothing of the batch written, its blocks included).
type joined struct {
	store.Store
	c     *call
	part  []byte        // the chain part the open batch carries
	moved bool          // the open batch moves `log` to a new entry (a COMMIT's write)
	reads []store.Range // the CHECK's reads (the instance's own keys, other sources): conditions of the write that moves `log`
	// threads: the open batch's `kernel/thread/<T>` facts (ThreadFacts), each its version and T —
	// once saved, owed a due call in this job (call.owed, call.followOn).
	threads []stated
}

// stated: a `kernel/thread/<T>` fact of a batch: its version (tick ‖ i) and T.
type stated struct {
	version []byte
	thread  cid.Cid
}

func (j *joined) reset() { j.part, j.moved, j.threads = nil, false, nil }

// PutKey: the key into the open batch; a `kernel/thread/<T>` fact key noted (stated).
func (j *joined) PutKey(k, v []byte) error {
	if err := j.Store.PutKey(k, v); err != nil {
		return err
	}
	name, ok := store.FactName(k)
	if !ok || !strings.HasPrefix(name, ThreadFacts) {
		return nil
	}
	t, err := cid.Decode(strings.TrimPrefix(name, ThreadFacts))
	if err != nil {
		return fmt.Errorf("pool: a thread fact that names no thread: %q", name)
	}
	j.threads = append(j.threads, stated{version: append([]byte(nil), k[1+len(name)+1:]...), thread: t})
	return nil
}

// saved: the batch's thread facts, now saved, owed their due calls in this job, in the order stated
// (their versions: the kernel puts a batch's keys in no set order).
func (j *joined) saved(ts []stated) {
	sort.SliceStable(ts, func(a, b int) bool { return bytes.Compare(ts[a].version, ts[b].version) < 0 })
	for _, t := range ts {
		j.c.owed = append(j.c.owed, t.thread)
	}
}

func (j *joined) Begin() error    { j.reset(); return j.Store.Begin() }
func (j *joined) Rollback() error { j.reset(); return j.Store.Rollback() }

func (j *joined) SetPointer(name string, cid, expected []byte) error {
	if err := j.Store.SetPointer(name, cid, expected); err != nil {
		return err
	}
	// Only a write that saves an entry moves `log` (a COMMIT's); a due call's write moves no pointer
	// (its guard is the latest kernel/step, held), carries no chain part and takes none of the
	// CHECK's reads.
	if name == "log" && !bytes.Equal(cid, expected) {
		j.moved = true
	}
	return nil
}

// Hold: store.Conditional — reads of other sources the open batch relies on (the kernel's own,
// noted in this frame).
func (j *joined) Hold(rs ...store.Range) error {
	c, ok := j.Store.(store.Conditional)
	if !ok {
		return fmt.Errorf("pool: the store %T holds no conditions", j.Store)
	}
	return c.Hold(rs...)
}

// Chain: store.Conditional.
func (j *joined) Chain(p store.ChainPart) error {
	c, ok := j.Store.(store.Conditional)
	if !ok {
		return fmt.Errorf("pool: the store %T takes no chain part", j.Store)
	}
	return c.Chain(p)
}

// ChainPart: kernel.ChainPartTaker — the chain module's part of the open batch.
func (j *joined) ChainPart(b []byte) error {
	if j.part != nil {
		return ErrPartNamed
	}
	j.part = append([]byte(nil), b...)
	return nil
}

// Commit: the batch; when it moves `log` (a COMMIT's write: the entry and its commit step), with the CHECK's
// reads as conditions; with the chain's part, as the store's conditions, when it carries one. What it
// saved, the chain's facts among them, the store reports (store.Engine.OnSave).
func (j *joined) Commit() error {
	part, moved, ts := j.part, j.moved, j.threads
	j.reset()
	drop := func(err error) error {
		j.Store.Rollback()
		return err
	}
	if moved && len(j.reads) > 0 {
		if err := j.Hold(j.reads...); err != nil {
			return drop(err)
		}
		j.reads = nil
	}
	commit := func() error {
		if err := j.Store.Commit(); err != nil {
			return err
		}
		j.saved(ts)
		return nil
	}
	if part == nil {
		return commit()
	}
	ch := j.c.p.cfg.Chain
	switch {
	case ch == nil:
		return drop(ErrNoChain)
	case !moved:
		return drop(ErrTxNotLogged)
	}
	cp, err := ch.Part(part)
	if err != nil {
		return drop(err)
	}
	if err := j.Chain(cp); err != nil {
		return drop(err)
	}
	return commit()
}

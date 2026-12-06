package pool

import (
	"bytes"
	"errors"
	"fmt"

	"github.com/shruggr/skein/gohost/store"
)

// The chain slice's two host halves of the kernel's store (plan-chain-slice-answers.md, boundary
// 1-3): the one read (skein_store.source) and the commit that names a transaction
// (skein_store.chain_tx, commit -3).

// source: Peers.Source — a view of the committed, synced state of the chain (store.ChainSource) or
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

// Errors of a batch that names a transaction (the commit answers -1: a fault, not the chain's word).
var (
	// ErrNoChain: a batch names a transaction on a pool with no chain service.
	ErrNoChain = errors.New("pool: this host has no chain service")
	// ErrTxNotLogged: a batch names a transaction and does not move `log` (the chain's part goes only
	// with the write of an entry).
	ErrTxNotLogged = errors.New("pool: a batch names a transaction and does not move log")
	// ErrTxNamed: a second transaction named on one batch.
	ErrTxNamed = errors.New("pool: a batch names one transaction")
	// ErrNoBeef: the BEEF block a batch names is not in it.
	ErrNoBeef = errors.New("pool: the BEEF block the batch names is not there")
)

// joined: a writer's store id as the kernel holds it. A batch that names a transaction (ChainTx)
// is committed with the chain's part (Config.Chain.Join, from the BEEF block named, read from the
// batch) or not at all: one write (a COMMIT's write 1), and the chain's refusal is the store's
// (ErrRefused: the kernel's -3; nothing of the batch written, its blocks included).
type joined struct {
	store.Store
	c     *call
	tx    []byte        // the BEEF block's CID the open batch names
	moved bool          // the open batch moves `log` to a new entry (a COMMIT's write 1)
	reads []store.Range // the CHECK's reads (the instance's own keys, other sources): conditions of the write that moves `log`
}

func (j *joined) reset() { j.tx, j.moved = nil, false }

func (j *joined) Begin() error    { j.reset(); return j.Store.Begin() }
func (j *joined) Rollback() error { j.reset(); return j.Store.Rollback() }

func (j *joined) SetPointer(name string, cid, expected []byte) error {
	if err := j.Store.SetPointer(name, cid, expected); err != nil {
		return err
	}
	// Only a write that saves an entry moves `log` (write 1); an entry's processing (write 2, design
	// 2c) moves `cursor`, names no transaction and takes none of the CHECK's reads.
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

// ChainTx: kernel.ChainTxNamer — the transaction the open batch commits to the chain.
func (j *joined) ChainTx(cid []byte) error {
	if j.tx != nil && !bytes.Equal(j.tx, cid) {
		return ErrTxNamed
	}
	j.tx = append([]byte(nil), cid...)
	return nil
}

// Commit: the batch; when it moves `log` (a COMMIT's write 1: the entry alone), with the CHECK's
// reads as conditions; with the chain's part when it names a transaction.
func (j *joined) Commit() error {
	tx, moved := j.tx, j.moved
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
	if tx == nil {
		return j.Store.Commit()
	}
	ch := j.c.p.cfg.Chain
	switch {
	case ch == nil:
		return drop(ErrNoChain)
	case !moved:
		return drop(ErrTxNotLogged)
	}
	beef, ok, err := j.Store.Get(tx)
	if err != nil {
		return drop(err)
	}
	if !ok {
		return drop(ErrNoBeef)
	}
	part, saved, err := ch.Join(j.c.ctx, beef)
	if err != nil {
		return drop(err)
	}
	if err := j.Chain(part); err != nil {
		return drop(err)
	}
	if err := j.Store.Commit(); err != nil {
		return err
	}
	saved()
	return nil
}

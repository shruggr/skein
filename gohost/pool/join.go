package pool

import (
	"fmt"

	"github.com/shruggr/skein/gohost/store"
)

// The kernel store's two chain halves on the host: the one read of another source
// (skein_store.source) and the commit carrying the chain's half of the CHECK it follows (kernel.Reply.Chain,
// commit -3).

// source: Peers.Source — a view of the committed state of the chain (store.ChainSource) or
// of an instance by its handle; nil when no instance has that handle (no settled step: store.Made).
func (p *Pool) source(name string) (store.View, error) {
	v, err := store.Source(p.cfg.Store, name)
	if err != nil {
		return nil, err
	}
	if name == store.ChainSource {
		return v, nil
	}
	if ok, err := store.Made(v); err != nil || !ok {
		v.Close()
		return nil, err
	}
	return v, nil
}

// joined: a writer's store id as the kernel holds it. THE HALF RIDING THE COMMIT (kernel-app section
// 6): the chain's half a CHECK's `chain.check` worked out (kernel.Reply.Chain: the records it would
// write and the versions it read, as the store's conditions) is added to the write of that request's
// admitting step — the COMMIT's one write — which lands with it or not at all; a lost condition is
// the store's (ErrRefused: the kernel's -3, `again`: the CHECK runs again, a fresh half; nothing of
// the batch written, its blocks included).
type joined struct {
	store.Store
	c *call
	// admitting: the kernel is answering a COMMIT frame (Writer.commit): its one write is the
	// admitting step's (kernel-app stage 4: a COMMIT runs no other step).
	admitting bool
	reads     []store.Range    // the CHECK's reads (the instance's own keys, other sources): conditions of the admitting write
	half      *store.ChainPart // the CHECK's chain half (kernel.Reply.Chain): the admitting write's, with it
}

// Step: store.Conditional — the step the batch settles.
func (j *joined) Step(s store.Step) error {
	c, ok := j.Store.(store.Conditional)
	if !ok {
		return fmt.Errorf("pool: the store %T settles no step", j.Store)
	}
	return c.Step(s)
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

// Commit: the batch; when it is a COMMIT's (the admitting step), with the CHECK's reads as
// conditions and the CHECK's chain half, when it has one. A due call's write takes neither. What it
// saved, the chain's facts among them, the store reports (store.Engine.OnSave).
func (j *joined) Commit() error {
	moved := j.admitting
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
	if moved && j.half != nil {
		h := *j.half
		j.half = nil
		if err := j.Chain(h); err != nil {
			return drop(err)
		}
	}
	return j.Store.Commit()
}

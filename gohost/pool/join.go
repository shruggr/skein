package pool

import (
	"fmt"
	"strings"

	"github.com/ipfs/go-cid"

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
	// threads: the `kernel/thread/<T>` facts (ThreadFacts) of the step the open batch settles, in
	// the order of their places (its own thread at place 0, then its markers) — once saved, owed a
	// due call in this job (call.owed, call.followOn).
	threads []cid.Cid
}

func (j *joined) reset() { j.threads = nil }

// Step: store.Conditional — the step the batch settles; its thread facts noted (threads).
func (j *joined) Step(s store.Step) error {
	c, ok := j.Store.(store.Conditional)
	if !ok {
		return fmt.Errorf("pool: the store %T settles no step", j.Store)
	}
	ts := []cid.Cid{s.Thread}
	for _, f := range s.Facts {
		if !strings.HasPrefix(f.Name, ThreadFacts) {
			continue
		}
		t, err := cid.Decode(strings.TrimPrefix(f.Name, ThreadFacts))
		if err != nil {
			return fmt.Errorf("pool: a thread fact that names no thread: %q", f.Name)
		}
		ts = append(ts, t)
	}
	if err := c.Step(s); err != nil {
		return err
	}
	j.threads = ts
	return nil
}

// saved: the step's thread facts, now saved, owed their due calls in this job, in place order.
func (j *joined) saved(ts []cid.Cid) { j.c.owed = append(j.c.owed, ts...) }

func (j *joined) Begin() error    { j.reset(); return j.Store.Begin() }
func (j *joined) Rollback() error { j.reset(); return j.Store.Rollback() }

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
	moved, ts := j.admitting, j.threads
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
	if moved && j.half != nil {
		h := *j.half
		j.half = nil
		if err := j.Chain(h); err != nil {
			return drop(err)
		}
	}
	if err := j.Store.Commit(); err != nil {
		return err
	}
	j.saved(ts)
	return nil
}

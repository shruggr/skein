package pool

import (
	"context"
	"errors"
	"fmt"

	"github.com/ipfs/go-cid"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/kernel"
	"github.com/shruggr/skein/gohost/store"
)

// call: one open of one borrowed kernel.
type call struct {
	p      *Pool
	ctx    context.Context
	handle string
	k      *kernel.Kernel
	nested bool
	writer bool
	at     []byte
	view   store.View // the store view a view call's kernel reads (closed after it)
	asker  *Asker
	notes  []Notice
	done   bool
	reopen func(*call) error // a writer's open, for a fresh writer after a failed save
}

// peers: what the kernel reaches while this call runs. The Notify closure only collects.
func (c *call) peers() kernel.Peers {
	p := c.p
	var ps kernel.Peers
	if p.cfg.Wallet != nil {
		ps.Wallet = func(frame []byte) ([]byte, error) { return p.cfg.Wallet(c.ctx, c.handle, frame), nil }
	}
	if c.asker != nil {
		a := c.asker
		ps.Chain = func(v []byte) ([]byte, error) {
			a.live = true
			defer func() { a.live = false }()
			return p.cfg.Chain(c.ctx, a, v)
		}
	}
	ps.Notify = func(op string, v []byte) {
		switch op {
		case "say":
			p.log.Debug(string(v), "handle", c.handle)
		case "emit", "answered":
			c.notes = append(c.notes, Notice{Op: op, V: v})
		default:
			p.log.Warn("pool: a notice of an unknown kind", "handle", c.handle, "op", op)
		}
	}
	return ps
}

// flush: the notices of the frame just ended, to the sink.
func (c *call) flush() {
	if len(c.notes) == 0 {
		return
	}
	ns := c.notes
	c.notes = nil
	if !c.writer {
		c.p.log.Warn("pool: a view raised notices", "handle", c.handle, "count", len(ns))
	}
	if c.p.cfg.Notices != nil {
		c.p.cfg.Notices(c.handle, ns)
	}
}

// ready: the call may start a frame.
func (c *call) ready() error {
	if c.done {
		return ErrDone
	}
	return c.ctx.Err()
}

// frame: one frame; its notices to the sink whatever it answered. always: run even if ctx is done
// (housekeeping inside a turn already held).
func (c *call) frame(always bool, f func() (kernel.Reply, error)) (kernel.Reply, error) {
	if c.done {
		return kernel.Reply{}, ErrDone
	}
	if !always {
		if err := c.ctx.Err(); err != nil {
			return kernel.Reply{}, err
		}
	}
	r, err := f()
	c.failed(r.Failed != nil, err)
	c.flush()
	return r, err
}

// failed: after a WRITER frame that answered K2's `failed` or whose kernel died, one `failed`
// notice after that frame's own: the kernel may have discarded emits of saves that did commit
// (kernel-zig/src/scheduler.zig kick: the whole outbox is dropped when a later save of the same
// kick fails, and a dead kernel's outbox is gone), so a consumer must not rely on having seen them.
func (c *call) failed(answered bool, err error) {
	if c.writer && (answered || errors.Is(err, kernel.ErrDead)) {
		c.notes = append(c.notes, Notice{Op: "failed"})
	}
}

// fresh: close this kernel and open a fresh writer (a new store id) on it — or on another kernel
// when this one died.
func (c *call) fresh() error {
	if err := c.k.Close(); err != nil {
		c.p.giveBack(c.k, false)
		k, berr := c.p.borrow()
		if berr != nil {
			c.k = nil
			return berr
		}
		c.k = k
	}
	return c.reopen(c)
}

// ------------------------------------------------------------------ Call: a view

// Call: a kernel opened as a VIEW, valid only inside the function it was given to.
type Call struct{ c *call }

// Handle: the instance viewed.
func (v *Call) Handle() string { return v.c.handle }

// At: the state record's CID the view is at (the set's durable state).
func (v *Call) At() []byte { return v.c.at }

// Check: CHECK of an arrival: {refused} | {ready} | {read} | {handoff}.
func (v *Call) Check(arrival any) (kernel.Reply, error) {
	return v.c.frame(false, func() (kernel.Reply, error) { return v.c.k.Check(arrival) })
}

// Op: any skein_call op (head, get, events, delivered, routes, call, …); a write answers "a view
// writes nothing".
func (v *Call) Op(op string, val any) (kernel.Reply, error) {
	return v.c.frame(false, func() (kernel.Reply, error) { return v.c.k.Op(op, val) })
}

// ------------------------------------------------------------------ Writer: a job's kernel

// Writer: a kernel opened as an instance's WRITER (or the header holder) inside its turn, valid
// only inside the function it was given to.
type Writer struct{ c *call }

// Handle: the instance written (store.ChainSet for the header holder).
func (w *Writer) Handle() string { return w.c.handle }

// Check: CHECK of an arrival on the writer (an event's check inside its job, A4 (c)).
func (w *Writer) Check(arrival any) (kernel.Reply, error) {
	return w.c.frame(false, func() (kernel.Reply, error) { return w.c.k.Check(arrival) })
}

// Op: a skein_call op other than commit, start, drain, restore (those are Commit's and Recover's).
func (w *Writer) Op(op string, val any) (kernel.Reply, error) {
	switch op {
	case "commit", "start", "drain", "restore":
		return kernel.Reply{}, fmt.Errorf("pool: Writer.Op(%q): not here (Commit, Recover)", op)
	}
	return w.c.frame(false, func() (kernel.Reply, error) { return w.c.k.Op(op, val) })
}

// Committed: the outcome of Writer.Commit.
type Committed struct {
	// Reply: the COMMIT's answer: {ok: {committed: …}} or {ok: {refused: …}} (503 ERR_HALTED among
	// them), a frame error for an invalid READY, or — with Appended — the failed frame.
	Reply kernel.Reply
	// Appended (defined): K2 ERR_APPENDED — the entry is in the log (committed), its processing was
	// not saved by this COMMIT, and its answer is not known. Never commit that READY again.
	Appended cid.Cid
}

// Commit: COMMIT of the READY a check made. On K2 ERR_NOT_APPENDED (nothing of it in the log) the
// same READY is committed once more on a fresh writer; failing again: ErrNotAppended. On K2
// ERR_APPENDED the READY is never committed again: Committed.Appended is set and the entry is
// processed at once by one Drain on a fresh writer (if that fails, its error is returned with
// Appended still set; the next writer or the next start processes the entry).
func (w *Writer) Commit(ready dagcbor.Raw) (Committed, error) {
	c := w.c
	if c.reopen == nil {
		return Committed{}, errors.New("pool: Commit on the header holder")
	}
	r, err := c.frame(false, func() (kernel.Reply, error) { return c.k.Commit(ready) })
	if err != nil {
		return Committed{}, err
	}
	if r.Failed != nil && r.Failed.Code == kernel.FailedNotAppended {
		first := r.Error
		if err := c.ctx.Err(); err != nil {
			return Committed{}, errors.Join(fmt.Errorf("%w: %s", ErrNotAppended, first), c.fresh(), err)
		}
		c.p.log.Warn("pool: a commit was not appended; once more on a fresh writer", "handle", c.handle, "error", first)
		if err := c.fresh(); err != nil {
			return Committed{}, err
		}
		r, err = c.frame(false, func() (kernel.Reply, error) { return c.k.Commit(ready) })
		if err != nil {
			return Committed{}, err
		}
		if r.Failed != nil && r.Failed.Code == kernel.FailedNotAppended {
			return Committed{}, errors.Join(fmt.Errorf("%w: %s, then %s", ErrNotAppended, first, r.Error), c.fresh())
		}
	}
	if r.Failed != nil && r.Failed.Code == kernel.FailedAppended {
		out := Committed{Reply: r, Appended: r.Failed.Entry}
		c.p.log.Warn("pool: a commit appended its entry and did not save its processing; draining it", "handle", c.handle, "entry", r.Failed.Entry, "error", r.Error)
		if err := c.fresh(); err != nil {
			return out, err
		}
		d, err := c.frame(true, c.k.Drain)
		if err != nil {
			return out, err
		}
		if d.Error != "" {
			return out, errors.Join(fmt.Errorf("pool: the drain after ERR_APPENDED: %s", d.Error), c.fresh())
		}
		return out, nil
	}
	if r.Failed != nil {
		return Committed{}, errors.Join(fmt.Errorf("pool: a commit failed with %q: %s", r.Failed.Code, r.Error), c.fresh())
	}
	return Committed{Reply: r}, nil
}

// ------------------------------------------------------------------ Asker: borrowing while answering

// Asker: the instance whose kernel is waiting in a chain request; valid while that request runs.
type Asker struct {
	c    *call
	live bool // its request is running
	busy bool // a nested view of it is running
}

// Handle: the requesting instance (the watcher, for H6).
func (a *Asker) Handle() string { return a.c.handle }

// View runs fn on a kernel opened as a VIEW of handle — a NESTED borrow: an idle kernel or a new
// one, no slot, never waits. That kernel has no chain peer, so nesting stops here.
func (a *Asker) View(ctx context.Context, handle string, fn func(c *Call) error) error {
	if !a.live || a.c.done {
		return ErrDone
	}
	if a.busy {
		return ErrNested
	}
	a.busy = true
	defer func() { a.busy = false }()
	p := a.c.p
	p.nested.Add(1)
	return p.with(ctx, handle, true, false, p.openView(handle), func(c *call) error { return fn(&Call{c}) })
}

package pool

import (
	"context"
	"errors"
	"fmt"
	"time"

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
	writer bool
	view   store.View // the store view a view call's kernel reads (closed after it)
	done   bool
	reopen func(*call) error // a writer's open, for a fresh writer after a failed save
	join   *joined           // a writer's store id (openWriter)
	// owed: the threads this job's saved writes stated `kernel/thread/<T>` for, not yet given their
	// due call (followOn), first in first out.
	owed []cid.Cid
}

// peers: what the kernel reaches while this call runs. Notify: `say` logged (`panic` kills the
// kernel, kernel.peerNotify); the kernel hands the host no fact (the store reports every save).
func (c *call) peers() kernel.Peers {
	p := c.p
	var ps kernel.Peers
	if p.cfg.Wallet != nil {
		ps.Wallet = func(frame []byte) ([]byte, error) { return p.cfg.Wallet(c.ctx, c.handle, frame), nil }
	}
	if p.cfg.Chain != nil {
		ps.Chain = p.cfg.Chain.Read
	}
	ps.Source = p.source
	ps.Notify = func(op string, v []byte) {
		switch op {
		case "say":
			p.log.Debug(string(v), "handle", c.handle)
		default:
			p.log.Warn("pool: a notice of an unknown kind", "handle", c.handle, "op", op)
		}
	}
	return ps
}

// ready: the call may start a frame.
func (c *call) ready() error {
	if c.done {
		return ErrDone
	}
	return c.ctx.Err()
}

// frame: one frame. always: run even if ctx is done (housekeeping inside a turn already held).
func (c *call) frame(always bool, f func() (kernel.Reply, error)) (kernel.Reply, error) {
	if c.done {
		return kernel.Reply{}, ErrDone
	}
	if !always {
		if err := c.ctx.Err(); err != nil {
			return kernel.Reply{}, err
		}
	}
	return f()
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

// due: the kernel's `due` op for thread on this writer: its one next step in a write of its own,
// when it is due; else nothing written. at: the host's clock for this call (kernel-app stage 4: the
// step's `at` and its clock). always: as frame's. A failed write: an error, the writer made fresh.
func (c *call) due(thread cid.Cid, at time.Time, always bool) (DueOut, error) {
	var out DueOut
	r, err := c.frame(always, func() (kernel.Reply, error) {
		return c.k.Op("due", map[string]any{"thread": thread, "time": Stamp(at)})
	})
	if err != nil {
		return out, err
	}
	if r.Failed != nil {
		return out, errors.Join(fmt.Errorf("pool: a due call failed with %q: %s", r.Failed.Code, r.Error), c.fresh())
	}
	if r.Error != "" {
		return out, fmt.Errorf("pool: due: %s", r.Error)
	}
	m, err := dagcbor.Map(r.OK)
	if err != nil {
		return out, err
	}
	out.Stepped, _ = m["stepped"].(bool)
	out.State, _ = m["state"].(string)
	return out, nil
}

// followOn: the rest of the job's arrival (the stock host runs an instance single file,
// design-agreed-2026-12-05 2c): a due call for each thread the job's saved writes stated
// `kernel/thread/<T>` for, in the order stated, and for what those calls' writes state in turn,
// until none is owed — before the instance's next job. A due call that fails ends it (logged; the
// writer made fresh): the host's due service, told the same facts, makes the calls again.
func (c *call) followOn() {
	for len(c.owed) > 0 && c.k != nil && !c.done {
		t := c.owed[0]
		c.owed = c.owed[1:]
		if _, err := c.due(t, time.Now(), true); err != nil {
			c.owed = nil
			c.p.log.Warn("pool: a due call in the job failed (the due service makes it again)", "handle", c.handle, "thread", t, "err", err)
			return
		}
	}
}

// ------------------------------------------------------------------ Call: a view

// Call: a kernel opened as a VIEW, valid only inside the function it was given to.
type Call struct{ c *call }

// Handle: the instance viewed.
func (v *Call) Handle() string { return v.c.handle }

// Check: CHECK of an arrival: {refused} | {ready} | {read} | {thread} (the same request's thread,
// there already).
func (v *Call) Check(arrival any) (kernel.Reply, error) {
	return v.c.frame(false, func() (kernel.Reply, error) { return v.c.k.Check(arrival) })
}

// Op: any skein_call op (head, get, events, routes, call, …); a write answers "a view writes
// nothing".
func (v *Call) Op(op string, val any) (kernel.Reply, error) {
	return v.c.frame(false, func() (kernel.Reply, error) { return v.c.k.Op(op, val) })
}

// ------------------------------------------------------------------ Writer: a job's kernel

// Writer: a kernel opened as an instance's WRITER inside its turn, valid only inside the function
// it was given to.
type Writer struct{ c *call }

// Handle: the instance written.
func (w *Writer) Handle() string { return w.c.handle }

// Check: CHECK of an arrival on the writer (an event's check inside its job, A4 (c)).
func (w *Writer) Check(arrival any) (kernel.Reply, error) {
	return w.c.frame(false, func() (kernel.Reply, error) { return w.c.k.Check(arrival) })
}

// Op: a skein_call op other than commit and due (those are Commit's and Pool.Due's). What an op's
// write states `kernel/thread/<T>` for is given its due calls at the end of the job (Pool.Job).
func (w *Writer) Op(op string, val any) (kernel.Reply, error) {
	switch op {
	case "commit", "due":
		return kernel.Reply{}, fmt.Errorf("pool: Writer.Op(%q): not here (Commit, Pool.Due)", op)
	}
	return w.c.frame(false, func() (kernel.Reply, error) { return w.c.k.Op(op, val) })
}

// Committed: the outcome of Writer.Commit.
type Committed struct {
	// Reply: the COMMIT's answer: {ok: {committed: …}}, {ok: {refused: …}} or {ok: {thread: …}}
	// (another copy of the same request committed first: nothing written), or a frame error for an
	// invalid READY; after a rerun whose CHECK did not pass, that CHECK's answer ({ok: {refused: …}},
	// {ok: {read: …}} or {ok: {thread: …}}: the truth at the new tip).
	Reply kernel.Reply
	// Reruns: how often the CHECK ran again on this writer (the kernel answered `again`, kind
	// "store": a condition lost).
	Reruns int
	// Placed: how often the same READY was committed again without a CHECK (the kernel answered
	// `again`, kind "slot": another writer took the slot first).
	Placed int
}

// MaxReruns: how often a request whose commit lost a condition (design-agreed-2026-12-05 section
// 2b-2: the kernel's `again` — a key the CHECK read, of this instance, another source or the chain,
// changed; or another writer took the slot first) is committed again before the caller is told to
// send it again (ErrContended). One bound for every lost condition.
const MaxReruns = 4

// ErrContended: the reruns' bound was reached (MaxReruns): nothing was recorded; the caller may send
// the request again. It is an ErrNotAppended.
var ErrContended = fmt.Errorf("%w: the store kept changing under it", ErrNotAppended)

// Commit: COMMIT of a CHECK's READY (checked: the CHECK's answer, on a view of the instance or on
// this writer, which must be {ready}), its reads — of the instance's own keys and of other sources —
// the write's conditions. When the kernel answers `again` nothing was written: kind "store" (a
// condition lost) — the CHECK runs again on arrival HERE, inside this writer's turn, and its answer
// is the truth: a refusal is what the caller gets, a READY is committed; kind "slot" (another writer
// saved an entry first; the kernel took in the new position) — the same READY is committed again,
// no CHECK. Together at most MaxReruns times (then ErrContended). A COMMIT saves its entry with its
// commit step, one write; that write failing otherwise writes nothing: ERR_NOT_APPENDED
// (ErrNotAppended; the writer made fresh). Then, in this job, what it set off (kernel-app stage 3:
// the handler's step and what that sets off, each its own due call: followOn), before Commit returns.
func (w *Writer) Commit(arrival any, checked kernel.Reply) (Committed, error) {
	out, err := w.commitAll(arrival, checked)
	w.c.followOn()
	return out, err
}

func (w *Writer) commitAll(arrival any, checked kernel.Reply) (Committed, error) {
	ready, err := readyIn(checked)
	if err != nil {
		return Committed{}, err
	}
	reads := checked.Reads
	var out Committed
	for {
		r, err := w.commit(ready, reads)
		if err != nil {
			return Committed{}, err
		}
		kind := againOf(r)
		if kind == "" {
			out.Reply = r
			return out, nil
		}
		if out.Reruns+out.Placed >= MaxReruns {
			return Committed{}, ErrContended
		}
		if kind == "slot" {
			out.Placed++
			continue
		}
		out.Reruns++
		w.c.p.reruns.Add(1)
		ck, err := w.Check(arrival)
		if err != nil {
			return Committed{}, err
		}
		if ck.Error != "" {
			out.Reply = ck
			return out, nil
		}
		if ready, err = readyIn(ck); err != nil {
			out.Reply = ck
			return out, nil // refused (or a read row): the truth
		}
		reads = ck.Reads
	}
}

// readyIn: the READY of a CHECK's answer; an error when it answered anything else.
func readyIn(checked kernel.Reply) (dagcbor.Raw, error) {
	if checked.Error != "" {
		return nil, fmt.Errorf("pool: the check failed: %s", checked.Error)
	}
	fs, err := dagcbor.Fields(checked.OK)
	if err != nil || fs["ready"] == nil || len(fs) != 1 {
		return nil, errors.New("pool: Commit of a check that answered no READY")
	}
	return fs["ready"], nil
}

// againOf: the kind of a COMMIT's `again` answer ("" none).
func againOf(r kernel.Reply) string {
	if r.Error != "" || r.OK == nil {
		return ""
	}
	fs, err := dagcbor.Fields(r.OK)
	if err != nil || fs["again"] == nil {
		return ""
	}
	m, err := dagcbor.Map(fs["again"])
	if err != nil {
		return "store"
	}
	k, _ := m["kind"].(string)
	if k == "" {
		k = "store"
	}
	return k
}

// commit: one COMMIT of ready, reads the conditions of its write; ERR_NOT_APPENDED an
// ErrNotAppended — the writer made fresh.
func (w *Writer) commit(ready dagcbor.Raw, reads []store.Range) (kernel.Reply, error) {
	c := w.c
	if c.reopen == nil {
		return kernel.Reply{}, errors.New("pool: Commit on a writer that cannot reopen")
	}
	c.join.reads = reads
	r, err := c.frame(false, func() (kernel.Reply, error) { return c.k.Commit(ready) })
	c.join.reads = nil
	if err != nil {
		return kernel.Reply{}, err
	}
	if r.Failed != nil && r.Failed.Code == kernel.FailedNotAppended {
		return kernel.Reply{}, errors.Join(fmt.Errorf("%w: %s", ErrNotAppended, r.Error), c.fresh())
	}
	if r.Failed != nil {
		return kernel.Reply{}, errors.Join(fmt.Errorf("pool: a commit failed with %q: %s", r.Failed.Code, r.Error), c.fresh())
	}
	return r, nil
}

// Stamp: a time as the kernel takes it, [sec, nsec].
func Stamp(t time.Time) []any { return []any{t.Unix(), int64(t.Nanosecond())} }

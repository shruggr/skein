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
	writer bool
	view   store.View // the store view a view call's kernel reads (closed after it)
	notes  []Notice
	done   bool
	reopen func(*call) error // a writer's open, for a fresh writer after a failed save
	join   *joined           // a writer's store id (openWriter)
}

// peers: what the kernel reaches while this call runs. The Notify closure only collects.
func (c *call) peers() kernel.Peers {
	p := c.p
	var ps kernel.Peers
	if p.cfg.Wallet != nil {
		ps.Wallet = func(frame []byte) ([]byte, error) { return p.cfg.Wallet(c.ctx, c.handle, frame), nil }
	}
	if p.cfg.Chain != nil {
		ps.Chain = func(v []byte) ([]byte, error) { return p.cfg.Chain.Answer(c.ctx, v) }
	}
	ps.Source = p.source
	ps.Self = c.handle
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

// frame: one frame; its notices to the sink whatever it answered (the kernel raised only what a
// save made: Config.Notices). always: run even if ctx is done (housekeeping inside a turn already
// held).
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

// failed: after a WRITER frame that answered K2's `failed` or whose kernel died (an `again` is not
// one: the kernel dropped its write 1, and nothing had run), one `failed` notice after that frame's own: the kernel may have discarded emits of saves
// that did commit (kernel-zig/src/scheduler.zig kick: the whole outbox is dropped when a later save
// of the same kick fails, and a dead kernel's outbox is gone), so a consumer must not rely on having
// seen them: it reads again what it follows of the instance.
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

// Check: CHECK of an arrival: {refused} | {ready} | {read}.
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

// Op: a skein_call op other than commit, start, drain, rebuild (those are Commit's, Recover's and
// Rebuild's).
func (w *Writer) Op(op string, val any) (kernel.Reply, error) {
	switch op {
	case "commit", "start", "drain", "rebuild":
		return kernel.Reply{}, fmt.Errorf("pool: Writer.Op(%q): not here (Commit, Recover, Rebuild)", op)
	}
	return w.c.frame(false, func() (kernel.Reply, error) { return w.c.k.Op(op, val) })
}

// Committed: the outcome of Writer.Commit.
type Committed struct {
	// Reply: the COMMIT's answer: {ok: {committed: …}} or {ok: {refused: …}}, or a frame error for
	// an invalid READY; after a rerun whose CHECK did not pass, that CHECK's answer ({ok: {refused:
	// …}}: the truth at the new tip).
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
// no CHECK. Together at most MaxReruns times (then ErrContended). A COMMIT saves its entry alone
// (write 1), then processes it (write 2; design 2c). Write 1 failing otherwise writes nothing:
// ERR_NOT_APPENDED (ErrNotAppended; the writer made fresh). Write 2 failing: the entry is recorded —
// a *NotProcessed, never committed again.
func (w *Writer) Commit(arrival any, checked kernel.Reply) (Committed, error) {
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

// notProcessed: a COMMIT's ERR_NOT_PROCESSED as a *NotProcessed; nil for any other answer.
func notProcessed(r kernel.Reply) *NotProcessed {
	if r.Failed == nil || r.Failed.Code != kernel.FailedNotProcessed {
		return nil
	}
	e, err := cid.Cast(r.Failed.Entry)
	if err != nil {
		return &NotProcessed{Cause: fmt.Sprintf("%s (the entry named is not a CID: %v)", r.Error, err)}
	}
	return &NotProcessed{Entry: e, Cause: r.Error}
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

// commit: one COMMIT of ready, reads the conditions of its write 1; ERR_NOT_PROCESSED (the entry
// recorded) a *NotProcessed, ERR_NOT_APPENDED an ErrNotAppended — the writer made fresh either way.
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
	if np := notProcessed(r); np != nil {
		return kernel.Reply{}, errors.Join(np, c.fresh())
	}
	if r.Failed != nil && r.Failed.Code == kernel.FailedNotAppended {
		return kernel.Reply{}, errors.Join(fmt.Errorf("%w: %s", ErrNotAppended, r.Error), c.fresh())
	}
	if r.Failed != nil {
		return kernel.Reply{}, errors.Join(fmt.Errorf("pool: a commit failed with %q: %s", r.Failed.Code, r.Error), c.fresh())
	}
	return r, nil
}

package pool

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/ipfs/go-cid"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/fuel"
	"github.com/shruggr/skein/gohost/kernel"
	"github.com/shruggr/skein/gohost/store"
)

// peers: what a kernel reaches during one call for handle. Notify: `say` logged (`panic` kills the
// kernel, kernel.peerNotify); the kernel hands the host no fact (the store reports every save).
func (p *Pool) peers(ctx context.Context, handle string) kernel.Peers {
	var ps kernel.Peers
	if p.cfg.Wallet != nil {
		ps.Wallet = func(frame []byte, draw func(int) ([]byte, error)) ([]byte, error) {
			return p.cfg.Wallet(ctx, handle, frame, draw)
		}
	}
	if p.cfg.BRC104 != nil {
		ps.BRC104 = func(v []byte) ([]byte, error) { return p.cfg.BRC104(ctx, handle, v) }
	}
	if p.cfg.Chain != nil {
		ps.ChainCheck = func(v []byte, pending *store.ChainPart) ([]byte, *store.ChainPart, error) {
			return p.cfg.Chain.Check(ctx, v, pending)
		}
	}
	ps.Source = p.source
	ps.Notify = func(op string, v []byte) {
		switch op {
		case "say":
			p.log.Debug(string(v), "handle", handle)
		default:
			p.log.Warn("pool: a notice of an unknown kind", "handle", handle, "op", op)
		}
	}
	return ps
}

// call: ONE CALL on its own borrowed kernel (plan-ka-stage5 S5-b): the kernel it runs read on st
// (codeOf; image: the {image} call's own, nothing read), a copy of it borrowed, skein_enter over st,
// given back. The call's notes leave with its answer, the `kernel/code` read among its reads (held at
// its write, plan-ka-kernelcode 2.4). A panic inside discards the kernel and is raised again.
func (p *Pool) call(ctx context.Context, handle string, st store.Store, in []byte, given map[string][]byte, image []byte) (e kernel.Entered, err error) {
	var code []byte
	var bytes func() ([]byte, error)
	var read *store.Range
	if image != nil {
		code, bytes = fuel.RawCID(image), func() ([]byte, error) { return image, nil }
	} else {
		r, c, err := p.codeOf(st)
		if err != nil {
			return kernel.Entered{}, err
		}
		code, read = c, &r
		bytes = func() ([]byte, error) {
			b, ok, err := st.Get(c)
			if err == nil && !ok {
				err = fmt.Errorf("the block %x is not in the instance", c)
			}
			return b, err
		}
	}
	k, err := p.borrow(code, bytes)
	if err != nil {
		return kernel.Entered{}, err
	}
	broken := true
	defer func() { p.giveBack(k, broken) }()
	e, err = k.Enter(st, in, given, p.peers(ctx, handle))
	broken = false
	if err == nil && read != nil {
		e.Reads = append(e.Reads, *read)
	}
	return e, err
}

// CodeFact: the fact that names the kernel an instance runs, `kernel/code` → {code: <link to the
// kernel's wasm module>} (kernel-zig/src/log.zig CODE_FACT).
const CodeFact = "kernel/code"

// codeOf: the code (raw CID bytes) of the newest `kernel/code` on st, and that read as a Range of st's
// own keys; ErrNoKernel: none. The record's answer is kept (a block never changes; plan 2.4 step 3).
func (p *Pool) codeOf(st store.Store) (store.Range, []byte, error) {
	lo, hi := store.FactPrefix(CodeFact, true), append(store.FactPrefix(CodeFact, false), 1)
	kvs, err := st.Keys(lo, hi, 1, true)
	if err != nil {
		return store.Range{}, nil, err
	}
	if len(kvs) == 0 {
		return store.Range{}, nil, ErrNoKernel
	}
	r := store.Range{Own: true, Lo: lo, Hi: hi, Limit: 1, Reverse: true, Got: store.Found(kvs)}
	v, err := dagcbor.Decode(kvs[0].Value)
	if err != nil {
		return store.Range{}, nil, err
	}
	rec, ok := v.(cid.Cid)
	if !ok {
		return store.Range{}, nil, errors.New("pool: kernel/code links no record")
	}
	if c, ok := p.codes.Load(string(rec.Bytes())); ok {
		return r, c.([]byte), nil
	}
	b, ok, err := st.Get(rec.Bytes())
	if err != nil {
		return store.Range{}, nil, err
	}
	if !ok {
		return store.Range{}, nil, fmt.Errorf("pool: the kernel/code record %s is not in the instance", rec)
	}
	m, err := dagcbor.Map(b)
	if err != nil {
		return store.Range{}, nil, fmt.Errorf("pool: the kernel/code record %s: %w", rec, err)
	}
	c, ok := m["code"].(cid.Cid)
	if !ok {
		return store.Range{}, nil, fmt.Errorf("pool: the kernel/code record %s names no code", rec)
	}
	p.codes.Store(string(rec.Bytes()), c.Bytes())
	return r, c.Bytes(), nil
}

// frame: an arrival as skein_enter takes it, {arrival, time} (time: the host's clock for the call,
// ns), encoded once: every call of one arrival — the view pass and the job's reruns — hands the
// kernel the same bytes.
func frame(arrival any, at time.Time) ([]byte, error) {
	return dagcbor.Encode(map[string]any{"arrival": arrival, "time": at.UnixNano()})
}

// Entered: what one arrival came to.
type Entered struct {
	// Thread: the thread the arrival belongs to, to follow for its answer (a step was written for
	// it, or it was there already); cid.Undef with a Response.
	Thread cid.Cid
	// Response: an answer the kernel made (a read route's, a refusal's, a due call's 204): nothing
	// was written.
	Response *kernel.Response
	// Wrote: this arrival's step was written.
	Wrote bool
	// Reruns: how often the call ran again inside the job because its write was refused (a read it
	// made changed).
	Reruns int
}

// MaxReruns: how often a request or an answer whose write was refused (a read its call made — of
// this instance, another source or the chain — changed) is called again before the caller is told
// to send it again (ErrContended). A due call runs again until written (D-1).
const MaxReruns = 4

// ErrContended: the reruns' bound was reached (MaxReruns): nothing was recorded; the caller may send
// the request again. It is an ErrNotAppended.
var ErrContended = fmt.Errorf("%w: the store kept changing under it", ErrNotAppended)

// ------------------------------------------------------------------ Writer: a job

// Writer: an instance's writer inside its job (its turn on the instance's queue), valid only inside
// the function it was given to.
type Writer struct {
	p      *Pool
	ctx    context.Context
	handle string
	st     store.Store
	done   bool
	kernel []byte // the {image} call's kernel (Pool.Image); nil: the instance's `kernel/code`
}

// Handle: the instance written.
func (w *Writer) Handle() string { return w.handle }

// Enter: one arrival on the writer — a call, its step written with what it put, held to what it
// read; a refused write: the call again (the same arrival bytes, the same time), its answer the
// truth, at most MaxReruns times (then ErrContended).
func (w *Writer) Enter(arrival any, at time.Time) (Entered, error) {
	in, err := frame(arrival, at)
	if err != nil {
		return Entered{}, err
	}
	return w.run(in, nil, MaxReruns)
}

// run: in on the writer and its write, again while the write is refused (max < 0: no bound).
func (w *Writer) run(in []byte, given map[string][]byte, max int) (Entered, error) {
	var out Entered
	for {
		if w.done {
			return Entered{}, ErrDone
		}
		if err := w.ctx.Err(); err != nil {
			return Entered{}, err
		}
		e, err := w.p.call(w.ctx, w.handle, w.st, in, given, w.kernel)
		if err != nil {
			return Entered{}, err
		}
		err = w.Commit(e)
		if !errors.Is(err, store.ErrRefused) {
			if err != nil {
				return Entered{}, err
			}
			out.Thread, out.Response, out.Wrote = e.Thread, e.Response, e.Step != nil
			return out, nil
		}
		if max >= 0 && out.Reruns >= max {
			return Entered{}, ErrContended
		}
		out.Reruns++
		w.p.reruns.Add(1)
	}
}

// Commit: ONE WRITE of one call's answer (plan-ka-stage5 section 0, 3a): what it put and the step
// it built, held to every read it made and carrying its chain half — all or nothing. An answer with
// no step: nothing written. store.ErrRefused: a read it made changed (nothing written; call again);
// another failure: an ErrNotAppended. A job whose ctx is done writes nothing (ctx's error), as no
// call starts once it is done (run).
func (w *Writer) Commit(e kernel.Entered) error {
	if e.Step == nil {
		return nil
	}
	if err := w.ctx.Err(); err != nil {
		return err
	}
	c, ok := w.st.(store.Conditional)
	if !ok {
		return fmt.Errorf("pool: the store %T settles no step", w.st)
	}
	step, err := store.ParseStep(e.Step)
	if err != nil {
		return err
	}
	if err := w.st.Begin(); err != nil {
		return err
	}
	err = func() error {
		for _, b := range e.Writes.Blocks {
			if err := w.st.Put(b.Key, b.Value); err != nil {
				return err
			}
		}
		for _, kv := range e.Writes.Keys {
			if err := w.st.PutKey(kv.Key, kv.Value); err != nil {
				return err
			}
		}
		if err := c.Step(step); err != nil {
			return err
		}
		if len(e.Reads) > 0 {
			if err := c.Hold(e.Reads...); err != nil {
				return err
			}
		}
		if e.Half != nil {
			if err := c.Chain(*e.Half); err != nil {
				return err
			}
		}
		return w.st.Commit()
	}()
	if err == nil {
		return nil
	}
	w.st.Rollback()
	if errors.Is(err, store.ErrRefused) {
		return err
	}
	return fmt.Errorf("%w: %v", ErrNotAppended, err)
}

// DueOut: what a due call did — Stepped: the thread ran its one next step (one write); else it was
// not due and nothing was written.
type DueOut struct {
	Stepped bool
}

// due: the due call for thread on this writer: its one next step, written; else nothing. A refused
// write: the call again, until written (D-1).
func (w *Writer) due(thread cid.Cid, at time.Time) (DueOut, error) {
	in, err := frame(map[string]any{"due": thread}, at)
	if err != nil {
		return DueOut{}, err
	}
	e, err := w.run(in, nil, -1)
	return DueOut{Stepped: e.Wrote}, err
}

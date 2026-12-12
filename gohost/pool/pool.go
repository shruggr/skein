// Package pool runs the host's kernels (step1-plan.md WP-H3, wp/H3-plan.md; plan-ka-stage5): every
// call is ONE kernel call (skein_enter) on its own borrowed kernel, over the store the pool binds for
// it — a VIEW of the instance for a request's VIEW PASS (any number at once, beside every other
// call), the instance's WRITER inside a JOB. A pass whose answer carries a step becomes ONE writer
// job: it writes that pass's buffer and step, held to what the pass read; when a read changed, the
// job calls the kernel again with the same arrival and time and writes that call's answer. Each job
// writes one step. A kernel holds no instance's data between calls.
//
// THE KERNEL A CALL RUNS (plan-ka-kernelcode 2.4): the one its instance names, the newest `kernel/code`
// read on the call's own store before the kernel is borrowed, and held with the call's other reads at
// its write; a rerun reads it again. So a call that ran a kernel an install replaced is refused and
// runs again on the new one. Copies of different kernels are kept apart: the idle stack holds copies of
// any kernel, at most Size in all, and a call borrows a copy of its own kernel's code.
//
// NO GUARANTEE RESTS ON THE ORDER THE POOL RUNS THINGS IN: every write is held to what its call read,
// so two calls that would contradict each other cannot both land, whatever their order. The queue
// below — one job per instance at a time, first in first out — is this host's own choice (the stock
// host writes one step per instance at a time), not something any answer relies on. A request never
// waits for its own handler: the handler is its thread's next step, a due call of its own.
//
// The pool has three things, all in memory and none per idle instance:
//   - SLOTS: at most Config.Size kernels run calls at once; a call waits for a slot.
//   - the IDLE stack: at most Size kernels kept for reuse, the most recently used on top.
//   - the QUEUES: one per handle while a job of it runs or waits; the job runs on its caller's
//     goroutine when its turn comes (the turn is handed on; no goroutine of the pool's own).
package pool

import (
	"context"
	"errors"
	"log/slog"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ipfs/go-cid"
	"github.com/shruggr/skein/gohost/kernel"
	"github.com/shruggr/skein/gohost/store"
)

// DefaultMaxMemory: a kernel whose wasm memory length passed this is discarded when given back
// (wasm memory never shrinks, so a kernel that grew is not kept for reuse). Nothing fails at this
// size; it only decides which kernels are reused. Seen: 41.6 MiB after one run of a 16 MiB program,
// 73.9 MiB with one program nested in another (wp/H3-build.md), 136 MiB after one request of 2016
// headers at the chain node, before G5 (rack, testnet, 2026-12-04): the ordinary largest request
// stays reusable.
const DefaultMaxMemory = 256 << 20

var (
	// ErrClosed: a call made after Close.
	ErrClosed = errors.New("pool: closed")
	// ErrNoState: a view of a set that holds no settled step (not an instance: store.Made).
	ErrNoState = errors.New("pool: the set has no step")
	// ErrDone: a Call or Writer used after the function it was given to returned.
	ErrDone = errors.New("pool: the call is over")
	// ErrStopped: a call for an instance the host has STOPPED (Config.Stopped): nothing is run on it.
	ErrStopped = errors.New("pool: the instance is stopped")
	// ErrNotAppended: a write failed with nothing of it in the store (not a refusal: the store's
	// error); the arrival may be sent again.
	ErrNotAppended = errors.New("pool: the write was not appended")
	// ErrNoKernel: the instance names no kernel (a set with a settled step and no `kernel/code`), or
	// an {image} call was handed none: the host has nothing to run (plan-ka-kernelcode A4).
	ErrNoKernel = errors.New("pool: the instance names no kernel (kernel/code)")
)

// Config of a Pool. Engine and Store are required.
type Config struct {
	Engine *kernel.Engine
	Store  store.Engine
	// Size: kernels running top-level calls at once; 0: runtime.GOMAXPROCS(0).
	Size int
	// MaxMemory: bytes of a kernel's wasm memory length past which it is discarded when given
	// back; 0: DefaultMaxMemory.
	MaxMemory int
	// Wallet answers the kernel's `wallet` request — its key work, asked mid-call: the seven
	// ProtoWallet calls (keys.Keys.Call, skein's signer). draw is the asking kernel's own
	// (kernel.Peers.Wallet): an encrypt's number. An error is the host's fault: the call fails,
	// nothing written. Nil: the host has no wallet; a call that asks it fails (the host's fault),
	// nothing written.
	Wallet func(ctx context.Context, handle string, frame []byte, draw func(n int) ([]byte, error)) ([]byte, error)
	// Chain: the host's half of the chain — its one host function, `chain.check` (the kernel's
	// request of that name). Nil: "this host answers no chain".
	Chain Chain
	// BRC104: the host's signer of the kernel's answers to brc104 requests (`brc104.sign`;
	// kernel.Peers.BRC104), bound with the call's ctx and handle for every call, a view pass's and a
	// job's alike. Nil: "this host answers no brc104.sign" (the answers stand unsigned).
	BRC104 func(ctx context.Context, handle string, v []byte) ([]byte, error)
	// Log: `say` lines (Debug), discards (Warn). Nil: slog.Default().
	Log *slog.Logger
	// Stopped: whether the host does not run the instance handle (BUILD-host H5: the host's own
	// knowledge, not the instance's). A top-level call for such a handle — View, Enter, Job, Due —
	// runs nothing and answers ErrStopped; calls already running finish. Image does not ask
	// it (the set it writes is not an instance yet). Called on every such call: it must be cheap and
	// must not call the pool. Nil: none is stopped.
	Stopped func(handle string) bool
}

// Chain: the host's half of the chain as the pool reaches it (kernel-app section 6; chain.Service).
type Chain interface {
	// Check: the chain's one host function (kernel.Peers.ChainCheck), on the requesting kernel's
	// goroutine while it waits: a dag-cbor {beef} or {reject} → {pass} | {refused}; with a pass, the
	// chain's whole half as the store's conditions (it rides the write of the step the call belongs
	// to: the join). It must not call the pool.
	// pending: what the frame's earlier chain calls would record (their joined half; nil: none): this
	// call is worked out with it on top (plan-ka-chain 8.2).
	Check(ctx context.Context, v []byte, pending *store.ChainPart) ([]byte, *store.ChainPart, error)
}

// Stats: the pool's counters now.
type Stats struct {
	Live      int // kernels made and not discarded
	Idle      int // on the idle stack
	Made      int // kernels made
	Discarded int // kernels discarded
	Queues    int // handles with a job running or waiting
	Reruns    int // calls made again inside a job because their write was refused (Entered.Reruns, summed; read by the measured run)
}

// Pool: see the package comment. Safe for concurrent use.
type Pool struct {
	cfg   Config
	log   *slog.Logger
	slots chan struct{}

	mu     sync.Mutex
	idle   []*kernel.Kernel
	queues map[string]*queue
	closed bool

	running sync.WaitGroup

	live, made, discarded atomic.Int64
	reruns                atomic.Int64 // Stats.Reruns

	codes sync.Map // a `kernel/code` record's CID (string of its bytes) → the code it names: blocks never change (codeOf)
}

// New: a pool over c.Engine and c.Store. Nothing is made until a call needs it.
func New(c Config) (*Pool, error) {
	if c.Engine == nil || c.Store == nil {
		return nil, errors.New("pool: Config.Engine and Config.Store are required")
	}
	if c.Size <= 0 {
		c.Size = runtime.GOMAXPROCS(0)
	}
	if c.MaxMemory <= 0 {
		c.MaxMemory = DefaultMaxMemory
	}
	log := c.Log
	if log == nil {
		log = slog.Default()
	}
	return &Pool{cfg: c, log: log, slots: make(chan struct{}, c.Size), queues: map[string]*queue{}}, nil
}

// Close refuses new calls (ErrClosed), lets every queued and running call finish, then discards
// the idle kernels. The Engine and the Store are the caller's.
func (p *Pool) Close() error {
	p.mu.Lock()
	p.closed = true
	p.mu.Unlock()
	p.running.Wait()
	p.mu.Lock()
	idle := p.idle
	p.idle = nil
	p.mu.Unlock()
	for _, k := range idle {
		p.discard(k)
	}
	return nil
}

// Stats: the counters now.
func (p *Pool) Stats() Stats {
	p.mu.Lock()
	idle, queues := len(p.idle), len(p.queues)
	p.mu.Unlock()
	return Stats{Live: int(p.live.Load()), Idle: idle, Made: int(p.made.Load()), Discarded: int(p.discarded.Load()), Queues: queues, Reruns: int(p.reruns.Load())}
}

// enter: a top-level call starts (counted for Close).
func (p *Pool) enter() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return ErrClosed
	}
	p.running.Add(1)
	return nil
}

func (p *Pool) takeSlot(ctx context.Context) error {
	select {
	case p.slots <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (p *Pool) freeSlot() { <-p.slots }

// borrow: the newest idle copy of the kernel whose code is code, or a new one (compiled from bytes()
// once per code per Engine).
func (p *Pool) borrow(code []byte, bytes func() ([]byte, error)) (*kernel.Kernel, error) {
	p.mu.Lock()
	for i := len(p.idle) - 1; i >= 0; i-- {
		if k := p.idle[i]; string(k.Code()) == string(code) {
			p.idle = append(p.idle[:i], p.idle[i+1:]...)
			p.mu.Unlock()
			return k, nil
		}
	}
	p.mu.Unlock()
	k, err := p.cfg.Engine.NewKernel(code, bytes)
	if err != nil {
		return nil, err
	}
	p.made.Add(1)
	p.live.Add(1)
	return k, nil
}

// giveBack: back on the idle stack, or discarded — when broken (a panic left it mid-call), dead,
// past MaxMemory, or the stack is full.
func (p *Pool) giveBack(k *kernel.Kernel, broken bool) {
	if !broken && k.Dead() == nil {
		if m := k.MemorySize(); m > p.cfg.MaxMemory {
			p.log.Warn("pool: a kernel past the memory bound is discarded", "memory", m, "bound", p.cfg.MaxMemory)
		} else {
			p.mu.Lock()
			if !p.closed && len(p.idle) < p.cfg.Size {
				p.idle = append(p.idle, k)
				p.mu.Unlock()
				return
			}
			p.mu.Unlock()
		}
	} else if err := k.Dead(); err != nil && !errors.Is(err, kernel.ErrDiscarded) {
		p.log.Warn("pool: a dead kernel is discarded", "cause", err)
	}
	p.discard(k)
}

func (p *Pool) discard(k *kernel.Kernel) {
	k.Discard()
	p.discarded.Add(1)
	p.live.Add(-1)
}

// ------------------------------------------------------------------ the calls

// View runs fn on a store VIEW of handle (its keys at one snapshot of the set): the host's reads by
// name (store.ThreadStep, store.Latest, store.LatestUnder), no kernel. Any number at once.
// ErrNoState: the set holds no settled step.
func (p *Pool) View(ctx context.Context, handle string, fn func(v store.View) error) error {
	if err := p.enter(); err != nil {
		return err
	}
	defer p.running.Done()
	if p.stopped(handle) {
		return ErrStopped
	}
	v, err := p.view(handle)
	if err != nil {
		return err
	}
	defer v.Close()
	return fn(v)
}

// view: a store view of a made instance (ErrNoState: none).
func (p *Pool) view(handle string) (store.View, error) {
	v, err := p.cfg.Store.View(handle)
	if err != nil {
		return nil, err
	}
	if ok, err := store.Made(v); err != nil || !ok {
		v.Close()
		if err == nil {
			err = ErrNoState
		}
		return nil, err
	}
	return v, nil
}

// ThreadFacts: the names of a thread's steps and markers, `kernel/thread/<thread, base32>`: a saved
// one owes its thread a due call (kernel-app stage 3).
const ThreadFacts = store.ThreadFacts

// Enter: an arrival from outside a job (a front request): its VIEW PASS — one call over a view of
// handle, beside every other call — and, when that call built a step, ONE JOB on handle's queue
// that writes it (Writer.Commit), held to what the pass read; refused (a read changed): the call
// again inside the job, on the writer, with the same arrival and time (Writer.Enter's rule). A
// response or a thread followed: no job. at: the host's clock for the arrival.
func (p *Pool) Enter(ctx context.Context, handle string, arrival any, at time.Time) (Entered, error) {
	ctx = store.WithPassed(ctx) // one note for the pass and the job's reruns (A-2)
	in, err := frame(arrival, at)
	if err != nil {
		return Entered{}, err
	}
	pass, err := p.pass(ctx, handle, in)
	if err != nil {
		return Entered{}, err
	}
	if pass.Step == nil {
		return Entered{Thread: pass.Thread, Response: pass.Response}, nil
	}
	var out Entered
	err = p.Job(ctx, handle, func(w *Writer) error {
		err := w.Commit(pass)
		if err == nil {
			out = Entered{Thread: pass.Thread, Wrote: true}
			return nil
		}
		if !errors.Is(err, store.ErrRefused) {
			return err
		}
		p.reruns.Add(1)
		out, err = w.run(in, nil, MaxReruns-1)
		out.Reruns++
		return err
	})
	return out, err
}

// pass: the view pass of in: one call over a view of handle, on a slot.
func (p *Pool) pass(ctx context.Context, handle string, in []byte) (kernel.Entered, error) {
	if err := p.enter(); err != nil {
		return kernel.Entered{}, err
	}
	defer p.running.Done()
	if err := p.takeSlot(ctx); err != nil {
		return kernel.Entered{}, err
	}
	defer p.freeSlot()
	if p.stopped(handle) {
		return kernel.Entered{}, ErrStopped
	}
	v, err := p.view(handle)
	if err != nil {
		return kernel.Entered{}, err
	}
	defer v.Close()
	return p.call(ctx, handle, v, in, nil, nil)
}

// Job runs fn on handle's queue — after every job of handle queued before it, one at a time — with
// handle's WRITER (Writer.Enter, Writer.Commit). Each call fn makes borrows its own kernel. What its
// writes make due is the due service's calls, each a job of its own. fn must not call the pool.
func (p *Pool) Job(ctx context.Context, handle string, fn func(w *Writer) error) error {
	return p.job(ctx, handle, true, fn)
}

// Image: the {image} arrival into handle's set (it must hold no step), on handle's queue (C-2): input
// the boot input object's CID, given every block the call may read beside the store (the input
// object and the files' git blobs, by CID bytes), written only if the kernel puts them. kernel: the
// code that runs the call (the image's etc/kernel.wasm, or the host's own the Maker added); nothing of
// the instance is read for it (nil: ErrNoKernel). The answer: Wrote (the instance's first step
// written) or the kernel's Response (409: made already; 400 ERR_IMAGE; 200 {need: [...]}).
// Config.Stopped is not asked: it is of made instances.
func (p *Pool) Image(ctx context.Context, handle string, kernel []byte, given map[string][]byte, input cid.Cid, at time.Time) (Entered, error) {
	if kernel == nil {
		return Entered{}, ErrNoKernel
	}
	in, err := frame(map[string]any{"image": input}, at)
	if err != nil {
		return Entered{}, err
	}
	var out Entered
	err = p.job(ctx, handle, false, func(w *Writer) error {
		w.kernel = kernel
		var err error
		out, err = w.run(in, given, MaxReruns)
		return err
	})
	return out, err
}

// Due: the due call for thread on handle's queue (kernel-app stage 3): the thread runs its one next
// step, in a write of its own, when it is due; else nothing is written. The kernel decides; a repeat
// is nothing. The host's due service makes it once per told `kernel/thread/<T>` fact: what this step
// makes due is that service's next calls, each a job of its own. A write refused because a read
// changed: the call again, until written (D-1). at: the host's clock for the call (the step's `at`
// and its clock).
func (p *Pool) Due(ctx context.Context, handle string, thread cid.Cid, at time.Time) (DueOut, error) {
	var out DueOut
	err := p.job(ctx, handle, true, func(w *Writer) error {
		var err error
		out, err = w.due(thread, at)
		return err
	})
	return out, err
}

// Exclusive runs fn on handle's queue — after every job of handle queued before it, while none other
// runs — with no kernel and whether or not the host has stopped handle: the host's removal of an
// instance deletes its set there (design section 8). fn must not call the pool. A view running on the
// handle reads its own snapshot and finishes.
func (p *Pool) Exclusive(ctx context.Context, handle string, fn func() error) error {
	if err := p.enter(); err != nil {
		return err
	}
	defer p.running.Done()
	if err := p.acquire(ctx, handle); err != nil {
		return err
	}
	defer p.release(handle)
	return fn()
}

// job: fn on handle's queue with its writer; stoppable: refused (ErrStopped) when the host has
// stopped handle (Config.Stopped), asked once the turn is had.
func (p *Pool) job(ctx context.Context, handle string, stoppable bool, fn func(w *Writer) error) error {
	ctx = store.WithPassed(ctx) // the note of an arrival that starts in a job: its reruns' (A-2)
	if err := p.enter(); err != nil {
		return err
	}
	defer p.running.Done()
	if err := p.acquire(ctx, handle); err != nil {
		return err
	}
	defer p.release(handle)
	// The turn first, then a slot: a job never sits on a slot while waiting for its turn.
	if err := p.takeSlot(ctx); err != nil {
		return err
	}
	defer p.freeSlot()
	if stoppable && p.stopped(handle) {
		return ErrStopped
	}
	st, err := p.cfg.Store.Writer(handle)
	if err != nil {
		return err
	}
	w := &Writer{p: p, ctx: ctx, handle: handle, st: st}
	defer func() { w.done = true }()
	return fn(w)
}

// stopped: whether the host has stopped handle (Config.Stopped).
func (p *Pool) stopped(handle string) bool { return p.cfg.Stopped != nil && p.cfg.Stopped(handle) }

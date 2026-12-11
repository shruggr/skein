// Package pool runs the host's kernels (step1-plan.md WP-H3, wp/H3-plan.md): any number of reads
// and checks at once, each on its own borrowed kernel over a VIEW of the instance at the store's
// durable pointer; ONE writer at a time per instance, through a queue the pool keeps for that
// instance only while it has work. A kernel holds no instance's data between calls: it is opened
// on the instance a call is for, closed after it, and given back.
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
	// ErrNotAppended: a COMMIT failed with nothing of it in the log (K2 ERR_NOT_APPENDED; the writer
	// made fresh); the READY may be sent again.
	ErrNotAppended = errors.New("pool: the commit was not appended")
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
	// Log: `say` lines (Debug), discards (Warn). Nil: slog.Default().
	Log *slog.Logger
	// Stopped: whether the host does not run the instance handle (BUILD-host H5: the host's own
	// knowledge, not the instance's). A top-level call for such a handle — View, Job, Due —
	// runs nothing and answers ErrStopped; calls already running finish. Boot does not ask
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
	Reruns    int // CHECKs run again inside a commit because a condition was lost (Committed.Reruns, summed; read by the measured run)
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

// borrow: an idle kernel, or a new one.
func (p *Pool) borrow() (*kernel.Kernel, error) {
	p.mu.Lock()
	if n := len(p.idle); n > 0 {
		k := p.idle[n-1]
		p.idle[n-1] = nil
		p.idle = p.idle[:n-1]
		p.mu.Unlock()
		return k, nil
	}
	p.mu.Unlock()
	k, err := p.cfg.Engine.NewKernel()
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

// View runs fn on a kernel opened as a VIEW of handle (its keys and pointers at one snapshot of the
// set), then closes the kernel and gives it back. Any number at once.
func (p *Pool) View(ctx context.Context, handle string, fn func(c *Call) error) error {
	if err := p.enter(); err != nil {
		return err
	}
	defer p.running.Done()
	if err := p.takeSlot(ctx); err != nil {
		return err
	}
	defer p.freeSlot()
	if p.stopped(handle) {
		return ErrStopped
	}
	return p.with(ctx, handle, false, p.openView(handle), func(c *call) error { return fn(&Call{c}) })
}

// Read runs fn on a store VIEW of handle (its keys at one snapshot of the set): the host's reads by
// name (store.ThreadStep, store.Latest, store.LatestUnder), no kernel. Any number at once.
// ErrNoState: the set holds no settled step.
func (p *Pool) Read(ctx context.Context, handle string, fn func(v store.View) error) error {
	if err := p.enter(); err != nil {
		return err
	}
	defer p.running.Done()
	if p.stopped(handle) {
		return ErrStopped
	}
	v, err := p.cfg.Store.View(handle)
	if err != nil {
		return err
	}
	defer v.Close()
	if ok, err := store.Made(v); err != nil {
		return err
	} else if !ok {
		return ErrNoState
	}
	return fn(v)
}

// ThreadFacts: the names of a thread's steps and markers, `kernel/thread/<thread, base32>`: a saved
// one owes its thread a due call (kernel-app stage 3).
const ThreadFacts = store.ThreadFacts

// Job runs fn on handle's commit queue — after every job of handle queued before it, one at a
// time — on a kernel opened as handle's WRITER; then closes it and gives it back. What fn's writes
// make due is the due service's calls, each a job of its own. fn must not call the pool: finish a
// view, then commit.
func (p *Pool) Job(ctx context.Context, handle string, fn func(w *Writer) error) error {
	open := p.openWriter(handle)
	return p.job(ctx, handle, true, open, func(c *call) error {
		c.reopen = open
		return fn(&Writer{c})
	})
}

// Boot: skein_boot into handle's set (it must be empty), on handle's queue (kernel-app stage 4: the
// kernel makes the instance's first step from the image in the boot's one write; nothing is left
// due). src holds the files as git blob objects; args the dag-cbor arguments (A6). The answer's
// dag-cbor ({genesis, tree, apps} | {need}); a rule's refusal is a *kernel.Refusal; a first step
// that ended failed, an error (the kernel's, its step written failed).
// Config.Stopped is not asked: it is of made instances, and the set Boot writes is empty (the
// kernel refuses any other).
func (p *Pool) Boot(ctx context.Context, handle string, src store.Store, args []byte) ([]byte, error) {
	var out []byte
	none := func(*call) error { return nil }
	err := p.job(ctx, handle, false, none, func(c *call) error {
		dst, err := p.cfg.Store.Writer(handle)
		if err != nil {
			return err
		}
		if err := c.ready(); err != nil {
			return err
		}
		b, err := c.k.Boot(src, dst, args, c.peers())
		out = b
		return err
	})
	return out, err
}

// DueOut: what a due call did — Stepped: the thread ran its one next step (one write); else it was
// not due and nothing was written — and the thread's state after it (the `answer` op's states:
// new, waiting, finished, errored).
type DueOut struct {
	Stepped bool
	State   string
}

// Due: the due call for thread on handle's queue (kernel-app stage 3; the kernel's `due` op): the
// thread runs its one next step, in a write of its own, when it is due; else nothing is written. The
// kernel decides; a repeat is nothing. The host's due service makes it once per told
// `kernel/thread/<T>` fact: what this step makes due is that service's next calls, each a job of its
// own. A failed write: an error (the writer made fresh); the call may be made again. at: the host's
// clock for the call (the step's `at` and its clock).
func (p *Pool) Due(ctx context.Context, handle string, thread cid.Cid, at time.Time) (DueOut, error) {
	var out DueOut
	open := p.openWriter(handle)
	err := p.job(ctx, handle, true, open, func(c *call) error {
		c.reopen = open
		var err error
		out, err = c.due(thread, at, false)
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

// job: body on handle's commit queue, on a kernel opened by open; stoppable: refused (ErrStopped)
// when the host has stopped handle (Config.Stopped), asked once the turn is had.
func (p *Pool) job(ctx context.Context, handle string, stoppable bool, open, body func(*call) error) error {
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
	return p.with(ctx, handle, true, open, body)
}

// stopped: whether the host has stopped handle (Config.Stopped).
func (p *Pool) stopped(handle string) bool { return p.cfg.Stopped != nil && p.cfg.Stopped(handle) }

func (p *Pool) openView(handle string) func(*call) error {
	return func(c *call) error {
		v, err := p.cfg.Store.View(handle)
		if err != nil {
			return err
		}
		c.view = v // closed by with, after the kernel
		if ok, err := store.Made(v); err != nil {
			return err
		} else if !ok {
			return ErrNoState
		}
		return c.k.OpenView(v, c.peers())
	}
}

func (p *Pool) openWriter(handle string) func(*call) error {
	return func(c *call) error {
		w, err := p.cfg.Store.Writer(handle)
		if err != nil {
			return err
		}
		c.join = &joined{Store: w, c: c}
		return c.k.Open(c.join, c.peers())
	}
}

// with: borrow, open, body, close, give back. A panic in body discards the kernel (it may be
// mid-call) and is raised again after everything is released.
func (p *Pool) with(ctx context.Context, handle string, writer bool, open, body func(*call) error) (err error) {
	k, err := p.borrow()
	if err != nil {
		return err
	}
	c := &call{p: p, ctx: ctx, handle: handle, k: k, writer: writer}
	broken := true
	defer func() {
		c.done = true
		if c.k != nil {
			p.giveBack(c.k, broken)
		}
		// The view's snapshot is released once the kernel reading it is closed or discarded.
		if c.view != nil {
			c.view.Close()
		}
	}()
	if err := open(c); err != nil {
		broken = false
		return err
	}
	err = body(c)
	if c.k == nil { // a fresh writer could not be had (Writer.Commit)
		broken = false
		return err
	}
	if cerr := c.k.Close(); cerr != nil && err == nil {
		err = cerr
	}
	broken = false
	return err
}

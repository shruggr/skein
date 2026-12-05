// Package deliver carries the install's node's events to the watching instances (step1-plan.md
// WP-H7; wp/H7-plan.md revision 2; the contracts wp/K4-build.md, wp/C1-build.md, wp/H6-build.md,
// wp/H3-build.md).
//
// The node records a registration and, after its save, emits an event `chain/watch/<handle>/<callback>`
// to that watcher. THE NODE'S DURABLE EVENT INDEX IS THE ONE SOURCE of what a watcher is offered: for
// a watcher, one loop at a time reads the watcher's marker (the kernel's `delivered`), then the node's
// events of that watcher after it, and offers each as that instance's log entry — CHECK then COMMIT
// in one job on its commit queue. The instance's kernel refuses anything at or below its marker, so
// nothing is logged twice or out of order whatever the host does. The node's emits only WAKE a
// watcher; a missed wake-up delays it until the next one and never loses an event.
//
// Nothing here is kept in host records, nothing is judged about an event's content, nothing is
// signed: the event enters through the one kernel-gated channel (`service: "chain"`) and names the
// node state it came from.
package deliver

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/shruggr/skein/gohost/chain"
	"github.com/shruggr/skein/gohost/pool"
	"github.com/shruggr/skein/gohost/store"
)

// DefaultPage: rows per `events` read of one watcher (wp/H7-plan.md §6: until the event tree reads a
// forward range with a limit, a page after the marker costs that watcher's whole backlog of index
// keys; 128 keeps a 10,000-event backlog cheap and a running loop's memory small).
const DefaultPage = 128

var (
	// ErrClosed: a call after Close, or a waiter still waiting at Close.
	ErrClosed = errors.New("deliver: closed")
	// ErrNotStarted: Wait or WaitLatest before Resume.
	ErrNotStarted = errors.New("deliver: not started (Resume runs at the host's start)")
	// ErrNoEvent: Wait for a place at which the node holds no event of that address.
	ErrNoEvent = errors.New("deliver: the node holds no event of this watcher at that place")
)

// Config of a Deliverer. Pool, Store and Node are required.
type Config struct {
	Pool  *pool.Pool
	Store store.Engine // the node's blocks (a view of its set) and the instance records
	Node  string       // the node's handle: only its emits and its `failed` notices concern delivery
	Page  int          // rows per `events` read; 0 → DefaultPage
	Log   *slog.Logger // nil → slog.Default()
	// Stopped (BUILD-host H5): whether the host has stopped an instance. A stopped watcher is HELD:
	// nothing is offered to it and nothing is dropped — its events stay in the node's index after its
	// marker, and Started resumes it from there, in the node's order. Nil: none is stopped.
	Stopped func(handle string) bool
}

// Deliverer: see the package comment. Safe for concurrent use.
type Deliverer struct {
	cfg    Config
	log    *slog.Logger
	ctx    context.Context // every loop's; cancelled by Close
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu          sync.Mutex
	started     bool
	closed      bool
	ws          map[string]*watcher // by address; only watchers with a loop, parked, or with waiters
	passRunning bool
	passAgain   bool

	cost costs
}

// costs: time spent per part of a delivery (the measurement; read by the package's benchmark).
type costs struct {
	marker, page, blocks, job atomic.Int64 // nanoseconds
	markers, pages, offers    atomic.Int64
	retries                   atomic.Int64
}

// New: a Deliverer over c.Pool. Nothing runs until Resume.
func New(c Config) (*Deliverer, error) {
	if c.Pool == nil || c.Store == nil || c.Node == "" {
		return nil, errors.New("deliver: Config.Pool, Config.Store and Config.Node are required")
	}
	if c.Page <= 0 {
		c.Page = DefaultPage
	}
	log := c.Log
	if log == nil {
		log = slog.Default()
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Deliverer{cfg: c, log: log, ctx: ctx, cancel: cancel, ws: map[string]*watcher{}}, nil
}

// Notices: the delivery part of the pool's one sink (H8 wires it). Only the node's notices matter: an
// emit addressed `chain/watch/<handle>/<callback>` WAKES that watcher (its message and place are not
// used: the loop reads the node's index); a `failed` notice requests a pass that wakes every watcher
// (the kernel may have discarded emits). Before Resume, and after Close, it does nothing. It never
// blocks and never calls the pool.
func (d *Deliverer) Notices(handle string, ns []pool.Notice) {
	if handle != d.cfg.Node {
		return
	}
	for _, n := range ns {
		switch n.Op {
		case "failed":
			d.requestPass()
		case "emit":
			e, err := chain.DecodeEmit(n.V)
			if err != nil {
				d.log.Warn("deliver: a node notice not understood", "error", err)
				continue
			}
			if h, cb, ok := splitAddress(e.Address); ok {
				d.wake(e.Address, h, cb)
			}
		}
	}
}

// splitAddress: "chain/watch/<handle>/<callback>" → handle, callback (split at the FIRST "/" after the
// prefix: a handle holds no "/", wp/C1-build.md).
func splitAddress(addr string) (handle, callback string, ok bool) {
	rest, ok := strings.CutPrefix(addr, "chain/watch/")
	if !ok {
		return "", "", false
	}
	handle, callback, ok = strings.Cut(rest, "/")
	if !ok || handle == "" || callback == "" {
		return "", "", false
	}
	return handle, callback, true
}

// Resume: once, at the host's start — after pool.Recover of the node and every instance and after the
// chain service's Start, before the front listens. It starts delivery and runs the PASS: every
// instance's chain callbacks are woken, each loop reading from its own marker. It returns when every
// watcher has been woken (the loops go on); its error is the first record scan or instance view that
// failed (the watchers woken go on).
func (d *Deliverer) Resume(ctx context.Context) error {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return ErrClosed
	}
	if d.started {
		d.mu.Unlock()
		return errors.New("deliver: Resume runs once")
	}
	d.started, d.passRunning = true, true
	d.mu.Unlock()
	err := d.pass(ctx)
	d.mu.Lock()
	again := d.passAgain && !d.closed
	d.passAgain = false
	if again {
		d.wg.Add(1)
		go d.passLoop()
	} else {
		d.passRunning = false
	}
	d.mu.Unlock()
	return err
}

// requestPass: a pass on its own goroutine; one at a time, a request while one runs makes it run once
// more after.
func (d *Deliverer) requestPass() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.started || d.closed {
		return
	}
	if d.passRunning {
		d.passAgain = true
		return
	}
	d.passRunning = true
	d.wg.Add(1)
	go d.passLoop()
}

func (d *Deliverer) passLoop() {
	defer d.wg.Done()
	for {
		if err := d.pass(d.ctx); err != nil && d.ctx.Err() == nil {
			d.log.Warn("deliver: a pass did not reach every instance", "error", err)
		}
		d.mu.Lock()
		if d.passAgain && !d.closed {
			d.passAgain = false
			d.mu.Unlock()
			continue
		}
		d.passRunning = false
		d.mu.Unlock()
		return
	}
}

// pass: every instance record; for each, the names of its event rows with `service: "chain"` (from
// one view's `routes` answer); each watcher woken.
func (d *Deliverer) pass(ctx context.Context) error {
	var handles []string
	if err := d.cfg.Store.ScanRecords([]byte{'i'}, func(k, _ []byte) error {
		handles = append(handles, string(k[1:]))
		return nil
	}); err != nil {
		return fmt.Errorf("deliver: the instance records: %w", err)
	}
	var first error
	for _, h := range handles {
		if err := ctx.Err(); err != nil {
			return err
		}
		if d.stopped(h) {
			continue // held; Started wakes it
		}
		names, err := d.callbacks(ctx, h)
		if err != nil {
			d.log.Warn("deliver: an instance's callbacks not read", "handle", h, "error", err)
			if first == nil {
				first = err
			}
			continue
		}
		for _, n := range names {
			d.wake(chain.WatchAddress(h, n), h, n)
		}
	}
	return first
}

// stopped: whether the host has stopped h.
func (d *Deliverer) stopped(h string) bool { return d.cfg.Stopped != nil && d.cfg.Stopped(h) }

// Started (BUILD-host H5): the host started h again — every chain callback of h woken, each loop
// reading from h's own marker, so the events the node recorded for it while it was stopped are offered
// now, in the node's order. Its error: h's callbacks could not be read.
func (d *Deliverer) Started(ctx context.Context, h string) error {
	d.mu.Lock()
	started, closed := d.started, d.closed
	d.mu.Unlock()
	if closed {
		return ErrClosed
	}
	if !started {
		return ErrNotStarted
	}
	names, err := d.callbacks(ctx, h)
	if err != nil {
		return err
	}
	for _, n := range names {
		d.wake(chain.WatchAddress(h, n), h, n)
	}
	return nil
}

// callbacks: the names of h's event rows that take the chain service.
func (d *Deliverer) callbacks(ctx context.Context, h string) ([]string, error) {
	var names []string
	err := d.cfg.Pool.View(ctx, h, func(c *pool.Call) error {
		r, err := c.Op("routes", nil)
		if err != nil {
			return err
		}
		if r.Error != "" {
			return fmt.Errorf("routes: %s", r.Error)
		}
		v, err := r.Value()
		if err != nil {
			return err
		}
		m, _ := v.(map[string]any)
		rows, _ := m["rows"].([]any)
		for _, x := range rows {
			row, _ := x.(map[string]any)
			if row["kind"] == "event" && row["service"] == "chain" {
				if n, ok := row["name"].(string); ok {
					names = append(names, n)
				}
			}
		}
		return nil
	})
	if errors.Is(err, pool.ErrNoState) {
		return nil, nil // a record without a state: H5 never leaves one; nothing to wake
	}
	return names, err
}

// Close ends every loop and the pass and waits for them; waiters get ErrClosed. Call it before the
// pool's Close.
func (d *Deliverer) Close() error {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return nil
	}
	d.closed = true
	d.cancel()
	d.mu.Unlock()
	d.wg.Wait()
	d.mu.Lock()
	for addr, w := range d.ws {
		w.answerAll(answer{err: ErrClosed})
		delete(d.ws, addr)
	}
	d.mu.Unlock()
	return nil
}

// closing: err is the end of this Deliverer or of its pool, not a failure to retry.
func (d *Deliverer) closing(err error) bool {
	return d.ctx.Err() != nil || errors.Is(err, pool.ErrClosed)
}

// pause n: the back-off before retry n (0-based): 100 ms doubling to 10 s, holding nothing.
func (d *Deliverer) pause(n int) error {
	delay := 100 * time.Millisecond
	for i := 0; i < n && delay < 10*time.Second; i++ {
		delay *= 2
	}
	if delay > 10*time.Second {
		delay = 10 * time.Second
	}
	t := time.NewTimer(delay)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-d.ctx.Done():
		return d.ctx.Err()
	}
}

// stamp: the host clock as the kernel's arrival stamp [sec, nsec].
func stamp(t time.Time) []any { return []any{t.Unix(), int64(t.Nanosecond())} }

// placeValue: a place as the kernel reads it, {s, i, thread}.
func placeValue(p chain.Place) map[string]any {
	return map[string]any{"s": p.S, "i": p.I, "thread": p.Thread}
}

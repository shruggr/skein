package chain

// A watch from app code (plans/skein-next/plan-facts-index-step5.md; the design addendum 2026-12-04:
// "an app declares what it wants to know about when it changes"). An instance's app EMITS the fact
//
//	<app>/watching/<watched>/<rest>        {}
//
// where <watched> is a name of the node's facts less "chain/" — tx/<txid> or output/<txid>.<vout> —
// and the callback is <app>/<rest>, the event row the app hears the node's events on (always under the
// app's own name). Watches follows those facts and registers each with the node: the request
// `POST /chain/watch?watcher=<handle>&callback=<app>/<rest>` with body dag-cbor {name: <watched>},
// flagged `service: "chain"` as the register arrival is, committed on the node's queue. The node's own
// code checks it (chain.watch: 400 ERR_WATCHER, 400 ERR_WATCH, 409 ERR_KNOWN), states the watcher fact
// `chain/watcher/<watched>/<handle>/<callback>` and decides who is told; delivery carries the events.
//
// The watcher is the instance whose step emitted the fact (the notice's handle), never anything inside
// the fact. Nothing here judges a name: it is split only to build the request; the node refuses what it
// does not take. Nothing is kept in host records: the instance's facts and the node's watcher facts are
// the only state. A notice of the fact registers it; the start, and an instance's `failed` notice, read
// every `<app>/watching/` fact of the instance and send each one the node has no watcher fact for (a
// stop between the app's save and the node's commit loses nothing).
//
// An instance whose image holds its own chain app (OwnChain) does not use the node: it is skipped (no
// path for its app-code watches in this step).

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/pool"
)

// WatchingWord: the second segment of an app's watch fact, `<app>/watching/…`.
const WatchingWord = "watching"

// WatchInstance: what Watches reads of an instance (boot.Instance's fields it needs).
type WatchInstance struct {
	Handle   string
	Apps     []string
	OwnChain bool
}

// WatchesConfig of a Watches. Instances is required.
type WatchesConfig struct {
	// Instances: the install's instances (the host's instance records); one whose record cannot be read
	// is left out by the function (its watches are read once it can be).
	Instances func() ([]WatchInstance, error)
	// Stopped (BUILD-host H5): whether the host has stopped an instance. Its watches are skipped (a
	// kept one dropped: the fact stays in the instance and ReadWhole at its start reads it again). Nil:
	// none is stopped.
	Stopped func(handle string) bool
	// Log: nil → slog.Default().
	Log *slog.Logger
}

// Watch: one app watch fact, as the host carries it to the node.
type Watch struct {
	Handle   string // the watcher: the instance that emitted the fact
	Watched  string // tx/<txid> | output/<txid>.<vout> (as the fact names it; the node judges it)
	Callback string // <app>/<rest>
}

// Name: the node's watcher fact of w, `chain/watcher/<watched>/<handle>/<callback>`.
func (w Watch) Name() string {
	return "chain/watcher/" + w.Watched + "/" + w.Handle + "/" + w.Callback
}

// ParseWatching: an app's watch fact name `<app>/watching/<kind>/<id>/<rest…>` → its watched name
// (<kind>/<id>) and callback (<app>/<rest…>); false when the name has not that form (no segment
// empty). The segments are not judged: the node's check does that.
func ParseWatching(name string) (watched, callback string, ok bool) {
	segs := strings.Split(name, "/")
	if len(segs) < 5 || segs[1] != WatchingWord {
		return "", "", false
	}
	for _, s := range segs {
		if s == "" {
			return "", "", false
		}
	}
	return segs[2] + "/" + segs[3], segs[0] + "/" + strings.Join(segs[4:], "/"), true
}

// Watches: see the file comment. Safe for concurrent use.
type Watches struct {
	s         *Service
	instances func() ([]WatchInstance, error)
	stopped   func(handle string) bool
	log       *slog.Logger

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
	wakeCh chan struct{}

	mu      sync.Mutex
	started bool
	closed  bool
	pending map[Watch]struct{} // from notices (and retries)
	full    map[string]bool    // handles to read whole (a `failed` notice)
	all     bool               // every instance to read whole (the start)

	// Test hook (nil in use): called after each registration attempt.
	onSent func(w Watch, code string, err error)
}

// NewWatches: a Watches over the chain service s (its pool and node). Nothing runs until Start; notices
// before it are kept.
func NewWatches(s *Service, c WatchesConfig) (*Watches, error) {
	if s == nil || c.Instances == nil {
		return nil, errors.New("chain: NewWatches needs the chain service and WatchesConfig.Instances")
	}
	log := c.Log
	if log == nil {
		log = slog.Default()
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Watches{s: s, instances: c.Instances, stopped: c.Stopped, log: log, ctx: ctx, cancel: cancel, wakeCh: make(chan struct{}, 1),
		pending: map[Watch]struct{}{}, full: map[string]bool{}}, nil
}

// Notices: Watches' part of the pool's one sink. An `emit` notice of any instance but the node whose
// address is an app's watch fact is kept and the loop woken; a `failed` notice of such an instance
// asks for a whole read of it (the kernel may have discarded emits). Never blocks, never calls the pool.
func (w *Watches) Notices(handle string, ns []pool.Notice) {
	if handle == w.s.node {
		return
	}
	woke := false
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return
	}
	for _, n := range ns {
		switch n.Op {
		case "failed":
			w.full[handle], woke = true, true
		case "emit":
			e, err := DecodeEmit(n.V)
			if err != nil {
				continue
			}
			watched, callback, ok := ParseWatching(e.Address)
			if !ok {
				continue
			}
			w.pending[Watch{Handle: handle, Watched: watched, Callback: callback}], woke = struct{}{}, true
		}
	}
	started := w.started
	w.mu.Unlock()
	if woke && started {
		wakeUp(w.wakeCh)
	}
}

func wakeUp(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// ReadWhole (BUILD-host H5): every `<app>/watching/` fact of handle read again (by the loop) and each
// one the node has no watcher fact for sent — the host's start of a stopped instance.
func (w *Watches) ReadWhole(handle string) {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return
	}
	w.full[handle] = true
	started := w.started
	w.mu.Unlock()
	if started {
		wakeUp(w.wakeCh)
	}
}

func (w *Watches) isStopped(handle string) bool { return w.stopped != nil && w.stopped(handle) }

// Start: once, after delivery's Resume: every instance's watch facts read (by the loop) and each one
// the node has no watcher fact for sent; then the loop goes on with the notices.
func (w *Watches) Start() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return errors.New("chain: Watches closed")
	}
	if w.started {
		return errors.New("chain: Watches started already")
	}
	w.started, w.all = true, true
	w.wg.Add(1)
	go w.loop()
	wakeUp(w.wakeCh)
	return nil
}

// Close: the loop stopped and waited for. Call it before delivery's Close and the pool's.
func (w *Watches) Close() {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return
	}
	w.closed = true
	w.mu.Unlock()
	w.cancel()
	w.wg.Wait()
}

func (w *Watches) loop() {
	defer w.wg.Done()
	failures := 0
	for {
		select {
		case <-w.ctx.Done():
			return
		case <-w.wakeCh:
		}
		if w.pass() {
			failures = 0
			continue
		}
		// Something was not sent (a Go failure): again after a pause, holding nothing.
		if err := Pause(w.ctx, failures); err != nil {
			return
		}
		failures++
		wakeUp(w.wakeCh)
	}
}

// Pause n: the back-off before retry n (0-based): 100 ms doubling to 10 s (the host's Submits uses it
// too). ctx done: its error.
func Pause(ctx context.Context, n int) error {
	d := 100 * time.Millisecond
	for i := 0; i < n && d < 10*time.Second; i++ {
		d *= 2
	}
	if d > 10*time.Second {
		d = 10 * time.Second
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// pass: the whole reads asked for, then every watch kept, each sent unless the node has it. → false
// when something must be tried again (it is kept).
func (w *Watches) pass() bool {
	w.mu.Lock()
	all, full := w.all, w.full
	w.all, w.full = false, map[string]bool{}
	w.mu.Unlock()
	ok := true
	if all || len(full) > 0 {
		if err := w.readWhole(all, full); err != nil {
			if w.ctx.Err() == nil {
				w.log.Warn("chain: reading the instances' watch facts", "error", err)
			}
			w.mu.Lock()
			w.all = w.all || all
			for h := range full {
				w.full[h] = true
			}
			w.mu.Unlock()
			ok = false
		}
	}
	w.mu.Lock()
	ws := make([]Watch, 0, len(w.pending))
	for x := range w.pending {
		ws = append(ws, x)
	}
	w.pending = map[Watch]struct{}{}
	w.mu.Unlock()
	for _, x := range ws {
		if w.ctx.Err() != nil {
			return true
		}
		if w.isStopped(x.Handle) {
			continue // dropped: ReadWhole at its start reads the fact again
		}
		if err := w.register(x); err != nil {
			if w.ctx.Err() == nil {
				w.log.Warn("chain: a watch not sent to the node; again later", "watcher", x.Handle, "name", x.Watched, "callback", x.Callback, "error", err)
			}
			w.mu.Lock()
			w.pending[x] = struct{}{}
			w.mu.Unlock()
			ok = false
		}
	}
	return ok
}

// readWhole: every instance (all) or those named, every app of each, its `<app>/watching/` facts read
// on a view of it, each kept.
func (w *Watches) readWhole(all bool, handles map[string]bool) error {
	ins, err := w.instances()
	if err != nil {
		return err
	}
	var first error
	for _, in := range ins {
		if in.Handle == w.s.node || in.OwnChain || (!all && !handles[in.Handle]) || w.isStopped(in.Handle) {
			continue
		}
		for _, app := range in.Apps {
			names, err := w.watchFacts(in.Handle, app)
			if err != nil {
				if first == nil {
					first = fmt.Errorf("%s: %w", in.Handle, err)
				}
				continue
			}
			w.mu.Lock()
			for _, n := range names {
				if watched, callback, ok := ParseWatching(n); ok {
					w.pending[Watch{Handle: in.Handle, Watched: watched, Callback: callback}] = struct{}{}
				}
			}
			w.mu.Unlock()
		}
	}
	return first
}

// watchFacts: the names of handle's facts under `<app>/watching/` (the latest of each).
func (w *Watches) watchFacts(handle, app string) ([]string, error) {
	rows, err := w.events(handle, map[string]any{"prefix": app + "/" + WatchingWord + "/", "latest": true})
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(rows))
	for _, r := range rows {
		m, _ := r.(map[string]any)
		n, ok := m["name"].(string)
		if !ok {
			return nil, errors.New("events: a row that names no fact")
		}
		names = append(names, n)
	}
	return names, nil
}

// events: handle's event index for q, on a view of it (no state: nothing).
func (w *Watches) events(handle string, q map[string]any) ([]any, error) {
	var list []any
	err := w.s.p.View(w.ctx, handle, func(c *pool.Call) error {
		r, err := c.Op("events", q)
		if err != nil {
			return err
		}
		if r.Error != "" {
			return fmt.Errorf("events: %s", r.Error)
		}
		v, err := r.Value()
		if err != nil {
			return err
		}
		l, ok := v.([]any)
		if !ok {
			return fmt.Errorf("events: not a list: %T", v)
		}
		list = l
		return nil
	})
	if errors.Is(err, pool.ErrNoState) {
		return nil, nil
	}
	return list, err
}

// register: x to the node unless its watcher fact is there already. A refusal of the node is logged
// and not kept (ERR_KNOWN: it is there); a Go failure is returned (tried again).
func (w *Watches) register(x Watch) error {
	have, err := w.events(w.s.node, map[string]any{"name": x.Name(), "latest": true})
	if err != nil {
		return err
	}
	if len(have) > 0 {
		return nil
	}
	c, err := w.s.nodeArrival(w.ctx, "/chain/watch", watchArrival(x, time.Now()))
	code, refused, why := RefusalOf(c)
	if w.onSent != nil {
		w.onSent(x, code, err)
	}
	if err != nil {
		return err
	}
	switch {
	case !refused:
		w.log.Info("chain: a watch registered at the node", "watcher", x.Handle, "name", x.Watched, "callback", x.Callback)
	case code == "ERR_KNOWN":
	default:
		w.log.Warn("chain: the node refused an app's watch", "watcher", x.Handle, "name", x.Watched, "callback", x.Callback, "code", code, "why", why)
	}
	return nil
}

// watchArrival: the watch request arrival (the chain app's row /chain/watch), built as the register
// arrival is (registerArrival): flagged `service: "chain"`, the watcher and callback in the query
// (escaped), the watched name in the body.
func watchArrival(x Watch, now time.Time) map[string]any {
	return map[string]any{
		"request": map[string]any{"kind": "request", "payload": map[string]any{
			"method":  "POST",
			"path":    "/chain/watch",
			"query":   "?watcher=" + url.QueryEscape(x.Handle) + "&callback=" + url.QueryEscape(x.Callback),
			"headers": map[string]any{},
			"body":    dagcbor.MustEncode(map[string]any{"name": x.Watched}),
		}},
		"time":    stamp(now),
		"service": "chain",
	}
}

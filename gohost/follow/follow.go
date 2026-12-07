// Package follow is the host's ONE follower (design 2026-12-05 section 4; plan-chain-slice-answers.md
// "Subscriptions"). An instance subscribes to a fact of another source by stating the fact
//
//	<app>/subscription/<source>/<fact name>    {route: <one of its routes>}
//
// (<source>: an instance's handle, or `chain`; the rest the fact's full name; `route: null` in a later
// version ends it). When the fact gets a new version at its source, the follower PINGS the route: the
// arrival {name: <route>, event: {source, fact}, time} through the instance's CHECK and COMMIT. The
// kernel checks the subscription, reads the fact itself from its source and refuses a version not
// newer than the one it took (ERR_NOT_NEWER), so nothing the follower says is trusted and a ping too
// many costs one check.
//
// The table (source, fact) → (instance, route) is in memory only: filled at Start by reading every
// instance's apps' `<app>/subscription/` facts (the `events` op on a view), kept current from the emit
// notices. Changes: an instance's facts from its emit notices; the chain's from the chain service's
// fired names (Changed). A subscription read at the start or at an instance's start, or newly stated,
// whose fact already exists at its source is pinged once. While a ping waits, more changes of the same
// fact only mark it again: one ping runs. A stopped instance is not pinged; its start reads it again.
package follow

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/pool"
)

// Word: the second segment of a subscription fact's name.
const Word = "subscription"

// Instance: what the follower reads of an instance: its handle and its apps' names.
type Instance struct {
	Handle string
	Apps   []string
}

// Config of a Follower. Pool and Instances are required.
type Config struct {
	Pool *pool.Pool
	// Instances: the instances the host runs, with their apps (host.Host.Instances).
	Instances func() ([]Instance, error)
	// Stopped: whether the host has stopped an instance (it is not pinged). Nil: none is.
	Stopped func(handle string) bool
	// Log: nil → slog.Default().
	Log *slog.Logger
}

// Subscription: one parsed subscription fact name.
type Subscription struct {
	App, Source, Fact string
}

// Parse: `<app>/subscription/<source>/<fact…>` → its parts; false when the name has not that form.
func Parse(name string) (Subscription, bool) {
	segs := strings.SplitN(name, "/", 4)
	if len(segs) != 4 || segs[1] != Word || segs[0] == "" || segs[2] == "" || segs[3] == "" {
		return Subscription{}, false
	}
	return Subscription{App: segs[0], Source: segs[2], Fact: segs[3]}, true
}

type fact struct{ source, name string }

type sub struct{ handle, route string }

// job: one ping to run (pending maps it to first: run only when the fact exists at its source — a
// subscription read or newly stated, not a change).
type job struct {
	handle, route string
	at            fact
}

// Follower: see the package comment. Safe for concurrent use.
type Follower struct {
	c   Config
	log *slog.Logger

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
	wakeCh chan struct{}

	mu      sync.Mutex
	started bool
	closed  bool
	table   map[fact]map[sub]bool        // who follows each fact
	subs    map[string]map[string]fact   // handle → subscription fact name → the fact it names
	routes  map[string]map[string]string // handle → subscription fact name → its route
	pending map[job]bool                 // the pings to run; true: first (only if the fact exists)
	reread  map[string]bool              // instances whose subscriptions are read again
	all     bool                         // every instance read (the start)

	// Test hook (nil in use): after each ping, its outcome code ("" committed, "-" skipped: no fact).
	onPing func(handle, route string, at fact, code string, err error)
}

// New: a Follower that does nothing until Start; notices before it are kept.
func New(c Config) (*Follower, error) {
	if c.Pool == nil || c.Instances == nil {
		return nil, errors.New("follow: Config.Pool and Config.Instances are required")
	}
	log := c.Log
	if log == nil {
		log = slog.Default()
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Follower{c: c, log: log, ctx: ctx, cancel: cancel, wakeCh: make(chan struct{}, 1),
		table: map[fact]map[sub]bool{}, subs: map[string]map[string]fact{}, routes: map[string]map[string]string{},
		pending: map[job]bool{}, reread: map[string]bool{}}, nil
}

// Start: every instance's subscriptions read (by the loop) and each whose fact exists pinged once;
// then the loop goes on with the changes.
func (f *Follower) Start() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return errors.New("follow: closed")
	}
	if f.started {
		return errors.New("follow: started already")
	}
	f.started, f.all = true, true
	f.wg.Add(1)
	go f.loop()
	wakeUp(f.wakeCh)
	return nil
}

// Close: the loop stopped and waited for. Call it before the pool's Close.
func (f *Follower) Close() {
	f.mu.Lock()
	if f.closed {
		f.mu.Unlock()
		return
	}
	f.closed = true
	f.mu.Unlock()
	f.cancel()
	f.wg.Wait()
}

// Notices: the follower's part of the pool's one sink. An emit of a subscription fact updates the
// table (a new one, whose fact exists, is pinged once); an emit of any fact pings its followers; a
// `failed` notice reads the instance's subscriptions again and pings every follower of its facts
// (the kernel may have dropped emits). Never blocks, never calls the pool.
func (f *Follower) Notices(handle string, ns []pool.Notice) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return
	}
	woke := false
	for _, n := range ns {
		switch n.Op {
		case "failed":
			f.reread[handle] = true
			for at, ss := range f.table {
				if at.source == handle {
					f.changedLocked(at, ss)
				}
			}
			woke = true
		case "emit":
			e, err := pool.DecodeEmit(n.V)
			if err != nil {
				continue
			}
			if s, ok := Parse(e.Address); ok {
				route, _ := routeOf(e.Message)
				f.stateLocked(handle, e.Address, s, route, true)
			}
			at := fact{source: handle, name: e.Address}
			if ss := f.table[at]; len(ss) > 0 {
				f.changedLocked(at, ss)
			}
			woke = true
		}
	}
	if woke && f.started {
		wakeUp(f.wakeCh)
	}
}

// Changed: the chain's facts a save wrote, after its sync (the chain service's Fired): each
// followed one pinged. Never blocks, never calls the pool.
func (f *Follower) Changed(source string, names []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return
	}
	woke := false
	for _, n := range names {
		at := fact{source: source, name: n}
		if ss := f.table[at]; len(ss) > 0 {
			f.changedLocked(at, ss)
			woke = true
		}
	}
	if woke && f.started {
		wakeUp(f.wakeCh)
	}
}

// InstanceStarted (BUILD-host H5): the host started a stopped instance: its subscriptions read again
// and each whose fact exists pinged once.
func (f *Follower) InstanceStarted(handle string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return
	}
	f.reread[handle] = true
	if f.started {
		wakeUp(f.wakeCh)
	}
}

// Following: the (handle, route) pairs following source's fact now, sorted (tests, diagnostics).
func (f *Follower) Following(source, name string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for s := range f.table[fact{source, name}] {
		out = append(out, s.handle+" "+s.route)
	}
	sort.Strings(out)
	return out
}

// changedLocked: a change of at: a ping of each follower (a waiting one is only marked again).
func (f *Follower) changedLocked(at fact, ss map[sub]bool) {
	for s := range ss {
		j := job{handle: s.handle, route: s.route, at: at}
		f.pending[j] = false // a change: the fact exists
	}
}

// stateLocked: handle's subscription fact name now says route ("" ends it); first: a new one is pinged
// once if its fact exists.
func (f *Follower) stateLocked(handle, name string, s Subscription, route string, first bool) {
	at := fact{source: s.Source, name: s.Fact}
	if old, ok := f.routes[handle][name]; ok {
		if old == route {
			return
		}
		delete(f.table[at], sub{handle, old})
		if len(f.table[at]) == 0 {
			delete(f.table, at)
		}
		delete(f.routes[handle], name)
		delete(f.subs[handle], name)
	}
	if route == "" {
		return
	}
	if f.table[at] == nil {
		f.table[at] = map[sub]bool{}
	}
	f.table[at][sub{handle, route}] = true
	if f.routes[handle] == nil {
		f.routes[handle], f.subs[handle] = map[string]string{}, map[string]fact{}
	}
	f.routes[handle][name], f.subs[handle][name] = route, at
	if first {
		j := job{handle: handle, route: route, at: at}
		if _, waiting := f.pending[j]; !waiting {
			f.pending[j] = true
		}
	}
}

// replaceLocked: handle's subscriptions as read whole (names → routes): every one not read is dropped.
func (f *Follower) replaceLocked(handle string, read map[string]string) {
	for name := range f.routes[handle] {
		if _, ok := read[name]; !ok {
			s, _ := Parse(name)
			f.stateLocked(handle, name, s, "", false)
		}
	}
	for name, route := range read {
		s, _ := Parse(name)
		f.stateLocked(handle, name, s, route, false)
		if route != "" {
			j := job{handle: handle, route: route, at: fact{s.Source, s.Fact}}
			if _, waiting := f.pending[j]; !waiting {
				f.pending[j] = true
			}
		}
	}
}

// routeOf: a subscription record's route; "" for null (ended) or none.
func routeOf(rec dagcbor.Raw) (string, error) {
	m, err := dagcbor.Map(rec)
	if err != nil {
		return "", err
	}
	r, _ := m["route"].(string)
	return r, nil
}

func wakeUp(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

func (f *Follower) stopped(handle string) bool { return f.c.Stopped != nil && f.c.Stopped(handle) }

func (f *Follower) loop() {
	defer f.wg.Done()
	failures := 0
	for {
		select {
		case <-f.ctx.Done():
			return
		case <-f.wakeCh:
		}
		if f.pass() {
			failures = 0
			continue
		}
		if err := Pause(f.ctx, failures); err != nil {
			return
		}
		failures++
		wakeUp(f.wakeCh)
	}
}

// Pause n: the back-off before retry n (0-based): 100 ms doubling to 10 s. ctx done: its error.
func Pause(ctx context.Context, n int) error {
	d := 100 * time.Millisecond
	for i := 0; i < n && d < 10*time.Second; i++ {
		d *= 2
	}
	d = min(d, 10*time.Second)
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// pass: the reads asked for, then every ping waiting. → false when something must be tried again (it
// is kept).
func (f *Follower) pass() bool {
	f.mu.Lock()
	all, reread := f.all, f.reread
	f.all, f.reread = false, map[string]bool{}
	f.mu.Unlock()
	ok := true
	if all || len(reread) > 0 {
		if err := f.readWhole(all, reread); err != nil {
			if f.ctx.Err() == nil {
				f.log.Warn("follow: reading the instances' subscriptions; again later", "error", err)
			}
			ok = false
		}
	}
	f.mu.Lock()
	jobs := f.pending
	f.pending = map[job]bool{}
	f.mu.Unlock()
	for j, first := range jobs {
		if f.ctx.Err() != nil {
			return true
		}
		if f.stopped(j.handle) {
			continue // its start reads it again
		}
		code, err := f.ping(j, first)
		if f.onPing != nil {
			f.onPing(j.handle, j.route, j.at, code, err)
		}
		if err != nil && !errors.Is(err, pool.ErrStopped) {
			if f.ctx.Err() == nil {
				f.log.Warn("follow: a ping not run; again later", "instance", j.handle, "route", j.route, "source", j.at.source, "fact", j.at.name, "error", err)
			}
			f.mu.Lock()
			if _, waiting := f.pending[j]; !waiting {
				f.pending[j] = first
			}
			f.mu.Unlock()
			ok = false
		}
	}
	return ok
}

// readWhole: every instance (all) or those named, every app of each, its subscription facts read
// on a view of it; the table's entries of each instance read replaced by what was read.
func (f *Follower) readWhole(all bool, handles map[string]bool) error {
	ins, err := f.c.Instances()
	if err != nil {
		f.mu.Lock()
		f.all = f.all || all
		for h := range handles {
			f.reread[h] = true
		}
		f.mu.Unlock()
		return err
	}
	var first error
	for _, in := range ins {
		if (!all && !handles[in.Handle]) || f.stopped(in.Handle) {
			continue
		}
		read := map[string]string{}
		var ierr error
		for _, app := range in.Apps {
			rows, err := f.events(in.Handle, map[string]any{"prefix": app + "/" + Word + "/", "latest": true})
			if err != nil {
				ierr = err
				break
			}
			for _, r := range rows {
				m, _ := r.(map[string]any)
				name, _ := m["name"].(string)
				if _, ok := Parse(name); !ok {
					continue
				}
				rec, _ := m["record"].(map[string]any)
				route, _ := rec["route"].(string)
				read[name] = route
			}
		}
		f.mu.Lock()
		if ierr != nil {
			f.reread[in.Handle] = true
			if first == nil {
				first = fmt.Errorf("%s: %w", in.Handle, ierr)
			}
		} else {
			f.replaceLocked(in.Handle, read)
		}
		f.mu.Unlock()
	}
	return first
}

// events: handle's `events` answer for q, on a view of it (no state: nothing).
func (f *Follower) events(handle string, q map[string]any) ([]any, error) {
	var list []any
	err := f.c.Pool.View(f.ctx, handle, func(c *pool.Call) error {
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

// ping: the arrival through j's instance: CHECK, then COMMIT, in one job. first: only when the fact
// exists at its source (read by the kernel, on a view of the instance). → the kernel's refusal code
// ("" committed; "-" not run: no such fact); an error is the host's (tried again).
func (f *Follower) ping(j job, first bool) (string, error) {
	if first {
		rows, err := f.events(j.handle, map[string]any{"source": j.at.source, "name": j.at.name, "latest": true})
		if err != nil {
			if strings.Contains(err.Error(), "no such source") {
				return "-", nil
			}
			return "", err
		}
		if len(rows) == 0 {
			return "-", nil
		}
	}
	arrival := map[string]any{"name": j.route, "event": map[string]any{"source": j.at.source, "fact": j.at.name}, "time": stamp(time.Now())}
	var code string
	err := f.c.Pool.Job(f.ctx, j.handle, func(w *pool.Writer) error {
		r, err := w.Check(arrival)
		if err != nil {
			return err
		}
		if r.Error != "" {
			return fmt.Errorf("check: %s", r.Error)
		}
		fs, err := dagcbor.Fields(r.OK)
		if err != nil {
			return err
		}
		if ref, ok := fs["refused"]; ok {
			code = refusalCode(ref)
			return nil
		}
		if _, ok := fs["ready"]; !ok {
			return errors.New("check answered neither refused nor ready")
		}
		cm, err := w.Commit(arrival, r)
		if errors.Is(err, pool.ErrNotProcessed) {
			// Design 2c: the ping IS recorded (its write 1: the version taken); its processing is
			// the instance's next writer's. Delivered.
			f.log.Warn("follow: a ping recorded, its processing left to the instance's next writer", "instance", j.handle, "error", err)
			return nil
		}
		if err != nil {
			return err
		}
		if cm.Reply.Error != "" {
			return fmt.Errorf("commit: %s", cm.Reply.Error)
		}
		cf, err := dagcbor.Fields(cm.Reply.OK)
		if err != nil {
			return err
		}
		if ref, ok := cf["refused"]; ok {
			code = refusalCode(ref)
		}
		return nil
	})
	switch code {
	case "", "ERR_NOT_NEWER", "ERR_NOT_SUBSCRIBED", "ERR_NO_FACT":
	default:
		f.log.Warn("follow: a ping refused by the instance", "instance", j.handle, "route", j.route, "source", j.at.source, "fact", j.at.name, "code", code)
	}
	return code, err
}

func refusalCode(raw dagcbor.Raw) string {
	m, err := dagcbor.Map(raw)
	if err != nil {
		return "?"
	}
	c, _ := m["code"].(string)
	return c
}

func stamp(t time.Time) []any { return []any{t.Unix(), int64(t.Nanosecond())} }

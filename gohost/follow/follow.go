// Package follow is the host's ONE follower (design 2026-12-05 section 4; plan-chain-slice-answers.md
// "Subscriptions"). An instance subscribes to a fact of another source by stating the fact
//
//	<app>/subscription/<source>/<fact name>    {route: <one of its routes>}
//
// (<source>: an instance's handle, or `chain`; the rest the fact's full name; `route: null` in a later
// version ends it). When the fact gets a new version at its source, the follower PINGS the route: the
// arrival {name: <route>, event: {source, fact}, time} through the instance's CHECK and COMMIT. The
// kernel checks the subscription, reads the fact itself from its source and takes ONE version: the
// latest when it took none, else the next after the one it took (refusing with ERR_NOT_NEWER when
// there is none), so nothing the follower says is trusted and a ping too many costs one check. The
// follower pings the route again in the same job until ERR_NOT_NEWER: every version is delivered, in
// order.
//
// The table (source, fact) → (instance, route) is in memory only: filled at Start by reading every
// instance's apps' `<app>/subscription/` facts (the `events` op on a view), kept current from the emit
// notices. Changes: an instance's facts from its emit notices; the chain's from the chain service's
// fired names (Changed). A subscription read at the start or at an instance's start, or newly stated,
// whose fact already exists at its source is pinged once. While a ping waits, more changes of the same
// fact only mark it again: one ping runs. A stopped instance is not pinged; its start reads it again.
//
// EACH INSTANCE HAS ITS OWN QUEUE (plan-host-cleanups.md follow-up B): the pings to one instance are
// handed in one at a time, in the order they were first marked; pings to different instances never wait
// on each other. A queue is worked by its own goroutine while it has work; a stopped or removed instance's
// queue ends (its pings dropped), and its start makes a clean one that reads its subscriptions again.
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
	"github.com/shruggr/skein/gohost/store"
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

// job: one ping to run (a queue maps it to first: run only when the fact exists at its source — a
// subscription read or newly stated, not a change).
type job struct {
	handle, route string
	at            fact
}

// queue: one instance's waiting pings, in the order first marked, each once (first: as job), and whether
// its subscriptions are read again; running: its goroutine is working it.
type queue struct {
	order   []job
	first   map[job]bool
	reread  bool
	running bool
}

func newQueue() *queue { return &queue{first: map[job]bool{}} }

func (q *queue) idle() bool { return !q.reread && len(q.order) == 0 }

// Follower: see the package comment. Safe for concurrent use.
type Follower struct {
	c   Config
	log *slog.Logger

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu      sync.Mutex
	started bool
	closed  bool
	table   map[fact]map[sub]bool        // who follows each fact
	subs    map[string]map[string]fact   // handle → subscription fact name → the fact it names
	routes  map[string]map[string]string // handle → subscription fact name → its route
	queues  map[string]*queue            // handle → its waiting pings and reads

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
	return &Follower{c: c, log: log, ctx: ctx, cancel: cancel,
		table: map[fact]map[sub]bool{}, subs: map[string]map[string]fact{}, routes: map[string]map[string]string{},
		queues: map[string]*queue{}}, nil
}

// Start: every running instance's subscriptions read (each by its queue) and each whose fact exists
// pinged once; the queues kept before it worked; then each queue goes on with its changes.
func (f *Follower) Start() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return errors.New("follow: closed")
	}
	if f.started {
		return errors.New("follow: started already")
	}
	f.started = true
	for h := range f.queues {
		f.kickLocked(h)
	}
	f.wg.Add(1)
	go f.readAll()
	return nil
}

// Close: every queue's goroutine stopped and waited for. Call it before the pool's Close.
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

// queueLocked: handle's queue, made when none.
func (f *Follower) queueLocked(handle string) *queue {
	q := f.queues[handle]
	if q == nil {
		q = newQueue()
		f.queues[handle] = q
	}
	return q
}

// markLocked: j waiting in its instance's queue. A change (first false) marks a waiting ping as a change;
// a read or new subscription (first true) leaves a waiting ping as it is.
func (f *Follower) markLocked(j job, first bool) {
	q := f.queueLocked(j.handle)
	if was, waiting := q.first[j]; waiting {
		if !first && was {
			q.first[j] = false
		}
	} else {
		q.first[j] = first
		q.order = append(q.order, j)
	}
	f.kickLocked(j.handle)
}

// rereadLocked: handle's subscriptions read again by its queue.
func (f *Follower) rereadLocked(handle string) {
	f.queueLocked(handle).reread = true
	f.kickLocked(handle)
}

// kickLocked: handle's queue worked by its goroutine (one started when none runs; none before Start or
// after Close).
func (f *Follower) kickLocked(handle string) {
	q := f.queues[handle]
	if q == nil || q.running || q.idle() || !f.started || f.closed {
		return
	}
	q.running = true
	f.wg.Add(1)
	go f.work(handle, q)
}

// Notices: the follower's part of the pool's one sink. An emit of a subscription fact updates the
// table (a new one, whose fact exists, is pinged once); an emit of any fact pings its followers; a
// `failed` notice reads the instance's subscriptions again and pings every follower of its facts
// (the kernel may have dropped emits). The chain instance's own facts (handle `chain`) are nobody's
// source: the source `chain` is the chain's records (Changed), so its emits and its `failed` ping no
// follower (its subscriptions, as a subscriber, are kept as any instance's). Never blocks, never calls
// the pool.
func (f *Follower) Notices(handle string, ns []pool.Notice) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return
	}
	source := handle != store.ChainSource // its facts are a source others follow
	for _, n := range ns {
		switch n.Op {
		case "failed":
			f.rereadLocked(handle)
			for at, ss := range f.table {
				if source && at.source == handle {
					f.changedLocked(at, ss)
				}
			}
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
			if ss := f.table[at]; source && len(ss) > 0 {
				f.changedLocked(at, ss)
			}
		}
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
	for _, n := range names {
		at := fact{source: source, name: n}
		if ss := f.table[at]; len(ss) > 0 {
			f.changedLocked(at, ss)
		}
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
	f.rereadLocked(handle)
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
		f.markLocked(job{handle: s.handle, route: s.route, at: at}, false) // a change: the fact exists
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
		f.markLocked(job{handle: handle, route: route, at: at}, true)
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
			f.markLocked(job{handle: handle, route: route, at: fact{s.Source, s.Fact}}, true)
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

func (f *Follower) stopped(handle string) bool { return f.c.Stopped != nil && f.c.Stopped(handle) }

// readAll (the start): every running instance's queue told to read its subscriptions; the instances
// asked again after a back-off while they cannot be listed.
func (f *Follower) readAll() {
	defer f.wg.Done()
	for failures := 0; ; failures++ {
		ins, err := f.c.Instances()
		if err == nil {
			f.mu.Lock()
			for _, in := range ins {
				f.rereadLocked(in.Handle)
			}
			f.mu.Unlock()
			return
		}
		f.log.Warn("follow: listing the instances; again later", "error", err)
		if Pause(f.ctx, failures) != nil {
			return
		}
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

// work: handle's queue q, pass after pass, until it is idle (the goroutine ends; the next mark starts
// another), the instance is stopped (the queue ends, its pings dropped: its start reads it again), or the
// follower closes. A pass: the read asked for, then every ping waiting, in order, one at a time; a ping
// the host could not run is kept (after the pass's others) and the queue backs off.
func (f *Follower) work(handle string, q *queue) {
	defer f.wg.Done()
	failures := 0
	for {
		if f.ctx.Err() != nil {
			return
		}
		stopped := f.stopped(handle)
		f.mu.Lock()
		if stopped || q.idle() {
			q.running = false
			if stopped && f.queues[handle] == q {
				delete(f.queues, handle)
			}
			f.mu.Unlock()
			return
		}
		reread, order, first := q.reread, q.order, q.first
		q.reread, q.order, q.first = false, nil, map[job]bool{}
		f.mu.Unlock()
		if f.pass(handle, reread, order, first) {
			failures = 0
			continue
		}
		if Pause(f.ctx, failures) != nil {
			return
		}
		failures++
	}
}

// pass: handle's subscriptions read (reread), then the pings in order. → false when something must be
// tried again (it is kept in the queue).
func (f *Follower) pass(handle string, reread bool, order []job, first map[job]bool) bool {
	ok := true
	if reread {
		if err := f.readOne(handle); err != nil {
			if f.ctx.Err() == nil {
				f.log.Warn("follow: reading an instance's subscriptions; again later", "instance", handle, "error", err)
			}
			f.mu.Lock()
			f.queueLocked(handle).reread = true
			f.mu.Unlock()
			ok = false
		}
	}
	for _, j := range order {
		if f.ctx.Err() != nil {
			return true
		}
		if f.stopped(handle) {
			return true // the queue ends at the top of work; its start reads it again
		}
		code, err := f.ping(j, first[j])
		if f.onPing != nil {
			f.onPing(j.handle, j.route, j.at, code, err)
		}
		if err != nil && !errors.Is(err, pool.ErrStopped) {
			if f.ctx.Err() == nil {
				f.log.Warn("follow: a ping not run; again later", "instance", j.handle, "route", j.route, "source", j.at.source, "fact", j.at.name, "error", err)
			}
			f.mu.Lock()
			q := f.queueLocked(handle)
			if _, waiting := q.first[j]; !waiting {
				q.first[j] = first[j]
				q.order = append(q.order, j)
			}
			f.mu.Unlock()
			ok = false
		}
	}
	return ok
}

// readOne: handle's subscription facts, every app of it, read on a view of it; the table's entries of
// handle replaced by what was read. Not run by the host (stopped, removed): nothing.
func (f *Follower) readOne(handle string) error {
	ins, err := f.c.Instances()
	if err != nil {
		return err
	}
	for _, in := range ins {
		if in.Handle != handle {
			continue
		}
		read := map[string]string{}
		for _, app := range in.Apps {
			rows, err := f.events(in.Handle, map[string]any{"prefix": app + "/" + Word + "/", "latest": true})
			if err != nil {
				return err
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
		f.replaceLocked(in.Handle, read)
		f.mu.Unlock()
		return nil
	}
	return nil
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
	// One ping takes ONE version: the latest when the instance took none, else the next after the one
	// it took (plan-chain-module Q-E, G8). The route is pinged again, in the same job, until the
	// kernel answers that no version is newer (ERR_NOT_NEWER) or refuses it otherwise: every version
	// the fact has is delivered, in order, each its own entry.
	// → "" when at least one version was taken and the last answer was ERR_NOT_NEWER.
	var code string
	taken := false
	err := f.c.Pool.Job(f.ctx, j.handle, func(w *pool.Writer) error {
		for {
			c, more, err := f.deliverOne(w, j)
			if err != nil {
				return err
			}
			if c != "" {
				code = c
				if c == "ERR_NOT_NEWER" && taken {
					code = ""
				}
				return nil
			}
			taken = true
			if !more {
				return nil
			}
		}
	})
	switch code {
	case "", "ERR_NOT_NEWER", "ERR_NOT_SUBSCRIBED", "ERR_NO_FACT":
	default:
		f.log.Warn("follow: a ping refused by the instance", "instance", j.handle, "route", j.route, "source", j.at.source, "fact", j.at.name, "code", code)
	}
	return code, err
}

// deliverOne: one ping of j's route on w: its CHECK and COMMIT. → the refusal's code ("" when the
// version was taken), and false when this writer can ask nothing more (the ping recorded, its
// processing left to the instance's next writer).
func (f *Follower) deliverOne(w *pool.Writer, j job) (string, bool, error) {
	arrival := map[string]any{"name": j.route, "event": map[string]any{"source": j.at.source, "fact": j.at.name}, "time": stamp(time.Now())}
	var code string
	more := true
	err := func() error {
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
			more = false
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
	}()
	return code, more, err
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

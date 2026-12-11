// Package follow is the host's DELIVERY SERVICE (plan-host-events.md 5.1 and section 9): a durable
// service of the host's tool (gohost/tell) that delivers every version of a followed fact to every
// route subscribed to it.
//
// A subscription is a service request of the kernel's general call (kernel-zig/src/log.zig srvFact,
// subOf): the subscriber instance states `kernel/srv/sub/<source>/<fact name>` with the record
// {kind: event, event, app: kernel, from: <the app that asked>, request: {route}}; a statement
// {route, end: true} ends that route's. <source> is an instance's handle, or `chain` (the chain
// area's facts); the rest the fact's full name. Each statement is a subscription of its own: no app
// or instance is in the name, two apps of one instance following one fact are two statements under
// one name, and the latest statement of each (from, route) decides whether it is live, as the kernel's
// own delivery check reads them (scheduler.zig pingCheck). The store keeps a name key for every
// `kernel/srv/` fact of a set (store.Engine.Holders): who has stated a name.
//
// TOLD A SAVE, the service works each of its facts:
//   - a fact of a source (an instance's, or the chain area's): the instances holding
//     `kernel/srv/sub/<source>/<name>` (Holders); in each, every statement under that name read from
//     the store and folded per (from, route), the latest deciding; each live route gets a DELIVERY. The
//     chain instance's own facts (the set named `chain`) are followed by no one (plan 6g): a subscriber's
//     source `chain` is the chain area.
//   - a `kernel/srv/sub/…` statement of an instance that does not end its route: one delivery to that
//     route (the kernel takes the fact's latest when the route took none).
//
// A DELIVERY is the arrival {name: <route>, event: {source, fact}, time} through the subscriber's
// CHECK and COMMIT, repeated in one job until the kernel answers that no version is newer
// (ERR_NOT_NEWER): the kernel reads the fact itself from its source and takes ONE version a time — the
// latest when the route took none, else the one after the version it took (its `taken` mark per
// route) — so nothing the service says is trusted, every version is delivered in order, and a
// delivery too many costs one refused check.
//
// EACH INSTANCE HAS ITS OWN QUEUE: one instance's deliveries are handed in one at a time, in the order
// they were first queued; deliveries to different instances never wait on each other. A delivery
// waiting is queued once; a save told while it waits joins it.
//
// A told save is DONE (tell.Work.Done) when each delivery it asked for ended in a kernel answer
// (taken, ERR_NOT_NEWER, any refusal) or was kept for an instance that does not run (tell.Work.Skip:
// the instance's start delivers it), or dropped (no instance: removed). A host error is NOT an end:
// the delivery is tried again after a back-off. So no delivery owed is missed: the fact's save has an
// index entry in the same write, the service's progress never passes it until its deliveries ended,
// and the kernel's `taken` makes any repeat a refused ERR_NOT_NEWER.
//
// Nothing is kept in memory but the deliveries waiting; nothing is read at a start but the saves
// since the service's progress (the tool's catch-up).
//
// A transaction's status is not followed here: an instance follows a transaction by the kernel's own
// follow fact `kernel/chain/tx/<txid hex>`, and the chain status service (gohost/chain/status) hands
// it the chain's status with its proof. A subscription to a chain fact stays a subscription like any
// other (its source `chain`).
package follow

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ipfs/go-cid"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/kernel"
	"github.com/shruggr/skein/gohost/pool"
	"github.com/shruggr/skein/gohost/store"
	"github.com/shruggr/skein/gohost/tell"
)

// Name: the delivery service's name (its progress and records in the tool).
const Name = "follow"

// SubFacts: the names of the subscription statements, `kernel/srv/sub/<source>/<fact>`.
const SubFacts = store.SrvPrefix + "sub/"

// Config of a Follower. Pool and Store are required.
type Config struct {
	Pool  *pool.Pool
	Store store.Engine
	// Log: nil → slog.Default().
	Log *slog.Logger
}

type fact struct{ source, name string }

// job: one delivery to an instance: its route, the fact.
type job struct {
	route string
	at    fact
}

// queue: one instance's waiting deliveries, in the order first queued, each once with the told saves
// waiting on it; running: its goroutine is working it.
type queue struct {
	order   []job
	works   map[job][]*tell.Work
	running bool
}

func (q *queue) idle() bool { return len(q.order) == 0 }

// Follower: see the package comment. Safe for concurrent use.
type Follower struct {
	c   Config
	log *slog.Logger

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu     sync.Mutex
	closed bool
	queues map[string]*queue  // handle → its waiting deliveries (none idle)
	owed   map[*tell.Work]int // a told save → its deliveries not ended

	// Test hooks (nil in use): after each delivery, its outcome code ("" taken); after each read of
	// the store the service makes (Holders, a statement, a set's statements).
	onPing func(handle, route string, at fact, code string, err error)
	onRead func(what string)
}

// New: a Follower; its Service is given to the host's tool.
func New(c Config) (*Follower, error) {
	if c.Pool == nil || c.Store == nil {
		return nil, errors.New("follow: Config.Pool and Config.Store are required")
	}
	log := c.Log
	if log == nil {
		log = slog.Default()
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Follower{c: c, log: log, ctx: ctx, cancel: cancel, queues: map[string]*queue{}, owed: map[*tell.Work]int{}}, nil
}

// Service: the delivery service as the tool takes it: durable, every fact of every instance and of
// the chain area.
func (f *Follower) Service() tell.Service {
	return tell.Service{Name: Name, Durable: true, Handle: f.told,
		Patterns: []tell.Pattern{{}, {Chain: true}}}
}

// Close: every queue's goroutine stopped and waited for. Call it before the tool's and the pool's
// Close. Deliveries not ended stay below the service's progress: the next start tells them again.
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

// target: a delivery to an instance.
type target struct {
	handle string
	j      job
}

// told: the tool's handler: the deliveries w asks for queued (a store read that fails tried again
// after a back-off); w done at once when it asks for none.
func (f *Follower) told(w *tell.Work) {
	var ts []target
	for failures := 0; ; failures++ {
		var err error
		if ts, err = f.targets(w); err == nil {
			break
		}
		if f.ctx.Err() != nil {
			return
		}
		f.log.Warn("follow: reading a told save's subscribers; again later", "save", w.Number, "error", err)
		if tell.Pause(f.ctx, failures) != nil {
			return
		}
	}
	if len(ts) == 0 {
		w.Done()
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return
	}
	for _, t := range ts {
		f.queueLocked(t.handle, t.j, w)
	}
	for _, t := range ts {
		f.kickLocked(t.handle)
	}
}

// queueLocked: j waiting in handle's queue (once), w waiting on it.
func (f *Follower) queueLocked(handle string, j job, w *tell.Work) {
	q := f.queues[handle]
	if q == nil {
		q = &queue{works: map[job][]*tell.Work{}}
		f.queues[handle] = q
	}
	ws, waiting := q.works[j]
	if !waiting {
		q.order = append(q.order, j)
	}
	for _, x := range ws {
		if x == w {
			return
		}
	}
	q.works[j] = append(ws, w)
	f.owed[w]++
}

// kickLocked: handle's queue worked by its goroutine (one started when none runs; none after Close).
func (f *Follower) kickLocked(handle string) {
	q := f.queues[handle]
	if q == nil || q.running || q.idle() || f.closed {
		return
	}
	q.running = true
	f.wg.Add(1)
	go f.work(handle, q)
}

// targets: the deliveries w's facts ask for (the package comment); w.For set: those to that
// instance only.
func (f *Follower) targets(w *tell.Work) ([]target, error) {
	var out []target
	seen := map[target]bool{}
	add := func(t target) {
		if !seen[t] && (w.For == "" || w.For == t.handle) {
			seen[t] = true
			out = append(out, t)
		}
	}
	for _, fa := range w.Facts {
		if !fa.Chain && strings.HasPrefix(fa.Name, SubFacts) && (w.For == "" || w.For == fa.Source) {
			f.read("statement")
			rec, err := w.Record(fa)
			if err != nil {
				return nil, err
			}
			at, ok := subject(fa.Name)
			if s, sok := subOf(rec); ok && sok && !s.end {
				add(target{fa.Source, job{s.route, at}})
			}
		}
		if !fa.Chain && fa.Source == store.ChainSource {
			continue // the chain instance's own facts: nobody's source (plan 6g)
		}
		f.read("holders")
		hs, err := f.c.Store.Holders(SubFacts + fa.Source + "/" + fa.Name)
		if err != nil {
			return nil, err
		}
		for _, h := range hs {
			if w.For != "" && w.For != h {
				continue
			}
			routes, err := f.routes(h, SubFacts+fa.Source+"/"+fa.Name)
			if err != nil {
				return nil, err
			}
			for _, r := range routes {
				add(target{h, job{r, fact{fa.Source, fa.Name}}})
			}
		}
	}
	return out, nil
}

// subject: the (source, fact) a statement's name `kernel/srv/sub/<source>/<fact>` names.
func subject(name string) (fact, bool) {
	rest := strings.TrimPrefix(name, SubFacts)
	source, fname, ok := strings.Cut(rest, "/")
	if !ok || source == "" || fname == "" {
		return fact{}, false
	}
	return fact{source, fname}, true
}

// sub: one subscription statement (kernel-zig/src/log.zig subOf).
type sub struct {
	from, route string
	end         bool
}

// subOf: a statement's content {from, request: {route, end?}} (the name, under kernel/, is the
// kernel's alone to state); false when it is not one.
func subOf(rec map[string]any) (sub, bool) {
	from, ok := rec["from"].(string)
	req, rok := rec["request"].(map[string]any)
	if !ok || !rok {
		return sub{}, false
	}
	route, ok := req["route"].(string)
	if !ok {
		return sub{}, false
	}
	s := sub{from: from, route: route}
	switch e := req["end"].(type) {
	case nil:
	case bool:
		s.end = e
	default:
		return sub{}, false
	}
	return s, true
}

// routes: the live routes of handle's statements under name: every version read from the store (in
// version order), folded per (from, route), the latest deciding; sorted.
func (f *Follower) routes(handle, name string) ([]string, error) {
	f.read("statements")
	v, err := f.c.Store.View(handle)
	if err != nil {
		return nil, err
	}
	defer v.Close()
	p := store.FactPrefix(name, true)
	rows, err := v.Keys(p, append(bytes.Clone(p[:len(p)-1]), 1), 0, false)
	if err != nil {
		return nil, err
	}
	type key struct{ from, route string }
	live := map[key]bool{}
	for _, row := range rows {
		x, err := dagcbor.Decode(row.Value)
		if err != nil {
			return nil, err
		}
		c, ok := x.(cid.Cid)
		if !ok {
			continue
		}
		b, ok, err := v.Get(c.Bytes())
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		rec, err := dagcbor.Map(b)
		if err != nil {
			continue
		}
		if s, ok := subOf(rec); ok {
			live[key{s.from, s.route}] = !s.end
		}
	}
	set := map[string]bool{}
	for k, on := range live {
		if on {
			set[k.route] = true
		}
	}
	out := make([]string, 0, len(set))
	for r := range set {
		out = append(out, r)
	}
	sort.Strings(out)
	return out, nil
}

func (f *Follower) read(what string) {
	if f.onRead != nil {
		f.onRead(what)
	}
}

// work: handle's queue q, pass after pass, until it is idle (the goroutine ends and the queue goes;
// the next delivery makes another) or the follower closes. A pass: every delivery waiting, in order,
// one at a time; one that did not end is kept (after the pass's others) and the queue backs off.
func (f *Follower) work(handle string, q *queue) {
	defer f.wg.Done()
	failures := 0
	for {
		if f.ctx.Err() != nil {
			return
		}
		f.mu.Lock()
		if q.idle() {
			q.running = false
			if f.queues[handle] == q {
				delete(f.queues, handle)
			}
			f.mu.Unlock()
			return
		}
		order, works := q.order, q.works
		q.order, q.works = nil, map[job][]*tell.Work{}
		f.mu.Unlock()
		if f.pass(handle, order, works) {
			failures = 0
			continue
		}
		if tell.Pause(f.ctx, failures) != nil {
			return
		}
		failures++
	}
}

// pass: the deliveries in order. → false when one did not end (it is kept in the queue).
func (f *Follower) pass(handle string, order []job, works map[job][]*tell.Work) bool {
	ok := true
	for _, j := range order {
		if f.ctx.Err() != nil {
			return true
		}
		ws := works[j]
		code, err := f.deliver(handle, j)
		if f.onPing != nil {
			f.onPing(handle, j.route, j.at, code, err)
		}
		if errors.Is(err, pool.ErrStopped) {
			if f.skip(handle, ws) {
				f.ended(ws)
				continue
			}
		} else if err == nil {
			f.ended(ws)
			continue
		} else if f.ctx.Err() == nil {
			f.log.Warn("follow: a delivery not ended; again later", "instance", handle, "route", j.route, "source", j.at.source, "fact", j.at.name, "error", err)
		}
		f.mu.Lock()
		q := f.queues[handle] // this queue's goroutine runs: it is there
		if _, waiting := q.works[j]; !waiting {
			q.order = append(q.order, j)
		}
		q.works[j] = append(q.works[j], ws...) // still owed: counted when first queued
		f.mu.Unlock()
		ok = false
	}
	return ok
}

// skip: the told saves ws keep their work for handle, which does not run (or is no instance):
// true when every one of them is kept (or dropped); false when it runs again, or a record failed.
func (f *Follower) skip(handle string, ws []*tell.Work) bool {
	for _, w := range ws {
		kept, err := w.Skip(handle)
		if err != nil {
			f.log.Warn("follow: keeping a delivery for an instance's start; again later", "instance", handle, "error", err)
			return false
		}
		if !kept {
			return false
		}
	}
	return true
}

// ended: a delivery the told saves ws waited on ended: each whose deliveries all ended is done.
func (f *Follower) ended(ws []*tell.Work) {
	var done []*tell.Work
	f.mu.Lock()
	for _, w := range ws {
		if f.owed[w]--; f.owed[w] <= 0 {
			delete(f.owed, w)
			done = append(done, w)
		}
	}
	f.mu.Unlock()
	for _, w := range done {
		w.Done()
	}
}

// deliver: the arrival through j's instance: CHECK, then COMMIT, in one job, again until the kernel
// answers that no version is newer. → the kernel's refusal code ("" at least one version taken and the
// last answer ERR_NOT_NEWER); an error is the host's (tried again).
func (f *Follower) deliver(handle string, j job) (string, error) {
	var code string
	taken := false
	err := f.c.Pool.Job(f.ctx, handle, func(w *pool.Writer) error {
		for {
			c, err := f.deliverOne(w, j)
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
		}
	})
	if err != nil {
		return "", err
	}
	switch code {
	case "", "ERR_NOT_NEWER", "ERR_NOT_SUBSCRIBED", "ERR_NO_FACT":
	default:
		f.log.Warn("follow: a delivery refused by the instance", "instance", handle, "route", j.route, "source", j.at.source, "fact", j.at.name, "code", code)
	}
	return code, nil
}

// deliverOne: one arrival of j's route on w: its CHECK and COMMIT. → the refusal's code ("" when a
// version was taken).
func (f *Follower) deliverOne(w *pool.Writer, j job) (string, error) {
	arrival := map[string]any{"name": j.route, "event": map[string]any{"source": j.at.source, "fact": j.at.name}, "time": stamp(time.Now())}
	r, err := w.Check(arrival)
	if err != nil {
		return "", err
	}
	if r.Error != "" {
		return "", fmt.Errorf("check: %s", r.Error)
	}
	fs, err := dagcbor.Fields(r.OK)
	if err != nil {
		return "", err
	}
	if ref, ok := fs["response"]; ok {
		return refusalCode(ref)
	}
	if _, ok := fs["ready"]; !ok {
		return "", errors.New("check answered neither a response nor ready")
	}
	cm, err := w.Commit(arrival, r)
	if err != nil {
		return "", err
	}
	if cm.Reply.Error != "" {
		return "", fmt.Errorf("commit: %s", cm.Reply.Error)
	}
	cf, err := dagcbor.Fields(cm.Reply.OK)
	if err != nil {
		return "", err
	}
	if ref, ok := cf["response"]; ok {
		return refusalCode(ref)
	}
	return "", nil
}

// refusalCode: a refusal's code, read from the kernel's JSON body ("?": a refusal with none).
func refusalCode(raw dagcbor.Raw) (string, error) {
	r, err := kernel.ParseResponse(raw)
	if err != nil {
		return "", err
	}
	if c := r.Code(); c != "" {
		return c, nil
	}
	return "?", nil
}

func stamp(t time.Time) []any { return []any{t.Unix(), int64(t.Nanosecond())} }

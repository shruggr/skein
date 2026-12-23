// Package tell is the host's one tool for acting on what is saved (plan-host-events.md sections 4
// and 9; the owner, 2026-12-08: "each host service ... should probalby have it's own knowledge of what
// patterns it cares about and should be able to be notified as subscribed facts are submitted and keep
// track of their own progress so they can resume on the next bootup"). The store reports every save
// (store.Engine.OnSave: its number and its facts in put order); the tool is that report's one taker.
//
// A SERVICE declares a name, PATTERNS (which facts: an instance's facts — of one handle, or of any —
// or the chain area's facts; and a name prefix), whether it is DURABLE (keeps its progress, resumes
// from it) or LIVE (told while the host runs only), and a handler. The flow:
//
//  1. A save is reported on the committing goroutine. The tool matches each fact against every
//     service's patterns and queues what matched to the service, in memory: the report never blocks.
//     For a durable service the save's number is TOLD-NOT-DONE from then on, before the number leaves
//     the store's flight.
//  2. Each service's handler runs on the service's own goroutine, one told save (Work) at a time, in
//     the order told. The service marks a Work DONE (Work.Done) once every fact of it is handled, or
//     written into its own list (List), or kept for an instance that does not run (Work.Skip); it may
//     do so later, from any goroutine.
//  3. A durable service's PROGRESS is the lowest of the store's Low() and its lowest told-not-done
//     number: every save below it is handled. The tool stores it in host records (one write at a
//     time; the moves made meanwhile go in the next). A crash re-tells what lies between the stored
//     progress and what was done: every handler is safe against a repeat.
//  4. THE START. The tool is made (New) on the store before the process's first save, with every
//     service; it takes L0 = Low() then. Start feeds each durable service the saves from its stored
//     progress up to L0 (store.Engine.Saves), then what was reported from L0 on. Nothing else is read:
//     a start's work is the saves since each service's progress, never every fact, subscription,
//     transaction or instance ever saved.
//
// AN INSTANCE THAT DOES NOT RUN (stopped, or not started in this process) cannot be worked. A durable
// service that owes it work calls Work.Skip: the tool keeps, per such instance, the lowest save number
// whose work for it was skipped (one host record per instance, not per delivery), and when the host
// starts the instance (Started) feeds the service the saves from that number up to Low() then, as
// Works FOR that instance (Work.For): the service does only that instance's part of them. Work for a
// handle that is no instance (removed) is dropped (plan 6f), and Removed drops what was
// kept for it.
//
// A service is told of an instance's stop and start by a Go call (Service.Instance), as before.
//
// Host records (store.CheckRecordKey: tag 'h'): a service's progress `h ‖ name ‖ 0x00 ‖ 'p'` → be64; the
// number kept for an instance `h ‖ name ‖ 0x00 ‖ 's' ‖ handle` → be64; a service's own list
// `h ‖ name ‖ 0x00 ‖ 'l' ‖ key` → its value (List).
//
// Outside parties over a stream are not built; nothing here is in-process only but the handler call:
// a service is a name, patterns, Works from a number, and its progress.
package tell

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ipfs/go-cid"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/store"
)

// Pattern: which facts a service is told. Chain: the chain area's facts (Source is not read); else an
// instance's facts, of the handle Source ("": of any instance). Prefix: the fact's name starts with it
// ("": every name).
type Pattern struct {
	Chain  bool
	Source string
	Prefix string
}

func (p Pattern) match(f store.Fact) bool {
	if p.Chain != f.Chain || (!p.Chain && p.Source != "" && p.Source != f.Source) {
		return false
	}
	return strings.HasPrefix(f.Name, p.Prefix)
}

// Service: what a service declares (see the package comment).
type Service struct {
	// Name: the service's name, unique in the tool, not empty, no 0x00 (its records' keys).
	Name     string
	Patterns []Pattern
	// Durable: the service keeps its progress and resumes from it; else it is told what is saved
	// while the host runs only, and Work.Done and Work.Skip keep nothing.
	Durable bool
	// Handle: one told save, on the service's own goroutine, in the order told. It must call Done on
	// w (now or later, from any goroutine) once w's facts are handled; a durable service's progress
	// never passes a Work not done. It must be safe against a repeat.
	Handle func(w *Work)
	// Instance: called after the host stopped (running false: stopped, or removed while it ran) or
	// started (true) an instance, on the caller's goroutine. It must not block. Nil: none.
	Instance func(handle string, running bool)
}

// Work: one save told to one service: its number and the facts of it the service's patterns
// matched, in put order (store.Fact; Record set when the store reported the save, cid.Undef when it
// was read from the index: Record reads it either way).
type Work struct {
	Number uint64
	Facts  []store.Fact
	// For: "" a save told to the service; else the start of the instance For: only the work owed to
	// that instance is done (the package comment).
	For string

	s    *service
	cu   *catchUp // For's catch-up
	done atomic.Bool
}

// Done: w is handled. Called once; a second call is nothing.
func (w *Work) Done() {
	if !w.done.CompareAndSwap(false, true) || !w.s.Durable {
		return
	}
	s := w.s
	s.mu.Lock()
	if w.cu != nil {
		w.cu.outstanding--
		finished := w.cu.finishedLocked()
		s.mu.Unlock()
		if finished {
			s.t.wakeWriter()
		}
		return
	}
	delete(s.pending, w.Number)
	s.mu.Unlock()
	s.t.wakeWriter()
}

// Skip: the work w owes the instance handle, when the host does not run it now. true: kept for the
// instance's start (a durable service's number for handle recorded: the lowest skipped, one record
// per instance), or dropped (handle is no instance: removed or never made; a live service keeps
// nothing); w may be marked done for handle. false: the instance runs now: do the work. An error: the
// store's (nothing recorded).
func (w *Work) Skip(handle string) (bool, error) {
	s, t := w.s, w.s.t
	s.skipMu.Lock()
	defer s.skipMu.Unlock()
	if !t.stopped(handle) {
		return false, nil
	}
	if !s.Durable {
		return true, nil
	}
	made, err := t.made(handle)
	if err != nil {
		return false, err
	}
	if !made {
		return true, nil
	}
	k := s.skips[handle]
	if k == nil || w.Number < k.number {
		if err := t.st.PutRecords(store.KV{Key: s.key('s', []byte(handle)), Value: be64(w.Number)}); err != nil {
			return false, err
		}
		if k == nil {
			k = &skip{}
			s.skips[handle] = k
		}
		k.number = w.Number
	}
	k.gen++
	return true, nil
}

// Record: f's record (Tool.Record).
func (w *Work) Record(f store.Fact) (map[string]any, error) { return w.s.t.Record(f) }

// List: the service's own list (Tool.List).
func (w *Work) List() List { return w.s.t.List(w.s.Name) }

// Config of a Tool. Store is required.
type Config struct {
	Store store.Engine
	// Stopped: whether the host does not run the instance handle now (host.Host.Stopped). Called on
	// every Skip; it must be cheap. Nil: every instance runs.
	Stopped func(handle string) bool
	Log     *slog.Logger // nil → slog.Default()
}

// skip: the lowest number whose work for an instance was skipped, and how often a skip was recorded
// (a catch-up's end removes the record only when none was recorded since its start).
type skip struct {
	number uint64
	gen    uint64
}

// catchUp: an instance's start's feed (Started): its Works not done, whether its scan ended, and the
// skip generation it began at.
type catchUp struct {
	handle      string
	gen         uint64
	outstanding int
	scanned     bool
}

func (c *catchUp) finishedLocked() bool { return c.scanned && c.outstanding == 0 }

// item: what a service's goroutine works next: a told save, or a scan of the index.
type item struct {
	w    *Work
	scan *scan
}

// scan: the index's saves [from, to) told to the service; cu: for an instance's start, else the
// start's catch-up.
type scan struct {
	from, to uint64
	cu       *catchUp
}

type service struct {
	Service
	t    *Tool
	wake chan struct{}

	mu       sync.Mutex
	queue    []item
	pending  map[uint64]bool // durable: the told-not-done numbers (Works For "")
	cursor   uint64          // durable: the start's catch-up has told every save below it
	caught   bool            // durable: the start's catch-up ended
	stored   uint64          // durable: the progress stored
	catching []*catchUp      // durable: instances' catch-ups not ended

	skipMu sync.Mutex
	skips  map[string]*skip // durable: the instances owed work, loaded at Start
}

// key: the service's host record key `h ‖ name ‖ 0x00 ‖ kind ‖ rest`.
func (s *service) key(kind byte, rest []byte) []byte {
	return recordKey(s.Name, kind, rest)
}

func recordKey(name string, kind byte, rest []byte) []byte {
	k := make([]byte, 0, 1+len(name)+2+len(rest))
	k = append(k, recordTag)
	k = append(k, name...)
	k = append(k, 0, kind)
	return append(k, rest...)
}

// recordTag: the first byte of the tool's host records.
const recordTag = 'h'

func be64(n uint64) []byte { return binary.BigEndian.AppendUint64(nil, n) }

// Tool: see the package comment. Safe for concurrent use.
type Tool struct {
	c   Config
	st  store.Engine
	log *slog.Logger

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	services []*service
	l0       uint64
	writeMu  sync.Mutex // one progress write at a time
	wakeW    chan struct{}

	mu      sync.Mutex
	started bool
	closed  bool
}

// New: the tool over c.Store with every service, the store's report taken (store.Engine.OnSave). Call
// it before the process's first save: a save before it is told to no one until the next start.
// Nothing is handled until Start.
func New(c Config, services ...Service) (*Tool, error) {
	if c.Store == nil {
		return nil, errors.New("tell: Config.Store is required")
	}
	log := c.Log
	if log == nil {
		log = slog.Default()
	}
	ctx, cancel := context.WithCancel(context.Background())
	t := &Tool{c: c, st: c.Store, log: log, ctx: ctx, cancel: cancel, wakeW: make(chan struct{}, 1)}
	names := map[string]bool{}
	for _, sv := range services {
		if sv.Name == "" || strings.IndexByte(sv.Name, 0) >= 0 {
			cancel()
			return nil, fmt.Errorf("tell: a service's name %q is empty or holds 0x00", sv.Name)
		}
		if names[sv.Name] {
			cancel()
			return nil, fmt.Errorf("tell: two services named %q", sv.Name)
		}
		if sv.Handle == nil {
			cancel()
			return nil, fmt.Errorf("tell: the service %q has no handler", sv.Name)
		}
		names[sv.Name] = true
		s := &service{Service: sv, t: t, wake: make(chan struct{}, 1), pending: map[uint64]bool{}, skips: map[string]*skip{}}
		if sv.Durable {
			v, ok, err := c.Store.Record(s.key('p', nil))
			if err != nil {
				cancel()
				return nil, fmt.Errorf("tell: the progress of %q: %w", sv.Name, err)
			}
			if ok {
				if len(v) != 8 {
					cancel()
					return nil, fmt.Errorf("tell: the progress of %q is not 8 bytes", sv.Name)
				}
				s.stored = binary.BigEndian.Uint64(v)
			}
			s.cursor = s.stored
		}
		t.services = append(t.services, s)
	}
	c.Store.OnSave(t.report)
	t.l0 = c.Store.Low()
	return t, nil
}

// report: the store's report of one save (store.Engine.OnSave): matched and queued; never blocks.
func (t *Tool) report(sv store.Save) {
	t.mu.Lock()
	closed := t.closed
	t.mu.Unlock()
	if closed {
		return
	}
	for _, s := range t.services {
		facts := s.match(sv.Facts)
		if len(facts) == 0 {
			continue
		}
		w := &Work{Number: sv.Number, Facts: facts, s: s}
		s.mu.Lock()
		if s.Durable {
			s.pending[sv.Number] = true
		}
		s.queue = append(s.queue, item{w: w})
		s.mu.Unlock()
		wake(s.wake)
	}
	t.wakeWriter()
}

// match: the facts of a save one of s's patterns matches, in put order.
func (s *service) match(fs []store.Fact) []store.Fact {
	var out []store.Fact
	for _, f := range fs {
		for _, p := range s.Patterns {
			if p.match(f) {
				out = append(out, f)
				break
			}
		}
	}
	return out
}

// Start: each durable service's catch-up (the saves from its progress up to L0) put before what was
// reported since New; the instances it owes work and that run now fed from their numbers (as
// Started); every service's goroutine and the progress writer started.
func (t *Tool) Start() error {
	t.mu.Lock()
	if t.closed || t.started {
		t.mu.Unlock()
		return errors.New("tell: closed or started already")
	}
	t.started = true
	t.mu.Unlock()
	for _, s := range t.services {
		if !s.Durable {
			continue
		}
		s.mu.Lock()
		s.queue = append([]item{{scan: &scan{from: s.stored, to: t.l0}}}, s.queue...)
		s.mu.Unlock()
		if err := s.loadSkips(); err != nil {
			return err
		}
	}
	for _, s := range t.services {
		t.wg.Add(1)
		go s.run()
		wake(s.wake)
	}
	t.wg.Add(1)
	go t.writer()
	return nil
}

// loadSkips: the instances s owes work (its records), each running one fed from its number now, each
// that is no instance dropped.
func (s *service) loadSkips() error {
	t := s.t
	prefix := s.key('s', nil)
	type row struct {
		handle string
		number uint64
	}
	var rows []row
	if err := t.st.ScanRecords(prefix, func(k, v []byte) error {
		if len(v) != 8 {
			return fmt.Errorf("tell: %q: the number kept for %q is not 8 bytes", s.Name, k[len(prefix):])
		}
		rows = append(rows, row{string(k[len(prefix):]), binary.BigEndian.Uint64(v)})
		return nil
	}); err != nil {
		return err
	}
	s.skipMu.Lock()
	defer s.skipMu.Unlock()
	for _, r := range rows {
		made, err := t.made(r.handle)
		if err != nil {
			return err
		}
		if !made {
			if err := t.st.DeleteRecords(s.key('s', []byte(r.handle))); err != nil {
				return err
			}
			continue
		}
		s.skips[r.handle] = &skip{number: r.number, gen: 1}
		if !t.stopped(r.handle) {
			s.catchUpLocked(r.handle)
		}
	}
	return nil
}

// catchUpLocked: handle's start's feed queued (from the number kept for it to Low() now). Under
// s.skipMu, with a number kept.
func (s *service) catchUpLocked(handle string) {
	k := s.skips[handle]
	cu := &catchUp{handle: handle, gen: k.gen}
	s.mu.Lock()
	s.catching = append(s.catching, cu)
	s.queue = append(s.queue, item{scan: &scan{from: k.number, to: s.t.st.Low(), cu: cu}})
	s.mu.Unlock()
	wake(s.wake)
}

// Started: the host started the instance handle (it runs now): each durable service owed work for it
// fed the saves from its number up to Low() now (Works For handle); then every service's Instance.
func (t *Tool) Started(handle string) {
	t.mu.Lock()
	started := t.started && !t.closed
	t.mu.Unlock()
	if started {
		for _, s := range t.services {
			if !s.Durable {
				continue
			}
			s.skipMu.Lock()
			if s.skips[handle] != nil {
				s.catchUpLocked(handle)
			}
			s.skipMu.Unlock()
		}
	}
	t.instance(handle, true)
}

// Stopped: the host stopped the instance handle: every service's Instance. (What is owed to it is
// kept as it is skipped: Work.Skip.)
func (t *Tool) Stopped(handle string) { t.instance(handle, false) }

// Removed: the instance handle is gone (its set deleted): what each durable service kept for it
// dropped. A later instance of the handle is a new one.
func (t *Tool) Removed(handle string) error {
	var errs []error
	for _, s := range t.services {
		if !s.Durable {
			continue
		}
		s.skipMu.Lock()
		if s.skips[handle] != nil {
			if err := t.st.DeleteRecords(s.key('s', []byte(handle))); err != nil {
				errs = append(errs, err)
			} else {
				delete(s.skips, handle)
			}
		}
		s.skipMu.Unlock()
	}
	return errors.Join(errs...)
}

func (t *Tool) instance(handle string, running bool) {
	for _, s := range t.services {
		if s.Instance != nil {
			s.Instance(handle, running)
		}
	}
}

func (t *Tool) stopped(handle string) bool { return t.c.Stopped != nil && t.c.Stopped(handle) }

// made: whether handle is an instance (its set holds a settled step: store.Made, as
// boot.Maker.Made).
func (t *Tool) made(handle string) (bool, error) {
	w, err := t.st.Writer(handle)
	if err != nil {
		return false, err
	}
	return store.Made(w)
}

// run: s's goroutine: its queue, one item at a time, until Close.
func (s *service) run() {
	defer s.t.wg.Done()
	ctx := s.t.ctx
	for {
		s.mu.Lock()
		var it item
		ok := len(s.queue) > 0
		if ok {
			it = s.queue[0]
			s.queue[0] = item{}
			s.queue = s.queue[1:]
		}
		s.mu.Unlock()
		if !ok {
			select {
			case <-ctx.Done():
				return
			case <-s.wake:
			}
			continue
		}
		if ctx.Err() != nil {
			return
		}
		if it.scan != nil {
			s.scan(it.scan)
			continue
		}
		s.Handle(it.w)
	}
}

// errEnd: a scan reached its end.
var errEnd = errors.New("tell: the scan's end")

// scan: the index's saves [sc.from, sc.to) matched and handled, in number order; a store error tried
// again after a back-off from where it stopped.
func (s *service) scan(sc *scan) {
	t := s.t
	for failures := 0; ; failures++ {
		err := t.st.Saves(sc.from, func(sv store.Save) error {
			if sv.Number >= sc.to {
				return errEnd
			}
			if t.ctx.Err() != nil {
				return t.ctx.Err()
			}
			facts := s.match(sv.Facts)
			sc.from = sv.Number + 1
			if len(facts) == 0 {
				if sc.cu == nil {
					s.mu.Lock()
					s.cursor = sc.from
					s.mu.Unlock()
				}
				return nil
			}
			w := &Work{Number: sv.Number, Facts: facts, s: s}
			s.mu.Lock()
			if sc.cu != nil {
				w.For, w.cu = sc.cu.handle, sc.cu
				sc.cu.outstanding++
			} else {
				s.pending[sv.Number] = true
				s.cursor = sc.from
			}
			s.mu.Unlock()
			s.Handle(w)
			return nil
		})
		if err == nil || errors.Is(err, errEnd) {
			break
		}
		if t.ctx.Err() != nil {
			return
		}
		t.log.Warn("tell: reading the save index; again later", "service", s.Name, "from", sc.from, "error", err)
		if Pause(t.ctx, failures) != nil {
			return
		}
	}
	s.mu.Lock()
	finished := false
	if sc.cu != nil {
		sc.cu.scanned = true
		finished = sc.cu.finishedLocked()
	} else {
		s.caught = true
	}
	s.mu.Unlock()
	if finished || sc.cu == nil {
		t.wakeWriter()
	}
}

func (t *Tool) wakeWriter() { wake(t.wakeW) }

func wake(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// writer: the progress writer: on each wake, every durable service's progress that moved stored in
// one write, and the instances' catch-ups that ended let go of their numbers.
func (t *Tool) writer() {
	defer t.wg.Done()
	for {
		select {
		case <-t.ctx.Done():
			return
		case <-t.wakeW:
		}
		if err := t.flush(); err != nil && t.ctx.Err() == nil {
			t.log.Warn("tell: storing the services' progress; again at the next save", "error", err)
		}
	}
}

// progressLocked: s's progress now: the lowest of Low(), its told-not-done numbers and (before its
// start's catch-up ended) that catch-up's cursor. Under s.mu.
func (s *service) progressLocked() uint64 {
	p := s.t.st.Low()
	if !s.caught && s.cursor < p {
		p = s.cursor
	}
	for n := range s.pending {
		if n < p {
			p = n
		}
	}
	return p
}

// flush: the progress of each durable service that moved, in one synced write; then each instance
// catch-up that ended: its kept number removed when no skip was recorded since it began.
func (t *Tool) flush() error {
	t.writeMu.Lock()
	defer t.writeMu.Unlock()
	type moved struct {
		s *service
		p uint64
	}
	var ms []moved
	var recs []store.KV
	for _, s := range t.services {
		if !s.Durable {
			continue
		}
		s.mu.Lock()
		if p := s.progressLocked(); p > s.stored {
			ms = append(ms, moved{s, p})
			recs = append(recs, store.KV{Key: s.key('p', nil), Value: be64(p)})
		}
		s.mu.Unlock()
	}
	var errs []error
	if len(recs) > 0 {
		if err := t.st.PutRecords(recs...); err != nil {
			errs = append(errs, err)
		} else {
			for _, m := range ms {
				m.s.mu.Lock()
				m.s.stored = m.p
				m.s.mu.Unlock()
			}
		}
	}
	for _, s := range t.services {
		if !s.Durable {
			continue
		}
		errs = append(errs, s.endCatchUps())
	}
	return errors.Join(errs...)
}

// endCatchUps: the instance catch-ups of s that ended: each one's kept number removed when no skip of
// its instance was recorded since it began (a skip since keeps it for the next start).
func (s *service) endCatchUps() error {
	s.mu.Lock()
	var ended []*catchUp
	kept := s.catching[:0]
	for _, cu := range s.catching {
		if cu.finishedLocked() {
			ended = append(ended, cu)
		} else {
			kept = append(kept, cu)
		}
	}
	for i := len(kept); i < len(s.catching); i++ {
		s.catching[i] = nil
	}
	s.catching = kept
	s.mu.Unlock()
	if len(ended) == 0 {
		return nil
	}
	s.skipMu.Lock()
	defer s.skipMu.Unlock()
	var errs []error
	for _, cu := range ended {
		k := s.skips[cu.handle]
		if k == nil || k.gen != cu.gen {
			continue
		}
		if err := s.t.st.DeleteRecords(s.key('s', []byte(cu.handle))); err != nil {
			errs = append(errs, err)
			continue
		}
		delete(s.skips, cu.handle)
	}
	return errors.Join(errs...)
}

// Close: every service's goroutine stopped and waited for, then each durable service's progress
// stored once more. Works not done stay below it: the next start tells them again. Call it after the
// services' own work has stopped and before the store closes; the store's reports after it are told
// to no one.
func (t *Tool) Close() error {
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return nil
	}
	t.closed = true
	started := t.started
	t.mu.Unlock()
	t.cancel()
	t.wg.Wait()
	if !started {
		return nil
	}
	return t.flush()
}

// Progress: a durable service's progress now (tests, diagnostics): every save below it is handled; 0
// for a live service or none. What is stored may be lower: a write is made on a report, a Done and at
// Close, and the store's Low() moves past a save's number only after its report, so the progress
// stored after the last save's Done may stay one save behind until the next write (a crash then
// tells that save again).
func (t *Tool) Progress(service string) uint64 {
	for _, s := range t.services {
		if s.Name == service && s.Durable {
			s.mu.Lock()
			defer s.mu.Unlock()
			return s.progressLocked()
		}
	}
	return 0
}

// Record: the record of fact f, read from its source (the chain area, or the set f.Source): its
// key's link when f.Record is not set, then the block, decoded. nil, nil: not there (a set removed).
func (t *Tool) Record(f store.Fact) (map[string]any, error) {
	var v store.View
	var err error
	if f.Chain {
		v, err = t.st.ChainView()
	} else {
		v, err = t.st.View(f.Source)
	}
	if err != nil {
		return nil, err
	}
	defer v.Close()
	c := f.Record
	if !c.Defined() {
		val, ok, err := v.Key(append(store.FactPrefix(f.Name, true), f.Version...))
		if err != nil || !ok {
			return nil, err
		}
		x, err := dagcbor.Decode(val)
		if err != nil {
			return nil, err
		}
		if c, ok = x.(cid.Cid); !ok {
			return nil, fmt.Errorf("tell: the fact %s of %s points at no record", f.Name, f.Source)
		}
	}
	b, ok, err := v.Get(c.Bytes())
	if err != nil || !ok {
		return nil, err
	}
	return dagcbor.Map(b)
}

// List: a durable service's own list in host records (`h ‖ name ‖ 0x00 ‖ 'l' ‖ key`): what it took on
// and has not finished, written before the Work that told it is marked done, or what it keeps to
// deliver.
type List struct {
	t      *Tool
	prefix []byte
}

// List: the list of the service named.
func (t *Tool) List(service string) List {
	return List{t: t, prefix: recordKey(service, 'l', nil)}
}

func (l List) key(k []byte) []byte { return append(bytes.Clone(l.prefix), k...) }

// Put: the rows (keys the list's own) in one synced write.
func (l List) Put(rows ...store.KV) error {
	recs := make([]store.KV, len(rows))
	for i, r := range rows {
		recs[i] = store.KV{Key: l.key(r.Key), Value: r.Value}
	}
	return l.t.st.PutRecords(recs...)
}

// Delete: the rows removed in one synced write (a row not there: nothing).
func (l List) Delete(keys ...[]byte) error {
	ks := make([][]byte, len(keys))
	for i, k := range keys {
		ks[i] = l.key(k)
	}
	return l.t.st.DeleteRecords(ks...)
}

// Get: the row of key k; false: none.
func (l List) Get(k []byte) ([]byte, bool, error) { return l.t.st.Record(l.key(k)) }

// Scan: fn for every row (its own key), in key order.
func (l List) Scan(fn func(key, value []byte) error) error {
	return l.t.st.ScanRecords(l.prefix, func(k, v []byte) error { return fn(k[len(l.prefix):], v) })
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

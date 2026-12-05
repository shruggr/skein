package host

// A submit from app code (BUILD-pool-services S2; plan-pool-services.md §2-3, the planner's ruling Q4). An
// instance's STEP states the fact
//
//	<app>/submitting/<txid>/<rest…>        {beef: <the Atomic BEEF's bytes>}
//
// naming a transaction it made; the host submits the BEEF, UNSIGNED, as `POST /<app>/<rest…>` to that
// same instance — an ordinary submit row of the app (checks ending in `chain.beef`, a callback event row
// of its own) — through the front's own flow (Front.ServeRecord): from there it is the path of any submit.
// The step's own call has answered already: the submit is after the step, not inside it.
//
// Submits mirrors chain.Watches (watches.go), part by part: it follows the facts from the pool's notices
// (an `emit` whose address is a submit fact; `failed` → a whole read of that instance), reads every
// instance's `<app>/submitting/` facts at the host's start and at an instance's start (H5), and sends
// each one on its own loop (never from a notice consumer), backing off 100 ms doubling to 10 s after a
// Go failure. Already done → nothing sent: the node holds the transaction (`chain/tx/<txid>`) and has a
// watcher fact of this instance on it (`chain/watcher/tx/<txid>/<handle>/…`). The front's answer decides
// the rest: 200, 202 or ERR_KNOWN → done; 503 or 500 ERR_HOST (the host's own failures) → kept, tried
// again; any other refusal (the instance's checks, the node's door, its writer's recheck) → logged
// (Warn) and NOT kept — the fact stays, so the next start sends it again. A fact with no `beef` bytes
// is the app's defect: logged, dropped.
//
// Nothing here judges a name or a transaction: the name is split only to build the path; the
// instance's checks and the node judge the BEEF. Nothing is kept in host records: the instance's facts
// and the node's facts are the only state. Skipped: the node's own notices, an instance whose image
// holds its own chain app (OwnChain: a handler-less row is refused there before any check), a stopped
// instance (H5; read again at its start).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"

	"github.com/shruggr/skein/gohost/chain"
	"github.com/shruggr/skein/gohost/front"
	"github.com/shruggr/skein/gohost/pool"
)

// SubmittingWord: the second segment of an app's submit fact, `<app>/submitting/…`.
const SubmittingWord = "submitting"

// ParseSubmitting: an app's submit fact name `<app>/submitting/<txid>/<rest…>` → the txid and the path
// the BEEF is submitted to, `/<app>/<rest…>`; false when the name has not that form (at least 4
// segments, none empty). Nothing is judged.
func ParseSubmitting(name string) (txid, path string, ok bool) {
	segs := strings.Split(name, "/")
	if len(segs) < 4 || segs[1] != SubmittingWord {
		return "", "", false
	}
	for _, s := range segs {
		if s == "" {
			return "", "", false
		}
	}
	return segs[2], "/" + segs[0] + "/" + strings.Join(segs[3:], "/"), true
}

// submit: one app submit fact, as the host carries it (the instance that stated it, the fact's name).
type submit struct {
	handle string
	name   string
}

// Submits: see the file comment. Safe for concurrent use.
type Submits struct {
	h   *Host
	log *slog.Logger

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
	wakeCh chan struct{}

	mu      sync.Mutex
	started bool
	closed  bool
	pending map[submit]struct{} // from notices (and retries)
	full    map[string]bool     // handles to read whole (a `failed` notice, an instance's start)
	all     bool                // every instance to read whole (the host's start)

	// Test hook (nil in use): called after each ServeRecord, with its status and code.
	onSent func(s submit, status int, code string)
}

func newSubmits(h *Host) *Submits {
	ctx, cancel := context.WithCancel(context.Background())
	return &Submits{h: h, log: h.log, ctx: ctx, cancel: cancel, wakeCh: make(chan struct{}, 1),
		pending: map[submit]struct{}{}, full: map[string]bool{}}
}

// Notices: Submits' part of the pool's one sink. An `emit` notice of any instance but the node whose
// address is an app's submit fact is kept and the loop woken; a `failed` notice of such an instance asks
// for a whole read of it. Never blocks, never calls the pool.
func (s *Submits) Notices(handle string, ns []pool.Notice) {
	if handle == s.h.c.Node {
		return
	}
	woke := false
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	for _, n := range ns {
		switch n.Op {
		case "failed":
			s.full[handle], woke = true, true
		case "emit":
			e, err := chain.DecodeEmit(n.V)
			if err != nil {
				continue
			}
			if _, _, ok := ParseSubmitting(e.Address); !ok {
				continue
			}
			s.pending[submit{handle: handle, name: e.Address}], woke = struct{}{}, true
		}
	}
	started := s.started
	s.mu.Unlock()
	if woke && started {
		wake(s.wakeCh)
	}
}

func wake(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// ReadWhole (H5): every `<app>/submitting/` fact of handle read again (by the loop) and each one not
// done sent — the host's start of a stopped instance.
func (s *Submits) ReadWhole(handle string) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.full[handle] = true
	started := s.started
	s.mu.Unlock()
	if started {
		wake(s.wakeCh)
	}
}

// Start: once, after the watches' Start: every instance's submit facts read (by the loop) and each one
// not done sent; then the loop goes on with the notices.
func (s *Submits) Start() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return errors.New("host: Submits closed")
	}
	if s.started {
		return errors.New("host: Submits started already")
	}
	s.started, s.all = true, true
	s.wg.Add(1)
	go s.loop()
	wake(s.wakeCh)
	return nil
}

// Close: the loop stopped and waited for. Call it before delivery's Close and the pool's.
func (s *Submits) Close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	s.mu.Unlock()
	s.cancel()
	s.wg.Wait()
}

func (s *Submits) loop() {
	defer s.wg.Done()
	failures := 0
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-s.wakeCh:
		}
		if s.pass() {
			failures = 0
			continue
		}
		// Something was not sent (a host failure): again after a pause, holding nothing.
		if err := chain.Pause(s.ctx, failures); err != nil {
			return
		}
		failures++
		wake(s.wakeCh)
	}
}

// pass: the whole reads asked for, then every submit kept, each sent unless done. → false when
// something must be tried again (it is kept).
func (s *Submits) pass() bool {
	s.mu.Lock()
	all, full := s.all, s.full
	s.all, s.full = false, map[string]bool{}
	s.mu.Unlock()
	ok := true
	if all || len(full) > 0 {
		if err := s.readWhole(all, full); err != nil {
			if s.ctx.Err() == nil {
				s.log.Warn("host: reading the instances' submit facts", "error", err)
			}
			s.mu.Lock()
			s.all = s.all || all
			for h := range full {
				s.full[h] = true
			}
			s.mu.Unlock()
			ok = false
		}
	}
	s.mu.Lock()
	xs := make([]submit, 0, len(s.pending))
	for x := range s.pending {
		xs = append(xs, x)
	}
	s.pending = map[submit]struct{}{}
	s.mu.Unlock()
	for _, x := range xs {
		if s.ctx.Err() != nil {
			return true
		}
		if s.h.Stopped(x.handle) {
			continue // dropped: ReadWhole at its start reads the fact again
		}
		if err := s.send(x); err != nil {
			if s.ctx.Err() == nil {
				s.log.Warn("host: an app's submit not sent; again later", "handle", x.handle, "name", x.name, "error", err)
			}
			s.mu.Lock()
			s.pending[x] = struct{}{}
			s.mu.Unlock()
			ok = false
		}
	}
	return ok
}

// readWhole: every instance (all) or those named, every app of each, its `<app>/submitting/` facts
// read on a view of it, each kept.
func (s *Submits) readWhole(all bool, handles map[string]bool) error {
	ins, err := s.h.watchInstances()
	if err != nil {
		return err
	}
	var first error
	for _, in := range ins {
		if in.Handle == s.h.c.Node || in.OwnChain || (!all && !handles[in.Handle]) || s.h.Stopped(in.Handle) {
			continue
		}
		for _, app := range in.Apps {
			rows, err := s.events(in.Handle, map[string]any{"prefix": app + "/" + SubmittingWord + "/", "latest": true})
			if err != nil {
				if first == nil {
					first = fmt.Errorf("%s: %w", in.Handle, err)
				}
				continue
			}
			s.mu.Lock()
			for _, r := range rows {
				m, _ := r.(map[string]any)
				if n, ok := m["name"].(string); ok {
					if _, _, ok := ParseSubmitting(n); ok {
						s.pending[submit{handle: in.Handle, name: n}] = struct{}{}
					}
				}
			}
			s.mu.Unlock()
		}
	}
	return first
}

// events: handle's event index for q, on a view of it (no state: nothing).
func (s *Submits) events(handle string, q map[string]any) ([]any, error) {
	var list []any
	err := s.h.p.View(s.ctx, handle, func(c *pool.Call) error {
		var err error
		list, err = eventsOn(c, q)
		return err
	})
	if errors.Is(err, pool.ErrNoState) {
		return nil, nil
	}
	return list, err
}

func eventsOn(c *pool.Call, q map[string]any) ([]any, error) {
	r, err := c.Op("events", q)
	if err != nil {
		return nil, err
	}
	if r.Error != "" {
		return nil, fmt.Errorf("events: %s", r.Error)
	}
	v, err := r.Value()
	if err != nil {
		return nil, err
	}
	l, ok := v.([]any)
	if !ok {
		return nil, fmt.Errorf("events: not a list: %T", v)
	}
	return l, nil
}

// done: whether the node holds txid and has a watcher fact of handle on it (one view of the node).
func (s *Submits) done(txid, handle string) (bool, error) {
	var held, watched []any
	err := s.h.p.View(s.ctx, s.h.c.Node, func(c *pool.Call) error {
		var err error
		if held, err = eventsOn(c, map[string]any{"name": "chain/tx/" + txid, "latest": true}); err != nil || len(held) == 0 {
			return err
		}
		watched, err = eventsOn(c, map[string]any{"prefix": "chain/watcher/tx/" + txid + "/" + handle + "/", "limit": 1})
		return err
	})
	return len(held) > 0 && len(watched) > 0, err
}

// send: x's BEEF submitted to its instance's row unless done. A Go failure, or the host's own failure
// in the front's answer, is returned (tried again); anything else is done (a refusal logged, not kept).
func (s *Submits) send(x submit) error {
	txid, path, _ := ParseSubmitting(x.name)
	rows, err := s.events(x.handle, map[string]any{"name": x.name, "latest": true})
	if err != nil {
		return err
	}
	var beef []byte
	if len(rows) > 0 {
		m, _ := rows[len(rows)-1].(map[string]any)
		rec, _ := m["record"].(map[string]any)
		beef, _ = rec["beef"].([]byte)
	}
	if len(beef) == 0 {
		s.log.Warn("host: an app's submit fact holds no beef; dropped", "handle", x.handle, "name", x.name)
		return nil
	}
	if ok, err := s.done(txid, x.handle); err != nil {
		return err
	} else if ok {
		return nil
	}
	rw := httptest.NewRecorder()
	s.h.fr.ServeRecord(s.ctx, rw, x.handle, 0, front.Record{Method: http.MethodPost, Path: path, Query: "", Headers: map[string]string{}, Body: beef})
	var body struct {
		Code        string `json:"code"`
		Description string `json:"description"`
	}
	_ = json.Unmarshal(rw.Body.Bytes(), &body)
	if s.onSent != nil {
		s.onSent(x, rw.Code, body.Code)
	}
	switch {
	case rw.Code == http.StatusOK || rw.Code == http.StatusAccepted:
		s.log.Info("host: an app's submit taken", "handle", x.handle, "path", path, "txid", txid, "status", rw.Code)
	case body.Code == "ERR_KNOWN":
	case rw.Code == http.StatusServiceUnavailable || (rw.Code == http.StatusInternalServerError && body.Code == "ERR_HOST"):
		return fmt.Errorf("%d %s: %s", rw.Code, body.Code, body.Description)
	default:
		s.log.Warn("host: an app's submit refused", "handle", x.handle, "path", path, "txid", txid, "status", rw.Code, "code", body.Code, "why", body.Description)
	}
	return nil
}

package host

// The served-names table the front routes a bare-host POST /submit and /lookup by (BUILD-host H2):
// which running instance's app serves a topic or a lookup service, read from the instances' own
// registration facts, `<app>/topic/registered/<topic>` and `<app>/lookup/registered/<service>`
// {active} (the overlay engine's; the peers service reads the same facts, p2p/follow.go). Read for
// every running instance at the start, then again for an instance when a notice of it says its
// registrations may have changed: an emit of either fact, a `failed` notice, the host's own
// `stopped`/`started`. A stopped instance serves nothing. Nothing is kept in host records.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"

	"github.com/shruggr/skein/gohost/chain"
	"github.com/shruggr/skein/gohost/pool"
)

// The registration facts, after the app's name.
const (
	topicRegistered  = "/topic/registered/"
	lookupRegistered = "/lookup/registered/"
)

// servedName: one name an instance's app serves.
type servedName struct {
	lookup bool
	name   string
}

type serving struct{ handle, app string }

// topics: the table and its follower. Safe for concurrent use.
type topics struct {
	h   *Host
	log *slog.Logger

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
	wakeCh chan struct{}

	mu       sync.Mutex
	byName   map[servedName][]serving
	byHandle map[string][]servedName
	pending  map[string]bool // handles to read again
}

func newTopics(h *Host) *topics {
	ctx, cancel := context.WithCancel(context.Background())
	return &topics{h: h, log: h.log, ctx: ctx, cancel: cancel, wakeCh: make(chan struct{}, 1),
		byName: map[servedName][]serving{}, byHandle: map[string][]servedName{}, pending: map[string]bool{}}
}

// Route: the front's Options.Route.
func (t *topics) Route(lookup bool, name string) (handles, apps []string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, s := range t.byName[servedName{lookup, name}] {
		handles, apps = append(handles, s.handle), append(apps, s.app)
	}
	return handles, apps
}

// Notices: the table's part of the one sink: a wake-up only (never blocks, never calls the pool).
func (t *topics) Notices(handle string, ns []pool.Notice) {
	if handle == t.h.c.Node {
		return
	}
	read := false
	for _, n := range ns {
		switch n.Op {
		case "failed", NoticeStopped, NoticeStarted:
			read = true
		case "emit":
			e, err := chain.DecodeEmit(n.V)
			if err == nil && (strings.Contains(e.Address, topicRegistered) || strings.Contains(e.Address, lookupRegistered)) {
				read = true
			}
		}
	}
	if !read {
		return
	}
	t.mu.Lock()
	t.pending[handle] = true
	t.mu.Unlock()
	select {
	case t.wakeCh <- struct{}{}:
	default:
	}
}

// start: every running instance read (before the front listens), then the loop.
func (t *topics) start(handles []string) error {
	var errs []error
	for _, hd := range handles {
		if hd == t.h.c.Node {
			continue
		}
		if err := t.read(hd); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", hd, err))
		}
	}
	t.wg.Add(1)
	go t.loop()
	return errors.Join(errs...)
}

func (t *topics) close() {
	t.cancel()
	t.wg.Wait()
}

func (t *topics) loop() {
	defer t.wg.Done()
	for {
		select {
		case <-t.ctx.Done():
			return
		case <-t.wakeCh:
		}
		t.mu.Lock()
		hs := t.pending
		t.pending = map[string]bool{}
		t.mu.Unlock()
		for hd := range hs {
			if err := t.read(hd); err != nil && t.ctx.Err() == nil {
				t.log.Warn("host: an instance's registrations not read for the bare-host routes", "handle", hd, "error", err)
			}
		}
	}
}

// read: handle's served names from its facts now (none when it is stopped or no instance), in the
// table.
func (t *topics) read(handle string) error {
	var now []servedName
	apps := map[servedName]string{}
	if !t.h.Stopped(handle) {
		in, ok, err := t.h.m.Get(handle)
		if err != nil {
			return err
		}
		if ok {
			for _, app := range in.Apps {
				for _, kind := range []string{topicRegistered, lookupRegistered} {
					names, err := t.active(handle, app+kind)
					if errors.Is(err, pool.ErrStopped) {
						return nil // stopped meanwhile: its `stopped` notice reads it again
					}
					if err != nil {
						return err
					}
					for _, n := range names {
						x := servedName{kind == lookupRegistered, n}
						now = append(now, x)
						apps[x] = app
					}
				}
			}
		}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, x := range t.byHandle[handle] {
		keep := t.byName[x][:0]
		for _, s := range t.byName[x] {
			if s.handle != handle {
				keep = append(keep, s)
			}
		}
		if len(keep) == 0 {
			delete(t.byName, x)
		} else {
			t.byName[x] = keep
		}
	}
	delete(t.byHandle, handle)
	for _, x := range now {
		t.byName[x] = append(t.byName[x], serving{handle, apps[x]})
	}
	if len(now) > 0 {
		t.byHandle[handle] = now
	}
	return nil
}

// active: the names under prefix whose latest registration fact is {active: true}.
func (t *topics) active(handle, prefix string) ([]string, error) {
	var out []string
	err := t.h.p.View(t.ctx, handle, func(c *pool.Call) error {
		r, err := c.Op("events", map[string]any{"prefix": prefix, "latest": true})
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
		list, _ := v.([]any)
		for _, x := range list {
			m, _ := x.(map[string]any)
			name, _ := m["name"].(string)
			rec, _ := m["record"].(map[string]any)
			if rec["active"] == true {
				out = append(out, strings.TrimPrefix(name, prefix))
			}
		}
		return nil
	})
	if errors.Is(err, pool.ErrNoState) {
		return nil, nil
	}
	return out, err
}

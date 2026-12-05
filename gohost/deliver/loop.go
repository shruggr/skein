package deliver

import (
	"bytes"
	"errors"
	"fmt"
	"time"

	"github.com/ipfs/go-cid"

	"github.com/shruggr/skein/gohost/chain"
	"github.com/shruggr/skein/gohost/pool"
	"github.com/shruggr/skein/gohost/store"
)

// watcher: one `chain/watch/<handle>/<callback>`, in the map only while its loop runs, it is parked,
// or it has waiters. Every field is guarded by d.mu.
type watcher struct {
	addr, handle, name string

	running bool         // its loop goroutine is live
	woken   bool         // something asked for another read since the loop last cleared it
	restart bool         // re-read the marker before the next page (a Wait at or below settled)
	settled *chain.Place // the loop's position: the last place it settled, or the marker; nil: none
	parked  string       // non-empty: stopped until the host starts again, and why
	waiters []*waiter
}

type waiter struct {
	place chain.Place
	ch    chan answer // buffered 1; sent once
}

type answer struct {
	res Result
	err error
}

// row: one row of the node's `events` answer.
type row struct {
	place  chain.Place
	record map[string]any // the event record as the kernel stored it (encodes to the same bytes)
}

// heldReason: a waiter's Stopped answer while the host has stopped the watcher's instance (H5).
const heldReason = "the instance is stopped"

// stop: an answer that parks the watcher until the host starts again.
type stop struct{ why string }

func (s stop) Error() string { return "deliver: stopped: " + s.why }

func isStop(err error) (string, bool) {
	var s stop
	if errors.As(err, &s) {
		return s.why, true
	}
	return "", false
}

// order: a against b as the event index (and the kernel's marker) orders places: s, i, then the
// thread's bytes.
func order(a, b chain.Place) int {
	switch {
	case a.S != b.S:
		return cmp(a.S, b.S)
	case a.I != b.I:
		return cmp(a.I, b.I)
	}
	return bytes.Compare(a.Thread.Bytes(), b.Thread.Bytes())
}

func cmp(a, b int64) int {
	if a < b {
		return -1
	}
	return 1
}

// wake: the watcher of addr reads again; its loop is started if none runs. Before Resume, after
// Close, or for a parked watcher: nothing.
func (d *Deliverer) wake(addr, handle, name string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.started || d.closed {
		return
	}
	if d.stopped(handle) {
		return // held: Started wakes it
	}
	w := d.watcherLocked(addr, handle, name)
	if w.parked != "" {
		return
	}
	w.woken = true
	d.startLocked(w)
}

func (d *Deliverer) watcherLocked(addr, handle, name string) *watcher {
	w := d.ws[addr]
	if w == nil {
		w = &watcher{addr: addr, handle: handle, name: name}
		d.ws[addr] = w
	}
	return w
}

func (d *Deliverer) startLocked(w *watcher) {
	if w.running {
		return
	}
	w.running = true
	d.wg.Add(1)
	go d.run(w)
}

// run: the watcher's loop, then its end.
func (d *Deliverer) run(w *watcher) {
	defer d.wg.Done()
	err := d.loop(w)
	if err == nil {
		return // the loop ended itself, under d.mu (endLocked)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	w.running = false
	if why, ok := isStop(err); ok {
		w.parked = why
		d.log.Error("deliver: the watcher is stopped until the host starts again", "watcher", w.addr, "why", why)
		w.answerAll(answer{res: Result{Outcome: Stopped, Reason: why}})
		return
	}
	if errors.Is(err, pool.ErrStopped) {
		// Held (H5): the instance is stopped; nothing offered, nothing dropped. Started reads on from
		// its marker.
		w.answerAll(answer{res: Result{Outcome: Stopped, Reason: heldReason}})
		if w.parked == "" {
			delete(d.ws, w.addr)
		}
		return
	}
	// Closing.
	w.answerAll(answer{err: ErrClosed})
	delete(d.ws, w.addr)
}

// loop: read the marker; page after page of the node's events of this watcher after `settled`, each
// offered in order; end on a page shorter than Page when nothing woke the watcher since the page
// was asked for. nil: ended (the watcher left the map, or stays for waiters); else a stop or the end.
func (d *Deliverer) loop(w *watcher) error {
	if d.stopped(w.handle) {
		return pool.ErrStopped
	}
	if err := d.retry(w, "the instance record", func() error {
		_, ok, err := d.cfg.Store.Record(store.InstanceKey(w.handle))
		if err != nil {
			return err
		}
		if !ok {
			return stop{fmt.Sprintf("%s is not an instance here (no instance record)", w.handle)}
		}
		return nil
	}); err != nil {
		return err
	}
	for {
		// The marker: the kernel's, so a place refused and passed in memory is offered again.
		var marker *chain.Place
		if err := d.retry(w, "the marker", func() (err error) {
			marker, err = d.marker(w)
			return err
		}); err != nil {
			return err
		}
		d.mu.Lock()
		w.settled, w.restart = marker, false
		if marker != nil {
			m := *marker
			w.answerWhere(func(p chain.Place) bool { return order(p, m) <= 0 }, answer{res: Result{Outcome: Delivered}})
		}
		d.mu.Unlock()
		for {
			// `woken` is cleared BEFORE the node view is opened: a wake-up after this point (an event
			// saved after the view's snapshot) is seen at the end check below.
			d.mu.Lock()
			if w.restart {
				d.mu.Unlock()
				break
			}
			w.woken = false
			after := w.settled
			d.mu.Unlock()
			var rows []row
			if err := d.retry(w, "the node's events", func() (err error) {
				rows, err = d.page(w, after)
				return err
			}); err != nil {
				return err
			}
			for _, r := range rows {
				res, err := d.deliver(w, r)
				if err != nil {
					return err
				}
				d.mu.Lock()
				prev := w.settled
				w.settled = &r.place
				p := r.place
				w.answerWhere(func(q chain.Place) bool { return order(q, p) == 0 }, answer{res: res})
				// Waiting between the previous row and this one: no event of this watcher.
				w.answerWhere(func(q chain.Place) bool {
					return order(q, p) < 0 && (prev == nil || order(q, *prev) > 0)
				}, answer{err: ErrNoEvent})
				d.mu.Unlock()
			}
			if len(rows) == d.cfg.Page {
				continue
			}
			d.mu.Lock()
			if w.restart {
				d.mu.Unlock()
				break
			}
			if w.woken {
				d.mu.Unlock()
				continue
			}
			d.endLocked(w)
			d.mu.Unlock()
			return nil
		}
	}
}

// endLocked: the loop ends with nothing more to read. Waiters left wait for a place above everything
// the node holds for this watcher: no event of it.
func (d *Deliverer) endLocked(w *watcher) {
	w.running = false
	w.answerAll(answer{err: ErrNoEvent})
	if w.parked == "" {
		delete(d.ws, w.addr)
	}
}

func (w *watcher) answerWhere(match func(chain.Place) bool, a answer) {
	keep := w.waiters[:0]
	for _, x := range w.waiters {
		if match(x.place) {
			x.ch <- a
		} else {
			keep = append(keep, x)
		}
	}
	for i := len(keep); i < len(w.waiters); i++ {
		w.waiters[i] = nil
	}
	w.waiters = keep
}

func (w *watcher) answerAll(a answer) {
	for _, x := range w.waiters {
		x.ch <- a
	}
	w.waiters = nil
}

// retry: f until it works, stops, or the Deliverer ends; a failure in between is logged and retried
// after the back-off, holding nothing.
func (d *Deliverer) retry(w *watcher, what string, f func() error) error {
	for n := 0; ; n++ {
		err := f()
		if err == nil {
			return nil
		}
		if _, ok := isStop(err); ok || d.closing(err) || errors.Is(err, pool.ErrStopped) {
			return err
		}
		d.cost.retries.Add(1)
		d.log.Warn("deliver: "+what+" failed; again after a pause", "watcher", w.addr, "attempt", n+1, "error", err)
		if err := d.pause(n); err != nil {
			return err
		}
	}
}

// marker: `delivered {name}` on a view of the instance; nil: nothing delivered yet.
func (d *Deliverer) marker(w *watcher) (*chain.Place, error) {
	t0 := time.Now()
	defer func() { d.cost.marker.Add(int64(time.Since(t0))); d.cost.markers.Add(1) }()
	var out *chain.Place
	err := d.cfg.Pool.View(d.ctx, w.handle, func(c *pool.Call) error {
		r, err := c.Op("delivered", map[string]any{"name": w.name})
		if err != nil {
			return err
		}
		if r.Error != "" {
			return stop{"delivered: " + r.Error}
		}
		v, err := r.Value()
		if err != nil {
			return stop{"delivered: " + err.Error()}
		}
		if v == nil {
			return nil
		}
		p, ok := placeOf(v)
		if !ok {
			return stop{fmt.Sprintf("delivered: not a place: %v", v)}
		}
		out = &p
		return nil
	})
	if errors.Is(err, pool.ErrNoState) {
		return nil, stop{fmt.Sprintf("%s has no state", w.handle)}
	}
	return out, err
}

// page: the node's events of this watcher after `after` (nil: from the first), at most Page, oldest
// first, on a view of the node (its snapshot).
func (d *Deliverer) page(w *watcher, after *chain.Place) ([]row, error) {
	t0 := time.Now()
	defer func() { d.cost.page.Add(int64(time.Since(t0))); d.cost.pages.Add(1) }()
	q := map[string]any{"name": w.addr, "limit": d.cfg.Page}
	if after != nil {
		q["after"] = placeValue(*after)
	}
	var rows []row
	err := d.cfg.Pool.View(d.ctx, d.cfg.Node, func(c *pool.Call) error {
		r, err := c.Op("events", q)
		if err != nil {
			return err
		}
		if r.Error != "" {
			return stop{"events: " + r.Error}
		}
		v, err := r.Value()
		if err != nil {
			return stop{"events: " + err.Error()}
		}
		list, ok := v.([]any)
		if !ok {
			return stop{fmt.Sprintf("events: not a list: %T", v)}
		}
		for _, x := range list {
			m, _ := x.(map[string]any)
			p, okp := placeOf(m["place"])
			rec, okr := m["record"].(map[string]any)
			if !okp || !okr || m["name"] != w.addr {
				return stop{fmt.Sprintf("events: a row that is not {name: %q, place, record}", w.addr)}
			}
			rows = append(rows, row{place: p, record: rec})
		}
		return nil
	})
	return rows, err
}

// placeOf: {s, i, thread} decoded.
func placeOf(v any) (chain.Place, bool) {
	m, ok := v.(map[string]any)
	if !ok {
		return chain.Place{}, false
	}
	s, oks := m["s"].(int64)
	i, oki := m["i"].(int64)
	th, okt := m["thread"].(cid.Cid)
	if !oks || !oki || !okt {
		return chain.Place{}, false
	}
	return chain.Place{S: s, I: i, Thread: th}, true
}

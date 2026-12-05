package deliver

import (
	"context"
	"errors"
	"fmt"

	"github.com/shruggr/skein/gohost/chain"
	"github.com/shruggr/skein/gohost/pool"
)

// Outcome: what became of one event at its watcher.
type Outcome int

const (
	// Delivered: logged at the watcher (committed now, or already: ERR_DELIVERED, ERR_APPENDED, or at
	// or below its marker).
	Delivered Outcome = iota + 1
	// Refused: finally refused by the watcher's own checks; nothing written there.
	Refused
	// Stopped: the watcher is parked until the host starts again (a defect, not an instance), or held
	// while the host has stopped its instance (H5; Reason "the instance is stopped").
	Stopped
	// Nothing: WaitLatest only — the node holds no event for that watcher.
	Nothing
)

func (o Outcome) String() string {
	switch o {
	case Delivered:
		return "delivered"
	case Refused:
		return "refused"
	case Stopped:
		return "stopped"
	case Nothing:
		return "nothing"
	}
	return fmt.Sprintf("Outcome(%d)", int(o))
}

// Result of a Wait.
type Result struct {
	Outcome Outcome
	// Refused: the watcher's refusal as its kernel answered it. Stopped: Reason is why.
	Status int64
	Code   string
	Reason string
	// Place: the place answered (WaitLatest: the node's newest for the address).
	Place chain.Place
}

// Wait: until watcher address has settled the event at place. It registers a waiter and makes sure
// the watcher's loop runs — when the loop is already past the place in memory (a refused event), it
// re-reads from the marker. Delivered, Refused (with the refusal) or Stopped; ErrNoEvent when the
// node holds no event of address at place; ctx.Err(); ErrClosed; ErrNotStarted before Resume. Not to
// be called inside a pool function or the sink.
func (d *Deliverer) Wait(ctx context.Context, address string, place chain.Place) (Result, error) {
	handle, name, ok := splitAddress(address)
	if !ok {
		return Result{}, fmt.Errorf("deliver: %q is not a watcher's address (chain/watch/<handle>/<callback>)", address)
	}
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return Result{}, ErrClosed
	}
	if !d.started {
		d.mu.Unlock()
		return Result{}, ErrNotStarted
	}
	if d.stopped(handle) {
		d.mu.Unlock()
		return Result{Outcome: Stopped, Reason: heldReason, Place: place}, nil
	}
	w := d.watcherLocked(address, handle, name)
	if w.parked != "" {
		d.mu.Unlock()
		return Result{Outcome: Stopped, Reason: w.parked, Place: place}, nil
	}
	wt := &waiter{place: place, ch: make(chan answer, 1)}
	w.waiters = append(w.waiters, wt)
	w.woken = true
	if w.running && w.settled != nil && order(place, *w.settled) <= 0 {
		w.restart = true
	}
	d.startLocked(w)
	d.mu.Unlock()
	select {
	case a := <-wt.ch:
		if a.err == nil {
			a.res.Place = place
		}
		return a.res, a.err
	case <-ctx.Done():
		d.mu.Lock()
		w.dropWaiter(wt)
		if !w.running && w.parked == "" && len(w.waiters) == 0 && d.ws[address] == w {
			delete(d.ws, address)
		}
		d.mu.Unlock()
		select {
		case a := <-wt.ch: // answered meanwhile
			if a.err == nil {
				a.res.Place = place
			}
			return a.res, a.err
		default:
		}
		return Result{}, ctx.Err()
	}
}

func (w *watcher) dropWaiter(wt *waiter) {
	for i, x := range w.waiters {
		if x == wt {
			w.waiters = append(w.waiters[:i], w.waiters[i+1:]...)
			return
		}
	}
}

// WaitLatest: until watcher address has settled the newest event the node holds for it now (H6's
// ERR_KNOWN note: a registration with no event of its own waits for what the node already told
// that watcher). Nothing (at once) when the node holds none; else Wait's answers for that place.
func (d *Deliverer) WaitLatest(ctx context.Context, address string) (Result, error) {
	if _, _, ok := splitAddress(address); !ok {
		return Result{}, fmt.Errorf("deliver: %q is not a watcher's address (chain/watch/<handle>/<callback>)", address)
	}
	d.mu.Lock()
	closed, started := d.closed, d.started
	d.mu.Unlock()
	if closed {
		return Result{}, ErrClosed
	}
	if !started {
		return Result{}, ErrNotStarted
	}
	var newest *chain.Place
	err := d.cfg.Pool.View(ctx, d.cfg.Node, func(c *pool.Call) error {
		r, err := c.Op("events", map[string]any{"name": address, "latest": true})
		if err != nil {
			return err
		}
		if r.Error != "" {
			return errors.New("deliver: events: " + r.Error)
		}
		v, err := r.Value()
		if err != nil {
			return err
		}
		list, _ := v.([]any)
		if len(list) == 0 {
			return nil
		}
		m, _ := list[len(list)-1].(map[string]any)
		p, ok := placeOf(m["place"])
		if !ok {
			return errors.New("deliver: events: a row without a place")
		}
		newest = &p
		return nil
	})
	if err != nil {
		return Result{}, err
	}
	if newest == nil {
		return Result{Outcome: Nothing}, nil
	}
	return d.Wait(ctx, address, *newest)
}

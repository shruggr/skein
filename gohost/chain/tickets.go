package chain

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"sync"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/pool"
)

// Tickets: the node READYs one instance CHECK made, each under the ticket the kernel was given for
// it. Made by Service.Tickets for exactly one CHECK; ended by HandOff or Drop, after which none of
// its tickets is valid. Nothing of it is kept anywhere else: a CHECK that was refused, or a caller
// that went away, leaves nothing reachable.
type Tickets struct {
	s      *Service
	mu     sync.Mutex
	closed bool
	kept   map[[16]byte]kept
}

// kept: a node READY and the watcher it registers.
type kept struct {
	ready    dagcbor.Raw
	handle   string
	callback string
}

type ticketsKey struct{}

var errClosed = errors.New("chain: the ticket table of this check is closed")

// Tickets: a fresh ticket table for ONE instance CHECK, and ctx carrying it. The CHECK must run with
// the returned ctx (pool.View(ctx2, …)); a `register` request reaching Answer without a table fails.
// The caller defers Drop, and calls HandOff when the CHECK answered {handoff}.
func (s *Service) Tickets(ctx context.Context) (context.Context, *Tickets) {
	t := &Tickets{s: s, kept: map[[16]byte]kept{}}
	return context.WithValue(ctx, ticketsKey{}, t), t
}

func ticketsOf(ctx context.Context) *Tickets {
	t, _ := ctx.Value(ticketsKey{}).(*Tickets)
	return t
}

func (t *Tickets) isClosed() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.closed
}

// keep: k under a fresh random ticket.
func (t *Tickets) keep(k kept) ([16]byte, error) {
	var ticket [16]byte
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return ticket, errClosed
	}
	for {
		if _, err := rand.Read(ticket[:]); err != nil {
			return ticket, fmt.Errorf("chain: a ticket: %w", err)
		}
		if _, taken := t.kept[ticket]; !taken {
			break
		}
	}
	t.kept[ticket] = k
	return ticket, nil
}

// Drop ends the table: every ticket of it is dropped. Idempotent; the caller defers it.
func (t *Tickets) Drop() {
	t.mu.Lock()
	t.closed = true
	t.kept = nil
	t.mu.Unlock()
}

// take: the READYs the hand-off names, in its order; the table is ended either way.
func (t *Tickets) take(handoff dagcbor.Raw) ([]kept, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return nil, errClosed
	}
	all := t.kept
	t.closed, t.kept = true, nil
	fs, err := dagcbor.Fields(handoff)
	if err != nil {
		return nil, fmt.Errorf("chain: the hand-off is not a map: %w", err)
	}
	v, err := dagcbor.Decode(fs["chain"])
	list, ok := v.([]any)
	if err != nil || !ok || len(list) == 0 {
		return nil, errors.New("chain: the hand-off names no {chain: [{ticket}, …]}")
	}
	out := make([]kept, 0, len(list))
	for _, x := range list {
		m, _ := x.(map[string]any)
		b, _ := m["ticket"].([]byte)
		if len(m) != 1 || len(b) != 16 {
			return nil, errors.New("chain: a hand-off pass is not {ticket: <16 bytes>}")
		}
		k, ok := all[[16]byte(b)]
		if !ok {
			return nil, errors.New("chain: the hand-off names a ticket this check did not make")
		}
		out = append(out, k)
	}
	return out, nil
}

// Registration: what the node's writer made of one ticket of a hand-off.
type Registration struct {
	// Committed: the node's COMMIT answer as given — {ok: {committed}} (200 {txids}) or {ok:
	// {refused}} (409 ERR_SPENT, ERR_HELD, ERR_REORGED, ERR_KNOWN; 400 ERR_WATCHER; 500 ERR_UNSPENT;
	// 503 ERR_HALTED), a frame error, or with Appended set: committed, its answer not known.
	Committed pool.Committed
	// Err: non-nil when the registration was not committed (pool.ErrNotAppended, a ctx error, an
	// earlier registration of the same hand-off failing) or it is not known whether it was
	// (kernel.ErrDead).
	Err error
	// Events: the emits of this commit addressed chain/watch/<handle>/<callback> (this watcher), in
	// the kernel's order; none when no watch row was new.
	Events []Emit
}

// HandOff commits, in list order, the READYs whose tickets the CHECK's hand-off names (handoff =
// the `handoff` field of the CHECK's {ok}), all in ONE job on the node's commit queue. Each
// registration commits on its own: a node refusal of one does not stop the next; a Go failure
// stops the rest (their Err says so; nothing of them is written). The table is ended either way.
//
// The error is non-nil and the result nil when nothing was committed: the hand-off names a ticket
// this table did not make or the table was ended (a host defect), or the node's job never ran
// (ctx done while waiting for the node's turn or a slot, the node's writer could not be opened).
// A non-nil error WITH a result: the job ran (the outcomes stand) and closing its kernel failed.
func (t *Tickets) HandOff(ctx context.Context, handoff dagcbor.Raw) ([]Registration, error) {
	ks, err := t.take(handoff)
	if err != nil {
		return nil, err
	}
	s := t.s
	regs := make([]Registration, len(ks))
	ran := false
	err = s.p.Job(ctx, s.node, func(w *pool.Writer) error {
		ran = true
		var stop error
		for i, k := range ks {
			if stop != nil {
				regs[i].Err = fmt.Errorf("chain: not committed: an earlier registration of this check failed: %w", stop)
				continue
			}
			col := &collector{address: WatchAddress(k.handle, k.callback)}
			s.collect(col)
			c, err := w.Commit(k.ready)
			s.collect(nil)
			regs[i] = Registration{Committed: c, Err: err, Events: col.events}
			if err != nil {
				stop = err
			}
		}
		return nil
	})
	if !ran {
		return nil, err
	}
	return regs, err
}

// WatchAddress: the address of the node's events to watcher <handle>/<callback> (C1).
func WatchAddress(handle, callback string) string {
	return "chain/watch/" + handle + "/" + callback
}

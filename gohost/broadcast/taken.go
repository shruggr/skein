package broadcast

// "Taken" for a product (BUILD-host H4; the released host's Arc.taken, skein v0.9.1 src/host/arc.ts
// :61-65, :365-391, and Open Exchange's rule 10, relay.ts:41-46: "The requester should be queued off
// of the actual broadcast state"): a caller waits until THIS host's broadcast of a transaction is
// taken by the broadcaster, or refused as invalid.
//
//   - taken: the broadcaster answered a post of it with success, or reported any status of it that is
//     not a rejection (the stream, a reconcile's or a stream event's GetStatus, a Take), or the node
//     states it `mined`;
//   - refused: a rejection word (REJECTED, INVALID, MALFORMED: isRejection) taken for it, or the node
//     states it `rejected`; Reason is the word (the node's fact's `reason`).
//
// A failed post (busy, not final, the network) is neither: the row is posted again and the wait goes
// on. What is known already answers at once: the row's outcome in this process, else the node's latest
// `chain/tx/<txid>` fact when it is `mined` or `rejected`. The hold is registered before that read, so
// nothing between is missed. Holds are in memory only, keyed by txid; nothing times them out: the
// caller's context ends a wait (its hold dropped, nothing kept), and Close ends every wait.

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/shruggr/skein/gohost/pool"
)

// Taken: the outcome of this host's broadcast of a transaction.
type Taken struct {
	Taken  bool   // the broadcaster took it
	Reason string // not taken: the rejection word (REJECTED, INVALID, MALFORMED)
}

// ErrClosed: the service closed while a wait was held.
var ErrClosed = errors.New("broadcast: closed")

type hold chan Taken

// WaitTaken: until this host's broadcast of txid (display hex) is taken by the broadcaster or refused
// as invalid; ctx's error when the caller is gone first (the hold dropped), ErrClosed when the service
// closes first.
func (s *Service) WaitTaken(ctx context.Context, txid string) (Taken, error) {
	txid = strings.ToLower(txid)
	if !validTxid(txid) {
		return Taken{}, fmt.Errorf("broadcast: %q is not a txid", txid)
	}
	ho := make(hold, 1)
	s.mu.Lock()
	h, closed := s.h, s.closed
	if closed {
		s.mu.Unlock()
		return Taken{}, ErrClosed
	}
	if h == nil {
		s.mu.Unlock()
		return Taken{}, errors.New("broadcast: not started")
	}
	if it := s.items[txid]; it != nil && it.outcome != nil {
		out := *it.outcome
		s.mu.Unlock()
		return out, nil
	}
	if s.holds == nil {
		s.holds = map[string]map[hold]struct{}{}
	}
	if s.holds[txid] == nil {
		s.holds[txid] = map[hold]struct{}{}
	}
	s.holds[txid][ho] = struct{}{}
	s.mu.Unlock()
	defer s.drop(txid, ho)

	if out, ok, err := s.settled(ctx, txid); err != nil {
		return Taken{}, err
	} else if ok {
		return out, nil
	}
	select {
	case out := <-ho:
		return out, nil
	case <-ctx.Done():
		return Taken{}, ctx.Err()
	case <-s.ctx.Done():
		return Taken{}, ErrClosed
	}
}

// Held: the waits held on txid now (tests, diagnostics).
func (s *Service) Held(txid string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.holds[strings.ToLower(txid)])
}

// drop: a wait's hold removed.
func (s *Service) drop(txid string, ho hold) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.holds[txid], ho)
	if len(s.holds[txid]) == 0 {
		delete(s.holds, txid)
	}
}

// releaseLocked: txid's outcome known: kept on its row (while it is queued) and given to every wait
// held on it. A row's first outcome stays: a later status changes nothing (a refusal after a take
// is the node's matter, not the requester's). Under s.mu.
func (s *Service) releaseLocked(txid string, out Taken) {
	if it := s.items[txid]; it != nil {
		if it.outcome != nil {
			out = *it.outcome
		} else {
			it.outcome = &out
		}
	}
	for ho := range s.holds[txid] {
		select {
		case ho <- out:
		default:
		}
	}
}

// outcomeOf: a status word as an outcome.
func outcomeOf(word string) Taken {
	if isRejection(word) {
		return Taken{Reason: word}
	}
	return Taken{Taken: true}
}

// settled: the node's latest fact of txid, when it states the outcome (mined: taken; rejected: refused,
// its reason).
func (s *Service) settled(ctx context.Context, txid string) (Taken, bool, error) {
	var out Taken
	var ok bool
	err := s.h.Pool().View(ctx, s.h.Chain().Node(), func(c *pool.Call) error {
		r, err := c.Op("events", map[string]any{"name": FactPrefix + txid, "latest": true})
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
		if len(list) == 0 {
			return nil
		}
		m, _ := list[len(list)-1].(map[string]any)
		rec, _ := m["record"].(map[string]any)
		switch st, _ := rec["status"].(string); st {
		case "mined":
			out, ok = Taken{Taken: true}, true
		case "rejected":
			why, _ := rec["reason"].(string)
			out, ok = Taken{Reason: why}, true
		}
		return nil
	})
	if errors.Is(err, pool.ErrNoState) {
		return Taken{}, false, nil
	}
	return out, ok, err
}

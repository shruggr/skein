package broadcast

// "Taken" for a product (BUILD-host H4; the released host's Arc.taken, skein v0.9.1 src/host/arc.ts
// :61-65, :365-391, and Open Exchange's rule 10, relay.ts:41-46: "The requester should be queued off
// of the actual broadcast state"): a caller waits until THIS host's broadcast of a transaction is
// taken by the broadcaster, or refused as invalid.
//
//   - taken: the broadcaster answered a post of it with success, or reported any status of it that is
//     not a rejection (the stream, a reconcile's or a stream event's GetStatus, a Take), or the chain
//     holds it proven (a proof of it stored whose root is our header's at its height);
//   - refused: a rejection word (REJECTED, INVALID, MALFORMED: isRejection) taken for it, or the
//     `chain` instance's rejection statement of it (`chain/rejected/<txid>`); Reason is the word.
//
// A failed post (busy, not final, the network) is neither: the row is posted again and the wait goes
// on. What is known already answers at once: the row's outcome in this process, else the chain's proof
// of it, else the `chain` instance's rejection statement of it. The hold is registered before that read, so
// nothing between is missed. Holds are in memory only, keyed by txid; nothing times them out: the
// caller's context ends a wait (its hold dropped, nothing kept), and Close ends every wait.

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/bsv-blockchain/go-sdk/chainhash"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/host"
	"github.com/shruggr/skein/gohost/store"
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

	if out, ok, err := s.settled(txid); err != nil {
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
// is the chain's matter, not the requester's). Under s.mu.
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

// settled: taken when the chain holds txid proven on our best chain; refused when the `chain`
// instance holds its rejection statement (`chain/rejected/<txid>`: the signed request whose body is
// {txid, reason}), Reason its reason.
func (s *Service) settled(txid string) (Taken, bool, error) {
	id, err := chainhash.NewHashFromHex(txid)
	if err != nil {
		return Taken{}, false, err
	}
	proven, err := s.h.Chain().Proven(s.ctx, *id)
	if err != nil || proven {
		return Taken{Taken: true}, err == nil, err
	}
	v, err := s.h.Store().View(host.ChainInstance)
	if err != nil {
		return Taken{}, false, err
	}
	defer v.Close()
	f, ok, err := store.Latest(v, "chain/rejected/"+id.String())
	if err != nil || !ok {
		return Taken{}, false, err
	}
	b, ok, err := v.Get(f.Record.Bytes())
	if err != nil {
		return Taken{}, false, err
	}
	if !ok {
		return Taken{}, false, fmt.Errorf("broadcast: the rejection statement of %s is not held", txid)
	}
	rec, err := dagcbor.Map(b)
	if err != nil {
		return Taken{}, false, fmt.Errorf("broadcast: the rejection statement of %s: %w", txid, err)
	}
	pl, _ := rec["payload"].(map[string]any)
	raw, _ := pl["body"].([]byte)
	body, err := dagcbor.Map(raw)
	if err != nil {
		return Taken{}, false, fmt.Errorf("broadcast: the rejection statement of %s: its body: %w", txid, err)
	}
	reason, _ := body["reason"].(string)
	return Taken{Reason: reason}, true, nil
}

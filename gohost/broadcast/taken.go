package broadcast

// "Taken" for a product (BUILD-host H4; the released host's Arc.taken, skein v0.9.1 src/host/arc.ts
// :61-65, :365-391, and Open Exchange's rule 10, relay.ts:41-46: "The requester should be queued off
// of the actual broadcast state"): a caller waits until THIS host's broadcast of a transaction is
// taken by the broadcaster, or refused as invalid.
//
//   - taken: the broadcaster answered a post of it with success, or reported any status of it that is
//     not a rejection (the stream, a reconcile's or a stream event's GetStatus, a Take), or the chain
//     states it `mined`;
//   - refused: a rejection word (REJECTED, INVALID, MALFORMED: isRejection) taken for it, or the chain
//     states it `rejected` or `lost`; Reason is the word (the chain's fact's `reason`; `lost` when a
//     lost one names none).
//
// A failed post (busy, not final, the network) is neither: the row is posted again and the wait goes
// on. What is known already answers at once: the row's outcome in this process, else the chain's latest
// `chain/tx/<txid>` fact when it is `mined` or `rejected`. The hold is registered before that read, so
// nothing between is missed. Holds are in memory only, keyed by txid; nothing times them out: the
// caller's context ends a wait (its hold dropped, nothing kept), and Close ends every wait.

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/bsv-blockchain/go-sdk/chainhash"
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

// settled: the chain's latest status fact of txid, when it states the outcome (outcomeOfRecord).
func (s *Service) settled(txid string) (Taken, bool, error) {
	id, err := chainhash.NewHashFromHex(txid)
	if err != nil {
		return Taken{}, false, err
	}
	r, err := s.h.Chain().Status(s.ctx, *id)
	if err != nil || r == nil {
		return Taken{}, false, err
	}
	switch st, _ := r.Fields["status"].(string); st {
	case "mined", "rejected", "lost":
		return outcomeOfRecord(r.Fields), true, nil
	}
	return Taken{}, false, nil
}

// outcomeOfRecord: a settled status record's outcome: mined → taken; rejected or lost → refused, its
// reason (lost with none: "lost").
func outcomeOfRecord(rec map[string]any) Taken {
	st, _ := rec["status"].(string)
	if st == "mined" {
		return Taken{Taken: true}
	}
	why, _ := rec["reason"].(string)
	if why == "" && st == "lost" {
		why = "lost"
	}
	return Taken{Reason: why}
}

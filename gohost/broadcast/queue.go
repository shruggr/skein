package broadcast

import (
	"encoding/hex"
	"strings"
	"time"

	"github.com/shruggr/skein/gohost/chain"
	"github.com/shruggr/skein/gohost/store"
	"github.com/shruggr/skein/gohost/tell"
)

// The queue: one row per transaction the chain made pending and has not settled (mined, rejected or
// lost), in memory and in the service's own list in host records (tell.List: the txid; written before
// the save that told it is marked done, removed when it settles). The service is a durable service of
// the host's tool (plan-host-events.md 5.5): told every save of a `chain/tx/<txid>` fact, it reads the
// told version's record — pending: a row (and a send); mined, rejected or lost: the row settled and
// its waits released. A start reads the list, then the tool tells the saves since the service's
// progress: no start reads every transaction the chain holds. A repeat finds the row there (keyed by
// txid). Rows are kept in the order told: inside one save the chain writes parents first (the save's
// entries keep put order, plan 6e); across saves no order is promised.

// Name: the broadcaster's service name (its progress and list in the tool).
const Name = "broadcast"

// Service: the broadcaster as the host's tool takes it (host.Config.Services): durable, the chain
// area's `chain/tx/` facts.
func (s *Service) Service() tell.Service {
	return tell.Service{Name: Name, Durable: true, Handle: s.told,
		Patterns: []tell.Pattern{{Chain: true, Prefix: FactPrefix}}}
}

// told: the tool's handler: every status fact of w taken (take), then w done; a store error tried
// again after a back-off.
func (s *Service) told(w *tell.Work) {
	for failures := 0; ; failures++ {
		err := s.take(w)
		if err == nil {
			w.Done()
			return
		}
		if s.ctx.Err() != nil {
			return
		}
		s.log.Warn("broadcast: a chain save not taken; again later", "save", w.Number, "error", err)
		if tell.Pause(s.ctx, failures) != nil {
			return
		}
	}
}

// take: each status fact of w in order: its told version's record read; pending → its row (stored,
// then in memory); mined, rejected or lost → its row settled (removed, its waits released).
func (s *Service) take(w *tell.Work) error {
	sent, settled := false, false
	for _, f := range w.Facts {
		t, ok := strings.CutPrefix(f.Name, FactPrefix)
		if !ok || !validTxid(t) {
			continue
		}
		rec, err := w.Record(f)
		if err != nil {
			return err
		}
		st, _ := rec["status"].(string)
		switch st {
		case "pending":
			s.mu.Lock()
			if err := w.List().Put(store.KV{Key: []byte(t)}); err != nil {
				s.mu.Unlock()
				return err
			}
			s.addLocked(t, time.Now())
			s.mu.Unlock()
			sent = true
		case "mined", "rejected", "lost":
			s.mu.Lock()
			if err := w.List().Delete([]byte(t)); err != nil {
				s.mu.Unlock()
				return err
			}
			s.releaseLocked(t, outcomeOfRecord(rec))
			s.dropLocked(t)
			s.mu.Unlock()
			settled = true
		}
	}
	if sent || settled {
		wake(s.sendWake) // a new row, or a parent settled: its children may go
	}
	return nil
}

// FactPrefix: the chain's status facts, `chain/tx/<txid hex>` (chain.TxName).
const FactPrefix = chain.App + "/tx/"

// addLocked: a row in memory (none when there is one). Under s.mu.
func (s *Service) addLocked(txid string, since time.Time) {
	if s.items[txid] != nil {
		return
	}
	s.items[txid] = &item{txid: txid, since: since}
	s.order = append(s.order, txid)
}

// dropLocked: a row out of memory. Under s.mu.
func (s *Service) dropLocked(txid string) {
	if s.items[txid] == nil {
		return
	}
	delete(s.items, txid)
	if len(s.order) > 2*len(s.items)+64 {
		kept := s.order[:0]
		for _, t := range s.order {
			if s.items[t] != nil {
				kept = append(kept, t)
			}
		}
		s.order = kept
	}
}

// validTxid: 64 lower-case hex digits.
func validTxid(t string) bool {
	if len(t) != 64 || strings.ToLower(t) != t {
		return false
	}
	_, err := hex.DecodeString(t)
	return err == nil
}

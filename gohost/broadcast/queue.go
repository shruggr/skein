package broadcast

import (
	"encoding/hex"
	"errors"
	"strings"
	"time"

	"github.com/bsv-blockchain/go-sdk/chainhash"

	"github.com/shruggr/skein/gohost/chain"
	"github.com/shruggr/skein/gohost/store"
	"github.com/shruggr/skein/gohost/tell"
)

// The queue: one row per transaction an instance follows that the chain holds unproven, and each
// unproven ancestor of it the chain holds, in memory and in the service's own list in host records
// (tell.List: the txid; written before the save that told it is marked done, removed when it
// settles). The service is a durable service of the host's tool (plan-host-events.md 5.5): told every
// save of an instance's `chain/tx/<txid>` (store.ChainTxPrefix) whose value is not the zero hash, and
// every save of an instance's `chain/proof/<txid>` (ProofPrefix) whose value IS the zero hash (the
// proof it held is no longer our best chain's: the transaction may need sending again), it walks the
// transaction and its inputs' transactions the chain holds, parents first — each one the chain holds
// no proof of gets a row (and a send); told every save of the chain's `chain/proof/tx/<txid>` (a proof
// given) and `chain/header/height/<n>` (a header taken or replaced), each transaction that save makes
// proven now (chain.Service.ProvenBy: a stored proof of it has the root of our header at its height)
// has its row settled (taken) and its waits released; a rejection settles its row when the `chain` instance's intake answers 200 (intake.go). A start reads
// the list, then the tool tells the saves since the service's progress: no start reads every
// transaction the chain holds. A repeat finds the row there (keyed by txid). Rows are kept in the
// order told, parents first; across saves no order is promised. What is told before Start is kept
// (not done) and taken at Start.

// Name: the broadcaster's service name (its progress and list in the tool).
const Name = "broadcast"

// ProofPrefix: an instance's proof facts, `chain/proof/<txid hex>` (the chain app's: a BUMP record, or
// zeros).
const ProofPrefix = "chain/proof/"

// Service: the broadcaster as the host's tool takes it (host.Config.Services): durable, every
// instance's chain/tx and chain/proof facts and the chain area's proof and header-at-a-height facts.
func (s *Service) Service() tell.Service {
	return tell.Service{Name: Name, Durable: true, Handle: s.told,
		Patterns: []tell.Pattern{{Prefix: store.ChainTxPrefix}, {Prefix: ProofPrefix}, {Chain: true, Prefix: chain.ProofTxPrefix}, {Chain: true, Prefix: chain.HeightPrefix}}}
}

// told: the tool's handler: before Start, w kept for Start; else every fact of w taken (take), then
// w done; a store error tried again after a back-off.
func (s *Service) told(w *tell.Work) {
	s.mu.Lock()
	if s.h == nil && !s.closed {
		s.early = append(s.early, w)
		s.mu.Unlock()
		return
	}
	s.mu.Unlock()
	s.takeDone(w)
}

func (s *Service) takeDone(w *tell.Work) {
	for failures := 0; ; failures++ {
		err := s.take(w)
		if err == nil {
			w.Done()
			return
		}
		if s.ctx.Err() != nil {
			return
		}
		s.log.Warn("broadcast: a save not taken; again later", "save", w.Number, "error", err)
		if tell.Pause(s.ctx, failures) != nil {
			return
		}
	}
}

// take: each fact of w in order: an instance's chain/tx not zero, or its chain/proof zero → the rows
// of its transaction and its unproven ancestors (stored, then in memory); the chain's proof or
// header-at-a-height fact → the row of each transaction it makes proven settled (removed, its waits
// released).
func (s *Service) take(w *tell.Work) error {
	sent, settled := false, false
	st := s.h.Store()
	for _, f := range w.Facts {
		if f.Chain {
			ids, err := s.h.Chain().ProvenBy(s.ctx, f.Name)
			if err != nil {
				return err
			}
			for _, id := range ids {
				t := id.String()
				s.mu.Lock()
				if err := w.List().Delete([]byte(t)); err != nil {
					s.mu.Unlock()
					return err
				}
				s.releaseLocked(t, Taken{Taken: true})
				s.dropLocked(t)
				s.mu.Unlock()
				settled = true
			}
			continue
		}
		var t string
		var ok, lost bool
		switch {
		case strings.HasPrefix(f.Name, ProofPrefix):
			t, ok, lost = strings.TrimPrefix(f.Name, ProofPrefix), true, true
		default:
			t, ok = strings.CutPrefix(f.Name, store.ChainTxPrefix)
		}
		if !ok || !validTxid(t) {
			continue
		}
		c, err := store.FactCID(st, f)
		if err != nil {
			return err
		}
		if chain.IsZero(c) != lost {
			continue
		}
		ts, err := s.unproven(t)
		if err != nil {
			return err
		}
		for _, x := range ts {
			s.mu.Lock()
			if err := w.List().Put(store.KV{Key: []byte(x)}); err != nil {
				s.mu.Unlock()
				return err
			}
			s.addLocked(x, time.Now())
			s.mu.Unlock()
			sent = true
		}
	}
	if sent || settled {
		wake(s.sendWake) // a new row, or a parent settled: its children may go
	}
	return nil
}

// unproven: txid (display hex) and every ancestor of it the chain holds and holds no proof of,
// parents first; nothing for a transaction the chain does not hold or holds proven.
func (s *Service) unproven(txid string) ([]string, error) {
	var out []string
	seen := map[string]bool{}
	var walk func(t string) error
	walk = func(t string) error {
		if seen[t] {
			return nil
		}
		seen[t] = true
		id, err := chainhash.NewHashFromHex(t)
		if err != nil {
			return err
		}
		proven, err := s.h.Chain().Proven(s.ctx, *id)
		if err != nil || proven {
			return err
		}
		tx, err := s.h.Chain().Tx(s.ctx, *id)
		if errors.Is(err, chain.ErrUnknown) {
			return nil
		}
		if err != nil {
			return err
		}
		for _, in := range tx.Inputs {
			if in.SourceTransaction != nil {
				if err := walk(in.SourceTXID.String()); err != nil {
					return err
				}
			}
		}
		out = append(out, t)
		return nil
	}
	return out, walk(txid)
}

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

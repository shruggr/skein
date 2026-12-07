package broadcast

import (
	"encoding/hex"
	"strings"
	"time"

	"github.com/bsv-blockchain/go-sdk/chainhash"

	"github.com/shruggr/skein/gohost/chain"
)

// The queue: one row per transaction the chain handed on (Broadcast) and has not settled, in memory
// only (plan-host-cleanups.md follow-up C: the chain's facts are the list). At Start the chain hands
// every pending or seen transaction on again (chain.Service.Refill); a row's `since` is when it was
// handed on in this run.

// Broadcast: host.Broadcaster — the chain made txid pending (or seen, or pending again), after the
// save, in order (parents first). Queued in memory. Never blocks.
func (s *Service) Broadcast(txid chainhash.Hash) {
	s.mu.Lock()
	s.addLocked(txid.String(), time.Now())
	s.mu.Unlock()
	wake(s.sendWake)
}

// Changed: host.Broadcaster — the names of the chain facts a save wrote. A transaction's status fact
// changed: read by the settle loop (mined or rejected settles its row and its waits). Never blocks.
func (s *Service) Changed(names []string) {
	woke := false
	s.mu.Lock()
	for _, n := range names {
		if t, ok := strings.CutPrefix(n, FactPrefix); ok && validTxid(t) {
			s.changed[t] = true
			woke = true
		}
	}
	s.mu.Unlock()
	if woke {
		wake(s.settleWake)
	}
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

// settleLoop: the changed transactions read from the chain; a settled one (mined or rejected) released
// and dropped.
func (s *Service) settleLoop() {
	defer s.wg.Done()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-s.settleWake:
		}
		if err := s.settle(); err != nil && s.ctx.Err() == nil {
			s.log.Warn("broadcast: reading the chain's statuses", "error", err)
			time.AfterFunc(s.c.Retry, func() { wake(s.settleWake) })
		}
	}
}

func (s *Service) settle() error {
	s.mu.Lock()
	changed := s.changed
	s.changed = map[string]bool{}
	s.mu.Unlock()
	for t := range changed {
		out, ok, err := s.settled(t)
		if err != nil {
			s.mu.Lock()
			for t := range changed {
				s.changed[t] = true
			}
			s.mu.Unlock()
			return err
		}
		if !ok {
			continue
		}
		s.mu.Lock()
		s.releaseLocked(t, out)
		s.dropLocked(t)
		s.mu.Unlock()
		wake(s.sendWake) // a parent settled: its children may go
	}
	return nil
}

// validTxid: 64 lower-case hex digits.
func validTxid(t string) bool {
	if len(t) != 64 || strings.ToLower(t) != t {
		return false
	}
	_, err := hex.DecodeString(t)
	return err == nil
}

package broadcast

import (
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	"github.com/bsv-blockchain/go-sdk/chainhash"

	"github.com/shruggr/skein/gohost/chain"
	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/store"
)

// The queue: one row per transaction the chain handed on (Broadcast) and has not settled. In memory,
// and a host record per row ('q' ‖ txid hex → dag-cbor {since: ms}) written by the save loop: a stop
// between the hand-off and that write loses nothing, since the chain hands every pending transaction
// on again at Start (chain.Service.Refill).

var rowTag = []byte{'q'}

func rowKey(txid string) []byte { return append(append([]byte{}, rowTag...), txid...) }

// Broadcast: host.Broadcaster — the chain made txid pending (or seen, or pending again), after the
// save, in order (parents first). Queued in memory; its row written by the save loop. Never blocks.
func (s *Service) Broadcast(txid chainhash.Hash) {
	t := txid.String()
	s.mu.Lock()
	if s.addLocked(t, time.Now()) {
		s.dirty[t] = true
	}
	s.mu.Unlock()
	wake(s.saveWake)
	wake(s.sendWake)
}

// Changed: host.Broadcaster — the names of the chain facts a save wrote. A transaction's status fact
// changed: read by the save loop (mined or rejected settles its row and its waits). Never blocks.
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
		wake(s.saveWake)
	}
}

// FactPrefix: the chain's status facts, `chain/tx/<txid hex>` (chain.TxName).
const FactPrefix = chain.App + "/tx/"

// loadLocked: the rows, from the store; a row whose transaction the chain has settled (mined or
// rejected) or does not hold is deleted. Under s.mu.
func (s *Service) loadLocked() error {
	st := s.h.Store()
	var gone [][]byte
	err := st.ScanRecords(rowTag, func(k, v []byte) error {
		txid := string(k[len(rowTag):])
		m, err := dagcbor.Map(v)
		if err != nil {
			return fmt.Errorf("the row of %s: %w", txid, err)
		}
		if _, ok, err := s.settled(txid); err != nil {
			return err
		} else if ok {
			gone = append(gone, append([]byte(nil), k...))
			return nil
		}
		ms, _ := m["since"].(int64)
		s.addLocked(txid, time.UnixMilli(ms))
		// A row from before the start is not posted until the start's reconcile has asked for it:
		// the broadcaster may have it already (then it is not sent twice), or not (then it is posted).
		s.items[txid].taken = true
		return nil
	})
	if err != nil {
		return err
	}
	return st.DeleteRecords(gone...)
}

// addLocked: a row in memory (none when there is one). Under s.mu.
func (s *Service) addLocked(txid string, since time.Time) bool {
	if s.items[txid] != nil {
		return false
	}
	s.items[txid] = &item{txid: txid, since: since}
	s.order = append(s.order, txid)
	return true
}

// dropLocked: a row out of memory. Under s.mu.
func (s *Service) dropLocked(txid string) bool {
	if s.items[txid] == nil {
		return false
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
	return true
}

// saveLoop: the changed transactions read from the chain (a settled one released and dropped), then
// the rows written or deleted.
func (s *Service) saveLoop() {
	defer s.wg.Done()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-s.saveWake:
		}
		if err := s.save(); err != nil && s.ctx.Err() == nil {
			s.log.Warn("broadcast: saving the queue", "error", err)
			time.AfterFunc(s.c.Retry, func() { wake(s.saveWake) })
		}
	}
}

func (s *Service) save() error {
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
		if s.dropLocked(t) {
			s.dirty[t] = true
		}
		s.mu.Unlock()
		wake(s.sendWake) // a parent settled: its children may go
	}
	s.mu.Lock()
	var puts []store.KV
	var dels [][]byte
	for t := range s.dirty {
		if it := s.items[t]; it != nil {
			v, err := dagcbor.Encode(map[string]any{"since": it.since.UnixMilli()})
			if err != nil {
				s.mu.Unlock()
				return err
			}
			puts = append(puts, store.KV{Key: rowKey(t), Value: v})
		} else {
			dels = append(dels, rowKey(t))
		}
	}
	dirty := s.dirty
	s.dirty = map[string]bool{}
	s.mu.Unlock()
	err := s.h.Store().DeleteRecords(dels...)
	if err == nil {
		err = s.h.Store().PutRecords(puts...)
	}
	if err != nil {
		s.mu.Lock()
		for t := range dirty {
			s.dirty[t] = true
		}
		s.mu.Unlock()
	}
	return err
}

// validTxid: 64 lower-case hex digits.
func validTxid(t string) bool {
	if len(t) != 64 || strings.ToLower(t) != t {
		return false
	}
	_, err := hex.DecodeString(t)
	return err == nil
}

package broadcast

import (
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ipfs/go-cid"

	"github.com/shruggr/skein/gohost/chain"
	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/host"
	"github.com/shruggr/skein/gohost/pool"
	"github.com/shruggr/skein/gohost/store"
)

// FactPrefix: the node's status facts, `chain/tx/<txid hex>` (skein-chain shape.zig txName; the chain
// app is installed as `chain`).
const FactPrefix = "chain/tx/"

// The host records: a queued transaction, and the follower's marker.
var (
	rowTag    = []byte{'q'}
	markerKey = []byte("t" + FactPrefix)
)

func rowKey(txid string) []byte { return append(append([]byte{}, rowTag...), txid...) }

// loadLocked: the rows and the marker, from the store. Under s.mu.
func (s *Service) loadLocked() error {
	st := s.h.Store()
	err := st.ScanRecords(rowTag, func(k, v []byte) error {
		txid := string(k[len(rowTag):])
		m, err := dagcbor.Map(v)
		if err != nil {
			return fmt.Errorf("the row of %s: %w", txid, err)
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
	v, ok, err := st.Record(markerKey)
	if err != nil || !ok {
		return err
	}
	m, err := dagcbor.Map(v)
	if err != nil {
		return fmt.Errorf("the marker: %w", err)
	}
	p, ok := placeOf(m)
	if !ok {
		return errors.New("the marker is not {s, i, thread}")
	}
	s.marker = &p
	return nil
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

func (s *Service) followLoop() {
	defer s.wg.Done()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-s.followWake:
		}
		if err := s.follow(); err != nil && s.ctx.Err() == nil {
			s.log.Warn("broadcast: reading the node's facts", "error", err)
		}
	}
}

// fact: one row of the node's `events` answer under FactPrefix.
type fact struct {
	txid   string
	status string
	reason string // a `rejected` fact's
	place  chain.Place
}

// follow: every fact after the marker, page by page: the rows changed in memory, then in the store
// (deleted, then put with the marker after them, so a stop in between reads the page again).
func (s *Service) follow() error {
	s.fmu.Lock()
	defer s.fmu.Unlock()
	for {
		s.mu.Lock()
		h, after := s.h, s.marker
		s.mu.Unlock()
		facts, err := s.page(h, after)
		if err != nil || len(facts) == 0 {
			return err
		}
		now := time.Now()
		touched := map[string]bool{}
		var added bool
		s.mu.Lock()
		for _, f := range facts {
			if !validTxid(f.txid) {
				s.log.Warn("broadcast: a fact that names no txid", "name", FactPrefix+f.txid)
				continue
			}
			switch f.status {
			case "pending", "seen":
				if s.addLocked(f.txid, now) {
					touched[f.txid], added = true, true
				}
			case "mined", "rejected":
				s.releaseLocked(f.txid, Taken{Taken: f.status == "mined", Reason: f.reason})
				if s.dropLocked(f.txid) {
					touched[f.txid] = true
				}
			}
		}
		var puts []store.KV
		var dels [][]byte
		for t := range touched {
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
		last := facts[len(facts)-1].place
		s.mu.Unlock()
		mv, err := dagcbor.Encode(placeValue(last))
		if err != nil {
			return err
		}
		if err := h.Store().DeleteRecords(dels...); err != nil {
			return err
		}
		if err := h.Store().PutRecords(append(puts, store.KV{Key: markerKey, Value: mv})...); err != nil {
			return err
		}
		s.mu.Lock()
		s.marker = &last
		s.mu.Unlock()
		if added || len(dels) > 0 {
			wake(s.sendWake) // new rows; or a parent settled, so its children may go
		}
	}
}

// page: the node's facts under FactPrefix after `after` (nil: from the first), at most Page, in log
// order, on a view of the node (its snapshot).
func (s *Service) page(h *host.Host, after *chain.Place) ([]fact, error) {
	q := map[string]any{"prefix": FactPrefix, "limit": s.c.Page}
	if after != nil {
		q["after"] = placeValue(*after)
	}
	var out []fact
	err := h.Pool().View(s.ctx, h.Chain().Node(), func(c *pool.Call) error {
		r, err := c.Op("events", q)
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
		list, ok := v.([]any)
		if !ok {
			return fmt.Errorf("events: not a list: %T", v)
		}
		for _, x := range list {
			m, _ := x.(map[string]any)
			name, _ := m["name"].(string)
			p, okp := placeOf(m["place"])
			rec, okr := m["record"].(map[string]any)
			if !okp || !okr || !strings.HasPrefix(name, FactPrefix) {
				return fmt.Errorf("events: a row that is not {name: %s…, place, record}", FactPrefix)
			}
			status, _ := rec["status"].(string)
			reason, _ := rec["reason"].(string)
			out = append(out, fact{txid: strings.TrimPrefix(name, FactPrefix), status: status, reason: reason, place: p})
		}
		return nil
	})
	if errors.Is(err, pool.ErrNoState) {
		return nil, nil
	}
	return out, err
}

// placeValue: a place as the kernel reads it, {s, i, thread}.
func placeValue(p chain.Place) map[string]any {
	return map[string]any{"s": p.S, "i": p.I, "thread": p.Thread}
}

// placeOf: {s, i, thread} decoded.
func placeOf(v any) (chain.Place, bool) {
	m, ok := v.(map[string]any)
	if !ok {
		return chain.Place{}, false
	}
	si, oks := m["s"].(int64)
	ii, oki := m["i"].(int64)
	th, okt := m["thread"].(cid.Cid)
	if !oks || !oki || !okt {
		return chain.Place{}, false
	}
	return chain.Place{S: si, I: ii, Thread: th}, true
}

// validTxid: 64 lower-case hex digits.
func validTxid(t string) bool {
	if len(t) != 64 || strings.ToLower(t) != t {
		return false
	}
	_, err := hex.DecodeString(t)
	return err == nil
}

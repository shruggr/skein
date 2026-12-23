package status

// The kept rejections (the package comment, A REJECTION): the service's own list, one row per rejected
// transaction.

import (
	"bytes"
	"errors"
	"fmt"
	"slices"

	"github.com/bsv-blockchain/go-sdk/chainhash"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/store"
	"github.com/shruggr/skein/gohost/tell"
)

// rejection: a row's value, dag-cbor {record, owed}.
type rejection struct {
	record []byte   // the signed request record, as every instance is handed it
	owed   []string // the instances holding the transaction that have not answered it
}

func readRejection(l tell.List, txid chainhash.Hash) (*rejection, error) {
	b, ok, err := l.Get([]byte(txid.String()))
	if err != nil || !ok {
		return nil, err
	}
	return parseRejection(b)
}

func parseRejection(b []byte) (*rejection, error) {
	m, err := dagcbor.Map(b)
	if err != nil {
		return nil, fmt.Errorf("chain-status: a kept rejection: %w", err)
	}
	r := &rejection{}
	r.record, _ = m["record"].([]byte)
	hs, _ := m["owed"].([]any)
	for _, h := range hs {
		if t, ok := h.(string); ok {
			r.owed = append(r.owed, t)
		}
	}
	if len(r.record) == 0 {
		return nil, errors.New("chain-status: a kept rejection holds no record")
	}
	return r, nil
}

func putRejection(l tell.List, txid chainhash.Hash, r *rejection) error {
	owed := make([]any, len(r.owed))
	for i, h := range r.owed {
		owed[i] = h
	}
	b, err := dagcbor.Encode(map[string]any{"record": r.record, "owed": owed})
	if err != nil {
		return err
	}
	return l.Put(store.KV{Key: []byte(txid.String()), Value: b})
}

// list: the service's own list (Start's tool).
func (s *Service) list() (tell.List, error) {
	s.mu.Lock()
	t := s.tool
	s.mu.Unlock()
	if t == nil {
		return tell.List{}, errors.New("chain-status: not started")
	}
	return t.List(Name), nil
}

// Reject takes a rejection of txid, record the signed request POST /chain/rejected/<txid hex> (dag-cbor
// {kind, payload, signature}): kept, in place of an earlier one of txid, as owed to every instance
// holding the transaction, then queued to each. nil: it is kept, and is delivered whatever happens to
// this process.
func (s *Service) Reject(txid chainhash.Hash, record []byte) error {
	l, err := s.list()
	if err != nil {
		return err
	}
	s.rejMu.Lock()
	hs, err := s.c.Store.Holders(FollowName(txid))
	if err == nil {
		err = putRejection(l, txid, &rejection{record: record, owed: hs})
	}
	s.rejMu.Unlock()
	if err != nil {
		return fmt.Errorf("chain-status: keeping the rejection of %s: %w", txid, err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil // owed: the next start delivers it
	}
	for _, h := range hs {
		s.queueLocked(h, job{kind: kReject, txid: txid}, nil)
		s.kickLocked(h)
	}
	return nil
}

// Rejection: the signed request record of the latest rejection of txid; nil: none kept.
func (s *Service) Rejection(txid chainhash.Hash) ([]byte, error) {
	r, err := s.kept(txid)
	if err != nil || r == nil {
		return nil, err
	}
	return r.record, nil
}

func (s *Service) kept(txid chainhash.Hash) (*rejection, error) {
	l, err := s.list()
	if err != nil {
		return nil, err
	}
	s.rejMu.Lock()
	defer s.rejMu.Unlock()
	return readRejection(l, txid)
}

// settle: the rejection record of txid no longer owed to handle (nil record: whichever is kept). A row
// that holds another by now is left as it is: that one is owed on its own.
func (s *Service) settle(handle string, txid chainhash.Hash, record []byte) error {
	l, err := s.list()
	if err != nil {
		return err
	}
	s.rejMu.Lock()
	defer s.rejMu.Unlock()
	r, err := readRejection(l, txid)
	if err != nil || r == nil || (record != nil && !bytes.Equal(r.record, record)) {
		return err
	}
	i := slices.Index(r.owed, handle)
	if i < 0 {
		return nil
	}
	r.owed = slices.Delete(r.owed, i, i+1)
	return putRejection(l, txid, r)
}

// leaveOwed: j met an instance that does not run. A rejection stays owed for its start, or, when handle
// is no instance (removed: the store's holders keep its name), is owed to it no longer. false: the
// store failed (tried again).
func (s *Service) leaveOwed(handle string, j job) bool {
	if j.kind != kReject {
		return true
	}
	made, err := s.made(handle)
	if err == nil && !made {
		err = s.settle(handle, j.txid, nil)
	}
	if err != nil {
		s.log.Warn("chain-status: a rejection owed to an instance that does not run; again later", "instance", handle, "txid", j.txid.String(), "error", err)
	}
	return err == nil
}

func (s *Service) made(handle string) (bool, error) {
	v, err := s.c.Store.View(handle)
	if err != nil {
		return false, err
	}
	defer v.Close()
	return store.Made(v)
}

// queueOwed: every rejection owed to handle ("": to any instance) queued.
func (s *Service) queueOwed(handle string) error {
	l, err := s.list()
	if err != nil {
		return err
	}
	var ts []target
	if err := l.Scan(func(k, v []byte) error {
		txid, ok := hashOf(string(k))
		if !ok {
			return fmt.Errorf("chain-status: a kept rejection's key %q is not a txid", k)
		}
		r, err := parseRejection(v)
		if err != nil {
			return err
		}
		for _, h := range r.owed {
			if handle == "" || h == handle {
				ts = append(ts, target{h, job{kind: kReject, txid: txid}})
			}
		}
		return nil
	}); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, t := range ts {
		s.queueLocked(t.handle, t.j, nil)
		s.kickLocked(t.handle)
	}
	return nil
}

// instance: the tool's call on an instance's stop or start: a started one is queued what it is owed.
func (s *Service) instance(handle string, running bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !running || s.closed || s.tool == nil {
		return
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		for failures := 0; ; failures++ {
			err := s.queueOwed(handle)
			if err == nil {
				return
			}
			s.log.Warn("chain-status: reading the rejections owed to a started instance; again later", "instance", handle, "error", err)
			if tell.Pause(s.ctx, failures) != nil {
				return
			}
		}
	}()
}

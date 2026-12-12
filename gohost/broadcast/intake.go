package broadcast

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/b-open-io/1sat-stack/pkg/arcadeclient"
	"github.com/bsv-blockchain/go-sdk/chainhash"

	"github.com/shruggr/skein/gohost/chain"
)

// Status: one status of one transaction, as any source gives it (Arcade's stream and GET /tx now; its
// web callbacks later): the txid (display hex), the status word, and, for a mined one, its merkle
// path (BRC-74 bytes) and its block's height when known.
type Status struct {
	Txid        string
	TxStatus    string
	MerklePath  []byte
	BlockHeight uint64
}

// FromArcade: Arcade's status (arcadeclient.TransactionStatus: GET /tx, and the body of its web
// callbacks) as a Status; its merklePath hex decoded (nothing else is read of it here: the chain
// checks the path).
func FromArcade(st *arcadeclient.TransactionStatus) (Status, error) {
	out := Status{Txid: strings.ToLower(st.Txid), TxStatus: st.TxStatus, BlockHeight: st.BlockHeight}
	if st.MerklePath != "" {
		p, err := hex.DecodeString(st.MerklePath)
		if err != nil {
			return out, fmt.Errorf("broadcast: the merkle path of %s is not hex: %w", st.Txid, err)
		}
		out.MerklePath = p
	}
	return out, nil
}

// isRejection: the rejection words (skein-sdk chain/src/state.zig isRejection): only these reject a
// transaction at the chain. DOUBLE_SPEND_ATTEMPTED is not one.
func isRejection(w string) bool { return w == "REJECTED" || w == "INVALID" || w == "MALFORMED" }

// isMined: the statuses that carry a merkle path.
func isMined(w string) bool { return w == "MINED" || w == "IMMUTABLE" }

// Take: the one intake of a status. A merkle path is offered to the chain as a proof, once (the chain
// records it under the root it proves, its header there or not); a rejection word is a signed
// request to the chain instance with the broadcaster's own key (reject). Every
// other status changes nothing (it marks the transaction taken by the broadcaster). Any status releases
// the waits on the transaction (taken.go): a rejection word as refused, any other as taken. The error:
// the chain could not be asked (the status is not lost: the next reconcile asks again).
func (s *Service) Take(ctx context.Context, st Status) error {
	s.mu.Lock()
	h := s.h
	if it := s.items[st.Txid]; it != nil {
		it.taken, it.givenUp = true, false
	}
	s.releaseLocked(st.Txid, outcomeOf(st.TxStatus))
	s.mu.Unlock()
	if h == nil {
		return fmt.Errorf("broadcast: not started")
	}
	id, err := chainhash.NewHashFromHex(st.Txid)
	if err != nil {
		return fmt.Errorf("broadcast: %q is not a txid: %w", st.Txid, err)
	}
	switch {
	case isMined(st.TxStatus) && len(st.MerklePath) > 0:
		return s.offer(ctx, *id, st.MerklePath, st.BlockHeight)
	case isRejection(st.TxStatus):
		return s.reject(ctx, *id, st.TxStatus)
	}
	return nil
}

// offer: the proof to the chain (its `mined` fact, when the header is ours, settles the row: Changed);
// a path the chain refuses (ErrProof) or a transaction it does not hold (ErrUnknown) → logged, not
// kept.
func (s *Service) offer(ctx context.Context, txid chainhash.Hash, path []byte, height uint64) error {
	err := s.h.Chain().OfferProof(ctx, txid, path)
	switch {
	case errors.Is(err, chain.ErrProof), errors.Is(err, chain.ErrUnknown):
		s.log.Warn("broadcast: the chain refused a proof", "txid", txid.String(), "why", err)
		return nil
	case err != nil:
		return fmt.Errorf("broadcast: offering the proof of %s: %w", txid, err)
	}
	s.log.Info("broadcast: proof taken", "txid", txid.String(), "height", height)
	return nil
}

// reject: the broadcaster's rejection word to the chain: a signed request to the chain instance
// (host.Host.Reject: POST /kernel/reject, signed with the broadcaster's own key), whose view pass
// and the job's write are the kernel's, the chain module's decision (never a proven transaction or one with a proven descendant; its spenders follow). A
// transaction the chain does not hold (404) or a proven one (409) → logged.
func (s *Service) reject(ctx context.Context, txid chainhash.Hash, word string) error {
	status, body, err := s.h.Reject(ctx, txid, word)
	var code string
	if err == nil && status != http.StatusOK {
		var e struct{ Code, Description string }
		json.Unmarshal(body, &e)
		code = e.Code
		switch {
		case status == http.StatusNotFound && code == "ERR_UNKNOWN", status == http.StatusConflict && code == "ERR_PROVEN":
		default:
			err = fmt.Errorf("the chain instance answered %d: %s", status, body)
		}
	}
	did := err == nil && status == http.StatusOK
	if s.onReject != nil {
		s.onReject(txid.String(), did, err)
	}
	switch {
	case err != nil:
		return fmt.Errorf("broadcast: rejecting %s: %w", txid, err)
	case code == "ERR_UNKNOWN":
		s.log.Warn("broadcast: the broadcaster rejected a transaction the chain does not hold", "txid", txid.String(), "txStatus", word)
		return nil
	}
	s.log.Info("broadcast: rejected at the chain", "txid", txid.String(), "txStatus", word, "rejected", did)
	return nil
}

// streamLoop: Arcade's stream (arcadeclient Subscribe, from now: the start's reconcile covers what
// came before). An event for a queued transaction marks it taken; a terminal one is asked for in
// full (GetStatus: the stream's events carry no merkle path) and taken.
func (s *Service) streamLoop() {
	defer s.wg.Done()
	for ev := range s.c.Events.Subscribe(s.ctx, "") {
		txid := strings.ToLower(ev.Txid)
		s.mu.Lock()
		it := s.items[txid]
		if it != nil {
			it.taken, it.givenUp = true, false
		}
		if !isRejection(ev.TxStatus) { // a rejection is the outcome once taken in full (ask → Take)
			s.releaseLocked(txid, Taken{Taken: true})
		}
		s.mu.Unlock()
		if it == nil || !(isMined(ev.TxStatus) || isRejection(ev.TxStatus)) {
			continue
		}
		s.ask(txid)
	}
}

// ask: one transaction's status from the broadcaster, taken. Not known there (nil): posted again.
// A row whose post is in flight is not asked about until that post has answered (the broadcaster may
// not have a record of it yet); a "not known" answer is acted on only when no post of the row began
// while it was asked (that post's own answer says whether it was taken).
func (s *Service) ask(txid string) {
	n, ok := s.afterPost(txid)
	if !ok {
		return
	}
	st, err := s.c.Status.GetStatus(s.ctx, txid)
	if err != nil {
		if s.ctx.Err() == nil {
			s.log.Warn("broadcast: asking a status", "txid", txid, "error", err)
		}
		return
	}
	if st == nil {
		s.mu.Lock()
		if it := s.items[txid]; it != nil && it.posting == nil && it.posts == n {
			it.taken, it.givenUp, it.next = false, false, time.Time{}
		}
		s.mu.Unlock()
		wake(s.sendWake)
		return
	}
	in, err := FromArcade(st)
	if err != nil {
		s.log.Warn("broadcast: a status not understood", "txid", txid, "error", err)
		return
	}
	in.Txid = txid
	if err := s.Take(s.ctx, in); err != nil && s.ctx.Err() == nil {
		s.log.Warn("broadcast: taking a status", "txid", txid, "error", err)
	}
}

// afterPost: once no post of txid is in flight, the number of its posts begun so far; false when the
// service is closing.
func (s *Service) afterPost(txid string) (int, bool) {
	for {
		s.mu.Lock()
		it := s.items[txid]
		if it == nil || it.posting == nil {
			n := 0
			if it != nil {
				n = it.posts
			}
			s.mu.Unlock()
			return n, true
		}
		answered := it.posting
		s.mu.Unlock()
		select {
		case <-answered:
		case <-s.ctx.Done():
			return 0, false
		}
	}
}

// reconcile: every queued row (all), or those queued at least ReconcileAge ago, asked for.
func (s *Service) reconcile(all bool) {
	s.mu.Lock()
	var ts []string
	for _, t := range s.order {
		if it := s.items[t]; it != nil && (all || time.Since(it.since) >= s.c.ReconcileAge) {
			ts = append(ts, t)
		}
	}
	s.mu.Unlock()
	for _, t := range ts {
		if s.ctx.Err() != nil {
			return
		}
		s.ask(t)
	}
	if len(ts) > 0 {
		s.log.Info("broadcast: reconciled", "asked", len(ts), "all", all)
	}
}

// tickLoop: at start, one reconcile of every row; then every Reconcile a reconcile of the rows queued
// long enough.
func (s *Service) tickLoop() {
	defer s.wg.Done()
	s.reconcile(true)
	t := time.NewTicker(s.c.Tick)
	defer t.Stop()
	last := time.Now()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-t.C:
		}
		if time.Since(last) >= s.c.Reconcile {
			last = time.Now()
			s.reconcile(false)
		}
	}
}

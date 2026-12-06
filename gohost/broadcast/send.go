package broadcast

import (
	"context"
	"fmt"
	"time"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"

	"github.com/shruggr/skein/gohost/host"
)

// build: the queued transaction with the source transaction of every input the chain holds (so
// go-sdk posts it in Extended Format: chain.Service.Tx), and its inputs' txids.
func build(ctx context.Context, h *host.Host, txid string) (*transaction.Transaction, []string, error) {
	id, err := chainhash.NewHashFromHex(txid)
	if err != nil {
		return nil, nil, err
	}
	tx, err := h.Chain().Tx(ctx, *id)
	if err != nil {
		return nil, nil, err
	}
	var parents []string
	seen := map[string]bool{}
	for _, in := range tx.Inputs {
		p := in.SourceTXID.String()
		if in.SourceTransaction == nil {
			return nil, nil, fmt.Errorf("the parent %s of %s is not held", p, txid)
		}
		if !seen[p] {
			seen[p] = true
			parents = append(parents, p)
		}
	}
	return tx, parents, nil
}

func (s *Service) sendLoop() {
	defer s.wg.Done()
	timer := time.NewTimer(time.Hour)
	defer timer.Stop()
	for {
		next := s.sendDue()
		wait := time.Hour
		if !next.IsZero() {
			wait = max(time.Until(next), 10*time.Millisecond)
		}
		timer.Reset(wait)
		select {
		case <-s.ctx.Done():
			return
		case <-s.sendWake:
		case <-timer.C:
		}
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
	}
}

// sendDue: every row due now, in queue order, posted; a row waits while one of its parents is
// queued and not taken. The earliest next try of the rows still waiting on a back-off (zero: none).
func (s *Service) sendDue() time.Time {
	s.mu.Lock()
	h := s.h
	var due []string
	now := time.Now()
	for _, t := range s.order {
		if it := s.items[t]; it != nil && !it.taken && !it.givenUp && !it.next.After(now) {
			due = append(due, t)
		}
	}
	s.mu.Unlock()
	for _, t := range due {
		if s.ctx.Err() != nil {
			return time.Time{}
		}
		s.post(h, t)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var next time.Time
	for _, it := range s.items {
		if !it.taken && !it.givenUp && it.attempts > 0 && (next.IsZero() || it.next.Before(next)) {
			next = it.next
		}
	}
	return next
}

// post: one row posted through the Broadcaster (outside the lock).
func (s *Service) post(h *host.Host, txid string) {
	tx, parents, err := build(s.ctx, h, txid)
	s.mu.Lock()
	it := s.items[txid]
	if it == nil || it.taken {
		s.mu.Unlock()
		return
	}
	if err != nil {
		s.backoffLocked(it, "", err.Error())
		s.mu.Unlock()
		return
	}
	for _, p := range parents {
		if pi := s.items[p]; pi != nil && !pi.taken {
			s.mu.Unlock() // waits for its parent: woken when the parent is taken
			return
		}
	}
	answered := make(chan struct{}) // a status is not asked of the row until this post has answered (ask)
	posting := it
	posting.posting = answered
	posting.posts++
	s.mu.Unlock()
	ok, fail := s.c.Broadcaster.BroadcastCtx(s.ctx, tx)
	s.mu.Lock()
	defer s.mu.Unlock()
	posting.posting = nil
	close(answered)
	if s.onPost != nil {
		code := ""
		if fail != nil {
			code = fail.Code
		}
		s.onPost(txid, ok != nil, code)
	}
	if it = s.items[txid]; it == nil {
		return
	}
	if ok != nil {
		it.taken = true
		s.releaseLocked(txid, Taken{Taken: true})
		s.log.Info("broadcast: taken", "txid", txid, "message", ok.Message)
		wake(s.sendWake) // its children may go now
		return
	}
	if s.ctx.Err() != nil {
		return
	}
	s.backoffLocked(it, fail.Code, fail.Description)
}

// backoffLocked: a failed post's next try, or the row given up. Never a rejection: only the
// broadcaster's own status says that (the intake). Under s.mu.
func (s *Service) backoffLocked(it *item, code, why string) {
	it.attempts++
	if time.Since(it.since) >= s.c.GiveUp {
		it.givenUp = true
		s.log.Warn("broadcast: not taken; no more posts until a reconcile finds it untaken", "txid", it.txid, "queued", it.since, "attempts", it.attempts, "code", code, "why", why)
		return
	}
	wait := s.c.Retry << min(it.attempts-1, 20)
	if wait > s.c.MaxRetry || wait <= 0 {
		wait = s.c.MaxRetry
	}
	it.next = time.Now().Add(wait)
	s.log.Info("broadcast: not taken; tried again later", "txid", it.txid, "attempts", it.attempts, "in", wait, "code", code, "why", why)
}

package broadcast

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"time"

	"github.com/b-open-io/1sat-stack/pkg/arcadeclient"
	"github.com/bsv-blockchain/go-sdk/wallet"

	"github.com/shruggr/skein/gohost/chain"
	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/front"
	"github.com/shruggr/skein/gohost/pool"
	"github.com/shruggr/skein/gohost/signed"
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
// callbacks) as a Status; its merklePath hex decoded (nothing else is read of it here: the node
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

// isRejection: the chain app's rejection words (skein-sdk chain/src/state.zig isRejection): only
// these change a transaction at /chain/rejected. DOUBLE_SPEND_ATTEMPTED is not one.
func isRejection(w string) bool { return w == "REJECTED" || w == "INVALID" || w == "MALFORMED" }

// isMined: the statuses that carry a merkle path.
func isMined(w string) bool { return w == "MINED" || w == "IMMUTABLE" }

// Take: the one intake of a status. A merkle path is offered to the node as a proof (an early one
// kept and offered again after its header); a rejection word becomes the host's signed attestation
// at the node's /chain/rejected. Every other status changes nothing (it marks the transaction taken by
// the broadcaster). The error: the node could not be asked (the status is not lost: the next
// reconcile asks again).
func (s *Service) Take(ctx context.Context, st Status) error {
	s.mu.Lock()
	h := s.h
	if it := s.items[st.Txid]; it != nil {
		it.taken, it.givenUp = true, false
	}
	s.mu.Unlock()
	if h == nil {
		return fmt.Errorf("broadcast: not started")
	}
	switch {
	case isMined(st.TxStatus) && len(st.MerklePath) > 0:
		return s.offer(ctx, st.Txid, st.MerklePath, st.BlockHeight)
	case isRejection(st.TxStatus):
		return s.attest(ctx, st.Txid, st.TxStatus)
	}
	return nil
}

// offer: the proof to the node. Taken → the follower woken (the node's `mined` fact settles the row);
// 425 ERR_EARLY_PROOF → kept in memory, offered again when the tip reaches its height; any other
// refusal → logged, not kept.
func (s *Service) offer(ctx context.Context, txid string, path []byte, height uint64) error {
	c, err := s.h.Chain().OfferProof(ctx, chain.Proof{Txid: txid, Path: path})
	if err != nil {
		return fmt.Errorf("broadcast: offering the proof of %s: %w", txid, err)
	}
	code, refused, why := refusalOf(c)
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case refused && code == "ERR_EARLY_PROOF":
		if _, had := s.early[txid]; !had {
			s.log.Info("broadcast: a proof before its header; kept until the header", "txid", txid, "height", height)
		}
		s.early[txid] = early{path: path, height: height}
	case refused:
		delete(s.early, txid)
		s.log.Warn("broadcast: the node refused a proof", "txid", txid, "code", code, "why", why)
	default:
		delete(s.early, txid)
		s.log.Info("broadcast: proof taken", "txid", txid, "height", height)
		wake(s.followWake)
	}
	return nil
}

// refusalOf: the node's {refused: {status, code, reason}}, if that is what it answered.
func refusalOf(c pool.Committed) (code string, refused bool, why string) {
	if c.Reply.Error != "" {
		return "", true, c.Reply.Error
	}
	v, err := c.Reply.Value()
	if err != nil {
		return "", false, ""
	}
	m, _ := v.(map[string]any)
	r, ok := m["refused"].(map[string]any)
	if !ok {
		return "", false, ""
	}
	code, _ = r["code"].(string)
	why, _ = r["reason"].(string)
	return code, true, why
}

// attest: the rejection as a `signed` request POST /chain/rejected, body dag-cbor {txid, txStatus},
// from the host's status key to the node, through Front.ServeRecord (the onboard certifier's way; the signature package `signed`). The
// kernel checks the signature; the row's role `chain.status` admits only a granted key. A node that
// does not grant this host's status key refuses it: logged plainly, nothing else (a proven
// transaction is never changed by it: the chain module's rule).
func (s *Service) attest(ctx context.Context, txid, word string) error {
	h := s.h
	node := h.Chain().Node()
	body, err := dagcbor.Encode(map[string]any{"txid": txid, "txStatus": word})
	if err != nil {
		return err
	}
	iw, err := h.Keys().Wallet(node)
	if err != nil {
		return err
	}
	id, err := iw.GetPublicKey(ctx, wallet.GetPublicKeyArgs{IdentityKey: true}, "")
	if err != nil {
		return err
	}
	rec := front.Record{Method: http.MethodPost, Path: "/chain/rejected", Headers: map[string]string{"content-type": "application/cbor"}, Body: body}
	if rec.Signature, err = signed.Signature(ctx, s.status, id.PublicKey.Compressed(), rec.Payload()); err != nil {
		return err
	}
	rw := httptest.NewRecorder()
	h.Front().ServeRecord(ctx, rw, node, 0, rec)
	if rw.Body.Len() == 0 && len(rw.Header()) == 0 {
		return fmt.Errorf("broadcast: no answer to the rejection of %s (the host stopping)", txid)
	}
	code, desc := hostRefusal(rw.Body.Bytes())
	if s.onAttest != nil {
		s.onAttest(txid, rw.Code, code)
	}
	if rw.Code != http.StatusOK {
		s.log.Warn("broadcast: the broadcaster rejected a transaction and the node did not take this host's attestation of it (is the role chain.status granted to the host's status key?)",
			"txid", txid, "txStatus", word, "status", rw.Code, "code", code, "why", desc,
			"statusKey", hex.EncodeToString(h.StatusKey().PubKey().Compressed()))
		return nil
	}
	outcome := ""
	if m, err := dagcbor.Map(rw.Body.Bytes()); err == nil {
		outcome, _ = m["outcome"].(string)
	}
	s.log.Info("broadcast: rejection attested at the node", "txid", txid, "txStatus", word, "outcome", outcome)
	wake(s.followWake)
	return nil
}

// hostRefusal: a refusal body's code and description (the host's JSON {status: "error", code,
// description}); "" when it is not one.
func hostRefusal(b []byte) (string, string) {
	var e struct{ Status, Code, Description string }
	if json.Unmarshal(b, &e) != nil || e.Status != "error" {
		return "", ""
	}
	return e.Code, e.Description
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
		s.mu.Unlock()
		if it == nil || !(isMined(ev.TxStatus) || isRejection(ev.TxStatus)) {
			continue
		}
		s.ask(txid)
	}
}

// ask: one transaction's status from the broadcaster, taken. Not known there (nil): posted again.
func (s *Service) ask(txid string) {
	st, err := s.c.Status.GetStatus(s.ctx, txid)
	if err != nil {
		if s.ctx.Err() == nil {
			s.log.Warn("broadcast: asking a status", "txid", txid, "error", err)
		}
		return
	}
	if st == nil {
		s.mu.Lock()
		if it := s.items[txid]; it != nil {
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

// tickLoop: at start, one reconcile of every row (after the first read of the facts); then every
// Tick the follower woken and the header holder's tip looked at (a new tip: the early proofs at or
// below it offered again, the follower woken for a reorg's facts); every Reconcile a reconcile of the
// rows queued long enough.
func (s *Service) tickLoop() {
	defer s.wg.Done()
	s.firstFollow()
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
		wake(s.followWake)
		s.tipMoved()
		if time.Since(last) >= s.c.Reconcile {
			last = time.Now()
			s.reconcile(false)
		}
	}
}

// firstFollow: one read of the facts from the marker before the start's reconcile (the follower's
// loop may run beside it: both take the rows under the lock).
func (s *Service) firstFollow() {
	if err := s.follow(); err != nil && s.ctx.Err() == nil {
		s.log.Warn("broadcast: reading the node's facts", "error", err)
	}
}

// tipMoved: the holder's tip; when it moved, the early proofs at or below it are offered again.
func (s *Service) tipMoved() {
	tip, err := s.h.Chain().Tip(s.ctx)
	if err != nil {
		if s.ctx.Err() == nil {
			s.log.Warn("broadcast: the header holder's tip", "error", err)
		}
		return
	}
	key := tip.Root.String()
	s.mu.Lock()
	moved := key != s.lastTip
	s.lastTip = key
	var due []string
	var paths []early
	if moved {
		for t, e := range s.early {
			if e.height == 0 || e.height <= uint64(tip.Height) {
				due, paths = append(due, t), append(paths, e)
			}
		}
	}
	s.mu.Unlock()
	if !moved {
		return
	}
	for i, t := range due {
		if err := s.offer(s.ctx, t, paths[i].path, paths[i].height); err != nil && s.ctx.Err() == nil {
			s.log.Warn("broadcast: offering a kept proof again", "txid", t, "error", err)
		}
	}
}

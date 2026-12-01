package broadcast

// One status from Arcade (the stream's, a webhook's, or its answer to a post): arc.ts:369-445.

import (
	"fmt"
	"strings"
)

// outcomeOf: what a status says of this host's broadcast — taken, or refused as invalid (a REJECTED).
func outcomeOf(ev map[string]any) outcome {
	if ev["txStatus"] != "REJECTED" {
		return outcome{taken: true}
	}
	if s, ok := ev["extraInfo"].(string); ok && s != "" {
		return outcome{reason: s}
	}
	if c, ok := ev["code"]; ok && isNumber(c) {
		return outcome{reason: "ARC " + jsString(c)}
	}
	return outcome{reason: "REJECTED"}
}

// release: the holds on txid answered with what ev says of the broadcast.
func (r *remote) release(txid string, ev map[string]any) {
	r.mu.Lock()
	s := r.holds[txid]
	delete(r.holds, txid)
	r.mu.Unlock()
	if s == nil {
		return
	}
	out := outcomeOf(ev)
	for w := range s {
		w.ch <- out
	}
}

func short(txid string) string {
	if len(txid) > 8 {
		return txid[:8]
	}
	return txid
}

// deliver: a proof or a REJECTED (rule 8) is routed to every instance holding the transaction, once — a
// proof as an event (Hooks.Admit), a REJECTED as the status service's request (Hooks.Status); askers (a
// post's broadcasters) get it even when it was routed before: Arcade's answer to a duplicate is the news
// for an instance that broadcast it later. Any other status is the host's: recorded, logged, sent to no
// instance. Either way the answers held on it are released. The number of instances it reached; an
// error only from the store.
func (r *remote) deliver(v any, via string, askers []string) (int, error) {
	ev, why := StatusOf(v)
	if why != "" {
		r.say("router", fmt.Sprintf("arcade %s: not a status (%s): ignored", via, why))
		return 0, nil
	}
	txid := ev["txid"].(string)
	st := ev["txStatus"].(string)
	// A REJECTED the stream or a webhook carries with one of our codes or 476 is no verdict: logged, not routed.
	if via != "post" && st == "REJECTED" {
		if c, ok := ev["code"]; ok {
			if _, known := codeOf(c); known != nil && known.Stream != ClassInvalid {
				extra := ""
				if s, ok := ev["extraInfo"].(string); ok {
					extra = ": " + s
				}
				w := fmt.Sprintf("REJECTED with ARC %s (%s)%s", jsString(c), known.What, extra)
				line := fmt.Sprintf("ERROR arcade %s: %s %s: our payload or request at fault (a host defect), no verdict on the transaction — not routed", via, short(txid), w)
				if known.Stream == ClassNotFinal {
					line = fmt.Sprintf("arcade %s: %s %s: not final yet, no verdict — not routed", via, short(txid), w)
				}
				hs := r.holders(txid)
				if len(hs) == 0 {
					hs = []string{"router"}
				}
				for _, h := range hs {
					r.say(h, line)
				}
				return 0, nil
			}
		}
	}
	bh, _ := ev["blockHash"].(string)
	key := st + " " + bh
	proof := ProofOf(ev)
	if proof == nil && st != "REJECTED" {
		// The host's own (rule 8): recorded and logged, into no instance; the answers held on it released.
		marked, err := r.db.MarkStatus(txid, key)
		if err != nil {
			return 0, err
		}
		if marked {
			r.say("router", fmt.Sprintf("arcade %s: %s %s (host-level: not delivered)", via, short(txid), st))
		} else {
			r.mu.Lock()
			r.stats.duplicates++
			r.mu.Unlock()
		}
		r.release(txid, ev)
		return 0, nil
	}
	send := func(hs []string) int {
		n := 0
		for _, h := range hs {
			var err error
			if proof != nil {
				if r.h.Admit != nil {
					err = r.h.Admit(h, proof)
				}
			} else if r.h.Status != nil {
				err = r.h.Status(h, StatusBodyOf(ev))
			}
			if err != nil {
				what := "status"
				if proof != nil {
					what = "proof"
				}
				r.say(h, fmt.Sprintf("arcade: %s %s %s not delivered: %s", what, short(txid), st, err.Error()))
				continue
			}
			n++
		}
		return n
	}
	ik := txid + " " + key
	r.mu.Lock()
	busy := r.inflight[ik]
	r.mu.Unlock()
	dup := false
	if busy != nil {
		<-busy.done
		dup = true
	}
	var mine *routing
	if !dup {
		r.mu.Lock()
		if other := r.inflight[ik]; other != nil {
			// routed meanwhile by another delivery: a duplicate, once that one is done
			r.mu.Unlock()
			<-other.done
			dup = true
		} else {
			has, err := r.db.HasStatus(txid, key)
			if err != nil {
				r.mu.Unlock()
				return 0, err
			}
			if has {
				dup = true
			} else {
				mine = &routing{done: make(chan struct{})}
				r.inflight[ik] = mine
			}
			r.mu.Unlock()
		}
	}
	if dup {
		r.mu.Lock()
		r.stats.duplicates++
		r.mu.Unlock()
		r.release(txid, ev)
		if len(askers) == 0 {
			return 0, nil
		}
		n := send(askers)
		r.say("router", fmt.Sprintf("arcade %s: %s %s (routed before) → %s, who broadcast it", via, short(txid), st, strings.Join(askers, ", ")))
		return n, nil
	}
	defer func() {
		r.mu.Lock()
		delete(r.inflight, ik)
		r.mu.Unlock()
		close(mine.done)
	}()
	hs := []string{}
	seen := map[string]bool{}
	for _, h := range append(r.holders(txid), askers...) {
		if !seen[h] {
			seen[h] = true
			hs = append(hs, h)
		}
	}
	n := send(hs)
	if _, err := r.db.MarkStatus(txid, key); err != nil {
		return n, err
	}
	r.release(txid, ev)
	r.mu.Lock()
	r.stats.routed++
	r.stats.admitted += n
	if proof != nil {
		r.stats.proofs += n
	} else {
		r.stats.statuses += n
	}
	r.mu.Unlock()
	how := " (a status message)"
	if proof != nil {
		how = " (a proof event)"
	}
	to := "no instance holds it"
	if len(hs) > 0 {
		to = strings.Join(hs, ", ")
	}
	r.say("router", fmt.Sprintf("arcade %s: %s %s%s → %s", via, short(txid), st, how, to))
	return n, nil
}

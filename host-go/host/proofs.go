package host

import (
	"encoding/hex"
	"errors"
	"fmt"

	"github.com/shruggr/skein/host-go/door"
)

// OfferProof is a merkle proof for a transaction an instance holds (router.ts:661-687): the event
// chain/proof through the chain app's proof check. An EARLY proof (refused ERR_EARLY_PROOF: its header
// not held yet) is kept in host memory and offered again after each header the host takes (nil entry,
// nil error); any other refusal is the proof's (it is dropped).
func (h *Host) OfferProof(handle string, proof map[string]any) ([]byte, error) {
	key := proofKey(proof)
	e, err := h.AdmitEvent(handle, proofEvent, proof)
	if err == nil {
		h.dropEarly(handle, key)
		return e, nil
	}
	var r *door.Refused
	if errors.As(err, &r) && r.Answer.Code == earlyProofCode {
		h.mu.Lock()
		m := h.early[handle]
		if m == nil {
			m = newOrdered[map[string]any]()
			h.early[handle] = m
		}
		m.set(key, proof)
		h.mu.Unlock()
		reason := r.Answer.Reason
		if reason == "" {
			reason = "its header is not held yet"
		}
		h.say(handle, fmt.Sprintf("proof %s: early (%s): offered again after the next header", jsSlice8(proof["txid"]), reason))
		return nil, nil
	}
	h.dropEarly(handle, key)
	return nil, err
}

func (h *Host) dropEarly(handle, key string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if m := h.early[handle]; m != nil {
		m.del(key)
	}
}

// retryProofs (router.ts:683-687): each early proof of handle offered again — taken, early still, or
// refused (dropped, a line).
func (h *Host) retryProofs(handle string) {
	h.mu.Lock()
	var ps []map[string]any
	if m := h.early[handle]; m != nil {
		ps = m.values()
	}
	h.mu.Unlock()
	for _, p := range ps {
		if _, err := h.OfferProof(handle, p); err != nil {
			h.say(handle, fmt.Sprintf("proof %s: refused: %s", jsSlice8(p["txid"]), err.Error()))
		}
	}
}

// proofKey (router.ts:2026): the txid and the first 64 hex digits of the path.
func proofKey(p map[string]any) string {
	path := ""
	if b, ok := p["path"].([]byte); ok {
		path = hex.EncodeToString(b)
		if len(path) > 64 {
			path = path[:64]
		}
	}
	return jsString(p["txid"]) + " " + path
}

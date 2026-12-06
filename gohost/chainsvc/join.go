package chain

import (
	"context"
	"errors"
	"slices"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/store"
)

// The service as the pool reaches it (pool.Chain; plan-chain-slice-answers.md boundary 4 and I2).

// Answer: the kernel's `chain` request {op: "validate", beef} → {pass: {txid}} | {reject: {status,
// code, reason}} (the chain's refusal, as the check's); a failure (the store) as an error, whose text
// the kernel carries. txid: the 32 bytes in display order — their hex is the txid as the chain's facts
// name it (chain/tx/<hex>).
func (s *Service) Answer(ctx context.Context, v []byte) ([]byte, error) {
	m, err := dagcbor.Map(v)
	if err != nil {
		return nil, err
	}
	beef, ok := m["beef"].([]byte)
	if m["op"] != "validate" || !ok || len(m) != 2 {
		return nil, errors.New(`chain: want {op: "validate", beef: <bytes>}`)
	}
	txid, r, err := s.Validate(ctx, beef)
	if err != nil {
		return nil, err
	}
	if r != nil {
		return dagcbor.Encode(map[string]any{"reject": map[string]any{"status": int64(r.Status), "code": r.Code, "reason": r.Reason}})
	}
	b := txid.CloneBytes()
	slices.Reverse(b)
	return dagcbor.Encode(map[string]any{"pass": map[string]any{"txid": b}})
}

// Join: the chain's part of the instance's write that commits beef (Part), and Saved for after its
// sync. A refusal (*Refusal) is store.ErrRefused.
func (s *Service) Join(ctx context.Context, beef []byte) (store.ChainPart, func(), error) {
	p, r, err := s.Part(ctx, beef)
	if err != nil {
		return store.ChainPart{}, nil, err
	}
	if r != nil {
		return store.ChainPart{}, nil, r
	}
	return p.Part, func() { s.Saved(p) }, nil
}

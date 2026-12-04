package chain

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/pool"
)

// Tip: the node's chain tip, its latest `chain/tip` fact (plan-facts-index step 3).
type Tip struct {
	Height int64
	Hash   string // the tip header's hash, display hex, as the node stated it ("": the node holds no header yet)
	// Moved: this call's run was taken (TakeHeaders only).
	Moved bool
}

// Proof: a merkle proof for a transaction the node holds, handed through as given.
type Proof struct {
	Txid string // display hex
	Path []byte // BRC-74 bytes
}

// TakeHeaders hands a run of 80-byte headers (parents first, as given; `from` the first one's
// height, 0: the run follows the node's tip) to the node: the event `chain/headers` {kind:
// "headers", from?, raws} (no `from` for 0), checked by the
// chain app's `chain.headers` and committed on the node's queue (one node commit per run). Runs are
// taken one at a time. A run the node refuses 409 ERR_UNCONNECTED (its first header's parent is not
// the node's header at from-1) is ErrUnconnected; 409 ERR_KNOWN and ERR_LIGHTER take nothing (Moved
// false, no error); any other refusal (422 ERR_HEADER) is the error. The Tip is the node's after
// it; the Committed is the node's (zero when nothing was committed).
func (s *Service) TakeHeaders(ctx context.Context, from uint32, raws [][]byte) (Tip, pool.Committed, error) {
	s.hmu.Lock()
	defer s.hmu.Unlock()
	list := make([]any, len(raws))
	for i, r := range raws {
		list[i] = r
	}
	rec := map[string]any{"kind": "headers", "raws": list}
	if from > 0 {
		rec["from"] = int64(from)
	}
	c, err := s.nodeEvent(ctx, "chain/headers", rec)
	if err != nil {
		return Tip{}, pool.Committed{}, err
	}
	if code, refused, why := RefusalOf(c); refused {
		switch code {
		case "ERR_UNCONNECTED":
			return Tip{}, pool.Committed{}, fmt.Errorf("%w: %s", ErrUnconnected, why)
		case "ERR_KNOWN", "ERR_LIGHTER":
			tip, err := s.Tip(ctx)
			return tip, pool.Committed{}, err
		}
		return Tip{}, pool.Committed{}, fmt.Errorf("chain: the node refused a run of headers from %d: %s %s", from, code, why)
	}
	tip, err := s.Tip(ctx)
	tip.Moved = true
	return tip, c, err
}

// OfferProof: the event `chain/proof` {kind: "proof", txid, path} to the node. The node's check
// answers as it does (404 / 422 ERR_PROOF; no header is read: a proof before its header is taken
// and recorded under the root it proves), returned as given in Committed.Reply; a proof it takes is
// committed (the transaction mined in that step when the root is our header's at the path's height,
// else in the header step that brings it; its watchers' events reach the sink).
func (s *Service) OfferProof(ctx context.Context, pr Proof) (pool.Committed, error) {
	return s.nodeEvent(ctx, "chain/proof", map[string]any{"kind": "proof", "txid": pr.Txid, "path": pr.Path})
}

// nodeEvent: CHECK and COMMIT of an event arrival on one writer open of the node, on its queue. A
// CHECK that ends in anything but READY is returned as given.
func (s *Service) nodeEvent(ctx context.Context, name string, record map[string]any) (pool.Committed, error) {
	return s.nodeArrival(ctx, name, map[string]any{"event": record, "name": name, "time": stamp(time.Now())})
}

// nodeArrival: CHECK and COMMIT of an arrival (an event's, or a request's such as the watch request,
// plan-facts-index step 5) on one writer open of the node, on its queue; `what` names it in errors. A
// CHECK that ends in anything but READY is returned as given.
func (s *Service) nodeArrival(ctx context.Context, what string, arrival map[string]any) (pool.Committed, error) {
	var out pool.Committed
	err := s.p.Job(ctx, s.node, func(w *pool.Writer) error {
		r, err := w.Check(arrival)
		if err != nil {
			return err
		}
		if r.Error == "" {
			fs, err := dagcbor.Fields(r.OK)
			if err != nil {
				return fmt.Errorf("chain: the node's check of %s: %w", what, err)
			}
			if ready := fs["ready"]; ready != nil {
				out, err = w.Commit(ready)
				return err
			}
		}
		out = pool.Committed{Reply: r}
		return nil
	})
	return out, err
}

// RefusalOf: the node's {refused: {status, code, reason}} (a check's, or a recheck's at COMMIT), if
// that is what it answered; a frame error is a refusal with no code.
func RefusalOf(c pool.Committed) (code string, refused bool, why string) {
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

// ErrUnconnected: a run of headers whose first header's parent is not the node's header at the
// height below it (the chain app's 409 ERR_UNCONNECTED). A header source answers it by offering a
// run that starts lower (the competing branch from below the fork). Any other refusal of a run (a
// bad header, a bad link inside the run) is not this.
var ErrUnconnected = errors.New("chain: the run does not connect to the node's best chain")

// Tip: the node's latest `chain/tip` fact, read on a view of the node (its snapshot): Hash "" and
// Height 0 when it holds no header yet.
func (s *Service) Tip(ctx context.Context) (Tip, error) {
	var tip Tip
	err := s.p.View(ctx, s.node, func(c *pool.Call) error {
		r, err := c.Op("events", map[string]any{"name": "chain/tip", "latest": true})
		if err != nil {
			return err
		}
		if r.Error != "" {
			return fmt.Errorf("chain: the node's chain/tip: %s", r.Error)
		}
		v, err := r.Value()
		if err != nil {
			return err
		}
		list, ok := v.([]any)
		if !ok {
			return fmt.Errorf("chain: the node's chain/tip: not a list: %T", v)
		}
		if len(list) == 0 {
			return nil
		}
		row, _ := list[len(list)-1].(map[string]any)
		rec, _ := row["record"].(map[string]any)
		h, okh := rec["height"].(int64)
		hash, okx := rec["hash"].(string)
		if !okh || !okx {
			return fmt.Errorf("chain: the node's chain/tip is not {height, hash}: %v", rec)
		}
		tip = Tip{Height: h, Hash: hash}
		return nil
	})
	if errors.Is(err, pool.ErrNoState) {
		return Tip{}, nil
	}
	return tip, err
}

// Network: the node's network (Config.Network).
func (s *Service) Network() string { return s.network }

package chain

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ipfs/go-cid"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/kernel"
	"github.com/shruggr/skein/gohost/pool"
)

// Tip: the header holder's record after a call.
type Tip struct {
	Root   cid.Cid // the holder's record (undefined: the holder holds nothing yet)
	Height int64
	Hash   string // the tip header's hash, display hex, as the holder wrote it
	// Moved: this call moved the holder's record (TakeHeaders only).
	Moved bool
}

// Proof: a merkle proof for a transaction the node holds, handed through as given.
type Proof struct {
	Txid string // display hex
	Path []byte // BRC-74 bytes
}

// TakeHeaders hands a run of 80-byte headers (parents first, as given) to the host's header
// holder; when that moved the holder's record, the node is told it (the event `chain`). Header
// batches are taken one at a time, so the node hears the holder's records in the order they were
// made. A run the holder refuses (not connected, a bad header) is the error, and the node is not
// told. The Committed is the node's (zero when it was not told).
func (s *Service) TakeHeaders(ctx context.Context, raws [][]byte) (Tip, pool.Committed, error) {
	s.hmu.Lock()
	defer s.hmu.Unlock()
	var before, after Tip
	err := s.p.Headers(ctx, s.network, func(w *pool.Writer) error {
		var err error
		if before, err = holderOp(w, "chain", nil); err != nil {
			return err
		}
		list := make([]any, len(raws))
		for i, r := range raws {
			list[i] = r
		}
		after, err = holderOp(w, "headers", map[string]any{"raws": list})
		return err
	})
	if err != nil {
		return Tip{}, pool.Committed{}, err
	}
	after.Moved = !before.Root.Defined() || !before.Root.Equals(after.Root)
	if !after.Moved {
		return after, pool.Committed{}, nil
	}
	c, err := s.tellNode(ctx, after)
	return after, c, err
}

// Start tells the node the holder's current record — the second half of TakeHeaders — so a stop
// between the holder's save and the node's commit is repaired when the host starts. The host's
// start calls it once, after Recover of the node and before serving. A holder that holds nothing:
// nothing is told (zero Committed).
func (s *Service) Start(ctx context.Context) (Tip, pool.Committed, error) {
	s.hmu.Lock()
	defer s.hmu.Unlock()
	var tip Tip
	err := s.p.Headers(ctx, s.network, func(w *pool.Writer) error {
		var err error
		tip, err = holderOp(w, "chain", nil)
		return err
	})
	if err != nil || !tip.Root.Defined() {
		return tip, pool.Committed{}, err
	}
	c, err := s.tellNode(ctx, tip)
	return tip, c, err
}

// tellNode: the event `chain` {kind: "chain", root, height} to the node (its row takes no service).
func (s *Service) tellNode(ctx context.Context, tip Tip) (pool.Committed, error) {
	return s.nodeEvent(ctx, "chain", map[string]any{"kind": "chain", "root": tip.Root, "height": tip.Height})
}

// OfferProof: the event `chain/proof` {kind: "proof", txid, path} to the node. The node's check
// answers as it does (425 ERR_EARLY_PROOF: no header at the path's height yet — offer it again
// after the header; 404 / 422 ERR_PROOF), returned as given in Committed.Reply; a proof it takes is
// committed (the transaction mined; its watchers' events reach the sink).
func (s *Service) OfferProof(ctx context.Context, pr Proof) (pool.Committed, error) {
	return s.nodeEvent(ctx, "chain/proof", map[string]any{"kind": "proof", "txid": pr.Txid, "path": pr.Path})
}

// nodeEvent: CHECK and COMMIT of an event arrival on one writer open of the node, on its queue. A
// CHECK that ends in anything but READY is returned as given.
func (s *Service) nodeEvent(ctx context.Context, name string, record map[string]any) (pool.Committed, error) {
	var out pool.Committed
	err := s.p.Job(ctx, s.node, func(w *pool.Writer) error {
		r, err := w.Check(map[string]any{"event": record, "name": name, "time": stamp(time.Now())})
		if err != nil {
			return err
		}
		if r.Error == "" {
			fs, err := dagcbor.Fields(r.OK)
			if err != nil {
				return fmt.Errorf("chain: the node's check of %s: %w", name, err)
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

// holderOp: a header holder frame ("chain" → null | {root, height, hash}; "headers" → {root,
// height, hash, added, replaced}) as a Tip.
func holderOp(w *pool.Writer, op string, v any) (Tip, error) {
	r, err := w.Op(op, v)
	if err != nil {
		return Tip{}, err
	}
	if r.Error != "" {
		if strings.HasSuffix(r.Error, ": Unconnected") {
			return Tip{}, fmt.Errorf("%w: the header holder's %s: %s", ErrUnconnected, op, r.Error)
		}
		return Tip{}, fmt.Errorf("chain: the header holder's %s: %s", op, r.Error)
	}
	return tipOf(r)
}

// ErrUnconnected: a run of headers whose first header's parent is not on the holder's best chain
// (the SDK chain module's error.Unconnected, the kernel's frame error `headers: Unconnected`). A
// header source answers it by offering a run that starts lower (the competing branch from below
// the fork). Any other refusal of a run (a bad header, a bad link inside the run) is not this.
var ErrUnconnected = errors.New("chain: the run does not connect to the holder's best chain")

// Tip: the header holder's record as it stands (Root undefined, Height 0: it holds nothing yet).
// Taken on the holder's queue, so it is never half a TakeHeaders.
func (s *Service) Tip(ctx context.Context) (Tip, error) {
	s.hmu.Lock()
	defer s.hmu.Unlock()
	var tip Tip
	err := s.p.Headers(ctx, s.network, func(w *pool.Writer) error {
		var err error
		tip, err = holderOp(w, "chain", nil)
		return err
	})
	return tip, err
}

// Network: the header holder's network (Config.Network).
func (s *Service) Network() string { return s.network }

func tipOf(r kernel.Reply) (Tip, error) {
	v, err := r.Value()
	if err != nil {
		return Tip{}, err
	}
	if v == nil {
		return Tip{}, nil
	}
	m, _ := v.(map[string]any)
	root, ok := m["root"].(cid.Cid)
	height, okh := m["height"].(int64)
	hash, _ := m["hash"].(string)
	if !ok || !okh {
		return Tip{}, errors.New("chain: the header holder answered no {root, height, hash}")
	}
	return Tip{Root: root, Height: height, Hash: hash}, nil
}

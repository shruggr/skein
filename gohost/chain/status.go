package chain

import (
	"errors"
	"fmt"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/ipfs/go-cid"
)

// The status of a held transaction and what changes it (skein-sdk chain/src/state.zig, 0.19.0-0.22.1,
// as the Zig chain app ran it): proven (a proof of it under our best chain's header at the height the
// proof claims), else rejected (its latest status fact says so), else unproven (pending, or seen:
// reorged). A rejection is an attestation; a proof overrides it. A double spend is proven: the
// winner's proof rejects every other held spender of the same output, unless that one, or one of its
// descendants, is proven.

// Status of a held transaction.
type Status int

const (
	Unproven Status = iota
	Proven
	Rejected
)

var (
	// ErrUnknown: the transaction is not held.
	ErrUnknown = errors.New("chain: the transaction is not held")
	// ErrProof: a merkle path that is malformed or does not cover its transaction.
	ErrProof = errors.New("chain: a bad merkle path")
)

func (s *Service) holds(t *txn, txid chainhash.Hash) (bool, error) {
	r, err := t.latest(TxName(txid))
	return r != nil, err
}

// txOf: a held transaction's bytes, parsed.
func (s *Service) txOf(t *txn, txid chainhash.Hash) (*transaction.Transaction, error) {
	b, ok, err := t.get(TxCID(txid))
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrUnknown, txid)
	}
	return transaction.NewTransactionFromBytes(b)
}

type provenAt struct {
	height uint32
	root   chainhash.Hash
}

// provenAt: where txid is proven on our best chain: of the roots it is proven under, the one our
// header at its claimed height has.
func (s *Service) provenAt(t *txn, txid chainhash.Hash) (*provenAt, error) {
	rows, err := t.latestUnder(ProvenPrefix(txid))
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		root, err := tailHash(r.Name)
		if err != nil {
			return nil, err
		}
		h, ok := r.uint("height")
		if !ok {
			return nil, fmt.Errorf("chain: a bad record %s", r.Name)
		}
		ours, ok, err := t.rootAt(s.net, uint32(h))
		if err != nil {
			return nil, err
		}
		if ok && ours.IsEqual(&root) {
			return &provenAt{height: uint32(h), root: root}, nil
		}
	}
	return nil, nil
}

func (s *Service) status(t *txn, txid chainhash.Hash) (Status, error) {
	if p, err := s.provenAt(t, txid); err != nil || p != nil {
		return Proven, err
	}
	last, err := t.latest(TxName(txid))
	if err != nil || last == nil {
		return Unproven, err
	}
	if last.text("status") == "rejected" {
		return Rejected, nil
	}
	return Unproven, nil
}

// heldLive: held and not rejected.
func (s *Service) heldLive(t *txn, txid chainhash.Hash) (bool, error) {
	if ok, err := s.holds(t, txid); err != nil || !ok {
		return false, err
	}
	st, err := s.status(t, txid)
	return st != Rejected, err
}

// say: a transaction's status fact, when it changes. A change restates its inputs' output facts and
// is reexamined in its held spenders (settle); pending and seen ask for its broadcast.
func (s *Service) say(t *txn, txid chainhash.Hash, fields map[string]any) error {
	ok, err := t.emit(TxName(txid), fields)
	if err != nil || !ok {
		return err
	}
	t.changed = append(t.changed, txid)
	switch fields["status"] {
	case "pending", "seen":
		t.wantBroadcast(txid, t.facts[TxName(txid)].latest.Version)
	}
	return s.restateOutputs(t, txid)
}

// restateOutputs: each output a held transaction spends, as it now stands: spent by its live
// spender (a proven one first, else one not rejected), else rolled back naming this one.
func (s *Service) restateOutputs(t *txn, txid chainhash.Hash) error {
	tx, err := s.txOf(t, txid)
	if err != nil {
		return err
	}
	for _, in := range tx.Inputs {
		sp, err := t.spenders(outpoint(*in.SourceTXID, in.SourceTxOutIndex))
		if err != nil {
			return err
		}
		var live *chainhash.Hash
		for _, o := range sp {
			if held, err := s.holds(t, o); err != nil {
				return err
			} else if !held {
				continue
			}
			st, err := s.status(t, o)
			if err != nil {
				return err
			}
			if st == Proven {
				live = ptr(o)
				break
			}
			if st == Unproven && live == nil {
				live = ptr(o)
			}
		}
		f := map[string]any{"state": "rolledBack", "spentBy": txid.String()}
		if live != nil {
			f = map[string]any{"state": "spent", "spentBy": live.String()}
		}
		if _, err := t.emit(OutputName(*in.SourceTXID, in.SourceTxOutIndex), f); err != nil {
			return err
		}
	}
	return nil
}

// mine: a held transaction proven on our best chain at height: mined, and every other held spender
// of one of its outputs' sources is a double spend.
func (s *Service) mine(t *txn, txid chainhash.Hash, height uint32) error {
	if err := s.say(t, txid, map[string]any{"status": "mined", "height": uint64(height)}); err != nil {
		return err
	}
	tx, err := s.txOf(t, txid)
	if err != nil {
		return err
	}
	for _, in := range tx.Inputs {
		sp, err := t.spenders(outpoint(*in.SourceTXID, in.SourceTxOutIndex))
		if err != nil {
			return err
		}
		for _, o := range sp {
			if o.IsEqual(&txid) {
				continue
			}
			if _, err := s.rejectBy(t, o, "double-spent", &txid); err != nil {
				return err
			}
		}
	}
	return nil
}

// rejectBy: reject a held unproven transaction (only it: its spenders follow in settle), unless a
// descendant is proven. → whether it was rejected.
func (s *Service) rejectBy(t *txn, txid chainhash.Hash, reason string, by *chainhash.Hash) (bool, error) {
	if ok, err := s.holds(t, txid); err != nil || !ok {
		return false, err
	}
	if st, err := s.status(t, txid); err != nil || st != Unproven {
		return false, err
	}
	if d, err := s.hasProvenDescendant(t, txid); err != nil || d {
		return false, err
	}
	f := map[string]any{"status": "rejected", "reason": reason}
	if by != nil {
		f["by"] = by.String()
	}
	return true, s.say(t, txid, f)
}

// heldSpendersOfTx: the held transactions spending any output of txid.
func (s *Service) heldSpendersOfTx(t *txn, txid chainhash.Hash) ([]chainhash.Hash, error) {
	sp, err := t.spenders(txid[:])
	if err != nil {
		return nil, err
	}
	var out []chainhash.Hash
	for _, o := range sp {
		if ok, err := s.holds(t, o); err != nil {
			return nil, err
		} else if ok {
			out = append(out, o)
		}
	}
	return out, nil
}

func (s *Service) hasProvenDescendant(t *txn, txid chainhash.Hash) (bool, error) {
	seen := map[chainhash.Hash]bool{txid: true}
	for q := []chainhash.Hash{txid}; len(q) > 0; q = q[1:] {
		sp, err := s.heldSpendersOfTx(t, q[0])
		if err != nil {
			return false, err
		}
		for _, o := range sp {
			if seen[o] {
				continue
			}
			seen[o] = true
			if p, err := s.provenAt(t, o); err != nil || p != nil {
				return p != nil, err
			}
			q = append(q, o)
		}
	}
	return false, nil
}

// rejectedRoot: the rejected parent an `input-rejected` of txid would name (the root of a parent's
// own `input-rejected`), or nil.
func (s *Service) rejectedRoot(t *txn, txid chainhash.Hash) (*chainhash.Hash, error) {
	tx, err := s.txOf(t, txid)
	if err != nil {
		return nil, err
	}
	for _, in := range tx.Inputs {
		p := *in.SourceTXID
		if ok, err := s.holds(t, p); err != nil {
			return nil, err
		} else if !ok {
			continue
		}
		if st, err := s.status(t, p); err != nil {
			return nil, err
		} else if st != Rejected {
			continue
		}
		last, err := t.latest(TxName(p))
		if err != nil {
			return nil, err
		}
		if last.text("reason") == "input-rejected" {
			if by, ok := last.hash("by"); ok {
				return &by, nil
			}
		}
		return &p, nil
	}
	return nil, nil
}

// conflictOf: the proven held transaction that spends an output txid spends, or nil.
func (s *Service) conflictOf(t *txn, txid chainhash.Hash) (*chainhash.Hash, error) {
	tx, err := s.txOf(t, txid)
	if err != nil {
		return nil, err
	}
	for _, in := range tx.Inputs {
		sp, err := t.spenders(outpoint(*in.SourceTXID, in.SourceTxOutIndex))
		if err != nil {
			return nil, err
		}
		for _, o := range sp {
			if o.IsEqual(&txid) {
				continue
			}
			if st, err := s.status(t, o); err != nil {
				return nil, err
			} else if st == Proven {
				return &o, nil
			}
		}
	}
	return nil, nil
}

// reexamine: a held transaction re-derived from its parents' facts: a parent rejected →
// `input-rejected` by the root (unless a descendant is proven); no parent rejected and its rejection
// was `input-rejected`, or a descendant is proven → looked at again (revive).
func (s *Service) reexamine(t *txn, txid chainhash.Hash) error {
	if ok, err := s.holds(t, txid); err != nil || !ok {
		return err
	}
	st, err := s.status(t, txid)
	if err != nil || st == Proven {
		return err
	}
	rej := st == Rejected
	if rej {
		if d, err := s.hasProvenDescendant(t, txid); err != nil {
			return err
		} else if d {
			return s.revive(t, txid)
		}
	}
	root, err := s.rejectedRoot(t, txid)
	if err != nil {
		return err
	}
	if root != nil {
		if rej {
			return nil
		}
		_, err := s.rejectBy(t, txid, "input-rejected", root)
		return err
	}
	if !rej {
		return nil
	}
	last, err := t.latest(TxName(txid))
	if err != nil {
		return err
	}
	if last.text("reason") != "input-rejected" {
		return nil
	}
	return s.revive(t, txid)
}

// revive: a rejection that no longer holds lifted: a proven spend of the same output rejects it
// `double-spent` (unless a descendant is proven), else pending, its broadcast asked for again.
func (s *Service) revive(t *txn, txid chainhash.Hash) error {
	w, err := s.conflictOf(t, txid)
	if err != nil {
		return err
	}
	if w != nil {
		d, err := s.hasProvenDescendant(t, txid)
		if err != nil {
			return err
		}
		if !d {
			return s.say(t, txid, map[string]any{"status": "rejected", "reason": "double-spent", "by": w.String()})
		}
	}
	return s.say(t, txid, map[string]any{"status": "pending"})
}

// settle: every held spender of a transaction whose status changed, reexamined, until nothing more
// changes (the old chain app did this by subscription to its parents' facts).
func (s *Service) settle(t *txn) error {
	for i := 0; i < len(t.changed); i++ {
		sp, err := s.heldSpendersOfTx(t, t.changed[i])
		if err != nil {
			return err
		}
		for _, o := range sp {
			if err := s.reexamine(t, o); err != nil {
				return err
			}
		}
		if i > 1<<20 {
			return errors.New("chain: the cascade does not settle")
		}
	}
	return nil
}

// putProof: a merkle path proving txid: every transaction it covers (a level-0 hash whose root,
// computed through the path, is the path's root) recorded under that root, held or not —
// `proof/<root>/<leaf>` {offset, depth, path} and `proven/<leaf>/<root>` {height} — the path kept as
// a block. When our best chain's header at the path's height has that root, every held leaf is mined.
func (s *Service) putProof(t *txn, txid chainhash.Hash, mp *transaction.MerklePath) error {
	if mp == nil || len(mp.Path) == 0 {
		return ErrProof
	}
	root, err := mp.ComputeRoot(&txid)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrProof, err)
	}
	type leaf struct {
		txid   chainhash.Hash
		offset uint64
	}
	var leaves []leaf
	has := false
	for _, e := range mp.Path[0] {
		if e.Hash == nil || (e.Duplicate != nil && *e.Duplicate) {
			continue
		}
		r, err := mp.ComputeRoot(e.Hash)
		if err != nil || !r.IsEqual(root) {
			continue
		}
		leaves = append(leaves, leaf{txid: *e.Hash, offset: e.Offset})
		has = has || e.Hash.IsEqual(&txid)
	}
	if !has {
		return fmt.Errorf("%w: it does not cover %s", ErrProof, txid)
	}
	pb := mp.Bytes()
	pc := sumCID(rawPrefix, pb)
	t.putBlock(pc, pb)
	for _, l := range leaves {
		if _, err := t.emit(ProofName(*root, l.txid), map[string]any{"offset": l.offset, "depth": uint64(len(mp.Path)), "path": pc}); err != nil {
			return err
		}
		if _, err := t.emit(ProvenName(l.txid, *root), map[string]any{"height": uint64(mp.BlockHeight)}); err != nil {
			return err
		}
	}
	ours, ok, err := t.rootAt(s.net, mp.BlockHeight)
	if err != nil || !ok || !ours.IsEqual(root) {
		return err
	}
	for _, l := range leaves {
		if held, err := s.holds(t, l.txid); err != nil {
			return err
		} else if held {
			if err := s.mine(t, l.txid, mp.BlockHeight); err != nil {
				return err
			}
		}
	}
	return nil
}

// pathOf: the merkle path a held proven transaction is proven by on our best chain (the BUMP kept
// with its proof), or nil.
func (s *Service) pathOf(t *txn, txid chainhash.Hash) (*transaction.MerklePath, error) {
	p, err := s.provenAt(t, txid)
	if err != nil || p == nil {
		return nil, err
	}
	r, err := t.latest(ProofName(p.root, txid))
	if err != nil || r == nil {
		return nil, err
	}
	pc, ok := r.Fields["path"].(cid.Cid)
	if !ok {
		return nil, fmt.Errorf("chain: a bad record %s", r.Name)
	}
	b, ok, err := t.get(pc)
	if err != nil || !ok {
		return nil, fmt.Errorf("chain: the path of %s is not held: %v", txid, err)
	}
	return transaction.NewMerklePathFromBinary(b)
}

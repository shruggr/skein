package chain

import (
	"bytes"
	"context"
	"fmt"
	"sort"
	"sync"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/spv"
	"github.com/bsv-blockchain/go-sdk/transaction"

	"github.com/shruggr/skein/gohost/store"
)

// Refusal: why the chain refuses a transaction (the old chain app's codes, skein-chain
// src/checks.zig): 400 ERR_BEEF (invalid by its own content), 409 ERR_HELD (it relies on a
// transaction not held here, or rejected), 409 ERR_SPENT (an output it spends is spent by another
// live transaction), 409 ERR_CONFLICT (two of its transactions spend one output).
type Refusal struct {
	Status int
	Code   string
	Reason string
}

func (r *Refusal) Error() string { return fmt.Sprintf("chain: %d %s: %s", r.Status, r.Code, r.Reason) }

// Is: a refusal is the store's ErrRefused (Join: the kernel's commit answers -3).
func (r *Refusal) Is(err error) bool { return err == store.ErrRefused }

func refuse(status int, code, f string, a ...any) *Refusal {
	return &Refusal{Status: status, Code: code, Reason: fmt.Sprintf(f, a...)}
}

// checked: what a BEEF comes to against the chain as one txn reads it.
type checked struct {
	subject chainhash.Hash
	fresh   []*transaction.Transaction // the transactions it carries that are not held, parents first
	ids     []chainhash.Hash           // their txids
	beef    *transaction.Beef
	carried map[chainhash.Hash]*transaction.Transaction
	proven  map[chainhash.Hash]bool // carried ones its BUMPs prove on our best chain
}

// beefProves: the BEEF carries a BUMP of id whose root is our best chain's at its height.
func (s *Service) beefProves(t *txn, b *transaction.Beef, id chainhash.Hash) (bool, error) {
	mp := b.FindBumpByHash(&id)
	if mp == nil {
		return false, nil
	}
	root, err := mp.ComputeRoot(&id)
	if err != nil {
		return false, nil
	}
	ours, ok, err := t.rootAt(mp.BlockHeight)
	return ok && ours.IsEqual(root), err
}

// check reads a BEEF against the chain: parsed (go-sdk), every transaction it relies on that it does
// not carry held here and not rejected, and (verify) every transaction it carries verified with
// go-sdk's spv.Verify against our headers, the held ones it names taken from the chain; then no
// output a fresh transaction spends is spent by another live transaction, and no two of its fresh
// transactions spend one output.
func (s *Service) check(ctx context.Context, t *txn, beef []byte, verify bool) (*checked, *Refusal, error) {
	b, subjectTx, subject, err := transaction.ParseBeef(beef)
	if err != nil {
		return nil, refuse(400, "ERR_BEEF", "%v", err), nil
	}
	if subjectTx == nil || subject == nil {
		return nil, refuse(400, "ERR_BEEF", "the BEEF carries no transaction"), nil
	}
	carried := map[chainhash.Hash]*transaction.Transaction{}
	c := &checked{subject: *subject, beef: b, carried: carried}
	// The transactions it carries, and which of them are fresh (not held).
	for id, bt := range b.Transactions {
		if bt.Transaction != nil {
			carried[id] = bt.Transaction
		}
	}
	fresh := map[chainhash.Hash]bool{}
	for id := range carried {
		held, err := s.holds(t, id)
		if err != nil {
			return nil, nil, err
		}
		if !held {
			fresh[id] = true
		}
	}
	// Parents first (a writer's order is sorted, not refused).
	ids := make([]chainhash.Hash, 0, len(fresh))
	for id := range fresh {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return bytes.Compare(ids[i][:], ids[j][:]) < 0 })
	done := map[chainhash.Hash]bool{}
	var visit func(id chainhash.Hash)
	visit = func(id chainhash.Hash) {
		if done[id] {
			return
		}
		done[id] = true
		for _, in := range carried[id].Inputs {
			if fresh[*in.SourceTXID] {
				visit(*in.SourceTXID)
			}
		}
		c.ids = append(c.ids, id)
		c.fresh = append(c.fresh, carried[id])
	}
	for _, id := range ids {
		visit(id)
	}
	// Which carried transactions the BEEF proves on our best chain: never refused (a proof stands on
	// its own; the chain then rejects what such one double-spends).
	c.proven = map[chainhash.Hash]bool{}
	for id := range carried {
		ok, err := s.beefProves(t, b, id)
		if err != nil {
			return nil, nil, err
		}
		c.proven[id] = ok
	}
	// What a fresh unproven transaction relies on: a source the BEEF proves, or brings in fresh, or
	// one held here and not rejected.
	for i, tx := range c.fresh {
		if c.proven[c.ids[i]] {
			continue
		}
		for _, in := range tx.Inputs {
			p := *in.SourceTXID
			if c.proven[p] || fresh[p] {
				continue
			}
			live, err := s.heldLive(t, p)
			if err != nil {
				return nil, nil, err
			}
			if !live {
				return nil, refuse(409, "ERR_HELD", "NotHeld: %s, the source of an input of %s, is not held here or is rejected", p, c.ids[i]), nil
			}
		}
	}
	if verify {
		if r, err := s.verify(ctx, t, b, c); r != nil || err != nil {
			return nil, r, err
		}
	}
	// Spends: no output a fresh unproven transaction spends is spent by another live transaction, nor
	// by another fresh unproven one of this BEEF.
	claimed := map[string]chainhash.Hash{}
	for i, tx := range c.fresh {
		id := c.ids[i]
		if c.proven[id] {
			continue
		}
		for _, in := range tx.Inputs {
			op := outpoint(*in.SourceTXID, in.SourceTxOutIndex)
			if o, ok := claimed[string(op)]; ok {
				return nil, refuse(409, "ERR_CONFLICT", "Conflict: %s and %s both spend %s.%d", o, id, in.SourceTXID, in.SourceTxOutIndex), nil
			}
			claimed[string(op)] = id
			by, err := s.liveSpender(t, *in.SourceTXID, in.SourceTxOutIndex)
			if err != nil {
				return nil, nil, err
			}
			if by != nil && !by.IsEqual(&id) {
				return nil, refuse(409, "ERR_SPENT", "InputSpent: input %s.%d is already spent by %s", in.SourceTXID, in.SourceTxOutIndex, by), nil
			}
		}
	}
	return c, nil, nil
}

// liveSpender: the transaction the latest output fact names while it is spent by a transaction not
// rejected; nil when unspent or rolled back.
func (s *Service) liveSpender(t *txn, txid chainhash.Hash, vout uint32) (*chainhash.Hash, error) {
	r, err := t.latest(OutputName(txid, vout))
	if err != nil || r == nil || r.text("state") != "spent" {
		return nil, err
	}
	by, ok := r.hash("spentBy")
	if !ok {
		return nil, fmt.Errorf("chain: a bad record %s", r.Name)
	}
	st, err := s.status(t, by)
	if err != nil || st == Rejected {
		return nil, err
	}
	return &by, nil
}

// verify: every transaction the BEEF carries, verified by go-sdk's spv.Verify (scripts, finality,
// maturity, amounts, each merkle path against our best chain's header at its height), its sources
// from the BEEF, else held here (not rejected) with the path that proves them on our chain, else
// over their own held sources in turn.
func (s *Service) verify(ctx context.Context, t *txn, b *transaction.Beef, c *checked) (*Refusal, error) {
	loaded := map[chainhash.Hash]*transaction.Transaction{}
	var hydrate func(tx *transaction.Transaction, seen map[*transaction.Transaction]bool) (*Refusal, error)
	hydrate = func(tx *transaction.Transaction, seen map[*transaction.Transaction]bool) (*Refusal, error) {
		if seen[tx] || tx.MerklePath != nil {
			return nil, nil
		}
		seen[tx] = true
		for _, in := range tx.Inputs {
			if in.SourceTransaction == nil {
				p := *in.SourceTXID
				src := loaded[p]
				if src == nil {
					live, err := s.heldLive(t, p)
					if err != nil {
						return nil, err
					}
					if !live {
						return refuse(409, "ERR_HELD", "NotHeld: %s, the source of an input of %s, is not held here or is rejected", p, tx.TxID()), nil
					}
					if src, err = s.txOf(t, p); err != nil {
						return nil, err
					}
					if src.MerklePath, err = s.pathOf(t, p); err != nil {
						return nil, err
					}
					loaded[p] = src
				}
				in.SourceTransaction = src
			}
			if r, err := hydrate(in.SourceTransaction, seen); r != nil || err != nil {
				return r, err
			}
		}
		return nil, nil
	}
	ct := spv.WithActivationHeights(tracker{t: t}, s.net.heights())
	for i, id := range c.ids {
		if s.seen.has(id) {
			continue // its script work passed already; its state is checked by check, as every time
		}
		tx := b.FindAtomicTransactionByHash(&id)
		if tx == nil {
			tx = c.fresh[i]
		}
		if r, err := hydrate(tx, map[*transaction.Transaction]bool{}); r != nil || err != nil {
			return r, err
		}
		s.verifies.Add(1)
		ok, err := spv.Verify(ctx, tx, ct, nil)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err != nil || !ok {
			return refuse(400, "ERR_BEEF", "%s does not verify: %v", id, err), nil
		}
		s.seen.add(id)
	}
	return nil, nil
}

// SeenMax: how many txids the cache of validated transactions holds (the oldest dropped first).
const SeenMax = 1 << 16

// HandedMax: how many hand-offs to the broadcaster are remembered (the oldest dropped first).
const HandedMax = 1 << 16

// recent: a bounded set in memory, the oldest dropped first once it holds max keys. Two use it:
// the txids validated lately (seen: SeenMax) and the hand-offs made lately (handed: HandedMax).
//
// seen (design-agreed-2026-12-05 section 2b: "the chain could keep a cache of txids it has recently
// validated"; a check runs again as an ordinary thing) is keyed by the txid alone: a txid fixes the
// transaction's inputs, unlocking scripts and outputs, and the outputs it spends are fixed by their
// own txids, so its scripts verify the same every time. Only that work (spv.Verify) is skipped on a
// hit: every state check (held and not rejected, unspent or this one's, each BUMP's root on our best
// chain) runs every time.
type recent[K comparable] struct {
	mu   sync.Mutex
	max  int
	set  map[K]struct{}
	ring []K
	next int
}

func (c *recent[K]) has(k K) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, ok := c.set[k]
	return ok
}

// add: k into the set → whether it was not there.
func (c *recent[K]) add(k K) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.set == nil {
		c.set = map[K]struct{}{}
	}
	if _, ok := c.set[k]; ok {
		return false
	}
	if len(c.ring) < c.max {
		c.ring = append(c.ring, k)
	} else {
		delete(c.set, c.ring[c.next])
		c.ring[c.next] = k
		c.next = (c.next + 1) % c.max
	}
	c.set[k] = struct{}{}
	return true
}

// Validate: the CHECK (design-agreed-2026-12-05 section 2.1): the BEEF verified against the chain as
// it stands. → its subject's txid, or the chain's refusal. Nothing is written.
func (s *Service) Validate(ctx context.Context, beef []byte) (chainhash.Hash, *Refusal, error) {
	t, err := newTxn(s.st, s.mem)
	if err != nil {
		return chainhash.Hash{}, nil, err
	}
	defer t.close()
	c, r, err := s.check(ctx, t, beef, true)
	if r != nil || err != nil {
		return chainhash.Hash{}, r, err
	}
	return c.subject, nil, nil
}

// Prepared: what a BEEF commits to the chain: the part for the instance's batch, and what follows a
// successful save (the names to fire, the transactions to broadcast).
type Prepared struct {
	Part      store.ChainPart
	Subject   chainhash.Hash
	Fired     []string
	Broadcast []Handoff
}

// Part: the chain part for a BEEF at the instance's COMMIT (design section 2.2), made from the chain
// as it stands now (plan-chain-slice-answers.md I2): every transaction it carries that is not held
// yet, parents first: its bytes; for each input, the output spent by it (unclaimed, or already
// claimed by this same transaction) and the parent relied on (still held and not rejected); its
// proof; its status (mined when its proof is our chain's, else pending). The header fact at every
// height it compared a root with — a proof found ours or not ours — is relied on (rootAt), at the
// version memory held: the save lands only while each is still the one read, so no save marks a
// transaction from a header the chain has since replaced, taken or dropped; nothing is conditional on
// the tip. The chain's STATE only: no script or proof work is done again (the BEEF was validated by
// the CHECK whose pass the instance's READY carries; plan-chain-slice-answers.md, the owner
// 2026-12-06). Nothing is written: the caller adds Part to the batch, commits, and calls Saved.
func (s *Service) Part(ctx context.Context, beef []byte) (*Prepared, *Refusal, error) {
	t, err := newTxn(s.st, s.mem)
	if err != nil {
		return nil, nil, err
	}
	defer t.close()
	t.relyHeaders = true // every decision made from a header relies on it (proven and not proven)
	c, r, err := s.check(ctx, t, beef, false)
	if r != nil || err != nil {
		return nil, r, err
	}
	for i, tx := range c.fresh {
		id := c.ids[i]
		t.putBlock(TxCID(id), tx.Bytes())
		for _, in := range tx.Inputs {
			t.putSpend(*in.SourceTXID, in.SourceTxOutIndex, id)
			if _, err := t.emit(OutputName(*in.SourceTXID, in.SourceTxOutIndex), map[string]any{"state": "spent", "spentBy": id.String()}); err != nil {
				return nil, nil, err
			}
			// A held parent relied on: still held and not rejected at the save.
			if src := *in.SourceTXID; !c.proven[id] && !c.proven[src] && !contains(c.ids, src) {
				if _, err := t.rely(TxName(src)); err != nil {
					return nil, nil, err
				}
			}
		}
	}
	// Each proof it carries of a transaction we hold no proof of yet (a fresh one, or a held one: a
	// proof overrides a rejection).
	for _, id := range sortedIDs(c.proven) {
		if p, err := s.provenAt(t, id); err != nil {
			return nil, nil, err
		} else if p != nil {
			continue
		}
		mp := c.beef.FindBumpByHash(&id)
		if err := s.putProof(t, id, mp); err != nil {
			return nil, refuse(400, "ERR_BEEF", "the path of %s: %v", id, err), nil
		}
	}
	for i := range c.fresh {
		id := c.ids[i]
		p, err := s.provenAt(t, id)
		if err != nil {
			return nil, nil, err
		}
		if p != nil {
			err = s.mine(t, id, p.height)
		} else {
			err = s.say(t, id, map[string]any{"status": "pending"})
		}
		if err != nil {
			return nil, nil, err
		}
	}
	if err := s.settle(t); err != nil {
		return nil, nil, err
	}
	return &Prepared{Part: t.part, Subject: c.subject, Fired: t.written, Broadcast: t.broadcast}, nil, nil
}

// Saved: what follows the successful save of a part: its names fired, its transactions handed to
// the broadcaster (design section 2.3: what was never saved is never broadcast).
func (s *Service) Saved(p *Prepared) {
	s.after(p.Fired, p.Broadcast)
}

// sortedIDs: the ids marked true, in byte order.
func sortedIDs(m map[chainhash.Hash]bool) []chainhash.Hash {
	var out []chainhash.Hash
	for id, ok := range m {
		if ok {
			out = append(out, id)
		}
	}
	sort.Slice(out, func(i, j int) bool { return bytes.Compare(out[i][:], out[j][:]) < 0 })
	return out
}

func contains(hs []chainhash.Hash, h chainhash.Hash) bool {
	for _, x := range hs {
		if x == h {
			return true
		}
	}
	return false
}

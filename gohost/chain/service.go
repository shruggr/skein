package chain

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"

	"github.com/bsv-blockchain/go-sdk/block"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"

	"github.com/shruggr/skein/gohost/store"
)

// Config of a Service.
type Config struct {
	// Store: the install's store; the service writes its chain area.
	Store store.Engine
	// Network: main, test or regtest — the network a NEW chain is made for (New writes its block 0).
	// "": the store must hold a chain already. A chain holds its own block 0, and that block says its
	// network: a Network given that is not it is refused (ErrNetwork).
	Network Network
	// Broadcast: the hand-off of a transaction to the broadcaster, called after the save that made
	// it pending (or seen: reorged; or pending again: revived), in order; never for what was not
	// saved. nil: none.
	Broadcast func(txid chainhash.Hash)
	// Fired: the names of the facts a save wrote, called after its sync (the one follower's input,
	// step G4). nil: none.
	Fired func(names []string)
	Log   *slog.Logger
}

// Service: the chain service.
type Service struct {
	st   store.Engine
	net  Network // the network the stored block 0 names
	rule rule    // its header rule
	c    Config
	log  *slog.Logger

	mu     sync.Mutex             // the service's own writes (headers, proofs, rejections), one at a time
	mem    *memory                // the verified chain (memory.go)
	owed   owed                   // the follow-on of header writes that landed, not yet written (mu)
	seen   recent[chainhash.Hash] // the txids validated lately (validate.go)
	handed recent[Handoff]        // the hand-offs made lately (after)

	verifies atomic.Int64 // spv.Verify calls (tests)
}

// ErrNetwork: no chain in the store and no network named to make one, a network that is not main,
// test or regtest, or a network named that is not the one the stored block 0 says.
var ErrNetwork = errors.New("chain: the network")

// New: a chain service over the store. The chain's network is the one its stored block 0 names. A
// store holding no block 0 is a new chain: block 0 of Config.Network is written as the chain's first
// header — its block, the header fact at height 0 (HeaderName(0)) as every header's, and the tip at
// it — in one of the service's own writes.
func New(c Config) (*Service, error) {
	if c.Store == nil {
		return nil, errors.New("chain: Config.Store is required")
	}
	if c.Network != "" {
		if _, err := c.Network.genesis(); err != nil {
			return nil, fmt.Errorf("%w: %q is not main, test or regtest", ErrNetwork, c.Network)
		}
	}
	log := c.Log
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	s := &Service{st: c.Store, c: c, log: log}
	s.seen.max, s.handed.max = SeenMax, HandedMax
	m, err := load(s.st)
	if err != nil {
		return nil, fmt.Errorf("chain: loading the chain: %w", err)
	}
	if m != nil {
		s.mem = m
	} else {
		if c.Network == "" {
			return nil, fmt.Errorf("%w: the store holds no chain and no network is named to make one (main, test or regtest)", ErrNetwork)
		}
		g, _ := c.Network.genesis()
		s.mem = &memory{}
		s.mu.Lock()
		err := s.headerWrite(func(t *txn) (taken, uint32, error) { return taken{0, []*block.Header{g}}, 0, putBlock0(t, g) })
		s.mu.Unlock()
		if err != nil {
			return nil, fmt.Errorf("chain: writing block 0: %w", err)
		}
	}
	b0, _, _ := s.mem.at(0)
	n, ok := networkOf(b0.hash)
	if !ok {
		return nil, fmt.Errorf("%w: the stored block 0 %s is no network's genesis (main, test or regtest)", ErrNetwork, b0.hash)
	}
	if c.Network != "" && c.Network != n {
		return nil, fmt.Errorf("%w: the chain is %s (its block 0); %s was named (a chain is one network for good)", ErrNetwork, n, c.Network)
	}
	s.net, s.rule = n, rules[n]
	// The start's pass: a stop between a header write and its follow-on left it owed; every held
	// transaction's status is brought in line with our best chain.
	if err := s.write(s.align); err != nil {
		return nil, fmt.Errorf("chain: bringing the transactions in line with the chain: %w", err)
	}
	return s, nil
}

// putBlock0: a new chain's block 0, stated as every header is (addHeaders), and the tip at it.
func putBlock0(t *txn, g *block.Header) error {
	hash := g.Hash()
	t.putBlock(HeaderCID(hash), g.Bytes())
	if _, err := t.emit(HeaderName(0), headerFields(0, hash, g.MerkleRoot)); err != nil {
		return err
	}
	_, err := t.emit(TipName, tipFields(Tip{Height: 0, Hash: hash}))
	return err
}

// Network: the chain's network, the one its stored block 0 names.
func (s *Service) Network() Network { return s.net }

// after: a save's names fired, its transactions handed to the broadcaster.
//
// A hand-off is made once per (txid, version of its status fact): two instances committing the same
// BEEF at once both write the same version (the idempotent restatement, txn.emit) and both saves
// report it; the broadcaster is handed it once. A later version asking again (seen: reorged; pending
// again: revived) is a new hand-off.
func (s *Service) after(fired []string, bc []Handoff) {
	if s.c.Fired != nil && len(fired) > 0 {
		s.c.Fired(fired)
	}
	if s.c.Broadcast != nil {
		for _, h := range bc {
			if s.handed.add(h) {
				s.c.Broadcast(h.Txid)
			}
		}
	}
}

// retries: how often one of the service's own writes is made again from a fresh read when a commit
// changed a key it read (the commits of instances race it; its own writes are one at a time).
const retries = 16

// write: one of the service's own writes of transaction facts (a proof, a rejection, a follow-on): f
// over a fresh read, the cascade settled, the part written alone (Engine.ChainCommit) under its
// conditions, then fired and handed on; made again from a fresh read when an instance's save changed a
// fact it writes.
func (s *Service) write(f func(t *txn) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.writeLocked(f)
}

func (s *Service) writeLocked(f func(t *txn) error) error {
	if err := s.fresh(); err != nil {
		return err
	}
	for i := 0; ; i++ {
		t, err := newTxn(s.st, s.mem)
		if err != nil {
			return err
		}
		err = f(t)
		if err == nil {
			err = s.settle(t)
		}
		if err == nil {
			err = s.st.ChainCommit(t.part)
		}
		t.close()
		if err == nil {
			s.after(t.written, t.broadcast)
			return nil
		}
		if !errors.Is(err, store.ErrRefused) || i == retries {
			return err
		}
	}
}

// read: f over one fresh read.
func (s *Service) read(f func(t *txn) error) error {
	t, err := newTxn(s.st, s.mem)
	if err != nil {
		return err
	}
	defer t.close()
	return f(t)
}

// headerWrite: a header write, made from memory alone (no read of the store): header facts and the tip
// only, written once under their conditions (seeded from memory), then applied to memory and fired.
// Only the service writes those facts, so no instance's save refuses it: a refusal means memory and the
// store are apart, and any error leaves the outcome unknown; either way memory is stale and reloaded
// from the store before the service's next write (fresh). With mu held.
func (s *Service) headerWrite(f func(t *txn) (taken, uint32, error)) error {
	t := memTxn(s.mem)
	w, tip, err := f(t)
	if err != nil || len(t.part.Puts) == 0 {
		return err
	}
	if err := s.st.ChainCommit(t.part); err != nil {
		s.mem.stale = true
		return err
	}
	s.mem.apply(t, w, tip)
	s.after(t.written, nil)
	return nil
}

// fresh: memory reloaded from the store if a header write left it stale. With mu held.
func (s *Service) fresh() error {
	if !s.mem.stale {
		return nil
	}
	if err := s.mem.reload(s.st); err != nil {
		return fmt.Errorf("chain: reloading the chain after a header write that failed: %w", err)
	}
	return nil
}

// settleOwed: the owed follow-on written (with mu held); kept owed if it fails.
func (s *Service) settleOwed() error {
	if s.owed.empty() {
		return nil
	}
	o := s.owed
	if err := s.writeLocked(func(t *txn) error { return s.followOn(t, o) }); err != nil {
		return fmt.Errorf("chain: the follow-on of headers taken is owed: %w", err)
	}
	s.owed = owed{}
	return nil
}

// TakeHeaders: a run of raw headers from the header source, parents first, the first at height from
// (0: following our tip, or block 0 itself, known). ErrUnconnected: it does not attach to our best
// chain (the follower steps back); ErrHeader: a bad header. A run no heavier than what it would
// replace is ignored. First the follow-on still owed, then the header write, then its follow-on (a
// failed follow-on stays owed: run before the next header write, and at the next start by New).
func (s *Service) TakeHeaders(_ context.Context, from uint32, raws [][]byte) (HeadersResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var res HeadersResult
	if err := s.fresh(); err != nil {
		return res, err
	}
	if err := s.settleOwed(); err != nil {
		return res, err
	}
	var fo owed
	err := s.headerWrite(func(t *txn) (w taken, tip uint32, err error) {
		res, fo, w, err = s.addHeaders(t, from, raws)
		return w, res.Tip, err
	})
	if err != nil {
		if s.mem.stale {
			s.owed.add(fo) // the write's outcome is unknown: its follow-on is owed (it changes nothing if not)
		}
		return res, err
	}
	s.owed.add(fo)
	return res, s.settleOwed()
}

// Tip: our best chain's tip (block 0 on a chain that has taken no header after it), from memory.
func (s *Service) Tip() Tip {
	tp, _ := s.mem.tipNow()
	return tp
}

// OfferProof: a merkle path (BRC-74) for a transaction we hold (from the broadcaster, or other
// propagation): recorded by its root; it makes the transaction mined when the root is our header's,
// and that settles what it double-spends. ErrUnknown: not held; ErrProof: a bad path.
func (s *Service) OfferProof(_ context.Context, txid chainhash.Hash, path []byte) error {
	mp, err := transaction.NewMerklePathFromBinary(path)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrProof, err)
	}
	return s.write(func(t *txn) error {
		if ok, err := s.holds(t, txid); err != nil {
			return err
		} else if !ok {
			return fmt.Errorf("%w: %s", ErrUnknown, txid)
		}
		return s.putProof(t, txid, mp)
	})
}

// Reject: the broadcaster's word that a transaction we hold was rejected (an attestation: the one
// thing the chain takes on someone's word; plan-chain-slice-answers.md I7: an in-process call). Only
// the transaction itself is rejected — its spenders follow (`input-rejected`) — and never a proven
// one or one with a proven descendant. → whether it was rejected. ErrUnknown: not held.
func (s *Service) Reject(_ context.Context, txid chainhash.Hash, reason string) (bool, error) {
	var did bool
	err := s.write(func(t *txn) error {
		if ok, err := s.holds(t, txid); err != nil {
			return err
		} else if !ok {
			return fmt.Errorf("%w: %s", ErrUnknown, txid)
		}
		var err error
		did, err = s.rejectBy(t, txid, reason, nil)
		return err
	})
	return did, err
}

// Refill: on start, every held transaction whose latest status is pending or seen handed to the
// broadcaster again (a save whose hand-off a crash cut short; plan B4.7). → how many.
func (s *Service) Refill(context.Context) (int, error) {
	var out []Handoff
	err := s.read(func(t *txn) error {
		rows, err := t.latestUnder(TxPrefix)
		if err != nil {
			return err
		}
		for _, r := range rows {
			switch r.text("status") {
			case "pending", "seen":
				txid, err := tailHash(r.Name)
				if err != nil {
					return err
				}
				out = append(out, Handoff{txid, r.Version})
			}
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	s.after(nil, out)
	return len(out), nil
}

// Status: a held transaction's latest status fact (nil: not held).
func (s *Service) Status(_ context.Context, txid chainhash.Hash) (*Record, error) {
	return s.Latest(TxName(txid))
}

// Latest: the latest version of a chain fact (nil: none).
func (s *Service) Latest(name string) (*Record, error) {
	var r *Record
	err := s.read(func(t *txn) (err error) {
		r, err = t.latest(name)
		return err
	})
	return r, err
}

// Versions: every version of a chain fact, oldest first.
func (s *Service) Versions(name string) ([]*Record, error) {
	var out []*Record
	err := s.read(func(t *txn) error {
		p := factPrefix(name, true)
		rows, err := t.v.Keys(p, succ(p), 0, false)
		if err != nil {
			return err
		}
		for _, row := range rows {
			_, ver, err := parseFactKey(row.Key)
			if err != nil {
				return err
			}
			r, err := t.readRecord(name, ver, row.Value)
			if err != nil {
				return err
			}
			out = append(out, r)
		}
		return nil
	})
	return out, err
}

// Tx: a held transaction, with the source transaction of every input that is held here (the
// broadcaster's Extended Format needs each spent output). ErrUnknown: not held.
func (s *Service) Tx(_ context.Context, txid chainhash.Hash) (*transaction.Transaction, error) {
	var tx *transaction.Transaction
	err := s.read(func(t *txn) error {
		var err error
		if tx, err = s.txOf(t, txid); err != nil {
			return err
		}
		for _, in := range tx.Inputs {
			if ok, err := s.holds(t, *in.SourceTXID); err != nil {
				return err
			} else if ok {
				if in.SourceTransaction, err = s.txOf(t, *in.SourceTXID); err != nil {
					return err
				}
			}
		}
		return nil
	})
	return tx, err
}

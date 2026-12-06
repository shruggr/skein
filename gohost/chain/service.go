package chain

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"

	"github.com/shruggr/skein/gohost/store"
)

// Config of a Service.
type Config struct {
	// Store: the install's store; the service writes its chain area.
	Store store.Engine
	// Network: main, test or regtest.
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
	st  store.Engine
	net Network
	c   Config
	log *slog.Logger

	mu     sync.Mutex             // the service's own writes (headers, proofs, rejections), one at a time
	seen   recent[chainhash.Hash] // the txids validated lately (validate.go)
	handed recent[Handoff]        // the hand-offs made lately (after)

	verifies atomic.Int64 // spv.Verify calls (tests)
}

// New: a chain service over the store.
func New(c Config) (*Service, error) {
	if c.Store == nil {
		return nil, errors.New("chain: Config.Store is required")
	}
	if _, err := c.Network.genesis(); err != nil {
		return nil, err
	}
	log := c.Log
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	s := &Service{st: c.Store, net: c.Network, c: c, log: log}
	s.seen.max, s.handed.max = SeenMax, HandedMax
	return s, nil
}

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

// write: one of the service's own writes: f over a fresh read, the cascade settled, the part written
// alone (Engine.ChainCommit) under its conditions, then fired and handed on; made again from a fresh
// read when the chain moved under it.
func (s *Service) write(f func(t *txn) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := 0; ; i++ {
		t, err := newTxn(s.st)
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
	t, err := newTxn(s.st)
	if err != nil {
		return err
	}
	defer t.close()
	return f(t)
}

// TakeHeaders: a run of raw headers from the header source, parents first, the first at height from
// (0: following our tip, or the genesis itself). ErrUnconnected: it does not attach to our best
// chain (the follower steps back); ErrHeader: a bad header. A run no heavier than what it would
// replace is ignored.
func (s *Service) TakeHeaders(_ context.Context, from uint32, raws [][]byte) (HeadersResult, error) {
	var res HeadersResult
	err := s.write(func(t *txn) (err error) {
		res, err = s.addHeaders(t, from, raws)
		return err
	})
	return res, err
}

// Tip: our best chain's tip (Height 0 and the genesis's hash before any header is taken).
func (s *Service) Tip(context.Context) (Tip, error) {
	var tp Tip
	err := s.read(func(t *txn) error {
		x, ok, err := t.tip()
		if err != nil {
			return err
		}
		if !ok {
			g, err := s.net.genesis()
			if err != nil {
				return err
			}
			x = Tip{Height: 0, Hash: g.Hash()}
		}
		tp = x
		return nil
	})
	return tp, err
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

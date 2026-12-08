package chain

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/store"
)

// Network: a chain's network name (the module's table holds what each is: its genesis, its rules).
type Network string

const (
	Main    Network = "main"
	Test    Network = "test"
	Regtest Network = "regtest"
)

func (n Network) valid() bool { return n == Main || n == Test || n == Regtest }

var (
	// ErrNetwork: no chain in the store and no network named to make one, a network that is not
	// main, test or regtest, or a network named that is not the one the stored block 0 says.
	ErrNetwork = errors.New("chain: the network")
	// ErrNoChain: the store holds no chain where one was expected.
	ErrNoChain = errors.New("chain: no chain")
	// ErrUnconnected: a run of headers does not attach to our best chain (the follower steps back).
	ErrUnconnected = errors.New("chain: the headers do not connect")
	// ErrHeader: a bad header.
	ErrHeader = errors.New("chain: a bad header")
	// ErrUnknown: a proof of a transaction not held.
	ErrUnknown = errors.New("chain: the transaction is not held")
	// ErrProof: a bad merkle path.
	ErrProof = errors.New("chain: a bad merkle path")
)

// Config of a Service.
type Config struct {
	// Store: the install's store; the service commits the module's chain writes into its chain area.
	Store store.Engine
	// Network: main, test or regtest — the network a NEW chain is made for (Start writes its block
	// 0). "": the store must hold a chain already. A chain holds its own block 0, and that block says
	// its network: a Network given that is not it is refused (ErrNetwork).
	Network Network
	// Broadcast: the hand-off of a transaction to the broadcaster, called after the save that made
	// its status pending (new, revived, or back after a reorg), once per (txid, status version);
	// never for what was not saved. nil: none.
	Broadcast func(txid chainhash.Hash)
	// Fired: the names of the facts a save wrote, called after its sync (the one follower's input).
	// nil: none.
	Fired func(names []string)
	Log   *slog.Logger
}

// Service: the host's half of the chain (the package comment).
type Service struct {
	st  store.Engine
	c   Config
	log *slog.Logger
	mod Module
	net Network

	mu  sync.Mutex // the header writes and memory's apply, one at a time (plan 5.1 C45)
	mem *memory

	handed    recent[Handoff]        // the hand-offs made lately (after)
	validated recent[chainhash.Hash] // the txids whose scripts this host's module passed lately (Q-F)
}

// New: the chain service over the store, its memory loaded from the store's chain (none yet: a new
// chain, made at Start, of Config.Network). Nothing is written and the module is not called until
// Start.
func New(c Config) (*Service, error) {
	if c.Store == nil {
		return nil, errors.New("chain: Config.Store is required")
	}
	if c.Network != "" && !c.Network.valid() {
		return nil, fmt.Errorf("%w: %q is not main, test or regtest", ErrNetwork, c.Network)
	}
	log := c.Log
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	s := &Service{st: c.Store, c: c, log: log}
	s.handed.max, s.validated.max = HandedMax, SeenMax
	m, err := load(s.st)
	if err != nil {
		return nil, fmt.Errorf("chain: loading the chain: %w", err)
	}
	if m == nil {
		if c.Network == "" {
			return nil, fmt.Errorf("%w: the store holds no chain and no network is named to make one (main, test or regtest)", ErrNetwork)
		}
		m = &memory{}
	}
	s.mem = m
	return s, nil
}

// Start: the module reached (the pool's skein_chain). A new chain's block 0 is written — the header
// method's first run, block 0 stated as every header is — and a stored chain's network compared with
// Config.Network; then the follow-on of every owed note a stop left is written (plan 5.2.8, G9).
func (s *Service) Start(ctx context.Context, m Module) error {
	s.mod = m
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, v, _ := s.mem.tipNow(); v == 0 {
		if _, err := s.takeLocked(ctx, map[string]any{"from": uint64(0), "raws": []any{}, "network": string(s.c.Network)}); err != nil {
			return fmt.Errorf("chain: writing block 0: %w", err)
		}
	}
	ok, r, err := call(ctx, s.mod, "network", map[string]any{})
	if err != nil {
		return err
	}
	if r != nil {
		return r
	}
	n, _ := ok["network"].(string)
	if !Network(n).valid() {
		return fmt.Errorf("%w: the stored block 0 is no network's genesis (main, test or regtest)", ErrNetwork)
	}
	if s.c.Network != "" && s.c.Network != Network(n) {
		return fmt.Errorf("%w: the chain is %s (its block 0); %s was named (a chain is one network for good)", ErrNetwork, n, s.c.Network)
	}
	s.net = Network(n)
	if err := s.settleOwed(ctx); err != nil {
		return fmt.Errorf("chain: the follow-on owed at start: %w", err)
	}
	return nil
}

// Network: the chain's network, the one its stored block 0 names (after Start).
func (s *Service) Network() Network { return s.net }

// Tip: our best chain's tip (block 0 on a chain that has taken no header after it), from memory.
func (s *Service) Tip() Tip {
	tp, _, _ := s.mem.tipNow()
	return tp
}

// after: a save's names fired, its transactions handed to the broadcaster once per (txid, version
// of its status fact): two instances committing the same BEEF at once both write the same version
// (the idempotent restatement) and both saves report it; the broadcaster is handed it once.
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

// retries: how often one of the host's own chain writes (a proof, a follow-on) is made again — the
// module called again from a fresh read — when a commit changed a fact it relied on.
const retries = 16

// Part: an instance's COMMIT's chain part (skein_store.chain_part: the module's recording, dag-cbor)
// as the store's conditions, and what to call once the write carrying it is synced (its names fired,
// its transactions handed on). The pool's join adds it to the instance's batch.
func (s *Service) Part(b []byte) (store.ChainPart, func(), error) {
	x, err := dagcbor.Decode(b)
	if err != nil {
		return store.ChainPart{}, nil, bad("a commit's part", err)
	}
	p, err := partOf(x)
	if err != nil {
		return store.ChainPart{}, nil, err
	}
	cp, names := p.chainPart()
	return cp, func() { s.after(names, p.broadcast) }, nil
}

// write: one of the host's own writes made from a public method (a proof, a follow-on): the method
// over the chain as it stands, its part committed alone (Engine.ChainCommit) under its conditions
// plus extra; on store.ErrRefused the method is called again (retries); fired and handed on. → the
// module's refusal, if any.
func (s *Service) write(ctx context.Context, op string, v map[string]any, extra func(*store.ChainPart)) (*Refusal, error) {
	for i := 0; ; i++ {
		ok, r, err := call(ctx, s.mod, op, v)
		if err != nil || r != nil {
			return r, err
		}
		p, err := partOf(ok["part"])
		if err != nil {
			return nil, err
		}
		cp, names := p.chainPart()
		if extra != nil {
			extra(&cp)
		}
		err = s.st.ChainCommit(cp)
		if err == nil {
			s.after(names, p.broadcast)
			return nil, nil
		}
		if !errors.Is(err, store.ErrRefused) || i == retries {
			return nil, err
		}
	}
}

// TakeHeaders: a run of raw headers from the header source, parents first, the first at height from
// (0: following our tip, or block 0 itself, known). ErrUnconnected: it does not attach to our best
// chain (the follower steps back); ErrHeader: a bad header. A run no heavier than what it would
// replace is ignored. The sequence (plan 5.2.1, 5.2.6): every follow-on still owed first; the module's
// header method over memory; its header facts and tip committed with the follow-on's owed note in
// one write; memory applied; the names fired; the module's follow-on committed with the note's delete
// (a failed follow-on stays owed: written before the next header write, and at the next start).
func (s *Service) TakeHeaders(ctx context.Context, from uint32, raws [][]byte) (HeadersResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.fresh(); err != nil {
		return HeadersResult{}, err
	}
	if err := s.settleOwed(ctx); err != nil {
		return HeadersResult{}, err
	}
	rs := make([]any, len(raws))
	for i, r := range raws {
		rs[i] = r
	}
	return s.takeLocked(ctx, map[string]any{"from": uint64(from), "raws": rs})
}

// takeLocked: the header method, its write with the owed note, memory, the follow-on. With mu held.
func (s *Service) takeLocked(ctx context.Context, v map[string]any) (HeadersResult, error) {
	ok, r, err := call(ctx, s.mod, "headers", v)
	if err != nil {
		return HeadersResult{}, err
	}
	if r != nil {
		return HeadersResult{}, headerRefusal(r)
	}
	a, err := headersOf(ok)
	if err != nil {
		return HeadersResult{}, err
	}
	if len(a.part.writes) == 0 {
		return a.result, nil // nothing taken
	}
	cp, names := a.part.chainPart()
	var key, note []byte
	if !a.owed.empty() {
		tv := uint64(0)
		for _, w := range a.part.writes {
			if w.name == TipName {
				tv = w.base + 1
			}
		}
		key, note = owedKey(tv), dagcbor.MustEncode(a.owed.value())
		cp.Conds = append(cp.Conds, store.Cond{Key: key, Absent: true})
		cp.Puts = append(cp.Puts, store.KV{Key: key, Value: note})
	}
	// Only the module's header method writes header facts and the tip, and only under mu: a refusal
	// means memory and the store are apart, and any error leaves the outcome unknown; either way
	// memory is reloaded from the store before the next header write (fresh).
	if err := s.st.ChainCommit(cp); err != nil {
		s.mem.stale = true
		return a.result, err
	}
	s.mem.apply(a)
	s.after(names, nil)
	if key == nil {
		return a.result, nil
	}
	if err := s.followOn(ctx, key, note, a.owed); err != nil {
		return a.result, fmt.Errorf("chain: the follow-on of headers taken is owed: %w", err)
	}
	return a.result, nil
}

func headerRefusal(r *Refusal) error {
	switch r.Code {
	case "ERR_UNCONNECTED":
		return fmt.Errorf("%w: %s", ErrUnconnected, r.Reason)
	case "ERR_HEADER":
		return fmt.Errorf("%w: %s", ErrHeader, r.Reason)
	case "ERR_NETWORK":
		return fmt.Errorf("%w: %s", ErrNetwork, r.Reason)
	case "ERR_NO_CHAIN":
		return fmt.Errorf("%w: %s", ErrNoChain, r.Reason)
	}
	return r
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

// followOn: the module's follow-on of a header write (its owed lists), committed with the delete of
// the note the header write left, conditioned on the note still holding what it wrote. A note already
// gone was written by another follow-on: nothing to do.
func (s *Service) followOn(ctx context.Context, key, note []byte, o owed) error {
	gone := false
	r, err := s.write(ctx, "follow", o.value(), func(cp *store.ChainPart) {
		cp.Conds = append(cp.Conds, store.Cond{Key: key, Want: note})
		cp.Dels = append(cp.Dels, key)
	})
	var ref *store.Refused
	if errors.As(err, &ref) && bytes.Equal(ref.Key, key) {
		gone, err = true, nil
	}
	if err == nil && r != nil {
		err = r
	}
	if gone {
		s.log.Debug("chain: an owed follow-on was written already", "note", fmt.Sprintf("%x", key))
	}
	return err
}

// settleOwed: the follow-on of every note left in the chain area, oldest first. With mu held.
func (s *Service) settleOwed(ctx context.Context) error {
	v, err := s.st.ChainView()
	if err != nil {
		return err
	}
	rows, err := v.Keys(owedPrefix, succ(owedPrefix), 0, false)
	v.Close()
	if err != nil {
		return err
	}
	for _, row := range rows {
		x, err := dagcbor.Decode(row.Value)
		if err != nil {
			return fmt.Errorf("%w: an owed note: %v", ErrBadArea, err)
		}
		o, err := owedOf(x)
		if err != nil {
			return err
		}
		if err := s.followOn(ctx, row.Key, row.Value, o); err != nil {
			return err
		}
	}
	return nil
}

// Owed: how many follow-on notes the chain area holds (tests, and an operator's look).
func (s *Service) Owed() (int, error) {
	v, err := s.st.ChainView()
	if err != nil {
		return 0, err
	}
	defer v.Close()
	rows, err := v.Keys(owedPrefix, succ(owedPrefix), 0, false)
	return len(rows), err
}

// OfferProof: a merkle path (BRC-74) for a transaction we hold (from the broadcaster, or other
// propagation): the module's proof method — recorded under its own root; it makes the transaction
// mined when the root is our header's (relying on that header fact), and that settles what it
// double-spends. ErrUnknown: not held; ErrProof: a bad path. It runs at once with any other commit:
// the header facts it compared are its conditions (no lock).
func (s *Service) OfferProof(ctx context.Context, txid chainhash.Hash, path []byte) error {
	r, err := s.write(ctx, "proof", map[string]any{"txid": append([]byte(nil), txid[:]...), "path": path}, nil)
	if err != nil {
		return err
	}
	if r != nil {
		if r.Status == 404 {
			return fmt.Errorf("%w: %s", ErrUnknown, r.Reason)
		}
		return fmt.Errorf("%w: %s", ErrProof, r.Reason)
	}
	return nil
}

// Refill: on start, every held transaction whose latest status is pending handed to the broadcaster
// again (a save whose hand-off a crash cut short; plan B4.7). → how many.
func (s *Service) Refill(context.Context) (int, error) {
	v, err := s.st.ChainView()
	if err != nil {
		return 0, err
	}
	fs, err := underOf(v, TxPrefix)
	v.Close()
	if err != nil {
		return 0, err
	}
	var out []Handoff
	for _, f := range fs {
		if f.r.Text("status") != "pending" {
			continue
		}
		txid, err := tailHash(f.r.Name)
		if err != nil {
			return 0, err
		}
		out = append(out, Handoff{txid, f.r.Version})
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
	v, err := s.st.ChainView()
	if err != nil {
		return nil, err
	}
	defer v.Close()
	r, _, err := latestOf(v, name)
	return r, err
}

// Versions: every version of a chain fact, oldest first.
func (s *Service) Versions(name string) ([]*Record, error) {
	v, err := s.st.ChainView()
	if err != nil {
		return nil, err
	}
	defer v.Close()
	p := store.FactPrefix(name, true)
	rows, err := v.Keys(p, succ(p), 0, false)
	if err != nil {
		return nil, err
	}
	var out []*Record
	for _, row := range rows {
		_, ver, err := store.ParseFactKey(row.Key)
		if err != nil {
			return nil, err
		}
		r, _, err := readRecord(v, name, ver, row.Value)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, nil
}

// Validated: whether the validated set holds txid (tests).
func (s *Service) Validated(txid chainhash.Hash) bool { return s.validated.has(txid) }

// Tx: a held transaction, from the chain area's blocks (the module put its raw bytes under its
// bitcoin-tx CID), with the source transaction of every input held there too (the broadcaster posts
// it in Extended Format). ErrUnknown: not held.
func (s *Service) Tx(_ context.Context, txid chainhash.Hash) (*transaction.Transaction, error) {
	v, err := s.st.ChainView()
	if err != nil {
		return nil, err
	}
	defer v.Close()
	of := func(id chainhash.Hash) (*transaction.Transaction, error) {
		b, ok, err := v.Get(TxCID(id).Bytes())
		if err != nil || !ok {
			return nil, err
		}
		return transaction.NewTransactionFromBytes(b)
	}
	tx, err := of(txid)
	if err != nil {
		return nil, err
	}
	if tx == nil {
		return nil, fmt.Errorf("%w: %s", ErrUnknown, txid)
	}
	for _, in := range tx.Inputs {
		if in.SourceTransaction, err = of(*in.SourceTXID); err != nil {
			return nil, err
		}
	}
	return tx, nil
}

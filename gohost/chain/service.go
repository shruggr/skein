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
	"github.com/ipfs/go-cid"

	"github.com/shruggr/skein/gohost/chainwasm"
	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/engine"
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
	Log     *slog.Logger
	// Runtime: the engine the chain module runs on (required: the host's, as its kernel's).
	Runtime engine.Runtime
	// Wasm: the chain module's bytes; nil: gohost/chainwasm's.
	Wasm []byte
}

// Service: the host's half of the chain (the package comment).
type Service struct {
	st  store.Engine
	c   Config
	log *slog.Logger
	m   *module // the chain module (module.go)
	mod Module  // its one export over this service's reads (run)
	net Network

	mu  sync.Mutex // the header writes and memory's apply, one at a time (plan 5.1 C45)
	mem *memory

	validated recent[chainhash.Hash] // the txids whose scripts this host's module passed lately (Q-F)
}

// New: the chain service over the store, its module compiled on Config.Runtime, its memory loaded
// from the store's chain (none yet: a new chain, made at Start, of Config.Network). Nothing is
// written and the module is not called until Start. Close frees the module.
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
	s.validated.max = SeenMax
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
	if c.Runtime == nil {
		return nil, errors.New("chain: Config.Runtime is required (the chain module runs on it)")
	}
	wasm := c.Wasm
	if wasm == nil {
		wasm = chainwasm.Bytes()
	}
	if s.m, err = newModule(c.Runtime, wasm); err != nil {
		return nil, err
	}
	s.mod = s.run
	return s, nil
}

// Close frees the chain module. Calls running finish; later calls fail (ErrClosed).
func (s *Service) Close() error { return s.m.close() }

// run: one call of the chain module, its reads answered by Read over one chain view of the store,
// opened at the call's first read that needs it and closed when the call returns; `validated` and
// `verified` also through the arrival's Passed note when ctx carries one (store.WithPassed).
func (s *Service) run(ctx context.Context, frame []byte) ([]byte, error) {
	p, note := pendingOf(ctx), store.PassedIn(ctx)
	return s.callWith(frame, func(view func() (store.View, error), v []byte) ([]byte, error) {
		return s.read(viewWith(view, p), v, note)
	})
}

// callWith: one call of the chain module, its reads answered by read over the call's one chain view.
func (s *Service) callWith(frame []byte, read func(view func() (store.View, error), v []byte) ([]byte, error)) ([]byte, error) {
	var v store.View
	defer func() {
		if v != nil {
			v.Close()
		}
	}()
	view := func() (store.View, error) {
		if v == nil {
			x, err := s.st.ChainView()
			if err != nil {
				return nil, err
			}
			v = x
		}
		return v, nil
	}
	return s.m.call(frame, func(req []byte) ([]byte, error) { return read(view, req) })
}

// Start: a new chain's block 0 is written — the header method's first run, block 0 stated as every
// header is — and a stored chain's network compared with Config.Network; then the follow-on of every
// owed note a stop left is written (plan 5.2.8, G9).
func (s *Service) Start(ctx context.Context) error {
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

// retries: how often one of the host's own chain writes (a proof, a follow-on) is made again — the
// module called again from a fresh read — when a commit changed a fact it relied on.
const retries = 16

// Check: THE CHAIN'S ONE HOST FUNCTION, `chain.check` (kernel-app section 6; the kernel's
// scheduler.zig chainSubmit; pool.Chain): a dag-cbor SUBMISSION — `{beef: <the BEEF object>}` (the
// BEEF type's object, whoever hands it; handed to the module as it is — its shape is the module's to
// check), `{proof: {txid, bump: <the BUMP type's object>}}` (passed only on our best chain) or
// `{header: bytes(80)}` (passed when it is our best chain's header). The module validates it and works out its WHOLE
// HALF over the chain as it stands — the records it would write and the versions it read — and the
// call answers at once: `{pass: {…}}` with the half as the store's conditions, or `{refused: {status,
// code, reason}}` (the chain's word) with none. Nothing is written or reserved: the half rides the
// write of the step this call belongs to (the pool's join); a version it read that changed refuses
// that write (store.ErrRefused), and the call is made again from a fresh read — the scripts it passed
// are not run again (the validated set, Q-F). What the write saves the store reports
// (store.Engine.OnSave), as every save.
//
// pending: what the earlier chain calls of the same frame would record (their joined half;
// plan-ka-chain 8.2): this call is worked out over the chain with it on top (pending.go), so a later
// BEEF of a step may spend what an earlier one carried, and its half's conditions on what the earlier
// half writes are met by those writes (store.JoinChain). nil: none.
func (s *Service) Check(ctx context.Context, req []byte, pending *store.ChainPart) ([]byte, *store.ChainPart, error) {
	ctx = withPending(ctx, pending)
	const want = "chain.check: want {beef}, {proof: {txid, bump}} or {header}"
	in, err := dagcbor.Fields(req)
	if err != nil || len(in) != 1 {
		return nil, nil, errors.New(want)
	}
	var op string
	var v map[string]any
	if b, ok := in["beef"]; ok {
		op, v = "beef", map[string]any{"beef": b}
	} else if b, ok := in["proof"]; ok {
		f, err := dagcbor.Fields(b)
		if err != nil || f["txid"] == nil || f["bump"] == nil {
			return nil, nil, errors.New(want)
		}
		op, v = "proof", map[string]any{"txid": f["txid"], "bump": f["bump"]}
	} else if b, ok := in["header"]; ok {
		op, v = "header", map[string]any{"header": b}
	} else {
		return nil, nil, errors.New(want)
	}
	b, err := s.mod(ctx, dagcbor.MustEncode(map[string]any{"op": op, "v": v}))
	if err != nil {
		return nil, nil, err
	}
	fs, err := dagcbor.Fields(b)
	if err != nil {
		return nil, nil, bad(op, err)
	}
	if fs["refused"] != nil {
		return b, nil, nil // the chain's word, as it is
	}
	ok, err := dagcbor.Fields(fs["ok"])
	if err != nil || ok["pass"] == nil || ok["part"] == nil {
		return nil, nil, bad(op, "an answer with neither refused nor {pass, part}")
	}
	x, err := dagcbor.Decode(ok["part"])
	if err != nil {
		return nil, nil, bad(op, err)
	}
	p, err := partOf(x)
	if err != nil {
		return nil, nil, err
	}
	cp := p.chainPart()
	ans, err := dagcbor.Encode(map[string]any{"pass": ok["pass"]})
	if err != nil {
		return nil, nil, err
	}
	return ans, &cp, nil
}

// write: one of the host's own writes made from a public method (a proof, a follow-on): the method
// over the chain as it stands, its part committed alone (Engine.ChainCommit) under its conditions
// plus extra; on store.ErrRefused the method is called again (retries). → the module's refusal, if
// any.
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
		cp := p.chainPart()
		if extra != nil {
			extra(&cp)
		}
		err = s.st.ChainCommit(cp)
		if err == nil {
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
// header method over memory; its header facts, tip and the proof and spend facts the run moves
// committed with the follow-on's owed note in one write; memory applied; the module's follow-on (the
// proofs under the roots the write replaced and took, read again: one recorded between the header
// method's reads and its write) committed with the note's delete (a failed follow-on stays owed:
// written before the next header write, and at the next start).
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
	cp := a.part.chainPart()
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
	// memory is reloaded from the store before the next header write (fresh). Readers wait from the
	// commit until memory is applied or marked stale (memory.write).
	if err := s.mem.write(func() error { return s.st.ChainCommit(cp) }, a); err != nil {
		return a.result, err
	}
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

// OfferProof: a merkle path (BRC-74) for a transaction we hold (from the broadcaster, or other
// propagation): the module's proof method — recorded under its own root whatever our headers say;
// when that root is our best chain's (relying on its header fact) it states chain/proof/tx/<txid> and
// the spends the transaction makes. ErrUnknown: not held; ErrProof: a bad path. It runs at once with any other commit:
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

// Proven: whether a transaction is proven on our best chain: a proof of it the chain holds has the
// root of our header at that proof's height (the module's comparison, `bump`).
func (s *Service) Proven(ctx context.Context, txid chainhash.Hash) (bool, error) {
	b, err := s.Bump(ctx, txid)
	return b != nil, err
}

// Bump: the BUMP (BRC-74 bytes) proving a transaction on our best chain (the module's `bump`; nil:
// not proven there).
func (s *Service) Bump(ctx context.Context, txid chainhash.Hash) ([]byte, error) {
	return s.bytesOf(ctx, "bump", "bump", map[string]any{"txid": append([]byte(nil), txid[:]...)})
}

// SpendBeef: the Atomic BEEF of the transaction proven on our best chain that spends txid:vout, with
// its BUMP (the module's `spendBeef`; nil: none).
func (s *Service) SpendBeef(ctx context.Context, txid chainhash.Hash, vout uint32) ([]byte, error) {
	return s.bytesOf(ctx, "spendBeef", "beef", map[string]any{"txid": append([]byte(nil), txid[:]...), "vout": uint64(vout)})
}

// bytesOf: a read method's answer {ok: {<key>: null | bytes}}.
func (s *Service) bytesOf(ctx context.Context, op, key string, v map[string]any) ([]byte, error) {
	ok, r, err := call(ctx, s.mod, op, v)
	if err != nil {
		return nil, err
	}
	if r != nil {
		return nil, r
	}
	switch b := ok[key].(type) {
	case nil:
		return nil, nil
	case []byte:
		return b, nil
	}
	return nil, bad(op, ok)
}

// HeaderAt: our best chain's header at a height, its 80 bytes (nil: no header there), from memory and
// the header's block.
func (s *Service) HeaderAt(height uint32) ([]byte, error) {
	x, ok := s.mem.at(height)
	if !ok || !x.header {
		return nil, nil
	}
	v, err := s.st.ChainView()
	if err != nil {
		return nil, err
	}
	defer v.Close()
	b, ok, err := v.Get(x.cid)
	if err != nil || !ok {
		return nil, err
	}
	return b, nil
}

// Latest: the latest version of a chain fact (nil: none).
func (s *Service) Latest(name string) (*Record, error) {
	v, err := s.st.ChainView()
	if err != nil {
		return nil, err
	}
	defer v.Close()
	return latestOf(v, name)
}

// Under: every chain fact's latest version under a name prefix, in name order.
func (s *Service) Under(prefix string) ([]*Record, error) {
	v, err := s.st.ChainView()
	if err != nil {
		return nil, err
	}
	defer v.Close()
	return underOf(v, prefix)
}

// Block: a block the chain area holds (nil: not held).
func (s *Service) Block(c cid.Cid) ([]byte, error) {
	v, err := s.st.ChainView()
	if err != nil {
		return nil, err
	}
	defer v.Close()
	b, ok, err := v.Get(c.Bytes())
	if err != nil || !ok {
		return nil, err
	}
	return b, nil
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
		r, err := readRecord(v, name, ver, row.Value)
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

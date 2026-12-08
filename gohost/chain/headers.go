package chain

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"

	"github.com/bsv-blockchain/go-sdk/block"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/script/interpreter/scriptflag"
)

// Network: a chain's network, by its genesis header (skein-sdk chain/src/chain.zig Network). A chain
// holds its own block 0 (New); these names only make a new chain's block 0 and name a stored one.
type Network string

const (
	Main    Network = "main"
	Test    Network = "test"
	Regtest Network = "regtest"
)

var genesisHex = map[Network]string{
	Main:    "0100000000000000000000000000000000000000000000000000000000000000000000003ba3edfd7a7b12b27ac72c3e67768f617fc81bc3888a51323a9fb8aa4b1e5e4a29ab5f49ffff001d1dac2b7c",
	Test:    "0100000000000000000000000000000000000000000000000000000000000000000000003ba3edfd7a7b12b27ac72c3e67768f617fc81bc3888a51323a9fb8aa4b1e5e4adae5494dffff001d1aa4ae18",
	Regtest: "0100000000000000000000000000000000000000000000000000000000000000000000003ba3edfd7a7b12b27ac72c3e67768f617fc81bc3888a51323a9fb8aa4b1e5e4adae5494dffff7f2002000000",
}

// rule: a network's header rule (bitcoin-sv v1.2.3 src/chainparams.cpp): its pow limit bounds every
// header's target on every network (CheckProofOfWork); the DAA (pow.cpp GetNextCashWorkRequired) is
// enforced from daaFrom (0: not enforced). Below daaFrom a header is taken only in a branch heavier
// than ours from the fork, so the rule of the earlier eras (the 2016-block retarget, the EDA) is not
// built (plan-chain-headers.md B1).
type rule struct {
	powLimit *big.Int
	daaFrom  uint32
}

func powLimit(hex string) *big.Int {
	n, _ := new(big.Int).SetString(hex, 16)
	return n
}

var rules = map[Network]rule{
	// powLimit chainparams.cpp:1047-1048; daaHeight 504031 (:1068): the DAA alone from the next height.
	Main: {powLimit: powLimit("00000000ffffffffffffffffffffffffffffffffffffffffffffffffffffffff"), daaFrom: 504032},
	// Not enforced on testnet and regtest (the owner: "for mainnet"). Testnet's 20-minute rule
	// (pow.cpp:264-271) makes a minimum-difficulty header valid whenever its own time is 20 minutes
	// past its parent's, and header times are not checked here, so enforcing would not stop an easy
	// header on our tip. Regtest does not retarget (fPowNoRetargeting).
	// powLimit chainparams.cpp:1343-1344 (daaHeight 1188697, :1364, unused).
	Test: {powLimit: powLimit("00000000ffffffffffffffffffffffffffffffffffffffffffffffffffffffff")},
	// powLimit chainparams.cpp:1471-1472.
	Regtest: {powLimit: powLimit("7fffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff")},
}

// checkTargets: every header of a run taken at height start on, from the rule's daaFrom, carries the
// bits the DAA asks of it, judged on its own ancestry: the run below it, then our best chain below
// start (memory: the run attaches there). → the index in the run of the first that does not, and the
// bits asked of it.
func (r rule) checkTargets(m *memory, start uint32, run []*block.Header) (int, uint32, bool) {
	end := start + uint32(len(run)) - 1
	if r.daaFrom == 0 || end < r.daaFrom {
		return 0, 0, true
	}
	first := max(start, r.daaFrom)
	w := newWindow(first-daaWindow-3, int(end-first)+daaWindow+3)
	for h := w.lo; h < start; h++ {
		e, _ := m.at(h)
		w.add(e.time, e.bits)
	}
	for j, hd := range run {
		if h := start + uint32(j); h >= first {
			if want := w.required(h, r.powLimit); hd.Bits != want {
				return j, want, false
			}
		}
		w.add(hd.Timestamp, hd.Bits)
	}
	return 0, 0, true
}

// networkOf: the network whose genesis header hash is; ok false: none of the three.
func networkOf(hash chainhash.Hash) (Network, bool) {
	for n := range genesisHex {
		if g, err := n.genesis(); err == nil && g.Hash() == hash {
			return n, true
		}
	}
	return "", false
}

// genesis: the network's genesis header.
func (n Network) genesis() (*block.Header, error) {
	h, ok := genesisHex[n]
	if !ok {
		return nil, fmt.Errorf("chain: no network %q (main, test, regtest)", n)
	}
	raw, _ := hex.DecodeString(h)
	return block.NewHeaderFromBytes(raw)
}

// heights: the script-rule activation heights go-sdk's spv.Verify applies (regtest: every rule from
// the first block, the zero value; spv.WithActivationHeights).
func (n Network) heights() scriptflag.ActivationHeights {
	switch n {
	case Main:
		return scriptflag.MainNetActivationHeights
	case Test:
		return scriptflag.TestNetActivationHeights
	}
	return scriptflag.ActivationHeights{}
}

// Errors of a header run (the old node's codes: ERR_UNCONNECTED, ERR_HEADER).
var (
	// ErrUnconnected: the run does not attach to our best chain where it says (the follower steps back).
	ErrUnconnected = errors.New("chain: the run does not connect to our best chain")
	// ErrHeader: a header that is malformed, has no usable target (above the network's pow limit),
	// fails its proof of work, does not link to the one before it in the run, or does not carry the
	// target the difficulty rule asks of it.
	ErrHeader = errors.New("chain: a bad header")
	// ErrNoChain: the store holds header facts and no tip, or a header write found memory and the
	// store apart and the store holds no chain on reloading (a defect).
	ErrNoChain = errors.New("chain: no chain in the store")
)

// Tip: the best chain's tip (Height 0, Hash block 0's: nothing taken after it yet).
type Tip struct {
	Height uint32
	Hash   chainhash.Hash
}

// rootAt: our best chain's merkle root at a height, from memory. In a part (relyHeaders) the decision
// made from it — proven or not proven there — relies on that height's header fact alone, at the version
// memory held when the txn first read it, so the decision and the condition are one read. The fact
// changes whenever our best chain's answer there does (a header taken, or "no header" when a shorter
// branch is taken: noHeaderFields); the tip moving above it does not disturb it.
func (t *txn) rootAt(height uint32) (chainhash.Hash, bool, error) {
	if !t.relyHeaders {
		e, ok := t.mem.at(height)
		return e.root, ok, nil
	}
	r, err := t.rely(HeaderName(height))
	if err != nil || r == nil {
		return chainhash.Hash{}, false, err
	}
	root, ok := r.hash("root")
	return root, ok, nil // no root: our chain has no header there
}

// tracker: go-sdk's chaintracker.ChainTracker over our best chain: a merkle root is valid for a height
// when our best chain's header there has it (rootAt); the current height is our tip's.
type tracker struct {
	t *txn
}

func (k tracker) IsValidRootForHeight(_ context.Context, root *chainhash.Hash, height uint32) (bool, error) {
	ours, ok, err := k.t.rootAt(height)
	if err != nil || !ok {
		return false, err
	}
	return ours.IsEqual(root), nil
}

func (k tracker) CurrentHeight(context.Context) (uint32, error) {
	tp, _ := k.t.mem.tipNow()
	return tp.Height, nil
}

// HeadersResult: what a header run came to.
type HeadersResult struct {
	Added, Replaced, Known, Ignored int
	Tip                             uint32
}

// addHeaders: a run of raw headers, parents first, the first at height from (0: following our tip),
// stated as facts (skein-sdk state.zig addHeaders, chain.zig check): each header taken, then the tip.
// Decided from memory alone; only header facts and the tip are written (their conditions seeded from
// memory): no transaction or proof fact is read or written (their follow-on is followOn, after this
// write has landed). → what the follow-on owes (the roots replaced and taken), and what memory takes
// once the write has landed.
func (s *Service) addHeaders(t *txn, from uint32, raws [][]byte) (HeadersResult, owed, taken, error) {
	var res HeadersResult
	var fo owed
	var w taken
	m := t.mem
	tip, _ := m.tipNow()
	oldTip := tip.Height
	res.Tip = oldTip
	if len(raws) == 0 {
		return res, fo, w, nil
	}
	hs := make([]*block.Header, len(raws))
	for i, r := range raws {
		h, err := block.NewHeaderFromBytes(r)
		if err != nil || len(r) != 80 {
			return res, fo, w, fmt.Errorf("%w: %d: malformed", ErrHeader, i)
		}
		if !powOK(h.Hash(), h.Bits, s.rule.powLimit) {
			return res, fo, w, fmt.Errorf("%w: %d: its target or proof of work", ErrHeader, i)
		}
		if i > 0 && !h.PrevHash.IsEqual(ptr(hs[i-1].Hash())) {
			return res, fo, w, fmt.Errorf("%w: %d does not link to the one before", ErrHeader, i)
		}
		hs[i] = h
	}
	hashAt := func(height uint32) (chainhash.Hash, bool) {
		e, ok := m.at(height)
		return e.hash, ok
	}
	run, at0 := hs, from
	if g, _ := hashAt(0); hs[0].Hash() == g {
		if from != 0 {
			return res, fo, w, ErrUnconnected
		}
		res.Known++
		run, at0 = hs[1:], 1
		if len(run) == 0 {
			return res, fo, w, nil
		}
	} else if from == 0 {
		at0 = oldTip + 1
	}
	if at0 == 0 || at0 > oldTip+1 {
		return res, fo, w, ErrUnconnected
	}
	if parent, ok := hashAt(at0 - 1); !ok || !run[0].PrevHash.IsEqual(&parent) {
		return res, fo, w, ErrUnconnected
	}
	i := 0
	for ; i < len(run); i++ {
		if have, ok := hashAt(at0 + uint32(i)); !ok || !have.IsEqual(ptr(run[i].Hash())) {
			break
		}
		res.Known++
	}
	if i == len(run) {
		return res, fo, w, nil
	}
	start := at0 + uint32(i)
	if j, want, ok := s.rule.checkTargets(m, start, run[i:]); !ok {
		k := len(hs) - len(run) + i + j
		return res, fo, w, fmt.Errorf("%w: %d: its target %08x is not the one the chain requires at height %d (%08x)",
			ErrHeader, k, hs[k].Bits, start+uint32(j), want)
	}
	newWork := new(big.Int)
	for _, h := range run[i:] {
		newWork = addWork(newWork, h.Bits)
	}
	oldWork := new(big.Int)
	for h := start; h <= oldTip; h++ {
		e, _ := m.at(h)
		oldWork = addWork(oldWork, e.bits)
		res.Replaced++
		fo.replaced = append(fo.replaced, e.root)
	}
	if newWork.Cmp(oldWork) <= 0 {
		res.Replaced, fo.replaced = 0, nil
		res.Ignored = len(run) - i
		return res, fo, w, nil
	}
	w = taken{start: start, upto: oldTip, hs: run[i:]}
	for j, h := range w.hs {
		height := start + uint32(j)
		hash := h.Hash()
		t.putBlock(HeaderCID(hash), h.Bytes())
		if _, err := t.emit(HeaderName(height), headerFields(height, hash, h.MerkleRoot)); err != nil {
			return res, fo, w, err
		}
		fo.taken = append(fo.taken, h.MerkleRoot)
	}
	res.Added = len(w.hs)
	res.Tip = start + uint32(len(w.hs)) - 1
	for h := res.Tip + 1; h <= oldTip; h++ { // a shorter branch: our chain has no header there now
		if _, err := t.emit(HeaderName(h), noHeaderFields(h)); err != nil {
			return res, fo, w, err
		}
	}
	if _, err := t.emit(TipName, tipFields(Tip{Height: res.Tip, Hash: w.hs[len(w.hs)-1].Hash()})); err != nil {
		return res, fo, w, err
	}
	return res, fo, w, nil
}

// owed: the follow-on of header writes that have landed: the roots of the headers our best chain no
// longer has, and of the headers it took.
type owed struct {
	replaced, taken []chainhash.Hash
}

func (o *owed) add(x owed) {
	o.replaced = append(o.replaced, x.replaced...)
	o.taken = append(o.taken, x.taken...)
}

func (o owed) empty() bool { return len(o.replaced) == 0 && len(o.taken) == 0 }

// followOn: what header writes that have landed mean for the transactions (the owner, 2026-12-07: "The
// reorg is only about the block headers. The follow-on effects are what would cause transactions to
// change"): each transaction proven under a replaced header's root goes back if our chain no longer
// proves it where it was mined (back); then each held transaction proven under a taken header's root
// is mined (forward). Its reads are not conditions: every save that marks a transaction mined relies on
// its header's fact (Part, rootAt), so none lands after the header write, and those that landed before
// it are in this read. It writes transaction and output facts, which instances' saves also write: a
// refusal is made again from a fresh read (write).
func (s *Service) followOn(t *txn, o owed) error {
	for _, half := range []struct {
		roots []chainhash.Hash
		f     func(*txn, chainhash.Hash) error
	}{{o.replaced, s.back}, {o.taken, s.forward}} {
		for _, root := range half.roots {
			proofs, err := t.latestUnder(ProofPrefix(root))
			if err != nil {
				return err
			}
			for _, p := range proofs {
				txid, err := tailHash(p.Name)
				if err != nil {
					return err
				}
				if err := half.f(t, txid); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// back: a held transaction whose latest status is mined at a height where our best chain no longer
// proves it is `seen`, reason `reorged` (its broadcast asked for again).
func (s *Service) back(t *txn, txid chainhash.Hash) error {
	last, err := t.latest(TxName(txid))
	if err != nil || last == nil || last.text("status") != "mined" {
		return err
	}
	h, _ := last.uint("height")
	p, err := s.provenAt(t, txid)
	if err != nil || p != nil && uint64(p.height) == h {
		return err
	}
	return s.say(t, txid, map[string]any{"status": "seen", "reason": "reorged"})
}

// forward: a held transaction our best chain proves, not yet mined where it proves it, is mined there.
func (s *Service) forward(t *txn, txid chainhash.Hash) error {
	last, err := t.latest(TxName(txid))
	if err != nil || last == nil {
		return err
	}
	p, err := s.provenAt(t, txid)
	if err != nil || p == nil {
		return err
	}
	if h, _ := last.uint("height"); last.text("status") == "mined" && h == uint64(p.height) {
		return nil
	}
	return s.mine(t, txid, p.height)
}

// align: the start's pass (the follow-on a stop between a header write and its follow-on left owed):
// every held transaction's status brought in line with our best chain by the follow-on's own two
// halves — back, then forward.
func (s *Service) align(t *txn) error {
	rows, err := t.latestUnder(TxPrefix)
	if err != nil {
		return err
	}
	for _, r := range rows {
		txid, err := tailHash(r.Name)
		if err != nil {
			return err
		}
		if err := s.back(t, txid); err != nil {
			return err
		}
		if err := s.forward(t, txid); err != nil {
			return err
		}
	}
	return nil
}

func ptr(h chainhash.Hash) *chainhash.Hash { return &h }

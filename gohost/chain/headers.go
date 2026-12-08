package chain

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"

	"github.com/bsv-blockchain/go-sdk/block"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/script/interpreter/scriptflag"
	"github.com/ipfs/go-cid"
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

// networkOf: the network whose genesis header raw is; ok false: none of the three.
func networkOf(raw []byte) (Network, bool) {
	for n := range genesisHex {
		if g, err := n.genesis(); err == nil && bytes.Equal(g.Bytes(), raw) {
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
	// ErrHeader: a header that is malformed, has no usable target, fails its proof of work, or does
	// not link to the one before it in the run.
	ErrHeader = errors.New("chain: a bad header")
	// ErrNoChain: the store holds no block 0 (New writes it on a new chain; a defect after New).
	ErrNoChain = errors.New("chain: no block 0")
)

// Tip: the best chain's tip (Height 0, Hash block 0's: nothing taken after it yet).
type Tip struct {
	Height uint32
	Hash   chainhash.Hash
}

// HeaderFact: a header fact as read.
type HeaderFact struct {
	Height uint32
	Hash   chainhash.Hash
	Header cid.Cid
	Root   chainhash.Hash
}

// tip: the latest tip fact, or none.
func (t *txn) tip() (Tip, bool, error) {
	r, err := t.latest(TipName)
	if err != nil || r == nil {
		return Tip{}, false, err
	}
	h, ok1 := r.uint("height")
	hash, ok2 := r.hash("hash")
	if !ok1 || !ok2 {
		return Tip{}, false, fmt.Errorf("chain: a bad tip record")
	}
	return Tip{Height: uint32(h), Hash: hash}, true, nil
}

// headerAny: the latest header fact at a height, whatever the tip.
func (t *txn) headerAny(height uint32) (*HeaderFact, error) {
	r, err := t.latest(HeaderName(height))
	if err != nil || r == nil {
		return nil, err
	}
	hash, ok1 := r.hash("hash")
	root, ok2 := r.hash("root")
	c, ok3 := r.Fields["header"].(cid.Cid)
	if !ok1 || !ok2 || !ok3 {
		return nil, fmt.Errorf("chain: a bad header record at %d", height)
	}
	return &HeaderFact{Height: height, Hash: hash, Header: c, Root: root}, nil
}

// header: the header fact at a height on our best chain (at or below the tip), or nil.
func (t *txn) header(height uint32) (*HeaderFact, error) {
	tp, ok, err := t.tip()
	if err != nil || !ok || height > tp.Height {
		return nil, err
	}
	return t.headerAny(height)
}

// hashAt: our best chain's hash at a height (0: the chain's own block 0).
func (t *txn) hashAt(height uint32) (chainhash.Hash, bool, error) {
	f, err := t.header(height)
	if err != nil || f == nil {
		return chainhash.Hash{}, false, err
	}
	return f.Hash, true, nil
}

// rootAt: our best chain's merkle root at a height. In a part (relyHeaders) the decision made from it —
// proven or not proven there — relies on that height's header fact still being the one read.
func (t *txn) rootAt(height uint32) (chainhash.Hash, bool, error) {
	if t.relyHeaders {
		if _, err := t.rely(HeaderName(height)); err != nil {
			return chainhash.Hash{}, false, err
		}
	}
	f, err := t.header(height)
	if err != nil || f == nil {
		return chainhash.Hash{}, false, err
	}
	return f.Root, true, nil
}

// rawAt: our best chain's raw header at a height.
func (t *txn) rawAt(height uint32) (*block.Header, bool, error) {
	f, err := t.header(height)
	if err != nil || f == nil {
		return nil, false, err
	}
	b, ok, err := t.get(f.Header)
	if err != nil || !ok {
		return nil, false, fmt.Errorf("chain: the header block at %d: %v", height, err)
	}
	h, err := block.NewHeaderFromBytes(b)
	return h, err == nil, err
}

// tracker: go-sdk's chaintracker.ChainTracker over one txn's reads: a merkle root is valid for a
// height when our best chain's header there has it; the current height is our tip's.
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
	tp, _, err := k.t.tip()
	return tp.Height, err
}

// HeadersResult: what a header run came to.
type HeadersResult struct {
	Added, Replaced, Known, Ignored int
	Tip                             uint32
}

// addHeaders: a run of raw headers, parents first, the first at height from (0: following our tip),
// stated as facts (skein-sdk state.zig addHeaders, chain.zig check): for each height it replaces,
// every held transaction mined under the replaced header is `seen`, reason `reorged`; each header
// taken, then the tip; then every held transaction proven under a new header's root at that height
// is mined.
func (s *Service) addHeaders(t *txn, from uint32, raws [][]byte) (HeadersResult, error) {
	var res HeadersResult
	held, ok, err := t.tip()
	if err != nil {
		return res, err
	}
	if !ok {
		return res, ErrNoChain
	}
	oldTip := held.Height
	res.Tip = oldTip
	if len(raws) == 0 {
		return res, nil
	}
	hs := make([]*block.Header, len(raws))
	for i, r := range raws {
		h, err := block.NewHeaderFromBytes(r)
		if err != nil || len(r) != 80 {
			return res, fmt.Errorf("%w: %d: malformed", ErrHeader, i)
		}
		if !powOK(h.Hash(), h.Bits) {
			return res, fmt.Errorf("%w: %d: its target or proof of work", ErrHeader, i)
		}
		if i > 0 && !h.PrevHash.IsEqual(ptr(hs[i-1].Hash())) {
			return res, fmt.Errorf("%w: %d does not link to the one before", ErrHeader, i)
		}
		hs[i] = h
	}
	g, ok, err := t.rawAt(0)
	if err != nil {
		return res, err
	}
	if !ok {
		return res, ErrNoChain
	}
	run, at0 := hs, from
	if bytes.Equal(raws[0], g.Bytes()) {
		if from != 0 {
			return res, ErrUnconnected
		}
		res.Known++
		run, at0 = hs[1:], 1
		if len(run) == 0 {
			return res, nil
		}
	} else if from == 0 {
		at0 = oldTip + 1
	}
	if at0 == 0 || at0 > oldTip+1 {
		return res, ErrUnconnected
	}
	parent, ok, err := t.hashAt(at0 - 1)
	if err != nil {
		return res, err
	}
	if !ok || !run[0].PrevHash.IsEqual(&parent) {
		return res, ErrUnconnected
	}
	i := 0
	for ; i < len(run); i++ {
		have, ok, err := t.hashAt(at0 + uint32(i))
		if err != nil {
			return res, err
		}
		if !ok || !have.IsEqual(ptr(run[i].Hash())) {
			break
		}
		res.Known++
	}
	if i == len(run) {
		return res, nil
	}
	start := at0 + uint32(i)
	newWork := new(big.Int)
	for _, h := range run[i:] {
		newWork = addWork(newWork, h.Bits)
	}
	oldWork := new(big.Int)
	for h := start; h <= oldTip; h++ {
		hd, ok, err := t.rawAt(h)
		if err != nil {
			return res, err
		}
		if !ok {
			break
		}
		oldWork = addWork(oldWork, hd.Bits)
	}
	if newWork.Cmp(oldWork) <= 0 {
		res.Ignored = len(run) - i
		return res, nil
	}
	for h := start; h <= oldTip; h++ {
		old, err := t.headerAny(h)
		if err != nil {
			return res, err
		}
		if old == nil {
			continue
		}
		res.Replaced++
		if err := s.revert(t, old); err != nil {
			return res, err
		}
	}
	taken := run[i:]
	for j, h := range taken {
		height := start + uint32(j)
		hash := h.Hash()
		c := HeaderCID(hash)
		t.putBlock(c, h.Bytes())
		if _, err := t.emit(HeaderName(height), map[string]any{
			"height": uint64(height), "hash": hash.String(), "header": c, "root": h.MerkleRoot.String(),
		}); err != nil {
			return res, err
		}
	}
	res.Added = len(taken)
	res.Tip = start + uint32(len(taken)) - 1
	last := taken[len(taken)-1].Hash()
	if _, err := t.emit(TipName, map[string]any{"height": uint64(res.Tip), "hash": last.String()}); err != nil {
		return res, err
	}
	for j, h := range taken {
		height := start + uint32(j)
		proofs, err := t.latestUnder(ProofPrefix(h.MerkleRoot))
		if err != nil {
			return res, err
		}
		for _, p := range proofs {
			txid, err := tailHash(p.Name)
			if err != nil {
				return res, err
			}
			if held, err := s.holds(t, txid); err != nil {
				return res, err
			} else if !held {
				continue
			}
			pv, err := t.latest(ProvenName(txid, h.MerkleRoot))
			if err != nil {
				return res, err
			}
			if pv == nil {
				continue
			}
			if ph, _ := pv.uint("height"); ph != uint64(height) {
				continue
			}
			if err := s.mine(t, txid, height); err != nil {
				return res, err
			}
		}
	}
	return res, nil
}

// revert: a header our best chain no longer has: every held transaction whose latest status is mined
// at its height under its root is `seen`, reason `reorged` (its broadcast asked for again).
func (s *Service) revert(t *txn, old *HeaderFact) error {
	proofs, err := t.latestUnder(ProofPrefix(old.Root))
	if err != nil {
		return err
	}
	for _, p := range proofs {
		txid, err := tailHash(p.Name)
		if err != nil {
			return err
		}
		last, err := t.latest(TxName(txid))
		if err != nil {
			return err
		}
		if last == nil || last.text("status") != "mined" {
			continue
		}
		if h, _ := last.uint("height"); h != uint64(old.Height) {
			continue
		}
		if err := s.say(t, txid, map[string]any{"status": "seen", "reason": "reorged"}); err != nil {
			return err
		}
	}
	return nil
}

func ptr(h chainhash.Hash) *chainhash.Hash { return &h }

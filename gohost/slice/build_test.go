package slice

import (
	"context"
	"sync"

	"github.com/bsv-blockchain/go-sdk/block"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/ipfs/go-cid"
	mh "github.com/multiformats/go-multihash"
)

// The go-sdk builders E1 adds on top of testsupport/chaintest (which it uses unchanged).

// tracker: a go-sdk ChainTracker over the headers the test itself made (height → merkle root):
// what a lookup's BEEF is verified against. Nothing from the host is trusted for it.
type tracker struct {
	mu     sync.Mutex
	roots  map[uint32]chainhash.Hash
	hashes map[uint32]chainhash.Hash
	height uint32
}

func newTracker() *tracker {
	return &tracker{roots: map[uint32]chainhash.Hash{}, hashes: map[uint32]chainhash.Hash{}}
}

// add: a header made at height (parsed by go-sdk).
func (tr *tracker) add(raw []byte, height uint32) error {
	h, err := block.NewHeaderFromBytes(raw)
	if err != nil {
		return err
	}
	tr.mu.Lock()
	defer tr.mu.Unlock()
	tr.roots[height] = h.MerkleRoot
	tr.hashes[height] = h.Hash()
	if height > tr.height {
		tr.height = height
	}
	return nil
}

func (tr *tracker) IsValidRootForHeight(_ context.Context, root *chainhash.Hash, height uint32) (bool, error) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	r, ok := tr.roots[height]
	return ok && r.IsEqual(root), nil
}

func (tr *tracker) CurrentHeight(context.Context) (uint32, error) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	return tr.height, nil
}

func (tr *tracker) hashAt(height uint32) chainhash.Hash {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	return tr.hashes[height]
}

// mine: the next header over a block holding tx (its merkle path set), recorded in the tracker.
// The header is NOT taken by the host (headers does that).
func (e *env) mine(tx *transaction.Transaction) []byte {
	e.t.Helper()
	raw := e.c.Mine(tx)
	if err := e.tr.add(raw, e.c.Height()); err != nil {
		e.t.Fatal(err)
	}
	return raw
}

// headers: TakeHeaders of raws on the host's chain service, following the node's tip.
func (e *env) headers(raws ...[]byte) {
	e.t.Helper()
	if _, _, err := e.h.Chain().TakeHeaders(context.Background(), 0, raws); err != nil {
		e.t.Fatal(err)
	}
}

// headersFrom: TakeHeaders of raws whose first is at height from (a competing branch says where it
// starts: plan-facts-index step 3, headers attach by height).
func (e *env) headersFrom(from uint32, raws ...[]byte) {
	e.t.Helper()
	if _, _, err := e.h.Chain().TakeHeaders(context.Background(), from, raws); err != nil {
		e.t.Fatal(err)
	}
}

// fund: a funding transaction of n outputs, mined in its own block, its header taken.
func (e *env) fund(n int) *transaction.Transaction {
	e.t.Helper()
	f := e.c.Fund(n)
	e.headers(e.mine(f))
	return f
}

// outs: a supply of funded outputs, 64 per funding (each funding mined in its own block).
type outs struct {
	e    *env
	f    *transaction.Transaction
	next uint32
}

func (e *env) outputs() *outs { return &outs{e: e} }

// take: the next unspent funded output.
func (o *outs) take() (*transaction.Transaction, uint32) {
	if o.f == nil || o.next == 64 {
		o.f, o.next = o.e.fund(64), 0
	}
	o.next++
	return o.f, o.next - 1
}

// token: a tm_demo token spending f:vout (900 sat; output 0 carries tm_demo's marker, so it is
// also a tm_chain_demo root).
func (e *env) token(f *transaction.Transaction, vout uint32) *transaction.Transaction {
	return e.c.Spend(f, vout, 900, e.c.DemoLock())
}

// tokenAt: a token with another amount (a second spend of the same output: another txid).
func (e *env) tokenAt(f *transaction.Transaction, vout uint32, amount uint64) *transaction.Transaction {
	return e.c.Spend(f, vout, amount, e.c.DemoLock())
}

// plain: a p2pkh spend of f:vout (no token: every served topic takes nothing).
func (e *env) plain(f *transaction.Transaction, vout uint32) *transaction.Transaction {
	return e.c.Spend(f, vout, 900, nil)
}

// child: a p2pkh spend of p:0 (800 sat; only tm_chain_demo can admit it, by its previous coin).
func (e *env) child(p *transaction.Transaction) *transaction.Transaction {
	return e.c.Spend(p, 0, 800, nil)
}

// beef: tx's BEEF as go-sdk writes it (its ancestors back to proven ones).
func (e *env) beef(tx *transaction.Transaction) []byte {
	e.t.Helper()
	b, err := tx.BEEF()
	if err != nil {
		e.t.Fatal(err)
	}
	return b
}

// alone: a BEEF holding tx's raw bytes only (its parents not carried).
func (e *env) alone(tx *transaction.Transaction) []byte {
	e.t.Helper()
	b := transaction.NewBeefV1()
	if _, err := b.MergeRawTx(tx.Bytes(), nil); err != nil {
		e.t.Fatal(err)
	}
	out, err := b.Bytes()
	if err != nil {
		e.t.Fatal(err)
	}
	return out
}

// txCID: the bitcoin-tx CID of a raw transaction (codec 0xb1, double sha-256).
func txCID(raw []byte) cid.Cid {
	h, err := mh.Sum(raw, mh.DBL_SHA2_256, -1)
	if err != nil {
		panic(err)
	}
	return cid.NewCidV1(0xb1, h)
}

// hexID: tx's id as txids are written (display hex).
func hexID(tx *transaction.Transaction) string { return tx.TxID().String() }

func idsOf(txs ...*transaction.Transaction) []string {
	out := make([]string, len(txs))
	for i, t := range txs {
		out[i] = hexID(t)
	}
	return out
}

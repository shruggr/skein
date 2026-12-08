// Package chaintest builds chain data for the host's tests with go-sdk: regtest headers (mined to
// 0x207fffff over the regtest genesis), funding transactions proven by their block, p2pkh spends, a
// tm_demo token output (the overlay's demo topic), and BEEFs. Nothing here is a fixture: every
// transaction, header and merkle path is made in the test that uses it. Test code only.
package chaintest

import (
	"crypto/rand"
	"math/big"
	"testing"

	"github.com/bsv-blockchain/go-sdk/block"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/transaction/template/p2pkh"
)

// RegtestGenesis: the regtest genesis block's hash (display hex): the first header links to it.
const RegtestGenesis = "0f9188f13cb7b2c71f2a335e3a4fc328bf5beb436012afca590b1a11466e2206"

// Chain: a regtest header chain made in the test, and one key whose p2pkh outputs it funds and spends.
type Chain struct {
	t      testing.TB
	Key    *ec.PrivateKey
	Lock   *script.Script // p2pkh to Key
	prev   chainhash.Hash
	height uint32
	hashes map[uint32]chainhash.Hash // height → the header's hash on this chain (0: the genesis)
}

// New: an empty chain at the regtest genesis, with a fresh key.
func New(t testing.TB) *Chain {
	t.Helper()
	key, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	addr, err := script.NewAddressFromPublicKey(key.PubKey(), false)
	if err != nil {
		t.Fatal(err)
	}
	lock, err := p2pkh.Lock(addr)
	if err != nil {
		t.Fatal(err)
	}
	g, _ := chainhash.NewHashFromHex(RegtestGenesis)
	return &Chain{t: t, Key: key, Lock: lock, prev: *g, hashes: map[uint32]chainhash.Hash{0: *g}}
}

// Height: the height of the last header made.
func (c *Chain) Height() uint32 { return c.height }

// Mine: the next header, over a block holding a stand-in first leaf and tx at offset 1; tx's merkle
// path is set.
func (c *Chain) Mine(tx *transaction.Transaction) []byte {
	c.t.Helper()
	c.height++
	var first chainhash.Hash
	rand.Read(first[:])
	txid := tx.TxID()
	yes := true
	mp := transaction.NewMerklePath(c.height, [][]*transaction.PathElement{{
		{Offset: 0, Hash: &first}, {Offset: 1, Hash: txid, Txid: &yes},
	}})
	root, err := mp.ComputeRoot(txid)
	if err != nil {
		c.t.Fatal(err)
	}
	tx.MerklePath = mp
	return c.header(*root)
}

// MineTogether: the next header, over a block holding two transactions at offsets 0 and 1 (one
// level-0 path names both leaves); each one's merkle path is set to that path.
func (c *Chain) MineTogether(txs ...*transaction.Transaction) []byte {
	c.t.Helper()
	if len(txs) != 2 {
		c.t.Fatal("chaintest: MineTogether makes a block of two transactions")
	}
	c.height++
	yes := true
	var level []*transaction.PathElement
	for i, tx := range txs {
		level = append(level, &transaction.PathElement{Offset: uint64(i), Hash: tx.TxID(), Txid: &yes})
	}
	mp := transaction.NewMerklePath(c.height, [][]*transaction.PathElement{level})
	root, err := mp.ComputeRoot(txs[0].TxID())
	if err != nil {
		c.t.Fatal(err)
	}
	for _, tx := range txs {
		tx.MerklePath = mp
	}
	return c.header(*root)
}

// Empty: the next header, over a block with no transaction of ours.
func (c *Chain) Empty() []byte {
	c.height++
	var r chainhash.Hash
	rand.Read(r[:])
	return c.header(r)
}

// Harder: the next header, over a block with no transaction of ours, at bits (a target below
// regtest's: more work than one Empty).
func (c *Chain) Harder(bits uint32) []byte {
	c.height++
	var r chainhash.Hash
	rand.Read(r[:])
	return c.headerBits(r, bits)
}

// Fork: the next header made links to the header at height h (a competing branch from there).
func (c *Chain) Fork(h uint32) {
	c.t.Helper()
	hash, ok := c.hashes[h]
	if !ok {
		c.t.Fatalf("chaintest: no header at height %d", h)
	}
	c.prev, c.height = hash, h
}

func (c *Chain) header(root chainhash.Hash) []byte { return c.headerBits(root, 0x207fffff) }

func (c *Chain) headerBits(root chainhash.Hash, bits uint32) []byte {
	h := block.Header{Version: 1, PrevHash: c.prev, MerkleRoot: root, Timestamp: 1296688602 + 600*c.height, Bits: bits}
	target := new(big.Int).Lsh(big.NewInt(int64(bits&0x7fffff)), 8*(uint(bits>>24)-3))
	for {
		hash := h.Hash()
		n, _ := new(big.Int).SetString(hash.String(), 16)
		if n.Cmp(target) <= 0 {
			c.prev = hash
			c.hashes[c.height] = hash
			return h.Bytes()
		}
		h.Nonce++
	}
}

// Fund: a transaction of n outputs of 1,000 sat to Key (its own input a made-up prevout: it is
// proven by its block, never by its inputs). Not mined yet.
func (c *Chain) Fund(n int) *transaction.Transaction {
	tx := transaction.NewTransaction()
	var prev chainhash.Hash
	rand.Read(prev[:])
	tx.AddInput(&transaction.TransactionInput{SourceTXID: &prev, SourceTxOutIndex: 0, UnlockingScript: &script.Script{}, SequenceNumber: 0xffffffff})
	for i := 0; i < n; i++ {
		tx.AddOutput(&transaction.TransactionOutput{Satoshis: 1000, LockingScript: c.Lock})
	}
	return tx
}

// Spend: a transaction spending src:vout (a p2pkh output to Key) to lock (nil: Key's p2pkh),
// paying amount.
func (c *Chain) Spend(src *transaction.Transaction, vout uint32, amount uint64, lock *script.Script) *transaction.Transaction {
	c.t.Helper()
	if lock == nil {
		lock = c.Lock
	}
	tx := transaction.NewTransaction()
	unlock, err := p2pkh.Unlock(c.Key, nil)
	if err != nil {
		c.t.Fatal(err)
	}
	tx.AddInput(&transaction.TransactionInput{SourceTXID: src.TxID(), SourceTxOutIndex: vout, SourceTransaction: src, UnlockingScriptTemplate: unlock, SequenceNumber: 0xffffffff})
	tx.AddOutput(&transaction.TransactionOutput{Satoshis: amount, LockingScript: lock})
	if err := tx.Sign(); err != nil {
		c.t.Fatal(err)
	}
	return tx
}

// DemoLock: a tm_demo token's locking script: the push "tm_demo", OP_DROP, then Key's p2pkh
// (skein-overlay src/topic_demo.zig: an output starting <"tm_demo"> OP_DROP with at least 1 sat).
func (c *Chain) DemoLock() *script.Script {
	s := script.NewFromBytes(append([]byte{0x07, 't', 'm', '_', 'd', 'e', 'm', 'o', 0x75}, *c.Lock...))
	return s
}

// BEEF: tx's BEEF (its ancestors back to proven ones, as go-sdk writes it).
func BEEF(t testing.TB, tx *transaction.Transaction) []byte {
	t.Helper()
	b, err := tx.BEEF()
	if err != nil {
		t.Fatal(err)
	}
	return b
}

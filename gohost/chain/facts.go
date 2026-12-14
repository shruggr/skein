// Package chain is the host's half of the chain (plan-chain-module.md; kernel-app section 6: the chain
// is part of the host interface): the chain's checking and stating is the chain module (the SDK's
// chain/src/module.zig, built to its own wasm: gohost/chainwasm), run here (module.go), never in the
// kernel. The kernel reaches it by ONE host function, `chain.check` (Service.Check: a BEEF or a
// rejection → pass or refuse, its whole half kept with the call, riding the write of the step that
// made it). The host keeps the headers in memory, answers the module's reads, turns what the module
// decided into the store's conditions and commits it, and redoes a refused write. What it
// writes the store reports as every save (store.Engine.OnSave): the host's services take it from
// there (gohost/tell; the broadcaster: gohost/broadcast).
//
// THE CHAIN AREA (the store's `c‖x` keys and `c‖m` members). The module makes every fact and block;
// the host commits them in the kernel's events layout:
//
//	v ‖ name ‖ 0x00 ‖ version → a CID (DAG-CBOR, tag 42: the kernel's map value)
//
// version: an 8-byte big-endian counter per fact, from 1; every version kept; the latest is the
// greatest. A fact's value is a CID of any codec — a header block (bitcoin-block), a transaction
// (bitcoin-tx), a dag-cbor record — or a codec's ZERO HASH (its CID with the digest all zero:
// nothing is there now). The facts are the module's (chain/src/facts.zig): chain/header/hash/<hash>,
// chain/header/root/<root>, chain/header/height/<h> (the header block; the zero hash above a
// shorter branch's tip), chain/tip (its record), chain/proof/root/<root>/<txid> (a BUMP record),
// chain/proof/tx/<txid> (the BUMP record proving it on our best chain; the dag-cbor zero hash: its
// proof went stale), chain/spend/<txid>.<vout> (the proven spender; the bitcoin-tx zero hash). The
// host reads a few by name: the heights and the tip (memory's load), a transaction's proof (Proven).
// Beside the facts, the host's own FOLLOW-ON NOTES (`o‖follow‖0‖<tip version>`: the roots a header
// write replaced and took, written with it, deleted with its follow-on).
package chain

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/ipfs/go-cid"
	mh "github.com/multiformats/go-multihash"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/store"
)

// App: the name the chain's facts are under.
const App = "chain"

// TipName: the tip fact.
const TipName = App + "/tip"

// HeightPrefix: every header-at-a-height fact.
const HeightPrefix = App + "/header/height/"

// ProofTxPrefix: every transaction's proof fact.
const ProofTxPrefix = App + "/proof/tx/"

// SpendPrefix: every output's spend fact.
const SpendPrefix = App + "/spend/"

// HeightName: the header fact at a height.
func HeightName(height uint32) string { return fmt.Sprintf("%s%010d", HeightPrefix, height) }

// HashPrefix, RootPrefix: every header's fact by its hash, by its merkle root.
const (
	HashPrefix = App + "/header/hash/"
	RootPrefix = App + "/header/root/"
)

// HashName: a header's fact by its hash.
func HashName(hash chainhash.Hash) string { return HashPrefix + hash.String() }

// RootName: a header's fact by its merkle root.
func RootName(root chainhash.Hash) string { return RootPrefix + root.String() }

// ProofTxName: a transaction's proof fact.
func ProofTxName(txid chainhash.Hash) string { return ProofTxPrefix + txid.String() }

// SpendName: an output's spend fact.
func SpendName(txid chainhash.Hash, vout uint32) string {
	return fmt.Sprintf("%s%s.%d", SpendPrefix, txid, vout)
}

// The owed notes' tag is the chain's own (the facts' keys are the store's: store.FactKey,
// store.FactPrefix, store.ParseFactKey).
const tagOwed = 'o'

// owedPrefix: every follow-on note.
var owedPrefix = []byte{tagOwed, 'f', 'o', 'l', 'l', 'o', 'w', 0}

// owedKey: the follow-on note a header write that moved the tip fact to version v leaves.
func owedKey(v uint64) []byte {
	return binary.BigEndian.AppendUint64(append([]byte(nil), owedPrefix...), v)
}

// succ: the least key after every key with prefix p.
func succ(p []byte) []byte {
	out := append([]byte(nil), p...)
	for i := len(out) - 1; i >= 0; i-- {
		if out[i] < 0xff {
			out[i]++
			return out[:i+1]
		}
	}
	return nil
}

// The CIDs (skein-sdk chain/src/store.zig hashCid: CIDv1, bitcoin-block 0xb0 or bitcoin-tx 0xb1,
// the multihash dbl-sha2-256 of the hash; a merkle node is bitcoin-tx under its hash).
const (
	codecBitcoinBlock = 0xb0
	codecBitcoinTx    = 0xb1
)

func hashCID(codec uint64, h chainhash.Hash) cid.Cid {
	m, err := mh.Encode(h[:], mh.DBL_SHA2_256)
	if err != nil {
		panic(err) // a 32-byte digest always encodes
	}
	return cid.NewCidV1(codec, m)
}

// TxCID: the bitcoin-tx CID of a transaction.
func TxCID(txid chainhash.Hash) cid.Cid { return hashCID(codecBitcoinTx, txid) }

// HeaderCID: the bitcoin-block CID of a header.
func HeaderCID(hash chainhash.Hash) cid.Cid { return hashCID(codecBitcoinBlock, hash) }

// NodeCID: the CID of a merkle node (and of a block's root node) under its hash.
func NodeCID(hash chainhash.Hash) cid.Cid { return hashCID(codecBitcoinTx, hash) }

// The zero hashes (a fact's value saying nothing is there): a codec's CID with the digest all zero.
var (
	ZeroBlock   = hashCID(codecBitcoinBlock, chainhash.Hash{})
	ZeroTx      = hashCID(codecBitcoinTx, chainhash.Hash{})
	ZeroDagCbor = func() cid.Cid {
		m, err := mh.Encode(make([]byte, 32), mh.SHA2_256)
		if err != nil {
			panic(err)
		}
		return cid.NewCidV1(cid.DagCBOR, m)
	}()
)

// IsZero: whether a CID is a zero hash (its digest all zero).
func IsZero(c cid.Cid) bool {
	d, err := mh.Decode(c.Hash())
	return err == nil && bytes.Count(d.Digest, []byte{0}) == len(d.Digest)
}

// Record: one version of a fact as read: its version, its value (a CID) and, when the value is a
// held dag-cbor record (the tip's, a BUMP record), that record's fields; nil for any other value (a
// header block, a transaction, a zero hash).
type Record struct {
	Name    string
	Version uint64
	CID     cid.Cid
	Fields  map[string]any
}

// Text: a text field ("" when absent or not text).
func (r Record) Text(k string) string {
	s, _ := r.Fields[k].(string)
	return s
}

// Uint: an unsigned field.
func (r Record) Uint(k string) (uint64, bool) {
	switch n := r.Fields[k].(type) {
	case int64:
		if n >= 0 {
			return uint64(n), true
		}
	case uint64:
		return n, true
	}
	return 0, false
}

// Link: a link field.
func (r Record) Link(k string) (cid.Cid, bool) {
	c, ok := r.Fields[k].(cid.Cid)
	return c, ok
}

// ErrBadArea: the chain area holds what the module never writes (a fact value not a link, a
// dag-cbor record not held or not a map).
var ErrBadArea = errors.New("chain: the chain area")

// readRecord: version ver of name, its value val (a CID as dag-cbor), read through v; a dag-cbor
// value that is not a zero hash has its record read.
func readRecord(v store.View, name string, ver uint64, val []byte) (*Record, error) {
	x, err := dagcbor.Decode(val)
	if err != nil {
		return nil, fmt.Errorf("%w: %s version %d: %v", ErrBadArea, name, ver, err)
	}
	c, ok := x.(cid.Cid)
	if !ok {
		return nil, fmt.Errorf("%w: %s version %d is not a link", ErrBadArea, name, ver)
	}
	r := &Record{Name: name, Version: ver, CID: c}
	if c.Type() != cid.DagCBOR || IsZero(c) {
		return r, nil
	}
	b, ok, err := v.Get(c.Bytes())
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("%w: the record of %s version %d is not held", ErrBadArea, name, ver)
	}
	if r.Fields, err = dagcbor.Map(b); err != nil {
		return nil, fmt.Errorf("%w: the record of %s version %d: %v", ErrBadArea, name, ver, err)
	}
	return r, nil
}

// latestOf: a fact's latest version through v (nil: none).
func latestOf(v store.View, name string) (*Record, error) {
	p := store.FactPrefix(name, true)
	rows, err := v.Keys(p, succ(p), 1, true)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	n, ver, err := store.ParseFactKey(rows[0].Key)
	if err != nil {
		return nil, err
	}
	return readRecord(v, n, ver, rows[0].Value)
}

// underOf: every fact's latest version under a name prefix through v, in name order.
func underOf(v store.View, prefix string) ([]*Record, error) {
	p := store.FactPrefix(prefix, false)
	rows, err := v.Keys(p, succ(p), 0, false)
	if err != nil {
		return nil, err
	}
	var out []*Record
	for i, row := range rows {
		name, ver, err := store.ParseFactKey(row.Key)
		if err != nil {
			return nil, err
		}
		if i+1 < len(rows) {
			if next, _, err := store.ParseFactKey(rows[i+1].Key); err == nil && next == name {
				continue // the latest is the last of its name
			}
		}
		r, err := readRecord(v, name, ver, row.Value)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, nil
}

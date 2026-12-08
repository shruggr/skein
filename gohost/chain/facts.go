// Package chain is the host's half of the chain (plan-chain-module.md, design-agreed-2026-12-05 as
// revised 2026-12-08): the chain's checking and stating is the chain module in the kernel (the SDK's
// chain/src/module.zig); the host keeps the headers in memory, answers the module's reads, turns what
// the module decided into the store's conditions and commits it, redoes a refused write, fires the
// names written and hands transactions to the broadcaster.
//
// THE CHAIN AREA (the store's `c‖x` keys and `c‖m` members). The module makes every fact and record;
// the host commits them in the kernel's events layout:
//
//	v ‖ name ‖ 0x00 ‖ version → the record's CID (DAG-CBOR, tag 42: the kernel's map value)
//
// version: an 8-byte big-endian counter per fact, from 1; every version kept; the latest is the
// greatest. The facts are the module's (chain/src/facts.zig, plan 5.3.1): chain/header/<h>,
// chain/tip, chain/tx/<txid>, chain/output/<txid>.<vout>, chain/spend/<txid>.<vout>/<spender>,
// chain/proof/<root>/<txid>, chain/proven/<txid>/<root>. The host reads a few by name: the headers
// and the tip (memory's load), a transaction's status (Status, Refill).
//
// One more key space, the follow-on's owed notes (plan Q-C1): a header write puts
//
//	o ‖ "follow" ‖ 0x00 ‖ <the tip fact's new version, 8 bytes> → dag-cbor {replaced, taken: [{height, root}]}
//
// and the follow-on's write deletes it, conditioned on it still holding that value. A start runs the
// follow-on of every note left (a stop between the two writes).
package chain

import (
	"encoding/binary"
	"errors"
	"fmt"
	"strings"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/ipfs/go-cid"
	mh "github.com/multiformats/go-multihash"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/store"
)

// App: the name the chain's facts are under.
const App = "chain"

// TxPrefix: every transaction's status fact.
const TxPrefix = App + "/tx/"

// TipName: the tip fact.
const TipName = App + "/tip"

// HeaderPrefix: every header fact.
const HeaderPrefix = App + "/header/"

// TxName: a transaction's status fact.
func TxName(txid chainhash.Hash) string { return TxPrefix + txid.String() }

// HeaderName: the header fact at a height.
func HeaderName(height uint32) string { return fmt.Sprintf("%s%010d", HeaderPrefix, height) }

// The key layout.
const (
	tagEvents = 'v'
	tagOwed   = 'o'
)

// FactKey: the chain area key of a fact's version.
func FactKey(name string, version uint64) []byte {
	k := make([]byte, 0, 1+len(name)+1+8)
	k = append(k, tagEvents)
	k = append(k, name...)
	k = append(k, 0)
	return binary.BigEndian.AppendUint64(k, version)
}

// factPrefix: the keys of every version of one fact (exact) or of every fact a prefix starts.
func factPrefix(name string, exact bool) []byte {
	k := append([]byte{tagEvents}, name...)
	if exact {
		k = append(k, 0)
	}
	return k
}

// parseFactKey: a fact key's name and version.
func parseFactKey(k []byte) (string, uint64, error) {
	if len(k) < 1+1+8 || k[0] != tagEvents || k[len(k)-9] != 0 {
		return "", 0, fmt.Errorf("chain: not a fact key: %x", k)
	}
	return string(k[1 : len(k)-9]), binary.BigEndian.Uint64(k[len(k)-8:]), nil
}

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

// Record: one version of a fact as read: its version, its record's CID and its fields (the kernel's
// own kind, event and app included).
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
// record not held or not a map).
var ErrBadArea = errors.New("chain: the chain area")

// readRecord: version ver of name, its value val (the record's CID as dag-cbor), read through v.
func readRecord(v store.View, name string, ver uint64, val []byte) (*Record, []byte, error) {
	x, err := dagcbor.Decode(val)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %s version %d: %v", ErrBadArea, name, ver, err)
	}
	c, ok := x.(cid.Cid)
	if !ok {
		return nil, nil, fmt.Errorf("%w: %s version %d is not a link", ErrBadArea, name, ver)
	}
	b, ok, err := v.Get(c.Bytes())
	if err != nil {
		return nil, nil, err
	}
	if !ok {
		return nil, nil, fmt.Errorf("%w: the record of %s version %d is not held", ErrBadArea, name, ver)
	}
	m, err := dagcbor.Map(b)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: the record of %s version %d: %v", ErrBadArea, name, ver, err)
	}
	return &Record{Name: name, Version: ver, CID: c, Fields: m}, b, nil
}

// latestOf: a fact's latest version through v (nil: none), with its record's bytes.
func latestOf(v store.View, name string) (*Record, []byte, error) {
	p := factPrefix(name, true)
	rows, err := v.Keys(p, succ(p), 1, true)
	if err != nil || len(rows) == 0 {
		return nil, nil, err
	}
	n, ver, err := parseFactKey(rows[0].Key)
	if err != nil {
		return nil, nil, err
	}
	return readRecord(v, n, ver, rows[0].Value)
}

// fact: one fact's latest version as read for the module (its record's bytes kept).
type fact struct {
	r   *Record
	rec []byte
}

// underOf: every fact's latest version under a name prefix through v, in name order.
func underOf(v store.View, prefix string) ([]fact, error) {
	p := factPrefix(prefix, false)
	rows, err := v.Keys(p, succ(p), 0, false)
	if err != nil {
		return nil, err
	}
	var out []fact
	for i, row := range rows {
		name, ver, err := parseFactKey(row.Key)
		if err != nil {
			return nil, err
		}
		if i+1 < len(rows) {
			if next, _, err := parseFactKey(rows[i+1].Key); err == nil && next == name {
				continue // the latest is the last of its name
			}
		}
		r, b, err := readRecord(v, name, ver, row.Value)
		if err != nil {
			return nil, err
		}
		out = append(out, fact{r, b})
	}
	return out, nil
}

// tailHash: the hash a name ends with (…/<64 hex>).
func tailHash(name string) (chainhash.Hash, error) {
	i := strings.LastIndexByte(name, '/')
	h, err := chainhash.NewHashFromHex(name[i+1:])
	if err != nil {
		return chainhash.Hash{}, fmt.Errorf("chain: the name %q ends with no hash: %w", name, err)
	}
	return *h, nil
}

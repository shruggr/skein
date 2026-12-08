// Package chain is the chain as a HOST SERVICE (design-agreed-2026-12-05 section 1): headers, merkle
// proofs and transactions prove themselves; the service checks each, writes the chain's state as
// facts in the store's chain area, and fires.
//
// A header write states only header facts and the tip; what it means for transactions (back from mined,
// or mined) is its follow-on, the service's next write. Between the two an instance may read a status
// the follow-on is about to change; that change is a new version of the fact, which wakes it again, and
// its handler brings its data in line (design section 4: a status is never final).
//
// THE FACTS (plan-chain-slice-answers.md "The chain's facts in the store"; names kept from skein-sdk
// chain/src/facts.zig). Each is written in the kernel's events layout in the chain area:
//
//	v ‖ name ‖ 0x00 ‖ version → the record's CID (DAG-CBOR, tag 42: the kernel's map value)
//
// version: an 8-byte big-endian counter per fact, from 1; every version kept; the latest is the
// greatest. The record is a DAG-CBOR block {kind: "event", event: <name>, app: "chain", …fields}:
//
//	chain/header/<height, 10 digits>  {height, hash, header: <bitcoin-block CID>, root}; or {height}:
//	                                   our best chain has no header there (above the tip of a
//	                                   heavier, shorter branch taken)
//	chain/tip                         {height, hash}
//	chain/tx/<txid>                   {status: pending | seen | mined | rejected, height? (mined),
//	                                   reason? (seen: reorged; rejected), by? (rejected)}
//	chain/output/<txid>.<vout>        {state: spent | rolledBack, spentBy}
//	chain/proof/<root>/<txid>         {offset, depth, path: <raw CID of the BUMP>}
//	chain/proven/<txid>/<root>        {height}: the path's own claim of its block's height (read by
//	                                   the service itself: where a transaction is proven)
//
// Hashes are hex in display order. Blocks the chain area holds: each transaction (bitcoin-tx CID,
// its txid), each header (bitcoin-block CID, its hash), each BUMP (raw CID) and each record.
//
// One more key space of the service's own, never read by the kernel: the spends index
//
//	s ‖ txid (32, internal order) ‖ vout (4, big-endian) ‖ spender txid (32) → empty
//
// (every held transaction spending an output).
package chain

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"strconv"
	"strings"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/ipfs/go-cid"
	mh "github.com/multiformats/go-multihash"

	"github.com/shruggr/skein/gohost/dagcbor"
)

// App: the name the chain's facts are under.
const App = "chain"

// Fact names.
func TxName(txid chainhash.Hash) string { return App + "/tx/" + txid.String() }
func OutputName(txid chainhash.Hash, vout uint32) string {
	return App + "/output/" + txid.String() + "." + strconv.FormatUint(uint64(vout), 10)
}
func HeaderName(height uint32) string { return fmt.Sprintf("%s/header/%010d", App, height) }

// TipName: the tip fact.
const TipName = App + "/tip"

func ProofPrefix(root chainhash.Hash) string { return App + "/proof/" + root.String() + "/" }
func ProofName(root, txid chainhash.Hash) string {
	return ProofPrefix(root) + txid.String()
}
func ProvenPrefix(txid chainhash.Hash) string { return App + "/proven/" + txid.String() + "/" }
func ProvenName(txid, root chainhash.Hash) string {
	return ProvenPrefix(txid) + root.String()
}

// TxPrefix: every transaction's status fact.
const TxPrefix = App + "/tx/"

// tailHash: the hash a name ends with (…/<64 hex>).
func tailHash(name string) (chainhash.Hash, error) {
	i := strings.LastIndexByte(name, '/')
	h, err := chainhash.NewHashFromHex(name[i+1:])
	if err != nil {
		return chainhash.Hash{}, fmt.Errorf("chain: the name %q ends with no hash: %w", name, err)
	}
	return *h, nil
}

// The key layout.
const (
	tagEvents = 'v'
	tagSpends = 's'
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

// outpoint: an output's 36 bytes (txid in internal order, vout big-endian).
func outpoint(txid chainhash.Hash, vout uint32) []byte {
	return binary.BigEndian.AppendUint32(append([]byte(nil), txid[:]...), vout)
}

func spendKey(txid chainhash.Hash, vout uint32, spender chainhash.Hash) []byte {
	k := append([]byte{tagSpends}, outpoint(txid, vout)...)
	return append(k, spender[:]...)
}

// The CIDs (skein-sdk chain/src/store.zig hashCid: CIDv1, bitcoin-block 0xb0 or bitcoin-tx 0xb1,
// the multihash dbl-sha2-256 of the hash).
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

var (
	dagPrefix = cid.Prefix{Version: 1, Codec: cid.DagCBOR, MhType: mh.SHA2_256, MhLength: -1}
	rawPrefix = cid.Prefix{Version: 1, Codec: cid.Raw, MhType: mh.SHA2_256, MhLength: -1}
)

func sumCID(p cid.Prefix, data []byte) cid.Cid {
	c, err := p.Sum(data)
	if err != nil {
		panic(err)
	}
	return c
}

// Record: one version of a fact as read: its version, its record's CID and its fields (the kernel's
// own kind, event and app included).
type Record struct {
	Name    string
	Version uint64
	CID     cid.Cid
	Fields  map[string]any
}

func (r Record) text(k string) string {
	s, _ := r.Fields[k].(string)
	return s
}

func (r Record) uint(k string) (uint64, bool) {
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

func (r Record) hash(k string) (chainhash.Hash, bool) {
	h, err := chainhash.NewHashFromHex(r.text(k))
	if err != nil {
		return chainhash.Hash{}, false
	}
	return *h, true
}

// record: a fact's record block and CID.
func record(name string, fields map[string]any) (cid.Cid, []byte) {
	m := map[string]any{"kind": "event", "event": name, "app": App}
	for k, v := range fields {
		m[k] = v
	}
	b := dagcbor.MustEncode(m)
	return sumCID(dagPrefix, b), b
}

// same: two records say the same (every field but the kernel's own: kind, event, app).
func same(a map[string]any, fields map[string]any) bool {
	_, b := record("", fields)
	_, x := record("", strip(a))
	return bytes.Equal(b, x)
}

func strip(m map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range m {
		switch k {
		case "kind", "event", "app":
		default:
			out[k] = v
		}
	}
	return out
}

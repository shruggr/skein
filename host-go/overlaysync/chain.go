package overlaysync

// Reads of an instance's chain state (sync.ts:501-546, moved from image-chain.ts on skein next): the
// chain app's head `chain/state` → its record {kind: "chain-state", maps: {headers, txs, …}}, each map
// a Merkle search tree of nodes [left, [[key, value, right], …]] (the chain app's own MST, walked here,
// not by `index`). Vectors: testdata/overlaysync/chain.json (the Node host's chainHeader/chainHolds
// over a kept home).

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"

	"github.com/shruggr/skein/host-go/cbor"
	"github.com/shruggr/skein/host-go/index"
)

// Header: a header of the chain state's best chain — its hash and merkle root, display hex.
type Header struct{ Hash, Root string }

// ChainHeader: the chain app's best-chain header at height (map `headers`, key the height u32
// big-endian); ok false when the chain state holds none there.
func ChainHeader(g Getter, height uint32) (Header, bool, error) {
	key := binary.BigEndian.AppendUint32(nil, height)
	v, found, err := chainMapGet(g, "headers", key)
	if err != nil || !found {
		return Header{}, false, err
	}
	c, ok := v.(cbor.CID)
	if !ok {
		return Header{}, false, fmt.Errorf("chain state: the header at %d is not a link", height)
	}
	raw, ok, err := g.Get(c)
	if err != nil {
		return Header{}, false, err
	}
	if !ok {
		return Header{}, false, fmt.Errorf("not found: %s", c)
	}
	h := sha256.Sum256(raw)
	h = sha256.Sum256(h[:])
	lo, hi := min(36, len(raw)), min(68, len(raw))
	return Header{Hash: displayHex(h[:]), Root: displayHex(raw[lo:hi])}, true, nil
}

// ChainHolds: whether the chain app's state holds the transaction txid (display hex; map `txs`, key
// the txid in internal byte order).
func ChainHolds(g Getter, txid string) (bool, error) {
	k, _ := hex.DecodeString(txid)
	for i, j := 0, len(k)-1; i < j; i, j = i+1, j-1 {
		k[i], k[j] = k[j], k[i]
	}
	_, found, err := chainMapGet(g, "txs", k)
	return found, err
}

// chainMapGet: one key's value in a map of the chain app's state; found false when there is none
// (no head `chain/state`, its record unreadable or not a chain state, the map empty, the key absent).
// A value present as null is found.
func chainMapGet(g Getter, name string, key []byte) (any, bool, error) {
	state, ok, err := index.Open(g).Head("chain/state")
	if errors.Is(err, index.ErrNoState) {
		return nil, false, nil
	}
	if err != nil || !ok {
		return nil, false, err
	}
	// store.get(state).catch(() => undefined): an absent or unreadable record is no state.
	b, ok, err := g.Get(state)
	if err != nil || !ok {
		return nil, false, nil
	}
	v, err := cbor.Decode(b)
	if err != nil {
		return nil, false, nil
	}
	rec, _ := v.(map[string]any)
	if rec == nil || rec["kind"] != "chain-state" {
		return nil, false, nil
	}
	maps, _ := rec["maps"].(map[string]any)
	node, _ := maps[name].(cbor.CID)
	for node != nil {
		raw, ok, err := g.Get(node)
		if err != nil {
			return nil, false, err
		}
		if !ok {
			return nil, false, fmt.Errorf("not found: %s", node)
		}
		d, err := cbor.Decode(raw)
		if err != nil {
			return nil, false, err
		}
		pair, _ := d.([]any)
		if len(pair) != 2 {
			return nil, false, fmt.Errorf("chain state: %s is not an MST node", node)
		}
		next, _ := pair[0].(cbor.CID)
		es, _ := pair[1].([]any)
		for _, e := range es {
			t, _ := e.([]any)
			if len(t) != 3 {
				return nil, false, fmt.Errorf("chain state: %s has an entry that is not [key, value, right]", node)
			}
			k, _ := t[0].([]byte)
			c := bytes.Compare(k, key)
			if c == 0 {
				return t[1], true, nil
			}
			if c > 0 {
				break
			}
			next, _ = t[2].(cbor.CID)
		}
		node = next
	}
	return nil, false, nil
}

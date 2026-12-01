package p2p

import (
	"fmt"
	"strings"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/peer"
	ma "github.com/multiformats/go-multiaddr"
	mbase "github.com/multiformats/go-multibase"
)

// libp2pKey is p2p.ts libp2pKey: a bsv secp256k1 key as a libp2p private key (the 32-byte scalar). Its peer ID is
// keys.PeerID of its public half (the identity multihash of the protobuf of the compressed point).
func libp2pKey(k *ec.PrivateKey) crypto.PrivKey {
	pk, err := crypto.UnmarshalSecp256k1PrivateKey(k.Serialize())
	if err != nil {
		panic(err) // a valid scalar always unmarshals
	}
	return pk
}

// peerTarget is p2p.ts peerTarget: a peer as Fetch takes it — a peer ID, or a multiaddr ending /p2p/<id>
// (its addresses then known for the dial).
func peerTarget(s string) (peer.AddrInfo, error) {
	if strings.HasPrefix(s, "/") {
		m, err := ma.NewMultiaddr(s)
		if err != nil {
			return peer.AddrInfo{}, fmt.Errorf("not a peer: %s: %w", s, err)
		}
		ai, err := peer.AddrInfoFromP2pAddr(m)
		if err != nil {
			return peer.AddrInfo{}, fmt.Errorf("not a peer: %s: %w", s, err)
		}
		return *ai, nil
	}
	id, err := peer.Decode(s)
	if err != nil {
		return peer.AddrInfo{}, fmt.Errorf("not a peer: %s: %w", s, err)
	}
	return peer.AddrInfo{ID: id}, nil
}

// PeerHost is p2p.ts peerHost (FIXED): the host name a request to `peer` states by default — the peer ID as a
// CIDv1 (libp2p-key) in base36, as @libp2p/http names a peer (no dots: it names no instance, so the node's own
// routing applies). "" for something that is not a peer.
func PeerHost(p string) string {
	ai, err := peerTarget(p)
	if err != nil {
		return ""
	}
	s, err := peer.ToCid(ai.ID).StringOfBase(mbase.Base36)
	if err != nil {
		return ""
	}
	return s
}

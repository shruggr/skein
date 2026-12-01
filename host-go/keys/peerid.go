package keys

import (
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/peer"
)

// PeerID is p2p.ts peerIdOf: the libp2p peer ID of a secp256k1 key — the identity multihash of its
// protobuf public key (type secp256k1, the compressed point), base58btc.
func PeerID(pub *ec.PublicKey) string {
	k, err := crypto.UnmarshalSecp256k1PublicKey(pub.Compressed())
	if err != nil {
		panic(err) // a valid point always unmarshals
	}
	id, err := peer.IDFromPublicKey(k)
	if err != nil {
		panic(err)
	}
	return id.String()
}

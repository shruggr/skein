package p2p

import (
	pubsub "github.com/libp2p/go-libp2p-pubsub"
	pb "github.com/libp2p/go-libp2p-pubsub/pb"
	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/peer"
)

// MessageID is p2p.ts's gossip message ID (FIXED; the Node host's msgIdFn, = @libp2p/gossipsub's StrictSign
// default): the protobuf of the publisher's public key ‖ the seqno as a u64 big-endian. go-libp2p-pubsub's
// default (From ‖ seqno) differs, and a peer whose IDs differ breaks gossip promises with every JS peer (its
// IWANTs answered under another ID): JS's default peer scoring then penalises it. The key is the one the
// publisher's peer ID embeds, else the message's `key` field (msg.from.publicKey ?? msg.key). A message with
// neither (never accepted under StrictSign) gets the library's default.
func MessageID(m *pb.Message) string {
	var pk crypto.PubKey
	if id, err := peer.IDFromBytes(m.GetFrom()); err == nil {
		pk, _ = id.ExtractPublicKey()
	}
	if pk == nil && len(m.GetKey()) > 0 {
		pk, _ = crypto.UnmarshalPublicKey(m.GetKey())
	}
	if pk == nil {
		return pubsub.DefaultMsgIdFn(m)
	}
	k, err := crypto.MarshalPublicKey(pk)
	if err != nil {
		return pubsub.DefaultMsgIdFn(m)
	}
	// JS: BigInt of the seqno bytes, then setBigUint64 (mod 2^64): the last 8 bytes, left-padded.
	var seq [8]byte
	s := m.GetSeqno()
	if len(s) > 8 {
		s = s[len(s)-8:]
	}
	copy(seq[8-len(s):], s)
	return string(k) + string(seq[:])
}

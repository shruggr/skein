package p2p

import (
	"context"
	"encoding/binary"
	"fmt"
	"sync"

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

// seq8 is the seqno as p2p.ts's u64(msg.sequenceNumber): its value mod 2^64, 8 bytes big-endian.
func seq8(s []byte) []byte {
	var out [8]byte
	if len(s) > 8 {
		s = s[len(s)-8:]
	}
	copy(out[8-len(s):], s)
	return out[:]
}

// takes is p2p.ts takes: the topics handle takes — its config's and its apps' liveness topics.
func (h *Host) takes(handle string, hs *handleState) []string {
	return append(append([]string{}, hs.config.Topics...), h.live.topics(handle)...)
}

// resubscribe is p2p.ts resubscribe: subscribe what the handles' configs and liveness take, leave the rest.
func (h *Host) resubscribe(n *node) (added, removed []string) {
	h.mu.Lock()
	var want []string
	for _, handle := range n.order {
		for _, t := range h.takes(handle, n.handles[handle]) {
			if !contains(want, t) {
				want = append(want, t)
			}
		}
	}
	h.mu.Unlock()
	n.subMu.Lock()
	defer n.subMu.Unlock()
	for _, t := range append([]string(nil), n.subOrder...) {
		if !contains(want, t) {
			removed = append(removed, t)
		}
	}
	for _, t := range want {
		if _, ok := n.subs[t]; !ok {
			added = append(added, t)
		}
	}
	for _, t := range removed {
		n.subs[t].Cancel()
		delete(n.subs, t)
		_ = n.ps.UnregisterTopicValidator(t)
		for i, x := range n.subOrder {
			if x == t {
				n.subOrder = append(n.subOrder[:i:i], n.subOrder[i+1:]...)
				break
			}
		}
	}
	for _, t := range added {
		if err := h.subscribe(n, t); err != nil {
			h.say(h.nameOf(n), fmt.Sprintf("libp2p: %s: %s", t, err.Error()))
		}
	}
	return added, removed
}

// joined is the node's handle on topic (Join once; kept while the node runs). Caller holds subMu.
func (n *node) joined(t string) (*pubsub.Topic, error) {
	if x := n.topics[t]; x != nil {
		return x, nil
	}
	x, err := n.ps.Join(t)
	if err != nil {
		return nil, err
	}
	n.topics[t] = x
	return x, nil
}

// subscribe is p2p.ts subscribe: the topic's validator set, the topic subscribed (what arrives is judged by the
// validator; the subscription itself is drained). Caller holds subMu.
func (h *Host) subscribe(n *node, t string) error {
	_ = n.ps.UnregisterTopicValidator(t)
	if err := n.ps.RegisterTopicValidator(t, func(ctx context.Context, _ peer.ID, m *pubsub.Message) pubsub.ValidationResult {
		return h.validate(n, t, m)
	}); err != nil {
		return err
	}
	x, err := n.joined(t)
	if err != nil {
		return err
	}
	sub, err := x.Subscribe()
	if err != nil {
		return err
	}
	n.subs[t] = sub
	n.subOrder = append(n.subOrder, t)
	n.wg.Add(1)
	go func() {
		defer n.wg.Done()
		for {
			if _, err := sub.Next(n.ctx); err != nil {
				return
			}
		}
	}()
	return nil
}

// validate is p2p.ts validate: for every handle on the node that takes the topic, its verdict (liveness's alone for
// a topic only liveness takes; else the front door, after liveness observed it) — Accept if any accepts, Reject
// only if every one rejects, else Ignore. The node's own publish is not judged (gossip does not echo it in Node).
func (h *Host) validate(n *node, topic string, m *pubsub.Message) pubsub.ValidationResult {
	if m.ReceivedFrom == n.h.ID() {
		return pubsub.ValidationAccept
	}
	if m.GetSignature() == nil {
		return pubsub.ValidationReject
	}
	type taker struct {
		handle string
		hs     *handleState
	}
	var takers []taker
	h.mu.Lock()
	for _, handle := range n.order {
		hs := n.handles[handle]
		if contains(hs.config.Topics, topic) || h.live.takes(handle, topic) {
			takers = append(takers, taker{handle, hs})
		}
	}
	h.mu.Unlock()
	if len(takers) == 0 {
		return pubsub.ValidationIgnore
	}
	verdicts := make([]Verdict, len(takers))
	var wg sync.WaitGroup
	for i, tk := range takers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			verdicts[i] = h.validateFor(tk.handle, tk.hs, topic, m)
		}()
	}
	wg.Wait()
	all := true
	for _, v := range verdicts {
		if v == Accept {
			return pubsub.ValidationAccept
		}
		if v != Reject {
			all = false
		}
	}
	if all {
		return pubsub.ValidationReject
	}
	return pubsub.ValidationIgnore
}

// validateFor is p2p.ts validateFor: one handle's verdict.
func (h *Host) validateFor(handle string, hs *handleState, topic string, m *pubsub.Message) (v Verdict) {
	from := m.GetFrom()
	live := ""
	if h.live.takes(handle, topic) {
		live = h.live.observe(handle, topic, m.GetData(), from.String())
	}
	h.mu.Lock()
	configured := contains(hs.config.Topics, topic)
	h.mu.Unlock()
	if !configured {
		switch live {
		case "accept":
			return Accept
		case "reject":
			return Reject
		}
		return Ignore
	}
	if h.o.Inbound == nil {
		return Ignore
	}
	defer func() {
		if r := recover(); r != nil {
			// The host failing is not the message's fault: no penalty.
			h.say(handle, fmt.Sprintf("libp2p: %s: validation failed: %v", topic, r))
			v = Ignore
		}
	}()
	return h.o.Inbound(handle, Inbound{Topic: topic, From: []byte(from), Seqno: binary.BigEndian.Uint64(seq8(m.GetSeqno())), Signature: m.GetSignature(), Body: m.GetData()})
}

// Publish is p2p.ts publish: body on topic from handle's node (signed with its peer key) → how many peers it went
// to (the topic's peers GossipSub knows: flood publish).
func (h *Host) Publish(handle, topic string, body []byte) (int, error) {
	n, err := h.nodeOf(handle)
	if err != nil {
		return 0, err
	}
	n.subMu.Lock()
	t, err := n.joined(topic)
	n.subMu.Unlock()
	if err != nil {
		return 0, err
	}
	recipients := len(t.ListPeers())
	if err := t.Publish(n.ctx, append([]byte(nil), body...)); err != nil {
		return 0, err
	}
	return recipients, nil
}

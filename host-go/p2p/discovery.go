package p2p

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/ipfs/go-cid"
	"github.com/libp2p/go-libp2p/core/peer"
	ma "github.com/multiformats/go-multiaddr"

	"github.com/shruggr/skein/host-go/membership"
)

// dhtOpTimeout is p2p.ts's 20 s per DHT operation (provide, findProviders).
const dhtOpTimeout = 20 * time.Second

// startDiscovery is p2p.ts start's discovery: the first round after 200 ms, then every DiscoveryMs.
func (h *Host) startDiscovery(n *node) {
	n.wg.Add(1)
	go func() {
		defer n.wg.Done()
		first := time.NewTimer(200 * time.Millisecond)
		defer first.Stop()
		select {
		case <-first.C:
			h.round(n)
		case <-n.ctx.Done():
			return
		}
		t := time.NewTicker(time.Duration(h.o.Config.DiscoveryMs) * time.Millisecond)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				h.round(n)
			case <-n.ctx.Done():
				return
			}
		}
	}()
}

// soon is p2p.ts's `setTimeout(discover, 200)` after a topic is added.
func (h *Host) soon(n *node) {
	n.wg.Add(1)
	go func() {
		defer n.wg.Done()
		t := time.NewTimer(200 * time.Millisecond)
		defer t.Stop()
		select {
		case <-t.C:
			h.round(n)
		case <-n.ctx.Done():
		}
	}()
}

func (h *Host) round(n *node) {
	if err := h.discover(n); err != nil && n.ctx.Err() == nil {
		h.say(h.nameOf(n), "libp2p: discovery: "+err.Error())
	}
}

// bootstrapDials is p2p.ts bootstrapDials: the bootstrap addresses to dial now — not self, not a peer connected;
// one that does not parse reported and skipped.
func bootstrapDials(bootstrap []string, self string, connected map[string]bool, bad func(string)) []string {
	out := []string{}
	for _, a := range bootstrap {
		m, err := ma.NewMultiaddr(a)
		if err != nil {
			bad(a)
			continue
		}
		id := ""
		if v, err := m.ValueForProtocol(ma.P_P2P); err == nil {
			id = v
		}
		if id == self || (id != "" && connected[id]) {
			continue
		}
		out = append(out, a)
	}
	return out
}

// discover is p2p.ts discover: the bootstrap peers kept connected; with the DHT on, each subscribed topic
// advertised (provide its TopicCID) and its providers found and dialled (20 s each).
func (h *Host) discover(n *node) error {
	name := h.nameOf(n)
	connected := map[string]bool{}
	for _, p := range n.h.Network().Peers() {
		connected[p.String()] = true
	}
	for _, a := range bootstrapDials(h.o.Config.Bootstrap, n.h.ID().String(), connected, func(b string) { h.say(name, "libp2p: bad bootstrap address "+b) }) {
		m, _ := ma.NewMultiaddr(a)
		ai, err := peer.AddrInfoFromP2pAddr(m)
		if err == nil {
			err = n.h.Connect(n.ctx, *ai)
		}
		if err != nil && n.ctx.Err() == nil {
			h.say(name, fmt.Sprintf("libp2p: bootstrap %s: %s", a, err.Error()))
		}
	}
	if n.dht == nil {
		return nil
	}
	n.subMu.Lock()
	topics := append([]string(nil), n.subOrder...)
	n.subMu.Unlock()
	for _, topic := range topics {
		c, err := cid.Cast(membership.TopicCID(topic))
		if err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(n.ctx, dhtOpTimeout)
		err = n.dht.Provide(ctx, c, true)
		cancel()
		if err != nil && !timedOut(err) && n.ctx.Err() == nil {
			h.say(name, fmt.Sprintf("libp2p: provide %s: %s", topic, err.Error()))
		}
		ctx, cancel = context.WithTimeout(n.ctx, dhtOpTimeout)
		for p := range n.dht.FindProvidersAsync(ctx, c, 0) {
			if p.ID == n.h.ID() || len(n.h.Network().ConnsToPeer(p.ID)) > 0 {
				continue
			}
			if err := n.h.Connect(ctx, p); err != nil && ctx.Err() == nil {
				h.say(name, fmt.Sprintf("libp2p: %s provider %s: %s", topic, p.ID, err.Error()))
			}
		}
		cancel()
		if n.ctx.Err() != nil {
			return nil
		}
	}
	return nil
}

// timedOut is p2p.ts timedOut: a round's 20 s ran out (the next round tries again).
func timedOut(err error) bool {
	return errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)
}

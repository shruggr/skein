package p2p

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/libp2p/go-libp2p"
	dht "github.com/libp2p/go-libp2p-kad-dht"
	pubsub "github.com/libp2p/go-libp2p-pubsub"
	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"
	drouting "github.com/libp2p/go-libp2p/p2p/discovery/routing"
	dutil "github.com/libp2p/go-libp2p/p2p/discovery/util"
	libp2phttp "github.com/libp2p/go-libp2p/p2p/http"
	"github.com/libp2p/go-libp2p/p2p/muxer/yamux"
	"github.com/libp2p/go-libp2p/p2p/security/noise"
	"github.com/libp2p/go-libp2p/p2p/transport/tcp"
)

// SyncProtocol and SyncPath: the libp2phttp protocol a node answers a peer's sync frame on, and its
// path. One frame per request (POST, header X-Topics: <topic>, body one dag-cbor frame); the answer
// one frame (skein-overlay's read row `/<app>/syncFrame`).
const (
	SyncProtocol = protocol.ID("/skein/sync/1")
	SyncPath     = "/skein/sync/"
)

// node: one libp2p host for one peer key (the released host's nodes by key, P2PHost.nodes): the
// instances whose peer key it is, its GossipSub, its channels, its libp2phttp server and client, the
// liveness table of its `-live` channels.
type node struct {
	s   *Service
	key []byte // the peer key, serialized (nodes are kept by key)
	h   host.Host
	ps  *pubsub.PubSub
	web *libp2phttp.Host
	dht *dht.IpfsDHT

	ctx    context.Context
	cancel context.CancelFunc

	mu       sync.Mutex
	handles  map[string]bool
	channels map[string]*channel
	live     map[string]map[string]liveBeat // channel → sender hex → its latest beat
}

// channel: one joined GossipSub topic of a node, and who on the node is on it.
type channel struct {
	t      *pubsub.Topic
	sub    *pubsub.Subscription
	cancel context.CancelFunc
	users  int
}

// liveBeat: a beat kept in the liveness table.
type liveBeat struct {
	Beat
	From peer.ID
	Seen time.Time
}

var portRe = regexp.MustCompile(`/tcp/[0-9]+`)

// anyPort: the addresses with every TCP port the OS's (`/tcp/0`): a further node in this process
// listens on the same interfaces (the released host's fallback for a taken default port, applied to
// every node after the first: one port cannot carry two keys).
func anyPort(addrs []string) []string {
	out := make([]string, len(addrs))
	for i, a := range addrs {
		out[i] = portRe.ReplaceAllString(a, "/tcp/0")
	}
	return out
}

// newNode: a node for the peer key k, listening on listen.
func (s *Service) newNode(k *ec.PrivateKey, listen []string) (*node, error) {
	pk, err := crypto.UnmarshalSecp256k1PrivateKey(k.Serialize())
	if err != nil {
		return nil, err
	}
	h, err := libp2p.New(
		libp2p.Identity(pk),
		libp2p.ListenAddrStrings(listen...),
		libp2p.Transport(tcp.NewTCPTransport),
		libp2p.Security(noise.ID, noise.New),
		libp2p.Muxer(yamux.ID, yamux.DefaultTransport),
		libp2p.Ping(true),
		libp2p.DisableRelay(),
	)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(s.ctx)
	n := &node{s: s, h: h, ctx: ctx, cancel: cancel, handles: map[string]bool{}, channels: map[string]*channel{}, live: map[string]map[string]liveBeat{}}
	if n.ps, err = pubsub.NewGossipSub(ctx, h, pubsub.WithMessageSignaturePolicy(pubsub.StrictSign)); err != nil {
		n.close()
		return nil, err
	}
	if mode, on := dhtMode(s.c.DHT); on {
		if n.dht, err = dht.New(h, dht.Mode(mode), dht.ProtocolPrefix("/skein"),
			dht.V1ProtocolOverride(protocol.ID("/skein/kad/"+s.network+"/1.0.0"))); err != nil {
			n.close()
			return nil, err
		}
	}
	n.web = &libp2phttp.Host{StreamHost: h, ServeMux: http.NewServeMux()}
	n.web.SetHTTPHandlerAtPath(SyncProtocol, SyncPath, http.HandlerFunc(n.answer))
	n.web.SetHTTPHandlerAtPath(FrontProtocol, FrontPath, http.HandlerFunc(n.front)) // H3, web.go
	go n.web.Serve()
	for _, b := range s.c.Bootstrap {
		ai, err := peer.AddrInfoFromString(b)
		if err != nil {
			s.log.Warn("p2p: a bootstrap address", "addr", b, "error", err)
			continue
		}
		go func() {
			if err := h.Connect(ctx, *ai); err != nil && ctx.Err() == nil {
				s.log.Info("p2p: a bootstrap peer not reached", "peer", ai.ID, "error", err)
			}
		}()
	}
	if n.dht != nil {
		go func() {
			if err := n.dht.Bootstrap(ctx); err != nil && ctx.Err() == nil {
				s.log.Warn("p2p: the DHT's bootstrap", "error", err)
			}
		}()
	}
	return n, nil
}

func dhtMode(m string) (dht.ModeOpt, bool) {
	switch m {
	case "client":
		return dht.ModeClient, true
	case "server":
		return dht.ModeServer, true
	case "auto":
		return dht.ModeAuto, true
	}
	return 0, false
}

func (n *node) close() {
	n.cancel()
	n.mu.Lock()
	for name, ch := range n.channels {
		ch.cancel()
		ch.sub.Cancel()
		ch.t.Close()
		delete(n.channels, name)
	}
	n.mu.Unlock()
	if n.web != nil {
		n.web.Close()
	}
	if n.dht != nil {
		n.dht.Close()
	}
	n.h.Close() // GossipSub stops with the node's context
}

// join: the node on the GossipSub topic name (one more user); its messages read by read. With the
// DHT on, the name is advertised and its providers dialled.
func (n *node) join(name string, validate pubsub.ValidatorEx, read func(*pubsub.Message)) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	if ch := n.channels[name]; ch != nil {
		ch.users++
		return nil
	}
	if err := n.ps.RegisterTopicValidator(name, validate); err != nil {
		return err
	}
	t, err := n.ps.Join(name)
	if err != nil {
		n.ps.UnregisterTopicValidator(name)
		return err
	}
	sub, err := t.Subscribe()
	if err != nil {
		t.Close()
		n.ps.UnregisterTopicValidator(name)
		return err
	}
	ctx, cancel := context.WithCancel(n.ctx)
	n.channels[name] = &channel{t: t, sub: sub, cancel: cancel, users: 1}
	go func() {
		for {
			m, err := sub.Next(ctx)
			if err != nil {
				return
			}
			if m.ReceivedFrom == n.h.ID() {
				continue
			}
			read(m)
		}
	}()
	if n.dht != nil {
		go n.rendezvous(ctx, name)
	}
	return nil
}

// rendezvous: the name advertised on the DHT and its providers dialled (go-libp2p's RoutingDiscovery).
func (n *node) rendezvous(ctx context.Context, name string) {
	disc := drouting.NewRoutingDiscovery(n.dht)
	dutil.Advertise(ctx, disc, name)
	for ctx.Err() == nil {
		peers, err := dutil.FindPeers(ctx, disc, name)
		if err == nil {
			for _, p := range peers {
				if p.ID != n.h.ID() && len(p.Addrs) > 0 {
					n.h.Connect(ctx, p)
				}
			}
		}
		select {
		case <-ctx.Done():
		case <-time.After(time.Minute):
		}
	}
}

// leave: one user less on name; the last leaves it.
func (n *node) leave(name string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	ch := n.channels[name]
	if ch == nil {
		return
	}
	if ch.users--; ch.users > 0 {
		return
	}
	ch.cancel()
	ch.sub.Cancel()
	ch.t.Close()
	n.ps.UnregisterTopicValidator(name)
	delete(n.channels, name)
	delete(n.live, name)
}

// publish: data on a joined topic.
func (n *node) publish(ctx context.Context, name string, data []byte) error {
	n.mu.Lock()
	ch := n.channels[name]
	n.mu.Unlock()
	if ch == nil {
		return fmt.Errorf("p2p: not on %s", name)
	}
	return ch.t.Publish(ctx, data)
}

// keep: a beat in the liveness table (the latest per sender).
func (n *node) keep(channel string, b Beat, from peer.ID) {
	n.mu.Lock()
	defer n.mu.Unlock()
	m := n.live[channel]
	if m == nil {
		m = map[string]liveBeat{}
		n.live[channel] = m
	}
	key := fmt.Sprintf("%x", b.Sender)
	if old, ok := m[key]; ok && old.At > b.At {
		return
	}
	m[key] = liveBeat{Beat: b, From: from, Seen: time.Now()}
}

// liveOn: the beats on channel within the window, the stale ones dropped.
func (n *node) liveOn(channel string, window time.Duration) []Live {
	n.mu.Lock()
	defer n.mu.Unlock()
	var out []Live
	for k, b := range n.live[channel] {
		if time.Since(b.Seen) > window {
			delete(n.live[channel], k)
			continue
		}
		out = append(out, Live{Sender: b.Sender, Peer: b.From, Body: b.Body, At: time.UnixMilli(b.At), Seen: b.Seen})
	}
	return out
}

// validateBeat: a `-live` message whose frame does not verify is rejected (the released host's
// liveness tool: a bad beat rejected to GossipSub).
func validateBeat(channel string) pubsub.ValidatorEx {
	return func(ctx context.Context, _ peer.ID, m *pubsub.Message) pubsub.ValidationResult {
		if _, err := readBeat(ctx, channel, m.Data); err != nil {
			return pubsub.ValidationReject
		}
		return pubsub.ValidationAccept
	}
}

// validateAdmit: a message on `<topic>` that is not an `admit` naming topic is rejected.
func validateAdmit(topic string) pubsub.ValidatorEx {
	return func(_ context.Context, _ peer.ID, m *pubsub.Message) pubsub.ValidationResult {
		if _, err := readAdmit(topic, m.Data); err != nil {
			return pubsub.ValidationReject
		}
		return pubsub.ValidationAccept
	}
}

var errNoServer = errors.New("p2p: no instance on this node serves the topic")

func trimLive(channel string) (string, bool) {
	return strings.CutSuffix(channel, LiveSuffix)
}

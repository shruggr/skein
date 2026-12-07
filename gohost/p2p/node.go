package p2p

import (
	"context"
	"fmt"
	"net/http"
	"regexp"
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
	ma "github.com/multiformats/go-multiaddr"
)

// Node: one libp2p host for one peer key (the released host's nodes by key, P2PHost.nodes): the
// instances whose peer key it is, its GossipSub, its channels, its libp2phttp server and client.
type Node struct {
	s   *Service
	key []byte // the peer key, serialized (nodes are kept by key)
	h   host.Host
	ps  *pubsub.PubSub
	web *libp2phttp.Host
	dht *dht.IpfsDHT

	ctx    context.Context
	cancel context.CancelFunc

	handles map[string]bool // the instances whose node it is (NodeFor), under s.mu

	mu       sync.Mutex
	channels map[string]*channel
}

// channel: one joined GossipSub topic of a node, and how many on the node are on it.
type channel struct {
	t      *pubsub.Topic
	sub    *pubsub.Subscription
	cancel context.CancelFunc
	users  int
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
func (s *Service) newNode(k *ec.PrivateKey, listen []string) (*Node, error) {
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
	n := &Node{s: s, h: h, ctx: ctx, cancel: cancel, handles: map[string]bool{}, channels: map[string]*channel{}}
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

func (n *Node) close() {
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

// ID: the node's peer ID.
func (n *Node) ID() peer.ID { return n.h.ID() }

// Addrs: the node's listen addresses.
func (n *Node) Addrs() []ma.Multiaddr { return n.h.Addrs() }

// Join: the node on the GossipSub topic name (one more user); its messages from other peers read by
// read, after validate (registered for the topic). With the DHT on, the name is advertised and its
// providers dialled. A topic joined already: one more user, validate and read of the first kept.
func (n *Node) Join(name string, validate pubsub.ValidatorEx, read func(*pubsub.Message)) error {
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
func (n *Node) rendezvous(ctx context.Context, name string) {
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

// Leave: one user less on name; the last leaves it.
func (n *Node) Leave(name string) {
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
}

// Publish: data on a joined topic.
func (n *Node) Publish(ctx context.Context, name string, data []byte) error {
	n.mu.Lock()
	ch := n.channels[name]
	n.mu.Unlock()
	if ch == nil {
		return fmt.Errorf("p2p: not on %s", name)
	}
	return ch.t.Publish(ctx, data)
}

// Topics: the GossipSub topics the node is on.
func (n *Node) Topics() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	out := make([]string, 0, len(n.channels))
	for name := range n.channels {
		out = append(out, name)
	}
	return out
}

// TopicPeers: the peers the node knows on the GossipSub topic name.
func (n *Node) TopicPeers(name string) []peer.ID { return n.ps.ListPeers(name) }

// Handle: the libp2phttp protocol p answered on the node at path by handler (go-libp2p's
// SetHTTPHandlerAtPath: the path is stripped before handler sees the request).
func (n *Node) Handle(p protocol.ID, path string, handler http.Handler) {
	n.web.SetHTTPHandlerAtPath(p, path, handler)
}

// NamespacedClient: an HTTP client from the node to protocol p of the node server (go-libp2p's
// NamespacedClient: its addresses when this node knows none; the first client to a server reads its
// protocols).
func (n *Node) NamespacedClient(p protocol.ID, server peer.AddrInfo) (http.Client, error) {
	return n.web.NamespacedClient(p, server)
}

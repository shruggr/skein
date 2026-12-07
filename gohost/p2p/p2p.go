// Package p2p is the host's libp2p: one node per PEER KEY (the instance key's child `libp2p:<handle>`,
// keys.PeerKey; the released host's nodes by key), so instances that share a key share a node; and hosts
// sending ordinary requests to each other's instances over libp2phttp (web.go: every node serves the
// host's front for the instances it carries, Client sends to another node's front). It is general: what
// a node joins and publishes on GossipSub, and which protocols beside the front it answers, is the
// product's (the overlay's communication is skein-overlay's package `server/peers`, built on this one;
// plans/skein-next/plan-host-cleanups.md stage 1).
//
//   - A node is made when something asks for one (NodeFor: the node of the instance's peer key, made when
//     none; the first on Listen, every further one on the same interfaces, OS-chosen ports), and at Start
//     on a host with a shared key name (keys.Name): the host's ONE node, which carries every running
//     instance (H6).
//   - A node offers GossipSub (Join, Leave, Publish; with the DHT on, a joined topic is advertised and its
//     providers dialled) and libp2phttp (Handle: a protocol answered on the node; NamespacedClient: a
//     client of another node's protocol).
package p2p

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/libp2p/go-libp2p/core/peer"
	ma "github.com/multiformats/go-multiaddr"

	"github.com/shruggr/skein/gohost/host"
	"github.com/shruggr/skein/gohost/store"
)

// Config of a Service. Listen is required (none: no libp2p, do not make a Service).
type Config struct {
	Listen    []string // multiaddrs the first node listens on; every further node the same interfaces, OS-chosen ports
	Bootstrap []string // peers every node dials (multiaddrs with /p2p/<id>)
	DHT       string   // off (""), client, server, auto: kad-dht with the per-network protocol
	Log       *slog.Logger
}

// Service: see the package comment. Safe for concurrent use.
type Service struct {
	c       Config
	log     *slog.Logger
	network string

	ctx    context.Context
	cancel context.CancelFunc

	mu       sync.Mutex
	h        *host.Host
	closed   bool
	nodes    map[peer.ID]*Node
	byHandle map[string]*Node
	one      *Node // a shared key name (H6): the host's one node, made at Start; nil with a key per instance
}

// New: a Service that does nothing until Start.
func New(c Config) (*Service, error) {
	if len(c.Listen) == 0 {
		return nil, errors.New("p2p: Config.Listen is required")
	}
	for _, a := range c.Listen {
		if _, err := ma.NewMultiaddr(a); err != nil {
			return nil, fmt.Errorf("p2p: listen %q: %w", a, err)
		}
	}
	switch c.DHT {
	case "", "off", "client", "server", "auto":
	default:
		return nil, fmt.Errorf("p2p: DHT %q: want off, client, server or auto", c.DHT)
	}
	log := c.Log
	if log == nil {
		log = slog.Default()
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Service{c: c, log: log, ctx: ctx, cancel: cancel, nodes: map[peer.ID]*Node{}, byHandle: map[string]*Node{}}, nil
}

// Start: the service over the started host h; under a shared key name its one node made now.
func (s *Service) Start(h *host.Host) error {
	if h == nil {
		return errors.New("p2p: no host")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.h != nil {
		return errors.New("p2p: closed or started already")
	}
	s.h, s.network = h, h.Network()
	if h.Keys().Name() != "" {
		// H6: the one node, up from the start, carries every running instance (web.go).
		k, err := h.Keys().PeerKey("")
		if err == nil {
			s.one, err = s.nodeOfKeyLocked(k)
		}
		if err != nil {
			return fmt.Errorf("p2p: the host's one node: %w", err)
		}
	}
	s.log.Info("p2p: started", "nodes", len(s.nodes))
	return nil
}

// Close: every node closed.
func (s *Service) Close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	nodes := s.nodes
	s.nodes, s.byHandle, s.one = map[peer.ID]*Node{}, map[string]*Node{}, nil
	s.mu.Unlock()
	s.cancel()
	for _, n := range nodes {
		n.close()
	}
}

// NodeFor: handle's node, made when none: the node of its peer key (another instance's when they share
// the key), the first node on Listen, every further one on the same interfaces, OS-chosen ports.
func (s *Service) NodeFor(handle string) (*Node, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.h == nil || s.closed {
		return nil, errors.New("p2p: not started, or closed")
	}
	if n := s.byHandle[handle]; n != nil {
		return n, nil
	}
	k, err := s.h.Keys().PeerKey(handle)
	if err != nil {
		return nil, err
	}
	n, err := s.nodeOfKeyLocked(k)
	if err != nil {
		return nil, err
	}
	s.byHandle[handle] = n
	n.handles[handle] = true // read under s.mu (web.go carries)
	return n, nil
}

// nodeOfKeyLocked: the node of peer key k, made when none. Under s.mu.
func (s *Service) nodeOfKeyLocked(k *ec.PrivateKey) (*Node, error) {
	for _, n := range s.nodes {
		if bytes.Equal(n.key, k.Serialize()) {
			return n, nil
		}
	}
	listen := s.c.Listen
	if len(s.nodes) > 0 {
		listen = anyPort(listen)
	}
	n, err := s.newNode(k, listen)
	if err != nil {
		return nil, err
	}
	n.key = k.Serialize()
	s.nodes[n.h.ID()] = n
	s.log.Info("p2p: a node", "peer", n.h.ID(), "addrs", fmt.Sprint(n.h.Addrs()))
	return n, nil
}

// running (H6): whether handle is a running instance of the host: its instance record is there and
// the host has not stopped it.
func (s *Service) running(handle string) bool {
	if s.h.Stopped(handle) {
		return false
	}
	_, ok, err := s.h.Store().Record(store.InstanceKey(handle))
	return err == nil && ok
}

// NodeOf: the node that carries handle now — under a shared key name the host's one node for every
// running instance (H6); else handle's own node, which it has once something asked for it (NodeFor).
func (s *Service) NodeOf(handle string) *Node {
	s.mu.Lock()
	one, n := s.one, s.byHandle[handle]
	s.mu.Unlock()
	if one != nil {
		if s.running(handle) {
			return one
		}
		return nil
	}
	return n
}

// ------------------------------------------------------------------ diagnostics (tests)

// PeerID: the peer ID of the node that carries handle (NodeOf; false: none).
func (s *Service) PeerID(handle string) (peer.ID, bool) {
	n := s.NodeOf(handle)
	if n == nil {
		return "", false
	}
	return n.h.ID(), true
}

// AddrInfo: the ID and addresses of the node that carries handle (NodeOf; false: none).
func (s *Service) AddrInfo(handle string) (peer.AddrInfo, bool) {
	n := s.NodeOf(handle)
	if n == nil {
		return peer.AddrInfo{}, false
	}
	return peer.AddrInfo{ID: n.h.ID(), Addrs: n.h.Addrs()}, true
}

// Connect: the node that carries handle (NodeOf) dialled to ai.
func (s *Service) Connect(ctx context.Context, handle string, ai peer.AddrInfo) error {
	n := s.NodeOf(handle)
	if n == nil {
		return fmt.Errorf("p2p: %s has no node", handle)
	}
	return n.h.Connect(ctx, ai)
}

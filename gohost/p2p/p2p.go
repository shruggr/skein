// Package p2p is the host's libp2p: ONE node per host (plan-host-cleanups.md stage 4), made at Start
// under the host's node key (keys.Keys.NodeKey), carrying every running instance of the host; and hosts
// sending ordinary requests to each other's instances over libp2phttp (web.go: the node serves the host's
// front for every running instance, Client sends to another node's front). It is general: what the node
// joins and publishes on GossipSub, and which protocols beside the front it answers, is the product's (the
// overlay's communication is skein-overlay's package `server/peers`, built on this one; stage 1).
//
// Nothing arriving is admitted on a peer's identity: a request over the front is the front's as over HTTP
// (the kernel checks every signed request), and what a product reads off GossipSub it checks itself.
//
//   - The node listens on Listen, dials Bootstrap, and with the DHT on advertises each joined topic and
//     dials its providers.
//   - It offers GossipSub (Join, Leave, Publish) and libp2phttp (Handle: a protocol answered on the node;
//     NamespacedClient: a client of another node's protocol).
package p2p

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"

	ma "github.com/multiformats/go-multiaddr"

	"github.com/shruggr/skein/gohost/host"
)

// Config of a Service. Listen is required (none: no libp2p, do not make a Service).
type Config struct {
	Listen    []string // multiaddrs the host's node listens on
	Bootstrap []string // peers the node dials (multiaddrs with /p2p/<id>)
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

	mu     sync.Mutex
	h      *host.Host
	closed bool
	node   *Node // the host's node, made at Start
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
	return &Service{c: c, log: log, ctx: ctx, cancel: cancel}, nil
}

// Start: the service over the started host h: the host's node made now, under its node key.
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
	n, err := s.newNode(h.Keys().NodeKey(), s.c.Listen)
	if err != nil {
		return fmt.Errorf("p2p: the host's node: %w", err)
	}
	s.node = n
	s.log.Info("p2p: started", "peer", n.ID(), "addrs", fmt.Sprint(n.Addrs()))
	return nil
}

// Close: the node closed.
func (s *Service) Close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	n := s.node
	s.node = nil
	s.mu.Unlock()
	s.cancel()
	if n != nil {
		n.close()
	}
}

// Node: the host's node; nil before Start and after Close.
func (s *Service) Node() *Node {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.node
}

// running: whether the host runs handle (host.Host.Stopped).
func (s *Service) running(handle string) bool { return !s.h.Stopped(handle) }

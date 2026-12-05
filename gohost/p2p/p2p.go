// Package p2p is the host's peers (plans/skein-next/plan-host-network.md, "ADDENDUM 2026-12-03: N2 as
// settled"): what an overlay instance serves, it says by FACTS; the host follows them and makes it
// happen on the network ("The instance itself should be simple and deterministic. The host makes that
// happen, whatever it is", David 2026-12-03). It decides nothing about a transaction: the instance's
// check and the node's do.
//
//   - It follows each instance's registrations, `<app>/topic/registered/<topic>` and
//     `<app>/lookup/registered/<service>` {active} (skein-overlay 0.29.0), read back from the instance's
//     event index at start (`latest`), then woken by the notices.
//   - A served name puts the instance's libp2p node on the network: one node per PEER KEY (the instance
//     key's child `libp2p:<handle>`, keys.PeerKey; the released host's nodes by key), so instances that
//     share a key share a node. A topic joins two GossipSub topics, `<topic>` (admissions) and
//     `<topic>-live` (its state); a lookup service `<service>-live`.
//   - Every Announce (the host's clock) it publishes each served name's state — the latest
//     `<app>/topic/state/<topic>` (or `<app>/lookup/state/<service>`) fact — on `<name>-live` as a beat
//     signed by the instance's key, and keeps every peer's latest beat per sender within Window in its
//     liveness table (Live; exposing it to apps is a later step).
//   - It follows each instance's admission verdicts `<app>/topic/tx/<txid>` from a marker kept per
//     (instance, app) and publishes each `admitted` one on its `<topic>` as `{kind: "admit", txid,
//     topics}`.
//   - A peer's `admit` is handled before anything reaches the instance: held here → done; else the
//     transaction fetched from the announcer over libp2phttp (one frame `{kind: "tx", topic, txid}`, the
//     topic named in X-Topics), its parents worked out from the transaction and the announcement, then
//     handed to the instance's sync row `/<app>/sync` (unsigned, as any arrival of bytes). A parent
//     mined and not held is block sync's (a later step): logged; the instance's check refuses the child.
//   - A peer's announced topic state that differs from ours starts one sync with it (N3, sync.go): mined
//     history by the overlay's `locator` and `admitted` frames, the unmined tail by its `tail` frame,
//     each transaction we lack fetched with `tx` and handed in at `/<app>/sync`. It is how a host that
//     joined late, was offline, or missed an announcement catches up.
//   - A STOPPED instance (the host's H5 notices `stopped` and `started`) serves nothing: its topics
//     and lookups are left (no join, no beat, no admission announced, no fetch or sync answered or
//     asked for them); its start reads its registrations again.
//   - A peer's fetch is answered by the node: X-Topics names the topic, the instance on this node that
//     serves it answers the frame through its read row `/<app>/syncFrame` (a read of its state).
//   - Every node serves the host's front for the instances it carries over libp2phttp (FrontProtocol,
//     web.go), and Client gives product code an HTTP client to another node's front (H3). On a
//     shared-key host the one node is made at Start and carries every running instance (H6).
//
// Stored (host records): 'a' ‖ handle ‖ 0x00 ‖ app → the announcer's marker (dag-cbor {s, i, thread}).
package p2p

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"
	ma "github.com/multiformats/go-multiaddr"

	"github.com/shruggr/skein/gohost/chain"
	"github.com/shruggr/skein/gohost/host"
	"github.com/shruggr/skein/gohost/pool"
)

// Defaults: the released overlay's beat and liveness window (skein-overlay before 0.29.0,
// topics.zig default_every_ms / default_window_ms), now the host's.
const (
	DefaultAnnounce = 120 * time.Second
	DefaultWindow   = 300 * time.Second
	DefaultPage     = 500
)

// Config of a Service. Listen is required (none: no libp2p, do not make a Service).
type Config struct {
	Listen    []string      // multiaddrs the first node listens on; every further node the same interfaces, OS-chosen ports
	Bootstrap []string      // peers every node dials (multiaddrs with /p2p/<id>)
	DHT       string        // off (""), client, server, auto: kad-dht with the per-network protocol
	Announce  time.Duration // the state's interval; 0 → DefaultAnnounce
	Window    time.Duration // a beat counts this long in the liveness table; 0 → DefaultWindow
	Page      int           // facts per events page; 0 → DefaultPage
	Fetch     time.Duration // a fetch's limit; 0 → 30 s
	Log       *slog.Logger
}

// served: one name an instance's app serves (a topic, or a lookup service).
type served struct {
	handle, app, name string
	lookup            bool
}

func (x served) key() string {
	k := "t"
	if x.lookup {
		k = "l"
	}
	return x.handle + "\x00" + x.app + "\x00" + k + "\x00" + x.name
}

// Live: one peer's latest beat on a name's `-live` channel within the window.
type Live struct {
	Sender []byte  // the instance's identity key
	Peer   peer.ID // the peer that published it
	Body   []byte  // the state (the fact's fields, dag-cbor)
	At     time.Time
	Seen   time.Time
}

// Service: see the package comment. Safe for concurrent use.
type Service struct {
	c       Config
	log     *slog.Logger
	network string

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	wakes chan wakeUp

	mu       sync.Mutex
	h        *host.Host
	closed   bool
	nodes    map[peer.ID]*node
	byHandle map[string]*node
	one      *node // shared-key mode (H6): the host's one node, made at Start; nil with a key per instance
	served   map[string]served
	pending  map[string]*fetching // handle ‖ txid → an announced transaction being fetched
	syncing  map[string]bool      // handle ‖ topic → a sync with a peer under way (N3)
	tried    map[string]string    // handle ‖ topic ‖ peer → the last attempt's key (its beat, our state, our header tip)
	attempts map[string]int       // handle ‖ topic → syncs started

	// Test hooks (nil in use).
	onSynced func(handle, txid string, status int, body []byte)
}

type wakeUp struct {
	handle string
	regs   bool // the registrations
	admits bool // the admission verdicts
}

// New: a Service that does nothing until Start; give its Notices to host.Config.Notices.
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
	if c.Announce <= 0 {
		c.Announce = DefaultAnnounce
	}
	if c.Window <= 0 {
		c.Window = DefaultWindow
	}
	if c.Page <= 0 {
		c.Page = DefaultPage
	}
	if c.Fetch <= 0 {
		c.Fetch = 30 * time.Second
	}
	log := c.Log
	if log == nil {
		log = slog.Default()
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Service{c: c, log: log, ctx: ctx, cancel: cancel, wakes: make(chan wakeUp, 1024),
		nodes: map[peer.ID]*node{}, byHandle: map[string]*node{}, served: map[string]served{}, pending: map[string]*fetching{},
		syncing: map[string]bool{}, tried: map[string]string{}, attempts: map[string]int{}}, nil
}

// Notices: the service's part of the host's one notice sink (host.Config.Notices). A wake-up only:
// an instance's registration fact wakes its registrations, an admission verdict its announcer; a
// `failed` notice both. Never blocks, never calls the pool.
func (s *Service) Notices(handle string, ns []pool.Notice) {
	var w wakeUp
	for _, n := range ns {
		switch n.Op {
		case "failed", host.NoticeStarted:
			w.regs, w.admits = true, true
		case host.NoticeStopped: // H5: off the network
			w.regs = true
		case "emit":
			e, err := chain.DecodeEmit(n.V)
			if err != nil {
				continue
			}
			if strings.Contains(e.Address, "/topic/registered/") || strings.Contains(e.Address, "/lookup/registered/") {
				w.regs = true
			}
			if strings.Contains(e.Address, "/topic/tx/") {
				w.admits = true
			}
		}
	}
	if !w.regs && !w.admits {
		return
	}
	w.handle = handle
	select {
	case s.wakes <- w:
	default:
		s.log.Warn("p2p: the wake-up queue is full; the next tick reads again", "handle", handle)
	}
}

// Start: the service over the started host h: every instance's registrations read, the loops (the
// wake-ups, the announce clock).
func (s *Service) Start(h *host.Host) error {
	if h == nil {
		return errors.New("p2p: no host")
	}
	s.mu.Lock()
	if s.closed || s.h != nil {
		s.mu.Unlock()
		return errors.New("p2p: closed or started already")
	}
	s.h, s.network = h, h.Network()
	if h.Keys().Shared() {
		// H6: the one node, up from the start, carries every running instance (web.go).
		k, err := h.Keys().PeerKey("")
		if err == nil {
			s.one, err = s.nodeOfKeyLocked(k)
		}
		if err != nil {
			s.mu.Unlock()
			return fmt.Errorf("p2p: the host's one node: %w", err)
		}
	}
	s.mu.Unlock()
	ins, err := h.Maker().List()
	if err != nil {
		return err
	}
	for _, in := range ins {
		s.registrations(in.Handle)
		s.announceAdmitted(in.Handle)
	}
	s.wg.Add(2)
	go s.wakeLoop()
	go s.clock()
	s.log.Info("p2p: started", "nodes", len(s.nodes), "served", len(s.served))
	return nil
}

// Close: every loop stopped, every node closed.
func (s *Service) Close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	s.mu.Unlock()
	s.cancel()
	s.wg.Wait()
	s.mu.Lock()
	nodes := s.nodes
	s.nodes, s.byHandle, s.one = map[peer.ID]*node{}, map[string]*node{}, nil
	s.mu.Unlock()
	for _, n := range nodes {
		n.close()
	}
}

func (s *Service) wakeLoop() {
	defer s.wg.Done()
	for {
		select {
		case <-s.ctx.Done():
			return
		case w := <-s.wakes:
			if w.regs {
				s.registrations(w.handle)
			}
			if w.admits {
				s.announceAdmitted(w.handle)
			}
		}
	}
}

// clock: every Announce, every served name's state announced; every tick also reads the
// registrations and verdicts of every node's instances again (a lost wake-up).
func (s *Service) clock() {
	defer s.wg.Done()
	t := time.NewTicker(s.c.Announce)
	defer t.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-t.C:
		}
		s.mu.Lock()
		handles := map[string]bool{}
		for h := range s.byHandle {
			handles[h] = true
		}
		s.mu.Unlock()
		for h := range handles {
			s.registrations(h)
			s.announceAdmitted(h)
		}
		s.announceAll()
	}
}

// ------------------------------------------------------------------ diagnostics (tests)

// PeerID: the peer ID of the node that carries handle (nodeOf; false: none).
func (s *Service) PeerID(handle string) (peer.ID, bool) {
	n := s.nodeOf(handle)
	if n == nil {
		return "", false
	}
	return n.h.ID(), true
}

// AddrInfo: the ID and addresses of the node that carries handle (nodeOf; false: none).
func (s *Service) AddrInfo(handle string) (peer.AddrInfo, bool) {
	n := s.nodeOf(handle)
	if n == nil {
		return peer.AddrInfo{}, false
	}
	return peer.AddrInfo{ID: n.h.ID(), Addrs: n.h.Addrs()}, true
}

// Connect: the node that carries handle (nodeOf) dialled to ai.
func (s *Service) Connect(ctx context.Context, handle string, ai peer.AddrInfo) error {
	n := s.nodeOf(handle)
	if n == nil {
		return fmt.Errorf("p2p: %s has no node", handle)
	}
	return n.h.Connect(ctx, ai)
}

// Joined: the GossipSub topics handle's node is on.
func (s *Service) Joined(handle string) []string {
	s.mu.Lock()
	n := s.byHandle[handle]
	s.mu.Unlock()
	if n == nil {
		return nil
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	var out []string
	for name := range n.channels {
		out = append(out, name)
	}
	return out
}

// TopicPeers: the peers handle's node knows on the GossipSub topic name.
func (s *Service) TopicPeers(handle, name string) []peer.ID {
	s.mu.Lock()
	n := s.byHandle[handle]
	s.mu.Unlock()
	if n == nil {
		return nil
	}
	return n.ps.ListPeers(name)
}

// LiveOn: the liveness table of handle's node for name's `-live` channel (the beats within Window).
func (s *Service) LiveOn(handle, name string) []Live {
	s.mu.Lock()
	n := s.byHandle[handle]
	s.mu.Unlock()
	if n == nil {
		return nil
	}
	return n.liveOn(name+LiveSuffix, s.c.Window)
}

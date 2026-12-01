// Package p2p is the Go host's libp2p (I.15): the port of the Node host's P2PHost (src/host/p2p.ts) and its
// liveness tool (liveness.ts), minus the Teranode tracker's host topics. One go-libp2p node per peer KEY (#160):
// a master-key host derives a key per instance, so a node per instance; a one-key host's instances share one key,
// so one node carries them all. Every node: TCP + WebSocket (WSS with a certificate), noise, yamux, identify,
// ping; GossipSub (StrictSign, the JS message ID: MessageID); the skein Kademlia DHT on
// /skein/kad/<network>/1.0.0 (off | auto | client | server); UPnP, AutoNAT, mDNS, circuit relays as configured;
// and real HTTP on /http/1.1 into the host's ONE handler for the instances the node carries (serve.go), asked
// with net/http over the same protocol (fetch.go). A connection's own proof of its peer is never a sender.
package p2p

import (
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/libp2p/go-libp2p"
	dht "github.com/libp2p/go-libp2p-kad-dht"
	pubsub "github.com/libp2p/go-libp2p-pubsub"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"
	"github.com/libp2p/go-libp2p/p2p/discovery/mdns"
	"github.com/libp2p/go-libp2p/p2p/muxer/yamux"
	"github.com/libp2p/go-libp2p/p2p/security/noise"
	"github.com/libp2p/go-libp2p/p2p/transport/tcp"
	"github.com/libp2p/go-libp2p/p2p/transport/websocket"
	ma "github.com/multiformats/go-multiaddr"
	manet "github.com/multiformats/go-multiaddr/net"

	"github.com/shruggr/skein/host-go/membership"
)

// Inbound is what the host is asked about an inbound topic message (p2p.ts InboundCall): the topic, the
// publisher's peer ID as its multihash bytes, the seqno (Node passes it as u64 big-endian bytes: SeqnoBytes),
// the signature, the body.
type Inbound struct {
	Topic     string
	From      []byte
	Seqno     uint64
	Signature []byte
	Body      []byte
}

// SeqnoBytes is the seqno as Node's InboundCall carries it (p2p.ts u64: 8 bytes big-endian).
func (c Inbound) SeqnoBytes() []byte {
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], c.Seqno)
	return b[:]
}

// Verdict is GossipSub's verdict on a message (p2p.ts InboundAnswer.verdict).
type Verdict int

const (
	Accept Verdict = iota
	Reject
	Ignore
)

// Options is p2p.ts P2POptions, as I.15 writes it.
type Options struct {
	Config Config
	// KeyOf is an instance's peer key (keys.Signer.PeerKey; one-key mode: the shared `libp2p` child for every handle).
	KeyOf func(handle string) *ec.PrivateKey
	// HostKey is the host node's peer key (keys.Signer.HostPeerKey) — required.
	HostKey *ec.PrivateKey
	// Serve is the HTTP handler a node serves on /http/1.1 for the handles it carries now (compose:
	// front.Handler(nodeInterface{handles})). nil: no HTTP.
	Serve func(handles func() []string) http.Handler
	// Inbound is the front door for an inbound topic message (host.Inbound).
	Inbound func(handle string, c Inbound) Verdict
	// Sign signs a beat's preimage as the instance (host.SignBeat); Identity is the instance's identity key (33 bytes).
	Sign     func(handle string, data []byte) ([]byte, error)
	Identity func(handle string) ([]byte, bool)
	// Beat is told each beat newly kept from another peer (router.ts:379).
	Beat func(handle, topic string, b membership.Beat)
	// Beats is where the liveness tool keeps its beats (host.db live_beats); nil: memory only.
	Beats BeatStore
	// Now is the clock (ms); nil: the system's.
	Now func() int64
	// Wrap is an observing transport for outbound requests (compose's test frames/faults); nil none.
	Wrap func(http.RoundTripper) http.RoundTripper
	// Log is where the host's lines go (source, line).
	Log func(source, line string)
}

// handleState is one handle on a node: its config, its beacons' timers (by "<app> <topic>").
type handleState struct {
	config InstanceConfig
	beats  map[string]*beacon
}

// node is one go-libp2p node: the handles on it (in the order they joined), what it subscribes.
type node struct {
	id       string
	h        host.Host
	ps       *pubsub.PubSub
	dht      *dht.IpfsDHT
	mdns     mdns.Service
	srv      *server
	fetch    *fetcher
	isHost   bool
	handles  map[string]*handleState
	order    []string
	subMu    sync.Mutex
	topics   map[string]*pubsub.Topic        // joined (subscribed, or published on)
	subs     map[string]*pubsub.Subscription // subscribed
	subOrder []string                        // the topics subscribed, in the order they were
	ctx      context.Context
	cancel   context.CancelFunc
	wg       sync.WaitGroup
}

func (n *node) handleList() []string { return append([]string(nil), n.order...) }

// Host is p2p.ts P2PHost.
type Host struct {
	o        Options
	mu       sync.Mutex
	nodes    map[string]*node // by peer ID (one per key)
	byHandle map[string]*node
	ids      map[string]string
	keyLocks map[string]*sync.Mutex
	stopped  bool
	hostKey  *ec.PrivateKey
	hostID   string
	live     *liveness
	declares sync.WaitGroup
}

// New is `new P2PHost(o)`: no node yet.
func New(o Options) (*Host, error) {
	if o.HostKey == nil {
		return nil, errors.New("p2p: Options.HostKey is required")
	}
	if o.KeyOf == nil {
		return nil, errors.New("p2p: Options.KeyOf is required")
	}
	if o.Now == nil {
		o.Now = func() int64 { return time.Now().UnixMilli() }
	}
	if o.Config.DiscoveryMs <= 0 {
		o.Config.DiscoveryMs = 30_000
	}
	h := &Host{o: o, nodes: map[string]*node{}, byHandle: map[string]*node{}, ids: map[string]string{}, keyLocks: map[string]*sync.Mutex{},
		hostKey: o.HostKey, hostID: peerIDOf(o.HostKey)}
	h.live = newLiveness(o.Now, o.Beats)
	if o.Beat != nil {
		h.live.kept = func(handle, topic string, b membership.Beat) {
			if b.From != h.PeerID(handle) {
				o.Beat(handle, topic, b)
			}
		}
	}
	return h, nil
}

func (h *Host) say(source, line string) {
	if h.o.Log != nil {
		h.o.Log(source, line)
	}
}

// nameOf is a node's name in a log line: its first handle, else "router" for the host node, else its peer ID.
func (h *Host) nameOf(n *node) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(n.order) > 0 {
		return n.order[0]
	}
	if n.isHost {
		return "router"
	}
	return n.id
}

func peerIDOf(k *ec.PrivateKey) string {
	id, err := peer.IDFromPrivateKey(libp2pKey(k))
	if err != nil {
		panic(err)
	}
	return id.String()
}

// PeerID is p2p.ts peerId: an instance's peer ID, derived whether or not its node runs.
func (h *Host) PeerID(handle string) string {
	h.mu.Lock()
	id, ok := h.ids[handle]
	h.mu.Unlock()
	if ok {
		return id
	}
	id = peerIDOf(h.o.KeyOf(handle))
	h.mu.Lock()
	h.ids[handle] = id
	h.mu.Unlock()
	return id
}

// Addrs is where handle's node listens (each with /p2p/<id>); none without a node.
func (h *Host) Addrs(handle string) []string {
	h.mu.Lock()
	n := h.byHandle[handle]
	h.mu.Unlock()
	if n == nil {
		return []string{}
	}
	return addrsOf(n.h)
}

func addrsOf(hh host.Host) []string {
	out := []string{}
	for _, a := range hh.Addrs() {
		out = append(out, a.String()+"/p2p/"+hh.ID().String())
	}
	return out
}

// HandlesOn is p2p.ts handlesOn: the handles on handle's node, in the order they joined.
func (h *Host) HandlesOn(handle string) []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	if n := h.byHandle[handle]; n != nil {
		return n.handleList()
	}
	return []string{}
}

// NodeCount is how many nodes run (one per key).
func (h *Host) NodeCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.nodes)
}

// Libp2p is handle's go-libp2p node (p2p.ts node()), nil without one: for tests and the host's own reads.
func (h *Host) Libp2p(handle string) host.Host {
	h.mu.Lock()
	defer h.mu.Unlock()
	if n := h.byHandle[handle]; n != nil {
		return n.h
	}
	return nil
}

func (h *Host) keyLock(key string) *sync.Mutex {
	h.mu.Lock()
	defer h.mu.Unlock()
	l := h.keyLocks[key]
	if l == nil {
		l = &sync.Mutex{}
		h.keyLocks[key] = l
	}
	return l
}

// Declare is p2p.ts declare: handle's libp2p config is c — its key's node started (once) with its peer key, its
// topics subscribed; declared again, brought to the new config; nil: the handle leaves its node, which stops with
// its last handle. One at a time per key.
func (h *Host) Declare(handle string, c *InstanceConfig) error {
	h.mu.Lock()
	if h.stopped {
		h.mu.Unlock()
		return nil
	}
	h.declares.Add(1)
	key := ""
	if n := h.byHandle[handle]; n != nil {
		key = n.id
	}
	h.mu.Unlock()
	defer h.declares.Done()
	if key == "" {
		key = h.PeerID(handle)
	}
	l := h.keyLock(key)
	l.Lock()
	defer l.Unlock()
	h.mu.Lock()
	if h.stopped {
		h.mu.Unlock()
		return nil
	}
	if c == nil {
		h.mu.Unlock()
		h.drop(handle)
		return nil
	}
	n := h.byHandle[handle]
	if n == nil {
		n = h.nodes[key]
	}
	h.mu.Unlock()
	if n != nil {
		h.reconfigure(n, handle, *c)
		return nil
	}
	_, err := h.start(key, h.o.KeyOf(handle), handle, c)
	return err
}

// HostNode is p2p.ts hostNode: the host key's node, started (once) with no handles when no instance has started
// it; kept for the embedded header source (later): nothing calls it now.
func (h *Host) HostNode() error {
	h.mu.Lock()
	if h.stopped {
		h.mu.Unlock()
		return errors.New("libp2p: stopped")
	}
	h.declares.Add(1)
	h.mu.Unlock()
	defer h.declares.Done()
	l := h.keyLock(h.hostID)
	l.Lock()
	defer l.Unlock()
	h.mu.Lock()
	if h.stopped {
		h.mu.Unlock()
		return errors.New("libp2p: stopped")
	}
	if n := h.nodes[h.hostID]; n != nil {
		n.isHost = true
		h.mu.Unlock()
		return nil
	}
	h.mu.Unlock()
	n, err := h.start(h.hostID, h.hostKey, "", nil)
	if err != nil {
		return err
	}
	if n == nil {
		return errors.New("libp2p: stopped")
	}
	return nil
}

// reconfigure is p2p.ts reconfigure: handle brought to c on a running node (joining it if new there).
func (h *Host) reconfigure(n *node, handle string, c InstanceConfig) {
	h.mu.Lock()
	hs := n.handles[handle]
	joined := hs == nil
	if joined {
		hs = &handleState{beats: map[string]*beacon{}}
		n.handles[handle] = hs
		n.order = append(n.order, handle)
		h.byHandle[handle] = n
	}
	was := hs.config
	added := minus(c.Topics, was.Topics)
	removed := minus(was.Topics, c.Topics)
	listen := was.Listen
	if joined {
		listen = nil
	}
	hs.config = InstanceConfig{Topics: dedupe(c.Topics), Listen: listen}
	count := len(n.handles)
	h.mu.Unlock()
	if joined && len(c.Listen) > 0 {
		h.say(handle, fmt.Sprintf("libp2p: its listen %s not honoured: its key's node (%s) carries %d instances and listens on %s (#160)",
			strings.Join(c.Listen, " "), n.id, count, orNothing(addrsOf(n.h))))
	}
	if !joined && len(added) == 0 && len(removed) == 0 {
		return
	}
	subAdded, _ := h.resubscribe(n)
	if joined {
		h.say(handle, fmt.Sprintf("libp2p: on the node of its key %s (%d instances); topics %s", n.id, count, listOrNone(c.Topics)))
	} else {
		h.say(handle, fmt.Sprintf("libp2p: topics %s (+%s −%s)", listOrNone(c.Topics), listOrNone(added), listOrNone(removed)))
	}
	if len(added) > 0 || len(subAdded) > 0 {
		h.soon(n)
	}
}

func minus(a, b []string) []string {
	out := []string{}
	for _, x := range a {
		if !contains(b, x) {
			out = append(out, x)
		}
	}
	return out
}

func contains(xs []string, x string) bool {
	for _, y := range xs {
		if y == x {
			return true
		}
	}
	return false
}

func dedupe(xs []string) []string {
	out := []string{}
	for _, x := range xs {
		if !contains(out, x) {
			out = append(out, x)
		}
	}
	return out
}

func listOrNone(xs []string) string {
	if len(xs) == 0 {
		return "none"
	}
	return strings.Join(xs, ", ")
}

func orNothing(xs []string) string {
	if len(xs) == 0 {
		return "(nothing)"
	}
	return strings.Join(xs, " ")
}

// start is p2p.ts start: a node for key (its private key pk), with handle and its config, or the host node.
// nil, nil: the host stopped meanwhile.
func (h *Host) start(key string, pk *ec.PrivateKey, handle string, c *InstanceConfig) (*node, error) {
	cfg := h.o.Config
	n := &node{id: key, handles: map[string]*handleState{}, topics: map[string]*pubsub.Topic{}, subs: map[string]*pubsub.Subscription{}}
	if handle != "" && c != nil {
		n.handles[handle] = &handleState{config: InstanceConfig{Topics: dedupe(c.Topics), Listen: c.Listen}, beats: map[string]*beacon{}}
		n.order = []string{handle}
	}
	n.isHost = key == h.hostID && handle == ""
	listen := cfg.Listen
	if c != nil && len(c.Listen) > 0 {
		listen = c.Listen
	}
	name := handle
	if name == "" {
		name = "router"
	}
	allPrivate := isPrivateAll(append(append([]string{}, cfg.Bootstrap...), listen...))
	hh, err := h.newLibp2p(pk, listen, cfg, allPrivate)
	if err != nil {
		defaulted := (c == nil || len(c.Listen) == 0) && strings.Join(cfg.Listen, " ") == strings.Join(DefaultListen, " ")
		if !defaulted || !strings.Contains(err.Error(), "address already in use") {
			return nil, err
		}
		h.say(name, fmt.Sprintf("libp2p: port %d is taken: listening on an OS-chosen port instead", DefaultPort))
		if hh, err = h.newLibp2p(pk, anyPort(listen), cfg, allPrivate); err != nil {
			return nil, err
		}
	}
	n.h = hh
	n.ctx, n.cancel = context.WithCancel(context.Background())
	if err := h.services(n, cfg, allPrivate); err != nil {
		n.cancel()
		_ = hh.Close()
		return nil, err
	}
	h.mu.Lock()
	if h.stopped {
		h.mu.Unlock()
		h.closeNode(n)
		return nil, nil
	}
	h.nodes[key] = n
	if handle != "" {
		h.byHandle[handle] = n
	}
	h.mu.Unlock()
	if cfg.MDNS {
		n.mdns = mdns.NewMdnsService(hh, "", mdnsNotifee{h: h, n: n})
		if err := n.mdns.Start(); err != nil {
			h.say(name, "libp2p: mDNS: "+err.Error())
		}
	}
	h.resubscribe(n)
	dhts := "DHT off"
	if cfg.DHT != "off" {
		dhts = fmt.Sprintf("DHT %s (%s)", cfg.DHT, SkeinDHTProtocol(cfg.Network))
	}
	upnp := "off"
	if cfg.UPnP {
		upnp = "on"
	}
	dhts += fmt.Sprintf("; UPnP %s; bootstrap %s", upnp, listOrNone(cfg.Bootstrap))
	if handle != "" && c != nil {
		h.say(handle, fmt.Sprintf("libp2p: peer %s listening on %s; topics %s; HTTP on %s; %s", key, orNothing(addrsOf(hh)), listOrNone(c.Topics), HTTPProtocol, dhts))
	} else {
		h.say("router", fmt.Sprintf("libp2p: the host node, peer %s listening on %s; %s", key, orNothing(addrsOf(hh)), dhts))
	}
	h.startDiscovery(n)
	return n, nil
}

// newLibp2p makes the go-libp2p node: the key, the listens (a relay's circuit through AutoRelay), TCP + WS
// (WSS with the certificate), noise, yamux, identify, ping; UPnP; AutoNAT's service when UPnP or the DHT may serve.
func (h *Host) newLibp2p(pk *ec.PrivateKey, listen []string, cfg Config, allPrivate bool) (host.Host, error) {
	ws := []any{}
	if cfg.TLSCert != "" && cfg.TLSKey != "" {
		cert, err := tls.X509KeyPair([]byte(cfg.TLSCert), []byte(cfg.TLSKey))
		if err != nil {
			return nil, err
		}
		ws = append(ws, websocket.WithTLSConfig(&tls.Config{Certificates: []tls.Certificate{cert}}))
		listen = wssListens(listen)
	}
	opts := []libp2p.Option{
		libp2p.Identity(libp2pKey(pk)),
		libp2p.ListenAddrStrings(listen...),
		libp2p.Transport(tcp.NewTCPTransport),
		libp2p.Transport(websocket.New, ws...),
		libp2p.Security(noise.ID, noise.New),
		libp2p.Muxer(yamux.ID, yamux.DefaultTransport),
		libp2p.Ping(true),
	}
	if len(cfg.Relays) > 0 {
		var relays []peer.AddrInfo
		for _, r := range cfg.Relays {
			if ai, err := peer.AddrInfoFromString(strings.TrimRight(r, "/")); err == nil {
				relays = append(relays, *ai)
			}
		}
		opts = append(opts, libp2p.EnableRelay(), libp2p.EnableAutoRelayWithStaticRelays(relays))
	} else {
		opts = append(opts, libp2p.DisableRelay())
	}
	if cfg.UPnP {
		opts = append(opts, libp2p.NATPortMap())
	}
	if cfg.UPnP || cfg.DHT == "auto" || cfg.DHT == "server" {
		opts = append(opts, libp2p.EnableNATService())
	}
	_ = allPrivate
	return libp2p.New(opts...)
}

// wssListens: with a certificate the WebSocket listeners serve TLS (p2p.ts: webSockets({https})).
func wssListens(listen []string) []string {
	out := make([]string, len(listen))
	for i, a := range listen {
		if strings.HasSuffix(a, "/ws") && !strings.HasSuffix(a, "/tls/ws") {
			a = strings.TrimSuffix(a, "/ws") + "/tls/ws"
		}
		out[i] = a
	}
	return out
}

// services starts the node's pubsub, DHT and HTTP.
func (h *Host) services(n *node, cfg Config, allPrivate bool) error {
	ps, err := pubsub.NewGossipSub(n.ctx, n.h,
		pubsub.WithMessageSignaturePolicy(pubsub.StrictSign),
		pubsub.WithMessageIdFn(MessageID),
	)
	if err != nil {
		return err
	}
	n.ps = ps
	if cfg.DHT != "off" {
		mode := dht.ModeAuto
		switch cfg.DHT {
		case "client":
			mode = dht.ModeClient
		case "server":
			mode = dht.ModeServer
		}
		opts := []dht.Option{dht.Mode(mode), dht.ProtocolPrefix("/skein"), dht.V1ProtocolOverride(protocol.ID(SkeinDHTProtocol(cfg.Network)))}
		if !allPrivate {
			opts = append(opts, dht.AddressFilter(publicOnly))
		}
		d, err := dht.New(n.h, opts...)
		if err != nil {
			return err
		}
		n.dht = d
	}
	n.fetch = newFetcher(n.h, h.o.Wrap)
	if h.o.Serve != nil {
		srv, err := serveHTTPWith(n.ctx, n.h, wellKnown(h.o.Serve(func() []string {
			h.mu.Lock()
			defer h.mu.Unlock()
			return n.handleList()
		})))
		if err != nil {
			return err
		}
		n.srv = srv
	}
	return nil
}

// publicOnly is p2p.ts removePrivateAddressesMapper: a peer's private addresses dropped (not on a dev network).
func publicOnly(addrs []ma.Multiaddr) []ma.Multiaddr {
	out := []ma.Multiaddr{}
	for _, a := range addrs {
		if manet.IsPublicAddr(a) {
			out = append(out, a)
		}
	}
	return out
}

// isPrivateAll is p2p.ts's privateDev: every address (bootstrap and listen) private — one that does not parse counts as private.
func isPrivateAll(xs []string) bool {
	for _, a := range xs {
		m, err := ma.NewMultiaddr(a)
		if err != nil {
			continue
		}
		if !isPrivateAddr(m) {
			return false
		}
	}
	return true
}

// isPrivateAddr is p2p.ts isPrivateAddr: a `localhost` name (any dns component); else @libp2p/utils isPrivate —
// the first component an IP in a private range (private-ip.js), anything else not private.
func isPrivateAddr(m ma.Multiaddr) bool {
	for _, c := range m {
		if strings.HasPrefix(c.Protocol().Name, "dns") {
			v := c.Value()
			return v == "localhost" || strings.HasSuffix(v, ".localhost")
		}
	}
	if len(m) == 0 {
		return false
	}
	switch m[0].Protocol().Code {
	case ma.P_IP4, ma.P_IP6:
		return privateIP(m[0].Value())
	}
	return false
}

// privateRanges is @libp2p/utils private-ip.js PRIVATE_IP_RANGES.
var privateRanges = func() []*net.IPNet {
	var out []*net.IPNet
	for _, r := range []string{"0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8", "169.254.0.0/16", "172.16.0.0/12", "192.0.0.0/24",
		"192.0.0.0/29", "192.0.0.8/32", "192.0.0.9/32", "192.0.0.10/32", "192.0.0.170/32", "192.0.0.171/32", "192.0.2.0/24", "192.31.196.0/24",
		"192.52.193.0/24", "192.88.99.0/24", "192.168.0.0/16", "192.175.48.0/24", "198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24",
		"240.0.0.0/4", "255.255.255.255/32"} {
		_, n, _ := net.ParseCIDR(r)
		out = append(out, n)
	}
	return out
}()

func ipv4Private(s string) bool {
	ip := net.ParseIP(s).To4()
	if ip == nil {
		return false
	}
	for _, r := range privateRanges {
		if r.Contains(ip) {
			return true
		}
	}
	return false
}

var (
	v4Mapped   = regexp.MustCompile(`^::ffff:([0-9a-fA-F]{1,4}):([0-9a-fA-F]{1,4})$`)
	v4Embedded = regexp.MustCompile(`^::ffff:([0-9]{1,3})\.([0-9]{1,3})\.([0-9]{1,3})\.([0-9]{1,3})$`)
	v6Private  = []*regexp.Regexp{
		regexp.MustCompile(`^::$`), regexp.MustCompile(`^::1$`),
		regexp.MustCompile(`^64:ff9b::([0-9]{1,3})\.([0-9]{1,3})\.([0-9]{1,3})\.([0-9]{1,3})$`),
		regexp.MustCompile(`^100::([0-9a-fA-F]{0,4}):?([0-9a-fA-F]{0,4}):?([0-9a-fA-F]{0,4}):?([0-9a-fA-F]{0,4})$`),
		regexp.MustCompile(`^2001::([0-9a-fA-F]{0,4}):?([0-9a-fA-F]{0,4}):?([0-9a-fA-F]{0,4}):?([0-9a-fA-F]{0,4}):?([0-9a-fA-F]{0,4}):?([0-9a-fA-F]{0,4})$`),
		regexp.MustCompile(`^2001:2[0-9a-fA-F]:([0-9a-fA-F]{0,4}):?([0-9a-fA-F]{0,4}):?([0-9a-fA-F]{0,4}):?([0-9a-fA-F]{0,4}):?([0-9a-fA-F]{0,4}):?([0-9a-fA-F]{0,4})$`),
		regexp.MustCompile(`^2001:db8:([0-9a-fA-F]{0,4}):?([0-9a-fA-F]{0,4}):?([0-9a-fA-F]{0,4}):?([0-9a-fA-F]{0,4}):?([0-9a-fA-F]{0,4}):?([0-9a-fA-F]{0,4})$`),
		regexp.MustCompile(`^2002:([0-9a-fA-F]{0,4}):?([0-9a-fA-F]{0,4}):?([0-9a-fA-F]{0,4}):?([0-9a-fA-F]{0,4}):?([0-9a-fA-F]{0,4}):?([0-9a-fA-F]{0,4}):?([0-9a-fA-F]{0,4})$`),
		regexp.MustCompile(`(?i)^f[c-d]([0-9a-fA-F]{2,2}):`), regexp.MustCompile(`(?i)^fe[8-9a-bA-B][0-9a-fA-F]:`), regexp.MustCompile(`(?i)^ff([0-9a-fA-F]{2,2}):`),
	}
)

// privateIP is private-ip.js isPrivateIp (undefined there: not private).
func privateIP(s string) bool {
	if ip := net.ParseIP(s); ip != nil && ip.To4() != nil && !strings.Contains(s, ":") {
		return ipv4Private(s)
	}
	if m := v4Mapped.FindStringSubmatch(s); m != nil {
		hi, lo := fmt.Sprintf("%04s", m[1]), fmt.Sprintf("%04s", m[2])
		var a, b, c, d int
		fmt.Sscanf(hi[:2]+" "+hi[2:]+" "+lo[:2]+" "+lo[2:], "%x %x %x %x", &a, &b, &c, &d)
		return ipv4Private(fmt.Sprintf("%d.%d.%d.%d", a, b, c, d))
	}
	if v4Embedded.MatchString(s) {
		return ipv4Private(s[strings.LastIndex(s, ":")+1:])
	}
	if net.ParseIP(s) != nil {
		for _, re := range v6Private {
			if re.MatchString(s) {
				return true
			}
		}
	}
	return false
}

type mdnsNotifee struct {
	h *Host
	n *node
}

// HandlePeerFound is p2p.ts's mDNS peer:discovery listener: the peer dialled, a failure one line.
func (m mdnsNotifee) HandlePeerFound(ai peer.AddrInfo) {
	if ai.ID == m.n.h.ID() {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(m.n.ctx, connectTimeout)
		defer cancel()
		if err := m.n.h.Connect(ctx, ai); err != nil {
			m.h.say(m.h.nameOf(m.n), fmt.Sprintf("libp2p: mDNS peer %s: %s", ai.ID, err.Error()))
		}
	}()
}

// nodeOf is p2p.ts nodeOf: handle's node, or Node's error.
func (h *Host) nodeOf(handle string) (*node, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if n := h.byHandle[handle]; n != nil {
		return n, nil
	}
	return nil, errors.New("this instance has no libp2p node (its config names no libp2p)")
}

// Fetch is p2p.ts fetch: an ordinary HTTP request to peer (a peer ID, or a multiaddr ending /p2p/<id>) from
// handle's node. A path-only URL goes to http://<PeerHost(peer)>/…; a whole URL states its own host. Every
// failure is this call's error (or its body's), never the process's.
func (h *Host) Fetch(ctx context.Context, handle, p string, req *http.Request) (*http.Response, error) {
	n, err := h.nodeOf(handle)
	if err != nil {
		return nil, err
	}
	return n.fetch.fetch(ctx, p, req)
}

// Connect is p2p.ts connect: dial peer from handle's node, at addrs when given (each gets /p2p/<peer> when it has
// none), else as the peer store knows it; 15 s.
func (h *Host) Connect(ctx context.Context, handle, p string, addrs []string) error {
	n, err := h.nodeOf(handle)
	if err != nil {
		return err
	}
	id, err := peer.Decode(p)
	if err != nil {
		return err
	}
	if len(n.h.Network().ConnsToPeer(id)) > 0 {
		return nil
	}
	ai := peer.AddrInfo{ID: id}
	for _, a := range addrs {
		m, err := ma.NewMultiaddr(a)
		if err != nil {
			continue
		}
		if x, err := peer.AddrInfoFromP2pAddr(m); err == nil {
			ai.Addrs = append(ai.Addrs, x.Addrs...)
		} else {
			ai.Addrs = append(ai.Addrs, m)
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	return n.h.Connect(ctx, ai)
}

// Subscribers is p2p.ts subscribers: the peers handle's node knows subscribe topic (GossipSub's view).
func (h *Host) Subscribers(handle, topic string) []string {
	h.mu.Lock()
	n := h.byHandle[handle]
	h.mu.Unlock()
	out := []string{}
	if n == nil {
		return out
	}
	for _, p := range n.ps.ListPeers(topic) {
		out = append(out, p.String())
	}
	return out
}

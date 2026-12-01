package compose

// The libp2p host and the overlay sync, composed into the host (package GHW; plan-go-host-g3-g5.md I.17/I.18): the
// Node router's construction of its P2PHost and OverlaySync (src/host/router.ts:365-416) with every option the
// router passes, here the host's exported methods:
//   - each node serves the ONE HTTP handler on /http/1.1, for the instances it carries (front.Handler(node));
//   - inbound gossip → host.Inbound; a beat kept → host.OnBeat; the beat's signature host.SignBeat; the beats kept
//     in host.db (live_beats);
//   - the sync's reads of our overlay host.OverlayRead, its deliveries host.SubmitBeef(/<app>/sync), its proofs
//     host.OfferProof, the chain state read from the instance's set read only, its requests POST /<app>/syncFrame
//     over p2p's Fetch (overlaysync.PeerRequest).
// Config.P2P nil (SKEIN_LIBP2P=off; and every composition built without FromVars that leaves it nil): no libp2p
// host, no sync — the host exactly as built for G1/G2.

import (
	"context"
	"errors"
	"net/http"
	"net/url"

	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/shruggr/skein/host-go/front"
	"github.com/shruggr/skein/host-go/host"
	"github.com/shruggr/skein/host-go/membership"
	"github.com/shruggr/skein/host-go/overlaysync"
	"github.com/shruggr/skein/host-go/p2p"
)

// The meetings of the wiring (I.18).
var (
	_ host.P2P             = p2pAdapter{}
	_ host.Sync            = (*overlaysync.Sync)(nil)
	_ overlaysync.Fetcher  = (*Host)(nil)
	_ front.Interface      = nodeInterface(nil)
	_ overlaysync.Getter   = getter(nil)
)

// nodeInterface: the instances a node carries now (front.Interface).
type nodeInterface func() []string

func (n nodeInterface) Handles() []string { return n() }

type getter = overlaysync.Getter

// p2pAdapter is *p2p.Host as host.P2P (host.NodeConfig → p2p.InstanceConfig; whether a handle has a node; the
// addresses a node's peer store knows for a peer — p2p.ts node() and peerAddrs).
type p2pAdapter struct{ h *p2p.Host }

func (a p2pAdapter) Declare(handle string, c *host.NodeConfig) error {
	if c == nil {
		return a.h.Declare(handle, nil)
	}
	return a.h.Declare(handle, &p2p.InstanceConfig{Topics: c.Topics, Listen: c.Listen})
}
func (a p2pAdapter) Beacons(handle string, b []membership.Beacon)   { a.h.Beacons(handle, b) }
func (a p2pAdapter) Liveness(handle string, l []membership.Live)    { a.h.Liveness(handle, l) }
func (a p2pAdapter) Publish(handle, topic string, body []byte) (int, error) {
	return a.h.Publish(handle, topic, body)
}
func (a p2pAdapter) PeerID(handle string) string { return a.h.PeerID(handle) }
func (a p2pAdapter) Connect(ctx context.Context, handle, p string, addrs []string) error {
	return a.h.Connect(ctx, handle, p, addrs)
}
func (a p2pAdapter) HasNode(handle string) bool { return a.h.Libp2p(handle) != nil }

// PeerAddrs is p2p.ts peerAddrs: the multiaddrs handle's node's peer store holds for p (none without a node, or
// for a peer it does not know).
func (a p2pAdapter) PeerAddrs(handle, p string) []string {
	n := a.h.Libp2p(handle)
	out := []string{}
	if n == nil {
		return out
	}
	id, err := peer.Decode(p)
	if err != nil {
		return out
	}
	for _, x := range n.Peerstore().Addrs(id) {
		out = append(out, x.String())
	}
	return out
}

// openP2P makes the libp2p host and the sync over the manager h.Host made after it (the closures reach it then;
// nothing calls them before Serve).
func (h *Host) openP2P(c Config) (host.P2P, host.Sync, error) {
	if c.P2P == nil {
		return nil, nil, nil
	}
	var now func() int64
	if c.Now != nil {
		now = func() int64 { s := c.Now(); return s[0]*1000 + s[1]/1_000_000 }
	}
	wrap := c.Wrap
	if c.TestControl {
		h.tap = newTap()
		wrap = h.tap.wrap(c.Wrap)
	}
	ph, err := p2p.New(p2p.Options{
		Config:  *c.P2P,
		KeyOf:   c.Keys.PeerKey,
		HostKey: c.Keys.HostPeerKey(),
		// 2026-11-30: each node serves the router's one HTTP handler on /http/1.1, for the instances it carries.
		Serve: func(handles func() []string) http.Handler { return h.Front.Handler(nodeInterface(handles)) },
		Inbound: func(handle string, in p2p.Inbound) p2p.Verdict {
			return p2p.Verdict(h.Host.Inbound(handle, in.Topic, in.From, in.Body))
		},
		Sign:     func(handle string, data []byte) ([]byte, error) { return h.Host.SignBeat(handle, data) },
		Identity: func(handle string) ([]byte, bool) { return h.Host.Identity(handle) },
		Beat:     func(handle, topic string, b membership.Beat) { h.Host.OnBeat(handle, topic, b) },
		Beats:    h.DB,
		Now:      now,
		Wrap:     wrap,
		Log:      c.Log,
	})
	if err != nil {
		return nil, nil, err
	}
	h.P2P = ph
	h.Sync = overlaysync.New(overlaysync.Options{
		OverlayOf: func(handle, liveTopic string) (string, bool) { return h.Host.OverlayOf(handle, liveTopic) },
		Local:     func(ctx context.Context, handle, app, fn string, q url.Values) ([]byte, error) { return h.Host.OverlayRead(ctx, handle, app, fn, q) },
		OwnBeat:   func(handle, liveTopic string) ([]byte, bool) { return h.Host.OwnBeat(handle, liveTopic) },
		// SPEC 8 [P]: a BEEF the host fetched from a peer goes to the overlay's sync row as plain BEEF, no signature.
		Submit: func(handle, app string, beef []byte) (string, string, string) {
			v := h.Host.SubmitBeef(handle, overlaysync.SyncPath(app), beef)
			return v.Verdict, v.Reason, v.Code
		},
		Read: func(handle string) (overlaysync.Getter, error) {
			row, ok := h.Host.Row(handle)
			if !ok || row.Store != c.Store {
				return nil, nil
			}
			return h.Store.Set(handle, true)
		},
		Proof: func(handle, txid string, path []byte) error {
			_, err := h.Host.OfferProof(handle, overlaysync.ProofRecord(txid, path))
			return err
		},
		// The peer's overlay's sync read row (/<app>/syncFrame), asked by an ordinary HTTP request over a direct
		// connection: unsigned, its topic in X-Topics (overlaysync.PeerRequest).
		Request: overlaysync.PeerRequest(h),
		Beats:   ph.Live,
		Self:    ph.PeerID,
		Log:     c.Log,
	})
	return p2pAdapter{ph}, h.Sync, nil
}

// Fetch is p2p's Fetch as the host's own outbound requests make it (the sync's frames, the test op p2p-fetch): the
// request marked with its handle and peer (what the test ops' recording transport names), then p2p.Host.Fetch.
func (h *Host) Fetch(ctx context.Context, handle, p string, req *http.Request) (*http.Response, error) {
	if h.P2P == nil {
		return nil, errNoLibp2p
	}
	ctx = context.WithValue(ctx, fetchKey{}, fetchTag{handle: handle, peer: p})
	return h.P2P.Fetch(ctx, handle, p, req.WithContext(ctx))
}

// errNoLibp2p: this host runs no libp2p (Config.P2P nil).
var errNoLibp2p = errors.New("this host runs no libp2p (SKEIN_LIBP2P=off)")

type fetchKey struct{}

type fetchTag struct{ handle, peer string }

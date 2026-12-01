// Package host is the instance manager: the port of the Node host's Router minus its HTTP half
// (src/host/router.ts:270-1661 without the libp2p/sync parts), providers.ts (Emits) and wasm-kernel.ts
// WasmHost (the host chain's one holder, the `recent` run dedupe). plan-go-host-g1-g2.md I.11.
//
// What it holds: host.db (hostdb), the host's one store engine (every instance a set of it, the host
// chain the set store.ChainSet), each loaded instance's machine, the order of the host's own arrivals per
// instance (Serial), the `answered` notices (door.Answers), the holder map, the early proofs, the fuel
// ledger, the chain pointer events; with a libp2p host (P2P) the instances' nodes declared from their apps'
// membership, the gossip announcements and their catch-up, and the overlay sync fed (Sync) — p2p.go. What it
// does not: HTTP (GH6's front), the broadcaster and the header sources (GH7, behind Broadcaster and
// TakeHeaders), the libp2p nodes themselves (GH8's p2p, behind P2P).
package host

import (
	"context"
	"io"

	"github.com/shruggr/skein/host-go/door"
	"github.com/shruggr/skein/host-go/hostdb"
	"github.com/shruggr/skein/host-go/images"
	"github.com/shruggr/skein/host-go/kernel"
	"github.com/shruggr/skein/host-go/keys"
	"github.com/shruggr/skein/host-go/machine"
	"github.com/shruggr/skein/host-go/membership"
	"github.com/shruggr/skein/host-go/store"
)

// Options configure a Host (RouterOptions, router.ts:92-193, the parts the instance manager reads).
type Options struct {
	DB    *hostdb.DB
	Store store.Engine // the host's one engine; Spec is what instances.store records for a new instance
	Spec  string       // "sqlite:<abs path>" | "pebble:<abs dir>" (Node: "sqlite:<path>", router.ts:1336-1341)

	Kernel *kernel.Engine
	Keys   *keys.Signer
	Images images.Resolver

	Network     string            // SKEIN_NETWORK (main|test|regtest; cli.ts:232-237)
	Defaults    map[string]string // a new genesis's defaults (RouterOptions.genesis.defaults)
	FuelPerStep string            // SKEIN_FUEL_PER_STEP (an override)
	StatusGrant bool              // misfit 2: write chain.status for the status key at creation (default true in skein-host)

	Origin, InstanceOrigin string // router.ts:441-478 templates ({port}, {handle})
	Port                   int
	RootInstance           string // SKEIN_ROOT_INSTANCE

	IdleMs   int64 // 0 = never
	LedgerMs int64 // 0 = 5000

	Now  func() machine.Stamp // NEW (Node: RouterOptions.now, router.ts:146-147); nil = wall clock
	Rand io.Reader            // NEW: the signed scheme's nonces, the wallets' IVs; nil = crypto/rand
	Log  func(source, line string)

	Broadcast     Broadcaster                                                        // nil: a broadcast event dropped with Node's line (providers.ts:60)
	Followers     Followers                                                          // the event streams (GH6 `events.Streams`); nil: none
	P2P           P2P                                                                // the libp2p host (subscriptions, beacons, liveness, announcements); nil: none
	Sync          Sync                                                               // the overlay sync (GH9); nil: none (Node: only with a libp2p host)
	TopicResolver func(name string, enabled func(handle string) bool) (string, bool) // misfit 1: nil = host-held topics only
}

// Broadcaster is what the host asks of a broadcaster (GH7's `broadcast.Broadcaster` satisfies it
// structurally).
type Broadcaster interface {
	Enqueue(handle string, tx, beef []byte) (txid string, queued bool)
	Taken(ctx context.Context, txid string) (taken bool, reason string, ok bool) // ok false: ctx done
	Callback(headers map[string]string, body []byte) door.HTTPAnswer
	Idle(ctx context.Context) error
	Busy() bool
}

// Followers are the event streams (GH6's `events.Streams` satisfies it): every fact an instance's
// step hands over, with its place; an instance stopped; the host stopping.
type Followers interface {
	Emitted(handle string, rec map[string]any, place Place)
	Drop(handle string)
	Stop()
}

// NodeConfig is an instance's libp2p node as the host declares it (p2p.ts libp2pConfig: the topics its apps
// subscribe; nil: no node). compose adapts it to p2p.InstanceConfig.
type NodeConfig struct{ Topics, Listen []string }

// P2P is the libp2p host as the instance manager asks it (I.17 R-host; *p2p.Host through compose's adapter).
// nil: the host runs no libp2p — Node's router with no peer keys.
type P2P interface {
	Declare(handle string, c *NodeConfig) error
	Beacons(handle string, b []membership.Beacon)
	Liveness(handle string, l []membership.Live)
	Publish(handle, topic string, body []byte) (recipients int, err error)
	PeerID(handle string) string
	Connect(ctx context.Context, handle, peer string, addrs []string) error
	// ADDED (the Node router asks P2PHost these too): whether handle has a node now (p2p.ts node(handle)), and
	// the addresses handle's node knows for peer (p2p.ts peerAddrs; none without a node).
	HasNode(handle string) bool
	PeerAddrs(handle, peer string) []string
}

// Sync is the overlay sync as the host feeds it (I.17; *overlaysync.Sync): an announcement taken from gossip,
// a beat kept from a peer, a reconcile asked at a start.
type Sync interface {
	Admit(handle, app, topic, txid, from string)
	Beat(handle, liveTopic string, b membership.Beat)
	Reconnect(handle, app, topic, peer string)
}

// Place is an event's place in an instance's log: the step number of its update, its index in that
// update's `emitted`, its thread (providers.ts Outgoing.place).
type Place struct {
	S, I   int64
	Thread []byte
}

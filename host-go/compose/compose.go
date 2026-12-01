// Package compose composes the Go host's packages into one running host — THE ONE ENTRY both executables call
// (plan-go-host-g3-g5.md I.18): `skein-host` (cmd/skein-host) and an application host's binary (Open Exchange's
// `open-exchange`) open the same composition; what an application adds comes in through Config (its images, its
// reads, its topic rule, its own test ops), never as code here. Nothing in this package names an application.
//
// What it composes (plan-go-host-g1-g2.md, milestones G1 and G2):
// the store (SQLite or Pebble) and host.db opened, the wasm kernel, the key holder, the image resolver
// (the embedded default image, and directories under SKEIN_IMAGES_DIR), the instance manager (`host`), the
// event streams (`events`), the one HTTP handler (`front`) on the router's port and the control socket
// (`control`) at $SKEIN_HOME/host.sock, and the chain services (milestone G2): the broadcaster (REMOTE: an
// Arcade, `broadcast`) whose webhook is the front's /arc/callback through host.Callback, and the header source
// (REMOTE: an SSE stream of raw headers, `headers`) feeding the host's one intake; the libp2p host and the
// overlay sync (package GHW, p2p.go) — what `skein-host run` (src/host/cli.ts runHost) starts, minus what is not
// in this host yet: no embedded header source (Teranode), no host page.
//
// The two adapters GH6 named live here: the event streams' read (a row's record CIDs from host.Events, each
// block from the instance's set, through events.Deliver) and the control socket's handler over
// host.MessageLocal.
package compose

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/shruggr/skein/host-go/broadcast"
	"github.com/shruggr/skein/host-go/cbor"
	"github.com/shruggr/skein/host-go/control"
	"github.com/shruggr/skein/host-go/events"
	"github.com/shruggr/skein/host-go/front"
	"github.com/shruggr/skein/host-go/headers"
	"github.com/shruggr/skein/host-go/host"
	"github.com/shruggr/skein/host-go/hostdb"
	"github.com/shruggr/skein/host-go/images"
	"github.com/shruggr/skein/host-go/imagesdefault"
	"github.com/shruggr/skein/host-go/index"
	"github.com/shruggr/skein/host-go/kernel"
	"github.com/shruggr/skein/host-go/kernelwasm"
	"github.com/shruggr/skein/host-go/keys"
	"github.com/shruggr/skein/host-go/machine"
	"github.com/shruggr/skein/host-go/overlaysync"
	"github.com/shruggr/skein/host-go/p2p"
	"github.com/shruggr/skein/host-go/store"
)

// The structural meetings of the packages this composition joins (each consumer declares what it asks; the
// producer satisfies it without importing the consumer).
var (
	_ front.Host       = (*host.Host)(nil)
	_ host.Followers   = (*events.Streams)(nil)
	_ headers.Intake   = (*host.Host)(nil)
	_ kernel.Store     = store.Set(nil)
	_ images.Kernel    = (*machine.Machine)(nil)
	_ control.Handler  = (*Host)(nil).Message
	_ host.Broadcaster = broadcast.Broadcaster(nil)
)

// Config is one host's settings (FromVars reads them from the environment and host.env).
type Config struct {
	Home      string       // $SKEIN_HOME: host.db, host.sock, the keys
	Store     string       // the host's one store: "sqlite:<abs file>" | "pebble:<abs dir>"
	HostDB    string       // host.db's path ($SKEIN_HOME/host.db)
	Keys      *keys.Signer // the key holder (master or one-key)
	ImagesDir string       // where an image by name is (<dir>/<name>); the default image is embedded

	Network     string            // main | test | regtest
	Defaults    map[string]string // a new genesis's defaults
	FuelPerStep string            // a new genesis's fuelPerStep ("" none)
	StatusGrant bool              // chain.status for the status service key at creation

	Origin, InstanceOrigin string // templates ({port}, {handle}); "" = Node's defaults
	Port                   int    // the router's port (0: any)
	Bind                   []string
	RootInstance           string
	IdleMs, LedgerMs       int64

	KernelCache string // wasmtime's compile cache: "" its default, "off" none, else a cache config file

	// P2P: the libp2p host's settings (p2p.FromVars: SKEIN_LIBP2P_*); nil: no libp2p and no overlay sync
	// (SKEIN_LIBP2P=off; Node's test Router with no peer keys). Node's `run` always has one.
	P2P *p2p.Config

	// The chain services (G2). Arc: the broadcaster's settings (broadcast.FromVars; nil: no broadcaster — a
	// broadcast event dropped, /arc/callback 404); its Now, when nil, is Now in ms. HeadersURL: the REMOTE
	// header source (SKEIN_HEADERS_URL; "" none): its history fill awaited at Serve, then its stream.
	Arc        *broadcast.Config
	HeadersURL string

	// What an application host adds (I.18; Open Exchange's binary sets them, skein-host leaves them zero):
	Images        images.Resolver                                                    // nil: images.Named(the embedded default image, ImagesDir)
	AppRead       front.AppRead                                                      // an application host's own reads (front.Options.AppRead); nil: none
	TopicResolver func(name string, enabled func(handle string) bool) (string, bool) // a bare topic name → its instance (host.Options.TopicResolver); nil: none
	Wrap          func(http.RoundTripper) http.RoundTripper                          // an observing transport for the host's outbound peer requests (p2p.Options.Wrap); nil: none
	TestControl   bool                                                               // SKEIN_TEST_CONTROL=on: the test-only ops (I.19, testops.go) on host.sock
	Ops           control.Ops                                                        // an application's own test ops beside the host's (only when TestControl)

	Now  func() machine.Stamp      // nil: the wall clock
	Rand io.Reader                 // nil: crypto/rand. One stream for the host and the front (both draw from it)
	Log  func(source, line string) // nil: none
}

// Host is the composed host: every part, opened; Serve starts it.
type Host struct {
	*host.Host
	Front   *front.Front
	Streams *events.Streams
	DB      *hostdb.DB
	Store   store.Engine
	Kernel  *kernel.Engine
	Config  Config

	Broadcast broadcast.Broadcaster // nil: none
	Headers   headers.Source        // nil: none
	P2P       *p2p.Host             // the libp2p host (nil: Config.P2P nil — no libp2p)
	Sync      *overlaysync.Sync     // the overlay sync over it (nil with no libp2p)

	tap *tap // the test ops' recording transport (SKEIN_TEST_CONTROL=on with libp2p)

	bodies bodyTable // op p2p-fetch with `stream`: the answers' bodies still being read (op p2p-fetch-body)

	testLines *[]string // tests: the lines Log was given

	servers *front.Servers
	control io.Closer
	once    sync.Once
	err     error
}

// lockedRand: one stream drawn by the host and the front alike (each draw whole, under one lock).
type lockedRand struct {
	mu sync.Mutex
	r  io.Reader
}

func (l *lockedRand) Read(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return io.ReadFull(l.r, p)
}

// Open opens the store, host.db and the kernel and composes the host over them. Nothing listens yet.
func Open(c Config) (*Host, error) {
	if c.Keys == nil {
		return nil, errors.New("compose: Config.Keys is required")
	}
	if c.HostDB == "" {
		c.HostDB = filepath.Join(c.Home, "host.db")
	}
	if c.Rand != nil {
		c.Rand = &lockedRand{r: c.Rand}
	}
	h := &Host{Config: c}
	ok := false
	defer func() {
		if !ok {
			h.closeParts()
		}
	}()
	var err error
	if h.Store, err = store.Open(c.Store); err != nil {
		return nil, err
	}
	if h.DB, err = hostdb.Open(c.HostDB, false); err != nil {
		return nil, err
	}
	if h.Kernel, err = kernel.NewEngine(kernelwasm.Bytes(), kernel.EngineOptions{Cache: c.KernelCache}); err != nil {
		return nil, err
	}
	h.Streams = events.NewStreams(h.ReadEvents)
	resolver := c.Images
	if resolver == nil {
		resolver = images.Named(imagesdefault.Source(), c.ImagesDir)
	}
	var bc host.Broadcaster
	if c.Arc != nil {
		ac := *c.Arc
		if ac.Now == nil && c.Now != nil {
			ac.Now = func() int64 { s := c.Now(); return s[0]*1000 + s[1]/1_000_000 } // stampMs (router.ts: now: () => stampMs(this.now()))
		}
		// The hooks reach the manager made just below (nothing calls them before Serve starts the broadcaster).
		// The manager's two answer the entry's CID; the broadcaster asks only whether it was taken.
		if h.Broadcast, err = broadcast.Open(ac, h.DB, broadcast.Hooks{
			Admit: func(handle string, proof map[string]any) error {
				_, err := h.Host.OfferProof(handle, proof)
				return err
			},
			Status: func(handle string, body map[string]any) error {
				_, err := h.Host.StatusRequest(handle, body)
				return err
			},
			Holders: func(txid string) []string { return h.Host.HoldersOf(txid) },
			Log:     c.Log,
		}); err != nil {
			return nil, fmt.Errorf("broadcaster: %w", err)
		}
		bc = h.Broadcast
	}
	pp, sy, err := h.openP2P(c)
	if err != nil {
		return nil, fmt.Errorf("libp2p: %w", err)
	}
	h.Host, err = host.New(host.Options{
		DB: h.DB, Store: h.Store, Spec: c.Store, Kernel: h.Kernel, Keys: c.Keys,
		Images:  resolver,
		Network: c.Network, Defaults: c.Defaults, FuelPerStep: c.FuelPerStep, StatusGrant: c.StatusGrant,
		Origin: c.Origin, InstanceOrigin: c.InstanceOrigin, Port: c.Port, RootInstance: c.RootInstance,
		IdleMs: c.IdleMs, LedgerMs: c.LedgerMs,
		Now: c.Now, Rand: c.Rand, Log: c.Log,
		Followers:     h.Streams,
		Broadcast:     bc,
		TopicResolver: c.TopicResolver,
		P2P:           pp,
		Sync:          sy,
	})
	if err != nil {
		return nil, err
	}
	if c.HeadersURL != "" {
		h.Headers = headers.Remote(headers.RemoteConfig{URL: c.HeadersURL, Log: func(l string) { h.say("router", l) }}, h.Host)
	}
	fo := front.Options{Events: h.Streams, Rand: c.Rand, AppRead: c.AppRead}
	if h.P2P != nil {
		// GET /<app>/.live/<topic>: the liveness beats the host keeps (router.ts liveRead).
		fo.Live = func(handle, app, topic string) ([]front.Beat, bool) {
			bs, ok := h.P2P.LiveRead(handle, app, topic)
			out := make([]front.Beat, len(bs))
			for i, b := range bs {
				out[i] = front.Beat{Sender: b.SenderHex(), At: b.At, Body: b.Body, From: b.From}
			}
			return out, ok
		}
	}
	h.Front = front.New(h.Host, fo)
	ok = true
	return h, nil
}

// Serve starts the host as runHost does: the router's port (Front.Listen) and then the broadcaster's one
// status subscription (router.ts listen: `this.arc?.start()`), the control socket, the header source (its
// history fill awaited, then its stream: router.ts start, before any instance loads), then every enabled row
// hydrated (host.Start). The port is Port() once it returns.
func (h *Host) Serve(ctx context.Context) error {
	var err error
	if h.servers, err = h.Front.Listen(h.Config.Port, h.Config.Bind, func(l string) { h.say("router", l) }); err != nil {
		return fmt.Errorf("router: %w", err)
	}
	if h.Broadcast != nil {
		if err := h.Broadcast.Start(); err != nil {
			return fmt.Errorf("broadcaster: %w", err)
		}
	}
	sock := filepath.Join(h.Config.Home, control.Socket)
	// The test-only ops (I.19) exist on the socket only when the settings say SKEIN_TEST_CONTROL=on: otherwise
	// they are not registered at all (every one answered as an op the socket does not have).
	var ops control.Ops
	if h.Config.TestControl {
		ops = h.testOps()
	}
	if h.control, err = control.Listen(sock, h.Message, ops); err != nil {
		return fmt.Errorf("control socket: %w", err)
	}
	h.say("router", "control socket at "+sock)
	if h.Config.TestControl {
		h.say("router", "SKEIN_TEST_CONTROL=on: TEST-ONLY control ops ON at "+sock+" ("+strings.Join(TestOps, ", ")+") — for tests; never on a host that serves anyone")
	}
	if h.Headers != nil {
		if err := h.Headers.Start(ctx); err != nil {
			return fmt.Errorf("headers: %w", err)
		}
	}
	return h.Host.Start(ctx)
}

// Port is the router's port (after Serve).
func (h *Host) Port() int {
	if h.servers == nil {
		return 0
	}
	return h.servers.Port
}

func (h *Host) say(source, line string) {
	if h.Config.Log != nil {
		h.Config.Log(source, line)
	}
}

// Close stops the host (router.ts shutdown): the chain services first (no post, status or header reaches a
// closing manager: the broadcaster's post under way and its routing finished, its subscription closed; the
// header source's stream closed once the header in hand is taken), then the manager — every answer waited on
// is answered 503, the ledger flushed, the machines stopped — then the listeners (their requests in flight
// answered), the control socket (its file removed), and the store, host.db and kernel.
func (h *Host) Close() error {
	h.once.Do(func() {
		var errs []error
		if h.Sync != nil {
			h.Sync.Stop()
		}
		// The open event streams ended (each held response finished, its last chunk written) BEFORE the chain
		// services and the libp2p nodes stop — router.ts shutdown: `this.events.stop()` before `this.p2p?.stop()`
		// — so a peer reading one over a direct connection sees it END, not cut (G3: p2p-fetch-failures test 8
		// with a Go host stopping; build-G3.md finding). host.Close's Followers.Stop finds none left.
		if h.Streams != nil {
			h.Streams.Stop()
		}
		if h.Broadcast != nil {
			errs = append(errs, h.Broadcast.Stop())
		}
		if h.Headers != nil {
			errs = append(errs, h.Headers.Stop())
		}
		if h.P2P != nil {
			errs = append(errs, h.P2P.Stop()) // every node, its streams and requests ("the node stopped")
		}
		if h.Host != nil {
			errs = append(errs, h.Host.Close())
		}
		if h.servers != nil {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			errs = append(errs, h.servers.Close(ctx))
			cancel()
		}
		if h.control != nil {
			errs = append(errs, h.control.Close())
		}
		errs = append(errs, h.closeParts())
		h.err = errors.Join(errs...)
	})
	return h.err
}

func (h *Host) closeParts() error {
	var errs []error
	if h.Store != nil {
		errs = append(errs, h.Store.Close())
		h.Store = nil
	}
	if h.DB != nil {
		errs = append(errs, h.DB.Close())
		h.DB = nil
	}
	if h.Kernel != nil {
		errs = append(errs, h.Kernel.Close())
		h.Kernel = nil
	}
	return errors.Join(errs...)
}

// ReadEvents is the event streams' read (events.ts readEvents over the router's index reader): the rows
// host.Events gives, each record's block read from the instance's set, delivered as Node serves it.
func (h *Host) ReadEvents(handle string, q index.EventsQuery) ([]events.Delivered, error) {
	rows, err := h.Host.Events(handle, q)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	set, err := h.Store.Set(handle, true)
	if err != nil {
		return nil, err
	}
	out := make([]events.Delivered, 0, len(rows))
	for _, r := range rows {
		b, ok, err := set.Get(r.Record)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, fmt.Errorf("%s: event %s: record %s not in the store", handle, r.Name, cbor.CID(r.Record))
		}
		d, err := events.Deliver(r, b)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, nil
}

// Message is the control socket's handler (router.ts listenControl): the client's signed request handed to
// the instance (messageLocal), the entry's CID as text. A refusal or an answer of 400 and up is the error
// (its text the control line's `error`), as Node's handler throws there; a read row's answer has no entry,
// on which Node's handler throws the TypeError of `r.entry.toString()` — its text is the answer here too.
func (h *Host) Message(handle string, request []byte) (string, int, []byte, error) {
	entry, ans, err := h.Host.MessageLocal(handle, request)
	if err != nil {
		return "", 0, nil, err
	}
	if entry == nil {
		return "", 0, nil, errors.New("Cannot read properties of undefined (reading 'toString')")
	}
	return cbor.CID(entry).String(), ans.Status, ans.Body, nil
}

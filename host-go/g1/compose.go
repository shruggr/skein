// Package g1 composes the Go host's packages into one running host (plan-go-host-g1-g2.md, milestone G1):
// the store (SQLite or Pebble) and host.db opened, the wasm kernel, the key holder, the image resolver
// (the embedded default image, and directories under SKEIN_IMAGES_DIR), the instance manager (`host`), the
// event streams (`events`), the one HTTP handler (`front`) on the router's port and the control socket
// (`control`) at $SKEIN_HOME/host.sock — what `skein-host run` (src/host/cli.ts runHost) starts, minus what
// is not in this host yet: no libp2p, no broadcaster, no header source, no host page.
//
// The two adapters GH6 named live here: the event streams' read (a row's record CIDs from host.Events, each
// block from the instance's set, through events.Deliver) and the control socket's handler over
// host.MessageLocal.
package g1

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"sync"
	"time"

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
	"github.com/shruggr/skein/host-go/store"
)

// The structural meetings of the packages this composition joins (each consumer declares what it asks; the
// producer satisfies it without importing the consumer).
var (
	_ front.Host      = (*host.Host)(nil)
	_ host.Followers  = (*events.Streams)(nil)
	_ headers.Intake  = (*host.Host)(nil)
	_ kernel.Store    = store.Set(nil)
	_ images.Kernel   = (*machine.Machine)(nil)
	_ control.Handler = (*Host)(nil).Message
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
		return nil, errors.New("g1: Config.Keys is required")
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
	h.Host, err = host.New(host.Options{
		DB: h.DB, Store: h.Store, Spec: c.Store, Kernel: h.Kernel, Keys: c.Keys,
		Images:  images.Named(imagesdefault.Source(), c.ImagesDir),
		Network: c.Network, Defaults: c.Defaults, FuelPerStep: c.FuelPerStep, StatusGrant: c.StatusGrant,
		Origin: c.Origin, InstanceOrigin: c.InstanceOrigin, Port: c.Port, RootInstance: c.RootInstance,
		IdleMs: c.IdleMs, LedgerMs: c.LedgerMs,
		Now: c.Now, Rand: c.Rand, Log: c.Log,
		Followers: h.Streams,
	})
	if err != nil {
		return nil, err
	}
	h.Front = front.New(h.Host, front.Options{Events: h.Streams, Rand: c.Rand})
	ok = true
	return h, nil
}

// Serve starts the host as runHost does: the router's port (Front.Listen), the control socket, then every
// enabled row hydrated (host.Start). The port is Port() once it returns.
func (h *Host) Serve(ctx context.Context) error {
	var err error
	if h.servers, err = h.Front.Listen(h.Config.Port, h.Config.Bind, func(l string) { h.say("router", l) }); err != nil {
		return fmt.Errorf("router: %w", err)
	}
	sock := filepath.Join(h.Config.Home, control.Socket)
	if h.control, err = control.Listen(sock, h.Message); err != nil {
		return fmt.Errorf("control socket: %w", err)
	}
	h.say("router", "control socket at "+sock)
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

// Close stops the host (router.ts shutdown): the manager first — every answer waited on is answered 503, the
// ledger flushed, the machines stopped — then the listeners (their requests in flight answered), the control
// socket (its file removed), and the store, host.db and kernel.
func (h *Host) Close() error {
	h.once.Do(func() {
		var errs []error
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

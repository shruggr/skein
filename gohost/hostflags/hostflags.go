// Package hostflags: the `run` flags every binary built on the host shares (the stock `skein` and
// each product binary: skein-opns, later Open Exchange's), defined once so they read the same
// everywhere — the home, the shared key, listening, the domain, host names, the network, the header
// source, the broadcaster, the pool, the store, request and session bounds, the log level — and what
// they make: a host.Config, a logger, the header follower, the broadcast service.
//
// A product registers these on its own FlagSet, adds its own flags beside them, parses, and builds
// its host from Run.Config. Nothing here starts a host or reads a home.
package hostflags

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/b-open-io/1sat-stack/pkg/arcadeclient"
	ctclient "github.com/bsv-blockchain/go-chaintracks/client"
	"github.com/bsv-blockchain/go-sdk/transaction/broadcaster"

	"github.com/shruggr/skein/gohost/auth"
	"github.com/shruggr/skein/gohost/broadcast"
	"github.com/shruggr/skein/gohost/front"
	"github.com/shruggr/skein/gohost/headers"
	"github.com/shruggr/skein/gohost/host"
	"github.com/shruggr/skein/gohost/keys"
	"github.com/shruggr/skein/gohost/p2p"
	"github.com/shruggr/skein/gohost/pool"
)

// Run: the parsed flags.
type Run struct {
	Home      string
	KeyName   string // -key-name: the name every instance's key is derived by (SKEIN_KEY_NAME); none: its handle
	Listen    string
	Network   string
	Headers   string
	Arc       string // -arc: the broadcaster's API (POST /tx, GET /tx/<txid>)
	ArcEvents string // -arc-events: the broadcaster's status stream (GET /events)
	ArcToken  string // -arc-token: the callback token; "" → derived from the derivation key (broadcast.Token)

	P2PListen    Strings // -p2p-listen (repeatable): the host's libp2p node's addresses; none: no libp2p
	P2PBootstrap Strings // -p2p-bootstrap (repeatable): peers the node dials
	P2PDHT       string  // -p2p-dht: off, client, server, auto

	Kernels        int
	KernelMemory   int
	Cache          int64
	MaxBody        int64
	AnswerWait     time.Duration
	RequestTimeout time.Duration
	MaxSessions    int
	MaxPerInstance int
	SessionIdle    time.Duration

	HostInstance    string // -host-instance: the host instance's handle
	HostImage       string // -host-image: the host instance's image folder in place of the embedded one
	Images          Images // -image name=folder (repeatable): the images a create may name
	HostNames       HostNames
	DefaultInstance string
	Origin          string // -origin: this host's own origin, written into the instance card (SKEIN_ROUTER_ORIGIN)
	InstanceOrigin  string // -instance-origin: an instance's origin template, written into the instance card (SKEIN_INSTANCE_ORIGIN)
	LogLevel        string
}

// DefaultHome: SKEIN_HOME when set, else ~/<dir> (dir: the binary's own folder name, ".skein",
// ".skein-opns", …). A home is per app and per network: a deployment names its network's folder
// under it with -home (~/.skein-opns/main); the folder's name is never read as the network.
func DefaultHome(dir string) string {
	if h := os.Getenv("SKEIN_HOME"); h != "" {
		return h
	}
	d, err := os.UserHomeDir()
	if err != nil {
		return dir
	}
	return filepath.Join(d, dir)
}

// Register: the shared flags on fs, the home defaulting to home.
func Register(fs *flag.FlagSet, home string) *Run {
	r := &Run{HostNames: HostNames{}, Images: Images{}}
	fs.StringVar(&r.Home, "home", home, "the home: store/, master.key (SKEIN_HOME)")
	fs.StringVar(&r.KeyName, "key-name", os.Getenv("SKEIN_KEY_NAME"), "the name every instance's key is derived from the home's master.key by: a shared host's one identity (SKEIN_KEY_NAME); none: each instance's own handle")
	fs.StringVar(&r.Listen, "listen", "127.0.0.1:8080", "the HTTP address")
	fs.StringVar(&r.Network, "network", "", "main, test or regtest: required for a new home, whose chain's block 0 it is; on a home with a chain none or that chain's (another is refused)")
	fs.StringVar(&r.Headers, "headers", "", "a chaintracks service the header follower reads raw headers from (go-chaintracks' client: the URL under which /v2/... is served, e.g. http://127.0.0.1:3014/chaintracks); none: no header follower")
	fs.StringVar(&r.Arc, "arc", "", "the broadcaster (an ARC/Arcade API: POST /tx, GET /tx/<txid>) every transaction the chain holds unproven is sent to, through go-sdk's ARC client; none: broadcasts are sent nowhere (needs -arc-events)")
	fs.StringVar(&r.ArcEvents, "arc-events", "", "the broadcaster's status stream (Arcade's /events; its SSE listener), read with 1sat-stack's arcadeclient (needs -arc)")
	fs.StringVar(&r.ArcToken, "arc-token", "", "the callback token the broadcaster scopes its stream by; none: derived from the derivation key")
	fs.Var(&r.P2PListen, "p2p-listen", "a multiaddr the host's libp2p node listens on (repeatable; one node per host, made at start, carrying every running instance); none: no libp2p, the host as before")
	fs.Var(&r.P2PBootstrap, "p2p-bootstrap", "a peer the host's node dials, a multiaddr ending /p2p/<peer ID> (repeatable)")
	fs.StringVar(&r.P2PDHT, "p2p-dht", "off", "the kad-DHT of the host's node: off, client, server or auto (its protocol per network: /skein/kad/<network>/1.0.0)")
	fs.IntVar(&r.Kernels, "kernels", runtime.GOMAXPROCS(0), "kernels running at once (the pool's size)")
	fs.IntVar(&r.KernelMemory, "kernel-memory", pool.DefaultMaxMemory, "bytes of wasm memory past which a kernel is not reused")
	fs.Int64Var(&r.Cache, "cache", host.DefaultCache, "bytes of the store's block cache")
	fs.Int64Var(&r.MaxBody, "max-body", front.DefaultMaxBody, "the largest request body, bytes")
	fs.DurationVar(&r.AnswerWait, "answer-wait", front.DefaultAnswerWait, "how long a request waits for its answer after the commit, then 202")
	fs.DurationVar(&r.RequestTimeout, "request-timeout", front.DefaultRequestTimeout, "the whole request")
	fs.IntVar(&r.MaxSessions, "max-sessions", auth.DefaultMaxSessions, "BRC-103 sessions kept over the host; past it the least recently used goes")
	fs.IntVar(&r.MaxPerInstance, "max-sessions-per-instance", auth.DefaultMaxPerInstance, "BRC-103 sessions kept per instance")
	fs.DurationVar(&r.SessionIdle, "session-idle", auth.DefaultSessionIdle, "a BRC-103 session not used for this long is forgotten")
	fs.StringVar(&r.HostInstance, "host-instance", os.Getenv("SKEIN_HOST_INSTANCE"), "the host instance's handle: booted as the genesis of a new home; create, stop, start and remove are signed requests to it (SKEIN_HOST_INSTANCE); none: "+host.DefaultHostInstance)
	fs.StringVar(&r.HostImage, "host-image", os.Getenv("SKEIN_HOST_IMAGE"), "the folder of the image the host instance is booted from (SKEIN_HOST_IMAGE); none: the stock host app's image, in this binary")
	fs.Var(r.Images, "image", "`name=folder`: an image a create request to the host instance may name (repeatable)")
	fs.Var(r.HostNames, "host-name", "`name=handle`: this exact host name names that instance (repeatable)")
	fs.StringVar(&r.DefaultInstance, "default-instance", os.Getenv("SKEIN_DEFAULT_INSTANCE"), "the instance that serves a request whose path and host name name no instance (http://127.0.0.1:<port>/, a host name whose first label names no running instance), its path as sent (SKEIN_DEFAULT_INSTANCE); none: such a request names no instance")
	fs.StringVar(&r.Origin, "origin", os.Getenv("SKEIN_ROUTER_ORIGIN"), "this host's own origin, {port} the -listen port: a path-only instance's origin (an instance card's origin) is <origin>/@<handle> (SKEIN_ROUTER_ORIGIN); none: "+host.DefaultOrigin)
	fs.StringVar(&r.InstanceOrigin, "instance-origin", os.Getenv("SKEIN_INSTANCE_ORIGIN"), "an instance's origin, {handle} and {port} filled in: what an instance card names as its origin (SKEIN_INSTANCE_ORIGIN); none: "+host.DefaultInstanceOrigin)
	fs.StringVar(&r.LogLevel, "log-level", "info", "debug, info, warn or error")
	return r
}

// Check: the values the flag package cannot check itself (the network: its word, and named for a new
// home, host.CheckNetwork, before anything is made in the home).
func (r *Run) Check() error {
	if err := host.CheckNetwork(r.Home, r.Network); err != nil {
		return fmt.Errorf("-network: %w", err)
	}
	if (r.Arc == "") != (r.ArcEvents == "") {
		return errors.New("-arc and -arc-events go together (the broadcaster's API and its status stream)")
	}
	if r.ArcToken != "" && r.Arc == "" {
		return errors.New("-arc-token without -arc")
	}
	switch r.P2PDHT {
	case "off", "client", "server", "auto":
	default:
		return fmt.Errorf("-p2p-dht %q: want off, client, server or auto", r.P2PDHT)
	}
	if len(r.P2PListen) == 0 && len(r.P2PBootstrap) > 0 {
		return errors.New("-p2p-bootstrap without -p2p-listen")
	}
	return nil
}

// Logger: a text logger to w at -log-level.
func (r *Run) Logger(w io.Writer) (*slog.Logger, error) {
	var lv slog.Level
	if err := lv.UnmarshalText([]byte(r.LogLevel)); err != nil {
		return nil, fmt.Errorf("-log-level: %v", err)
	}
	return slog.New(slog.NewTextHandler(w, &slog.HandlerOptions{Level: lv})), nil
}

// Config: the host.Config the flags give (Listen as given: a product serving its own listener sets
// it to "" itself).
func (r *Run) Config(log *slog.Logger) host.Config {
	hostImage := r.HostImage
	if hostImage != "" {
		if abs, err := filepath.Abs(hostImage); err == nil {
			hostImage = abs
		}
	}
	return host.Config{Home: r.Home, KeyName: r.KeyName, Listen: r.Listen, Network: r.Network,
		Kernels: r.Kernels, KernelMemory: r.KernelMemory, Cache: r.Cache, MaxBody: r.MaxBody,
		AnswerWait: r.AnswerWait, RequestTimeout: r.RequestTimeout, Log: log,
		MaxSessions: r.MaxSessions, MaxSessionsPerInstance: r.MaxPerInstance, SessionIdle: r.SessionIdle,
		HostInstance: r.HostInstance, HostImage: hostImage, Images: r.Images,
		HostNames: r.HostNames, DefaultInstance: r.DefaultInstance, Origin: r.Origin, InstanceOrigin: r.InstanceOrigin}
}

// StartHeaders: the header follower over -headers, started on h (nil, nil when -headers is not
// given).
func (r *Run) StartHeaders(ctx context.Context, h *host.Host, log *slog.Logger) (*headers.Follower, error) {
	if r.Headers == "" {
		return nil, nil
	}
	f, err := headers.New(headers.Config{Chain: h.Chain(), Source: ctclient.New(r.Headers), Log: log})
	if err != nil {
		return nil, err
	}
	f.Start(ctx)
	log.Info("headers: following", "source", r.Headers, "network", h.Network())
	return f, nil
}

// Broadcast: the broadcaster and status intake over -arc and -arc-events (nil, nil when -arc is not
// given: no transaction is sent anywhere). Make it before host.Start and give its Service to
// host.Config.Services; Start it on the started host; Close it before the host's Stop. go-sdk's
// ARC client posts (with the callback token and full status updates); two arcadeclient clients read
// the status (GET /tx on -arc) and the stream (/events on -arc-events). No API key: arcadeclient
// sends none.
func (r *Run) Broadcast(log *slog.Logger) (*broadcast.Service, error) {
	if r.Arc == "" {
		return nil, nil
	}
	token, err := r.arcToken()
	if err != nil {
		return nil, err
	}
	api := strings.TrimRight(r.Arc, "/")
	arc := &broadcaster.Arc{ApiUrl: api, CallbackToken: &token, FullStatusUpdates: true,
		Client: &http.Client{Timeout: 30 * time.Second}}
	return broadcast.New(broadcast.Config{Broadcaster: arc,
		Status: arcadeclient.New(api, token, nil, log),
		Events: arcadeclient.New(strings.TrimRight(r.ArcEvents, "/"), token, nil, log), Log: log})
}

// arcToken: -arc-token when given; else the token derived from the derivation key (broadcast.Token: the
// home's master key, made when absent as the host makes it, and -key-name).
func (r *Run) arcToken() (string, error) {
	if r.ArcToken != "" {
		return r.ArcToken, nil
	}
	if err := os.MkdirAll(r.Home, 0o700); err != nil {
		return "", err
	}
	root, err := keys.MasterKeyFile(r.Home)
	if err != nil {
		return "", fmt.Errorf("the master key: %w", err)
	}
	ks, err := keys.Master(root, r.KeyName, 1, nil) // the host's own HMAC only: no instance frame
	if err != nil {
		return "", fmt.Errorf("the key name %q: %w", r.KeyName, err)
	}
	return broadcast.Token(context.Background(), ks)
}

// P2P: the libp2p service over -p2p-listen (nil, nil without it: no libp2p). Start it on the started
// host; Close it before the host's Stop.
func (r *Run) P2P(log *slog.Logger) (*p2p.Service, error) {
	if len(r.P2PListen) == 0 {
		return nil, nil
	}
	return p2p.New(p2p.Config{Listen: r.P2PListen, Bootstrap: r.P2PBootstrap, DHT: r.P2PDHT, Log: log})
}

// Strings: a repeatable flag's values.
type Strings []string

func (f *Strings) String() string { return strings.Join(*f, ",") }

func (f *Strings) Set(v string) error {
	if v == "" {
		return errors.New("empty")
	}
	*f = append(*f, v)
	return nil
}

// HostNames: -host-name name=handle, repeatable (host.Config.HostNames, H2).
type HostNames map[string]string

func (f HostNames) String() string { return "" }

func (f HostNames) Set(v string) error {
	name, handle, ok := strings.Cut(v, "=")
	if !ok || name == "" || handle == "" {
		return fmt.Errorf("want <host name>=<handle>, got %q", v)
	}
	if _, dup := f[name]; dup {
		return fmt.Errorf("the host name %q is given twice", name)
	}
	f[name] = handle
	return nil
}

// Images: -image name=folder, repeatable (host.Config.Images): a relative folder is made absolute
// here.
type Images map[string]string

func (f Images) String() string { return "" }

func (f Images) Set(v string) error {
	name, dir, ok := strings.Cut(v, "=")
	if !ok || name == "" || dir == "" {
		return fmt.Errorf("want <name>=<folder>, got %q", v)
	}
	if _, dup := f[name]; dup {
		return fmt.Errorf("the image %q is given twice", name)
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	f[name] = abs
	return nil
}

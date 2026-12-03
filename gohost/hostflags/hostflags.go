// Package hostflags: the `run` flags every binary built on the host shares (the stock `skein` and
// each product binary: skein-opns, later Open Exchange's), defined once so they read the same
// everywhere — the home, listening, the node, the domain, host names, the network, the header
// source, the pool, the store, request and session bounds, the log level — and what they make: a
// host.Config, a logger, the header follower.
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
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	ctclient "github.com/bsv-blockchain/go-chaintracks/client"

	"github.com/shruggr/skein/gohost/auth"
	"github.com/shruggr/skein/gohost/boot"
	"github.com/shruggr/skein/gohost/front"
	"github.com/shruggr/skein/gohost/headers"
	"github.com/shruggr/skein/gohost/host"
	"github.com/shruggr/skein/gohost/pool"
)

// Run: the parsed flags.
type Run struct {
	Home      string
	Listen    string
	Node      string
	NodeImage string
	Domain    string
	Network   string
	Headers   string

	Kernels        int
	KernelMemory   int
	Cache          int64
	MaxBody        int64
	AnswerWait     time.Duration
	RequestTimeout time.Duration
	MaxSessions    int
	MaxPerInstance int
	SessionIdle    time.Duration

	HostNames HostNames
	LogLevel  string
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
	r := &Run{HostNames: HostNames{}}
	fs.StringVar(&r.Home, "home", home, "the home: store/, master.key, network, host.sock (SKEIN_HOME)")
	fs.StringVar(&r.Listen, "listen", "127.0.0.1:8080", "the HTTP address")
	fs.StringVar(&r.Node, "node", boot.DefaultNode, "the chain node's handle")
	fs.StringVar(&r.NodeImage, "node-image", "", "on a home with no node: the image it is made from (etc/apps.json installs the chain app); none: the host runs no chain node")
	fs.StringVar(&r.Domain, "domain", "localhost", "the domain written into every new instance's genesis")
	fs.StringVar(&r.Network, "network", "", "main, test or regtest: written into a new home and checked on every later start (none: the home's own; a new home is then regtest)")
	fs.StringVar(&r.Headers, "headers", "", "a chaintracks service the header follower reads raw headers from (go-chaintracks' client: the URL under which /v2/... is served, e.g. http://127.0.0.1:3014/chaintracks); none: no header follower")
	fs.IntVar(&r.Kernels, "kernels", runtime.GOMAXPROCS(0), "kernels running at once (the pool's size)")
	fs.IntVar(&r.KernelMemory, "kernel-memory", pool.DefaultMaxMemory, "bytes of wasm memory past which a kernel is not reused")
	fs.Int64Var(&r.Cache, "cache", host.DefaultCache, "bytes of the store's block cache")
	fs.Int64Var(&r.MaxBody, "max-body", front.DefaultMaxBody, "the largest request body, bytes")
	fs.DurationVar(&r.AnswerWait, "answer-wait", front.DefaultAnswerWait, "how long a request waits for its answer after the commit, then 202")
	fs.DurationVar(&r.RequestTimeout, "request-timeout", front.DefaultRequestTimeout, "the whole request")
	fs.IntVar(&r.MaxSessions, "max-sessions", auth.DefaultMaxSessions, "BRC-103 sessions kept over the host; past it the least recently used goes")
	fs.IntVar(&r.MaxPerInstance, "max-sessions-per-instance", auth.DefaultMaxPerInstance, "BRC-103 sessions kept per instance")
	fs.DurationVar(&r.SessionIdle, "session-idle", auth.DefaultSessionIdle, "a BRC-103 session not used for this long is forgotten")
	fs.Var(r.HostNames, "host-name", "`name=handle`: this exact host name names that instance (repeatable)")
	fs.StringVar(&r.LogLevel, "log-level", "info", "debug, info, warn or error")
	return r
}

// Check: the values the flag package cannot check itself (the network's word).
func (r *Run) Check() error {
	if r.Network != "" && !host.ValidNetwork(r.Network) {
		return fmt.Errorf("-network %q: want main, test or regtest", r.Network)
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
	return host.Config{Home: r.Home, Listen: r.Listen, Node: r.Node, NodeImage: r.NodeImage, Domain: r.Domain, Network: r.Network,
		Kernels: r.Kernels, KernelMemory: r.KernelMemory, Cache: r.Cache, MaxBody: r.MaxBody,
		AnswerWait: r.AnswerWait, RequestTimeout: r.RequestTimeout, Log: log,
		MaxSessions: r.MaxSessions, MaxSessionsPerInstance: r.MaxPerInstance, SessionIdle: r.SessionIdle,
		HostNames: r.HostNames}
}

// StartHeaders: the header follower over -headers, started on h (nil, nil when -headers is not
// given). It needs the host's chain node.
func (r *Run) StartHeaders(ctx context.Context, h *host.Host, log *slog.Logger) (*headers.Follower, error) {
	if r.Headers == "" {
		return nil, nil
	}
	if h.Chain() == nil {
		return nil, errors.New("-headers: this host runs no chain node (give -node-image on the start that makes it)")
	}
	f, err := headers.New(headers.Config{Chain: h.Chain(), Source: ctclient.New(r.Headers), Log: log})
	if err != nil {
		return nil, err
	}
	f.Start(ctx)
	log.Info("headers: following", "source", r.Headers, "network", h.Network())
	return f, nil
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

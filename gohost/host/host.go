// Package host is the whole server program as one Go value: it opens the store, the keys and the
// kernel pool, wires the chain service (gohost/chain: the chain is a host service, every host has
// it), takes the store's report of every save with the host's tool (gohost/tell) and its services —
// the delivery service (gohost/follow), the chain status service (gohost/chain/status), the front's waiting requests,
// the due service (gohost/due), the hosting (hosting.go) and a product's own
// (Config.Services) — boots or runs the host instance and makes the hosting match its facts, runs
// every other instance, starts the tool (each durable service resumes from its progress: what a stop
// left half-done is the due service's), then
// serves HTTP. Stop undoes it in order. The binary (cmd/skein) and the end-to-end tests drive this
// same code; nothing in it is a test operation.
//
// A product built on this host (H1) registers its services with the tool (Config.Services) and uses
// the host's own keys (Keys).
package host

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/shruggr/skein/gohost/auth"
	"github.com/shruggr/skein/gohost/authwasm"
	"github.com/shruggr/skein/gohost/boot"
	"github.com/shruggr/skein/gohost/chain"
	chainstatus "github.com/shruggr/skein/gohost/chain/status"
	"github.com/shruggr/skein/gohost/due"
	"github.com/shruggr/skein/gohost/engine"
	"github.com/shruggr/skein/gohost/engine/wazero"
	"github.com/shruggr/skein/gohost/follow"
	"github.com/shruggr/skein/gohost/front"
	"github.com/shruggr/skein/gohost/fuelwasm"
	"github.com/shruggr/skein/gohost/kernel"
	"github.com/shruggr/skein/gohost/kernelwasm"
	"github.com/shruggr/skein/gohost/keys"
	"github.com/shruggr/skein/gohost/pool"
	"github.com/shruggr/skein/gohost/signer"
	"github.com/shruggr/skein/gohost/signerwasm"
	"github.com/shruggr/skein/gohost/store"
	"github.com/shruggr/skein/gohost/store/pebble"
	"github.com/shruggr/skein/gohost/tell"
)

// The networks a new home can be made for (Config.Network): the chain service writes that network's
// block 0 as the chain's first header, and from then on the chain's own block 0 says the home's
// network (chain.New). Nothing else records it. No instance's genesis names it (an app that needs the
// network reads the chain's block-0 header fact).
const (
	Main    = "main"
	Test    = "test"
	Regtest = "regtest"
)

// DefaultCache: Pebble's block cache (research F §4.4, §6, measured on the chain node's working set
// before G5: Pebble's 8 MB held almost nothing of it; 256 MB gave 95 % hits and a registration −30 %
// on disk while holding ≈15 MB).
const DefaultCache = 128 << 20

// The home's own files: what makes a folder this host's home.
const (
	StoreDir = "store" // the Pebble database
	// the master key: keys.MasterKeyFile(home) → <home>/master.key (WP-H4), the host's only key
)

// HTTP server limits (constants, not settings).
const (
	readHeaderTimeout = 10 * time.Second
	idleTimeout       = 120 * time.Second
	maxHeaderBytes    = 64 << 10
)

// Config of a host. Home is required.
type Config struct {
	Home string // SKEIN_HOME: store/, master.key
	// KeyName (design section 8, KEYS): the name every instance's key is derived from the home's
	// master key by (keys.Master). "": each instance's own handle; a shared host (one identity for all
	// its instances) names one. The host's setting: a request never names a key.
	KeyName string
	Listen  string // the HTTP address ("127.0.0.1:0" in tests); "" → no HTTP listener (use Front())
	// Network: main, test or regtest. A NEW home must name it (none: the start is refused,
	// chain.ErrNetwork, and nothing is made): its chain's block 0 is that network's. On a home with
	// a chain: "" runs on the chain's network; another than the chain's block 0 is refused
	// (chain.ErrNetwork), nothing written.
	Network string

	Kernels      int   // the pool's Size; 0 → GOMAXPROCS
	KernelMemory int   // the pool's MaxMemory; 0 → pool.DefaultMaxMemory
	Cache        int64 // Pebble's block cache, bytes; 0 → DefaultCache

	MaxBody        int64         // 0 → front.DefaultMaxBody
	AnswerWait     time.Duration // 0: no limit (front.DefaultAnswerWait)
	RequestTimeout time.Duration // the request up to the commit; 0 → front.DefaultRequestTimeout

	Runtime func() engine.Runtime // nil → wazero (mmap memory on linux)
	Log     *slog.Logger          // nil → slog.Default()

	// Services: a product's services (H1; plan-host-events.md 6h-4), taken by the host's tool beside the
	// host's own (gohost/tell: each names its patterns, is durable or live, and has a handler run on its
	// own goroutine; a durable one resumes from its progress at the next start). Their Instance is
	// called after StopInstance stopped an instance and after StartInstance started one (BUILD-host
	// H5), on the caller's goroutine. The broadcaster is one (gohost/broadcast; none: no transaction is
	// sent anywhere). Names must differ from the host's own: follow, chain-status, front, due, hosting.
	Services []tell.Service

	// HostInstance (design section 8): the host instance's handle; "" → DefaultHostInstance. A start
	// boots it when it is not made, else recovers it; it always runs (hosting.go).
	HostInstance string
	// HostImage: the folder (an absolute path) of the image the host instance is booted from in place
	// of the one embedded in the binary (gohost/hostimage) — a product's own. "": the embedded one.
	HostImage string
	// Images: the images a create may name, by name → their folder (an absolute path). A create of
	// the host instance names one; the request never carries an image. Nil: none.
	Images map[string]string

	// HostNames (H2): exact host names that name an instance ("id.1sat.app" → "accounts"), the
	// front's table (front.Options.HostNames): a request at that host name, or a service asking
	// Front().InstanceOf for it, reaches that instance; a `/@<handle>` path still names its own.
	// Compared as front.HostKey gives them (case, port and a trailing dot do not matter). A name
	// may name a handle that is not an instance yet (404 until it is). Nil: none.
	HostNames map[string]string

	// DefaultInstance (BUILD-host-2 K3; the released SKEIN_ROOT_INSTANCE): the instance that serves a
	// request whose path and host name name no instance (front.Options.Default) — the bare origin
	// (http://127.0.0.1:<port>/), and a host name that is not in HostNames and whose first label
	// names no running instance — its path as sent. A stopped or missing default instance answers as
	// any stopped or missing instance. "": none (exactly as before).
	DefaultInstance string

	// Origin and InstanceOrigin (BUILD-host-3; the released SKEIN_ROUTER_ORIGIN and SKEIN_INSTANCE_ORIGIN,
	// skein v0.9.1 router.ts:653, :685-689): what the instance card writes as an instance's `origin`
	// (OriginOf). Origin: this host's own origin, `{port}` the listener's port ("" → DefaultOrigin); a
	// path-only handle's origin is `<Origin>/@<handle>`. InstanceOrigin: any other instance's origin
	// template, `{handle}` and `{port}` filled in ("" → DefaultInstanceOrigin). Nothing else reads them.
	Origin         string
	InstanceOrigin string

	// Facts: serve every running instance's facts to anyone who can reach the host, at
	// front.FactsPath (front.Options.Facts). False: off, the path is the instance's as any other.
	Facts bool
}

// Host: a started host.
type Host struct {
	c   Config
	log *slog.Logger

	st   *pebble.Engine
	rt   engine.Runtime
	eng  *kernel.Engine
	au   *auth.Module
	sg   *signer.Signer
	ks   *keys.Keys
	p    *pool.Pool
	svc  *chain.Service
	tool *tell.Tool           // the store's report of every save, and the services it tells (gohost/tell)
	fl   *follow.Follower     // the delivery service (gohost/follow)
	cs   *chainstatus.Service // the chain status service (gohost/chain/status)
	m    *boot.Maker
	fr   *front.Front
	web  *http.Server
	addr net.Addr

	stopOnce sync.Once
	stopErr  error

	// H5: the instances the host runs (stopped.go), each with its apps. runMu guards it (running is
	// read on every pool call); stateOp makes stops and starts one at a time.
	runMu   sync.RWMutex
	running map[string][]string
	stateOp sync.Mutex
	du      *due.Runner // the due service (gohost/due)

	// The host instance (hosting.go): its handle; the loop that applies its facts told after the
	// start, by handle.
	hostHandle    string
	hostingWake   chan struct{}
	hostingMu     sync.Mutex
	hostingTold   map[string]bool // the handles whose latest fact is to be applied
	hostingCancel context.CancelFunc
	hostingDone   sync.WaitGroup
}

// Start: the START sequence (wp/H8-plan.md §2). On any failure everything it opened is closed again
// and the error says what failed.
func Start(ctx context.Context, c Config) (*Host, error) {
	if c.Home == "" {
		return nil, errors.New("host: no home (SKEIN_HOME)")
	}
	if err := checkHostNames(c.HostNames); err != nil {
		return nil, err
	}
	if err := CheckNetwork(c.Home, c.Network); err != nil {
		return nil, err
	}
	if c.Kernels <= 0 {
		c.Kernels = runtime.GOMAXPROCS(0)
	}
	if c.Cache == 0 {
		c.Cache = DefaultCache
	}
	if c.Runtime == nil {
		c.Runtime = func() engine.Runtime { return wazero.New(wazero.Options{}) }
	}
	if c.HostInstance == "" {
		c.HostInstance = DefaultHostInstance
	}
	h := &Host{c: c, log: c.Log, hostHandle: c.HostInstance, hostingWake: make(chan struct{}, 1), hostingTold: map[string]bool{},
		running: map[string][]string{}}
	if h.log == nil {
		h.log = slog.Default()
	}
	if err := h.start(ctx); err != nil {
		h.close()
		return nil, err
	}
	return h, nil
}

func (h *Host) start(ctx context.Context) error {
	c := h.c
	// 1. The home.
	if err := checkHome(c.Home, h.log); err != nil {
		return err
	}
	// 2. The store.
	st, err := pebble.Open(filepath.Join(c.Home, StoreDir), pebble.Options{CacheSize: c.Cache})
	if err != nil {
		return fmt.Errorf("host: could not open %s (is another host running on this home?): %w", filepath.Join(c.Home, StoreDir), err)
	}
	h.st = st
	// 3. The engine; the keys: the home's master key (made when absent), each instance's derived by
	// the key name, its frames answered by skein's signer (plan-ka-signer) on the same engine.
	root, err := keys.MasterKeyFile(c.Home)
	if err != nil {
		return fmt.Errorf("host: the master key: %w", err)
	}
	h.rt = c.Runtime()
	if h.sg, err = signer.New(h.rt, signerwasm.Bytes()); err != nil {
		return err
	}
	if h.ks, err = keys.Master(root, c.KeyName, 0, h.sg); err != nil {
		return fmt.Errorf("host: the key name %q: %w", c.KeyName, err)
	}
	// 4. The engine and the fuel compiler this host has (skein's: the one the kernel declares in an
	// instance's first step). Each instance runs the kernel its `kernel/code` names; the binary ships
	// one kernel (kernelwasm), added to images that carry none (boot.Config.Kernel, below).
	if h.eng, err = kernel.NewEngine(h.rt, fuelwasm.Bytes()); err != nil {
		return err
	}
	// 4a. The chain service (every host has it; kernel-app section 6: part of the host interface): the
	// chain module on the same engine, its memory loaded from the store's chain; its stored block 0 is
	// read (or a new chain's written, of Config.Network) at its start (5b).
	if h.svc, err = chain.New(chain.Config{Store: st, Network: chain.Network(c.Network), Log: h.log, Runtime: h.rt}); err != nil {
		return err
	}
	// WP-H9: the BRC-104 module on the same engine (reply signing), its key work the instances' own keys.
	if h.au, err = auth.New(h.rt, authwasm.Bytes(), h.ks.Answer); err != nil {
		return err
	}
	// 5. The pool (a handled thread's answer to a brc104 request signed through the module while its
	// ending step is built: auth.Signer, plan-ka-brc104), the front, the delivery service.
	pc := pool.Config{Engine: h.eng, Store: st, Size: c.Kernels, MaxMemory: c.KernelMemory, Wallet: h.ks.Call, Log: h.log, Stopped: h.Stopped,
		Chain: h.svc, BRC104: (&auth.Signer{M: h.au}).Answer}
	if h.p, err = pool.New(pc); err != nil {
		return err
	}
	h.fr = front.New(front.Options{Pool: h.p, MaxBody: c.MaxBody, AnswerWait: c.AnswerWait, RequestTimeout: c.RequestTimeout, Log: h.log,
		HostNames: c.HostNames, Stopped: h.Stopped, Default: c.DefaultInstance,
		Card:  h.Card, // BUILD-host-3 (card.go)
		Facts: c.Facts})
	if h.fl, err = follow.New(follow.Config{Pool: h.p, Store: st, Log: h.log}); err != nil {
		return err
	}
	if h.cs, err = chainstatus.New(chainstatus.Config{Pool: h.p, Store: st, Chain: h.svc, Log: h.log}); err != nil {
		return err
	}
	// 5a. The tool (gohost/tell) takes the store's report before the process's first save (the chain's
	// block 0, a boot), with every service: the host's own, then the product's.
	h.du = due.New(h.p, h.log)
	services := append([]tell.Service{h.fl.Service(), h.cs.Service(), h.fr.Service(), h.du.Service(), h.hostingService()}, c.Services...)
	if h.tool, err = tell.New(tell.Config{Store: st, Stopped: h.Stopped, Log: h.log}, services...); err != nil {
		return err
	}
	// 5b. The chain started: a new chain's block 0 written, a stored chain's network compared with
	// Config.Network (refused: nothing else is written).
	if err := h.svc.Start(ctx); err != nil {
		return err
	}
	h.m = boot.New(boot.Config{Pool: h.p, Store: st, Keys: h.ks, Log: h.log, Booted: h.booted, Kernel: kernelwasm.Bytes()})
	// 7. The host instance (hosting.go): booted on a fresh home, else recovered; its facts read whole and
	// applied, before any other instance runs; 8. the instances they say run recovered through Kernels
	// workers. Nothing else runs until the host program starts it (stopped.go).
	if err := h.startHosting(ctx); err != nil {
		return err
	}
	// 8a. The broadcaster's public key: what root of an instance made before grants chain.status to.
	bk, err := h.BroadcastKey(ctx)
	if err != nil {
		return fmt.Errorf("host: the broadcaster's key: %w", err)
	}
	h.log.Info("host: the broadcaster's key, granted "+RejectRole+" in every instance the host makes", "key", hex.EncodeToString(bk))
	// 9. The host instance's facts told from now on (each handle's latest applied), and the tool
	// started: each durable service told the saves since its progress (what a stop or a crash left is
	// caught up), then what was saved during this start, then each save as it is reported.
	hctx, cancel := context.WithCancel(context.Background())
	h.hostingCancel = cancel
	h.hostingDone.Add(1)
	go h.hostingLoop(hctx)
	if err := h.cs.Start(h.tool); err != nil {
		return fmt.Errorf("host: starting the chain status service: %w", err)
	}
	if err := h.tool.Start(); err != nil {
		return fmt.Errorf("host: starting the services: %w", err)
	}
	// 12. HTTP.
	if c.Listen != "" {
		l, err := net.Listen("tcp", c.Listen)
		if err != nil {
			return fmt.Errorf("host: listening on %s: %w", c.Listen, err)
		}
		h.web = h.Server(h.fr)
		h.addr = l.Addr()
		go h.web.Serve(l)
		h.log.Info("listening", "addr", h.addr.String(), "home", c.Home, "engine", h.eng.Name())
	}
	return nil
}

// recoverAll: every handle run (its apps read), through Kernels workers. Any failure: the host does
// not start, every failed handle named (planner's ruling Q2). What an instance's threads owe is the
// due service's (gohost/due), told from its progress when the tool starts.
func (h *Host) recoverAll(ctx context.Context, handles []string) error {
	work := make(chan string)
	var mu sync.Mutex
	var failed []string
	var errs []error
	var wg sync.WaitGroup
	for i := 0; i < h.c.Kernels; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for hd := range work {
				if err := h.run(ctx, hd); err != nil {
					mu.Lock()
					failed = append(failed, hd)
					errs = append(errs, fmt.Errorf("%s: %w", hd, err))
					mu.Unlock()
				}
			}
		}()
	}
	for _, hd := range handles {
		work <- hd
	}
	close(work)
	wg.Wait()
	if len(failed) > 0 {
		sort.Strings(failed)
		return fmt.Errorf("host: not started: running failed for %s: %w", strings.Join(failed, ", "), errors.Join(errs...))
	}
	return nil
}

// checkHome: the home is made 0700 when absent. An existing home is used as it is, whatever it
// holds: there is one home for the host, whichever version of it runs there. The store is made
// beside what is there (the released skein host's host.db, store.sqlite and host.env are left
// alone), and the master key file found there is the key: the key and the store have nothing to
// do with each other. Group or other permission bits on the home: a warning (it holds the master
// key).
func checkHome(home string, log *slog.Logger) error {
	if _, err := os.ReadDir(home); errors.Is(err, fs.ErrNotExist) {
		return os.MkdirAll(home, 0o700)
	} else if err != nil {
		return fmt.Errorf("host: the home %s: %w", home, err)
	}
	if st, err := os.Stat(home); err == nil && st.Mode().Perm()&0o077 != 0 {
		log.Warn("host: the home can be read by others than its owner (0700 is expected)", "home", home, "mode", st.Mode().Perm().String())
	}
	return nil
}

// ValidNetwork: whether n is one of main, test, regtest.
func ValidNetwork(n string) bool { return n == Main || n == Test || n == Regtest }

// CheckNetwork: what Start refuses before it makes anything (chain.ErrNetwork): a network that is not
// main, test or regtest; none named for a new home (no store yet). Whether a network named fits a
// home with a chain is the chain's (chain.New, at Start). A binary calls it before it makes anything
// in the home itself (hostflags.Run.Check).
func CheckNetwork(home, network string) error {
	if network != "" && !ValidNetwork(network) {
		return fmt.Errorf("%w: %q is not main, test or regtest", chain.ErrNetwork, network)
	}
	if network == "" {
		if _, err := os.Stat(filepath.Join(home, StoreDir)); errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("%w: the home %s is new: name its network (main, test or regtest)", chain.ErrNetwork, home)
		}
	}
	return nil
}

// checkHostNames: every host name and handle non-empty, and no two names the same host
// (front.HostKey).
func checkHostNames(m map[string]string) error {
	seen := make(map[string]string, len(m))
	for name, handle := range m {
		k := front.HostKey(name)
		if k == "" || handle == "" {
			return fmt.Errorf("host: the host name %q → %q: neither may be empty", name, handle)
		}
		if other, ok := seen[k]; ok {
			return fmt.Errorf("host: the host names %q and %q are the same host (%s)", other, name, k)
		}
		seen[k] = name
	}
	return nil
}

// Stop: the STOP sequence. ctx is the grace: past it the HTTP connections are closed; running kernel
// frames still finish. Safe to call more than once.
func (h *Host) Stop(ctx context.Context) error {
	h.stopOnce.Do(func() {
		h.log.Info("host: stopping")
		var errs []error
		if h.fr != nil {
			h.fr.Stopping()
		}
		if h.web != nil {
			if err := h.web.Shutdown(ctx); err != nil {
				h.log.Warn("host: the grace ended with requests in flight; closing their connections", "error", err)
				h.web.Close()
			}
		}
		errs = append(errs, h.close())
		h.stopErr = errors.Join(errs...)
		h.log.Info("host: stopped")
	})
	return h.stopErr
}

// close: the due calls, the hosting loop, the delivery service, the tool (each durable
// service's progress stored), the pool, the kernel, the store, as far as they were opened.
func (h *Host) close() error {
	var errs []error
	if h.du != nil {
		h.du.Stop() // after the HTTP grace (a request in it awaits its thread's due calls), before the pool
	}
	if h.hostingCancel != nil {
		h.hostingCancel()
		h.hostingDone.Wait()
	}
	if h.web != nil {
		h.web.Close()
	}
	if h.fl != nil {
		h.fl.Close()
	}
	if h.cs != nil {
		h.cs.Close()
	}
	if h.tool != nil {
		errs = append(errs, h.tool.Close())
	}
	if h.p != nil {
		errs = append(errs, h.p.Close())
	}
	if h.eng != nil {
		errs = append(errs, h.eng.Close())
	}
	if h.au != nil {
		errs = append(errs, h.au.Close())
	}
	if h.sg != nil {
		errs = append(errs, h.sg.Close())
	}
	if h.svc != nil {
		errs = append(errs, h.svc.Close())
	}
	if h.rt != nil {
		errs = append(errs, h.rt.Close())
	}
	if h.st != nil {
		errs = append(errs, h.st.Close())
	}
	return errors.Join(errs...)
}

// Network: the home's network (main, test or regtest): the one its chain's block 0 names.
func (h *Host) Network() string { return string(h.svc.Network()) }

// Addr: the HTTP listener's address (nil when Config.Listen was "").
func (h *Host) Addr() net.Addr { return h.addr }

// Server: an http.Server for handler with exactly the limits the host gives its own (H1):
// ReadHeaderTimeout, ReadTimeout = the configured request timeout, WriteTimeout = that +
// front.WriteMargin (an answer written after a wait for its thread, which is AnswerWait's alone, is
// given front.WriteMargin from then), IdleTimeout, MaxHeaderBytes, and the ErrorLog on the host's
// logger. Not listening, not started.
// For a product started with Listen "" that serves the front (Front()) beside its own handlers on one
// listener: the product owns listening, serving and shutting it down, and stops it before Stop.
// The host's own listener is built by this same function.
func (h *Host) Server(handler http.Handler) *http.Server {
	rt := h.c.RequestTimeout
	if rt <= 0 {
		rt = front.DefaultRequestTimeout
	}
	return &http.Server{Handler: handler, ReadHeaderTimeout: readHeaderTimeout, ReadTimeout: rt,
		WriteTimeout: rt + front.WriteMargin, IdleTimeout: idleTimeout, MaxHeaderBytes: maxHeaderBytes,
		ErrorLog: slog.NewLogLogger(h.log.Handler(), slog.LevelWarn)}
}

// Front: the HTTP handler (for httptest).
func (h *Host) Front() *front.Front { return h.fr }

// Pool: the kernel pool (views of an instance).
func (h *Host) Pool() *pool.Pool { return h.p }

// Chain: the chain service (TakeHeaders, OfferProof, Status, Tx; a rejection is Host.Reject).
func (h *Host) Chain() *chain.Service { return h.svc }

// Tool: the host's tool (gohost/tell): a service's own list (Tool.List), a fact's record, a durable
// service's progress.
func (h *Host) Tool() *tell.Tool { return h.tool }

// Maker: making instances in-process (the host's plumbing: the host instance's facts drive it in the
// stock host; a product's own code drives it from its own host instance's facts).
func (h *Host) Maker() *boot.Maker { return h.m }

// Store: the store.
func (h *Host) Store() store.Engine { return h.st }

// Keys: the host's keys, the ones the pool, the BRC-103/104 module and the maker use (H1: a product's
// own service takes an instance's go-sdk wallet from them, Keys.Wallet).
func (h *Host) Keys() *keys.Keys { return h.ks }

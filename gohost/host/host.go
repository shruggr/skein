// Package host is the whole server program as one Go value: it opens the store, the keys and the
// kernel pool, wires the chain service, delivery, the watches and the HTTP front through ONE sink, makes the
// chain node when it is given a node image on a home that has none, finishes what a stop left
// half-done (Recover of every instance, the chain service's Start, delivery's Resume), then serves
// the admin socket and HTTP. Stop undoes it in order. The binary (cmd/skein) and the end-to-end
// tests drive this same code; nothing in it is a test operation.
//
// The chain node is optional (WP-H10). A home with no instance under the node's handle, started
// with no node image, runs NODE-LESS: no chain service and no delivery are made, the pool answers
// no chain (pool.Config.Chain nil), and a request whose check asks the chain gets the kernel's own
// refusal for that, passed on as given. The node is added by a start with a node image; instances
// made before it need nothing.
//
// A product built on this host (H1) takes every notice through Config.Notices, after the stock
// consumers, and uses the host's own keys (Keys).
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
	"sync/atomic"
	"time"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"

	"github.com/shruggr/skein/gohost/admin"
	"github.com/shruggr/skein/gohost/auth"
	"github.com/shruggr/skein/gohost/authwasm"
	"github.com/shruggr/skein/gohost/boot"
	"github.com/shruggr/skein/gohost/chain"
	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/deliver"
	"github.com/shruggr/skein/gohost/engine"
	"github.com/shruggr/skein/gohost/engine/wazero"
	"github.com/shruggr/skein/gohost/front"
	"github.com/shruggr/skein/gohost/kernel"
	"github.com/shruggr/skein/gohost/kernelwasm"
	"github.com/shruggr/skein/gohost/keys"
	"github.com/shruggr/skein/gohost/pool"
	"github.com/shruggr/skein/gohost/store"
	"github.com/shruggr/skein/gohost/store/pebble"
)

// The networks a home can be for: the header holder's genesis anchor and every genesis's
// `defaults.walletNetwork` (kernel-zig boot_rules.zig: main, test or regtest).
const (
	Main    = "main"
	Test    = "test"
	Regtest = "regtest"
)

// NetworkName: the home's network file, `<home>/network` (one word and a newline, mode 0600). It is
// written once, by the first start of a home, and never changed: the holder's record and every
// genesis made on the home name that network.
const NetworkName = "network"

// ErrNetwork: a start whose Config.Network is not the home's, or names no network.
var ErrNetwork = errors.New("host: the network")

// DefaultCache: Pebble's block cache (research F §4.4, §6: Pebble's 8 MB held almost nothing of a
// node's working set; 256 MB gave 95 % hits and a registration −30 % on disk while holding ≈15 MB).
const DefaultCache = 128 << 20

// The home's own files: what makes a folder this host's home.
const (
	StoreDir   = "store"     // the Pebble database
	SocketName = "host.sock" // the admin socket (WP-H5)
	// the master key: keys.MasterKeyFile(home) → <home>/master.key (WP-H4); none in the shared-key
	// mode (Config.KeyFile: the key is outside the home)
)

// HTTP server limits (constants, not settings).
const (
	readHeaderTimeout = 10 * time.Second
	idleTimeout       = 120 * time.Second
	maxHeaderBytes    = 64 << 10
)

// Config of a host. Home is required.
type Config struct {
	Home string // SKEIN_HOME: store/, master.key, host.sock
	// KeyFile: the shared-key host mode (the released host's one-key mode, SKEIN_KEY_FILE): every
	// instance's key is the key in this file (64 hexadecimal digits, keys.ReadKeyFile), read and never
	// made; the status key and every other service key derive from it as from a master. Refused when
	// the home holds a master key (two modes: one home is one of them). "": the master key in the home
	// (made when absent), a key derived per instance.
	KeyFile   string
	Listen    string // the HTTP address ("127.0.0.1:0" in tests); "" → no HTTP listener (use Front())
	Node      string // the node's handle; "" → boot.DefaultNode
	NodeImage string // the image the node is made from on a home that has none; "" → none is made (node-less)
	Domain    string // passed into every genesis; "" → "localhost"
	// Network: main, test or regtest — the home's, stored in <home>/network by its first start (see
	// NetworkName). "": the home's stored network; a NEW home given none is regtest, and a home made
	// before the file existed (a store and no file) is regtest, which every such home is. A value
	// that is not the stored one: the start is refused (ErrNetwork), nothing opened.
	Network string

	Kernels      int   // the pool's Size; 0 → GOMAXPROCS
	KernelMemory int   // the pool's MaxMemory; 0 → pool.DefaultMaxMemory
	Cache        int64 // Pebble's block cache, bytes; 0 → DefaultCache

	MaxBody        int64         // 0 → front.DefaultMaxBody
	AnswerWait     time.Duration // 0 → front.DefaultAnswerWait
	RequestTimeout time.Duration // 0 → front.DefaultRequestTimeout

	// WP-H9: the BRC-103 sessions' bounds (auth.Sessions); 0 → the defaults (65,536 over the host,
	// 1,024 per instance, 1 h idle).
	MaxSessions            int
	MaxSessionsPerInstance int
	SessionIdle            time.Duration

	Runtime     func() engine.Runtime // nil → wazero (mmap memory on linux)
	Broadcaster chain.Broadcaster     // nil → each broadcast logged, sent nowhere (WP-H6)
	Log         *slog.Logger          // nil → slog.Default()

	// Notices: a product's part of the pool's one sink (H1). Called with every notice of every
	// handle (the node's, the header holder's, every app instance's) AFTER the stock consumers, on
	// the frame's goroutine, inside the instance's turn for a writer: one instance's notices arrive
	// in the kernel's order. Same contract as the stock consumers: it must not block, must not call
	// the pool (nor the Front, nor anything that does), must not panic, and must not keep ns past the
	// call (each Notice's V is its own copy and may be kept). Use it as a wake-up only and read the
	// instance's event index (`events`) from your own marker; on a `failed` notice for a handle, read
	// again every name you follow on that handle (the kernel may have dropped emits of saves that did
	// commit, pool.Notice). Notices raised by the start's Recover reach it before Start returns. The
	// host raises two of its own on the same sink, V nil, on the caller's goroutine of StopInstance and
	// StartInstance (BUILD-host H5): NoticeStopped after an instance is stopped, NoticeStarted after
	// it is started again. Nil: none.
	Notices func(handle string, ns []pool.Notice)

	// HostNames (H2): exact host names that name an instance ("id.1sat.app" → "accounts"), the
	// front's table (front.Options.HostNames): a request at that host name, or a service asking
	// Front().InstanceOf for it, reaches that instance; a `/@<handle>` path still names its own.
	// Compared as front.HostKey gives them (case, port and a trailing dot do not matter). A name
	// may name a handle that is not an instance yet (404 until it is). Nil: none.
	HostNames map[string]string

	// DefaultInstance (BUILD-host-2 K3; the released SKEIN_ROOT_INSTANCE): the instance that serves a
	// request whose path and host name name no instance (front.Options.Default) — the bare origin
	// (http://127.0.0.1:<port>/), and a host name that is not in HostNames and whose first label
	// names no running instance — its path as sent. A bare-host POST /submit or /lookup goes by its
	// topic first (H2) and reaches it only when no name maps. A stopped or missing default instance
	// answers as any stopped or missing instance. "": none (exactly as before).
	DefaultInstance string

	// Origin and InstanceOrigin (BUILD-host-3; the released SKEIN_ROUTER_ORIGIN and SKEIN_INSTANCE_ORIGIN,
	// skein v0.9.1 router.ts:653, :685-689): what the instance card writes as an instance's `origin`
	// (OriginOf). Origin: this host's own origin, `{port}` the listener's port ("" → DefaultOrigin); a
	// path-only handle's origin is `<Origin>/@<handle>`. InstanceOrigin: any other instance's origin
	// template, `{handle}` and `{port}` filled in ("" → DefaultInstanceOrigin). Nothing else reads them.
	Origin         string
	InstanceOrigin string
}

// Host: a started host.
type Host struct {
	c   Config
	log *slog.Logger

	st   *pebble.Engine
	rt   engine.Runtime
	eng  *kernel.Engine
	au   *auth.Module
	ks   *keys.Keys
	ses  *auth.Sessions
	p    *pool.Pool
	svc  *chain.Service
	dl   *deliver.Deliverer
	wt   *chain.Watches // plan-facts-index step 5: apps' watch facts registered with the node
	sb   *Submits       // BUILD-pool-services S2: apps' submit facts submitted to their own rows
	m    *boot.Maker
	fr   *front.Front
	adm  *http.Server
	web  *http.Server
	addr net.Addr

	stopOnce sync.Once
	stopErr  error

	nodeLess bool // started with no chain node: svc and dl are nil

	status *ec.PrivateKey // the host's status service key (keys.ProviderKey(master, StatusKeyID))

	// H5: the stopped instances (stopped.go). stopMu guards stopped (read on every pool call);
	// stateOp makes stops and starts one at a time; unrecovered: stopped at this start, Recover not
	// run yet (guarded by stateOp after the start).
	stopMu      sync.RWMutex
	stopped     map[string]bool
	stateOp     sync.Mutex
	unrecovered map[string]bool
	sink        func(handle string, ns []pool.Notice) // the pool's one sink (stopped.go raises host notices on it)

	tp *topics // H2: the served names a bare-host /submit and /lookup are routed by (topics.go)

	network string // the home's (homeNetwork)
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
	if c.Node == "" {
		c.Node = boot.DefaultNode
	}
	if c.Domain == "" {
		c.Domain = "localhost"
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
	h := &Host{c: c, log: c.Log}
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
	// 1a. The shared-key mode's key, read before anything is made (WP-H4's master key otherwise, at 3).
	var one *ec.PrivateKey
	if c.KeyFile != "" {
		var err error
		if one, err = oneKey(c.Home, c.KeyFile); err != nil {
			return err
		}
	}
	// 1b. The home's network (stored by its first start).
	network, err := homeNetwork(c.Home, c.Network)
	if err != nil {
		return err
	}
	h.network = network
	// 2. The store.
	st, err := pebble.Open(filepath.Join(c.Home, StoreDir), pebble.Options{Node: c.Node, CacheSize: c.Cache})
	if err != nil {
		return fmt.Errorf("host: could not open %s (is another host running on this home?): %w", filepath.Join(c.Home, StoreDir), err)
	}
	h.st = st
	// 2b. The stopped instances (H5), before anything runs on them.
	if err := h.loadStopped(); err != nil {
		return fmt.Errorf("host: reading the stopped instances: %w", err)
	}
	// 3. The keys: the shared key (1a), else the home's master key. The service keys derive from
	// either the same way.
	root := one
	if one != nil {
		h.ks = keys.OneKey(one)
	} else {
		if root, err = keys.MasterKeyFile(c.Home); err != nil {
			return fmt.Errorf("host: the master key: %w", err)
		}
		h.ks = keys.Master(root, 0)
	}
	if h.status, err = keys.ProviderKey(root, StatusKeyID); err != nil {
		return fmt.Errorf("host: the status key: %w", err)
	}
	// 4. The kernel.
	h.rt = c.Runtime()
	if h.eng, err = kernel.NewEngine(h.rt, kernelwasm.Bytes()); err != nil {
		return err
	}
	// WP-H9: the BRC-103/104 module on the same engine, its key work the instances' own keys.
	if h.au, err = auth.New(h.rt, authwasm.Bytes(), h.ks.Answer); err != nil {
		return err
	}
	// Whether this host has a chain node: its instance is there, or the node image makes it now.
	handles, err := instances(st)
	if err != nil {
		return fmt.Errorf("host: listing the instances: %w", err)
	}
	hasNode := contains(handles, c.Node)
	h.nodeLess = !hasNode && c.NodeImage == ""
	var holders []string // instances other than the node that hold the chain app (own_chain)
	if !hasNode && len(handles) > 0 {
		if holders, err = chainHolders(st); err != nil {
			return fmt.Errorf("host: reading the instance records: %w", err)
		}
	}
	// 5, 6. The pool, the chain service, delivery, the maker, the front, through one sink. With no
	// node: no chain service, no delivery; the pool answers no chain and the sink is the front's.
	pc := pool.Config{Engine: h.eng, Store: st, Size: c.Kernels, MaxMemory: c.KernelMemory, Wallet: h.ks.Answer, Log: h.log, Stopped: h.Stopped,
		Facts: h.answerFacts} // S1: the wired instance's facts (facts.go)
	hook := c.Notices // H1: a product's, after the stock consumers
	h.tp = newTopics(h)
	if h.nodeLess {
		pc.Notices = func(handle string, ns []pool.Notice) {
			h.fr.Notices(handle, ns)
			h.tp.Notices(handle, ns)
			if hook != nil {
				hook(handle, ns)
			}
		}
	} else {
		pc.Chain = func(ctx context.Context, a *pool.Asker, v []byte) ([]byte, error) { return h.svc.Answer(ctx, a, v) }
		pc.Notices = func(handle string, ns []pool.Notice) {
			h.svc.Notices(handle, ns) // node only: broadcasts; the running registration's events
			h.dl.Notices(handle, ns)  // node only: wake-ups; `failed` → a pass
			h.wt.Notices(handle, ns)  // not the node: an app's watch fact → registered with the node
			h.sb.Notices(handle, ns)  // not the node: an app's submit fact → submitted to its own row
			h.fr.Notices(handle, ns)  // `answered` → the waiting request
			h.tp.Notices(handle, ns)  // a registration fact → the bare-host routes read again
			if hook != nil {
				hook(handle, ns)
			}
		}
	}
	h.sink = pc.Notices
	if h.p, err = pool.New(pc); err != nil {
		return err
	}
	h.ses = auth.NewSessions(c.MaxSessions, c.MaxSessionsPerInstance, c.SessionIdle)
	fo := front.Options{Pool: h.p, Store: st, MaxBody: c.MaxBody, AnswerWait: c.AnswerWait, RequestTimeout: c.RequestTimeout, Log: h.log,
		Auth: h.au, Sessions: h.ses, HostNames: c.HostNames, Stopped: h.Stopped, Route: h.tp.Route, Default: c.DefaultInstance,
		Card: h.Card} // BUILD-host-3 (card.go)
	if !h.nodeLess {
		if h.svc, err = chain.New(h.p, chain.Config{Node: c.Node, Network: h.network, Broadcaster: c.Broadcaster, Log: h.log}); err != nil {
			return err
		}
		if h.dl, err = deliver.New(deliver.Config{Pool: h.p, Store: st, Node: c.Node, Log: h.log, Stopped: h.Stopped}); err != nil {
			return err
		}
		if h.wt, err = chain.NewWatches(h.svc, chain.WatchesConfig{Instances: h.watchInstances, Stopped: h.Stopped, Log: h.log}); err != nil {
			return err
		}
		h.sb = newSubmits(h) // S2 (submits.go)
		fo.Chain, fo.Deliver = h.svc, h.dl
	}
	h.m = boot.New(boot.Config{Pool: h.p, Store: st, Keys: h.ks, Domain: c.Domain, Network: h.network, Node: c.Node, Log: h.log})
	h.fr = front.New(fo)
	// 7. The node.
	switch {
	case hasNode:
		if c.NodeImage != "" {
			h.log.Info("host: the home has its node; the node image is not used", "node", c.Node)
		}
	case h.nodeLess:
		if len(holders) > 0 {
			h.log.Warn("host: no chain node named "+c.Node+", and instances here hold the chain app; if one of them is this home's node, start with -node <its handle>", "node", c.Node, "holders", strings.Join(holders, ", "))
		}
		h.log.Info("host: no chain node: requests that need the chain are refused (give -node-image <folder> at a start to make the node)", "node", c.Node)
	default:
		// The one check (WP-H10): a node is not made beside an instance that already holds the
		// chain app, so a changed -node setting does not silently make a second node.
		if len(holders) > 0 {
			return fmt.Errorf("host: not making the node %q: the instance(s) %s here already hold the chain app; if one of them is this home's node, start with -node <its handle>", c.Node, strings.Join(holders, ", "))
		}
		img, err := filepath.Abs(c.NodeImage)
		if err != nil {
			return err
		}
		// The node made here grants the chain app's role `chain.status` ("the host's status service:
		// posts a rejection (/chain/rejected); granted to its own key") to this host's status key.
		in, err := h.m.CreateGranting(ctx, c.Node, img, map[string][]string{StatusRole: {hex.EncodeToString(h.status.PubKey().Compressed())}})
		if err != nil {
			return fmt.Errorf("host: making the node %q from %s: %w", c.Node, img, err)
		}
		h.log.Info("host: the node made", "node", c.Node, "image", img, "genesis", in.Genesis)
	}
	// 8. Recover: the node first, alone (unless just made: a boot counts as the start); then every
	// other instance through Kernels workers.
	if hasNode {
		if err := h.p.Recover(ctx, c.Node); err != nil {
			return fmt.Errorf("host: recovering the node %q: %w", c.Node, err)
		}
	}
	if err := h.recoverAll(ctx, handles); err != nil {
		return err
	}
	// 9, 10. Delivery resumed (a host with a node only; step 3: the node keeps its headers itself,
	// so there is no header holder's record to tell it).
	if !h.nodeLess {
		if err := h.dl.Resume(ctx); err != nil {
			return fmt.Errorf("host: resuming delivery: %w", err)
		}
		// plan-facts-index step 5: every instance's watch facts read; each the node lacks, sent.
		if err := h.wt.Start(); err != nil {
			return fmt.Errorf("host: starting the watches: %w", err)
		}
		// S2: every instance's submit facts read; each not done, submitted.
		if err := h.sb.Start(); err != nil {
			return fmt.Errorf("host: starting the submits: %w", err)
		}
	}
	// 10b. The served names the bare-host routes go by (H2), read before the front listens.
	if err := h.tp.start(handles); err != nil {
		h.log.Warn("host: registrations not read for the bare-host routes (read again at the instance's next notice)", "error", err)
	}
	// 11. The admin socket.
	al, err := admin.Listen(filepath.Join(c.Home, SocketName))
	if err != nil {
		return fmt.Errorf("host: %w", err)
	}
	var ah http.Handler = admin.Handler(h.m, h)
	if h.nodeLess {
		ah = h.nodeLater(ah)
	}
	h.adm = &http.Server{Handler: ah, ErrorLog: slog.NewLogLogger(h.log.Handler(), slog.LevelWarn)}
	go h.adm.Serve(al)
	// 12. HTTP.
	if c.Listen != "" {
		l, err := net.Listen("tcp", c.Listen)
		if err != nil {
			return fmt.Errorf("host: listening on %s: %w", c.Listen, err)
		}
		h.web = h.Server(h.fr)
		h.addr = l.Addr()
		go h.web.Serve(l)
		h.log.Info("listening", "addr", h.addr.String(), "home", c.Home, "node", c.Node, "engine", h.eng.Name())
	}
	return nil
}

// nodeLater: on a node-less host, the admin requests as given; once a create has made the node's
// instance, one Info line: this running host does not use it; the next start does (WP-H10).
func (h *Host) nodeLater(next http.Handler) http.Handler {
	var told atomic.Bool
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(w, r)
		if r.Method != http.MethodPost || told.Load() {
			return
		}
		if _, ok, err := h.st.Record(store.InstanceKey(h.c.Node)); err == nil && ok && !told.Swap(true) {
			h.log.Info("host: the node's instance was made; this host runs without a chain node until the next start, which wires the chain service and delivery", "node", h.c.Node)
		}
	})
}

// recoverAll: Recover of every handle but the node, through Kernels workers. Any failure: the host
// does not start, every failed handle named (planner's ruling Q2).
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
				if err := h.p.Recover(ctx, hd); err != nil {
					mu.Lock()
					failed = append(failed, hd)
					errs = append(errs, fmt.Errorf("%s: %w", hd, err))
					mu.Unlock()
				}
			}
		}()
	}
	for _, hd := range handles {
		if hd == h.c.Node {
			continue
		}
		if h.Stopped(hd) { // H5: nothing runs on it; its start recovers it
			h.unrecovered[hd] = true
			continue
		}
		work <- hd
	}
	close(work)
	wg.Wait()
	if len(failed) > 0 {
		sort.Strings(failed)
		return fmt.Errorf("host: not started: Recover failed for %s: %w", strings.Join(failed, ", "), errors.Join(errs...))
	}
	return nil
}

// ErrKeyModes: a shared-key start (Config.KeyFile) on a home that holds a master key.
var ErrKeyModes = errors.New("host: two key modes")

// oneKey: the shared key in file, read and never made, refused when home holds a master key (the
// released host's refusal of SKEIN_KEY_FILE beside the master key's settings: "two modes: set one").
// No key material is in any error.
func oneKey(home, file string) (*ec.PrivateKey, error) {
	master := filepath.Join(home, keys.MasterKeyName)
	if _, err := os.Lstat(master); err == nil {
		return nil, fmt.Errorf("%w: a key file (one key for every instance) was given, and the home holds %s (a key derived per instance): a home is one of the two modes", ErrKeyModes, master)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("host: %s: %w", master, err)
	}
	if _, err := os.Stat(file); errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("host: the key file %s: no such file (a shared-key host is provisioned with its key: it is never made here)", file)
	}
	k, err := keys.ReadKeyFile(file)
	if err != nil {
		return nil, fmt.Errorf("host: the key file: %w", err)
	}
	return k, nil
}

// checkHome: the home is made 0700 when absent. An existing home is used as it is, whatever it
// holds: there is one home for the host, whichever version of it runs there. The store is made
// beside what is there (the released skein host's host.db, store.sqlite and host.env are left
// alone), and the master key file found there is the key: the key and the store have nothing to
// do with each other. Group or other permission bits on the home: a warning (the admin socket's
// only guard is its 0600 mode, set after bind).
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

// HomeNetwork: the network stored in home's network file; ok false when the home has none (a new
// home, or one made before the file existed). A file that names no network is an error.
func HomeNetwork(home string) (network string, ok bool, err error) {
	b, err := os.ReadFile(filepath.Join(home, NetworkName))
	if errors.Is(err, fs.ErrNotExist) {
		return "", false, nil
	} else if err != nil {
		return "", false, fmt.Errorf("%w: %v", ErrNetwork, err)
	}
	n := strings.TrimSpace(string(b))
	if !ValidNetwork(n) {
		return "", false, fmt.Errorf("%w: %s names %q, not main, test or regtest", ErrNetwork, filepath.Join(home, NetworkName), n)
	}
	return n, true, nil
}

// homeNetwork: the home's network. Stored: it, and a different want is refused. Not stored: want
// ("" → regtest), written to the file — on a new home, and on a home made before the file existed
// (it has a store), which is regtest whatever is wanted (a different want is refused, nothing
// written).
func homeNetwork(home, want string) (string, error) {
	if want != "" && !ValidNetwork(want) {
		return "", fmt.Errorf("%w: %q is not main, test or regtest", ErrNetwork, want)
	}
	stored, ok, err := HomeNetwork(home)
	if err != nil {
		return "", err
	}
	if ok {
		if want != "" && want != stored {
			return "", fmt.Errorf("%w: the home %s is for %s; started for %s (a home is one network for good)", ErrNetwork, home, stored, want)
		}
		return stored, nil
	}
	n := want
	if _, err := os.Stat(filepath.Join(home, StoreDir)); err == nil {
		// A home made before the network file: regtest, the only network such a home could be.
		if want != "" && want != Regtest {
			return "", fmt.Errorf("%w: the home %s was made before homes stored their network, so it is regtest; started for %s", ErrNetwork, home, want)
		}
		n = Regtest
	} else if n == "" {
		n = Regtest
	}
	if err := os.WriteFile(filepath.Join(home, NetworkName), []byte(n+"\n"), 0o600); err != nil {
		return "", fmt.Errorf("%w: writing %s: %v", ErrNetwork, filepath.Join(home, NetworkName), err)
	}
	return n, nil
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

// chainHolders: the handles whose instance record says the instance holds the chain app
// (`own_chain` true in the kernel's MADE answer, WP-H5). A record without that field (not made by
// boot) holds none.
func chainHolders(st store.Engine) ([]string, error) {
	var out []string
	err := st.ScanRecords([]byte{'i'}, func(k, v []byte) error {
		m, err := dagcbor.Map(v)
		if err != nil {
			return fmt.Errorf("the record of %q: %w", k[1:], err)
		}
		if own, _ := m["own_chain"].(bool); own {
			out = append(out, string(k[1:]))
		}
		return nil
	})
	return out, err
}

// instances: every handle with an instance record (the records' keys; no record is decoded).
// watchInstances: the instances as chain.Watches reads them, from the instance records; a record that
// is not an instance record of the maker's (it cannot be decoded) is left out.
func (h *Host) watchInstances() ([]chain.WatchInstance, error) {
	handles, err := instances(h.st)
	if err != nil {
		return nil, err
	}
	out := make([]chain.WatchInstance, 0, len(handles))
	for _, hd := range handles {
		in, ok, err := h.m.Get(hd)
		if err != nil || !ok {
			h.log.Debug("host: an instance record not read for its watches", "handle", hd, "error", err)
			continue
		}
		out = append(out, chain.WatchInstance{Handle: in.Handle, Apps: in.Apps, OwnChain: in.OwnChain})
	}
	return out, nil
}

func instances(st store.Engine) ([]string, error) {
	var out []string
	err := st.ScanRecords([]byte{'i'}, func(k, _ []byte) error {
		out = append(out, string(k[1:]))
		return nil
	})
	return out, err
}

func contains(xs []string, x string) bool {
	for _, y := range xs {
		if y == x {
			return true
		}
	}
	return false
}

// Stop: the STOP sequence. ctx is the grace: past it the HTTP and admin connections are closed;
// running kernel frames still finish. Safe to call more than once.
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
		if h.adm != nil {
			if err := h.adm.Shutdown(ctx); err != nil {
				h.adm.Close()
			}
		}
		errs = append(errs, h.close())
		h.stopErr = errors.Join(errs...)
		h.log.Info("host: stopped")
	})
	return h.stopErr
}

// close: the watches, delivery, the pool, the kernel, the store, as far as they were opened.
func (h *Host) close() error {
	var errs []error
	if h.adm != nil {
		h.adm.Close()
	}
	if h.web != nil {
		h.web.Close()
	}
	if h.sb != nil {
		h.sb.Close()
	}
	if h.wt != nil {
		h.wt.Close()
	}
	if h.tp != nil {
		h.tp.close()
	}
	if h.dl != nil {
		errs = append(errs, h.dl.Close())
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
	if h.rt != nil {
		errs = append(errs, h.rt.Close())
	}
	if h.st != nil {
		errs = append(errs, h.st.Close())
	}
	return errors.Join(errs...)
}

// Network: the home's network (main, test or regtest).
func (h *Host) Network() string { return h.network }

// StatusKeyID and StatusRole: the host's status service key is keys.ProviderKey(master,
// StatusKeyID); a node this host makes grants it the chain app's role StatusRole, the one that may
// post a rejection at /chain/rejected.
const (
	StatusKeyID = "status"
	StatusRole  = "chain.status"
)

// StatusKey: the host's status service key — the key a rejection is attested by at the node's
// /chain/rejected (a signed request; the kernel checks the signature and the role). A node made by
// this host grants it StatusRole; a node made before that (or from elsewhere) may not, and then
// the node refuses the attestation.
func (h *Host) StatusKey() *ec.PrivateKey { return h.status }

// Addr: the HTTP listener's address (nil when Config.Listen was "").
func (h *Host) Addr() net.Addr { return h.addr }

// Server: an http.Server for handler with exactly the limits the host gives its own (H1):
// ReadHeaderTimeout, ReadTimeout = the configured request timeout, WriteTimeout = that + 10 s,
// IdleTimeout, MaxHeaderBytes, and the ErrorLog on the host's logger. Not listening, not started.
// For a product started with Listen "" that serves the front (Front()) beside its own handlers on one
// listener: the product owns listening, serving and shutting it down, and stops it before Stop.
// The host's own listener is built by this same function.
func (h *Host) Server(handler http.Handler) *http.Server {
	rt := h.c.RequestTimeout
	if rt <= 0 {
		rt = front.DefaultRequestTimeout
	}
	return &http.Server{Handler: handler, ReadHeaderTimeout: readHeaderTimeout, ReadTimeout: rt,
		WriteTimeout: rt + 10*time.Second, IdleTimeout: idleTimeout, MaxHeaderBytes: maxHeaderBytes,
		ErrorLog: slog.NewLogLogger(h.log.Handler(), slog.LevelWarn)}
}

// Front: the HTTP handler (for httptest).
func (h *Host) Front() *front.Front { return h.fr }

// Pool: the kernel pool (views of an instance, e.g. `delivered`, `events`).
func (h *Host) Pool() *pool.Pool { return h.p }

// Chain: the chain service (TakeHeaders, OfferProof: step 1 feeds headers and proofs through Go);
// nil on a host started with no chain node.
func (h *Host) Chain() *chain.Service { return h.svc }

// Deliver: delivery of the node's events (WaitLatest); nil on a host started with no chain node.
func (h *Host) Deliver() *deliver.Deliverer { return h.dl }

// Watches: the apps' watch facts registered with the node (nil with no node).
func (h *Host) Watches() *chain.Watches { return h.wt }

// Node: the handle of the install's chain node (Config.Node; on a node-less host the handle a node
// would have).
func (h *Host) Node() string { return h.c.Node }

// Maker: making instances in-process (the admin socket does the same).
func (h *Host) Maker() *boot.Maker { return h.m }

// Store: the store.
func (h *Host) Store() store.Engine { return h.st }

// Socket: the admin socket's path.
func (h *Host) Socket() string { return filepath.Join(h.c.Home, SocketName) }

// Sessions: the host's BRC-103 sessions (WP-H9; in memory, empty at every start).
func (h *Host) Sessions() *auth.Sessions { return h.ses }

// Keys: the host's keys, the ones the pool, the BRC-103/104 module and the maker use (H1: a product's
// own service takes an instance's go-sdk wallet from them, Keys.Wallet).
func (h *Host) Keys() *keys.Keys { return h.ks }

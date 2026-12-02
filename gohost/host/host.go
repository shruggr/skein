// Package host is the whole server program as one Go value: it opens the store, the keys and the
// kernel pool, wires the chain service, delivery and the HTTP front through ONE sink, makes the node
// on a home that has none, finishes what a stop left half-done (Recover of every instance, the chain
// service's Start, delivery's Resume), then serves the admin socket and HTTP. Stop undoes it in
// order. The binary (cmd/skein) and the end-to-end tests drive this same code; nothing in it is a
// test operation.
package host

import (
	"context"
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

	"github.com/shruggr/skein/gohost/admin"
	"github.com/shruggr/skein/gohost/boot"
	"github.com/shruggr/skein/gohost/chain"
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

// Network: step 1 runs regtest only. It is written into every genesis and is the header holder's,
// so a later change needs it stored per home; until then it is a constant, not a setting.
const Network = "regtest"

// DefaultCache: Pebble's block cache (research F §4.4, §6: Pebble's 8 MB held almost nothing of a
// node's working set; 256 MB gave 95 % hits and a registration −30 % on disk while holding ≈15 MB).
const DefaultCache = 128 << 20

// The home's own files: what makes a folder this host's home.
const (
	StoreDir   = "store"     // the Pebble database
	SocketName = "host.sock" // the admin socket (WP-H5)
	// the master key: keys.MasterKeyFile(home) → <home>/master.key (WP-H4)
)

// HTTP server limits (constants, not settings).
const (
	readHeaderTimeout = 10 * time.Second
	idleTimeout       = 120 * time.Second
	maxHeaderBytes    = 64 << 10
)

// Config of a host. Home is required.
type Config struct {
	Home      string // SKEIN_HOME: store/, master.key, host.sock
	Listen    string // the HTTP address ("127.0.0.1:0" in tests); "" → no HTTP listener (use Front())
	Node      string // the node's handle; "" → boot.DefaultNode
	NodeImage string // the image the node is made from on a home that has none
	Domain    string // passed into every genesis; "" → "localhost"

	Kernels      int   // the pool's Size; 0 → GOMAXPROCS
	KernelMemory int   // the pool's MaxMemory; 0 → pool.DefaultMaxMemory
	Cache        int64 // Pebble's block cache, bytes; 0 → DefaultCache

	MaxBody        int64         // 0 → front.DefaultMaxBody
	AnswerWait     time.Duration // 0 → front.DefaultAnswerWait
	RequestTimeout time.Duration // 0 → front.DefaultRequestTimeout

	Runtime     func() engine.Runtime // nil → wazero (mmap memory on linux)
	Broadcaster chain.Broadcaster     // nil → each broadcast logged, sent nowhere (WP-H6)
	Log         *slog.Logger          // nil → slog.Default()
}

// Host: a started host.
type Host struct {
	c   Config
	log *slog.Logger

	st   *pebble.Engine
	rt   engine.Runtime
	eng  *kernel.Engine
	p    *pool.Pool
	svc  *chain.Service
	dl   *deliver.Deliverer
	m    *boot.Maker
	fr   *front.Front
	adm  *http.Server
	web  *http.Server
	addr net.Addr

	stopOnce sync.Once
	stopErr  error
}

// Start: the START sequence (wp/H8-plan.md §2). On any failure everything it opened is closed again
// and the error says what failed.
func Start(ctx context.Context, c Config) (*Host, error) {
	if c.Home == "" {
		return nil, errors.New("host: no home (SKEIN_HOME)")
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
	// 2. The store.
	st, err := pebble.Open(filepath.Join(c.Home, StoreDir), pebble.Options{Node: c.Node, CacheSize: c.Cache})
	if err != nil {
		return fmt.Errorf("host: could not open %s (is another host running on this home?): %w", filepath.Join(c.Home, StoreDir), err)
	}
	h.st = st
	// 3. The keys.
	master, err := keys.MasterKeyFile(c.Home)
	if err != nil {
		return fmt.Errorf("host: the master key: %w", err)
	}
	ks := keys.Master(master, 0)
	// 4. The kernel.
	h.rt = c.Runtime()
	if h.eng, err = kernel.NewEngine(h.rt, kernelwasm.Bytes()); err != nil {
		return err
	}
	// 5, 6. The pool, the chain service, delivery, the maker, the front, through one sink.
	sink := func(handle string, ns []pool.Notice) {
		h.svc.Notices(handle, ns) // node only: broadcasts; the running registration's events
		h.dl.Notices(handle, ns)  // node only: wake-ups; `failed` → a pass
		h.fr.Notices(handle, ns)  // `answered` → the waiting request
	}
	h.p, err = pool.New(pool.Config{Engine: h.eng, Store: st, Size: c.Kernels, MaxMemory: c.KernelMemory,
		Wallet:  ks.Answer,
		Chain:   func(ctx context.Context, a *pool.Asker, v []byte) ([]byte, error) { return h.svc.Answer(ctx, a, v) },
		Notices: sink, Log: h.log})
	if err != nil {
		return err
	}
	if h.svc, err = chain.New(h.p, chain.Config{Node: c.Node, Network: Network, Broadcaster: c.Broadcaster, Log: h.log}); err != nil {
		return err
	}
	if h.dl, err = deliver.New(deliver.Config{Pool: h.p, Store: st, Node: c.Node, Log: h.log}); err != nil {
		return err
	}
	h.m = boot.New(boot.Config{Pool: h.p, Store: st, Keys: ks, Domain: c.Domain, Network: Network, Node: c.Node, Log: h.log})
	h.fr = front.New(front.Options{Pool: h.p, Chain: h.svc, Deliver: h.dl, Store: st,
		MaxBody: c.MaxBody, AnswerWait: c.AnswerWait, RequestTimeout: c.RequestTimeout, Log: h.log})
	// 7. The node.
	handles, err := instances(st)
	if err != nil {
		return fmt.Errorf("host: listing the instances: %w", err)
	}
	made := false
	if !contains(handles, c.Node) {
		if len(handles) > 0 {
			return fmt.Errorf("host: this home has instances (%s) but no node named %q: was the node setting changed?", strings.Join(handles, ", "), c.Node)
		}
		if c.NodeImage == "" {
			return fmt.Errorf("host: no node yet: give -node-image <folder>, an image whose etc/apps.json installs the chain app")
		}
		img, err := filepath.Abs(c.NodeImage)
		if err != nil {
			return err
		}
		in, err := h.m.Create(ctx, c.Node, img)
		if err != nil {
			return fmt.Errorf("host: making the node %q from %s: %w", c.Node, img, err)
		}
		h.log.Info("host: the node made", "node", c.Node, "image", img, "genesis", in.Genesis)
		made = true
		handles = []string{c.Node}
	} else if c.NodeImage != "" {
		h.log.Info("host: the home has its node; the node image is not used", "node", c.Node)
	}
	// 8. Recover: the node first, alone; then every other instance through Kernels workers.
	if !made {
		if err := h.p.Recover(ctx, c.Node); err != nil {
			return fmt.Errorf("host: recovering the node %q: %w", c.Node, err)
		}
	}
	if err := h.recoverAll(ctx, handles); err != nil {
		return err
	}
	// 9, 10. The header holder's record to the node; delivery resumed.
	if _, _, err := h.svc.Start(ctx); err != nil {
		return fmt.Errorf("host: telling the node the header holder's record: %w", err)
	}
	if err := h.dl.Resume(ctx); err != nil {
		return fmt.Errorf("host: resuming delivery: %w", err)
	}
	// 11. The admin socket.
	al, err := admin.Listen(filepath.Join(c.Home, SocketName))
	if err != nil {
		return fmt.Errorf("host: %w", err)
	}
	h.adm = &http.Server{Handler: admin.Handler(h.m), ErrorLog: slog.NewLogLogger(h.log.Handler(), slog.LevelWarn)}
	go h.adm.Serve(al)
	// 12. HTTP.
	if c.Listen != "" {
		l, err := net.Listen("tcp", c.Listen)
		if err != nil {
			return fmt.Errorf("host: listening on %s: %w", c.Listen, err)
		}
		rt := c.RequestTimeout
		if rt <= 0 {
			rt = front.DefaultRequestTimeout
		}
		h.web = &http.Server{Handler: h.fr, ReadHeaderTimeout: readHeaderTimeout, ReadTimeout: rt,
			WriteTimeout: rt + 10*time.Second, IdleTimeout: idleTimeout, MaxHeaderBytes: maxHeaderBytes,
			ErrorLog: slog.NewLogLogger(h.log.Handler(), slog.LevelWarn)}
		h.addr = l.Addr()
		go h.web.Serve(l)
		h.log.Info("listening", "addr", h.addr.String(), "home", c.Home, "node", c.Node, "engine", h.eng.Name())
	}
	return nil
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
		if hd != h.c.Node {
			work <- hd
		}
	}
	close(work)
	wg.Wait()
	if len(failed) > 0 {
		sort.Strings(failed)
		return fmt.Errorf("host: not started: Recover failed for %s: %w", strings.Join(failed, ", "), errors.Join(errs...))
	}
	return nil
}

// checkHome: the home is made 0700 when absent. An existing home is this host's when it is empty
// or holds this host's store/ (the store is opened before any other file of the home is written);
// anything else — e.g. the released skein host's home, which holds host.db, store.sqlite and
// host.env and no store/ — is refused, nothing written into it. Group or other permission bits on
// the home: a warning (the admin socket's only guard is its 0600 mode, set after bind).
func checkHome(home string, log *slog.Logger) error {
	entries, err := os.ReadDir(home)
	if errors.Is(err, fs.ErrNotExist) {
		return os.MkdirAll(home, 0o700)
	}
	if err != nil {
		return fmt.Errorf("host: the home %s: %w", home, err)
	}
	if len(entries) > 0 {
		st, err := os.Stat(filepath.Join(home, StoreDir))
		if err != nil || !st.IsDir() {
			names := make([]string, 0, 4)
			for i, e := range entries {
				if i == 4 {
					names = append(names, "…")
					break
				}
				names = append(names, e.Name())
			}
			return fmt.Errorf("host: %s holds files (%s) and no %s/: it is not this host's home (it may be the released skein host's); give another SKEIN_HOME", home, strings.Join(names, ", "), StoreDir)
		}
	}
	if st, err := os.Stat(home); err == nil && st.Mode().Perm()&0o077 != 0 {
		log.Warn("host: the home can be read by others than its owner (0700 is expected)", "home", home, "mode", st.Mode().Perm().String())
	}
	return nil
}

// instances: every handle with an instance record (the records' keys; no record is decoded).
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

// close: delivery, the pool, the kernel, the store, as far as they were opened.
func (h *Host) close() error {
	var errs []error
	if h.adm != nil {
		h.adm.Close()
	}
	if h.web != nil {
		h.web.Close()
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
	if h.rt != nil {
		errs = append(errs, h.rt.Close())
	}
	if h.st != nil {
		errs = append(errs, h.st.Close())
	}
	return errors.Join(errs...)
}

// Addr: the HTTP listener's address (nil when Config.Listen was "").
func (h *Host) Addr() net.Addr { return h.addr }

// Front: the HTTP handler (for httptest).
func (h *Host) Front() *front.Front { return h.fr }

// Pool: the kernel pool (views of an instance, e.g. `delivered`, `events`).
func (h *Host) Pool() *pool.Pool { return h.p }

// Chain: the chain service (TakeHeaders, OfferProof: step 1 feeds headers and proofs through Go).
func (h *Host) Chain() *chain.Service { return h.svc }

// Deliver: delivery of the node's events (WaitLatest).
func (h *Host) Deliver() *deliver.Deliverer { return h.dl }

// Maker: making instances in-process (the admin socket does the same).
func (h *Host) Maker() *boot.Maker { return h.m }

// Store: the store.
func (h *Host) Store() store.Engine { return h.st }

// Socket: the admin socket's path.
func (h *Host) Socket() string { return filepath.Join(h.c.Home, SocketName) }

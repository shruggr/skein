package host

import (
	"context"
	cryptorand "crypto/rand"
	"errors"
	"fmt"
	"io"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"github.com/shruggr/skein/host-go/door"
	"github.com/shruggr/skein/host-go/hostdb"
	"github.com/shruggr/skein/host-go/kernel"
	"github.com/shruggr/skein/host-go/machine"
	"github.com/shruggr/skein/host-go/membership"
	"github.com/shruggr/skein/host-go/store"
	"github.com/shruggr/skein/host-go/wallet"
)

// Host is the instance manager (the Router's manager half). Safe for concurrent use.
type Host struct {
	o    Options
	rand io.Reader // Options.Rand behind a lock (draws come from several goroutines)

	chain *machine.Machine // the host chain's holder (WasmHost.holder, over store.ChainSet)

	answers door.Answers // the kernels' `answered` notices, by entry (door.ts)

	mu           sync.Mutex
	loaded       *ordered[*Loaded]                   // insertion order, as the Router's Map
	loading      map[string]*loadCall                // a load in progress, shared by every Hydrate of it
	views        map[string]*view                    // the machine each handle has (WasmHost.views): a reopen waits for a stopping one
	sentChain    map[string]string                   // the host chain record each running instance was last sent (its CID text)
	unpublished  map[string]bool                     // rows being created: hydrated before they are enabled
	queues       map[string]chan struct{}            // Serial: the tail of each instance's queue
	early        map[string]*ordered[map[string]any] // the early proofs, per instance, by proofKey
	holding      *ordered[*ordered[struct{}]]        // txid → the instances holding it (unsettled)
	owed         *ordered[*hostdb.Charge]            // the fuel not yet written: instance\0caller\0op
	announceTail map[string]chan struct{}            // each instance's announcement chain
	announceHeld map[string]bool
	announced    *ordered[struct{}] // "<handle> <txid> <topic>" published in this run (router.ts `announced`, at most 100 000)
	memberTail   map[string]chan struct{} // each instance's membership events, applied in order (p2p.go topicEvent)
	stopped      bool

	statusOnce   sync.Once
	statusWallet *wallet.Wallet

	intake   sync.Mutex // the one header intake: one run at a time
	recentMu sync.Mutex
	recent   *ordered[*headersCall] // WasmHost.recent: a run in flight or just answered, shared

	syncing      counter // the work that follows a step (settle, chain events, the announcement chains)
	inflight     counter // Carry calls (the front's): Close waits for them
	emitsStopped atomic.Bool
	stopping     chan struct{}
	quit         chan struct{} // the idle reaper's and the ledger's tickers
	closeOnce    sync.Once
	closeErr     error
}

// Loaded is an instance whose machine runs (router.ts Loaded): its row as loaded, its identity and
// wallet, its machine, its genesis; the route table as last followed (unexported).
type Loaded struct {
	Row      hostdb.Row
	Identity string
	Wallet   *wallet.Wallet
	Machine  *machine.Machine
	Genesis  map[string]any

	mu          sync.Mutex
	dispatchTip string
	rows        []map[string]any
	hasRows     bool
	subs        []membership.Subscription // its apps' membership (router.ts Loaded subs/beacons/live): folded at load, then followed
	beacons     []membership.Beacon
	live        []membership.Live
}

type loadCall struct {
	done chan struct{}
	l    *Loaded
	err  error
}

// view is one handle's machine as WasmHost holds it: stopping once its stop began (or the host's).
type view struct {
	m        *machine.Machine
	stopping atomic.Bool
}

func gone(m *machine.Machine) bool {
	select {
	case <-m.Done():
		return true
	default:
		return false
	}
}

// New makes the host and opens the host chain's holder (a machine over store.ChainSet, Engine.RunChain).
// The idle reaper (IdleMs > 0) and the ledger's flush start here, as the Router's timers do.
func New(o Options) (*Host, error) {
	switch {
	case o.DB == nil:
		return nil, errors.New("host: Options.DB (host.db) is required")
	case o.Store == nil || o.Spec == "":
		return nil, errors.New("host: Options.Store and Options.Spec (the host's store) are required")
	case o.Kernel == nil:
		return nil, errors.New("host: Options.Kernel is required")
	case o.Keys == nil:
		return nil, errors.New("host: Options.Keys (the key holder) is required")
	case o.Images == nil:
		return nil, errors.New("host: Options.Images (the image resolver) is required")
	}
	r := o.Rand
	if r == nil {
		r = cryptorand.Reader
	}
	h := &Host{
		o: o, rand: &lockedReader{r: r},
		loaded: newOrdered[*Loaded](), loading: map[string]*loadCall{}, views: map[string]*view{},
		sentChain: map[string]string{}, unpublished: map[string]bool{}, queues: map[string]chan struct{}{},
		early: map[string]*ordered[map[string]any]{}, holding: newOrdered[*ordered[struct{}]](),
		owed: newOrdered[*hostdb.Charge](), announceTail: map[string]chan struct{}{}, announceHeld: map[string]bool{}, announced: newOrdered[struct{}](), memberTail: map[string]chan struct{}{},
		recent: newOrdered[*headersCall](), stopping: make(chan struct{}), quit: make(chan struct{}),
	}
	set, err := o.Store.Set(store.ChainSet, false)
	if err != nil {
		return nil, err
	}
	h.chain, err = machine.OpenChain(o.Kernel, set, h.chainNetwork(), kernel.Hooks{
		Notify: func(op string, v []byte) {
			if op == "say" || op == "panic" {
				h.say("kernel", "host chain: "+string(v))
			}
		},
	})
	if err != nil {
		return nil, err
	}
	if o.IdleMs > 0 {
		every := o.IdleMs / 4
		if every > 10_000 {
			every = 10_000
		}
		if every < 50 {
			every = 50
		}
		go h.tick(time.Duration(every)*time.Millisecond, func() { h.reap(o.IdleMs) })
	}
	ledger := o.LedgerMs
	if ledger <= 0 {
		ledger = 5000
	}
	go h.tick(time.Duration(ledger)*time.Millisecond, h.flushLedger)
	return h, nil
}

func (h *Host) tick(every time.Duration, f func()) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-h.quit:
			return
		case <-t.C:
			f()
		}
	}
}

func (h *Host) say(source, line string) {
	if h.o.Log != nil {
		h.o.Log(source, line)
	}
}

func (h *Host) now() machine.Stamp {
	if h.o.Now != nil {
		return h.o.Now()
	}
	return machine.MsStamp(time.Now().UnixMilli())
}

func stampMs(s machine.Stamp) int64 {
	return s[0]*1000 + s[1]/1_000_000
}

// livenessMaxMs: liveness.ts LIVENESS_MAX_MS (a day): the stored beats older than this go at a start.
const livenessMaxMs = 86_400_000

// Start (router.ts:481-504 minus the header sources, which the composition starts first): the holder
// map rebuilt from the stores, the stored liveness beats older than a day pruned, every enabled row
// hydrated (a failure is a line: `not started: …`).
func (h *Host) Start(ctx context.Context) error {
	if err := h.rebuildHolders(); err != nil {
		h.say("router", "holders: not rebuilt: "+err.Error())
	}
	if _, err := h.o.DB.PruneBeats(stampMs(h.now()) - livenessMaxMs); err != nil {
		return err
	}
	rows, err := h.o.DB.List("enabled")
	if err != nil {
		return err
	}
	for _, row := range rows {
		if ctx != nil && ctx.Err() != nil {
			return ctx.Err()
		}
		if _, err := h.Hydrate(row.Handle); err != nil {
			h.say(row.Handle, "not started: "+err.Error())
		}
	}
	return nil
}

// Stopping is closed when the host starts shutting down: every wait on an answer ends (503).
func (h *Host) Stopping() <-chan struct{} { return h.stopping }

func (h *Host) isStopped() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.stopped
}

// Close stops what the host started, once (router.ts:516-567, its manager half): stopping (the
// clients waiting on an answer answered 503 by their carriers), the Carry calls in flight awaited, the
// timers stopped, the owed fuel written, the emits and the event streams stopped, a load in progress
// awaited, every machine stopped, the host chain's holder last. host.db and the store engine are the
// caller's to close.
func (h *Host) Close() error {
	h.closeOnce.Do(func() { h.closeErr = h.shutdown() })
	return h.closeErr
}

func (h *Host) shutdown() error {
	h.mu.Lock()
	h.stopped = true
	h.mu.Unlock()
	close(h.stopping)
	_ = h.inflight.wait(context.Background())
	close(h.quit)
	h.flushLedger()
	h.emitsStopped.Store(true)
	if h.o.Followers != nil {
		h.o.Followers.Stop()
	}
	h.mu.Lock()
	var loading []*loadCall
	for _, c := range h.loading {
		loading = append(loading, c)
	}
	h.mu.Unlock()
	for _, c := range loading {
		<-c.done
	}
	h.mu.Lock()
	ls := h.loaded.values()
	h.loaded = newOrdered[*Loaded]()
	h.mu.Unlock()
	var errs []error
	for _, l := range ls {
		if err := h.stopMachine(l.Row.Handle, l.Machine); err != nil {
			errs = append(errs, err)
		}
	}
	if err := h.chain.Stop(); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// Serial runs f after everything queued before it for this instance (router.ts:778-786): the host's
// own arrivals reach the kernel in the order the host made them; Settled waits on them. f's error is
// the caller's; the queue only keeps the order.
func (h *Host) Serial(handle string, f func() error) error {
	h.mu.Lock()
	prev := h.queues[handle]
	mine := make(chan struct{})
	h.queues[handle] = mine
	h.mu.Unlock()
	if prev != nil {
		<-prev
	}
	defer func() {
		close(mine)
		h.mu.Lock()
		if h.queues[handle] == mine {
			delete(h.queues, handle)
		}
		h.mu.Unlock()
	}()
	return f()
}

// Settled waits until nothing is queued and every loaded machine has processed what it was given
// (router.ts:761-770): the queues, each machine's idle, the broadcaster's posts, the work that follows
// a step, until all are empty at once (at most 1000 rounds).
func (h *Host) Settled(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	for i := 0; i < 1000; i++ {
		h.mu.Lock()
		var tails []chan struct{}
		for _, t := range h.queues {
			tails = append(tails, t)
		}
		ls := h.loaded.values()
		h.mu.Unlock()
		for _, t := range tails {
			select {
			case <-t:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		var wg sync.WaitGroup
		for _, l := range ls {
			wg.Add(1)
			go func(m *machine.Machine) { defer wg.Done(); _ = m.Idle() }(l.Machine)
		}
		wg.Wait()
		if h.o.Broadcast != nil {
			if err := h.o.Broadcast.Idle(ctx); err != nil {
				return err
			}
		}
		if err := h.syncing.wait(ctx); err != nil {
			return err
		}
		runtime.Gosched()
		time.Sleep(time.Millisecond)
		h.mu.Lock()
		quiet := len(h.queues) == 0
		ls = h.loaded.values()
		h.mu.Unlock()
		if quiet && h.syncing.zero() && (h.o.Broadcast == nil || !h.o.Broadcast.Busy()) {
			busy := false
			for _, l := range ls {
				if l.Machine.Busy() > 0 {
					busy = true
					break
				}
			}
			if !busy {
				return nil
			}
		}
	}
	return nil
}

// track runs f on a goroutine counted in `syncing` (Settled waits for it).
func (h *Host) track(f func()) {
	h.syncing.add(1)
	go func() {
		defer h.syncing.add(-1)
		f()
	}()
}

// Row is host.db's row for handle.
func (h *Host) Row(handle string) (hostdb.Row, bool) {
	r, ok, err := h.o.DB.Get(handle)
	if err != nil {
		h.say("router", "host.db: "+err.Error())
		return hostdb.Row{}, false
	}
	return r, ok
}

// Rows: host.db's rows with status ("" every row), in created_at, handle order.
func (h *Host) Rows(status string) []hostdb.Row {
	rs, err := h.o.DB.List(status)
	if err != nil {
		h.say("router", "host.db: "+err.Error())
		return nil
	}
	return rs
}

// Callback is the broadcaster's webhook (router.ts:1864-1868, arc.ts:566-574): false when the host
// has no broadcaster (the front answers 404).
func (h *Host) Callback(headers map[string]string, body []byte) (door.HTTPAnswer, bool) {
	if h.o.Broadcast == nil {
		return door.HTTPAnswer{}, false
	}
	return h.o.Broadcast.Callback(headers, body), true
}

// ------------------------------------------------------------------ small helpers

// counter: a count of work in flight that can be waited to zero.
type counter struct {
	mu      sync.Mutex
	n       int
	waiters []chan struct{}
}

func (c *counter) add(d int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.n += d
	if c.n == 0 {
		for _, w := range c.waiters {
			close(w)
		}
		c.waiters = nil
	}
}

func (c *counter) zero() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.n == 0
}

func (c *counter) wait(ctx context.Context) error {
	c.mu.Lock()
	if c.n == 0 {
		c.mu.Unlock()
		return nil
	}
	w := make(chan struct{})
	c.waiters = append(c.waiters, w)
	c.mu.Unlock()
	select {
	case <-w:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// ordered is a map that keeps its keys' insertion order (a JavaScript Map): a set keeps a key's place.
type ordered[V any] struct {
	keys []string
	m    map[string]V
}

func newOrdered[V any]() *ordered[V] { return &ordered[V]{m: map[string]V{}} }

func (o *ordered[V]) get(k string) (V, bool) { v, ok := o.m[k]; return v, ok }

func (o *ordered[V]) set(k string, v V) {
	if _, ok := o.m[k]; !ok {
		o.keys = append(o.keys, k)
	}
	o.m[k] = v
}

func (o *ordered[V]) del(k string) bool {
	if _, ok := o.m[k]; !ok {
		return false
	}
	delete(o.m, k)
	for i, x := range o.keys {
		if x == k {
			o.keys = append(o.keys[:i:i], o.keys[i+1:]...)
			break
		}
	}
	return true
}

func (o *ordered[V]) size() int { return len(o.keys) }

func (o *ordered[V]) values() []V {
	out := make([]V, 0, len(o.keys))
	for _, k := range o.keys {
		out = append(out, o.m[k])
	}
	return out
}

func (o *ordered[V]) keyList() []string { return append([]string(nil), o.keys...) }

type lockedReader struct {
	mu sync.Mutex
	r  io.Reader
}

func (l *lockedReader) Read(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return io.ReadFull(l.r, p)
}

// short is runtime/log.ts short: the last 8 characters.
func short(s string) string {
	if len(s) <= 8 {
		return s
	}
	return s[len(s)-8:]
}

// jsSlice8 is String(x).slice(0, 8) for the texts used in lines (a txid).
func jsSlice8(v any) string {
	s := jsString(v)
	if len(s) > 8 {
		return s[:8]
	}
	return s
}

// jsString: String(x ?? "") for the values a record holds.
func jsString(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case bool:
		if x {
			return "true"
		}
		return "false"
	}
	return fmt.Sprint(v)
}

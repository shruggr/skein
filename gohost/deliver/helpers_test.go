package deliver

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/ipfs/go-cid"
	mh "github.com/multiformats/go-multihash"

	"github.com/shruggr/skein/gohost/chain"
	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/engine/enginetest"
	"github.com/shruggr/skein/gohost/kernel"
	"github.com/shruggr/skein/gohost/kernelwasm"
	"github.com/shruggr/skein/gohost/keys"
	"github.com/shruggr/skein/gohost/pool"
	"github.com/shruggr/skein/gohost/store"
	"github.com/shruggr/skein/gohost/store/mem"
	"github.com/shruggr/skein/gohost/store/pebble"
	"github.com/shruggr/skein/gohost/testsupport/apptest"
	"github.com/shruggr/skein/gohost/testsupport/chaintest"
)

// The repository root (gohost/deliver → ..).
var root = filepath.Join("..", "..")

// The node's handle in every test (the store's node set).
const node = "node"

// The secp256k1 generator, compressed: a valid identity key.
var identity, _ = hex.DecodeString("0279be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f81798")

// identityKeys: the keys behind `identity` (the private key 1: its public key is `identity`), one key
// for every instance, so the kernel can check a `signed` request to one (skein-overlay 0.29.0: an
// overlay's topics are registered by root's signed request).
var identityKeys = keys.OneKey(func() *ec.PrivateKey {
	k, _ := ec.PrivateKeyFromHex("0000000000000000000000000000000000000000000000000000000000000001")
	return k
}())

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

// ------------------------------------------------------------------ engines

var (
	enginesOnce sync.Once
	engines     []*kernel.Engine
	engineNames []string
	enginesErr  error
)

func allEngines(t testing.TB) ([]*kernel.Engine, []string) {
	t.Helper()
	enginesOnce.Do(func() {
		for _, b := range enginetest.Backends() {
			e, err := kernel.NewEngine(b.New(), kernelwasm.Bytes())
			if err != nil {
				enginesErr = fmt.Errorf("%s: %w", b.Name, err)
				return
			}
			engines = append(engines, e)
			engineNames = append(engineNames, b.Name)
		}
	})
	if enginesErr != nil {
		t.Fatal(enginesErr)
	}
	return engines, engineNames
}

func eachEngine(t *testing.T, f func(t *testing.T, e *kernel.Engine)) {
	engines, engineNames := allEngines(t)
	for i, e := range engines {
		t.Run(engineNames[i], func(t *testing.T) { f(t, e) })
	}
}

func pebbleStore(t testing.TB, dir string) *pebble.Engine {
	t.Helper()
	p, err := pebble.Open(dir, pebble.Options{Node: node})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// ------------------------------------------------------------------ a store that fails on demand

// faulty wraps a store.Engine: a hook on a set's pointer-moving commits, one on every Get of a
// store id of a set, and one on opening a view of a set.
type faulty struct {
	store.Engine
	mu     sync.Mutex
	onSave func(set string) error
	onGet  func(set string, writer bool, c []byte) ([]byte, error) // non-nil bytes: answered instead
	onView func(set string)
}

func (f *faulty) hooks() (func(string) error, func(string, bool, []byte) ([]byte, error), func(string)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.onSave, f.onGet, f.onView
}

func (f *faulty) setSave(h func(string) error) { f.mu.Lock(); f.onSave = h; f.mu.Unlock() }
func (f *faulty) setGet(h func(string, bool, []byte) ([]byte, error)) {
	f.mu.Lock()
	f.onGet = h
	f.mu.Unlock()
}
func (f *faulty) setView(h func(string)) { f.mu.Lock(); f.onView = h; f.mu.Unlock() }

func (f *faulty) Writer(set string) (store.Store, error) {
	w, err := f.Engine.Writer(set)
	if err != nil {
		return nil, err
	}
	return &faultyStore{Store: w, f: f, set: set}, nil
}

func (f *faulty) View(set string) (store.View, error) {
	v, err := f.Engine.View(set)
	if err != nil {
		return nil, err
	}
	if _, _, view := f.hooks(); view != nil {
		view(set)
	}
	return &faultyView{View: v, f: f, set: set}, nil
}

type faultyStore struct {
	store.Store
	f      *faulty
	set    string
	moving bool
}

func (s *faultyStore) Begin() error { s.moving = false; return s.Store.Begin() }

func (s *faultyStore) SetPointer(name string, c, expected []byte) error {
	s.moving = true
	return s.Store.SetPointer(name, c, expected)
}

func (s *faultyStore) Commit() error {
	if s.moving {
		s.moving = false
		if save, _, _ := s.f.hooks(); save != nil {
			if err := save(s.set); err != nil {
				s.Store.Rollback()
				return err
			}
		}
	}
	return s.Store.Commit()
}

func (s *faultyStore) Get(c []byte) ([]byte, bool, error) {
	if _, get, _ := s.f.hooks(); get != nil {
		if b, err := get(s.set, true, c); err != nil || b != nil {
			return b, b != nil, err
		}
	}
	return s.Store.Get(c)
}

type faultyView struct {
	store.View
	f   *faulty
	set string
}

func (v *faultyView) Get(c []byte) ([]byte, bool, error) {
	if _, get, _ := v.f.hooks(); get != nil {
		if b, err := get(v.set, false, c); err != nil || b != nil {
			return b, b != nil, err
		}
	}
	return v.View.Get(c)
}

// failNth: a save hook failing the n-th pointer-moving save (1 = the next) of set with err, then
// passing; times: how many in a row fail from there (0: all).
func failNth(set string, n, times int, err error) func(string) error {
	var mu sync.Mutex
	seen, failed := 0, 0
	return func(s string) error {
		if s != set {
			return nil
		}
		mu.Lock()
		defer mu.Unlock()
		seen++
		if seen < n || (times > 0 && failed >= times) {
			return nil
		}
		failed++
		return err
	}
}

var errDisk = fmt.Errorf("disk on fire")

// ------------------------------------------------------------------ the host's wiring, as H8 makes it

type env struct {
	t     testing.TB
	e     *kernel.Engine
	f     *faulty
	p     *pool.Pool
	svc   *chain.Service
	dl    *Deliverer
	page  int
	chain *chaintest.Chain

	mu      sync.Mutex
	notices []pool.Notice // the node's, as the sink saw them

	// noH7: the node's notices are NOT passed to the Deliverer while set (an emit that never reaches
	// it: a stop between the node's save and the sink, or a discarded outbox).
	noH7 atomic.Bool
	// noFailed: the pool's `failed` notices are not passed on while set.
	noFailed atomic.Bool
}

type envOpt struct {
	size   int
	page   int
	st     store.Engine // nil: store/mem
	noBoot bool         // the node is already in st
	chain  *chaintest.Chain
	start  bool // call Resume
}

// newEnv: a pool, the chain service and a Deliverer wired as H8 wires them; the node booted from
// images/default and the chain app at SKEIN_CHAIN_DIR (skipped when unset).
func newEnv(t testing.TB, e *kernel.Engine, o envOpt) *env {
	t.Helper()
	chainDir := apptest.Chain(t)
	base := o.st
	if base == nil {
		base = mem.New(node)
	}
	v := &env{t: t, e: e, f: &faulty{Engine: base}, chain: o.chain}
	if v.chain == nil {
		v.chain = chaintest.New(t)
	}
	var svc *chain.Service
	size := o.size
	if size == 0 {
		size = 8
	}
	p, err := pool.New(pool.Config{Engine: e, Store: v.f, Size: size, Log: quiet, Wallet: identityKeys.Answer,
		Chain: func(ctx context.Context, a *pool.Asker, val []byte) ([]byte, error) { return svc.Answer(ctx, a, val) },
		Notices: func(h string, ns []pool.Notice) {
			svc.Notices(h, ns)
			if h == node {
				v.mu.Lock()
				v.notices = append(v.notices, ns...)
				v.mu.Unlock()
			}
			if v.noH7.Load() {
				return
			}
			if v.noFailed.Load() {
				var keep []pool.Notice
				for _, n := range ns {
					if n.Op != "failed" {
						keep = append(keep, n)
					}
				}
				ns = keep
			}
			v.current().Notices(h, ns)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	svc, err = chain.New(p, chain.Config{Node: node, Network: "regtest", Log: quiet})
	if err != nil {
		t.Fatal(err)
	}
	v.p, v.svc, v.page = p, svc, o.page
	v.mu.Lock()
	v.dl, err = New(Config{Pool: p, Store: v.f, Node: node, Page: o.page, Log: quiet})
	v.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(v.close)
	if !o.noBoot {
		bootNode(t, p, v.f, chainDir)
	}
	if o.start {
		v.start()
	}
	return v
}

func (v *env) close() {
	v.current().Close()
	v.p.Close()
}

func (v *env) current() *Deliverer {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.dl
}

// renew: the Deliverer closed and a new one made on the same pool and started (Resume), as a new
// process would after its Recover.
func (v *env) renew() {
	v.t.Helper()
	v.current().Close()
	d, err := New(Config{Pool: v.p, Store: v.f, Node: node, Page: v.page, Log: quiet})
	if err != nil {
		v.t.Fatal(err)
	}
	v.mu.Lock()
	v.dl = d
	v.mu.Unlock()
	if err := d.Resume(context.Background()); err != nil {
		v.t.Fatal(err)
	}
}

// start: the host's start after the node and the instances exist: Recover every instance record
// and the node, then Resume.
func (v *env) start() {
	v.t.Helper()
	ctx := context.Background()
	var hs []string
	if err := v.f.ScanRecords([]byte{'i'}, func(k, _ []byte) error { hs = append(hs, string(k[1:])); return nil }); err != nil {
		v.t.Fatal(err)
	}
	for _, h := range hs {
		if err := v.p.Recover(ctx, h); err != nil {
			v.t.Fatal(err)
		}
	}
	if err := v.current().Resume(ctx); err != nil {
		v.t.Fatal(err)
	}
}

// ------------------------------------------------------------------ the node and instances

func gitBlob(t testing.TB, src store.Store, b []byte) cid.Cid {
	t.Helper()
	obj := append([]byte(fmt.Sprintf("blob %d\x00", len(b))), b...)
	sum := sha1.Sum(obj)
	h, err := mh.Encode(sum[:], mh.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	c := cid.NewCidV1(cid.GitRaw, h)
	if err := src.Put(c.Bytes(), obj); err != nil {
		t.Fatal(err)
	}
	return c
}

func walk(t testing.TB, src store.Store, dir string) []any {
	t.Helper()
	var paths []string
	err := filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			if info.Name() == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		paths = append(paths, p)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(paths)
	var out []any
	for _, p := range paths {
		info, _ := os.Stat(p)
		rel, _ := filepath.Rel(dir, p)
		mode := "100644"
		if info.Mode()&0o100 != 0 {
			mode = "100755"
		}
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, map[string]any{"path": filepath.ToSlash(rel), "mode": mode, "blob": gitBlob(t, src, b)})
	}
	return out
}

// bootNode: the node from images/default + the chain app, and its instance record.
func bootNode(t testing.TB, p *pool.Pool, st store.Engine, chainDir string) {
	t.Helper()
	src, err := st.Writer("boot/node")
	if err != nil {
		t.Fatal(err)
	}
	img := walk(t, src, filepath.Join(root, "images", "default"))
	img = append(img, map[string]any{"path": "etc/apps.json", "mode": "100644", "blob": gitBlob(t, src, []byte(`{"install": ["../chain"]}`))})
	args := dagcbor.MustEncode(map[string]any{"image": img, "apps": map[string]any{"../chain": walk(t, src, chainDir)},
		"identity": identity, "handle": node, "domain": "localhost", "network": "regtest", "time": []any{1764547200, 0}})
	ans, err := p.Boot(context.Background(), node, src, args)
	if err != nil {
		t.Fatal(err)
	}
	if made, _ := dagcbor.Map(ans); made["own_chain"] != true {
		t.Fatalf("the node: %v", made)
	}
	if err := st.DeleteSet("boot/node"); err != nil {
		t.Fatal(err)
	}
	if err := st.PutRecords(store.KV{Key: store.InstanceKey(node), Value: ans}); err != nil {
		t.Fatal(err)
	}
}

// The rows of a test watcher (kernel-zig/test/call/next.wasm as the app `next`).
var rows = []any{
	map[string]any{"kind": "event", "name": "next/svc", "service": "chain", "handler": "next.main.event"},
	map[string]any{"kind": "event", "name": "next/no", "service": "chain", "checks": []any{"next.main.reject"}, "handler": "next.main.event"},
	map[string]any{"kind": "event", "name": "next/once", "service": "chain", "checks": []any{"next.main.unspent"}, "handler": "next.main.event"},
	map[string]any{"kind": "request", "path": "/submit", "role": "anyone", "checks": []any{"chain.beef"}, "callback": "next/svc"},
	map[string]any{"kind": "request", "path": "/submit-no", "role": "anyone", "checks": []any{"chain.beef"}, "callback": "next/no"},
	map[string]any{"kind": "request", "path": "/submit-once", "role": "anyone", "checks": []any{"chain.beef"}, "callback": "next/once"},
	map[string]any{"kind": "request", "path": "/spend", "role": "anyone", "checks": []any{"next.main.pass"}, "handler": "next.main.handle"},
}

// oneRows: a watcher with one callback (next/svc) only.
var oneRows = []any{rows[0], rows[3]}

func rawCID(b []byte) cid.Cid {
	h, _ := mh.Sum(b, mh.SHA2_256, -1)
	return cid.NewCidV1(cid.Raw, h)
}

// instance: genesis of h (the app `next`, granted the chain service) through a Job, Recover, and
// (record) its instance record.
func (v *env) instance(h string, record bool) { v.t.Helper(); v.instanceRows(h, rows, record) }

// instanceRows: instance with the given rows.
func (v *env) instanceRows(h string, rows []any, record bool) {
	t := v.t
	t.Helper()
	wasm, err := os.ReadFile(filepath.Join(root, "kernel-zig", "test", "call", "next.wasm"))
	if err != nil {
		t.Fatal(err)
	}
	err = v.p.Job(context.Background(), h, func(w *pool.Writer) error {
		put := func(x any) cid.Cid { return okv(t)(w.Op("put", x)).(cid.Cid) }
		okv(t)(w.Op("putblock", map[string]any{"cid": rawCID(wasm), "bytes": wasm}))
		prog := put(map[string]any{"kind": "program", "name": "next", "app": "next", "code": map[string]any{"wasm": rawCID(wasm)}, "inputs": map[string]any{}, "services": []any{}, "description": ""})
		app := put(map[string]any{"kind": "app", "name": "next", "programs": map[string]any{"main": prog}})
		g := put(map[string]any{"kind": "genesis", "identity": identity, "handle": h, "domain": "example.com", "routes": rows,
			"heads": map[string]any{"next/app": app}, "services": map[string]any{"next": []any{"chain"}}})
		okv(t)(w.Op("append", map[string]any{"kind": "log", "prev": nil, "n": 0, "time": []any{1, 0}, "genesis": g}))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := v.p.Recover(context.Background(), h); err != nil {
		t.Fatal(err)
	}
	if record {
		if err := v.f.PutRecords(store.KV{Key: store.InstanceKey(h), Value: dagcbor.MustEncode(map[string]any{"test": true})}); err != nil {
			t.Fatal(err)
		}
	}
}

func okv(t testing.TB) func(kernel.Reply, error) any {
	return func(r kernel.Reply, err error) any {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		if r.Error != "" {
			t.Fatalf("frame error %q", r.Error)
		}
		x, err := r.Value()
		if err != nil {
			t.Fatal(err)
		}
		return x
	}
}

var clock atomic.Int64

func request(path string, body []byte) map[string]any {
	n := clock.Add(1)
	return map[string]any{"request": map[string]any{"kind": "request", "payload": map[string]any{"method": "POST", "path": path, "query": "", "headers": map[string]any{}, "body": body}},
		"time": []any{int64(1764547200) + n/1000000, (n % 1000000) * 1000}}
}

// submit: H8's flow — a ticket table, the instance's CHECK on a view, the hand-off. The
// registrations (nil: none).
func (v *env) submit(h, path string, body []byte) []chain.Registration {
	v.t.Helper()
	ctx := context.Background()
	ctx2, tk := v.svc.Tickets(ctx)
	defer tk.Drop()
	var r kernel.Reply
	if err := v.p.View(ctx2, h, func(c *pool.Call) error {
		var err error
		r, err = c.Check(request(path, body))
		return err
	}); err != nil {
		v.t.Fatal(err)
	}
	if r.Error != "" {
		v.t.Fatalf("check %s: %s", path, r.Error)
	}
	fs, err := dagcbor.Fields(r.OK)
	if err != nil {
		v.t.Fatal(err)
	}
	ho := fs["handoff"]
	if ho == nil {
		m, _ := dagcbor.Map(r.OK)
		v.t.Fatalf("check %s: no hand-off: %v", path, m)
	}
	regs, err := tk.HandOff(ctx, ho)
	if err != nil && regs == nil {
		v.t.Fatal(err)
	}
	return regs // an error with a result: the node's job ran, closing its kernel failed (a dead one)
}

// register: submit the BEEF of tx through h's path; the one registration, committed; its events.
func (v *env) register(h, path string, tx *transaction.Transaction) []chain.Emit {
	v.t.Helper()
	regs := v.submit(h, path, chaintest.BEEF(v.t, tx))
	if len(regs) != 1 || regs[0].Err != nil {
		v.t.Fatalf("registrations %+v", regs)
	}
	if c := committedOf(regs[0].Committed); c == nil {
		m, _ := dagcbor.Map(regs[0].Committed.Reply.OK)
		v.t.Fatalf("not committed: %v %q", m, regs[0].Committed.Reply.Error)
	}
	return regs[0].Events
}

func committedOf(c pool.Committed) map[string]any {
	x, err := c.Reply.Value()
	if err != nil {
		return nil
	}
	m, _ := x.(map[string]any)
	out, _ := m["committed"].(map[string]any)
	return out
}

// headers: TakeHeaders of raws, following the node's tip.
func (v *env) headers(raws ...[]byte) {
	v.t.Helper()
	if _, _, err := v.svc.TakeHeaders(context.Background(), 0, raws); err != nil {
		v.t.Fatal(err)
	}
}

// headersFrom: TakeHeaders of raws whose first is at height from (a competing branch says where it
// starts: plan-facts-index step 3, headers attach by height).
func (v *env) headersFrom(from uint32, raws ...[]byte) {
	v.t.Helper()
	if _, _, err := v.svc.TakeHeaders(context.Background(), from, raws); err != nil {
		v.t.Fatal(err)
	}
}

// funded: a funding transaction of n outputs mined at the next height, its header taken.
func (v *env) funded(n int) *transaction.Transaction {
	v.t.Helper()
	f := v.chain.Fund(n)
	v.headers(v.chain.Mine(f))
	return f
}

// spends: k transactions each spending one output of a fresh funding transaction (registered one by
// one they are k independent registrations).
func (v *env) spends(k int) []*transaction.Transaction {
	v.t.Helper()
	f := v.funded(k)
	out := make([]*transaction.Transaction, k)
	for i := range out {
		out[i] = v.chain.Spend(f, uint32(i), 900, nil)
	}
	return out
}

// ------------------------------------------------------------------ what was delivered

// doors: the places of h's log entries that logged a service event under name, in log order.
func (v *env) doors(h, name string) []chain.Place {
	v.t.Helper()
	var out []chain.Place
	if err := v.p.View(context.Background(), h, func(c *pool.Call) error {
		tip := okv(v.t)(c.Op("tip", nil))
		for tip != nil {
			e := okv(v.t)(c.Op("get", tip.(cid.Cid))).(map[string]any)
			if d, ok := e["door"].(map[string]any); ok && e["name"] == name {
				if p, ok := placeOf(d["place"]); ok {
					out = append(out, p)
				}
			}
			tip = e["prev"]
		}
		return nil
	}); err != nil {
		v.t.Fatal(err)
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out
}

// marker of h's name (nil: none), on a view.
func (v *env) marker(h, name string) *chain.Place {
	v.t.Helper()
	var out *chain.Place
	if err := v.p.View(context.Background(), h, func(c *pool.Call) error {
		x := okv(v.t)(c.Op("delivered", map[string]any{"name": name}))
		if x != nil {
			p, ok := placeOf(x)
			if !ok {
				v.t.Fatalf("marker %v", x)
			}
			out = &p
		}
		return nil
	}); err != nil {
		v.t.Fatal(err)
	}
	return out
}

// nodeEvents: the node's events of addr (places), oldest first.
func (v *env) nodeEvents(addr string) []chain.Place {
	v.t.Helper()
	var out []chain.Place
	if err := v.p.View(context.Background(), node, func(c *pool.Call) error {
		for _, x := range okv(v.t)(c.Op("events", map[string]any{"name": addr})).([]any) {
			p, _ := placeOf(x.(map[string]any)["place"])
			out = append(out, p)
		}
		return nil
	}); err != nil {
		v.t.Fatal(err)
	}
	return out
}

// emits: the node's emits addressed addr (or all watch emits when addr is ""), as the sink saw them.
func (v *env) emits(addr string) []chain.Emit {
	v.t.Helper()
	v.mu.Lock()
	defer v.mu.Unlock()
	var out []chain.Emit
	for _, n := range v.notices {
		if n.Op != "emit" {
			continue
		}
		e, err := chain.DecodeEmit(n.V)
		if err != nil {
			v.t.Fatal(err)
		}
		if (addr == "" && e.Address != "broadcast") || e.Address == addr {
			out = append(out, e)
		}
	}
	return out
}

// settledAll: every watcher idle (the Deliverer's map holds no running loop), within d.
func (v *env) settledAll(d time.Duration) bool {
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		d := v.current()
		d.mu.Lock()
		busy := false
		for _, w := range d.ws {
			if w.running {
				busy = true
			}
		}
		pass := d.passRunning
		d.mu.Unlock()
		if !busy && !pass {
			return true
		}
		time.Sleep(5 * time.Millisecond)
	}
	return false
}

// exactly: h's log holds each node event of addr exactly once, in the node's order, and its marker
// is the node's newest.
func (v *env) exactly(h, name string) []chain.Place {
	v.t.Helper()
	addr := chain.WatchAddress(h, name)
	want := v.nodeEvents(addr)
	got := v.doors(h, name)
	if len(got) != len(want) {
		v.t.Fatalf("%s: %d delivered, the node holds %d (%v / %v)", addr, len(got), len(want), got, want)
	}
	for i := range want {
		if order(got[i], want[i]) != 0 {
			v.t.Fatalf("%s: entry %d at %v, the node's event %v", addr, i, got[i], want[i])
		}
	}
	m := v.marker(h, name)
	if len(want) == 0 {
		if m != nil {
			v.t.Fatalf("%s: a marker %v with nothing delivered", addr, m)
		}
	} else if m == nil || order(*m, want[len(want)-1]) != 0 {
		v.t.Fatalf("%s: marker %v, newest %v", addr, m, want[len(want)-1])
	}
	return got
}

// eventually: f within d, or the test fails.
func eventually(t testing.TB, d time.Duration, what string, f func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for !f() {
		if time.Now().After(deadline) {
			t.Fatalf("not within %v: %s", d, what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// wait: Wait for the last of evs; it must answer want.
func (v *env) wait(evs []chain.Emit, want Outcome) Result {
	v.t.Helper()
	if len(evs) == 0 {
		v.t.Fatal("no event to wait for")
	}
	last := evs[len(evs)-1]
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	r, err := v.current().Wait(ctx, last.Address, *last.Place)
	if err != nil || r.Outcome != want {
		v.t.Fatalf("Wait %s %v: %+v %v, want %v", last.Address, *last.Place, r, err, want)
	}
	return r
}

func goroutines() int { return runtime.NumGoroutine() }

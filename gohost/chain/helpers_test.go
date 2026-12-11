package chain_test

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/ipfs/go-cid"
	mh "github.com/multiformats/go-multihash"

	"github.com/shruggr/skein/gohost/chain"
	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/engine/enginetest"
	"github.com/shruggr/skein/gohost/kernel"
	"github.com/shruggr/skein/gohost/fuelwasm"
	"github.com/shruggr/skein/gohost/kernelwasm"
	"github.com/shruggr/skein/gohost/pool"
	"github.com/shruggr/skein/gohost/store"
	"github.com/shruggr/skein/gohost/store/mem"
	"github.com/shruggr/skein/gohost/store/pebble"
	"github.com/shruggr/skein/gohost/testsupport/chaintest"
)

// The chain service run as the host runs it: the chain module run by the service (module.go), its
// reads answered by the service, an instance's commit the fixture app txstatus's submit — CHECK
// (kernel.beef: chain.check, the half kept with it) on a view, then COMMIT in a job, the half joined
// to the admitting step's write (the pool's join). Every test runs on each engine and on both stores.

// The repository root (gohost/chain → ..).
var root = filepath.Join("..", "..")

// The secp256k1 generator, compressed: a valid identity key (as kernel.test.js).
var identity, _ = hex.DecodeString("0279be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f81798")

var (
	enginesOnce sync.Once
	engines     []*kernel.Engine
	engineNames []string
	enginesErr  error
)

func allEngines(t testing.TB) ([]*kernel.Engine, []string) {
	enginesOnce.Do(func() {
		for _, b := range enginetest.Backends() {
			e, err := kernel.NewEngine(b.New(), kernelwasm.Bytes(), fuelwasm.Bytes())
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

func eachEngine(t *testing.T, f func(t *testing.T, eng *kernel.Engine)) {
	es, names := allEngines(t)
	for i, eng := range es {
		t.Run(names[i], func(t *testing.T) { f(t, eng) })
	}
}

func memStore(t testing.TB) store.Engine {
	s := mem.New()
	t.Cleanup(func() { s.Close() })
	return s
}

func pebbleStore(t testing.TB, dir string) *pebble.Engine {
	p, err := pebble.Open(dir, pebble.Options{})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// eachEnv: f on a fresh env for each engine and each store (in memory; Pebble in a temp dir).
func eachEnv(t *testing.T, f func(t *testing.T, e *env)) {
	eachEngine(t, func(t *testing.T, eng *kernel.Engine) {
		t.Run("mem", func(t *testing.T) { f(t, newEnv(t, eng, memStore(t))) })
		t.Run("pebble", func(t *testing.T) {
			p := pebbleStore(t, filepath.Join(t.TempDir(), "db"))
			t.Cleanup(func() { p.Close() })
			f(t, newEnv(t, eng, p))
		})
	})
}

// ------------------------------------------------------------------ the store, hooked

// hooked: the install's store with hooks: on an instance's save (the commit of an admitting step: a
// COMMIT's write, kernel-app stage 4), on the
// chain area's own writes (Engine.ChainCommit: the service's header writes, follow-ons, proofs), and
// a count of the chain views' reads of header facts, the tip and header blocks.
type hooked struct {
	store.Engine
	mu sync.Mutex
	// onSave: called before a Commit of set that settles an admitting step (a COMMIT's write, with
	// its chain part); a non-nil error is that Commit's answer, nothing written.
	onSave func(set string) error
	// onChained: called before a Commit of set that carries a chain part (store.Conditional.Chain:
	// a COMMIT's, or a due write's whose step made chain calls); a non-nil error is that Commit's
	// answer, nothing written.
	onChained func(set string) error
	// The n-th ChainCommit from now first runs before; then, with err, returns it instead of writing
	// (land: after writing); then, when it wrote and succeeded, runs after.
	n             int
	before, after func()
	err           error
	land          bool
	chainCommits  int
	// counting: the chain views count their reads of header facts, the tip and header blocks.
	counting bool
	reads    []string
}

var errHooked = errors.New("hooked: the write failed")

func (h *hooked) at(n int, before func(), err error) {
	h.mu.Lock()
	h.n, h.before, h.after, h.err, h.land = n, before, nil, err, false
	h.mu.Unlock()
}

func (h *hooked) setAfter(f func()) { h.mu.Lock(); h.after = f; h.mu.Unlock() }
func (h *hooked) setLand()          { h.mu.Lock(); h.land = true; h.mu.Unlock() }

func (h *hooked) setSave(f func(set string) error) { h.mu.Lock(); h.onSave = f; h.mu.Unlock() }

// saveOnce: before the first save of set from now, f runs (once).
func (h *hooked) saveOnce(set string, f func()) {
	var once sync.Once
	h.setSave(func(s string) error {
		if s == set {
			once.Do(f)
		}
		return nil
	})
}

// chainedOnce: before the first write of set from now that carries a chain part, f runs (once);
// its error is that write's answer (nothing written).
func (h *hooked) chainedOnce(set string, f func() error) {
	var once sync.Once
	h.mu.Lock()
	h.onChained = func(s string) (err error) {
		if s == set {
			once.Do(func() { err = f() })
		}
		return err
	}
	h.mu.Unlock()
}

func (h *hooked) commits() int { h.mu.Lock(); defer h.mu.Unlock(); return h.chainCommits }

func (h *hooked) ChainCommit(p store.ChainPart) error {
	h.mu.Lock()
	h.chainCommits++
	fire := false
	if h.n > 0 {
		h.n--
		fire = h.n == 0
	}
	before, after, err, land := h.before, h.after, h.err, h.land
	h.mu.Unlock()
	if !fire {
		return h.Engine.ChainCommit(p)
	}
	if before != nil {
		before()
	}
	if err != nil && !land {
		return err
	}
	if e := h.Engine.ChainCommit(p); e != nil {
		return e
	}
	if err != nil {
		return err
	}
	if after != nil {
		after()
	}
	return nil
}

func (h *hooked) Writer(set string) (store.Store, error) {
	w, err := h.Engine.Writer(set)
	if err != nil {
		return nil, err
	}
	return &hookedStore{Store: w, h: h, set: set}, nil
}

func (h *hooked) ChainView() (store.View, error) {
	v, err := h.Engine.ChainView()
	if err != nil {
		return nil, err
	}
	return &countingView{View: v, h: h}, nil
}

func (h *hooked) count(what string) {
	h.mu.Lock()
	if h.counting {
		h.reads = append(h.reads, what)
	}
	h.mu.Unlock()
}

// countReads: from now, the chain views' reads of header facts, the tip and header blocks are noted.
func (h *hooked) countReads() { h.mu.Lock(); h.counting, h.reads = true, nil; h.mu.Unlock() }

func (h *hooked) counted() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.reads...)
}

type hookedStore struct {
	store.Store
	h       *hooked
	set     string
	moving  bool
	chained bool
}

func (s *hookedStore) Begin() error { s.moving, s.chained = false, false; return s.Store.Begin() }

func (s *hookedStore) Rollback() error { s.moving, s.chained = false, false; return s.Store.Rollback() }


func (s *hookedStore) Commit() error {
	if s.chained {
		s.chained = false
		s.h.mu.Lock()
		f := s.h.onChained
		s.h.mu.Unlock()
		if f != nil {
			if err := f(s.set); err != nil {
				s.Store.Rollback()
				return err
			}
		}
	}
	if s.moving {
		s.moving = false
		s.h.mu.Lock()
		save := s.h.onSave
		s.h.mu.Unlock()
		if save != nil {
			if err := save(s.set); err != nil {
				s.Store.Rollback()
				return err
			}
		}
	}
	return s.Store.Commit()
}

// Step: store.Conditional, passed on; a step whose kernel part (put in this batch) is `kernel.commit`
// makes the batch an admitting write (a save, onSave).
func (s *hookedStore) Step(st store.Step) error {
	if b, ok, err := s.Store.Get(st.Kernel.Bytes()); err == nil && ok {
		if k, err := dagcbor.Map(b); err == nil && k["method"] == "kernel.commit" {
			s.moving = true
		}
	}
	return s.Store.(store.Conditional).Step(st)
}

// Hold and Chain: store.Conditional, passed on.

func (s *hookedStore) Hold(rs ...store.Range) error { return s.Store.(store.Conditional).Hold(rs...) }

func (s *hookedStore) Chain(p store.ChainPart) error {
	s.chained = true
	return s.Store.(store.Conditional).Chain(p)
}

type countingView struct {
	store.View
	h *hooked
}

var headerKeys = [][]byte{
	append([]byte{'v'}, chain.HeaderPrefix...),
	append(append([]byte{'v'}, chain.TipName...), 0),
}

func (v *countingView) note(what string, k []byte) {
	for _, p := range headerKeys {
		if bytes.HasPrefix(k, p) {
			v.h.count(what + " " + string(k))
		}
	}
}

func (v *countingView) Get(k []byte) ([]byte, bool, error) {
	if c, err := cid.Cast(k); err == nil && c.Prefix().Codec == chain.CodecBitcoinBlock {
		v.h.count("header block " + c.String())
	}
	return v.View.Get(k)
}

func (v *countingView) Key(k []byte) ([]byte, bool, error) {
	v.note("key", k)
	return v.View.Key(k)
}

func (v *countingView) Keys(lo, hi []byte, limit int, reverse bool) ([]store.KV, error) {
	v.note("keys", lo)
	return v.View.Keys(lo, hi, limit, reverse)
}

// ------------------------------------------------------------------ the pool's chain, swappable

// swap: the pool's Chain — the service now running (a restart makes a new one over the same store),
// and what the module asked and decided: the `verified` txids it reported, the `validated` it asked,
// and each half chain.check handed back: the names it writes.
type swap struct {
	mu       sync.Mutex
	s        *chain.Service
	verified []chainhash.Hash
	asked    []chainhash.Hash // `validated` asked
	parts    [][]string       // each half handed back: the names it writes
}

// set: s made the pool's chain, its module's reads seen (read).
func (w *swap) set(s *chain.Service) {
	chain.Hooked(s, w.read)
	w.mu.Lock()
	w.s = s
	w.mu.Unlock()
}

func (w *swap) svc() *chain.Service { w.mu.Lock(); defer w.mu.Unlock(); return w.s }

func (w *swap) read(v []byte) {
	m, err := dagcbor.Map(v)
	if err != nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	switch m["op"] {
	case "verified":
		for _, x := range m["txids"].([]any) {
			w.verified = append(w.verified, chainhash.Hash(x.([]byte)))
		}
	case "validated":
		w.asked = append(w.asked, chainhash.Hash(m["txid"].([]byte)))
	}
}

func (w *swap) Check(ctx context.Context, v []byte, pending *store.ChainPart) ([]byte, *store.ChainPart, error) {
	ans, half, err := w.svc().Check(ctx, v, pending)
	if half != nil {
		var names []string
		for _, kv := range half.Puts {
			if n, _, err := store.ParseFactKey(kv.Key); err == nil {
				names = append(names, n)
			}
		}
		w.mu.Lock()
		w.parts = append(w.parts, names)
		w.mu.Unlock()
	}
	return ans, half, err
}

// noted: what the module reported since the last reset, and reset.
func (w *swap) noted() (verified, asked []chainhash.Hash, parts [][]string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	verified, asked, parts = w.verified, w.asked, w.parts
	w.verified, w.asked, w.parts = nil, nil, nil
	return
}

// ------------------------------------------------------------------ the env

// env: the hooked store over a fresh store, a pool over it (the chain module in its kernels), the
// chain service (regtest) started, a regtest chain made in the test, the chain facts the store
// reported saved (store.Engine.OnSave: what the host's services are told).
type env struct {
	t   *testing.T
	ctx context.Context
	eng *kernel.Engine

	base store.Engine
	st   *hooked
	p    *pool.Pool
	sw   *swap
	s    *chain.Service
	c    *chaintest.Chain

	mu     sync.Mutex
	saved  []store.Fact // the chain facts reported, in order
	booted map[string]bool
}

func newEnv(t *testing.T, eng *kernel.Engine, base store.Engine) *env {
	e := &env{t: t, ctx: context.Background(), eng: eng, c: chaintest.New(t), booted: map[string]bool{}}
	e.open(base)
	return e
}

// open: the hooked store over base, a pool over it, the service started.
func (e *env) open(base store.Engine) {
	e.t.Helper()
	e.openPool(base)
	e.s = e.service()
}

// openPool: the hooked store over base and a pool over it; no service yet.
func (e *env) openPool(base store.Engine) {
	e.t.Helper()
	e.base, e.st, e.sw = base, &hooked{Engine: base}, &swap{}
	base.OnSave(func(s store.Save) {
		e.mu.Lock()
		defer e.mu.Unlock()
		for _, f := range s.Facts {
			if f.Chain {
				e.saved = append(e.saved, f)
			}
		}
	})
	p, err := pool.New(pool.Config{Engine: e.eng, Store: e.st, Chain: e.sw, Size: 8})
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { p.Close() })
	e.p = p
}

// service: a new chain service over the store (as at a start), recording into e, started.
func (e *env) service() *chain.Service {
	e.t.Helper()
	s, err := e.start(chain.Config{Store: e.st, Network: chain.Regtest})
	if err != nil {
		e.t.Fatal(err)
	}
	return s
}

// start: a service of c made the pool's chain and started.
func (e *env) start(c chain.Config) (*chain.Service, error) {
	c.Runtime = e.eng.Runtime()
	s, err := chain.New(c)
	if err != nil {
		return nil, err
	}
	e.t.Cleanup(func() { s.Close() })
	e.sw.set(s)
	return s, s.Start(e.ctx)
}

// broadcasts: the transactions whose status the store reported saved pending, once per (txid,
// version), in order: what the broadcaster is told to send (gohost/broadcast).
func (e *env) broadcasts() []chainhash.Hash {
	e.t.Helper()
	e.mu.Lock()
	saved := append([]store.Fact(nil), e.saved...)
	e.mu.Unlock()
	v, err := e.base.ChainView()
	if err != nil {
		e.t.Fatal(err)
	}
	defer v.Close()
	var out []chainhash.Hash
	seen := map[string]bool{}
	for _, f := range saved {
		t, ok := strings.CutPrefix(f.Name, chain.App+"/tx/")
		if !ok || seen[f.Name+"\x00"+string(f.Version)] {
			continue
		}
		seen[f.Name+"\x00"+string(f.Version)] = true
		b, ok, err := v.Get(f.Record.Bytes())
		if err != nil || !ok {
			e.t.Fatalf("the record of %s: %v %v", f.Name, ok, err)
		}
		rec, err := dagcbor.Map(b)
		if err != nil {
			e.t.Fatal(err)
		}
		if rec["status"] != "pending" {
			continue
		}
		h, err := chainhash.NewHashFromHex(t)
		if err != nil {
			e.t.Fatal(err)
		}
		out = append(out, *h)
	}
	return out
}

// firedNames: the names of the chain facts the store reported saved, in order.
func (e *env) firedNames() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []string
	for _, f := range e.saved {
		out = append(out, f.Name)
	}
	return out
}

func (e *env) headers(from uint32, raws ...[]byte) chain.HeadersResult {
	e.t.Helper()
	r, err := e.s.TakeHeaders(e.ctx, from, raws)
	if err != nil {
		e.t.Fatal(err)
	}
	return r
}

// funded: a funding transaction of n outputs, mined in the next block, the header taken.
func (e *env) funded(n int) *transaction.Transaction {
	e.t.Helper()
	f := e.c.Fund(n)
	e.headers(e.c.Height()+1, e.c.Mine(f))
	return f
}

func (e *env) status(tx *transaction.Transaction) string {
	e.t.Helper()
	r, err := e.s.Status(e.ctx, *tx.TxID())
	if err != nil {
		e.t.Fatal(err)
	}
	if r == nil {
		return ""
	}
	return r.Text("status")
}

func (e *env) wantStatus(tx *transaction.Transaction, want string) *chain.Record {
	e.t.Helper()
	r, err := e.s.Status(e.ctx, *tx.TxID())
	if err != nil {
		e.t.Fatal(err)
	}
	got := ""
	if r != nil {
		got = r.Text("status")
	}
	if got != want {
		e.t.Fatalf("%s: status %q, want %q (%v)", tx.TxID(), got, want, r)
	}
	return r
}

// wantReorged: tx back to pending, reason reorged (the old chain's "seen").
func (e *env) wantReorged(tx *transaction.Transaction) {
	e.t.Helper()
	if r := e.wantStatus(tx, "pending"); r.Text("reason") != "reorged" {
		e.t.Fatalf("%s: %v, want pending, reorged", tx.TxID(), r.Fields)
	}
}

func outputName(tx *transaction.Transaction, vout uint32) string {
	return fmt.Sprintf("chain/output/%s.%d", tx.TxID(), vout)
}

func (e *env) wantOutput(src *transaction.Transaction, vout uint32, state string, by *transaction.Transaction) {
	e.t.Helper()
	r, err := e.s.Latest(outputName(src, vout))
	if err != nil {
		e.t.Fatal(err)
	}
	if r == nil || r.Text("state") != state {
		e.t.Fatalf("output %s.%d: %v, want %s by %s", src.TxID(), vout, r, state, by.TxID())
	}
	if l, ok := r.Link("spentBy"); !ok || !l.Equals(chain.TxCID(*by.TxID())) {
		e.t.Fatalf("output %s.%d: spent by %v, want %s", src.TxID(), vout, r.Fields["spentBy"], by.TxID())
	}
}

// holds: the chain area holds tx's bytes.
func (e *env) holds(tx *transaction.Transaction) bool {
	e.t.Helper()
	v, err := e.base.ChainView()
	if err != nil {
		e.t.Fatal(err)
	}
	defer v.Close()
	ok, err := v.Has(chain.TxCID(*tx.TxID()).Bytes())
	if err != nil {
		e.t.Fatal(err)
	}
	return ok
}

// chainKeys: every key of the chain area, with its value, as text.
func (e *env) chainKeys() string {
	e.t.Helper()
	v, err := e.base.ChainView()
	if err != nil {
		e.t.Fatal(err)
	}
	defer v.Close()
	rows, err := v.Keys(nil, nil, 0, false)
	if err != nil {
		e.t.Fatal(err)
	}
	var b bytes.Buffer
	for _, r := range rows {
		fmt.Fprintf(&b, "%x=%x\n", r.Key, r.Value)
	}
	return b.String()
}

// ------------------------------------------------------------------ the instances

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

// walk: every regular file under dir (`.git` skipped) as {path, mode, blob}, put into src.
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

func bootArgs(image []any, apps map[string]any, handle string) []byte {
	return dagcbor.MustEncode(map[string]any{"image": image, "apps": apps, "identity": identity, "handle": handle, "time": []any{1764547200, 0}})
}

// boot: instance h made (once) from the default image with the fixture app txstatus installed
// (kernel-zig/test/call/txstatus).
func (e *env) boot(h string) {
	e.t.Helper()
	if e.booted[h] {
		return
	}
	src, err := e.st.Writer("boot/" + h)
	if err != nil {
		e.t.Fatal(err)
	}
	img := walk(e.t, src, filepath.Join(root, "images", "default"))
	img = append(img, map[string]any{"path": "etc/apps.json", "mode": "100644", "blob": gitBlob(e.t, src, []byte(`{"install": ["../txstatus"]}`))})
	app := walk(e.t, src, filepath.Join(root, "kernel-zig", "test", "call", "txstatus"))
	ans, err := e.p.Boot(e.ctx, h, src, bootArgs(img, map[string]any{"../txstatus": app}, h))
	if err != nil {
		e.t.Fatal(err)
	}
	if m, _ := dagcbor.Map(ans); m["genesis"] == nil {
		e.t.Fatalf("not made: %v", m)
	}
	e.booted[h] = true
}

var clock atomic.Int64

// submit: the submit's arrival (unsigned; a time that moves forward), the BEEF its body.
func submit(beef []byte) map[string]any { return arrivalTo("/txstatus/submit", beef) }

// arrivalTo: an unsigned request to path with body (a time that moves forward).
func arrivalTo(path string, body []byte) map[string]any {
	n := clock.Add(1)
	return map[string]any{"request": map[string]any{"kind": "request", "payload": map[string]any{"method": "POST", "path": path, "query": "", "headers": map[string]any{}, "body": body}},
		"time": []any{int64(1764547200) + n/1000000, (n % 1000000) * 1000}}
}

// checked: a CHECK's arrival and answer.
type checked struct {
	arrival any
	reply   kernel.Reply
}

// check: the submit of beef CHECKed on a view of instance h (booted first).
func (e *env) check(h string, beef []byte) checked {
	e.t.Helper()
	return e.checkArrival(h, submit(beef))
}

// checkArrival: arrival CHECKed on a view of instance h (booted first).
func (e *env) checkArrival(h string, arrival any) checked {
	e.t.Helper()
	e.boot(h)
	x := checked{arrival: arrival}
	if err := e.p.View(e.ctx, h, func(c *pool.Call) (err error) {
		x.reply, err = c.Check(x.arrival)
		return err
	}); err != nil {
		e.t.Fatal(err)
	}
	if x.reply.Error != "" {
		e.t.Fatalf("CHECK at %s: %s", h, x.reply.Error)
	}
	return x
}

// commitChecked: its COMMIT in a job of h, then its thread's due calls (the due service's, each a job
// of its own: kernel-app stage 3) until a call steps nothing. The thread's answer, read as the front
// reads it (`answer`), is put in the committed map's `answer` for the tests' reading.
func (e *env) commitChecked(h string, x checked) (pool.Committed, error) {
	var out pool.Committed
	err := e.p.Job(e.ctx, h, func(w *pool.Writer) (err error) {
		out, err = w.Commit(x.arrival, x.reply)
		return err
	})
	if err != nil {
		return out, err
	}
	com, _ := answerOf(out.Reply)
	if com == nil {
		return out, nil
	}
	if th, ok := com["thread"].(cid.Cid); ok {
		for {
			d, err := e.p.Due(e.ctx, h, th, time.Now())
			if err != nil {
				return out, err
			}
			if !d.Stepped {
				break
			}
		}
		if err := e.p.View(e.ctx, h, func(c *pool.Call) error {
			r, err := c.Op("answer", th)
			if err != nil || r.Error != "" {
				return fmt.Errorf("answer: %v %s", err, r.Error)
			}
			m, err := dagcbor.Map(r.OK)
			if a, has := m["answer"]; has {
				com["answer"] = a
			}
			return err
		}); err != nil {
			return out, err
		}
		out.Reply.OK = dagcbor.MustEncode(map[string]any{"committed": com})
	}
	return out, nil
}

// answerOf: an answer's {committed} and its refusal (refusalIn).
func answerOf(r kernel.Reply) (committed, refused map[string]any) {
	v, err := r.Value()
	if err != nil {
		return nil, nil
	}
	m, _ := v.(map[string]any)
	committed, _ = m["committed"].(map[string]any)
	refused = refusalIn(m)
	return
}

// result: what a submit came to.
type result struct {
	c       pool.Committed
	refused map[string]any // the CHECK's refusal, or the COMMIT's (the module at COMMIT, or a rerun's CHECK)
}

func (r result) code() string { s, _ := r.refused["code"].(string); return s }

// commit: the front's flow at instance h — CHECK on a view, then COMMIT in a job when it passed.
func (e *env) commit(h string, beef []byte) (result, error) {
	e.t.Helper()
	x := e.check(h, beef)
	if _, ref := answerOf(x.reply); ref != nil {
		return result{c: pool.Committed{Reply: x.reply}, refused: ref}, nil
	}
	return e.commitOf(h, x)
}

// post: the front's flow for a request to path with body at instance h (as commit).
func (e *env) post(h, path string, body []byte) (result, error) {
	e.t.Helper()
	x := e.checkArrival(h, arrivalTo(path, body))
	if _, ref := answerOf(x.reply); ref != nil {
		return result{c: pool.Committed{Reply: x.reply}, refused: ref}, nil
	}
	return e.commitOf(h, x)
}

// handled: the thread's answer of a committed request {status, body: <decoded dag-cbor>}.
func handled(t testing.TB, r result, err error) (status int64, body map[string]any) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	com, _ := answerOf(r.c.Reply)
	if r.refused != nil || com == nil {
		t.Fatalf("not committed: %v", r.refused)
	}
	ans, _ := com["answer"].(map[string]any)
	status, _ = ans["status"].(int64)
	if b, ok := ans["body"].([]byte); ok {
		body, _ = dagcbor.Map(b)
	}
	return status, body
}

// follows: every version of instance h's follow fact of tx (kernel/chain/tx/<txid>), oldest first.
func (e *env) follows(h string, tx *transaction.Transaction) []map[string]any {
	e.t.Helper()
	var out []map[string]any
	if err := e.p.View(e.ctx, h, func(c *pool.Call) error {
		r, err := c.Op("events", map[string]any{"name": "kernel/chain/tx/" + tx.TxID().String()})
		if err != nil {
			return err
		}
		v, err := r.Value()
		if err != nil {
			return err
		}
		rows, _ := v.([]any)
		for _, x := range rows {
			rec, _ := x.(map[string]any)["record"].(map[string]any)
			out = append(out, rec)
		}
		return nil
	}); err != nil {
		e.t.Fatal(err)
	}
	return out
}

// commitOf: the COMMIT of a CHECK made earlier.
func (e *env) commitOf(h string, x checked) (result, error) {
	e.t.Helper()
	c, err := e.commitChecked(h, x)
	if err != nil {
		return result{}, err
	}
	_, ref := answerOf(c.Reply)
	return result{c: c, refused: ref}, nil
}

// wantCommitted: r is a committed submit of tx (200, the txid answered).
func wantCommitted(t testing.TB, r result, tx *transaction.Transaction) {
	t.Helper()
	com, _ := answerOf(r.c.Reply)
	if r.refused != nil || com == nil {
		t.Fatalf("not committed: %v (%d reruns)", r.refused, r.c.Reruns)
	}
	ans, _ := com["answer"].(map[string]any)
	if ans["status"] != int64(200) {
		t.Fatalf("the answer %v", ans)
	}
	body, err := dagcbor.Map(ans["body"].([]byte))
	if err != nil || body["txid"] != tx.TxID().String() {
		t.Fatalf("the answer's body %v %v", body, err)
	}
}

func (e *env) mustCommit(h string, beef []byte, tx *transaction.Transaction) result {
	e.t.Helper()
	r, err := e.commit(h, beef)
	if err != nil {
		e.t.Fatalf("commit at %s: %v", h, err)
	}
	wantCommitted(e.t, r, tx)
	return r
}

func wantRefusal(t testing.TB, r result, err error, code string) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	if r.code() != code {
		t.Fatalf("refusal %v, want %s", r.refused, code)
	}
}

// logLen: the arrivals instance h admitted (its admitting steps, `kernel.commit`, and its first,
// `kernel.genesis`; 0: no instance).
func (e *env) logLen(h string) int64 {
	e.t.Helper()
	if !e.booted[h] {
		return 0
	}
	var n int64
	if err := e.p.View(e.ctx, h, func(c *pool.Call) error {
		r, err := c.Op("events", map[string]any{"name": "kernel/step"})
		if err != nil {
			return err
		}
		rows, err := r.Value()
		if err != nil {
			return err
		}
		for _, x := range rows.([]any) {
			kr, err := c.Op("get", x.(map[string]any)["record"].(map[string]any)["kernel"])
			if err != nil {
				return err
			}
			k, err := kr.Value()
			if err != nil {
				return err
			}
			if m := k.(map[string]any)["method"]; m == "kernel.commit" || m == "kernel.genesis" {
				n++
			}
		}
		return nil
	}); err != nil {
		e.t.Fatal(err)
	}
	return n
}

func beefOf(t testing.TB, tx *transaction.Transaction) []byte { return chaintest.BEEF(t, tx) }

// txidOnly: tx's Atomic BEEF with each of the named transactions by txid alone.
func txidOnly(t testing.TB, tx *transaction.Transaction, held ...*transaction.Transaction) []byte {
	t.Helper()
	b, err := transaction.NewBeefFromTransaction(tx)
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range held {
		b.MakeTxidOnly(h.TxID())
	}
	out, err := b.AtomicBytes(tx.TxID())
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func sameIDs(t testing.TB, what string, got []chainhash.Hash, want ...*transaction.Transaction) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s: %v, want %d", what, got, len(want))
	}
	for i := range got {
		if !got[i].IsEqual(want[i].TxID()) {
			t.Fatalf("%s[%d]: %s, want %s", what, i, got[i], want[i].TxID())
		}
	}
}

// memEqualsStore: the chain the store holds, loaded as at start, is the service's memory.
func memEqualsStore(t testing.TB, e *env) {
	t.Helper()
	if err := chain.MemEqualsStore(e.s); err != nil {
		t.Fatal(err)
	}
}

// refusalIn: the refusal an answer carries — its {response}, the kernel's JSON body
// {"status":"error","code","description"} (D-11) — as {status, code?, reason}; nil: none.
func refusalIn(m map[string]any) map[string]any {
	r, ok := m["response"].(map[string]any)
	if !ok {
		return nil
	}
	var b struct{ Status, Code, Description string }
	body, _ := r["body"].([]byte)
	if json.Unmarshal(body, &b) != nil || b.Status != "error" {
		return nil
	}
	out := map[string]any{"status": r["status"], "reason": b.Description}
	if b.Code != "" {
		out["code"] = b.Code
	}
	return out
}

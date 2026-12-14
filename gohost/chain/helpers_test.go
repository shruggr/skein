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
	"github.com/shruggr/skein/gohost/fuel"
	"github.com/shruggr/skein/gohost/fuelwasm"
	"github.com/shruggr/skein/gohost/kernel"
	"github.com/shruggr/skein/gohost/kernelwasm"
	"github.com/shruggr/skein/gohost/pool"
	"github.com/shruggr/skein/gohost/store"
	"github.com/shruggr/skein/gohost/store/mem"
	"github.com/shruggr/skein/gohost/store/pebble"
	"github.com/shruggr/skein/gohost/testsupport/chaintest"
	"github.com/shruggr/skein/gohost/testsupport/fixture"
	"github.com/shruggr/skein/gohost/testsupport/imagetest"
)

// The chain service run as the host runs it: the chain module run by the service (module.go), its
// reads answered by the service, an instance's commit the fixture app txstatus's submit — the view
// pass (kernel.beef: chain.check, the half kept with it) on a view, then the job's write, the half joined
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
			e, err := kernel.NewEngine(b.New(), fuelwasm.Bytes())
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

// hooked: the install's store with hooks: on an instance's save (the commit of an admitting step: the
// job's write, kernel-app stage 4), on the
// chain area's own writes (Engine.ChainCommit: the service's header writes, follow-ons, proofs), and
// a count of the chain views' reads of header facts, the tip and header blocks.
type hooked struct {
	store.Engine
	mu sync.Mutex
	// onSave: called before a Commit of set that settles an admitting step (the job's write, with
	// its chain part); a non-nil error is that Commit's answer, nothing written.
	onSave func(set string) error
	// onChained: called before a Commit of set that carries a chain part (store.Writer.Chain:
	// a request's job's write, or a due write's whose step made chain calls); a non-nil error is that Commit's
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

func (h *hooked) Writer(set string) (store.Writer, error) {
	w, err := h.Engine.Writer(set)
	if err != nil {
		return nil, err
	}
	return &hookedStore{Writer: w, h: h, set: set}, nil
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
	store.Writer
	h       *hooked
	set     string
	moving  bool
	chained bool
}

func (s *hookedStore) Begin() error { s.moving, s.chained = false, false; return s.Writer.Begin() }

func (s *hookedStore) Rollback() error { s.moving, s.chained = false, false; return s.Writer.Rollback() }


func (s *hookedStore) Commit() error {
	if s.chained {
		s.chained = false
		s.h.mu.Lock()
		f := s.h.onChained
		s.h.mu.Unlock()
		if f != nil {
			if err := f(s.set); err != nil {
				s.Writer.Rollback()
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
				s.Writer.Rollback()
				return err
			}
		}
	}
	return s.Writer.Commit()
}

// Step: passed on; a step whose kernel part (put in this batch) is `kernel.commit`
// makes the batch an admitting write (a save, onSave).
func (s *hookedStore) Step(st store.Step) error {
	if b, ok, err := s.Writer.Get(st.Kernel.Bytes()); err == nil && ok {
		if k, err := dagcbor.Map(b); err == nil && k["method"] == "kernel.commit" {
			s.moving = true
		}
	}
	return s.Writer.Step(st)
}

// Chain: passed on, the batch marked as carrying a chain part (onChained).
func (s *hookedStore) Chain(p store.ChainPart) error {
	s.chained = true
	return s.Writer.Chain(p)
}

type countingView struct {
	store.View
	h *hooked
}

var headerKeys = [][]byte{
	append([]byte{'v'}, chain.App+"/header/"...), // every header fact: by height, hash and root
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
	saved  []store.Fact // the chain facts and the instances' follow facts reported, in order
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
			if f.Chain || strings.HasPrefix(f.Name, store.ChainTxPrefix) {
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

// broadcasts: the transactions an instance's follow fact (chain/tx/<txid>) was reported saved for,
// its value not the zero hash, once per transaction, in order: what the broadcaster is told to take
// (gohost/broadcast: a row per transaction, keyed by txid).
func (e *env) broadcasts() []chainhash.Hash {
	e.t.Helper()
	e.mu.Lock()
	saved := append([]store.Fact(nil), e.saved...)
	e.mu.Unlock()
	var out []chainhash.Hash
	seen := map[string]bool{}
	for _, f := range saved {
		t, ok := strings.CutPrefix(f.Name, store.ChainTxPrefix)
		if f.Chain || !ok || seen[t] || chain.IsZero(f.Record) {
			continue
		}
		seen[t] = true
		h, err := chainhash.NewHashFromHex(t)
		if err != nil {
			e.t.Fatal(err)
		}
		out = append(out, *h)
	}
	return out
}

// firedNames: the names of the chain area's facts the store reported saved, in order.
func (e *env) firedNames() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []string
	for _, f := range e.saved {
		if f.Chain {
			out = append(out, f.Name)
		}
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

// proven: whether tx is proven on our best chain (chain/proof/tx/<txid> names a BUMP record).
func (e *env) proven(tx *transaction.Transaction) bool {
	e.t.Helper()
	ok, err := e.s.Proven(*tx.TxID())
	if err != nil {
		e.t.Fatal(err)
	}
	return ok
}

// wantProven: tx proven on our best chain: chain/proof/tx/<txid> names the BUMP record that
// chain/proof/root/<root>/<txid> names under the root of tx's path, the record held, at height.
func (e *env) wantProven(tx *transaction.Transaction, height uint32) {
	e.t.Helper()
	r, err := e.s.Latest(chain.ProofTxName(*tx.TxID()))
	if err != nil || r == nil || chain.IsZero(r.CID) {
		e.t.Fatalf("%s: not proven (%v %v)", tx.TxID(), r, err)
	}
	if h, ok := r.Uint("height"); !ok || h != uint64(height) {
		e.t.Fatalf("%s: proven at %v, want %d", tx.TxID(), r.Fields["height"], height)
	}
	root, err := tx.MerklePath.ComputeRoot(tx.TxID())
	if err != nil {
		e.t.Fatal(err)
	}
	u, err := e.s.Latest(proofRootName(*root, *tx.TxID()))
	if err != nil || u == nil || !u.CID.Equals(r.CID) {
		e.t.Fatalf("%s: the proof under its root %v %v, want %s", tx.TxID(), u, err, r.CID)
	}
}

// wantUnproven: tx is not proven on our best chain: no chain/proof/tx/<txid>, or the zero hash.
func (e *env) wantUnproven(tx *transaction.Transaction) {
	e.t.Helper()
	if e.proven(tx) {
		e.t.Fatalf("%s: proven", tx.TxID())
	}
}

// wantStale: tx's proof went stale: chain/proof/tx/<txid> was a BUMP record and is now the dag-cbor
// zero hash.
func (e *env) wantStale(tx *transaction.Transaction) {
	e.t.Helper()
	vs, err := e.s.Versions(chain.ProofTxName(*tx.TxID()))
	if err != nil || len(vs) < 2 {
		e.t.Fatalf("%s: %d versions of its proof fact %v", tx.TxID(), len(vs), err)
	}
	if last := vs[len(vs)-1]; !last.CID.Equals(chain.ZeroDagCbor) || chain.IsZero(vs[len(vs)-2].CID) {
		e.t.Fatalf("%s: its proof fact %s after %s, want the dag-cbor zero after a BUMP record", tx.TxID(), last.CID, vs[len(vs)-2].CID)
	}
}

// proofRootName: chain/proof/root/<root>/<txid>.
func proofRootName(root, txid chainhash.Hash) string {
	return fmt.Sprintf("%s/proof/root/%s/%s", chain.App, root, txid)
}

// wantSpend: chain/spend/<src>.<vout>: by nil — no such fact; else the bitcoin-tx CID of by (by
// proven on our best chain spends it).
func (e *env) wantSpend(src *transaction.Transaction, vout uint32, by *transaction.Transaction) {
	e.t.Helper()
	r, err := e.s.Latest(chain.SpendName(*src.TxID(), vout))
	if err != nil {
		e.t.Fatal(err)
	}
	switch {
	case by == nil && r != nil:
		e.t.Fatalf("output %s.%d: spent by %s, want no spend fact", src.TxID(), vout, r.CID)
	case by != nil && (r == nil || !r.CID.Equals(chain.TxCID(*by.TxID()))):
		e.t.Fatalf("output %s.%d: %v, want spent by %s", src.TxID(), vout, r, by.TxID())
	}
}

// wantSpendZero: chain/spend/<src>.<vout> named a spender and is now the bitcoin-tx zero hash (that
// spender's proof went stale).
func (e *env) wantSpendZero(src *transaction.Transaction, vout uint32) {
	e.t.Helper()
	vs, err := e.s.Versions(chain.SpendName(*src.TxID(), vout))
	if err != nil || len(vs) < 2 || !vs[len(vs)-1].CID.Equals(chain.ZeroTx) || chain.IsZero(vs[len(vs)-2].CID) {
		e.t.Fatalf("output %s.%d: %v %v, want a spender then the bitcoin-tx zero", src.TxID(), vout, vs, err)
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

// gitBlob: b as a git blob object, handed in given by its CID's bytes (the {image} call's given read
// side, plan-ka-stage5 C-2: written only if the kernel puts it).
func gitBlob(t testing.TB, given map[string][]byte, b []byte) cid.Cid {
	t.Helper()
	obj := append([]byte(fmt.Sprintf("blob %d\x00", len(b))), b...)
	sum := sha1.Sum(obj)
	h, err := mh.Encode(sum[:], mh.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	c := cid.NewCidV1(cid.GitRaw, h)
	given[string(c.Bytes())] = obj
	return c
}

// walk: every regular file under dir (`.git` skipped) as {path, mode, blob}, its blob in given (as
// gohost/boot/source.go walks a folder).
func walk(t testing.TB, given map[string][]byte, dir string) []any {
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
		out = append(out, map[string]any{"path": filepath.ToSlash(rel), "mode": mode, "blob": gitBlob(t, given, b)})
	}
	return out
}

// image: instance h made by the {image} arrival (pool.Pool.Image): given (the walked blobs) and the
// boot input object {image, apps, identity, handle}, encoded, by its CID; the instance's first step
// must be written.
func (e *env) image(h string, given map[string][]byte, image []any, apps map[string]any) {
	e.t.Helper()
	image, kern := imagetest.WithKernel(given, image) // the shipped kernel, as the stock host adds it
	in := dagcbor.MustEncode(map[string]any{"image": image, "apps": apps, "identity": identity, "handle": h})
	c, err := cid.Prefix{Version: 1, Codec: cid.DagCBOR, MhType: mh.SHA2_256, MhLength: -1}.Sum(in)
	if err != nil {
		e.t.Fatal(err)
	}
	given[string(c.Bytes())] = in
	out, err := e.p.Image(e.ctx, h, kern, given, c, time.Unix(1764547200, 0))
	if err != nil {
		e.t.Fatal(err)
	}
	if !out.Wrote {
		e.t.Fatalf("not made: %+v", out.Response)
	}
}

// boot: instance h made (once) from the default image with the chain app (fixture.Chain) installed
// first, then the fixture app txstatus over it (kernel-zig/test/call/txstatus).
func (e *env) boot(h string) {
	e.t.Helper()
	if e.booted[h] {
		return
	}
	given := map[string][]byte{}
	img := walk(e.t, given, filepath.Join(root, "images", "default"))
	img = append(img, map[string]any{"path": "etc/apps.json", "mode": "100644", "blob": gitBlob(e.t, given, []byte(`{"install": ["../chain", "../txstatus"]}`))})
	ch := walk(e.t, given, fixture.Chain())
	app := walk(e.t, given, filepath.Join(root, "kernel-zig", "test", "call", "txstatus"))
	e.image(h, given, img, map[string]any{"../chain": ch, "../txstatus": app})
	e.booted[h] = true
}

var clock atomic.Int64

// arrival: an arrival and the host's clock for it (a time that moves forward).
type arrival struct {
	a  any
	at time.Time
}

// tick: the next time of the tests' clock.
func tick() time.Time {
	n := clock.Add(1)
	return time.Unix(int64(1764547200)+n/1000000, (n%1000000)*1000)
}

// submit: the submit's arrival (unsigned), the BEEF its body.
func submit(beef []byte) arrival { return arrivalTo("/txstatus/submit", beef) }

// arrivalTo: an unsigned request to path with body.
func arrivalTo(path string, body []byte) arrival {
	rec := map[string]any{"kind": "request", "payload": map[string]any{"method": "POST", "path": path, "query": "", "headers": map[string]any{}, "body": body}}
	return arrival{a: map[string]any{"request": map[string]any{"record": rec}}, at: tick()}
}

// checked: an arrival's VIEW PASS and what it came to (the step it built with its reads and chain
// half, or a response).
type checked struct {
	arrival
	e kernel.Entered
}

// check: the submit of beef's view pass on instance h (booted first).
func (e *env) check(h string, beef []byte) checked {
	e.t.Helper()
	return e.checkArrival(h, submit(beef))
}

// checkArrival: arrival's VIEW PASS on instance h (booted first) — one kernel call over a store view of
// h with the pool's peers (the chain, other sources), as pool.Pool.Enter makes it, made here so a test
// can act between the pass and its job (pool.Pool.Enter makes both at once).
func (e *env) checkArrival(h string, a arrival) checked {
	e.t.Helper()
	e.boot(h)
	in := dagcbor.MustEncode(map[string]any{"arrival": a.a, "time": a.at.UnixNano()})
	k, err := e.eng.NewKernel(fuel.RawCID(kernelwasm.Bytes()), func() ([]byte, error) { return kernelwasm.Bytes(), nil })
	if err != nil {
		e.t.Fatal(err)
	}
	defer k.Discard()
	v, err := e.st.View(h)
	if err != nil {
		e.t.Fatal(err)
	}
	defer v.Close()
	x := checked{arrival: a}
	x.e, err = k.Enter(v, in, nil, kernel.Peers{
		ChainCheck: func(b []byte, pending *store.ChainPart) ([]byte, *store.ChainPart, error) {
			return e.sw.Check(e.ctx, b, pending)
		},
		Source: func(name string) (store.View, error) {
			if name != store.ChainSource {
				return nil, nil // the chain area only: no instance reads another
			}
			return e.st.ChainView()
		},
		Notify: func(string, []byte) {},
	})
	if err != nil {
		e.t.Fatalf("the view pass at %s: %v", h, err)
	}
	return x
}

// result: what an arrival came to: the pool's answer, the thread's answer (its client's: the
// thread's ending step's `client`, read as the front reads it) and the refusal (the view pass's
// response, or a rerun's).
type result struct {
	c       pool.Entered
	answer  map[string]any
	refused map[string]any
}

func (r result) code() string { s, _ := r.refused["code"].(string); return s }

// commitOf: the JOB of a view pass made earlier, as pool.Pool.Enter makes it: its step written
// (pool.Writer.Commit), held to what the pass read; refused (a read changed): the arrival again inside
// the job, the same arrival and time (pool.Writer.Enter), the reruns counted. A response: no job.
func (e *env) commitOf(h string, x checked) (result, error) {
	e.t.Helper()
	if x.e.Step == nil {
		return e.settled(h, pool.Entered{Thread: x.e.Thread, Response: x.e.Response})
	}
	var out pool.Entered
	err := e.p.Job(e.ctx, h, func(w *pool.Writer) error {
		err := w.Commit(x.e)
		if err == nil {
			out = pool.Entered{Thread: x.e.Thread, Wrote: true}
			return nil
		}
		if !errors.Is(err, store.ErrRefused) {
			return err
		}
		out, err = w.Enter(x.a, x.at)
		out.Reruns++
		return err
	})
	if err != nil {
		return result{c: out}, err
	}
	return e.settled(h, out)
}

// settled: what an arrival came to (out): a response is its refusal; a thread runs its due calls (the
// due service's, each a job of its own: kernel-app stage 3) until a call steps nothing, then its
// client's answer is read (store.ThreadStep → client).
func (e *env) settled(h string, out pool.Entered) (result, error) {
	r := result{c: out}
	if out.Response != nil {
		r.refused = refusalIn(map[string]any{"response": out.Response.Map()})
		return r, nil
	}
	if !out.Thread.Defined() {
		return r, nil
	}
	for {
		d, err := e.p.Due(e.ctx, h, out.Thread, time.Now())
		if err != nil {
			return r, err
		}
		if !d.Stepped {
			break
		}
	}
	err := e.p.View(e.ctx, h, func(v store.View) error {
		st, ok, err := store.ThreadStep(v, out.Thread)
		if err != nil || !ok || !st.Ended || !st.Client.Defined() {
			return err
		}
		b, ok, err := v.Get(st.Client.Bytes())
		if err != nil || !ok {
			return fmt.Errorf("the answer of %s: %v %v", out.Thread, ok, err)
		}
		r.answer, err = dagcbor.Map(b)
		return err
	})
	return r, err
}

// refusedOf: the refusal a view pass answered (refusalIn); nil: none.
func refusedOf(x checked) map[string]any {
	if x.e.Response == nil {
		return nil
	}
	return refusalIn(map[string]any{"response": x.e.Response.Map()})
}

// commit: the front's flow at instance h (pool.Pool.Enter): the view pass, then the job when it
// built a step.
func (e *env) commit(h string, beef []byte) (result, error) {
	e.t.Helper()
	return e.enter(h, submit(beef))
}

// post: the front's flow for a request to path with body at instance h (as commit).
func (e *env) post(h, path string, body []byte) (result, error) {
	e.t.Helper()
	return e.enter(h, arrivalTo(path, body))
}

// enter: a's front flow at instance h (booted first): pool.Pool.Enter, then settled.
func (e *env) enter(h string, a arrival) (result, error) {
	e.t.Helper()
	e.boot(h)
	out, err := e.p.Enter(e.ctx, h, a.a, a.at)
	if err != nil {
		return result{c: out}, err
	}
	return e.settled(h, out)
}

// handled: the thread's answer of a committed request {status, body: <decoded dag-cbor>}.
func handled(t testing.TB, r result, err error) (status int64, body map[string]any) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	if r.refused != nil || r.answer == nil {
		t.Fatalf("not committed: %v", r.refused)
	}
	status, _ = r.answer["status"].(int64)
	if b, ok := r.answer["body"].([]byte); ok {
		body, _ = dagcbor.Map(b)
	}
	return status, body
}

// versions: every version of instance h's fact name, oldest first, each its record decoded.
func (e *env) versions(h, name string) []map[string]any {
	e.t.Helper()
	var out []map[string]any
	if err := e.p.View(e.ctx, h, func(v store.View) error {
		fs, err := store.Under(v, name)
		if err != nil {
			return err
		}
		for _, f := range fs {
			if f.Name != name {
				continue
			}
			b, ok, err := v.Get(f.Record.Bytes())
			if err != nil || !ok {
				return fmt.Errorf("the record of %s: %v %v", name, ok, err)
			}
			m, err := dagcbor.Map(b)
			if err != nil {
				return err
			}
			out = append(out, m)
		}
		return nil
	}); err != nil {
		e.t.Fatal(err)
	}
	return out
}

// follows: every version of instance h's follow fact of tx (the chain app's chain/tx/<txid>), oldest
// first, each its record decoded (a typed BEEF's: the BEEF type's envelope {form, beef, txid, …}).
func (e *env) follows(h string, tx *transaction.Transaction) []map[string]any {
	e.t.Helper()
	return e.versions(h, store.ChainTxPrefix+tx.TxID().String())
}

// followsIn: whether instance h's set holds a follow fact of tx, read on the store itself (not
// through the pool: a save hook may ask it).
func (e *env) followsIn(h string, tx *transaction.Transaction) bool {
	e.t.Helper()
	v, err := e.base.View(h)
	if err != nil {
		e.t.Fatal(err)
	}
	defer v.Close()
	fs, err := store.Under(v, store.ChainTxPrefix+tx.TxID().String())
	if err != nil {
		e.t.Fatal(err)
	}
	return len(fs) > 0
}

// wantFollows: instance h follows tx: one statement of chain/tx/<txid>, a typed BEEF of tx (its
// envelope names tx; the read row reads it back as the BEEF object).
func (e *env) wantFollows(h string, tx *transaction.Transaction) map[string]any {
	e.t.Helper()
	fs := e.follows(h, tx)
	if len(fs) != 1 || fs[0]["txid"] != tx.TxID().String() {
		e.t.Fatalf("%s follows %s: %v", h, tx.TxID(), fs)
	}
	if _, ok := fs[0]["beef"].(cid.Cid); !ok {
		e.t.Fatalf("%s follows %s: not a BEEF envelope %v", h, tx.TxID(), fs[0])
	}
	if w := e.followed(h, tx); w != "beef" {
		e.t.Fatalf("%s follows %s: read as %q, want beef", h, tx.TxID(), w)
	}
	return fs[0]
}

// followed: what instance h's read row /txstatus/tx/<txid> answers its follow fact of tx is: "beef"
// (a typed BEEF, hydrated), "zero", "other"; "" none (the row answers 404 when it holds nothing).
func (e *env) followed(h string, tx *transaction.Transaction) string {
	e.t.Helper()
	rec := map[string]any{"kind": "request", "payload": map[string]any{"method": "GET", "path": "/txstatus/tx/" + tx.TxID().String(), "query": "", "headers": map[string]any{}, "body": []byte{}}}
	x := e.checkArrival(h, arrival{a: map[string]any{"request": map[string]any{"record": rec}}, at: tick()})
	if x.e.Response == nil {
		e.t.Fatalf("the read of %s at %s: no response", tx.TxID(), h)
	}
	if x.e.Response.Status == 404 {
		return ""
	}
	if x.e.Response.Status != 200 {
		e.t.Fatalf("the read of %s at %s: %+v", tx.TxID(), h, x.e.Response.Map())
	}
	body, err := dagcbor.Map(x.e.Response.Body)
	if err != nil {
		e.t.Fatal(err)
	}
	w, _ := body["followed"].(string)
	return w
}

// wantCommitted: r is a committed submit of tx (200, the txid answered).
func wantCommitted(t testing.TB, r result, tx *transaction.Transaction) {
	t.Helper()
	if r.refused != nil || r.answer == nil {
		t.Fatalf("not committed: %v (%d reruns)", r.refused, r.c.Reruns)
	}
	if r.answer["status"] != int64(200) {
		t.Fatalf("the answer %v", r.answer)
	}
	body, err := dagcbor.Map(r.answer["body"].([]byte))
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
// `kernel.genesis`; 0: no instance): every version of kernel/step whose step's kernel part is one.
func (e *env) logLen(h string) int64 {
	e.t.Helper()
	if !e.booted[h] {
		return 0
	}
	var n int64
	if err := e.p.View(e.ctx, h, func(v store.View) error {
		fs, err := store.Under(v, store.StepFact)
		if err != nil {
			return err
		}
		for _, f := range fs {
			if f.Name != store.StepFact {
				continue
			}
			st, err := store.ReadStep(v, f.Record)
			if err != nil {
				return err
			}
			b, ok, err := v.Get(st.Kernel.Bytes())
			if err != nil || !ok {
				return fmt.Errorf("the kernel part of %s: %v %v", st.CID, ok, err)
			}
			k, err := dagcbor.Map(b)
			if err != nil {
				return err
			}
			if m := k["method"]; m == "kernel.commit" || m == "kernel.genesis" {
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

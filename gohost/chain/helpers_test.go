package chain

import (
	"context"
	"crypto/rand"
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/block"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/transaction/template/p2pkh"
	"github.com/ipfs/go-cid"
	mh "github.com/multiformats/go-multihash"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/engine/enginetest"
	"github.com/shruggr/skein/gohost/kernel"
	"github.com/shruggr/skein/gohost/kernelwasm"
	"github.com/shruggr/skein/gohost/pool"
	"github.com/shruggr/skein/gohost/store"
	"github.com/shruggr/skein/gohost/store/mem"
	"github.com/shruggr/skein/gohost/store/pebble"
	"github.com/shruggr/skein/gohost/testsupport/apptest"
)

// The repository root (gohost/chain → ..).
var root = filepath.Join("..", "..")

// The node's handle in every test (the store's node set).
const node = "node"

// The secp256k1 generator, compressed: a valid identity key.
var identity, _ = hex.DecodeString("0279be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f81798")

type poolCall = pool.Call

// quiet: the tests' logger (warnings the tests cause on purpose are not printed).
var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

// ------------------------------------------------------------------ engines

var (
	enginesOnce sync.Once
	engines     []*kernel.Engine
	engineNames []string
	enginesErr  error
)

// allEngines: one Engine per backend (wazero; wasmtime too under the tag), made once.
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

func memStore() store.Engine { return mem.New(node) }

func pebbleStore(t testing.TB, dir string) *pebble.Engine {
	t.Helper()
	p, err := pebble.Open(dir, pebble.Options{Node: node})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// ------------------------------------------------------------------ the host's wiring, as H8 makes it

// sink: every notice, by handle (after the Service saw it).
type sink struct {
	mu  sync.Mutex
	got map[string][]pool.Notice
}

func (s *sink) add(h string, ns []pool.Notice) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.got == nil {
		s.got = map[string][]pool.Notice{}
	}
	s.got[h] = append(s.got[h], ns...)
}

// emits: the node's emits addressed addr ("" = all).
func (s *sink) emits(t testing.TB, addr string) []Emit {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Emit
	for _, n := range s.got[node] {
		if n.Op != "emit" {
			continue
		}
		e, err := DecodeEmit(n.V)
		if err != nil {
			t.Fatal(err)
		}
		if addr == "" || e.Address == addr {
			out = append(out, e)
		}
	}
	return out
}

// recBroadcaster: a recorder; fail makes every call answer it; during runs on each call.
type recBroadcaster struct {
	mu     sync.Mutex
	got    []Broadcast
	fail   error
	during func(Broadcast)
}

func (r *recBroadcaster) Broadcast(b Broadcast) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.during != nil {
		r.during(b)
	}
	r.got = append(r.got, b)
	return r.fail
}

func (r *recBroadcaster) all() []Broadcast {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]Broadcast(nil), r.got...)
}

type env struct {
	t     testing.TB
	e     *kernel.Engine
	st    store.Engine
	p     *pool.Pool
	svc   *Service
	sink  *sink
	bc    *recBroadcaster
	chain *fakeChain
	// answer: the time spent in Service.Answer (the node's check), per call (measurement).
	answerNs atomic.Int64
	answers  atomic.Int64
	// onAnswer: called first in every chain request (a test sets it around one call).
	onAnswer func()
	// sinkHook: called after the Service in the sink (the benchmark's timing); set before use.
	sinkHook func(h string, ns []pool.Notice)
}

type envOpt struct {
	size   int
	st     store.Engine // nil: store/mem
	noBc   bool
	noBoot bool
}

// newEnv: a pool and a Service wired as H8 wires them; the node booted from images/default and the
// chain app at SKEIN_CHAIN_DIR (skipped when unset).
func newEnv(t testing.TB, e *kernel.Engine, o envOpt) *env {
	t.Helper()
	chainDir := apptest.Chain(t)
	st := o.st
	if st == nil {
		st = mem.New(node)
	}
	v := &env{t: t, e: e, st: st, sink: &sink{}, bc: &recBroadcaster{}}
	var svc *Service
	p, err := pool.New(pool.Config{Engine: e, Store: st, Size: o.size, Log: quiet,
		Chain: func(ctx context.Context, a *pool.Asker, val []byte) ([]byte, error) {
			if v.onAnswer != nil {
				v.onAnswer()
			}
			start := time.Now()
			out, err := svc.Answer(ctx, a, val)
			v.answerNs.Add(int64(time.Since(start)))
			v.answers.Add(1)
			return out, err
		},
		Notices: func(h string, ns []pool.Notice) {
			svc.Notices(h, ns)
			v.sink.add(h, ns)
			if v.sinkHook != nil {
				v.sinkHook(h, ns)
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { p.Close() })
	var bc Broadcaster = v.bc
	if o.noBc {
		bc = nil
	}
	svc, err = New(p, Config{Node: node, Network: "regtest", Broadcaster: bc, Log: quiet})
	if err != nil {
		t.Fatal(err)
	}
	v.p, v.svc = p, svc
	if !o.noBoot {
		bootNode(t, p, st, chainDir)
	}
	v.chain = newFakeChain(t)
	return v
}

// ------------------------------------------------------------------ the node: booted as pool/boot_test.go does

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
}

// ------------------------------------------------------------------ an instance: the test app `next`

// The rows of a test instance (kernel-zig/test/call/next.wasm as the app `next`; K5's rows).
var rows = []any{
	map[string]any{"kind": "event", "name": "next/svc", "service": "chain", "handler": "next.main.event"},
	map[string]any{"kind": "request", "path": "/submit", "role": "anyone", "checks": []any{"next.main.pass", "chain.beef"}, "callback": "next/svc"},
	map[string]any{"kind": "request", "path": "/submit2", "role": "anyone", "checks": []any{"chain.beef", "chain.beef"}, "callback": "next/svc"},
	map[string]any{"kind": "request", "path": "/submit-later", "role": "anyone", "checks": []any{"chain.beef", "next.main.reject"}, "callback": "next/svc"},
	// plan-facts-index step 5: the app's code emits next/watching/<the body> (next.wasm `handle`).
	map[string]any{"kind": "request", "path": "/watch", "role": "anyone", "checks": []any{"next.main.pass"}, "handler": "next.main.handle"},
	// overlay-facts step 1: a check that reads the node's chain/tip through the `chain` import and
	// refuses 418 ERR_SEEN saying what it saw (next.wasm `chainevents`).
	map[string]any{"kind": "request", "path": "/state", "role": "anyone", "checks": []any{"next.main.chainevents"}, "handler": "next.main.handle"},
}

func rawCID(b []byte) cid.Cid {
	h, _ := mh.Sum(b, mh.SHA2_256, -1)
	return cid.NewCidV1(cid.Raw, h)
}

// instance: genesis of h (the app `next`, granted the chain service) through a Job, then Recover.
func (v *env) instance(h string) {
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
}

// okv: the frame answered ok; its value.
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

// submitted: what one submission came to (H8's flow).
type submitted struct {
	reply kernel.Reply   // the instance's CHECK answer
	regs  []Registration // the hand-off's outcomes (nil: no hand-off)
	err   error          // HandOff's error
}

// submit: H8's flow — a ticket table, the instance's CHECK on a view, the hand-off.
func (v *env) submit(ctx context.Context, h, path string, body []byte) submitted {
	ctx2, tk := v.svc.Tickets(ctx)
	defer tk.Drop()
	var out submitted
	err := v.p.View(ctx2, h, func(c *pool.Call) error {
		var err error
		out.reply, err = c.Check(request(path, body))
		return err
	})
	if err != nil {
		out.err = err
		return out
	}
	if out.reply.Error != "" {
		return out
	}
	fs, err := dagcbor.Fields(out.reply.OK)
	if err != nil {
		out.err = err
		return out
	}
	if ho := fs["handoff"]; ho != nil {
		out.regs, out.err = tk.HandOff(ctx, ho)
	}
	return out
}

// refusal: {status, code, reason} of a {refused} answer (CHECK or COMMIT); nil when not refused.
func refusal(t testing.TB, r kernel.Reply) map[string]any {
	t.Helper()
	if r.Error != "" || r.OK == nil {
		return nil
	}
	m, err := dagcbor.Map(r.OK)
	if err != nil {
		t.Fatal(err)
	}
	x, _ := m["refused"].(map[string]any)
	return x
}

// committed: the {committed} of a COMMIT, or nil.
func committed(c pool.Committed) map[string]any {
	x, err := c.Reply.Value()
	if err != nil {
		return nil
	}
	m, _ := x.(map[string]any)
	out, _ := m["committed"].(map[string]any)
	return out
}

func (v *env) expectRefused(r kernel.Reply, status int64, code string) map[string]any {
	v.t.Helper()
	ref := refusal(v.t, r)
	if ref == nil || ref["status"] != status || ref["code"] != code {
		v.t.Fatalf("want %d %s, got %+v (error %q)", status, code, ref, r.Error)
	}
	return ref
}

// one: the submission handed off one registration that committed; its committed answer.
func (v *env) one(s submitted) map[string]any {
	v.t.Helper()
	if s.err != nil || len(s.regs) != 1 || s.regs[0].Err != nil {
		v.t.Fatalf("not one registration: err %v regs %+v reply %v %q", s.err, s.regs, refusal(v.t, s.reply), s.reply.Error)
	}
	c := committed(s.regs[0].Committed)
	if c == nil {
		v.t.Fatalf("not committed: %v %q", refusal(v.t, s.regs[0].Committed.Reply), s.regs[0].Committed.Reply.Error)
	}
	return c
}

// logLen of h: the log tip's n + 1, on a view.
func (v *env) logLen(h string) int64 {
	v.t.Helper()
	var n int64
	if err := v.p.View(context.Background(), h, func(c *pool.Call) error {
		tip := okv(v.t)(c.Op("tip", nil)).(cid.Cid)
		n = okv(v.t)(c.Op("get", tip)).(map[string]any)["n"].(int64) + 1
		return nil
	}); err != nil {
		v.t.Fatal(err)
	}
	return n
}

// tipEntry of h: the log tip record.
func (v *env) tipEntry(h string) map[string]any {
	v.t.Helper()
	var out map[string]any
	if err := v.p.View(context.Background(), h, func(c *pool.Call) error {
		tip := okv(v.t)(c.Op("tip", nil)).(cid.Cid)
		out = okv(v.t)(c.Op("get", tip)).(map[string]any)
		return nil
	}); err != nil {
		v.t.Fatal(err)
	}
	return out
}

// head of h's name, on a view (nil: none).
func (v *env) head(h, name string) any {
	v.t.Helper()
	var out any
	if err := v.p.View(context.Background(), h, func(c *pool.Call) error {
		out = okv(v.t)(c.Op("head", name))
		return nil
	}); err != nil {
		v.t.Fatal(err)
	}
	return out
}

// facts: the node's events under name.
func (v *env) facts(name string) []any {
	v.t.Helper()
	var out []any
	if err := v.p.View(context.Background(), node, func(c *pool.Call) error {
		out = okv(v.t)(c.Op("events", map[string]any{"name": name})).([]any)
		return nil
	}); err != nil {
		v.t.Fatal(err)
	}
	return out
}

// headers: TakeHeaders of raws following the node's tip, which must be taken (one node commit).
func (v *env) headers(raws ...[]byte) Tip {
	v.t.Helper()
	tip, c, err := v.svc.TakeHeaders(context.Background(), 0, raws)
	if err != nil {
		v.t.Fatal(err)
	}
	if !tip.Moved || committed(c) == nil {
		v.t.Fatalf("headers: %+v %v %q", tip, refusal(v.t, c.Reply), c.Reply.Error)
	}
	return tip
}

// ------------------------------------------------------------------ chain data, built with go-sdk

// The regtest genesis block's hash (display hex): the first header links to it.
const regtestGenesis = "0f9188f13cb7b2c71f2a335e3a4fc328bf5beb436012afca590b1a11466e2206"

type fakeChain struct {
	t      testing.TB
	key    *ec.PrivateKey
	lock   *script.Script
	prev   chainhash.Hash
	height uint32
}

func newFakeChain(t testing.TB) *fakeChain {
	t.Helper()
	key, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	addr, err := script.NewAddressFromPublicKey(key.PubKey(), false)
	if err != nil {
		t.Fatal(err)
	}
	lock, err := p2pkh.Lock(addr)
	if err != nil {
		t.Fatal(err)
	}
	g, _ := chainhash.NewHashFromHex(regtestGenesis)
	return &fakeChain{t: t, key: key, lock: lock, prev: *g}
}

// mine: the next header, over a block holding a stand-in first leaf and tx; tx's merkle path set.
func (f *fakeChain) mine(tx *transaction.Transaction) []byte {
	f.t.Helper()
	f.height++
	var cb chainhash.Hash
	rand.Read(cb[:])
	txid := tx.TxID()
	yes := true
	mp := transaction.NewMerklePath(f.height, [][]*transaction.PathElement{{
		{Offset: 0, Hash: &cb}, {Offset: 1, Hash: txid, Txid: &yes},
	}})
	root, err := mp.ComputeRoot(txid)
	if err != nil {
		f.t.Fatal(err)
	}
	tx.MerklePath = mp
	return f.header(*root)
}

// empty: the next header over a block with no transaction of ours.
func (f *fakeChain) empty() []byte {
	f.height++
	var r chainhash.Hash
	rand.Read(r[:])
	return f.header(r)
}

var target = new(big.Int).Lsh(big.NewInt(0x7fffff), 8*(0x20-3))

func (f *fakeChain) header(root chainhash.Hash) []byte {
	h := block.Header{Version: 1, PrevHash: f.prev, MerkleRoot: root, Timestamp: 1296688602 + 600*f.height, Bits: 0x207fffff}
	for {
		hash := h.Hash()
		n, _ := new(big.Int).SetString(hash.String(), 16)
		if n.Cmp(target) <= 0 {
			f.prev = hash
			return h.Bytes()
		}
		h.Nonce++
	}
}

// fund: a transaction of n outputs of 1,000 sat to our key (its own input a made-up prevout:
// it is proven by its block, never by its inputs). Not mined yet.
func (f *fakeChain) fund(n int) *transaction.Transaction {
	tx := transaction.NewTransaction()
	var prev chainhash.Hash
	rand.Read(prev[:])
	tx.AddInput(&transaction.TransactionInput{SourceTXID: &prev, SourceTxOutIndex: 0, UnlockingScript: &script.Script{}, SequenceNumber: 0xffffffff})
	for i := 0; i < n; i++ {
		tx.AddOutput(&transaction.TransactionOutput{Satoshis: 1000, LockingScript: f.lock})
	}
	return tx
}

// spend: a transaction spending src:vout to our key, paying amount.
func (f *fakeChain) spend(src *transaction.Transaction, vout uint32, amount uint64) *transaction.Transaction {
	f.t.Helper()
	tx := transaction.NewTransaction()
	unlock, err := p2pkh.Unlock(f.key, nil)
	if err != nil {
		f.t.Fatal(err)
	}
	tx.AddInput(&transaction.TransactionInput{SourceTXID: src.TxID(), SourceTxOutIndex: vout, SourceTransaction: src, UnlockingScriptTemplate: unlock, SequenceNumber: 0xffffffff})
	tx.AddOutput(&transaction.TransactionOutput{Satoshis: amount, LockingScript: f.lock})
	if err := tx.Sign(); err != nil {
		f.t.Fatal(err)
	}
	return tx
}

func beefOf(t testing.TB, tx *transaction.Transaction) []byte {
	t.Helper()
	b, err := tx.BEEF()
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// funded: a funding transaction of n outputs mined at the next height, its header taken.
func (v *env) funded(n int) *transaction.Transaction {
	v.t.Helper()
	f := v.chain.fund(n)
	v.headers(v.chain.mine(f))
	return f
}

// answer: a committed answer's record (the kernel names it by CID), read on a node view.
func (v *env) answer(c map[string]any) map[string]any {
	v.t.Helper()
	a, ok := v.resolve(c["answer"]).(map[string]any)
	if !ok {
		v.t.Fatalf("no answer in %v", c)
	}
	return a
}

// resolve: x, or the node's record x names when x is a CID.
func (v *env) resolve(x any) any {
	v.t.Helper()
	c, ok := x.(cid.Cid)
	if !ok {
		return x
	}
	var out any
	if err := v.p.View(context.Background(), node, func(k *pool.Call) error {
		out = okv(v.t)(k.Op("get", c))
		return nil
	}); err != nil {
		v.t.Fatal(err)
	}
	return out
}

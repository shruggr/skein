package status

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/ipfs/go-cid"
	mh "github.com/multiformats/go-multihash"

	"github.com/shruggr/skein/gohost/boot"
	"github.com/shruggr/skein/gohost/chain"
	"github.com/shruggr/skein/gohost/chainimage"
	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/due"
	"github.com/shruggr/skein/gohost/engine/enginetest"
	"github.com/shruggr/skein/gohost/front"
	"github.com/shruggr/skein/gohost/fuelwasm"
	"github.com/shruggr/skein/gohost/kernel"
	"github.com/shruggr/skein/gohost/kernelwasm"
	"github.com/shruggr/skein/gohost/keys"
	"github.com/shruggr/skein/gohost/pool"
	"github.com/shruggr/skein/gohost/signed"
	"github.com/shruggr/skein/gohost/signer"
	"github.com/shruggr/skein/gohost/signerwasm"
	"github.com/shruggr/skein/gohost/store"
	"github.com/shruggr/skein/gohost/store/mem"
	"github.com/shruggr/skein/gohost/store/pebble"
	"github.com/shruggr/skein/gohost/tell"
	"github.com/shruggr/skein/gohost/testsupport/chaintest"
	"github.com/shruggr/skein/gohost/testsupport/fixture"
	"github.com/shruggr/skein/gohost/testsupport/imagetest"
)

var (
	engOnce sync.Once
	eng     *kernel.Engine
	engErr  error
)

func engine(t testing.TB) *kernel.Engine {
	engOnce.Do(func() {
		eng, engErr = kernel.NewEngine(enginetest.Backends()[0].New(), fuelwasm.Bytes())
	})
	if engErr != nil {
		t.Fatal(engErr)
	}
	return eng
}

func eachStore(t *testing.T, f func(t *testing.T, s store.Engine)) {
	t.Run("mem", func(t *testing.T) { f(t, mem.New()) })
	t.Run("pebble", func(t *testing.T) { f(t, openPebble(t, t.TempDir())) })
}

func openPebble(t *testing.T, dir string) store.Engine {
	p, err := pebble.Open(filepath.Join(dir, "db"), pebble.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { p.Close() })
	return p
}

// delivered: one delivery the service ran: the path delivered ("" nothing to deliver), its outcome
// code ("" taken).
type delivered struct {
	handle string
	path   string
	code   string
	err    error
}

// world: a pool over s with the chain service and a wallet (the host's keys over a master key made
// for the test, the signer module answering); the store's saves told to the status service and the
// due service by a tell.Tool (replaceable: a restart); instances of txstatus over the chain app, and
// the `chain` instance from the stock host's chain image.
type world struct {
	t       *testing.T
	ctx     context.Context
	s       store.Engine
	svc     *chain.Service
	c       *chaintest.Chain
	p       *pool.Pool
	ks      *keys.Keys
	st      atomic.Pointer[Service]
	du      atomic.Pointer[due.Runner]
	tl      atomic.Pointer[tell.Tool]
	stopped sync.Map
	clock   atomic.Int64
	mu      sync.Mutex
	got     []delivered
}

func newWorld(t *testing.T, s store.Engine) *world {
	w := &world{t: t, ctx: context.Background(), s: s, c: chaintest.New(t)}
	var err error
	e := engine(t)
	if w.svc, err = chain.New(chain.Config{Store: s, Network: chain.Regtest, Runtime: e.Runtime()}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { w.svc.Close() })
	master, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	sg, err := signer.New(e.Runtime(), signerwasm.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	if w.ks, err = keys.Master(master, "", 0, sg); err != nil {
		t.Fatal(err)
	}
	if w.p, err = pool.New(pool.Config{Engine: e, Store: s, Chain: w.svc, Wallet: w.ks.Call, Size: 4, Stopped: w.isStopped}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		w.close()
		w.p.Close()
	})
	w.service()
	if err := w.svc.Start(w.ctx); err != nil {
		t.Fatal(err)
	}
	return w
}

func (w *world) isStopped(h string) bool { _, ok := w.stopped.Load(h); return ok }

func (w *world) close() {
	if s := w.st.Load(); s != nil {
		s.Close()
	}
	if d := w.du.Load(); d != nil {
		d.Stop()
	}
	if tl := w.tl.Load(); tl != nil {
		tl.Close()
	}
}

// service: a new status service and tool (the old ones closed: a restart), started.
func (w *world) service() {
	w.close()
	st, err := New(Config{Pool: w.p, Store: w.s, Chain: w.svc})
	if err != nil {
		w.t.Fatal(err)
	}
	st.onDeliver = func(h, path, code string, err error) {
		w.mu.Lock()
		w.got = append(w.got, delivered{handle: h, path: path, code: code, err: err})
		w.mu.Unlock()
	}
	d := due.New(w.p, nil)
	tl, err := tell.New(tell.Config{Store: w.s, Stopped: w.isStopped}, st.Service(), d.Service())
	if err != nil {
		w.t.Fatal(err)
	}
	w.st.Store(st)
	w.du.Store(d)
	w.tl.Store(tl)
	if err := tl.Start(); err != nil {
		w.t.Fatal(err)
	}
}

// deliveries: those run to h whose path starts with prefix, in order.
func (w *world) deliveries(h, prefix string) []delivered {
	w.mu.Lock()
	defer w.mu.Unlock()
	var out []delivered
	for _, d := range w.got {
		if d.handle == h && d.path != "" && strings.HasPrefix(d.path, prefix) {
			out = append(out, d)
		}
	}
	return out
}

// taken: the deliveries of ds taken (no error, no refusal).
func taken(ds []delivered) int {
	n := 0
	for _, d := range ds {
		if d.err == nil && d.code == "" {
			n++
		}
	}
	return n
}

func proofPath(txid chainhash.Hash) string { return ProofPath + txid.String() + "/" }
func stalePath(txid chainhash.Hash) string { return StalePath + txid.String() + "/" }
func spendPath(txid chainhash.Hash, vout uint32) string {
	return fmt.Sprintf("%s%s.%d/", SpendPath, txid, vout)
}

// boot: h made from images/default with the chain app and txstatus installed, chain.status granted
// to the `chain` instance's identity key (as the host grants it: its rejection statements).
func (w *world) boot(h string) {
	w.t.Helper()
	ck, err := w.ks.Identity(ChainInstance)
	if err != nil {
		w.t.Fatal(err)
	}
	given, in := txstatusImage(w.t, h, ck)
	if out, err := w.p.Image(w.ctx, h, kernelwasm.Bytes(), given, in, time.Unix(1764547200, 0)); err != nil || !out.Wrote {
		w.t.Fatalf("the image of %s: %+v %v", h, out, err)
	}
}

// txstatusImage: the txstatus fixture as instance handle — images/default with ../chain and
// ../txstatus installed (fixture.Chain() and fixture.Txstatus(), walked by files below), etc/config.json
// granting chain.status to statusKey — as the {image} call's given side (every file's git blob and
// the input object, by CID bytes) and the input object's CID.
func txstatusImage(t testing.TB, handle string, statusKey []byte) (map[string][]byte, cid.Cid) {
	t.Helper()
	given := map[string][]byte{}
	blob := func(b []byte) cid.Cid {
		c, obj := imagetest.Blob(b)
		given[string(c.Bytes())] = obj
		return c
	}
	files := func(dir string) []any {
		var paths []string
		if err := filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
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
		}); err != nil {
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
			out = append(out, map[string]any{"path": filepath.ToSlash(rel), "mode": mode, "blob": blob(b)})
		}
		return out
	}
	var img []any
	for _, f := range files(filepath.Join(fixture.Root(), "images", "default")) {
		if f.(map[string]any)["path"] != "etc/config.json" {
			img = append(img, f)
		}
	}
	conf, _ := json.Marshal(map[string]any{"grants": map[string][]string{"chain.status": {hex.EncodeToString(statusKey)}}})
	img = append(img,
		map[string]any{"path": "etc/apps.json", "mode": "100644", "blob": blob([]byte(`{"install": ["../chain", "../txstatus"]}`))},
		map[string]any{"path": "etc/config.json", "mode": "100644", "blob": blob(conf)})
	img, _ = imagetest.WithKernel(given, img) // the shipped kernel, as the stock host adds it
	apps := map[string]any{"../chain": files(fixture.Chain()), "../txstatus": files(fixture.Txstatus())}
	b := dagcbor.MustEncode(map[string]any{"image": img, "apps": apps, "identity": fixture.Identity, "handle": handle})
	in, err := cid.Prefix{Version: 1, Codec: cid.DagCBOR, MhType: mh.SHA2_256, MhLength: -1}.Sum(b)
	if err != nil {
		t.Fatal(err)
	}
	given[string(in.Bytes())] = b
	return given, in
}

// bootChainInstance: the `chain` instance made from the stock host's chain image (gohost/chainimage)
// as the host makes it (boot.Maker, its identity the host keys' for the handle), chain.status granted
// to bk (the broadcaster's key).
func (w *world) bootChainInstance(bk *ec.PrivateKey) {
	w.t.Helper()
	m := boot.New(boot.Config{Pool: w.p, Store: w.s, Keys: w.ks, Kernel: kernelwasm.Bytes()})
	if _, err := m.Make(w.ctx, ChainInstance, chainimage.Image(), map[string][]string{"chain.status": {hex.EncodeToString(bk.PubKey().Compressed())}}); err != nil {
		w.t.Fatal(err)
	}
}

// reject: the broadcaster's rejection of txid as the host sends it (host.Host.Reject): POST
// /chain/reject, dag-cbor {txid, reason}, signed by bk to the `chain` instance; entered (its view
// pass and job). The intake's statement is made by the due service's calls (its signing thread).
func (w *world) reject(bk *ec.PrivateKey, txid chainhash.Hash, reason string) {
	w.t.Helper()
	wl, err := wallet.NewCompletedProtoWallet(bk)
	if err != nil {
		w.t.Fatal(err)
	}
	ck, err := w.ks.Identity(ChainInstance)
	if err != nil {
		w.t.Fatal(err)
	}
	rec := front.Record{Method: http.MethodPost, Path: "/chain/reject", Headers: map[string]string{"content-type": "application/cbor"},
		Body: dagcbor.MustEncode(map[string]any{"txid": txid.String(), "reason": reason})}
	if rec.Signature, err = signed.Signature(w.ctx, wl, ck, rec.Payload()); err != nil {
		w.t.Fatal(err)
	}
	r := map[string]any{"kind": "request", "payload": rec.Payload(), "signature": rec.Signature}
	e, err := w.p.Enter(w.ctx, ChainInstance, map[string]any{"request": map[string]any{"record": r}}, time.Now())
	if err != nil || !e.Wrote {
		w.t.Fatalf("the rejection: %v %v", shown(e), err)
	}
}

// request: a request's arrival and its time (each its own second).
func (w *world) request(path string, body []byte) (map[string]any, time.Time) {
	n := w.clock.Add(1)
	rec := map[string]any{"kind": "request", "payload": map[string]any{"method": "POST", "path": path, "query": "", "headers": map[string]any{}, "body": body}}
	return map[string]any{"request": map[string]any{"record": rec}}, time.Unix(time.Now().Unix()+n, 0)
}

// commit: a request through h (its view pass and, with a step built, its one job: pool.Pool.Enter);
// what it came to (Wrote: its admitting step written).
func (w *world) commit(h, path string, body []byte) pool.Entered {
	w.t.Helper()
	a, at := w.request(path, body)
	e, err := w.p.Enter(w.ctx, h, a, at)
	if err != nil {
		w.t.Fatal(err)
	}
	return e
}

// shown: e for a failure message (a response's status and body).
func shown(e pool.Entered) any {
	if e.Response != nil {
		return map[string]any{"status": e.Response.Status, "body": string(e.Response.Body)}
	}
	return e
}

// record: the record c, read from v and decoded.
func record(v store.View, c cid.Cid) (map[string]any, error) {
	b, ok, err := v.Get(c.Bytes())
	if err != nil || !ok {
		return nil, err
	}
	return dagcbor.Map(b)
}

// submit: tx's BEEF through h's submit row, committed.
func (w *world) submit(h string, tx *transaction.Transaction) {
	w.t.Helper()
	if e := w.commit(h, "/txstatus/submit", chaintest.BEEF(w.t, tx)); !e.Wrote {
		w.t.Fatalf("submit on %s: %v", h, shown(e))
	}
}

// versions: every version of h's fact name, oldest first: the CID each names (read on a view of the
// store: a stopped instance's too).
func (w *world) versions(h, name string) []cid.Cid {
	w.t.Helper()
	v, err := w.s.View(h)
	if err != nil {
		w.t.Fatal(err)
	}
	defer v.Close()
	fs, err := store.Under(v, name)
	if err != nil {
		w.t.Fatal(err)
	}
	var out []cid.Cid
	for _, f := range fs {
		if f.Name == name {
			out = append(out, f.Record)
		}
	}
	return out
}

// follows: every version of h's follow fact of txid, oldest first.
func (w *world) follows(h string, txid chainhash.Hash) []cid.Cid {
	return w.versions(h, FollowName(txid))
}

// spends: every version of h's spend fact of txid.vout, oldest first.
func (w *world) spends(h string, txid chainhash.Hash, vout uint32) []cid.Cid {
	return w.versions(h, fmt.Sprintf("%s%s.%d", store.ChainSpendPrefix, txid, vout))
}

// beefAt: the BEEF object a follow fact version c names, read from h's set — the record {form:
// "beef", txid, beef: <the object: {kind, version, txs: [bitcoin-tx IDs], marks: [<bump index> |
// null], bumps}>} — or nil: c is the zero hash (no BEEF).
func (w *world) beefAt(h string, c cid.Cid) map[string]any {
	w.t.Helper()
	if chain.IsZero(c) {
		return nil
	}
	var out map[string]any
	if err := w.p.View(w.ctx, h, func(v store.View) error {
		rec, err := record(v, c)
		if err != nil || rec == nil || rec["form"] != "beef" {
			return fmt.Errorf("no BEEF record: %v %v", rec, err)
		}
		o, _ := rec["beef"].(cid.Cid)
		out, err = record(v, o)
		if err != nil || out == nil {
			return fmt.Errorf("no BEEF object %s: %v", o, err)
		}
		return nil
	}); err != nil {
		w.t.Fatalf("%s: %s: %v", h, c, err)
	}
	return out
}

// provenIn: whether the BEEF a follow fact version c names carries txid's BUMP (its transaction's
// mark names a bump).
func (w *world) provenIn(h string, c cid.Cid, txid chainhash.Hash) bool {
	w.t.Helper()
	b := w.beefAt(h, c)
	if b == nil {
		w.t.Fatalf("%s: %s is no BEEF", h, c)
	}
	txs, _ := b["txs"].([]any)
	marks, _ := b["marks"].([]any)
	for i, x := range txs {
		if id, ok := x.(cid.Cid); ok && id.Equals(chain.TxCID(txid)) {
			if i >= len(marks) {
				w.t.Fatalf("%s: the BEEF %s has no mark for %s", h, c, txid)
			}
			return marks[i] != nil
		}
	}
	w.t.Fatalf("%s: the BEEF %s does not carry %s", h, c, txid)
	return false
}

// waitFor: ok comes true.
func (w *world) waitFor(what string, ok func() bool) {
	w.t.Helper()
	end := time.Now().Add(20 * time.Second)
	for !ok() {
		if time.Now().After(end) {
			w.t.Fatalf("not %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// waitVersions: h's fact name comes to n versions.
func (w *world) waitVersions(h, name string, n int) []cid.Cid {
	w.t.Helper()
	var got []cid.Cid
	w.waitFor(fmt.Sprintf("%s: %d versions of %s", h, n, name), func() bool { got = w.versions(h, name); return len(got) >= n })
	if len(got) != n {
		w.t.Fatalf("%s: %d versions of %s, want %d", h, len(got), name, n)
	}
	return got
}

// holds: whether h's set holds the block c.
func (w *world) holds(h string, c cid.Cid) bool {
	w.t.Helper()
	var ok bool
	if err := w.p.View(w.ctx, h, func(v store.View) error {
		var err error
		_, ok, err = v.Get(c.Bytes())
		return err
	}); err != nil {
		w.t.Fatal(err)
	}
	return ok
}

// quiet: nothing waits in the service, and its progress and the due service's are the store's Low()
// (every save handled).
func (w *world) quiet() {
	w.t.Helper()
	end := time.Now().Add(20 * time.Second)
	for ; ; time.Sleep(20 * time.Millisecond) {
		st := w.st.Load()
		st.mu.Lock()
		busy := len(st.queues) > 0
		st.mu.Unlock()
		tl := w.tl.Load()
		if !busy && tl.Progress(Name) == w.s.Low() && tl.Progress(due.Name) == w.s.Low() {
			return
		}
		if time.Now().After(end) {
			w.t.Fatalf("not quiet: busy %v, progress %d (due %d), Low %d", busy, tl.Progress(Name), tl.Progress(due.Name), w.s.Low())
		}
	}
}

// mine: tx mined on the test's chain, its header taken and its proof offered.
func (w *world) mine(tx *transaction.Transaction) {
	w.t.Helper()
	if _, err := w.svc.TakeHeaders(w.ctx, w.c.Height()+1, [][]byte{w.c.Mine(tx)}); err != nil {
		w.t.Fatal(err)
	}
	if err := w.svc.OfferProof(w.ctx, *tx.TxID(), tx.MerklePath.Bytes()); err != nil {
		w.t.Fatal(err)
	}
}

// funded: a funding transaction of n outputs, mined (its header taken, no proof offered).
func (w *world) funded(n int) *transaction.Transaction {
	w.t.Helper()
	f := w.c.Fund(n)
	if _, err := w.svc.TakeHeaders(w.ctx, w.c.Height()+1, [][]byte{w.c.Mine(f)}); err != nil {
		w.t.Fatal(err)
	}
	return f
}

// steps: the steps h wrote.
func (w *world) steps(h string) int {
	w.t.Helper()
	n := 0
	if err := w.p.View(w.ctx, h, func(v store.View) error {
		fs, err := store.Under(v, store.StepFact)
		if err != nil {
			return err
		}
		for _, f := range fs {
			if f.Name == store.StepFact {
				n++
			}
		}
		return nil
	}); err != nil {
		w.t.Fatal(err)
	}
	return n
}

// message: a chain message as the service makes it (record): POST path, its body, unsigned.
func message(path string, body []byte) map[string]any {
	rec := front.Record{Method: http.MethodPost, Path: path, Headers: map[string]string{"content-type": "application/octet-stream"}, Body: body}
	return map[string]any{"kind": "request", "payload": rec.Payload()}
}

// deliver: a request record to h as the service delivers it ({request: {record, base: 0}}, one call
// and its write in a job: deliverOne). → the code ("" taken).
func (w *world) deliver(h string, rec any) string {
	w.t.Helper()
	var code string
	arrival := map[string]any{"request": map[string]any{"record": rec, "base": int64(0)}}
	if err := w.p.Job(w.ctx, h, func(wr *pool.Writer) (err error) {
		code, err = deliverOne(wr, arrival)
		return err
	}); err != nil {
		w.t.Fatal(err)
	}
	return code
}

// tellAgain: every save told to the service again from the start (its progress set back, a restart).
func (w *world) tellAgain() {
	w.t.Helper()
	w.close()
	if err := w.s.PutRecords(store.KV{Key: []byte("h" + Name + "\x00p"), Value: binary.BigEndian.AppendUint64(nil, 0)}); err != nil {
		w.t.Fatal(err)
	}
	w.service()
	w.quiet()
}

// A PROOF TO EVERY FOLLOWER, ONCE (successor of the status-answer repeat test): a follower's submit
// asks for nothing (no proof held); the transaction mined, its proof fact's save brings ONE proof
// message, POST /chain/proof/<txid>/<v> (v: the proof fact's version), taken: the follow fact restated
// as the transaction's BEEF with its BUMP. Every save told again from the start: each message again
// is the same path, the same request (no step written, the follow fact unchanged).
func TestProofToEveryFollowerOnce(t *testing.T) {
	eachStore(t, func(t *testing.T, s store.Engine) {
		w := newWorld(t, s)
		f := w.funded(1)
		w.boot("ts")
		a := w.c.Spend(f, 0, 900, nil)
		w.submit("ts", a)
		w.quiet()
		if ds := w.deliveries("ts", ""); len(ds) != 0 {
			t.Fatalf("delivered before a proof: %+v", ds)
		}
		if fs := w.follows("ts", *a.TxID()); len(fs) != 1 || w.provenIn("ts", fs[0], *a.TxID()) {
			t.Fatalf("the submit's follow fact: %v", fs)
		}
		w.mine(a)
		fs := w.waitVersions("ts", FollowName(*a.TxID()), 2)
		if !w.provenIn("ts", fs[1], *a.TxID()) {
			t.Fatal("the proof's restatement carries no BUMP")
		}
		w.quiet()
		pf, err := w.svc.Latest(chain.ProofTxName(*a.TxID()))
		if err != nil || pf == nil {
			t.Fatalf("%v %v", pf, err)
		}
		want := fmt.Sprintf("%s%d", proofPath(*a.TxID()), pf.Version)
		ds := w.deliveries("ts", "")
		if len(ds) != 1 || ds[0].path != want || ds[0].code != "" || ds[0].err != nil {
			t.Fatalf("%+v, want one taken delivery of %s", ds, want)
		}
		steps := w.steps("ts")
		// Every save told again.
		n := len(w.got)
		w.tellAgain()
		again := w.got[n:]
		if len(again) == 0 {
			t.Fatal("nothing told again")
		}
		for _, d := range again {
			if d.handle != "ts" || d.path != want || d.err != nil || d.code != "" {
				t.Fatalf("a repeat: %+v, want %s taken as the same request", d, want)
			}
		}
		if w.steps("ts") != steps || len(w.follows("ts", *a.TxID())) != 2 {
			t.Fatal("a repeat wrote")
		}
	})
}

// A REFUSED PROOF (successor of the bad-proof test): the proof message with the chain's BUMP changed
// in a hash of its path (another merkle root) is refused ERR_PROOF by the chain app's check (the
// chain holds no such proof), nothing written; the chain's own BUMP is taken.
func TestRefusedProof(t *testing.T) {
	eachStore(t, func(t *testing.T, s store.Engine) {
		w := newWorld(t, s)
		f := w.funded(1)
		w.boot("ts")
		a := w.c.Spend(f, 0, 900, nil)
		w.submit("ts", a)
		w.quiet()
		w.st.Load().Close() // the service hands it nothing more; the test does (the due service runs on)
		w.mine(a)
		bump, err := w.svc.Bump(w.ctx, *a.TxID())
		if err != nil || bump == nil {
			t.Fatalf("%v %v", bump, err)
		}
		pf, err := w.svc.Latest(chain.ProofTxName(*a.TxID()))
		if err != nil || pf == nil {
			t.Fatalf("%v %v", pf, err)
		}
		path := fmt.Sprintf("%s%d", proofPath(*a.TxID()), pf.Version)
		bad := append([]byte(nil), bump...)
		bad[len(bad)-1] ^= 1 // inside the path's last hash: another root
		steps := w.steps("ts")
		if code := w.deliver("ts", message(path, bad)); code != "ERR_PROOF" {
			t.Fatalf("a BUMP of another root: %q", code)
		}
		if fs := w.follows("ts", *a.TxID()); len(fs) != 1 || w.steps("ts") != steps {
			t.Fatalf("a refused proof wrote: %v", fs)
		}
		if code := w.deliver("ts", message(path, bump)); code != "" {
			t.Fatalf("the chain's BUMP: %q", code)
		}
		if fs := w.waitVersions("ts", FollowName(*a.TxID()), 2); !w.provenIn("ts", fs[1], *a.TxID()) {
			t.Fatalf("the chain's BUMP not taken: %v", fs)
		}
	})
}

// SEVERAL FOLLOWERS, A STALE PROOF, A RE-PROOF: three instances follow one transaction (each submits
// it); a fourth follows the transaction it spends (holding, once it is proven, the spend fact of that
// output). Mined: each follower takes the proof once, the fourth the spend message. A heavier branch
// replaces the header it was proven under: the STALE message (its body the header now best at that
// height) reaches the three followers and the holder of the spend of its input; each follower's follow
// fact goes back to its first statement (no BUMP), the holder's spend fact to the zero hash. Proven
// again on the new branch: a RE-PROOF, a new save, so a path whose /<v> differs from the first proof's;
// each follower takes it, the holder the spend message again.
func TestSeveralFollowersStaleAndReproof(t *testing.T) {
	eachStore(t, func(t *testing.T, s store.Engine) {
		w := newWorld(t, s)
		f := w.funded(1)
		w.boot("s")
		w.submit("s", f)
		hs := []string{"a", "b", "c"}
		tx := w.c.Spend(f, 0, 900, nil)
		for _, h := range hs {
			w.boot(h)
			w.submit(h, tx)
		}
		if got, err := s.Holders(FollowName(*tx.TxID())); err != nil || len(got) != 3 {
			t.Fatalf("followers %v %v", got, err)
		}
		spend := fmt.Sprintf("%s%s.0", store.ChainSpendPrefix, f.TxID())
		base := w.c.Height()
		w.mine(tx)
		for _, h := range hs {
			w.waitVersions(h, FollowName(*tx.TxID()), 2)
		}
		if sp := w.waitVersions("s", spend, 1); !sp[0].Equals(chain.TxCID(*tx.TxID())) {
			t.Fatalf("the spend fact names %s", sp[0])
		}
		w.quiet()
		if got, err := s.Holders(spend); err != nil || len(got) != 1 || got[0] != "s" {
			t.Fatalf("holders of %s: %v %v", spend, got, err)
		}
		first := map[string]string{}
		for _, h := range hs {
			ds := w.deliveries(h, proofPath(*tx.TxID()))
			if len(ds) != 1 || taken(ds) != 1 {
				t.Fatalf("%s: %+v", h, ds)
			}
			first[h] = ds[0].path
		}
		if ds := w.deliveries("s", spendPath(*f.TxID(), 0)); len(ds) != 1 || taken(ds) != 1 {
			t.Fatalf("s: %+v", ds)
		}
		// A heavier branch from base, tx mined at its second block: the header tx was proven under is
		// replaced.
		w.c.Fork(base)
		e, m := w.c.Empty(), w.c.Mine(tx)
		if _, err := w.svc.TakeHeaders(w.ctx, base+1, [][]byte{e, m}); err != nil {
			t.Fatal(err)
		}
		for _, h := range hs {
			fs := w.waitVersions(h, FollowName(*tx.TxID()), 3)
			if !fs[2].Equals(fs[0]) || w.provenIn(h, fs[2], *tx.TxID()) {
				t.Fatalf("%s: the stale restatement is not the first statement: %v", h, fs)
			}
		}
		if sp := w.waitVersions("s", spend, 2); !chain.IsZero(sp[1]) {
			t.Fatalf("the spend fact after the stale proof: %s", sp[1])
		}
		w.quiet()
		for _, h := range append(hs, "s") {
			ds := w.deliveries(h, stalePath(*tx.TxID()))
			if len(ds) != 1 || taken(ds) != 1 {
				t.Fatalf("%s's stale messages: %+v", h, ds)
			}
		}
		// Proven again on the new branch.
		if err := w.svc.OfferProof(w.ctx, *tx.TxID(), tx.MerklePath.Bytes()); err != nil {
			t.Fatal(err)
		}
		for _, h := range hs {
			fs := w.waitVersions(h, FollowName(*tx.TxID()), 4)
			if !w.provenIn(h, fs[3], *tx.TxID()) || fs[3].Equals(fs[1]) {
				t.Fatalf("%s: the re-proof's restatement: %v", h, fs)
			}
		}
		if sp := w.waitVersions("s", spend, 3); !sp[2].Equals(chain.TxCID(*tx.TxID())) {
			t.Fatalf("the spend fact after the re-proof: %s", sp[2])
		}
		w.quiet()
		for _, h := range hs {
			ds := w.deliveries(h, proofPath(*tx.TxID()))
			if len(ds) != 2 || taken(ds) != 2 || ds[0].path != first[h] || ds[1].path == first[h] {
				t.Fatalf("%s: the proof messages %+v (the re-proof's path must differ from %s)", h, ds, first[h])
			}
		}
		if ds := w.deliveries("s", spendPath(*f.TxID(), 0)); len(ds) != 2 || taken(ds) != 2 || ds[0].path == ds[1].path {
			t.Fatalf("s: %+v", ds)
		}
	})
}

// A HEAVIER BRANCH SHORTER THAN OURS: a transaction proven two blocks above the fork, a branch of one
// harder header from the fork (more work, a lower tip) — the best chain has no header at the proof's
// height. The STALE message is sent all the same, its body the new tip's header; the follower's chain
// app asks the chain about the proof it holds, the chain refuses it (not on the active chain), and the
// follow fact goes back to its first statement, the spend fact of its input to the zero hash. Before
// the reorg, a stale message while the proof is still on the active chain states nothing.
func TestShorterHeavierBranchStale(t *testing.T) {
	eachStore(t, func(t *testing.T, s store.Engine) {
		w := newWorld(t, s)
		f := w.funded(1)
		w.boot("s")
		w.submit("s", f)
		w.boot("a")
		tx := w.c.Spend(f, 0, 900, nil)
		w.submit("a", tx)
		spend := fmt.Sprintf("%s%s.0", store.ChainSpendPrefix, f.TxID())
		base := w.c.Height()
		if _, err := w.svc.TakeHeaders(w.ctx, base+1, [][]byte{w.c.Empty()}); err != nil {
			t.Fatal(err)
		}
		w.mine(tx) // at base+2
		w.waitVersions("a", FollowName(*tx.TxID()), 2)
		w.waitVersions("s", spend, 1)
		w.quiet()

		// Still on the active chain: a stale message (the tip's header) states nothing.
		tip, err := w.svc.HeaderAt(w.svc.Tip().Height)
		if err != nil || tip == nil {
			t.Fatalf("%v %v", tip, err)
		}
		steps := w.steps("a")
		if code := w.deliver("a", message(stalePath(*tx.TxID())+"0", tip)); code != "" {
			t.Fatalf("a stale message over a proof on the active chain: %q", code)
		}
		w.quiet()
		if fs := w.follows("a", *tx.TxID()); len(fs) != 2 || !w.provenIn("a", fs[1], *tx.TxID()) || w.steps("a") != steps+2 {
			t.Fatalf("a proof on the active chain: %v", fs)
		}

		w.c.Fork(base)
		if r, err := w.svc.TakeHeaders(w.ctx, base+1, [][]byte{w.c.Harder(0x1f7fffff)}); err != nil || r.Tip != base+1 {
			t.Fatalf("a shorter heavier branch: %+v %v", r, err)
		}
		if h, err := w.svc.HeaderAt(base + 2); err != nil || h != nil {
			t.Fatalf("a header at the proof's height: %v %v", h, err)
		}
		fs := w.waitVersions("a", FollowName(*tx.TxID()), 3)
		if !fs[2].Equals(fs[0]) || w.provenIn("a", fs[2], *tx.TxID()) {
			t.Fatalf("the stale restatement is not the first statement: %v", fs)
		}
		if sp := w.waitVersions("s", spend, 2); !chain.IsZero(sp[1]) {
			t.Fatalf("the spend fact after the stale proof: %s", sp[1])
		}
		w.quiet()
		for _, h := range []string{"a", "s"} {
			ds := w.deliveries(h, stalePath(*tx.TxID()))
			if len(ds) != 1 || taken(ds) != 1 {
				t.Fatalf("%s's stale messages: %+v", h, ds)
			}
		}
	})
}

// A PROVEN SPEND (successor of the output-spent test): another instance's submit spends output 0 of a
// followed transaction; both mined: the follower gets the SPEND message POST /chain/spend/<txid>.0/<v>,
// its body the spender's BEEF with its BUMP, and its spend fact names the spender's transaction; the
// follow fact is the proof's restatement, not changed by the spend.
func TestProvenSpend(t *testing.T) {
	eachStore(t, func(t *testing.T, s store.Engine) {
		w := newWorld(t, s)
		f := w.funded(1)
		w.boot("a")
		w.boot("b")
		tx := w.c.Spend(f, 0, 900, nil)
		w.submit("a", tx)
		sp := w.c.Spend(tx, 0, 800, nil)
		w.submit("b", sp)
		w.quiet()
		if ds := w.deliveries("a", ""); len(ds) != 0 {
			t.Fatalf("delivered for an unproven spend: %+v", ds)
		}
		w.mine(tx)
		w.mine(sp)
		got := w.waitVersions("a", fmt.Sprintf("%s%s.0", store.ChainSpendPrefix, tx.TxID()), 1)
		if !got[0].Equals(chain.TxCID(*sp.TxID())) {
			t.Fatalf("the spend fact names %s, want the spender", got[0])
		}
		w.quiet()
		sf, err := w.svc.Latest(chain.SpendName(*tx.TxID(), 0))
		if err != nil || sf == nil {
			t.Fatalf("%v %v", sf, err)
		}
		want := fmt.Sprintf("%s%d", spendPath(*tx.TxID(), 0), sf.Version)
		if ds := w.deliveries("a", SpendPath); len(ds) != 1 || ds[0].path != want || taken(ds) != 1 {
			t.Fatalf("%+v, want one taken %s", ds, want)
		}
		if fs := w.follows("a", *tx.TxID()); len(fs) != 2 || !w.provenIn("a", fs[1], *tx.TxID()) {
			t.Fatalf("a's follow fact: %v", fs)
		}
		if !w.holds("a", chain.TxCID(*sp.TxID())) {
			t.Fatal("a holds not the spender's transaction")
		}
	})
}

// A CRASH (pebble): the delivery of a chain save has not ended (the follower's turn held) when the
// service and the tool go; the progress stays below that save; a new start on the same store tells it
// again and the follower takes the proof once.
func TestCrashRedelivers(t *testing.T) {
	s := openPebble(t, t.TempDir())
	w := newWorld(t, s)
	f := w.funded(1)
	w.boot("ts")
	tx := w.c.Spend(f, 0, 900, nil)
	w.submit("ts", tx)
	w.quiet()
	release := holdTurn(t, w.p, "ts")
	w.mine(tx)
	mined := s.Low()
	w.waitFor("the delivery queued", func() bool {
		st := w.st.Load()
		st.mu.Lock()
		defer st.mu.Unlock()
		return len(st.queues) > 0
	})
	w.close() // the crash: the delivery never ended
	release()
	if p := w.tl.Load().Progress(Name); p > mined {
		t.Fatalf("the progress %d passed the save %d whose delivery did not end", p, mined)
	}
	if n := len(w.follows("ts", *tx.TxID())); n != 1 {
		t.Fatalf("taken before the restart: %d versions", n)
	}
	w.service()
	fs := w.waitVersions("ts", FollowName(*tx.TxID()), 2)
	w.quiet()
	if !w.provenIn("ts", fs[1], *tx.TxID()) || len(w.follows("ts", *tx.TxID())) != 2 {
		t.Fatal("not taken once")
	}
}

// holdTurn: h's writer turn held until release (a job on h that waits).
func holdTurn(t *testing.T, p *pool.Pool, h string) (release func()) {
	t.Helper()
	in, out := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- p.Job(context.Background(), h, func(*pool.Writer) error { close(in); <-out; return nil })
	}()
	select {
	case <-in:
	case err := <-done:
		t.Fatalf("hold %s: %v", h, err)
	}
	var once sync.Once
	release = func() {
		once.Do(func() {
			close(out)
			if err := <-done; err != nil {
				t.Errorf("hold %s: %v", h, err)
			}
		})
	}
	t.Cleanup(release)
	return release
}

// AN APP'S srv("chain", "tx/<txid>", …): stated as any service request (kernel/srv/chain/tx/<txid>),
// it is no follow fact: the instance is no follower (Holders), no message is delivered to it, and it
// holds no chain/tx/<txid>.
func TestAppServiceRequestIsNotFollowing(t *testing.T) {
	eachStore(t, func(t *testing.T, s store.Engine) {
		w := newWorld(t, s)
		f := w.funded(1)
		w.boot("ts")
		w.bootNext("n")
		tx := w.c.Spend(f, 0, 900, nil)
		w.submit("ts", tx)
		req := dagcbor.MustEncode(map[string]any{"service": "chain", "path": "tx/" + tx.TxID().String(), "record": map[string]any{}})
		if e := w.commit("n", "/srv", req); !e.Wrote {
			t.Fatalf("%v", shown(e))
		}
		w.mine(tx)
		w.waitVersions("ts", FollowName(*tx.TxID()), 2)
		w.quiet()
		if got, err := s.Holders(FollowName(*tx.TxID())); err != nil || len(got) != 1 || got[0] != "ts" {
			t.Fatalf("followers %v %v", got, err)
		}
		if ds := w.deliveries("n", ""); len(ds) != 0 {
			t.Fatalf("delivered to n: %+v", ds)
		}
		if len(w.follows("n", *tx.TxID())) != 0 {
			t.Fatal("n follows")
		}
	})
}

// bootNext: an instance h of the app next (kernel-zig/test/call/next.wasm), made by the {image}
// arrival (imagetest): one row, POST /srv → next.main.srvstep (srv of the body {service, path,
// record}).
func (w *world) bootNext(h string) {
	t := w.t
	t.Helper()
	b, err := os.ReadFile(filepath.Join(fixture.Root(), "kernel-zig", "test", "call", "next.wasm"))
	if err != nil {
		t.Fatal(err)
	}
	rows := []any{map[string]any{"kind": "request", "path": "/srv", "role": "anyone", "checks": []any{"next.main.pass"}, "handler": "next.main.srvstep"}}
	im := imagetest.MustBuild(t, imagetest.Spec{Rows: rows, Apps: []imagetest.App{imagetest.Next(b)}, Identity: fixture.Identity, Handle: h})
	if out, err := w.p.Image(w.ctx, h, im.Kernel, im.Given, im.Input, time.Unix(1, 0)); err != nil || !out.Wrote {
		t.Fatalf("the image of %s: %+v %v", h, shown(out), err)
	}
}

// heard: what h's txstatus `status` class recorded of txid (txstatus/status/<txid>), every version.
func (w *world) heard(h string, txid chainhash.Hash) []map[string]any {
	w.t.Helper()
	var out []map[string]any
	if err := w.p.View(w.ctx, h, func(v store.View) error {
		fs, err := store.Under(v, "txstatus/status/"+txid.String())
		if err != nil {
			return err
		}
		for _, f := range fs {
			m, err := record(v, f.Record)
			if err != nil {
				return err
			}
			out = append(out, m)
		}
		return nil
	}); err != nil {
		w.t.Fatal(err)
	}
	return out
}

// An app hears the chain on a transaction it handed to the chain itself: /txstatus/make's handler
// hands A's BEEF object to the chain app's call function chain.follow (the call states the follow
// fact; the handler subscribes); /txstatus/submit's check chain.beef hands B's (the ADMITTING step
// states it; the handler subscribes after). Each proof message is delivered once and taken (its BUMP
// checked by the chain app's check with the chain), the follow fact restated with the BUMP, and the
// app's class hears that restatement, once (a BEEF). Nothing here waits on the order the host runs
// things in: each outcome is waited for.
func TestSubmitFromAppIsFollowed(t *testing.T) {
	eachStore(t, func(t *testing.T, s store.Engine) {
		w := newWorld(t, s)
		f := w.funded(2)
		w.boot("ts")
		a, b := w.c.Spend(f, 0, 900, nil), w.c.Spend(f, 1, 900, nil)
		for _, x := range []struct {
			path string
			tx   *transaction.Transaction
		}{{"/txstatus/make", a}, {"/txstatus/submit", b}} {
			if e := w.commit("ts", x.path, chaintest.BEEF(t, x.tx)); !e.Wrote {
				t.Fatalf("%s: %v", x.path, shown(e))
			}
			w.waitVersions("ts", FollowName(*x.tx.TxID()), 1)
		}
		w.quiet()
		before := map[*transaction.Transaction]int{a: len(w.heard("ts", *a.TxID())), b: len(w.heard("ts", *b.TxID()))}
		for _, tx := range []*transaction.Transaction{a, b} {
			w.mine(tx)
			w.waitFor(tx.TxID().String()+" heard", func() bool { return len(w.heard("ts", *tx.TxID())) > before[tx] })
		}
		w.quiet()
		for _, tx := range []*transaction.Transaction{a, b} {
			ds := w.deliveries("ts", proofPath(*tx.TxID()))
			if len(ds) != 1 || taken(ds) != 1 {
				t.Fatalf("%s: %+v, want one proof message taken", tx.TxID(), ds)
			}
			fs := w.follows("ts", *tx.TxID())
			if len(fs) != 2 || !w.provenIn("ts", fs[1], *tx.TxID()) {
				t.Fatalf("%s: the follow fact %v", tx.TxID(), fs)
			}
			hs := w.heard("ts", *tx.TxID())
			if len(hs) != before[tx]+1 || hs[len(hs)-1]["status"] != "beef" {
				t.Fatalf("%s: heard %v (before the proof %d)", tx.TxID(), hs, before[tx])
			}
			if got, _ := hs[len(hs)-1]["fact"].(cid.Cid); !got.Equals(fs[1]) {
				t.Fatalf("%s: heard %v, want the restatement %s", tx.TxID(), hs[len(hs)-1], fs[1])
			}
		}
	})
}

// hookStore: the store with one hook: before the next Commit of a writer of set `on` (once), fn runs —
// how a test fixes the interleaving of two writers that share no queue (two instances).
type hookStore struct {
	store.Engine
	mu sync.Mutex
	on string
	fn func()
}

func (h *hookStore) before(set string, fn func()) { h.mu.Lock(); h.on, h.fn = set, fn; h.mu.Unlock() }

func (h *hookStore) Writer(set string) (store.Writer, error) {
	w, err := h.Engine.Writer(set)
	if err != nil {
		return nil, err
	}
	return &hookWriter{Writer: w, h: h, set: set}, nil
}

type hookWriter struct {
	store.Writer
	h   *hookStore
	set string
}

func (w *hookWriter) Commit() error {
	w.h.mu.Lock()
	var fn func()
	if w.h.fn != nil && w.h.on == w.set {
		fn, w.h.fn = w.h.fn, nil
	}
	w.h.mu.Unlock()
	if fn != nil {
		fn()
	}
	return w.Writer.Commit()
}

// RACES FROM TWO WRITERS THAT SHARE NO QUEUE (two instances, each its own queue and writer). THE
// INTERLEAVING, fixed by the test: a's call has run and its write is held at its commit while b's
// call runs and writes whole; then a's write lands.
//   - a and b admit (chain.beef) BEEFs that share their parent: both land, each set holds the parent
//     and its own transaction (one block copy in the database: a block is stored by CID);
//   - a and b take the same proof message of a transaction both follow: both land, each follow fact
//     the same BEEF with its BUMP (one CID), held in each set.
func TestSharedBlocksTwoWriters(t *testing.T) {
	eachStore(t, func(t *testing.T, s store.Engine) {
		hs := &hookStore{Engine: s}
		w := newWorld(t, hs)
		f := w.funded(3)
		w.boot("a")
		w.boot("b")
		ta, tb := w.c.Spend(f, 0, 900, nil), w.c.Spend(f, 1, 900, nil)
		hs.before("a", func() { w.submit("b", tb) })
		w.submit("a", ta)
		for h, tx := range map[string]*transaction.Transaction{"a": ta, "b": tb} {
			if !w.holds(h, chain.TxCID(*f.TxID())) || !w.holds(h, chain.TxCID(*tx.TxID())) {
				t.Fatalf("%s holds not the parent and its own transaction", h)
			}
		}
		// The same proof message, both followers.
		tc := w.c.Spend(f, 2, 900, nil)
		w.submit("a", tc)
		w.submit("b", tc)
		w.quiet()
		w.st.Load().Close() // the service hands nothing more: the test delivers (the due service runs on)
		w.mine(tc)
		bump, err := w.svc.Bump(w.ctx, *tc.TxID())
		if err != nil || bump == nil {
			t.Fatalf("%v %v", bump, err)
		}
		pf, err := w.svc.Latest(chain.ProofTxName(*tc.TxID()))
		if err != nil || pf == nil {
			t.Fatalf("%v %v", pf, err)
		}
		msg := message(fmt.Sprintf("%s%d", proofPath(*tc.TxID()), pf.Version), bump)
		codeB := "not delivered"
		hs.before("a", func() { codeB = w.deliver("b", msg) })
		if code := w.deliver("a", msg); code != "" || codeB != "" {
			t.Fatalf("a %q, b %q (b's delivery runs inside a's commit)", code, codeB)
		}
		fa, fb := w.waitVersions("a", FollowName(*tc.TxID()), 2), w.waitVersions("b", FollowName(*tc.TxID()), 2)
		if !fa[1].Equals(fb[1]) {
			t.Fatalf("a %v, b %v: want the same restatement", fa, fb)
		}
		for _, h := range []string{"a", "b"} {
			if !w.holds(h, fa[1]) || !w.provenIn(h, fa[1], *tc.TxID()) || !w.holds(h, chain.TxCID(*tc.TxID())) {
				t.Fatalf("%s holds not the BEEF with its BUMP and the transaction", h)
			}
		}
	})
}

// A REJECTION: the broadcaster's rejection of a transaction two instances follow, handed to the
// `chain` instance (its intake POST /chain/reject, signed by the broadcaster's key) is made there into
// one signed statement, chain/rejected/<txid>; the service delivers it AS IS to each follower once:
// taken (role chain.status: the `chain` instance's key), each follow fact restated as the zero hash.
// The same statement again is refused (409 ERR_REPLAYED), nothing written; every save told again
// writes nothing. An instance that begins following the transaction after it is rejected is handed
// the statement by the catch-up.
func TestRejection(t *testing.T) {
	eachStore(t, func(t *testing.T, s store.Engine) {
		w := newWorld(t, s)
		bk, err := ec.NewPrivateKey()
		if err != nil {
			t.Fatal(err)
		}
		w.bootChainInstance(bk)
		f := w.funded(1)
		tx := w.c.Spend(f, 0, 900, nil)
		for _, h := range []string{"a", "b"} {
			w.boot(h)
			w.submit(h, tx)
		}
		w.quiet()
		w.reject(bk, *tx.TxID(), "REJECTED")
		for _, h := range []string{"a", "b"} {
			if fs := w.waitVersions(h, FollowName(*tx.TxID()), 2); !chain.IsZero(fs[1]) {
				t.Fatalf("%s: the rejection's restatement %s", h, fs[1])
			}
		}
		w.quiet()
		path := RejectedPrefix + tx.TxID().String()
		var rec cid.Cid
		if err := w.p.View(w.ctx, ChainInstance, func(v store.View) error {
			fa, ok, err := store.Latest(v, path)
			if err != nil || !ok {
				return fmt.Errorf("no statement: %v", err)
			}
			rec = fa.Record
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		for _, h := range []string{"a", "b"} {
			if ds := w.deliveries(h, ""); len(ds) != 1 || ds[0].path != path || taken(ds) != 1 {
				t.Fatalf("%s: %+v, want the statement once", h, ds)
			}
		}
		// The same statement again: refused, nothing written.
		var raw []byte
		if err := w.p.View(w.ctx, ChainInstance, func(v store.View) error {
			b, ok, err := v.Get(rec.Bytes())
			if err != nil || !ok {
				return fmt.Errorf("no record: %v", err)
			}
			raw = b
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		steps := w.steps("a")
		if code := w.deliver("a", dagcbor.Raw(raw)); code != "ERR_REPLAYED" {
			t.Fatalf("the statement again: %q", code)
		}
		if w.steps("a") != steps || len(w.follows("a", *tx.TxID())) != 2 {
			t.Fatal("the replay wrote")
		}
		n := len(w.got)
		w.tellAgain()
		for _, d := range w.got[n:] {
			if d.err != nil || (d.code != "" && d.code != "ERR_REPLAYED") {
				t.Fatalf("a repeat: %+v", d)
			}
		}
		if w.steps("a") != steps || len(w.follows("b", *tx.TxID())) != 2 {
			t.Fatal("a repeat wrote")
		}
		// A follower from now on: the catch-up hands it the statement.
		w.boot("c")
		w.submit("c", tx)
		if fs := w.waitVersions("c", FollowName(*tx.TxID()), 2); !chain.IsZero(fs[1]) {
			t.Fatalf("c: %v", fs)
		}
		w.quiet()
		if ds := w.deliveries("c", ""); len(ds) != 1 || ds[0].path != path || taken(ds) != 1 {
			t.Fatalf("c: %+v", ds)
		}
	})
}

// A STOPPED INSTANCE IS SKIPPED: a proof save while the follower does not run is kept for its start
// (tell.Work.Skip), the service's progress passing it; nothing written there. Started again, the
// proof message is delivered to it and taken, once.
func TestStoppedInstanceSkipped(t *testing.T) {
	eachStore(t, func(t *testing.T, s store.Engine) {
		w := newWorld(t, s)
		f := w.funded(1)
		w.boot("ts")
		tx := w.c.Spend(f, 0, 900, nil)
		w.submit("ts", tx)
		w.quiet()
		w.stopped.Store("ts", true)
		w.tl.Load().Stopped("ts")
		w.mine(tx)
		w.quiet()
		if n := len(w.follows("ts", *tx.TxID())); n != 1 {
			t.Fatalf("written while stopped: %d versions", n)
		}
		if ds := w.deliveries("ts", ""); taken(ds) != 0 {
			t.Fatalf("taken while stopped: %+v", ds)
		}
		w.stopped.Delete("ts")
		w.tl.Load().Started("ts")
		fs := w.waitVersions("ts", FollowName(*tx.TxID()), 2)
		w.quiet()
		if !w.provenIn("ts", fs[1], *tx.TxID()) {
			t.Fatal("the proof's restatement carries no BUMP")
		}
		if ds := w.deliveries("ts", proofPath(*tx.TxID())); taken(ds) != 1 {
			t.Fatalf("%+v, want the proof taken once", ds)
		}
	})
}

// THE CATCH-UP ON A FIRST FOLLOW: a transaction proven, an output of it spent by a proven spender,
// before any instance follows it. An instance's first statement of the follow fact (its submit) brings
// it, from the chain as it is, the proof message and the spend message: both taken; its follow fact
// restated with the BUMP, its spend fact naming the spender. A later statement of the follow fact
// (the proof's restatement) asks for nothing more.
func TestCatchUpOnFirstFollow(t *testing.T) {
	eachStore(t, func(t *testing.T, s store.Engine) {
		w := newWorld(t, s)
		f := w.funded(1)
		tx := w.c.Spend(f, 0, 900, nil)
		sp := w.c.Spend(tx, 0, 800, nil)
		w.boot("b")
		w.submit("b", tx)
		w.submit("b", sp)
		w.mine(tx)
		w.mine(sp)
		w.quiet()
		w.boot("ts")
		w.submit("ts", tx)
		got := w.waitVersions("ts", fmt.Sprintf("%s%s.0", store.ChainSpendPrefix, tx.TxID()), 1)
		if !got[0].Equals(chain.TxCID(*sp.TxID())) {
			t.Fatalf("the spend fact names %s", got[0])
		}
		w.quiet()
		pf, err := w.svc.Latest(chain.ProofTxName(*tx.TxID()))
		if err != nil || pf == nil {
			t.Fatalf("%v %v", pf, err)
		}
		if ds := w.deliveries("ts", proofPath(*tx.TxID())); len(ds) != 1 || ds[0].path != fmt.Sprintf("%s%d", proofPath(*tx.TxID()), pf.Version) || taken(ds) != 1 {
			t.Fatalf("the proof: %+v", ds)
		}
		if ds := w.deliveries("ts", spendPath(*tx.TxID(), 0)); len(ds) != 1 || taken(ds) != 1 {
			t.Fatalf("the spend: %+v", ds)
		}
		fs := w.follows("ts", *tx.TxID())
		if !w.provenIn("ts", fs[len(fs)-1], *tx.TxID()) {
			t.Fatalf("the follow fact after the catch-up: %v", fs)
		}
		if ds := w.deliveries("ts", ""); len(ds) != 2 {
			t.Fatalf("%+v, want the proof and the spend only", ds)
		}
	})
}

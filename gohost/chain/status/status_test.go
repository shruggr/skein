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
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/block"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/ipfs/go-cid"
	mh "github.com/multiformats/go-multihash"

	"github.com/shruggr/skein/gohost/chain"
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
// due service by a tell.Tool (replaceable: a restart); instances of txstatus over the chain app, their
// chain.status granted to bk, the broadcaster's key.
type world struct {
	t       *testing.T
	ctx     context.Context
	s       store.Engine
	svc     *chain.Service
	c       *chaintest.Chain
	p       *pool.Pool
	ks      *keys.Keys
	bk      *ec.PrivateKey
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
	if w.bk, err = ec.NewPrivateKey(); err != nil {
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
	if err := st.Start(tl); err != nil {
		w.t.Fatal(err)
	}
	if err := tl.Start(); err != nil {
		w.t.Fatal(err)
	}
}

// deliveries: those run to h whose path starts with prefix, in order; a path taken again counted once.
// A transaction proven by a save is told from each save that finds it proven when worked (its proof
// given, the header its root is, each read after both landed), so one message may run twice under one
// path: the same request, one thread at the instance.
func (w *world) deliveries(h, prefix string) []delivered {
	w.mu.Lock()
	defer w.mu.Unlock()
	var out []delivered
	took := map[string]bool{}
	for _, d := range w.got {
		if d.handle == h && d.path != "" && strings.HasPrefix(d.path, prefix) {
			ok := d.err == nil && d.code == ""
			if ok && took[d.path] {
				continue
			}
			took[d.path] = took[d.path] || ok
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
func headerPath(n uint32) string           { return HeaderPath + strconv.FormatUint(uint64(n), 10) + "/" }
func spendPath(txid chainhash.Hash, vout uint32) string {
	return fmt.Sprintf("%s%s.%d/", SpendPath, txid, vout)
}

// boot: h made from images/default with the chain app and txstatus installed, chain.status granted
// to the broadcaster's key (as the host grants it at every make).
func (w *world) boot(h string) {
	w.t.Helper()
	given, in := txstatusImage(w.t, h, w.bk.PubKey().Compressed())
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

// reject: the broadcaster's rejection of txid as the host makes it (host.Host.Reject): POST
// /chain/rejected/<txid>, dag-cbor {txid, reason}, signed by bk to anyone, given to the service. The
// signed record's bytes.
func (w *world) reject(bk *ec.PrivateKey, txid chainhash.Hash, reason string) []byte {
	w.t.Helper()
	b := w.signedRejection(bk, txid, reason)
	if err := w.st.Load().Reject(txid, b); err != nil {
		w.t.Fatal(err)
	}
	return b
}

func (w *world) signedRejection(bk *ec.PrivateKey, txid chainhash.Hash, reason string) []byte {
	w.t.Helper()
	wl, err := wallet.NewCompletedProtoWallet(bk)
	if err != nil {
		w.t.Fatal(err)
	}
	rec := front.Record{Method: http.MethodPost, Path: RejectPath + txid.String(), Headers: map[string]string{"content-type": "application/cbor"},
		Body: dagcbor.MustEncode(map[string]any{"txid": txid.String(), "reason": reason})}
	if rec.Signature, err = signed.Signature(w.ctx, wl, nil, rec.Payload()); err != nil {
		w.t.Fatal(err)
	}
	return dagcbor.MustEncode(map[string]any{"kind": "request", "payload": rec.Payload(), "signature": rec.Signature})
}

// owed: the instances txid's kept rejection is owed to; nil, false: none kept.
func (w *world) owed(txid chainhash.Hash) ([]string, bool) {
	w.t.Helper()
	r, err := readRejection(w.tl.Load().List(Name), txid)
	if err != nil {
		w.t.Fatal(err)
	}
	if r == nil {
		return nil, false
	}
	return r.owed, true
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

// follows: every version of h's chain/tx/<txid> (the transaction's block, or zeros), oldest first.
func (w *world) follows(h string, txid chainhash.Hash) []cid.Cid {
	return w.versions(h, FollowName(txid))
}

// proofName: an instance's proof fact of txid, chain/proof/<txid hex>.
func proofName(txid chainhash.Hash) string { return "chain/proof/" + txid.String() }

// proofs: every version of h's chain/proof/<txid> (a BUMP record, or zeros), oldest first.
func (w *world) proofs(h string, txid chainhash.Hash) []cid.Cid {
	return w.versions(h, proofName(txid))
}

// spendName: an instance's spend fact of txid.vout.
func spendName(txid chainhash.Hash, vout uint32) string {
	return fmt.Sprintf("chain/spend/%s.%d", txid, vout)
}

// spends: every version of h's spend fact of txid.vout, oldest first.
func (w *world) spends(h string, txid chainhash.Hash, vout uint32) []cid.Cid {
	return w.versions(h, spendName(txid, vout))
}

// heightName: an instance's by-height fact, chain/height/<n, 10 digits>.
func heightName(n uint32) string { return fmt.Sprintf("%s%010d", store.ChainHeightPrefix, n) }

// heights: every version of h's chain/height/<n> (the merkle roots it took at n), oldest first.
func (w *world) heights(h string, n uint32) []cid.Cid {
	return w.versions(h, heightName(n))
}

// rootID: the bitcoin-tx ID of a header's merkle root (as the header type hands it).
func rootID(t testing.TB, raw []byte) cid.Cid {
	t.Helper()
	hd, err := block.NewHeaderFromBytes(raw)
	if err != nil {
		t.Fatal(err)
	}
	return chain.TxCID(hd.MerkleRoot)
}

// child: a regtest header over a block with no transaction of ours, linking to the header prev at
// height-1 (a branch the test's chain no longer tracks).
func child(t testing.TB, prev []byte, height uint32) []byte {
	t.Helper()
	p, err := block.NewHeaderFromBytes(prev)
	if err != nil {
		t.Fatal(err)
	}
	var r chainhash.Hash
	r[0], r[1] = byte(height), 0xc1
	h := block.Header{Version: 1, PrevHash: p.Hash(), MerkleRoot: r, Timestamp: 1296688602 + 600*height + 1, Bits: 0x207fffff}
	for {
		hash := h.Hash()
		if hash[31] < 0x7f { // under the regtest target (0x7fffff…)
			return h.Bytes()
		}
		h.Nonce++
	}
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
// records the transaction (chain/tx/<txid> = its block) and asks for nothing of it (no proof held);
// the transaction mined, its proof fact's save brings ONE proof message, POST /chain/proof/<txid>/<v>
// (v: the proof fact's version), taken: chain/proof/<txid> = the BUMP record, chain/tx untouched.
// Every save told again from the start: each message again is the same path, the same request (no
// step written).
func TestProofToEveryFollowerOnce(t *testing.T) {
	eachStore(t, func(t *testing.T, s store.Engine) {
		w := newWorld(t, s)
		f := w.funded(1)
		w.boot("ts")
		a := w.c.Spend(f, 0, 900, nil)
		w.submit("ts", a)
		w.quiet()
		if ds := w.deliveries("ts", proofPath(*a.TxID())); len(ds) != 0 {
			t.Fatalf("delivered before a proof: %+v", ds)
		}
		if fs := w.follows("ts", *a.TxID()); len(fs) != 1 || !fs[0].Equals(chain.TxCID(*a.TxID())) || len(w.proofs("ts", *a.TxID())) != 0 {
			t.Fatalf("the submit's chain/tx: %v", fs)
		}
		w.mine(a)
		ps := w.waitVersions("ts", proofName(*a.TxID()), 1)
		if chain.IsZero(ps[0]) || !w.holds("ts", ps[0]) {
			t.Fatalf("the proof: %v", ps)
		}
		w.quiet()
		if fs := w.follows("ts", *a.TxID()); len(fs) != 1 {
			t.Fatalf("chain/tx restated by the proof: %v", fs)
		}
		pf, err := w.svc.Latest(chain.ProofTxName(*a.TxID()))
		if err != nil || pf == nil {
			t.Fatalf("%v %v", pf, err)
		}
		want := fmt.Sprintf("%s%d", proofPath(*a.TxID()), pf.Version)
		ds := w.deliveries("ts", proofPath(*a.TxID()))
		if len(ds) != 1 || ds[0].path != want || ds[0].code != "" || ds[0].err != nil {
			t.Fatalf("%+v, want one taken delivery of %s", ds, want)
		}
		facts := w.chainFacts("ts")
		// Every save told again: each message again is the same request; a header message the
		// instance never had (its height fact stated after the header's save) is new and states
		// nothing.
		n := len(w.got)
		w.tellAgain()
		again := w.got[n:]
		if len(again) == 0 {
			t.Fatal("nothing told again")
		}
		for _, d := range again {
			if d.handle != "ts" || d.err != nil || d.code != "" {
				t.Fatalf("a repeat: %+v, want each taken as the same request", d)
			}
		}
		if got := w.chainFacts("ts"); got != facts {
			t.Fatalf("a repeat stated: %d chain facts, were %d (%+v)", got, facts, again)
		}
	})
}

// A PROOF GIVEN BEFORE ITS HEADER: stored at once, it counts for nothing yet: no message. The header's
// save makes it proven: the follower gets the PROOF message it never had (its path the header fact's
// version), taken; the follower of the parent the SPEND message of the output it spends.
func TestProofBeforeItsHeader(t *testing.T) {
	eachStore(t, func(t *testing.T, s store.Engine) {
		w := newWorld(t, s)
		f := w.funded(1)
		w.boot("s")
		w.submit("s", f)
		w.boot("ts")
		tx := w.c.Spend(f, 0, 900, nil)
		w.submit("ts", tx)
		raw := w.c.Mine(tx) // its header not taken yet
		n := w.c.Height()
		if err := w.svc.OfferProof(w.ctx, *tx.TxID(), tx.MerklePath.Bytes()); err != nil {
			t.Fatal(err)
		}
		w.quiet()
		if ds := w.deliveries("ts", proofPath(*tx.TxID())); len(ds) != 0 {
			t.Fatalf("a proof message before its header: %+v", ds)
		}
		if ds := w.deliveries("s", spendPath(*f.TxID(), 0)); len(ds) != 0 {
			t.Fatalf("a spend message before its spender's header: %+v", ds)
		}
		if ps := w.proofs("ts", *tx.TxID()); len(ps) != 0 {
			t.Fatalf("a proof stated before its header: %v", ps)
		}
		if _, err := w.svc.TakeHeaders(w.ctx, n, [][]byte{raw}); err != nil {
			t.Fatal(err)
		}
		if ps := w.waitVersions("ts", proofName(*tx.TxID()), 1); chain.IsZero(ps[0]) || !w.holds("ts", ps[0]) {
			t.Fatalf("the proof: %v", ps)
		}
		if sp := w.waitVersions("s", spendName(*f.TxID(), 0), 1); !sp[0].Equals(chain.TxCID(*tx.TxID())) {
			t.Fatalf("the spend fact names %s", sp[0])
		}
		w.quiet()
		hv, err := w.svc.Latest(chain.HeightName(n))
		if err != nil || hv == nil {
			t.Fatalf("%v %v", hv, err)
		}
		want := fmt.Sprintf("%s%d", proofPath(*tx.TxID()), hv.Version)
		if ds := w.deliveries("ts", proofPath(*tx.TxID())); len(ds) != 1 || ds[0].path != want || taken(ds) != 1 {
			t.Fatalf("%+v, want one taken delivery of %s", ds, want)
		}
		if ds := w.deliveries("s", spendPath(*f.TxID(), 0)); len(ds) != 1 || taken(ds) != 1 {
			t.Fatalf("s: %+v", ds)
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
		if ps := w.proofs("ts", *a.TxID()); len(ps) != 0 || w.steps("ts") != steps {
			t.Fatalf("a refused proof wrote: %v", ps)
		}
		if code := w.deliver("ts", message(path, bump)); code != "" {
			t.Fatalf("the chain's BUMP: %q", code)
		}
		if ps := w.waitVersions("ts", proofName(*a.TxID()), 1); chain.IsZero(ps[0]) {
			t.Fatalf("the chain's BUMP not taken: %v", ps)
		}
	})
}

// SEVERAL FOLLOWERS, A HEADER REPLACING THE ROOT, A RE-PROOF: three instances submit one transaction;
// a fourth submits the transaction it spends. Every BEEF carries that parent, so all four hold it.
// Mined: each of the three takes the proof once; all four take the spend message of the parent's
// output (chain/spend, chain/root and chain/height stated). A heavier branch replaces the header the
// proof was under: the HEADER message POST /chain/header/<n>/<v> (its body the header now best at n)
// reaches every instance holding chain/height/<n>, the four; each states the new root at n, each of
// the three zeroes its proof — the transaction itself stays (chain/tx untouched) — and all four zero
// the spend naming it. Proven again on the new branch: a RE-PROOF, a new save, so a path whose /<v>
// differs from the first proof's; each of the three takes it, all four the spend message again.
func TestSeveralFollowersHeaderAndReproof(t *testing.T) {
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
		all := append([]string{"s"}, hs...)
		base := w.c.Height()
		n := base + 1
		w.mine(tx)
		for _, h := range hs {
			w.waitVersions(h, proofName(*tx.TxID()), 1)
		}
		for _, h := range all {
			if sp := w.waitVersions(h, spendName(*f.TxID(), 0), 1); !sp[0].Equals(chain.TxCID(*tx.TxID())) {
				t.Fatalf("%s: the spend fact names %s", h, sp[0])
			}
		}
		w.quiet()
		if got, err := s.Holders(heightName(n)); err != nil || len(got) != 4 {
			t.Fatalf("holders of %s: %v %v", heightName(n), got, err)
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
			ps := w.waitVersions(h, proofName(*tx.TxID()), 2)
			if chain.IsZero(ps[0]) || !chain.IsZero(ps[1]) {
				t.Fatalf("%s: the proof after the header: %v", h, ps)
			}
			if fs := w.follows(h, *tx.TxID()); len(fs) != 1 || chain.IsZero(fs[0]) {
				t.Fatalf("%s: the transaction after the header: %v", h, fs)
			}
		}
		for _, h := range all {
			if sp := w.waitVersions(h, spendName(*f.TxID(), 0), 2); !chain.IsZero(sp[1]) {
				t.Fatalf("%s: the spend fact after the header: %s", h, sp[1])
			}
			if hv := w.waitVersions(h, heightName(n), 2); !hv[1].Equals(rootID(t, e)) {
				t.Fatalf("%s: chain/height after the header: %v", h, hv)
			}
		}
		w.quiet()
		for _, h := range all {
			ds := w.deliveries(h, headerPath(n))
			if len(ds) != 1 || taken(ds) != 1 {
				t.Fatalf("%s's header messages: %+v", h, ds)
			}
		}
		// Proven again on the new branch.
		if err := w.svc.OfferProof(w.ctx, *tx.TxID(), tx.MerklePath.Bytes()); err != nil {
			t.Fatal(err)
		}
		for _, h := range hs {
			ps := w.waitVersions(h, proofName(*tx.TxID()), 3)
			if chain.IsZero(ps[2]) || ps[2].Equals(ps[0]) {
				t.Fatalf("%s: the re-proof: %v", h, ps)
			}
			if hv := w.waitVersions(h, heightName(base+2), 1); !hv[0].Equals(rootID(t, m)) {
				t.Fatalf("%s: chain/height at the re-proof: %v", h, hv)
			}
		}
		for _, h := range all {
			if sp := w.waitVersions(h, spendName(*f.TxID(), 0), 3); !sp[2].Equals(chain.TxCID(*tx.TxID())) {
				t.Fatalf("%s: the spend fact after the re-proof: %s", h, sp[2])
			}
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

// A HEADER REPLACING A ROOT, THE ROOT COMING BACK, A MISSED FLIP, A SUPERSEDED HEADER: tx proven
// under A at n. A heavier branch B at n: the header message (B) zeroes the proof and the spend naming
// tx; chain/height/<n> = [A, B]; the transaction stays. A's branch heavier again: the header message
// (A) states chain/height/<n> = A again and the BUMP under A again (its first version's ID); the
// spend comes back by the chain's own spend message. Then B → A again while the service does not
// run (a missed flip): both header messages carry A, which is latest already: nothing stated. B's
// header delivered now (no longer best at n): refused by the chain, nothing written.
func TestHeaderRootBackAndMissedFlip(t *testing.T) {
	eachStore(t, func(t *testing.T, s store.Engine) {
		w := newWorld(t, s)
		f := w.funded(1)
		w.boot("ts")
		tx := w.c.Spend(f, 0, 900, nil)
		w.submit("ts", tx)
		base := w.c.Height()
		n := base + 1
		hA := w.c.Mine(tx)
		bumpA := tx.MerklePath.Bytes()
		if _, err := w.svc.TakeHeaders(w.ctx, n, [][]byte{hA}); err != nil {
			t.Fatal(err)
		}
		if err := w.svc.OfferProof(w.ctx, *tx.TxID(), bumpA); err != nil {
			t.Fatal(err)
		}
		P := w.waitVersions("ts", proofName(*tx.TxID()), 1)[0]
		w.waitVersions("ts", spendName(*f.TxID(), 0), 1)
		w.quiet()
		A := rootID(t, hA)
		if hv := w.heights("ts", n); len(hv) != 1 || !hv[0].Equals(A) {
			t.Fatalf("chain/height at the proof: %v", hv)
		}

		// B, heavier, at n.
		w.c.Fork(base)
		hB, hB2 := w.c.Empty(), w.c.Empty()
		if _, err := w.svc.TakeHeaders(w.ctx, n, [][]byte{hB, hB2}); err != nil {
			t.Fatal(err)
		}
		if ps := w.waitVersions("ts", proofName(*tx.TxID()), 2); !chain.IsZero(ps[1]) {
			t.Fatalf("the proof under B: %v", ps)
		}
		if sp := w.waitVersions("ts", spendName(*f.TxID(), 0), 2); !chain.IsZero(sp[1]) {
			t.Fatalf("the spend under B: %v", sp)
		}
		w.quiet()
		if hv := w.heights("ts", n); len(hv) != 2 || !hv[1].Equals(rootID(t, hB)) {
			t.Fatalf("chain/height under B: %v", hv)
		}
		if fs := w.follows("ts", *tx.TxID()); len(fs) != 1 || chain.IsZero(fs[0]) {
			t.Fatalf("the transaction under B: %v", fs)
		}

		// A's branch heavier again.
		a2 := child(t, hA, n+1)
		a3 := child(t, a2, n+2)
		if _, err := w.svc.TakeHeaders(w.ctx, n, [][]byte{hA, a2, a3}); err != nil {
			t.Fatal(err)
		}
		if ps := w.waitVersions("ts", proofName(*tx.TxID()), 3); !ps[2].Equals(P) {
			t.Fatalf("the proof with A back: %v, want its first version %s", ps, P)
		}
		if sp := w.waitVersions("ts", spendName(*f.TxID(), 0), 3); !sp[2].Equals(chain.TxCID(*tx.TxID())) {
			t.Fatalf("the spend with A back: %v", sp)
		}
		w.quiet()
		if hv := w.heights("ts", n); len(hv) != 3 || !hv[2].Equals(A) {
			t.Fatalf("chain/height with A back: %v", hv)
		}
		if ps := w.proofs("ts", *tx.TxID()); len(ps) != 3 {
			t.Fatalf("the proof restated twice: %v", ps)
		}

		// A missed flip: B heavier, then A heavier, while the service does not run.
		steps := w.steps("ts")
		w.close()
		w.c.Fork(base)
		var bs [][]byte
		for i := 0; i < 4; i++ {
			bs = append(bs, w.c.Empty())
		}
		if _, err := w.svc.TakeHeaders(w.ctx, n, bs); err != nil {
			t.Fatal(err)
		}
		a4 := child(t, a3, n+3)
		a5 := child(t, a4, n+4)
		if _, err := w.svc.TakeHeaders(w.ctx, n, [][]byte{hA, a2, a3, a4, a5}); err != nil {
			t.Fatal(err)
		}
		if hd, err := w.svc.HeaderAt(n); err != nil || rootID(t, hd) != A {
			t.Fatalf("A not best at n: %v", err)
		}
		before := len(w.got)
		w.service()
		w.quiet()
		if ds := w.got[before:]; len(ds) == 0 {
			t.Fatal("nothing delivered after the flips")
		}
		for _, d := range w.got[before:] {
			if d.err != nil || d.code != "" {
				t.Fatalf("a delivery after the flips: %+v", d)
			}
		}
		if len(w.heights("ts", n)) != 3 || len(w.proofs("ts", *tx.TxID())) != 3 || len(w.spends("ts", *f.TxID(), 0)) != 3 {
			t.Fatalf("a missed flip stated: heights %v proofs %v", w.heights("ts", n), w.proofs("ts", *tx.TxID()))
		}

		// B's header now: superseded, refused by the chain; nothing written.
		steps = w.steps("ts")
		if code := w.deliver("ts", message(headerPath(n)+"99", hB)); code == "" {
			t.Fatal("a superseded header taken")
		}
		if w.steps("ts") != steps || len(w.heights("ts", n)) != 3 || len(w.proofs("ts", *tx.TxID())) != 3 {
			t.Fatal("a superseded header wrote")
		}
	})
}

// A HEAVIER BRANCH SHORTER THAN OURS: a transaction proven two blocks above the fork, a branch of one
// harder header from the fork (more work, a lower tip) — the best chain has no header at the proof's
// height. The HEADER message for that height is sent all the same, its body the new tip's header; the
// chain passes it at the tip's height, not n, so the instance's chain app asks the chain again about
// each proof it holds at n: the follower's proof is refused (not on the active chain) and zeroed, its
// transaction kept; the holder of the spend of its input (no proof of the spender held) asks with the
// BUMP its spend message carried: refused, the spend zeroed. Before the reorg, a header message while
// the proof is still on the active chain states nothing.
func TestShorterHeavierBranchHeader(t *testing.T) {
	eachStore(t, func(t *testing.T, s store.Engine) {
		w := newWorld(t, s)
		f := w.funded(1)
		w.boot("s")
		w.submit("s", f)
		w.boot("a")
		tx := w.c.Spend(f, 0, 900, nil)
		w.submit("a", tx)
		base := w.c.Height()
		if _, err := w.svc.TakeHeaders(w.ctx, base+1, [][]byte{w.c.Empty()}); err != nil {
			t.Fatal(err)
		}
		w.mine(tx) // at base+2
		w.waitVersions("a", proofName(*tx.TxID()), 1)
		w.waitVersions("s", spendName(*f.TxID(), 0), 1)
		w.quiet()

		// Still on the active chain: a header message (the tip's) states nothing, so it commits nothing.
		tip, err := w.svc.HeaderAt(w.svc.Tip().Height)
		if err != nil || tip == nil {
			t.Fatalf("%v %v", tip, err)
		}
		steps := w.steps("a")
		if code := w.deliver("a", message(headerPath(base+2)+"0", tip)); code != "" {
			t.Fatalf("a header message over a proof on the active chain: %q", code)
		}
		w.quiet()
		if ps := w.proofs("a", *tx.TxID()); len(ps) != 1 || chain.IsZero(ps[0]) || w.steps("a") != steps {
			t.Fatalf("a proof on the active chain: %v", ps)
		}

		w.c.Fork(base)
		if r, err := w.svc.TakeHeaders(w.ctx, base+1, [][]byte{w.c.Harder(0x1f7fffff)}); err != nil || r.Tip != base+1 {
			t.Fatalf("a shorter heavier branch: %+v %v", r, err)
		}
		if h, err := w.svc.HeaderAt(base + 2); err != nil || h != nil {
			t.Fatalf("a header at the proof's height: %v %v", h, err)
		}
		if ps := w.waitVersions("a", proofName(*tx.TxID()), 2); !chain.IsZero(ps[1]) {
			t.Fatalf("the proof after the reorg: %v", ps)
		}
		if fs := w.follows("a", *tx.TxID()); len(fs) != 1 || chain.IsZero(fs[0]) {
			t.Fatalf("the transaction after the reorg: %v", fs)
		}
		if sp := w.waitVersions("s", spendName(*f.TxID(), 0), 2); !chain.IsZero(sp[1]) {
			t.Fatalf("the spend fact after the reorg: %s", sp[1])
		}
		w.quiet()
		for _, h := range []string{"a", "s"} {
			ds := w.deliveries(h, headerPath(base+2))
			if len(ds) != 1 || taken(ds) != 1 {
				t.Fatalf("%s's header messages: %+v", h, ds)
			}
		}
	})
}

// A PROVEN SPEND (successor of the output-spent test): another instance's submit spends output 0 of a
// followed transaction; both mined: the follower gets the SPEND message POST /chain/spend/<txid>.0/<v>,
// its body the spender's BEEF with its BUMP, and its spend fact names the spender's transaction;
// chain/tx is not changed by the spend.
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
		if ds := w.deliveries("a", spendPath(*tx.TxID(), 0)); len(ds) != 0 {
			t.Fatalf("delivered for an unproven spend: %+v", ds)
		}
		w.mine(tx)
		w.mine(sp)
		got := w.waitVersions("a", spendName(*tx.TxID(), 0), 1)
		if !got[0].Equals(chain.TxCID(*sp.TxID())) {
			t.Fatalf("the spend fact names %s, want the spender", got[0])
		}
		w.quiet()
		sf, err := w.svc.Latest(chain.SpendName(*tx.TxID(), 0))
		if err != nil || sf == nil {
			t.Fatalf("%v %v", sf, err)
		}
		want := fmt.Sprintf("%s%d", spendPath(*tx.TxID(), 0), sf.Version)
		if ds := w.deliveries("a", spendPath(*tx.TxID(), 0)); len(ds) != 1 || ds[0].path != want || taken(ds) != 1 {
			t.Fatalf("%+v, want one taken %s", ds, want)
		}
		if fs := w.follows("a", *tx.TxID()); len(fs) != 1 || len(w.proofs("a", *tx.TxID())) != 1 {
			t.Fatalf("a's chain/tx %v, proofs %v", fs, w.proofs("a", *tx.TxID()))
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
	if n := len(w.proofs("ts", *tx.TxID())); n != 0 {
		t.Fatalf("taken before the restart: %d versions", n)
	}
	w.service()
	w.waitVersions("ts", proofName(*tx.TxID()), 1)
	w.quiet()
	if len(w.proofs("ts", *tx.TxID())) != 1 {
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
		w.waitVersions("ts", proofName(*tx.TxID()), 1)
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

// A PASSING SUBMIT RECORDS, CHECK AND STEP ALIKE, AND EVERY UPDATE FLOWS BACK: /txstatus/make's
// handler hands A's BEEF object to the chain app's function chain.beef from its STEP; /txstatus/
// submit's check chain.beef hands B's (the ADMITTING step). Each passing submit records
// chain/tx/<txid> = the transaction's block for every raw transaction of its BEEF, in that one step
// (A and its parent F at one tick; B alone, F held already), the blocks held. Then the chain's
// updates reach the instance as requests to the chain app's routes: each proof message is taken
// (chain/proof stated); a spend of A's output by another instance, mined: the spend message
// (chain/spend stated); a rejection of a third transaction C, also submitted from a step: the
// signed rejection (chain/tx zeros, the app's class hears "zero").
func TestStepSubmitRecordsAndHearsUpdates(t *testing.T) {
	eachStore(t, func(t *testing.T, s store.Engine) {
		w := newWorld(t, s)
		f := w.funded(3)
		w.boot("ts")
		a, b, c := w.c.Spend(f, 0, 900, nil), w.c.Spend(f, 1, 900, nil), w.c.Spend(f, 2, 900, nil)
		if e := w.commit("ts", "/txstatus/make", chaintest.BEEF(t, a)); !e.Wrote {
			t.Fatalf("make: %v", shown(e))
		}
		fa := w.waitVersions("ts", FollowName(*a.TxID()), 1)
		ff := w.waitVersions("ts", FollowName(*f.TxID()), 1)
		if !fa[0].Equals(chain.TxCID(*a.TxID())) || !ff[0].Equals(chain.TxCID(*f.TxID())) {
			t.Fatalf("the step's statements: %v %v", fa, ff)
		}
		if ta, tf := w.tickOf("ts", FollowName(*a.TxID())), w.tickOf("ts", FollowName(*f.TxID())); ta != tf {
			t.Fatalf("A at tick %d, its parent at %d: want one step", ta, tf)
		}
		if e := w.commit("ts", "/txstatus/submit", chaintest.BEEF(t, b)); !e.Wrote {
			t.Fatalf("submit: %v", shown(e))
		}
		w.waitVersions("ts", FollowName(*b.TxID()), 1)
		w.quiet()
		if ff := w.follows("ts", *f.TxID()); len(ff) != 1 {
			t.Fatalf("the parent restated: %v", ff)
		}
		for _, tx := range []*transaction.Transaction{f, a, b} {
			if !w.holds("ts", chain.TxCID(*tx.TxID())) {
				t.Fatalf("%s: not held", tx.TxID())
			}
		}
		// Proofs.
		for _, tx := range []*transaction.Transaction{a, b} {
			w.mine(tx)
			w.waitVersions("ts", proofName(*tx.TxID()), 1)
		}
		w.quiet()
		for _, tx := range []*transaction.Transaction{a, b} {
			if ds := w.deliveries("ts", proofPath(*tx.TxID())); len(ds) != 1 || taken(ds) != 1 {
				t.Fatalf("%s: %+v, want one proof message taken", tx.TxID(), ds)
			}
		}
		// A spend of A's output, by another instance.
		w.boot("o")
		sp := w.c.Spend(a, 0, 800, nil)
		w.submit("o", sp)
		w.mine(sp)
		if got := w.waitVersions("ts", spendName(*a.TxID(), 0), 1); !got[0].Equals(chain.TxCID(*sp.TxID())) {
			t.Fatalf("the spend: %v", got)
		}
		// A rejection of C, submitted from a step.
		if e := w.commit("ts", "/txstatus/make", chaintest.BEEF(t, c)); !e.Wrote {
			t.Fatalf("make: %v", shown(e))
		}
		w.waitVersions("ts", FollowName(*c.TxID()), 1)
		w.quiet()
		w.reject(w.bk, *c.TxID(), "REJECTED")
		if fs := w.waitVersions("ts", FollowName(*c.TxID()), 2); !chain.IsZero(fs[1]) {
			t.Fatalf("C after the rejection: %v", fs)
		}
		w.waitFor("C's zeros heard", func() bool {
			hs := w.heard("ts", *c.TxID())
			return len(hs) > 0 && hs[len(hs)-1]["status"] == "zero"
		})
	})
}

// chainFacts: how many versions of facts under chain/ h holds.
func (w *world) chainFacts(h string) int {
	w.t.Helper()
	v, err := w.s.View(h)
	if err != nil {
		w.t.Fatal(err)
	}
	defer v.Close()
	fs, err := store.Under(v, "chain/")
	if err != nil {
		w.t.Fatal(err)
	}
	return len(fs)
}

// tickOf: the tick of h's first version of name.
func (w *world) tickOf(h, name string) int64 {
	w.t.Helper()
	v, err := w.s.View(h)
	if err != nil {
		w.t.Fatal(err)
	}
	defer v.Close()
	fa, ok, err := store.First(v, name)
	if err != nil || !ok {
		w.t.Fatalf("%s: no %s: %v", h, name, err)
	}
	return fa.Tick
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
//   - a and b take the same proof message of a transaction both follow: both land, each proof fact
//     the same BUMP record (one CID), held in each set.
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
		fa, fb := w.waitVersions("a", proofName(*tc.TxID()), 1), w.waitVersions("b", proofName(*tc.TxID()), 1)
		if !fa[0].Equals(fb[0]) || chain.IsZero(fa[0]) {
			t.Fatalf("a %v, b %v: want the same BUMP record", fa, fb)
		}
		for _, h := range []string{"a", "b"} {
			if !w.holds(h, fa[0]) || !w.holds(h, chain.TxCID(*tc.TxID())) {
				t.Fatalf("%s holds not the BUMP record and the transaction", h)
			}
		}
	})
}

// A REJECTION: the broadcaster's rejection of a transaction two instances follow, one request signed
// once with the broadcaster's key, is handed AS IS to each follower once: taken (role chain.status:
// the broadcaster's key), each chain/tx restated as the zero hash, nothing owed any more. The same
// request again is refused (409 ERR_REPLAYED), nothing written; every save told again writes nothing;
// another rejection of it (another reason) is taken and commits nothing; one signed by a key without
// the role is refused (403) and changes nothing. An instance that begins following the transaction
// after it is rejected is handed the kept one by the catch-up. The transaction mined after all: the
// proof message shows the rejection wrong, and chain/tx is stated again (the transaction's block) with
// chain/proof.
func TestRejection(t *testing.T) {
	eachStore(t, func(t *testing.T, s store.Engine) {
		w := newWorld(t, s)
		f := w.funded(2)
		tx := w.c.Spend(f, 0, 900, nil)
		for _, h := range []string{"a", "b"} {
			w.boot(h)
			w.submit(h, tx)
		}
		w.quiet()
		raw := w.reject(w.bk, *tx.TxID(), "REJECTED")
		for _, h := range []string{"a", "b"} {
			if fs := w.waitVersions(h, FollowName(*tx.TxID()), 2); !chain.IsZero(fs[1]) {
				t.Fatalf("%s: the rejection's restatement %s", h, fs[1])
			}
		}
		w.quiet()
		path := RejectPath + tx.TxID().String()
		for _, h := range []string{"a", "b"} {
			if ds := w.deliveries(h, path); len(ds) != 1 || ds[0].path != path || taken(ds) != 1 {
				t.Fatalf("%s: %+v, want the statement once", h, ds)
			}
		}
		if o, ok := w.owed(*tx.TxID()); !ok || len(o) != 0 {
			t.Fatalf("owed after the deliveries: %v %v", o, ok)
		}
		// The same request again: refused, nothing written.
		steps := w.steps("a")
		if code := w.deliver("a", dagcbor.Raw(raw)); code != "ERR_REPLAYED" {
			t.Fatalf("the statement again: %q", code)
		}
		if w.steps("a") != steps || len(w.follows("a", *tx.TxID())) != 2 {
			t.Fatal("the replay wrote")
		}
		n := len(w.got)
		facts := map[string]int{"a": w.chainFacts("a"), "b": w.chainFacts("b")}
		w.tellAgain()
		for _, d := range w.got[n:] {
			if d.err != nil || (d.code != "" && d.code != "ERR_REPLAYED") {
				t.Fatalf("a repeat: %+v", d)
			}
		}
		for h, was := range facts {
			if got := w.chainFacts(h); got != was {
				t.Fatalf("%s: a repeat stated: %d chain facts, were %d (%+v)", h, got, was, w.got[n:])
			}
		}
		// Another rejection of it (another reason: another request): it changes
		// nothing at a and b, so it is taken and commits nothing.
		steps = w.steps("a")
		stepsB := w.steps("b")
		n = len(w.got)
		w.reject(w.bk, *tx.TxID(), "INVALID")
		w.quiet()
		var again int
		for _, d := range w.got[n:] {
			if d.path != path || d.err != nil || d.code != "" {
				t.Fatalf("the second statement: %+v, want it taken", d)
			}
			again++
		}
		if again != 2 {
			t.Fatalf("the second statement: %+v, want it taken at a and b", w.got[n:])
		}
		if w.steps("a") != steps || w.steps("b") != stepsB || len(w.follows("a", *tx.TxID())) != 2 {
			t.Fatal("a rejection that changes nothing wrote")
		}
		// Signed by a key without the role: refused at each, the delivery ended.
		other, err := ec.NewPrivateKey()
		if err != nil {
			t.Fatal(err)
		}
		tz := w.c.Spend(f, 1, 900, nil)
		w.submit("a", tz)
		w.quiet()
		n = len(w.got)
		w.reject(other, *tz.TxID(), "REJECTED")
		w.quiet()
		if ds := w.got[n:]; len(ds) != 1 || ds[0].handle != "a" || ds[0].err != nil || ds[0].code == "" {
			t.Fatalf("a rejection by a key without the role: %+v", ds)
		}
		if o, ok := w.owed(*tz.TxID()); !ok || len(o) != 0 || len(w.follows("a", *tz.TxID())) != 1 {
			t.Fatalf("after it: owed %v %v, %v", o, ok, w.follows("a", *tz.TxID()))
		}
		// A follower from now on: the catch-up hands it the kept one.
		w.boot("c")
		w.submit("c", tx)
		if fs := w.waitVersions("c", FollowName(*tx.TxID()), 2); !chain.IsZero(fs[1]) {
			t.Fatalf("c: %v", fs)
		}
		w.quiet()
		if ds := w.deliveries("c", path); len(ds) != 1 || ds[0].path != path || taken(ds) != 1 {
			t.Fatalf("c: %+v", ds)
		}
		// Mined after all: restored by the proof.
		w.mine(tx)
		for _, h := range []string{"a", "b", "c"} {
			fs := w.waitVersions(h, FollowName(*tx.TxID()), 3)
			if !fs[2].Equals(chain.TxCID(*tx.TxID())) {
				t.Fatalf("%s: chain/tx after the proof: %v", h, fs)
			}
			if ps := w.waitVersions(h, proofName(*tx.TxID()), 1); chain.IsZero(ps[0]) {
				t.Fatalf("%s: the proof: %v", h, ps)
			}
		}
	})
}

// A REJECTION OWED TO A STOPPED INSTANCE stays in its row, over a restart of the service too, and is
// taken at the instance's start, once; the one that runs took it at once. An instance that is gone (its
// set deleted, its name still among the store's holders) is owed nothing.
func TestRejectionOwedToStopped(t *testing.T) {
	eachStore(t, func(t *testing.T, s store.Engine) {
		w := newWorld(t, s)
		f := w.funded(1)
		tx := w.c.Spend(f, 0, 900, nil)
		for _, h := range []string{"a", "b", "gone"} {
			w.boot(h)
			w.submit(h, tx)
		}
		w.quiet()
		for _, h := range []string{"b", "gone"} {
			w.stopped.Store(h, true)
			w.tl.Load().Stopped(h)
		}
		if err := s.DeleteSet("gone"); err != nil {
			t.Fatal(err)
		}
		w.reject(w.bk, *tx.TxID(), "REJECTED")
		w.waitVersions("a", FollowName(*tx.TxID()), 2)
		w.waitFor("owed to b alone", func() bool {
			o, _ := w.owed(*tx.TxID())
			return len(o) == 1 && o[0] == "b"
		})
		w.service() // a restart: b still does not run
		w.quiet()
		if o, _ := w.owed(*tx.TxID()); len(o) != 1 || o[0] != "b" {
			t.Fatalf("owed after a restart: %v", o)
		}
		if fs := w.follows("b", *tx.TxID()); len(fs) != 1 {
			t.Fatalf("b, stopped: %v", fs)
		}
		w.stopped.Delete("b")
		w.tl.Load().Started("b")
		if fs := w.waitVersions("b", FollowName(*tx.TxID()), 2); !chain.IsZero(fs[1]) {
			t.Fatalf("b, started: %v", fs)
		}
		w.waitFor("nothing owed", func() bool { o, _ := w.owed(*tx.TxID()); return len(o) == 0 })
		if ds := w.deliveries("b", RejectPath); taken(ds) != 1 {
			t.Fatalf("b: %+v, want it taken once", ds)
		}
	})
}

// A CRASH BETWEEN THE ROW AND THE DELIVERY: the next start delivers it.
func TestRejectionCrashRedelivers(t *testing.T) {
	s := openPebble(t, t.TempDir())
	w := newWorld(t, s)
	f := w.funded(1)
	w.boot("ts")
	tx := w.c.Spend(f, 0, 900, nil)
	w.submit("ts", tx)
	w.quiet()
	release := holdTurn(t, w.p, "ts")
	w.reject(w.bk, *tx.TxID(), "REJECTED")
	w.close() // the crash: the delivery never ended
	release()
	if o, _ := w.owed(*tx.TxID()); len(o) != 1 || len(w.follows("ts", *tx.TxID())) != 1 {
		t.Fatalf("before the restart: owed %v, %v", o, w.follows("ts", *tx.TxID()))
	}
	w.service()
	if fs := w.waitVersions("ts", FollowName(*tx.TxID()), 2); !chain.IsZero(fs[1]) {
		t.Fatalf("after the restart: %v", fs)
	}
	w.waitFor("nothing owed", func() bool { o, _ := w.owed(*tx.TxID()); return len(o) == 0 })
}

// REJECTED, SUBMITTED AGAIN, REJECTED AGAIN: the second submit states the transaction again; a restart
// then zeroes nothing (no rejection is owed, though a second one that changed nothing at ts is kept);
// the next rejection, a request of its own, zeroes it again.
func TestRejectedSubmittedAgain(t *testing.T) {
	eachStore(t, func(t *testing.T, s store.Engine) {
		w := newWorld(t, s)
		f := w.funded(1)
		w.boot("ts")
		tx := w.c.Spend(f, 0, 900, nil)
		w.submit("ts", tx)
		w.quiet()
		w.reject(w.bk, *tx.TxID(), "REJECTED")
		w.waitVersions("ts", FollowName(*tx.TxID()), 2)
		w.reject(w.bk, *tx.TxID(), "REJECTED") // nothing to state: not admitted at ts
		w.waitFor("nothing owed", func() bool { o, _ := w.owed(*tx.TxID()); return len(o) == 0 })
		w.quiet()
		// by the other route: the same unsigned request again is the same thread, no new submit
		if e := w.commit("ts", "/txstatus/make", chaintest.BEEF(t, tx)); !e.Wrote {
			t.Fatalf("submitted again: %v", shown(e))
		}
		w.waitVersions("ts", FollowName(*tx.TxID()), 3)
		w.service()
		w.quiet()
		if fs := w.follows("ts", *tx.TxID()); len(fs) != 3 || !fs[2].Equals(chain.TxCID(*tx.TxID())) {
			t.Fatalf("submitted again, after a restart: %v", fs)
		}
		w.reject(w.bk, *tx.TxID(), "REJECTED")
		if fs := w.waitVersions("ts", FollowName(*tx.TxID()), 4); !chain.IsZero(fs[3]) {
			t.Fatalf("rejected again: %v", fs)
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
		if n := len(w.proofs("ts", *tx.TxID())); n != 0 {
			t.Fatalf("written while stopped: %d versions", n)
		}
		if ds := w.deliveries("ts", proofPath(*tx.TxID())); taken(ds) != 0 {
			t.Fatalf("taken while stopped: %+v", ds)
		}
		w.stopped.Delete("ts")
		w.tl.Load().Started("ts")
		ps := w.waitVersions("ts", proofName(*tx.TxID()), 1)
		w.quiet()
		if chain.IsZero(ps[0]) {
			t.Fatal("the proof is zeros")
		}
		if ds := w.deliveries("ts", proofPath(*tx.TxID())); taken(ds) != 1 {
			t.Fatalf("%+v, want the proof taken once", ds)
		}
	})
}

// THE CATCH-UP ON A FIRST FOLLOW: a transaction proven, an output of it spent by a proven spender,
// before any instance follows it. An instance's first statement of chain/tx (its submit: the BEEF
// carries the transaction proven, so no parent) brings it, from the chain as it is, the proof message
// and the spend message: both taken; its proof fact the BUMP record, its spend fact naming the
// spender. Nothing more is delivered.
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
		got := w.waitVersions("ts", spendName(*tx.TxID(), 0), 1)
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
		if ps := w.waitVersions("ts", proofName(*tx.TxID()), 1); chain.IsZero(ps[0]) {
			t.Fatalf("the proof fact after the catch-up: %v", ps)
		}
		if ds := w.deliveries("ts", ""); len(ds) != 2 {
			t.Fatalf("%+v, want the proof and the spend only", ds)
		}
	})
}

// A MESSAGE THAT CHANGES NOTHING COMMITS NOTHING: "ts" follows a, "s" its parent f; a mined, each
// takes its message (a real step: the proof, the spend). Every save told again from the start: the
// HEADER message of a's height reaches ts and s (now holding chain/height/<n>) and changes nothing
// there; each message is taken (200) and neither instance's latest step moves. The same PROOF, SPEND
// and HEADER under another version (what a later save that finds a proven sends: a new request),
// handed directly: taken, no step. A follower for whom the PROOF changes something ("ts2", following a from now on:
// the catch-up's PROOF, the same path ts had) takes it with a step, as before.
func TestNothingToStateCommitsNothing(t *testing.T) {
	eachStore(t, func(t *testing.T, s store.Engine) {
		w := newWorld(t, s)
		f := w.funded(1)
		w.boot("s")
		w.submit("s", f)
		w.boot("ts")
		a := w.c.Spend(f, 0, 900, nil)
		w.submit("ts", a)
		w.quiet()
		w.mine(a)
		w.waitVersions("ts", proofName(*a.TxID()), 1)
		w.waitVersions("s", spendName(*f.TxID(), 0), 1)
		w.quiet()
		n := uint32(w.c.Height())
		pf, err := w.svc.Latest(chain.ProofTxName(*a.TxID()))
		if err != nil || pf == nil {
			t.Fatalf("%v %v", pf, err)
		}
		first := fmt.Sprintf("%s%d", proofPath(*a.TxID()), pf.Version)
		if ds := w.deliveries("ts", proofPath(*a.TxID())); len(ds) != 1 || ds[0].path != first || taken(ds) != 1 {
			t.Fatalf("%+v, want one taken %s", ds, first)
		}
		steps := map[string]int{"ts": w.steps("ts"), "s": w.steps("s")}
		unchanged := func(what string) {
			t.Helper()
			for h, was := range steps {
				if got := w.steps(h); got != was {
					t.Fatalf("%s: %s wrote %d steps", what, h, got-was)
				}
			}
		}

		at := len(w.got)
		w.tellAgain()
		var headerAgain bool
		for _, d := range w.got[at:] {
			if d.err != nil || d.code != "" {
				t.Fatalf("told again: %+v, want each taken", d)
			}
			headerAgain = headerAgain || (d.handle == "ts" && strings.HasPrefix(d.path, headerPath(n)))
		}
		if !headerAgain {
			t.Fatalf("told again: %+v, want the HEADER of a's height", w.got[at:])
		}
		unchanged("every save told again")

		bump, err := w.svc.Bump(w.ctx, *a.TxID())
		if err != nil || bump == nil {
			t.Fatalf("%v %v", bump, err)
		}
		beef, err := w.svc.SpendBeef(w.ctx, *f.TxID(), 0)
		if err != nil || beef == nil {
			t.Fatalf("%v %v", beef, err)
		}
		hb, err := w.svc.HeaderAt(n)
		if err != nil || hb == nil {
			t.Fatalf("%v %v", hb, err)
		}
		for _, m := range []struct {
			h, path string
			body    []byte
		}{
			{"ts", proofPath(*a.TxID()) + "999999", bump},
			{"s", spendPath(*f.TxID(), 0) + "999999", beef},
			{"ts", headerPath(n) + "999999", hb},
			{"s", headerPath(n) + "999999", hb},
		} {
			if code := w.deliver(m.h, message(m.path, m.body)); code != "" {
				t.Fatalf("%s %s: %q", m.h, m.path, code)
			}
		}
		unchanged("the same messages under another version")
		if ps := w.proofs("ts", *a.TxID()); len(ps) != 1 {
			t.Fatalf("ts's proof: %v", ps)
		}

		w.boot("ts2")
		was := w.steps("ts2")
		w.submit("ts2", a)
		w.waitVersions("ts2", proofName(*a.TxID()), 1)
		w.quiet()
		if ds := w.deliveries("ts2", proofPath(*a.TxID())); len(ds) != 1 || ds[0].path != first || taken(ds) != 1 {
			t.Fatalf("ts2: %+v, want one taken %s", ds, first)
		}
		if w.steps("ts2") <= was+1 {
			t.Fatalf("ts2: %d steps after its submit and the proof, were %d", w.steps("ts2"), was)
		}
	})
}

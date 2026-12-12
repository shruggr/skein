package status

import (
	"context"
	"encoding/binary"
	"os"
	"path/filepath"
	"sort"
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
	"github.com/shruggr/skein/gohost/due"
	"github.com/shruggr/skein/gohost/engine/enginetest"
	"github.com/shruggr/skein/gohost/fuelwasm"
	"github.com/shruggr/skein/gohost/kernel"
	"github.com/shruggr/skein/gohost/kernelwasm"
	"github.com/shruggr/skein/gohost/pool"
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

// delivered: one delivery the service ran (its outcome code, "" taken).
type delivered struct {
	handle string
	txid   chainhash.Hash
	vout   int64 // -1: the transaction
	code   string
	err    error
}

// world: a pool over s with the chain service; the store's saves told to the status service and the
// due service by a tell.Tool (replaceable: a restart); instances of txstatus.
type world struct {
	t       *testing.T
	ctx     context.Context
	s       store.Engine
	svc     *chain.Service
	c       *chaintest.Chain
	p       *pool.Pool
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
	if w.p, err = pool.New(pool.Config{Engine: e, Store: s, Chain: w.svc, Size: 4, Stopped: w.isStopped}); err != nil {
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
	st.onDeliver = func(h string, txid chainhash.Hash, vout *uint32, code string, err error) {
		d := delivered{handle: h, txid: txid, vout: -1, code: code, err: err}
		if vout != nil {
			d.vout = int64(*vout)
		}
		w.mu.Lock()
		w.got = append(w.got, d)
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

// deliveries: those run to h of txid (vout -1: the transaction's), in order.
func (w *world) deliveries(h string, txid chainhash.Hash, vout int64) []delivered {
	w.mu.Lock()
	defer w.mu.Unlock()
	var out []delivered
	for _, d := range w.got {
		if d.handle == h && d.txid == txid && d.vout == vout {
			out = append(out, d)
		}
	}
	return out
}

func (w *world) boot(h string) {
	w.t.Helper()
	given, in := txstatusImage(w.t, h)
	if out, err := w.p.Image(w.ctx, h, kernelwasm.Bytes(), given, in, time.Unix(1764547200, 0)); err != nil || !out.Wrote {
		w.t.Fatalf("the image of %s: %+v %v", h, out, err)
	}
}

// txstatusImage: the txstatus fixture as instance handle — images/default with ../txstatus installed
// (images/default and fixture.Txstatus(), walked by files below) — as the {image} call's given side
// (every file's git blob and the input object, by CID bytes) and the input object's CID.
func txstatusImage(t testing.TB, handle string) (map[string][]byte, cid.Cid) {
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
	img := files(filepath.Join(fixture.Root(), "images", "default"))
	img = append(img, map[string]any{"path": "etc/apps.json", "mode": "100644", "blob": blob([]byte(`{"install": ["../txstatus"]}`))})
	img, _ = imagetest.WithKernel(given, img) // the shipped kernel, as the stock host adds it
	apps := map[string]any{"../txstatus": files(fixture.Txstatus())}
	b := dagcbor.MustEncode(map[string]any{"image": img, "apps": apps, "identity": fixture.Identity, "handle": handle})
	in, err := cid.Prefix{Version: 1, Codec: cid.DagCBOR, MhType: mh.SHA2_256, MhLength: -1}.Sum(b)
	if err != nil {
		t.Fatal(err)
	}
	given[string(in.Bytes())] = b
	return given, in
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

// follows: every version of h's follow fact of txid, oldest first (their content).
func (w *world) follows(h string, txid chainhash.Hash) []map[string]any {
	w.t.Helper()
	var out []map[string]any
	if err := w.p.View(w.ctx, h, func(v store.View) error {
		fs, err := store.Under(v, FollowName(txid))
		if err != nil {
			return err
		}
		for _, f := range fs {
			if f.Name != FollowName(txid) {
				continue
			}
			rec, err := record(v, f.Record)
			if err != nil {
				return err
			}
			out = append(out, rec)
		}
		return nil
	}); err != nil {
		w.t.Fatal(err)
	}
	return out
}

// latest: h's follow fact of txid now (nil: h does not follow it).
func (w *world) latest(h string, txid chainhash.Hash) map[string]any {
	fs := w.follows(h, txid)
	if len(fs) == 0 {
		return nil
	}
	return fs[len(fs)-1]
}

// waitFollow: h's follow fact of txid comes to satisfy ok.
func (w *world) waitFollow(h string, txid chainhash.Hash, what string, ok func(map[string]any) bool) map[string]any {
	w.t.Helper()
	end := time.Now().Add(20 * time.Second)
	for {
		got := w.latest(h, txid)
		if got != nil && ok(got) {
			return got
		}
		if time.Now().After(end) {
			w.t.Fatalf("%s: %v, want %s", h, got, what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// chainVersion: the chain's latest version of txid's status fact.
func (w *world) chainVersion(txid chainhash.Hash) int64 {
	w.t.Helper()
	r, err := w.svc.Latest(chain.TxName(txid))
	if err != nil || r == nil {
		w.t.Fatalf("%v %v", r, err)
	}
	return int64(r.Version)
}

// chainRecord: the CID of the chain's latest record of txid's status fact.
func (w *world) chainRecord(txid chainhash.Hash) cid.Cid {
	w.t.Helper()
	r, err := w.svc.Latest(chain.TxName(txid))
	if err != nil || r == nil {
		w.t.Fatalf("%v %v", r, err)
	}
	return r.CID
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

// waitStatus: h follows txid at the chain's latest version, with status want.
func (w *world) waitStatus(h string, txid chainhash.Hash, want string) map[string]any {
	w.t.Helper()
	return w.waitFollow(h, txid, want+" at the chain's latest version", func(m map[string]any) bool {
		return m["status"] == want && m["version"] == w.chainVersion(txid)
	})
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

func (w *world) mine(tx *transaction.Transaction) {
	w.t.Helper()
	if _, err := w.svc.TakeHeaders(w.ctx, w.c.Height()+1, [][]byte{w.c.Mine(tx)}); err != nil {
		w.t.Fatal(err)
	}
	if err := w.svc.OfferProof(w.ctx, *tx.TxID(), tx.MerklePath.Bytes()); err != nil {
		w.t.Fatal(err)
	}
}

// funded: a funding transaction of n outputs, mined.
func (w *world) funded(n int) *transaction.Transaction {
	w.t.Helper()
	f := w.c.Fund(n)
	if _, err := w.svc.TakeHeaders(w.ctx, w.c.Height()+1, [][]byte{w.c.Mine(f)}); err != nil {
		w.t.Fatal(err)
	}
	return f
}

// statusSteps: the kernel.chain steps h wrote (each status it took).
func (w *world) statusSteps(h string) int {
	w.t.Helper()
	n := 0
	if err := w.p.View(w.ctx, h, func(v store.View) error {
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
			k, err := record(v, st.Kernel)
			if err != nil {
				return err
			}
			if k["method"] == "kernel.chain" {
				n++
			}
		}
		return nil
	}); err != nil {
		w.t.Fatal(err)
	}
	return n
}

// deliver: an answer {from: chain, name, body} to h, one call and its write in a job (deliverOne:
// pool.Writer.Enter). → the code ("" taken).
func (w *world) deliver(h string, txid chainhash.Hash, body any) string {
	w.t.Helper()
	var code string
	arrival := map[string]any{"answer": map[string]any{"from": "chain", "name": FollowName(txid), "body": body}}
	if err := w.p.Job(w.ctx, h, func(wr *pool.Writer) (err error) {
		code, err = deliverOne(wr, arrival)
		return err
	}); err != nil {
		w.t.Fatal(err)
	}
	return code
}

// Plan 4.2 test 4 — REPEAT AND STALE: the delivery the submit's own save asks for (the chain's fact and
// the first follow fact, one save) is refused as not newer, nothing written; mined is taken once; every
// save told again from the start (the progress set back) writes nothing: the same answer is its
// thread, an older one not newer.
func TestRepeatAndStale(t *testing.T) {
	eachStore(t, func(t *testing.T, s store.Engine) {
		w := newWorld(t, s)
		f := w.funded(1)
		w.boot("ts")
		a := w.c.Spend(f, 0, 900, nil)
		w.submit("ts", a)
		w.quiet()
		if ds := w.deliveries("ts", *a.TxID(), -1); len(ds) != 1 || ds[0].code != "ERR_NOT_NEWER" {
			t.Fatalf("the submit's own delivery: %+v", ds)
		}
		if fs := w.follows("ts", *a.TxID()); len(fs) != 1 || fs[0]["status"] != "pending" || fs[0]["last"] != nil {
			t.Fatalf("%v", fs)
		}
		w.mine(a)
		got := w.waitStatus("ts", *a.TxID(), "mined")
		// `last`: the chain's own record of the status (the same CID), not the answer.
		if l, ok := got["last"].(cid.Cid); !ok || !l.Equals(w.chainRecord(*a.TxID())) {
			t.Fatalf("the status taken names %v, want the chain's record %s", got["last"], w.chainRecord(*a.TxID()))
		}
		w.quiet()
		steps, versions := w.statusSteps("ts"), len(w.follows("ts", *a.TxID()))
		if steps != 1 || versions != 2 {
			t.Fatalf("%d kernel.chain steps, %d versions", steps, versions)
		}
		// Every save told again.
		w.close()
		if err := s.PutRecords(store.KV{Key: []byte("h" + Name + "\x00p"), Value: binary.BigEndian.AppendUint64(nil, 0)}); err != nil {
			t.Fatal(err)
		}
		n := len(w.got)
		w.service()
		w.quiet()
		if len(w.got) == n {
			t.Fatal("nothing told again")
		}
		for _, d := range w.got[n:] {
			if d.err != nil || (d.code != "" && d.code != "ERR_NOT_NEWER") {
				t.Fatalf("a repeat: %+v", d)
			}
		}
		if w.statusSteps("ts") != steps || len(w.follows("ts", *a.TxID())) != versions {
			t.Fatal("a repeat wrote")
		}
	})
}

// Plan 4.2 test 5 — BAD PROOF (Go): the chain's mined body with its header's merkle root changed, or
// with no proof: 422 ERR_PROOF, nothing written.
func TestBadProof(t *testing.T) {
	eachStore(t, func(t *testing.T, s store.Engine) {
		w := newWorld(t, s)
		f := w.funded(1)
		w.boot("ts")
		a := w.c.Spend(f, 0, 900, nil)
		w.submit("ts", a)
		w.quiet()
		w.close() // the service hands it nothing more; the test does
		w.mine(a)
		raw, err := w.svc.StatusBody(w.ctx, *a.TxID(), nil)
		if err != nil || raw == nil {
			t.Fatalf("%v %v", raw, err)
		}
		body := func() map[string]any {
			m, err := dagcbor.Map(raw)
			if err != nil {
				t.Fatal(err)
			}
			return m
		}
		root := body()
		proof := root["proof"].(map[string]any)
		h := append([]byte(nil), proof["header"].([]byte)...)
		h[40] ^= 1 // inside the merkle root
		proof["header"] = h
		if code := w.deliver("ts", *a.TxID(), root); code != "ERR_PROOF" {
			t.Fatalf("a header with another root: %q", code)
		}
		none := body()
		delete(none, "proof")
		if code := w.deliver("ts", *a.TxID(), none); code != "ERR_PROOF" {
			t.Fatalf("mined with no proof: %q", code)
		}
		if fs := w.follows("ts", *a.TxID()); len(fs) != 1 || w.statusSteps("ts") != 0 {
			t.Fatalf("a bad proof wrote: %v", fs)
		}
		// The chain's own body: taken.
		if code := w.deliver("ts", *a.TxID(), raw); code != "" {
			t.Fatalf("the chain's body: %q", code)
		}
	})
}

// Plan 4.2 test 6 — SEVERAL FOLLOWERS: three instances follow one transaction (each submits it through
// its own route); a proof is offered: each takes mined once; a reorg moves it back and a new proof on
// the new branch mines it again: each reaches the chain's latest.
func TestSeveralFollowers(t *testing.T) {
	eachStore(t, func(t *testing.T, s store.Engine) {
		w := newWorld(t, s)
		f := w.funded(1)
		hs := []string{"a", "b", "c"}
		tx := w.c.Spend(f, 0, 900, nil)
		for _, h := range hs {
			w.boot(h)
			w.submit(h, tx)
		}
		if got, err := s.Holders(FollowName(*tx.TxID())); err != nil || len(got) != 3 {
			t.Fatalf("followers %v %v", got, err)
		}
		base := w.c.Height()
		w.mine(tx)
		for _, h := range hs {
			w.waitStatus(h, *tx.TxID(), "mined")
		}
		w.quiet()
		for _, h := range hs {
			if n := w.statusSteps(h); n != 1 {
				t.Fatalf("%s took %d statuses", h, n)
			}
		}
		// A heavier branch from base, tx mined at its second block.
		w.c.Fork(base)
		e, m := w.c.Empty(), w.c.Mine(tx)
		if _, err := w.svc.TakeHeaders(w.ctx, base+1, [][]byte{e, m}); err != nil {
			t.Fatal(err)
		}
		if err := w.svc.OfferProof(w.ctx, *tx.TxID(), tx.MerklePath.Bytes()); err != nil {
			t.Fatal(err)
		}
		for _, h := range hs {
			w.waitStatus(h, *tx.TxID(), "mined")
		}
	})
}

// Plan 4.2 test 7 — A SPEND OF AN OUTPUT: another instance's route spends output 0 of a followed
// transaction; the follower's fact says {outputs: {0: {state: spent, by: <the spender>}}}, the
// spender checked by the kernel; the transaction's own status unchanged.
func TestOutputSpent(t *testing.T) {
	eachStore(t, func(t *testing.T, s store.Engine) {
		w := newWorld(t, s)
		f := w.funded(1)
		w.boot("a")
		w.boot("b")
		tx := w.c.Spend(f, 0, 900, nil)
		w.submit("a", tx)
		sp := w.c.Spend(tx, 0, 800, nil)
		w.submit("b", sp)
		got := w.waitFollow("a", *tx.TxID(), "output 0 spent", func(m map[string]any) bool {
			os, _ := m["outputs"].(map[string]any)
			o, _ := os["0"].(map[string]any)
			return o["state"] == "spent"
		})
		o := got["outputs"].(map[string]any)["0"].(map[string]any)
		if o["by"] != sp.TxID().String() || got["status"] != "pending" {
			t.Fatalf("%v", got)
		}
		w.quiet()
		if ds := w.deliveries("a", *tx.TxID(), 0); len(ds) == 0 {
			t.Fatal("no delivery of the output")
		}
	})
}

// Plan 4.2 test 8 — A CRASH (pebble): the delivery of a chain save has not ended (the follower's turn
// held) when the service and the tool go; the progress stays below that save; a new start on the same
// store tells it again and the follower takes the status once.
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
	end := time.Now().Add(20 * time.Second)
	for {
		st := w.st.Load()
		st.mu.Lock()
		n := len(st.queues)
		st.mu.Unlock()
		if n > 0 {
			break
		}
		if time.Now().After(end) {
			t.Fatal("the delivery not queued")
		}
		time.Sleep(5 * time.Millisecond)
	}
	w.close() // the crash: the delivery never ended
	release()
	if p := w.tl.Load().Progress(Name); p > mined {
		t.Fatalf("the progress %d passed the save %d whose delivery did not end", p, mined)
	}
	if w.statusSteps("ts") != 0 {
		t.Fatal("taken before the restart")
	}
	w.service()
	w.waitStatus("ts", *tx.TxID(), "mined")
	w.quiet()
	if n := w.statusSteps("ts"); n != 1 {
		t.Fatalf("taken %d times", n)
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

// Plan 4.2 test 10 — AN APP'S srv("chain", "tx/<txid>", …): stated as any service request
// (kernel/srv/chain/tx/<txid>), it is no follow fact: the instance is no follower (Holders), no status
// is delivered to it, and it holds no kernel/chain/tx/<txid>.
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
		w.waitStatus("ts", *tx.TxID(), "mined")
		w.quiet()
		if got, err := s.Holders(FollowName(*tx.TxID())); err != nil || len(got) != 1 || got[0] != "ts" {
			t.Fatalf("followers %v %v", got, err)
		}
		if ds := w.deliveries("n", *tx.TxID(), -1); len(ds) != 0 {
			t.Fatalf("delivered to n: %+v", ds)
		}
		if w.latest("n", *tx.TxID()) != nil {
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

// heard: what h's txstatus `status` class recorded last of txid (txstatus/status/<txid>), or nil.
func (w *world) heard(h string, txid chainhash.Hash) map[string]any {
	w.t.Helper()
	var out map[string]any
	if err := w.p.View(w.ctx, h, func(v store.View) error {
		f, ok, err := store.Latest(v, "txstatus/status/"+txid.String())
		if err != nil || !ok {
			return err
		}
		out, err = record(v, f.Record)
		return err
	}); err != nil {
		w.t.Fatal(err)
	}
	return out
}

// plan-ka-chain 8.6 test 4: an app hears the status of a transaction it handed to the chain itself.
// /txstatus/make's handler submits A (its step states the follow fact and subscribes `status` to
// it); /txstatus/checkmake's check submits B (the ADMITTING step states B's follow fact, its `follow`;
// the handler subscribes). Each mined status is delivered once and taken (its proof checked by the
// kernel), and the app's class hears it. Nothing here waits on the order the host runs things in:
// each outcome is waited for.
func TestSubmitFromAppIsFollowed(t *testing.T) {
	eachStore(t, func(t *testing.T, s store.Engine) {
		w := newWorld(t, s)
		f := w.funded(2)
		w.boot("ts")
		a, b := w.c.Spend(f, 0, 900, nil), w.c.Spend(f, 1, 900, nil)
		for _, x := range []struct {
			path string
			tx   *transaction.Transaction
		}{{"/txstatus/make", a}, {"/txstatus/checkmake", b}} {
			if e := w.commit("ts", x.path, chaintest.BEEF(t, x.tx)); !e.Wrote {
				t.Fatalf("%s: %v", x.path, shown(e))
			}
			w.waitStatus("ts", *x.tx.TxID(), "pending")
		}
		for _, tx := range []*transaction.Transaction{a, b} {
			w.mine(tx)
			w.waitStatus("ts", *tx.TxID(), "mined")
			end := time.Now().Add(20 * time.Second)
			for h := w.heard("ts", *tx.TxID()); h == nil || h["status"] != "mined"; h = w.heard("ts", *tx.TxID()) {
				if time.Now().After(end) {
					t.Fatalf("%s: the app heard %v, want mined", tx.TxID(), h)
				}
				time.Sleep(5 * time.Millisecond)
			}
		}
		w.quiet()
		for _, tx := range []*transaction.Transaction{a, b} {
			taken := 0
			for _, d := range w.deliveries("ts", *tx.TxID(), -1) {
				if d.err != nil {
					t.Fatalf("%s: %+v", tx.TxID(), d)
				}
				if d.code == "" {
					taken++
				}
			}
			if taken != 1 {
				t.Fatalf("%s: %d deliveries taken, want 1 (mined): %+v", tx.TxID(), taken, w.deliveries("ts", *tx.TxID(), -1))
			}
			if fs := w.follows("ts", *tx.TxID()); len(fs) != 2 {
				t.Fatalf("%s: %d versions of the follow fact, want pending and mined", tx.TxID(), len(fs))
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

// plan-ka-beef-boundary S2 and S3 — RACES FROM TWO WRITERS THAT SHARE NO QUEUE (two instances, each
// its own queue and writer). THE INTERLEAVING, fixed by the test: a's call has run and its write is
// held at its commit while b's call runs and writes whole; then a's write lands.
//   - a and b admit (kernel.beef) BEEFs that share their parent: both land, each set holds the
//     parent and its own transaction (one block copy in the database: a block is stored by CID);
//   - a and b take the same mined status of a transaction both follow: both land, each follow fact's
//     `last` is the chain's own record of the status, and each set holds the transaction, that
//     record and what it links (the proof record, the header record, the header) — the same blocks,
//     the chain area's CIDs — and not the answer.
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
		// The same status, both followers.
		tc := w.c.Spend(f, 2, 900, nil)
		w.submit("a", tc)
		w.submit("b", tc)
		w.quiet()
		w.close() // the service hands nothing more: the test delivers
		w.mine(tc)
		body, err := w.svc.StatusBody(w.ctx, *tc.TxID(), nil)
		if err != nil || body == nil {
			t.Fatalf("%v %v", body, err)
		}
		codeB := "not delivered"
		hs.before("a", func() { codeB = w.deliver("b", *tc.TxID(), body) })
		if code := w.deliver("a", *tc.TxID(), body); code != "" || codeB != "" {
			t.Fatalf("a %q, b %q (b's delivery runs inside a's commit)", code, codeB)
		}
		rec := w.chainRecord(*tc.TxID())
		r, err := w.svc.Latest(chain.TxName(*tc.TxID()))
		if err != nil || r == nil || r.Text("status") != "mined" {
			t.Fatalf("%v %v", r, err)
		}
		answer := dagcbor.MustEncode(map[string]any{"from": "chain", "name": FollowName(*tc.TxID()), "body": body})
		ac, err := cid.Prefix{Version: 1, Codec: cid.DagCBOR, MhType: mh.SHA2_256, MhLength: -1}.Sum(answer)
		if err != nil {
			t.Fatal(err)
		}
		proof, _ := r.Fields["proof"].(cid.Cid)
		hdr, _ := r.Fields["header"].(cid.Cid)
		for _, h := range []string{"a", "b"} {
			got := w.latest(h, *tc.TxID())
			if l, ok := got["last"].(cid.Cid); !ok || !l.Equals(rec) || got["status"] != "mined" {
				t.Fatalf("%s: %v, want last %s", h, got, rec)
			}
			for what, c := range map[string]cid.Cid{"the transaction": chain.TxCID(*tc.TxID()), "the record": rec, "the proof record": proof, "the header record": hdr} {
				if !c.Defined() || !w.holds(h, c) {
					t.Fatalf("%s holds not %s (%s)", h, what, c)
				}
			}
			if err := w.p.View(w.ctx, h, func(v store.View) error {
				m, err := record(v, hdr)
				if err != nil {
					return err
				}
				hb, _ := m["header"].(cid.Cid)
				if _, ok, err := v.Get(hb.Bytes()); err != nil || !ok {
					t.Fatalf("%s holds not the header (%s) its header record links", h, hb)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if w.holds(h, ac) {
				t.Fatalf("%s holds the answer whole", h)
			}
		}
	})
}

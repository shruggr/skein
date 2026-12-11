package follow

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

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
)

var (
	engOnce sync.Once
	eng     *kernel.Engine
	engErr  error
)

func engine(t testing.TB) *kernel.Engine {
	engOnce.Do(func() {
		eng, engErr = kernel.NewEngine(enginetest.Backends()[0].New(), kernelwasm.Bytes(), fuelwasm.Bytes())
	})
	if engErr != nil {
		t.Fatal(engErr)
	}
	return eng
}

func eachStore(t *testing.T, f func(t *testing.T, s store.Engine)) {
	t.Run("mem", func(t *testing.T) { f(t, mem.New()) })
	t.Run("pebble", func(t *testing.T) {
		p, err := pebble.Open(filepath.Join(t.TempDir(), "db"), pebble.Options{})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { p.Close() })
		f(t, p)
	})
}

// world: a pool over s (through a store that fails on demand) with the chain service; the store's
// saves told to the follower by a tell.Tool (both replaceable: a restart); instances of the apps next
// and listen (bootTwo), whose /follow states a subscription; the chain's transactions held by the chain
// service's own write (submit).
type world struct {
	t       *testing.T
	ctx     context.Context
	s       *failing
	svc     *chain.Service
	c       *chaintest.Chain
	p       *pool.Pool
	f       atomic.Pointer[Follower]
	du      atomic.Pointer[due.Runner]
	tl      atomic.Pointer[tell.Tool]
	stopped sync.Map
	pings   atomic.Int64
	clock   atomic.Int64
	plog    sync.Mutex // pinged: written by the queues' goroutines
	pinged  []string   // "<handle> <fact> <code>" of each ping the host ran, in the order run
	errs    []error    // each delivery's host error, in order
	rmu     sync.Mutex
	reads   map[string]int // the follower's store reads, by what (the current follower's)
}

func newWorld(t *testing.T, s store.Engine) *world {
	w := &world{t: t, ctx: context.Background(), s: &failing{Engine: s}, c: chaintest.New(t)}
	var err error
	eng := engine(t)
	w.svc, err = chain.New(chain.Config{Store: w.s, Network: chain.Regtest, Runtime: eng.Runtime()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { w.svc.Close() })
	w.p, err = pool.New(pool.Config{Engine: eng, Store: w.s, Chain: w.svc, Size: 4, // a blocked job takes one slot
		Stopped: w.isStopped})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		w.close()
		w.p.Close()
	})
	w.follower()
	if err := w.svc.Start(w.ctx); err != nil {
		t.Fatal(err)
	}
	return w
}

func (w *world) isStopped(h string) bool { _, ok := w.stopped.Load(h); return ok }

// close: the follower and the due service, then the tool, closed (as the host's stop).
func (w *world) close() {
	if f := w.f.Load(); f != nil {
		f.Close()
	}
	if d := w.du.Load(); d != nil {
		d.Stop()
	}
	if tl := w.tl.Load(); tl != nil {
		tl.Close()
	}
}

// follower: a new follower and tool (the old ones closed: a restart), started.
func (w *world) follower() *Follower {
	w.close()
	f, err := New(Config{Pool: w.p, Store: w.s})
	if err != nil {
		w.t.Fatal(err)
	}
	f.onPing = func(h, _ string, at fact, code string, err error) {
		w.plog.Lock()
		if err == nil {
			w.pinged = append(w.pinged, h+" "+at.name+" "+code)
		} else {
			w.errs = append(w.errs, err)
		}
		w.plog.Unlock()
		w.pings.Add(1)
	}
	w.rmu.Lock()
	w.reads = map[string]int{}
	w.rmu.Unlock()
	f.onRead = func(what string) { w.rmu.Lock(); w.reads[what]++; w.rmu.Unlock() }
	d := due.New(w.p, nil)
	tl, err := tell.New(tell.Config{Store: w.s, Stopped: w.isStopped}, f.Service(), d.Service())
	if err != nil {
		w.t.Fatal(err)
	}
	w.f.Store(f)
	w.du.Store(d)
	w.tl.Store(tl)
	if err := tl.Start(); err != nil {
		w.t.Fatal(err)
	}
	return f
}

// stop: h stopped (the pool refuses its jobs; the tool told).
func (w *world) stop(h string) { w.stopped.Store(h, true); w.tl.Load().Stopped(h) }

// start: h started (the tool feeds what was kept for it).
func (w *world) start(h string) { w.stopped.Delete(h); w.tl.Load().Started(h) }

func (w *world) read(what string) int {
	w.rmu.Lock()
	defer w.rmu.Unlock()
	return w.reads[what]
}

// boot: an instance h of the apps next and listen (bootTwo).
func (w *world) boot(h string) {
	w.t.Helper()
	w.bootTwo(h)
}

func (w *world) request(method, path string, body []byte) map[string]any {
	n := w.clock.Add(1)
	return map[string]any{"request": map[string]any{"kind": "request", "payload": map[string]any{"method": method, "path": path, "query": "", "headers": map[string]any{}, "body": body}},
		"time": []any{time.Now().Unix() + n, int64(0)}}
}

// submit: tx held by the chain (its BEEF checked by the chain service, the half written alone, as the
// chain's own writes are; once), and h following its status fact: next's /follow states the
// subscription kernel/srv/sub/chain/chain/tx/<txid> {route: next/heard}.
func (w *world) submit(h string, tx *transaction.Transaction) {
	w.t.Helper()
	name := chain.TxName(*tx.TxID())
	held, err := w.svc.Latest(name)
	if err != nil {
		w.t.Fatal(err)
	}
	if held == nil {
		ans, half, err := w.svc.Check(w.ctx, dagcbor.MustEncode(map[string]any{"beef": chaintest.BEEF(w.t, tx)}), nil)
		if err != nil || half == nil {
			w.t.Fatalf("chain.check: %v %x", err, ans)
		}
		if err := w.s.ChainCommit(*half); err != nil {
			w.t.Fatal(err)
		}
	}
	w.commit(h, "/follow", dagcbor.MustEncode(map[string]any{"source": store.ChainSource, "fact": name, "route": "next/heard"}))
}

// commit: a request to path with body through h (CHECK on a view, COMMIT in a job), committed.
func (w *world) commit(h, path string, body []byte) {
	w.t.Helper()
	a := w.request("POST", path, body)
	var r kernel.Reply
	if err := w.p.View(w.ctx, h, func(c *pool.Call) (err error) { r, err = c.Check(a); return err }); err != nil {
		w.t.Fatal(err)
	}
	if err := w.p.Job(w.ctx, h, func(wr *pool.Writer) error {
		c, err := wr.Commit(a, r)
		if err != nil {
			return err
		}
		if m, _ := dagcbor.Map(c.Reply.OK); m["committed"] == nil {
			w.t.Fatalf("not committed: %v", m)
		}
		return nil
	}); err != nil {
		w.t.Fatal(err)
	}
}

// status: what h took of tx's chain fact: {status: the status of the version its route next/heard
// took last (nil: none taken)}.
func (w *world) status(h string, tx *transaction.Transaction) map[string]any {
	w.t.Helper()
	name := chain.TxName(*tx.TxID())
	taken := w.takenBy(h, "next/heard", store.ChainSource, name)
	if len(taken) == 0 {
		return map[string]any{"status": nil}
	}
	last := binary.BigEndian.Uint64(taken[len(taken)-1])
	vs, err := w.svc.Versions(name)
	if err != nil {
		w.t.Fatal(err)
	}
	for _, v := range vs {
		if v.Version == last {
			return map[string]any{"status": v.Text("status"), "version": last}
		}
	}
	return map[string]any{"status": nil, "version": last}
}

func (w *world) wantStatus(h string, tx *transaction.Transaction, want string) {
	w.t.Helper()
	end := time.Now().Add(10 * time.Second)
	for {
		got := w.status(h, tx)
		if got["status"] == want {
			return
		}
		if time.Now().After(end) {
			w.t.Fatalf("%s: %v, want status %q", h, got, want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// logLen: the arrivals h admitted (kernel-app stage 4: its admitting steps, `kernel.commit`, and its
// first, `kernel.genesis`).
func (w *world) logLen(h string) int64 {
	w.t.Helper()
	var n int64
	if err := w.p.View(w.ctx, h, func(c *pool.Call) error {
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
		w.t.Fatal(err)
	}
	return n
}

// quiet: the follower has nothing waiting, made no ping for a moment, and its progress is the
// store's Low() (every save handled).
func (w *world) quiet() {
	w.t.Helper()
	end := time.Now().Add(20 * time.Second)
	for last := int64(-1); ; time.Sleep(50 * time.Millisecond) {
		f := w.f.Load()
		f.mu.Lock()
		busy := len(f.queues) > 0 && !allIdle(f)
		f.mu.Unlock()
		n := w.pings.Load()
		if !busy && n == last && w.tl.Load().Progress(Name) == w.s.Low() && w.tl.Load().Progress(due.Name) == w.s.Low() {
			return
		}
		if time.Now().After(end) {
			w.t.Fatalf("not quiet: busy %v, progress %d (due %d), Low %d", busy, w.tl.Load().Progress(Name), w.tl.Load().Progress(due.Name), w.s.Low())
		}
		last = n
	}
}

// allIdle: no queue has work or a running goroutine (under f.mu).
func allIdle(f *Follower) bool {
	for _, q := range f.queues {
		if !q.idle() || q.running {
			return false
		}
	}
	return true
}

// waiting: the pings waiting in all queues (under f.mu).
func waiting(f *Follower) int {
	n := 0
	for _, q := range f.queues {
		n += len(q.order)
	}
	return n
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

// The one follower end to end: a route's subscription to a transaction's chain fact, which exists
// already (the chain holds the transaction): the statement is delivered once to its route, the
// version `pending` taken. The chain's change (mined) is delivered. A restart
// reads nothing: every save was handled, the progress is Low(). A stopped instance is not pinged; its
// start delivers what it was owed.
func TestFollow(t *testing.T) {
	eachStore(t, func(t *testing.T, s store.Engine) {
		w := newWorld(t, s)
		f := w.c.Fund(2)
		if _, err := w.svc.TakeHeaders(w.ctx, w.c.Height()+1, [][]byte{w.c.Mine(f)}); err != nil {
			t.Fatal(err)
		}
		w.boot("ts")
		a := w.c.Spend(f, 0, 900, nil)
		w.submit("ts", a)
		w.wantStatus("ts", a, "pending")
		if hs, err := s.Holders(SubFacts + store.ChainSource + "/" + chain.TxName(*a.TxID())); err != nil || len(hs) != 1 || hs[0] != "ts" {
			t.Fatalf("holders %v %v", hs, err)
		}
		w.mine(a)
		w.wantStatus("ts", a, "mined")
		w.quiet()

		// A restart: nothing told, nothing read, nothing logged.
		n := w.logLen("ts")
		before := w.pings.Load()
		w.follower()
		w.quiet()
		if w.pings.Load() != before || w.logLen("ts") != n || w.read("holders") != 0 || w.read("statements") != 0 {
			t.Fatalf("pings %d → %d, log %d → %d, reads %v", before, w.pings.Load(), n, w.logLen("ts"), w.reads)
		}

		// Stopped: not pinged; started: delivered.
		b := w.c.Spend(f, 1, 900, nil)
		w.submit("ts", b)
		w.wantStatus("ts", b, "pending")
		w.quiet()
		w.stop("ts")
		w.mine(b)
		w.quiet()
		w.stopped.Delete("ts")
		if got := w.status("ts", b); got["status"] != "pending" {
			t.Fatalf("a stopped instance was pinged: %v", got)
		}
		w.start("ts")
		w.wantStatus("ts", b, "mined")
	})
}

// A statement under a name: folded per (from, route), the latest of each deciding; another app's
// statement of the same route keeps it live; ended routes are not delivered. The statement's own
// fact names its subject.
func TestRoutesFold(t *testing.T) {
	eachStore(t, func(t *testing.T, s store.Engine) {
		f, err := New(Config{Pool: &pool.Pool{}, Store: s})
		if err != nil {
			t.Fatal(err)
		}
		name := SubFacts + "y/app/fact/1"
		stmt := func(from, route string, end bool) map[string]any {
			rq := map[string]any{"route": route}
			if end {
				rq["end"] = true
			}
			return map[string]any{"from": from, "request": rq} // the content (runtime stage B, objects)
		}
		state(t, s, "x", name,
			stmt("a", "a/on", false), stmt("b", "a/on", false), stmt("a", "a/other", false),
			stmt("a", "a/on", true), stmt("b", "b/gone", false), stmt("b", "b/gone", true))
		got, err := f.routes("x", name)
		if err != nil || fmt.Sprint(got) != "[a/on a/other]" {
			t.Fatalf("%v %v", got, err)
		}
		if at, ok := subject(name); !ok || at != (fact{"y", "app/fact/1"}) {
			t.Fatalf("%v %v", at, ok)
		}
		for _, bad := range []string{SubFacts + "y", SubFacts + "/f", SubFacts + "y/"} {
			if _, ok := subject(bad); ok {
				t.Fatalf("%q", bad)
			}
		}
		if _, ok := subOf(map[string]any{"from": "a", "request": map[string]any{"route": "r", "end": "yes"}}); ok {
			t.Fatal("an end that is no bool")
		}
	})
}

// state: set h's statements under name, in order (each a version; its record a block of the batch),
// and a settled step's `kernel/step` key (the set holds an instance: store.Made).
func state(t *testing.T, s store.Engine, h, name string, recs ...map[string]any) {
	t.Helper()
	w, err := s.Writer(h)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Begin(); err != nil {
		t.Fatal(err)
	}
	for i, r := range recs {
		b := dagcbor.MustEncode(r)
		hs, _ := mh.Sum(b, mh.SHA2_256, -1)
		c := cid.NewCidV1(cid.DagCBOR, hs)
		if err := w.Put(c.Bytes(), b); err != nil {
			t.Fatal(err)
		}
		v := binary.BigEndian.AppendUint64(nil, uint64(i+1))
		if err := w.PutKey(append(store.FactPrefix(name, true), v...), dagcbor.MustEncode(c)); err != nil {
			t.Fatal(err)
		}
	}
	step := []byte("a step of " + h)
	hs, _ := mh.Sum(step, mh.SHA2_256, -1)
	tc := cid.NewCidV1(cid.Raw, hs)
	if err := w.Put(tc.Bytes(), step); err != nil {
		t.Fatal(err)
	}
	if err := w.PutKey(append(store.FactPrefix(store.StepFact, true), binary.BigEndian.AppendUint64(nil, uint64(len(recs)))...), dagcbor.MustEncode(tc)); err != nil {
		t.Fatal(err)
	}
	if err := w.Commit(); err != nil {
		t.Fatal(err)
	}
}

// The chain instance (handle `chain`) is nobody's source (plan-chain-instance.md section 11, Q-P4;
// plan-host-events 6g): the source `chain` is the chain area's facts, so a fact of the set `chain`
// asks for no delivery; the chain area's fact of the same name does.
func TestChainInstanceIsNoSource(t *testing.T) {
	s := mem.New()
	f, err := New(Config{Pool: &pool.Pool{}, Store: s})
	if err != nil {
		t.Fatal(err)
	}
	state(t, s, "x", SubFacts+"chain/chain/tx/1", map[string]any{"from": "app", "request": map[string]any{"route": "app/on"}})
	ts, err := f.targets(&tell.Work{Facts: []store.Fact{{Source: store.ChainSource, Name: "chain/tx/1"}}})
	if err != nil || len(ts) != 0 {
		t.Fatalf("the chain instance's fact: %v %v", ts, err)
	}
	ts, err = f.targets(&tell.Work{Facts: []store.Fact{{Chain: true, Source: store.ChainSource, Name: "chain/tx/1"}}})
	if err != nil || len(ts) != 1 || ts[0] != (target{"x", job{"app/on", fact{store.ChainSource, "chain/tx/1"}}}) {
		t.Fatalf("the chain area's fact: %v %v", ts, err)
	}
	// For another instance: none of x's.
	ts, err = f.targets(&tell.Work{For: "y", Facts: []store.Fact{{Chain: true, Source: store.ChainSource, Name: "chain/tx/1"}}})
	if err != nil || len(ts) != 0 {
		t.Fatalf("for y: %v %v", ts, err)
	}
}

// hold: h's writer turn held (a job on h that waits) until the returned release is called: a ping to h
// blocks behind it. It returns once the hold has h's turn.
func (w *world) hold(h string) (release func()) {
	w.t.Helper()
	in, out := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- w.p.Job(w.ctx, h, func(*pool.Writer) error { close(in); <-out; return nil })
	}()
	select {
	case <-in:
	case err := <-done:
		w.t.Fatalf("hold %s: %v", h, err)
	}
	var once sync.Once
	release = func() {
		once.Do(func() {
			close(out)
			if err := <-done; err != nil {
				w.t.Errorf("hold %s: %v", h, err)
			}
		})
	}
	w.t.Cleanup(release)
	return release
}

// pingsOf: the pings the host ran to h, in order ("<fact> <code>").
func (w *world) pingsOf(h string) []string {
	w.plog.Lock()
	defer w.plog.Unlock()
	var out []string
	for _, p := range w.pinged {
		if strings.HasPrefix(p, h+" ") {
			out = append(out, strings.TrimPrefix(p, h+" "))
		}
	}
	return out
}

// Follow-up B: each instance has its own queue. x's delivery blocks (its writer turn held): y's
// delivery of the same change is handed in and recorded while x's waits; x's pings, marked while it
// is blocked, are handed in one at a time in the order they were marked once it is free.
func TestQueuePerInstance(t *testing.T) {
	eachStore(t, func(t *testing.T, s store.Engine) {
		w := newWorld(t, s)
		f := w.c.Fund(5)
		if _, err := w.svc.TakeHeaders(w.ctx, w.c.Height()+1, [][]byte{w.c.Mine(f)}); err != nil {
			t.Fatal(err)
		}
		w.boot("x")
		w.boot("y")
		var txs []*transaction.Transaction
		for i := 0; i < 4; i++ {
			txs = append(txs, w.c.Spend(f, uint32(i), 900, nil))
		}
		ty := w.c.Spend(f, 4, 900, nil)
		for _, tx := range txs {
			w.submit("x", tx)
			w.wantStatus("x", tx, "pending")
		}
		w.submit("y", ty)
		w.wantStatus("y", ty, "pending")
		w.quiet()
		before := len(w.pingsOf("x"))

		release := w.hold("x")
		// x's first change, then y's: y's is delivered while x's is blocked.
		w.mine(txs[0])
		w.mine(ty)
		w.wantStatus("y", ty, "mined")
		// x's others, one block each, while x is still blocked: marked in this order.
		for _, tx := range txs[1:] {
			w.mine(tx)
		}
		if got := w.pingsOf("x"); len(got) != before {
			t.Fatalf("x was pinged while its turn was held: %v", got[before:])
		}
		release()
		for _, tx := range txs {
			w.wantStatus("x", tx, "mined")
		}
		w.quiet()
		got := w.pingsOf("x")[before:]
		var want []string
		for _, tx := range txs {
			want = append(want, chain.TxName(*tx.TxID())+" ")
		}
		if strings.Join(got, ",") != strings.Join(want, ",") {
			t.Fatalf("x's pings in order %v, want %v", got, want)
		}
	})
}

// Follow-up B: a stopped instance's queue ends: x stopped while its delivery is blocked and more wait —
// none is delivered (each refused by the pool as stopped and kept for x's start), its queue is gone; its
// start delivers them.
func TestQueueEndsAtStop(t *testing.T) {
	eachStore(t, func(t *testing.T, s store.Engine) {
		w := newWorld(t, s)
		f := w.c.Fund(3)
		if _, err := w.svc.TakeHeaders(w.ctx, w.c.Height()+1, [][]byte{w.c.Mine(f)}); err != nil {
			t.Fatal(err)
		}
		w.boot("x")
		var txs []*transaction.Transaction
		for i := 0; i < 3; i++ {
			tx := w.c.Spend(f, uint32(i), 900, nil)
			txs = append(txs, tx)
			w.submit("x", tx)
			w.wantStatus("x", tx, "pending")
		}
		w.quiet()
		before := len(w.pingsOf("x"))
		release := w.hold("x")
		for _, tx := range txs {
			w.mine(tx)
		}
		w.stop("x")
		release()
		w.quiet()
		fl := w.f.Load()
		fl.mu.Lock()
		_, has := fl.queues["x"]
		fl.mu.Unlock()
		if has {
			t.Fatal("the stopped instance's queue did not end")
		}
		if got := w.pingsOf("x"); len(got) != before {
			t.Fatalf("delivered to a stopped instance: %v", got[before:])
		}
		w.stopped.Delete("x")
		for _, tx := range txs {
			if got := w.status("x", tx); got["status"] != "pending" {
				t.Fatalf("a stopped instance was pinged: %v", got)
			}
		}
		w.start("x")
		for _, tx := range txs {
			w.wantStatus("x", tx, "mined")
		}
	})
}

// G8 (plan-chain-module Q-E): every version of a followed fact is delivered, in order. The first
// delivery takes the latest version (pending); while the instance is stopped the fact moves twice
// (mined, then reorged out); started, it takes the version after the one it took, then the next, each
// its own entry, and nothing is skipped or taken twice: a stopped subscriber gets every owed version,
// in order.
func TestDeliveryTakesEveryVersionInOrder(t *testing.T) {
	eachStore(t, func(t *testing.T, s store.Engine) {
		w := newWorld(t, s)
		f := w.c.Fund(1)
		if _, err := w.svc.TakeHeaders(w.ctx, w.c.Height()+1, [][]byte{w.c.Mine(f)}); err != nil {
			t.Fatal(err)
		}
		w.boot("ts")
		a := w.c.Spend(f, 0, 900, nil)
		w.submit("ts", a)
		w.wantStatus("ts", a, "pending")
		w.quiet()

		w.stop("ts")
		fork := w.c.Height()
		w.mine(a) // version 2: mined
		w.c.Fork(fork)
		if _, err := w.svc.TakeHeaders(w.ctx, fork+1, [][]byte{w.c.Empty(), w.c.Empty()}); err != nil {
			t.Fatal(err)
		}
		w.quiet()
		name := chain.TxName(*a.TxID())
		vs, err := w.svc.Versions(name)
		if err != nil || len(vs) != 3 {
			t.Fatalf("the chain's versions of a: %d %v", len(vs), err)
		}
		if vs[1].Text("status") != "mined" || vs[2].Text("status") == "mined" {
			t.Fatalf("versions: %q %q", vs[1].Text("status"), vs[2].Text("status"))
		}
		w.stopped.Delete("ts")
		n := w.logLen("ts")
		w.start("ts")
		w.wantStatus("ts", a, vs[2].Text("status"))
		w.quiet()

		// The versions the route took: the chain's versions 1, 2, 3 in order; two new entries.
		taken := w.takenBy("ts", "next/heard", store.ChainSource, name)
		if len(taken) != 3 {
			t.Fatalf("%d versions taken", len(taken))
		}
		for i, v := range taken {
			if len(v) != 8 || binary.BigEndian.Uint64(v) != uint64(i+1) || vs[i].Version != uint64(i+1) {
				t.Fatalf("taken %d: %x, want version %d", i, v, i+1)
			}
		}
		if got := w.logLen("ts"); got != n+2 {
			t.Fatalf("log %d → %d, want two entries", n, got)
		}
	})
}

// ------------------------------------------------------------------ plan-host-events.md stage 3

// failing: a store whose writers' batch commits of one set fail while armed: `skip` of them pass
// first, then `fail` fail (a COMMIT's write records its admitting step, its due write the processing).
type failing struct {
	store.Engine
	mu         sync.Mutex
	set        string
	skip, fail int
}

func (e *failing) arm(set string, skip, fail int) {
	e.mu.Lock()
	e.set, e.skip, e.fail = set, skip, fail
	e.mu.Unlock()
}

func (e *failing) Writer(set string) (store.Store, error) {
	w, err := e.Engine.Writer(set)
	if err != nil {
		return nil, err
	}
	return &failingStore{Store: w, e: e, set: set}, nil
}

type failingStore struct {
	store.Store
	e     *failing
	set   string
	batch bool
}

// Begin: every batch is a write — each is counted at its commit (a Commit with no batch is none).
func (s *failingStore) Begin() error { s.batch = true; return s.Store.Begin() }

func (s *failingStore) Commit() error {
	if s.batch {
		s.batch = false
		s.e.mu.Lock()
		fail := false
		if s.e.set == s.set {
			if s.e.skip > 0 {
				s.e.skip--
			} else if s.e.fail > 0 {
				s.e.fail--
				fail = true
			}
		}
		s.e.mu.Unlock()
		if fail {
			s.Store.Rollback()
			return errors.New("disk on fire")
		}
	}
	return s.Store.Commit()
}

func (s *failingStore) Step(st store.Step) error { return s.Store.(store.Conditional).Step(st) }

func (s *failingStore) Hold(rs ...store.Range) error { return s.Store.(store.Conditional).Hold(rs...) }

func (s *failingStore) Chain(p store.ChainPart) error { return s.Store.(store.Conditional).Chain(p) }

// takenBy: the versions route took of (source, name) in h, oldest first (each admitting step of a
// ping stated `kernel/taken/<source>/<name, hex>/<route, hex>`, linking its read: the version it took).
func (w *world) takenBy(h, route, source, name string) [][]byte {
	w.t.Helper()
	var out [][]byte
	fact := "kernel/taken/" + source + "/" + hex.EncodeToString([]byte(name)) + "/" + hex.EncodeToString([]byte(route))
	if err := w.p.View(w.ctx, h, func(c *pool.Call) error {
		r, err := c.Op("events", map[string]any{"name": fact})
		if err != nil {
			return err
		}
		rows, err := r.Value()
		if err != nil {
			return err
		}
		for _, x := range rows.([]any) {
			rd := x.(map[string]any)["record"].(map[string]any)
			if rd["source"] != source || rd["name"] != name {
				return fmt.Errorf("a read of %v under %s", rd, fact)
			}
			ver, _ := rd["version"].([]byte)
			out = append(out, ver)
		}
		return nil
	}); err != nil {
		w.t.Fatal(err)
	}
	return out
}

// wantVersions: route took of (source, name) exactly the fact's versions, each once, in order.
func (w *world) wantVersions(h, route, source, name string, n int) {
	w.t.Helper()
	got := w.takenBy(h, route, source, name)
	if len(got) != n {
		w.t.Fatalf("%s took %d versions of %s/%s, want %d", route, len(got), source, name, n)
	}
	for i := 1; i < len(got); i++ {
		if bytes.Compare(got[i-1], got[i]) >= 0 {
			w.t.Fatalf("%s took %x after %x", route, got[i], got[i-1])
		}
	}
}

// A crash after a save: the delivery it asks for has not ended (the instance's turn held) when the
// follower and the tool go; the progress stays below that save. The next start reads the save index
// from the progress only — the store reads it makes are those the saves since then ask for (one
// Holders per fact saved from the progress on, the delivery's own included), none per subscription
// held — and delivers it.
func TestCrashResumesWithoutPerSubscriptionWork(t *testing.T) {
	eachStore(t, func(t *testing.T, s store.Engine) {
		w := newWorld(t, s)
		const n = 8
		f := w.c.Fund(n)
		if _, err := w.svc.TakeHeaders(w.ctx, w.c.Height()+1, [][]byte{w.c.Mine(f)}); err != nil {
			t.Fatal(err)
		}
		w.boot("ts")
		var txs []*transaction.Transaction
		for i := 0; i < n; i++ {
			tx := w.c.Spend(f, uint32(i), 900, nil)
			txs = append(txs, tx)
			w.submit("ts", tx)
		}
		for _, tx := range txs {
			w.wantStatus("ts", tx, "pending")
		}
		w.quiet()
		release := w.hold("ts")
		if _, err := w.svc.TakeHeaders(w.ctx, w.c.Height()+1, [][]byte{w.c.Mine(txs[0])}); err != nil {
			t.Fatal(err)
		}
		mined := w.s.Low() // the proof's save: the transaction's fact mined
		if err := w.svc.OfferProof(w.ctx, *txs[0].TxID(), txs[0].MerklePath.Bytes()); err != nil {
			t.Fatal(err)
		}
		eventually(t, "the delivery queued", func() bool {
			fl := w.f.Load()
			fl.mu.Lock()
			defer fl.mu.Unlock()
			return waiting(fl) > 0 || len(fl.queues) > 0
		})
		w.close() // the crash: the delivery never ended
		release()
		progress := w.tl.Load().Progress(Name)
		if progress > mined {
			t.Fatalf("the progress %d passed the save %d whose delivery did not end", progress, mined)
		}
		w.follower()
		w.wantStatus("ts", txs[0], "mined")
		w.quiet()
		// Every fact saved since the progress: the mined save's, and the delivery's own entry's.
		facts := 0
		if err := s.Saves(progress, func(sv store.Save) error {
			for _, fa := range sv.Facts {
				if fa.Chain || fa.Source != store.ChainSource {
					facts++
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if got := w.read("holders"); got != facts {
			t.Fatalf("the start made %d Holders reads, want %d (one per fact saved since the progress)", got, facts)
		}
		if got := w.read("statements"); got > facts {
			t.Fatalf("the start read the statements %d times for %d facts", got, facts)
		}
		for _, tx := range txs[1:] {
			if got := w.status("ts", tx); got["status"] != "pending" {
				t.Fatalf("%v", got)
			}
		}
	})
}

// next.wasm and listen.wasm (kernel-zig/test/call): one instance of both apps.
var twoRows = []any{
	map[string]any{"kind": "request", "path": "/ping", "role": "anyone", "checks": []any{"next.main.pass"}, "handler": "next.main.handle"},
	map[string]any{"kind": "request", "path": "/follow", "role": "anyone", "checks": []any{"next.main.pass"}, "handler": "next.main.handle"},
	map[string]any{"kind": "request", "path": "/listen-follow", "role": "anyone", "checks": []any{"next.main.pass"}, "handler": "listen.listen.follow"},
	map[string]any{"kind": "event", "name": "next/heard", "handler": "next.main.event"},
	map[string]any{"kind": "event", "name": "listen/heard", "handler": "listen.listen.heard"},
}

// bootTwo: an instance h of the apps next and listen, made by hand with the `append` op, recovered.
func (w *world) bootTwo(h string) {
	t := w.t
	t.Helper()
	code := func(name string) ([]byte, cid.Cid) {
		b, err := os.ReadFile(filepath.Join(fixture.Root(), "kernel-zig", "test", "call", name+".wasm"))
		if err != nil {
			t.Fatal(err)
		}
		hs, _ := mh.Sum(b, mh.SHA2_256, -1)
		return b, cid.NewCidV1(cid.Raw, hs)
	}
	err := w.p.Job(w.ctx, h, func(wr *pool.Writer) error {
		put := func(v any) cid.Cid {
			r, err := wr.Op("put", v)
			if err != nil || r.Error != "" {
				t.Fatalf("put: %v %s", err, r.Error)
			}
			c, _ := dagcbor.Decode(r.OK)
			return c.(cid.Cid)
		}
		heads := map[string]any{}
		for _, a := range []struct{ app, prog string }{{"next", "main"}, {"listen", "listen"}} {
			b, c := code(a.app)
			if r, err := wr.Op("putblock", map[string]any{"cid": c, "bytes": b}); err != nil || r.Error != "" {
				t.Fatalf("putblock: %v %s", err, r.Error)
			}
			prog := put(map[string]any{"kind": "program", "name": a.app, "app": a.app, "code": map[string]any{"wasm": c}, "inputs": map[string]any{}, "services": []any{}, "description": ""})
			heads[a.app+"/app"] = put(map[string]any{"kind": "app", "name": a.app, "programs": map[string]any{a.prog: prog}})
		}
		g := put(map[string]any{"kind": "genesis", "identity": fixture.Identity, "handle": h, "routes": twoRows, "heads": heads})
		if r, err := wr.Op("image", map[string]any{"image": g, "time": []any{1, 0}}); err != nil || r.Error != "" {
			t.Fatalf("image: %v %s", err, r.Error)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// Two apps of one instance follow one fact, each with its own route: each statement is delivered to
// its route once; each later version reaches each route once, in order (the kernel's taken mark per
// route), however the saves are told.
func TestTwoAppsEachTakeEveryVersionOnce(t *testing.T) {
	eachStore(t, func(t *testing.T, s store.Engine) {
		w := newWorld(t, s)
		w.bootTwo("two")
		w.commit("two", "/ping", nil) // next/ping version 1
		follow := func(path, route string) {
			w.commit("two", path, dagcbor.MustEncode(map[string]any{"source": "two", "fact": "next/ping", "route": route}))
		}
		follow("/follow", "next/heard")
		follow("/listen-follow", "listen/heard")
		w.quiet()
		w.wantVersions("two", "next/heard", "two", "next/ping", 1)
		w.wantVersions("two", "listen/heard", "two", "next/ping", 1)
		// Three more /ping requests, each its own body: the same request again is one thread
		// (kernel-app stage 1), and the test wants three new versions.
		for i := 0; i < 3; i++ {
			w.commit("two", "/ping", []byte(fmt.Sprintf("p%d", i)))
		}
		w.quiet()
		w.wantVersions("two", "next/heard", "two", "next/ping", 4)
		w.wantVersions("two", "listen/heard", "two", "next/ping", 4)
		// A repeat: every save told again from the start of the index (the progress set back), each
		// delivery refused as not newer; nothing more taken.
		n := w.logLen("two")
		w.close()
		if err := s.PutRecords(store.KV{Key: []byte("h" + Name + "\x00p"), Value: binary.BigEndian.AppendUint64(nil, 0)}); err != nil {
			t.Fatal(err)
		}
		w.follower()
		w.quiet()
		if w.logLen("two") != n {
			t.Fatalf("a repeat logged %d entries", w.logLen("two")-n)
		}
		w.wantVersions("two", "next/heard", "two", "next/ping", 4)
		w.wantVersions("two", "listen/heard", "two", "next/ping", 4)
	})
}

// A delivery whose COMMIT recorded its entry but whose handler's due call failed (its write refused)
// is not lost: the due service makes the call again; a newer version saved meanwhile is delivered
// too. Both versions are taken, in order, each once.
func TestNotProcessedThenNewer(t *testing.T) {
	eachStore(t, func(t *testing.T, s store.Engine) {
		w := newWorld(t, s)
		f := w.c.Fund(1)
		if _, err := w.svc.TakeHeaders(w.ctx, w.c.Height()+1, [][]byte{w.c.Mine(f)}); err != nil {
			t.Fatal(err)
		}
		w.boot("ts")
		a := w.c.Spend(f, 0, 900, nil)
		w.submit("ts", a)
		w.wantStatus("ts", a, "pending")
		w.quiet()
		name := chain.TxName(*a.TxID())
		w.s.arm("ts", 1, 1) // the next COMMIT lands, the next write (its handler's due call) fails
		fork := w.c.Height()
		w.mine(a) // version 2
		eventually(t, "the due call's write refused", func() bool {
			w.s.mu.Lock()
			defer w.s.mu.Unlock()
			return w.s.fail == 0
		})
		w.c.Fork(fork) // version 3: reorged out
		if _, err := w.svc.TakeHeaders(w.ctx, fork+1, [][]byte{w.c.Empty(), w.c.Empty()}); err != nil {
			t.Fatal(err)
		}
		w.quiet()
		vs, err := w.svc.Versions(name)
		if err != nil || len(vs) != 3 {
			t.Fatalf("%d %v", len(vs), err)
		}
		w.wantStatus("ts", a, vs[2].Text("status"))
		w.wantVersions("ts", "next/heard", store.ChainSource, name, 3)
	})
}

// A removed instance's work is dropped: its subscription stays in the index (name keys are
// permanent), but a save of its fact asks for a delivery to a handle that is no instance: nothing is
// kept for it and the progress moves on.
func TestRemovedHandleDropped(t *testing.T) {
	eachStore(t, func(t *testing.T, s store.Engine) {
		w := newWorld(t, s)
		f := w.c.Fund(1)
		if _, err := w.svc.TakeHeaders(w.ctx, w.c.Height()+1, [][]byte{w.c.Mine(f)}); err != nil {
			t.Fatal(err)
		}
		w.boot("ts")
		a := w.c.Spend(f, 0, 900, nil)
		w.submit("ts", a)
		w.wantStatus("ts", a, "pending")
		w.quiet()
		w.stop("ts")
		if err := s.DeleteSet("ts"); err != nil {
			t.Fatal(err)
		}
		if err := w.tl.Load().Removed("ts"); err != nil {
			t.Fatal(err)
		}
		before := len(w.pingsOf("ts"))
		w.mine(a)
		w.quiet()
		if got := len(w.pingsOf("ts")); got != before {
			t.Fatal("delivered to a removed instance")
		}
		kept := 0
		if err := s.ScanRecords([]byte("h"+Name+"\x00s"), func(k, v []byte) error { kept++; return nil }); err != nil {
			t.Fatal(err)
		}
		if kept != 0 {
			t.Fatalf("%d numbers kept for a removed instance", kept)
		}
	})
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	end := time.Now().Add(20 * time.Second)
	for !ok() {
		if time.Now().After(end) {
			t.Fatalf("not %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

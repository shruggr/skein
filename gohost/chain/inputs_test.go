package chain

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/kernel"
	"github.com/shruggr/skein/gohost/pool"
	"github.com/shruggr/skein/gohost/store"
)

// lastHeadersEvent: the record of the node's last entry, which must be a `chain/headers` event.
func (v *env) lastHeadersEvent() map[string]any {
	v.t.Helper()
	e := v.tipEntry(node)
	if e["name"] != "chain/headers" {
		v.t.Fatalf("the node's last entry is not a header event: %v", e)
	}
	return v.resolve(e["event"]).(map[string]any)
}

// latestFact: the record of the latest fact of a name at the node (nil: none).
func (v *env) latestFact(name string) map[string]any {
	v.t.Helper()
	fs := v.facts(name)
	if len(fs) == 0 {
		return nil
	}
	rec, _ := fs[len(fs)-1].(map[string]any)["record"].(map[string]any)
	return rec
}

// Headers are events at the node (plan-facts-index step 3): a run taken is one node commit of a
// `chain/headers` event, and the node states each height as `chain/header/<h>` and its tip as
// `chain/tip`, which Tip reads; a known run, an unconnected run and a bad header write nothing; two
// feeds at once leave the node at the longer run's tip.
func TestHeaders(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		v := newEnv(t, e, envOpt{})
		n := v.logLen(node)
		h1 := v.chain.empty()
		tip := v.headers(h1)
		if tip.Height != 1 || tip.Hash == "" {
			t.Fatalf("%+v", tip)
		}
		if v.logLen(node) != n+1 {
			t.Fatal("not one node commit")
		}
		if ev := v.lastHeadersEvent(); ev["kind"] != "headers" || len(ev["raws"].([]any)) != 1 || ev["from"] != nil {
			t.Fatalf("%v", ev)
		}
		if f := v.latestFact("chain/header/0000000001"); f == nil || f["height"] != int64(1) || f["hash"] != tip.Hash {
			t.Fatalf("%v", f)
		}
		if f := v.latestFact("chain/tip"); f == nil || f["height"] != int64(1) || f["hash"] != tip.Hash {
			t.Fatalf("%v", f)
		}
		// The same header again, from its height: known, nothing at the node.
		again, c, err := v.svc.TakeHeaders(context.Background(), 1, [][]byte{h1})
		if err != nil || again.Moved || c.Reply.OK != nil || again != (Tip{Height: 1, Hash: tip.Hash}) {
			t.Fatalf("%+v %+v %v", again, c, err)
		}
		// A run that does not connect; a header that is not one.
		stray := newFakeChain(t)
		stray.prev[0] ^= 0xff
		if _, _, err := v.svc.TakeHeaders(context.Background(), 0, [][]byte{stray.empty()}); !errors.Is(err, ErrUnconnected) {
			t.Fatalf("an unconnected header: %v", err)
		}
		if _, _, err := v.svc.TakeHeaders(context.Background(), 0, [][]byte{h1[:79]}); err == nil || errors.Is(err, ErrUnconnected) {
			t.Fatalf("a short header: %v", err)
		}
		if v.logLen(node) != n+1 {
			t.Fatal("written at the node")
		}
		// Two feeds at once, both from 2: [h2, h3] and [h2 … h5].
		hs := [][]byte{v.chain.empty(), v.chain.empty(), v.chain.empty(), v.chain.empty()}
		var wg sync.WaitGroup
		for _, run := range [][][]byte{hs[:2], hs} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if _, _, err := v.svc.TakeHeaders(context.Background(), 2, run); err != nil {
					t.Error(err)
				}
			}()
		}
		wg.Wait()
		final, err := v.svc.Tip(context.Background())
		if err != nil || final.Height != 5 {
			t.Fatalf("%+v %v", final, err)
		}
		if f := v.latestFact("chain/header/0000000005"); f == nil || f["hash"] != final.Hash {
			t.Fatalf("%v", f)
		}
	})
}

// The node's headers are its own (Pebble, reopened): Tip reads them from its facts, and a BEEF
// proven at that height verifies at the node with no other step.
func TestHeadersReopened(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		dir := t.TempDir()
		st := pebbleStore(t, dir)
		v := newEnv(t, e, envOpt{st: st})
		f := v.chain.fund(1)
		tip := v.headers(v.chain.mine(f))
		v.p.Close()
		if err := st.Close(); err != nil {
			t.Fatal(err)
		}

		st2 := pebbleStore(t, dir)
		t.Cleanup(func() { st2.Close() })
		w := newEnv(t, e, envOpt{st: st2, noBoot: true})
		w.chain = v.chain
		if err := w.p.Recover(context.Background(), node); err != nil {
			t.Fatal(err)
		}
		got, err := w.svc.Tip(context.Background())
		if err != nil || got != (Tip{Height: 1, Hash: tip.Hash}) {
			t.Fatalf("%+v %v", got, err)
		}
		w.instance("ov")
		w.one(w.submit(context.Background(), "ov", "/submit", beefOf(t, w.chain.spend(f, 0, 900))))
	})
}

// A node that holds no header: Tip is the zero Tip and nothing is written.
func TestTipEmpty(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		v := newEnv(t, e, envOpt{})
		n := v.logLen(node)
		tip, err := v.svc.Tip(context.Background())
		if err != nil || tip != (Tip{}) || v.logLen(node) != n {
			t.Fatalf("%+v %v", tip, err)
		}
	})
}

// A proof before its header (plan-facts-index step 4): taken and committed at the node (recorded by
// its root), the watcher hears nothing; after the header run the watcher hears `mined` (the header
// step's); the same proof again changes nothing; a proof for a transaction not held: 404 ERR_PROOF.
func TestProof(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		v := newEnv(t, e, envOpt{})
		v.instance("ov")
		f := v.funded(1)
		t1 := v.chain.spend(f, 0, 900)
		v.one(v.submit(context.Background(), "ov", "/submit", beefOf(t, t1)))
		hdr := v.chain.mine(t1)
		proof := Proof{Txid: t1.TxID().String(), Path: t1.MerklePath.Bytes()}
		n := v.logLen(node)
		before := len(v.sink.emits(t, "chain/watch/ov/next/svc"))
		c, err := v.svc.OfferProof(context.Background(), proof)
		if err != nil || committed(c) == nil {
			t.Fatalf("%v %v", refusal(t, c.Reply), err)
		}
		if v.logLen(node) == n {
			t.Fatal("nothing written at the node")
		}
		if got := len(v.sink.emits(t, "chain/watch/ov/next/svc")); got != before {
			t.Fatalf("%d events after an early proof, %d before", got, before)
		}
		v.headers(hdr)
		evs := v.sink.emits(t, "chain/watch/ov/next/svc")
		if len(evs) != before+1 {
			t.Fatalf("%d events after the header, %d before", len(evs), before)
		}
		rec, _ := dagcbor.Map(evs[len(evs)-1].Message)
		ch := rec["changes"].([]any)[0].(map[string]any)
		if ch["txid"] != t1.TxID().String() || ch["status"] != "mined" || ch["height"] != int64(2) {
			t.Fatalf("%v", ch)
		}
		c, err = v.svc.OfferProof(context.Background(), proof)
		if err != nil || committed(c) == nil {
			t.Fatalf("again: %v %v", refusal(t, c.Reply), err)
		}
		if got := len(v.sink.emits(t, "chain/watch/ov/next/svc")); got != before+1 {
			t.Fatalf("%d events after the same proof again", got)
		}
		other := v.chain.spend(f, 0, 1)
		v.chain.mine(other)
		c, err = v.svc.OfferProof(context.Background(), Proof{Txid: other.TxID().String(), Path: other.MerklePath.Bytes()})
		if err != nil {
			t.Fatal(err)
		}
		v.expectRefused(c.Reply, 404, "ERR_PROOF")
	})
}

// Broadcasts: the unproven transactions a registration records, each with its CID, raw bytes and
// BEEF, after the node's save is durable; a refused registration broadcasts nothing; a failing
// Broadcaster changes nothing at the node; no Broadcaster: logged only.
func TestBroadcast(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		v := newEnv(t, e, envOpt{})
		v.instance("ov")
		f := v.funded(2)
		t1 := v.chain.spend(f, 0, 900)
		t2 := v.chain.spend(t1, 0, 800)
		nodeView := func() []byte {
			vw, err := v.st.View(node)
			if err != nil {
				t.Fatal(err)
			}
			defer vw.Close()
			p, _, err := vw.Pointer("log")
			if err != nil {
				t.Fatal(err)
			}
			return p
		}
		at := nodeView()
		durable := true
		v.bc.during = func(Broadcast) {
			if bytes.Equal(nodeView(), at) {
				durable = false
			}
		}
		v.one(v.submit(context.Background(), "ov", "/submit", beefOf(t, t2)))
		bs := v.bc.all()
		if len(bs) != 2 || !durable {
			t.Fatalf("%d broadcasts, durable %v", len(bs), durable)
		}
		for i, tx := range [][]byte{t1.Bytes(), t2.Bytes()} {
			if !bytes.Equal(bs[i].Raw, tx) || len(bs[i].Beef) == 0 || !bs[i].Tx.Defined() {
				t.Fatalf("broadcast %d: %+v", i, bs[i])
			}
		}
		// Refused: nothing.
		s := v.submit(context.Background(), "ov", "/submit", beefOf(t, v.chain.spend(f, 0, 700)))
		v.expectRefused(s.regs[0].Committed.Reply, 409, "ERR_SPENT")
		if len(v.bc.all()) != 2 {
			t.Fatal("a refused registration broadcast")
		}
		// A failing Broadcaster: the registration stands; the next one commits.
		v.bc.mu.Lock()
		v.bc.during, v.bc.fail = nil, errors.New("network down")
		v.bc.mu.Unlock()
		t3 := v.chain.spend(f, 1, 900)
		v.one(v.submit(context.Background(), "ov", "/submit", beefOf(t, t3)))
		v.one(v.submit(context.Background(), "ov", "/submit", beefOf(t, v.chain.spend(t3, 0, 800))))
		if len(v.facts("chain/tx/"+t3.TxID().String())) == 0 {
			t.Fatal("not held")
		}
		// No Broadcaster at all.
		w := newEnv(t, e, envOpt{noBc: true})
		w.instance("ov")
		g := w.funded(1)
		w.one(w.submit(context.Background(), "ov", "/submit", beefOf(t, w.chain.spend(g, 0, 900))))
	})
}

// A host whose node set has no state: `register` fails naming it; New refuses no node.
func TestNoNode(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		v := newEnv(t, e, envOpt{noBoot: true})
		v.instance("ov")
		ref := v.expectRefused(v.submit(context.Background(), "ov", "/submit", []byte{1}).reply, 500, "ERR_CHECK")
		if !contains(ref["reason"], "the chain node node has no state") {
			t.Fatal(ref)
		}
		seen := v.expectRefused(v.submit(context.Background(), "ov", "/state", nil).reply, 418, "ERR_SEEN")
		if seen["reason"] != "error chain: the chain service failed: chain: the chain node node has no state" {
			t.Fatal(seen)
		}
		if _, err := New(v.p, Config{Network: "regtest"}); err == nil {
			t.Fatal("no node taken")
		}
	})
}

// Cancellation: before the hand-off, nothing is committed; while waiting for the node's turn, the
// ctx error and nothing written; during the instance's check (before the nested view), refused 500.
func TestCancel(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		v := newEnv(t, e, envOpt{})
		v.instance("ov")
		f := v.funded(3)
		n := v.logLen(node)

		ctx, cancel := context.WithCancel(context.Background())
		ctx2, tk := v.svc.Tickets(ctx)
		ho := v.checkWith(ctx2, "ov", beefOf(t, v.chain.spend(f, 0, 900)))
		cancel()
		if regs, err := tk.HandOff(ctx, ho); !ctxRefused(regs, err, context.Canceled) {
			t.Fatalf("%+v %v", regs, err)
		}

		// The node's turn held by another job.
		hold, held := make(chan struct{}), make(chan struct{})
		go v.p.Job(context.Background(), node, func(*pool.Writer) error { close(held); <-hold; return nil })
		<-held
		ctx3, cancel3 := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel3()
		ctx4, tk4 := v.svc.Tickets(ctx3)
		ho = v.checkWith(ctx4, "ov", beefOf(t, v.chain.spend(f, 1, 900)))
		if regs, err := tk4.HandOff(ctx3, ho); !ctxRefused(regs, err, context.DeadlineExceeded) {
			t.Fatalf("%+v %v", regs, err)
		}
		close(hold)

		// Cancelled inside the instance's CHECK, before the node's view.
		ctx5, cancel5 := context.WithCancel(context.Background())
		v.onAnswer = cancel5
		s := v.submit(ctx5, "ov", "/submit", beefOf(t, v.chain.spend(f, 2, 900)))
		v.onAnswer = nil
		v.expectRefused(s.reply, 500, "ERR_CHECK")
		if v.logLen(node) != n {
			t.Fatal("written at the node")
		}
	})
}

// ctxRefused: a hand-off under a ctx that ended committed nothing — the node's job never ran (the
// error), or it ran and refused every frame (each registration's Err).
func ctxRefused(regs []Registration, err, want error) bool {
	if regs == nil {
		return errors.Is(err, want)
	}
	for _, r := range regs {
		if !errors.Is(r.Err, want) || r.Committed.Reply.OK != nil {
			return false
		}
	}
	return err == nil
}

// checkWith: the instance's CHECK under ctx (which carries a ticket table): its hand-off.
func (v *env) checkWith(ctx context.Context, h string, body []byte) dagcbor.Raw {
	v.t.Helper()
	var r kernel.Reply
	if err := v.p.View(ctx, h, func(c *pool.Call) error {
		var err error
		r, err = c.Check(request("/submit", body))
		return err
	}); err != nil {
		v.t.Fatal(err)
	}
	fs, err := dagcbor.Fields(r.OK)
	if err != nil || fs["handoff"] == nil {
		v.t.Fatalf("no hand-off: %v %q", refusal(v.t, r), r.Error)
	}
	return fs["handoff"]
}

// faulty: a store whose node view reads fail while viewFail is set, and whose node pointer-moving
// saves fail with ErrPointerMoved while saveFail > 0.
type faulty struct {
	store.Engine
	mu       sync.Mutex
	viewFail error
	saveFail int
}

func (f *faulty) View(set string) (store.View, error) {
	vw, err := f.Engine.View(set)
	if err != nil || set != node {
		return vw, err
	}
	return &faultyView{View: vw, f: f}, nil
}

func (f *faulty) Writer(set string) (store.Store, error) {
	w, err := f.Engine.Writer(set)
	if err != nil || set != node {
		return w, err
	}
	return &faultyWriter{Store: w, f: f}, nil
}

type faultyView struct {
	store.View
	f *faulty
}

func (v *faultyView) Get(c []byte) ([]byte, bool, error) {
	v.f.mu.Lock()
	err := v.f.viewFail
	v.f.mu.Unlock()
	if err != nil {
		return nil, false, err
	}
	return v.View.Get(c)
}

type faultyWriter struct {
	store.Store
	f      *faulty
	moving bool
}

func (w *faultyWriter) Begin() error { w.moving = false; return w.Store.Begin() }
func (w *faultyWriter) SetPointer(name string, c, expected []byte) error {
	w.moving = true
	return w.Store.SetPointer(name, c, expected)
}
func (w *faultyWriter) Commit() error {
	if w.moving {
		w.moving = false
		w.f.mu.Lock()
		fail := w.f.saveFail > 0
		if fail {
			w.f.saveFail--
		}
		w.f.mu.Unlock()
		if fail {
			w.Store.Rollback()
			return store.ErrPointerMoved
		}
	}
	return w.Store.Commit()
}

// The node failing: a store read failing in the node's view → the instance refused 500 naming it,
// and the next registration works; the node's entry save refused once → the pool's retry commits
// it once.
func TestNodeFails(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		fs := &faulty{Engine: memStore()}
		v := newEnv(t, e, envOpt{st: fs})
		v.instance("ov")
		f := v.funded(2)
		n := v.logLen(node)
		fs.mu.Lock()
		fs.viewFail = errors.New("disk on fire")
		fs.mu.Unlock()
		ref := v.expectRefused(v.submit(context.Background(), "ov", "/submit", beefOf(t, v.chain.spend(f, 0, 900))).reply, 500, "ERR_CHECK")
		if !contains(ref["reason"], "the chain node's check failed") {
			t.Fatal(ref)
		}
		fs.mu.Lock()
		fs.viewFail, fs.saveFail = nil, 1
		fs.mu.Unlock()
		v.one(v.submit(context.Background(), "ov", "/submit", beefOf(t, v.chain.spend(f, 1, 900))))
		if v.logLen(node) != n+1 {
			t.Fatal("not exactly one entry")
		}
	})
}

// A handle holding &, +, %, =, #: the node records exactly that watcher.
func TestEscapedHandle(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		v := newEnv(t, e, envOpt{})
		h := "w&x+y%=#"
		v.instance(h)
		f := v.funded(1)
		s := v.submit(context.Background(), h, "/submit", beefOf(t, v.chain.spend(f, 0, 900)))
		v.one(s)
		ev := s.regs[0].Events
		if len(ev) != 1 || ev[0].Address != "chain/watch/"+h+"/next/svc" {
			t.Fatalf("%+v", ev)
		}
		rec, _ := dagcbor.Map(ev[0].Message)
		if rec["watcher"] != h {
			t.Fatal(rec)
		}
	})
}

// One slot: the nested node view takes none and never waits.
func TestNested(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		v := newEnv(t, e, envOpt{size: 1})
		v.instance("ov")
		f := v.funded(1)
		before := v.p.Stats().Nested
		v.one(v.submit(context.Background(), "ov", "/submit", beefOf(t, v.chain.spend(f, 0, 900))))
		if v.p.Stats().Nested != before+1 {
			t.Fatalf("%+v", v.p.Stats())
		}
	})
}

// overlay-facts step 1: an instance's check reads the node's facts by name through the `chain` import
// ({op: "events"}): the rows of the node's own index on a nested view of the node (no slot, nothing
// written at the node); none before the node holds a header, the latest chain/tip after.
func TestEvents(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		v := newEnv(t, e, envOpt{size: 1})
		v.instance("ov")
		n := v.logLen(node)
		before := v.p.Stats().Nested
		if seen := v.expectRefused(v.submit(context.Background(), "ov", "/state", nil).reply, 418, "ERR_SEEN"); seen["reason"] != "rows 0 -" {
			t.Fatal(seen)
		}
		if v.p.Stats().Nested != before+1 || v.logLen(node) != n {
			t.Fatalf("%+v", v.p.Stats())
		}
		v.headers(v.chain.empty())
		if seen := v.expectRefused(v.submit(context.Background(), "ov", "/state", nil).reply, 418, "ERR_SEEN"); seen["reason"] != "rows 1 chain/tip" {
			t.Fatal(seen)
		}
	})
}

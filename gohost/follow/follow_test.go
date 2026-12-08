package follow

import (
	"context"
	"encoding/binary"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/transaction"

	"github.com/shruggr/skein/gohost/chain"
	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/engine/enginetest"
	"github.com/shruggr/skein/gohost/kernel"
	"github.com/shruggr/skein/gohost/kernelwasm"
	"github.com/shruggr/skein/gohost/pool"
	"github.com/shruggr/skein/gohost/store"
	"github.com/shruggr/skein/gohost/store/mem"
	"github.com/shruggr/skein/gohost/store/pebble"
	"github.com/shruggr/skein/gohost/testsupport/chaintest"
	"github.com/shruggr/skein/gohost/testsupport/fixture"
)

var (
	engOnce sync.Once
	eng     *kernel.Engine
	engErr  error
)

func engine(t testing.TB) *kernel.Engine {
	engOnce.Do(func() { eng, engErr = kernel.NewEngine(enginetest.Backends()[0].New(), kernelwasm.Bytes()) })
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

// world: a pool over s with the chain service, its sink and the chain's fired names to a follower
// (replaceable: a restart), instances of txstatus.
type world struct {
	t       *testing.T
	ctx     context.Context
	s       store.Engine
	svc     *chain.Service
	c       *chaintest.Chain
	p       *pool.Pool
	f       atomic.Pointer[Follower]
	mu      sync.Mutex // ins: written by boot, read by the follower's loop
	ins     []Instance
	stopped sync.Map
	pings   atomic.Int64
	clock   atomic.Int64
	plog    sync.Mutex // pinged: written by the queues' goroutines
	pinged  []string   // "<handle> <fact> <code>" of each ping the host ran, in the order run
}

func newWorld(t *testing.T, s store.Engine) *world {
	w := &world{t: t, ctx: context.Background(), s: s, c: chaintest.New(t)}
	var err error
	w.svc, err = chain.New(chain.Config{Store: s, Network: chain.Regtest, Fired: func(names []string) {
		if f := w.f.Load(); f != nil {
			f.Changed(store.ChainSource, names)
		}
	}})
	if err != nil {
		t.Fatal(err)
	}
	w.p, err = pool.New(pool.Config{Engine: engine(t), Store: s, Chain: w.svc, Size: 4, // a blocked job takes one slot
		Stopped: func(h string) bool { _, ok := w.stopped.Load(h); return ok },
		Notices: func(h string, ns []pool.Notice) {
			if f := w.f.Load(); f != nil {
				f.Notices(h, ns)
			}
		}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if f := w.f.Load(); f != nil {
			f.Close()
		}
		w.p.Close()
	})
	if err := w.svc.Start(w.ctx, w.p.Chain); err != nil {
		t.Fatal(err)
	}
	w.follower()
	return w
}

// follower: a new follower (the old one closed), started.
func (w *world) follower() *Follower {
	if old := w.f.Load(); old != nil {
		old.Close()
	}
	f, err := New(Config{Pool: w.p, Instances: func() ([]Instance, error) {
		w.mu.Lock()
		defer w.mu.Unlock()
		return append([]Instance(nil), w.ins...), nil
	},
		Stopped: func(h string) bool { _, ok := w.stopped.Load(h); return ok }})
	if err != nil {
		w.t.Fatal(err)
	}
	f.onPing = func(h, _ string, at fact, code string, err error) {
		if err == nil {
			w.plog.Lock()
			w.pinged = append(w.pinged, h+" "+at.name+" "+code)
			w.plog.Unlock()
		}
		w.pings.Add(1)
	}
	w.f.Store(f)
	if err := f.Start(); err != nil {
		w.t.Fatal(err)
	}
	return f
}

func (w *world) boot(h string) {
	w.t.Helper()
	src, err := w.s.Writer("boot/" + h)
	if err != nil {
		w.t.Fatal(err)
	}
	if _, err := w.p.Boot(w.ctx, h, src, fixture.TxstatusArgs(w.t, src, h)); err != nil {
		w.t.Fatal(err)
	}
	w.mu.Lock()
	w.ins = append(w.ins, Instance{Handle: h, Apps: []string{"txstatus"}})
	w.mu.Unlock()
}

func (w *world) request(method, path string, body []byte) map[string]any {
	n := w.clock.Add(1)
	return map[string]any{"request": map[string]any{"kind": "request", "payload": map[string]any{"method": method, "path": path, "query": "", "headers": map[string]any{}, "body": body}},
		"time": []any{time.Now().Unix() + n, int64(0)}}
}

// submit: tx's BEEF through h's submit row (CHECK on a view, COMMIT in a job).
func (w *world) submit(h string, tx *transaction.Transaction) {
	w.t.Helper()
	a := w.request("POST", "/txstatus/submit", chaintest.BEEF(w.t, tx))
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

// status: what h recorded of tx (the read row): {submitted, status, height}.
func (w *world) status(h string, tx *transaction.Transaction) map[string]any {
	w.t.Helper()
	var out map[string]any
	if err := w.p.View(w.ctx, h, func(c *pool.Call) error {
		r, err := c.Check(w.request("GET", "/txstatus/tx/"+tx.TxID().String(), nil))
		if err != nil {
			return err
		}
		m, _ := dagcbor.Map(r.OK)
		read, _ := m["read"].(map[string]any)
		ans, _ := read["answer"].(map[string]any)
		body, _ := ans["body"].([]byte)
		v, _ := dagcbor.Decode(body)
		out, _ = v.(map[string]any)
		return nil
	}); err != nil {
		w.t.Fatal(err)
	}
	return out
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

func (w *world) logLen(h string) int64 {
	w.t.Helper()
	var n int64
	if err := w.p.View(w.ctx, h, func(c *pool.Call) error {
		r, err := c.Op("state", nil)
		if err != nil {
			return err
		}
		m, _ := dagcbor.Map(r.OK)
		n, _ = m["cursor"].(int64)
		return nil
	}); err != nil {
		w.t.Fatal(err)
	}
	return n
}

// quiet: the follower has nothing waiting and made no ping for a moment.
func (w *world) quiet() {
	w.t.Helper()
	for last := int64(-1); ; time.Sleep(50 * time.Millisecond) {
		f := w.f.Load()
		f.mu.Lock()
		busy := len(f.queues) > 0 && !allIdle(f)
		f.mu.Unlock()
		n := w.pings.Load()
		if !busy && n == last {
			return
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

// The one follower end to end with the fixture app: a submit's handler states a subscription to its
// transaction's chain fact, which exists already (the submit wrote it): pinged once, the status
// `pending` recorded. The chain's change (mined) pings it again. A restart reads the subscriptions
// and pings each once: refused as not newer, nothing logged. A stopped instance is not pinged; its
// start reads it again and pings.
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
		if got := w.f.Load().Following(store.ChainSource, chain.TxName(*a.TxID())); len(got) != 1 || got[0] != "ts txstatus/status" {
			t.Fatalf("%v", got)
		}
		w.mine(a)
		w.wantStatus("ts", a, "mined")
		w.quiet()

		// A restart: every subscription read, each pinged once; nothing newer: nothing logged.
		n := w.logLen("ts")
		before := w.pings.Load()
		w.follower()
		w.quiet()
		if w.pings.Load() == before || w.logLen("ts") != n {
			t.Fatalf("pings %d → %d, log %d → %d", before, w.pings.Load(), n, w.logLen("ts"))
		}
		if got := w.f.Load().Following(store.ChainSource, chain.TxName(*a.TxID())); len(got) != 1 {
			t.Fatalf("after the restart: %v", got)
		}

		// Stopped: not pinged; started: read again and pinged.
		b := w.c.Spend(f, 1, 900, nil)
		w.submit("ts", b)
		w.wantStatus("ts", b, "pending")
		w.quiet()
		w.stopped.Store("ts", true)
		w.mine(b)
		w.quiet()
		w.stopped.Delete("ts")
		if got := w.status("ts", b); got["status"] != "pending" {
			t.Fatalf("a stopped instance was pinged: %v", got)
		}
		w.f.Load().InstanceStarted("ts")
		w.wantStatus("ts", b, "mined")
	})
}

// The table from notices alone: a subscription stated, re-stated with another route, ended
// (`route: null`); a `failed` notice of the source pings every follower of its facts.
func TestTable(t *testing.T) {
	f, err := New(Config{Pool: &pool.Pool{}, Instances: func() ([]Instance, error) { return nil, nil }})
	if err != nil {
		t.Fatal(err)
	}
	emit := func(name string, route any) pool.Notice {
		return pool.Notice{Op: "emit", V: dagcbor.MustEncode(map[string]any{"address": name, "message": map[string]any{"kind": "event", "event": name, "route": route}, "transport": "fact"})}
	}
	f.Notices("x", []pool.Notice{emit("app/subscription/y/app/fact/1", "app/on")})
	if got := f.Following("y", "app/fact/1"); len(got) != 1 || got[0] != "x app/on" {
		t.Fatalf("%v", got)
	}
	if waiting(f) != 1 {
		t.Fatalf("a new subscription is not pinged once: %v", f.queues)
	}
	f.Notices("x", []pool.Notice{emit("app/subscription/y/app/fact/1", "app/other")})
	if got := f.Following("y", "app/fact/1"); len(got) != 1 || got[0] != "x app/other" {
		t.Fatalf("%v", got)
	}
	f.queues = map[string]*queue{}
	f.Notices("y", []pool.Notice{emit("app/fact/1", nil), emit("app/fact/2", nil)})
	if waiting(f) != 1 {
		t.Fatalf("a change: %v", f.queues)
	}
	f.queues = map[string]*queue{}
	f.Notices("y", []pool.Notice{{Op: "failed"}})
	if waiting(f) != 1 || !f.queues["y"].reread {
		t.Fatalf("a failed notice: %v", f.queues)
	}
	f.Notices("x", []pool.Notice{emit("app/subscription/y/app/fact/1", nil)})
	if got := f.Following("y", "app/fact/1"); len(got) != 0 {
		t.Fatalf("ended: %v", got)
	}
	for _, bad := range []string{"app/subscription/y", "app/subscription//f", "/subscription/y/f", "app/subs/y/f"} {
		if _, ok := Parse(bad); ok {
			t.Fatalf("%q parsed", bad)
		}
	}
}

// The chain instance (handle `chain`) is nobody's source (plan-chain-instance.md section 11, Q-P4):
// the source `chain` is the chain's records, so its own emits and its `failed` notice ping no follower
// of a chain fact; the chain's saves (Changed) still do.
func TestChainInstanceIsNoSource(t *testing.T) {
	f, err := New(Config{Pool: &pool.Pool{}, Instances: func() ([]Instance, error) { return nil, nil }})
	if err != nil {
		t.Fatal(err)
	}
	emit := func(name string) pool.Notice {
		return pool.Notice{Op: "emit", V: dagcbor.MustEncode(map[string]any{"address": name, "message": map[string]any{"kind": "event", "event": name}, "transport": "fact"})}
	}
	f.Notices("x", []pool.Notice{{Op: "emit", V: dagcbor.MustEncode(map[string]any{"address": "app/subscription/chain/chain/tx/1", "message": map[string]any{"kind": "event", "route": "app/on"}, "transport": "fact"})}})
	if got := f.Following(store.ChainSource, "chain/tx/1"); len(got) != 1 || got[0] != "x app/on" {
		t.Fatalf("%v", got)
	}
	f.queues = map[string]*queue{}
	f.Notices(store.ChainSource, []pool.Notice{emit("chain/tx/1")})
	if q := f.queues["x"]; q != nil && len(q.order) > 0 {
		t.Fatalf("the chain instance's emit pinged a follower of the chain's fact: %v", q.order)
	}
	f.Notices(store.ChainSource, []pool.Notice{{Op: "failed"}})
	if q := f.queues["x"]; q != nil && len(q.order) > 0 {
		t.Fatalf("the chain instance's failed notice pinged a follower of the chain's fact: %v", q.order)
	}
	if q := f.queues[store.ChainSource]; q == nil || !q.reread {
		t.Fatal("the chain instance's failed notice did not read its own subscriptions again")
	}
	f.queues = map[string]*queue{}
	f.Changed(store.ChainSource, []string{"chain/tx/1"})
	if q := f.queues["x"]; q == nil || len(q.order) != 1 {
		t.Fatalf("the chain's save did not ping its follower: %v", f.queues)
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
// none is delivered (the blocked one is refused by the pool as stopped, the others dropped), its queue
// is gone; its start reads it again and delivers.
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
		w.stopped.Store("x", true)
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
		fl.InstanceStarted("x")
		for _, tx := range txs {
			w.wantStatus("x", tx, "mined")
		}
	})
}

// G8 (plan-chain-module Q-E): every version of a followed fact is delivered, in order. The first
// delivery takes the latest version (pending); while the instance is stopped the fact moves twice
// (mined, then reorged out); started, it takes the version after the one it took, then the next, each
// its own entry, and nothing is skipped or taken twice.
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

		w.stopped.Store("ts", true)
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
		w.f.Load().InstanceStarted("ts")
		w.wantStatus("ts", a, vs[2].Text("status"))
		w.quiet()

		// The instance's status fact, every version: the chain's versions 1, 2, 3 in order, each with
		// its status; two new entries.
		var rows []any
		if err := w.p.View(w.ctx, "ts", func(c *pool.Call) error {
			r, err := c.Op("events", map[string]any{"name": "txstatus/status/" + a.TxID().String()})
			if err != nil {
				return err
			}
			if r.Error != "" {
				return fmt.Errorf("%s", r.Error)
			}
			v, err := dagcbor.Decode(r.OK)
			rows, _ = v.([]any)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if len(rows) != 3 {
			t.Fatalf("%d versions recorded: %v", len(rows), rows)
		}
		for i, row := range rows {
			rec, _ := row.(map[string]any)["record"].(map[string]any)
			if v, _ := rec["version"].([]byte); len(v) != 8 || binary.BigEndian.Uint64(v) != uint64(i+1) || vs[i].Version != uint64(i+1) || rec["status"] != vs[i].Text("status") {
				t.Fatalf("recorded %d: %v, want version %d %q", i, rec, i+1, vs[i].Text("status"))
			}
		}
		if got := w.logLen("ts"); got != n+2 {
			t.Fatalf("log %d → %d, want two entries", n, got)
		}
	})
}

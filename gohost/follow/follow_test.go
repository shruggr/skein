package follow

import (
	"context"
	"path/filepath"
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
	w.p, err = pool.New(pool.Config{Engine: engine(t), Store: s, Chain: w.svc,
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
	f.onPing = func(string, string, fact, string, error) { w.pings.Add(1) }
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
		busy := len(f.pending) > 0 || f.all || len(f.reread) > 0
		f.mu.Unlock()
		n := w.pings.Load()
		if !busy && n == last {
			return
		}
		last = n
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
	if len(f.pending) != 1 {
		t.Fatalf("a new subscription is not pinged once: %v", f.pending)
	}
	f.Notices("x", []pool.Notice{emit("app/subscription/y/app/fact/1", "app/other")})
	if got := f.Following("y", "app/fact/1"); len(got) != 1 || got[0] != "x app/other" {
		t.Fatalf("%v", got)
	}
	f.pending = map[job]bool{}
	f.Notices("y", []pool.Notice{emit("app/fact/1", nil), emit("app/fact/2", nil)})
	if len(f.pending) != 1 {
		t.Fatalf("a change: %v", f.pending)
	}
	f.pending = map[job]bool{}
	f.Notices("y", []pool.Notice{{Op: "failed"}})
	if len(f.pending) != 1 {
		t.Fatalf("a failed notice: %v", f.pending)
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

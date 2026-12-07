package host

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/engine/enginetest"
	"github.com/shruggr/skein/gohost/front"
	"github.com/shruggr/skein/gohost/pool"
	"github.com/shruggr/skein/gohost/testsupport/chaintest"
)

// hookNote: one notice as the H1 hook saw it; waiting: the front's waiters at that moment (-1: the
// host not known yet, a notice of the start).
type hookNote struct {
	handle, op string
	emit       pool.Emit
	waiting    int
}

// hookRec: a Config.Notices that only records (never blocks, never calls the pool).
type hookRec struct {
	host atomic.Pointer[Host]
	mu   sync.Mutex
	got  []hookNote
}

func (r *hookRec) hook(handle string, ns []pool.Notice) {
	waiting := -1
	if h := r.host.Load(); h != nil {
		waiting = h.Front().Waiting()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, n := range ns {
		x := hookNote{handle: handle, op: n.Op, waiting: waiting}
		if n.Op == "emit" {
			x.emit, _ = pool.DecodeEmit(n.V)
		}
		r.got = append(r.got, x)
	}
}

func (r *hookRec) notes(handle, op, addr string) []hookNote {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []hookNote
	for _, n := range r.got {
		if n.handle == handle && n.op == op && (addr == "" || n.emit.Address == addr) {
			out = append(out, n)
		}
	}
	return out
}

// H1: the hook sees an app instance's `emit` notices in commit order — 30 commits of /ping (the fact
// next/ping) from 10 goroutines: the hook's emits are the instance's event index, place by place, in
// the index's order, strictly ascending.
func TestHookEmitOrder(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		{
			rec := &hookRec{}
			v := newEnv(t, b, opt{notices: rec.hook})
			rec.host.Store(v.h)
			v.app("app", true)
			var wg sync.WaitGroup
			for g := 0; g < 10; g++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for i := 0; i < 3; i++ {
						r, err := v.do(context.Background(), "POST", "/@app/ping", []byte(fmt.Sprintf("%d-%d", g, i)), nil)
						if err != nil || r.status != 200 {
							t.Errorf("ping: %v %v", r, err)
						}
					}
				}()
			}
			wg.Wait()
			got := rec.notes("app", "emit", "next/ping")
			var index []any
			if err := v.h.Pool().View(context.Background(), "app", func(c *pool.Call) error {
				index = okv(t)(c.Op("events", map[string]any{"name": "next/ping"})).([]any)
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if len(got) != 30 || len(index) != 30 {
				t.Fatalf("the hook saw %d emits, the index holds %d; want 30", len(got), len(index))
			}
			for i, x := range index {
				p, ok := placeOf(x.(map[string]any)["place"])
				e := got[i].emit.Place
				if !ok || e == nil || e.S != p.S || e.I != p.I || !e.Thread.Equals(p.Thread) {
					t.Fatalf("emit %d: the hook's place %+v, the index's %+v", i, e, p)
				}
				if i > 0 && e.S <= got[i-1].emit.Place.S {
					t.Fatalf("emit %d: s %d after %d", i, e.S, got[i-1].emit.Place.S)
				}
			}
		}
	})
}

// H1: the stock sinks behave as before, with and without a hook: the wait for a thread's fact (the
// front's sink, design 2d); a submit's subscription pinged (the follower's sink). With a hook: it saw
// the threads' facts (the waiting request's and the /ping's) AFTER the front had taken its waiter
// (Waiting() 0 inside the hook), and the subscription's emit.
func TestHookStockSinks(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		{
			for _, withHook := range []bool{false, true} {
				t.Run(map[bool]string{false: "nohook", true: "hook"}[withHook], func(t *testing.T) {
					rec := &hookRec{}
					o := opt{answerWait: 20 * time.Second}
					if withHook {
						o.notices = rec.hook
					}
					v := newEnv(t, b, o)
					rec.host.Store(v.h)
					v.app("app", true)
					got := make(chan reply, 1)
					go func() { r, _ := v.do(context.Background(), "POST", "/@app/await", nil, nil); got <- r }()
					deadline := time.Now().Add(10 * time.Second)
					for v.h.Front().Waiting() == 0 && time.Now().Before(deadline) {
						time.Sleep(20 * time.Millisecond)
					}
					if r := v.post("/@app/ping", nil); r.status != 200 {
						t.Fatal(r)
					}
					select {
					case r := <-got:
						if m, err := dagcbor.Map(r.body); r.status != 200 || err != nil || m["woke"] == nil {
							t.Fatalf("%s %v", r, m)
						}
					case <-time.After(15 * time.Second):
						t.Fatal("the awaiting request was not answered")
					}
					if withHook {
						var facts []hookNote
						for _, n := range rec.notes("app", "emit", "") {
							if strings.HasPrefix(n.emit.Address, front.ThreadFacts) {
								facts = append(facts, n)
							}
						}
						if len(facts) != 2 || facts[0].waiting != 0 || facts[1].waiting != 0 {
							t.Fatalf("the hook's facts of threads: %+v", facts)
						}
					} else if len(rec.got) != 0 {
						t.Fatal("a hook not set was called")
					}
					// The follower's sink: a submit to the fixture app states a subscription to its
					// transaction's chain fact, which exists: pinged, its status recorded.
					v.txstatus("ts")
					f := v.chain.Fund(1)
					v.headers(v.chain.Mine(f))
					tx := v.chain.Spend(f, 0, 900, nil)
					if r := v.post("/@ts/txstatus/submit", chaintest.BEEF(t, tx)); r.status != 200 {
						t.Fatalf("submit: %s", r)
					}
					v.wantStatus("ts", *tx.TxID(), "pending")
					if withHook && len(rec.notes("ts", "emit", "txstatus/subscription/chain/chain/tx/"+tx.TxID().String())) != 1 {
						t.Fatal("the hook did not see the subscription's emit")
					}
				})
			}
		}
	})
}

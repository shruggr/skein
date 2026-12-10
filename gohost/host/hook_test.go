package host

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shruggr/skein/gohost/engine/enginetest"
	"github.com/shruggr/skein/gohost/follow"
	"github.com/shruggr/skein/gohost/front"
	"github.com/shruggr/skein/gohost/pool"
	"github.com/shruggr/skein/gohost/store"
	"github.com/shruggr/skein/gohost/tell"
	"github.com/shruggr/skein/gohost/testsupport/chaintest"
)

// hookRec: a product's live service given in Config.Services: it records every instance fact it is
// told (never blocks, never calls the pool) and each stop and start.
type hookRec struct {
	mu    sync.Mutex
	got   []store.Fact
	insts []string // "<handle> <running>"
}

func (r *hookRec) service() tell.Service {
	return tell.Service{Name: "product", Patterns: []tell.Pattern{{}}, Handle: func(w *tell.Work) {
		r.mu.Lock()
		r.got = append(r.got, w.Facts...)
		r.mu.Unlock()
		w.Done()
	}, Instance: func(h string, running bool) {
		r.mu.Lock()
		r.insts = append(r.insts, fmt.Sprint(h, " ", running))
		r.mu.Unlock()
	}}
}

// facts: the facts of handle told whose name starts with prefix, in the order told.
func (r *hookRec) facts(handle, prefix string) []store.Fact {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []store.Fact
	for _, f := range r.got {
		if f.Source == handle && strings.HasPrefix(f.Name, prefix) {
			out = append(out, f)
		}
	}
	return out
}

// A product's service (Config.Services) is told an app instance's facts in commit order — 30 commits
// of /ping (the fact next/ping) from 10 goroutines: the facts told are the instance's event index,
// version by version, in the index's order, strictly ascending.
func TestServiceToldInOrder(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		rec := &hookRec{}
		v := newEnv(t, b, opt{services: []tell.Service{rec.service()}})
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
		var index []any
		if err := v.h.Pool().View(context.Background(), "app", func(c *pool.Call) error {
			index = okv(t)(c.Op("events", map[string]any{"name": "next/ping"})).([]any)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		var got []store.Fact
		deadline := time.Now().Add(10 * time.Second)
		for got = rec.facts("app", "next/ping"); len(got) < 30 && time.Now().Before(deadline); got = rec.facts("app", "next/ping") {
			time.Sleep(10 * time.Millisecond)
		}
		if len(got) != 30 || len(index) != 30 {
			t.Fatalf("the service was told %d facts, the index holds %d; want 30", len(got), len(index))
		}
		for i, x := range index {
			p, ok := versionOf(x.(map[string]any)["version"])
			f := got[i]
			if !ok || len(f.Version) != 16 || ordered(f.Version) != p.tick || ordered(f.Version[8:]) != p.i {
				t.Fatalf("fact %d: told %x, the index's version %+v", i, f.Version, p)
			}
			if i > 0 && bytes.Compare(f.Version[:8], got[i-1].Version[:8]) <= 0 {
				t.Fatalf("fact %d: %x after %x", i, f.Version, got[i-1].Version)
			}
		}
		// Stop and start are told by a Go call.
		if err := v.h.StopInstance(context.Background(), "app"); err != nil {
			t.Fatal(err)
		}
		if err := v.h.StartInstance(context.Background(), "app"); err != nil {
			t.Fatal(err)
		}
		rec.mu.Lock()
		insts := fmt.Sprint(rec.insts)
		rec.mu.Unlock()
		if !strings.HasSuffix(insts, "app false app true]") {
			t.Fatalf("told %s", insts)
		}
	})
}

// total: the sum of the counts.
func total(by map[string]int) int {
	n := 0
	for _, k := range by {
		n += k
	}
	return n
}

// lastTick: h's latest step's tick (its latest kernel/step), on a view.
func (v *env) lastTick(h string) int64 {
	v.t.Helper()
	var tick int64
	if err := v.h.Pool().View(context.Background(), h, func(c *pool.Call) error {
		rows, _ := okv(v.t)(c.Op("events", map[string]any{"name": "kernel/step", "latest": true})).([]any)
		if len(rows) != 1 {
			v.t.Fatalf("no step of %s", h)
		}
		ver, _ := rows[0].(map[string]any)["version"].(map[string]any)
		tick, _ = ver["tick"].(int64)
		return nil
	}); err != nil {
		v.t.Fatal(err)
	}
	return tick
}

// ordered: an int64 as a fact's version holds it (big-endian, the sign bit flipped: key order is
// number order).
func ordered(b []byte) int64 { return int64(binary.BigEndian.Uint64(b) ^ 1<<63) }

// The stock services behave the same with and without a product's: the wait for a thread's fact (the
// front's, design 2d: a request waiting on a signing thread the host's answerer answers, D2); a
// submit's subscription delivered (the follower). With a product's service: it is told the threads'
// facts (the waiting request's and its signing thread's) and the subscription's statement.
func TestStockServices(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		for _, withHook := range []bool{false, true} {
			t.Run(map[bool]string{false: "nohook", true: "hook"}[withHook], func(t *testing.T) {
				rec := &hookRec{}
				o := opt{answerWait: 20 * time.Second}
				if withHook {
					o.services = []tell.Service{rec.service()}
				}
				v := newEnv(t, b, o)
				v.waitApp("sg")
				tick := v.lastTick("sg")
				waited(t, v.post("/@sg/fieldsrun-sign", waitFrame))
				if withHook {
					// Every step of both threads (stage S2), each told under kernel/thread/<its thread>:
					// the waiting request's (its commit step, its start, its resumption) and its signing
					// thread's (kernel.sign, the hand-in's commit step, kernel.sign.end).
					since := func() map[string]int {
						by := map[string]int{}
						for _, f := range rec.facts("sg", front.ThreadFacts) {
							if ordered(f.Version[:8]) > tick {
								by[f.Name]++
							}
						}
						return by
					}
					deadline := time.Now().Add(10 * time.Second)
					for total(since()) < 6 && time.Now().Before(deadline) {
						time.Sleep(10 * time.Millisecond)
					}
					if by := since(); len(by) != 2 || total(by) != 6 {
						t.Fatalf("the service's steps of threads: %v", by)
					}
				} else if len(rec.got) != 0 {
					t.Fatal("a service not given was told")
				}
				// The follower: a submit to the fixture app states a subscription to its transaction's
				// chain fact, which exists: delivered, its status recorded.
				v.txstatus("ts")
				f := v.chain.Fund(1)
				v.headers(v.chain.Mine(f))
				tx := v.chain.Spend(f, 0, 900, nil)
				if r := v.post("/@ts/txstatus/submit", chaintest.BEEF(t, tx)); r.status != 200 {
					t.Fatalf("submit: %s", r)
				}
				v.wantStatus("ts", *tx.TxID(), "pending")
				if withHook && len(rec.facts("ts", follow.SubFacts+"chain/chain/tx/"+tx.TxID().String())) != 1 {
					t.Fatal("the service was not told the subscription's statement")
				}
			})
		}
	})
}

// counter: a product's durable service told every instance's facts (any handle, every name) and
// every chain fact: it counts the Works it is told.
type counter struct{ works atomic.Int64 }

func (c *counter) service() tell.Service {
	return tell.Service{Name: "counter", Durable: true, Patterns: []tell.Pattern{{}, {Chain: true}}, Handle: func(w *tell.Work) {
		c.works.Add(1)
		w.Done()
	}}
}

// plan-host-events.md section 11: a rebuild of an instance tells no service anything. Its writes are a
// replay: the store numbers and reports none of them (its facts were told when first saved). A
// durable service told every instance fact and every chain fact is told no Work while a signing
// instance and a following one are rebuilt; their facts read the same before and after; the stored
// progress of every durable service does not move back; their logs do not move, nothing is logged as
// a warning, and the transaction's status stays.
func TestRebuildTellsNothing(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		logs := &logBuf{}
		count := &counter{}
		v := newEnv(t, b, opt{answerWait: 20 * time.Second, log: logs.logger(), services: []tell.Service{count.service()}})
		id := v.signApp("sg")
		if r := v.signedPost("sg", id, "/sign", sigFrame([]byte("d"))); r.status != 200 {
			t.Fatalf("POST /sign: %s", r)
		}
		v.txstatus("ts")
		f := v.chain.Fund(1)
		v.headers(v.chain.Mine(f))
		tx := v.chain.Spend(f, 0, 900, nil)
		if r := v.post("/@ts/txstatus/submit", chaintest.BEEF(t, tx)); r.status != 200 {
			t.Fatalf("submit: %s", r)
		}
		v.wantStatus("ts", *tx.TxID(), "pending")
		v.headers(v.chain.Mine(tx))
		if err := v.h.Chain().OfferProof(context.Background(), *tx.TxID(), tx.MerklePath.Bytes()); err != nil {
			t.Fatal(err)
		}
		v.wantStatus("ts", *tx.TxID(), "mined")
		durable := []string{follow.Name, "sign", "recorder", "counter"}
		settled := func() {
			low := v.h.Store().Low()
			for _, s := range durable {
				until(t, s+"'s progress at Low()", func() bool { return v.h.Tool().Progress(s) >= low })
			}
		}
		// stored: each durable service's progress as the tool stored it (gohost/tell's record
		// `h ‖ name ‖ 0 ‖ 'p'`).
		stored := func() map[string]uint64 {
			out := map[string]uint64{}
			for _, s := range durable {
				val, ok, err := v.h.Store().Record(append(append([]byte{'h'}, s...), 0, 'p'))
				if err != nil {
					t.Fatal(err)
				}
				if ok {
					out[s] = binary.BigEndian.Uint64(val)
				}
			}
			return out
		}
		// facts: every fact key of h and its value, as committed.
		facts := func(h string) string {
			w, err := v.h.Store().View(h)
			if err != nil {
				t.Fatal(err)
			}
			defer w.Close()
			rows, err := w.Keys(store.FactPrefix("", false), []byte{'w'}, 0, false)
			if err != nil {
				t.Fatal(err)
			}
			var out strings.Builder
			for _, r := range rows {
				fmt.Fprintf(&out, "%x=%x\n", r.Key, r.Value)
			}
			return out.String()
		}
		cursor := func(h string) any {
			var c any
			if err := v.h.Pool().View(context.Background(), h, func(cl *pool.Call) error {
				c = okv(t)(cl.Op("state", nil)).(map[string]any)["cursor"]
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			return c
		}
		settled()
		told := count.works.Load()
		if told == 0 {
			t.Fatal("the counting service was told nothing before the rebuild")
		}
		progress := stored()
		before := map[string]any{"sg": cursor("sg"), "ts": cursor("ts")}
		factsBefore := map[string]string{"sg": facts("sg"), "ts": facts("ts")}
		warned := strings.Count(logs.String(), "level=WARN")
		for _, h := range []string{"sg", "ts"} {
			if err := v.h.Pool().Rebuild(context.Background(), h); err != nil {
				t.Fatal(err)
			}
		}
		settled()
		time.Sleep(200 * time.Millisecond)
		if n := count.works.Load() - told; n != 0 {
			t.Fatalf("a rebuild told the counting service %d Works", n)
		}
		for h, c := range before {
			if got := cursor(h); got != c {
				t.Fatalf("%s's log moved after a rebuild: %v → %v", h, c, got)
			}
			if got := facts(h); got != factsBefore[h] {
				t.Fatalf("%s's facts after a rebuild:\n%s\nbefore:\n%s", h, got, factsBefore[h])
			}
		}
		for s, p := range stored() {
			if p < progress[s] {
				t.Fatalf("%s's stored progress moved back: %d → %d", s, progress[s], p)
			}
		}
		if n := strings.Count(logs.String(), "level=WARN"); n != warned {
			t.Fatalf("a rebuild logged warnings:\n%s", logs.String())
		}
		v.wantStatus("ts", *tx.TxID(), "mined")
	})
}

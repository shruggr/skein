package host

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shruggr/skein/gohost/engine/enginetest"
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
		var index []store.FactAt
		if err := v.h.Pool().View(context.Background(), "app", func(s store.View) error {
			index = versionsOf(t, s, "next/ping")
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
			p := version{x.Tick, x.I}
			f := got[i]
			if len(f.Version) != 16 || ordered(f.Version) != p.tick || ordered(f.Version[8:]) != p.i {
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
	if err := v.h.Pool().View(context.Background(), h, func(s store.View) error {
		f, ok, err := store.Latest(s, store.StepFact)
		if err != nil || !ok {
			v.t.Fatalf("no step of %s: %v", h, err)
		}
		tick = f.Tick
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
// front's, design 2d: a request waiting on a signing thread, whose one step asks the wallet); a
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
					// thread's one (kernel.sign: it asked the wallet).
					since := func() map[string]int {
						by := map[string]int{}
						for _, f := range rec.facts("sg", store.ThreadFacts) {
							if ordered(f.Version[:8]) > tick && ordered(f.Version[8:]) == 0 { // a step (a marker sits at a place > 0)
								by[f.Name]++
							}
						}
						return by
					}
					deadline := time.Now().Add(10 * time.Second)
					for total(since()) < 4 && time.Now().Before(deadline) {
						time.Sleep(10 * time.Millisecond)
					}
					if by := since(); len(by) != 2 || total(by) != 4 {
						t.Fatalf("the service's steps of threads: %v", by)
					}
				} else if len(rec.got) != 0 {
					t.Fatal("a service not given was told")
				}
				// Following: a submit to the fixture app states the instance's follow fact of its
				// transaction (the chain app's chain/tx/<txid>), told to the service; the proof restates
				// it and the fixture app's subscription to it is delivered (the follower).
				v.txstatus("ts")
				f := v.chain.Fund(1)
				v.headers(v.chain.Mine(f))
				tx := v.chain.Spend(f, 0, 900, nil)
				if r := v.post("/@ts/txstatus/submit", chaintest.BEEF(t, tx)); r.status != 200 {
					t.Fatalf("submit: %s", r)
				}
				v.wantStatus("ts", *tx.TxID(), followed)
				if withHook && len(rec.facts("ts", store.ChainTxPrefix+tx.TxID().String())) != 1 {
					t.Fatal("the service was not told the follow fact")
				}
				v.headers(v.chain.Mine(tx))
				if err := v.h.Chain().OfferProof(context.Background(), *tx.TxID(), tx.MerklePath.Bytes()); err != nil {
					t.Fatal(err)
				}
				v.wantStatus("ts", *tx.TxID(), proven)
				if withHook && len(rec.facts("ts", store.ChainTxPrefix+tx.TxID().String())) != 2 {
					t.Fatalf("the service was told %d versions of the follow fact, want 2", len(rec.facts("ts", store.ChainTxPrefix+tx.TxID().String())))
				}
			})
		}
	})
}


package deliver

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/transaction"

	"github.com/shruggr/skein/gohost/internal/chaintest"
	"github.com/shruggr/skein/gohost/kernel"
	"github.com/shruggr/skein/gohost/store/pebble"
)

// stopped: a host on Pebble in dir, stopped (Deliverer, pool and store closed) and opened again; the
// second host makes nothing, it starts (Recover every instance and the node, the chain service's
// Start, Resume).
type stopped struct {
	t   *testing.T
	e   *kernel.Engine
	dir string
	ch  *chaintest.Chain
	db  *pebble.Engine
	v   *env
}

func newStopped(t *testing.T, e *kernel.Engine, page int) *stopped {
	s := &stopped{t: t, e: e, dir: t.TempDir(), ch: chaintest.New(t)}
	s.db = pebbleStore(t, s.dir)
	s.v = newEnv(t, e, envOpt{st: s.db, chain: s.ch, page: page})
	return s
}

// restart: stop here and start again on the same store.
func (s *stopped) restart(page int) *env {
	s.t.Helper()
	s.v.close()
	if err := s.db.Close(); err != nil {
		s.t.Fatal(err)
	}
	s.db = pebbleStore(s.t, s.dir)
	db := s.db
	s.t.Cleanup(func() { db.Close() })
	s.v = newEnv(s.t, s.e, envOpt{st: s.db, chain: s.ch, page: page, noBoot: true, start: true})
	return s.v
}

func (s *stopped) registerAll(h string, txs []*transaction.Transaction) {
	for _, tx := range txs {
		s.v.register(h, "/submit", tx)
	}
}

// A stop at each point, then the start delivers exactly the missing events, once each, in order.
func TestStops(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		// Between the node's save and the sink's call: the events are only in the node's index.
		t.Run("before-sink", func(t *testing.T) {
			s := newStopped(t, e, 0)
			s.v.instanceRows("ov", oneRows, true)
			s.v.start()
			txs := s.v.spends(2)
			s.v.noH7.Store(true)
			s.registerAll("ov", txs)
			v := s.restart(0)
			eventually(t, 10*time.Second, "both delivered", func() bool { return len(v.doors("ov", "next/svc")) == 2 })
			v.exactly("ov", "next/svc")
		})
		// Between two rows (Page 1): the first committed, the loop stopped while reading the second.
		t.Run("between-rows", func(t *testing.T) {
			s := newStopped(t, e, 1)
			s.v.instanceRows("ov", oneRows, true)
			txs := s.v.spends(3)
			s.registerAll("ov", txs) // before the start: nothing woken
			var views atomic.Int32
			reached, release := make(chan struct{}), make(chan struct{})
			s.v.f.setView(func(set string) {
				// 1: the pass's routes of the node; 2: page 1; 3: page 1's blocks; 4: page 2.
				if set == node && views.Add(1) == 4 {
					close(reached)
					<-release
				}
			})
			s.v.start()
			<-reached
			closed := make(chan struct{})
			go func() { s.v.current().Close(); close(closed) }()
			time.Sleep(20 * time.Millisecond)
			close(release)
			<-closed
			s.v.f.setView(nil)
			if got := s.v.doors("ov", "next/svc"); len(got) != 1 {
				t.Fatalf("before the stop: %d delivered", len(got))
			}
			v := s.restart(1)
			eventually(t, 10*time.Second, "all three", func() bool { return len(v.doors("ov", "next/svc")) == 3 })
			if !v.settledAll(10 * time.Second) {
				t.Fatal("a loop still runs")
			}
			v.exactly("ov", "next/svc")
			if n := v.current().cost.offers.Load(); n != 2 {
				t.Fatalf("the start offered %d (want the 2 missing)", n)
			}
		})
		// Between the watcher's two saves: its entry (and the marker) saved, its processing not.
		t.Run("between-saves", func(t *testing.T) {
			s := newStopped(t, e, 0)
			s.v.instanceRows("ov", oneRows, true)
			s.v.start()
			tx := s.v.spends(1)[0]
			s.v.f.setSave(failNth("ov", 2, 0, errDisk)) // every processed save of ov fails from here
			evs := s.v.register("ov", "/submit", tx)
			s.v.wait(evs, Delivered) // ERR_APPENDED: the entry is the commit
			s.v.f.setSave(nil)
			v := s.restart(0) // its Recover processes the leftover
			if !v.settledAll(10 * time.Second) {
				t.Fatal("a loop still runs")
			}
			if n := v.current().cost.offers.Load(); n != 0 {
				t.Fatalf("the start offered %d", n)
			}
			v.exactly("ov", "next/svc")
		})
	})
}

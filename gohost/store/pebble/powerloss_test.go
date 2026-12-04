package pebble_test

import (
	"fmt"
	"math/rand/v2"
	"sync"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2/vfs"

	"github.com/shruggr/skein/gohost/store/pebble"
	"github.com/shruggr/skein/gohost/store/storetest"
)

// place: a stream state's position, (entry, save) — save 1 then save 2.
type place struct {
	n    uint64
	kind byte
}

func (p place) before(q place) bool { return p.n < q.n || (p.n == q.n && p.kind < q.kind) }

// A power loss: Pebble's crashable in-memory FS, cloned at random moments while several sets run
// the stream at once, keeping exactly the synced data (0%) or that plus a random 10% of what was
// not synced (as Pebble's own error_test.go does). Each clone, opened: every set's durable pointer
// resolves, everything it reaches is present and hashes to its CID, and it is at or after the last
// save whose Commit had returned before the clone was taken.
func TestPowerLoss(t *testing.T) {
	for _, pct := range []int{0, 10} {
		t.Run(fmt.Sprint(pct, "% of unsynced data kept"), func(t *testing.T) {
			powerLoss(t, pct)
		})
	}
}

func powerLoss(t *testing.T, pct int) {
	fs := vfs.NewCrashableMem()
	e, err := pebble.Open("db", pebble.Options{Node: storetest.Node, FS: fs})
	if err != nil {
		t.Fatal(err)
	}
	const sets, steps = 4, 40
	var mu sync.Mutex
	returned := map[string]place{} // per set: the last save whose Commit returned
	type clone struct {
		fs    *vfs.MemFS
		floor map[string]place
	}
	var clones []clone
	var wg sync.WaitGroup
	errs := make(chan error, sets)
	for i := 0; i < sets; i++ {
		name := fmt.Sprint("inst-", i)
		wg.Add(1)
		go func() {
			defer wg.Done()
			w, err := e.Writer(name)
			if err != nil {
				errs <- err
				return
			}
			s, err := storetest.NewStream(w, w, uint64(i)+7)
			if err != nil {
				errs <- err
				return
			}
			for k := 0; k < steps; k++ {
				_, n, err := s.Prepare()
				if err != nil {
					errs <- err
					return
				}
				if _, err := s.Save1(); err != nil {
					errs <- err
					return
				}
				mu.Lock()
				returned[name] = place{n, '1'}
				mu.Unlock()
				if _, err := s.Save2(n); err != nil {
					errs <- err
					return
				}
				mu.Lock()
				returned[name] = place{n, '2'}
				mu.Unlock()
			}
		}()
	}
	stop := make(chan struct{})
	cloned := make(chan struct{})
	rng := rand.New(rand.NewPCG(uint64(pct)+1, 99))
	go func() {
		defer close(cloned)
		for {
			select {
			case <-stop:
				return
			case <-time.After(time.Duration(rng.IntN(3000)) * time.Microsecond):
			}
			mu.Lock()
			floor := map[string]place{}
			for k, v := range returned {
				floor[k] = v
			}
			mu.Unlock()
			cfg := vfs.CrashCloneCfg{UnsyncedDataPercent: pct}
			if pct > 0 {
				cfg.RNG = rand.New(rand.NewPCG(rng.Uint64(), 3))
			}
			clones = append(clones, clone{fs.CrashClone(cfg), floor})
		}
	}()
	wg.Wait()
	close(stop)
	<-cloned
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	for ci, c := range clones {
		ce, err := pebble.Open("db", pebble.Options{Node: storetest.Node, FS: c.fs})
		if err != nil {
			t.Fatalf("clone %d: open: %v", ci, err)
		}
		for i := 0; i < sets; i++ {
			name := fmt.Sprint("inst-", i)
			v, err := ce.View(name)
			if err != nil {
				t.Fatal(err)
			}
			floor, has := c.floor[name]
			at, err := storetest.At(v)
			if err != nil {
				t.Fatal(err)
			}
			if at == nil {
				if has {
					t.Fatalf("clone %d %s: no state, but save %v had returned", ci, name, floor)
				}
				continue
			}
			st, err := storetest.Verify(v, at)
			if err != nil {
				t.Fatalf("clone %d %s: the state is not consistent: %v", ci, name, err)
			}
			if got := (place{st.N, st.Kind}); has && got.before(floor) {
				t.Fatalf("clone %d %s: state %v is before the returned save %v", ci, name, got, floor)
			}
		}
		ce.Close()
	}
	t.Logf("%d clones checked", len(clones))
	if len(clones) == 0 {
		t.Fatal("no clone was taken")
	}
}

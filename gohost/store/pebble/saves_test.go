package pebble_test

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/cockroachdb/pebble/v2/vfs/errorfs"
	"github.com/ipfs/go-cid"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/store"
	"github.com/shruggr/skein/gohost/store/pebble"
	"github.com/shruggr/skein/gohost/store/storetest"
)

// The save index on Pebble (plan-host-events.md 2.2, 7 S1): what the shared suite cannot show — a
// save whose sync fails, a save held in its sync, and the numbers after a crash.

// linkOf: a fact key's value, a dag-cbor link to a record named by k.
func linkOf(k []byte) []byte {
	c, _ := cid.Cast(storetest.RawCID(append([]byte("record of "), k...)))
	return dagcbor.MustEncode(c)
}

// saveFact: a batch of set moving its pointer (from expected) to a block of body and putting fact
// key fk(name, ver); the block's CID and the commit's answer.
func saveFact(e store.Engine, set string, expected []byte, body, name, ver string) ([]byte, error) {
	k := fk(name, ver)
	return commitSet(e, set, expected, body, [][]byte{k, linkOf(k)})
}

// told: an OnSave function keeping the numbers reported.
type told struct {
	mu sync.Mutex
	n  []uint64
}

func (r *told) add(s store.Save) { r.mu.Lock(); r.n = append(r.n, s.Number); r.mu.Unlock() }
func (r *told) String() string  { r.mu.Lock(); defer r.mu.Unlock(); return fmt.Sprint(r.n) }

func listed(t *testing.T, e store.Engine) string {
	t.Helper()
	var n []uint64
	if err := e.Saves(0, func(s store.Save) error { n = append(n, s.Number); return nil }); err != nil {
		t.Fatal(err)
	}
	return fmt.Sprint(n)
}

// A save whose WAL sync fails is not reported and its number leaves flight (Low moves past it):
// nothing is written after a failed write (the failure is sticky), so the number is a gap.
func TestFailedSyncReportsNothing(t *testing.T) {
	var fail atomic.Bool
	fs := errorfs.Wrap(vfs.NewMem(), errorfs.InjectorFunc(func(op errorfs.Op) error {
		if isWALSync(op) && fail.Load() {
			return errorfs.ErrInjected
		}
		return nil
	}))
	e, err := pebble.Open("db", pebble.Options{FS: fs})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { recover(); e.Close() }() // after a failed WAL sync Pebble may refuse or panic at close
	var r told
	e.OnSave(r.add)
	tip, err := saveFact(e, "a", nil, "one", "x/a", "1")
	if err != nil {
		t.Fatal(err)
	}
	fail.Store(true)
	if _, err := saveFact(e, "a", tip, "two", "x/a", "2"); err == nil {
		t.Fatal("a save whose sync failed returned nil")
	}
	if got := r.String(); got != "[1]" {
		t.Fatalf("reported %s, want [1]: the failed save was reported", got)
	}
	if low := e.Low(); low != 3 {
		t.Fatalf("Low after the failed save 2: %d, want 3 (it left flight)", low)
	}
}

// Two commits in flight, the first held in its WAL sync (the second's sync waits on the same WAL):
// Low stays at the first's number, nothing of either is reported, though Pebble already shows the
// first's entries to a reader (the database as it is: why consumers go by Low, never by the index).
// Released: both reported, Low past both.
func TestLowHeldInSync(t *testing.T) {
	h := newHeldWAL(t)
	var r told
	h.e.OnSave(r.add)
	if _, err := saveFact(h.e, "a", nil, "a one", "a/f", "1"); err != nil {
		t.Fatal(err)
	}
	done := h.held(t, func() error {
		_, err := saveFact(h.e, "b", nil, "b one", "b/f", "1")
		return err
	})
	second := make(chan error, 1)
	go func() {
		_, err := saveFact(h.e, "c", nil, "c one", "c/f", "1")
		second <- err
	}()
	if !h.within(soon, func() bool { return h.e.Low() == 2 && listed(t, h.e) == "[1 2 3]" }) {
		t.Fatalf("while save 2 was held in its sync: Low %d, listed %s; want Low 2 and the held saves visible", h.e.Low(), listed(t, h.e))
	}
	if got := r.String(); got != "[1]" {
		t.Fatalf("reported %s while saves 2 and 3 were held in their sync, want [1]", got)
	}
	h.release()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := <-second; err != nil {
		t.Fatal(err)
	}
	if low := h.e.Low(); low != 4 {
		t.Fatalf("Low after both: %d, want 4", low)
	}
	if got := r.String(); got != "[1 2 3]" && got != "[1 3 2]" {
		t.Fatalf("reported %s, want 1, 2 and 3 once each", got)
	}
}

// A crash (Pebble's crashable filesystem, the synced data kept, as powerloss_test.go): every save
// whose Commit returned is in the index; a save held in its sync when the crash came left no entry;
// the reopened engine continues after the highest number stored.
func TestSavesAfterACrash(t *testing.T) {
	mem := vfs.NewCrashableMem()
	var holding atomic.Bool
	entered, hold := make(chan struct{}, 8), make(chan struct{})
	fs := errorfs.Wrap(mem, errorfs.InjectorFunc(func(op errorfs.Op) error {
		if isWALSync(op) && holding.Load() {
			entered <- struct{}{}
			<-hold
		}
		return nil
	}))
	e, err := pebble.Open("db", pebble.Options{FS: fs})
	if err != nil {
		t.Fatal(err)
	}
	var released sync.Once
	release := func() { released.Do(func() { close(hold) }) }
	defer func() { release(); e.Close() }()
	var tip []byte
	for i := 1; i <= 4; i++ {
		if i%2 == 0 {
			if err := e.ChainCommit(store.ChainPart{Puts: []store.KV{{Key: fk(fmt.Sprint("chain/f", i), "1"), Value: linkOf(nil)}}}); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if tip, err = saveFact(e, "a", tip, fmt.Sprint("step ", i), "a/f", fmt.Sprint(i)); err != nil {
			t.Fatal(err)
		}
	}
	holding.Store(true)
	done := make(chan error, 1)
	go func() { _, err := saveFact(e, "a", tip, "step 5", "a/f", "5"); done <- err }()
	select {
	case <-entered:
	case err := <-done:
		t.Fatalf("save 5 returned before its sync: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("save 5 never reached its sync")
	}
	crashed := mem.CrashClone(vfs.CrashCloneCfg{UnsyncedDataPercent: 0})
	holding.Store(false)
	release()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got := listed(t, e); got != "[1 2 3 4 5]" {
		t.Fatalf("the engine that did not crash lists %s", got)
	}
	ce, err := pebble.Open("db", pebble.Options{FS: crashed})
	if err != nil {
		t.Fatal(err)
	}
	defer ce.Close()
	if got := listed(t, ce); got != "[1 2 3 4]" {
		t.Fatalf("after the crash the index lists %s, want [1 2 3 4] (save 5 was not synced)", got)
	}
	if low := ce.Low(); low != 5 {
		t.Fatalf("Low after the crash: %d, want 5", low)
	}
	var r told
	ce.OnSave(r.add)
	if err := ce.ChainCommit(store.ChainPart{Puts: []store.KV{{Key: fk("chain/after", "1"), Value: linkOf(nil)}}}); err != nil {
		t.Fatal(err)
	}
	if got := r.String(); got != "[5]" {
		t.Fatalf("the first save after the crash reported %s, want [5]", got)
	}
}

// The save index's tags are no host records'.
func TestSaveIndexTagsAreNoRecords(t *testing.T) {
	for _, k := range [][]byte{{'n'}, {'n', 0, 0, 0, 0, 0, 0, 0, 1}, {'w'}, {'w', 'k', 0, 'a'}} {
		if err := store.CheckRecordKey(k); !errors.Is(err, store.ErrNotRecord) {
			t.Fatalf("CheckRecordKey %q: %v, want ErrNotRecord", k, err)
		}
	}
}

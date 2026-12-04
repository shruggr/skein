package pebble_test

import (
	"bytes"
	"errors"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/cockroachdb/pebble/v2/vfs/errorfs"

	"github.com/shruggr/skein/gohost/store"
	"github.com/shruggr/skein/gohost/store/pebble"
	"github.com/shruggr/skein/gohost/store/storetest"
)

func openDir(dir string) (store.Engine, error) {
	return pebble.Open(dir, pebble.Options{Node: storetest.Node})
}

var engine = storetest.Engine{
	New: func(t testing.TB) store.Engine {
		e, err := openDir(filepath.Join(t.TempDir(), "db"))
		if err != nil {
			t.Fatal(err)
		}
		return e
	},
	Persistent: true,
	Dir:        func(t testing.TB) string { return filepath.Join(t.TempDir(), "db") },
	OpenDir:    openDir,
}

func TestConformance(t *testing.T) { storetest.Run(t, engine) }

func TestConcurrent(t *testing.T) { storetest.RunConcurrent(t, engine) }

// TestStoreCrashChild: the crash test's child; skipped otherwise.
func TestStoreCrashChild(t *testing.T) { storetest.CrashChild(t, openDir) }

func TestCrash(t *testing.T) {
	n := 60
	if testing.Short() {
		n = 10
	}
	storetest.Crash(t, engine, n)
}

func TestOpenTime(t *testing.T) { storetest.OpenTime(t, engine) }

// A second open of one directory is refused (Pebble's lock on LOCK).
func TestSecondOpenRefused(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "db")
	e, err := openDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	if e2, err := openDir(dir); err == nil {
		e2.Close()
		t.Fatal("a second open of the same database succeeded")
	}
}

func TestNodeHandleRequired(t *testing.T) {
	if _, err := pebble.Open(filepath.Join(t.TempDir(), "db"), pebble.Options{}); !errors.Is(err, store.ErrBadName) {
		t.Fatalf("an open with no node handle: %v", err)
	}
}

// walSyncs: Pebble's own errorfs wrapper, counting syncs of WAL files (and, when gate is set,
// holding each one until gate is closed).
type walSyncs struct {
	n    chan struct{}
	gate chan chan struct{}
}

func isWALSync(op errorfs.Op) bool {
	switch op.Kind {
	case errorfs.OpFileSync, errorfs.OpFileSyncData, errorfs.OpFileSyncTo:
		return strings.HasSuffix(op.Path, ".log")
	}
	return false
}

func syncCounting(t *testing.T) (*pebble.Engine, *atomic.Int64, func()) {
	t.Helper()
	var n atomic.Int64
	fs := errorfs.Wrap(vfs.NewMem(), errorfs.InjectorFunc(func(op errorfs.Op) error {
		if isWALSync(op) {
			n.Add(1)
		}
		return nil
	}))
	e, err := pebble.Open("db", pebble.Options{Node: storetest.Node, FS: fs})
	if err != nil {
		t.Fatal(err)
	}
	return e, &n, func() { e.Close() }
}

// Synced only when a pointer moves (and records always).
func TestSyncWhenAPointerMoves(t *testing.T) {
	e, n, done := syncCounting(t)
	defer done()
	w, _ := e.Writer("a")
	step := func(what string, f func() error, wantSync bool) {
		t.Helper()
		before := n.Load()
		if err := f(); err != nil {
			t.Fatal(err)
		}
		if got := n.Load() - before; (got > 0) != wantSync {
			t.Fatalf("%s: %d WAL syncs, want sync %v", what, got, wantSync)
		}
	}
	b := []byte("a block")
	step("a put outside a batch", func() error { return w.Put(storetest.RawCID(b), b) }, false)
	step("a batch without a pointer", func() error {
		w.Begin()
		c := []byte("in a batch")
		w.Put(storetest.RawCID(c), c)
		return w.Commit()
	}, false)
	step("a batch moving a pointer", func() error {
		w.Begin()
		w.SetPointer(storetest.Pointer, storetest.RawCID(b), nil)
		return w.Commit()
	}, true)
	step("PutRecords", func() error {
		return e.PutRecords(store.KV{Key: store.InstanceKey("a"), Value: []byte("x")})
	}, true)
	step("a refused move", func() error {
		w.Begin()
		w.SetPointer(storetest.Pointer, storetest.RawCID(b), nil)
		if err := w.Commit(); !errors.Is(err, store.ErrPointerMoved) {
			return err
		}
		return nil
	}, false)
}

// The snapshot under the commit lock (plan-facts-index R-b): while the WAL sync of a pointer move is
// held, Pebble already shows the new value to plain reads, but a view whose snapshot was taken before
// stays at the previous value, and a view's first read waits for the Sync and then reads the new one:
// no view sees a write whose Sync has not returned.
func TestViewsNeverSeeAnUnsyncedMove(t *testing.T) {
	hold := make(chan struct{})
	entered := make(chan struct{}, 64)
	var holding atomic.Bool
	fs := errorfs.Wrap(vfs.NewMem(), errorfs.InjectorFunc(func(op errorfs.Op) error {
		if isWALSync(op) && holding.Load() {
			entered <- struct{}{}
			<-hold
		}
		return nil
	}))
	e, err := pebble.Open("db", pebble.Options{Node: storetest.Node, FS: fs})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	w, _ := e.Writer("a")
	s1, s2 := []byte("tip one"), []byte("tip two")
	c1, c2 := storetest.RawCID(s1), storetest.RawCID(s2)
	w.Begin()
	w.Put(c1, s1)
	w.SetPointer(storetest.Pointer, c1, nil)
	if err := w.Commit(); err != nil {
		t.Fatal(err)
	}
	before, _ := e.View("a")
	defer before.Close()
	if p, _ := storetest.At(before); !bytes.Equal(p, c1) { // its snapshot taken now
		t.Fatalf("a view before the move reads %x, want %x", p, c1)
	}
	holding.Store(true)
	done := make(chan error, 1)
	go func() {
		w.Begin()
		w.Put(c2, s2)
		w.SetPointer(storetest.Pointer, c2, c1)
		done <- w.Commit()
	}()
	<-entered // the move's WAL sync is in progress and held
	other, _ := e.Writer("a")
	seen := false
	for i := 0; i < 1000 && !seen; i++ { // Pebble shows the new value to plain reads before the fsync
		p, _, _ := other.Pointer(storetest.Pointer)
		seen = bytes.Equal(p, c2)
	}
	t.Logf("a plain read saw the new pointer before its fsync: %v", seen)
	if p, _ := storetest.At(before); !bytes.Equal(p, c1) {
		t.Fatalf("a view whose snapshot came before the move reads %x, want %x", p, c1)
	}
	during, _ := e.View("a")
	defer during.Close()
	read := make(chan []byte, 1)
	go func() { p, _ := storetest.At(during); read <- p }()
	select {
	case p := <-read:
		t.Fatalf("a view's first read returned %x while the move's sync was held", p)
	case <-time.After(100 * time.Millisecond):
	}
	holding.Store(false)
	close(hold)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if p := <-read; !bytes.Equal(p, c2) {
		t.Fatalf("the view's first read, after the sync, is %x, want %x", p, c2)
	}
	if p, _ := storetest.At(before); !bytes.Equal(p, c1) {
		t.Fatalf("after the sync the earlier view reads %x, want %x (its snapshot)", p, c1)
	}
}

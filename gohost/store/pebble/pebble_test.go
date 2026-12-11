package pebble_test

import (
	"errors"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/cockroachdb/pebble/v2/vfs/errorfs"

	"github.com/shruggr/skein/gohost/store"
	"github.com/shruggr/skein/gohost/store/pebble"
	"github.com/shruggr/skein/gohost/store/storetest"
)

func openDir(dir string) (store.Engine, error) {
	return pebble.Open(dir, pebble.Options{})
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
	e, err := pebble.Open("db", pebble.Options{FS: fs})
	if err != nil {
		t.Fatal(err)
	}
	return e, &n, func() { e.Close() }
}

// Synced only when a key changes (and records always).
func TestSyncWhenAKeyChanges(t *testing.T) {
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
	step("a batch without a key", func() error {
		w.Begin()
		c := []byte("in a batch")
		w.Put(storetest.RawCID(c), c)
		return w.Commit()
	}, false)
	step("a batch changing a key", func() error {
		w.Begin()
		storetest.MoveTip(w, storetest.StreamTip, storetest.RawCID(b), storetest.Tip{})
		return w.Commit()
	}, true)
	step("PutRecords", func() error {
		return e.PutRecords(store.KV{Key: storetest.RecordKey("a"), Value: []byte("x")})
	}, true)
	step("a refused write (its own read changed)", func() error {
		w.Begin()
		if err := storetest.MoveTip(w, storetest.StreamTip, storetest.RawCID(b), storetest.Tip{}); err != nil { // stale: moved above
			return err
		}
		if err := w.Commit(); !errors.Is(err, store.ErrRefused) {
			return err
		}
		return nil
	}, false)
}

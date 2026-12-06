package pebble_test

import (
	"bytes"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/cockroachdb/pebble/v2/vfs/errorfs"

	"github.com/shruggr/skein/gohost/store"
	"github.com/shruggr/skein/gohost/store/pebble"
	"github.com/shruggr/skein/gohost/store/storetest"
)

// A batch carrying a chain part is always synced, even with no pointer move and no key change
// (plan-chain-slice-go.md A3); a refused one is not.
func TestChainPartIsSynced(t *testing.T) {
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
	part := store.ChainPart{Puts: []store.KV{{Key: []byte("k"), Value: []byte("1")}}}
	step("a batch with a block and a chain part", func() error {
		w.Begin()
		c := []byte("in a batch")
		w.Put(storetest.RawCID(c), c)
		w.(store.Conditional).Chain(part)
		return w.Commit()
	}, true)
	step("ChainCommit", func() error { return e.ChainCommit(part) }, true)
	step("a refused chain part", func() error {
		w.Begin()
		w.(store.Conditional).Chain(store.ChainPart{Conds: []store.Cond{{Key: []byte("k"), Absent: true}}})
		if err := w.Commit(); err == nil {
			return errNotRefused
		}
		return nil
	}, false)
}

type refusalErr string

func (e refusalErr) Error() string { return string(e) }

const errNotRefused = refusalErr("not refused")

// The chain area's reader guard (A6): while the WAL sync of a chain write is held, a chain view
// whose snapshot came before stays at the old value, and a chain view's first read waits for the
// Sync: no chain view sees a chain write whose Sync has not returned. A write to another chain key,
// and a chain view, do not wait on a held claim's key lock either way: the second claim of the SAME
// key waits, then is refused.
func TestChainViewsNeverSeeAnUnsyncedWrite(t *testing.T) {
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
	k := []byte("out/1")
	if err := e.ChainCommit(store.ChainPart{Puts: []store.KV{{Key: k, Value: []byte("one")}}}); err != nil {
		t.Fatal(err)
	}
	read := func(v store.View) []byte {
		x, _, err := v.Key(k)
		if err != nil {
			t.Error(err)
		}
		return x
	}
	before, _ := e.ChainView()
	defer before.Close()
	if x := read(before); !bytes.Equal(x, []byte("one")) {
		t.Fatalf("before: %q", x)
	}
	holding.Store(true)
	done := make(chan error, 1)
	go func() {
		w, _ := e.Writer("a")
		w.Begin()
		w.SetPointer(storetest.Pointer, storetest.RawCID([]byte("tip")), nil)
		w.(store.Conditional).Chain(store.ChainPart{Conds: []store.Cond{{Key: k, Want: []byte("one")}},
			Puts: []store.KV{{Key: k, Value: []byte("two")}}})
		done <- w.Commit()
	}()
	<-entered // the claim's WAL sync is in progress and held
	if x := read(before); !bytes.Equal(x, []byte("one")) {
		t.Fatalf("a chain view whose snapshot came before reads %q", x)
	}
	second := make(chan error, 1)
	go func() { // the same key, relying on the old value: waits for the held claim, then refused
		second <- e.ChainCommit(store.ChainPart{Conds: []store.Cond{{Key: k, Want: []byte("one")}},
			Puts: []store.KV{{Key: k, Value: []byte("three")}}})
	}()
	during, _ := e.ChainView()
	defer during.Close()
	got := make(chan []byte, 1)
	go func() { got <- read(during) }()
	select {
	case x := <-got:
		t.Fatalf("a chain view's first read returned %q while the write's sync was held", x)
	case err := <-second:
		t.Fatalf("a second claim of the held key returned %v while the first's sync was held", err)
	case <-time.After(100 * time.Millisecond):
	}
	holding.Store(false)
	close(hold)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if x := <-got; !bytes.Equal(x, []byte("two")) {
		t.Fatalf("the chain view's first read after the sync: %q", x)
	}
	if err := <-second; err == nil {
		t.Fatal("the second claim of one key was not refused")
	}
	if x := read(before); !bytes.Equal(x, []byte("one")) {
		t.Fatalf("after the sync the earlier chain view reads %q (its snapshot)", x)
	}
}

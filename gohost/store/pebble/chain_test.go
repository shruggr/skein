package pebble_test

import (
	"testing"

	"github.com/shruggr/skein/gohost/store"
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

package sqlite_test

import (
	"path/filepath"
	"testing"

	"github.com/shruggr/skein/host-go/store"
	"github.com/shruggr/skein/host-go/store/storetest"
)

var engine = storetest.Engine{
	Spec:       func(t testing.TB) string { return "sqlite:" + filepath.Join(t.TempDir(), "store.sqlite") },
	Persistent: true,
}

func TestConformance(t *testing.T) { storetest.Run(t, engine) }

// TestStoreCrashChild: the crash test's child (storetest.CrashChild); skipped otherwise.
func TestStoreCrashChild(t *testing.T) { storetest.CrashChild(t) }

func TestCrash(t *testing.T) {
	n := 60
	if testing.Short() {
		n = 10
	}
	storetest.Crash(t, engine, n)
}

func TestOpenTime(t *testing.T) {
	large := ""
	if !testing.Short() {
		large = "sqlite:" + filepath.Join(storetest.GenDir(t), "large-sqlite", "store.sqlite")
	}
	storetest.OpenTime(t, engine, large)
}

func TestChainSet(t *testing.T) {
	if store.ChainSet != "host/chain" {
		t.Fatal("store.ChainSet moved: change this package's chainSet with it")
	}
}

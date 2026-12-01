package index_test

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/shruggr/skein/host-go/index"
	"github.com/shruggr/skein/host-go/store"
	"github.com/shruggr/skein/host-go/store/storetest"
)

// R-index beside the vectors (vectors_test.go compares Threads/History with the TypeScript reader over every kept
// home): an origin that is no chain is ErrNotFound, as chains.history throws NotFound; every thread's history
// starts with its origin.
func TestThreadsHistory(t *testing.T) {
	root := storetest.Root(t)
	h := home{"store/first-cut-1", filepath.Join(root, "testdata", "store", "first-cut-1")}
	src, err := store.Open("sqlite:" + storeCopy(t, h))
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	s, err := src.Set("ov", true)
	if err != nil {
		t.Fatal(err)
	}
	r := index.Open(s)
	threads, err := r.Threads()
	if err != nil || len(threads) == 0 {
		t.Fatalf("threads: %v %d", err, len(threads))
	}
	for _, o := range threads {
		hist, err := r.History(o)
		if err != nil || string(hist[0]) != string(o) {
			t.Fatalf("history of %x: %v", o, err)
		}
	}
	if _, err := r.History(append([]byte{0x01, 0x71, 0x12, 0x20}, make([]byte, 32)...)); !errors.Is(err, index.ErrNotFound) {
		t.Fatalf("no chain: %v", err)
	}
}

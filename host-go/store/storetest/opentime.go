package storetest

import (
	"fmt"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/shruggr/skein/host-go/store"
)

// David's requirement (b), 2026-11-30: "we don't end up with long locks rebuilding our data on
// restart." Measured per engine: the open, the first read and the first commit, after a clean stop
// and after a SIGKILL mid-write, on a small set and on a large one. The test fails when the open plus
// the first read and the first commit on the large set takes longer than OpenBound.

// OpenBound: generous on purpose. Rebuilding or re-indexing the large set (~360 MB, 300,000 blocks)
// would take about as long as writing it did (tens of seconds on this machine; logged by the
// generation); a normal open is milliseconds. Five seconds leaves room for a slow disk and a cold
// cache while still failing on anything that walks the data.
const OpenBound = 5 * time.Second

// LargeBlocks: the large set's size (sizes 512..1919 bytes, ~360 MB of block bytes).
const LargeBlocks = 300_000

type timing struct{ open, read, commit time.Duration }

func (x timing) total() time.Duration { return x.open + x.read + x.commit }

func (x timing) String() string {
	return fmt.Sprintf("open %v, first read +%v, first commit +%v (total %v)", x.open.Round(time.Microsecond), x.read.Round(time.Microsecond), x.commit.Round(time.Microsecond), x.total().Round(time.Microsecond))
}

// timeOpen: open the engine, read `probe` through set `name`, commit one block and a pointer.
func timeOpen(t testing.TB, spec, name string, probe []byte) timing {
	t.Helper()
	var x timing
	t0 := time.Now()
	e, err := store.Open(spec)
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	s, err := e.Set(name, false)
	if err != nil {
		t.Fatal(err)
	}
	x.open = time.Since(t0)
	t1 := time.Now()
	if _, ok, err := s.Get(probe); err != nil || !ok {
		t.Fatalf("the first read: %v %v", ok, err)
	}
	x.read = time.Since(t1)
	t2 := time.Now()
	b := []byte(fmt.Sprint("first commit ", time.Now().UnixNano()))
	must(t, s.Begin())
	must(t, s.Put(RawCID(b), b))
	must(t, s.SetPointer("first", RawCID(b)))
	must(t, s.Commit())
	x.commit = time.Since(t2)
	return x
}

func size(spec string) string {
	_, path, _ := strings.Cut(spec, ":")
	var n int64
	filepath.WalkDir(filepath.Dir(path), func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.HasPrefix(p, path) {
			if i, err := d.Info(); err == nil {
				n += i.Size()
			}
		}
		return nil
	})
	return fmt.Sprintf("%.1f MB on disk", float64(n)/1e6)
}

// OpenTime: requirement (b) on one engine. large: the spec of a large store kept between runs (made
// on the first run); "" skips the large set.
func OpenTime(t *testing.T, eng Engine, large string) {
	if !eng.Persistent {
		t.Skip("not persistent")
	}
	t.Run("small", func(t *testing.T) {
		spec := eng.Spec(t)
		e, err := store.Open(spec)
		must(t, err)
		s, err := e.Set("crash", false)
		must(t, err)
		w, err := newWriter(s, 1)
		must(t, err)
		for i := 0; i < 200; i++ {
			nodes, sc, err := w.prepare()
			must(t, err)
			must(t, w.commit(nodes, sc))
		}
		probe := w.state
		must(t, e.Close())
		clean := timeOpen(t, spec, "crash", probe)
		child(t, spec, "bulk", "crash", 2, 300*time.Millisecond)
		killed := timeOpen(t, spec, "crash", probe)
		t.Logf("small (200 steps, %s): clean: %v; after SIGKILL mid-write: %v", size(spec), clean, killed)
	})
	if large == "" {
		return
	}
	t.Run("large", func(t *testing.T) {
		probe := generate(t, large)
		clean := timeOpen(t, large, "large", probe)
		child(t, large, "bulk", "large", uint64(time.Now().UnixNano()), time.Second)
		killed := timeOpen(t, large, "large", probe)
		again := timeOpen(t, large, "large", probe)
		t.Logf("large (%d blocks, %s): clean: %v; after SIGKILL mid-write: %v; the next clean open: %v", LargeBlocks, size(large), clean, killed, again)
		for _, x := range []timing{clean, killed, again} {
			if x.total() > OpenBound {
				t.Errorf("the large set took %v to open, read and commit (bound %v): an open that scales with the store", x.total(), OpenBound)
			}
		}
	})
}

// generate: the large set (once; kept), its probe block's CID.
func generate(t *testing.T, spec string) []byte {
	e, err := store.Open(spec)
	must(t, err)
	defer e.Close()
	s, err := e.Set("large", false)
	must(t, err)
	if p, ok, err := s.Pointer("probe"); err == nil && ok {
		if g, ok, _ := s.Pointer("generated"); ok && string(g) == fmt.Sprint(LargeBlocks) {
			return p
		}
	}
	t0 := time.Now()
	rng := rand.New(rand.NewPCG(42, 42))
	var probe []byte
	for i := 0; i < LargeBlocks; {
		must(t, s.Begin())
		for k := 0; k < 2000 && i < LargeBlocks; k, i = k+1, i+1 {
			b := make([]byte, 512+rng.IntN(1408))
			for j := range b {
				b[j] = byte(rng.Uint32())
			}
			c := RawCID(b)
			must(t, s.Put(c, b))
			if i == LargeBlocks/2 {
				probe = c
			}
		}
		must(t, s.SetPointer("gen", []byte(fmt.Sprint(i))))
		must(t, s.Commit())
	}
	must(t, s.SetPointer("probe", probe))
	must(t, s.SetPointer("generated", []byte(fmt.Sprint(LargeBlocks))))
	t.Logf("generated the large set: %d blocks in %v (%s)", LargeBlocks, time.Since(t0).Round(time.Millisecond), size(spec))
	return probe
}

// Root: the module's directory (host-go), from a package directory under it.
func Root(t testing.TB) string {
	t.Helper()
	dir, err := os.Getwd()
	must(t, err)
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		up := filepath.Dir(dir)
		if up == dir {
			t.Fatal("no go.mod above the test")
		}
		dir = up
	}
}

// GenDir: host-go/testdata/gen (made): what the tests generate and keep, not committed.
func GenDir(t testing.TB) string {
	t.Helper()
	g := filepath.Join(Root(t), "testdata", "gen")
	must(t, os.MkdirAll(g, 0o755))
	return g
}

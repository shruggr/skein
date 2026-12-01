package storetest

import (
	"fmt"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/shruggr/skein/gohost/store"
)

// David's requirement, 2026-11-30: "we don't end up with long locks rebuilding our data on
// restart." Measured: the open, the first read and the first commit, after a clean stop and after a
// SIGKILL mid-write, on a small set and (with STORETEST_LARGE=1) on a large one. The test fails when
// open + first read + first commit on the large set takes longer than OpenBound.

// OpenBound: generous on purpose. Rebuilding or re-indexing the large set would take about as long
// as writing it did (tens of seconds); a normal open is milliseconds.
const OpenBound = 5 * time.Second

// LargeBlocks: the large set's size (sizes 512..1919 bytes, ~360 MB of block bytes).
const LargeBlocks = 300_000

// EnvLarge: set to 1 to run the large set (not part of the -race run).
const EnvLarge = "STORETEST_LARGE"

type timing struct{ open, read, commit time.Duration }

func (x timing) total() time.Duration { return x.open + x.read + x.commit }

func (x timing) String() string {
	return fmt.Sprintf("open %v, first read +%v, first commit +%v (total %v)", x.open.Round(time.Microsecond), x.read.Round(time.Microsecond), x.commit.Round(time.Microsecond), x.total().Round(time.Microsecond))
}

// timeOpen: open the engine, read `probe` through a view of `name`, commit one block and a pointer.
func timeOpen(t testing.TB, eng Engine, dir, name string, probe []byte) timing {
	t.Helper()
	var x timing
	t0 := time.Now()
	e, err := eng.OpenDir(dir)
	must(t, err)
	defer e.Close()
	x.open = time.Since(t0)
	t1 := time.Now()
	v, err := e.View(name)
	must(t, err)
	if _, ok, err := v.Get(probe); err != nil || !ok {
		t.Fatalf("the first read: %v %v", ok, err)
	}
	x.read = time.Since(t1)
	t2 := time.Now()
	w, err := e.Writer(name)
	must(t, err)
	b := []byte(fmt.Sprint("first commit ", time.Now().UnixNano()))
	prev, _, err := w.Pointer("first")
	must(t, err)
	must(t, move(w, "first", RawCID(b), prev, b))
	x.commit = time.Since(t2)
	return x
}

func size(dir string) string {
	var n int64
	filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			if i, err := d.Info(); err == nil {
				n += i.Size()
			}
		}
		return nil
	})
	return fmt.Sprintf("%.1f MB on disk", float64(n)/1e6)
}

// OpenTime: the small set always; the large set with STORETEST_LARGE=1 (kept between runs in
// gohost/testdata/gen/, which the repository ignores).
func OpenTime(t *testing.T, eng Engine) {
	if !eng.Persistent {
		t.Skip("not persistent")
	}
	t.Run("small", func(t *testing.T) {
		dir := eng.Dir(t)
		e, err := eng.OpenDir(dir)
		must(t, err)
		w, err := e.Writer("crash")
		must(t, err)
		s, err := NewStream(w, w, 1)
		must(t, err)
		for i := 0; i < 200; i++ {
			must(t, s.Step())
		}
		probe := s.State
		must(t, e.Close())
		clean := timeOpen(t, eng, dir, "crash", probe)
		child(t, dir, "bulk", "crash", 2, 300*time.Millisecond)
		killed := timeOpen(t, eng, dir, "crash", probe)
		t.Logf("small (200 steps, %s): clean: %v; after SIGKILL mid-write: %v", size(dir), clean, killed)
		for _, x := range []timing{clean, killed} {
			if x.total() > OpenBound {
				t.Errorf("the small set took %v to open, read and commit", x.total())
			}
		}
	})
	t.Run("large", func(t *testing.T) {
		if os.Getenv(EnvLarge) != "1" {
			t.Skip("set " + EnvLarge + "=1 to run the 300,000-block set")
		}
		dir := filepath.Join(GenDir(t), "large-pebble")
		probe := generate(t, eng, dir)
		clean := timeOpen(t, eng, dir, "large", probe)
		child(t, dir, "bulk", "large", uint64(time.Now().UnixNano()), time.Second)
		killed := timeOpen(t, eng, dir, "large", probe)
		again := timeOpen(t, eng, dir, "large", probe)
		t.Logf("large (%d blocks, %s): clean: %v; after SIGKILL mid-write: %v; the next clean open: %v", LargeBlocks, size(dir), clean, killed, again)
		for _, x := range []timing{clean, killed, again} {
			if x.total() > OpenBound {
				t.Errorf("the large set took %v to open, read and commit (bound %v): an open that scales with the store", x.total(), OpenBound)
			}
		}
	})
}

// generate: the large set (once; kept), its probe block's CID.
func generate(t *testing.T, eng Engine, dir string) []byte {
	e, err := eng.OpenDir(dir)
	must(t, err)
	defer e.Close()
	if p, ok, err := e.Record([]byte("Tprobe")); err == nil && ok {
		if g, ok, _ := e.Record([]byte("Tgenerated")); ok && string(g) == fmt.Sprint(LargeBlocks) {
			return p
		}
	}
	w, err := e.Writer("large")
	must(t, err)
	t0 := time.Now()
	rng := rand.New(rand.NewPCG(42, 42))
	var probe, prev []byte
	for i := 0; i < LargeBlocks; {
		must(t, w.Begin())
		for k := 0; k < 2000 && i < LargeBlocks; k, i = k+1, i+1 {
			b := make([]byte, 512+rng.IntN(1408))
			for j := range b {
				b[j] = byte(rng.Uint32())
			}
			c := RawCID(b)
			must(t, w.Put(c, b))
			if i == LargeBlocks/2 {
				probe = c
			}
		}
		g := []byte(fmt.Sprint("gen ", i))
		must(t, w.Put(RawCID(g), g))
		must(t, w.SetPointer("gen", RawCID(g), prev))
		must(t, w.Commit())
		prev = RawCID(g)
	}
	must(t, e.PutRecords(store.KV{Key: []byte("Tprobe"), Value: probe}, store.KV{Key: []byte("Tgenerated"), Value: []byte(fmt.Sprint(LargeBlocks))}))
	t.Logf("generated the large set: %d blocks in %v (%s)", LargeBlocks, time.Since(t0).Round(time.Millisecond), size(dir))
	return probe
}

// Root: the module's directory (gohost), from a package directory under it.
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

// GenDir: gohost/testdata/gen (made): what the tests generate and keep, not committed.
func GenDir(t testing.TB) string {
	t.Helper()
	g := filepath.Join(Root(t), "testdata", "gen")
	must(t, os.MkdirAll(g, 0o755))
	return g
}

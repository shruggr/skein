package boot

import (
	"context"
	"crypto/sha1"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"testing"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/ipfs/go-cid"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/engine/enginetest"
	"github.com/shruggr/skein/gohost/fuelwasm"
	"github.com/shruggr/skein/gohost/kernel"
	"github.com/shruggr/skein/gohost/kernelwasm"
	"github.com/shruggr/skein/gohost/keys"
	"github.com/shruggr/skein/gohost/pool"
	"github.com/shruggr/skein/gohost/store"
	"github.com/shruggr/skein/gohost/store/mem"
	"github.com/shruggr/skein/gohost/store/pebble"
	"github.com/shruggr/skein/gohost/testsupport/duetest"
)

// The repository root (gohost/boot → ..).
var root = filepath.Join("..", "..")

// The handle of the txstatus fixture's instance in these tests.
const tsHandle = "ts"

var (
	enginesOnce sync.Once
	engines     []*kernel.Engine
	engineNames []string
	enginesErr  error
)

func allEngines(t testing.TB) ([]*kernel.Engine, []string) {
	enginesOnce.Do(func() {
		for _, b := range enginetest.Backends() {
			e, err := kernel.NewEngine(b.New(), kernelwasm.Bytes(), fuelwasm.Bytes())
			if err != nil {
				enginesErr = fmt.Errorf("%s: %w", b.Name, err)
				return
			}
			engines = append(engines, e)
			engineNames = append(engineNames, b.Name)
		}
	})
	if enginesErr != nil {
		t.Fatal(enginesErr)
	}
	return engines, engineNames
}

// eachEngine: f on every backend (wazero; wasmtime under its tag).
func eachEngine(t *testing.T, f func(t *testing.T, e *kernel.Engine)) {
	es, names := allEngines(t)
	for i, e := range es {
		t.Run(names[i], func(t *testing.T) { f(t, e) })
	}
}

// firstEngine: the default backend.
func firstEngine(t testing.TB) *kernel.Engine {
	es, _ := allEngines(t)
	return es[0]
}

// eachStore: the in-memory store and Pebble in a temp dir.
func eachStore(t *testing.T, f func(t *testing.T, s store.Engine)) {
	t.Run("mem", func(t *testing.T) { f(t, mem.New()) })
	t.Run("pebble", func(t *testing.T) { f(t, pebbleStore(t, t.TempDir())) })
}

func pebbleStore(t testing.TB, dir string) *pebble.Engine {
	p, err := pebble.Open(dir, pebble.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { p.Close() })
	return p
}

var masterKey, _ = ec.NewPrivateKey()

// newMaker: a pool and a Maker over s (master-key mode, regtest, domain localhost).
func newMaker(t testing.TB, e *kernel.Engine, s store.Engine) (*Maker, *pool.Pool, *keys.Keys) {
	t.Helper()
	p, err := pool.New(pool.Config{Engine: e, Store: s})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { p.Close() })
	k, err := keys.Master(masterKey, "", 0, nil) // identity keys only
	if err != nil {
		t.Fatal(err)
	}
	return New(Config{Pool: p, Store: s, Keys: k, Kernel: kernelwasm.Bytes()}), p, k
}

// copyDir: a plain copy of the regular files under from into to.
func copyDir(t testing.TB, from, to string) {
	t.Helper()
	err := filepath.WalkDir(from, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(from, p)
		dst := filepath.Join(to, rel)
		if d.IsDir() {
			return os.MkdirAll(dst, 0o755)
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		in, err := os.Open(p)
		if err != nil {
			return err
		}
		defer in.Close()
		out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, info.Mode().Perm())
		if err != nil {
			return err
		}
		if _, err := io.Copy(out, in); err != nil {
			out.Close()
			return err
		}
		return out.Close()
	})
	if err != nil {
		t.Fatal(err)
	}
}

func write(t testing.TB, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

// image: a folder with images/default's etc/ and an etc/apps.json installing the given entries.
func image(t testing.TB, dir string, install ...string) string {
	t.Helper()
	copyDir(t, filepath.Join(root, "images", "default", "etc"), filepath.Join(dir, "etc"))
	b, _ := jsonList(install)
	write(t, filepath.Join(dir, "etc", "apps.json"), `{"install": `+b+`}`)
	return dir
}

func jsonList(l []string) (string, error) {
	s := "["
	for i, x := range l {
		if i > 0 {
			s += ", "
		}
		s += fmt.Sprintf("%q", x)
	}
	return s + "]", nil
}

// layout: a temp dir with ts/ (installs ../txstatus), ov/ (installs ../overlay), and txstatus/,
// overlay/ copied from the committed kernel-zig fixtures (test/call/txstatus, test/boot/overlay; or
// the overlay from overlayDir when given: its etc/ and bin/).
type layout struct{ dir, ts, ov, txstatus, overlay string }

func newLayout(t testing.TB, overlayDir string) layout {
	t.Helper()
	d := t.TempDir()
	l := layout{dir: d, ts: filepath.Join(d, "ts"), ov: filepath.Join(d, "ov"), txstatus: filepath.Join(d, "txstatus"), overlay: filepath.Join(d, "overlay")}
	image(t, l.ts, "../txstatus")
	image(t, l.ov, "../overlay")
	for _, sub := range []string{"etc", "bin"} {
		copyDir(t, filepath.Join(root, "kernel-zig", "test", "call", "txstatus", sub), filepath.Join(l.txstatus, sub))
	}
	if overlayDir == "" {
		copyDir(t, filepath.Join(root, "kernel-zig", "test", "boot", "overlay"), l.overlay)
	} else {
		copyDir(t, filepath.Join(overlayDir, "etc"), filepath.Join(l.overlay, "etc"))
		copyDir(t, filepath.Join(overlayDir, "bin"), filepath.Join(l.overlay, "bin"))
	}
	return l
}

// dueAll: the host's due service over h as a restart tells it (kernel-app stage 3): every
// `kernel/thread/<T>` fact of h, in version order, one Pool.Due for T each.
func dueAll(t testing.TB, p *pool.Pool, h string) {
	t.Helper()
	var seen int64
	if err := duetest.Walk(context.Background(), p, h, &seen); err != nil {
		t.Fatal(err)
	}
}

// rows: how many rows the instance's route table holds (a view): the newest statement of every
// name under `kernel/route/` that states a row, not a removal ({removed}) (kernel-zig dispatch.zig).
func rows(t testing.TB, p *pool.Pool, h string) int {
	t.Helper()
	n := -1
	if err := p.View(context.Background(), h, func(v store.View) error {
		fs, err := store.LatestUnder(v, "kernel/route/")
		if err != nil {
			return err
		}
		n = 0
		for _, f := range fs {
			if m := getMap(t, v, f.Record); len(m) != 1 || m["removed"] == nil {
				n++
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return n
}

// getMap: the dag-cbor map block c of s.
func getMap(t testing.TB, s store.Store, c cid.Cid) map[string]any {
	t.Helper()
	b, ok, err := s.Get(c.Bytes())
	if err != nil || !ok {
		t.Fatalf("%s: %v %v", c, ok, err)
	}
	m, err := dagcbor.Map(b)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// hasState: whether set h holds an instance (a settled step: store.Made).
func hasState(t testing.TB, s store.Engine, h string) bool {
	t.Helper()
	w, err := s.Writer(h)
	if err != nil {
		t.Fatal(err)
	}
	ok, err := store.Made(w)
	if err != nil {
		t.Fatal(err)
	}
	return ok
}

// spy: a store.Engine that counts what is written to each set, and can fail (or exit the process
// at) a set's n-th batch commit, or its first Put.
type spy struct {
	store.Engine

	mu      sync.Mutex
	puts    map[string]int
	writers map[string]int
	commits map[string]int

	failCommit map[string]int // set → which batch commit fails (1-based)
	exitAt     string         // "put:<set>" | "commit:<set>:<n>"
}

func newSpy(e store.Engine) *spy {
	return &spy{Engine: e, puts: map[string]int{}, writers: map[string]int{}, commits: map[string]int{}, failCommit: map[string]int{}}
}

func (s *spy) count(m map[string]int, k string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return m[k]
}

func (s *spy) Writer(set string) (store.Store, error) {
	w, err := s.Engine.Writer(set)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.writers[set]++
	s.mu.Unlock()
	return &spyStore{Store: w, s: s, set: set}, nil
}

type spyStore struct {
	store.Store
	s     *spy
	set   string
	batch bool
}

func (w *spyStore) Put(c, b []byte) error {
	if w.s.exitAt == "put:"+w.set {
		os.Exit(3)
	}
	w.s.mu.Lock()
	w.s.puts[w.set]++
	w.s.mu.Unlock()
	return w.Store.Put(c, b)
}

// Begin: every batch is a write — each is counted at its commit (a Commit with no batch is none).
func (w *spyStore) Begin() error { w.batch = true; return w.Store.Begin() }

// Hold, Chain and Step: store.Conditional, passed on.
func (w *spyStore) Step(st store.Step) error { return w.Store.(store.Conditional).Step(st) }

func (w *spyStore) Hold(rs ...store.Range) error { return w.Store.(store.Conditional).Hold(rs...) }

func (w *spyStore) Chain(p store.ChainPart) error { return w.Store.(store.Conditional).Chain(p) }

func (w *spyStore) Commit() error {
	if !w.batch {
		return w.Store.Commit()
	}
	w.batch = false
	w.s.mu.Lock()
	w.s.commits[w.set]++
	n := w.s.commits[w.set]
	fail := w.s.failCommit[w.set] == n
	w.s.mu.Unlock()
	if fail {
		w.Store.Rollback()
		return errors.New("spy: the disk is full")
	}
	err := w.Store.Commit()
	if err == nil && w.s.exitAt == fmt.Sprintf("commit:%s:%d", w.set, n) {
		os.Exit(3)
	}
	return err
}

func newMemStore() *mem.Engine { return mem.New() }

func newPebble(t testing.TB) *pebble.Engine { return pebbleStore(t, t.TempDir()) }

// gitCID: the git-raw CID of a blob with these bytes.
func gitCID(t testing.TB, b []byte) cid.Cid {
	t.Helper()
	h := sha1.New()
	h.Write(prefix(int64(len(b))))
	h.Write(b)
	c, err := blobCID(h)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func openPebble(dir string) (*pebble.Engine, error) {
	return pebble.Open(dir, pebble.Options{})
}

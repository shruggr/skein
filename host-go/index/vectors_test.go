package index_test

// The Node host's homes as test vectors (plan-go-host.md GH2; David: interchangeability is "a happy
// coincidence and a good test vector"): host-go/fixtures/keep-home.ts kept them, dump-index.ts wrote
// each one's index.json through the TypeScript reader. Here:
//   - the Node-written store.sqlite opened by the SQLite engine, every set read by this reader →
//     the same index.json;
//   - every set copied into Pebble (and mem:) → the same index.json;
//   - every set copied into a Go-written SQLite file, read back by dump-index.ts → the same index.json;
//   - each set's bundle (store.WriteBundle) read and written again by kernel.js → the same bytes, and
//     kernel.js's bundle read back by store.ReadBundle → the same bundle.
// Homes: host-go/testdata/store/* (committed) and host-go/testdata/gen/homes/* (generated, when there).

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"testing"

	gocid "github.com/ipfs/go-cid"
	"github.com/shruggr/skein/host-go/index"
	"github.com/shruggr/skein/host-go/store"
	"github.com/shruggr/skein/host-go/store/storetest"
)

type home struct{ name, dir string }

func homes(t *testing.T) []home {
	root := storetest.Root(t)
	var out []home
	for _, base := range []string{filepath.Join(root, "testdata", "store"), filepath.Join(root, "testdata", "gen", "homes")} {
		ds, _ := os.ReadDir(base)
		for _, d := range ds {
			if _, err := os.Stat(filepath.Join(base, d.Name(), "index.json")); d.IsDir() && err == nil {
				out = append(out, home{filepath.Base(base) + "/" + d.Name(), filepath.Join(base, d.Name())})
			}
		}
	}
	if len(out) == 0 {
		t.Fatal("no homes under testdata/store or testdata/gen/homes")
	}
	return out
}

// storeCopy: the home's store.sqlite (or store.sqlite.gz unpacked) in a temporary directory.
func storeCopy(t *testing.T, h home) string {
	dst := filepath.Join(t.TempDir(), "store.sqlite")
	var r io.Reader
	f, err := os.Open(filepath.Join(h.dir, "store.sqlite"))
	if err == nil {
		r = f
	} else {
		f, err = os.Open(filepath.Join(h.dir, "store.sqlite.gz"))
		if err != nil {
			t.Fatal(err)
		}
		r, err = gzip.NewReader(f)
		if err != nil {
			t.Fatal(err)
		}
	}
	defer f.Close()
	out, err := os.Create(dst)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(out, r); err != nil {
		t.Fatal(err)
	}
	out.Close()
	return dst
}

func str(c []byte) string {
	x, err := gocid.Cast(c)
	if err != nil {
		return fmt.Sprintf("<bad cid %x: %v>", c, err)
	}
	return x.String()
}

// dump: a set as dump-index.ts writes it (I.4 index.json).
func dump(s store.Set) (any, error) {
	r := index.Open(s)
	tip, ok, err := r.Tip()
	if err != nil {
		return nil, err
	}
	var tipv any
	if ok {
		tipv = str(tip)
	}
	log, err := r.Log()
	if err != nil {
		return nil, err
	}
	logv := []any{}
	for _, e := range log {
		logv = append(logv, map[string]any{"n": e.N, "cid": str(e.CID)})
	}
	heads, err := r.Heads()
	if err != nil {
		return nil, err
	}
	headsv := map[string]any{}
	for n, c := range heads {
		headsv[n] = str(c)
		if h, ok, err := r.Head(n); err != nil || !ok || !bytes.Equal(h, c) {
			return nil, fmt.Errorf("Head(%q) = %x %v %v, Heads has %x", n, h, ok, err, c)
		}
	}
	evs, err := r.Events(index.EventsQuery{Prefix: true})
	if err != nil {
		return nil, err
	}
	evv := []any{}
	for _, e := range evs {
		evv = append(evv, map[string]any{"name": e.Name, "place": fmt.Sprintf("%d.%d.%s", e.Place.S, e.Place.I, str(e.Place.Thread)), "record": str(e.Record)})
	}
	threads, err := r.Threads()
	if err != nil {
		return nil, err
	}
	thv, hv := []any{}, map[string]any{}
	for _, o := range threads {
		thv = append(thv, str(o))
		hist, err := r.History(o)
		if err != nil {
			return nil, err
		}
		l := []any{}
		for _, c := range hist {
			l = append(l, str(c))
		}
		hv[str(o)] = l
	}
	return normal(map[string]any{"tip": tipv, "log": logv, "heads": headsv, "events": evv, "threads": thv, "history": hv}), nil
}

// normal: through JSON, so numbers and maps compare as the file's do.
func normal(v any) any {
	b, _ := json.Marshal(v)
	var out any
	json.Unmarshal(b, &out)
	return out
}

func readIndex(t *testing.T, path string) map[string]any {
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

// same: equal, or the first place they differ.
func same(t *testing.T, what string, got, want any) {
	t.Helper()
	if reflect.DeepEqual(got, want) {
		return
	}
	g, _ := json.MarshalIndent(got, "", " ")
	w, _ := json.MarshalIndent(want, "", " ")
	i := 0
	for i < len(g) && i < len(w) && g[i] == w[i] {
		i++
	}
	lo := max(0, i-300)
	t.Fatalf("%s differs at byte %d:\n--- Go\n%s\n--- TypeScript\n%s", what, i, g[lo:min(len(g), i+300)], w[lo:min(len(w), i+300)])
}

func check(t *testing.T, e store.Engine, want map[string]any, what string) {
	t.Helper()
	sets, err := e.Sets()
	if err != nil {
		t.Fatal(err)
	}
	have := map[string]bool{}
	for _, s := range sets {
		have[s] = true
	}
	names := make([]string, 0, len(want))
	for n := range want {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, name := range names {
		if !have[name] {
			t.Fatalf("%s: no set %q", what, name)
		}
		s, err := e.Set(name, true)
		if err != nil {
			t.Fatal(err)
		}
		got, err := dump(s)
		if err != nil {
			t.Fatalf("%s %s: %v", what, name, err)
		}
		same(t, what+" set "+name, got, want[name])
	}
}

func node(t *testing.T) string {
	n, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not on PATH: the TypeScript side of the vector is not run")
	}
	return n
}

func TestNodeHomes(t *testing.T) {
	for _, h := range homes(t) {
		t.Run(h.name, func(t *testing.T) {
			want := readIndex(t, filepath.Join(h.dir, "index.json"))
			src, err := store.Open("sqlite:" + storeCopy(t, h))
			if err != nil {
				t.Fatal(err)
			}
			defer src.Close()
			check(t, src, want, "the Node-written store, the SQLite engine")
			for _, spec := range []string{"pebble:" + filepath.Join(t.TempDir(), "db"), "mem:"} {
				dst, err := store.Open(spec)
				if err != nil {
					t.Fatal(err)
				}
				if err := storetest.Copy(dst, src); err != nil {
					t.Fatal(err)
				}
				check(t, dst, want, "copied into "+spec)
				dst.Close()
			}
		})
	}
}

func TestGoWrittenReadByTypeScript(t *testing.T) {
	nodeBin := node(t)
	root := storetest.Root(t)
	for _, h := range homes(t) {
		t.Run(h.name, func(t *testing.T) {
			want := readIndex(t, filepath.Join(h.dir, "index.json"))
			src, err := store.Open("sqlite:" + storeCopy(t, h))
			if err != nil {
				t.Fatal(err)
			}
			defer src.Close()
			out := t.TempDir()
			dst, err := store.Open("sqlite:" + filepath.Join(out, "store.sqlite"))
			if err != nil {
				t.Fatal(err)
			}
			if err := storetest.Copy(dst, src); err != nil {
				t.Fatal(err)
			}
			dst.Close()
			cmd := exec.Command(nodeBin, "--experimental-strip-types", "--no-warnings", filepath.Join(root, "fixtures", "dump-index.ts"), out)
			cmd.Dir = filepath.Dir(root)
			if b, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("dump-index.ts: %v\n%s", err, b)
			}
			got := readIndex(t, filepath.Join(out, "index.json"))
			same(t, "the Go-written SQLite store read by the TypeScript reader", any(got), any(want))
		})
	}
}

func TestBundlesAgainstKernelJS(t *testing.T) {
	nodeBin := node(t)
	root := storetest.Root(t)
	for _, h := range homes(t) {
		t.Run(h.name, func(t *testing.T) {
			want := readIndex(t, filepath.Join(h.dir, "index.json"))
			src, err := store.Open("sqlite:" + storeCopy(t, h))
			if err != nil {
				t.Fatal(err)
			}
			defer src.Close()
			for name := range want {
				b, err := store.WriteBundle(src, name)
				if err != nil {
					t.Fatal(err)
				}
				dir := t.TempDir()
				in, out := filepath.Join(dir, "go.bundle"), filepath.Join(dir, "js.bundle")
				if err := os.WriteFile(in, b, 0o644); err != nil {
					t.Fatal(err)
				}
				cmd := exec.Command(nodeBin, "--experimental-strip-types", "--no-warnings", filepath.Join(root, "fixtures", "bundle-roundtrip.ts"), in, out)
				if b, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("bundle-roundtrip.ts: %v\n%s", err, b)
				}
				js, err := os.ReadFile(out)
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(js, b) {
					t.Fatalf("set %s: kernel.js wrote the Go bundle back differently (%d vs %d bytes)", name, len(js), len(b))
				}
				m, _ := store.Open("mem:")
				if err := store.ReadBundle(m, name, js); err != nil {
					t.Fatal(err)
				}
				again, err := store.WriteBundle(m, name)
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(again, b) {
					t.Fatalf("set %s: kernel.js's bundle read by store.ReadBundle comes out differently", name)
				}
				s, _ := m.Set(name, true)
				got, err := dump(s)
				if err != nil {
					t.Fatal(err)
				}
				same(t, "set "+name+" through its bundle", got, want[name])
			}
		})
	}
}

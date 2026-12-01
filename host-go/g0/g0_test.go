// Package g0: the first milestone's meeting of the kernel driver (GH1) and the store (GH2) —
// plan-go-host.md D "G0-INT". Tests only.
//
// Where the rest of G0 is: GH1's captured cases replayed over SQLite sets and over Pebble sets (and
// GH2's mem:) run in package kernel's TestCases (kernel/cases_test.go, one subtest per engine): the
// replay answers `now_ms` from the live run's recorded clock through an unexported test seam of the
// Engine, so that comparison stays inside the package. The Go-written SQLite homes it can keep
// (SKEIN_G0_HOMES) are replayed by kernel.js in fixtures/replay-home.ts, and compared again here.
package g0

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/shruggr/skein/host-go/kernel"
	"github.com/shruggr/skein/host-go/kernelwasm"
	"github.com/shruggr/skein/host-go/store"
	"github.com/shruggr/skein/host-go/store/pebble"
	"github.com/shruggr/skein/host-go/store/sqlite"
)

// The structural meeting point (plan I.1/I.2): every engine's set is the kernel's Store.
var (
	_ kernel.Store = store.Set(nil)
	_ kernel.Store = (*sqlite.Set)(nil)
	_ kernel.Store = (*pebble.Set)(nil)
)

// TestStructural: the sets store.Open hands out, for each spec, are kernel.Stores (at run time too,
// for mem:'s unexported type).
func TestStructural(t *testing.T) {
	dir := t.TempDir()
	for _, spec := range []string{"mem:", "sqlite:" + filepath.Join(dir, "s.sqlite"), "pebble:" + filepath.Join(dir, "p")} {
		e, err := store.Open(spec)
		if err != nil {
			t.Fatal(err)
		}
		for _, ro := range []bool{false, true} {
			s, err := e.Set("a", ro)
			if err != nil {
				t.Fatal(err)
			}
			var ks kernel.Store = s
			if ks.ReadOnly() != ro {
				t.Fatalf("%s: ReadOnly %v", spec, ks.ReadOnly())
			}
		}
		e.Close()
	}
}

type report struct {
	Set    string `json:"set"`
	Report string `json:"report"`
}

func readReports(t *testing.T, path string) []report {
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var r []report
	if err := json.Unmarshal(b, &r); err != nil {
		t.Fatal(err)
	}
	return r
}

// homeCopy: a Node-written home's store, copied (or unzipped) into dir.
func homeCopy(t *testing.T, home, dir string) string {
	dst := filepath.Join(dir, "store.sqlite")
	if b, err := os.ReadFile(filepath.Join(home, "store.sqlite")); err == nil {
		if err := os.WriteFile(dst, b, 0o644); err != nil {
			t.Fatal(err)
		}
		return dst
	}
	f, err := os.Open(filepath.Join(home, "store.sqlite.gz"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	z, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if _, err := io.Copy(&buf, z); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	return dst
}

// codecOf: a binary CID's codec.
func codecOf(cid []byte) uint64 {
	i := 0
	varint := func() uint64 {
		var x uint64
		var sh uint
		for i < len(cid) {
			c := cid[i]
			i++
			x |= uint64(c&0x7f) << sh
			if c&0x80 == 0 {
				return x
			}
			sh += 7
		}
		return x
	}
	varint()
	return varint()
}

// TestNodeHomes: Replay from a Node-written SQLite home's instance sets (read by Go's SQLite engine)
// into fresh sets of both engines — each fresh engine given the home's host/chain set first, as
// replay-home.ts gives kernel.js's destination — equals kernel.js's report (replay-home.ts).
func TestNodeHomes(t *testing.T) {
	type home struct{ dir, reports string }
	var homes []home
	add := func(dirs, reports string) {
		ents, err := os.ReadDir(dirs)
		if err != nil {
			return
		}
		for _, e := range ents {
			r := filepath.Join(reports, e.Name(), "node-replays.json")
			if _, err := os.Stat(r); err == nil {
				homes = append(homes, home{filepath.Join(dirs, e.Name()), r})
			}
		}
	}
	add("../testdata/store", "../testdata/g0/node-homes")
	add("../testdata/gen/homes", "../testdata/gen/g0/node-homes")
	if len(homes) == 0 {
		t.Fatal("no Node-written home with kernel.js's reports")
	}
	e, err := kernel.NewEngine(kernelwasm.Bytes(), kernel.EngineOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	for _, h := range homes {
		h := h
		t.Run(filepath.Base(h.dir), func(t *testing.T) {
			want := readReports(t, h.reports)
			dir := t.TempDir()
			src, err := store.Open("sqlite:" + homeCopy(t, h.dir, dir))
			if err != nil {
				t.Fatal(err)
			}
			defer src.Close()
			chain, err := store.WriteBundle(src, store.ChainSet)
			if err != nil {
				t.Fatal(err)
			}
			for _, kind := range []string{"sqlite", "pebble"} {
				spec := "sqlite:" + filepath.Join(dir, "fresh.sqlite")
				if kind == "pebble" {
					spec = "pebble:" + filepath.Join(dir, "fresh-pebble")
				}
				fresh, err := store.Open(spec)
				if err != nil {
					t.Fatal(err)
				}
				if err := store.ReadBundle(fresh, store.ChainSet, chain); err != nil {
					t.Fatal(err)
				}
				for _, w := range want {
					s, err := src.Set(w.Set, true)
					if err != nil {
						t.Fatal(err)
					}
					dst, err := fresh.Set(w.Set, false)
					if err != nil {
						t.Fatal(err)
					}
					if err := s.Entries(func(cid, b []byte) error {
						if codecOf(cid) == 0x55 {
							return dst.Put(cid, b)
						}
						return nil
					}); err != nil {
						t.Fatal(err)
					}
					rep, err := e.Replay(s, dst)
					got := string(rep)
					if err != nil {
						got = "error: " + err.Error()
					}
					if got != w.Report {
						t.Fatalf("%s: %s: the replay into %s differs:\n  go:   %.600s\n  node: %.600s", h.dir, w.Set, kind, got, w.Report)
					}
					t.Logf("%s into fresh %s: equal to kernel.js (%d bytes)", w.Set, kind, len(got))
				}
				fresh.Close()
			}
		})
	}
}

// TestGoHomes: a Go-written set (kernel TestCases/sqlite, SKEIN_G0_HOMES) replayed on kernel.js
// (replay-home.ts: node-replays.json beside Go's go-replays.json) gives Go's report. Skipped when
// none was made (host-go/fixtures/g0-homes.sh makes them).
func TestGoHomes(t *testing.T) {
	root := "../testdata/gen/g0/go-homes"
	ents, err := os.ReadDir(root)
	if err != nil {
		t.Skipf("%s: %v (host-go/fixtures/g0-homes.sh makes it)", root, err)
	}
	n := 0
	for _, e := range ents {
		dir := filepath.Join(root, e.Name())
		if _, err := os.Stat(filepath.Join(dir, "node-replays.json")); err != nil {
			continue
		}
		g, nd := readReports(t, filepath.Join(dir, "go-replays.json")), readReports(t, filepath.Join(dir, "node-replays.json"))
		gm := map[string]string{}
		for _, r := range g {
			gm[r.Set] = r.Report
		}
		if len(g) != len(nd) {
			t.Errorf("%s: Go replayed %d sets, kernel.js %d", e.Name(), len(g), len(nd))
		}
		for _, r := range nd {
			if gm[r.Set] != r.Report {
				t.Errorf("%s %s: differs:\n  go:   %.400s\n  node: %.400s", e.Name(), r.Set, gm[r.Set], r.Report)
			}
			n++
		}
	}
	if n == 0 {
		t.Skip("no Go-written home replayed by kernel.js yet")
	}
	t.Logf("%d Go-written sets: kernel.js's replay equals Go's report", n)
	_ = strings.TrimSpace
}

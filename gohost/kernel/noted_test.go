package kernel

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/shruggr/skein/gohost/store"
	"github.com/shruggr/skein/gohost/store/pebble"
	"github.com/shruggr/skein/gohost/testsupport/imagetest"
)

// kernel-app-agreed §3: a read is noted by the names and versions it found (store.Range.Got), not
// by its answer: the newest of a fact by name is "its version was x"; a fact read absent is "there
// was none"; a range read is every name and version it returned, in order.
func TestReadsAreNotedByTheVersionsFound(t *testing.T) {
	e, err := pebble.Open(filepath.Join(t.TempDir(), "db"), pebble.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	fk := func(name string, v uint64) []byte { return store.FactKey(name, v) }
	w, _ := e.Writer("a")
	w.Begin()
	for _, k := range [][]byte{fk("f", 1), fk("f", 2), fk("x/a", 1), fk("x/b", 3)} {
		w.PutKey(k, []byte("record"))
	}
	if err := w.Commit(); err != nil {
		t.Fatal(err)
	}
	k := &Kernel{}
	ov, _ := e.View("a")
	defer ov.Close()
	own := &noted{Store: ov, k: k}
	b := own
	f, fEnd := store.FactPrefix("f", true), append(store.FactPrefix("f", false), 1)
	if _, err := b.Keys(f, fEnd, 1, true); err != nil { // the newest of f
		t.Fatal(err)
	}
	if _, _, err := b.Key(fk("g", 1)); err != nil { // g: none
		t.Fatal(err)
	}
	if _, err := own.Keys(store.FactPrefix("x/", false), store.FactPrefix("x0", false), 0, false); err != nil {
		t.Fatal(err)
	}
	want := [][][]byte{{fk("f", 2)}, nil, {fk("x/a", 1), fk("x/b", 3)}}
	if len(k.reads) != len(want) {
		t.Fatalf("noted %d reads, want %d: %+v", len(k.reads), len(want), k.reads)
	}
	for i, r := range k.reads {
		if !sameKeys(r.Got, want[i]) {
			t.Fatalf("read %d noted %q, want %q", i, r.Got, want[i])
		}
	}
}

// The reads one call makes are noted over that call (plan-ka-stage5 section 5) and handed out with
// its answer (Entered.Reads), on a view as on the writer — a read of one fact by name, a read across
// facts, alike (the instance's own); the next call starts with none.
func TestReadsNotedOverOneEnter(t *testing.T) {
	next := readFile(t, "kernel-zig/test/call/next.wasm")
	eachEngine(t, func(t *testing.T, e *Engine) {
		eachStore(t, func(t *testing.T, se store.Engine) {
			k := newKernel(t, e)
			src := func(path string, frame map[string]any) map[string]any {
				return map[string]any{"kind": "read", "path": path, "role": "anyone", "handler": "next.main.srcevents", "frame": frame}
			}
			rows := []any{row, src("/one", map[string]any{"name": "kernel/step", "latest": true}), src("/many", map[string]any{"prefix": "kernel/"})}
			made(t, k, mustWriter(t, se, "a"), spec("a", rows, imagetest.Next(next)), quiet)
			peers := Peers{Notify: quiet.Notify}
			// of: the reads a GET of path over st noted.
			of := func(st store.Store, path string) []store.Range {
				t.Helper()
				r := pass(t, k, st, request("GET", path, nil), time.Unix(2, 0), peers)
				if r.Response == nil || r.Response.Status != 200 {
					t.Fatalf("%s: %+v", path, r)
				}
				if k.reads != nil {
					t.Fatalf("%d reads kept on the kernel after the call", len(k.reads))
				}
				return r.Reads
			}
			v := mustView(t, se, "a")
			defer v.Close()
			for name, st := range map[string]store.Store{"view": v, "writer": mustWriter(t, se, "a")} {
				for _, path := range []string{"/one", "/many"} {
					if rs := of(st, path); len(rs) == 0 {
						t.Fatalf("%s %s: no reads noted", name, path)
					}
				}
			}
		})
	})
}

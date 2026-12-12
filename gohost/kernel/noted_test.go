package kernel

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/shruggr/skein/gohost/store"
	"github.com/shruggr/skein/gohost/store/pebble"
	"github.com/shruggr/skein/gohost/testsupport/imagetest"
)

// A call's read of the chain area across facts is not noted (plan-chain-instance.md section 9, the
// owner: "Dependant atomic writes dependant on a fact must read that fact explicitly. Ranges can be
// used to locate which facts are present."): its commit is not refused when a new fact appears under
// the prefix. A read of one fact by name is noted, and its commit is refused when that fact moves.
// The instance's own reads are noted at any width. (No instance reads another: the chain area is the
// one other source.)
func TestPrefixReadOfAnotherSourceIsNotNoted(t *testing.T) {
	e, err := pebble.Open(filepath.Join(t.TempDir(), "db"), pebble.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	fk := func(name string, v uint64) []byte { return store.FactKey(name, v) }
	put := func(set string, k []byte) {
		t.Helper()
		w, _ := e.Writer(set)
		w.Begin()
		w.PutKey(k, []byte("x"))
		if err := w.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	chainPut := func(k []byte) {
		t.Helper()
		if err := e.ChainCommit(store.ChainPart{Puts: []store.KV{{Key: k, Value: []byte("x")}}}); err != nil {
			t.Fatal(err)
		}
	}
	chainPut(fk("chain/item/1", 1))
	chainPut(fk("chain/tx/1", 1))

	// check: what a call on instance a reads through the host (the chain, its own), noted as the
	// kernel notes them; the reads it noted.
	check := func(reads func(ch, own store.Store)) []store.Range {
		t.Helper()
		k := &Kernel{}
		cv, _ := e.ChainView()
		ov, _ := e.View("a")
		defer cv.Close()
		defer ov.Close()
		reads(&noted{Store: cv, k: k, name: store.ChainSource}, &noted{Store: ov, k: k, own: true})
		return k.reads
	}
	commit := func(rs []store.Range) error {
		w, _ := e.Writer("a")
		w.Begin()
		w.PutKey(fk("a/seen", 1), []byte("y"))
		if err := w.Hold(rs...); err != nil {
			t.Fatal(err)
		}
		return w.Commit()
	}
	keys := func(s store.Store, lo, hi []byte) {
		t.Helper()
		if _, err := s.Keys(lo, hi, 0, false); err != nil {
			t.Fatal(err)
		}
	}

	// Prefix reads of the chain: not noted; a new fact under each prefix refuses nothing.
	prefix := check(func(ch, _ store.Store) {
		keys(ch, store.FactPrefix("chain/item/", false), append(store.FactPrefix("chain/item/", false), 0xff))
		keys(ch, store.FactPrefix("chain/tx/", false), append(store.FactPrefix("chain/tx/", false), 0xff))
	})
	if len(prefix) != 0 {
		t.Fatalf("prefix reads of another source noted: %+v", prefix)
	}
	chainPut(fk("chain/item/2", 1))
	chainPut(fk("chain/tx/2", 1))
	if err := commit(prefix); err != nil {
		t.Fatalf("a check that read only prefixes of other sources: %v", err)
	}

	// A Key read of the chain that is no fact's key: not noted either (the same rule), so its commit
	// is not turned away as a read the store cannot hold.
	stray := check(func(ch, _ store.Store) {
		if _, _, err := ch.Key([]byte("l")); err != nil {
			t.Fatal(err)
		}
		if _, _, err := ch.Key([]byte("o\x00note")); err != nil {
			t.Fatal(err)
		}
	})
	if len(stray) != 0 {
		t.Fatalf("a Key read of no fact, of another source, noted: %+v", stray)
	}
	if err := commit(stray); err != nil {
		t.Fatalf("a check that read no fact's key of another source: %v", err)
	}

	// A by-name read (every version of one fact; the latest by Key): noted, and refused when the fact
	// moves.
	byName := check(func(ch, _ store.Store) {
		keys(ch, store.FactPrefix("chain/item/1", true), append(store.FactPrefix("chain/item/1", false), 1))
		if _, _, err := ch.Key(fk("chain/tx/1", 2)); err != nil {
			t.Fatal(err)
		}
	})
	if len(byName) != 2 || byName[0].Source != store.ChainSource || byName[1].Source != store.ChainSource || byName[0].Own || byName[1].Own {
		t.Fatalf("by-name reads noted: %+v", byName)
	}
	chainPut(fk("chain/item/1", 2))
	var r *store.Refused
	if err := commit(byName); !errors.As(err, &r) || r.Source != store.ChainSource {
		t.Fatalf("a by-name read whose fact moved: %v, want refused (chain)", err)
	}
	byChain := check(func(ch, _ store.Store) {
		if _, _, err := ch.Key(fk("chain/tx/1", 2)); err != nil {
			t.Fatal(err)
		}
	})
	chainPut(fk("chain/tx/1", 2))
	if err := commit(byChain); !errors.As(err, &r) || r.Source != store.ChainSource {
		t.Fatalf("a by-name chain read whose fact moved: %v, want refused (chain)", err)
	}

	// The instance's own read, any width: noted as its own; refused when its keys change.
	own := check(func(_, o store.Store) { keys(o, nil, nil) })
	if len(own) != 1 || !own[0].Own || own[0].Source != "" {
		t.Fatalf("own read noted: %+v", own)
	}
	put("a", fk("a/other", 1))
	if err := commit(own); !errors.As(err, &r) || !r.Own {
		t.Fatalf("an own read whose keys changed: %v, want refused (own)", err)
	}
}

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
	var puts []store.KV
	w, _ := e.Writer("a")
	w.Begin()
	for _, k := range [][]byte{fk("f", 1), fk("f", 2), fk("x/a", 1), fk("x/b", 3)} {
		w.PutKey(k, []byte("record"))
		puts = append(puts, store.KV{Key: k, Value: []byte("record")})
	}
	if err := w.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := e.ChainCommit(store.ChainPart{Puts: puts}); err != nil {
		t.Fatal(err)
	}
	k := &Kernel{}
	bv, _ := e.ChainView()
	ov, _ := e.View("a")
	defer bv.Close()
	defer ov.Close()
	b, own := &noted{Store: bv, k: k, name: store.ChainSource}, &noted{Store: ov, k: k, own: true}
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
// its answer (Entered.Reads), on a view as on the writer: its own reads (Own), a read of one fact of
// the chain area by name (the chain's), and not a read of the chain area across facts; the next call
// starts with none.
func TestReadsNotedOverOneEnter(t *testing.T) {
	next := readFile(t, "kernel-zig/test/call/next.wasm")
	eachEngine(t, func(t *testing.T, e *Engine) {
		eachStore(t, func(t *testing.T, se store.Engine) {
			k := newKernel(t, e)
			src := func(path string, frame map[string]any) map[string]any {
				return map[string]any{"kind": "read", "path": path, "role": "anyone", "handler": "next.main.srcevents", "frame": frame}
			}
			rows := []any{row, src("/one", map[string]any{"source": "chain", "name": "chain/tip", "latest": true}), src("/many", map[string]any{"source": "chain", "prefix": "chain/"})}
			chainOn(t, e, se) // the chain area: its tip (block 0's) and its header
			made(t, k, mustWriter(t, se, "a"), spec("a", rows, imagetest.Next(next)), quiet)
			peers := Peers{Notify: quiet.Notify, Source: sourcesOf(se)}
			// of: the reads a GET of path over st noted — its own, and the chain area's.
			of := func(st store.Store, path string) (own, other []store.Range) {
				t.Helper()
				r := pass(t, k, st, request("GET", path, nil), time.Unix(2, 0), peers)
				if r.Response == nil || r.Response.Status != 200 {
					t.Fatalf("%s: %+v", path, r)
				}
				if k.reads != nil {
					t.Fatalf("%d reads kept on the kernel after the call", len(k.reads))
				}
				for _, x := range r.Reads {
					if x.Own {
						own = append(own, x)
					} else {
						other = append(other, x)
					}
				}
				return own, other
			}
			v := mustView(t, se, "a")
			defer v.Close()
			for name, st := range map[string]store.Store{"view": v, "writer": mustWriter(t, se, "a")} {
				own, other := of(st, "/one")
				if len(own) == 0 || len(other) != 1 || other[0].Source != store.ChainSource || len(other[0].Got) != 1 {
					t.Fatalf("%s /one: own %+v, other %+v", name, own, other)
				}
				own, other = of(st, "/many")
				if len(own) == 0 || len(other) != 0 {
					t.Fatalf("%s /many: own %+v, other %+v", name, own, other)
				}
			}
		})
	})
}

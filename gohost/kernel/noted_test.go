package kernel

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/shruggr/skein/gohost/store"
	"github.com/shruggr/skein/gohost/store/pebble"
)

// A check's read of another source across facts is not noted (plan-chain-instance.md section 9, the
// owner: "Dependant atomic writes dependant on a fact must read that fact explicitly. Ranges can be
// used to locate which facts are present."): its commit is not refused when a new fact appears under
// the prefix. A read of one fact by name is noted, and its commit is refused when that fact moves.
// The instance's own reads are noted at any width.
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
	put("b", fk("b/item/1", 1))
	chainPut(fk("chain/tx/1", 1))

	// check: what a CHECK of instance a reads through the host (another set, the chain, its own),
	// noted as the kernel notes them; the reads it noted.
	check := func(reads func(b, ch, own store.Store)) []store.Range {
		t.Helper()
		k := &Kernel{}
		bv, _ := e.View("b")
		cv, _ := e.ChainView()
		ov, _ := e.View("a")
		defer bv.Close()
		defer cv.Close()
		defer ov.Close()
		reads(&noted{Store: bv, k: k, name: "b"}, &noted{Store: cv, k: k, name: store.ChainSource}, &noted{Store: ov, k: k, own: true})
		return k.reads
	}
	commit := func(rs []store.Range) error {
		w, _ := e.Writer("a")
		w.Begin()
		w.PutKey(fk("a/seen", 1), []byte("y"))
		if err := w.(store.Conditional).Hold(rs...); err != nil {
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

	// Prefix reads of another set and of the chain: not noted; a new fact under each prefix refuses
	// nothing.
	prefix := check(func(b, ch, _ store.Store) {
		keys(b, store.FactPrefix("b/item/", false), append(store.FactPrefix("b/item/", false), 0xff))
		keys(ch, store.FactPrefix("chain/tx/", false), append(store.FactPrefix("chain/tx/", false), 0xff))
	})
	if len(prefix) != 0 {
		t.Fatalf("prefix reads of another source noted: %+v", prefix)
	}
	put("b", fk("b/item/2", 1))
	chainPut(fk("chain/tx/2", 1))
	if err := commit(prefix); err != nil {
		t.Fatalf("a check that read only prefixes of other sources: %v", err)
	}

	// A Key read of another source that is no fact's key: not noted either (the same rule), so its
	// commit is not turned away as a read the store cannot hold.
	stray := check(func(b, ch, _ store.Store) {
		if _, _, err := b.Key([]byte("l")); err != nil {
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
	byName := check(func(b, ch, _ store.Store) {
		keys(b, store.FactPrefix("b/item/1", true), append(store.FactPrefix("b/item/1", false), 1))
		if _, _, err := ch.Key(fk("chain/tx/1", 2)); err != nil {
			t.Fatal(err)
		}
	})
	if len(byName) != 2 || byName[0].Source != "b" || byName[1].Source != store.ChainSource || byName[0].Own || byName[1].Own {
		t.Fatalf("by-name reads noted: %+v", byName)
	}
	put("b", fk("b/item/1", 2))
	var r *store.Refused
	if err := commit(byName); !errors.As(err, &r) || r.Source != "b" {
		t.Fatalf("a by-name read whose fact moved: %v, want refused (b)", err)
	}
	byChain := check(func(_, ch, _ store.Store) {
		if _, _, err := ch.Key(fk("chain/tx/1", 2)); err != nil {
			t.Fatal(err)
		}
	})
	chainPut(fk("chain/tx/1", 2))
	if err := commit(byChain); !errors.As(err, &r) || r.Source != store.ChainSource {
		t.Fatalf("a by-name chain read whose fact moved: %v, want refused (chain)", err)
	}

	// The instance's own read, any width: noted as its own; refused when its keys change.
	own := check(func(_, _, o store.Store) { keys(o, nil, nil) })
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
	for _, set := range []string{"a", "b"} {
		w, _ := e.Writer(set)
		w.Begin()
		for _, k := range [][]byte{fk("f", 1), fk("f", 2), fk("x/a", 1), fk("x/b", 3)} {
			w.PutKey(k, []byte("record"))
		}
		if err := w.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	k := &Kernel{}
	bv, _ := e.View("b")
	ov, _ := e.View("a")
	defer bv.Close()
	defer ov.Close()
	b, own := &noted{Store: bv, k: k, name: "b"}, &noted{Store: ov, k: k, own: true}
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

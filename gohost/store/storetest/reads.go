package storetest

import (
	"errors"
	"testing"

	"github.com/shruggr/skein/gohost/store"
)

// Reads of the writer's own keys relied on (store.Range; design-agreed-2026-12-05 section 2b): the
// write goes through only if reading the same keys again finds the same keys (the names and
// versions). No instance reads another, nor the chain area. Run by Run.

// putKeys: k=v pairs committed into set's keys (a batch of its own).
func putKeys(t testing.TB, e store.Engine, set string, kvs ...string) {
	t.Helper()
	w := writer(t, e, set)
	must(t, w.Begin())
	for i := 0; i+1 < len(kvs); i += 2 {
		must(t, w.PutKey([]byte(kvs[i]), []byte(kvs[i+1])))
	}
	must(t, w.Commit())
}

// putChainKeys: k=v pairs committed into the chain area.
func putChainKeys(t testing.TB, e store.Engine, kvs ...string) {
	t.Helper()
	var p store.ChainPart
	for i := 0; i+1 < len(kvs); i += 2 {
		p.Puts = append(p.Puts, kv(kvs[i], kvs[i+1]))
	}
	must(t, e.ChainCommit(p))
}

// fk: the key of version ver (any text) of fact name (store.FactKey's layout: v ‖ name ‖ 0 ‖ ver).
func fk(name, ver string) string { return "v" + name + "\x00" + ver }

// fact: the bounds of every version of fact name ([v‖name‖0, v‖name‖1)).
func fact(name string) (string, string) { return "v" + name + "\x00", "v" + name + "\x01" }

// own: the range as the writer's own committed keys answer it now, filed as its own (Range.Own).
func own(t testing.TB, e store.Engine, set, lo, hi string) store.Range {
	t.Helper()
	v := view(t, e, set) // the set itself, whatever its name (the chain area is e.ChainView)
	defer v.Close()
	var h []byte
	if hi != "" {
		h = []byte(hi)
	}
	rows, err := v.Keys([]byte(lo), h, 0, false)
	must(t, err)
	return store.Range{Lo: []byte(lo), Hi: h, Got: store.Found(rows)}
}

// relying: a set batch moving the stream's tip (from the tip w holds now) to a block of body,
// holding rs; the commit's answer.
func relying(t testing.TB, w store.Writer, body string, rs ...store.Range) ([]byte, error) {
	t.Helper()
	c, d := blk(body)
	from, err := ReadTip(w, StreamTip)
	must(t, err)
	must(t, w.Begin())
	must(t, w.Put(c, d))
	must(t, MoveTip(w, StreamTip, c, from))
	must(t, w.Hold(rs...))
	return c, w.Commit()
}

func wantOwnRefused(t testing.TB, err error) {
	t.Helper()
	var r *store.Refused
	if !errors.Is(err, store.ErrRefused) || !errors.As(err, &r) || !r.Own {
		t.Fatalf("commit: %v, want refused: a read of the writer's own keys changed", err)
	}
}

func runReads(t *testing.T, eng Engine) {
	t.Run("reads: an own read is of the writer's committed keys, any width; changed: refused (Refused.Own)", func(t *testing.T) {
		e := eng.New(t)
		defer e.Close()
		putKeys(t, e, "a", fk("k", "1"), "1")
		r := own(t, e, "a", "", "")
		w := writer(t, e, "a")
		c, d := blk("a one")
		must(t, w.Begin())
		must(t, w.Put(c, d))
		must(t, w.PutKey([]byte(fk("k", "2")), []byte("2"))) // the batch's own write is not what was read
		must(t, w.Hold(r))
		must(t, w.Commit())
		klo, khi := fact("k")
		stale := own(t, e, "a", klo, khi)
		putKeys(t, e, "a", fk("k", "3"), "3")
		_, err := relying(t, writer(t, e, "a"), "a two", stale)
		wantOwnRefused(t, err)
	})
	t.Run("reads: an own read of a set named chain is of its own keys, never the chain area's", func(t *testing.T) {
		e := eng.New(t)
		defer e.Close()
		putKeys(t, e, store.ChainSource, fk("x", "1"), "own")
		putChainKeys(t, e, fk("x", "1"), "chain's")
		r := own(t, e, store.ChainSource, fk("x", "1"), fk("x", "1")+"\x00")
		putChainKeys(t, e, fk("x", "2"), "chain's next")
		_, err := relying(t, writer(t, e, store.ChainSource), "chain one", r) // the chain moved: not its read
		must(t, err)
		absent := own(t, e, store.ChainSource, fk("y", "1"), fk("y", "1")+"\x00")
		putKeys(t, e, store.ChainSource, fk("y", "1"), "own, new")
		_, err = relying(t, writer(t, e, store.ChainSource), "chain two", absent)
		wantOwnRefused(t, err)
	})
	t.Run("reads: Hold outside a batch is ErrNoBatch; a rollback drops the reads", func(t *testing.T) {
		e := eng.New(t)
		defer e.Close()
		w := writer(t, e, "a")
		lo, hi := fact("f")
		if err := w.Hold(own(t, e, "a", lo, hi)); !errors.Is(err, store.ErrNoBatch) {
			t.Fatal(err)
		}
		stale := store.Range{Lo: []byte(lo), Hi: []byte(hi)}
		putKeys(t, e, "a", fk("f", "1"), "1")
		must(t, w.Begin())
		must(t, w.Hold(stale))
		must(t, w.Rollback())
		_, err := relying(t, w, "a one")
		must(t, err)
	})
	runNotes(t, eng)
}

// prefix: the bounds of every version of every fact name starts ([v‖name, v‖name+1)).
func prefix(name string) (string, string) {
	hi := []byte("v" + name)
	hi[len(hi)-1]++
	return "v" + name, string(hi)
}

// runNotes: what a read is noted by (kernel-app-agreed §3: "its version was x"; a lookup by prefix or
// range by the names and versions it returned, read again at the write) — what refuses a write that
// relied on it, and what does not.
func runNotes(t *testing.T, eng Engine) {
	t.Run("notes: a range read whose set of names changes is refused — a new name under it", func(t *testing.T) {
		e := eng.New(t)
		defer e.Close()
		putKeys(t, e, "a", fk("x/a", "1"), "a1", fk("x/b", "1"), "b1")
		lo, hi := prefix("x/")
		r := own(t, e, "a", lo, hi)
		putKeys(t, e, "a", fk("x/c", "1"), "c1")
		_, err := relying(t, writer(t, e, "a"), "a one", r)
		wantOwnRefused(t, err)
		wantViewTip(t, e, "a", nil)
	})
	t.Run("notes: a range read where one returned name gets a newer version is refused; a by-name read too", func(t *testing.T) {
		e := eng.New(t)
		defer e.Close()
		putKeys(t, e, "a", fk("x/a", "1"), "a1", fk("x/b", "1"), "b1", fk("f", "1"), "f1")
		lo, hi := prefix("x/")
		r := own(t, e, "a", lo, hi)
		flo, fhi := fact("f")
		byName := own(t, e, "a", flo, fhi)
		putKeys(t, e, "a", fk("x/a", "2"), "a2", fk("f", "2"), "f2")
		for _, x := range []store.Range{r, byName} {
			_, err := relying(t, writer(t, e, "a"), "a one", x)
			wantOwnRefused(t, err)
		}
		wantViewTip(t, e, "a", nil)
	})
	t.Run("notes: a by-name read of an absent fact is refused once the fact exists", func(t *testing.T) {
		e := eng.New(t)
		defer e.Close()
		flo, fhi := fact("f")
		mine := own(t, e, "a", flo, fhi)
		putKeys(t, e, "a", fk("f", "1"), "f1")
		_, err := relying(t, writer(t, e, "a"), "a one", mine)
		wantOwnRefused(t, err)
		wantViewTip(t, e, "a", nil)
	})
	t.Run("notes: an unrelated write does not refuse — a name outside the range, the same name in another set, a chain fact", func(t *testing.T) {
		e := eng.New(t)
		defer e.Close()
		putKeys(t, e, "a", fk("x/a", "1"), "a1", fk("f", "1"), "f1")
		lo, hi := prefix("x/")
		flo, fhi := fact("f")
		rs := []store.Range{own(t, e, "a", lo, hi), own(t, e, "a", flo, fhi)}
		putKeys(t, e, "a", fk("y/a", "1"), "y1")
		putKeys(t, e, "c", fk("f", "2"), "c's f")
		putChainKeys(t, e, fk("g", "1"), "g1", fk("tx/2", "1"), "pending")
		tip, err := relying(t, writer(t, e, "a"), "a one", rs...)
		must(t, err)
		wantViewTip(t, e, "a", tip)
	})
}

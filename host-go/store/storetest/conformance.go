// Package storetest is the conformance suite every engine runs (plan-go-host.md GH2): I.1's semantics
// case by case, batches, read-only sets, the chain exception, concurrent sets, a reader beside a
// writer, reopen; the crash test (crash.go: SIGKILL at random points, David's requirement (a)) and
// the open-time test (opentime.go, requirement (b)).
package storetest

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"sync"
	"testing"

	"github.com/shruggr/skein/host-go/store"
)

// Engine describes the engine under test.
type Engine struct {
	// Spec: a fresh, empty store's spec (each call a new one), e.g. "sqlite:<tmp>/s.sqlite".
	Spec func(t testing.TB) string
	// Persistent: the data outlives Close (a reopen of the same spec sees it).
	Persistent bool
}

// RawCID: the binary CIDv1 (raw codec 0x55, sha2-256) of b.
func RawCID(b []byte) []byte {
	d := sha256.Sum256(b)
	return append([]byte{0x01, 0x55, 0x12, 0x20}, d[:]...)
}

func blk(s string) ([]byte, []byte) { b := []byte(s); return RawCID(b), b }

func open(t testing.TB, spec string) store.Engine {
	t.Helper()
	e, err := store.Open(spec)
	if err != nil {
		t.Fatalf("open %s: %v", spec, err)
	}
	return e
}

func set(t testing.TB, e store.Engine, name string, ro bool) store.Set {
	t.Helper()
	s, err := e.Set(name, ro)
	if err != nil {
		t.Fatalf("set %s: %v", name, err)
	}
	return s
}

func must(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func wantGet(t testing.TB, s store.Set, cid, want []byte) {
	t.Helper()
	got, ok, err := s.Get(cid)
	must(t, err)
	if want == nil {
		if ok {
			t.Fatalf("Get %x: present (%q), want absent", cid, got)
		}
		if h, err := s.Has(cid); err != nil || h {
			t.Fatalf("Has %x: %v %v, want false", cid, h, err)
		}
		return
	}
	if !ok || !bytes.Equal(got, want) {
		t.Fatalf("Get %x: %q %v, want %q", cid, got, ok, want)
	}
	if h, err := s.Has(cid); err != nil || !h {
		t.Fatalf("Has %x: %v %v, want true", cid, h, err)
	}
}

func wantPtr(t testing.TB, s store.Set, name string, want []byte) {
	t.Helper()
	got, ok, err := s.Pointer(name)
	must(t, err)
	if want == nil {
		if ok {
			t.Fatalf("Pointer %s: %x, want absent", name, got)
		}
		return
	}
	if !ok || !bytes.Equal(got, want) {
		t.Fatalf("Pointer %s: %x %v, want %x", name, got, ok, want)
	}
}

func entries(t testing.TB, s store.Set) [][2][]byte {
	t.Helper()
	var out [][2][]byte
	must(t, s.Entries(func(c, d []byte) error { out = append(out, [2][]byte{c, d}); return nil }))
	return out
}

// Run: the conformance suite on one engine.
func Run(t *testing.T, eng Engine) {
	t.Run("absent", func(t *testing.T) {
		e := open(t, eng.Spec(t))
		defer e.Close()
		s := set(t, e, "a", false)
		c, _ := blk("x")
		wantGet(t, s, c, nil)
		wantPtr(t, s, "state", nil)
		if s.ReadOnly() {
			t.Fatal("a writable set says ReadOnly")
		}
	})

	t.Run("put outside a batch is written at once; slices are the caller's", func(t *testing.T) {
		e := open(t, eng.Spec(t))
		defer e.Close()
		s := set(t, e, "a", false)
		c, d := blk("hello")
		in := append([]byte(nil), d...)
		must(t, s.Put(c, in))
		in[0] = 'X'
		other := set(t, e, "a", true)
		wantGet(t, other, c, d)
		got, _, _ := s.Get(c)
		got[0] = 'Y'
		wantGet(t, s, c, d)
	})

	t.Run("put of a CID already present changes nothing", func(t *testing.T) {
		e := open(t, eng.Spec(t))
		defer e.Close()
		s := set(t, e, "a", false)
		c, d := blk("one")
		must(t, s.Put(c, d))
		must(t, s.Put(c, []byte("different")))
		wantGet(t, s, c, d)
		must(t, s.Begin())
		must(t, s.Put(c, []byte("different again")))
		wantGet(t, s, c, d)
		must(t, s.Commit())
		wantGet(t, s, c, d)
		// Another set putting it: it holds it too; the bytes stay.
		b := set(t, e, "b", false)
		must(t, b.Put(c, []byte("from b")))
		wantGet(t, b, c, d)
	})

	t.Run("a batch: reads see it first, others see it at commit, whole", func(t *testing.T) {
		e := open(t, eng.Spec(t))
		defer e.Close()
		s := set(t, e, "a", false)
		other := set(t, e, "a", true)
		c1, d1 := blk("b1")
		c2, d2 := blk("b2")
		p0, _ := blk("p0")
		p1, _ := blk("p1")
		must(t, s.SetPointer("state", p0))
		must(t, s.Begin())
		must(t, s.Put(c1, d1))
		must(t, s.Put(c2, d2))
		must(t, s.SetPointer("state", p1))
		wantGet(t, s, c1, d1)
		wantPtr(t, s, "state", p1)
		wantGet(t, other, c1, nil)
		wantPtr(t, other, "state", p0)
		if n := len(entries(t, other)); n != 0 {
			t.Fatalf("entries before commit: %d", n)
		}
		must(t, s.Commit())
		wantGet(t, other, c1, d1)
		wantGet(t, other, c2, d2)
		wantPtr(t, other, "state", p1)
		// Commit with no batch, and of an empty batch: success.
		must(t, s.Commit())
		must(t, s.Begin())
		must(t, s.Commit())
	})

	t.Run("rollback drops the batch; begin drops an open one", func(t *testing.T) {
		e := open(t, eng.Spec(t))
		defer e.Close()
		s := set(t, e, "a", false)
		c1, d1 := blk("r1")
		c2, d2 := blk("r2")
		p, _ := blk("p")
		must(t, s.Begin())
		must(t, s.Put(c1, d1))
		must(t, s.SetPointer("state", p))
		must(t, s.Rollback())
		wantGet(t, s, c1, nil)
		wantPtr(t, s, "state", nil)
		must(t, s.Begin())
		must(t, s.Put(c1, d1))
		must(t, s.Begin())
		must(t, s.Put(c2, d2))
		must(t, s.Commit())
		wantGet(t, s, c1, nil)
		wantGet(t, s, c2, d2)
		must(t, s.Rollback())
		wantGet(t, s, c2, d2)
	})

	t.Run("pointers: per set, overwritten, buffered in a batch", func(t *testing.T) {
		e := open(t, eng.Spec(t))
		defer e.Close()
		a := set(t, e, "a", false)
		b := set(t, e, "b", false)
		ch := set(t, e, store.ChainSet, false)
		p1, _ := blk("1")
		p2, _ := blk("2")
		must(t, a.SetPointer("state", p1))
		must(t, a.SetPointer("other", p2))
		must(t, a.SetPointer("state", p2))
		wantPtr(t, a, "state", p2)
		wantPtr(t, a, "other", p2)
		wantPtr(t, b, "state", nil)
		must(t, ch.SetPointer(store.ChainSet, p1))
		wantPtr(t, a, store.ChainSet, nil) // the chain exception is blocks only
	})

	t.Run("read only: refuses writes, writes nothing", func(t *testing.T) {
		e := open(t, eng.Spec(t))
		defer e.Close()
		w := set(t, e, "a", false)
		c0, d0 := blk("there")
		must(t, w.Put(c0, d0))
		r := set(t, e, "a", true)
		if !r.ReadOnly() {
			t.Fatal("ReadOnly false")
		}
		c, d := blk("ro")
		if r.Put(c, d) == nil {
			t.Fatal("Put on a read-only set succeeded")
		}
		if r.SetPointer("state", c) == nil {
			t.Fatal("SetPointer on a read-only set succeeded")
		}
		must(t, r.Begin())
		if r.Put(c, d) == nil {
			t.Fatal("Put in a read-only set's batch succeeded")
		}
		must(t, r.Commit())
		must(t, r.Begin())
		must(t, r.Rollback())
		wantGet(t, w, c, nil)
		wantPtr(t, w, "state", nil)
		wantGet(t, r, c0, d0)
	})

	t.Run("the chain exception", func(t *testing.T) {
		e := open(t, eng.Spec(t))
		defer e.Close()
		ch := set(t, e, store.ChainSet, false)
		a := set(t, e, "a", false)
		b := set(t, e, "b", false)
		hc, hd := blk("header")
		ac, ad := blk("a's")
		bc, bd := blk("b's")
		must(t, ch.Put(hc, hd))
		must(t, a.Put(ac, ad))
		must(t, b.Put(bc, bd))
		wantGet(t, a, hc, hd)
		wantGet(t, b, hc, hd)
		wantGet(t, set(t, e, "a", true), hc, hd)
		wantGet(t, a, bc, nil) // another instance's block: absent
		wantGet(t, b, ac, nil)
		wantGet(t, ch, ac, nil) // the chain set has no exception of its own
		if got := entries(t, a); len(got) != 1 || !bytes.Equal(got[0][0], ac) {
			t.Fatalf("a's entries: %d, want only its own", len(got))
		}
		// A set putting a chain block holds it then.
		must(t, a.Put(hc, hd))
		if got := entries(t, a); len(got) != 2 {
			t.Fatalf("a's entries after putting the header: %d", len(got))
		}
		if got := entries(t, ch); len(got) != 1 {
			t.Fatalf("the chain's entries: %d", len(got))
		}
	})

	t.Run("entries in CID byte order; sets", func(t *testing.T) {
		e := open(t, eng.Spec(t))
		defer e.Close()
		a := set(t, e, "a", false)
		var cids [][]byte
		for i := 0; i < 200; i++ {
			c, d := blk(fmt.Sprint("e", i))
			cids = append(cids, c)
			must(t, a.Put(c, d))
		}
		// A CID that is another's prefix sorts first.
		short := []byte{0x01, 0x55}
		must(t, a.Put(short, []byte("short")))
		got := entries(t, a)
		if len(got) != 201 {
			t.Fatalf("%d entries", len(got))
		}
		for i := 1; i < len(got); i++ {
			if bytes.Compare(got[i-1][0], got[i][0]) >= 0 {
				t.Fatalf("entries out of order at %d", i)
			}
		}
		if !bytes.Equal(got[0][0], short) {
			t.Fatalf("the prefix CID is not first")
		}
		for _, x := range got {
			if !bytes.Equal(x[0], short) && !bytes.Equal(RawCID(x[1]), x[0]) {
				t.Fatalf("entry %x carries the wrong bytes", x[0])
			}
		}
		b := set(t, e, "b", false)
		p, _ := blk("p")
		must(t, b.SetPointer("state", p))
		ch := set(t, e, store.ChainSet, false)
		must(t, ch.Put(blk("h")))
		sets, err := e.Sets()
		must(t, err)
		if fmt.Sprint(sets) != fmt.Sprint([]string{"a", "b", store.ChainSet}) {
			t.Fatalf("sets: %v", sets)
		}
	})

	t.Run("sets used from goroutines at once; a reader beside a writer", func(t *testing.T) {
		e := open(t, eng.Spec(t))
		defer e.Close()
		const sets, steps, per = 6, 40, 5
		var wg sync.WaitGroup
		errs := make(chan error, sets*2)
		for i := 0; i < sets; i++ {
			name := fmt.Sprint("inst-", i)
			w, err := e.Set(name, false)
			must(t, err)
			r, err := e.Set(name, true)
			must(t, err)
			wg.Add(2)
			done := make(chan struct{})
			go func() { // the writer: a batch a step, the pointer last
				defer wg.Done()
				defer close(done)
				for s := 0; s < steps; s++ {
					if err := w.Begin(); err != nil {
						errs <- err
						return
					}
					var last []byte
					for k := 0; k < per; k++ {
						c, d := blk(fmt.Sprint(name, "/", s, "/", k))
						if err := w.Put(c, d); err != nil {
							errs <- err
							return
						}
						last = c
					}
					if err := w.SetPointer("state", last); err != nil {
						errs <- err
						return
					}
					if err := w.Commit(); err != nil {
						errs <- err
						return
					}
				}
			}()
			go func() { // the reader: whatever pointer it sees names a block it can read
				defer wg.Done()
				for {
					select {
					case <-done:
						return
					default:
					}
					p, ok, err := r.Pointer("state")
					if err != nil {
						errs <- err
						return
					}
					if ok {
						if _, has, err := r.Get(p); err != nil || !has {
							errs <- fmt.Errorf("%s: the pointer %x names a block the reader cannot read (%v)", name, p, err)
							return
						}
					}
				}
			}()
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Fatal(err)
		}
		for i := 0; i < sets; i++ {
			name := fmt.Sprint("inst-", i)
			if n := len(entries(t, set(t, e, name, true))); n != steps*per {
				t.Fatalf("%s: %d entries, want %d", name, n, steps*per)
			}
		}
	})

	t.Run("bundle round trip", func(t *testing.T) {
		e := open(t, eng.Spec(t))
		defer e.Close()
		a := set(t, e, "a", false)
		ch := set(t, e, store.ChainSet, false)
		for i := 0; i < 20; i++ {
			must(t, a.Put(blk(fmt.Sprint("a", i))))
			must(t, ch.Put(blk(fmt.Sprint("h", i))))
		}
		must(t, a.Put(blk("h3"))) // in both: once in the bundle
		p, _ := blk("a7")
		must(t, a.SetPointer("state", p))
		must(t, a.SetPointer("aaa", p))
		b1, err := store.WriteBundle(e, "a")
		must(t, err)
		e2 := open(t, eng.Spec(t))
		defer e2.Close()
		must(t, store.ReadBundle(e2, "a", b1))
		b2, err := store.WriteBundle(e2, "a")
		must(t, err)
		if !bytes.Equal(b1, b2) {
			t.Fatalf("bundle round trip differs (%d vs %d bytes)", len(b1), len(b2))
		}
		if n := len(entries(t, set(t, e2, "a", true))); n != 40 {
			t.Fatalf("%d entries after ReadBundle, want 40", n)
		}
		wantPtr(t, set(t, e2, "a", true), "state", p)
	})

	if !eng.Persistent {
		return
	}
	t.Run("reopen: what was committed is there; an open batch is not", func(t *testing.T) {
		spec := eng.Spec(t)
		e := open(t, spec)
		a := set(t, e, "a", false)
		c1, d1 := blk("kept")
		c2, d2 := blk("lost")
		p1, _ := blk("p1")
		p2, _ := blk("p2")
		must(t, a.Begin())
		must(t, a.Put(c1, d1))
		must(t, a.SetPointer("state", p1))
		must(t, a.Commit())
		must(t, a.Begin())
		must(t, a.Put(c2, d2))
		must(t, a.SetPointer("state", p2))
		must(t, e.Close())
		e = open(t, spec)
		defer e.Close()
		a = set(t, e, "a", true)
		wantGet(t, a, c1, d1)
		wantGet(t, a, c2, nil)
		wantPtr(t, a, "state", p1)
	})
}

// Package storetest is the suite every store engine runs (wp/H2-plan.md §11): the contract case
// by case (conformance.go), concurrency (concurrent.go), and for engines that persist the crash
// test (crash.go: SIGKILL at random moments; David 2026-11-30, never point at unsaved data) and the
// open-time test (opentime.go: no long rebuild on open).
package storetest

import (
	"bytes"
	"errors"
	"fmt"
	"testing"

	"github.com/shruggr/skein/gohost/store"
)

// Node is the node handle every suite engine is opened with.
const Node = "node"

// Engine describes the engine under test.
type Engine struct {
	// New: a fresh, empty engine (node handle Node).
	New func(t testing.TB) store.Engine
	// Persistent engines also give: a fresh directory, and an open of a directory (node Node).
	Persistent bool
	Dir        func(t testing.TB) string
	OpenDir    func(dir string) (store.Engine, error)
}

func blk(s string) ([]byte, []byte) { b := []byte(s); return RawCID(b), b }

func must(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func writer(t testing.TB, e store.Engine, set string) store.Store {
	t.Helper()
	s, err := e.Writer(set)
	must(t, err)
	return s
}

func view(t testing.TB, e store.Engine, set string) store.View {
	t.Helper()
	v, err := e.View(set)
	must(t, err)
	return v
}

func wantGet(t testing.TB, s store.Store, cid, want []byte) {
	t.Helper()
	got, ok, err := s.Get(cid)
	must(t, err)
	h, herr := s.Has(cid)
	must(t, herr)
	if want == nil {
		if ok || h {
			t.Fatalf("Get %x: present (%q, has %v), want absent", cid, got, h)
		}
		return
	}
	if !ok || !bytes.Equal(got, want) || !h {
		t.Fatalf("Get %x: %q %v (has %v), want %q", cid, got, ok, h, want)
	}
}

func wantPtr(t testing.TB, s store.Store, name string, want []byte) {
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

// move: one batch moving name from expected to cid, with blocks put in it.
func move(s store.Store, name string, cid, expected []byte, blocks ...[]byte) error {
	if err := s.Begin(); err != nil {
		return err
	}
	for _, b := range blocks {
		if err := s.Put(RawCID(b), b); err != nil {
			s.Rollback()
			return err
		}
	}
	if err := s.SetPointer(name, cid, expected); err != nil {
		s.Rollback()
		return err
	}
	return s.Commit()
}

// Run: the conformance suite on one engine.
func Run(t *testing.T, eng Engine) {
	t.Run("absent", func(t *testing.T) {
		e := eng.New(t)
		defer e.Close()
		c, _ := blk("x")
		wantGet(t, writer(t, e, "a"), c, nil)
		wantPtr(t, writer(t, e, "a"), "state", nil)
		v := view(t, e, "a")
		if v.At() != nil {
			t.Fatalf("a set with no state: At %x", v.At())
		}
		wantPtr(t, v, "state", nil)
	})

	t.Run("put outside a batch is written at once; slices are the caller's", func(t *testing.T) {
		e := eng.New(t)
		defer e.Close()
		s := writer(t, e, "a")
		c, d := blk("hello")
		in := append([]byte(nil), d...)
		must(t, s.Put(c, in))
		in[0] = 'X'
		wantGet(t, view(t, e, "a"), c, d)
		got, _, _ := s.Get(c)
		got[0] = 'Y'
		wantGet(t, s, c, d)
	})

	t.Run("put of a stored CID keeps its bytes; another set holds it too", func(t *testing.T) {
		e := eng.New(t)
		defer e.Close()
		s := writer(t, e, "a")
		c, d := blk("one")
		must(t, s.Put(c, d))
		must(t, s.Put(c, []byte("different")))
		wantGet(t, s, c, d)
		must(t, s.Begin())
		must(t, s.Put(c, []byte("different again")))
		wantGet(t, s, c, d)
		must(t, s.Commit())
		wantGet(t, s, c, d)
		b := writer(t, e, "b")
		wantGet(t, b, c, nil)
		must(t, b.Put(c, []byte("from b")))
		wantGet(t, b, c, d)
	})

	t.Run("a batch: the writer reads it first, a view sees it at commit, whole", func(t *testing.T) {
		e := eng.New(t)
		defer e.Close()
		s := writer(t, e, "a")
		c1, d1 := blk("b1")
		c2, d2 := blk("b2")
		p0, _ := blk("p0")
		p1, _ := blk("p1")
		must(t, move(s, "state", p0, nil))
		must(t, s.Begin())
		must(t, s.Put(c1, d1))
		must(t, s.Put(c2, d2))
		must(t, s.SetPointer("state", p1, p0))
		wantGet(t, s, c1, d1)
		wantPtr(t, s, "state", p1)
		v := view(t, e, "a")
		wantGet(t, v, c1, nil)
		wantPtr(t, v, "state", p0)
		must(t, s.Commit())
		v = view(t, e, "a")
		wantGet(t, v, c1, d1)
		wantGet(t, v, c2, d2)
		wantPtr(t, v, "state", p1)
		must(t, s.Commit()) // no batch
		must(t, s.Begin())
		must(t, s.Commit()) // an empty batch
	})

	t.Run("rollback drops the batch; begin drops an open one", func(t *testing.T) {
		e := eng.New(t)
		defer e.Close()
		s := writer(t, e, "a")
		c1, d1 := blk("r1")
		c2, d2 := blk("r2")
		p, _ := blk("p")
		must(t, s.Begin())
		must(t, s.Put(c1, d1))
		must(t, s.SetPointer("state", p, nil))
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

	t.Run("pointers are per set", func(t *testing.T) {
		e := eng.New(t)
		defer e.Close()
		a := writer(t, e, "a")
		p1, _ := blk("1")
		p2, _ := blk("2")
		must(t, move(a, "state", p1, nil))
		must(t, move(a, "other", p2, nil))
		must(t, move(a, "state", p2, p1))
		wantPtr(t, a, "state", p2)
		wantPtr(t, a, "other", p2)
		wantPtr(t, view(t, e, "a"), "other", p2)
		wantPtr(t, writer(t, e, "b"), "state", nil)
		must(t, move(writer(t, e, store.ChainSet), store.ChainSet, p1, nil))
		wantPtr(t, a, store.ChainSet, nil) // the chain exception is blocks only
		wantPtr(t, view(t, e, "a"), store.ChainSet, nil)
	})

	t.Run("a view refuses every write and writes nothing", func(t *testing.T) {
		e := eng.New(t)
		defer e.Close()
		w := writer(t, e, "a")
		c0, d0 := blk("there")
		must(t, w.Put(c0, d0))
		v := view(t, e, "a")
		c, d := blk("ro")
		for name, err := range map[string]error{
			"Put":        v.Put(c, d),
			"Begin":      v.Begin(),
			"SetPointer": v.SetPointer("state", c, nil),
			"Commit":     v.Commit(),
		} {
			if !errors.Is(err, store.ErrReadOnly) {
				t.Fatalf("a view's %s: %v, want ErrReadOnly", name, err)
			}
		}
		must(t, v.Rollback())
		wantGet(t, w, c, nil)
		wantPtr(t, w, "state", nil)
		wantGet(t, v, c0, d0)
	})

	t.Run("read gates", func(t *testing.T) {
		e := eng.New(t)
		defer e.Close()
		put := func(set, s string) ([]byte, []byte) {
			c, d := blk(s)
			must(t, writer(t, e, set).Put(c, d))
			return c, d
		}
		hc, hd := put(store.ChainSet, "header")
		nc, nd := put(Node, "node's")
		ac, ad := put("a", "a's")
		bc, _ := put("b", "b's")
		// A writer of an instance: its own, then host/chain; not the node's, not another's.
		wa := writer(t, e, "a")
		wantGet(t, wa, ac, ad)
		wantGet(t, wa, hc, hd)
		wantGet(t, wa, nc, nil)
		wantGet(t, wa, bc, nil)
		// A view of an instance: its own, the node's, host/chain's; not another's.
		va := view(t, e, "a")
		wantGet(t, va, ac, ad)
		wantGet(t, va, nc, nd)
		wantGet(t, va, hc, hd)
		wantGet(t, va, bc, nil)
		// The node's writer and view: its own and host/chain's; not an instance's.
		for _, s := range []store.Store{writer(t, e, Node), view(t, e, Node)} {
			wantGet(t, s, nc, nd)
			wantGet(t, s, hc, hd)
			wantGet(t, s, ac, nil)
		}
		// host/chain reads only its own.
		for _, s := range []store.Store{writer(t, e, store.ChainSet), view(t, e, store.ChainSet)} {
			wantGet(t, s, hc, hd)
			wantGet(t, s, nc, nil)
			wantGet(t, s, ac, nil)
		}
		// Putting a chain block makes it the set's own as well.
		must(t, wa.Put(hc, hd))
		wantGet(t, wa, hc, hd)
	})

	t.Run("a view stays at the state it was opened at", func(t *testing.T) {
		e := eng.New(t)
		defer e.Close()
		w := writer(t, e, "a")
		p1, d1 := blk("s1")
		p2, d2 := blk("s2")
		must(t, move(w, "state", p1, nil, d1))
		v := view(t, e, "a")
		if !bytes.Equal(v.At(), p1) {
			t.Fatalf("At %x, want %x", v.At(), p1)
		}
		must(t, move(w, "state", p2, p1, d2))
		if !bytes.Equal(v.At(), p1) {
			t.Fatalf("At after a move: %x, want %x", v.At(), p1)
		}
		wantPtr(t, v, "state", p1)
		wantGet(t, v, p1, d1)
		wantPtr(t, w, "state", p2)
		if !bytes.Equal(view(t, e, "a").At(), p2) {
			t.Fatal("a new view is not at the new state")
		}
	})

	t.Run("a pointer moves only inside a batch", func(t *testing.T) {
		e := eng.New(t)
		defer e.Close()
		w := writer(t, e, "a")
		p, _ := blk("p")
		if err := w.SetPointer("state", p, nil); !errors.Is(err, store.ErrNoBatch) {
			t.Fatalf("SetPointer outside a batch: %v, want ErrNoBatch", err)
		}
		wantPtr(t, w, "state", nil)
	})

	t.Run("the compare: absent, present, stale, matching", func(t *testing.T) {
		e := eng.New(t)
		defer e.Close()
		w := writer(t, e, "a")
		p1, _ := blk("p1")
		p2, _ := blk("p2")
		p3, _ := blk("p3")
		must(t, move(w, "state", p1, nil))                                            // must not exist: it does not
		if err := move(w, "state", p2, nil); !errors.Is(err, store.ErrPointerMoved) { // it does now
			t.Fatalf("expected absent over a present pointer: %v", err)
		}
		if err := move(w, "state", p2, []byte{}); !errors.Is(err, store.ErrPointerMoved) { // empty = absent
			t.Fatalf("expected empty over a present pointer: %v", err)
		}
		lost, lostBytes := blk("the moved batch's block")
		if err := move(w, "state", p3, p2, lostBytes); !errors.Is(err, store.ErrPointerMoved) { // stale
			t.Fatalf("a stale expected: %v", err)
		}
		wantGet(t, w, lost, nil)
		wantGet(t, view(t, e, "a"), lost, nil)
		wantPtr(t, w, "state", p1)
		if !bytes.Equal(view(t, e, "a").At(), p1) {
			t.Fatal("a refused move changed the durable state")
		}
		must(t, move(w, "state", p2, p1)) // matching
		wantPtr(t, w, "state", p2)
	})

	t.Run("the compare: two pointers in one batch, one stale, neither moves", func(t *testing.T) {
		e := eng.New(t)
		defer e.Close()
		w := writer(t, e, "a")
		x, _ := blk("x")
		y, _ := blk("y")
		must(t, move(w, "one", x, nil))
		must(t, move(w, "two", x, nil))
		must(t, w.Begin())
		must(t, w.SetPointer("one", y, x))
		must(t, w.SetPointer("two", y, y)) // stale
		if err := w.Commit(); !errors.Is(err, store.ErrPointerMoved) {
			t.Fatalf("commit: %v", err)
		}
		wantPtr(t, w, "one", x)
		wantPtr(t, w, "two", x)
		// The same name twice in one batch: the second must expect the first's value.
		must(t, w.Begin())
		must(t, w.SetPointer("one", y, x))
		must(t, w.SetPointer("one", x, y))
		must(t, w.Commit())
		wantPtr(t, w, "one", x)
		must(t, w.Begin())
		must(t, w.SetPointer("one", y, x))
		must(t, w.SetPointer("one", x, x)) // not the batch's own value
		if err := w.Commit(); !errors.Is(err, store.ErrPointerMoved) {
			t.Fatalf("a second move not expecting the first: %v", err)
		}
		wantPtr(t, w, "one", x)
	})

	t.Run("host records", func(t *testing.T) {
		e := eng.New(t)
		defer e.Close()
		must(t, e.PutRecords(
			store.KV{Key: store.InstanceKey("ov2"), Value: []byte("two")},
			store.KV{Key: store.InstanceKey("ov1"), Value: []byte("one")},
			store.KV{Key: []byte("W"), Value: []byte("floor")},
		))
		v, ok, err := e.Record(store.InstanceKey("ov1"))
		must(t, err)
		if !ok || string(v) != "one" {
			t.Fatalf("Record: %q %v", v, ok)
		}
		if _, ok, _ := e.Record(store.InstanceKey("ov3")); ok {
			t.Fatal("an absent record is present")
		}
		var got []string
		must(t, e.ScanRecords([]byte{'i'}, func(k, v []byte) error {
			got = append(got, string(k)+"="+string(v))
			return nil
		}))
		if fmt.Sprint(got) != "[iov1=one iov2=two]" {
			t.Fatalf("ScanRecords: %v", got)
		}
		for _, k := range [][]byte{nil, {'b'}, {'m', 1}, {'p', 'x'}} {
			if err := e.PutRecords(store.KV{Key: k, Value: []byte("x")}); !errors.Is(err, store.ErrNotRecord) {
				t.Fatalf("PutRecords %q: %v, want ErrNotRecord", k, err)
			}
			if _, _, err := e.Record(k); !errors.Is(err, store.ErrNotRecord) {
				t.Fatalf("Record %q: %v", k, err)
			}
			if err := e.ScanRecords(k, func(k, v []byte) error { return nil }); !errors.Is(err, store.ErrNotRecord) {
				t.Fatalf("ScanRecords %q: %v", k, err)
			}
		}
		// A refused key leaves the others of its call unwritten.
		if err := e.PutRecords(store.KV{Key: store.InstanceKey("ov9"), Value: nil}, store.KV{Key: []byte("bad")}); err == nil {
			t.Fatal("a call with a block key was written")
		}
		if _, ok, _ := e.Record(store.InstanceKey("ov9")); ok {
			t.Fatal("part of a refused PutRecords was written")
		}
		// DeleteRecords: the records go; an absent key is nothing; a refused key deletes nothing.
		must(t, e.DeleteRecords(store.InstanceKey("ov2"), []byte("W"), store.InstanceKey("ov8")))
		if _, ok, _ := e.Record(store.InstanceKey("ov2")); ok {
			t.Fatal("a deleted record is present")
		}
		if err := e.DeleteRecords(store.InstanceKey("ov1"), []byte("bad")); !errors.Is(err, store.ErrNotRecord) {
			t.Fatalf("DeleteRecords with a block key: %v", err)
		}
		got = nil
		must(t, e.ScanRecords([]byte{'i'}, func(k, v []byte) error {
			got = append(got, string(k)+"="+string(v))
			return nil
		}))
		if fmt.Sprint(got) != "[iov1=one]" {
			t.Fatalf("ScanRecords after DeleteRecords: %v", got)
		}
	})

	t.Run("delete a set", func(t *testing.T) {
		e := eng.New(t)
		defer e.Close()
		s := writer(t, e, "boot/x")
		c, d := blk("shared")
		o, od := blk("only scratch")
		p, _ := blk("p")
		must(t, s.Put(c, d))
		must(t, s.Put(o, od))
		must(t, move(s, "state", p, nil))
		a := writer(t, e, "a")
		must(t, a.Put(c, d))
		must(t, e.DeleteSet("boot/x"))
		wantGet(t, s, c, nil)
		wantGet(t, s, o, nil)
		wantPtr(t, s, "state", nil)
		if view(t, e, "boot/x").At() != nil {
			t.Fatal("a deleted set's view has a state")
		}
		wantGet(t, a, c, d)
		must(t, move(s, "state", p, nil)) // the set may be made again
	})

	t.Run("delete a set without a host record (a failed boot); refused for an instance", func(t *testing.T) {
		e := eng.New(t)
		defer e.Close()
		// A set a boot left with blocks and a state pointer, and no host record: deleted, booted again.
		left := writer(t, e, "ov1")
		c, d := blk("genesis")
		must(t, move(left, "state", c, nil, d))
		must(t, e.DeleteSet("ov1"))
		wantGet(t, left, c, nil)
		wantPtr(t, left, "state", nil)
		must(t, move(left, "state", c, nil, d))
		// Once the host wrote its record, the set is an instance: refused, nothing removed.
		must(t, e.PutRecords(store.KV{Key: store.InstanceKey("ov1"), Value: []byte("rec")}))
		if err := e.DeleteSet("ov1"); !errors.Is(err, store.ErrInstance) {
			t.Fatalf("DeleteSet of an instance: %v, want ErrInstance", err)
		}
		wantGet(t, left, c, d)
		wantPtr(t, left, "state", c)
		if !bytes.Equal(view(t, e, "ov1").At(), c) {
			t.Fatal("a refused DeleteSet changed the durable state")
		}
		// Another set's record does not protect this one.
		must(t, writer(t, e, "ov2").Put(c, d))
		must(t, e.DeleteSet("ov2"))
		wantGet(t, writer(t, e, "ov2"), c, nil)
	})

	t.Run("names", func(t *testing.T) {
		e := eng.New(t)
		defer e.Close()
		for _, n := range []string{"", "a\x00b"} {
			if _, err := e.Writer(n); !errors.Is(err, store.ErrBadName) {
				t.Fatalf("Writer %q: %v", n, err)
			}
			if _, err := e.View(n); !errors.Is(err, store.ErrBadName) {
				t.Fatalf("View %q: %v", n, err)
			}
			if err := e.DeleteSet(n); !errors.Is(err, store.ErrBadName) {
				t.Fatalf("DeleteSet %q: %v", n, err)
			}
		}
		// "a" and "ab" are different sets: the 0x00 separator keeps their keys apart.
		c, d := blk("in ab")
		must(t, writer(t, e, "ab").Put(c, d))
		wantGet(t, writer(t, e, "a"), c, nil)
	})

	if !eng.Persistent {
		return
	}
	t.Run("reopen: what was committed is there; an open batch is not", func(t *testing.T) {
		dir := eng.Dir(t)
		e, err := eng.OpenDir(dir)
		must(t, err)
		a := writer(t, e, "a")
		c1, d1 := blk("kept")
		c2, d2 := blk("lost")
		p1, _ := blk("p1")
		p2, _ := blk("p2")
		must(t, move(a, "state", p1, nil, d1))
		must(t, a.Begin())
		must(t, a.Put(c2, d2))
		must(t, a.SetPointer("state", p2, p1))
		must(t, e.PutRecords(store.KV{Key: store.InstanceKey("a"), Value: []byte("rec")}))
		must(t, e.Close())
		e, err = eng.OpenDir(dir)
		must(t, err)
		defer e.Close()
		v := view(t, e, "a")
		wantGet(t, v, c1, d1)
		wantGet(t, v, c2, nil)
		wantPtr(t, v, "state", p1)
		if !bytes.Equal(v.At(), p1) {
			t.Fatal("the durable state after reopen")
		}
		if r, ok, _ := e.Record(store.InstanceKey("a")); !ok || string(r) != "rec" {
			t.Fatal("the record after reopen")
		}
		must(t, move(writer(t, e, "a"), "state", p2, p1)) // the compare after reopen
	})
}

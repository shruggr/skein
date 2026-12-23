package tell

import (
	"encoding/binary"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ipfs/go-cid"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/store"
	"github.com/shruggr/skein/gohost/store/mem"
	"github.com/shruggr/skein/gohost/store/pebble"
	"github.com/shruggr/skein/gohost/store/storetest"
)

// The tool over both stores (plan-host-events.md sections 4 and 9): saves made straight on the store
// (an instance's batch moving its `log` pointer, the chain area's commits), services that record what
// they are told.

func eachStore(t *testing.T, f func(t *testing.T, s store.Engine)) {
	t.Run("mem", func(t *testing.T) { f(t, mem.New()) })
	t.Run("pebble", func(t *testing.T) {
		p, err := pebble.Open(filepath.Join(t.TempDir(), "db"), pebble.Options{})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { p.Close() })
		f(t, p)
	})
}

// counting: a store whose Saves calls are recorded (where each began).
type counting struct {
	store.Engine
	mu    sync.Mutex
	froms []uint64
}

func (c *counting) Saves(from uint64, fn func(store.Save) error) error {
	c.mu.Lock()
	c.froms = append(c.froms, from)
	c.mu.Unlock()
	return c.Engine.Saves(from, fn)
}

func (c *counting) scans() []uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]uint64(nil), c.froms...)
}

// sets: the instances made and a version counter, for saves made straight on the store.
type sets struct {
	t    *testing.T
	st   store.Engine
	mu   sync.Mutex
	made map[string]bool
	n    uint64
}

func newSets(t *testing.T, st store.Engine) *sets {
	return &sets{t: t, st: st, made: map[string]bool{}}
}

// save: one batch of set h putting a version of each fact name (its record {name, n} a block of the
// same batch); h's first also a version of `kernel/step` (a settled step: it makes h an instance,
// store.Made). → the save's number.
func (s *sets) save(h string, names ...string) uint64 {
	s.t.Helper()
	w, err := s.st.Writer(h)
	if err != nil {
		s.t.Fatal(err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.n++
	must(s.t, w.Begin())
	for _, name := range names {
		b := dagcbor.MustEncode(map[string]any{"name": name, "n": int64(s.n)})
		c := storetest.RawCID(b)
		must(s.t, w.Put(c, b))
		cc, _ := cid.Cast(c)
		must(s.t, w.PutKey(append(store.FactPrefix(name, true), be64(s.n)...), dagcbor.MustEncode(cc)))
	}
	if !s.made[h] {
		step := storetest.RawCID([]byte(fmt.Sprint(h, " ", s.n)))
		must(s.t, w.Put(step, []byte(fmt.Sprint(h, " ", s.n))))
		sc, _ := cid.Cast(step)
		must(s.t, w.PutKey(append(store.FactPrefix(store.StepFact, true), be64(s.n)...), dagcbor.MustEncode(sc)))
	}
	low := s.st.Low()
	must(s.t, w.Commit())
	s.made[h] = true
	return low
}

// chain: one commit of the chain area putting a version of each fact name. → the save's number.
func (s *sets) chain(names ...string) uint64 {
	s.t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.n++
	var p store.ChainPart
	for _, name := range names {
		c, _ := cid.Cast(storetest.RawCID([]byte(name)))
		p.Puts = append(p.Puts, store.KV{Key: append(store.FactPrefix(name, true), be64(s.n)...), Value: dagcbor.MustEncode(c)})
	}
	low := s.st.Low()
	must(s.t, s.st.ChainCommit(p))
	return low
}

func must(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// told: a service's handler that records each Work told, and marks it done unless held.
type told struct {
	mu    sync.Mutex
	works []*Work
	hold  bool
	on    func(w *Work) // before the record (nil: none)
}

func (r *told) handle(w *Work) {
	if r.on != nil {
		r.on(w)
	}
	r.mu.Lock()
	r.works = append(r.works, w)
	hold := r.hold
	r.mu.Unlock()
	if !hold {
		w.Done()
	}
}

func (r *told) all() []*Work {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]*Work(nil), r.works...)
}

// lines: what was told, "number for name,name…" each.
func (r *told) lines() []string {
	var out []string
	for _, w := range r.all() {
		var ns []string
		for _, f := range w.Facts {
			ns = append(ns, f.Name)
		}
		out = append(out, fmt.Sprintf("%d %s %s", w.Number, w.For, strings.Join(ns, ",")))
	}
	return out
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	end := time.Now().Add(10 * time.Second)
	for !ok() {
		if time.Now().After(end) {
			t.Fatalf("not %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// stored: the progress the tool stored for the service (0: none).
func stored(t *testing.T, st store.Engine, service string) uint64 {
	t.Helper()
	v, ok, err := st.Record(recordKey(service, 'p', nil))
	must(t, err)
	if !ok {
		return 0
	}
	return binary.BigEndian.Uint64(v)
}

func newTool(t *testing.T, c Config, svs ...Service) *Tool {
	t.Helper()
	tl, err := New(c, svs...)
	must(t, err)
	t.Cleanup(func() { tl.Close() })
	return tl
}

// A service's declaration is checked: a name, unique, no 0x00, a handler.
func TestNewRefuses(t *testing.T) {
	h := func(*Work) {}
	st := mem.New()
	for _, c := range []struct {
		c   Config
		svs []Service
	}{
		{Config{}, nil},
		{Config{Store: st}, []Service{{Handle: h}}},
		{Config{Store: st}, []Service{{Name: "a\x00b", Handle: h}}},
		{Config{Store: st}, []Service{{Name: "a", Handle: h}, {Name: "a", Handle: h}}},
		{Config{Store: st}, []Service{{Name: "a"}}},
	} {
		if _, err := New(c.c, c.svs...); err == nil {
			t.Fatalf("%+v made a tool", c)
		}
	}
}

// Each service is told the saves its patterns match, in order, with only the facts matched: an
// instance's facts of any handle or of one, the chain area's; a name prefix. A durable service's
// progress never passes Low() or a number told and not done; once every Work is done it is Low().
func TestToldAndProgress(t *testing.T) {
	eachStore(t, func(t *testing.T, st store.Engine) {
		s := newSets(t, st)
		d := &told{hold: true}
		l, c := &told{}, &told{}
		tl := newTool(t, Config{Store: st},
			Service{Name: "d", Durable: true, Patterns: []Pattern{{Prefix: "x/"}}, Handle: d.handle},
			Service{Name: "l", Patterns: []Pattern{{Source: "a"}}, Handle: l.handle},
			Service{Name: "c", Durable: true, Patterns: []Pattern{{Chain: true, Prefix: "chain/t"}}, Handle: c.handle})
		must(t, tl.Start())
		n1 := s.save("a", "x/1", "y/1")
		n2 := s.save("b", "y/2")
		n3 := s.save("b", "x/3")
		n4 := s.chain("chain/tx/1", "chain/header/1")
		n5 := s.save("a", "x/5")
		eventually(t, "told", func() bool { return len(d.all()) == 3 && len(l.all()) == 2 && len(c.all()) == 1 })
		want := []string{fmt.Sprint(n1, "  x/1"), fmt.Sprint(n3, "  x/3"), fmt.Sprint(n5, "  x/5")}
		if got := d.lines(); !slices.Equal(got, want) {
			t.Fatalf("d told %v, want %v", got, want)
		}
		// a's first save also its first settled step (sets.save: `kernel/step`, what makes it an instance)
		if got := l.lines(); !slices.Equal(got, []string{fmt.Sprint(n1, "  x/1,y/1,kernel/step"), fmt.Sprint(n5, "  x/5")}) {
			t.Fatalf("l told %v", got)
		}
		if got := c.lines(); !slices.Equal(got, []string{fmt.Sprint(n4, "  chain/tx/1")}) {
			t.Fatalf("c told %v", got)
		}
		_ = n2
		// c's progress reaches Low(); d's stays at its first number not done.
		eventually(t, "c's progress at Low()", func() bool { return tl.Progress("c") == st.Low() })
		ws := d.all()
		ws[2].Done()
		ws[1].Done()
		ws[1].Done() // a second Done: nothing
		time.Sleep(20 * time.Millisecond)
		if p, sp := tl.Progress("d"), stored(t, st, "d"); p > n1 || sp > n1 {
			t.Fatalf("d's progress %d (stored %d) passed %d, told and not done", p, sp, n1)
		}
		ws[0].Done()
		eventually(t, "d's progress at Low()", func() bool { return tl.Progress("d") == st.Low() })
		if p := tl.Progress("d"); p > st.Low() {
			t.Fatalf("progress %d past Low() %d", p, st.Low())
		}
		if tl.Progress("l") != 0 {
			t.Fatal("a live service kept a progress")
		}
		// Work.Record: the fact's record from its source.
		rec, err := ws[0].Record(ws[0].Facts[0])
		if err != nil || rec["name"] != "x/1" {
			t.Fatalf("%v %v", rec, err)
		}
	})
}

// THE START: a durable service is fed the saves from its stored progress up to L0 (one read of the
// index, from that number), then what is reported; nothing below its progress is told again. A live
// service is told nothing saved before.
func TestStartFromProgress(t *testing.T) {
	eachStore(t, func(t *testing.T, base store.Engine) {
		st := &counting{Engine: base}
		s := newSets(t, st)
		d := &told{}
		tl, err := New(Config{Store: st}, Service{Name: "d", Durable: true, Patterns: []Pattern{{}}, Handle: d.handle})
		must(t, err)
		must(t, tl.Start())
		for i := 0; i < 5; i++ {
			s.save("a", fmt.Sprint("x/", i))
		}
		eventually(t, "handled", func() bool { return tl.Progress("d") == st.Low() })
		d.mu.Lock()
		d.hold = true
		d.mu.Unlock()
		held := s.save("a", "x/held")
		eventually(t, "told", func() bool { return len(d.all()) == 6 })
		s.save("a", "x/after") // told and done? held: not done either
		eventually(t, "told", func() bool { return len(d.all()) == 7 })
		must(t, tl.Close())
		if p, sp := tl.Progress("d"), stored(t, st, "d"); p != held || sp != held {
			t.Fatalf("progress %d (stored %d) at the close, want %d (the first not done)", p, sp, held)
		}
		between := s.save("a", "x/between") // no tool: told at the next start
		st.mu.Lock()
		st.froms = nil
		st.mu.Unlock()

		d2, l2 := &told{}, &told{}
		tl2 := newTool(t, Config{Store: st},
			Service{Name: "d", Durable: true, Patterns: []Pattern{{}}, Handle: d2.handle},
			Service{Name: "l", Patterns: []Pattern{{}}, Handle: l2.handle})
		must(t, tl2.Start())
		live := s.save("a", "x/live")
		eventually(t, "the catch-up and the report", func() bool { return len(d2.all()) == 4 })
		want := []string{fmt.Sprint(held, "  x/held"), fmt.Sprint(held+1, "  x/after"), fmt.Sprint(between, "  x/between"), fmt.Sprint(live, "  x/live")}
		if got := d2.lines(); !slices.Equal(got, want) {
			t.Fatalf("told at the start %v, want %v", got, want)
		}
		if got := st.scans(); !slices.Equal(got, []uint64{held}) {
			t.Fatalf("the start read the index from %v, want once from %d", got, held)
		}
		eventually(t, "the live service told", func() bool { return len(l2.all()) == 1 })
		if got := l2.lines(); !slices.Equal(got, []string{fmt.Sprint(live, "  x/live")}) {
			t.Fatalf("the live service was told %v", got)
		}
		eventually(t, "progress at Low()", func() bool { return tl2.Progress("d") == st.Low() })
	})
}

// AN INSTANCE THAT DOES NOT RUN: work skipped for it is kept (one record, the lowest number), and its
// start feeds the service the saves from that number as Works For it, in order; the record goes once
// that catch-up is done. Kept across a restart. A handle that is no instance: dropped, no record;
// Removed drops what was kept.
func TestSkipAndStart(t *testing.T) {
	eachStore(t, func(t *testing.T, st store.Engine) {
		s := newSets(t, st)
		var stopped sync.Map
		isStopped := func(h string) bool { _, ok := stopped.Load(h); return ok }
		// The service owes work to the instance named by each fact's name after "to/".
		owed := func(w *Work) error {
			for _, f := range w.Facts {
				h := strings.TrimPrefix(f.Name, "to/")
				if w.For != "" && w.For != h {
					continue
				}
				kept, err := w.Skip(h)
				if err != nil {
					return err
				}
				if kept {
					continue
				}
			}
			return nil
		}
		d := &told{on: func(w *Work) {
			if err := owed(w); err != nil {
				t.Error(err)
			}
		}}
		svc := Service{Name: "d", Durable: true, Patterns: []Pattern{{Prefix: "to/"}}, Handle: d.handle}
		tl := newTool(t, Config{Store: st, Stopped: isStopped}, svc)
		must(t, tl.Start())
		s.save("x", "boot") // x is an instance
		s.save("y", "boot")
		kept := func(h string) (uint64, bool) {
			v, ok, err := st.Record(recordKey("d", 's', []byte(h)))
			must(t, err)
			if !ok {
				return 0, false
			}
			return binary.BigEndian.Uint64(v), true
		}

		stopped.Store("x", true)
		n1 := s.save("src", "to/x")
		s.save("src", "to/y")
		n3 := s.save("src", "to/x")
		eventually(t, "handled", func() bool { return tl.Progress("d") == st.Low() })
		if n, ok := kept("x"); !ok || n != n1 {
			t.Fatalf("kept for x: %d %v, want %d", n, ok, n1)
		}
		if _, ok := kept("y"); ok {
			t.Fatal("kept for a running instance")
		}
		// A handle that is no instance: dropped.
		stopped.Store("ghost", true)
		s.save("src", "to/ghost")
		eventually(t, "handled", func() bool { return tl.Progress("d") == st.Low() })
		if _, ok := kept("ghost"); ok {
			t.Fatal("kept for no instance")
		}

		// The start: n1 … Low() fed For x, in order; the record gone after.
		before := len(d.all())
		stopped.Delete("x")
		tl.Started("x")
		eventually(t, "the record gone", func() bool { _, ok := kept("x"); return !ok })
		var got []string
		for _, w := range d.all()[before:] {
			got = append(got, fmt.Sprint(w.Number, " ", w.For))
		}
		if len(got) < 2 || got[0] != fmt.Sprint(n1, " x") || !slices.Contains(got, fmt.Sprint(n3, " x")) {
			t.Fatalf("x's start fed %v", got)
		}
		for i := 1; i < len(got); i++ {
			if d.all()[before+i].Number <= d.all()[before+i-1].Number {
				t.Fatalf("out of order: %v", got)
			}
		}

		// Kept across a restart: x stopped, work skipped, the tool closed; the next start (x running)
		// feeds it.
		stopped.Store("x", true)
		n6 := s.save("src", "to/x")
		eventually(t, "handled", func() bool { return tl.Progress("d") == st.Low() })
		must(t, tl.Close())
		stopped.Delete("x")
		d2 := &told{on: d.on}
		svc.Handle = d2.handle
		tl2 := newTool(t, Config{Store: st, Stopped: isStopped}, svc)
		must(t, tl2.Start())
		eventually(t, "the record gone", func() bool { _, ok := kept("x"); return !ok })
		found := false
		for _, w := range d2.all() {
			found = found || (w.Number == n6 && w.For == "x")
		}
		if !found {
			t.Fatalf("the restart did not feed x: %v", d2.lines())
		}

		// Removed: the kept number dropped; a start then feeds nothing.
		stopped.Store("y", true)
		s.save("src", "to/y")
		eventually(t, "kept for y", func() bool { _, ok := kept("y"); return ok })
		must(t, tl2.Removed("y"))
		if _, ok := kept("y"); ok {
			t.Fatal("Removed kept the number")
		}
		before = len(d2.all())
		stopped.Delete("y")
		tl2.Started("y")
		time.Sleep(50 * time.Millisecond)
		for _, w := range d2.all()[before:] {
			if w.For == "y" {
				t.Fatalf("fed a removed instance: %v", d2.lines()[before:])
			}
		}
	})
}

// A save reported while the tool is closed is told to no one; a second Start or Close is refused or
// nothing.
func TestClosed(t *testing.T) {
	st := mem.New()
	s := newSets(t, st)
	d := &told{}
	tl, err := New(Config{Store: st}, Service{Name: "d", Durable: true, Patterns: []Pattern{{}}, Handle: d.handle})
	must(t, err)
	must(t, tl.Start())
	if err := tl.Start(); err == nil {
		t.Fatal("a second Start")
	}
	must(t, tl.Close())
	must(t, tl.Close())
	s.save("a", "x/1")
	if len(d.all()) != 0 {
		t.Fatal("told after Close")
	}
	if err := tl.Start(); err == nil {
		t.Fatal("a Start after Close")
	}
}

// A service's list: rows put, scanned in key order, read by key, deleted; in host records under the service's name.
func TestList(t *testing.T) {
	st := mem.New()
	tl := newTool(t, Config{Store: st}, Service{Name: "b", Durable: true, Handle: func(w *Work) { w.Done() }})
	l := tl.List("b")
	must(t, l.Put(store.KV{Key: []byte("k2"), Value: []byte("2")}, store.KV{Key: []byte("k1"), Value: []byte("1")}))
	var got []string
	scan := func() {
		got = nil
		must(t, l.Scan(func(k, v []byte) error { got = append(got, string(k)+"="+string(v)); return nil }))
	}
	scan()
	if !slices.Equal(got, []string{"k1=1", "k2=2"}) {
		t.Fatal(got)
	}
	if v, ok, _ := st.Record(append([]byte("hb\x00l"), "k1"...)); !ok || string(v) != "1" {
		t.Fatal("not under the service's records")
	}
	if v, ok, err := l.Get([]byte("k2")); err != nil || !ok || string(v) != "2" {
		t.Fatalf("k2: %q %v %v", v, ok, err)
	}
	must(t, l.Delete([]byte("k1"), []byte("none")))
	if v, ok, err := l.Get([]byte("k1")); err != nil || ok {
		t.Fatalf("k1, deleted: %q %v %v", v, ok, err)
	}
	scan()
	if !slices.Equal(got, []string{"k2=2"}) {
		t.Fatal(got)
	}
}

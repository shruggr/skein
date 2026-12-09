package storetest

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ipfs/go-cid"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/store"
)

// The save index (plan-host-events.md sections 2, 7 S1 and 9; store.go's THE SAVE INDEX): one number
// per save, one entry per fact version put, in put order; name keys for kernel/srv/ facts; Low; the
// report; Saves and Holders. Run by Run and RunConcurrent.

// recordOf: the record a test's fact key k points at (its value is link(k)).
func recordOf(k string) cid.Cid {
	c, err := cid.Cast(RawCID([]byte("record of " + k)))
	if err != nil {
		panic(err)
	}
	return c
}

// link: fact key k's value, the dag-cbor link to recordOf(k), as the kernel and the chain write it.
func link(k string) []byte { return dagcbor.MustEncode(recordOf(k)) }

// saveSet: a set batch moving the stream pointer (from expected) to a block of body, putting each
// key of keys (fact keys or not) with value link(key), carrying p and holding rs; the commit's answer.
func saveSet(t testing.TB, w store.Store, expected []byte, body string, p store.ChainPart, rs []store.Range, keys ...string) ([]byte, error) {
	t.Helper()
	c, d := blk(body)
	must(t, w.Begin())
	must(t, w.Put(c, d))
	for _, k := range keys {
		must(t, w.PutKey([]byte(k), link(k)))
	}
	must(t, w.SetPointer(Pointer, c, expected))
	must(t, chainer(t, w).Chain(p))
	must(t, chainer(t, w).Hold(rs...))
	return c, w.Commit()
}

// chainPuts: each key put with value link(key).
func chainPuts(keys ...string) []store.KV {
	var out []store.KV
	for _, k := range keys {
		out = append(out, store.KV{Key: []byte(k), Value: link(k)})
	}
	return out
}

// entries: a save as "number area source name version" lines, one per fact.
func entries(s store.Save) []string {
	var out []string
	for _, f := range s.Facts {
		a := "x"
		if f.Chain {
			a = "c"
		}
		out = append(out, fmt.Sprintf("%d %s %s %s %q", s.Number, a, f.Source, f.Name, f.Version))
	}
	return out
}

// indexed: every entry of the index from number from, as entries' lines.
func indexed(t testing.TB, e store.Engine, from uint64) []string {
	t.Helper()
	var out []string
	must(t, e.Saves(from, func(s store.Save) error {
		for _, f := range s.Facts {
			if f.Record != cid.Undef {
				t.Errorf("Saves: save %d's %s has a record %s, want cid.Undef", s.Number, f.Name, f.Record)
			}
		}
		out = append(out, entries(s)...)
		return nil
	}))
	return out
}

// numbers: the numbers Saves lists from number from.
func numbers(t testing.TB, e store.Engine, from uint64) []uint64 {
	t.Helper()
	var out []uint64
	must(t, e.Saves(from, func(s store.Save) error { out = append(out, s.Number); return nil }))
	return out
}

func wantLines(t testing.TB, what string, got []string, want ...string) {
	t.Helper()
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("%s:\n%s\nwant:\n%s", what, strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func wantLow(t testing.TB, e store.Engine, want uint64) {
	t.Helper()
	if got := e.Low(); got != want {
		t.Fatalf("Low: %d, want %d", got, want)
	}
}

func wantHolders(t testing.TB, e store.Engine, name string, want ...string) {
	t.Helper()
	got, err := e.Holders(name)
	must(t, err)
	if fmt.Sprint(got) != fmt.Sprint(want) || (len(want) == 0 && got != nil) {
		t.Fatalf("Holders %q: %q, want %q", name, got, want)
	}
}

// reports: an OnSave function keeping every report, and checking at each call that the save's
// number is still in flight (Low at or below it) and every fact it reports is readable.
type reports struct {
	t  testing.TB
	e  store.Engine
	mu sync.Mutex
	got []store.Save
}

func onSave(t testing.TB, e store.Engine) *reports {
	r := &reports{t: t, e: e}
	e.OnSave(r.add)
	return r
}

func (r *reports) add(s store.Save) {
	if low := r.e.Low(); low > s.Number {
		r.t.Errorf("report of save %d: Low is %d, the number already left flight", s.Number, low)
	}
	for _, f := range s.Facts {
		var v store.View
		var err error
		if f.Chain {
			v, err = r.e.ChainView()
		} else {
			v, err = r.e.View(f.Source)
		}
		if err != nil {
			r.t.Errorf("report of save %d: %v", s.Number, err)
			continue
		}
		k := string(store.FactPrefix(f.Name, true)) + string(f.Version)
		if _, ok, err := v.Key([]byte(k)); err != nil || !ok {
			r.t.Errorf("report of save %d: fact key %q not written yet (%v)", s.Number, k, err)
		}
		if f.Record != recordOf(k) {
			r.t.Errorf("report of save %d: %q's record %s, want %s", s.Number, k, f.Record, recordOf(k))
		}
		v.Close()
	}
	r.mu.Lock()
	r.got = append(r.got, s)
	r.mu.Unlock()
}

// lines: every report so far, as entries' lines, in the order told.
func (r *reports) lines() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for _, s := range r.got {
		out = append(out, entries(s)...)
	}
	return out
}

func (r *reports) numbers() []uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []uint64
	for _, s := range r.got {
		out = append(out, s.Number)
	}
	return out
}

func runSaves(t *testing.T, eng Engine) {
	t.Run("saves: one number per save, one entry per fact put in put order; the chain's facts too, its owed notes not", func(t *testing.T) {
		e := eng.New(t)
		defer e.Close()
		wantLow(t, e, 1)
		r := onSave(t, e)
		w := writer(t, e, "a")
		c, d := blk("entry one")
		must(t, w.Begin())
		must(t, w.Put(c, d))
		must(t, w.PutKey([]byte(fk("x/b", "1")), link(fk("x/b", "1"))))
		must(t, w.PutKey([]byte("tno fact"), []byte("x")))
		must(t, w.PutKey([]byte(fk("x/a", "s1")), link(fk("x/a", "s1"))))
		must(t, w.DeleteKey([]byte(fk("x/c", "1"))))
		must(t, w.SetPointer(Pointer, c, nil))
		puts := append(chainPuts(fk("chain/t", "1")), kv("ofollow/1", "owed"))
		must(t, chainer(t, w).Chain(store.ChainPart{Puts: append(puts, chainPuts(fk("chain/p", "1"))...), Dels: [][]byte{[]byte("ofollow/0")}}))
		must(t, w.Commit())
		must(t, e.ChainCommit(store.ChainPart{Puts: append([]store.KV{kv("ofollow/2", "owed")}, chainPuts(fk("chain/u", "\x00\x01"))...)}))
		must(t, e.ChainCommit(store.ChainPart{Puts: []store.KV{kv("ofollow/3", "owed")}, Dels: [][]byte{[]byte("ofollow/1")}})) // no fact: no save
		want := []string{
			`1 x a x/b "1"`,
			`1 x a x/a "s1"`,
			`1 c chain chain/t "1"`,
			`1 c chain chain/p "1"`,
			`2 c chain chain/u "\x00\x01"`,
		}
		wantLines(t, "the index", indexed(t, e, 0), want...)
		wantLines(t, "the reports", r.lines(), want...)
		wantLow(t, e, 3)
	})

	t.Run("saves: a refused save takes no number and writes no entry; a commit putting no fact takes none", func(t *testing.T) {
		e := eng.New(t)
		defer e.Close()
		r := onSave(t, e)
		w := writer(t, e, "a")
		tip, err := saveSet(t, w, nil, "one", store.ChainPart{}, nil, fk("x/a", "1"))
		must(t, err)
		if _, err := saveSet(t, w, nil, "moved", store.ChainPart{}, nil, fk("x/a", "2")); !errors.Is(err, store.ErrPointerMoved) {
			t.Fatalf("a stale pointer: %v", err)
		}
		must(t, e.ChainCommit(store.ChainPart{Puts: chainPuts(fk("chain/k", "1"))}))
		claim := store.ChainPart{Conds: []store.Cond{absent(fk("chain/k", "1"))}, Puts: chainPuts(fk("chain/k", "1"))}
		wantRefused(t, e.ChainCommit(claim), fk("chain/k", "1"))
		_, err = saveSet(t, w, tip, "chain refused", claim, nil, fk("x/a", "2"))
		wantRefused(t, err, fk("chain/k", "1"))
		stale := readFact(t, e, "b", "b/f", 0, false)
		putKeys(t, e, "b", fk("b/f", "1"), string(link(fk("b/f", "1")))) // a save of b's: number 3
		_, err = saveSet(t, w, tip, "read refused", store.ChainPart{}, []store.Range{stale}, fk("x/a", "2"))
		wantReadRefused(t, err, "b")
		across := read(t, e, "b", "v", "w", 0, false)
		if _, err := saveSet(t, w, tip, "not one fact", store.ChainPart{}, []store.Range{across}, fk("x/a", "2")); !errors.Is(err, store.ErrNotOneFact) {
			t.Fatalf("a held read across facts: %v", err)
		}
		tip, err = saveSet(t, w, tip, "no fact", store.ChainPart{}, nil, "tnot a fact") // written, no number
		must(t, err)
		must(t, w.Begin())
		must(t, w.PutKey([]byte(fk("x/gone", "1")), link(fk("x/gone", "1"))))
		must(t, w.DeleteKey([]byte(fk("x/gone", "1"))))
		must(t, w.Commit()) // its one fact deleted again: no number
		_, err = saveSet(t, w, tip, "two", store.ChainPart{}, nil, fk("x/a", "2"))
		must(t, err)
		want := []string{`1 x a x/a "1"`, `2 c chain chain/k "1"`, `3 x b b/f "1"`, `4 x a x/a "2"`}
		wantLines(t, "the index", indexed(t, e, 1), want...)
		wantLines(t, "the reports", r.lines(), want...)
		wantLow(t, e, 5)
	})

	t.Run("saves: inside one batch a fact put twice is one entry at its first place; a delete or a clear drops what it put before", func(t *testing.T) {
		e := eng.New(t)
		defer e.Close()
		r := onSave(t, e)
		w := writer(t, e, "a")
		c, d := blk("one")
		must(t, w.Begin())
		must(t, w.Put(c, d))
		for _, k := range []string{fk("x/a", "1"), fk("x/b", "1"), fk("x/c", "1"), fk("x/b", "1")} {
			must(t, w.PutKey([]byte(k), link(k)))
		}
		must(t, w.DeleteKey([]byte(fk("x/a", "1"))))
		must(t, w.SetPointer(Pointer, c, nil))
		must(t, w.Commit())
		c2, d2 := blk("two")
		must(t, w.Begin())
		must(t, w.Put(c2, d2))
		must(t, w.PutKey([]byte(fk("x/d", "1")), link(fk("x/d", "1"))))
		must(t, w.ClearKeys())
		must(t, w.PutKey([]byte(fk("x/e", "1")), link(fk("x/e", "1"))))
		must(t, w.SetPointer(Pointer, c2, c))
		must(t, w.Commit())
		want := []string{`1 x a x/b "1"`, `1 x a x/c "1"`, `2 x a x/e "1"`}
		wantLines(t, "the index", indexed(t, e, 1), want...)
		wantLines(t, "the reports", r.lines(), want...)
	})

	t.Run("saves: Low never passes a number in flight; a save is reported before its number leaves flight", func(t *testing.T) {
		e := eng.New(t)
		defer e.Close()
		entered := make(chan uint64, 1)
		release := make(chan struct{})
		var once sync.Once
		free := func() { once.Do(func() { close(release) }) }
		defer free()
		r := &reports{t: t, e: e}
		e.OnSave(func(s store.Save) {
			r.add(s)
			if s.Facts[0].Source == "a" {
				entered <- s.Number
				<-release // the report of a's save holds its number in flight
			}
		})
		done := make(chan error, 1)
		go func() {
			_, err := saveSet(t, writer(t, e, "a"), nil, "a one", store.ChainPart{}, nil, fk("a/f", "1"))
			done <- err
		}()
		var na uint64
		select {
		case na = <-entered:
		case err := <-done:
			t.Fatalf("a's save returned before its report: %v", err)
		case <-time.After(10 * time.Second):
			t.Fatal("a's save was never reported")
		}
		_, err := saveSet(t, writer(t, e, "b"), nil, "b one", store.ChainPart{}, nil, fk("b/f", "1"))
		must(t, err)
		must(t, e.ChainCommit(store.ChainPart{Puts: chainPuts(fk("chain/f", "1"))}))
		if got := r.numbers(); len(got) != 3 || got[1] <= na || got[2] <= na {
			t.Fatalf("reports %v: b's and the chain's saves were not decided while a's (%d) was in flight", got, na)
		}
		wantLow(t, e, na) // the later saves are decided; a's is not
		free()
		must(t, <-done)
		wantLow(t, e, na+3)
	})

	t.Run("saves: kernel/srv/ facts of a set make name keys in their save; Holders finds them across sets; no other name, no chain fact, no refused save", func(t *testing.T) {
		e := eng.New(t)
		defer e.Close()
		sub := "kernel/srv/sub/x/f"
		ta, err := saveSet(t, writer(t, e, "a"), nil, "a one", store.ChainPart{}, nil, fk(sub, "1"), fk("a/other", "1"))
		must(t, err)
		_, err = saveSet(t, writer(t, e, "b"), nil, "b one", store.ChainPart{}, nil, fk(sub, "1"))
		must(t, err)
		_, err = saveSet(t, writer(t, e, "c"), nil, "c one", store.ChainPart{}, nil, fk("kernel/sign/1", "1"), fk("kernel/srvx/1", "1"), fk("kernel/srv", "1"))
		must(t, err)
		must(t, e.ChainCommit(store.ChainPart{Puts: chainPuts(fk("kernel/srv/sub/chain/c", "1"))}))
		d := writer(t, e, "d")
		_, err = saveSet(t, d, nil, "d one", store.ChainPart{}, nil)
		must(t, err)
		if _, err := saveSet(t, d, nil, "d refused", store.ChainPart{}, nil, fk(sub, "1")); !errors.Is(err, store.ErrPointerMoved) {
			t.Fatalf("d's stale pointer: %v", err)
		}
		_, err = saveSet(t, writer(t, e, "a"), ta, "a two", store.ChainPart{}, nil, fk(sub, "2")) // a second version: the same key
		must(t, err)
		wantHolders(t, e, sub, "a", "b")
		for _, n := range []string{"kernel/sign/1", "kernel/srvx/1", "kernel/srv", "kernel/srv/sub/chain/c", "kernel/srv/sub/x", "a/other", "kernel/srv/sub/x/f/g"} {
			wantHolders(t, e, n)
		}
	})

	t.Run("saves: a replay puts its fact keys, a kernel/srv/ one among them, and takes no number: no entry, no name key, no report, Low unmoved; its pointer and read compares as any write's; the next save takes the next number", func(t *testing.T) {
		e := eng.New(t)
		defer e.Close()
		r := onSave(t, e)
		w := writer(t, e, "a")
		sub := "kernel/srv/sub/x/f"
		if err := w.Replay(); !errors.Is(err, store.ErrNoBatch) {
			t.Fatalf("Replay outside a batch: %v", err)
		}
		tip, err := saveSet(t, w, nil, "one", store.ChainPart{}, nil, fk("a/f", "1"))
		must(t, err)
		stale := readFact(t, e, "b", "b/f", 0, false)
		putKeys(t, e, "b", fk("b/f", "1"), string(link(fk("b/f", "1")))) // a save of b's: number 2
		// replay: a rebuild's write: the keys cleared, the facts put again and one under kernel/srv/.
		replay := func(expected []byte, body string, rs ...store.Range) ([]byte, error) {
			c, d := blk(body)
			must(t, w.Begin())
			must(t, w.Put(c, d))
			must(t, w.ClearKeys())
			for _, k := range []string{fk("a/f", "1"), fk(sub, "1")} {
				must(t, w.PutKey([]byte(k), link(k)))
			}
			must(t, w.SetPointer(Pointer, c, expected))
			must(t, chainer(t, w).Hold(rs...))
			must(t, w.Replay())
			return c, w.Commit()
		}
		if _, err := replay(nil, "stale pointer"); !errors.Is(err, store.ErrPointerMoved) {
			t.Fatalf("a replay's stale pointer: %v", err)
		}
		_, err = replay(tip, "stale read", stale)
		wantReadRefused(t, err, "b")
		wantKey(t, w, fk(sub, "1"), nil)
		tip, err = replay(tip, "replayed")
		must(t, err)
		wantPtr(t, w, Pointer, tip)
		wantKey(t, w, fk("a/f", "1"), link(fk("a/f", "1")))
		wantKey(t, w, fk(sub, "1"), link(fk(sub, "1")))
		want := []string{`1 x a a/f "1"`, `2 x b b/f "1"`}
		wantLines(t, "the index", indexed(t, e, 0), want...)
		wantLines(t, "the reports", r.lines(), want...)
		wantHolders(t, e, sub)
		wantLow(t, e, 3)
		_, err = saveSet(t, w, tip, "two", store.ChainPart{}, nil, fk("a/g", "1"))
		must(t, err)
		want = append(want, `3 x a a/g "1"`)
		wantLines(t, "the index", indexed(t, e, 0), want...)
		wantLines(t, "the reports", r.lines(), want...)
		wantLow(t, e, 4)
	})

	t.Run("saves: DeleteSet leaves the set's entries and name keys", func(t *testing.T) {
		e := eng.New(t)
		defer e.Close()
		_, err := saveSet(t, writer(t, e, "a"), nil, "one", store.ChainPart{}, nil, fk("kernel/srv/sub/x/f", "1"), fk("a/f", "1"))
		must(t, err)
		must(t, e.DeleteSet("a"))
		wantLines(t, "the index", indexed(t, e, 0), `1 x a kernel/srv/sub/x/f "1"`, `1 x a a/f "1"`)
		wantHolders(t, e, "kernel/srv/sub/x/f", "a")
		_, err = saveSet(t, writer(t, e, "a"), nil, "again", store.ChainPart{}, nil, fk("a/f", "1")) // made again: a new number
		must(t, err)
		if got := numbers(t, e, 0); fmt.Sprint(got) != "[1 2]" {
			t.Fatalf("numbers: %v", got)
		}
	})

	t.Run("saves: Saves(from) lists from that number on, in number order, facts in put order; an error from fn ends it", func(t *testing.T) {
		e := eng.New(t)
		defer e.Close()
		w := writer(t, e, "a")
		var tip []byte
		for i := 1; i <= 5; i++ {
			if i%2 == 0 {
				must(t, e.ChainCommit(store.ChainPart{Puts: chainPuts(fk(fmt.Sprint("chain/z", i), "1"), fk(fmt.Sprint("chain/a", i), "1"))}))
				continue
			}
			var err error
			tip, err = saveSet(t, w, tip, fmt.Sprint("step ", i), store.ChainPart{}, nil, fk(fmt.Sprint("x/z", i), "1"), fk(fmt.Sprint("x/a", i), "1"))
			must(t, err)
		}
		wantLines(t, "Saves(3)", indexed(t, e, 3),
			`3 x a x/z3 "1"`, `3 x a x/a3 "1"`,
			`4 c chain chain/z4 "1"`, `4 c chain chain/a4 "1"`,
			`5 x a x/z5 "1"`, `5 x a x/a5 "1"`)
		if a, b := numbers(t, e, 0), numbers(t, e, 1); fmt.Sprint(a) != "[1 2 3 4 5]" || fmt.Sprint(b) != fmt.Sprint(a) {
			t.Fatalf("Saves(0): %v, Saves(1): %v", a, b)
		}
		if got := numbers(t, e, 6); len(got) != 0 {
			t.Fatalf("Saves(6): %v", got)
		}
		stop := errors.New("stop")
		calls := 0
		if err := e.Saves(2, func(store.Save) error { calls++; return stop }); err != stop || calls != 1 {
			t.Fatalf("an error from fn: %v after %d calls", err, calls)
		}
	})

	if !eng.Persistent {
		return
	}
	t.Run("saves: numbers continue after a reopen", func(t *testing.T) {
		dir := eng.Dir(t)
		e, err := eng.OpenDir(dir)
		must(t, err)
		wantLow(t, e, 1)
		tip, err := saveSet(t, writer(t, e, "a"), nil, "one", store.ChainPart{}, nil, fk("x/a", "1"))
		must(t, err)
		must(t, e.ChainCommit(store.ChainPart{Puts: chainPuts(fk("chain/k", "1"))}))
		must(t, e.Close())
		e, err = eng.OpenDir(dir)
		must(t, err)
		defer e.Close()
		wantLow(t, e, 3)
		r := onSave(t, e)
		_, err = saveSet(t, writer(t, e, "a"), tip, "two", store.ChainPart{}, nil, fk("x/a", "2"), fk("kernel/srv/sub/x/f", "1"))
		must(t, err)
		wantLines(t, "the index", indexed(t, e, 0), `1 x a x/a "1"`, `2 c chain chain/k "1"`, `3 x a x/a "2"`, `3 x a kernel/srv/sub/x/f "1"`)
		wantLines(t, "the reports", r.lines(), `3 x a x/a "2"`, `3 x a kernel/srv/sub/x/f "1"`)
		wantHolders(t, e, "kernel/srv/sub/x/f", "a")
		wantLow(t, e, 4)
	})
}

func runSavesConcurrent(t *testing.T, eng Engine) {
	t.Run("saves: many sets and the chain save at once: every number once, reported once, indexed with its facts", func(t *testing.T) {
		e := eng.New(t)
		defer e.Close()
		r := onSave(t, e)
		const sets, steps = 8, 25
		var wg sync.WaitGroup
		errs := make(chan error, sets+1)
		for i := 0; i < sets; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				w, err := e.Writer(fmt.Sprint("inst-", i))
				if err != nil {
					errs <- err
					return
				}
				var tip []byte
				for s := 0; s < steps; s++ {
					c, d := blk(fmt.Sprint("inst-", i, " step ", s))
					k1, k2 := fk(fmt.Sprint("i/f", s%3), fmt.Sprint(s)), fk("kernel/srv/sub/x/f", fmt.Sprint(s))
					w.Begin()
					w.Put(c, d)
					w.PutKey([]byte(k1), link(k1))
					w.PutKey([]byte(k2), link(k2))
					w.SetPointer(Pointer, c, tip)
					if err := w.Commit(); err != nil {
						errs <- err
						return
					}
					tip = c
				}
			}()
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			for s := 0; s < steps; s++ {
				if err := e.ChainCommit(store.ChainPart{Puts: chainPuts(fk(fmt.Sprint("chain/f", s), "1"))}); err != nil {
					errs <- err
					return
				}
			}
		}()
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Fatal(err)
		}
		n := uint64(sets*steps + steps)
		wantLow(t, e, n+1)
		told := map[uint64]string{}
		r.mu.Lock()
		for _, s := range r.got {
			if _, dup := told[s.Number]; dup {
				t.Fatalf("save %d reported twice", s.Number)
			}
			told[s.Number] = strings.Join(entries(s), "\n")
		}
		r.mu.Unlock()
		var listed uint64
		must(t, e.Saves(0, func(s store.Save) error {
			listed++
			if s.Number != listed {
				return fmt.Errorf("Saves: save %d where %d was due", s.Number, listed)
			}
			if got := strings.Join(entries(s), "\n"); got != told[s.Number] {
				return fmt.Errorf("save %d indexed as\n%s\nreported as\n%s", s.Number, got, told[s.Number])
			}
			return nil
		}))
		if listed != n || uint64(len(told)) != n {
			t.Fatalf("%d saves listed, %d reported, want %d", listed, len(told), n)
		}
		var want []string
		for i := 0; i < sets; i++ {
			want = append(want, fmt.Sprint("inst-", i))
		}
		wantHolders(t, e, "kernel/srv/sub/x/f", want...)
	})
}

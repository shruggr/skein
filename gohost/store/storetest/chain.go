package storetest

import (
	"bytes"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/shruggr/skein/gohost/store"
)

// The chain area (plan-chain-slice-go.md A2-A10): the conditional commit, its refusal, the chain view
// and the source read. Run by Run and RunConcurrent.

func chainer(t testing.TB, s store.Store) store.Conditional {
	t.Helper()
	c, ok := s.(store.Conditional)
	if !ok {
		t.Fatalf("a writer is not a store.Conditional")
	}
	return c
}

func chainView(t testing.TB, e store.Engine) store.View {
	t.Helper()
	v, err := e.ChainView()
	must(t, err)
	return v
}

// wantChainKey: a new chain view reads k as want (nil: absent).
func wantChainKey(t testing.TB, e store.Engine, k string, want []byte) {
	t.Helper()
	v := chainView(t, e)
	defer v.Close()
	wantKey(t, v, k, want)
}

func kv(k, v string) store.KV { return store.KV{Key: []byte(k), Value: []byte(v)} }

func absent(k string) store.Cond          { return store.Cond{Key: []byte(k), Absent: true} }
func holds(k, v string) store.Cond        { return store.Cond{Key: []byte(k), Want: []byte(v)} }
func blockKV(s string) (store.KV, []byte) { c, d := blk(s); return store.KV{Key: c, Value: d}, c }

// entry: a set batch moving the stream pointer to a new block (expected: the old tip), with a chain
// part; the commit's answer.
func entry(t testing.TB, w store.Store, tip, expected []byte, body string, p store.ChainPart) ([]byte, error) {
	t.Helper()
	c, d := blk(body)
	must(t, w.Begin())
	must(t, w.Put(c, d))
	must(t, w.SetPointer(Pointer, c, expected))
	must(t, chainer(t, w).Chain(p))
	return c, w.Commit()
}

func wantRefused(t testing.TB, err error, key string) {
	t.Helper()
	var r *store.Refused
	if !errors.Is(err, store.ErrRefused) || !errors.As(err, &r) || string(r.Key) != key {
		t.Fatalf("commit: %v, want refused by the chain at %q", err, key)
	}
}

func runChain(t *testing.T, eng Engine) {
	t.Run("chain: a set's entry and its chain part land together", func(t *testing.T) {
		e := eng.New(t)
		defer e.Close()
		w := writer(t, e, "a")
		b, bc := blockKV("a raw tx")
		tip, err := entry(t, w, nil, nil, "entry one", store.ChainPart{
			Conds: []store.Cond{absent("out/1")}, Puts: []store.KV{kv("out/1", "spent by t1")}, Blocks: []store.KV{b}})
		must(t, err)
		wantViewPtr(t, e, "a", tip)
		wantChainKey(t, e, "out/1", []byte("spent by t1"))
		cv := chainView(t, e)
		defer cv.Close()
		wantGet(t, cv, bc, b.Value)
		// The chain's blocks are not the set's, nor the set's the chain's.
		wantGet(t, writer(t, e, "a"), bc, nil)
		c1, _ := blk("entry one")
		wantGet(t, cv, c1, nil)
	})

	t.Run("chain: a condition that fails writes nothing of the batch, set or chain", func(t *testing.T) {
		e := eng.New(t)
		defer e.Close()
		must(t, e.ChainCommit(store.ChainPart{Puts: []store.KV{kv("out/1", "spent by t0")}}))
		w := writer(t, e, "a")
		b, bc := blockKV("a second raw tx")
		_, err := entry(t, w, nil, nil, "entry lost", store.ChainPart{
			Conds:  []store.Cond{absent("out/2"), absent("out/1")},
			Puts:   []store.KV{kv("out/1", "spent by t1"), kv("out/2", "spent by t1")},
			Blocks: []store.KV{b}})
		wantRefused(t, err, "out/1")
		wantViewPtr(t, e, "a", nil)
		cl, _ := blk("entry lost")
		wantGet(t, writer(t, e, "a"), cl, nil)
		wantChainKey(t, e, "out/1", []byte("spent by t0"))
		wantChainKey(t, e, "out/2", nil)
		cv := chainView(t, e)
		defer cv.Close()
		wantGet(t, cv, bc, nil)
		// A condition on a value: holds, then not.
		must(t, e.ChainCommit(store.ChainPart{Conds: []store.Cond{holds("out/1", "spent by t0")}, Puts: []store.KV{kv("out/1", "rolled back")}}))
		err = e.ChainCommit(store.ChainPart{Conds: []store.Cond{holds("out/1", "spent by t0")}, Puts: []store.KV{kv("x", "y")}})
		wantRefused(t, err, "out/1")
		wantChainKey(t, e, "x", nil)
		err = e.ChainCommit(store.ChainPart{Conds: []store.Cond{absent("out/1")}})
		wantRefused(t, err, "out/1")
		// Absent or this value: holds on an absent key and on the value, not on another value.
		either := func(k, v string) store.Cond { return store.Cond{Key: []byte(k), Want: []byte(v), Absent: true} }
		must(t, e.ChainCommit(store.ChainPart{Conds: []store.Cond{either("claim", "t1")}, Puts: []store.KV{kv("claim", "t1")}}))
		must(t, e.ChainCommit(store.ChainPart{Conds: []store.Cond{either("claim", "t1")}, Puts: []store.KV{kv("claim", "t1")}}))
		err = e.ChainCommit(store.ChainPart{Conds: []store.Cond{either("claim", "t2")}, Puts: []store.KV{kv("claim", "t2")}})
		wantRefused(t, err, "claim")
		wantChainKey(t, e, "claim", []byte("t1"))
	})

	t.Run("chain: the pointer is compared first; a moved pointer is not a chain refusal", func(t *testing.T) {
		e := eng.New(t)
		defer e.Close()
		w := writer(t, e, "a")
		tip, err := entry(t, w, nil, nil, "first", store.ChainPart{})
		must(t, err)
		_, err = entry(t, w, nil, nil, "second", store.ChainPart{Conds: []store.Cond{holds("never", "x")}})
		if !errors.Is(err, store.ErrPointerMoved) || errors.Is(err, store.ErrRefused) {
			t.Fatalf("commit: %v, want ErrPointerMoved", err)
		}
		_, err = entry(t, w, tip, tip, "third", store.ChainPart{Conds: []store.Cond{holds("never", "x")}})
		wantRefused(t, err, "never")
		wantViewPtr(t, e, "a", tip)
	})

	t.Run("chain: a part deletes a key under a condition on it, alone or with an entry", func(t *testing.T) {
		e := eng.New(t)
		defer e.Close()
		must(t, e.ChainCommit(store.ChainPart{Puts: []store.KV{kv("note/1", "owed"), kv("note/2", "owed")}}))
		// The condition fails: nothing deleted.
		err := e.ChainCommit(store.ChainPart{Conds: []store.Cond{holds("note/1", "other")}, Dels: [][]byte{[]byte("note/1")}})
		wantRefused(t, err, "note/1")
		wantChainKey(t, e, "note/1", []byte("owed"))
		must(t, e.ChainCommit(store.ChainPart{Conds: []store.Cond{holds("note/1", "owed")}, Puts: []store.KV{kv("fact", "f")}, Dels: [][]byte{[]byte("note/1")}}))
		wantChainKey(t, e, "note/1", nil)
		wantChainKey(t, e, "fact", []byte("f"))
		// A deleted key is absent for the next condition; a delete of an absent key is nothing.
		must(t, e.ChainCommit(store.ChainPart{Conds: []store.Cond{absent("note/1")}, Dels: [][]byte{[]byte("note/1")}}))
		w := writer(t, e, "a")
		_, err = entry(t, w, nil, nil, "entry with a delete", store.ChainPart{Conds: []store.Cond{holds("note/2", "owed")}, Dels: [][]byte{[]byte("note/2")}})
		must(t, err)
		wantChainKey(t, e, "note/2", nil)
		v := chainView(t, e)
		defer v.Close()
		rows, err := v.Keys([]byte("note/"), []byte("note0"), 0, false)
		must(t, err)
		if len(rows) != 0 {
			t.Fatalf("notes left: %q", rows)
		}
	})

	t.Run("chain: a batch with only a chain part, and Chain outside a batch", func(t *testing.T) {
		e := eng.New(t)
		defer e.Close()
		w := writer(t, e, "a")
		if err := chainer(t, w).Chain(store.ChainPart{}); !errors.Is(err, store.ErrNoBatch) {
			t.Fatalf("Chain outside a batch: %v", err)
		}
		must(t, w.Begin())
		must(t, chainer(t, w).Chain(store.ChainPart{Puts: []store.KV{kv("k", "1")}}))
		must(t, chainer(t, w).Chain(store.ChainPart{Puts: []store.KV{kv("l", "2")}}))
		must(t, w.Commit())
		wantChainKey(t, e, "k", []byte("1"))
		wantChainKey(t, e, "l", []byte("2"))
		// A rollback drops the part.
		must(t, w.Begin())
		must(t, chainer(t, w).Chain(store.ChainPart{Puts: []store.KV{kv("m", "3")}}))
		must(t, w.Rollback())
		must(t, w.Begin())
		must(t, w.Commit())
		wantChainKey(t, e, "m", nil)
	})

	t.Run("chain: keys are ordered; a view keeps its snapshot; views write nothing", func(t *testing.T) {
		e := eng.New(t)
		defer e.Close()
		must(t, e.ChainCommit(store.ChainPart{Puts: []store.KV{kv("v/a\x00\x01", "1"), kv("v/a\x00\x02", "2"), kv("v/b\x00\x01", "3")}}))
		v := chainView(t, e)
		defer v.Close()
		wantKeys(t, v, []byte("v/a\x00"), []byte("v/a\x01"), 1, true, "v/a\x00\x02=2")
		must(t, e.ChainCommit(store.ChainPart{Puts: []store.KV{kv("v/a\x00\x03", "4")}}))
		wantKeys(t, v, []byte("v/a\x00"), []byte("v/a\x01"), 1, true, "v/a\x00\x02=2")
		wantChainKey(t, e, "v/a\x00\x03", []byte("4"))
		for what, err := range map[string]error{
			"Put": v.Put([]byte("c"), []byte("d")), "Begin": v.Begin(), "Commit": v.Commit(),
			"SetPointer": v.SetPointer("p", []byte("c"), nil), "PutKey": v.PutKey([]byte("k"), []byte("v")),
			"DeleteKey": v.DeleteKey([]byte("k")), "ClearKeys": v.ClearKeys(),
		} {
			if !errors.Is(err, store.ErrReadOnly) {
				t.Fatalf("%s through a chain view: %v", what, err)
			}
		}
		if _, ok, err := v.Pointer("log"); ok || err != nil {
			t.Fatalf("a chain view's pointer: %v %v", ok, err)
		}
		// The chain's keys are not a set's, nor a set's the chain's.
		w := writer(t, e, "a")
		must(t, w.Begin())
		must(t, w.PutKey([]byte("v/a\x00\x09"), []byte("set")))
		must(t, w.Commit())
		wantKeys(t, writer(t, e, "a"), nil, nil, 0, false, "v/a\x00\t=set")
		wantChainKey(t, e, "v/a\x00\x09", nil)
		// The chain area is no host record.
		if err := e.PutRecords(store.KV{Key: []byte("cx"), Value: []byte("1")}); !errors.Is(err, store.ErrNotRecord) {
			t.Fatalf("PutRecords under the chain tag: %v", err)
		}
	})

	t.Run("chain: Source names the chain or a set", func(t *testing.T) {
		e := eng.New(t)
		defer e.Close()
		must(t, e.ChainCommit(store.ChainPart{Puts: []store.KV{kv("k", "chain")}}))
		w := writer(t, e, "inst")
		must(t, w.Begin())
		must(t, w.PutKey([]byte("k"), []byte("inst")))
		must(t, w.Commit())
		for name, want := range map[string]string{store.ChainSource: "chain", "inst": "inst"} {
			v, err := store.Source(e, name)
			must(t, err)
			wantKey(t, v, "k", []byte(want))
			v.Close()
		}
		// A source view of a set never sees its open batch.
		must(t, w.Begin())
		must(t, w.PutKey([]byte("k"), []byte("open")))
		v, err := store.Source(e, "inst")
		must(t, err)
		wantKey(t, v, "k", []byte("inst"))
		v.Close()
		must(t, w.Rollback())
	})
}

func runChainConcurrent(t *testing.T, eng Engine) {
	t.Run("chain: many writers claim one key; exactly one wins each round", func(t *testing.T) {
		e := eng.New(t)
		defer e.Close()
		const rounds, claimants = 40, 8
		for r := 0; r < rounds; r++ {
			key := fmt.Sprintf("out/%d", r)
			var won atomic.Int32
			var wg sync.WaitGroup
			errs := make(chan error, claimants)
			start := make(chan struct{})
			for c := 0; c < claimants; c++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					set := fmt.Sprintf("s%d", c%4) // two claimants per set: some race the pointer too
					w, err := e.Writer(set)
					if err != nil {
						errs <- err
						return
					}
					tip, _, err := w.Pointer(Pointer)
					if err != nil {
						errs <- err
						return
					}
					body := []byte(fmt.Sprintf("round %d claimant %d", r, c))
					<-start
					must(t, w.Begin())
					must(t, w.Put(RawCID(body), body))
					must(t, w.SetPointer(Pointer, RawCID(body), tip))
					must(t, w.(store.Conditional).Chain(store.ChainPart{Conds: []store.Cond{{Key: []byte(key), Absent: true}},
						Puts: []store.KV{{Key: []byte(key), Value: body}}}))
					switch err := w.Commit(); {
					case err == nil:
						won.Add(1)
					case errors.Is(err, store.ErrRefused), errors.Is(err, store.ErrPointerMoved):
					default:
						errs <- err
					}
				}()
			}
			close(start)
			wg.Wait()
			close(errs)
			for err := range errs {
				t.Fatal(err)
			}
			if won.Load() != 1 {
				t.Fatalf("round %d: %d winners", r, won.Load())
			}
			// The winner's entry is its set's tip.
			v := chainView(t, e)
			body, ok, err := v.Key([]byte(key))
			v.Close()
			must(t, err)
			if !ok {
				t.Fatalf("round %d: no claim", r)
			}
			found := false
			for s := 0; s < 4; s++ {
				sv := view(t, e, fmt.Sprintf("s%d", s))
				p, _, err := sv.Pointer(Pointer)
				sv.Close()
				must(t, err)
				found = found || bytes.Equal(p, RawCID(body))
			}
			if !found {
				t.Fatalf("round %d: the winning claim's entry is no set's tip", r)
			}
		}
	})

	t.Run("chain: writes to different keys and chain views run at once", func(t *testing.T) {
		e := eng.New(t)
		defer e.Close()
		const writers, n = 8, 30
		var wg sync.WaitGroup
		stop := make(chan struct{})
		errs := make(chan error, writers+2)
		for i := 0; i < writers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				prev := []byte(nil)
				for k := 0; k < n; k++ {
					key := []byte(fmt.Sprintf("w%d", i))
					val := []byte(fmt.Sprint(k))
					c := store.Cond{Key: key, Absent: prev == nil, Want: prev}
					if err := e.ChainCommit(store.ChainPart{Conds: []store.Cond{c}, Puts: []store.KV{{Key: key, Value: val}}}); err != nil {
						errs <- err
						return
					}
					prev = val
				}
			}()
		}
		var rg sync.WaitGroup
		rg.Add(1)
		go func() { // a reader: within one view, each writer's key never goes back
			defer rg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				v, err := e.ChainView()
				if err != nil {
					errs <- err
					return
				}
				a, err := v.Keys(nil, nil, 0, false)
				if err != nil {
					errs <- err
					return
				}
				b, err := v.Keys(nil, nil, 0, false)
				v.Close()
				if err != nil {
					errs <- err
					return
				}
				if fmt.Sprint(a) != fmt.Sprint(b) {
					errs <- fmt.Errorf("a chain view changed between two reads")
					return
				}
			}
		}()
		wg.Wait()
		close(stop)
		rg.Wait()
		close(errs)
		for err := range errs {
			t.Fatal(err)
		}
		v := chainView(t, e)
		defer v.Close()
		for i := 0; i < writers; i++ {
			wantKey(t, v, fmt.Sprintf("w%d", i), []byte(fmt.Sprint(n-1)))
		}
	})
}

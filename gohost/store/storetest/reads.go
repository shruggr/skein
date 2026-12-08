package storetest

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/shruggr/skein/gohost/store"
)

// Reads of another source relied on (store.Range; design-agreed-2026-12-05 section 2b): the write
// goes through only if reading the same keys again gives the same answer. Run by Run and
// RunConcurrent.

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

// read: the range as a view of source answers it now (the read a check makes and the host notes).
func read(t testing.TB, e store.Engine, source, lo, hi string, limit int, reverse bool) store.Range {
	t.Helper()
	v, err := store.Source(e, source)
	must(t, err)
	defer v.Close()
	var h []byte
	if hi != "" {
		h = []byte(hi)
	}
	rows, err := v.Keys([]byte(lo), h, limit, reverse)
	must(t, err)
	return store.Range{Source: source, Lo: []byte(lo), Hi: h, Limit: limit, Reverse: reverse, Digest: store.Digest(rows)}
}

// relying: a set batch moving the stream pointer, holding rs; the commit's answer.
func relying(t testing.TB, w store.Store, expected []byte, body string, rs ...store.Range) ([]byte, error) {
	t.Helper()
	c, d := blk(body)
	must(t, w.Begin())
	must(t, w.Put(c, d))
	must(t, w.SetPointer(Pointer, c, expected))
	must(t, chainer(t, w).Hold(rs...))
	return c, w.Commit()
}

func wantReadRefused(t testing.TB, err error, source string) {
	t.Helper()
	var r *store.Refused
	if !errors.Is(err, store.ErrRefused) || !errors.As(err, &r) || r.Source != source {
		t.Fatalf("commit: %v, want refused: a read of %s changed", err, source)
	}
}

func runReads(t *testing.T, eng Engine) {
	t.Run("reads: unchanged reads of another set and of the chain: written", func(t *testing.T) {
		e := eng.New(t)
		defer e.Close()
		putKeys(t, e, "b", "f/1", "one", "f/2", "two", "g/1", "other")
		putChainKeys(t, e, "tx/1", "pending")
		rs := []store.Range{read(t, e, "b", "f/", "f0", 0, false), read(t, e, "b", "f/", "f0", 1, true),
			read(t, e, store.ChainSource, "tx/1", "tx/1\x00", 1, false), read(t, e, "b", "h/", "", 0, false)}
		tip, err := relying(t, writer(t, e, "a"), nil, "a one", rs...)
		must(t, err)
		wantViewPtr(t, e, "a", tip)
	})
	t.Run("reads: a changed read of another set refuses the whole write; nothing of it written", func(t *testing.T) {
		e := eng.New(t)
		defer e.Close()
		putKeys(t, e, "b", "f/1", "one")
		r := read(t, e, "b", "f/", "f0", 0, false)
		putKeys(t, e, "b", "f/1", "ONE")
		c, err := relying(t, writer(t, e, "a"), nil, "a one", r)
		wantReadRefused(t, err, "b")
		wantViewPtr(t, e, "a", nil)
		v := view(t, e, "a")
		defer v.Close()
		if ok, _ := v.Has(c); ok {
			t.Fatal("a refused write's block is in the set")
		}
	})
	t.Run("reads: a new key inside the range refuses; outside it, past a limit, or in another set, does not", func(t *testing.T) {
		e := eng.New(t)
		defer e.Close()
		putKeys(t, e, "b", "f/1", "one", "f/2", "two")
		latest := read(t, e, "b", "f/", "f0", 1, true) // the latest under f/ (as `latest`)
		first := read(t, e, "b", "f/", "f0", 1, false)
		all := read(t, e, "b", "f/", "f0", 0, false)
		putKeys(t, e, "b", "g/1", "x", "f/0", "zero") // f/0 sorts before f/1: first and all change
		putKeys(t, e, "c", "f/3", "three")
		tip, err := relying(t, writer(t, e, "a"), nil, "a one", latest)
		must(t, err)
		_, err = relying(t, writer(t, e, "a"), tip, "a two", first)
		wantReadRefused(t, err, "b")
		_, err = relying(t, writer(t, e, "a"), tip, "a two", all)
		wantReadRefused(t, err, "b")
		putKeys(t, e, "b", "f/9", "nine")
		_, err = relying(t, writer(t, e, "a"), tip, "a two", latest)
		wantReadRefused(t, err, "b")
	})
	t.Run("reads: a key read absent, then put: refused; a chain read changed: refused", func(t *testing.T) {
		e := eng.New(t)
		defer e.Close()
		v := view(t, e, "b")
		k, ok, err := v.Key([]byte("name/x"))
		must(t, err)
		v.Close()
		none := store.KeyRange("b", []byte("name/x"), k, ok)
		putKeys(t, e, "b", "name/x", "taken")
		_, err = relying(t, writer(t, e, "a"), nil, "a one", none)
		wantReadRefused(t, err, "b")
		putChainKeys(t, e, "tx/1", "pending")
		r := read(t, e, store.ChainSource, "tx/", "tx0", 0, false)
		putChainKeys(t, e, "tx/1", "mined")
		_, err = relying(t, writer(t, e, "a"), nil, "a one", r)
		wantReadRefused(t, err, store.ChainSource)
		wantViewPtr(t, e, "a", nil)
	})
	t.Run("reads: a chain write alone relying on its reads of the chain: unchanged written, changed refused and nothing written", func(t *testing.T) {
		e := eng.New(t)
		defer e.Close()
		putChainKeys(t, e, "proof/r/1", "p1")
		r := read(t, e, store.ChainSource, "proof/r/", "proof/r0", 0, false)
		none := read(t, e, store.ChainSource, "tx/9", "tx/9\x00", 1, false)
		must(t, e.ChainCommit(store.ChainPart{Puts: []store.KV{kv("tx/1", "seen")}}, r, none))
		wantChainKey(t, e, "tx/1", []byte("seen"))
		putChainKeys(t, e, "proof/r/2", "p2") // a new key inside the range read
		err := e.ChainCommit(store.ChainPart{Puts: []store.KV{kv("tx/1", "reorged")}}, r)
		wantReadRefused(t, err, store.ChainSource)
		wantChainKey(t, e, "tx/1", []byte("seen"))
		putChainKeys(t, e, "tx/9", "pending") // a key read absent, then put
		err = e.ChainCommit(store.ChainPart{Puts: []store.KV{kv("tx/1", "reorged")}}, none)
		wantReadRefused(t, err, store.ChainSource)
		wantChainKey(t, e, "tx/1", []byte("seen"))
		if err := e.ChainCommit(store.ChainPart{Puts: []store.KV{kv("tx/1", "x")}}, read(t, e, "b", "", "", 0, false)); err == nil || errors.Is(err, store.ErrRefused) {
			t.Fatalf("a chain write relying on a read of a set: %v, want an error", err)
		}
		wantChainKey(t, e, "tx/1", []byte("seen"))
	})
	t.Run("reads: a read of the writer's own set is of its committed keys", func(t *testing.T) {
		e := eng.New(t)
		defer e.Close()
		putKeys(t, e, "a", "k", "1")
		r := read(t, e, "a", "k", "k\x00", 1, false)
		w := writer(t, e, "a")
		c, d := blk("a one")
		must(t, w.Begin())
		must(t, w.Put(c, d))
		must(t, w.PutKey([]byte("k"), []byte("2"))) // the batch's own write is not what was read
		must(t, w.SetPointer(Pointer, c, nil))
		must(t, chainer(t, w).Hold(r))
		must(t, w.Commit())
	})
	t.Run("reads: Hold outside a batch is ErrNoBatch; a rollback drops the reads", func(t *testing.T) {
		e := eng.New(t)
		defer e.Close()
		w := writer(t, e, "a")
		if err := chainer(t, w).Hold(read(t, e, "b", "", "", 0, false)); !errors.Is(err, store.ErrNoBatch) {
			t.Fatal(err)
		}
		putKeys(t, e, "b", "x", "1")
		stale := store.Range{Source: "b", Digest: store.Digest(nil)}
		must(t, w.Begin())
		must(t, chainer(t, w).Hold(stale))
		must(t, w.Rollback())
		_, err := relying(t, w, nil, "a one")
		must(t, err)
	})
}

// runReadsConcurrent: instances that read each other's sets and commit at once never deadlock, and
// every write that went through relied on what was there: N instances each read the counter of the
// next one and write their own; any write whose read changed is refused.
func runReadsConcurrent(t *testing.T, eng Engine) {
	t.Run("reads: instances reading each other's sets commit at once without deadlock", func(t *testing.T) {
		e := eng.New(t)
		defer e.Close()
		const n, rounds = 4, 30
		sets := make([]string, n)
		for i := range sets {
			sets[i] = fmt.Sprint("s", i)
			putKeys(t, e, sets[i], "c", "0")
		}
		tips := make([][]byte, n)
		var wrote, refused atomic.Int64
		var wg sync.WaitGroup
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				w, err := e.Writer(sets[i])
				if err != nil {
					t.Error(err)
					return
				}
				for r := 0; r < rounds; r++ {
					rs := []store.Range{read(t, e, sets[(i+1)%n], "c", "c\x00", 1, false), read(t, e, sets[(i+n-1)%n], "c", "", 0, false)}
					c, d := blk(fmt.Sprint(sets[i], " ", r))
					w.Begin()
					w.Put(c, d)
					w.PutKey([]byte("c"), []byte(fmt.Sprint(r+1)))
					w.SetPointer(Pointer, c, tips[i])
					w.(store.Conditional).Hold(rs...)
					switch err := w.Commit(); {
					case err == nil:
						tips[i] = c
						wrote.Add(1)
					case errors.Is(err, store.ErrRefused):
						refused.Add(1)
					default:
						t.Errorf("%s: %v", sets[i], err)
						return
					}
				}
			}(i)
		}
		wg.Wait()
		if wrote.Load() == 0 || wrote.Load()+refused.Load() != n*rounds {
			t.Fatalf("wrote %d, refused %d", wrote.Load(), refused.Load())
		}
	})
}

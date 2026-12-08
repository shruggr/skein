package chain

import (
	"bytes"
	"errors"
	"path/filepath"
	"reflect"
	"sync"
	"testing"

	"github.com/ipfs/go-cid"

	"github.com/shruggr/skein/gohost/store"
	"github.com/shruggr/skein/gohost/store/pebble"
)

// memEqualsStore: the chain the store holds, loaded as at start, is the service's memory: every
// height's header (hash, root, time, bits, the version of its fact), the tip and its version.
func memEqualsStore(t *testing.T, e *env) {
	t.Helper()
	m, err := load(e.st)
	if err != nil || m == nil {
		t.Fatalf("load: %v %v", m, err)
	}
	live := e.s.mem
	live.mu.RLock()
	defer live.mu.RUnlock()
	if !reflect.DeepEqual(m.hs, live.hs) || m.tip != live.tip || m.tipV != live.tipV {
		t.Fatalf("memory (%d heights, tip %d#%d) is not the store's (%d heights, tip %d#%d)",
			len(live.hs), live.tip, live.tipV, len(m.hs), m.tip, m.tipV)
	}
}

func TestMemoryEqualsStoreAtStart(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *env) {
		memEqualsStore(t, e) // a new chain: block 0 alone
		if len(e.s.mem.hs) != 1 || e.s.mem.hs[0].version != 1 || e.s.Tip().Height != 0 {
			t.Fatalf("a new chain's memory: %d heights, tip %+v", len(e.s.mem.hs), e.s.Tip())
		}
		e.headers(1, e.c.Empty(), e.c.Empty(), e.c.Empty())
		e.s = e.service() // started again over a store holding headers
		memEqualsStore(t, e)
		if e.s.Tip().Height != 3 {
			t.Fatalf("tip %+v", e.s.Tip())
		}
	})
}

func TestMemoryEqualsStoreAfterRun(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *env) {
		e.headers(1, e.c.Empty(), e.c.Empty())
		memEqualsStore(t, e)
		e.headers(0, e.c.Empty(), e.c.Empty(), e.c.Empty())
		memEqualsStore(t, e)
		e.c.Fork(3)
		if r := e.headers(4, e.c.Empty()); r.Ignored != 1 { // a lighter branch
			t.Fatalf("%+v", r)
		}
		memEqualsStore(t, e)
		e.c.Fork(5)
		raw := e.c.Empty()
		e.headers(6, raw)
		if r := e.headers(6, raw); r.Known != 1 { // a known run
			t.Fatalf("%+v", r)
		}
		memEqualsStore(t, e)
	})
}

// A heavier branch replaces memory's entries from where it forks; a shorter heavier one writes a new
// version saying "no header" at every height above its tip, which memory holds, and a header later
// taken at such a height is the next version as usual.
func TestMemoryEqualsStoreAfterReorg(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *env) {
		e.headers(1, e.c.Empty(), e.c.Empty(), e.c.Empty(), e.c.Empty())
		e.c.Fork(2)
		if r := e.headers(3, e.c.Empty(), e.c.Empty(), e.c.Empty()); r.Replaced != 2 || r.Tip != 5 {
			t.Fatalf("a longer branch %+v", r)
		}
		memEqualsStore(t, e)
		e.c.Fork(2)
		if r := e.headers(3, e.c.Harder(0x1f7fffff)); r.Replaced != 3 || r.Tip != 3 {
			t.Fatalf("a shorter heavier branch %+v", r)
		}
		memEqualsStore(t, e)
		for h := uint32(4); h <= 5; h++ {
			r, err := e.s.Latest(HeaderName(h))
			if _, ok := e.s.mem.at(h); ok || err != nil || r == nil || len(strip(r.Fields)) != 1 {
				t.Fatalf("the fact at %d: %v %v", h, r, err)
			}
		}
		if v := e.s.mem.hs[5].version; v != 2 { // the longer branch's header, then "no header"
			t.Fatalf("the fact at 5 is at version %d", v)
		}
		e.s = e.service() // the load reads "no header" above the tip
		memEqualsStore(t, e)
		if r := e.headers(4, e.c.Empty(), e.c.Empty()); r.Added != 2 || r.Tip != 5 {
			t.Fatalf("headers above the old facts %+v", r)
		}
		if v := e.s.mem.hs[5].version; v != 3 {
			t.Fatalf("the fact at 5 is at version %d", v)
		}
		memEqualsStore(t, e)
	})
}

// A header write the store refuses (memory and the store apart: only the service writes those facts)
// changes nothing: memory still equals the store, and the next write is taken.
func TestMemoryUnchangedWhenWriteRefused(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *env) {
		h := hookedEnv(t, e)
		e.headers(1, e.c.Empty())
		h.at(1, nil, store.ErrRefused)
		raw := e.c.Empty()
		if _, err := e.s.TakeHeaders(e.ctx, 2, [][]byte{raw}); !errors.Is(err, store.ErrRefused) {
			t.Fatalf("a refused header write: %v", err)
		}
		memEqualsStore(t, e)
		if r := e.headers(2, raw); r.Added != 1 || r.Tip != 2 {
			t.Fatalf("%+v", r)
		}
		memEqualsStore(t, e)
	})
}

// A header write whose outcome is unknown (it landed; the engine said it failed) leaves memory
// stale: the next write reloads it from the store, and the follow-on of the write that landed is
// written (a transaction mined under the header it replaced goes back).
func TestMemoryReloadedAfterWriteError(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *env) {
		h := hookedEnv(t, e)
		f := e.funded(1)
		base := e.c.Height()
		g := e.c.Spend(f, 0, 900, nil)
		e.headers(base+1, e.c.Mine(g))
		e.mustCommit("a", beefOf(t, g))
		e.c.Fork(base)
		h.at(1, nil, errHooked)
		h.land = true
		if _, err := e.s.TakeHeaders(e.ctx, base+1, [][]byte{e.c.Empty(), e.c.Empty()}); !errors.Is(err, errHooked) {
			t.Fatalf("the reorg: %v", err)
		}
		if !e.s.mem.stale || e.s.Tip().Height != base+1 {
			t.Fatalf("memory: stale %v, tip %+v", e.s.mem.stale, e.s.Tip())
		}
		e.headers(base+3, e.c.Empty())
		memEqualsStore(t, e)
		if e.s.Tip().Height != base+3 {
			t.Fatalf("tip %+v", e.s.Tip())
		}
		if rs := e.wantStatus(g, "seen"); rs.text("reason") != "reorged" {
			t.Fatalf("g %v", rs.Fields)
		}
	})
}

func TestMemoryEqualsStoreAfterRestart(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "db")
	p, err := pebble.Open(dir, pebble.Options{})
	if err != nil {
		t.Fatal(err)
	}
	e := newEnv(t, p)
	e.headers(1, e.c.Empty(), e.c.Empty(), e.c.Empty())
	e.c.Fork(1)
	e.headers(2, e.c.Harder(0x1f7fffff)) // a fact above the tip, at 3
	before := e.s.mem.hs
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	if p, err = pebble.Open(dir, pebble.Options{}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { p.Close() })
	e.st = p
	e.s = e.service()
	if !reflect.DeepEqual(before, e.s.mem.hs) || e.s.Tip().Height != 2 {
		t.Fatalf("memory after a restart: tip %+v", e.s.Tip())
	}
	memEqualsStore(t, e)
	if r := e.headers(3, e.c.Empty()); r.Added != 1 || r.Tip != 3 {
		t.Fatalf("%+v", r)
	}
	memEqualsStore(t, e)
}

// counting: an engine counting its chain views' reads of header facts, the tip, and header blocks.
type counting struct {
	store.Engine
	mu    sync.Mutex
	reads []string
}

func (c *counting) ChainView() (store.View, error) {
	v, err := c.Engine.ChainView()
	return &countingView{View: v, c: c}, err
}

type countingView struct {
	store.View
	c *counting
}

var headerKeys = [][]byte{factPrefix(App+"/header/", false), factPrefix(TipName, true)}

func (v *countingView) count(what string, k []byte) {
	for _, p := range headerKeys {
		if bytes.HasPrefix(k, p) {
			v.c.mu.Lock()
			v.c.reads = append(v.c.reads, what+" "+string(k))
			v.c.mu.Unlock()
		}
	}
}

func (v *countingView) Get(k []byte) ([]byte, bool, error) {
	if c, err := cid.Cast(k); err == nil && c.Prefix().Codec == codecBitcoinBlock {
		v.c.mu.Lock()
		v.c.reads = append(v.c.reads, "header block "+c.String())
		v.c.mu.Unlock()
	}
	return v.View.Get(k)
}

func (v *countingView) Key(k []byte) ([]byte, bool, error) {
	v.count("key", k)
	return v.View.Key(k)
}

func (v *countingView) Keys(lo, hi []byte, limit int, reverse bool) ([]store.KV, error) {
	v.count("keys", lo)
	return v.View.Keys(lo, hi, limit, reverse)
}

// After the load, the service reads no header fact, no tip and no header block from the store: header
// runs, a reorg, the tip, checks and parts decide from memory.
func TestHeaderPathReadsNoHeaderFacts(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *env) {
		c := &counting{Engine: e.st}
		e.st = c
		e.s = e.service()
		if len(c.reads) == 0 {
			t.Fatal("the load read no header fact: the count sees nothing")
		}
		c.reads = nil
		f := e.funded(2)
		base := e.c.Height()
		g := e.c.Spend(f, 0, 900, nil)
		e.headers(base+1, e.c.Mine(g), e.c.Empty())
		e.mustCommit("a", beefOf(t, g))
		e.c.Fork(base)
		e.headers(base+1, e.c.Empty(), e.c.Empty(), e.c.Empty())
		_ = e.s.Tip()
		if _, r, err := e.s.Validate(e.ctx, beefOf(t, e.c.Spend(f, 1, 900, nil))); r != nil || err != nil {
			t.Fatal(r, err)
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		if len(c.reads) != 0 {
			t.Fatalf("%d reads of header facts: %v", len(c.reads), c.reads)
		}
	})
}

// A part made while memory lags the store (a header write has landed; memory not yet moved) relies on
// the header version memory held: its save is refused.
func TestPartWhileMemoryLagsRefused(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *env) {
		h := hookedEnv(t, e)
		f := e.funded(1)
		base := e.c.Height()
		g := e.c.Spend(f, 0, 900, nil)
		e.headers(base+1, e.c.Mine(g))
		var saved error
		h.at(1, nil, nil)
		h.after = func() { // the header write has landed; memory has not moved
			pg, r, err := e.s.Part(e.ctx, beefOf(t, g))
			if r != nil || err != nil {
				t.Error(r, err)
				return
			}
			w := e.entry("a")
			w.(store.Conditional).Chain(pg.Part)
			saved = w.Commit()
		}
		e.c.Fork(base)
		e.headers(base+1, e.c.Empty(), e.c.Empty())
		if !errors.Is(saved, store.ErrRefused) {
			t.Fatalf("a part made while memory lagged: %v", saved)
		}
		e.wantStatus(g, "")
		memEqualsStore(t, e)
	})
}

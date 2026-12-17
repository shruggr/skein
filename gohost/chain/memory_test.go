package chain_test

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/shruggr/skein/gohost/chain"
	"github.com/shruggr/skein/gohost/kernel"
	"github.com/shruggr/skein/gohost/pool"
	"github.com/shruggr/skein/gohost/store"
)

func TestMemoryEqualsStoreAtStart(t *testing.T) {
	eachEnv(t, func(t *testing.T, e *env) {
		memEqualsStore(t, e) // a new chain: block 0 alone
		m := chain.Mem(e.s)
		if v, h := m.At(0); m.Heights() != 1 || v != 1 || !h || e.s.Tip().Height != 0 {
			t.Fatalf("a new chain's memory: %d heights, tip %+v", m.Heights(), e.s.Tip())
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
	eachEnv(t, func(t *testing.T, e *env) {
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
	eachEnv(t, func(t *testing.T, e *env) {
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
			r, err := e.s.Latest(chain.HeightName(h))
			if err != nil || r == nil || !r.CID.Equals(chain.ZeroBlock) || r.Fields != nil {
				t.Fatalf("the fact at %d: %v %v, want the bitcoin-block zero hash", h, r, err)
			}
			if _, header := chain.Mem(e.s).At(h); header {
				t.Fatalf("memory holds a header at %d", h)
			}
		}
		if v, _ := chain.Mem(e.s).At(5); v != 2 { // the longer branch's header, then "no header"
			t.Fatalf("the fact at 5 is at version %d", v)
		}
		e.s = e.service() // the load reads "no header" above the tip
		memEqualsStore(t, e)
		if r := e.headers(4, e.c.Empty(), e.c.Empty()); r.Added != 2 || r.Tip != 5 {
			t.Fatalf("headers above the old facts %+v", r)
		}
		if v, _ := chain.Mem(e.s).At(5); v != 3 {
			t.Fatalf("the fact at 5 is at version %d", v)
		}
		memEqualsStore(t, e)
	})
}

// A header write the store refuses (memory and the store apart: only the service writes those facts)
// changes nothing: memory still equals the store, and the next write is taken.
func TestMemoryUnchangedWhenWriteRefused(t *testing.T) {
	eachEnv(t, func(t *testing.T, e *env) {
		e.headers(1, e.c.Empty())
		e.st.at(1, nil, store.ErrRefused)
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
// stale: the next write reloads it from the store; the write that landed replaced the header a
// transaction was proven under (its proof and its spend stay stored and no longer stand).
func TestMemoryReloadedAfterWriteError(t *testing.T) {
	eachEnv(t, func(t *testing.T, e *env) {
		f := e.funded(1)
		base := e.c.Height()
		g := e.c.Spend(f, 0, 900, nil)
		e.headers(base+1, e.c.Mine(g))
		e.mustCommit("a", beefOf(t, g), g)
		e.c.Fork(base)
		e.st.at(1, nil, errHooked)
		e.st.setLand()
		if _, err := e.s.TakeHeaders(e.ctx, base+1, [][]byte{e.c.Empty(), e.c.Empty()}); !errors.Is(err, errHooked) {
			t.Fatalf("the reorg: %v", err)
		}
		if !chain.Stale(e.s) || e.s.Tip().Height != base+1 {
			t.Fatalf("memory: stale %v, tip %+v", chain.Stale(e.s), e.s.Tip())
		}
		e.headers(base+3, e.c.Empty())
		memEqualsStore(t, e)
		if e.s.Tip().Height != base+3 {
			t.Fatalf("tip %+v", e.s.Tip())
		}
		e.wantNotStanding(g)
		e.wantSpenderNotStanding(f, 0)
	})
}

func TestMemoryEqualsStoreAfterRestart(t *testing.T) {
	eachEngine(t, func(t *testing.T, eng *kernel.Engine) {
		dir := filepath.Join(t.TempDir(), "db")
		p := pebbleStore(t, dir)
		e := newEnv(t, eng, p)
		e.headers(1, e.c.Empty(), e.c.Empty(), e.c.Empty())
		e.c.Fork(1)
		e.headers(2, e.c.Harder(0x1f7fffff)) // a fact above the tip, at 3
		before := chain.Mem(e.s)
		e.p.Close()
		if err := p.Close(); err != nil {
			t.Fatal(err)
		}
		p = pebbleStore(t, dir)
		t.Cleanup(func() { p.Close() })
		e.open(p)
		if !before.Equal(chain.Mem(e.s)) || e.s.Tip().Height != 2 {
			t.Fatalf("memory after a restart: tip %+v", e.s.Tip())
		}
		memEqualsStore(t, e)
		if r := e.headers(3, e.c.Empty()); r.Added != 1 || r.Tip != 3 {
			t.Fatalf("%+v", r)
		}
		memEqualsStore(t, e)
	})
}

// After the load, the service reads no header fact, no tip and no header block from the store: header
// runs, a reorg, the tip, the module's checks and parts decide from memory.
func TestHeaderPathReadsNoHeaderFacts(t *testing.T) {
	eachEnv(t, func(t *testing.T, e *env) {
		e.boot("a")
		e.boot("b")
		e.st.countReads()
		e.s = e.service()
		if len(e.st.counted()) == 0 {
			t.Fatal("the load read no header fact: the count sees nothing")
		}
		e.st.countReads()
		f := e.funded(2)
		base := e.c.Height()
		g := e.c.Spend(f, 0, 900, nil)
		e.headers(base+1, e.c.Mine(g), e.c.Empty())
		e.mustCommit("a", beefOf(t, g), g)
		e.c.Fork(base)
		e.headers(base+1, e.c.Empty(), e.c.Empty(), e.c.Empty())
		_ = e.s.Tip()
		x := e.check("b", beefOf(t, e.c.Spend(f, 1, 900, nil)))
		if ref := refusedOf(x); ref != nil {
			t.Fatal(ref)
		}
		if reads := e.st.counted(); len(reads) != 0 {
			t.Fatalf("%d reads of header facts: %v", len(reads), reads)
		}
	})
}

// A part made while memory lags the store — a header write landed whose outcome was unknown (the
// engine said it failed): memory stale, not moved, until the next header write reloads it — relies on
// the header version memory held: its save is refused, and made again while memory still lags,
// refused again, until the bound (pool.ErrContended); nothing of it written. (A header write that
// succeeds leaves no such moment: memory is held from its commit until it is applied.)
func TestPartWhileMemoryLagsRefused(t *testing.T) {
	eachEnv(t, func(t *testing.T, e *env) {
		f := e.funded(1)
		base := e.c.Height()
		g := e.c.Spend(f, 0, 900, nil)
		e.headers(base+1, e.c.Mine(g))
		e.boot("a")
		n := e.logLen("a")
		e.st.at(1, nil, errHooked)
		e.st.setLand()
		e.c.Fork(base)
		if _, err := e.s.TakeHeaders(e.ctx, base+1, [][]byte{e.c.Empty(), e.c.Empty()}); !errors.Is(err, errHooked) {
			t.Fatalf("the reorg: %v", err)
		}
		if !chain.Stale(e.s) || e.s.Tip().Height != base+1 {
			t.Fatalf("memory: stale %v, tip %+v", chain.Stale(e.s), e.s.Tip())
		}
		if _, err := e.commit("a", beefOf(t, g)); !errors.Is(err, pool.ErrContended) {
			t.Fatalf("a part made while memory lagged: %v", err)
		}
		if e.holds(g) || e.proven(g) || len(e.follows("a", g)) != 0 || e.logLen("a") != n {
			t.Fatal("written")
		}
		e.headers(base+3, e.c.Empty())
		memEqualsStore(t, e)
	})
}

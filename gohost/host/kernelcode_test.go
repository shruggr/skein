package host

import (
	"context"
	"crypto/sha256"
	"sync"
	"testing"

	"github.com/ipfs/go-cid"

	"github.com/shruggr/skein/gohost/engine"
	"github.com/shruggr/skein/gohost/engine/enginetest"
	"github.com/shruggr/skein/gohost/kernelwasm"
	"github.com/shruggr/skein/gohost/store"
)

// traced: an engine.Runtime that counts each module compiled (by sha256 of its bytes) and records the
// module of every `skein_enter` call (one per kernel call): which kernel ran (test only).
type traced struct {
	engine.Runtime
	mu       sync.Mutex
	compiles map[[32]byte]int
	enters   [][32]byte
}

func (r *traced) Compile(b []byte) (engine.Module, error) {
	m, err := r.Runtime.Compile(b)
	if err != nil {
		return nil, err
	}
	s := sha256.Sum256(b)
	r.mu.Lock()
	r.compiles[s]++
	r.mu.Unlock()
	return &tracedModule{Module: m, sha: s, r: r}, nil
}

func (r *traced) seen() (compiles map[[32]byte]int, enters [][32]byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	compiles = map[[32]byte]int{}
	for s, n := range r.compiles {
		compiles[s] = n
	}
	return compiles, append([][32]byte(nil), r.enters...)
}

type tracedModule struct {
	engine.Module
	sha [32]byte
	r   *traced
}

func (m *tracedModule) Instantiate(h engine.Hosts, data any) (engine.Instance, error) {
	i, err := m.Module.Instantiate(h, data)
	if err != nil {
		return nil, err
	}
	return &tracedInstance{Instance: i, m: m}, nil
}

type tracedInstance struct {
	engine.Instance
	m *tracedModule
}

func (i *tracedInstance) Call(name string, args ...uint64) ([]uint64, error) {
	if name == "skein_enter" {
		i.m.r.mu.Lock()
		i.m.r.enters = append(i.m.r.enters, i.m.sha)
		i.m.r.mu.Unlock()
	}
	return i.Instance.Call(name, args...)
}

// plan-ka-kernelcode 6.3 8: a home's first start makes the host and chain instances with the binary's
// kernel as their app `kernel`: their first step (tick 1) states kernel/head/kernel/app (its program's
// code.wasm = RawCID(kernelwasm)) and kernel/code → {code: RawCID(kernelwasm)}. A restart on the same
// home makes nothing again (one kernel/code each, at tick 1) and runs them from kernel/code: the
// restarted host's runtime (traced: each `skein_enter` recorded with the sha256 of its module) runs
// a claim on each, every kernel call on the shipped kernel's module, which it compiled once — read
// from the instances (no instance is made at the restart, so nothing hands the Maker's kernel to the
// pool).
func TestHomeInstancesRunTheBinarysKernel(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		var mu sync.Mutex
		var rts []*traced
		tb := enginetest.Backend{Name: b.Name, New: func() engine.Runtime {
			r := &traced{Runtime: b.New(), compiles: map[[32]byte]int{}}
			mu.Lock()
			rts = append(rts, r)
			mu.Unlock()
			return r
		}}
		latest := func() *traced { mu.Lock(); defer mu.Unlock(); return rts[len(rts)-1] }
		v := hostingEnv(t, tb, opt{})
		k := kernelwasm.Bytes()
		ks := sha256.Sum256(k)
		code := rawCID(k)
		handles := []string{v.h.HostInstance(), ChainInstance}
		kernelFacts := func() {
			t.Helper()
			for _, h := range handles {
				if err := v.h.Pool().View(context.Background(), h, func(s store.View) error {
					heads, codes := versionsOf(t, s, "kernel/head/kernel/app"), versionsOf(t, s, "kernel/code")
					if len(heads) != 1 || len(codes) != 1 || heads[0].Tick != 1 || codes[0].Tick != 1 || codes[0].I != heads[0].I+1 {
						t.Fatalf("%s: the kernel facts: head %+v, code %+v", h, heads, codes)
					}
					if c, _ := getMap(t, s, codes[0].Record)["code"].(cid.Cid); !c.Equals(code) {
						t.Fatalf("%s: kernel/code names %s, want %s", h, c, code)
					}
					pc, _ := getMap(t, s, heads[0].Record)["programs"].(map[string]any)["kernel"].(cid.Cid)
					if w, _ := getMap(t, s, pc)["code"].(map[string]any)["wasm"].(cid.Cid); !w.Equals(code) {
						t.Fatalf("%s: the kernel app's program names %s", h, w)
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
		}
		kernelFacts()
		if cs, es := latest().seen(); cs[ks] != 1 || len(es) == 0 {
			t.Fatalf("the first start: the kernel compiled %d times, %d kernel calls", cs[ks], len(es))
		}

		v.stop()
		v.start()
		kernelFacts()
		for _, h := range handles {
			if r := v.claimAt(v.client(), h); r.status != 200 {
				t.Fatalf("the claim of %s after the restart: %s", h, r)
			}
		}
		rt := latest()
		if len(rts) != 2 {
			t.Fatalf("%d runtimes, want one per start", len(rts))
		}
		cs, es := rt.seen()
		if cs[ks] != 1 || len(es) < len(handles) {
			t.Fatalf("after the restart: the kernel compiled %d times, %d kernel calls", cs[ks], len(es))
		}
		for i, s := range es {
			if s != ks {
				t.Fatalf("after the restart: kernel call %d ran the module %x, want the shipped kernel's", i+1, s[:6])
			}
		}
	})
}

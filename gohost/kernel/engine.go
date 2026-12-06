// Package kernel runs skein's wasm kernel (kernel-zig, `zig build wasm`) as Go values, to the
// kernel's own interface (kernel-zig/src/wasm.zig, wasm_store.zig, engine_host.zig): an Engine is the
// kernel compiled once with its 28 imports defined once; a Kernel is one instance of it, opened on
// one instance's store at a time (a writer, a view, the host chain holder) or used for one
// skein_boot. Every import finds the Kernel it serves from the call itself (engine.Caller.Data), and
// the Kernel holds what it is open on: its stores by kernel store id and its Peers. No globals.
//
// Programs (an app's wasm, fuel-instrumented by the kernel) are compiled once per content (SHA-256)
// per Engine and shared by every Kernel; each program instance is closed when the kernel releases
// it at the end of its run.
package kernel

import (
	"crypto/sha256"
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/shruggr/skein/gohost/engine"
)

// Engine: the kernel compiled once. Safe for concurrent use.
type Engine struct {
	rt     engine.Runtime
	kernel engine.Module
	hosts  engine.Hosts
	t0     time.Time

	mu    sync.Mutex
	progs map[[32]byte]*program

	compiled atomic.Int64 // program modules compiled
	live     atomic.Int64 // program instances not yet closed
}

// program: one compiled program module and its imports' trampolines, defined once.
type program struct {
	once  sync.Once
	mod   engine.Module
	hosts engine.Hosts
	err   string
}

// NewEngine compiles the kernel and defines its imports. The kernel's import list must be exactly
// the table this package defines (imports.go): a kernel whose imports differ is refused, the import
// named.
func NewEngine(rt engine.Runtime, wasm []byte) (*Engine, error) {
	m, err := rt.Compile(wasm)
	if err != nil {
		return nil, fmt.Errorf("kernel: compiling the kernel: %w", err)
	}
	defs := imports()
	if err := sameImports(m.FuncImports(), defs); err != nil {
		m.Close()
		return nil, err
	}
	h, err := rt.Hosts(defs)
	if err != nil {
		m.Close()
		return nil, fmt.Errorf("kernel: defining the kernel's imports: %w", err)
	}
	return &Engine{rt: rt, kernel: m, hosts: h, t0: time.Now(), progs: map[[32]byte]*program{}}, nil
}

func sig(module, name string, params, results []engine.ValType) string {
	ps := make([]string, len(params))
	for i, p := range params {
		ps[i] = p.String()
	}
	rs := make([]string, len(results))
	for i, r := range results {
		rs[i] = r.String()
	}
	return fmt.Sprintf("%s.%s(%s) -> (%s)", module, name, strings.Join(ps, ", "), strings.Join(rs, ", "))
}

func sameImports(got []engine.FuncImport, defs []engine.HostDef) error {
	want := map[string]string{}
	for _, d := range defs {
		want[d.Module+"."+d.Name] = sig(d.Module, d.Name, d.Params, d.Results)
	}
	var diff []string
	seen := map[string]bool{}
	for _, f := range got {
		k := f.Module + "." + f.Name
		seen[k] = true
		s := sig(f.Module, f.Name, f.Params, f.Results)
		if w, ok := want[k]; !ok {
			diff = append(diff, "the kernel imports "+s+"; this host defines no such import")
		} else if w != s {
			diff = append(diff, "the kernel imports "+s+"; this host defines "+w)
		}
	}
	for k, w := range want {
		if !seen[k] {
			diff = append(diff, "this host defines "+w+"; the kernel does not import it")
		}
	}
	if len(diff) > 0 {
		sort.Strings(diff)
		return fmt.Errorf("kernel: the kernel's imports are not this host's: %s", strings.Join(diff, "; "))
	}
	return nil
}

// Name: the engine backend's name.
func (e *Engine) Name() string { return e.rt.Name() }

// Close frees the compiled kernel and programs. Every Kernel must be discarded first.
func (e *Engine) Close() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, p := range e.progs {
		if p.mod != nil {
			p.mod.Close()
		}
		if p.hosts != nil {
			p.hosts.Close()
		}
	}
	e.progs = nil
	e.hosts.Close()
	return e.kernel.Close()
}

// program: the compiled module for these (instrumented) bytes, compiled once per content.
func (e *Engine) program(b []byte) *program {
	sum := sha256.Sum256(b)
	e.mu.Lock()
	p := e.progs[sum]
	if p == nil {
		p = &program{}
		e.progs[sum] = p
	}
	e.mu.Unlock()
	p.once.Do(func() {
		m, err := e.rt.Compile(b)
		if err != nil {
			p.err = err.Error()
			return
		}
		e.compiled.Add(1)
		var defs []engine.HostDef
		for i, fi := range m.FuncImports() {
			defs = append(defs, trampoline(fi, int32(i)))
		}
		h, err := e.rt.Hosts(defs)
		if err != nil {
			m.Close()
			p.err = err.Error()
			return
		}
		p.mod, p.hosts = m, h
	})
	return p
}

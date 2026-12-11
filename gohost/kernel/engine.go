// Package kernel runs skein's wasm kernel (kernel-zig, `zig build wasm`) as Go values, to the
// kernel's own interface (kernel-zig/src/wasm.zig, wasm_store.zig, engine_host.zig): an Engine is the
// kernel compiled once with its 23 imports defined once; a Kernel is one instance of it, used for
// one call at a time (Enter: skein_enter over the store the host binds for that call, a view or the
// instance's writer) and holding nothing of an instance between calls. Every import finds the Kernel
// it serves from the call itself (engine.Caller.Data), and the Kernel holds what the call is bound
// to: its store, its Peers and the call's notes. No globals.
//
// Programs (an app's wasm) are counted for fuel by the fuel compiler the instance declares (its
// `kernel/fuel`, named in the kernel's compile call; kernel-app fuel stage) — one of the compilers
// this Engine has — then compiled, once per {content (SHA-256), compiler} per Engine, and shared by
// every Kernel; nothing of it is stored. Each program instance is closed when the kernel releases it
// at the end of its run.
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
	"github.com/shruggr/skein/gohost/fuel"
)

// Engine: the kernel compiled once. Safe for concurrent use.
type Engine struct {
	rt     engine.Runtime
	kernel engine.Module
	hosts  engine.Hosts
	t0     time.Time
	// The fuel compilers this Engine has, by name (raw CID).
	compilers map[string]*fuel.Compiler

	mu    sync.Mutex
	progs map[progKey]*program

	compiled atomic.Int64 // program modules compiled
	live     atomic.Int64 // program instances not yet closed
}

// progKey: a program's code (SHA-256) and the fuel compiler it is counted with (its raw CID).
type progKey struct {
	code     [32]byte
	compiler string
}

// program: one counted, compiled program module and its imports' trampolines, defined once.
type program struct {
	once  sync.Once
	mod   engine.Module
	hosts engine.Hosts
	err   string // the compiler's refusal, or the engine's compile error: the kernel's answer
	fault error  // the compiler itself failed: a host fault
}

// NewEngine compiles the kernel and defines its imports, and compiles the fuel compilers this
// Engine has (each a compiler module's bytes; gohost/fuelwasm is skein's). The kernel's import list
// must be exactly the table this package defines (imports.go): a kernel whose imports differ is
// refused, the import named.
func NewEngine(rt engine.Runtime, wasm []byte, compilers ...[]byte) (*Engine, error) {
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
	e := &Engine{rt: rt, kernel: m, hosts: h, t0: time.Now(), compilers: map[string]*fuel.Compiler{}, progs: map[progKey]*program{}}
	for _, b := range compilers {
		c, err := fuel.New(rt, b)
		if err != nil {
			e.Close()
			return nil, err
		}
		e.compilers[string(c.Name())] = c
	}
	return e, nil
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

// Runtime: the engine runtime the kernel runs on (a module the host runs beside it runs on the same:
// chain.Config.Runtime).
func (e *Engine) Runtime() engine.Runtime { return e.rt }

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
	for _, c := range e.compilers {
		c.Close()
	}
	e.compilers = nil
	e.hosts.Close()
	return e.kernel.Close()
}

// program: the module for code counted by compiler c, counted and compiled once per {content,
// compiler}.
func (e *Engine) program(code []byte, c *fuel.Compiler) *program {
	key := progKey{code: sha256.Sum256(code), compiler: string(c.Name())}
	e.mu.Lock()
	p := e.progs[key]
	if p == nil {
		p = &program{}
		e.progs[key] = p
	}
	e.mu.Unlock()
	p.once.Do(func() {
		b, refused, err := c.Count(code)
		if err != nil {
			p.fault = err
			return
		}
		if refused != "" {
			p.err = refused
			return
		}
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

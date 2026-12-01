// Package wazero is the pure-Go engine backend (github.com/tetratelabs/wazero, pinned in go.mod).
//
// Experimental wazero APIs used (pinned to the version in go.mod; see the WP-H1 build log):
//   - experimental.WithImportResolver: an instance's imports are linked to this Runtime's host
//     function sets per instantiation, without registering module names in wazero's global name
//     space (programs import `skein`, `wasi_snapshot_preview1`, … and many sets coexist).
//   - experimental.WithMemoryAllocator (alloc_linux.go): linear memories reserved by mmap, so a
//     memory.grow never copies and a fresh memory costs nothing until touched.
//   - experimental.CoreFeaturesThreads: atomics compile, as on V8 and wasmtime with threads on.
package wazero

import (
	"context"
	"errors"
	"strings"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
	"github.com/tetratelabs/wazero/experimental"

	"github.com/shruggr/skein/gohost/engine"
)

// Version is the wazero version this backend is pinned to (its trap texts are this version's).
const Version = "v1.12.0"

// Options for New.
type Options struct {
	// DefaultMemory: wazero's own memory allocator (Go slices) instead of the mmap one on linux.
	DefaultMemory bool
}

type runtime struct {
	rt    wazero.Runtime
	alloc experimental.MemoryAllocator
}

// New makes a Runtime: wazero's compiler, WebAssembly 2.0 + threads.
func New(o Options) engine.Runtime {
	cfg := wazero.NewRuntimeConfigCompiler().
		WithCoreFeatures(api.CoreFeaturesV2 | experimental.CoreFeaturesThreads).
		WithCloseOnContextDone(false)
	r := &runtime{rt: wazero.NewRuntimeWithConfig(context.Background(), cfg)}
	if !o.DefaultMemory {
		r.alloc = allocator()
	}
	return r
}

func (r *runtime) Name() string {
	if r.alloc == nil {
		return "wazero " + Version
	}
	return "wazero " + Version + " (mmap memory)"
}

func (r *runtime) Close() error { return r.rt.Close(context.Background()) }

var toWz = map[engine.ValType]api.ValueType{engine.I32: api.ValueTypeI32, engine.I64: api.ValueTypeI64, engine.F32: api.ValueTypeF32, engine.F64: api.ValueTypeF64}
var fromWz = map[api.ValueType]engine.ValType{api.ValueTypeI32: engine.I32, api.ValueTypeI64: engine.I64, api.ValueTypeF32: engine.F32, api.ValueTypeF64: engine.F64}

func wzTypes(ts []engine.ValType) []api.ValueType {
	out := make([]api.ValueType, len(ts))
	for i, t := range ts {
		out[i] = toWz[t]
	}
	return out
}

func valTypes(ts []api.ValueType) []engine.ValType {
	out := make([]engine.ValType, len(ts))
	for i, t := range ts {
		out[i] = fromWz[t]
	}
	return out
}

type dataKey struct{}

type caller struct{ ctx context.Context }

func (c caller) Data() any { return c.ctx.Value(dataKey{}) }

type hosts struct{ mods map[string]api.Module }

func (h *hosts) Close() error {
	var first error
	for _, m := range h.mods {
		if err := m.Close(context.Background()); err != nil && first == nil {
			first = err
		}
	}
	return first
}

// hostError carries a host function's error through wazero's unwinding (wazero recovers the panic
// and returns it from the Call, wrapped).
type hostError struct{ err error }

func (h hostError) Error() string { return h.err.Error() }

func (r *runtime) Hosts(defs []engine.HostDef) (engine.Hosts, error) {
	ctx := context.Background()
	builders := map[string]wazero.HostModuleBuilder{}
	var order []string
	for _, d := range defs {
		b := builders[d.Module]
		if b == nil {
			b = r.rt.NewHostModuleBuilder(d.Module)
			builders[d.Module] = b
			order = append(order, d.Module)
		}
		fn := d.Fn
		b.NewFunctionBuilder().WithGoFunction(api.GoFunc(func(ctx context.Context, stack []uint64) {
			if err := fn(caller{ctx}, stack); err != nil {
				panic(hostError{err})
			}
		}), wzTypes(d.Params), wzTypes(d.Results)).Export(d.Name)
	}
	h := &hosts{mods: map[string]api.Module{}}
	for _, ns := range order {
		cm, err := builders[ns].Compile(ctx)
		if err != nil {
			h.Close()
			return nil, err
		}
		// Anonymous: linked only through WithImportResolver, never by name.
		m, err := r.rt.InstantiateModule(ctx, cm, wazero.NewModuleConfig().WithName(""))
		if err != nil {
			h.Close()
			return nil, err
		}
		h.mods[ns] = m
	}
	return h, nil
}

type module struct {
	r  *runtime
	cm wazero.CompiledModule
}

func (r *runtime) Compile(b []byte) (engine.Module, error) {
	cm, err := r.rt.CompileModule(context.Background(), b)
	if err != nil {
		return nil, err
	}
	return &module{r: r, cm: cm}, nil
}

func (m *module) Close() error { return m.cm.Close(context.Background()) }

func (m *module) FuncImports() []engine.FuncImport {
	var out []engine.FuncImport
	for _, f := range m.cm.ImportedFunctions() {
		mod, name, _ := f.Import()
		out = append(out, engine.FuncImport{Module: mod, Name: name, Params: valTypes(f.ParamTypes()), Results: valTypes(f.ResultTypes())})
	}
	return out
}

type instance struct {
	ctx  context.Context
	mod  api.Module
	mem  api.Memory
	free map[string][]api.Function
}

func (m *module) Instantiate(h engine.Hosts, data any) (engine.Instance, error) {
	hs, ok := h.(*hosts)
	if !ok {
		return nil, errors.New("wazero: host functions from another backend")
	}
	ctx := context.WithValue(context.Background(), dataKey{}, data)
	if m.r.alloc != nil {
		ctx = experimental.WithMemoryAllocator(ctx, m.r.alloc)
	}
	rctx := experimental.WithImportResolver(ctx, func(name string) api.Module { return hs.mods[name] })
	mod, err := m.r.rt.InstantiateModule(rctx, m.cm, wazero.NewModuleConfig().WithName("").WithStartFunctions())
	if err != nil {
		return nil, err
	}
	return &instance{ctx: ctx, mod: mod, mem: mod.ExportedMemory("memory"), free: map[string][]api.Function{}}, nil
}

// ErrNoExport: Call of a name the instance does not export as a function.
var ErrNoExport = errors.New("wazero: no such exported function")

// fn: an api.Function for the export. An api.Function is one call stack, and an export may be
// re-entered while a call of it runs (the kernel's skein_host_call): each nesting level takes its
// own from a small pool.
func (i *instance) fn(name string) api.Function {
	l := i.free[name]
	if n := len(l); n > 0 {
		f := l[n-1]
		i.free[name] = l[:n-1]
		return f
	}
	return i.mod.ExportedFunction(name)
}

func (i *instance) Call(name string, args ...uint64) ([]uint64, error) {
	f := i.fn(name)
	if f == nil {
		return nil, ErrNoExport
	}
	r, err := f.Call(i.ctx, args...)
	i.free[name] = append(i.free[name], f)
	return r, err
}

func (i *instance) HasExport(name string) bool { return i.mod.ExportedFunction(name) != nil }

func (i *instance) Memory() []byte {
	if i.mem == nil {
		return nil
	}
	b, _ := i.mem.Read(0, i.mem.Size())
	return b
}

func (i *instance) GlobalGet(name string) (uint64, bool) {
	g := i.mod.ExportedGlobal(name)
	if g == nil {
		return 0, false
	}
	return g.Get(), true
}

func (i *instance) GlobalSet(name string, v uint64) bool {
	g, ok := i.mod.ExportedGlobal(name).(api.MutableGlobal)
	if !ok {
		return false
	}
	g.Set(v)
	return true
}

func (i *instance) Close() error { return i.mod.Close(context.Background()) }

// traps: wazero's own runtime error texts (internal/wasmruntime/errors.go at Version) → the
// kernel's class. wazero has no public trap type; a test per row pins this table to Version.
var traps = map[string]int{
	"unreachable":                   engine.TrapUnreachable,
	"out of bounds memory access":   engine.TrapMemoryOutOfBounds,
	"invalid table access":          engine.TrapTableOrIndirectCall,
	"indirect call type mismatch":   engine.TrapTableOrIndirectCall,
	"integer divide by zero":        engine.TrapDivideByZero,
	"integer overflow":              engine.TrapIntegerUnrepresentable,
	"invalid conversion to integer": engine.TrapIntegerUnrepresentable,
	"stack overflow":                engine.TrapStackOverflow,
}

func (r *runtime) TrapClass(err error) (int, bool) {
	if err == nil {
		return 0, false
	}
	var he hostError
	if errors.As(err, &he) {
		return 0, false
	}
	msg := err.Error()
	if msg == "stack overflow" {
		return engine.TrapStackOverflow, true
	}
	const prefix = "wasm error: "
	if !strings.HasPrefix(msg, prefix) {
		return 0, false
	}
	m := strings.TrimPrefix(msg, prefix)
	if k := strings.IndexByte(m, '\n'); k >= 0 {
		m = m[:k]
	}
	if c, ok := traps[m]; ok {
		return c, true
	}
	return engine.TrapOther, true
}

// LiveMappings: the linear memories the mmap allocator has mapped and not yet freed (0 off linux).
// For tests and diagnostics: every closed instance gives its mapping back.
func LiveMappings() int64 { return liveMaps.Load() }

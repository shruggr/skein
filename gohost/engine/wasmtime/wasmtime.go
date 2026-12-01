//go:build wasmtime

// Package wasmtime is the cgo engine backend (github.com/bytecodealliance/wasmtime-go, pinned in
// go.mod). Built only with the tag `wasmtime`; the default build (CGO_ENABLED=0) never compiles it.
//
// Every instance has its own wasmtime Store, created with the instance's data (Caller.Data reads
// it back in a host function: wasmtime gives a host call no context.Context). So closing an
// instance frees it: a program instance closed after its run is gone, not kept in the kernel's
// Store until the kernel closes.
package wasmtime

import (
	"errors"
	"math"

	"github.com/bytecodealliance/wasmtime-go/v51"

	"github.com/shruggr/skein/gohost/engine"
)

// Version is the wasmtime-go version this backend is pinned to.
const Version = "v51.0.0"

type runtime struct{ eng *wasmtime.Engine }

// New makes a Runtime: Cranelift, no fuel (programs count their own), no epochs, threads on.
func New() engine.Runtime {
	cfg := wasmtime.NewConfig()
	cfg.SetStrategy(wasmtime.StrategyCranelift)
	cfg.SetConsumeFuel(false)
	cfg.SetEpochInterruption(false)
	cfg.SetWasmThreads(true)
	cfg.SetCraneliftNanCanonicalization(false)
	return &runtime{eng: wasmtime.NewEngineWithConfig(cfg)}
}

func (r *runtime) Name() string { return "wasmtime-go " + Version }
func (r *runtime) Close() error { r.eng.Close(); return nil }

func kind(t engine.ValType) wasmtime.ValKind {
	switch t {
	case engine.I32:
		return wasmtime.KindI32
	case engine.I64:
		return wasmtime.KindI64
	case engine.F32:
		return wasmtime.KindF32
	}
	return wasmtime.KindF64
}

func wtTypes(ts []engine.ValType) []*wasmtime.ValType {
	out := make([]*wasmtime.ValType, len(ts))
	for i, t := range ts {
		out[i] = wasmtime.NewValType(kind(t))
	}
	return out
}

func valType(k wasmtime.ValKind) engine.ValType {
	switch k {
	case wasmtime.KindI32:
		return engine.I32
	case wasmtime.KindI64:
		return engine.I64
	case wasmtime.KindF32:
		return engine.F32
	case wasmtime.KindF64:
		return engine.F64
	}
	return 0
}

func valTypes(ts []*wasmtime.ValType) []engine.ValType {
	out := make([]engine.ValType, len(ts))
	for i, t := range ts {
		out[i] = valType(t.Kind())
	}
	return out
}

func toWord(v wasmtime.Val) uint64 {
	switch v.Kind() {
	case wasmtime.KindI32:
		return uint64(uint32(v.I32()))
	case wasmtime.KindI64:
		return uint64(v.I64())
	case wasmtime.KindF32:
		return uint64(math.Float32bits(v.F32()))
	}
	return math.Float64bits(v.F64())
}

func fromWord(t engine.ValType, x uint64) wasmtime.Val {
	switch t {
	case engine.I32:
		return wasmtime.ValI32(int32(uint32(x)))
	case engine.I64:
		return wasmtime.ValI64(int64(x))
	case engine.F32:
		return wasmtime.ValF32(math.Float32frombits(uint32(x)))
	}
	return wasmtime.ValF64(math.Float64frombits(x))
}

type caller struct{ c *wasmtime.Caller }

func (c caller) Data() any { return c.c.Data() }

type hosts struct{ l *wasmtime.Linker }

func (h *hosts) Close() error { h.l.Close(); return nil }

func (r *runtime) Hosts(defs []engine.HostDef) (engine.Hosts, error) {
	l := wasmtime.NewLinker(r.eng)
	for _, d := range defs {
		d := d
		n := max(len(d.Params), len(d.Results))
		ft := wasmtime.NewFuncType(wtTypes(d.Params), wtTypes(d.Results))
		err := l.FuncNew(d.Module, d.Name, ft, func(c *wasmtime.Caller, args []wasmtime.Val) ([]wasmtime.Val, *wasmtime.Trap) {
			stack := make([]uint64, n)
			for i, a := range args {
				stack[i] = toWord(a)
			}
			if err := d.Fn(caller{c}, stack); err != nil {
				// No trap code: TrapClass reports it as not a trap.
				return nil, wasmtime.NewTrap(err.Error())
			}
			out := make([]wasmtime.Val, len(d.Results))
			for i, t := range d.Results {
				out[i] = fromWord(t, stack[i])
			}
			return out, nil
		})
		if err != nil {
			l.Close()
			return nil, err
		}
	}
	return &hosts{l: l}, nil
}

type module struct {
	r *runtime
	m *wasmtime.Module
}

func (r *runtime) Compile(b []byte) (engine.Module, error) {
	m, err := wasmtime.NewModule(r.eng, b)
	if err != nil {
		return nil, err
	}
	return &module{r: r, m: m}, nil
}

func (m *module) Close() error { m.m.Close(); return nil }

func (m *module) FuncImports() []engine.FuncImport {
	var out []engine.FuncImport
	for _, it := range m.m.Imports() {
		ft := it.Type().FuncType()
		if ft == nil {
			continue
		}
		name := ""
		if it.Name() != nil {
			name = *it.Name()
		}
		out = append(out, engine.FuncImport{Module: it.Module(), Name: name, Params: valTypes(ft.Params()), Results: valTypes(ft.Results())})
	}
	return out
}

type fn struct {
	f      *wasmtime.Func
	params []engine.ValType
}

type instance struct {
	st   *wasmtime.Store
	inst *wasmtime.Instance
	mem  *wasmtime.Memory
	fns  map[string]fn
}

func (m *module) Instantiate(h engine.Hosts, data any) (engine.Instance, error) {
	hs, ok := h.(*hosts)
	if !ok {
		return nil, errors.New("wasmtime: host functions from another backend")
	}
	st := wasmtime.NewStoreWithData(m.r.eng, data)
	inst, err := hs.l.Instantiate(st, m.m)
	if err != nil {
		st.Close()
		return nil, err
	}
	i := &instance{st: st, inst: inst, fns: map[string]fn{}}
	if e := inst.GetExport(st, "memory"); e != nil {
		i.mem = e.Memory()
	}
	return i, nil
}

// ErrNoExport: Call of a name the instance does not export as a function.
var ErrNoExport = errors.New("wasmtime: no such exported function")

func (i *instance) Call(name string, args ...uint64) ([]uint64, error) {
	f, ok := i.fns[name]
	if !ok {
		wf := i.inst.GetFunc(i.st, name)
		if wf == nil {
			return nil, ErrNoExport
		}
		f = fn{f: wf, params: valTypes(wf.Type(i.st).Params())}
		i.fns[name] = f
	}
	if len(args) != len(f.params) {
		return nil, errors.New("wasmtime: wrong number of arguments")
	}
	a := make([]interface{}, len(args))
	for j, x := range args {
		a[j] = fromWord(f.params[j], x)
	}
	r, err := f.f.Call(i.st, a...)
	if err != nil {
		return nil, err
	}
	switch v := r.(type) {
	case nil:
		return nil, nil
	case int32:
		return []uint64{uint64(uint32(v))}, nil
	case int64:
		return []uint64{uint64(v)}, nil
	case float32:
		return []uint64{uint64(math.Float32bits(v))}, nil
	case float64:
		return []uint64{math.Float64bits(v)}, nil
	case []wasmtime.Val:
		out := make([]uint64, len(v))
		for j, x := range v {
			out[j] = toWord(x)
		}
		return out, nil
	}
	return nil, errors.New("wasmtime: a result of an unsupported type")
}

func (i *instance) HasExport(name string) bool { return i.inst.GetFunc(i.st, name) != nil }

func (i *instance) Memory() []byte {
	if i.mem == nil {
		return nil
	}
	return i.mem.UnsafeData(i.st)
}

func (i *instance) global(name string) *wasmtime.Global {
	e := i.inst.GetExport(i.st, name)
	if e == nil {
		return nil
	}
	return e.Global()
}

func (i *instance) GlobalGet(name string) (uint64, bool) {
	g := i.global(name)
	if g == nil {
		return 0, false
	}
	return toWord(g.Get(i.st)), true
}

func (i *instance) GlobalSet(name string, v uint64) bool {
	g := i.global(name)
	if g == nil {
		return false
	}
	return g.Set(i.st, fromWord(valType(g.Type(i.st).Content().Kind()), v)) == nil
}

func (i *instance) Close() error { i.st.Close(); return nil }

func (r *runtime) TrapClass(err error) (int, bool) {
	var t *wasmtime.Trap
	if !errors.As(err, &t) {
		return 0, false
	}
	c := t.Code()
	if c == nil {
		return 0, false // a host function's own unwinding (NewTrap without a code)
	}
	switch *c {
	case wasmtime.UnreachableCodeReached:
		return engine.TrapUnreachable, true
	case wasmtime.MemoryOutOfBounds:
		return engine.TrapMemoryOutOfBounds, true
	case wasmtime.TableOutOfBounds, wasmtime.IndirectCallToNull, wasmtime.BadSignature:
		return engine.TrapTableOrIndirectCall, true
	case wasmtime.IntegerDivisionByZero:
		return engine.TrapDivideByZero, true
	case wasmtime.IntegerOverflow, wasmtime.BadConversionToInteger:
		return engine.TrapIntegerUnrepresentable, true
	case wasmtime.StackOverflow:
		return engine.TrapStackOverflow, true
	}
	return engine.TrapOther, true
}

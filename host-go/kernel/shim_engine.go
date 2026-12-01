package kernel

import (
	"encoding/binary"
	"fmt"
	"math"
	"math/big"

	"github.com/bytecodealliance/wasmtime-go/v51"
)

// skein_engine: the app engine (kernel.js:183-251) — compile the (fuel-instrumented) modules the
// kernel hands over, instantiate them with imports that call back into the kernel
// (skein_host_call), run them, trap → code, their memory and their fuel counter.

type importKind struct {
	result int // 0 none, 1 i32, 2 i64 (the kernel's descriptor)
	first  int // the first function import with the same module and name
}

type appModule struct {
	module  *wasmtime.Module
	kinds   []importKind
	imports []*wasmtime.ImportType // every import, in order
}

type guest struct {
	inst *wasmtime.Instance
	mem  *wasmtime.Memory
	fuel *wasmtime.Global
	oog  *wasmtime.Global
}

func (i *Instance) guest(h int32) (*guest, *thrown) {
	g := i.guests[h]
	if g == nil {
		return nil, hostError("kernel: no instance %d", h)
	}
	return g, nil
}

func (i *Instance) engCompile(c *wasmtime.Caller, a []wasmtime.Val) ([]wasmtime.Val, *wasmtime.Trap) {
	ev := i.ev("skein_engine", "compile", argsOf(a)...)
	defer i.emit(ev)
	b, t := i.bytesAt(c, a[0].I32(), a[1].I32())
	if t != nil {
		return nil, i.throw(t)
	}
	b = clone(b)
	d, t := i.bytesAt(c, a[2].I32(), a[3].I32())
	if t != nil {
		return nil, i.throw(t)
	}
	d = clone(d)
	sum := sum256(b)
	if ev != nil {
		ev.In = cat(sum[:], d)
	}
	r := i.compile(b, sum, d)
	if ev != nil {
		ev.Ret = ret(int64(r))
	}
	return vI32(r), nil
}

// compile: kernel.js `compile(bytes, desc)` — the module's handle, or -1 with the engine error.
func (i *Instance) compile(b []byte, sum [32]byte, desc []byte) int32 {
	m, err := i.e.appModule(b, sum)
	if err != nil {
		i.engineErr = err.Error()
		return -1
	}
	am := &appModule{module: m, imports: m.Imports()}
	for j := 0; j < len(desc); j += 5 {
		k := importKind{result: int(desc[j])}
		if j+5 <= len(desc) {
			k.first = int(binary.LittleEndian.Uint32(desc[j+1:]))
		}
		am.kinds = append(am.kinds, k)
	}
	i.modules = append(i.modules, am)
	return int32(len(i.modules) - 1)
}

func (i *Instance) engInstantiate(c *wasmtime.Caller, a []wasmtime.Val) ([]wasmtime.Val, *wasmtime.Trap) {
	ev := i.ev("skein_engine", "instantiate", argsOf(a)...)
	defer i.emit(ev)
	r, t := i.instantiate(c, a[0].I32())
	if t != nil {
		return nil, i.throw(t)
	}
	if ev != nil {
		ev.Ret = ret(int64(r))
	}
	return vI32(r), nil
}

// instantiate: kernel.js `instantiate(h)` — every function import a trampoline into the kernel
// (aliases by the descriptor's `first`); V8's link texts for what it cannot link.
func (i *Instance) instantiate(s wasmtime.Storelike, h int32) (int32, *thrown) {
	if h < 0 || int(h) >= len(i.modules) {
		return 0, &thrown{kind: jsTypeError, msg: "Cannot read properties of undefined (reading 'names')"}
	}
	m := i.modules[h]
	id := i.next
	i.next++
	ext := make([]wasmtime.AsExtern, len(m.imports))
	fns := map[int]*wasmtime.Func{} // by function-import index
	modules := map[string]bool{}    // the import object's modules: those of the function imports
	for _, imp := range m.imports {
		if imp.Type().FuncType() != nil {
			modules[imp.Module()] = true
		}
	}
	fi := 0
	for k, imp := range m.imports {
		name := ""
		if imp.Name() != nil {
			name = *imp.Name()
		}
		ft := imp.Type().FuncType()
		if ft == nil {
			if !modules[imp.Module()] {
				i.engineErr = fmt.Sprintf("WebAssembly.Instance(): Import #%d %q: module is not an object or function", k, imp.Module())
				return -1, nil
			}
			i.engineErr = fmt.Sprintf("WebAssembly.Instance(): Import #%d %q %q: %s", k, imp.Module(), name, linkText(imp))
			return -1, nil
		}
		kind := importKind{result: 0, first: fi}
		if fi < len(m.kinds) {
			kind = m.kinds[fi]
		}
		if kind.first != fi {
			f := fns[kind.first]
			if f == nil {
				i.engineErr = fmt.Sprintf("WebAssembly.Instance(): Import #%d %q %q: function import requires a callable", k, imp.Module(), name)
				return -1, nil
			}
			ext[k] = f
		} else {
			f := wasmtime.NewFunc(s, ft, i.trampoline(id, int32(fi), kind.result, ft))
			fns[fi] = f
			ext[k] = f
		}
		fi++
	}
	inst, err := wasmtime.NewInstance(s, m.module, ext)
	if err != nil {
		i.engineErr = i.caught(err).msg
		return -1, nil
	}
	g := &guest{inst: inst}
	if e := inst.GetExport(s, "memory"); e != nil {
		g.mem = e.Memory()
	}
	if e := inst.GetExport(s, "__skein_fuel"); e != nil {
		g.fuel = e.Global()
	}
	if e := inst.GetExport(s, "__skein_oog"); e != nil {
		g.oog = e.Global()
	}
	i.guests[id] = g
	return id, nil
}

// linkText: V8's LinkError for an import kernel.js leaves unprovided (it provides functions only).
func linkText(imp *wasmtime.ImportType) string {
	switch {
	case imp.Type().MemoryType() != nil:
		return "memory import must be a WebAssembly.Memory object"
	case imp.Type().TableType() != nil:
		return "table import requires a WebAssembly.Table"
	case imp.Type().GlobalType() != nil:
		return "global import must be a number, valid Wasm reference, or WebAssembly.Global object"
	}
	return "import of an unknown kind"
}

// trampoline: kernel.js's function for an app's import `index` — its arguments into the kernel's
// 16 i64 slots (skein_args), skein_host_call(id, index, n, the app's memory length), 0 → the
// result from slot 0, else the kernel aborted the program.
func (i *Instance) trampoline(id, index int32, result int, ft *wasmtime.FuncType) func(*wasmtime.Caller, []wasmtime.Val) ([]wasmtime.Val, *wasmtime.Trap) {
	results := ft.Results()
	return func(c *wasmtime.Caller, args []wasmtime.Val) ([]wasmtime.Val, *wasmtime.Trap) {
		ap, t := i.xcall(c, "skein_args", i.x.args)
		if t != nil {
			return nil, i.throw(t)
		}
		slots, t := i.bytesAt(c, ap, 16*8)
		if t != nil {
			return nil, i.throw(t)
		}
		n := len(args)
		if n > 16 {
			n = 16
		}
		for j := 0; j < n; j++ {
			v, t := jsBigInt(args[j])
			if t != nil {
				return nil, i.throw(t)
			}
			binary.LittleEndian.PutUint64(slots[j*8:], v)
		}
		var memLen int32
		if g := i.guests[id]; g != nil && g.mem != nil {
			memLen = int32(g.mem.DataSize(c))
		}
		var ev *TraceEvent
		if i.tracing() {
			ev = &TraceEvent{M: i.m, Ns: "export", Fn: "skein_host_call", Args: []int64{int64(id), int64(index), int64(n), int64(memLen)}}
			in, _ := i.bytesAt(c, ap, int32(8*n))
			ev.In = clone(in)
		}
		r, err := call(c, i.x.hostCall, []int32{id, index, int32(n), memLen})
		if err != nil {
			i.emit(ev)
			return nil, i.throw(faultOf(i.caught(err)))
		}
		if ev != nil {
			if r != nil {
				ev.Ret = ret(int64(*r))
				if *r == 0 {
					out, _ := i.bytesAt(c, ap, 8)
					ev.Out = clone(out)
				}
			}
			i.emit(ev)
		}
		if r == nil || *r != 0 {
			return nil, i.throw(abortThrown)
		}
		ap2, t := i.xcall(c, "skein_args", i.x.args)
		if t != nil {
			return nil, i.throw(t)
		}
		slot, t := i.bytesAt(c, ap2, 8)
		if t != nil {
			return nil, i.throw(t)
		}
		v := le64(slot)
		out, t := jsReturn(v, result, results)
		if t != nil {
			return nil, i.throw(t)
		}
		return out, nil
	}
}

var two64 = new(big.Int).Lsh(big.NewInt(1), 64)

// jsBigInt: `typeof x === "bigint" ? x : BigInt(Math.trunc(x))` stored in a BigInt64Array slot.
func jsBigInt(v wasmtime.Val) (uint64, *thrown) {
	switch v.Kind() {
	case wasmtime.KindI32:
		return uint64(int64(v.I32())), nil
	case wasmtime.KindI64:
		return uint64(v.I64()), nil
	case wasmtime.KindF32:
		return floatBigInt(float64(v.F32()))
	case wasmtime.KindF64:
		return floatBigInt(v.F64())
	}
	return floatBigInt(math.NaN()) // a reference: Math.trunc of it is NaN
}

func floatBigInt(f float64) (uint64, *thrown) {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, &thrown{kind: jsRangeError, msg: fmt.Sprintf("The number %s cannot be converted to a BigInt because it is not an integer", jsNumber(f))}
	}
	f = math.Trunc(f)
	if f >= -9.2e18 && f <= 9.2e18 {
		return uint64(int64(f)), nil
	}
	b, _ := new(big.Float).SetFloat64(f).Int(nil)
	b.Mod(b, two64) // BigInt64Array: ToBigInt64, modulo 2^64
	return b.Uint64(), nil
}

// jsReturn: the trampoline's JS value (result 2: a BigInt; 1: a Number, the slot as i32; else
// undefined) converted by V8 to the import's wasm result.
func jsReturn(v int64, result int, results []*wasmtime.ValType) ([]wasmtime.Val, *thrown) {
	if len(results) == 0 {
		return nil, nil
	}
	if len(results) > 1 {
		return nil, &thrown{kind: jsTypeError, msg: "multi-return value must be iterable"}
	}
	n := float64(int32(v))
	switch results[0].Kind() {
	case wasmtime.KindI32:
		switch result {
		case 2:
			return nil, &thrown{kind: jsTypeError, msg: "Cannot convert a BigInt value to a number"}
		case 1:
			return vI32(int32(v)), nil
		}
		return vI32(0), nil
	case wasmtime.KindI64:
		switch result {
		case 2:
			return []wasmtime.Val{wasmtime.ValI64(v)}, nil
		case 1:
			return nil, &thrown{kind: jsTypeError, msg: fmt.Sprintf("Cannot convert %s to a BigInt", jsNumber(n))}
		}
		return nil, &thrown{kind: jsTypeError, msg: "Cannot convert undefined to a BigInt"}
	case wasmtime.KindF32, wasmtime.KindF64:
		f := math.NaN()
		switch result {
		case 2:
			return nil, &thrown{kind: jsTypeError, msg: "Cannot convert a BigInt value to a number"}
		case 1:
			f = n
		}
		if results[0].Kind() == wasmtime.KindF32 {
			return []wasmtime.Val{wasmtime.ValF32(float32(f))}, nil
		}
		return []wasmtime.Val{wasmtime.ValF64(f)}, nil
	}
	return nil, &thrown{kind: jsTypeError, msg: "an import result of a reference type"}
}

func (i *Instance) engRun(c *wasmtime.Caller, a []wasmtime.Val) ([]wasmtime.Val, *wasmtime.Trap) {
	ev := i.ev("skein_engine", "run", argsOf(a)...)
	defer i.emit(ev)
	e, t := i.bytesAt(c, a[2].I32(), a[3].I32())
	if t != nil {
		return nil, i.throw(t)
	}
	if ev != nil {
		ev.In = clone(e)
	}
	r, t := i.run(c, a[0].I32(), a[1].I32() != 0, decodeUTF8(e))
	if t != nil {
		return nil, i.throw(t)
	}
	if ev != nil {
		ev.Ret = ret(int64(r))
	}
	return vI32(r), nil
}

// run: kernel.js `run(id, hasStart, entry)` — 0 returned, 1 aborted, 2 trapped (the engine error
// V8's text), 3 out of fuel (__skein_oog), < 0 another failure. A kernel fault is thrown on.
func (i *Instance) run(s wasmtime.Storelike, id int32, hasStart bool, entry string) (int32, *thrown) {
	g := i.guests[id]
	if g == nil {
		return 0, &thrown{kind: jsTypeError, msg: "Cannot read properties of undefined (reading 'exports')"}
	}
	var e *thrown
	if hasStart {
		if f := g.inst.GetFunc(s, "__skein_start"); f == nil {
			e = &thrown{kind: jsTypeError, msg: "inst.exports.__skein_start is not a function"}
		} else if _, err := f.Call(s); err != nil {
			e = i.caught(err)
		}
	}
	if e == nil {
		f := g.inst.GetFunc(s, entry)
		if f == nil {
			i.engineErr = "no " + entry
			return -2, nil
		}
		if _, err := f.Call(s); err != nil {
			e = i.caught(err)
		} else {
			return 0, nil
		}
	}
	switch {
	case e.kind == jsFault:
		return 0, e
	case e.kind == jsAbort:
		return 1, nil
	case g.oog != nil && g.oog.Get(s).I32() != 0:
		return 3, nil
	case e.kind == jsRuntimeError || e.kind == jsRangeError:
		i.engineErr = e.msg
		return 2, nil
	}
	i.engineErr = e.msg
	return -1, nil
}

func (i *Instance) engRelease(c *wasmtime.Caller, a []wasmtime.Val) ([]wasmtime.Val, *wasmtime.Trap) {
	ev := i.ev("skein_engine", "release", argsOf(a)...)
	defer i.emit(ev)
	delete(i.guests, a[0].I32())
	return nil, nil
}

func (i *Instance) engFuelGet(c *wasmtime.Caller, a []wasmtime.Val) ([]wasmtime.Val, *wasmtime.Trap) {
	ev := i.ev("skein_engine", "fuel_get", argsOf(a)...)
	defer i.emit(ev)
	g, t := i.guest(a[0].I32())
	if t != nil {
		return nil, i.throw(t)
	}
	if g.fuel == nil {
		return nil, i.throw(&thrown{kind: jsTypeError, msg: "Cannot read properties of undefined (reading 'value')"})
	}
	v := g.fuel.Get(c).I64()
	if ev != nil {
		ev.Ret = ret(v)
	}
	return []wasmtime.Val{wasmtime.ValI64(v)}, nil
}

func (i *Instance) engFuelSet(c *wasmtime.Caller, a []wasmtime.Val) ([]wasmtime.Val, *wasmtime.Trap) {
	ev := i.ev("skein_engine", "fuel_set", argsOf(a)...)
	defer i.emit(ev)
	g, t := i.guest(a[0].I32())
	if t != nil {
		return nil, i.throw(t)
	}
	if g.fuel == nil {
		return nil, i.throw(&thrown{kind: jsTypeError, msg: "Cannot set properties of undefined (setting 'value')"})
	}
	if err := g.fuel.Set(c, wasmtime.ValI64(a[1].I64())); err != nil {
		return nil, i.throw(&thrown{kind: jsTypeError, msg: err.Error()})
	}
	return nil, nil
}

// appView: `new Uint8Array(guest.exports.memory.buffer, at >>> 0, len >>> 0)`.
func (i *Instance) appView(s wasmtime.Storelike, g *guest, at, n int32) ([]byte, *thrown) {
	if g.mem == nil {
		return nil, &thrown{kind: jsTypeError, msg: "Cannot read properties of undefined (reading 'buffer')"}
	}
	return typedArrayView(g.mem.UnsafeData(s), uint32(at), uint32(n))
}

func (i *Instance) engMemRead(c *wasmtime.Caller, a []wasmtime.Val) ([]wasmtime.Val, *wasmtime.Trap) {
	ev := i.ev("skein_engine", "mem_read", argsOf(a)...)
	defer i.emit(ev)
	// k.bytesAt(p, len).set(new Uint8Array(guest(inst).exports.memory.buffer, at, len))
	dst, t := i.bytesAt(c, a[3].I32(), a[2].I32())
	if t != nil {
		return nil, i.throw(t)
	}
	g, t := i.guest(a[0].I32())
	if t != nil {
		return nil, i.throw(t)
	}
	src, t := i.appView(c, g, a[1].I32(), a[2].I32())
	if t != nil {
		return nil, i.throw(t)
	}
	copy(dst, src)
	if ev != nil {
		ev.Out = clone(dst)
	}
	return nil, nil
}

func (i *Instance) engMemWrite(c *wasmtime.Caller, a []wasmtime.Val) ([]wasmtime.Val, *wasmtime.Trap) {
	ev := i.ev("skein_engine", "mem_write", argsOf(a)...)
	defer i.emit(ev)
	if ev != nil {
		if in, t := i.bytesAt(c, a[3].I32(), a[2].I32()); t == nil {
			ev.In = clone(in)
		}
	}
	// new Uint8Array(guest(inst).exports.memory.buffer, at, len).set(k.bytesAt(p, len))
	g, t := i.guest(a[0].I32())
	if t != nil {
		return nil, i.throw(t)
	}
	dst, t := i.appView(c, g, a[1].I32(), a[2].I32())
	if t != nil {
		return nil, i.throw(t)
	}
	src, t := i.bytesAt(c, a[3].I32(), a[2].I32())
	if t != nil {
		return nil, i.throw(t)
	}
	copy(dst, src)
	return nil, nil
}

func (i *Instance) engErrorLen(c *wasmtime.Caller, a []wasmtime.Val) ([]wasmtime.Val, *wasmtime.Trap) {
	ev := i.ev("skein_engine", "error_len")
	defer i.emit(ev)
	r := int32(len(i.engineErr))
	if ev != nil {
		ev.Ret = ret(int64(r))
	}
	return vI32(r), nil
}

func (i *Instance) engErrorTake(c *wasmtime.Caller, a []wasmtime.Val) ([]wasmtime.Val, *wasmtime.Trap) {
	ev := i.ev("skein_engine", "error_take", argsOf(a)...)
	defer i.emit(ev)
	dst, t := i.bytesAt(c, a[0].I32(), int32(len(i.engineErr)))
	if t != nil {
		return nil, i.throw(t)
	}
	copy(dst, i.engineErr)
	if ev != nil {
		ev.Out = clone(dst)
	}
	return nil, nil
}

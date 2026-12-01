package kernel

import (
	"github.com/bytecodealliance/wasmtime-go/v51"
)

// The kernel's imports, namespace by namespace, as kernel.js:133-181 answers them. An import that
// fails throws (thrown, then a trap through the kernel's frames) as kernel.js's would.

type importFn func(c *wasmtime.Caller, a []wasmtime.Val) ([]wasmtime.Val, *wasmtime.Trap)

var (
	tI32 = wasmtime.KindI32
	tI64 = wasmtime.KindI64
	tF64 = wasmtime.KindF64
)

func fnType(params []wasmtime.ValKind, results []wasmtime.ValKind) *wasmtime.FuncType {
	p := make([]*wasmtime.ValType, len(params))
	for j, k := range params {
		p[j] = wasmtime.NewValType(k)
	}
	r := make([]*wasmtime.ValType, len(results))
	for j, k := range results {
		r[j] = wasmtime.NewValType(k)
	}
	return wasmtime.NewFuncType(p, r)
}

func i32s(n int) []wasmtime.ValKind {
	out := make([]wasmtime.ValKind, n)
	for j := range out {
		out[j] = tI32
	}
	return out
}

func vI32(v int32) []wasmtime.Val { return []wasmtime.Val{wasmtime.ValI32(v)} }

func argsOf(a []wasmtime.Val) []int64 {
	out := make([]int64, len(a))
	for j, v := range a {
		switch v.Kind() {
		case wasmtime.KindI32:
			out[j] = int64(v.I32())
		case wasmtime.KindI64:
			out[j] = v.I64()
		}
	}
	return out
}

// throw: an import's exception — kept for the frame that catches it, a trap through wasm.
func (i *Instance) throw(t *thrown) *wasmtime.Trap {
	i.thrown = t
	return wasmtime.NewTrap(t.msg)
}

func (i *Instance) define(l *wasmtime.Linker) error {
	defs := []struct {
		ns, name string
		ty       *wasmtime.FuncType
		f        importFn
	}{
		// skein_store
		{"skein_store", "get", fnType(i32s(3), i32s(1)), i.storeGet},
		{"skein_store", "take", fnType(i32s(1), nil), i.take("skein_store")},
		{"skein_store", "has", fnType(i32s(3), i32s(1)), i.storeHas},
		{"skein_store", "put", fnType(i32s(5), i32s(1)), i.storePut},
		{"skein_store", "begin", fnType(i32s(1), nil), i.storeBegin},
		{"skein_store", "commit", fnType(i32s(1), i32s(1)), i.storeCommit},
		{"skein_store", "rollback", fnType(i32s(1), nil), i.storeRollback},
		{"skein_store", "pointer_get", fnType(i32s(3), i32s(1)), i.pointerGet},
		{"skein_store", "pointer_set", fnType(i32s(5), i32s(1)), i.pointerSet},
		// skein_engine
		{"skein_engine", "compile", fnType(i32s(4), i32s(1)), i.engCompile},
		{"skein_engine", "instantiate", fnType(i32s(1), i32s(1)), i.engInstantiate},
		{"skein_engine", "run", fnType(i32s(4), i32s(1)), i.engRun},
		{"skein_engine", "release", fnType(i32s(1), nil), i.engRelease},
		{"skein_engine", "fuel_get", fnType(i32s(1), []wasmtime.ValKind{tI64}), i.engFuelGet},
		{"skein_engine", "fuel_set", fnType([]wasmtime.ValKind{tI32, tI64}, nil), i.engFuelSet},
		{"skein_engine", "mem_read", fnType(i32s(4), nil), i.engMemRead},
		{"skein_engine", "mem_write", fnType(i32s(4), nil), i.engMemWrite},
		{"skein_engine", "error_len", fnType(nil, i32s(1)), i.engErrorLen},
		{"skein_engine", "error_take", fnType(i32s(1), nil), i.engErrorTake},
		// skein_peer
		{"skein_peer", "request", fnType(i32s(4), i32s(1)), i.peerRequest},
		{"skein_peer", "notify", fnType(i32s(4), nil), i.peerNotify},
		{"skein_peer", "take", fnType(i32s(1), nil), i.take("skein_peer")},
		{"skein_peer", "now_ms", fnType(nil, []wasmtime.ValKind{tF64}), i.peerNow},
	}
	for _, d := range defs {
		if err := l.FuncNew(d.ns, d.name, d.ty, d.f); err != nil {
			return err
		}
	}
	return nil
}

// store: kernel.js `store(id)`.
func (i *Instance) store(id int32) (Store, *thrown) {
	s := i.stores[uint32(id)]
	if s == nil {
		return nil, hostError("kernel: no store %d", uint32(id))
	}
	return s, nil
}

// fault: a Store's error — a host failure (I.1), thrown through the kernel.
func storeFault(err error) *thrown { return hostError("%s", err.Error()) }

func (i *Instance) storeGet(c *wasmtime.Caller, a []wasmtime.Val) ([]wasmtime.Val, *wasmtime.Trap) {
	ev := i.ev("skein_store", "get", argsOf(a)...)
	defer i.emit(ev)
	s, t := i.store(a[0].I32())
	if t != nil {
		return nil, i.throw(t)
	}
	cid, t := i.bytesAt(c, a[1].I32(), a[2].I32())
	if t != nil {
		return nil, i.throw(t)
	}
	if ev != nil {
		ev.In = clone(cid)
	}
	b, ok, err := s.Get(clone(cid))
	if err != nil {
		return nil, i.throw(storeFault(err))
	}
	r := int32(-1)
	if ok {
		r = i.hold(b)
	}
	if ev != nil {
		ev.Ret = ret(int64(r))
	}
	return vI32(r), nil
}

// take: `take(p)` (skein_store's and skein_peer's): the held answer written at p.
func (i *Instance) take(ns string) importFn {
	return func(c *wasmtime.Caller, a []wasmtime.Val) ([]wasmtime.Val, *wasmtime.Trap) {
		ev := i.ev(ns, "take", argsOf(a)...)
		defer i.emit(ev)
		dst, t := i.bytesAt(c, a[0].I32(), int32(len(i.held)))
		if t != nil {
			return nil, i.throw(t)
		}
		copy(dst, i.held)
		if ev != nil {
			ev.Out = clone(dst)
		}
		return nil, nil
	}
}

func (i *Instance) storeHas(c *wasmtime.Caller, a []wasmtime.Val) ([]wasmtime.Val, *wasmtime.Trap) {
	ev := i.ev("skein_store", "has", argsOf(a)...)
	defer i.emit(ev)
	s, t := i.store(a[0].I32())
	if t != nil {
		return nil, i.throw(t)
	}
	cid, t := i.bytesAt(c, a[1].I32(), a[2].I32())
	if t != nil {
		return nil, i.throw(t)
	}
	if ev != nil {
		ev.In = clone(cid)
	}
	ok, err := s.Has(clone(cid))
	if err != nil {
		return nil, i.throw(storeFault(err))
	}
	r := int32(0)
	if ok {
		r = 1
	}
	if ev != nil {
		ev.Ret = ret(int64(r))
	}
	return vI32(r), nil
}

func (i *Instance) storePut(c *wasmtime.Caller, a []wasmtime.Val) ([]wasmtime.Val, *wasmtime.Trap) {
	ev := i.ev("skein_store", "put", argsOf(a)...)
	defer i.emit(ev)
	s, t := i.store(a[0].I32())
	if t != nil {
		return nil, i.throw(t)
	}
	cid, t := i.bytesAt(c, a[1].I32(), a[2].I32())
	if t != nil {
		return nil, i.throw(t)
	}
	cid = clone(cid)
	b, t := i.bytesAt(c, a[3].I32(), a[4].I32())
	if t != nil {
		return nil, i.throw(t)
	}
	b = clone(b)
	if ev != nil {
		ev.In = cat(cid, b)
	}
	r := int32(-1)
	if !s.ReadOnly() {
		if err := s.Put(cid, b); err != nil {
			return nil, i.throw(storeFault(err))
		}
		r = 0
	}
	if ev != nil {
		ev.Ret = ret(int64(r))
	}
	return vI32(r), nil
}

func (i *Instance) storeBegin(c *wasmtime.Caller, a []wasmtime.Val) ([]wasmtime.Val, *wasmtime.Trap) {
	ev := i.ev("skein_store", "begin", argsOf(a)...)
	defer i.emit(ev)
	s, t := i.store(a[0].I32())
	if t != nil {
		return nil, i.throw(t)
	}
	if err := s.Begin(); err != nil {
		return nil, i.throw(storeFault(err))
	}
	return nil, nil
}

// storeCommit: kernel.js answers `store.commit() ? 0 : -1`, and both of the Node host's stores
// (MemoryStore, SqliteSetStore) answer true on a read-only store (its batch can hold nothing): 0
// here too, without calling Commit (I.1: never called on a read-only store).
func (i *Instance) storeCommit(c *wasmtime.Caller, a []wasmtime.Val) ([]wasmtime.Val, *wasmtime.Trap) {
	ev := i.ev("skein_store", "commit", argsOf(a)...)
	defer i.emit(ev)
	s, t := i.store(a[0].I32())
	if t != nil {
		return nil, i.throw(t)
	}
	if !s.ReadOnly() {
		if err := s.Commit(); err != nil {
			return nil, i.throw(storeFault(err))
		}
	}
	if ev != nil {
		ev.Ret = ret(0)
	}
	return vI32(0), nil
}

func (i *Instance) storeRollback(c *wasmtime.Caller, a []wasmtime.Val) ([]wasmtime.Val, *wasmtime.Trap) {
	ev := i.ev("skein_store", "rollback", argsOf(a)...)
	defer i.emit(ev)
	s, t := i.store(a[0].I32())
	if t != nil {
		return nil, i.throw(t)
	}
	if err := s.Rollback(); err != nil {
		return nil, i.throw(storeFault(err))
	}
	return nil, nil
}

func (i *Instance) pointerGet(c *wasmtime.Caller, a []wasmtime.Val) ([]wasmtime.Val, *wasmtime.Trap) {
	ev := i.ev("skein_store", "pointer_get", argsOf(a)...)
	defer i.emit(ev)
	s, t := i.store(a[0].I32())
	if t != nil {
		return nil, i.throw(t)
	}
	name, t := i.bytesAt(c, a[1].I32(), a[2].I32())
	if t != nil {
		return nil, i.throw(t)
	}
	if ev != nil {
		ev.In = clone(name)
	}
	cid, ok, err := s.Pointer(decodeUTF8(name))
	if err != nil {
		return nil, i.throw(storeFault(err))
	}
	r := int32(-1)
	if ok {
		r = i.hold(cid)
	}
	if ev != nil {
		ev.Ret = ret(int64(r))
	}
	return vI32(r), nil
}

func (i *Instance) pointerSet(c *wasmtime.Caller, a []wasmtime.Val) ([]wasmtime.Val, *wasmtime.Trap) {
	ev := i.ev("skein_store", "pointer_set", argsOf(a)...)
	defer i.emit(ev)
	s, t := i.store(a[0].I32())
	if t != nil {
		return nil, i.throw(t)
	}
	name, t := i.bytesAt(c, a[1].I32(), a[2].I32())
	if t != nil {
		return nil, i.throw(t)
	}
	n := decodeUTF8(name)
	if ev != nil {
		ev.In = clone(name)
	}
	cid, t := i.bytesAt(c, a[3].I32(), a[4].I32())
	if t != nil {
		return nil, i.throw(t)
	}
	cid = clone(cid)
	if ev != nil {
		ev.In = cat(ev.In, cid)
	}
	r := int32(-1)
	if !s.ReadOnly() {
		if err := s.SetPointer(n, cid); err != nil {
			return nil, i.throw(storeFault(err))
		}
		r = 0
	}
	if ev != nil {
		ev.Ret = ret(int64(r))
	}
	return vI32(r), nil
}

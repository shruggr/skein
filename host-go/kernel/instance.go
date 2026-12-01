package kernel

import (
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/bytecodealliance/wasmtime-go/v51"
)

// Instance is one kernel module instance and its apps in one wasmtime Store (kernel.js's Kernel
// with its stores and its host). One goroutine at a time.
type Instance struct {
	e      *Engine
	m      int
	st     *wasmtime.Store
	inst   *wasmtime.Instance
	mem    *wasmtime.Memory
	x      exports
	stores map[uint32]Store
	h      Hooks
	now    func() float64

	held      []byte // the last answer an import left for its `take`
	engineErr string // the last engine error (error_len / error_take)
	thrown    *thrown

	modules []*appModule
	guests  map[int32]*guest
	next    int32

	dead   bool
	closed bool
}

type exports struct {
	alloc, free, result, args, hostCall *wasmtime.Func
	open, openChain, putBlock, getBlock *wasmtime.Func
	start, drain, call, state, replay   *wasmtime.Func
}

// ErrClosed: the Instance was closed.
var ErrClosed = errors.New("kernel: the instance is closed")

func (e *Engine) newInstance(stores map[uint32]Store, h Hooks) (*Instance, error) {
	i := &Instance{e: e, m: int(e.machines.Add(1)), stores: stores, h: h, guests: map[int32]*guest{}, next: 1}
	i.now = e.nowFor(i.m)
	i.st = wasmtime.NewStore(e.eng)
	l := wasmtime.NewLinker(e.eng)
	if err := i.define(l); err != nil {
		i.st.Close()
		return nil, err
	}
	inst, err := l.Instantiate(i.st, e.kernel)
	if err != nil {
		i.st.Close()
		return nil, fmt.Errorf("kernel: instantiating the kernel: %w", err)
	}
	i.inst = inst
	ex := inst.GetExport(i.st, "memory")
	if ex == nil || ex.Memory() == nil {
		i.st.Close()
		return nil, errors.New("kernel: the kernel exports no memory")
	}
	i.mem = ex.Memory()
	for _, f := range []struct {
		name string
		to   **wasmtime.Func
	}{
		{"skein_alloc", &i.x.alloc}, {"skein_free", &i.x.free}, {"skein_result", &i.x.result}, {"skein_args", &i.x.args},
		{"skein_host_call", &i.x.hostCall}, {"skein_open", &i.x.open}, {"skein_open_chain", &i.x.openChain},
		{"skein_put_block", &i.x.putBlock}, {"skein_get_block", &i.x.getBlock}, {"skein_start", &i.x.start},
		{"skein_drain", &i.x.drain}, {"skein_call", &i.x.call}, {"skein_state", &i.x.state}, {"skein_replay", &i.x.replay},
	} {
		if *f.to = inst.GetFunc(i.st, f.name); *f.to == nil {
			i.st.Close()
			return nil, fmt.Errorf("kernel: the kernel exports no %s", f.name)
		}
	}
	return i, nil
}

// ------------------------------------------------------------ kernel memory

// kmem is the kernel's memory as it is now (a grow moves it: read it again after any call into wasm).
func (i *Instance) kmem(s wasmtime.Storelike) []byte { return i.mem.UnsafeData(s) }

// bytesAt: kernel.js `bytesAt(ptr, len)` (addresses read unsigned).
func (i *Instance) bytesAt(s wasmtime.Storelike, p, n int32) ([]byte, *thrown) {
	return typedArrayView(i.kmem(s), uint32(p), uint32(n))
}

func (i *Instance) hold(b []byte) int32 { i.held = b; return int32(len(b)) }

// ------------------------------------------------------------ the exports, called as kernel.js calls them

// xcall calls an export (traced as ns "export"); a failure comes back as what kernel.js would
// have caught: the exception a host import threw on the way, or V8's for the trap.
func (i *Instance) xcall(s wasmtime.Storelike, name string, f *wasmtime.Func, args ...int32) (int32, *thrown) {
	ev := i.ev("export", name, i64s(args)...)
	r, err := call(s, f, args)
	if err != nil {
		i.emit(ev)
		return 0, i.caught(err)
	}
	if ev != nil && r != nil {
		ev.Ret = ret(int64(*r))
	}
	i.emit(ev)
	if r == nil {
		return 0, nil
	}
	return *r, nil
}

func call(s wasmtime.Storelike, f *wasmtime.Func, args []int32) (*int32, error) {
	a := make([]interface{}, len(args))
	for j, v := range args {
		a[j] = v
	}
	r, err := f.Call(s, a...)
	if err != nil {
		return nil, err
	}
	if v, ok := r.(int32); ok {
		return &v, nil
	}
	return nil, nil
}

func i64s(a []int32) []int64 {
	out := make([]int64, len(a))
	for j, v := range a {
		out[j] = int64(v)
	}
	return out
}

// caught: the exception kernel.js would catch for a failed call into wasm — the one a host import
// threw (taken), else V8's for the trap.
func (i *Instance) caught(err error) *thrown {
	if t := i.thrown; t != nil {
		i.thrown = nil
		return t
	}
	return trapThrown(err)
}

// push: kernel.js `push(bytes)` — a fresh kernel buffer holding b ([0, 0] for none).
func (i *Instance) push(s wasmtime.Storelike, b []byte) (int32, int32, *thrown) {
	if len(b) == 0 {
		return 0, 0, nil
	}
	p, t := i.xcall(s, "skein_alloc", i.x.alloc, int32(len(b)))
	if t != nil {
		return 0, 0, t
	}
	if p == 0 {
		return 0, 0, hostError("kernel: out of memory")
	}
	dst, t := i.bytesAt(s, p, int32(len(b)))
	if t != nil {
		return 0, 0, t
	}
	copy(dst, b)
	return p, int32(len(b)), nil
}

// release: kernel.js `release([p, n])`.
func (i *Instance) release(s wasmtime.Storelike, p, n int32) *thrown {
	if n == 0 {
		return nil
	}
	_, t := i.xcall(s, "skein_free", i.x.free, p, n)
	return t
}

// result: kernel.js `result(n)` — the kernel's result buffer copied out (empty for n < 0).
func (i *Instance) result(s wasmtime.Storelike, n int32) ([]byte, *thrown) {
	if n < 0 {
		return []byte{}, nil
	}
	p, t := i.xcall(s, "skein_result", i.x.result)
	if t != nil {
		return nil, t
	}
	b, t := i.bytesAt(s, p, n)
	if t != nil {
		return nil, t
	}
	return clone(b), nil
}

// check: kernel.js `check(r)` — a failure (< 0) is an Error "kernel: <the kernel's message>".
func (i *Instance) check(s wasmtime.Storelike, r int32) (int32, *thrown) {
	if r >= 0 {
		return r, nil
	}
	b, t := i.result(s, -r-1)
	if t != nil {
		return 0, t
	}
	return 0, hostError("kernel: %s", decodeUTF8(b))
}

// enter guards a call from the host: closed, dead.
func (i *Instance) enter() error {
	if i.closed {
		return ErrClosed
	}
	if i.dead {
		return ErrDead
	}
	return nil
}

// leave: a panic notice during the call kills the instance (the worker ends: wasm-worker.ts fatal).
func (i *Instance) leave(t *thrown) error {
	if t == nil {
		return nil
	}
	return t
}

func (i *Instance) open(id int32) error {
	if err := i.enter(); err != nil {
		return err
	}
	r, t := i.xcall(i.st, "skein_open", i.x.open, id)
	if t == nil {
		_, t = i.check(i.st, r)
	}
	return i.leave(t)
}

func (i *Instance) openChain(id int32, network string) error {
	if err := i.enter(); err != nil {
		return err
	}
	p, n, t := i.push(i.st, []byte(network))
	if t != nil {
		return i.leave(t)
	}
	r, t := i.xcall(i.st, "skein_open_chain", i.x.openChain, id, p, n)
	if t == nil {
		_, t = i.check(i.st, r)
	}
	if t2 := i.release(i.st, p, n); t2 != nil {
		t = t2
	}
	return i.leave(t)
}

// Call: skein_call — a dag-cbor frame {op, v} → the reply {ok} | {error, rejected?} (kernel.js
// `call(frame)`). An error is what kernel.js would have thrown (the host replies {error} with it).
func (i *Instance) Call(frame []byte) ([]byte, error) {
	if err := i.enter(); err != nil {
		return nil, err
	}
	p, n, t := i.push(i.st, frame)
	if t != nil {
		return nil, i.leave(t)
	}
	var out []byte
	r, t := i.xcall(i.st, "skein_call", i.x.call, p, n)
	if t == nil {
		out, t = i.result(i.st, r)
	}
	if t2 := i.release(i.st, p, n); t2 != nil {
		t = t2
	}
	if t != nil {
		return nil, i.leave(t)
	}
	return out, nil
}

// op0: an export with no arguments whose return is the result's length (start, drain, state).
func (i *Instance) op0(name string, f *wasmtime.Func) ([]byte, error) {
	if err := i.enter(); err != nil {
		return nil, err
	}
	r, t := i.xcall(i.st, name, f)
	if t != nil {
		return nil, i.leave(t)
	}
	out, t := i.result(i.st, r)
	if t != nil {
		return nil, i.leave(t)
	}
	return out, nil
}

// Start: skein_start — resume what the last run left, then the step loop.
func (i *Instance) Start() ([]byte, error) { return i.op0("skein_start", i.x.start) }

// Drain: skein_drain — process everything appended.
func (i *Instance) Drain() ([]byte, error) { return i.op0("skein_drain", i.x.drain) }

// State: skein_state — dag-cbor {state, log, cursor}.
func (i *Instance) State() ([]byte, error) { return i.op0("skein_state", i.x.state) }

// PutBlock: skein_put_block — a block checked against its CID.
func (i *Instance) PutBlock(cid, data []byte) error {
	if err := i.enter(); err != nil {
		return err
	}
	cp, cn, t := i.push(i.st, cid)
	if t != nil {
		return i.leave(t)
	}
	bp, bn, t := i.push(i.st, data)
	if t != nil {
		return i.leave(t)
	}
	r, t := i.xcall(i.st, "skein_put_block", i.x.putBlock, cp, cn, bp, bn)
	if t == nil {
		_, t = i.check(i.st, r)
	}
	if t2 := i.release(i.st, cp, cn); t2 != nil {
		t = t2
	}
	if t2 := i.release(i.st, bp, bn); t2 != nil {
		t = t2
	}
	return i.leave(t)
}

// GetBlock: skein_get_block — a block's bytes, or not held.
func (i *Instance) GetBlock(cid []byte) ([]byte, bool, error) {
	if err := i.enter(); err != nil {
		return nil, false, err
	}
	cp, cn, t := i.push(i.st, cid)
	if t != nil {
		return nil, false, i.leave(t)
	}
	var out []byte
	found := false
	r, t := i.xcall(i.st, "skein_get_block", i.x.getBlock, cp, cn)
	if t == nil && r != -1 {
		var n int32
		if n, t = i.check(i.st, r); t == nil {
			out, t = i.result(i.st, n)
			found = t == nil
		}
	}
	if t2 := i.release(i.st, cp, cn); t2 != nil {
		t = t2
	}
	if t != nil {
		return nil, false, i.leave(t)
	}
	return out, found, nil
}

// Close releases the instance's Store (its kernel and its apps).
func (i *Instance) Close() error {
	if i.closed {
		return nil
	}
	i.closed = true
	i.modules, i.guests = nil, nil
	i.st.Close()
	return nil
}

// ------------------------------------------------------------ helpers

func le64(b []byte) int64 { return int64(binary.LittleEndian.Uint64(b)) }

// decodeUTF8: TextDecoder's decode (invalid sequences become U+FFFD) as bytes.
func decodeUTF8(b []byte) string { return string([]rune(string(b))) }

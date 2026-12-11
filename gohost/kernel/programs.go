package kernel

import (
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/ipfs/go-cid"
	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/engine"
)

// The kernel's programs (skein_engine, engine_host.zig): `compile` hands over a program's code and the
// fuel compiler the instance declares; this host counts the code with that compiler and compiles the
// counted code (once per {content, compiler} per Engine); `imports` lists the counted code's function
// imports for the kernel; `instantiate` makes an instance; `run` runs its start function and entry;
// `release` closes it — after every run, so no program instance outlives its run. A program's every
// function import is a trampoline into the kernel's skein_host_call.

// guestRef: what a program instance's imports find with Caller.Data.
type guestRef struct {
	k  *Kernel
	id int32
}

// compile(code, n, compiler, cn) → module handle | -1 (error_take: the compiler's refusal, or the
// engine's compile error). A compiler this host does not have fails the kernel's call (a host fault:
// the instance runs where its compiler is; nothing of the call is written).
func engCompile(k *Kernel, s []uint64) error {
	b, err := k.memCopy(arg(s, 0), arg(s, 1))
	if err != nil {
		return err
	}
	name, err := k.memCopy(arg(s, 2), arg(s, 3))
	if err != nil {
		return err
	}
	c := k.e.compilers[string(name)]
	if c == nil {
		return fmt.Errorf("this host does not have the declared fuel compiler %s", compilerName(name))
	}
	p := k.e.program(b, c)
	if p.fault != nil {
		return p.fault
	}
	if p.err != "" {
		k.engineErr = p.err
		set(s, -1)
		return nil
	}
	k.progs = append(k.progs, p)
	set(s, int32(len(k.progs)-1))
	return nil
}

// compilerName: a compiler's raw CID as text (its bytes in hex when they are no CID).
func compilerName(b []byte) string {
	if c, err := cid.Cast(b); err == nil {
		return c.String()
	}
	return fmt.Sprintf("%x", b)
}

// imports(module) → n: the counted code's function imports, in order, dag-cbor [[module, name], …]
// (taken with skein_engine.take): the kernel binds them by index.
func engImports(k *Kernel, s []uint64) error {
	h := int32(arg(s, 0))
	if h < 0 || int(h) >= len(k.progs) {
		return fmt.Errorf("no module %d", h)
	}
	fis := k.progs[h].mod.FuncImports()
	list := make([]any, len(fis))
	for i, f := range fis {
		list[i] = []any{f.Module, f.Name}
	}
	b, err := dagcbor.Encode(list)
	if err != nil {
		return err
	}
	set(s, k.hold(b))
	return nil
}

// instantiate(module) → instance id | -1 (error_take): no code runs.
func engInstantiate(k *Kernel, s []uint64) error {
	h := int32(arg(s, 0))
	if h < 0 || int(h) >= len(k.progs) {
		return fmt.Errorf("no module %d", h)
	}
	id := k.next
	k.next++
	p := k.progs[h]
	inst, err := p.mod.Instantiate(p.hosts, &guestRef{k: k, id: id})
	if err != nil {
		k.engineErr = err.Error()
		set(s, -1)
		return nil
	}
	k.e.live.Add(1)
	k.guests[id] = inst
	set(s, id)
	return nil
}

// release(instance): the run is over; the instance and its memory go.
func engRelease(k *Kernel, s []uint64) error {
	id := int32(arg(s, 0))
	if g := k.guests[id]; g != nil {
		delete(k.guests, id)
		k.e.live.Add(-1)
		return g.Close()
	}
	return nil
}

func (k *Kernel) guest(s []uint64) (engine.Instance, error) {
	g := k.guests[int32(arg(s, 0))]
	if g == nil {
		return nil, fmt.Errorf("no program instance %d", int32(arg(s, 0)))
	}
	return g, nil
}

// fuel_left(instance) → what its run has left: minus its counter (`__skein_fuel`), 0 once out of
// fuel.
func fuelLeft(k *Kernel, s []uint64) error {
	g, err := k.guest(s)
	if err != nil {
		return err
	}
	left, err := leftOf(g)
	if err != nil {
		return err
	}
	s[0] = uint64(left)
	return nil
}

func leftOf(g engine.Instance) (int64, error) {
	v, ok := g.GlobalGet("__skein_fuel")
	if !ok {
		return 0, errors.New("the program exports no __skein_fuel")
	}
	return max(-int64(v), 0), nil
}

// setLeft: the run of g has `left` fuel (its counter: minus it).
func setLeft(g engine.Instance, left int64) error {
	if !g.GlobalSet("__skein_fuel", uint64(-left)) {
		return errors.New("the program exports no mutable __skein_fuel")
	}
	return nil
}

// progMem: the program's memory [at, at+n), checked.
func progMem(g engine.Instance, at, n uint32) ([]byte, error) {
	m := g.Memory()
	if uint64(at)+uint64(n) > uint64(len(m)) {
		return nil, fmt.Errorf("program memory [%d, %d) is outside its %d bytes", at, uint64(at)+uint64(n), len(m))
	}
	return m[at : at+n], nil
}

// mem_read(instance, at, n, p): program [at, at+n) → kernel [p, p+n).
func memRead(k *Kernel, s []uint64) error {
	g, err := k.guest(s)
	if err != nil {
		return err
	}
	src, err := progMem(g, arg(s, 1), arg(s, 2))
	if err != nil {
		return err
	}
	dst, err := k.mem(arg(s, 3), arg(s, 2))
	if err != nil {
		return err
	}
	copy(dst, src)
	return nil
}

// mem_write(instance, at, n, p): kernel [p, p+n) → program [at, at+n).
func memWrite(k *Kernel, s []uint64) error {
	g, err := k.guest(s)
	if err != nil {
		return err
	}
	dst, err := progMem(g, arg(s, 1), arg(s, 2))
	if err != nil {
		return err
	}
	src, err := k.mem(arg(s, 3), arg(s, 2))
	if err != nil {
		return err
	}
	copy(dst, src)
	return nil
}

// run(instance, entry, n, limit): the run is given `limit` fuel; a run started inside another's host
// call (a program calling another in-VM) leaves the enclosing run with what it left (the fuel stage's
// host rule A1: one budget for the step). The answer, in WP-K3's order: 1 the kernel aborted the
// program; a failure of the kernel itself inside the run fails the kernel's call; -2 no such entry
// ("no <entry>"); 3 out of fuel (`__skein_oog`); 16 + t a trap of class t; -1 anything else (its
// text); 0 returned.
func engRun(k *Kernel, s []uint64) error {
	e, err := k.memCopy(arg(s, 1), arg(s, 2))
	if err != nil {
		return err
	}
	g, err := k.guest(s)
	if err != nil {
		return err
	}
	if err := setLeft(g, int64(s[3])); err != nil {
		return err
	}
	k.runs = append(k.runs, g)
	r, err := k.run(g, string(e))
	k.runs = k.runs[:len(k.runs)-1]
	if n := len(k.runs); n > 0 {
		left, lerr := leftOf(g)
		if lerr == nil {
			lerr = setLeft(k.runs[n-1], left)
		}
		if err == nil {
			err = lerr
		}
	}
	if err != nil {
		return err
	}
	set(s, r)
	return nil
}

var errAbort = errors.New("the kernel aborted the program")

func (k *Kernel) run(g engine.Instance, entry string) (int32, error) {
	outer := k.aborted
	k.aborted = false
	defer func() { k.aborted = outer }()
	var err error
	// The counted code's start function first, when it exports one (the compiler's __skein_start).
	if g.HasExport("__skein_start") {
		_, err = g.Call("__skein_start")
	}
	if err == nil {
		if !g.HasExport(entry) {
			k.engineErr = "no " + entry
			return -2, nil
		}
		if _, err = g.Call(entry); err == nil {
			return 0, nil
		}
	}
	if k.aborted {
		return 1, nil
	}
	if k.fault != nil {
		return 0, k.fault
	}
	if k.dead != nil {
		return 0, k.dead
	}
	if v, ok := g.GlobalGet("__skein_oog"); ok && uint32(v) != 0 {
		return 3, nil
	}
	if c, ok := k.e.rt.TrapClass(err); ok {
		return 16 + int32(c), nil
	}
	k.engineErr = err.Error()
	return -1, nil
}

// trampoline: a program's function import `index` → skein_host_call(instance, index, nargs, memlen):
// up to 16 arguments through skein_args (an i32 sign-extended to its i64 slot, an i64 as is, a float
// as its bits); the result from slot 0 (an i32 its low 32 bits). The kernel answering 1 aborts the
// program.
func trampoline(fi engine.FuncImport, index int32) engine.HostDef {
	params, results := fi.Params, fi.Results
	return engine.HostDef{Module: fi.Module, Name: fi.Name, Params: params, Results: results, Fn: func(c engine.Caller, s []uint64) error {
		gr := c.Data().(*guestRef)
		k := gr.k
		ap, err := k.x("skein_args")
		if err != nil {
			return err
		}
		n := min(len(params), 16)
		slots, err := k.mem(uint32(ap), 16*8)
		if err != nil {
			return k.failHost(fmt.Errorf("skein_args: %w", err))
		}
		for j := 0; j < n; j++ {
			v := s[j]
			if params[j] == engine.I32 {
				v = uint64(int64(int32(uint32(v))))
			}
			binary.LittleEndian.PutUint64(slots[8*j:], v)
		}
		var memLen uint32
		if g := k.guests[gr.id]; g != nil {
			memLen = uint32(len(g.Memory()))
		}
		r, err := k.x("skein_host_call", gr.id, index, int32(n), int32(memLen))
		if err != nil {
			return err
		}
		if r != 0 {
			k.aborted = true
			return errAbort
		}
		slots, err = k.mem(uint32(ap), 8)
		if err != nil {
			return k.failHost(fmt.Errorf("skein_args: %w", err))
		}
		v := binary.LittleEndian.Uint64(slots)
		if len(results) > 0 {
			if results[0] == engine.I32 {
				v = uint64(uint32(v))
			}
			s[0] = v
		}
		return nil
	}}
}

package chain

import (
	"errors"
	"fmt"

	"github.com/shruggr/skein/gohost/engine"
)

// THE CHAIN MODULE (kernel-app section 6): the chain is part of the host interface. Its checking and
// stating are the SDK's chain module, built to its own wasm (kernel-zig/src/chain_module.zig over
// chain_methods.zig; gohost/chainwasm the committed copy) and run here, by the host, as gohost/auth
// runs the auth module — never inside the kernel. Its public methods take a frame {op, v} (headers,
// network, beef, proof, header, bump, spendBeef) and answer {ok} | {refused}; its reads come back over
// skein_peer.request("chain"), answered by Service.Read over one chain view per call.
//
// The module keeps nothing between calls. A module is safe for concurrent use: each call borrows an
// idle instance (or makes one) and gives it back.

// MaxMemory: a module instance whose linear memory grew past this is discarded, not kept idle (as
// gohost/auth keeps its module's).
const MaxMemory = 16 << 20

// ErrClosed: a call after Close.
var ErrClosed = errors.New("chain: the module is closed")

// module: the chain module compiled once, its imports defined once.
type module struct {
	mod   engine.Module
	hosts engine.Hosts
	idle  *engine.Idle[*minst]
}

// minst: one module instance; one call at a time.
type minst struct {
	engine.PeerState
	read func(v []byte) ([]byte, error)
}

// moduleImports: the module's three imports (kernel-zig/src/chain_module.zig `peer`), defined here only.
func moduleImports() []engine.HostDef {
	i32 := engine.I32
	return []engine.HostDef{
		{Module: "skein_peer", Name: "request", Params: []engine.ValType{i32, i32, i32, i32}, Results: []engine.ValType{i32}, Fn: modRequest},
		{Module: "skein_peer", Name: "take", Params: []engine.ValType{i32}, Fn: engine.PeerTake("")},
		{Module: "skein_peer", Name: "notify", Params: []engine.ValType{i32, i32, i32, i32}, Fn: engine.PeerNotify("")},
	}
}

// newModule compiles the module on rt and defines its imports. The module's imports must be exactly
// these three.
func newModule(rt engine.Runtime, wasm []byte) (*module, error) {
	m, err := rt.Compile(wasm)
	if err != nil {
		return nil, fmt.Errorf("chain: compiling the module: %w", err)
	}
	defs := moduleImports()
	if err := engine.CheckImports("chain", m.FuncImports(), defs); err != nil {
		m.Close()
		return nil, err
	}
	h, err := rt.Hosts(defs)
	if err != nil {
		m.Close()
		return nil, fmt.Errorf("chain: defining the module's imports: %w", err)
	}
	return &module{mod: m, hosts: h, idle: engine.NewIdle[*minst](MaxMemory, ErrClosed)}, nil
}

// close frees every idle instance and the compiled module. Calls running finish; later calls fail.
func (m *module) close() error {
	m.idle.Close()
	m.hosts.Close()
	return m.mod.Close()
}

func (m *module) borrow() (*minst, error) {
	return m.idle.Borrow(func() (*minst, error) {
		in := &minst{}
		inst, err := m.mod.Instantiate(m.hosts, in)
		if err != nil {
			return nil, fmt.Errorf("chain: instantiating the module: %w", err)
		}
		in.Inst = inst
		return in, nil
	})
}

func (m *module) giveBack(in *minst, ok bool) {
	in.read, in.Held = nil, nil
	m.idle.GiveBack(in, ok)
}

// call: one skein_call frame → the answer (dag-cbor {ok} | {refused}), its reads answered by read;
// the module's failure (a frame that is not one, a method that failed, a read's failure text) is an
// error naming it. A trap or a failed import discards the instance.
func (m *module) call(frame []byte, read func(v []byte) ([]byte, error)) ([]byte, error) {
	in, err := m.borrow()
	if err != nil {
		return nil, err
	}
	in.read, in.Fault = read, nil
	b, failed, err := in.run(frame)
	m.giveBack(in, err == nil)
	if err != nil {
		return nil, fmt.Errorf("chain: the module: %w", err)
	}
	if failed {
		return nil, errors.New(string(b))
	}
	return b, nil
}

// run: push the frame, skein_call, read the result (the answer, or the failure's text: failed), free
// the frame. Any error: the instance must be discarded (the caller does).
func (in *minst) run(frame []byte) (out []byte, failed bool, err error) {
	x := func(name string, args ...uint64) (int32, error) {
		r, err := in.Inst.Call(name, args...)
		if in.Fault != nil {
			return 0, in.Fault
		}
		if err != nil {
			return 0, fmt.Errorf("%s: %w", name, err)
		}
		if len(r) == 0 {
			return 0, nil
		}
		return int32(uint32(r[0])), nil
	}
	p, err := x("skein_alloc", uint64(len(frame)))
	if err != nil {
		return nil, false, err
	}
	mem := in.Inst.Memory()
	if p == 0 || uint64(uint32(p))+uint64(len(frame)) > uint64(len(mem)) {
		return nil, false, errors.New("skein_alloc: no room for the frame")
	}
	copy(mem[uint32(p):], frame)
	n, err := x("skein_call", uint64(uint32(p)), uint64(len(frame)))
	if err != nil {
		return nil, false, err
	}
	if n == -1 {
		return nil, false, errors.New("skein_call answered -1: no answer could be made")
	}
	l := n
	if n < 0 {
		l, failed = -n-1, true
	}
	rp, err := x("skein_result")
	if err != nil {
		return nil, false, err
	}
	mem = in.Inst.Memory()
	if uint64(uint32(rp))+uint64(uint32(l)) > uint64(len(mem)) {
		return nil, false, errors.New("skein_result: an address outside the module's memory")
	}
	out = append([]byte(nil), mem[uint32(rp):uint32(rp)+uint32(l)]...)
	if _, err := x("skein_free", uint64(uint32(p)), uint64(len(frame))); err != nil {
		return nil, false, err
	}
	return out, failed, nil
}

// ---------------------------------------------------------------- the imports

func modOf(c engine.Caller) (*minst, []byte) {
	in := c.Data().(*minst)
	return in, in.Inst.Memory()
}

// skein_peer.request(op, n, v, vn) → the answer's length (its bytes via take) | -(len+1) with the
// error text. Only `chain`: one of the module's reads (Service.Read).
func modRequest(c engine.Caller, s []uint64) error {
	in, mem := modOf(c)
	op, err := engine.Span(mem, uint32(s[0]), uint32(s[1]))
	if err != nil {
		in.Fault = fmt.Errorf("skein_peer.request: %w", err)
		return in.Fault
	}
	v, err := engine.Span(mem, uint32(s[2]), uint32(s[3]))
	if err != nil {
		in.Fault = fmt.Errorf("skein_peer.request: %w", err)
		return in.Fault
	}
	refuse := func(t string) { in.Held = []byte(t); s[0] = uint64(uint32(int32(-len(t) - 1))) }
	if string(op) != "chain" || in.read == nil {
		refuse("this host answers no " + string(op))
		return nil
	}
	b, err := in.read(append([]byte(nil), v...))
	if err != nil {
		refuse(err.Error())
		return nil
	}
	in.Held = b
	s[0] = uint64(uint32(int32(len(b))))
	return nil
}

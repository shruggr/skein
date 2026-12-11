package chain

import (
	"errors"
	"fmt"
	"runtime"
	"sort"
	"strings"
	"sync"

	"github.com/shruggr/skein/gohost/engine"
)

// THE CHAIN MODULE (kernel-app section 6): the chain is part of the host interface. Its checking and
// stating are the SDK's chain module, built to its own wasm (kernel-zig/src/chain_module.zig over
// chain_methods.zig; gohost/chainwasm the committed copy) and run here, by the host, as gohost/auth
// runs the auth module — never inside the kernel. Its public methods take a frame {op, v} (headers,
// follow, proof, network, beef, reject) and answer {ok} | {refused}; its reads come back over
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

	mu     sync.Mutex
	idle   []*minst
	max    int
	closed bool
}

// minst: one module instance; one call at a time.
type minst struct {
	inst  engine.Instance
	held  []byte
	read  func(v []byte) ([]byte, error)
	fault error
}

// moduleImports: the module's three imports (kernel-zig/src/chain_module.zig `peer`), defined here only.
func moduleImports() []engine.HostDef {
	i32 := engine.I32
	return []engine.HostDef{
		{Module: "skein_peer", Name: "request", Params: []engine.ValType{i32, i32, i32, i32}, Results: []engine.ValType{i32}, Fn: modRequest},
		{Module: "skein_peer", Name: "take", Params: []engine.ValType{i32}, Fn: modTake},
		{Module: "skein_peer", Name: "notify", Params: []engine.ValType{i32, i32, i32, i32}, Fn: modNotify},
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
	if err := sameImports(m.FuncImports(), defs); err != nil {
		m.Close()
		return nil, err
	}
	h, err := rt.Hosts(defs)
	if err != nil {
		m.Close()
		return nil, fmt.Errorf("chain: defining the module's imports: %w", err)
	}
	return &module{mod: m, hosts: h, max: runtime.GOMAXPROCS(0)}, nil
}

func sameImports(got []engine.FuncImport, defs []engine.HostDef) error {
	sig := func(mod, name string, ps, rs []engine.ValType) string {
		return fmt.Sprintf("%s.%s%v%v", mod, name, ps, rs)
	}
	want := map[string]string{}
	for _, d := range defs {
		want[d.Module+"."+d.Name] = sig(d.Module, d.Name, d.Params, d.Results)
	}
	var diff []string
	for _, f := range got {
		s := sig(f.Module, f.Name, f.Params, f.Results)
		if w, ok := want[f.Module+"."+f.Name]; !ok || w != s {
			diff = append(diff, "the module imports "+s)
		}
	}
	if len(diff) > 0 {
		sort.Strings(diff)
		return fmt.Errorf("chain: the module's imports are not this host's: %s", strings.Join(diff, "; "))
	}
	return nil
}

// close frees every idle instance and the compiled module. Calls running finish; later calls fail.
func (m *module) close() error {
	m.mu.Lock()
	idle := m.idle
	m.idle, m.closed = nil, true
	m.mu.Unlock()
	for _, in := range idle {
		in.inst.Close()
	}
	m.hosts.Close()
	return m.mod.Close()
}

func (m *module) borrow() (*minst, error) {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil, ErrClosed
	}
	if n := len(m.idle); n > 0 {
		in := m.idle[n-1]
		m.idle = m.idle[:n-1]
		m.mu.Unlock()
		return in, nil
	}
	m.mu.Unlock()
	in := &minst{}
	inst, err := m.mod.Instantiate(m.hosts, in)
	if err != nil {
		return nil, fmt.Errorf("chain: instantiating the module: %w", err)
	}
	in.inst = inst
	return in, nil
}

func (m *module) giveBack(in *minst, ok bool) {
	in.read, in.held = nil, nil
	m.mu.Lock()
	keep := ok && !m.closed && len(m.idle) < m.max && len(in.inst.Memory()) <= MaxMemory
	if keep {
		m.idle = append(m.idle, in)
	}
	m.mu.Unlock()
	if !keep {
		in.inst.Close()
	}
}

// call: one skein_call frame → the answer (dag-cbor {ok} | {refused}), its reads answered by read;
// the module's failure (a frame that is not one, a method that failed, a read's failure text) is an
// error naming it. A trap or a failed import discards the instance.
func (m *module) call(frame []byte, read func(v []byte) ([]byte, error)) ([]byte, error) {
	in, err := m.borrow()
	if err != nil {
		return nil, err
	}
	in.read, in.fault = read, nil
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
		r, err := in.inst.Call(name, args...)
		if in.fault != nil {
			return 0, in.fault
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
	mem := in.inst.Memory()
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
	mem = in.inst.Memory()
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
	return in, in.inst.Memory()
}

func span(mem []byte, p, n uint32) ([]byte, error) {
	if uint64(p)+uint64(n) > uint64(len(mem)) {
		return nil, fmt.Errorf("[%d, %d) is outside the module's %d bytes", p, uint64(p)+uint64(n), len(mem))
	}
	return mem[p : p+n], nil
}

// skein_peer.request(op, n, v, vn) → the answer's length (its bytes via take) | -(len+1) with the
// error text. Only `chain`: one of the module's reads (Service.Read).
func modRequest(c engine.Caller, s []uint64) error {
	in, mem := modOf(c)
	op, err := span(mem, uint32(s[0]), uint32(s[1]))
	if err != nil {
		in.fault = fmt.Errorf("skein_peer.request: %w", err)
		return in.fault
	}
	v, err := span(mem, uint32(s[2]), uint32(s[3]))
	if err != nil {
		in.fault = fmt.Errorf("skein_peer.request: %w", err)
		return in.fault
	}
	refuse := func(t string) { in.held = []byte(t); s[0] = uint64(uint32(int32(-len(t) - 1))) }
	if string(op) != "chain" || in.read == nil {
		refuse("this host answers no " + string(op))
		return nil
	}
	b, err := in.read(append([]byte(nil), v...))
	if err != nil {
		refuse(err.Error())
		return nil
	}
	in.held = b
	s[0] = uint64(uint32(int32(len(b))))
	return nil
}

// skein_peer.take(ptr): the held answer into the module's memory.
func modTake(c engine.Caller, s []uint64) error {
	in, mem := modOf(c)
	d, err := span(mem, uint32(s[0]), uint32(len(in.held)))
	if err != nil {
		in.fault = fmt.Errorf("skein_peer.take: %w", err)
		return in.fault
	}
	copy(d, in.held)
	return nil
}

// skein_peer.notify(op, n, v, vn): `panic` (the module traps next); anything else is ignored.
func modNotify(c engine.Caller, s []uint64) error {
	in, mem := modOf(c)
	op, err := span(mem, uint32(s[0]), uint32(s[1]))
	if err != nil {
		return nil
	}
	if string(op) == "panic" {
		v, _ := span(mem, uint32(s[2]), uint32(s[3]))
		in.fault = fmt.Errorf("%s", v)
	}
	return nil
}

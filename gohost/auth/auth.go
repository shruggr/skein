// Package auth loads and calls skein's BRC-103/104 library module (WP-Z1; gohost/authwasm, built
// from kernel-zig/src/auth_module.zig): BRC-103's handshake answer, the gathering of a BRC-104
// request's x-bsv-auth-* headers into the request record's brc104 signature, and BRC-104's reply
// signing — of the host's own answers (the front) and of the kernel's, through its call `brc104.sign`
// (Signer, plan-ka-brc104). The logic is the module's (Zig, the kernel's own framing in authfetch.zig);
// this package is the loader and the three calls. The module asks for key work in BRC-100 wallet frames, which
// the Wallet given to New answers (keys.Answer: the instance's key, as the kernel's check uses).
//
// The module keeps nothing between calls: the sessions are the host's (WP-H9), every random value is
// the caller's. A Module is safe for concurrent use: each call borrows an idle module instance (or
// makes one) and gives it back.
package auth

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"sort"
	"strings"
	"sync"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/engine"
)

// Wallet answers a BRC-100 request frame for an instance with its result frame (keys.Keys.Answer:
// skein's signer). An error is the host's: the module is refused the request, which it answers as a
// wallet error frame (kernel-zig/src/auth_module.zig `wallet`).
type Wallet func(ctx context.Context, handle string, frame []byte) ([]byte, error)

// MaxMemory: an instance whose linear memory grew past this is discarded, not kept idle.
const MaxMemory = 16 << 20

// ErrClosed: a call after Close.
var ErrClosed = errors.New("auth: the module is closed")

// Module: the library module compiled once, its imports defined once.
type Module struct {
	mod    engine.Module
	hosts  engine.Hosts
	wallet Wallet

	mu     sync.Mutex
	idle   []*instance
	max    int
	closed bool
}

// instance: one module instance; one call at a time.
type instance struct {
	inst   engine.Instance
	held   []byte
	ctx    context.Context
	handle string
	wallet Wallet
	fault  error
}

// imports: the module's three imports (kernel-zig/src/auth_module.zig `peer`), defined here only.
func imports() []engine.HostDef {
	i32 := engine.I32
	return []engine.HostDef{
		{Module: "skein_peer", Name: "request", Params: []engine.ValType{i32, i32, i32, i32}, Results: []engine.ValType{i32}, Fn: hostRequest},
		{Module: "skein_peer", Name: "take", Params: []engine.ValType{i32}, Fn: hostTake},
		{Module: "skein_peer", Name: "notify", Params: []engine.ValType{i32, i32, i32, i32}, Fn: hostNotify},
	}
}

// New compiles the module on rt and defines its imports. The module's imports must be exactly
// these three.
func New(rt engine.Runtime, wasm []byte, wallet Wallet) (*Module, error) {
	if wallet == nil {
		return nil, errors.New("auth: no wallet")
	}
	m, err := rt.Compile(wasm)
	if err != nil {
		return nil, fmt.Errorf("auth: compiling the module: %w", err)
	}
	defs := imports()
	if err := sameImports(m.FuncImports(), defs); err != nil {
		m.Close()
		return nil, err
	}
	h, err := rt.Hosts(defs)
	if err != nil {
		m.Close()
		return nil, fmt.Errorf("auth: defining the module's imports: %w", err)
	}
	return &Module{mod: m, hosts: h, wallet: wallet, max: runtime.GOMAXPROCS(0)}, nil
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
		return fmt.Errorf("auth: the module's imports are not this host's: %s", strings.Join(diff, "; "))
	}
	return nil
}

// Close frees every idle instance and the compiled module. Calls running finish; later calls fail.
func (m *Module) Close() error {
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

func (m *Module) borrow() (*instance, error) {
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
	in := &instance{}
	inst, err := m.mod.Instantiate(m.hosts, in)
	if err != nil {
		return nil, fmt.Errorf("auth: instantiating the module: %w", err)
	}
	in.inst = inst
	return in, nil
}

func (m *Module) giveBack(in *instance, ok bool) {
	in.ctx, in.handle, in.wallet, in.held = nil, "", nil, nil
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

// call: one skein_call frame {op, v} → the `ok` value. An `error` answer is an error naming it; a
// trap or a failed import discards the instance.
func (m *Module) call(ctx context.Context, handle string, wallet Wallet, op string, v any) (dagcbor.Raw, error) {
	f, err := dagcbor.Encode(map[string]any{"op": op, "v": v})
	if err != nil {
		return nil, fmt.Errorf("auth: %s: encoding the frame: %w", op, err)
	}
	in, err := m.borrow()
	if err != nil {
		return nil, err
	}
	in.ctx, in.handle, in.wallet, in.fault = ctx, handle, wallet, nil
	b, err := in.run(f)
	m.giveBack(in, err == nil)
	if err != nil {
		return nil, fmt.Errorf("auth: %s: %w", op, err)
	}
	fs, err := dagcbor.Fields(b)
	if err != nil {
		return nil, fmt.Errorf("auth: %s: the module's answer: %w", op, err)
	}
	if e, ok := fs["error"]; ok {
		s, _ := dagcbor.Decode(e)
		t, _ := s.(string)
		return nil, fmt.Errorf("auth: %s", t)
	}
	ok, found := fs["ok"]
	if !found {
		return nil, fmt.Errorf("auth: %s: the module's answer has neither ok nor error", op)
	}
	return ok, nil
}

// run: push the frame, skein_call, read the result, free the frame. Any failure: the instance must
// be discarded (the caller does).
func (in *instance) run(frame []byte) ([]byte, error) {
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
		return nil, err
	}
	mem := in.inst.Memory()
	if p == 0 || uint64(uint32(p))+uint64(len(frame)) > uint64(len(mem)) {
		return nil, errors.New("skein_alloc: no room for the frame")
	}
	copy(mem[uint32(p):], frame)
	n, err := x("skein_call", uint64(uint32(p)), uint64(len(frame)))
	if err != nil {
		return nil, err
	}
	if n < 0 {
		return nil, fmt.Errorf("skein_call answered %d: no answer could be made", n)
	}
	rp, err := x("skein_result")
	if err != nil {
		return nil, err
	}
	mem = in.inst.Memory()
	if uint64(uint32(rp))+uint64(uint32(n)) > uint64(len(mem)) {
		return nil, errors.New("skein_result: an address outside the module's memory")
	}
	out := append([]byte(nil), mem[uint32(rp):uint32(rp)+uint32(n)]...)
	if _, err := x("skein_free", uint64(uint32(p)), uint64(len(frame))); err != nil {
		return nil, err
	}
	return out, nil
}

// ---------------------------------------------------------------- the imports

func memOf(c engine.Caller) (*instance, []byte) {
	in := c.Data().(*instance)
	return in, in.inst.Memory()
}

func span(mem []byte, p, n uint32) ([]byte, error) {
	if uint64(p)+uint64(n) > uint64(len(mem)) {
		return nil, fmt.Errorf("[%d, %d) is outside the module's %d bytes", p, uint64(p)+uint64(n), len(mem))
	}
	return mem[p : p+n], nil
}

// skein_peer.request(op, n, v, vn) → the answer's length (its bytes via take) | -(len+1) with the
// error text. Only `wallet`: v is a dag-cbor byte string holding a BRC-100 request frame; the
// answer the same holding the result frame.
func hostRequest(c engine.Caller, s []uint64) error {
	in, mem := memOf(c)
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
	answer := func(b []byte) { in.held = b; s[0] = uint64(uint32(int32(len(b)))) }
	refuse := func(t string) { in.held = []byte(t); s[0] = uint64(uint32(int32(-len(t) - 1))) }
	if string(op) != "wallet" {
		refuse("this host answers no " + string(op))
		return nil
	}
	if in.wallet == nil {
		refuse("this call has no wallet")
		return nil
	}
	x, err := dagcbor.Decode(v)
	frame, ok := x.([]byte)
	if err != nil || !ok {
		refuse("wallet: the request is not a byte string")
		return nil
	}
	ans, err := in.wallet(in.ctx, in.handle, frame)
	if err != nil {
		refuse("wallet: " + err.Error())
		return nil
	}
	b, err := dagcbor.Encode(ans)
	if err != nil {
		refuse("wallet: " + err.Error())
		return nil
	}
	answer(b)
	return nil
}

// skein_peer.take(ptr): the held answer into the module's memory.
func hostTake(c engine.Caller, s []uint64) error {
	in, mem := memOf(c)
	d, err := span(mem, uint32(s[0]), uint32(len(in.held)))
	if err != nil {
		in.fault = fmt.Errorf("skein_peer.take: %w", err)
		return in.fault
	}
	copy(d, in.held)
	return nil
}

// skein_peer.notify(op, n, v, vn): `panic` (the module traps next); anything else is ignored.
func hostNotify(c engine.Caller, s []uint64) error {
	in, mem := memOf(c)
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

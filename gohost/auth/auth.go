// Package auth loads and calls skein's BRC-104 library module (WP-Z1; gohost/authwasm, built from
// kernel-zig/src/auth_module.zig): the gathering of a BRC-104 request's x-bsv-auth-* headers into the
// request record's brc104 signature, and BRC-104's reply signing of the kernel's answers, through its
// call `brc104.sign` while a handled thread's ending step is built (Signer, plan-ka-brc104). The
// BRC-103 handshake is the instance's own step (the kernel's operation `kernel.session`) and the
// sessions are its facts: nothing here answers a handshake or keeps a session. The logic is the
// module's (Zig, the kernel's own framing in authfetch.zig); this package is the loader and the two
// calls. The module asks for key work in BRC-100 wallet frames, which the Wallet given to New answers
// (keys.Answer: the instance's key, as the kernel's check uses).
//
// The module keeps nothing between calls; the reply's random nonce is the caller's. A Module is safe
// for concurrent use: each call borrows an idle module instance (or makes one) and gives it back.
package auth

import (
	"context"
	"errors"
	"fmt"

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
	idle   *engine.Idle[*instance]
}

// instance: one module instance; one call at a time.
type instance struct {
	engine.PeerState
	ctx    context.Context
	handle string
	wallet Wallet
}

// imports: the module's three imports (kernel-zig/src/auth_module.zig `peer`), defined here only.
func imports() []engine.HostDef {
	i32 := engine.I32
	return []engine.HostDef{
		{Module: "skein_peer", Name: "request", Params: []engine.ValType{i32, i32, i32, i32}, Results: []engine.ValType{i32}, Fn: hostRequest},
		{Module: "skein_peer", Name: "take", Params: []engine.ValType{i32}, Fn: engine.PeerTake("")},
		{Module: "skein_peer", Name: "notify", Params: []engine.ValType{i32, i32, i32, i32}, Fn: engine.PeerNotify("")},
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
	if err := engine.CheckImports("auth", m.FuncImports(), defs); err != nil {
		m.Close()
		return nil, err
	}
	h, err := rt.Hosts(defs)
	if err != nil {
		m.Close()
		return nil, fmt.Errorf("auth: defining the module's imports: %w", err)
	}
	return &Module{mod: m, hosts: h, wallet: wallet, idle: engine.NewIdle[*instance](MaxMemory, ErrClosed)}, nil
}

// Close frees every idle instance and the compiled module. Calls running finish; later calls fail.
func (m *Module) Close() error {
	m.idle.Close()
	m.hosts.Close()
	return m.mod.Close()
}

func (m *Module) borrow() (*instance, error) {
	return m.idle.Borrow(func() (*instance, error) {
		in := &instance{}
		inst, err := m.mod.Instantiate(m.hosts, in)
		if err != nil {
			return nil, fmt.Errorf("auth: instantiating the module: %w", err)
		}
		in.Inst = inst
		return in, nil
	})
}

func (m *Module) giveBack(in *instance, ok bool) {
	in.ctx, in.handle, in.wallet, in.Held = nil, "", nil, nil
	m.idle.GiveBack(in, ok)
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
	in.ctx, in.handle, in.wallet, in.Fault = ctx, handle, wallet, nil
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
		return nil, err
	}
	mem := in.Inst.Memory()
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
	mem = in.Inst.Memory()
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
	return in, in.Inst.Memory()
}

// skein_peer.request(op, n, v, vn) → the answer's length (its bytes via take) | -(len+1) with the
// error text. Only `wallet`: v is a dag-cbor byte string holding a BRC-100 request frame; the
// answer the same holding the result frame.
func hostRequest(c engine.Caller, s []uint64) error {
	in, mem := memOf(c)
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
	answer := func(b []byte) { in.Held = b; s[0] = uint64(uint32(int32(len(b)))) }
	refuse := func(t string) { in.Held = []byte(t); s[0] = uint64(uint32(int32(-len(t) - 1))) }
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

// Package signer runs skein's signer (plan-ka-signer.md): the instance's wallet as the host answers
// it — one BRC-100 request frame in, its result frame out — a wasm module of its own
// (gohost/signerwasm, built from kernel-zig/src/signer_module.zig over signer_ops.zig). The key work
// is the module's: bsvz's ProtoWallet over skein's own key operations, whose encrypt takes its
// number from the kernel that made the call (the draw) instead of drawing one. This package is the
// loader and the one call.
//
// The key never enters the kernel: the host hands it to the module for one call, in a FRESH module
// instance made for that call and closed after it — nothing of the key outlives the call in the
// module, and this package keeps no copy.
//
// The module's conventions (kernel-zig/src/signer_module.zig): exports skein_alloc(n) → ptr,
// skein_free(ptr, n), skein_result() → ptr, skein_sign(in, n) → n | -(len + 1) with in = dag-cbor
// {key: bytes(32), frame: bytes, peer?: bytes(33)}; imports skein_peer.request (`draw` only),
// skein_peer.take, skein_peer.notify (`panic` only).
package signer

import (
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/engine"
)

// Draw: the next n bytes of the random stream of the kernel step that made the call (the kernel's
// `skein_draw`, asked re-entrantly while that kernel is inside its `wallet` request). An error is the
// host's fault: the call fails.
type Draw func(n int) ([]byte, error)

// Signer: the module compiled once, its imports defined once. Safe for concurrent use: every Answer
// runs in an instance of its own.
type Signer struct {
	mod   engine.Module
	hosts engine.Hosts
}

// call: what one module instance's imports see (Caller.Data).
type call struct {
	inst  engine.Instance
	draw  Draw
	held  []byte
	fault error
}

func imports() []engine.HostDef {
	i32 := engine.I32
	return []engine.HostDef{
		{Module: "skein_peer", Name: "request", Params: []engine.ValType{i32, i32, i32, i32}, Results: []engine.ValType{i32}, Fn: hostRequest},
		{Module: "skein_peer", Name: "take", Params: []engine.ValType{i32}, Fn: hostTake},
		{Module: "skein_peer", Name: "notify", Params: []engine.ValType{i32, i32, i32, i32}, Fn: hostNotify},
	}
}

// New compiles the module on rt and defines its imports. Its imports must be these three.
func New(rt engine.Runtime, wasm []byte) (*Signer, error) {
	m, err := rt.Compile(wasm)
	if err != nil {
		return nil, fmt.Errorf("signer: compiling the module: %w", err)
	}
	defs := imports()
	if err := sameImports(m.FuncImports(), defs); err != nil {
		m.Close()
		return nil, err
	}
	h, err := rt.Hosts(defs)
	if err != nil {
		m.Close()
		return nil, fmt.Errorf("signer: defining the module's imports: %w", err)
	}
	return &Signer{mod: m, hosts: h}, nil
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
		return fmt.Errorf("signer: the module's imports are not this host's: %s", strings.Join(diff, "; "))
	}
	return nil
}

// Close frees the compiled module.
func (s *Signer) Close() error {
	s.hosts.Close()
	return s.mod.Close()
}

// Answer: the BRC-100 request frame answered by the wallet over key (32 bytes) — its result frame
// (0 ‖ the result, or an error frame, code 1, "<method>: <error name>"). draw: the calling kernel's
// stream (nil: a caller with no kernel — an encrypt then answers its error frame). peer: a
// shared-name host's node key, compressed (nil: none). An error is the host's fault (a trap, an
// engine failure, the draw's own error), not an answer.
func (s *Signer) Answer(key, frame []byte, draw Draw, peer []byte) ([]byte, error) {
	if len(key) != 32 {
		return nil, errors.New("signer: the key is not 32 bytes")
	}
	in := map[string]any{"key": key, "frame": frame}
	if peer != nil {
		in["peer"] = peer
	}
	b, err := dagcbor.Encode(in)
	if err != nil {
		return nil, fmt.Errorf("signer: encoding the input: %w", err)
	}
	defer clear(b) // the key's bytes in the input
	c := &call{draw: draw}
	inst, err := s.mod.Instantiate(s.hosts, c)
	if err != nil {
		return nil, fmt.Errorf("signer: instantiating the module: %w", err)
	}
	defer inst.Close() // the instance, and the key in its memory, go with the call
	c.inst = inst
	return c.run(b)
}

// run: push the input, skein_sign, read the result frame.
func (c *call) run(in []byte) ([]byte, error) {
	x := func(name string, args ...uint64) (int32, error) {
		r, err := c.inst.Call(name, args...)
		if c.fault != nil {
			return 0, c.fault
		}
		if err != nil {
			return 0, fmt.Errorf("signer: %s: %w", name, err)
		}
		if len(r) == 0 {
			return 0, nil
		}
		return int32(uint32(r[0])), nil
	}
	p, err := x("skein_alloc", uint64(len(in)))
	if err != nil {
		return nil, err
	}
	mem := c.inst.Memory()
	if p == 0 || uint64(uint32(p))+uint64(len(in)) > uint64(len(mem)) {
		return nil, errors.New("signer: skein_alloc: no room for the input")
	}
	copy(mem[uint32(p):], in)
	n, err := x("skein_sign", uint64(uint32(p)), uint64(len(in)))
	if err != nil {
		return nil, err
	}
	ln := n
	if n < 0 {
		ln = -(n + 1)
	}
	rp, err := x("skein_result")
	if err != nil {
		return nil, err
	}
	mem = c.inst.Memory()
	if uint64(uint32(rp))+uint64(uint32(ln)) > uint64(len(mem)) {
		return nil, errors.New("signer: skein_result: an address outside the module's memory")
	}
	out := append([]byte(nil), mem[uint32(rp):uint32(rp)+uint32(ln)]...)
	if n < 0 {
		return nil, fmt.Errorf("signer: no answer could be made: %s", out)
	}
	return out, nil
}

// ---------------------------------------------------------------- the imports

func span(mem []byte, p, n uint32) ([]byte, error) {
	if uint64(p)+uint64(n) > uint64(len(mem)) {
		return nil, fmt.Errorf("[%d, %d) is outside the module's %d bytes", p, uint64(p)+uint64(n), len(mem))
	}
	return mem[p : p+n], nil
}

// skein_peer.request(op, n, v, vn) → the answer's length (its bytes via take) | -(len+1) with the
// failure text. Only `draw`: v is dag-cbor {n}; the answer dag-cbor bytes(n). No draw for this call:
// the failure text (the module answers encrypt's error frame). The draw's own error: the host's
// fault — the module's call fails.
func hostRequest(cl engine.Caller, s []uint64) error {
	c := cl.Data().(*call)
	mem := c.inst.Memory()
	op, err := span(mem, uint32(s[0]), uint32(s[1]))
	if err != nil {
		c.fault = fmt.Errorf("signer: skein_peer.request: %w", err)
		return c.fault
	}
	v, err := span(mem, uint32(s[2]), uint32(s[3]))
	if err != nil {
		c.fault = fmt.Errorf("signer: skein_peer.request: %w", err)
		return c.fault
	}
	refuse := func(t string) { c.held = []byte(t); s[0] = uint64(uint32(int32(-len(t) - 1))) }
	if string(op) != "draw" {
		refuse("this host answers no " + string(op))
		return nil
	}
	if c.draw == nil {
		refuse("this call has no draw")
		return nil
	}
	m, err := dagcbor.Map(v)
	n, _ := m["n"].(int64)
	if err != nil || n <= 0 {
		refuse("draw: want {n: <bytes>}")
		return nil
	}
	d, err := c.draw(int(n))
	if err == nil && len(d) != int(n) {
		err = fmt.Errorf("the draw gave %d bytes, not %d", len(d), n)
	}
	if err != nil {
		c.fault = fmt.Errorf("signer: the draw: %w", err)
		return c.fault
	}
	b, err := dagcbor.Encode(d)
	if err != nil {
		c.fault = fmt.Errorf("signer: the draw: %w", err)
		return c.fault
	}
	c.held = b
	s[0] = uint64(uint32(int32(len(b))))
	return nil
}

// skein_peer.take(ptr): the held answer into the module's memory.
func hostTake(cl engine.Caller, s []uint64) error {
	c := cl.Data().(*call)
	d, err := span(c.inst.Memory(), uint32(s[0]), uint32(len(c.held)))
	if err != nil {
		c.fault = fmt.Errorf("signer: skein_peer.take: %w", err)
		return c.fault
	}
	copy(d, c.held)
	c.held = nil
	return nil
}

// skein_peer.notify(op, n, v, vn): `panic` (the module traps next); anything else is ignored.
func hostNotify(cl engine.Caller, s []uint64) error {
	c := cl.Data().(*call)
	mem := c.inst.Memory()
	op, err := span(mem, uint32(s[0]), uint32(s[1]))
	if err != nil {
		return nil
	}
	if string(op) == "panic" {
		v, _ := span(mem, uint32(s[2]), uint32(s[3]))
		c.fault = fmt.Errorf("signer: %s", v)
	}
	return nil
}

// Package fuel runs a fuel compiler (kernel-app fuel stage): a wasm module that rewrites an app's code
// to count its own fuel — skein's is gohost/fuelwasm, built from kernel-zig/src/fuel_module.zig over
// wasm_fuel.zig. The counting is the module's; this package is the loader and the one call. An
// instance declares the compiler its code is counted with (its fact `kernel/fuel`, by the compiler's
// raw CID); the host applies it to code before running it (gohost/kernel keeps the counted copies).
//
// The module's conventions (kernel-zig/src/fuel_module.zig): no imports; exports skein_alloc(n) → ptr,
// skein_free(ptr, n), skein_result() → ptr, skein_fuel(code, n) → n (the counted code in the result
// buffer) | -(len + 1) (the compiler's refusal, a text, there). The counted code's own interface
// (`__skein_fuel`, `__skein_oog`, `__skein_start`) is what a host that has this compiler knows.
package fuel

import (
	"crypto/sha256"
	"errors"
	"fmt"

	"github.com/shruggr/skein/gohost/engine"
)

// Compiler: one fuel compiler, compiled once. Safe for concurrent use: every Count runs in an
// instance of its own.
type Compiler struct {
	name  []byte
	mod   engine.Module
	hosts engine.Hosts
}

// RawCID: the binary CIDv1 (codec raw 0x55, sha2-256) of b — a compiler's name, the form a program's
// code CID has.
func RawCID(b []byte) []byte {
	s := sha256.Sum256(b)
	return append([]byte{0x01, 0x55, 0x12, 0x20}, s[:]...)
}

// New compiles the compiler module on rt. A module with any import is refused.
func New(rt engine.Runtime, wasm []byte) (*Compiler, error) {
	m, err := rt.Compile(wasm)
	if err != nil {
		return nil, fmt.Errorf("fuel: compiling the compiler: %w", err)
	}
	if fi := m.FuncImports(); len(fi) > 0 {
		m.Close()
		return nil, fmt.Errorf("fuel: the compiler imports %s.%s: a fuel compiler imports nothing", fi[0].Module, fi[0].Name)
	}
	h, err := rt.Hosts(nil)
	if err != nil {
		m.Close()
		return nil, fmt.Errorf("fuel: %w", err)
	}
	return &Compiler{name: RawCID(wasm), mod: m, hosts: h}, nil
}

// Name: the compiler's raw CID (do not modify the slice).
func (c *Compiler) Name() []byte { return c.name }

// Close frees the compiled module.
func (c *Compiler) Close() error {
	c.hosts.Close()
	return c.mod.Close()
}

// Count: code counted by the compiler — the counted code, or the compiler's refusal (its text: the
// same answer for the same code on every host). An error is the compiler failing (a trap, an engine
// failure), not an answer.
func (c *Compiler) Count(code []byte) (counted []byte, refused string, err error) {
	in, err := c.mod.Instantiate(c.hosts, nil)
	if err != nil {
		return nil, "", fmt.Errorf("fuel: instantiating the compiler: %w", err)
	}
	defer in.Close()
	r, err := in.Call("skein_alloc", uint64(uint32(len(code))))
	if err != nil {
		return nil, "", fmt.Errorf("fuel: skein_alloc: %w", err)
	}
	p := uint32(r[0])
	if p == 0 && len(code) > 0 {
		return nil, "", errors.New("fuel: skein_alloc answered no buffer")
	}
	mem := in.Memory()
	if uint64(p)+uint64(len(code)) > uint64(len(mem)) {
		return nil, "", errors.New("fuel: skein_alloc's buffer is outside the compiler's memory")
	}
	copy(mem[p:], code)
	r, err = in.Call("skein_fuel", uint64(p), uint64(uint32(len(code))))
	if err != nil {
		return nil, "", fmt.Errorf("fuel: skein_fuel: %w", err)
	}
	n := int64(int32(uint32(r[0])))
	ln := n
	if n < 0 {
		ln = -(n + 1)
	}
	r, err = in.Call("skein_result")
	if err != nil {
		return nil, "", fmt.Errorf("fuel: skein_result: %w", err)
	}
	rp := uint64(uint32(r[0]))
	mem = in.Memory()
	if rp+uint64(ln) > uint64(len(mem)) {
		return nil, "", errors.New("fuel: the compiler's answer is outside its memory")
	}
	out := append([]byte(nil), mem[rp:rp+uint64(ln)]...)
	if n < 0 {
		return nil, string(out), nil
	}
	return out, "", nil
}

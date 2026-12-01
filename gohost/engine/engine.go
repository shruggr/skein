// Package engine is the small interface a WebAssembly engine gives the kernel package: compile a
// module, define host functions once, instantiate, call an export, read and write an instance's
// memory and globals, close. Two backends implement it: engine/wazero (pure Go, the default build)
// and engine/wasmtime (cgo, only with the build tag `wasmtime`). Nothing outside a backend sees
// either engine's types.
//
// Values cross as uint64 words (wazero's convention): an i32 in the low 32 bits, an i64 as is, an
// f32/f64 as its IEEE bits.
package engine

// ValType is a WebAssembly value type.
type ValType uint8

const (
	I32 ValType = iota + 1
	I64
	F32
	F64
)

func (t ValType) String() string {
	switch t {
	case I32:
		return "i32"
	case I64:
		return "i64"
	case F32:
		return "f32"
	case F64:
		return "f64"
	}
	return "?"
}

// Caller is what a host function is told about the call that reached it: Data is the value given
// to Module.Instantiate for the instance whose import was called.
type Caller interface{ Data() any }

// HostFunc runs a host function: its parameters are in stack[:len(Params)]; it writes its results
// to stack[:len(Results)] (stack is long enough for both). A non-nil error unwinds the WebAssembly
// call that reached it: that Call returns an error that TrapClass reports as not a trap. The caller
// keeps its own record of why (the backend does not carry the error's identity through the engine).
type HostFunc func(c Caller, stack []uint64) error

// HostDef is one host function: the import module and name it answers, its type, its function.
type HostDef struct {
	Module, Name    string
	Params, Results []ValType
	Fn              HostFunc
}

// FuncImport is one function import of a compiled module, in the module's order.
type FuncImport struct {
	Module, Name    string
	Params, Results []ValType
}

// Runtime is one engine: modules compiled by it are instantiated with host functions defined by it.
// Safe for concurrent use.
type Runtime interface {
	Compile(wasm []byte) (Module, error)
	// Hosts defines a set of host functions once; any number of instances link against them.
	Hosts(defs []HostDef) (Hosts, error)
	// TrapClass is the kernel's trap class (kernel-zig/src/engine.zig `Trap`, index 0..6) of an
	// error a Call returned for a WebAssembly trap; ok is false when the error is not a trap.
	TrapClass(err error) (class int, ok bool)
	// Name names the backend and its version (for logs and benchmarks).
	Name() string
	Close() error
}

// Hosts is a set of host functions defined by a Runtime.
type Hosts interface{ Close() error }

// Module is a compiled module. Safe for concurrent instantiation.
type Module interface {
	FuncImports() []FuncImport
	// Instantiate links the module's imports to h (by module and name) and makes an instance; no
	// start function runs. data is what Caller.Data answers inside the instance's imports.
	Instantiate(h Hosts, data any) (Instance, error)
	Close() error
}

// Instance is one instance. Used by one goroutine at a time; its imports may call back into
// another instance's exports (and into its own) while a Call runs.
type Instance interface {
	Call(name string, args ...uint64) ([]uint64, error)
	HasExport(name string) bool
	// Memory is the exported memory "memory" as it is now (nil if none). It may move after any
	// call that grows it: read it again after every Call.
	Memory() []byte
	GlobalGet(name string) (uint64, bool)
	GlobalSet(name string, v uint64) bool
	// Close frees the instance and its memory.
	Close() error
}

// Trap classes (kernel-zig/src/engine.zig `Trap`; the wasm kernel's `run` answers 16 + it).
const (
	TrapUnreachable = iota
	TrapMemoryOutOfBounds
	TrapTableOrIndirectCall
	TrapDivideByZero
	TrapIntegerUnrepresentable
	TrapStackOverflow
	TrapOther
)

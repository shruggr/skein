package enginetest

import "github.com/shruggr/skein/gohost/engine"

// TrapCase is one trapping module: kernel-zig/src/tests.zig `trap_cases` as kernel-zig/web/
// kernel.test.js builds them (exporting `_start`, one unused function import env.x () -> () first).
type TrapCase struct {
	Name  string
	Class int    // the kernel's trap class
	Text  string // what the kernel records for a program that ran it: its `call` error
	body  []byte
	mem   bool
	table bool
	sig   bool
}

// The kernel's text per class (kernel-zig/src/engine.zig Trap.text), as a `call` reports it.
const (
	textUnreachable = "trap: trapped: unreachable"
	textMemory      = "trap: trapped: memory access out of bounds"
	textTable       = "trap: trapped: table access or indirect call failed"
	textDivide      = "trap: trapped: divide by zero"
	textInteger     = "trap: trapped: integer result unrepresentable"
	textOther       = "trap: trapped: wasm trap"
	textStack       = "Maximum call stack size exceeded" // the step's fatal, bare (runner.zig)
)

// TrapCases: at least one module per class.
var TrapCases = []TrapCase{
	{Name: "unreachable", Class: engine.TrapUnreachable, Text: textUnreachable, body: []byte{0x00}},
	{Name: "i32.div_s by zero", Class: engine.TrapDivideByZero, Text: textDivide, body: []byte{0x41, 1, 0x41, 0, 0x6d, 0x1a}},
	{Name: "i32.rem_s by zero", Class: engine.TrapDivideByZero, Text: textDivide, body: []byte{0x41, 1, 0x41, 0, 0x6f, 0x1a}},
	{Name: "i32.div_s overflow", Class: engine.TrapIntegerUnrepresentable, Text: textInteger, body: []byte{0x41, 0x80, 0x80, 0x80, 0x80, 0x78, 0x41, 0x7f, 0x6d, 0x1a}},
	{Name: "i32.trunc_f32_s of NaN", Class: engine.TrapIntegerUnrepresentable, Text: textInteger, body: []byte{0x43, 0, 0, 0xc0, 0x7f, 0xa8, 0x1a}},
	{Name: "i32.trunc_f32_s of 1e10", Class: engine.TrapIntegerUnrepresentable, Text: textInteger, body: []byte{0x43, 0xf9, 0x02, 0x15, 0x50, 0xa8, 0x1a}},
	{Name: "load out of bounds", Class: engine.TrapMemoryOutOfBounds, Text: textMemory, body: []byte{0x41, 0x7f, 0x28, 2, 0, 0x1a}, mem: true},
	{Name: "memory.fill out of bounds", Class: engine.TrapMemoryOutOfBounds, Text: textMemory, body: []byte{0x41, 0x80, 0x80, 4, 0x41, 0, 0x41, 1, 0xfc, 0x0b, 0}, mem: true},
	{Name: "call_indirect to a null entry", Class: engine.TrapTableOrIndirectCall, Text: textTable, body: []byte{0x41, 0, 0x11, 0, 0}, table: true},
	{Name: "call_indirect past the table", Class: engine.TrapTableOrIndirectCall, Text: textTable, body: []byte{0x41, 5, 0x11, 0, 0}, table: true},
	{Name: "call_indirect signature mismatch", Class: engine.TrapTableOrIndirectCall, Text: textTable, body: []byte{0x41, 0, 0x11, 0, 0}, table: true, sig: true},
	{Name: "table.get past the table", Class: engine.TrapTableOrIndirectCall, Text: textTable, body: []byte{0x41, 5, 0x25, 0, 0x1a}, table: true},
	{Name: "unaligned atomic load", Class: engine.TrapOther, Text: textOther, body: []byte{0x41, 1, 0xfe, 0x10, 2, 0, 0x1a}, mem: true},
	{Name: "unbounded recursion", Class: engine.TrapStackOverflow, Text: textStack, body: []byte{0x10, 1}},
}

// Module: the case's module bytes.
func (c TrapCase) Module() []byte { return trapModule(c.body, c.mem, c.table, c.sig) }

// EmptyModule: the same shape with an empty `_start` (returns).
func EmptyModule() []byte { return trapModule(nil, false, false, false) }

// TrapHosts: the one import the trap modules declare (env.x, never called).
func TrapHosts() []engine.HostDef {
	return []engine.HostDef{{Module: "env", Name: "x", Fn: func(engine.Caller, []uint64) error { return nil }}}
}

func trapModule(body []byte, mem, table, sig bool) []byte {
	b := []byte{0, 0x61, 0x73, 0x6d, 1, 0, 0, 0}
	if sig {
		b = append(b, 1, 8, 2, 0x60, 0, 0, 0x60, 0, 1, 0x7f)
	} else {
		b = append(b, 1, 4, 1, 0x60, 0, 0)
	}
	b = append(b, 2, 9, 1, 3, 'e', 'n', 'v', 1, 'x', 0, 0)
	if sig {
		b = append(b, 3, 3, 2, 0, 1)
	} else {
		b = append(b, 3, 2, 1, 0)
	}
	if table {
		b = append(b, 4, 4, 1, 0x70, 0, 1)
	}
	if mem {
		b = append(b, 5, 3, 1, 0, 1)
	}
	b = append(b, 7, 10, 1, 6, '_', 's', 't', 'a', 'r', 't', 0, 1)
	if sig {
		b = append(b, 9, 7, 1, 0, 0x41, 0, 0x0b, 1, 2)
	}
	code := len(body) + 2
	extra, n := 0, byte(1)
	if sig {
		extra, n = 5, 2
	}
	b = append(b, 10, byte(code+2+extra), n, byte(code), 0)
	b = append(b, body...)
	b = append(b, 0x0b)
	if sig {
		b = append(b, 4, 0, 0x41, 0, 0x0b)
	}
	return b
}

// MemoryModule: one function import env.x, a memory of `pages` pages, `_start` calling env.x once
// when call is set (the kernel's tests and benchmarks: a program whose memory is large but which
// does nothing).
func MemoryModule(pages uint32, call bool) []byte {
	b := []byte{0, 0x61, 0x73, 0x6d, 1, 0, 0, 0}
	b = append(b, 1, 4, 1, 0x60, 0, 0)
	b = append(b, 2, 9, 1, 3, 'e', 'n', 'v', 1, 'x', 0, 0)
	b = append(b, 3, 2, 1, 0)
	lp := leb(pages)
	b = append(b, 5, byte(2+len(lp)), 1, 0)
	b = append(b, lp...)
	b = append(b, 7, 10, 1, 6, '_', 's', 't', 'a', 'r', 't', 0, 1)
	var body []byte
	if call {
		body = []byte{0x10, 0}
	}
	code := len(body) + 2
	b = append(b, 10, byte(code+2), 1, byte(code), 0)
	b = append(b, body...)
	return append(b, 0x0b)
}

func leb(x uint32) []byte {
	var out []byte
	for {
		c := byte(x & 0x7f)
		x >>= 7
		if x == 0 {
			return append(out, c)
		}
		out = append(out, c|0x80)
	}
}

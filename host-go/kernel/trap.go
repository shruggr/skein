package kernel

import (
	"errors"
	"fmt"
	"math"
	"strconv"

	"github.com/bytecodealliance/wasmtime-go/v51"
)

// V8's texts for wasm traps (plan L.1). The wasm kernel classifies an app's trap by the message the
// shim hands it (engine_v8.zig trapOf) and records "<prog>: trapped: <v8Message>" (runner.zig); on
// V8 the message is the RuntimeError's (a stack overflow is a RangeError). wasmtime's trap codes are
// mapped to exactly those strings, as the native engine maps them (engine_wasmtime.zig outcomeOf →
// engine.zig Trap.v8Message). Checked against Node's V8 by the engine-text vectors
// (testdata/kernel/traps.bin, written by fixtures/calls.ts on kernel.js).
var v8Traps = map[wasmtime.TrapCode]string{
	wasmtime.StackOverflow:          "Maximum call stack size exceeded",
	wasmtime.MemoryOutOfBounds:      "memory access out of bounds",
	wasmtime.HeapMisaligned:         "operation does not support unaligned accesses",
	wasmtime.TableOutOfBounds:       "table index is out of bounds",
	wasmtime.IndirectCallToNull:     "function signature mismatch", // V8 (Node 26) says this for a null entry too
	wasmtime.BadSignature:           "function signature mismatch",
	wasmtime.IntegerOverflow:        "divide result unrepresentable",
	wasmtime.IntegerDivisionByZero:  "divide by zero",
	wasmtime.BadConversionToInteger: "float unrepresentable in integer range",
	wasmtime.UnreachableCodeReached: "unreachable",
}

// otherTrap: a trap with no V8 counterpart named here (wasmtime's Interrupt and OutOfFuel cannot
// happen — epochs and wasmtime's fuel are off — and the rest are GC, exception or component traps
// the fuel rewriter refuses the features of): engine.zig's text for Trap.other.
const otherTrap = "wasm trap"

// jsKind is the class of what kernel.js would have thrown, which decides how `run` counts it.
type jsKind int

const (
	jsError        jsKind = iota // a plain Error (a host import's failure)
	jsRuntimeError               // WebAssembly.RuntimeError: a wasm trap
	jsRangeError                 // RangeError: a stack overflow; a typed array out of bounds; BigInt(NaN)
	jsTypeError                  // TypeError
	jsAbort                      // kernel.js Abort: the kernel aborted the program
	jsFault                      // kernel.js KernelFault: the kernel failed inside a host call
)

// thrown is a JS exception in flight through wasm frames, as kernel.js would throw it: its
// message is the text the host or the kernel is handed.
type thrown struct {
	kind jsKind
	msg  string
}

func (t *thrown) Error() string { return t.msg }

var abortThrown = &thrown{kind: jsAbort, msg: "skein: abort"}

func hostError(format string, a ...any) *thrown {
	return &thrown{kind: jsError, msg: fmt.Sprintf(format, a...)}
}

// faultOf: kernel.js `new KernelFault(cause)`, "kernel fault: <cause's message>".
func faultOf(cause *thrown) *thrown {
	return &thrown{kind: jsFault, msg: "kernel fault: " + cause.msg}
}

// trapThrown: what V8 throws for a wasm trap that no host import raised.
func trapThrown(err error) *thrown {
	var t *wasmtime.Trap
	if errors.As(err, &t) {
		code := t.Code()
		if code == nil {
			return &thrown{kind: jsError, msg: t.Message()}
		}
		if *code == wasmtime.StackOverflow {
			return &thrown{kind: jsRangeError, msg: v8Traps[*code]}
		}
		if s, ok := v8Traps[*code]; ok {
			return &thrown{kind: jsRuntimeError, msg: s}
		}
		return &thrown{kind: jsRuntimeError, msg: otherTrap}
	}
	return &thrown{kind: jsError, msg: err.Error()}
}

// typedArrayView: V8's checks for `new Uint8Array(buffer, at, n)` (kernel.js bytesAt and the app
// memory views): a RangeError past the buffer.
func typedArrayView(mem []byte, at, n uint32) ([]byte, *thrown) {
	if uint64(at) > uint64(len(mem)) {
		return nil, &thrown{kind: jsRangeError, msg: fmt.Sprintf("Start offset %d is outside the bounds of the buffer", at)}
	}
	if uint64(at)+uint64(n) > uint64(len(mem)) {
		return nil, &thrown{kind: jsRangeError, msg: fmt.Sprintf("Invalid typed array length: %d", n)}
	}
	return mem[at : at+n], nil
}

// jsNumber: a Number as JS prints it (for the few messages that name one; integers and the
// non-finite values only).
func jsNumber(f float64) string {
	switch {
	case math.IsNaN(f):
		return "NaN"
	case math.IsInf(f, 1):
		return "Infinity"
	case math.IsInf(f, -1):
		return "-Infinity"
	}
	return strconv.FormatFloat(f, 'f', -1, 64)
}

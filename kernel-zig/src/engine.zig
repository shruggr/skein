// The wasm engine behind a small interface: compile a module, run its
// `_start` with every function import answered by one host callback (by
// import index), meter it with fuel (issue #5), and report how it ended.
// One fuel rule on both backends (kernel-app fuel stage): the HOST counts every
// module's fuel with the compiler the instance declares (`kernel/fuel`; `compile`
// is handed its name), and the Meter works over the counted code's counter.
// Two backends, chosen by the target: the host's engine (the `skein_engine`
// imports) when the kernel itself is compiled to wasm (engine_host.zig), and
// wasmtime's C API natively, for the tests (engine_wasmtime.zig). Nothing
// outside the backends sees either; the kernel uses only what is declared here.
const std = @import("std");
const builtin = @import("builtin");

/// The kernel is itself a wasm module (the kernel the host embeds).
pub const in_wasm = builtin.target.cpu.arch.isWasm();
const impl = if (in_wasm) @import("engine_host.zig") else @import("engine_wasmtime.zig");

pub const Engine = impl.Engine;
pub const Module = impl.Module;
pub const Meter = impl.Meter;
/// wasmtime's C API (native only: the component host, component.zig).
pub const c = impl.c;

/// Before the host reads or writes `mem[start..start+n]` (wasi.zig's memory
/// accessors). Natively `mem` is the instance's own memory and this is
/// nothing; under the host's engine the instance's memory is not the kernel's, and `mem` is
/// a mirror whose pages are fetched on first touch and written back when the
/// host call returns (engine_host.zig).
pub inline fn touch(mem: []u8, start: usize, n: usize) void {
    if (in_wasm) impl.touch(mem, start, n);
}

/// Fuel for a run outside any step (the shell test driver, the coreutils
/// listing): far beyond anything real, below wasmtime's i64 bound.
pub const UNMETERED: u64 = 1 << 62;

/// A function import of a compiled module, in the module's order (the host answers them by index).
pub const Import = struct {
    module: []const u8,
    name: []const u8,
};

pub const Ret = union(enum) {
    /// Return this (as the declared result type; ignored when there is none).
    value: i64,
    /// Unwind the instance: the host has recorded why (exit, a fatal error, a park).
    abort,
};

pub const HostFn = *const fn (ctx: *anyopaque, index: usize, args: []const i64, mem: []u8) Ret;

/// How a program trapped, in classes every wasm engine can report (wasmtime, a pure-Go
/// engine, V8): what the kernel records for a trap must not depend on the engine. Where engines tell
/// traps apart at different grain the class is the coarser one (a table index out of range, a null
/// table entry and a signature mismatch are one class; an integer divide overflow and a float
/// truncation out of range or of NaN are one class); a trap in none of these is `other`.
/// A trap's index here is its number on the engine boundary: the wasm kernel's
/// `skein_engine.run` answers 16 + it (`out_of_fuel` has its own answer, 3). Never reorder.
pub const Trap = enum {
    unreachable_code,
    memory_out_of_bounds,
    table_or_indirect_call,
    divide_by_zero,
    integer_unrepresentable,
    stack_overflow,
    other,
    /// The step's fuel ran out (the scheduler records it as `fuel exhausted`, never as a trap).
    out_of_fuel,

    /// The kernel's text for the trap, written as "<argv0>: trapped: <text>" (a stack overflow
    /// as the step's fatal, bare). The texts are the kernel's own, the same on every engine; most
    /// are V8's wording. The host's engine maps its own traps to the trap numbers.
    pub fn text(t: Trap) []const u8 {
        return switch (t) {
            .unreachable_code => "unreachable",
            .memory_out_of_bounds => "memory access out of bounds",
            .table_or_indirect_call => "table access or indirect call failed",
            .divide_by_zero => "divide by zero",
            .integer_unrepresentable => "integer result unrepresentable",
            .stack_overflow => "Maximum call stack size exceeded",
            .out_of_fuel => "fuel exhausted",
            .other => "wasm trap",
        };
    }
};

pub const Outcome = union(enum) {
    /// `_start` returned.
    returned,
    /// The host aborted it (Ret.abort).
    aborted,
    trapped: Trap,
};

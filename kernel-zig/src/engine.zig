// The wasm engine behind a small interface: compile a module, run its
// `_start` with every function import answered by one host callback (by
// import index), meter it with fuel (issue #5), and report how it ended.
// One fuel rule on both backends (kernel-app fuel stage): the HOST counts every
// module's fuel with the compiler the instance declares (`kernel/fuel`; `compile`
// is handed its name) and meters the run: `run` is handed the limit (what the step
// has left, Meter.give) and the host answers what a running instance has left
// (`fuelLeft`). The Meter here is one, for both backends.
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

/// One step's fuel (issue #5): a single budget shared by every instance that runs in the step — the
/// handler program, and each program it calls in-VM (a callee runs while its caller waits in a host
/// call). The host meters a run: it starts with the limit the kernel hands it (`give`: what the
/// step has left), and a run started inside another's host call leaves its enclosing run with
/// what it left (the host's rule, kernel-app fuel stage A1). So what the step has used is the
/// limit less what the innermost running instance has left, or, with none running, less what the
/// last one left. A run that exhausts the budget has used exactly `limit`.
pub const Meter = struct {
    limit: u64,
    /// What the step has used, as the last outermost run ended.
    spent: u64 = 0,
    /// The running instances, innermost first.
    top: ?*Frame = null,

    /// A running instance (the backend's handle on it).
    pub const Frame = impl.Frame;

    pub fn init(limit: u64) Meter {
        return .{ .limit = limit };
    }

    /// What a run starting now is given: what the step has left.
    pub fn give(m: *const Meter) u64 {
        return m.limit -| m.used();
    }

    pub fn enter(m: *Meter, f: *Frame) void {
        f.prev = m.top;
        m.top = f;
    }

    pub fn exit(m: *Meter, f: *Frame) void {
        m.top = f.prev;
        if (m.top == null) m.spent = m.limit -| impl.fuelLeft(f);
    }

    /// Fuel the step has used, the running instances included.
    pub fn used(m: *const Meter) u64 {
        const f = m.top orelse return m.spent;
        return m.limit -| impl.fuelLeft(f);
    }
};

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

// The fuel compiler (kernel-app fuel stage): the root of `zig build fuel` → zig-out/fuel/skein-fuel.wasm,
// always the ReleaseSafe build (build.zig fuelModule: its bytes are its name). A module a host runs
// to count fuel in an app's code before it runs it: wasm_fuel.zig's rewrite, nothing else. An
// instance declares the compiler its code is counted with in its fact `kernel/fuel` → {compiler:
// <the raw CID of this module's bytes>}; the kernel carries that CID as a build-time constant
// (build.zig `fuel_compiler`) and states it at the instance's first step. The Go host's loader is
// gohost/fuel, its committed copy gohost/fuelwasm.
//
// Conventions (the auth module's, auth_module.zig):
//   exports  skein_alloc(n) → ptr · skein_free(ptr, n) · skein_result() → ptr
//            skein_fuel(code, n) → n: the counted code's length in the result buffer, or -(len + 1)
//            with the compiler's refusal (a text) there: the same answer for the same code on every
//            host
//   imports  none
// What the counted code exports (what a host that applies this compiler knows): `__skein_fuel`, a
// mutable i64 global holding minus the fuel left (out of fuel at 0 or more); `__skein_oog`, an i32
// global set to 1 when the code stops out of fuel; `__skein_start`, the module's start function as an
// export, when it had one (run before the entry, under the same fuel). Nothing is kept between calls
// but the result buffer.
const std = @import("std");
const wasm_fuel = @import("wasm_fuel.zig");

const gpa = std.heap.wasm_allocator;

var result: []u8 = &.{};

fn setResult(b: []const u8) usize {
    if (result.len > 0) gpa.free(result);
    result = gpa.dupe(u8, b) catch {
        result = &.{};
        return 0;
    };
    return result.len;
}

export fn skein_alloc(n: usize) ?[*]u8 {
    const b = gpa.alloc(u8, n) catch return null;
    return b.ptr;
}

export fn skein_free(p: [*]u8, n: usize) void {
    gpa.free(p[0..n]);
}

export fn skein_result() [*]const u8 {
    return result.ptr;
}

/// The refusals' texts: the compiler's answer, recorded by the kernel as a failed step's or call's
/// "WebAssembly.compile(): <text>".
pub fn refusal(err: wasm_fuel.Error) []const u8 {
    return switch (err) {
        error.Unsupported => "a wasm feature the fuel compiler does not count (exceptions, GC, typed function references, memory64, components)",
        error.Malformed => "malformed module",
        error.OutOfMemory => "out of memory",
    };
}

export fn skein_fuel(code: [*]const u8, n: usize) i32 {
    var arena = std.heap.ArenaAllocator.init(gpa);
    defer arena.deinit();
    const ins = wasm_fuel.instrument(arena.allocator(), code[0..n]) catch |err| {
        const len = setResult(refusal(err));
        return -@as(i32, @intCast(len)) - 1;
    };
    const len = setResult(ins.bytes);
    if (len != ins.bytes.len) {
        const m = setResult(refusal(error.OutOfMemory));
        return -@as(i32, @intCast(m)) - 1;
    }
    return @intCast(len);
}

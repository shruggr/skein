// The tests' host side of the fuel compiler (kernel-app fuel stage): `zig build test` links wasmtime
// natively, and its engine backend (engine_wasmtime.zig) is the host there. Like the Go host
// (gohost/fuel), it RUNS the compiler module (zig-out/fuel/skein-fuel.wasm, fuel_module.zig: the build
// embeds it in the test binary as `fuel_compiler_wasm`) on wasmtime: a fresh instance per count,
// skein_alloc, the code copied in, skein_fuel, the answer read back. Native only.
const std = @import("std");
const c = @import("engine_wasmtime.zig").c;

/// The compiler module's bytes, as the build made them.
pub const wasm = @embedFile("fuel_compiler_wasm");

pub const Answer = union(enum) {
    /// The counted code.
    counted: []u8,
    /// The compiler's refusal (its text).
    refused: []u8,
};

pub const Compiler = struct {
    engine: *c.wasm_engine_t,
    module: *c.wasmtime_module_t,
    /// Its name: the raw CID of its bytes (CIDv1, raw, sha2-256).
    cid: [36]u8,

    pub fn init(engine: *c.wasm_engine_t, bytes: []const u8) !Compiler {
        var m: ?*c.wasmtime_module_t = null;
        if (c.wasmtime_module_new(engine, bytes.ptr, bytes.len, &m)) |err| {
            c.wasmtime_error_delete(err);
            return error.CompilerModule;
        }
        var cid: [36]u8 = .{ 0x01, 0x55, 0x12, 0x20 } ++ @as([32]u8, undefined);
        std.crypto.hash.sha2.Sha256.hash(bytes, cid[4..], .{});
        return .{ .engine = engine, .module = m.?, .cid = cid };
    }

    pub fn deinit(k: *Compiler) void {
        c.wasmtime_module_delete(k.module);
    }

    /// Count `code`. An error: the compiler module itself failed (a trap, an engine failure) — not an
    /// answer.
    pub fn count(k: *const Compiler, a: std.mem.Allocator, code: []const u8) !Answer {
        const store = c.wasmtime_store_new(k.engine, null, null) orelse return error.Engine;
        defer c.wasmtime_store_delete(store);
        const ctx = c.wasmtime_store_context(store).?;
        var inst: c.wasmtime_instance_t = undefined;
        var trap: ?*c.wasm_trap_t = null;
        if (c.wasmtime_instance_new(ctx, k.module, null, 0, &inst, &trap)) |err| {
            c.wasmtime_error_delete(err);
            return error.CompilerFailed;
        }
        if (trap) |t| {
            c.wasm_trap_delete(t);
            return error.CompilerFailed;
        }
        const ptr = try call(ctx, &inst, "skein_alloc", &.{@intCast(code.len)});
        if (ptr == 0 and code.len > 0) return error.CompilerFailed;
        @memcpy((try memory(ctx, &inst, @intCast(ptr), code.len)), code);
        const n = try call(ctx, &inst, "skein_fuel", &.{ ptr, @intCast(code.len) });
        const len: usize = @intCast(if (n < 0) -(n + 1) else n);
        const rp = try call(ctx, &inst, "skein_result", &.{});
        const out = try a.dupe(u8, try memory(ctx, &inst, @intCast(rp), len));
        return if (n < 0) .{ .refused = out } else .{ .counted = out };
    }
};

fn memory(ctx: *c.wasmtime_context_t, inst: *c.wasmtime_instance_t, at: usize, n: usize) ![]u8 {
    var ext: c.wasmtime_extern_t = undefined;
    if (!c.wasmtime_instance_export_get(ctx, inst, "memory", 6, &ext) or ext.kind != c.WASMTIME_EXTERN_MEMORY) return error.CompilerFailed;
    const p = c.wasmtime_memory_data(ctx, &ext.of.memory);
    const size = c.wasmtime_memory_data_size(ctx, &ext.of.memory);
    if (at + n > size) return error.CompilerFailed;
    return p[at .. at + n];
}

fn call(ctx: *c.wasmtime_context_t, inst: *c.wasmtime_instance_t, name: []const u8, args: []const i32) !i32 {
    var ext: c.wasmtime_extern_t = undefined;
    if (!c.wasmtime_instance_export_get(ctx, inst, name.ptr, name.len, &ext) or ext.kind != c.WASMTIME_EXTERN_FUNC) return error.CompilerFailed;
    var vals: [2]c.wasmtime_val_t = undefined;
    for (args, 0..) |x, i| vals[i] = .{ .kind = c.WASMTIME_I32, .of = .{ .i32 = x } };
    var res: c.wasmtime_val_t = undefined;
    var trap: ?*c.wasm_trap_t = null;
    if (c.wasmtime_func_call(ctx, &ext.of.func, &vals, args.len, &res, 1, &trap)) |err| {
        c.wasmtime_error_delete(err);
        return error.CompilerFailed;
    }
    if (trap) |t| {
        c.wasm_trap_delete(t);
        return error.CompilerFailed;
    }
    return res.of.i32;
}

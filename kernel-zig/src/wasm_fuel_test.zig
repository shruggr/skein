// Fuel is skein's own rule (wasm_fuel.zig rewrites every module to count its
// own fuel), on wasmtime as under the host's engine. Its numbers are fixed here: a probe
// module's fuel at every host call, at the end, and the exhaustion point for
// every limit, recorded from the run that matched wasmtime v49's own fuel
// (the comparison this test made before wasmtime's counting was turned off).
// A change in any of them changes every recorded `fuel`. And every program the
// kernel's tests run instruments to a valid module.
const std = @import("std");
const engine = @import("engine.zig");
const wasm_fuel = @import("wasm_fuel.zig");

const Probe = struct {
    meter: *engine.Meter,
    reads: std.array_list.Managed(u64),

    fn call(ctx: *anyopaque, index: usize, args: []const i64, _: []u8) engine.Ret {
        const p: *Probe = @ptrCast(@alignCast(ctx));
        if (index == 0) {
            p.reads.append(p.meter.used()) catch return .abort;
            return .{ .value = 0 };
        }
        return .{ .value = args[0] }; // h.arg: the identity (a value the compiler cannot see)
    }
};

const Trace = struct { out: engine.Outcome, reads: []u64, used: u64 };

fn trace(a: std.mem.Allocator, eng: *engine.Engine, bytes: []const u8, entry: []const u8, limit: u64) !Trace {
    var em: []const u8 = "";
    const mod = engine.Module.compile(eng, a, bytes, &eng.compiler.cid, &em) catch |err| {
        std.debug.print("compile: {s}\n", .{em});
        return err;
    };
    mod.entry = entry;
    var meter = engine.Meter.init(limit);
    var p = Probe{ .meter = &meter, .reads = .init(a) };
    const out = try mod.run(eng, &p, Probe.call, &em, a, &meter);
    return .{ .out = out, .reads = p.reads.items, .used = meter.used() };
}

/// The probe's `f`: the fuel read at each host call, and in total.
const F_READS = [_]u64{ 6, 11, 620, 726, 1159, 1769, 1771, 1776, 2025, 2131 };
const F_USED: u64 = 2155;
/// The exhaustion points of `f`: from `limit` on, `reads` host calls are reached
/// (each read clamped to the limit) and the run traps out of fuel having used
/// exactly the limit; from `F_FULL` on it runs to its own end (a signature-mismatch trap: class table_or_indirect_call).
const Exhaust = struct { limit: u64, reads: usize };
const F_EXHAUST = [_]Exhaust{
    .{ .limit = 1, .reads = 0 },     .{ .limit = 4, .reads = 1 },     .{ .limit = 11, .reads = 2 },
    .{ .limit = 615, .reads = 3 },   .{ .limit = 717, .reads = 4 },   .{ .limit = 1151, .reads = 5 },
    .{ .limit = 1761, .reads = 7 },  .{ .limit = 1776, .reads = 8 },  .{ .limit = 2020, .reads = 9 },
    .{ .limit = 2122, .reads = 10 },
};
const F_FULL: u64 = 2145;

test "fuel: the probe's recorded reading at every host call and at the end" {
    var arena = std.heap.ArenaAllocator.init(std.testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    var eng = try engine.Engine.init();
    defer eng.deinit();
    const bytes = try std.Io.Dir.cwd().readFileAlloc(std.testing.io, "test/fuel/probe.wasm", a, .limited(1 << 20));
    const f = try trace(a, &eng, bytes, "f", 1 << 40);
    try std.testing.expect(f.out == .trapped and f.out.trapped == .table_or_indirect_call);
    try std.testing.expectEqualSlices(u64, &F_READS, f.reads);
    try std.testing.expectEqual(F_USED, f.used);
    const t = try trace(a, &eng, bytes, "trap", 1 << 40);
    try std.testing.expect(t.out == .trapped and t.out.trapped == .divide_by_zero);
    try std.testing.expectEqualSlices(u64, &.{ 6, 8 }, t.reads);
    try std.testing.expectEqual(@as(u64, 14), t.used);
}

test "fuel: exhaustion at the recorded point for every limit" {
    var arena = std.heap.ArenaAllocator.init(std.testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    var eng = try engine.Engine.init();
    defer eng.deinit();
    const bytes = try std.Io.Dir.cwd().readFileAlloc(std.testing.io, "test/fuel/probe.wasm", a, .limited(1 << 20));
    var limit: u64 = 1;
    while (limit <= F_USED + 1) : (limit += 1) {
        const got = try trace(a, &eng, bytes, "f", limit);
        var n: usize = 0;
        for (F_EXHAUST) |e| if (limit >= e.limit) {
            n = e.reads;
        };
        var want_reads: [F_READS.len]u64 = undefined;
        for (F_READS[0..n], 0..) |r, i| want_reads[i] = @min(r, limit);
        const full = limit >= F_FULL;
        const ok = got.used == @min(limit, F_USED) and std.mem.eql(u64, want_reads[0..n], got.reads) and
            got.out == .trapped and got.out.trapped == (if (full) engine.Trap.table_or_indirect_call else engine.Trap.out_of_fuel);
        if (!ok) {
            std.debug.print("limit {d}: got {any} {any} {d}\n", .{ limit, got.out, got.reads, got.used });
            return error.TestUnexpectedResult;
        }
    }
}

test "instrumented fuel: the kernel's own test programs instrument to valid modules" {
    var arena = std.heap.ArenaAllocator.init(std.testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    var eng = try engine.Engine.init();
    defer eng.deinit();
    const io = std.testing.io;
    // skein next: no pinned programs (no front door, mail or resolve); the modules here are the
    // kernel's test programs (test/call/*.wasm, test/fuel/probe.wasm).
    var n: usize = 0;
    for ([_][]const u8{ "test/call", "test/fuel" }) |path| {
        var dir = try std.Io.Dir.cwd().openDir(io, path, .{ .iterate = true });
        defer dir.close(io);
        var it = dir.iterate();
        while (try it.next(io)) |e| {
            if (e.kind != .file or !std.mem.endsWith(u8, e.name, ".wasm")) continue;
            const bytes = try dir.readFileAlloc(io, e.name, a, .limited(1 << 30));
            const ins = try wasm_fuel.instrument(a, bytes);
            if (engine.c.wasmtime_module_validate(eng.e, ins.bytes.ptr, ins.bytes.len)) |err| {
                var msg: engine.c.wasm_name_t = undefined;
                engine.c.wasmtime_error_message(err, &msg);
                std.debug.print("{s}: {s}\n", .{ e.name, msg.data[0..msg.size] });
                return error.Invalid;
            }
            n += 1;
        }
    }
    try std.testing.expect(n >= 2);
}

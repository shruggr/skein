// The fuel compiler module (kernel-app fuel stage; fuel_module.zig, built by `zig build fuel`) is
// wasm_fuel.zig and nothing else: run on wasmtime the way a host runs it (fuel_host.zig), its counted
// code is byte for byte what wasm_fuel.instrument makes natively, for every program the kernel's tests
// run; a module it cannot count gets its refusal, a text.
const std = @import("std");
const engine = @import("engine.zig");
const wasm_fuel = @import("wasm_fuel.zig");
const fuel_host = @import("fuel_host.zig");

test "fuel compiler: the module counts every test program byte for byte as wasm_fuel does" {
    var arena = std.heap.ArenaAllocator.init(std.testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    var eng = try engine.Engine.init();
    defer eng.deinit();
    var k = try fuel_host.Compiler.init(std.testing.allocator, eng.e, fuel_host.wasm);
    defer k.deinit(std.testing.allocator);
    const io = std.testing.io;
    var n: usize = 0;
    for ([_][]const u8{ "test/call", "test/fuel" }) |path| {
        var dir = try std.Io.Dir.cwd().openDir(io, path, .{ .iterate = true });
        defer dir.close(io);
        var it = dir.iterate();
        while (try it.next(io)) |e| {
            if (e.kind != .file or !std.mem.endsWith(u8, e.name, ".wasm")) continue;
            const bytes = try dir.readFileAlloc(io, e.name, a, .limited(1 << 30));
            const native = try wasm_fuel.instrument(a, bytes);
            const got = try k.count(a, bytes);
            switch (got) {
                .counted => |c| try std.testing.expectEqualSlices(u8, native.bytes, c),
                .refused => |r| {
                    std.debug.print("{s}: refused: {s}\n", .{ e.name, r });
                    return error.TestUnexpectedResult;
                },
            }
            n += 1;
        }
    }
    try std.testing.expect(n >= 3);
}

test "fuel compiler: a module it cannot count gets the refusal's text" {
    var arena = std.heap.ArenaAllocator.init(std.testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    var eng = try engine.Engine.init();
    defer eng.deinit();
    var k = try fuel_host.Compiler.init(std.testing.allocator, eng.e, fuel_host.wasm);
    defer k.deinit(std.testing.allocator);
    // A tag section (exceptions): refused.
    const tagged = [_]u8{ 0, 0x61, 0x73, 0x6d, 1, 0, 0, 0, 1, 4, 1, 0x60, 0, 0, 13, 3, 1, 0, 0 };
    const r = try k.count(a, &tagged);
    try std.testing.expectEqualStrings("a wasm feature the fuel compiler does not count (exceptions, GC, typed function references, memory64, components)", r.refused);
    // Not wasm at all: malformed.
    const m = try k.count(a, "not wasm");
    try std.testing.expectEqualStrings("malformed module", m.refused);
}

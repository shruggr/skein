// `zig build test`: the unit tests of every module, plus the fixtures the
// TypeScript formats once made (test/fixtures.json: frozen data; its generator left with the TypeScript host).
const std = @import("std");
const cbor = @import("cbor");
const cidm = @import("cid");
const json = @import("json.zig");
const secp = @import("secp");
const syscalls = @import("syscalls.zig");

test {
    _ = cbor;
    _ = cidm;
    _ = json;
    _ = secp;
    _ = syscalls;
    _ = @import("tree.zig");
    _ = @import("bitcoin.zig");
    _ = @import("index_test.zig");
    _ = @import("objects.zig");
    _ = @import("fuel_test.zig");
    _ = @import("wasm_fuel.zig");
    _ = @import("wasm_fuel_test.zig");
    _ = @import("dispatch.zig");
    _ = @import("subscriptions.zig");
    _ = @import("log.zig");
    _ = @import("door.zig");
    _ = @import("runtime_test.zig");
    _ = @import("session.zig");
    _ = @import("authfetch.zig");
    _ = @import("auth.zig");
    _ = @import("grants.zig");
    _ = @import("rocksdb_store.zig");
    _ = @import("store_iface_test.zig");
    _ = @import("host.zig");
    _ = @import("format_test.zig");
    _ = @import("boot_rules.zig");
}

fn fixtures(a: std.mem.Allocator) !std.json.Value {
    const text = try std.Io.Dir.cwd().readFileAlloc(std.testing.io, "test/fixtures.json", a, .limited(1 << 24));
    return (try std.json.parseFromSliceLeaky(std.json.Value, a, text, .{}));
}

fn unhex(a: std.mem.Allocator, h: []const u8) ![]u8 {
    const out = try a.alloc(u8, h.len / 2);
    _ = try std.fmt.hexToBytes(out, h);
    return out;
}

test "dag-cbor: every TS encoding round-trips to the same bytes and CID" {
    var arena = std.heap.ArenaAllocator.init(std.testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    const f = try fixtures(a);
    for (f.object.get("cbor").?.array.items) |c| {
        const bytes = try unhex(a, c.object.get("hex").?.string);
        const v = try cbor.decode(a, bytes);
        const b = try cbor.block(a, v);
        try std.testing.expectEqualSlices(u8, bytes, b.bytes);
        try std.testing.expectEqualStrings(c.object.get("cid").?.string, try cidm.format(a, b.cid));
    }
    for (f.object.get("normalize").?.array.items) |c| {
        const v = try cbor.decode(a, try unhex(a, c.object.get("in").?.string));
        try std.testing.expectEqualSlices(u8, try unhex(a, c.object.get("out").?.string), try cbor.encode(a, v));
    }
    for (f.object.get("reject").?.array.items) |c| {
        try std.testing.expectError(error.Cbor, cbor.decode(a, try unhex(a, c.string)));
    }
}

// The envelope vectors (fixtures.json `envelope`, format2.json `envelope` and
// `tampered`) are checked by src/envelope-vectors.test.ts: the kernel has no
// envelope module (the SDK's lib/message.zig verifies messages).
test "anyone signatures and JCS as in TS" {
    var arena = std.heap.ArenaAllocator.init(std.testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    const f = try fixtures(a);
    for (f.object.get("signatures").?.array.items) |s| {
        const o = s.object;
        const ok = secp.verifyAnyone(o.get("identity").?.string, @intCast(o.get("level").?.integer), o.get("name").?.string, o.get("keyId").?.string, try unhex(a, o.get("data").?.string), try unhex(a, o.get("sig").?.string));
        try std.testing.expectEqual(o.get("ok").?.bool, ok);
    }
    for (f.object.get("jcs").?.array.items) |c| {
        const v = try cbor.decode(a, try unhex(a, c.object.get("hex").?.string));
        var out = std.array_list.Managed(u8).init(a);
        try json.jcs(&out, v);
        try std.testing.expectEqualStrings(c.object.get("jcs").?.string, out.items);
    }
}

test "entropy stream and the fixed CIDs" {
    var arena = std.heap.ArenaAllocator.init(std.testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    const f = try fixtures(a);
    const e = f.object.get("entropy").?.object;
    var r = syscalls.Entropy.seeded("", try cidm.parse(a, e.get("entry").?.string), try cidm.parse(a, e.get("thread").?.string));
    var buf: [100]u8 = undefined;
    r.fill(buf[0..37]);
    r.fill(buf[37..]);
    try std.testing.expectEqualSlices(u8, try unhex(a, e.get("bytes").?.string), &buf);

    const c = f.object.get("cids").?.object;
    try std.testing.expectEqualStrings(c.get("headMain").?.string, try cidm.format(a, try @import("heads.zig").headOrigin(a, "main")));
    try std.testing.expectEqualStrings(c.get("dispatch").?.string, try cidm.format(a, try @import("dispatch.zig").origin(a)));
    try std.testing.expectEqualStrings(c.get("emptyTree").?.string, try cidm.format(a, (try @import("tree.zig").hashTree(a, &.{})).cid));
}

/// A trap case: a module exporting f: () -> () with `body`, optional 1-page memory, optional
/// 1-entry funcref table; `sig` puts a () -> i32 function in the table's entry 0 (for a signature
/// mismatch). web/kernel.test.js builds the same modules (exporting `_start`) for the browser glue.
pub const TrapCase = struct { name: []const u8, body: []const u8, mem: bool = false, table: bool = false, sig: bool = false, want: @import("engine.zig").Trap };

pub const trap_cases = [_]TrapCase{
    .{ .name = "unreachable", .body = &.{0x00}, .want = .unreachable_code },
    .{ .name = "i32.div_s by zero", .body = &.{ 0x41, 1, 0x41, 0, 0x6d, 0x1a }, .want = .divide_by_zero },
    .{ .name = "i32.rem_s by zero", .body = &.{ 0x41, 1, 0x41, 0, 0x6f, 0x1a }, .want = .divide_by_zero },
    .{ .name = "i32.div_s overflow", .body = &.{ 0x41, 0x80, 0x80, 0x80, 0x80, 0x78, 0x41, 0x7f, 0x6d, 0x1a }, .want = .integer_unrepresentable },
    .{ .name = "i32.trunc_f32_s of NaN", .body = &.{ 0x43, 0, 0, 0xc0, 0x7f, 0xa8, 0x1a }, .want = .integer_unrepresentable },
    .{ .name = "i32.trunc_f32_s of 1e10", .body = &.{ 0x43, 0xf9, 0x02, 0x15, 0x50, 0xa8, 0x1a }, .want = .integer_unrepresentable },
    .{ .name = "load out of bounds", .body = &.{ 0x41, 0x7f, 0x28, 2, 0, 0x1a }, .mem = true, .want = .memory_out_of_bounds },
    .{ .name = "memory.fill out of bounds", .body = &.{ 0x41, 0x80, 0x80, 4, 0x41, 0, 0x41, 1, 0xfc, 0x0b, 0 }, .mem = true, .want = .memory_out_of_bounds },
    .{ .name = "call_indirect to a null entry", .body = &.{ 0x41, 0, 0x11, 0, 0 }, .table = true, .want = .table_or_indirect_call },
    .{ .name = "call_indirect past the table", .body = &.{ 0x41, 5, 0x11, 0, 0 }, .table = true, .want = .table_or_indirect_call },
    .{ .name = "call_indirect signature mismatch", .body = &.{ 0x41, 0, 0x11, 0, 0 }, .table = true, .sig = true, .want = .table_or_indirect_call },
    .{ .name = "table.get past the table", .body = &.{ 0x41, 5, 0x25, 0, 0x1a }, .table = true, .want = .table_or_indirect_call },
    .{ .name = "unaligned atomic load", .body = &.{ 0x41, 1, 0xfe, 0x10, 2, 0, 0x1a }, .mem = true, .want = .other },
    .{ .name = "unbounded recursion", .body = &.{ 0x10, 0 }, .want = .stack_overflow },
};

pub fn trapModule(a: std.mem.Allocator, cs: TrapCase, export_name: []const u8) ![]u8 {
    var m = std.array_list.Managed(u8).init(a);
    try m.appendSlice(&.{ 0, 0x61, 0x73, 0x6d, 1, 0, 0, 0 });
    if (cs.sig) try m.appendSlice(&.{ 1, 8, 2, 0x60, 0, 0, 0x60, 0, 1, 0x7f }) // types () -> (), () -> i32
    else try m.appendSlice(&.{ 1, 4, 1, 0x60, 0, 0 }); // type () -> ()
    if (cs.sig) try m.appendSlice(&.{ 3, 3, 2, 0, 1 }) else try m.appendSlice(&.{ 3, 2, 1, 0 });
    if (cs.table) try m.appendSlice(&.{ 4, 4, 1, 0x70, 0, 1 });
    if (cs.mem) try m.appendSlice(&.{ 5, 3, 1, 0, 1 });
    try m.appendSlice(&.{ 7, @intCast(export_name.len + 4), 1, @intCast(export_name.len) });
    try m.appendSlice(export_name);
    try m.appendSlice(&.{ 0, 0 });
    if (cs.sig) try m.appendSlice(&.{ 9, 7, 1, 0, 0x41, 0, 0x0b, 1, 1 }); // entry 0 = function 1
    const code_len: u8 = @intCast(cs.body.len + 2);
    const extra: u8 = if (cs.sig) 5 else 0; // function 1: () -> i32 { i32.const 0 }
    try m.appendSlice(&.{ 10, code_len + 2 + extra, if (cs.sig) 2 else 1, code_len, 0 });
    try m.appendSlice(cs.body);
    try m.append(0x0b);
    if (cs.sig) try m.appendSlice(&.{ 4, 0, 0x41, 0, 0x0b });
    return m.items;
}

test "traps come back in the kernel's classes, one text each (the same on every engine)" {
    const engine = @import("engine.zig");
    var arena = std.heap.ArenaAllocator.init(std.testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    var eng = try engine.Engine.init();
    defer eng.deinit();
    for (trap_cases) |cs| {
        var em: []const u8 = "";
        const mod = engine.Module.compile(&eng, a, try trapModule(a, cs, "f"), &em) catch |err| {
            std.debug.print("{s}: compile: {s}\n", .{ cs.name, em });
            return err;
        };
        mod.entry = "f";
        var dummy: u8 = 0;
        const out = try mod.run(&eng, &dummy, struct {
            fn f(_: *anyopaque, _: usize, _: []const i64, _: []u8) engine.Ret {
                return .{ .value = 0 };
            }
        }.f, &em, a, null);
        if (out != .trapped or out.trapped != cs.want) {
            std.debug.print("{s}: got {any}, want {s}\n", .{ cs.name, out, @tagName(cs.want) });
            return error.TestUnexpectedResult;
        }
    }
    try std.testing.expectEqualStrings("unreachable", engine.Trap.unreachable_code.text());
    try std.testing.expectEqualStrings("memory access out of bounds", engine.Trap.memory_out_of_bounds.text());
    try std.testing.expectEqualStrings("table access or indirect call failed", engine.Trap.table_or_indirect_call.text());
    try std.testing.expectEqualStrings("divide by zero", engine.Trap.divide_by_zero.text());
    try std.testing.expectEqualStrings("integer result unrepresentable", engine.Trap.integer_unrepresentable.text());
    try std.testing.expectEqualStrings("Maximum call stack size exceeded", engine.Trap.stack_overflow.text());
    try std.testing.expectEqualStrings("wasm trap", engine.Trap.other.text());
}

test "trap numbers are the Trap indices (the engine boundary: skein_engine.run answers 16 + it)" {
    const T = @import("engine.zig").Trap;
    const want = [_]struct { T, u8 }{
        .{ .unreachable_code, 0 },      .{ .memory_out_of_bounds, 1 }, .{ .table_or_indirect_call, 2 },
        .{ .divide_by_zero, 3 },        .{ .integer_unrepresentable, 4 }, .{ .stack_overflow, 5 },
        .{ .other, 6 },                 .{ .out_of_fuel, 7 },
    };
    try std.testing.expectEqual(want.len, @typeInfo(T).@"enum".fields.len);
    for (want) |w| try std.testing.expectEqual(w[1], @intFromEnum(w[0]));
}

// ---------------------------------------------------------------- the dispatch table's cases (#115)

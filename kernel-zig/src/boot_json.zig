// JSON text → a dag-cbor value, for the install rules (boot_rules.zig, WP-K6a). The image's
// etc/*.json files, an app's etc/app.json and bin/<name>.json are read here and nowhere else.
//
// The rules (wp/K6a-plan.md section 5), plain where JavaScript's JSON.parse decided by accident:
//   - the text is UTF-8 (refused otherwise; JavaScript replaced bad bytes with U+FFFD);
//   - a `\u` escape that is half a surrogate pair is refused (std.json; JavaScript kept it);
//   - a key twice in one object is refused (JavaScript kept the last one);
//   - a number written with no fraction and no exponent is an INTEGER, exact, within dag-cbor's
//     range -2^64 … 2^64-1 (JavaScript rounded past 2^53); any other number is a float64, refused
//     when it is not finite. The kernel's encoder writes an integral float of magnitude ≤ 2^53 as
//     an integer (cbor.zig), so 1.0 and 1e2 are stored as 1 and 100, as the TypeScript did.
//   - objects become maps (key order is irrelevant: dag-cbor sorts), arrays keep their order.
// Unknown keys are not this file's business: each reader of a file decides (boot_manifest.zig).
const std = @import("std");
const cbor = @import("cbor");
const Value = cbor.Value;

pub const Read = union(enum) { ok: Value, bad: []const u8 };

pub fn read(a: std.mem.Allocator, text: []const u8) error{OutOfMemory}!Read {
    if (!std.unicode.utf8ValidateSlice(text)) return .{ .bad = "not UTF-8" };
    const j = std.json.parseFromSliceLeaky(std.json.Value, a, text, .{}) catch |e| return switch (e) {
        error.OutOfMemory => error.OutOfMemory,
        error.DuplicateField => .{ .bad = "a key twice in one object" },
        else => .{ .bad = try std.fmt.allocPrint(a, "not JSON ({s})", .{@errorName(e)}) },
    };
    var why: []const u8 = "";
    const v = convert(a, j, &why) catch |e| return switch (e) {
        error.OutOfMemory => error.OutOfMemory,
        error.Bad => .{ .bad = why },
    };
    return .{ .ok = v };
}

const min_int: i128 = -(@as(i128, 1) << 64);
const max_int: i128 = std.math.maxInt(u64);

fn convert(a: std.mem.Allocator, j: std.json.Value, why: *[]const u8) error{ OutOfMemory, Bad }!Value {
    switch (j) {
        .null => return .null,
        .bool => |b| return .{ .bool = b },
        .integer => |i| return .{ .int = i },
        .float => |f| return .{ .float = f },
        .number_string => |s| {
            // std.json leaves here an integer past i64, or a float that is not finite.
            if (std.mem.indexOfAny(u8, s, ".eE") != null) {
                why.* = try std.fmt.allocPrint(a, "number {s}: not a finite number", .{s});
                return error.Bad;
            }
            const n = std.fmt.parseInt(i128, s, 10) catch {
                why.* = try std.fmt.allocPrint(a, "number {s}: outside -2^64 … 2^64-1", .{s});
                return error.Bad;
            };
            if (n < min_int or n > max_int) {
                why.* = try std.fmt.allocPrint(a, "number {s}: outside -2^64 … 2^64-1", .{s});
                return error.Bad;
            }
            return .{ .int = n };
        },
        .string => |s| return .{ .string = s },
        .array => |arr| {
            const out = try a.alloc(Value, arr.items.len);
            for (arr.items, out) |x, *o| o.* = try convert(a, x, why);
            return .{ .array = out };
        },
        .object => |o| {
            const out = try a.alloc(cbor.Entry, o.count());
            for (o.keys(), o.values(), out) |k, x, *e| e.* = .{ .key = k, .value = try convert(a, x, why) };
            return .{ .map = out };
        },
    }
}

// ---------------------------------------------------------------- tests

const testing = std.testing;

fn ok(a: std.mem.Allocator, text: []const u8) !Value {
    return switch (try read(a, text)) {
        .ok => |v| v,
        .bad => |b| {
            std.debug.print("unexpected refusal: {s}\n", .{b});
            return error.TestUnexpectedResult;
        },
    };
}

fn refused(a: std.mem.Allocator, text: []const u8, want: []const u8) !void {
    switch (try read(a, text)) {
        .ok => return error.TestUnexpectedResult,
        .bad => |b| if (std.mem.indexOf(u8, b, want) == null) {
            std.debug.print("refusal {s} lacks {s}\n", .{ b, want });
            return error.TestUnexpectedResult;
        },
    }
}

test "boot_json: integers exact, floats float64, integral floats encode as integers" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    try testing.expectEqual(@as(i128, 1), (try ok(a, "1")).int);
    try testing.expectEqual(@as(i128, 18446744073709551615), (try ok(a, "18446744073709551615")).int);
    try testing.expectEqual(@as(i128, -18446744073709551616), (try ok(a, "-18446744073709551616")).int);
    try testing.expectEqual(@as(f64, 1.5), (try ok(a, "1.5")).float);
    // 1.0 and 1e2 are floats here and integers once encoded (the kernel's dag-cbor).
    try testing.expectEqualSlices(u8, try cbor.encode(a, .{ .int = 1 }), try cbor.encode(a, try ok(a, "1.0")));
    try testing.expectEqualSlices(u8, try cbor.encode(a, .{ .int = 100 }), try cbor.encode(a, try ok(a, "1e2")));
    try refused(a, "18446744073709551616", "outside");
    try refused(a, "-18446744073709551617", "outside");
    try refused(a, "1e400", "not a finite number");
}

test "boot_json: a key twice, bad UTF-8, a lone surrogate, a BOM are refused" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    try refused(a, "{\"a\": 1, \"a\": 2}", "a key twice");
    try refused(a, "{\"x\": {\"a\": 1, \"a\": 1}}", "a key twice");
    try refused(a, "\"\xff\"", "not UTF-8");
    try refused(a, "\"\\ud800\"", "not JSON");
    try refused(a, "\xef\xbb\xbf{}", "not JSON");
    const v = try ok(a, "{\"b\": [true, null, \"\\u00e9\"], \"a\": {}}");
    try testing.expectEqualStrings("\xc3\xa9", v.get("b").?.array[2].string);
    try testing.expect(v.get("a").? == .map);
}

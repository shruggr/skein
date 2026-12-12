// The subscriptions a step makes (skein 0.5.2): the in-step kernel calls
//
//   on(name, fn)    the calling app subscribes `fn` (a class of one of its own programs:
//                   "<role>.<class>", or "<class>" for an app with one program; its `start` gets
//                   each fact as a firing) to the facts named `name` exactly
//   off(name, fn)   (0.5.3) the calling app's one subscription of `fn` to `name` ends (the
//                   same two arguments as `on`); its other subscriptions to `name` stay
//
// No manifest entry, no permission, no filters, no prefix, no history: a subscription hears the
// facts that land after it exists. A subscription is a fact the step that made the call stated (in
// its `said`, landing with it; a step that fails states none):
//
//   kernel/on/<the fact name, hex>/<app, hex>/<role, hex>/<fn, hex>    {on: true} | {on: false}
//
// (log.zig onFactName) — stated only when it changes the subscription: an `on` the app already has
// (that name's latest statement, the step's own first, is {on: true}) or an `off` of one it does not
// have states nothing. The subscriptions to a name are one lookup: the names under
// `kernel/on/<the fact name, hex>/`, each name's latest statement, those {on: true}, in the order of
// those statements' versions — the order they were made (a repeat `on` keeps its place; `off` then
// `on` comes last). A fact (the kernel's own `kernel/…` too, design 2e) starts each, the scheduler's one
// path `fireMarks`: the stating step states each started thread's marker; it runs by its own due call.
//
// The step model: `on` always names a class (an empty one is refused); no thread rests on a
// fact's name.
const std = @import("std");
const cbor = @import("cbor");
const storem = @import("store.zig");
const heads = @import("heads.zig");
const logm = @import("log.zig");
const program = @import("program.zig");
const Value = cbor.Value;
const Store = storem.Store;

/// One subscription: the app, its program's role and the function (a class).
pub const Sub = struct { app: []const u8, role: []const u8, func: []const u8 };

/// Whether a subscription's statement says it is on.
fn isOn(a: std.mem.Allocator, s: Store, c: []const u8) !bool {
    const v = (try s.get(a, c)) orelse return error.NotFound;
    return switch (v.get("on") orelse return error.BadIndex) {
        .bool => |b| b,
        else => error.BadIndex,
    };
}

/// A subscription's name, after `kernel/on/<the fact name, hex>/`, read back into its parts.
fn subOf(a: std.mem.Allocator, tail: []const u8) !Sub {
    var parts: [3][]u8 = undefined;
    var it = std.mem.splitScalar(u8, tail, '/');
    for (&parts) |*p| {
        const h = it.next() orelse return error.BadIndex;
        if (h.len % 2 != 0) return error.BadIndex;
        p.* = try a.alloc(u8, h.len / 2);
        _ = std.fmt.hexToBytes(p.*, h) catch return error.BadIndex;
    }
    if (it.next() != null) return error.BadIndex;
    return .{ .app = parts[0], .role = parts[1], .func = parts[2] };
}

/// The subscriptions to `name` exactly: each name under `kernel/on/<name, hex>/` whose latest
/// statement is {on: true} — `pending`, a step's own statements so far, included — in the order of
/// those statements' versions.
pub fn subscribersWith(a: std.mem.Allocator, s: Store, name: []const u8, pending: ?program.Pending) ![]Sub {
    const prefix = try logm.onFactsOf(a, name);
    var out = std.array_list.Managed(Sub).init(a);
    for (try program.eventsRows(a, s, .{ .name = prefix, .prefix = true, .latest = true }, pending)) |r| {
        if (!try isOn(a, s, r.record)) continue;
        try out.append(try subOf(a, r.name[prefix.len..]));
    }
    return out.items;
}

/// An `on` (`on` true) or `off` of the app's `fn` (of its program `role`) for `name`, by a step:
/// stated {on} in the step's `said` when that changes what the subscription's latest statement (the
/// step's own first; none: off) says. Whether it changed.
pub fn set(a: std.mem.Allocator, s: Store, said: *program.Said, name: []const u8, app: []const u8, role: []const u8, func: []const u8, on: bool) !bool {
    const n = try logm.onFactName(a, name, app, role, func);
    const now = if (try program.latestRecord(a, s, n, said.pending())) |c| try isOn(a, s, c) else false;
    if (now == on) return false;
    var m = cbor.MapBuilder.init(a);
    try m.put("on", .{ .bool = on });
    _ = try said.list(n, try s.put(a, m.value()));
    return true;
}

/// The class a call names — "<role>.<class>", or "<class>" when the app's record names one
/// program — as (role, class), or why it is not one (the caller says which call). `programs` is
/// the app record's `programs` map.
pub fn handlerOf(a: std.mem.Allocator, h: []const u8, app: []const u8, programs: ?Value) !union(enum) { ok: struct { role: []const u8, func: []const u8 }, bad: []u8 } {
    const ps = programs orelse return .{ .bad = try std.fmt.allocPrint(a, "app {s} has no record at {s}/app, so no program of it is named", .{ app, app }) };
    if (ps != .map) return .{ .bad = try std.fmt.allocPrint(a, "app {s}'s record names no programs", .{app}) };
    var role: []const u8 = undefined;
    var func: []const u8 = undefined;
    if (std.mem.indexOfScalar(u8, h, '.')) |dot| {
        role = h[0..dot];
        func = h[dot + 1 ..];
    } else {
        if (ps.map.len != 1) return .{ .bad = try std.fmt.allocPrint(a, "\"{s}\": name its program, \"<role>.<class>\" (app {s} has {d} programs)", .{ h, app, ps.map.len }) };
        role = ps.map[0].key;
        func = h;
    }
    if (func.len == 0 or role.len == 0) return .{ .bad = try std.fmt.allocPrint(a, "\"{s}\": want \"<role>.<class>\", or \"<class>\" for an app with one program", .{h}) };
    if (Value.cidOf(ps.get(role)) == null) return .{ .bad = try std.fmt.allocPrint(a, "\"{s}\" is not a program of app {s} (its record at {s}/app)", .{ role, app, app }) };
    return .{ .ok = .{ .role = role, .func = func } };
}

/// The app record at `<app>/app`, or null.
pub fn appRecord(a: std.mem.Allocator, s: Store, app: []const u8) !?Value {
    const head = try std.fmt.allocPrint(a, "{s}/app", .{app});
    if (!heads.isHeadName(head)) return null;
    const root = (try heads.latest(a, s, null, head)) orelse return null;
    const v = s.getOpt(a, root) orelse return null;
    if (!std.mem.eql(u8, Value.str(v.get("kind")) orelse "", "app")) return null;
    return v;
}

/// The app record's `programs` map (`<app>/app`), or null when the app has no record.
pub fn programsOf(a: std.mem.Allocator, s: Store, app: []const u8) !?Value {
    return (try appRecord(a, s, app) orelse return null).get("programs");
}

test "a subscription's name: every part hex, read back whole — a `/`, a dot, a space or a NUL in a part, an empty app; a name not of the shape is error.BadIndex" {
    var arena = std.heap.ArenaAllocator.init(std.testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    try std.testing.expectEqualStrings(
        "kernel/on/6e6578742f70696e67/6c697374656e/6c697374656e/6865617264",
        try logm.onFactName(a, "next/ping", "listen", "listen", "heard"),
    );
    const prefix = try logm.onFactsOf(a, "a/b");
    try std.testing.expectEqualStrings("kernel/on/612f62/", prefix);
    const n = try logm.onFactName(a, "a/b", "", "r/o.l e", "f\x00n/x");
    try std.testing.expect(std.mem.startsWith(u8, n, prefix));
    try std.testing.expectEqualStrings("kernel/on/612f62//722f6f2e6c2065/66006e2f78", n);
    const sub = try subOf(a, n[prefix.len..]);
    try std.testing.expectEqualStrings("", sub.app);
    try std.testing.expectEqualStrings("r/o.l e", sub.role);
    try std.testing.expectEqualStrings("f\x00n/x", sub.func);
    for ([_][]const u8{ "6162/6364", "6162/6364/6566/6768", "616/6364/6566", "zz/6364/6566" }) |bad|
        try std.testing.expectError(error.BadIndex, subOf(a, bad));
}

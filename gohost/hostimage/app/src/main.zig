//! host: the stock host's host-instance app (skein next, design section 8). The host instance is
//! booted as the genesis of a home; create, stop, start and remove are signed requests to it, each a
//! fact the host follows (gohost/host/hosting.go); list and "which instances is this key root of" are
//! requests too, each a recorded thread answering from its facts in one step (a signed client's
//! answer is signed only when a thread handled it). Its storage is facts, no head.
//!
//! The rows (etc/app.json), every one role root (root can change a row's role and grant it):
//!
//!   POST /host/create     check host.creatable  → class create   body {handle, image}
//!   POST /host/stop       check host.stoppable  → class stop     body {handle}
//!   POST /host/start      check host.startable  → class start    body {handle}
//!   POST /host/remove     check host.removable  → class remove   body {handle}
//!   GET  /host/instances                       → class instances
//!   GET  /host/roots/<k>                       → class roots   (k: an identity key, hex)
//!
//! A program of the step model (sk.program): each request's thread is one of six classes, one
//! method `start`, no fields, done with its answer in one step.
//!
//! ONE fact per handle, `host/instance/<handle>`, its latest record the instance's state:
//!
//!   {handle, state: "running" | "stopped" | "removed", image, root, at}
//!
//! `image` the name of one of the host's configured images the create named, `root` the key that
//! signed the create (lower-case hex: the made instance is born with that root), `at` the instance's
//! clock (the step's `now()`). Stop, start and remove carry image and root on. A removed handle is
//! free: a create of it states the fact again.
//!
//! Refused (nothing written): a body not of that shape, a handle the kernel's boot would refuse, the
//! host instance's own handle, a create of the handle `chain` (the handle is the chain instance's:
//! the host makes it), a create of a handle that is not free, a stop, start or remove
//! of a handle that names no instance here. A stop of a stopped instance and a start of a running
//! one write nothing and answer 200.
const std = @import("std");
const cbor = @import("cbor");
const sk = @import("sk");
const dagjson = @import("dagjson");

const Value = cbor.Value;
const Allocator = std.mem.Allocator;
const eql = std.mem.eql;

pub const NAME = "host";
/// The one fact name per handle: this prefix and the handle.
pub const PREFIX = "host/instance/";
/// The row's prefix for "which instances is this key root of".
pub const ROOTS_PATH = "/host/roots/";

/// The chain instance's handle (gohost/host ChainInstance; the kernel honours kernel.reject only
/// there): the host makes it at a home's first start, so no create takes it.
pub const CHAIN = "chain";

pub const RUNNING = "running";
pub const STOPPED = "stopped";
pub const REMOVED = "removed";

pub const Op = enum { create, stop, start, remove };

/// A request's class holds no fields: it is done in its one step.
pub const None = struct {};

/// The program: the six classes, the four checks.
pub const spec = .{
    .classes = .{
        .create = sk.Class(None, .{ .start = classOf(.create) }),
        .stop = sk.Class(None, .{ .start = classOf(.stop) }),
        .start = sk.Class(None, .{ .start = classOf(.start) }),
        .remove = sk.Class(None, .{ .start = classOf(.remove) }),
        .instances = sk.Class(None, .{ .start = listOf(instances) }),
        .roots = sk.Class(None, .{ .start = listOf(roots) }),
    },
    .functions = .{
        .creatable = checkOf(.create),
        .stoppable = checkOf(.stop),
        .startable = checkOf(.start),
        .removable = checkOf(.remove),
    },
};

pub fn main() u8 {
    return sk.program(spec);
}

// ---------------------------------------------------------------- the decision (pure)

/// The kernel's handle rule (kernel-zig boot_rules.zig isHandle): what its boot of the instance takes.
pub fn isHandle(h: []const u8) bool {
    if (h.len == 0) return false;
    for (h) |b| if (!(std.ascii.isAlphanumeric(b) or b == '-' or b == '_' or b == '.')) return false;
    return true;
}

pub const Refuse = struct { status: u16, code: []const u8, reason: []const u8 };

/// What a request asks, read from its body: the handle, and for a create the image.
pub const Ask = struct { handle: []const u8, image: []const u8 = "" };

/// The decision: the fact to state (null: nothing changes), or why not.
pub const Decision = union(enum) { state: ?[]const u8, refused: Refuse };

fn want(op: Op) Refuse {
    return .{ .status = 400, .code = "ERR_INVALID_REQUEST", .reason = if (op == .create) "want a JSON body {handle, image}" else "want a JSON body {handle}" };
}

/// The body read for op.
pub fn parse(a: Allocator, op: Op, body: []const u8) union(enum) { ok: Ask, fail: Refuse } {
    const b = dagjson.decode(a, body) catch return .{ .fail = want(op) };
    if (b != .map) return .{ .fail = want(op) };
    const handle = Value.str(b.get("handle")) orelse return .{ .fail = want(op) };
    if (!isHandle(handle)) return .{ .fail = .{ .status = 400, .code = "ERR_INVALID_REQUEST", .reason = "the handle: letters, digits, '-', '_' and '.', at least one" } };
    if (op != .create) return .{ .ok = .{ .handle = handle } };
    const image = Value.str(b.get("image")) orelse return .{ .fail = want(op) };
    if (image.len == 0) return .{ .fail = want(op) };
    return .{ .ok = .{ .handle = handle, .image = image } };
}

/// op on `ask` over the handle's latest record (`rec`), this instance's own handle `self`: the state
/// to state, none, or the refusal. The check's and the step's.
pub fn decide(op: Op, ask: Ask, self: []const u8, rec: ?Value) Decision {
    if (eql(u8, ask.handle, self)) return .{ .refused = .{ .status = 409, .code = "ERR_HOST_INSTANCE", .reason = "the host instance itself is not created, stopped, started or removed by request" } };
    const now: ?[]const u8 = if (rec) |r| Value.str(r.get("state")) else null;
    const live = now != null and !eql(u8, now.?, REMOVED);
    if (op == .create) {
        if (eql(u8, ask.handle, CHAIN)) return .{ .refused = .{ .status = 409, .code = "ERR_HANDLE_RESERVED", .reason = "the handle is the chain instance's: the host makes it" } };
        if (live) return .{ .refused = .{ .status = 409, .code = "ERR_HANDLE_TAKEN", .reason = "the handle names an instance here" } };
        return .{ .state = RUNNING };
    }
    if (!live) return .{ .refused = .{ .status = 404, .code = "ERR_NO_INSTANCE", .reason = "the handle names no instance here" } };
    return switch (op) {
        .stop => .{ .state = if (eql(u8, now.?, STOPPED)) null else STOPPED },
        .start => .{ .state = if (eql(u8, now.?, RUNNING)) null else RUNNING },
        .remove => .{ .state = REMOVED },
        .create => unreachable,
    };
}

/// The fact op states: {event, handle, state, image, root, at}. A create's image and root are its
/// own (root: the signer, hex); the others carry the latest record's on.
pub fn factOf(a: Allocator, ask: Ask, state: []const u8, rec: ?Value, signer: []const u8, when: i128) !Value {
    var m = cbor.MapBuilder.init(a);
    try m.put("event", cbor.string(try std.mem.concat(a, u8, &.{ PREFIX, ask.handle })));
    try m.put("handle", cbor.string(ask.handle));
    try m.put("state", cbor.string(state));
    if (ask.image.len > 0) {
        try m.put("image", cbor.string(ask.image));
        try m.put("root", cbor.string(try std.fmt.allocPrint(a, "{x}", .{signer})));
    } else {
        const r = rec.?;
        try m.put("image", r.get("image") orelse Value.null);
        try m.put("root", r.get("root") orelse Value.null);
    }
    try m.put("at", cbor.int(when));
    return m.value();
}

// ---------------------------------------------------------------- facts

/// The latest record of `host/instance/<handle>`, or null (`c` a context: a check or a step).
fn latest(c: anytype, handle: []const u8) !?Value {
    const a = c.a;
    var q = cbor.MapBuilder.init(a);
    try q.put("name", cbor.string(try std.mem.concat(a, u8, &.{ PREFIX, handle })));
    try q.put("latest", .{ .bool = true });
    const rows = try c.facts(q.value());
    if (rows != .array or rows.array.len == 0) return null;
    return rows.array[rows.array.len - 1].get("record");
}

/// Every handle's latest record (`r` a step).
fn all(r: *sk.Step) ![]const Value {
    const a = r.a;
    var q = cbor.MapBuilder.init(a);
    try q.put("prefix", cbor.string(PREFIX));
    try q.put("latest", .{ .bool = true });
    const rows = try r.facts(q.value());
    var out: std.ArrayList(Value) = .empty;
    if (rows == .array) for (rows.array) |row| if (row.get("record")) |rec| try out.append(a, rec);
    return out.items;
}

// ---------------------------------------------------------------- the checks

/// The check of op: a POST whose body asks what decide allows over the committed view.
fn checkOf(comptime op: Op) fn (*sk.Check, sk.CheckInput) anyerror!sk.Verdict {
    return struct {
        fn f(c: *sk.Check, in: sk.CheckInput) anyerror!sk.Verdict {
            if (!eql(u8, in.method, "POST")) return .{ .refuse = .{ .status = 405, .code = "ERR_METHOD", .reason = "POST" } };
            const ask = switch (parse(c.a, op, in.body)) {
                .ok => |x| x,
                .fail => |r| return .{ .refuse = .{ .status = r.status, .code = r.code, .reason = r.reason } },
            };
            return switch (decide(op, ask, (try c.context()).self.handle, try latest(c, ask.handle))) {
                .state => .{ .pass = null },
                .refused => |r| .{ .refuse = .{ .status = r.status, .code = r.code, .reason = r.reason } },
            };
        }
    }.f;
}

// ---------------------------------------------------------------- the classes

/// The class of op: its one method, `start`, over the request — the fact it states, done with the answer.
fn classOf(comptime op: Op) fn (*None, sk.Arrival, *sk.Step) anyerror!sk.Next {
    return struct {
        fn f(_: *None, arr: sk.Arrival, s: *sk.Step) anyerror!sk.Next {
            const req = switch (arr.kind) {
                .request => |r| r,
                else => return sk.report("host: a request's class starts on a request"),
            };
            return s.done(try step(s, op, req, s.now()));
        }
    }.f;
}

/// op on the request: the answer, the fact stated when the state changes.
fn step(s: *sk.Step, op: Op, req: sk.Request, at: i64) !Value {
    const a = s.a;
    const ask = switch (parse(a, op, req.body)) {
        .ok => |x| x,
        .fail => |r| return errorAnswer(a, r),
    };
    const rec = try latest(s, ask.handle);
    const state = switch (decide(op, ask, (try s.context()).self.handle, rec)) {
        .state => |x| x,
        // The check passed over the committed view; the tip moved (another request of the handle).
        .refused => |r| return errorAnswer(a, r),
    };
    var body = cbor.MapBuilder.init(a);
    try body.put("handle", cbor.string(ask.handle));
    if (state) |st| {
        const signer = (req.sender orelse return sk.report("host: the request names no sender")).key;
        _ = try s.state(try factOf(a, ask, st, rec, &signer, at));
        try body.put("state", cbor.string(st));
    } else {
        try body.put("state", rec.?.get("state") orelse Value.null);
    }
    return jsonAnswer(a, 200, body.value());
}

// ---------------------------------------------------------------- the lists

/// The class of a list: its one method, `start`, over the request — done with the list's answer;
/// nothing stated.
fn listOf(comptime f: fn (*sk.Step, sk.Request) anyerror!Value) fn (*None, sk.Arrival, *sk.Step) anyerror!sk.Next {
    return struct {
        fn g(_: *None, arr: sk.Arrival, s: *sk.Step) anyerror!sk.Next {
            const req = switch (arr.kind) {
                .request => |r| r,
                else => return sk.report("host: a list's class starts on a request"),
            };
            return s.done(try f(s, req));
        }
    }.g;
}

/// The entry of a list: {handle, state, image, root, at}.
fn entry(a: Allocator, rec: Value) !Value {
    var m = cbor.MapBuilder.init(a);
    for ([_][]const u8{ "handle", "state", "image", "root", "at" }) |k| try m.put(k, rec.get(k) orelse Value.null);
    return m.value();
}

fn byHandle(_: void, x: Value, y: Value) bool {
    return std.mem.order(u8, Value.str(x.get("handle")) orelse "", Value.str(y.get("handle")) orelse "") == .lt;
}

/// The instances not removed, sorted by handle; with `key`, only those whose root is it.
pub fn pick(a: Allocator, recs: []const Value, key: ?[]const u8) ![]Value {
    var out: std.ArrayList(Value) = .empty;
    for (recs) |r| {
        if (eql(u8, Value.str(r.get("state")) orelse REMOVED, REMOVED)) continue;
        if (key) |k| if (!std.ascii.eqlIgnoreCase(Value.str(r.get("root")) orelse "", k)) continue;
        try out.append(a, try entry(a, r));
    }
    std.mem.sort(Value, out.items, {}, byHandle);
    return out.items;
}

fn instances(r: *sk.Step, _: sk.Request) anyerror!Value {
    const a = r.a;
    var m = cbor.MapBuilder.init(a);
    try m.put("instances", .{ .array = try pick(a, try all(r), null) });
    return jsonAnswer(a, 200, m.value());
}

fn roots(r: *sk.Step, req: sk.Request) anyerror!Value {
    const a = r.a;
    const path = req.path;
    const key = if (std.mem.startsWith(u8, path, ROOTS_PATH)) path[ROOTS_PATH.len..] else "";
    if (key.len != 66 or sk.unhex(a, key) == null) return errorAnswer(a, .{ .status = 400, .code = "ERR_INVALID_REQUEST", .reason = "GET /host/roots/<identity key, 66 hex digits>" });
    var m = cbor.MapBuilder.init(a);
    try m.put("key", cbor.string(key));
    try m.put("instances", .{ .array = try pick(a, try all(r), key) });
    return jsonAnswer(a, 200, m.value());
}

// ---------------------------------------------------------------- answers

/// A step's answer: `{status, type, body}`, the body JSON.
pub fn jsonAnswer(a: Allocator, status: u16, v: Value) !Value {
    var m = cbor.MapBuilder.init(a);
    try m.put("status", cbor.int(status));
    try m.put("type", cbor.string("application/json"));
    try m.put("body", .{ .bytes = try dagjson.encode(a, v) });
    return m.value();
}

/// A refusal as an answer: `{status: "error", code, description}` (the host's shape for a check's).
fn errorAnswer(a: Allocator, r: Refuse) !Value {
    var m = cbor.MapBuilder.init(a);
    try m.put("status", cbor.string("error"));
    try m.put("code", cbor.string(r.code));
    try m.put("description", cbor.string(r.reason));
    return jsonAnswer(a, r.status, m.value());
}

// ---------------------------------------------------------------- tests

const testing = std.testing;

fn mkRec(a: Allocator, state: []const u8, root: []const u8) !Value {
    var m = cbor.MapBuilder.init(a);
    try m.put("handle", cbor.string("ts"));
    try m.put("state", cbor.string(state));
    try m.put("image", cbor.string("txstatus"));
    try m.put("root", cbor.string(root));
    try m.put("at", cbor.int(1));
    return m.value();
}

fn refusedCode(d: Decision) []const u8 {
    return switch (d) {
        .refused => |r| r.code,
        .state => "",
    };
}

test "parse: the bodies" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    try testing.expectEqualStrings("ts", parse(a, .create, "{\"handle\":\"ts\",\"image\":\"txstatus\"}").ok.handle);
    try testing.expectEqualStrings("txstatus", parse(a, .create, "{\"handle\":\"ts\",\"image\":\"txstatus\"}").ok.image);
    try testing.expectEqualStrings("ERR_INVALID_REQUEST", parse(a, .create, "{\"handle\":\"ts\"}").fail.code);
    try testing.expectEqualStrings("ERR_INVALID_REQUEST", parse(a, .create, "{\"handle\":\"t s\",\"image\":\"x\"}").fail.code);
    try testing.expectEqualStrings("ERR_INVALID_REQUEST", parse(a, .stop, "not json").fail.code);
    try testing.expectEqualStrings("ts", parse(a, .stop, "{\"handle\":\"ts\"}").ok.handle);
    try testing.expect(isHandle("a.b-c_D9") and !isHandle("") and !isHandle("a/b"));
}

test "decide: create, stop, start, remove over the latest record" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    const k = "02" ++ "ab" ** 32;
    const ask: Ask = .{ .handle = "ts", .image = "txstatus" };
    try testing.expectEqualStrings(RUNNING, decide(.create, ask, "host", null).state.?);
    try testing.expectEqualStrings(RUNNING, decide(.create, ask, "host", try mkRec(a, REMOVED, k)).state.?);
    try testing.expectEqualStrings("ERR_HANDLE_TAKEN", refusedCode(decide(.create, ask, "host", try mkRec(a, STOPPED, k))));
    try testing.expectEqualStrings("ERR_HOST_INSTANCE", refusedCode(decide(.create, .{ .handle = "host", .image = "x" }, "host", null)));
    const h: Ask = .{ .handle = "ts" };
    try testing.expectEqualStrings(STOPPED, decide(.stop, h, "host", try mkRec(a, RUNNING, k)).state.?);
    try testing.expect(decide(.stop, h, "host", try mkRec(a, STOPPED, k)).state == null);
    try testing.expectEqualStrings(RUNNING, decide(.start, h, "host", try mkRec(a, STOPPED, k)).state.?);
    try testing.expect(decide(.start, h, "host", try mkRec(a, RUNNING, k)).state == null);
    try testing.expectEqualStrings(REMOVED, decide(.remove, h, "host", try mkRec(a, STOPPED, k)).state.?);
    try testing.expectEqualStrings("ERR_NO_INSTANCE", refusedCode(decide(.stop, h, "host", null)));
    try testing.expectEqualStrings("ERR_NO_INSTANCE", refusedCode(decide(.remove, h, "host", try mkRec(a, REMOVED, k))));
    try testing.expectEqualStrings("ERR_HOST_INSTANCE", refusedCode(decide(.remove, .{ .handle = "host" }, "host", null)));
    // `chain` is the chain instance's handle, the host's to make: no create takes it, whatever its record says.
    const c: Ask = .{ .handle = CHAIN, .image = "txstatus" };
    try testing.expectEqualStrings("ERR_HANDLE_RESERVED", refusedCode(decide(.create, c, "host", null)));
    try testing.expectEqualStrings("ERR_HANDLE_RESERVED", refusedCode(decide(.create, c, "host", try mkRec(a, REMOVED, k))));
    try testing.expectEqualStrings("ERR_HANDLE_RESERVED", refusedCode(decide(.create, c, "host", try mkRec(a, RUNNING, k))));
    // One made before this rule is still stopped and removed by request.
    try testing.expectEqualStrings(STOPPED, decide(.stop, .{ .handle = CHAIN }, "host", try mkRec(a, RUNNING, k)).state.?);
    try testing.expectEqualStrings(REMOVED, decide(.remove, .{ .handle = CHAIN }, "host", try mkRec(a, STOPPED, k)).state.?);
}

test "factOf: a create's root is the signer; a stop carries image and root on" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    const signer = [_]u8{0x02} ++ [_]u8{0xab} ** 32;
    const c = try factOf(a, .{ .handle = "ts", .image = "txstatus" }, RUNNING, null, &signer, 5);
    try testing.expectEqualStrings("host/instance/ts", Value.str(c.get("event")).?);
    try testing.expectEqualStrings("02" ++ "ab" ** 32, Value.str(c.get("root")).?);
    try testing.expectEqualStrings("txstatus", Value.str(c.get("image")).?);
    const other = [_]u8{0x03} ++ [_]u8{0xcd} ** 32;
    const s = try factOf(a, .{ .handle = "ts" }, STOPPED, try mkRec(a, RUNNING, "02" ++ "ab" ** 32), &other, 6);
    try testing.expect(s.get("request") == null);
    try testing.expectEqualStrings("02" ++ "ab" ** 32, Value.str(s.get("root")).?);
    try testing.expectEqualStrings(STOPPED, Value.str(s.get("state")).?);
}

test "pick: the list leaves removed out; roots by key" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    const k1 = "02" ++ "ab" ** 32;
    const k2 = "03" ++ "cd" ** 32;
    const recs = [_]Value{ try mkRec(a, RUNNING, k1), try mkRec(a, REMOVED, k1), try mkRec(a, STOPPED, k2) };
    try testing.expectEqual(@as(usize, 2), (try pick(a, &recs, null)).len);
    try testing.expectEqual(@as(usize, 1), (try pick(a, &recs, k1)).len);
    try testing.expectEqual(@as(usize, 0), (try pick(a, &recs, "02" ++ "00" ** 32)).len);
}

test "the manifest names the six rows and every function" {
    const text = @import("app_json").text;
    for ([_][]const u8{ "/host/create", "/host/stop", "/host/start", "/host/remove", "/host/instances", "/host/roots/" }) |p|
        try testing.expect(std.mem.indexOf(u8, text, p) != null);
    inline for (.{ spec.classes, spec.functions }) |group|
        inline for (@typeInfo(@TypeOf(group)).@"struct".fields) |f| try testing.expect(std.mem.indexOf(u8, text, "\"host." ++ f.name ++ "\"") != null);
}

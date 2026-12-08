//! host: the stock host's host-instance app (skein next, design section 8). The host instance is
//! booted as the genesis of a home; create, stop, start and remove are signed requests to it, each a
//! fact the host follows (gohost/host/hosting.go); list and "which instances is this key root of" are
//! reads of its facts. Its storage is facts, no head.
//!
//! The rows (etc/app.json), every one role root (root can change a row's role and grant it):
//!
//!   POST /host/create     check host.creatable  → step create   body {handle, image}
//!   POST /host/stop       check host.stoppable  → step stop     body {handle}
//!   POST /host/start      check host.startable  → step start    body {handle}
//!   POST /host/remove     check host.removable  → step remove   body {handle}
//!   GET  /host/instances  read host.instances
//!   GET  /host/roots/<k>  read host.roots       (k: an identity key, hex)
//!
//! ONE fact per handle, `host/instance/<handle>`, its latest record the instance's state:
//!
//!   {handle, state: "running" | "stopped" | "removed", image, root, at, request}
//!
//! `image` the name of one of the host's configured images the create named, `root` the key that
//! signed the create (lower-case hex: the made instance is born with that root), `at` the instance's
//! clock, `request` the request's CID. Stop, start and remove carry image and root on. A removed
//! handle is free: a create of it states the fact again.
//!
//! Refused (nothing written): a body not of that shape, a handle the kernel's boot would refuse, the
//! host instance's own handle, a create of the handle `chain` (as a source that name is the chain's
//! own records, never an instance), a create of a handle that is not free, a stop, start or remove
//! of a handle that names no instance here. A stop of a stopped instance and a start of a running
//! one write nothing and answer 200.
const std = @import("std");
const cbor = @import("cbor");
const sk = @import("sk");
const check = @import("check");
const dagjson = @import("dagjson");

const Value = cbor.Value;
const Allocator = std.mem.Allocator;
const eql = std.mem.eql;

pub const NAME = "host";
/// The one fact name per handle: this prefix and the handle.
pub const PREFIX = "host/instance/";
/// The read row's prefix for "which instances is this key root of".
pub const ROOTS_PATH = "/host/roots/";

/// The source name of the chain's own records (gohost/store ChainSource). A read that names it is
/// held against the chain's records, so an instance of that handle could never commit over a read of
/// its own state, and no other instance could read it: no create takes it.
pub const CHAIN = "chain";

pub const RUNNING = "running";
pub const STOPPED = "stopped";
pub const REMOVED = "removed";

pub fn main() u8 {
    return sk.main(NAME, run);
}

fn run(a: Allocator) !void {
    const in = try sk.input(a);
    const f = route(in) orelse return sk.report("host: no such function for this input");
    switch (f) {
        .create, .stop, .start, .remove => return step(a, in, f),
        .creatable, .stoppable, .startable, .removable => return sk.answer(a, try checkOp(a, in, f)),
        .instances => return sk.answer(a, try instances(a)),
        .roots => return sk.answer(a, try roots(a, try callArg(a, in))),
    }
}

fn callArg(a: Allocator, in: Value) !Value {
    return cbor.decode(a, Value.bytesOf(in.get("arg")) orelse "") catch sk.report("the argument is not dag-cbor");
}

// ---------------------------------------------------------------- routing

pub const Fn = enum { create, stop, start, remove, creatable, stoppable, startable, removable, instances, roots };

pub const Op = enum { create, stop, start, remove };

fn opOf(f: Fn) Op {
    return switch (f) {
        .create, .creatable => .create,
        .stop, .stoppable => .stop,
        .start, .startable => .start,
        .remove, .removable => .remove,
        else => unreachable,
    };
}

/// Which function an input is, only the way the kernel runs it. Null: anything else.
pub fn route(in: Value) ?Fn {
    const kind = Value.str(in.get("kind")) orelse return null;
    if (eql(u8, kind, "step")) {
        const args = in.get("args") orelse return null;
        const f = Value.str(args.get("fn")) orelse return null;
        inline for (.{ Fn.create, Fn.stop, Fn.start, Fn.remove }) |x| if (eql(u8, f, @tagName(x))) return x;
        return null;
    }
    if (eql(u8, kind, "call")) {
        const f = Value.str(in.get("fn")) orelse return null;
        if (check.isCheck(in)) {
            inline for (.{ Fn.creatable, Fn.stoppable, Fn.startable, Fn.removable }) |x| if (eql(u8, f, @tagName(x))) return x;
            return null;
        }
        inline for (.{ Fn.instances, Fn.roots }) |x| if (eql(u8, f, @tagName(x))) return x;
    }
    return null;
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
        if (eql(u8, ask.handle, CHAIN)) return .{ .refused = .{ .status = 409, .code = "ERR_HANDLE_RESERVED", .reason = "the handle names the chain's own records; no instance takes it" } };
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

/// The fact op states: {event, handle, state, image, root, at, request}. A create's image and root
/// are its own (root: the signer, hex); the others carry the latest record's on.
pub fn factOf(a: Allocator, ask: Ask, state: []const u8, rec: ?Value, signer: []const u8, when: i128, request: []const u8) !Value {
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
    try m.put("request", cbor.cidv(request));
    return m.value();
}

// ---------------------------------------------------------------- facts

/// The latest record of `host/instance/<handle>`, or null.
fn latest(a: Allocator, handle: []const u8) !?Value {
    var q = cbor.MapBuilder.init(a);
    try q.put("name", cbor.string(try std.mem.concat(a, u8, &.{ PREFIX, handle })));
    try q.put("latest", .{ .bool = true });
    const rows = try sk.events(a, q.value());
    if (rows != .array or rows.array.len == 0) return null;
    return rows.array[rows.array.len - 1].get("record");
}

/// Every handle's latest record.
fn all(a: Allocator) ![]const Value {
    var q = cbor.MapBuilder.init(a);
    try q.put("prefix", cbor.string(PREFIX));
    try q.put("latest", .{ .bool = true });
    const rows = try sk.events(a, q.value());
    var out: std.ArrayList(Value) = .empty;
    if (rows == .array) for (rows.array) |r| if (r.get("record")) |rec| try out.append(a, rec);
    return out.items;
}

fn selfHandle(in: Value) []const u8 {
    const s = in.get("self") orelse return "";
    return Value.str(s.get("handle")) orelse "";
}

// ---------------------------------------------------------------- the check

fn checkOp(a: Allocator, in: Value, f: Fn) !Value {
    const op = opOf(f);
    const arg = try callArg(a, in);
    if (!eql(u8, Value.str(arg.get("method")) orelse "", "POST")) return check.reject(a, 405, "ERR_METHOD", "POST");
    const ask = switch (parse(a, op, Value.bytesOf(arg.get("body")) orelse "")) {
        .ok => |x| x,
        .fail => |r| return check.reject(a, r.status, r.code, r.reason),
    };
    return switch (decide(op, ask, selfHandle(in), try latest(a, ask.handle))) {
        .state => check.pass(a, .{}),
        .refused => |r| check.reject(a, r.status, r.code, r.reason),
    };
}

// ---------------------------------------------------------------- the step

fn step(a: Allocator, in: Value, f: Fn) !void {
    const op = opOf(f);
    const args = in.get("args") orelse return sk.report("no args");
    const request = Value.cidOf(args.get("request")) orelse return sk.report("the step names no request");
    const ask = switch (parse(a, op, Value.bytesOf(args.get("body")) orelse "")) {
        .ok => |x| x,
        .fail => |r| return sk.answer(a, try errorAnswer(a, r)),
    };
    const rec = try latest(a, ask.handle);
    const state = switch (decide(op, ask, selfHandle(in), rec)) {
        .state => |s| s,
        // The check passed over the committed view; the tip moved (another request of the handle).
        .refused => |r| return sk.answer(a, try errorAnswer(a, r)),
    };
    var body = cbor.MapBuilder.init(a);
    try body.put("handle", cbor.string(ask.handle));
    if (state) |s| {
        const signer = Value.bytesOf(args.get("caller")) orelse return sk.report("the step names no caller");
        _ = try sk.emitEvent(a, try factOf(a, ask, s, rec, signer, Value.intOf(in.get("at")) orelse 0, request));
        try body.put("state", cbor.string(s));
    } else {
        try body.put("state", rec.?.get("state") orelse Value.null);
    }
    return sk.answer(a, try jsonAnswer(a, 200, body.value()));
}

// ---------------------------------------------------------------- the reads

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

fn instances(a: Allocator) !Value {
    var m = cbor.MapBuilder.init(a);
    try m.put("instances", .{ .array = try pick(a, try all(a), null) });
    return jsonAnswer(a, 200, m.value());
}

fn roots(a: Allocator, arg: Value) !Value {
    const path = Value.str(arg.get("path")) orelse "";
    const key = if (std.mem.startsWith(u8, path, ROOTS_PATH)) path[ROOTS_PATH.len..] else "";
    if (key.len != 66 or sk.unhex(a, key) == null) return errorAnswer(a, .{ .status = 400, .code = "ERR_INVALID_REQUEST", .reason = "GET /host/roots/<identity key, 66 hex digits>" });
    var m = cbor.MapBuilder.init(a);
    try m.put("key", cbor.string(key));
    try m.put("instances", .{ .array = try pick(a, try all(a), key) });
    return jsonAnswer(a, 200, m.value());
}

// ---------------------------------------------------------------- answers

/// A read's or a step's answer: `{status, type, body}`, the body JSON.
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
    // `chain` is the chain's own records as a source: no create takes it, whatever its record says.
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
    const req = [_]u8{ 0x01, 0x71, 0x12, 0x20 } ++ [_]u8{0} ** 32;
    const c = try factOf(a, .{ .handle = "ts", .image = "txstatus" }, RUNNING, null, &signer, 5, &req);
    try testing.expectEqualStrings("host/instance/ts", Value.str(c.get("event")).?);
    try testing.expectEqualStrings("02" ++ "ab" ** 32, Value.str(c.get("root")).?);
    try testing.expectEqualStrings("txstatus", Value.str(c.get("image")).?);
    const other = [_]u8{0x03} ++ [_]u8{0xcd} ** 32;
    const s = try factOf(a, .{ .handle = "ts" }, STOPPED, try mkRec(a, RUNNING, "02" ++ "ab" ** 32), &other, 6, &req);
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
    inline for (@typeInfo(Fn).@"enum".fields) |f| try testing.expect(std.mem.indexOf(u8, text, "\"host." ++ f.name ++ "\"") != null);
}

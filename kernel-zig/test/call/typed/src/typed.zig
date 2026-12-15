//! The fixture app `typed` (request types by hash): rows that name types, a check and a handler that
//! take the type's object (`sk.CheckInputOf(sk.Value)`, `sk.ArrivalOf(sk.Value)`), and a row that names
//! none. Built by `zig build bin` into bin/typed.wasm (committed); the kernel's test boots this folder
//! (src/runtime_test.zig, "typed").
//!
//!   sees   a typed row's check: passes {object: <its body, the object>, ids: <how many>}; a body
//!          whose object holds a part "no": refused 403 ERR_NO
//!   take   a typed row's handler: states `typed/part` with the first id it was handed (stateId),
//!          subscribes its class `heard` to `typed/note` (on), states the typed fact `typed/note`
//!          (the type `split` on "x,y"), reads it back, reads its
//!          thread's first step (the admitting step, as an app reads it); answers 200 dag-cbor {object,
//!          ids, seen: <what sees passed>, note: <the note's row record>, note_ids, note_id: <its
//!          stored form's ID>, walked: <the admitting step's request body>}
//!   heard  each `typed/note` that lands after a `take` (a firing of a typed fact): states
//!          `typed/heard` {record: <the firing's record, the type's object>, id: <the firing's id>}
//!   plain  an untyped row's check and handler: the body as bytes; answers {body}
//!   standard a check turning the request away with the SDK's standard error (`.refuse`): 422, the
//!          body as the reason, the `x-code` header (if any) as the code
//!   own    a check answering the request itself (`.response`): 200 application/json, x-check: 1,
//!          {"outputs":[]}
//!   keep   a door (doors): keeps of the request's headers only the one its row's `keep` names,
//!          proves no sender
//!   heads  a check and a handler that answer the headers they were handed ({headers: {name:
//!          value}}; the check passes them)
//!   page   a read: answers 304 when the request's if-none-match is "\"v1\"", else 200 with etag
//!          "\"v1\"" (a page file's read, as skein-sdk files.serve answers it)
const std = @import("std");
const cbor = @import("cbor");
const sk = @import("sk");
const cid = @import("cid");
const Value = cbor.Value;

const None = struct {};

/// The type `split`'s name (bin/split.wasm's raw CID), as the program states a typed fact with it:
/// the same text etc/app.json names, parsed.
const split_text = "bafkreidt7o5f2mvygji4y5vxnrjmrpn6uf3uct4xaivrmkpqx2r7wali24";

pub fn main() u8 {
    return sk.program(.{
        .classes = .{ .take = sk.Class(None, .{ .start = take }), .plain = sk.Class(None, .{ .start = plainTake }), .heard = sk.Class(None, .{ .start = heard }), .heads = sk.Class(None, .{ .start = headsTake }) },
        .checks = .{ .sees = sees, .plain = plainSees, .heads = headsSees, .standard = standard, .own = own },
        .reads = .{ .page = page },
        .doors = .{ .keep = keep },
    });
}

fn sees(c: *sk.Check, in: sk.CheckInputOf(Value)) anyerror!sk.Verdict {
    if (in.body.get("parts")) |ps| if (ps == .array) for (ps.array) |p| if (std.mem.eql(u8, Value.str(p) orelse "", "no"))
        return .{ .refuse = .{ .status = 403, .code = "ERR_NO", .reason = "a part says no" } };
    var m = cbor.MapBuilder.init(c.a);
    try m.put("object", in.body);
    try m.put("ids", cbor.int(@as(i64, @intCast(in.ids.len))));
    return .{ .pass = m.value() };
}

fn idsValue(a: std.mem.Allocator, ids: []const sk.Id) !Value {
    const out = try a.alloc(Value, ids.len);
    for (ids, out) |*x, *o| o.* = cbor.cidv(x.cid());
    return .{ .array = out };
}

fn take(_: *None, arr: sk.ArrivalOf(Value), s: *sk.Step) anyerror!sk.Next {
    const req = arr.kind.request;
    var body = cbor.MapBuilder.init(s.a);
    try body.put("object", req.body);
    try body.put("ids", try idsValue(s.a, req.ids));
    try body.put("seen", req.passed[0] orelse .null);
    if (req.ids.len > 0) try s.stateId("typed/part", req.ids[0]);
    try sk.on("typed/note", "heard");
    // A typed fact: stated, then read back as the type's object.
    const split = try cid.parse(s.a, split_text);
    const note = try s.stateTyped("typed/note", split, "x,y");
    try body.put("note_id", cbor.cidv(note.cid()));
    var q = cbor.MapBuilder.init(s.a);
    try q.put("name", cbor.string("typed/note"));
    const rows = try s.facts(q.value());
    const last = rows.array[rows.array.len - 1];
    try body.put("note", last.get("record") orelse .null);
    try body.put("note_ids", last.get("ids") orelse .null);
    // The admitting step as an app reads it: its arrival's request, hydrated.
    const ctx = try s.contextAs(Value);
    const first = try s.facts(try sk.threadQuery(s.a, ctx.thread.?));
    const st = try sk.stepRecordAs(Value, s.a, first.array[0].get("record").?);
    try body.put("walked", st.arrival.request.body);
    try body.put("walked_ids", try idsValue(s.a, st.arrival.request.ids));
    var m = cbor.MapBuilder.init(s.a);
    try m.put("status", cbor.int(200));
    try m.put("type", cbor.string("application/cbor"));
    try m.put("body", .{ .bytes = try cbor.encode(s.a, body.value()) });
    return s.done(m.value());
}

/// A typed fact's firing: its record as handed (the type's object), and its id.
fn heard(_: *None, arr: sk.ArrivalOf(Value), s: *sk.Step) anyerror!sk.Next {
    const f = arr.kind.firing;
    var m = cbor.MapBuilder.init(s.a);
    try m.put("event", cbor.string("typed/heard"));
    try m.put("record", f.record);
    try m.put("id", if (f.id) |*x| cbor.cidv(x.cid()) else .null);
    _ = try s.state(m.value());
    return s.done(Value.null);
}

/// The check `standard`: the SDK's standard error (`.refuse`), status 422, the request's body as the
/// reason and its `x-code` header, if any, as the code.
fn standard(_: *sk.Check, in: sk.CheckInput) anyerror!sk.Verdict {
    return .{ .refuse = .{ .status = 422, .code = sk.header(in.headers, "x-code"), .reason = in.body } };
}

/// The check `own`: answers the request itself (`.response`): 200, application/json, the header
/// x-check: 1, the body {"outputs":[]}.
fn own(c: *sk.Check, _: sk.CheckInput) anyerror!sk.Verdict {
    var h = cbor.MapBuilder.init(c.a);
    try h.put("x-check", cbor.string("1"));
    var m = cbor.MapBuilder.init(c.a);
    try m.put("status", cbor.int(200));
    try m.put("type", cbor.string("application/json"));
    try m.put("headers", h.value());
    try m.put("body", .{ .bytes = "{\"outputs\":[]}" });
    return .{ .response = m.value() };
}

fn plainSees(_: *sk.Check, in: sk.CheckInput) anyerror!sk.Verdict {
    return .{ .pass = .{ .bytes = in.body } };
}

fn plainTake(_: *None, arr: sk.Arrival, s: *sk.Step) anyerror!sk.Next {
    const req = arr.kind.request;
    var body = cbor.MapBuilder.init(s.a);
    try body.put("body", .{ .bytes = req.body });
    try body.put("ids", cbor.int(@as(i64, @intCast(req.ids.len))));
    var m = cbor.MapBuilder.init(s.a);
    try m.put("status", cbor.int(200));
    try m.put("type", cbor.string("application/cbor"));
    try m.put("body", .{ .bytes = try cbor.encode(s.a, body.value()) });
    return s.done(m.value());
}

/// The door `keep`: the request with only the header its row's `keep` names (if it came), no sender.
fn keep(d: *sk.Door, in: sk.DoorInput) anyerror!sk.DoorAnswer {
    const name = Value.str(in.row.get("keep")) orelse return .{ .refuse = .{ .status = 500, .code = "ERR_ROW", .reason = "the row names no header to keep" } };
    var r = in.request;
    r.headers = &.{};
    for (in.request.headers) |h| if (std.mem.eql(u8, h.name, name)) {
        r.headers = try d.a.dupe(sk.Header, &.{h});
    };
    return .{ .admit = .{ .request = r } };
}

fn headersValue(a: std.mem.Allocator, hs: []const sk.Header) !Value {
    var m = cbor.MapBuilder.init(a);
    for (hs) |h| try m.put(h.name, cbor.string(h.value));
    return m.value();
}

fn headsSees(c: *sk.Check, in: sk.CheckInput) anyerror!sk.Verdict {
    return .{ .pass = try headersValue(c.a, in.headers) };
}

fn headsTake(_: *None, arr: sk.Arrival, s: *sk.Step) anyerror!sk.Next {
    const req = arr.kind.request;
    var body = cbor.MapBuilder.init(s.a);
    try body.put("headers", try headersValue(s.a, req.headers));
    try body.put("seen", req.passed[0] orelse .null);
    var m = cbor.MapBuilder.init(s.a);
    try m.put("status", cbor.int(200));
    try m.put("type", cbor.string("application/cbor"));
    try m.put("body", .{ .bytes = try cbor.encode(s.a, body.value()) });
    return s.done(m.value());
}

fn page(r: *sk.Read, q: sk.Request) anyerror!Value {
    var h = cbor.MapBuilder.init(r.a);
    try h.put("etag", cbor.string("\"v1\""));
    var m = cbor.MapBuilder.init(r.a);
    const fresh = std.mem.eql(u8, sk.header(q.headers, "if-none-match") orelse "", "\"v1\"");
    try m.put("status", cbor.int(@as(i64, if (fresh) 304 else 200)));
    try m.put("headers", h.value());
    try m.put("body", .{ .bytes = if (fresh) "" else "<p>page</p>" });
    return m.value();
}

//! The fixture app `beefsdk` (request types by hash: the BEEF on the type mechanism): a row of the
//! BEEF type (`type`: the SDK's bin/beef.wasm) naming the chain app's check `chain.beef` (the chain app
//! installed first) whose own check and handler are written WITH THE SDK — `sk.program`, a
//! `CheckInputOf(sk.Value)`'s and an `ArrivalOf(sk.Value)`'s `body` the BEEF object and `ids` what its
//! type resolved (the pointer record, each transaction), `sk.Passed.of` over chain.beef's `passed`
//! entry, and the object read with the SDK's chain package (`chain.record.Object`: its wire bytes, its
//! subject). Built by `zig build bin` into bin/beefsdk.wasm, the BEEF type module into bin/beef.wasm
//! (committed); the kernel's test boots this folder (src/runtime_test.zig, "beefsdk").
//!
//!   sees  the row's check after chain.beef: its body the BEEF object; passes {sha256: <of the wire
//!         bytes the object gives back>, subject: <its subject, internal order>, ids: <the ids
//!         handed>}; a body that is not a BEEF object: refused 400 ERR_NOT_BEEF
//!   take  the handler (class, method start): its request's body the BEEF object; answers 200
//!         dag-cbor {sha256: <of the wire bytes it gives back>, subject: <internal order>, txid:
//!         <chain.beef's pass's txid, internal order>, seen: <what `sees` passed>, ids: <the ids
//!         handed>, form: <the object's form>}
const std = @import("std");
const cbor = @import("cbor");
const sk = @import("sk");
const chain = @import("chain");
const Value = cbor.Value;

const None = struct {};

pub fn main() u8 {
    return sk.program(.{
        .classes = .{ .take = sk.Class(None, .{ .start = take }) },
        .functions = .{ .sees = sees },
    });
}

fn digest(body: []const u8) [32]u8 {
    var h: [32]u8 = undefined;
    std.crypto.hash.sha2.Sha256.hash(body, &h, .{});
    return h;
}

/// The BEEF object a value is (chain.record.Object over its dag-cbor), or null.
fn objectOf(a: std.mem.Allocator, v: Value) ?chain.record.Object {
    const bytes = cbor.encode(a, v) catch return null;
    return chain.record.Object.decode(a, bytes) catch null;
}

fn idsValue(a: std.mem.Allocator, ids: []const sk.Id) !Value {
    const out = try a.alloc(Value, ids.len);
    for (ids, out) |i, *o| o.* = cbor.cidv(try a.dupe(u8, i.cid()));
    return .{ .array = out };
}

/// The check after chain.beef: the body it is handed is the BEEF object.
fn sees(c: *sk.Check, in: sk.CheckInputOf(Value)) anyerror!sk.Verdict {
    const o = objectOf(c.a, in.body) orelse return .{ .refuse = .{ .status = 400, .code = "ERR_NOT_BEEF", .reason = "the body is not a BEEF object" } };
    const subject = try o.txid(c.a);
    const h = digest(try o.wire(c.a));
    var m = cbor.MapBuilder.init(c.a);
    try m.put("sha256", .{ .bytes = try c.a.dupe(u8, &h) });
    try m.put("subject", .{ .bytes = try c.a.dupe(u8, &subject) });
    try m.put("ids", try idsValue(c.a, in.ids));
    return .{ .pass = m.value() };
}

/// The handler: the BEEF object, chain.beef's pass (`passed[0]`), the check's (`passed[1]`).
fn take(_: *None, arr: sk.ArrivalOf(Value), s: *sk.Step) anyerror!sk.Next {
    const req = arr.kind.request;
    const o = objectOf(s.a, req.body) orelse return error.NotABeefObject;
    const subject = try o.txid(s.a);
    const p = sk.Passed.of(req.passed[0]) orelse return error.NotAPass;
    const h = digest(try o.wire(s.a));
    var body = cbor.MapBuilder.init(s.a);
    try body.put("sha256", .{ .bytes = try s.a.dupe(u8, &h) });
    try body.put("subject", .{ .bytes = try s.a.dupe(u8, &subject) });
    try body.put("txid", .{ .bytes = try s.a.dupe(u8, &(p.txid orelse return error.NotABeefPass)) });
    try body.put("seen", req.passed[1] orelse .null);
    try body.put("ids", try idsValue(s.a, req.ids));
    try body.put("form", req.body.get("form") orelse .null);
    var m = cbor.MapBuilder.init(s.a);
    try m.put("status", cbor.int(200));
    try m.put("type", cbor.string("application/cbor"));
    try m.put("body", .{ .bytes = try cbor.encode(s.a, body.value()) });
    return s.done(m.value());
}

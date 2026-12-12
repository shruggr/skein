//! The fixture app `beefsdk` (plan-ka-beef-boundary S2): a `kernel.beef` row whose check and handler
//! are written WITH THE SDK — `sk.program`, a `CheckInput`'s and a `Request`'s `body` taken as bytes
//! (the SDK's strict rule), `sk.Passed.of` over kernel.beef's `passed` entry, and the BEEF parsed with
//! the SDK's chain library (`chain.beef.parse`). Built by `zig build bin` into bin/beefsdk.wasm
//! (committed); the kernel's test boots this folder (src/runtime_test.zig, "beefsdk").
//!
//!   sees  the row's check after kernel.beef: its body parsed as a BEEF; passes {sha256: <of the
//!         body>, subject: <the parsed BEEF's subject, internal order>}; a body that does not parse:
//!         refused 400 ERR_NOT_BEEF
//!   take  the handler (class, method start): its request's body parsed as a BEEF; answers 200
//!         dag-cbor {sha256: <of the body>, subject: <parsed, internal order>, txid: <kernel.beef's
//!         pass's txid, display order>, version, status, seen: <what `sees` passed>}
const std = @import("std");
const cbor = @import("cbor");
const sk = @import("sk");
const chain = @import("chain");
const Value = cbor.Value;

const None = struct {};

pub fn main() u8 {
    return sk.program(.{
        .classes = .{ .take = sk.Class(None, .{ .start = take }) },
        .checks = .{ .sees = sees },
    });
}

fn digest(body: []const u8) [32]u8 {
    var h: [32]u8 = undefined;
    std.crypto.hash.sha2.Sha256.hash(body, &h, .{});
    return h;
}

/// The check after kernel.beef: the body it is handed is the BEEF's bytes.
fn sees(c: *sk.Check, in: sk.CheckInput) anyerror!sk.Verdict {
    const b = chain.beef.parse(c.a, in.body) catch return .{ .refuse = .{ .status = 400, .code = "ERR_NOT_BEEF", .reason = "the body is not a BEEF" } };
    const subject = b.subject() orelse return .{ .refuse = .{ .status = 400, .code = "ERR_NOT_BEEF", .reason = "the BEEF has no subject" } };
    const h = digest(in.body);
    var m = cbor.MapBuilder.init(c.a);
    try m.put("sha256", .{ .bytes = try c.a.dupe(u8, &h) });
    try m.put("subject", .{ .bytes = try c.a.dupe(u8, &subject) });
    return .{ .pass = m.value() };
}

/// The handler: the BEEF's bytes, kernel.beef's pass (`passed[0]`), the check's (`passed[1]`).
fn take(_: *None, arr: sk.Arrival, s: *sk.Step) anyerror!sk.Next {
    const req = arr.kind.request;
    const b = try chain.beef.parse(s.a, req.body);
    const subject = b.subject() orelse return error.NoSubject;
    const p = sk.Passed.of(req.passed[0]) orelse return error.NotAPass;
    const h = digest(req.body);
    var body = cbor.MapBuilder.init(s.a);
    try body.put("sha256", .{ .bytes = try s.a.dupe(u8, &h) });
    try body.put("subject", .{ .bytes = try s.a.dupe(u8, &subject) });
    try body.put("txid", .{ .bytes = try s.a.dupe(u8, &p.txid) });
    try body.put("version", cbor.int(p.version));
    try body.put("status", cbor.string(p.status));
    try body.put("seen", req.passed[1] orelse .null);
    var m = cbor.MapBuilder.init(s.a);
    try m.put("status", cbor.int(200));
    try m.put("type", cbor.string("application/cbor"));
    try m.put("body", .{ .bytes = try cbor.encode(s.a, body.value()) });
    return s.done(m.value());
}

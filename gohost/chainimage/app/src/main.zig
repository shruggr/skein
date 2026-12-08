//! feedback: the chain instance's app (plan-chain-module.md 5.4; gohost/chainimage). The instance's
//! one row is the image's own (etc/apps.json routes):
//!
//!   POST /reject   role feedback.status   check chain.reject   → step reject   body JSON {txid, reason}
//!
//! The kernel's chain module does the work: its check `chain.reject` refuses a rejection of a
//! transaction not held (404) or proven, itself or a descendant (409); at the COMMIT it records
//! chain/tx/<txid> rejected — linking this signed request's record, the statement — and the cascade,
//! in the one write that saves the entry. This step runs after that write: it states nothing and
//! answers {txid, reason} as recorded. The kernel's boot rules ask a row's handler to be a function of
//! the app's programs (R51, R67), so the app has this one program.
const std = @import("std");
const cbor = @import("cbor");
const sk = @import("sk");
const dagjson = @import("dagjson");

const Value = cbor.Value;
const Allocator = std.mem.Allocator;

pub const NAME = "feedback";

pub fn main() u8 {
    return sk.main(NAME, run);
}

fn run(a: Allocator) !void {
    const in = try sk.input(a);
    if (!isReject(in)) return sk.report("feedback: no such function for this input");
    const args = in.get("args") orelse return sk.report("no args");
    return sk.answer(a, try answerOf(a, Value.bytesOf(args.get("body")) orelse ""));
}

/// Whether the input is the step `reject`, the only way the kernel runs this program.
pub fn isReject(in: Value) bool {
    if (!std.mem.eql(u8, Value.str(in.get("kind")) orelse "", "step")) return false;
    const args = in.get("args") orelse return false;
    return std.mem.eql(u8, Value.str(args.get("fn")) orelse "", "reject");
}

/// The step's answer: 200 {txid, reason} (the body the check took), JSON.
pub fn answerOf(a: Allocator, body: []const u8) !Value {
    const b = dagjson.decode(a, body) catch Value.null;
    var r = cbor.MapBuilder.init(a);
    try r.put("txid", if (b == .map) b.get("txid") orelse Value.null else Value.null);
    try r.put("reason", if (b == .map) b.get("reason") orelse Value.null else Value.null);
    try r.put("rejected", .{ .bool = true });
    var m = cbor.MapBuilder.init(a);
    try m.put("status", cbor.int(200));
    try m.put("type", cbor.string("application/json"));
    try m.put("body", .{ .bytes = try dagjson.encode(a, r.value()) });
    return m.value();
}

const testing = std.testing;

test "the answer carries the body's txid and reason" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    const v = try answerOf(a, "{\"reason\":\"REJECTED\",\"txid\":\"ab\"}");
    try testing.expectEqual(@as(i64, 200), Value.intOf(v.get("status")).?);
    const body = try dagjson.decode(a, Value.bytesOf(v.get("body")).?);
    try testing.expectEqualStrings("ab", Value.str(body.get("txid")).?);
    try testing.expectEqualStrings("REJECTED", Value.str(body.get("reason")).?);
}

test "the manifest and the image name the row and the function" {
    const text = @import("app_json").text;
    try testing.expect(std.mem.indexOf(u8, text, "\"chain\"") != null);
    try testing.expect(std.mem.indexOf(u8, text, "\"status\"") != null);
}

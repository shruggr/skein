//! The chain stage's caller stand-in, the app `caller` (wasm32-wasi; build-stage.sh builds it into
//! caller.wasm, committed; src/runtime_test.zig's chain-stage tests install it beside chain.wasm):
//! an app whose message carries BEEFs in a field only it knows, so its own check hands each to the
//! chain app's `validate` (door 2, plan-chain-stage.md I.4).
//!
//! As a call (input kind "call"), by `fn`:
//!   check     a row check, request or event: the BEEFs of its own field — a request's body dag-cbor
//!             {beefs: [bytes]}, an event record's `beefs` — each handed to the chain app's validate
//!             (its program at head chain/app → programs); a refusal passed on as its own; else
//!             {pass: {}} (it names no blocks: the kernel keeps what the chain app answered)
//!   foreign   a check answering {pass: {envelope}} itself (an envelope naming a block it put): the
//!             kernel refuses it
//!   fakeptr   a check putting a pointer-shaped record and naming it: {pass: {blocks: [<it>]}}
//! As a step (input kind "step"), by `args.fn`:
//!   handle    {status: 200, body: dag-cbor {state: <head chain/state, or null>}}: the chain state
//!             as the handler finds it
//!   fail      exits 1
const std = @import("std");
const cbor = @import("cbor");
const c = @import("stage_common.zig");
const Value = cbor.Value;

/// The chain app's program: the one its record at chain/app lists.
fn chainProgram(a: std.mem.Allocator) []const u8 {
    const h = c.head(a, "chain/app") orelse c.fail("no app chain");
    const rec = c.getValue(a, h);
    const ps = rec.get("programs") orelse c.fail("chain/app names no programs");
    return Value.cidOf(ps.map[0].value) orelse c.fail("chain/app: not a program CID");
}

pub fn main() u8 {
    var arena = std.heap.ArenaAllocator.init(std.heap.wasm_allocator);
    const a = arena.allocator();
    const in = c.input(a);
    const kind = Value.str(in.get("kind")) orelse c.fail("no kind");
    if (std.mem.eql(u8, kind, "call")) return call(a, in);
    const args = in.get("args") orelse c.fail("no args");
    const func = Value.str(args.get("fn")) orelse c.fail("no fn");
    if (std.mem.eql(u8, func, "handle")) {
        const st: Value = if (c.head(a, "chain/state")) |h| cbor.cidv(h) else .null;
        c.answer(a, c.wrap(a, "state", st));
        return 0;
    }
    if (std.mem.eql(u8, func, "fail")) {
        std.Io.File.stderr().writeStreamingAll(c.io(), "caller: the handler fails (the stand-in's switch)\n") catch {};
        return 1;
    }
    c.fail("no such fn");
}

fn call(a: std.mem.Allocator, in: Value) u8 {
    const func = Value.str(in.get("fn")) orelse c.fail("no fn");
    const arg = cbor.decode(a, Value.bytesOf(in.get("arg")) orelse "") catch Value.null;
    if (std.mem.eql(u8, func, "check")) {
        const beefs: Value = if (arg.get("event")) |ev| ev.get("beefs") orelse c.fail("no beefs") else blk: {
            const body = Value.bytesOf(arg.get("request").?.get("payload").?.get("body")) orelse c.fail("no body");
            const v = cbor.decode(a, body) catch c.fail("the body is not dag-cbor");
            break :blk v.get("beefs") orelse c.fail("no beefs");
        };
        const prog = chainProgram(a);
        for (beefs.array) |b| {
            const out = cbor.decode(a, c.call(a, prog, "validate", c.wrap(a, "beef", b))) catch c.fail("validate answered no dag-cbor");
            if (out.get("reject") != null) {
                c.write(a, out);
                return 0;
            }
        }
        c.write(a, c.wrap(a, "pass", .{ .map = &.{} }));
    } else if (std.mem.eql(u8, func, "foreign")) {
        const p = c.putValue(a, c.wrap(a, "beef", .{ .bytes = "FOREIGN" }));
        var e = cbor.MapBuilder.init(a);
        e.put("form", cbor.string("beef")) catch c.fail("oom");
        e.put("beef", cbor.cidv(p)) catch c.fail("oom");
        var pass = cbor.MapBuilder.init(a);
        pass.put("envelope", e.value()) catch c.fail("oom");
        pass.put("blocks", .{ .array = a.dupe(Value, &.{cbor.cidv(p)}) catch c.fail("oom") }) catch c.fail("oom");
        c.write(a, c.wrap(a, "pass", pass.value()));
    } else if (std.mem.eql(u8, func, "fakeptr")) {
        var p = cbor.MapBuilder.init(a);
        p.put("kind", cbor.string("pointer")) catch c.fail("oom");
        p.put("beef", .{ .bytes = "FAKE" }) catch c.fail("oom");
        const pc = c.putValue(a, p.value());
        c.write(a, c.wrap(a, "pass", c.wrap(a, "blocks", .{ .array = a.dupe(Value, &.{cbor.cidv(pc)}) catch c.fail("oom") })));
    } else c.fail("no such fn");
    return 0;
}

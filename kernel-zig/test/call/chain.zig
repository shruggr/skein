//! The chain stage's stand-in app `chain` (wasm32-wasi; kernel-zig/test/call/build-stage.sh builds
//! it into chain.wasm, committed; src/runtime_test.zig's chain-stage tests install it). NOT the chain
//! app (skein-chain): its side of plan-chain-stage.md section I in miniature, over a stand-in "BEEF"
//! — any bytes; bytes starting "BAD" are not a BEEF. Its pointer record {kind: "pointer", beef: <the
//! bytes>} is the marker block; an envelope is {form: "beef", beef: <the pointer's CID>}.
//!
//! As a call (input kind "call"), by `fn`:
//!   beef      door 1, a row check (I.4): the request's body → {pass: {request: <the package,
//!             payload.body = the envelope>, blocks: [<pointer>], envelope}}; not a BEEF, or an
//!             event: {reject: {status: 400, code: "ERR_BEEF", reason}}
//!   validate  door 2 (I.4), called by another app's check with dag-cbor {beef: bytes} → {pass:
//!             {envelope, blocks: [<pointer>]}} | the same refusal
//!   recheck   COMMIT (I.5), arg {envelopes}: 409 ERR_SPENT when an envelope's pointer is recorded
//!             in chain/state already (the switch: the same BEEF committed twice), else {pass: {}}
//! As a step (input kind "step"), by `args.fn`:
//!   record    (I.6) each of `args.envelopes` in order: its pointer read; one whose bytes start
//!             "FAIL" makes the step exit 1 (the switch); else chain/state → {kind: "chain-state",
//!             recorded: [<pointer>…]} (the earlier ones, then these); finished
const std = @import("std");
const cbor = @import("cbor");
const c = @import("stage_common.zig");
const Value = cbor.Value;

/// The pointer record of `beef`, put: its CID and the envelope naming it. Null: not a BEEF.
fn pointer(a: std.mem.Allocator, beef: []const u8) ?struct { cid: []u8, envelope: Value } {
    if (std.mem.startsWith(u8, beef, "BAD")) return null;
    var p = cbor.MapBuilder.init(a);
    p.put("kind", cbor.string("pointer")) catch c.fail("oom");
    p.put("beef", .{ .bytes = beef }) catch c.fail("oom");
    const pc = c.putValue(a, p.value());
    var e = cbor.MapBuilder.init(a);
    e.put("form", cbor.string("beef")) catch c.fail("oom");
    e.put("beef", cbor.cidv(pc)) catch c.fail("oom");
    return .{ .cid = pc, .envelope = e.value() };
}

/// The pointers chain/state records (none before the first record).
fn recorded(a: std.mem.Allocator) []const Value {
    const h = c.head(a, "chain/state") orelse return &.{};
    const st = c.getValue(a, h);
    const r = st.get("recorded") orelse return &.{};
    return r.array;
}

fn isRecorded(list: []const Value, p: []const u8) bool {
    for (list) |x| if (Value.cidOf(x)) |y| if (std.mem.eql(u8, y, p)) return true;
    return false;
}

pub fn main() u8 {
    var arena = std.heap.ArenaAllocator.init(std.heap.wasm_allocator);
    const a = arena.allocator();
    const in = c.input(a);
    const kind = Value.str(in.get("kind")) orelse c.fail("no kind");
    if (std.mem.eql(u8, kind, "call")) return call(a, in);
    const args = in.get("args") orelse c.fail("no args");
    const func = Value.str(args.get("fn")) orelse c.fail("no fn");
    if (!std.mem.eql(u8, func, "record")) c.fail("no such fn");
    const envs = args.get("envelopes") orelse c.fail("no envelopes");
    var list = std.array_list.Managed(Value).init(a);
    list.appendSlice(recorded(a)) catch c.fail("oom");
    for (envs.array) |e| {
        const pc = Value.cidOf(e.get("beef")) orelse c.fail("an envelope names no pointer");
        const p = c.getValue(a, pc);
        if (std.mem.startsWith(u8, Value.bytesOf(p.get("beef")) orelse "", "FAIL")) {
            std.Io.File.stderr().writeStreamingAll(c.io(), "record: this BEEF does not record (the stand-in's switch)\n") catch {};
            return 1;
        }
        list.append(cbor.cidv(pc)) catch c.fail("oom");
    }
    var st = cbor.MapBuilder.init(a);
    st.put("kind", cbor.string("chain-state")) catch c.fail("oom");
    st.put("recorded", .{ .array = list.items }) catch c.fail("oom");
    c.advance("chain/state", c.putValue(a, st.value()));
    return 0;
}

fn call(a: std.mem.Allocator, in: Value) u8 {
    const func = Value.str(in.get("fn")) orelse c.fail("no fn");
    const arg = cbor.decode(a, Value.bytesOf(in.get("arg")) orelse "") catch Value.null;
    if (std.mem.eql(u8, func, "beef")) {
        const req = arg.get("request") orelse {
            c.write(a, c.reject(a, 400, "ERR_BEEF", "chain.beef takes a request whose whole body is a BEEF"));
            return 0;
        };
        const body = Value.bytesOf(req.get("payload").?.get("body")) orelse "";
        const p = pointer(a, body) orelse {
            c.write(a, c.reject(a, 400, "ERR_BEEF", "the body is not a BEEF"));
            return 0;
        };
        var pl = cbor.MapBuilder.init(a);
        for (req.get("payload").?.map) |e| pl.put(e.key, if (std.mem.eql(u8, e.key, "body")) p.envelope else e.value) catch c.fail("oom");
        var q = cbor.MapBuilder.init(a);
        for (req.map) |e| q.put(e.key, if (std.mem.eql(u8, e.key, "payload")) pl.value() else e.value) catch c.fail("oom");
        var pass = cbor.MapBuilder.init(a);
        pass.put("request", q.value()) catch c.fail("oom");
        pass.put("blocks", .{ .array = a.dupe(Value, &.{cbor.cidv(p.cid)}) catch c.fail("oom") }) catch c.fail("oom");
        pass.put("envelope", p.envelope) catch c.fail("oom");
        c.write(a, c.wrap(a, "pass", pass.value()));
    } else if (std.mem.eql(u8, func, "validate")) {
        const beef = Value.bytesOf(arg.get("beef")) orelse "";
        const p = pointer(a, beef) orelse {
            c.write(a, c.reject(a, 400, "ERR_BEEF", "not a BEEF"));
            return 0;
        };
        var pass = cbor.MapBuilder.init(a);
        pass.put("envelope", p.envelope) catch c.fail("oom");
        pass.put("blocks", .{ .array = a.dupe(Value, &.{cbor.cidv(p.cid)}) catch c.fail("oom") }) catch c.fail("oom");
        c.write(a, c.wrap(a, "pass", pass.value()));
    } else if (std.mem.eql(u8, func, "recheck")) {
        const envs = arg.get("envelopes") orelse c.fail("no envelopes");
        const list = recorded(a);
        for (envs.array) |e| {
            const pc = Value.cidOf(e.get("beef")) orelse c.fail("an envelope names no pointer");
            if (isRecorded(list, pc)) {
                c.write(a, c.reject(a, 409, "ERR_SPENT", "recorded already (the stand-in's switch)"));
                return 0;
            }
        }
        c.write(a, c.wrap(a, "pass", .{ .map = &.{} }));
    } else c.fail("no such fn");
    return 0;
}

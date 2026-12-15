//! A test app, `sub` (wasm32-wasi; kernel-zig/test/call/build-sub.sh builds it into sub.wasm,
//! committed; src/runtime_test.zig installs it beside `next`). plan-ka-chain 8: the chain call
//! `submit` from a step, a check, an in-VM callee, a read and a kernel call. One program (role
//! `sub`), written against the raw `skein` imports and the SDK's dag-cbor codec.
//!
//! What it submits: a dag-cbor {beefs?: [<a BEEF object>], inputs?: [<a submission>]}: each BEEF
//! object handed to `submit` as {beef: <it>}, then each input as it is ({proof: {txid, bump}},
//! {header: bytes}, or anything else), in order; what each came to is listed in `answers`: the
//! import's answer decoded ({pass} | {refused}), or {error: <its text>} when the import failed (-1)
//! — the program goes on either way.
//!
//! As a step (input kind "step"), by `class` (each with one method, `start`), the request's body the
//! dag-cbor above:
//!   submit  submits; done, answering 200 {answers}
//!   fail    submits; then fails (exit 1)
//!   via     call("sub.via", <the body>); done, answering 200 with the callee's answer
//! As a call (input kind "call"), by `fn`:
//!   via     its arg {beefs} (a kernel call, an in-VM call) or a read's {body} (the body the
//!           dag-cbor above): submits; answers {answers} — as a read row's handler, {status: 200,
//!           body: <{answers}>}
//!   check   a check: the request's body the dag-cbor above; submits; passes {answers} whatever
//!           the submits came to
//!   viacheck a check: call("sub.via", <the body>: the dag-cbor above, or on a BEEF row {beefs:
//!           [<the BEEF object>]}); passes the callee's answer
//!   beef    a check on a row of the BEEF type (its body the BEEF object): submits {beef: <it>};
//!           passes the chain's pass, or answers the chain's refusal as the standard error
//!           ({response}, as the SDK's .refuse)
const std = @import("std");
const cbor = @import("cbor");
const Value = cbor.Value;

const sk = struct {
    extern "skein" fn input(out: [*]u8, cap: u32) i32;
    extern "skein" fn submit(object: [*]const u8, len: u32, out: [*]u8, cap: u32) i32;
    extern "skein" fn call(ref: [*]const u8, ref_len: u32, arg: [*]const u8, arg_len: u32, out: [*]u8, cap: u32) i32;
    extern "skein" fn take(out: [*]u8, cap: u32) i32;
    extern "skein" fn @"error"(out: [*]u8, cap: u32) i32;
};

fn io() std.Io {
    return std.Io.Threaded.global_single_threaded.io();
}

var errbuf: [1024]u8 = undefined;
var scratch: [1]u8 = undefined;

fn lastError() []const u8 {
    const n = sk.@"error"(&errbuf, errbuf.len);
    return if (n > 0) errbuf[0..@min(@as(usize, @intCast(n)), errbuf.len)] else "";
}

fn fail(what: []const u8) noreturn {
    var out: [1200]u8 = undefined;
    const line = std.fmt.bufPrint(&out, "sub: {s}: {s}\n", .{ what, lastError() }) catch "sub: failed\n";
    std.Io.File.stderr().writeStreamingAll(io(), line) catch {};
    std.process.exit(1);
}

fn result(a: std.mem.Allocator, n0: i32, what: []const u8) []u8 {
    if (n0 < 0) fail(what);
    const n: usize = @intCast(n0);
    const big = a.alloc(u8, n) catch fail("oom");
    if (n > 0 and sk.take(big.ptr, @intCast(n)) != n0) fail("take");
    return big;
}

fn write(a: std.mem.Allocator, v: Value) void {
    const b = cbor.encode(a, v) catch fail("encode");
    std.Io.File.stdout().writeStreamingAll(io(), b) catch {};
}

fn wrap(a: std.mem.Allocator, key: []const u8, v: Value) Value {
    var m = cbor.MapBuilder.init(a);
    m.put(key, v) catch fail("oom");
    return m.value();
}

/// A check's answer turning the request away with the standard error (the SDK's sk.Refuse.response,
/// written here over the raw imports): `r` {status, code?, reason} as {response: {status, type:
/// "application/json", headers: {}, body: {"status":"error","code"?,"description"}}}.
fn refused(a: std.mem.Allocator, r: Value) Value {
    var w: std.Io.Writer.Allocating = .init(a);
    w.writer.writeAll("{\"status\":\"error\",") catch fail("oom");
    if (Value.str(r.get("code"))) |c| {
        w.writer.writeAll("\"code\":") catch fail("oom");
        std.json.Stringify.encodeJsonString(c, .{}, &w.writer) catch fail("oom");
        w.writer.writeByte(',') catch fail("oom");
    }
    w.writer.writeAll("\"description\":") catch fail("oom");
    std.json.Stringify.encodeJsonString(Value.str(r.get("reason")) orelse "", .{}, &w.writer) catch fail("oom");
    w.writer.writeByte('}') catch fail("oom");
    var m = cbor.MapBuilder.init(a);
    m.put("status", r.get("status") orelse fail("refused: no status")) catch fail("oom");
    m.put("type", cbor.string("application/json")) catch fail("oom");
    m.put("headers", .{ .map = &.{} }) catch fail("oom");
    m.put("body", .{ .bytes = w.written() }) catch fail("oom");
    return wrap(a, "response", m.value());
}

/// One submission to `submit` (its dag-cbor): the import's answer decoded, or {error}.
fn submitOne(a: std.mem.Allocator, input: Value) Value {
    const b = cbor.encode(a, input) catch fail("encode");
    const n = sk.submit(b.ptr, @intCast(b.len), &scratch, 0);
    return if (n < 0)
        wrap(a, "error", cbor.string(a.dupe(u8, lastError()) catch fail("oom")))
    else
        cbor.decode(a, result(a, n, "submit")) catch fail("submit: not dag-cbor");
}

/// Each BEEF object of `what` ({beefs?: [<object>], inputs?: [<submission>]}) to `submit` as {beef:
/// <it>}, then each input as it is, in order: {answers: [...]}.
fn submitAll(a: std.mem.Allocator, what: Value) Value {
    const empty: Value = .{ .array = &.{} };
    const bs = what.get("beefs") orelse empty;
    const is = what.get("inputs") orelse empty;
    if (bs != .array or is != .array) fail("beefs, inputs: lists");
    const out = a.alloc(Value, bs.array.len + is.array.len) catch fail("oom");
    for (bs.array, out[0..bs.array.len]) |b, *o| o.* = submitOne(a, wrap(a, "beef", b));
    for (is.array, out[bs.array.len..]) |x, *o| o.* = submitOne(a, x);
    return wrap(a, "answers", .{ .array = out });
}

/// The callee `sub.via` on `what`: its answer.
fn via(a: std.mem.Allocator, what: Value) Value {
    const arg = cbor.encode(a, what) catch fail("encode");
    const ref = "sub.via";
    const n = sk.call(ref.ptr, ref.len, arg.ptr, @intCast(arg.len), &scratch, 0);
    if (n < 0) return wrap(a, "error", cbor.string(a.dupe(u8, lastError()) catch fail("oom")));
    return cbor.decode(a, result(a, n, "call")) catch fail("call: not dag-cbor");
}

fn bodyOf(a: std.mem.Allocator, v: Value) Value {
    return cbor.decode(a, Value.bytesOf(v.get("body")) orelse fail("no body")) catch fail("body: not dag-cbor");
}

/// The step done ({fields: "", next: {done: {status: 200, type, body: dag-cbor <body>}}}).
fn answer(a: std.mem.Allocator, body: Value) void {
    var m = cbor.MapBuilder.init(a);
    m.put("status", cbor.int(200)) catch fail("oom");
    m.put("type", cbor.string("application/cbor")) catch fail("oom");
    m.put("body", .{ .bytes = cbor.encode(a, body) catch fail("encode") }) catch fail("oom");
    var o = cbor.MapBuilder.init(a);
    o.put("fields", .{ .bytes = "" }) catch fail("oom");
    o.put("next", wrap(a, "done", m.value())) catch fail("oom");
    write(a, o.value());
}

pub fn main() u8 {
    var arena = std.heap.ArenaAllocator.init(std.heap.wasm_allocator);
    const a = arena.allocator();
    const in = cbor.decode(a, result(a, sk.input(&scratch, 0), "input")) catch fail("input");
    const kind = Value.str(in.get("kind")) orelse fail("no kind");
    if (std.mem.eql(u8, kind, "call")) {
        const func = Value.str(in.get("fn")) orelse fail("no fn");
        const arg = cbor.decode(a, Value.bytesOf(in.get("arg")) orelse "") catch Value.null;
        if (std.mem.eql(u8, func, "via")) {
            if (arg.get("beefs") != null or arg.get("inputs") != null) {
                write(a, submitAll(a, arg));
                return 0;
            }
            // A read row's handler: {status, body}.
            var m = cbor.MapBuilder.init(a);
            m.put("status", cbor.int(200)) catch fail("oom");
            m.put("body", .{ .bytes = cbor.encode(a, submitAll(a, bodyOf(a, arg))) catch fail("encode") }) catch fail("oom");
            write(a, m.value());
            return 0;
        }
        if (std.mem.eql(u8, func, "check")) {
            write(a, wrap(a, "pass", submitAll(a, bodyOf(a, arg))));
            return 0;
        }
        if (std.mem.eql(u8, func, "beef")) {
            const object = arg.get("body") orelse fail("no body");
            const r = submitOne(a, wrap(a, "beef", object));
            if (r.get("refused")) |x| {
                write(a, refused(a, x));
                return 0;
            }
            write(a, wrap(a, "pass", r.get("pass") orelse fail(Value.str(r.get("error")) orelse "submit")));
            return 0;
        }
        if (std.mem.eql(u8, func, "viacheck")) {
            // An untyped row's body is the dag-cbor above; a BEEF row's, the BEEF object.
            const b = arg.get("body") orelse fail("no body");
            const what = if (b == .bytes) bodyOf(a, arg) else wrap(a, "beefs", .{ .array = a.dupe(Value, &.{b}) catch fail("oom") });
            write(a, wrap(a, "pass", via(a, what)));
            return 0;
        }
        fail("no such fn");
    }
    const class = Value.str(in.get("class")) orelse fail("no class");
    const req = (in.get("arrival") orelse fail("no arrival")).get("request") orelse fail("no request");
    const body = bodyOf(a, req);
    if (std.mem.eql(u8, class, "submit")) {
        answer(a, submitAll(a, body));
        return 0;
    }
    if (std.mem.eql(u8, class, "fail")) {
        _ = submitAll(a, body);
        fail("a step that submits, then fails");
    }
    if (std.mem.eql(u8, class, "via")) {
        answer(a, via(a, body));
        return 0;
    }
    fail("no such class");
}

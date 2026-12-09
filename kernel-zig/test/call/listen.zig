//! A second test app, `listen` (wasm32-wasi; kernel-zig/test/call/build-listen.sh builds it into
//! listen.wasm, committed; src/runtime_test.zig installs it beside `next`). Design 2e: an app that
//! reacts to another app's facts and to the kernel's (`kernel/request/…`, `kernel/thread/…`).
//! One program (role `listen`), written against the raw `skein` imports and the SDK's dag-cbor codec.
//!
//! As a step (input kind "step"), by `args.fn`:
//!   on       on(<the body as text>, "heard"): answers {on: <the name>} or {error}
//!   onfail   on(<the body as text>, "fails"): answers {on: <the name>} or {error}
//!   await    awaits the fact named by the body (text); resumed, answers {woke: <the event's name>,
//!            event: <its record>}
//!   heard    a reaction: emits listen/heard {box: args.box, fact: args.event, place: args.place,
//!            entry: <the fact record's `entry`, when it names one>}, and writes an answer of its own
//!            on stdout ({status: 299, body "the reaction's"}) — which is never a client's
//!   fails    a reaction that fails (exit 1)
//!   follow   plan-host-events 9: body dag-cbor {source, fact, route, end?} → the service request
//!            srv("sub", "<source>/<fact>", {route, end?}): answers {stated: true} or {error}
const std = @import("std");
const cbor = @import("cbor");
const Value = cbor.Value;

const sk = struct {
    extern "skein" fn input(out: [*]u8, cap: u32) i32;
    extern "skein" fn get(cid: [*]const u8, cid_len: u32, out: [*]u8, cap: u32) i32;
    extern "skein" fn await(x: [*]const u8, len: u32) i32;
    extern "skein" fn emit(msg: [*]const u8, len: u32, out: [*]u8, cap: u32) i32;
    extern "skein" fn on(name: [*]const u8, name_len: u32, func: [*]const u8, func_len: u32) i32;
    extern "skein" fn srv(service: [*]const u8, service_len: u32, path: [*]const u8, path_len: u32, rec: [*]const u8, rec_len: u32) i32;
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
    const line = std.fmt.bufPrint(&out, "listen: {s}: {s}\n", .{ what, lastError() }) catch "listen: failed\n";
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

fn getValue(a: std.mem.Allocator, c: []const u8) Value {
    return cbor.decode(a, result(a, sk.get(c.ptr, @intCast(c.len), &scratch, 0), "get")) catch fail("decode");
}

fn write(a: std.mem.Allocator, v: Value) void {
    const b = cbor.encode(a, v) catch fail("encode");
    std.Io.File.stdout().writeStreamingAll(io(), b) catch {};
}

fn answer(a: std.mem.Allocator, status: i64, body: Value) void {
    var m = cbor.MapBuilder.init(a);
    m.put("status", cbor.int(status)) catch fail("oom");
    m.put("type", cbor.string("application/cbor")) catch fail("oom");
    m.put("body", .{ .bytes = cbor.encode(a, body) catch fail("encode") }) catch fail("oom");
    write(a, m.value());
}

fn wrap(a: std.mem.Allocator, key: []const u8, v: Value) Value {
    var m = cbor.MapBuilder.init(a);
    m.put(key, v) catch fail("oom");
    return m.value();
}

fn subscribe(a: std.mem.Allocator, args: Value, f: []const u8) void {
    const name = Value.bytesOf(args.get("body")) orelse fail("no body");
    if (sk.on(name.ptr, @intCast(name.len), f.ptr, @intCast(f.len)) < 0) {
        answer(a, 200, wrap(a, "error", cbor.string(lastError())));
        return;
    }
    answer(a, 200, wrap(a, "on", cbor.string(name)));
}

pub fn main() u8 {
    var arena = std.heap.ArenaAllocator.init(std.heap.wasm_allocator);
    const a = arena.allocator();
    const in = cbor.decode(a, result(a, sk.input(&scratch, 0), "input")) catch fail("input");
    const args = in.get("args") orelse fail("no args");
    const func = Value.str(args.get("fn")) orelse fail("no fn");
    if (std.mem.eql(u8, func, "on")) {
        subscribe(a, args, "heard");
        return 0;
    }
    if (std.mem.eql(u8, func, "onfail")) {
        subscribe(a, args, "fails");
        return 0;
    }
    if (std.mem.eql(u8, func, "await")) {
        if (in.get("event")) |ev| {
            var m = cbor.MapBuilder.init(a);
            m.put("woke", ev.get("box") orelse Value.null) catch fail("oom");
            m.put("event", getValue(a, Value.cidOf(ev.get("event")) orelse fail("no event"))) catch fail("oom");
            answer(a, 200, m.value());
            return 0;
        }
        const name = Value.bytesOf(args.get("body")) orelse fail("no body");
        if (sk.await(name.ptr, @intCast(name.len)) < 0) fail("await");
        return 0;
    }
    if (std.mem.eql(u8, func, "heard")) {
        const ev = Value.cidOf(args.get("event")) orelse fail("no event");
        const rec = getValue(a, ev);
        var m = cbor.MapBuilder.init(a);
        m.put("event", cbor.string("listen/heard")) catch fail("oom");
        m.put("box", args.get("box") orelse Value.null) catch fail("oom");
        m.put("fact", cbor.cidv(ev)) catch fail("oom");
        m.put("place", args.get("place") orelse Value.null) catch fail("oom");
        if (rec.get("entry")) |e| m.put("entry", e) catch fail("oom");
        const b = cbor.encode(a, m.value()) catch fail("encode");
        _ = result(a, sk.emit(b.ptr, @intCast(b.len), &scratch, 0), "emit");
        answer(a, 299, cbor.string("the reaction's"));
        return 0;
    }
    if (std.mem.eql(u8, func, "fails")) fail("a reaction that fails");
    if (std.mem.eql(u8, func, "follow")) {
        const body = cbor.decode(a, Value.bytesOf(args.get("body")) orelse fail("follow: no body")) catch fail("follow: not dag-cbor");
        const src = Value.str(body.get("source")) orelse fail("follow: no source");
        const fact = Value.str(body.get("fact")) orelse fail("follow: no fact");
        var rq = cbor.MapBuilder.init(a);
        rq.put("route", body.get("route") orelse fail("follow: no route")) catch fail("oom");
        if (body.get("end")) |e| rq.put("end", e) catch fail("oom");
        const r = cbor.encode(a, rq.value()) catch fail("encode");
        const sp = std.mem.concat(a, u8, &.{ src, "/", fact }) catch fail("oom");
        if (sk.srv("sub", 3, sp.ptr, @intCast(sp.len), r.ptr, @intCast(r.len)) < 0) {
            answer(a, 200, wrap(a, "error", cbor.string(lastError())));
            return 0;
        }
        answer(a, 200, wrap(a, "stated", .{ .bool = true }));
        return 0;
    }
    fail("no such fn");
}

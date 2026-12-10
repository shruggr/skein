//! A second test app, `listen` (wasm32-wasi; kernel-zig/test/call/build-listen.sh builds it into
//! listen.wasm, committed; src/runtime_test.zig installs it beside `next`). Design 2e: an app that
//! reacts to another app's facts and to the kernel's (`kernel/request/…`, `kernel/thread/…`).
//! One program (role `listen`), written against the raw `skein` imports and the SDK's dag-cbor codec.
//!
//! As a step (input kind "step": {class, method, arrival, …}; output {fields, next: {done}}), by
//! `class` (each has one method, `start`):
//!   on       on(<the body as text>, "heard"): answers {on: <the name>} or {error}
//!   onfail   on(<the body as text>, "fails"): answers {on: <the name>} or {error}
//!   heard    a reaction (its arrival a firing {name, record, passed, id}): states listen/heard
//!            {box: <the firing's name>, record: <its record>, passed, id}, and is done with an
//!            answer of its own
//!            ({status: 299, body "the reaction's"}) — which is never a client's
//!   fails    a reaction that fails (exit 1)
//!   off      off(<the body as text>, "heard"): answers {off: <the name>} or {error}
//!   hearself states listen/self {n: 1}, then on("listen/self", "heard"), then states listen/self
//!            {n: 2}: answers {on: "listen/self"}
//!   offself  states listen/self {n: 3}, then off("listen/self", "heard"): answers {off: "listen/self"}
//!   onbad    on(<the body as text>, "heard"), then fails (exit 1)
//!   onoffon  on, off, on(<the body as text>, "heard") in one step: answers {on: <the name>}
//!   onoff    on, off(<the body as text>, "heard") in one step: answers {off: <the name>}
//!   callas   body dag-cbor {ref, name}: callAs(ref, name, <no bytes>): answers {called: true} or
//!            {error}
//!   follow   plan-host-events 9: body dag-cbor {source, fact, route, end?} → the service request
//!            srv("sub", "<source>/<fact>", {route, end?}): answers {stated: true} or {error}
const std = @import("std");
const cbor = @import("cbor");
const Value = cbor.Value;

const sk = struct {
    extern "skein" fn input(out: [*]u8, cap: u32) i32;
    extern "skein" fn state(msg: [*]const u8, len: u32, out: [*]u8, cap: u32) i32;
    extern "skein" fn on(name: [*]const u8, name_len: u32, func: [*]const u8, func_len: u32) i32;
    extern "skein" fn off(name: [*]const u8, name_len: u32, func: [*]const u8, func_len: u32) i32;
    extern "skein" fn callAs(ref: [*]const u8, ref_len: u32, name: [*]const u8, name_len: u32, arg: [*]const u8, arg_len: u32, out: [*]u8, cap: u32) i32;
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

fn write(a: std.mem.Allocator, v: Value) void {
    const b = cbor.encode(a, v) catch fail("encode");
    std.Io.File.stdout().writeStreamingAll(io(), b) catch {};
}

/// The step done ({fields: "", next: {done: <the answer {status, type, body: dag-cbor body}>}}).
fn answer(a: std.mem.Allocator, status: i64, body: Value) void {
    var m = cbor.MapBuilder.init(a);
    m.put("status", cbor.int(status)) catch fail("oom");
    m.put("type", cbor.string("application/cbor")) catch fail("oom");
    m.put("body", .{ .bytes = cbor.encode(a, body) catch fail("encode") }) catch fail("oom");
    var n = cbor.MapBuilder.init(a);
    n.put("done", m.value()) catch fail("oom");
    var o = cbor.MapBuilder.init(a);
    o.put("fields", .{ .bytes = "" }) catch fail("oom");
    o.put("next", n.value()) catch fail("oom");
    write(a, o.value());
}

fn wrap(a: std.mem.Allocator, key: []const u8, v: Value) Value {
    var m = cbor.MapBuilder.init(a);
    m.put(key, v) catch fail("oom");
    return m.value();
}

fn subscribe(a: std.mem.Allocator, req: Value, f: []const u8) void {
    const name = Value.bytesOf(req.get("body")) orelse fail("no body");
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
    const func = Value.str(in.get("class")) orelse fail("no class");
    const arr = in.get("arrival") orelse fail("no arrival");
    const req = arr.get("request") orelse Value.null;
    if (std.mem.eql(u8, func, "on")) {
        subscribe(a, req, "heard");
        return 0;
    }
    if (std.mem.eql(u8, func, "onfail")) {
        subscribe(a, req, "fails");
        return 0;
    }
    if (std.mem.eql(u8, func, "heard")) {
        const firing = arr.get("firing") orelse fail("no firing");
        const rec = firing.get("record") orelse fail("no record");
        var m = cbor.MapBuilder.init(a);
        m.put("event", cbor.string("listen/heard")) catch fail("oom");
        m.put("box", firing.get("name") orelse Value.null) catch fail("oom");
        m.put("record", rec) catch fail("oom");
        m.put("passed", firing.get("passed") orelse fail("no passed")) catch fail("oom");
        m.put("id", firing.get("id") orelse fail("no id")) catch fail("oom");
        const b = cbor.encode(a, m.value()) catch fail("encode");
        if (sk.state(b.ptr, @intCast(b.len), &scratch, 0) < 0) fail("state");
        answer(a, 299, cbor.string("the reaction's"));
        return 0;
    }
    if (std.mem.eql(u8, func, "fails")) fail("a reaction that fails");
    if (std.mem.eql(u8, func, "follow")) {
        const body = cbor.decode(a, Value.bytesOf(req.get("body")) orelse fail("follow: no body")) catch fail("follow: not dag-cbor");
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
    if (std.mem.eql(u8, func, "off")) {
        const name = Value.bytesOf(req.get("body")) orelse fail("no body");
        const f = "heard";
        if (sk.off(name.ptr, @intCast(name.len), f.ptr, f.len) < 0) {
            answer(a, 200, wrap(a, "error", cbor.string(lastError())));
            return 0;
        }
        answer(a, 200, wrap(a, "off", cbor.string(name)));
        return 0;
    }
    if (std.mem.eql(u8, func, "hearself")) {
        self_(a, 1);
        const name = "listen/self";
        const f = "heard";
        if (sk.on(name.ptr, name.len, f.ptr, f.len) < 0) fail("on");
        self_(a, 2);
        answer(a, 200, wrap(a, "on", cbor.string(name)));
        return 0;
    }
    if (std.mem.eql(u8, func, "offself")) {
        self_(a, 3);
        const name = "listen/self";
        const f = "heard";
        if (sk.off(name.ptr, name.len, f.ptr, f.len) < 0) fail("off");
        answer(a, 200, wrap(a, "off", cbor.string(name)));
        return 0;
    }
    if (std.mem.eql(u8, func, "onbad")) {
        const name = Value.bytesOf(req.get("body")) orelse fail("no body");
        const f = "heard";
        if (sk.on(name.ptr, @intCast(name.len), f.ptr, f.len) < 0) fail("on");
        fail("a step that subscribes, then fails");
    }
    if (std.mem.eql(u8, func, "onoffon") or std.mem.eql(u8, func, "onoff")) {
        const name = Value.bytesOf(req.get("body")) orelse fail("no body");
        const f = "heard";
        if (sk.on(name.ptr, @intCast(name.len), f.ptr, f.len) < 0) fail("on");
        if (sk.off(name.ptr, @intCast(name.len), f.ptr, f.len) < 0) fail("off");
        if (std.mem.eql(u8, func, "onoff")) {
            answer(a, 200, wrap(a, "off", cbor.string(name)));
            return 0;
        }
        if (sk.on(name.ptr, @intCast(name.len), f.ptr, f.len) < 0) fail("on");
        answer(a, 200, wrap(a, "on", cbor.string(name)));
        return 0;
    }
    if (std.mem.eql(u8, func, "callas")) {
        const body = cbor.decode(a, Value.bytesOf(req.get("body")) orelse fail("callas: no body")) catch fail("callas: not dag-cbor");
        const ref = Value.str(body.get("ref")) orelse fail("callas: no ref");
        const nm = Value.str(body.get("name")) orelse fail("callas: no name");
        if (sk.callAs(ref.ptr, @intCast(ref.len), nm.ptr, @intCast(nm.len), &scratch, 0, &scratch, 0) < 0) {
            answer(a, 200, wrap(a, "error", cbor.string(lastError())));
            return 0;
        }
        answer(a, 200, wrap(a, "called", .{ .bool = true }));
        return 0;
    }
    fail("no such fn");
}

/// States listen/self {n}.
fn self_(a: std.mem.Allocator, n: i64) void {
    var m = cbor.MapBuilder.init(a);
    m.put("event", cbor.string("listen/self")) catch fail("oom");
    m.put("n", cbor.int(n)) catch fail("oom");
    const b = cbor.encode(a, m.value()) catch fail("encode");
    if (sk.state(b.ptr, @intCast(b.len), &scratch, 0) < 0) fail("state");
}

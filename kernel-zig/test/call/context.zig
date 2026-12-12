//! The step-context probe (wasm32-wasi; kernel-zig/test/call/build-context.sh builds it into
//! context.wasm, committed; src/runtime_test.zig runs it as the app `ctx`, its program role `ctx`).
//! Whatever runs it, it reads what it is handed (`input`), what `context()` answers, and the clock
//! (WASI `clock_time_get`, ns), and reports the three as `{input, context, now}`:
//!   as a step (input kind "step"), by class:
//!     ask    start: also makes the in-VM call `ctx.ctx.peek` and adds its answer as `callee`;
//!            done with the answer {status: 200, type: "application/cbor", body: dag-cbor report}
//!     wake   start: launches `ctx.kid` on "go" and waits on it, method `woke`; `woke` answers as
//!            `ask` does (without `callee`)
//!     kid    start: done with the report itself
//!   as a call (input kind "call"): a check (`check: true`) passes the report on ({pass: report});
//!   a read (`read: true`) answers {status: 200, type: "application/cbor", body: dag-cbor report};
//!   any other call (an in-VM call, `peek`) writes the report.
const std = @import("std");
const cbor = @import("cbor");
const Value = cbor.Value;

const sk = struct {
    extern "skein" fn input(out: [*]u8, cap: u32) i32;
    extern "skein" fn context(out: [*]u8, cap: u32) i32;
    extern "skein" fn launch(class: [*]const u8, class_len: u32, value: [*]const u8, value_len: u32, out: [*]u8, cap: u32) i32;
    extern "skein" fn call(ref: [*]const u8, ref_len: u32, arg: [*]const u8, arg_len: u32, out: [*]u8, cap: u32) i32;
    extern "skein" fn take(out: [*]u8, cap: u32) i32;
    extern "skein" fn @"error"(out: [*]u8, cap: u32) i32;
};

const wasi = struct {
    extern "wasi_snapshot_preview1" fn clock_time_get(id: u32, precision: u64, time: *u64) u16;
};

const eql = std.mem.eql;

fn io() std.Io {
    return std.Io.Threaded.global_single_threaded.io();
}

var errbuf: [1024]u8 = undefined;
var scratch: [1]u8 = undefined;

fn fail(what: []const u8) noreturn {
    const n = sk.@"error"(&errbuf, errbuf.len);
    const why = if (n > 0) errbuf[0..@min(@as(usize, @intCast(n)), errbuf.len)] else "";
    var out: [1200]u8 = undefined;
    const line = std.fmt.bufPrint(&out, "context: {s}: {s}\n", .{ what, why }) catch "context: failed\n";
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

fn write(a: std.mem.Allocator, v: Value) u8 {
    const b = cbor.encode(a, v) catch fail("encode");
    std.Io.File.stdout().writeStreamingAll(io(), b) catch {};
    return 0;
}

fn answerOf(a: std.mem.Allocator, body: Value) Value {
    var m = cbor.MapBuilder.init(a);
    m.put("status", cbor.int(200)) catch fail("oom");
    m.put("type", cbor.string("application/cbor")) catch fail("oom");
    m.put("body", .{ .bytes = cbor.encode(a, body) catch fail("encode") }) catch fail("oom");
    return m.value();
}

/// {fields: <empty>, next: {done: v}}.
fn done(a: std.mem.Allocator, v: Value) u8 {
    var n = cbor.MapBuilder.init(a);
    n.put("done", v) catch fail("oom");
    var m = cbor.MapBuilder.init(a);
    m.put("fields", .{ .bytes = "" }) catch fail("oom");
    m.put("next", n.value()) catch fail("oom");
    return write(a, m.value());
}

pub fn main() u8 {
    var arena = std.heap.ArenaAllocator.init(std.heap.wasm_allocator);
    const a = arena.allocator();
    const in = cbor.decode(a, result(a, sk.input(&scratch, 0), "input")) catch fail("input");
    const ctx = cbor.decode(a, result(a, sk.context(&scratch, 0), "context")) catch fail("context");
    var now: u64 = 0;
    _ = wasi.clock_time_get(0, 1, &now);
    var report = cbor.MapBuilder.init(a);
    report.put("input", in) catch fail("oom");
    report.put("context", ctx) catch fail("oom");
    report.put("now", cbor.int(@as(i64, @intCast(now)))) catch fail("oom");
    const kind = Value.str(in.get("kind")) orelse fail("no kind");
    if (eql(u8, kind, "call")) {
        const flag = struct {
            fn on(v: Value, key: []const u8) bool {
                const f = v.get(key) orelse return false;
                return f == .bool and f.bool;
            }
        }.on;
        if (flag(in, "check")) {
            var m = cbor.MapBuilder.init(a);
            m.put("pass", report.value()) catch fail("oom");
            return write(a, m.value());
        }
        if (flag(in, "read")) return write(a, answerOf(a, report.value()));
        return write(a, report.value());
    }
    const class = Value.str(in.get("class")) orelse fail("no class");
    const method = Value.str(in.get("method")) orelse fail("no method");
    if (eql(u8, class, "ask")) {
        const ref = "ctx.ctx.peek";
        const arg = cbor.encode(a, .null) catch fail("encode");
        const out = result(a, sk.call(ref.ptr, ref.len, arg.ptr, @intCast(arg.len), &scratch, 0), "call");
        report.put("callee", cbor.decode(a, out) catch fail("callee: not dag-cbor")) catch fail("oom");
        return done(a, answerOf(a, report.value()));
    }
    if (eql(u8, class, "wake")) {
        if (eql(u8, method, "woke")) return done(a, answerOf(a, report.value()));
        const go = cbor.encode(a, cbor.string("go")) catch fail("encode");
        const cls = "ctx.kid";
        const t = result(a, sk.launch(cls.ptr, cls.len, go.ptr, @intCast(go.len), &scratch, 0), "launch");
        var n = cbor.MapBuilder.init(a);
        n.put("wait", .{ .array = a.dupe(Value, &.{cbor.cidv(t)}) catch fail("oom") }) catch fail("oom");
        n.put("method", cbor.string("woke")) catch fail("oom");
        var m = cbor.MapBuilder.init(a);
        m.put("fields", .{ .bytes = "" }) catch fail("oom");
        m.put("next", n.value()) catch fail("oom");
        return write(a, m.value());
    }
    if (eql(u8, class, "kid")) return done(a, report.value());
    fail("no such class");
}

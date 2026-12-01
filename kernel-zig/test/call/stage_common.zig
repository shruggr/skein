//! What the chain-stage stand-ins share (chain.zig, caller.zig): the raw `skein` imports and the
//! small helpers over them, as next.zig has them.
const std = @import("std");
const cbor = @import("cbor");
const Value = cbor.Value;

pub const sk = struct {
    pub extern "skein" fn input(out: [*]u8, cap: u32) i32;
    pub extern "skein" fn get(cid: [*]const u8, cid_len: u32, out: [*]u8, cap: u32) i32;
    pub extern "skein" fn put(data: [*]const u8, len: u32, out: [*]u8, cap: u32) i32;
    pub extern "skein" fn head(name: [*]const u8, name_len: u32, out: [*]u8, cap: u32) i32;
    pub extern "skein" fn advance(name: [*]const u8, name_len: u32, tree: [*]const u8, tree_len: u32) i32;
    pub extern "skein" fn call(prog: [*]const u8, prog_len: u32, func: [*]const u8, func_len: u32, arg: [*]const u8, arg_len: u32, out: [*]u8, cap: u32) i32;
    pub extern "skein" fn take(out: [*]u8, cap: u32) i32;
    pub extern "skein" fn @"error"(out: [*]u8, cap: u32) i32;
};

pub fn io() std.Io {
    return std.Io.Threaded.global_single_threaded.io();
}

var errbuf: [1024]u8 = undefined;

pub fn lastError() []const u8 {
    const n = sk.@"error"(&errbuf, errbuf.len);
    return if (n > 0) errbuf[0..@min(@as(usize, @intCast(n)), errbuf.len)] else "";
}

pub fn fail(what: []const u8) noreturn {
    var out: [1200]u8 = undefined;
    const line = std.fmt.bufPrint(&out, "stage: {s}: {s}\n", .{ what, lastError() }) catch "stage: failed\n";
    std.Io.File.stderr().writeStreamingAll(io(), line) catch {};
    std.process.exit(1);
}

pub fn result(a: std.mem.Allocator, n0: i32, what: []const u8) []u8 {
    if (n0 < 0) fail(what);
    const n: usize = @intCast(n0);
    const big = a.alloc(u8, n) catch fail("oom");
    if (n > 0 and sk.take(big.ptr, @intCast(n)) != n0) fail("take");
    return big;
}

var scratch: [1]u8 = undefined;

pub fn input(a: std.mem.Allocator) Value {
    return cbor.decode(a, result(a, sk.input(&scratch, 0), "input")) catch fail("input");
}

pub fn putValue(a: std.mem.Allocator, v: Value) []u8 {
    const b = cbor.encode(a, v) catch fail("encode");
    return result(a, sk.put(b.ptr, @intCast(b.len), &scratch, 0), "put");
}

pub fn getValue(a: std.mem.Allocator, c: []const u8) Value {
    const b = result(a, sk.get(c.ptr, @intCast(c.len), &scratch, 0), "get");
    return cbor.decode(a, b) catch fail("decode");
}

/// A head's tree CID, or null.
pub fn head(a: std.mem.Allocator, name: []const u8) ?[]u8 {
    const r = result(a, sk.head(name.ptr, @intCast(name.len), &scratch, 0), "head");
    return if (r.len == 0) null else r;
}

pub fn advance(name: []const u8, c: []const u8) void {
    if (sk.advance(name.ptr, @intCast(name.len), c.ptr, @intCast(c.len)) < 0) fail("advance");
}

/// An in-VM call: its stdout.
pub fn call(a: std.mem.Allocator, prog: []const u8, func: []const u8, arg: Value) []u8 {
    const b = cbor.encode(a, arg) catch fail("encode");
    return result(a, sk.call(prog.ptr, @intCast(prog.len), func.ptr, @intCast(func.len), b.ptr, @intCast(b.len), &scratch, 0), "call");
}

pub fn write(a: std.mem.Allocator, v: Value) void {
    const b = cbor.encode(a, v) catch fail("encode");
    std.Io.File.stdout().writeStreamingAll(io(), b) catch {};
}

pub fn wrap(a: std.mem.Allocator, key: []const u8, v: Value) Value {
    var m = cbor.MapBuilder.init(a);
    m.put(key, v) catch fail("oom");
    return m.value();
}

pub fn reject(a: std.mem.Allocator, status: i64, code: []const u8, reason: []const u8) Value {
    var r = cbor.MapBuilder.init(a);
    r.put("status", cbor.int(status)) catch fail("oom");
    r.put("code", cbor.string(code)) catch fail("oom");
    r.put("reason", cbor.string(reason)) catch fail("oom");
    return wrap(a, "reject", r.value());
}

/// A handler's answer: {status: 200, type: "application/cbor", body: dag-cbor `body`}.
pub fn answer(a: std.mem.Allocator, body: Value) void {
    var m = cbor.MapBuilder.init(a);
    m.put("status", cbor.int(200)) catch fail("oom");
    m.put("type", cbor.string("application/cbor")) catch fail("oom");
    m.put("body", .{ .bytes = cbor.encode(a, body) catch fail("encode") }) catch fail("oom");
    write(a, m.value());
}

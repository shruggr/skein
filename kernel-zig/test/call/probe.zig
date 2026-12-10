//! A probe for the kernel's `call` (#40), wasm32-wasi: kernel-zig/test/call/build.sh
//! builds it into probe.wasm (committed; the Go host's tests run it).
//!
//! Called (input kind "call"), by `fn`:
//!   echo      stdout = arg
//!   input     stdout = the whole call input (dag-cbor)
//!   put       put(arg as dag-cbor), get it back: stdout = the CID ‖ the bytes read back
//!   head      stdout = the tree CID the head named `arg` points at ("" if none)
//!   advance   advance head "probe" to a put record {kind: "probe", arg}: fails in a kernel call
//!   spin      loops until the fuel runs out
//!   nest      arg = the probe's own CID: calls itself with fn "echo" and "nested", stdout = its answer
//!   whoami    a route handler: {status: 200, type, body: the input's first `caller`}
//!   deny      a filter (#143): {reject: {reason: "no", status: 418}}
//!   page      a filter (#143): {answer: {status: 200, type: "text/plain", body: "page"}}
//!   pass      a filter (#143): {pass: {}}
//!   fail      exits 1 with "probe: asked to fail"
//! As a step (input kind "step", a subscription's handler; its arrival a firing {name, record,
//! passed}): calls itself (the program CID in the firing's record, `probe`) with fn "advance", so
//! the in-VM call's head move is the step's; a record of kind "deploy" (#164) instead: head "probe"
//! advanced to that record, as the step read it (put again). Done with null: {fields: h'', next:
//! {done: null}}.
const std = @import("std");

const sk = struct {
    extern "skein" fn input(out: [*]u8, cap: u32) i32;
    extern "skein" fn get(cid: [*]const u8, cid_len: u32, out: [*]u8, cap: u32) i32;
    extern "skein" fn put(data: [*]const u8, len: u32, out: [*]u8, cap: u32) i32;
    extern "skein" fn head(name: [*]const u8, name_len: u32, out: [*]u8, cap: u32) i32;
    extern "skein" fn advance(name: [*]const u8, name_len: u32, tree: [*]const u8, tree_len: u32) i32;
    extern "skein" fn call(prog: [*]const u8, prog_len: u32, func: [*]const u8, func_len: u32, arg: [*]const u8, arg_len: u32, out: [*]u8, cap: u32) i32;
    extern "skein" fn take(out: [*]u8, cap: u32) i32;
    extern "skein" fn @"error"(out: [*]u8, cap: u32) i32;
};

/// The program's Io: one single-threaded WASI process, no concurrency.
fn io() std.Io {
    return std.Io.Threaded.global_single_threaded.io();
}

var errbuf: [1024]u8 = undefined;

fn fail(what: []const u8) noreturn {
    const n = sk.@"error"(&errbuf, errbuf.len);
    const m = if (n > 0) errbuf[0..@min(@as(usize, @intCast(n)), errbuf.len)] else "";
    var out: [1200]u8 = undefined;
    const line = std.fmt.bufPrint(&out, "probe: {s}: {s}\n", .{ what, m }) catch "probe: failed\n";
    std.Io.File.stderr().writeStreamingAll(io(), line) catch {};
    std.process.exit(1);
}

fn result(a: std.mem.Allocator, n0: i32, buf: []u8, what: []const u8) []u8 {
    if (n0 < 0) fail(what);
    const n: usize = @intCast(n0);
    if (n <= buf.len) return buf[0..n];
    const big = a.alloc(u8, n) catch fail("oom");
    if (sk.take(big.ptr, @intCast(n)) != n0) fail("take");
    return big;
}

/// The length of the CBOR item at b[i..] (definite lengths only: dag-cbor).
fn itemLen(b: []const u8, start: usize) usize {
    var i = start;
    const h = b[i];
    const major = h >> 5;
    const ai = h & 31;
    i += 1;
    var n: u64 = ai;
    switch (ai) {
        24 => {
            n = b[i];
            i += 1;
        },
        25 => {
            n = std.mem.readInt(u16, b[i..][0..2], .big);
            i += 2;
        },
        26 => {
            n = std.mem.readInt(u32, b[i..][0..4], .big);
            i += 4;
        },
        27 => {
            n = std.mem.readInt(u64, b[i..][0..8], .big);
            i += 8;
        },
        else => {},
    }
    switch (major) {
        2, 3 => i += @intCast(n),
        4 => for (0..@intCast(n)) |_| {
            i += itemLen(b, i);
        },
        5 => for (0..@as(usize, @intCast(n)) * 2) |_| {
            i += itemLen(b, i);
        },
        6 => i += itemLen(b, i),
        else => {},
    }
    return i - start;
}

/// The raw bytes of the value under text key `key` (the first such key at or after `from`).
fn rawAt(b: []const u8, from: usize, key: []const u8) ?[]const u8 {
    var i: usize = from;
    while (i + key.len + 1 < b.len) : (i += 1) {
        if (b[i] >> 5 != 3 or (b[i] & 31) != key.len) continue;
        if (!std.mem.eql(u8, b[i + 1 .. i + 1 + key.len], key)) continue;
        const j = i + 1 + key.len;
        return b[j .. j + itemLen(b, j)];
    }
    return null;
}

/// A dag-cbor map's text or bytes value by key: enough CBOR for the probe's own input.
fn field(b: []const u8, key: []const u8) ?[]const u8 {
    var i: usize = 0;
    while (i + key.len + 1 < b.len) : (i += 1) {
        const hdr = b[i];
        if (hdr >> 5 != 3 or (hdr & 31) != key.len) continue;
        if (!std.mem.eql(u8, b[i + 1 .. i + 1 + key.len], key)) continue;
        var j = i + 1 + key.len;
        const h = b[j];
        const major = h >> 5;
        if (major != 2 and major != 3 and major != 6) continue;
        var ai = h & 31;
        j += 1;
        if (major == 6) { // tag 42: a CID, 0x00 ‖ bytes
            if (ai != 24 or b[j] != 42) continue;
            j += 1;
            ai = b[j] & 31;
            j += 1;
        }
        var len: usize = ai;
        if (ai == 24) {
            len = b[j];
            j += 1;
        } else if (ai == 25) {
            len = std.mem.readInt(u16, b[j..][0..2], .big);
            j += 2;
        } else if (ai == 26) {
            len = std.mem.readInt(u32, b[j..][0..4], .big);
            j += 4;
        }
        const v = b[j .. j + len];
        return if (major == 6) v[1..] else v;
    }
    return null;
}

/// A step's output {fields: h'', next: {done: null}}.
const DONE = "\xa2\x66fields\x40\x64next\xa1\x64done\xf6";

pub fn main() u8 {
    var arena = std.heap.ArenaAllocator.init(std.heap.wasm_allocator);
    const a = arena.allocator();
    var buf: [65536]u8 = undefined;
    const in = a.dupe(u8, result(a, sk.input(&buf, buf.len), &buf, "input")) catch fail("oom");
    const kind = field(in, "kind") orelse fail("no kind");
    const out = std.Io.File.stdout();
    if (std.mem.eql(u8, kind, "step")) {
        // A subscription's handler: the firing's record names the probe's own CID.
        const arrival = rawAt(in, 0, "arrival") orelse fail("step: no arrival");
        const firing = rawAt(arrival, 0, "firing") orelse fail("step: no firing");
        const rec = a.dupe(u8, rawAt(firing, 0, "record") orelse fail("step: no record")) catch fail("oom");
        // #164: a record of kind "deploy" (a BEEF the door validated): head "probe" → the record
        // as the step reads it (the envelope where the bytes were), put again.
        if (field(rec, "probe") == null) if (field(rec, "kind")) |k| if (std.mem.eql(u8, k, "deploy")) {
            var cb: [128]u8 = undefined;
            const c = result(a, sk.put(rec.ptr, @intCast(rec.len), &cb, cb.len), &cb, "put");
            if (sk.advance("probe", 5, c.ptr, @intCast(c.len)) < 0) fail("advance");
            out.writeStreamingAll(io(), DONE) catch {};
            return 0;
        };
        const self = a.dupe(u8, field(rec, "probe") orelse fail("the record names no probe")) catch fail("oom");
        _ = result(a, sk.call(self.ptr, @intCast(self.len), "advance", 7, "from a step", 11, &buf, buf.len), &buf, "call advance");
        out.writeStreamingAll(io(), DONE) catch {};
        return 0;
    }
    const func = field(in, "fn") orelse fail("no fn");
    const arg = field(in, "arg") orelse "";
    if (std.mem.eql(u8, func, "echo")) {
        out.writeStreamingAll(io(), arg) catch {};
    } else if (std.mem.eql(u8, func, "input")) {
        out.writeStreamingAll(io(), in) catch {};
    } else if (std.mem.eql(u8, func, "put")) {
        var cb: [128]u8 = undefined;
        const c = a.dupe(u8, result(a, sk.put(arg.ptr, @intCast(arg.len), &cb, cb.len), &cb, "put")) catch fail("oom");
        const back = result(a, sk.get(c.ptr, @intCast(c.len), &buf, buf.len), &buf, "get");
        out.writeStreamingAll(io(), c) catch {};
        out.writeStreamingAll(io(), back) catch {};
    } else if (std.mem.eql(u8, func, "head")) {
        out.writeStreamingAll(io(), result(a, sk.head(arg.ptr, @intCast(arg.len), &buf, buf.len), &buf, "head")) catch {};
    } else if (std.mem.eql(u8, func, "advance")) {
        // {kind: "probe", arg}
        var rec = std.array_list.Managed(u8).init(a);
        rec.appendSlice(&.{ 0xa2, 0x63, 'a', 'r', 'g' }) catch fail("oom");
        if (arg.len < 24) {
            rec.append(0x60 | @as(u8, @intCast(arg.len))) catch fail("oom");
        } else {
            rec.append(0x78) catch fail("oom");
            rec.append(@intCast(arg.len)) catch fail("oom");
        }
        rec.appendSlice(arg) catch fail("oom");
        rec.appendSlice(&.{ 0x64, 'k', 'i', 'n', 'd', 0x65, 'p', 'r', 'o', 'b', 'e' }) catch fail("oom");
        var cb: [128]u8 = undefined;
        const c = result(a, sk.put(rec.items.ptr, @intCast(rec.items.len), &cb, cb.len), &cb, "put");
        if (sk.advance("probe", 5, c.ptr, @intCast(c.len)) < 0) fail("advance");
        out.writeStreamingAll(io(), c) catch {};
    } else if (std.mem.eql(u8, func, "spin")) {
        var x: u64 = 0;
        while (true) {
            x +%= 1;
            std.mem.doNotOptimizeAway(x);
        }
    } else if (std.mem.eql(u8, func, "nest")) {
        const r = result(a, sk.call(arg.ptr, @intCast(arg.len), "echo", 4, "nested", 6, &buf, buf.len), &buf, "call");
        out.writeStreamingAll(io(), r) catch {};
    } else if (std.mem.eql(u8, func, "whoami")) {
        // A front-door handler (#40): {status: 200, type: "application/octet-stream", body: <the caller's key>}.
        const caller = field(in, "caller") orelse "";
        var r = std.array_list.Managed(u8).init(a);
        r.appendSlice(&.{ 0xa3, 0x64, 'b', 'o', 'd', 'y' }) catch fail("oom");
        if (caller.len < 24) r.append(0x40 | @as(u8, @intCast(caller.len))) catch fail("oom") else r.appendSlice(&.{ 0x58, @intCast(caller.len) }) catch fail("oom");
        r.appendSlice(caller) catch fail("oom");
        r.appendSlice(&.{ 0x64, 't', 'y', 'p', 'e', 0x78, 24 }) catch fail("oom");
        r.appendSlice("application/octet-stream") catch fail("oom");
        r.appendSlice(&.{ 0x66, 's', 't', 'a', 't', 'u', 's', 0x18, 200 }) catch fail("oom");
        out.writeStreamingAll(io(), r.items) catch {};
    } else if (std.mem.eql(u8, func, "deny")) {
        // A filter (#143) that rejects: {reject: {reason: "no", status: 418}}.
        out.writeStreamingAll(io(), "\xa1\x66reject\xa2\x66reason\x62no\x66status\x19\x01\xa2") catch {};
    } else if (std.mem.eql(u8, func, "page")) {
        // A filter (#143) that answers: {answer: {body: h'page', status: 200, type: "text/plain"}}.
        out.writeStreamingAll(io(), "\xa1\x66answer\xa3\x64body\x44page\x66status\x18\xc8\x64type\x6atext/plain") catch {};
    } else if (std.mem.eql(u8, func, "pass")) {
        // A filter (#143) that passes the request on as it is: {pass: {}}.
        out.writeStreamingAll(io(), "\xa1\x64pass\xa0") catch {};
    } else if (std.mem.eql(u8, func, "fail")) {
        std.Io.File.stderr().writeStreamingAll(io(), "probe: asked to fail\n") catch {};
        return 1;
    } else fail("unknown fn");
    return 0;
}

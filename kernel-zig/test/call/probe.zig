//! A probe for the kernel's `call` (#40), wasm32-wasi: kernel-zig/test/call/build.sh
//! builds it into probe.wasm (committed; the Go host's tests run it, the app "probe").
//!
//! Called (input kind "call"), by `fn`:
//!   echo      stdout = arg
const std = @import("std");

const sk = struct {
    extern "skein" fn input(out: [*]u8, cap: u32) i32;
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

pub fn main() u8 {
    var arena = std.heap.ArenaAllocator.init(std.heap.wasm_allocator);
    const a = arena.allocator();
    var buf: [65536]u8 = undefined;
    const in = a.dupe(u8, result(a, sk.input(&buf, buf.len), &buf, "input")) catch fail("oom");
    const out = std.Io.File.stdout();
    const func = field(in, "fn") orelse fail("no fn");
    const arg = field(in, "arg") orelse "";
    if (std.mem.eql(u8, func, "echo")) {
        out.writeStreamingAll(io(), arg) catch {};
    } else fail("unknown fn");
    return 0;
}

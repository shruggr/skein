// The chain module (kernel-app section 6): the root of `zig build chain` → zig-out/chain/skein-chain.wasm.
// The chain is part of the host interface: the SDK's chain module, built to its own wasm and run by
// the host as it runs the auth and fuel modules — never inside the kernel. Its public methods and
// their wire shapes are chain_methods.zig's (headers, network, beef, proof, header, bump, spendBeef).
// The Go host's loader is gohost/chain (module.go), its committed copy gohost/chainwasm.
//
// The kernel's conventions (wasm.zig):
//   exports  skein_alloc(n) → ptr · skein_free(ptr, n) · skein_result() → ptr
//            skein_call(frame, n) → n: the answer's length in the result buffer (dag-cbor {ok} |
//            {refused}), or -(len + 1): the failure's text there (a frame that is not one, a method
//            that failed, a read's failure text)
//   imports  skein_peer.request(op, n, v, vn) → n | -(len + 1), its bytes via skein_peer.take — only
//            `chain`: the module's reads (chain_methods.zig, THE READS); skein_peer.notify(op, n, v,
//            vn) — `panic` only.
// Nothing is kept between calls but the result buffer.
const std = @import("std");
const methods = @import("chain_methods.zig");

const gpa = std.heap.wasm_allocator;

const peer = struct {
    extern "skein_peer" fn request(op: [*]const u8, op_len: usize, v: [*]const u8, v_len: usize) i32;
    extern "skein_peer" fn notify(op: [*]const u8, op_len: usize, v: [*]const u8, v_len: usize) void;
    extern "skein_peer" fn take(ptr: [*]u8) void;
};

pub const panic = std.debug.FullPanic(panicFn);

fn panicFn(msg: []const u8, _: ?usize) noreturn {
    var buf: [1024]u8 = undefined;
    const s = std.fmt.bufPrint(&buf, "chain module panic: {s}", .{msg}) catch "chain module panic";
    peer.notify("panic", 5, s.ptr, s.len);
    @trap();
}

var result: []u8 = &.{};

fn setResult(b: []const u8) i32 {
    if (result.len > 0) gpa.free(result);
    result = gpa.dupe(u8, b) catch {
        result = &.{};
        return -1;
    };
    return @intCast(result.len);
}

fn fail(msg: []const u8) i32 {
    const n = setResult(msg);
    return if (n < 0) -1 else -n - 1;
}

export fn skein_alloc(n: usize) ?[*]u8 {
    const b = gpa.alloc(u8, n) catch return null;
    return b.ptr;
}

export fn skein_free(p: [*]u8, n: usize) void {
    gpa.free(p[0..n]);
}

export fn skein_result() [*]const u8 {
    return result.ptr;
}

/// The module's reads through the host: the request's dag-cbor in, the answer's out; a host failure's
/// text is carried (the method's caller names it).
fn reads(_: *anyopaque, a: std.mem.Allocator, req: []const u8) anyerror!methods.Answer {
    const n = peer.request("chain", 5, req.ptr, req.len);
    const len: usize = @intCast(if (n < 0) -(n + 1) else n);
    const out = try a.alloc(u8, len);
    if (len > 0) peer.take(out.ptr);
    if (n < 0) return .{ .failed = out };
    return .{ .answer = out };
}

var ctx_byte: u8 = 0;

export fn skein_call(p: [*]const u8, n: usize) i32 {
    var arena = std.heap.ArenaAllocator.init(gpa);
    defer arena.deinit();
    const a = arena.allocator();
    var r = methods.Reads{ .ask = .{ .ctx = &ctx_byte, .call = reads } };
    const out = methods.handle(a, &r, p[0..n]) catch |err| {
        if (r.failed) |t| return fail(std.fmt.allocPrint(a, "chain: {s}", .{t}) catch "chain: a read failed");
        return fail(std.fmt.allocPrint(a, "chain: {s}", .{@errorName(err)}) catch "chain: failed");
    };
    return setResult(methods.cv.encode(a, out) catch return fail("chain: out of memory"));
}

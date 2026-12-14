// skein's first library module (WP-Z1): the root of `zig build auth --release` →
// zig-out/auth/skein-auth.wasm. BRC-104's reply signing (a request's x-bsv-auth-* headers are the kernel's brc104 door's, door.zig) (auth.zig; the
// BRC-103 handshake is the kernel's own operation, `kernel.session`), with the kernel's own framing (authfetch.zig) and wallet frames (signer.zig).
// A host loads it as its own wasm module; the Go host's loader is gohost/auth, its committed copy
// gohost/authwasm.
//
// The kernel's conventions (wasm.zig):
//   exports  skein_alloc(n) → ptr · skein_free(ptr, n) · skein_result() → ptr
//            skein_call(frame, n) → n: the answer's length in the result buffer (dag-cbor {ok} |
//            {error}), or -(len + 1) when the answer could not be made
//   imports  skein_peer.request(op, n, v, vn) → n | -(len + 1), its bytes via skein_peer.take — only
//            `wallet`: v and the answer are dag-cbor byte strings holding a BRC-100 request frame and
//            its result frame (wasm.zig pWallet); skein_peer.notify(op, n, v, vn) — `panic` only.
// Nothing is kept between calls but the result buffer.
const std = @import("std");
const cbor = @import("cbor");
const auth = @import("auth.zig");
const Value = cbor.Value;

const gpa = std.heap.wasm_allocator;

const peer = struct {
    extern "skein_peer" fn request(op: [*]const u8, op_len: usize, v: [*]const u8, v_len: usize) i32;
    extern "skein_peer" fn notify(op: [*]const u8, op_len: usize, v: [*]const u8, v_len: usize) void;
    extern "skein_peer" fn take(ptr: [*]u8) void;
};

pub const panic = std.debug.FullPanic(panicFn);

fn panicFn(msg: []const u8, _: ?usize) noreturn {
    var buf: [1024]u8 = undefined;
    const s = std.fmt.bufPrint(&buf, "auth module panic: {s}", .{msg}) catch "auth module panic";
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

/// The wallet through the host. A host failure comes back as a wallet error frame (code 1 and the
/// host's text), so the op's error names it.
fn wallet(_: *anyopaque, a: std.mem.Allocator, frame: []const u8) anyerror![]u8 {
    const v = try cbor.encode(a, .{ .bytes = frame });
    const n = peer.request("wallet", 6, v.ptr, v.len);
    const len: usize = @intCast(if (n < 0) -(n + 1) else n);
    const out = try a.alloc(u8, len);
    if (len > 0) peer.take(out.ptr);
    if (n < 0) {
        var f = std.array_list.Managed(u8).init(a);
        try f.append(1);
        const msg = out[0..@min(out.len, 0xfc)];
        try f.append(@intCast(msg.len));
        try f.appendSlice(msg);
        try f.append(0);
        return f.toOwnedSlice();
    }
    const ans = cbor.decode(a, out) catch return error.WalletAnswerNotDagCbor;
    return @constCast(Value.bytesOf(ans) orelse return error.WalletAnswerNotBytes);
}

var ctx_byte: u8 = 0;

export fn skein_call(p: [*]const u8, n: usize) i32 {
    var arena = std.heap.ArenaAllocator.init(gpa);
    defer arena.deinit();
    const a = arena.allocator();
    const out = auth.call(a, .{ .ctx = &ctx_byte, .call = wallet }, p[0..n]) catch |e| auth.Out{ .err = @errorName(e) };
    var m = cbor.MapBuilder.init(a);
    switch (out) {
        .ok => |v| m.put("ok", v) catch return -1,
        .err => |t| m.put("error", cbor.string(t)) catch return -1,
    }
    return setResult(cbor.encode(a, m.value()) catch return -1);
}

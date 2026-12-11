// skein's signer (plan-ka-signer.md): the root of `zig build signer --release` →
// zig-out/signer/skein-signer.wasm. The instance's wallet as the host answers it (signer_ops.zig):
// one BRC-100 request frame in, its result frame out, with the instance's key handed in by the host
// for that one call. A host loads it as its own wasm module; the Go host's loader is gohost/signer,
// its committed copy gohost/signerwasm. The host makes a FRESH instance for every call and drops it
// after: nothing of the key outlives the call.
//
// Conventions (the auth module's, auth_module.zig):
//   exports  skein_alloc(n) → ptr · skein_free(ptr, n) · skein_result() → ptr
//            skein_sign(in, n) → n: the result frame's length in the result buffer, or -(len + 1)
//            when no answer could be made (its text there). `in` is dag-cbor
//            {key: bytes(32), frame: bytes, peer?: bytes(33)}: the instance's key, the BRC-100
//            request frame, and on a shared-name host its node key's public half.
//   imports  skein_peer.request(op, n, v, vn) → n | -(len + 1), its bytes via skein_peer.take —
//            only `draw`: v is dag-cbor {n: 32}; the answer dag-cbor bytes(32), the next draw of the
//            random stream of the kernel step that made the call (only encrypt asks it); a failure's
//            text means there is no draw for this call (an encrypt answers its error frame);
//            skein_peer.notify(op, n, v, vn) — `panic` only.
const std = @import("std");
const cbor = @import("cbor");
const ops = @import("signer_ops.zig");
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
    const s = std.fmt.bufPrint(&buf, "signer module panic: {s}", .{msg}) catch "signer module panic";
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

var ctx_byte: u8 = 0;

/// The next draw, asked of the host (who asks the kernel that made the call).
fn draw(_: *anyopaque, out: *[32]u8) anyerror!void {
    // dag-cbor {n: 32}.
    const v = [_]u8{ 0xa1, 0x61, 'n', 0x18, 0x20 };
    const n = peer.request("draw", 4, &v, v.len);
    const len: usize = @intCast(if (n < 0) -(n + 1) else n);
    const ans = try gpa.alloc(u8, len);
    defer gpa.free(ans);
    if (len > 0) peer.take(ans.ptr);
    if (n < 0) return error.NoDraw;
    // dag-cbor bytes(32): 0x58 0x20 ‖ 32 bytes.
    if (ans.len != 34 or ans[0] != 0x58 or ans[1] != 0x20) return error.BadDraw;
    @memcpy(out, ans[2..34]);
}

export fn skein_sign(p: [*]const u8, n: usize) i32 {
    var arena = std.heap.ArenaAllocator.init(gpa);
    defer arena.deinit();
    const a = arena.allocator();
    const in = cbor.decode(a, p[0..n]) catch return fail("signer: the input is not dag-cbor");
    const key = Value.bytesOf(in.get("key")) orelse return fail("signer: want {key: bytes(32), frame: bytes, peer?: bytes(33)}");
    const frame = Value.bytesOf(in.get("frame")) orelse return fail("signer: want {key: bytes(32), frame: bytes, peer?: bytes(33)}");
    if (key.len != 32) return fail("signer: the key is not 32 bytes");
    const node: ?[33]u8 = if (in.get("peer")) |pv| blk: {
        const b = Value.bytesOf(pv) orelse return fail("signer: peer is not bytes");
        if (b.len != 33) return fail("signer: peer is not 33 bytes");
        break :blk b[0..33].*;
    } else null;
    const out = ops.answer(a, key[0..32].*, frame, .{ .ctx = &ctx_byte, .next = draw }, node) catch return fail("signer: out of memory");
    return setResult(out);
}

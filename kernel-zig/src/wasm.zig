// The kernel compiled to wasm (issue #35): the root of `zig build wasm` (→
// zig-out/wasm/skein-kernel.wasm): the kernel skein ships (gohost/kernelwasm) — log, scheduler,
// index, programs — with the engine and the store the host's imports (engine_host.zig,
// wasm_store.zig). An instance runs the kernel its `kernel/code` names (plan-ka-kernelcode): an
// image's etc/kernel.wasm, made the app `kernel` by the {image} call and stated by its first step
// (heads.zig install); the host reads that fact for every call. ONE ENTRY POINT (plan-ka-stage5): `skein_enter`; what the kernel asks and tells
// the host goes through `skein_peer`.
//
// Exports (pointers are into this module's memory; a result is left in the result buffer:
// skein_result() / its length the call's return value; a failure returns -(length + 1) with its
// message there):
//
//   skein_alloc(n) → ptr · skein_free(ptr, n)       buffers for arguments
//   skein_result() → ptr                            the last call's result bytes
//   skein_args() → ptr                              16 × i64: a host call's arguments / result
//   skein_enter(store, in, n) → n | < 0             ONE CALL: in dag-cbor {arrival, time (ns)} — the
//                                                   arrival one of {request: {record, base}}, {due:
//                                                   <thread>}, {answer: {from: "chain" | "sub", name,
//                                                   body}}, {image: <the boot input's ID>} — over the
//                                                   host's store `store` for this call (a view or the
//                                                   instance's writer: the kernel writes neither);
//                                                   out dag-cbor {commit: {thread, batch?}} | {response:
//                                                   {status, type, headers, body}} (scheduler.zig
//                                                   enterOutValue). What the call put (blocks, the
//                                                   format key) is in the host's buffer of the call;
//                                                   `batch` the one step it built. The host writes them
//                                                   in one write, held to every read the call made, or
//                                                   drops them. Nothing of the call is kept after it
//                                                   but the compiled modules (runner.zig).
//   skein_host_call(instance, index, nargs, memlen) → 0 | 1   a program's import (engine_host.zig)
//   skein_draw(n) → n | < 0                         the next n bytes of the random stream of the wallet
//                                                   call in progress (a signing step's), asked by the
//                                                   host's wallet while the kernel is inside `wallet`
//                                                   (plan-ka-signer 3); refused outside such a call
//
// NO GUARANTEE RESTS ON THE ORDER A HOST RUNS CALLS IN: every write is held to what its call read;
// a host may run calls beside each other and write them in any order. One step per instance at a
// time is skein's stock host's own choice, nothing the kernel relies on.
//
// Imports: `skein_engine` (engine_host.zig), `skein_store` (wasm_store.zig; the chain slice: `source(name)`
// → a read-only store id over another instance or `chain`), and `skein_peer`:
// request(op, v) → the answer (blocking: `wallet`, a BRC-100 frame to the instance's wallet — the
// door's getPublicKey for a brc104 request, and a signing thread's one step (scheduler.zig
// signStep); `brc104.sign`, the host's signer of a brc104 request's answer (door.zig
// answerSignature: the ending step's `client`, a `{response}`); `chain.check`, the chain's one host function (scheduler.zig chainSubmit: a BEEF or a
// rejection → pass | refused, its half kept by the host with the call), `chain.drop`, or a failure
// text), notify(op, v) (`say`: a log line; `panic`: the kernel's last words), take. The kernel hands
// no fact to the host: the host's store indexes what a write saves (plan-host-events.md section 9).
const std = @import("std");
const cbor = @import("cbor");
const runner = @import("runner.zig");
const scheduler = @import("scheduler.zig");
const engine_host = @import("engine_host.zig");
const WasmStore = @import("wasm_store.zig").WasmStore;
const Value = cbor.Value;

const gpa = std.heap.wasm_allocator;

const peer = struct {
    /// Blocks until answered: the answer's length (dag-cbor), or -1 (the error message's length); both via take.
    extern "skein_peer" fn request(op: [*]const u8, op_len: usize, v: [*]const u8, v_len: usize) i32;
    extern "skein_peer" fn notify(op: [*]const u8, op_len: usize, v: [*]const u8, v_len: usize) void;
    extern "skein_peer" fn take(ptr: [*]u8) void;
    /// 0.9.1: a monotonic clock in ms (`performance.now()`), for a step line's duration only.
    extern "skein_peer" fn now_ms() f64;
};

pub const std_options: std.Options = .{ .logFn = logFn };

fn logFn(comptime level: std.log.Level, comptime scope: @TypeOf(.enum_literal), comptime fmt: []const u8, args: anytype) void {
    _ = scope;
    var buf: [2048]u8 = undefined;
    const s = std.fmt.bufPrint(&buf, "[" ++ @tagName(level) ++ "] " ++ fmt, args) catch return;
    say(s);
}

pub const panic = std.debug.FullPanic(panicFn);

fn panicFn(msg: []const u8, _: ?usize) noreturn {
    var buf: [1024]u8 = undefined;
    const s = std.fmt.bufPrint(&buf, "kernel panic: {s}", .{msg}) catch "kernel panic";
    peer.notify("panic", 5, s.ptr, s.len);
    @trap();
}

fn say(line: []const u8) void {
    peer.notify("say", 3, line.ptr, line.len);
}

// ------------------------------------------------------------------ buffers

var result: []u8 = &.{};

fn setResult(b: []const u8) i32 {
    if (result.len > 0) gpa.free(result);
    result = gpa.dupe(u8, b) catch return -1;
    return @intCast(result.len);
}

fn setValue(a: std.mem.Allocator, v: Value) i32 {
    return setResult(cbor.encode(a, v) catch return -1);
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

export fn skein_args() [*]i64 {
    return &engine_host.args;
}

export fn skein_host_call(inst: i32, index: u32, nargs: u32, mem_len: u32) i32 {
    return engine_host.hostCall(inst, index, nargs, mem_len);
}

// ------------------------------------------------------------------ the call

var the_runner: ?*runner.Runner = null;
/// The runtime of the call in progress (skein_enter), for skein_draw only: set for the call's length,
/// null at any other time. Nothing else of a call outlives it.
var current: ?*scheduler.Runtime = null;
/// The last peer request's error text (owned when not empty).
var last_peer_error: []const u8 = "";

fn getRunner() !*runner.Runner {
    if (the_runner == null) the_runner = try runner.Runner.init(gpa);
    return the_runner.?;
}

/// A failure: its message in the result buffer, returned as -(length + 1).
fn fail(msg: []const u8) i32 {
    const n = setResult(msg);
    return if (n < 0) -1 else -n - 1;
}

/// ONE CALL (plan-ka-stage5): the arrival `in` over the host's store `store` — see the header. A
/// store in another format is refused; an arrival the kernel cannot take (the host's defect) fails
/// with its text; so does a failure inside (nothing the host was handed counts).
export fn skein_enter(store: u32, in: [*]const u8, n: usize) i32 {
    if (current != null) return fail("a call is in progress");
    var arena = std.heap.ArenaAllocator.init(gpa);
    defer arena.deinit();
    const a = arena.allocator();
    defer setPeerError("");
    const v = cbor.decode(a, in[0..n]) catch return fail("enter: not dag-cbor");
    const r = getRunner() catch |err| return fail(@errorName(err));
    const s = WasmStore.open(gpa, store) catch |err| return fail(@errorName(err));
    defer s.drop();
    if (s.ix.old_format) return fail(@import("index.zig").OLD_FORMAT_REFUSAL);
    const rt = scheduler.Runtime.init(gpa, s.store(), r, .{
        .ctx = @ptrCast(s),
        .wallet = pWallet,
        .say = pSay,
        .now_ns = pNow,
        .chain_check = pChainCheck,
        .chain_drop = pChainDrop,
        .brc104 = pBrc104,
    }) catch |err| return fail(@errorName(err));
    defer rt.deinit();
    current = rt;
    defer current = null;
    const out = rt.enter(a, v) catch |err| return fail(@errorName(err));
    // The first step an instance builds carries the store's format key (index.zig formatPut).
    if (out == .commit and out.commit.step != null) s.ix.formatPut() catch |err| return fail(@errorName(err));
    const ov = (scheduler.enterOutValue(a, out) catch |err| return fail(@errorName(err))) orelse return fail(out.invalid);
    return setValue(a, ov);
}

/// plan-ka-signer 3: the next n bytes of the random stream of the wallet call in progress
/// (scheduler.zig Runtime.drawing: the signing step's), into the result buffer — asked by the host's
/// wallet, re-entrantly, while the kernel is inside its `wallet` request. No call in progress, or no
/// wallet call drawing: refused (the host's defect; it fails that wallet call).
export fn skein_draw(n: usize) i32 {
    const rt = current orelse return fail("no wallet call is drawing");
    const buf = gpa.alloc(u8, n) catch return fail("out of memory");
    defer gpa.free(buf);
    rt.draw(buf) catch return fail("no wallet call is drawing");
    return setResult(buf);
}

fn setPeerError(text: []const u8) void {
    if (last_peer_error.len > 0) gpa.free(last_peer_error);
    last_peer_error = if (text.len > 0) gpa.dupe(u8, text) catch "" else "";
}

fn request(a: std.mem.Allocator, op: []const u8, v: Value) !Value {
    const b = try cbor.encode(a, v);
    const n = peer.request(op.ptr, op.len, b.ptr, b.len);
    const len: usize = @intCast(if (n < 0) -(n + 1) else n);
    // n >= 0: the answer; n < 0: -(message length) - 1
    const out = try a.alloc(u8, len);
    if (len > 0) peer.take(out.ptr);
    if (n < 0) {
        setPeerError(out);
        return error.PeerError;
    }
    return try cbor.decode(a, out);
}

fn pWallet(_: *anyopaque, a: std.mem.Allocator, fr: []const u8) anyerror![]u8 {
    const r = try request(a, "wallet", .{ .bytes = fr });
    return @constCast(Value.bytesOf(r) orelse return error.BadAnswer);
}

/// The chain's one host function, `chain.check` (scheduler.zig chainSubmit): the request's dag-cbor
/// in, the answer's out; a host failure's text is carried (the caller names it).
fn pChainCheck(_: *anyopaque, a: std.mem.Allocator, req: []const u8) anyerror!scheduler.PeerAnswer {
    const n = peer.request("chain.check", 11, req.ptr, req.len);
    const len: usize = @intCast(if (n < 0) -(n + 1) else n);
    const out = try a.alloc(u8, len);
    if (len > 0) peer.take(out.ptr);
    if (n < 0) return .{ .failed = out };
    return .{ .answer = out };
}

/// plan-ka-brc104: the brc104 answer's signer, `brc104.sign` (door.zig answerSignature): the
/// answer's dag-cbor in, the signature's out; a host failure's text is carried (the answer then
/// stands unsigned).
fn pBrc104(_: *anyopaque, a: std.mem.Allocator, req: []const u8) anyerror!@import("door.zig").SignAnswer {
    const n = peer.request("brc104.sign", 11, req.ptr, req.len);
    const len: usize = @intCast(if (n < 0) -(n + 1) else n);
    const out = try a.alloc(u8, len);
    if (len > 0) peer.take(out.ptr);
    if (n < 0) return .{ .failed = out };
    return .{ .answer = out };
}

/// plan-ka-chain 8 (M-15): the step running made chain calls and ends failed — the host drops the
/// call's chain half (what they would record). A host failure fails the call (nothing written).
fn pChainDrop(_: *anyopaque) anyerror!void {
    const n = peer.request("chain.drop", 10, "".ptr, 0);
    if (n < 0) {
        const len: usize = @intCast(-(n + 1));
        const out = try gpa.alloc(u8, len);
        defer gpa.free(out);
        if (len > 0) peer.take(out.ptr);
        setPeerError(out);
        return error.PeerError;
    }
    if (n > 0) {
        var buf: [64]u8 = undefined;
        if (n <= buf.len) peer.take(&buf) else return error.BadAnswer;
    }
}

/// 0.9.1: the monotonic clock for a step line's duration (never recorded).
fn pNow(_: *anyopaque) u64 {
    const ms = peer.now_ms();
    return if (ms > 0) @intFromFloat(ms * 1e6) else 0;
}

fn pSay(_: *anyopaque, line: []const u8) void {
    say(line);
}

// The kernel compiled to wasm (issue #35): the root of `zig build wasm` (→
// zig-out/wasm/skein-kernel.wasm): the kernel the Go host embeds (gohost/kernelwasm) — log,
// scheduler, index, programs — with the engine and the store the host's imports (engine_host.zig,
// wasm_store.zig). Its ops are exported here as functions; what the kernel asks and tells the host
// goes through `skein_peer`.
//
// Exports (pointers are into this module's memory; a result is left in the result buffer:
// skein_result() / its length the call's return value; a failure returns -(length + 1) with its
// message there):
//
//   skein_alloc(n) → ptr · skein_free(ptr, n)       buffers for arguments
//   skein_result() → ptr                            the last call's result bytes
//   skein_args() → ptr                              16 × i64: a host call's arguments / result
//   skein_open(store) → 0 | < 0                     a WRITER over the host's store `store` (WP-K1:
//                                                   nothing loaded, nothing run — a due
//                                                   thread runs by the `due` op); a store in an older
//                                                   format is refused, not read
//   skein_open_view(store) → 0 | < 0                a VIEW: read only, over the host's store `store` (a view
//                                                   the host made: its reads at one snapshot); reads and
//                                                   CHECK; an op that writes is refused "a view writes nothing"
//   skein_close() → 0                               drop what is open (an instance or a view) without
//                                                   writing; the compiled modules are kept (one open at a
//                                                   time: a second is refused "already open")
//   skein_put_block(cid, n, bytes, n) → 0 | < 0     a block, checked against its CID (the loader's pre-fill;
//                                                   written at once, in a write of its own)
//   skein_get_block(cid, n) → n | -1                a block's bytes
//   skein_call(frame, n) → n                        an op: {op, v} → {ok} | {error, rejected?} — get put has
//                                                   putblock image head routes check commit due
//                                                   call … (kernel-zig/README.md, "The host surface")
//   skein_boot(src, dst, args, n) → n | < 0         WP-K6b: an instance made from a tree of files (A6): the
//                                                   files' git blobs in store `src`, the new instance's store
//                                                   `dst` (no step); args dag-cbor {image, apps,
//                                                   identity, handle, time} → {genesis, tree, apps} |
//                                                   {need: [<entry>]} (the instance's first step
//                                                   written, at `time`); nothing open before or after
//                                                   (session.zig boot)
//   skein_host_call(instance, index, nargs, memlen) → 0 | 1   a program's import (engine_host.zig)
//   skein_draw(n) → n | < 0                         the next n bytes of the random stream of the wallet
//                                                   call in progress (a signing step's), asked by the
//                                                   host's wallet while the kernel is inside `wallet`
//                                                   (plan-ka-signer 3); refused outside such a call
//
// Imports: `skein_engine` (engine_host.zig), `skein_store` (wasm_store.zig; the chain slice: `source(name)`
// → a read-only store id over another instance or `chain`), and `skein_peer`:
// request(op, v) → the answer (blocking: `wallet`, a BRC-100 frame to the instance's wallet — the
// door's getPublicKey for a brc104 request, and a signing thread's one step (scheduler.zig
// signStep); `chain.check`, the chain's one
// host function (scheduler.zig chainSubmit: a BEEF or a rejection → pass | refused, its half kept by
// the host with the call), or a failure text), notify(op, v)
// (`say`: a log line; `panic`: the kernel's last words), take. The kernel hands no fact to the host:
// the host's store indexes what a write saves (plan-host-events.md section 9).
const std = @import("std");
const cbor = @import("cbor");
const cidm = @import("cid");
const logm = @import("log.zig");
const heads = @import("heads.zig");
const runner = @import("runner.zig");
const scheduler = @import("scheduler.zig");
const storem = @import("store.zig");
const engine_host = @import("engine_host.zig");
const dispatchm = @import("dispatch.zig");
const WasmStore = @import("wasm_store.zig").WasmStore;
const indexm = @import("index.zig");
const session = @import("session.zig");
const boot_rules = @import("boot_rules.zig");
const program = @import("program.zig");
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

// ------------------------------------------------------------------ the instance

var the_runner: ?*runner.Runner = null;
var ws: ?*WasmStore = null;
/// What is open (WP-K1): a writer or a view over `ws`; its runtime is `sess.rt`.
var sess: ?*session.Session = null;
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

/// A writer at the store's `log` pointer (WP-K1: session.zig). Refused while anything is open; a store
/// in an older format is refused and dropped unwritten.
export fn skein_open(store: u32) i32 {
    if (sess != null) return fail("already open");
    const s = WasmStore.open(gpa, store, false) catch |err| return fail(@errorName(err));
    return begin(s, .writer, .{
        .ctx = @ptrCast(s),
        .wallet = pWallet,
        .say = pSay,
        .now_ns = pNow,
        .chain_check = pChainCheck,
        .chain_drop = pChainDrop,
    });
}

/// A view: read only, over the host's store `store` (the host's view of the instance's set: its reads
/// at one snapshot). Its peers: the wallet (the brc104 check's getPublicKey), the chain's one host
/// function (its `kernel.beef` check and `kernel.reject`) and say.
export fn skein_open_view(store: u32) i32 {
    if (sess != null) return fail("already open");
    const s = WasmStore.open(gpa, store, true) catch |err| return fail(@errorName(err));
    return begin(s, .view, .{ .ctx = @ptrCast(s), .wallet = pWallet, .say = pSay, .chain_check = pChainCheck });
}

/// The session over `s`, or the refusal: on any failure `s` is dropped (never committed: a refused
/// older-format store stays as it was) and nothing is open.
fn begin(s: *WasmStore, kind: session.Kind, peers: scheduler.Peers) i32 {
    const r = getRunner() catch |err| {
        s.drop();
        return fail(@errorName(err));
    };
    const o = session.open(gpa, s.ix, r, peers, kind) catch |err| {
        s.drop();
        return fail(@errorName(err));
    };
    switch (o) {
        .refused => |why| {
            s.drop();
            return fail(why);
        },
        .ok => |x| {
            ws = s;
            sess = x;
        },
    }
    return 0;
}

/// plan-ka-signer 3: the next n bytes of the random stream of the wallet call in progress
/// (scheduler.zig Runtime.drawing: the signing step's), into the result buffer — asked by the host's
/// wallet, re-entrantly, while the kernel is inside its `wallet` request. Nothing open, or no wallet
/// call drawing: refused (the host's defect; it fails that wallet call).
export fn skein_draw(n: usize) i32 {
    const s = sess orelse return fail("no wallet call is drawing");
    const buf = gpa.alloc(u8, n) catch return fail("out of memory");
    defer gpa.free(buf);
    s.rt.draw(buf) catch return fail("no wallet call is drawing");
    return setResult(buf);
}

/// Drop what is open — the instance or view (its runtime freed, its store dropped WITHOUT a commit) —
/// and the last peer error. The runner (compiled modules) stays. Always 0.
export fn skein_close() i32 {
    if (sess) |x| x.close();
    sess = null;
    if (ws) |s| s.drop();
    ws = null;
    setPeerError("");
    return 0;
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

/// plan-ka-chain 8 (M-15): the step running made chain calls and ends failed — the host drops the
/// frame's chain half (what they would record). A host failure fails the call (nothing written).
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

// ------------------------------------------------------------------ blocks

export fn skein_put_block(c: [*]const u8, cn: usize, b: [*]const u8, bn: usize) i32 {
    const s = ws orelse return fail("no store open");
    if (sess) |x| if (x.refusal("putblock")) |why| return fail(why);
    const cid = c[0..cn];
    const bytes = b[0..bn];
    if (!cidm.isValid(cid) or !cidm.hashMatches(cid, bytes)) return fail("the bytes do not match the CID");
    putNow(s.store(), cid, bytes) catch |err| return fail(@errorName(err));
    return 0;
}

export fn skein_get_block(c: [*]const u8, cn: usize) i32 {
    const s = ws orelse return fail("no store open");
    var arena = std.heap.ArenaAllocator.init(gpa);
    defer arena.deinit();
    const b = (s.store().bytes(arena.allocator(), c[0..cn]) catch |err| return fail(@errorName(err))) orelse return -1;
    return setResult(b);
}

/// The loader's pre-fill: a block in a write of its own (index.zig: a blocks-only write moves no
/// pointer); on a failure nothing of it is written.
fn putNow(s: storem.Store, cid: []const u8, bytes: []const u8) !void {
    errdefer s.rollback();
    try s.putBlock(cid, bytes);
    try s.commit();
}

// ------------------------------------------------------------------ the ops

fn reply(a: std.mem.Allocator, ok: ?Value, err: ?[]const u8, rejected: ?[]const u8) i32 {
    var m = cbor.MapBuilder.init(a);
    if (ok) |v| m.put("ok", v) catch return -1 else if (err == null) m.put("ok", .null) catch return -1;
    m.put("error", cbor.optStr(err)) catch return -1;
    m.put("rejected", cbor.optStr(rejected)) catch return -1;
    return setValue(a, m.value());
}

export fn skein_call(p: [*]const u8, n: usize) i32 {
    var arena = std.heap.ArenaAllocator.init(gpa);
    defer arena.deinit();
    const a = arena.allocator();
    const f = cbor.decode(a, p[0..n]) catch return reply(a, null, "frame: not dag-cbor", null);
    const op = Value.str(f.get("op")) orelse return reply(a, null, "frame: no op", null);
    return handleOp(a, op, f.get("v") orelse .null) catch |err| reply(a, null, @errorName(err), null);
}

/// WP-K2: a failed write's frame — `{error: <the error's name>, rejected: null, failed: {code:
/// "ERR_NOT_APPENDED"}}` (scheduler.zig failedValue): nothing of it is written.
fn replyFailed(a: std.mem.Allocator, err: anyerror) i32 {
    var m = cbor.MapBuilder.init(a);
    m.put("error", cbor.string(@errorName(err))) catch return -1;
    m.put("rejected", .null) catch return -1;
    m.put("failed", scheduler.failedValue(a) catch return -1) catch return -1;
    return setValue(a, m.value());
}

fn handleOp(a: std.mem.Allocator, op: []const u8, v: Value) !i32 {
    const eq = std.mem.eql;
    const se = sess orelse return reply(a, null, "no store open", null);
    if (se.refusal(op)) |why| return reply(a, null, why, null);
    const r = se.rt;
    const s = r.store;
    if (eq(u8, op, "has")) {
        const c = Value.cidOf(v) orelse return error.BadRequest;
        return reply(a, .{ .bool = try s.has(c) }, null, null);
    }
    if (eq(u8, op, "putblock")) {
        // The loader's pre-fill (issue #4): a block minted elsewhere, hash-checked against its CID.
        const c = Value.cidOf(v.get("cid")) orelse return error.BadRequest;
        const b = Value.bytesOf(v.get("bytes")) orelse return error.BadRequest;
        if (!cidm.hashMatches(c, b)) return reply(a, null, try std.fmt.allocPrint(a, "putblock: bytes do not hash to {s}", .{try cidm.format(a, c)}), null);
        try putNow(s, c, b);
        return reply(a, cbor.cidv(c), null, null);
    }
    if (eq(u8, op, "routes")) {
        // The route table as it stands: {rows}.
        var m = cbor.MapBuilder.init(a);
        try m.put("rows", try dispatchm.valueOf(a, try dispatchm.current(a, s, null)));
        return reply(a, m.value(), null, null);
    }
    if (eq(u8, op, "get")) {
        const c = Value.cidOf(v) orelse return error.BadRequest;
        return reply(a, (try s.get(a, c)) orelse .null, null, null);
    }
    if (eq(u8, op, "put")) {
        const blk = try cbor.block(a, v);
        try putNow(s, blk.cid, blk.bytes);
        return reply(a, cbor.cidv(blk.cid), null, null);
    }
    // WP-K2: after a failed write, the ops that write answer it until the kernel is closed.
    if (r.failed) |err| for ([_][]const u8{ "image", "due" }) |w| {
        if (eq(u8, op, w)) return replyFailed(a, err);
    };
    // Kernel-app stage 4 (A4): the instance's first step made from an image record already put —
    // {image: <its CID>, time: [sec, nsec]} — as boot makes it after its puts (scheduler.zig
    // firstStep); the answer is the image's thread.
    if (eq(u8, op, "image")) {
        const img = Value.cidOf(v.get("image")) orelse return error.BadRequest;
        const time = logm.stampOf(v.get("time")) orelse return error.BadRequest;
        return switch (r.firstStep(a, img, time) catch |err| {
            if (r.failed != null) return replyFailed(a, err);
            return err;
        }) {
            .made => |m| reply(a, cbor.cidv(m.thread), null, null),
            .invalid => |m| reply(a, null, m, null),
        };
    }
    if (eq(u8, op, "head")) {
        const name = Value.str(v) orelse return error.BadRequest;
        return reply(a, cbor.optCid(try heads.latest(a, s, null, name)) orelse .null, null, null);
    }
    if (eq(u8, op, "check")) {
        // CHECK (SPEC 4): reads only, nothing written — {refused} | {ready} | {read} | {thread}.
        const out = try r.check(a, v);
        if (try scheduler.checkOutValue(a, out)) |x| return reply(a, x, null, null);
        return reply(a, null, out.invalid, null);
    }
    if (eq(u8, op, "commit")) {
        // COMMIT (SPEC 4): the admitting step, one write; its thread is due
        // (kernel-app stage 3) — {committed} | {refused} | {again} | {thread}.
        const out = try r.commit(a, v);
        if (out == .failed) return replyFailed(a, out.failed.err);
        if (try scheduler.commitOutValue(a, out)) |x| return reply(a, x, null, null);
        return reply(a, null, out.invalid, null);
    }
    if (eq(u8, op, "due")) {
        // Kernel-app stage 3: a due call — the thread (its CID) runs its one next step in a write
        // of its own when it is due, else nothing is written (scheduler.zig due) —
        // {stepped, state}: state its answerOf state after the call. The argument: {thread, time:
        // [sec, nsec]} — the host's clock for this call (kernel-app stage 4: the step's `at` and its
        // clock; a rerun inside the call keeps it).
        const t = Value.cidOf(v.get("thread")) orelse return error.BadRequest;
        const time = logm.stampOf(v.get("time")) orelse return error.BadRequest;
        const out = r.due(t, time) catch |err| {
            if (r.failed != null) return replyFailed(a, err);
            return err;
        };
        var m = cbor.MapBuilder.init(a);
        try m.put("stepped", .{ .bool = out == .stepped });
        try m.put("state", cbor.string((try r.answerOf(a, t)).state));
        return reply(a, m.value(), null, null);
    }
    if (eq(u8, op, "call")) {
        // The kernel's `call` (#40): {program: <cid>, fn, arg, caller?, now} → {ok, result | error, fuel}.
        if ((try scheduler.Runtime.selfOf(a, s, null)) == null) return reply(a, null, "call: no first step", null);
        const prog = Value.cidOf(v.get("program")) orelse return reply(a, null, "call: `program` is a program record's CID", null);
        const now = Value.intOf(v.get("now")) orelse return reply(a, null, "call: `now` (ms) is required", null);
        const res = try r.call(a, prog, Value.str(v.get("fn")) orelse return error.BadRequest, Value.bytesOf(v.get("arg")) orelse "", Value.bytesOf(v.get("caller")), @intCast(now));
        var m = cbor.MapBuilder.init(a);
        try m.put("ok", .{ .bool = res.ok });
        if (res.ok) try m.put("result", .{ .bytes = res.result }) else try m.put("error", cbor.string(res.err));
        try m.put("fuel", cbor.int(res.fuel));
        return reply(a, m.value(), null, null);
    }
    if (eq(u8, op, "answer")) {
        // Design 2d: the response of a thread (its CID; the id `kernel/thread/<id>` names) —
        // {answer?}: once its latest step ended, its answer (done: the handler's; failed: a 500 with
        // its error; scheduler.zig answerOf); none while it has not. No such thread: no
        // `kernel/thread/<id>` statement. For the host serving its request.
        const t = Value.cidOf(v) orelse return error.BadRequest;
        if ((try scheduler.Runtime.lastStepIn(a, s, t)) == null) return reply(a, null, "answer: no such thread", null);
        return reply(a, try scheduler.answerValue(r, a, t), null, null);
    }
    if (eq(u8, op, "events")) {
        // The event index read programs make (program.zig eventsRead), for the host; with `source`,
        // another instance's or the chain's (the chain slice: {name, version, cid, record} rows).
        const q = switch (program.eventsQueryOfValue(v)) {
            .ok => |x| x,
            .bad => |why| return reply(a, null, why, null),
        };
        return reply(a, try program.eventsValue(a, s, q), null, null);
    }
    return reply(a, null, "unknown op", null);
}

// ------------------------------------------------------------------ boot (WP-K6b)

/// The files' source for skein_boot: the host's store `id`, read by CID (no index over it, nothing
/// written to it).
const BootSource = struct {
    id: u32,
    fn get(ctx: *anyopaque, a: std.mem.Allocator, cid: []const u8) std.mem.Allocator.Error!?[]const u8 {
        const r: *BootSource = @ptrCast(@alignCast(ctx));
        return WasmStore.readBlock(r.id, a, cid);
    }
};

/// skein_boot(src, dst, args, n): an instance made from a tree of files (step1-plan A6 as K6a built
/// it; session.zig boot). Refused while anything is open; nothing is open after it. The answer:
/// {entry, genesis, tree, apps} (made) | {need: [<entry>]} (nothing written: give those
/// entries' files and call again); < 0: a refusal (nothing written) or "boot: <error>" (a failure
/// after writing began: the host deletes `dst`).
export fn skein_boot(src: u32, dst: u32, args: [*]const u8, args_len: usize) i32 {
    if (sess != null) return fail("already open");
    var arena = std.heap.ArenaAllocator.init(gpa);
    defer arena.deinit();
    const a = arena.allocator();
    const v = cbor.decode(a, args[0..args_len]) catch return fail("args malformed: not dag-cbor");
    const r = getRunner() catch |err| return bootFailed(a, err);
    const d = WasmStore.open(gpa, dst, false) catch |err| return bootFailed(a, err);
    defer d.drop();
    var bs = BootSource{ .id = src };
    const out = session.boot(gpa, a, d.ix, r, .{
        .ctx = @ptrCast(d),
        .wallet = pWallet,
        .say = pSay,
        .now_ns = pNow,
    }, .{ .ctx = &bs, .getFn = BootSource.get }, v) catch |err| return bootFailed(a, err);
    if (out == .refused) return fail(out.refused);
    return setValue(a, (session.bootValue(a, out) catch |err| return bootFailed(a, err)).?);
}

fn bootFailed(a: std.mem.Allocator, err: anyerror) i32 {
    return fail(std.fmt.allocPrint(a, "boot: {s}", .{@errorName(err)}) catch "boot: failed");
}

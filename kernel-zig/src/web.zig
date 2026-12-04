// The kernel compiled to wasm (issue #35): the root of `zig build web` (→
// zig-out/web/skein-kernel.wasm). The same kernel as `skein-kernel host` — log, scheduler, index,
// programs — with the engine and the store behind the JS shim (engine_v8.zig, web_store.zig): what
// the Node host runs on a worker thread per instance (src/host/wasm-kernel.ts, wasm-worker.ts).
// The ops `host.zig` takes as frames are exported here as functions; what the kernel asks and
// tells the host it asks and tells the shim (`skein_peer`).
//
// Exports (pointers are into this module's memory; a result is left in the result buffer:
// skein_result() / its length the call's return value; a failure returns -(length + 1) with its
// message there):
//
//   skein_alloc(n) → ptr · skein_free(ptr, n)       buffers for arguments
//   skein_result() → ptr                            the last call's result bytes
//   skein_args() → ptr                              16 × i64: a host call's arguments / result
//   skein_open(store) → 0 | < 0                     a WRITER over the shim's store `store`, at its `log`
//                                                   pointer (WP-K1: genesis and cursor read, started; no
//                                                   resume — skein_start does that); a store in an older
//                                                   format is refused, not read
//   skein_open_view(store) → 0 | < 0                a VIEW: read only, over the shim's store `store` (a view
//                                                   the host made: its reads at one snapshot); reads and
//                                                   CHECK; an op that writes is refused "a view writes nothing"
//   skein_close() → 0                               drop what is open (an instance, a view, the chain
//                                                   holder) without writing; the compiled modules are kept
//                                                   (one open at a time: a second is refused "already open")
//   skein_open_chain(store, net, n) → 0 | < 0       this module as the host's chain holder (#156) over store `store`
//   skein_put_block(cid, n, bytes, n) → 0 | < 0     a block, checked against its CID (the loader's pre-fill;
//                                                   written at once, in a write of its own)
//   skein_get_block(cid, n) → n | -1                a block's bytes
//   skein_start() → n                               resume what the last run left, then the step loop (the
//                                                   drain); once per instance per host process
//   skein_drain() → n                               process everything appended (the step loop)
//   skein_state() → n                               dag-cbor {log, cursor}
//   skein_call(frame, n) → n                        an op: {op, v} → {ok} | {error, rejected?} — tip get put has
//                                                   putblock append head genesis routes check commit call
//                                                   idle state rebuild; a chain holder's headers chain-import chain
//                                                   chain-holds chain-at (kernel-zig/README.md, "The host surface")
//   skein_boot(src, dst, args, n) → n | < 0         WP-K6b: an instance made from a tree of files (A6): the
//                                                   files' git blobs in store `src`, the new instance's store
//                                                   `dst` (no `log` pointer); args dag-cbor {image, apps,
//                                                   identity, handle, domain, network?, time} → {entry,
//                                                   genesis, tree, apps, own_chain} | {need: [<entry>]};
//                                                   nothing open before or after (session.zig boot)
//   skein_replay(src, dst) → n                      `skein-kernel replay`: the source store's log into dst, no
//                                                   wallet; the same JSON report
//   skein_host_call(instance, index, nargs, memlen) → 0 | 1   a program's import (engine_v8.zig)
//
// Imports: `skein_engine` (engine_v8.zig), `skein_store` (web_store.zig), and `skein_peer`:
// request(op, v) → the answer (blocking: `wallet`, the signer; WP-K5 `chain`, the chain service —
// v dag-cbor {op: "register", body, callback} | {op: "state"}), notify(op, v) (emit: an event for the host to
// carry out; answered: a request's thread came to rest after its commit; say), take.
const std = @import("std");
const cbor = @import("cbor");
const cidm = @import("cid");
const logm = @import("log.zig");
const runner = @import("runner.zig");
const scheduler = @import("scheduler.zig");
const storem = @import("store.zig");
const engine_v8 = @import("engine_v8.zig");
const dispatchm = @import("dispatch.zig");
const copylog = @import("copylog.zig");
const host_chain = @import("host_chain.zig");
const chainlib = @import("chainlib");
const WebStore = @import("web_store.zig").WebStore;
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

fn notifyValue(op: []const u8, v: Value) void {
    var arena = std.heap.ArenaAllocator.init(gpa);
    defer arena.deinit();
    const b = cbor.encode(arena.allocator(), v) catch return;
    peer.notify(op.ptr, op.len, b.ptr, b.len);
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
    return &engine_v8.args;
}

export fn skein_host_call(inst: i32, index: u32, nargs: u32, mem_len: u32) i32 {
    return engine_v8.hostCall(inst, index, nargs, mem_len);
}

// ------------------------------------------------------------------ the host chain (#156)

/// The host chain's holder, when this module was opened as one (skein_open_chain): the header chain
/// a host keeps once for all its instances, in a store of its own (the host's `host/chain` set).
var hc: ?*host_chain.HostChain = null;

/// skein_open_chain(store, network, n) → 0 | < 0: this module as the host's chain holder over the
/// shim's store `store` (no instance, no runtime); `network` main | test | regtest. Its ops then are
/// skein_call's `headers {raws}`, `chain-import {root, store}` (an image's chain/headers, whose
/// blocks the shim's store `store` holds — an instance's set) and `chain`, as host.zig's frames.
export fn skein_open_chain(store: u32, net: [*]const u8, net_len: usize) i32 {
    if (sess != null or hc != null) return fail("already open");
    const network = chainlib.chain.Network.parse(net[0..net_len]) orelse return fail("the network is main, test or regtest");
    const s = WebStore.bare(gpa, store) catch |err| return fail(@errorName(err));
    const h = gpa.create(host_chain.HostChain) catch |err| return fail(@errorName(err));
    h.* = host_chain.HostChain.init(s.backend(), network, std.Io.failing);
    hc = h;
    return 0;
}

const SetReader = struct {
    id: u32,
    fn get(ctx: *anyopaque, a: std.mem.Allocator, cid: []const u8) anyerror!?[]u8 {
        const r: *SetReader = @ptrCast(@alignCast(ctx));
        return WebStore.readBlock(r.id, a, cid);
    }
};

fn chainOp(a: std.mem.Allocator, op: []const u8, v: Value) !i32 {
    const h = hc orelse return reply(a, null, try std.fmt.allocPrint(a, "{s}: this module holds no host chain (skein_open_chain)", .{op}), null);
    var rd: SetReader = undefined;
    var from: ?host_chain.Reader = null;
    if (std.mem.eql(u8, op, "chain-import")) if (Value.intOf(v.get("store"))) |id| {
        rd = .{ .id = @intCast(id) };
        from = .{ .ctx = &rd, .get = SetReader.get };
    };
    const ans = host_chain.run(h, a, op, v, from) catch |err| return reply(a, null, try std.fmt.allocPrint(a, "{s}: {s}", .{ op, @errorName(err) }), null);
    return reply(a, ans, null, null);
}

// ------------------------------------------------------------------ the instance

var the_runner: ?*runner.Runner = null;
var ws: ?*WebStore = null;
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
    if (sess != null or hc != null) return fail("already open");
    const s = WebStore.open(gpa, store, false) catch |err| return fail(@errorName(err));
    return begin(s, .writer, .{
        .ctx = @ptrCast(s),
        .wallet = pWallet,
        .emit = pEmit,
        .on_answer = pOnAnswer,
        .say = pSay,
        .now_ns = pNow,
        .chain = pChain,
    });
}

/// A view: read only, over the shim's store `store` (the host's view of the instance's set: its reads
/// at one snapshot). Its peers: the wallet (the brc104 and signed checks), the chain service (WP-K5)
/// and say; nothing is emitted from a view.
export fn skein_open_view(store: u32) i32 {
    if (sess != null or hc != null) return fail("already open");
    const s = WebStore.open(gpa, store, true) catch |err| return fail(@errorName(err));
    return begin(s, .view, .{ .ctx = @ptrCast(s), .wallet = pWallet, .say = pSay, .chain = pChain });
}

/// The session over `s`, or the refusal: on any failure `s` is dropped (never committed: a refused
/// older-format store stays as it was) and nothing is open.
fn begin(s: *WebStore, kind: session.Kind, peers: scheduler.Peers) i32 {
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

/// Drop what is open — the instance or view (its runtime freed, its store dropped WITHOUT a commit) or
/// the chain holder — and the last peer error. The runner (compiled modules) stays. Always 0.
export fn skein_close() i32 {
    if (sess) |x| x.close();
    sess = null;
    if (ws) |s| s.drop();
    ws = null;
    if (hc) |h| {
        // The bare WebStore skein_open_chain made it over (WebStore.bare: no index).
        gpa.destroy(@as(*WebStore, @ptrCast(@alignCast(h.backend.ctx))));
        gpa.destroy(h);
    }
    hc = null;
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

/// WP-K5: the chain service: the request's `v` is the dag-cbor map itself; a host failure's text is
/// carried (the refusal or the import's error names it).
fn pChain(_: *anyopaque, a: std.mem.Allocator, req: Value) anyerror!scheduler.PeerAnswer {
    const v = request(a, "chain", req) catch |err| switch (err) {
        error.PeerError => return .{ .failed = try a.dupe(u8, last_peer_error) },
        else => return err,
    };
    return .{ .answer = v };
}


/// A request's thread came to rest after its `commit` was answered: the `answered` notice.
fn pOnAnswer(_: *anyopaque, thread: []const u8, entry: []const u8) void {
    var arena = std.heap.ArenaAllocator.init(gpa);
    defer arena.deinit();
    const r = (sess orelse return).rt;
    notifyValue("answered", scheduler.answeredValue(r, arena.allocator(), thread, entry) catch return);
}

/// An event for the host to carry out: host.zig's `emit` notice, the same shape.
fn pEmit(_: *anyopaque, o: scheduler.Outgoing) void {
    var arena = std.heap.ArenaAllocator.init(gpa);
    defer arena.deinit();
    const a = arena.allocator();
    var m = cbor.MapBuilder.init(a);
    m.put("message", cbor.decode(a, o.message) catch return) catch return;
    m.put("body", .{ .bytes = o.body }) catch return;
    m.put("transport", cbor.string(o.transport)) catch return;
    m.put("address", cbor.string(o.address)) catch return;
    // #148: an event's place in the log, beside the record: {s, i, thread} (0.8.0).
    if (o.place) |pl| {
        var at = cbor.MapBuilder.init(a);
        at.put("s", cbor.int(pl.s)) catch return;
        at.put("i", cbor.int(pl.i)) catch return;
        at.put("thread", cbor.cidv(pl.thread)) catch return;
        m.put("place", at.value()) catch return;
    }
    notifyValue("emit", m.value());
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

export fn skein_start() i32 {
    var arena = std.heap.ArenaAllocator.init(gpa);
    defer arena.deinit();
    const a = arena.allocator();
    return handleOp(a, "start", .null) catch |err| reply(a, null, @errorName(err), null);
}

export fn skein_drain() i32 {
    var arena = std.heap.ArenaAllocator.init(gpa);
    defer arena.deinit();
    const a = arena.allocator();
    return handleOp(a, "drain", .null) catch |err| reply(a, null, @errorName(err), null);
}

export fn skein_state() i32 {
    var arena = std.heap.ArenaAllocator.init(gpa);
    defer arena.deinit();
    const a = arena.allocator();
    return handleOp(a, "state", .null) catch |err| reply(a, null, @errorName(err), null);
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
    if (host_chain.isOp(op)) return chainOp(a, op, v);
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
        // The route table as it stands: {tip, rows}.
        const rows = (try dispatchm.current(a, s)) orelse &.{};
        var m = cbor.MapBuilder.init(a);
        try m.put("tip", cbor.optCid(try s.chainTip(a, try dispatchm.origin(a))) orelse .null);
        try m.put("rows", try dispatchm.valueOf(a, rows));
        return reply(a, m.value(), null, null);
    }
    if (eq(u8, op, "tip")) return reply(a, cbor.optCid(try s.logTip(a)) orelse .null, null, null);
    if (eq(u8, op, "get")) {
        const c = Value.cidOf(v) orelse return error.BadRequest;
        return reply(a, (try s.get(a, c)) orelse .null, null, null);
    }
    if (eq(u8, op, "put")) {
        const blk = try cbor.block(a, v);
        try putNow(s, blk.cid, blk.bytes);
        return reply(a, cbor.cidv(blk.cid), null, null);
    }
    // K24: the genesis entry only, as the log's first (scheduler.zig appendGenesis); the rest is CHECK and COMMIT's.
    // WP-K2: after a failed write, the ops that write answer it until the kernel is closed.
    if (r.failed) |err| for ([_][]const u8{ "append", "start", "drain", "rebuild" }) |w| {
        if (eq(u8, op, w)) return replyFailed(a, err);
    };
    // Entry 0 appended and processed: one write (format 14), as boot makes it.
    if (eq(u8, op, "append")) return switch (r.appendGenesis(a, v) catch |err| {
        if (r.failed != null) return replyFailed(a, err);
        return err;
    }) {
        .ok => |c| blk: {
            r.kick();
            if (r.failed) |err| break :blk replyFailed(a, err);
            break :blk reply(a, cbor.cidv(c), null, null);
        },
        .rejected => |x| reply(a, null, x.message, x.reason.text()),
        .invalid => |m| reply(a, null, m, null),
    };
    if (eq(u8, op, "head")) {
        const name = Value.str(v) orelse return error.BadRequest;
        return reply(a, cbor.optCid(try s.headTree(a, name)) orelse .null, null, null);
    }
    if (eq(u8, op, "genesis")) return reply(a, logm.genesisOf(a, s) catch .null, null, null);
    if (eq(u8, op, "check")) {
        // CHECK (SPEC 4): reads only, nothing written — {refused} | {ready} | {read} | WP-K5 {handoff}.
        const out = try r.check(a, v);
        if (try scheduler.checkOutValue(a, out)) |x| return reply(a, x, null, null);
        return reply(a, null, out.invalid, null);
    }
    if (eq(u8, op, "commit")) {
        // COMMIT (SPEC 4): the entry written and its step run to completion here — {committed} | {refused}.
        const out = try r.commit(a, v);
        if (out == .failed) return replyFailed(a, out.failed.err);
        if (try scheduler.commitOutValue(a, out)) |x| return reply(a, x, null, null);
        return reply(a, null, out.invalid, null);
    }
    if (eq(u8, op, "start")) {
        // Once per instance per host process: resume the threads whose first step never ended, then
        // process what is appended and not yet processed (WP-K1: the writer open does neither).
        r.start() catch |err| {
            if (r.failed != null) return replyFailed(a, err);
            return err;
        };
        r.kick();
        if (r.failed) |err| return replyFailed(a, err);
        return reply(a, .null, null, null);
    }
    if (eq(u8, op, "drain")) {
        r.kick();
        if (r.failed) |err| return replyFailed(a, err);
        return reply(a, .null, null, null);
    }
    if (eq(u8, op, "rebuild")) {
        // R-c4: the index rebuilt from the log (the writer's; a store in this format with a log):
        // the keys cleared in one write, then the log's entries, one write each (scheduler.zig).
        session.rebuild(se) catch |err| {
            if (se.rt.failed != null) return replyFailed(a, err);
            return err;
        };
        var m = cbor.MapBuilder.init(a);
        try m.put("log", cbor.optCid(try s.logTip(a)) orelse .null);
        try m.put("cursor", cbor.int(try s.cursorGet()));
        return reply(a, m.value(), null, null);
    }
    if (eq(u8, op, "call")) {
        // The kernel's `call` (#40): {program: <cid>, fn, arg, caller?, now} → {ok, result | error, fuel}.
        try r.loadGenesis();
        if (r.genesis == null) return reply(a, null, "call: no genesis", null);
        const prog = Value.cidOf(v.get("program")) orelse return reply(a, null, "call: `program` is a program record's CID", null);
        const now = Value.intOf(v.get("now")) orelse return reply(a, null, "call: the browser build wants `now` (ms)", null);
        const res = try r.call(a, prog, Value.str(v.get("fn")) orelse return error.BadRequest, Value.bytesOf(v.get("arg")) orelse "", Value.bytesOf(v.get("caller")), @intCast(now));
        var m = cbor.MapBuilder.init(a);
        try m.put("ok", .{ .bool = res.ok });
        if (res.ok) try m.put("result", .{ .bytes = res.result }) else try m.put("error", cbor.string(res.err));
        try m.put("fuel", cbor.int(res.fuel));
        return reply(a, m.value(), null, null);
    }
    if (eq(u8, op, "idle")) return reply(a, .null, null, null); // nothing runs between calls
    if (eq(u8, op, "state")) {
        var m = cbor.MapBuilder.init(a);
        try m.put("log", cbor.optCid(try s.logTip(a)) orelse .null);
        try m.put("cursor", cbor.int(try s.cursorGet()));
        return reply(a, m.value(), null, null);
    }
    if (eq(u8, op, "events")) {
        // WP-K4: the event index read programs make (program.zig eventsRead), for the host: on a view of
        // the chain node, the events a watcher has not logged yet (`after` its `delivered` place).
        const q = switch (program.eventsQueryOfValue(v)) {
            .ok => |x| x,
            .bad => |why| return reply(a, null, why, null),
        };
        return reply(a, try program.eventsValue(a, s, q), null, null);
    }
    if (eq(u8, op, "delivered")) {
        // WP-K4: the watcher's marker — the place of the last service event this instance logged under
        // event name `name`, or null (nothing delivered yet). On a view or a writer.
        const name = Value.str(v.get("name")) orelse return reply(a, null, "delivered: want {name: <the event name>}", null);
        const d = (try s.delivered(a, name)) orelse return reply(a, .null, null, null);
        return reply(a, try storem.placeValue(a, d.place), null, null);
    }
    return reply(a, null, "unknown op", null);
}

// ------------------------------------------------------------------ boot (WP-K6b)

/// The files' source for skein_boot: the shim's store `id`, read by CID (no index over it, nothing
/// written to it).
const BootSource = struct {
    id: u32,
    fn get(ctx: *anyopaque, a: std.mem.Allocator, cid: []const u8) std.mem.Allocator.Error!?[]const u8 {
        const r: *BootSource = @ptrCast(@alignCast(ctx));
        return WebStore.readBlock(r.id, a, cid);
    }
};

/// skein_boot(src, dst, args, n): an instance made from a tree of files (step1-plan A6 as K6a built
/// it; session.zig boot). Refused while anything is open; nothing is open after it. The answer:
/// {entry, genesis, tree, apps, own_chain} (made) | {need: [<entry>]} (nothing written: give those
/// entries' files and call again); < 0: a refusal (nothing written) or "boot: <error>" (a failure
/// after writing began: the host deletes `dst`).
export fn skein_boot(src: u32, dst: u32, args: [*]const u8, args_len: usize) i32 {
    if (sess != null or hc != null) return fail("already open");
    var arena = std.heap.ArenaAllocator.init(gpa);
    defer arena.deinit();
    const a = arena.allocator();
    const v = cbor.decode(a, args[0..args_len]) catch return fail("args malformed: not dag-cbor");
    const r = getRunner() catch |err| return bootFailed(a, err);
    const d = WebStore.open(gpa, dst, false) catch |err| return bootFailed(a, err);
    defer d.drop();
    var bs = BootSource{ .id = src };
    const out = session.boot(gpa, a, d.ix, r, .{
        .ctx = @ptrCast(d),
        .wallet = pWallet,
        .emit = pEmit,
        .on_answer = pOnAnswer,
        .say = pSay,
        .now_ns = pNow,
    }, .{ .ctx = &bs, .getFn = BootSource.get }, v) catch |err| return bootFailed(a, err);
    if (out == .refused) return fail(out.refused);
    return setValue(a, (session.bootValue(a, out) catch |err| return bootFailed(a, err)).?);
}

fn bootFailed(a: std.mem.Allocator, err: anyerror) i32 {
    return fail(std.fmt.allocPrint(a, "boot: {s}", .{@errorName(err)}) catch "boot: failed");
}

// ------------------------------------------------------------------ replay

const Capture = struct {
    lines: std.array_list.Managed([]u8),

    fn say(ctx: *anyopaque, line: []const u8) void {
        const c: *Capture = @ptrCast(@alignCast(ctx));
        c.lines.append(gpa.dupe(u8, line) catch return) catch return;
    }
};

/// `skein-kernel replay`, in the browser: the shim has put the source's raw
/// blocks (the modules) into `dst` first, as replay.zig does.
export fn skein_replay(src_id: u32, dst_id: u32) i32 {
    return replayInto(src_id, dst_id) catch |err| fail(@errorName(err));
}

fn replayInto(src_id: u32, dst_id: u32) !i32 {
    const src = try WebStore.open(gpa, src_id, true);
    defer src.close();
    const dst = try WebStore.open(gpa, dst_id, false);
    defer dst.close();
    var arena = std.heap.ArenaAllocator.init(gpa);
    defer arena.deinit();
    const a = arena.allocator();

    const r = try getRunner();
    var cap = Capture{ .lines = .init(gpa) };
    const run = try scheduler.Runtime.init(gpa, dst.store(), r, .{ .ctx = &cap, .say = Capture.say });
    defer run.deinit();
    run.witness = try scheduler.Witness.from(gpa, src.store());
    defer run.witness.?.deinit();
    try run.start();
    try copylog.copyLog(a, src.store(), dst.store(), .{ .ctx = run, .f = copylog.kickEach });
    run.stop();
    if (run.failed) |err| return err; // WP-K2: a write of the replay failed
    return setResult(try copylog.report(a, cap.lines.items, try dst.store().logTip(a), dst.ix.stats()));
}

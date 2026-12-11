// The chain module's methods as the host runs them (kernel-app section 6): the SDK's chain module,
// built to its own wasm (chain_module.zig, `zig build chain`; the Go host's loader gohost/chain, its
// copy gohost/chainwasm) and run by the host as it runs the auth and fuel modules — never inside the
// kernel. Its reads are answered by the host over the peer channel `chain`; its public methods and
// their outputs on the wire are here (a test host runs them natively: runtime_test.zig ChainHost).
//
// THE READS (5.2.0). Each is one dag-cbor request {op, …} to the host; the host answers headers and
// the tip from its memory and every other read from ONE chain view it opens at the frame's first
// chain read and closes when the export returns (these reads are never Ranges: the module states
// what it relied on itself). Hashes are 32 bytes in internal order; versions are counters from 1.
//
//   {op: "header", height}   → null | {version, cid, header?: {hash, root, time, bits}} (no `header`:
//                              a "no header" fact)
//   {op: "tip"}              → null | {height, hash, version, cid}
//   {op: "latest", name}     → null | {name, version, cid, record: bytes}
//   {op: "under", prefix}    → [{name, version, cid, record: bytes}] (each fact's latest, name order)
//   {op: "get", cid}         → null | bytes (a chain-area block)
//   {op: "validated", txid}  → bool (the host's set of txids whose scripts this host's module passed)
//   {op: "verified", txids}  → null (the check's passes, added to that set; Q-F: only ever a reason to
//                              skip running scripts again)
//
// THE PUBLIC METHODS (chain_module.zig `skein_call(frame)`): a frame {op, v} →
//   headers {from?, raws: [bytes(80)], network?: "main" | "test" | "regtest"} →
//       {ok: {result: {added, replaced, known, ignored, tip}, part, owed: {replaced, taken: [{height,
//       root}]}, headers: [{height, hash, root, time, bits}]}} | {refused: {status: 400, code, reason}}
//   follow {replaced, taken: [{height, root}]} → {ok: {part}}
//   proof {txid, path: bytes (BRC-74)} → {ok: {part}} | {refused: {status, code, reason}}
//   network {} → {ok: {network: "main" | "test" | "regtest" | null}} (the chain's, its block 0's;
//       null: no chain yet)
//   beef {beef: bytes} → {ok: {pass: {txid: bytes(32) (internal order), envelope, pointer: <cid>,
//       blocks: [{cid, bytes}], version, status}, part}} | {refused} — the host's `chain.check`
//       (kernel-app section 6: the check and its whole half, module.checkBeef; the scripts that
//       passed told to the host's validated set, `verified`). The host keeps `part` with the call and
//       hands the kernel `{pass}` (or `{refused}`) as it is.
//   reject {txid: bytes(32) (internal order), reason, statement: bytes (the signed request record)}
//       → {ok: {pass: {txid}, part}} | {refused} — `chain.check` for kernel.reject (module.rejectRecord)
//   status {txid: bytes(32) (internal order), vout?} → {ok: {status: null | <the body>}} — a followed
//       transaction's status as the chain holds it now, with its proof (module.statusOf): the body the
//       host delivers to each follower (chain_status.zig reads it); null: not held, or no such output
// A part (module.Part, the half the host keeps with a `chain.check` call and adds to the write of
// the step that carries it):
//   {writes: [{name, base, was?, cid}], relied: [{name, version, cid?}], blocks: [{cid, bytes}]}
//   (no hand-off list: the broadcaster reads each pending status fact, plan-host-events.md section 9)
const std = @import("std");
const chainlib = @import("chain");

pub const cv = chainlib.cbor;
const read = chainlib.read;
const module = chainlib.module;
const V = cv.Value;
const E = cv.Entry;
const Allocator = std.mem.Allocator;

/// A peer's answer: the dag-cbor bytes, or the text it failed with.
pub const Answer = union(enum) { answer: []const u8, failed: []const u8 };

/// The host's side of the reads: a request's dag-cbor → its answer.
pub const Ask = struct {
    ctx: *anyopaque,
    call: *const fn (ctx: *anyopaque, a: Allocator, req: []const u8) anyerror!Answer,
};

/// The reads over the peer channel, as the module's `read.Reader`. A host failure is
/// error.ChainRead, its text in `failed`.
pub const Reads = struct {
    ask: Ask,
    failed: ?[]const u8 = null,

    pub fn reader(r: *Reads) read.Reader {
        return .{ .ptr = r, .vt = &vt };
    }

    const vt = read.Reader.VTable{ .header = header, .tip = tip, .latest = latest, .under = under, .get = get, .validated = validated };

    fn self(p: *anyopaque) *Reads {
        return @ptrCast(@alignCast(p));
    }

    fn request(r: *Reads, a: Allocator, entries: []const E) !V {
        const req = try cv.encode(a, .{ .map = entries });
        return switch (try r.ask.call(r.ask.ctx, a, req)) {
            .failed => |t| {
                r.failed = t;
                return error.ChainRead;
            },
            .answer => |b| cv.decode(a, b) catch error.BadAnswer,
        };
    }

    fn hash(v: V, key: []const u8) ![32]u8 {
        const b = v.getBytes(key) orelse return error.BadAnswer;
        if (b.len != 32) return error.BadAnswer;
        return b[0..32].*;
    }

    fn uint32(v: V, key: []const u8) !u32 {
        return std.math.cast(u32, v.getUint(key) orelse return error.BadAnswer) orelse error.BadAnswer;
    }

    fn header(p: *anyopaque, a: Allocator, height: u32) anyerror!?read.HeaderAt {
        const v = try self(p).request(a, &.{ .{ .key = "op", .value = .{ .text = "header" } }, .{ .key = "height", .value = .{ .uint = height } } });
        if (v == .null) return null;
        const h: ?read.Header = if (v.get("header")) |x| .{ .hash = try hash(x, "hash"), .root = try hash(x, "root"), .time = try uint32(x, "time"), .bits = try uint32(x, "bits") } else null;
        return .{ .version = v.getUint("version") orelse return error.BadAnswer, .cid = v.getCid("cid") orelse return error.BadAnswer, .header = h };
    }

    fn tip(p: *anyopaque, a: Allocator) anyerror!?read.Tip {
        const v = try self(p).request(a, &.{.{ .key = "op", .value = .{ .text = "tip" } }});
        if (v == .null) return null;
        return .{ .height = try uint32(v, "height"), .hash = try hash(v, "hash"), .version = v.getUint("version") orelse return error.BadAnswer, .cid = v.getCid("cid") orelse return error.BadAnswer };
    }

    fn factOf(a: Allocator, v: V) !read.Fact {
        const rec = v.getBytes("record") orelse return error.BadAnswer;
        const cid = v.getCid("cid") orelse return error.BadAnswer;
        if (!std.mem.eql(u8, &cv.cidOf(rec), cid)) return error.BadAnswer;
        return .{ .name = v.getText("name") orelse return error.BadAnswer, .version = v.getUint("version") orelse return error.BadAnswer, .cid = cid, .record = cv.decode(a, rec) catch return error.BadAnswer };
    }

    fn latest(p: *anyopaque, a: Allocator, name: []const u8) anyerror!?read.Fact {
        const v = try self(p).request(a, &.{ .{ .key = "op", .value = .{ .text = "latest" } }, .{ .key = "name", .value = .{ .text = name } } });
        if (v == .null) return null;
        return try factOf(a, v);
    }

    fn under(p: *anyopaque, a: Allocator, prefix: []const u8) anyerror![]const read.Fact {
        const v = try self(p).request(a, &.{ .{ .key = "op", .value = .{ .text = "under" } }, .{ .key = "prefix", .value = .{ .text = prefix } } });
        if (v != .array) return error.BadAnswer;
        const out = try a.alloc(read.Fact, v.array.len);
        for (v.array, out) |x, *o| o.* = try factOf(a, x);
        return out;
    }

    fn get(p: *anyopaque, a: Allocator, cid: []const u8) anyerror!?[]const u8 {
        const v = try self(p).request(a, &.{ .{ .key = "op", .value = .{ .text = "get" } }, .{ .key = "cid", .value = .{ .cid = cid } } });
        return switch (v) {
            .null => null,
            .bytes => |b| b,
            else => error.BadAnswer,
        };
    }

    fn validated(p: *anyopaque, txid: [32]u8) anyerror!bool {
        var arena = std.heap.ArenaAllocator.init(std.heap.page_allocator);
        defer arena.deinit();
        const v = try self(p).request(arena.allocator(), &.{ .{ .key = "op", .value = .{ .text = "validated" } }, .{ .key = "txid", .value = .{ .bytes = &txid } } });
        return switch (v) {
            .boolean => |b| b,
            else => error.BadAnswer,
        };
    }

    /// The check's passes, told to the host (its validated set).
    pub fn verified(r: *Reads, a: Allocator, txids: []const [32]u8) !void {
        if (txids.len == 0) return;
        const xs = try a.alloc(V, txids.len);
        for (txids, xs) |*t, *x| x.* = .{ .bytes = t };
        _ = try r.request(a, &.{ .{ .key = "op", .value = .{ .text = "verified" } }, .{ .key = "txids", .value = .{ .array = xs } } });
    }
};

// ---------------------------------------------------------------- the outputs on the wire

pub fn partValue(a: Allocator, p: module.Part) !V {
    const ws = try a.alloc(V, p.writes.len);
    for (p.writes, ws) |w, *o| {
        var m: std.ArrayList(E) = .empty;
        try m.append(a, .{ .key = "name", .value = .{ .text = w.name } });
        try m.append(a, .{ .key = "base", .value = .{ .uint = w.base } });
        if (w.was) |c| try m.append(a, .{ .key = "was", .value = .{ .cid = c } });
        try m.append(a, .{ .key = "cid", .value = .{ .cid = w.cid } });
        o.* = .{ .map = m.items };
    }
    const rs = try a.alloc(V, p.relied.len);
    for (p.relied, rs) |r, *o| {
        var m: std.ArrayList(E) = .empty;
        try m.append(a, .{ .key = "name", .value = .{ .text = r.name } });
        try m.append(a, .{ .key = "version", .value = .{ .uint = r.version } });
        if (r.cid) |c| try m.append(a, .{ .key = "cid", .value = .{ .cid = c } });
        o.* = .{ .map = m.items };
    }
    const bs = try a.alloc(V, p.blocks.len);
    for (p.blocks, bs) |b, *o| o.* = .{ .map = try a.dupe(E, &.{ .{ .key = "cid", .value = .{ .cid = b.cid } }, .{ .key = "bytes", .value = .{ .bytes = b.bytes } } }) };
    return .{ .map = try a.dupe(E, &.{
        .{ .key = "writes", .value = .{ .array = ws } },
        .{ .key = "relied", .value = .{ .array = rs } },
        .{ .key = "blocks", .value = .{ .array = bs } },
    }) };
}

fn refusedValue(a: Allocator, r: module.Refusal) !V {
    return .{ .map = try a.dupe(E, &.{.{ .key = "refused", .value = .{ .map = try a.dupe(E, &.{
        .{ .key = "status", .value = .{ .uint = r.status } },
        .{ .key = "code", .value = .{ .text = r.code } },
        .{ .key = "reason", .value = .{ .text = r.reason } },
    }) } }}) };
}

fn okValue(a: Allocator, v: V) !V {
    return .{ .map = try a.dupe(E, &.{.{ .key = "ok", .value = v }}) };
}

fn rootsValue(a: Allocator, xs: []const module.RootAt) !V {
    const out = try a.alloc(V, xs.len);
    for (xs, out) |x, *o| o.* = .{ .map = try a.dupe(E, &.{ .{ .key = "height", .value = .{ .uint = x.height } }, .{ .key = "root", .value = .{ .bytes = try a.dupe(u8, &x.root) } } }) };
    return .{ .array = out };
}

fn rootsOf(a: Allocator, v: ?V) ![]const module.RootAt {
    const xs = (v orelse return &.{});
    if (xs != .array) return error.BadFrame;
    const out = try a.alloc(module.RootAt, xs.array.len);
    for (xs.array, out) |x, *o| {
        const r = x.getBytes("root") orelse return error.BadFrame;
        if (r.len != 32) return error.BadFrame;
        o.* = .{ .height = std.math.cast(u32, x.getUint("height") orelse return error.BadFrame) orelse return error.BadFrame, .root = r[0..32].* };
    }
    return out;
}

/// One public method over the reads → its answer (see the file comment).
/// error.BadFrame: the frame is not one; any other error: the method failed (a read's failure text in
/// `reads.failed`).
pub fn handle(a: Allocator, reads: *Reads, frame: []const u8) !V {
    const r = reads.reader();
    const f = cv.decode(a, frame) catch return error.BadFrame;
    const op = f.getText("op") orelse return error.BadFrame;
    const v = f.get("v") orelse return error.BadFrame;
    if (std.mem.eql(u8, op, "headers")) {
        const raws_v = v.getArray("raws") orelse return error.BadFrame;
        const raws = try a.alloc([]const u8, raws_v.len);
        for (raws_v, raws) |x, *o| o.* = switch (x) {
            .bytes => |b| b,
            else => return error.BadFrame,
        };
        const net: ?chainlib.chain.Network = if (v.getText("network")) |n| chainlib.chain.Network.parse(n) orelse return error.BadFrame else null;
        const from = std.math.cast(u32, v.getUint("from") orelse 0) orelse return error.BadFrame;
        return switch (try module.headers(a, r, .{ .from = from, .raws = raws, .network = net })) {
            .err => |e| refusedValue(a, .{ .status = 400, .code = e.code, .reason = e.reason }),
            .ok => |o| blk: {
                const hs = try a.alloc(V, o.headers.len);
                for (o.headers, hs) |h, *x| x.* = .{ .map = try a.dupe(E, &.{
                    .{ .key = "height", .value = .{ .uint = h.height } },
                    .{ .key = "hash", .value = .{ .bytes = try a.dupe(u8, &h.hash) } },
                    .{ .key = "root", .value = .{ .bytes = try a.dupe(u8, &h.root) } },
                    .{ .key = "time", .value = .{ .uint = h.time } },
                    .{ .key = "bits", .value = .{ .uint = h.bits } },
                }) };
                const res = o.result;
                break :blk okValue(a, .{ .map = try a.dupe(E, &.{
                    .{ .key = "result", .value = .{ .map = try a.dupe(E, &.{
                        .{ .key = "added", .value = .{ .uint = res.added } },
                        .{ .key = "replaced", .value = .{ .uint = res.replaced } },
                        .{ .key = "known", .value = .{ .uint = res.known } },
                        .{ .key = "ignored", .value = .{ .uint = res.ignored } },
                        .{ .key = "tip", .value = .{ .uint = res.tip } },
                    }) } },
                    .{ .key = "part", .value = try partValue(a, o.part) },
                    .{ .key = "owed", .value = .{ .map = try a.dupe(E, &.{
                        .{ .key = "replaced", .value = try rootsValue(a, o.owed.replaced) },
                        .{ .key = "taken", .value = try rootsValue(a, o.owed.taken) },
                    }) } },
                    .{ .key = "headers", .value = .{ .array = hs } },
                }) });
            },
        };
    }
    if (std.mem.eql(u8, op, "follow")) {
        const p = try module.follow(a, r, .{ .replaced = try rootsOf(a, v.get("replaced")), .taken = try rootsOf(a, v.get("taken")) });
        return okValue(a, .{ .map = try a.dupe(E, &.{.{ .key = "part", .value = try partValue(a, p) }}) });
    }
    if (std.mem.eql(u8, op, "network")) {
        const n: V = if (try read.network(r, a)) |x| .{ .text = @tagName(x) } else .null;
        return okValue(a, .{ .map = try a.dupe(E, &.{.{ .key = "network", .value = n }}) });
    }
    if (std.mem.eql(u8, op, "beef")) {
        const bytes = v.getBytes("beef") orelse return error.BadFrame;
        return switch (try module.checkBeef(a, r, bytes)) {
            .refused => |x| refusedValue(a, x),
            .pass => |x| blk: {
                try reads.verified(a, x.pass.verified);
                const bs = try a.alloc(V, x.pass.blocks.len);
                for (x.pass.blocks, bs) |b, *o| o.* = .{ .map = try a.dupe(E, &.{ .{ .key = "cid", .value = .{ .cid = b.cid } }, .{ .key = "bytes", .value = .{ .bytes = b.bytes } } }) };
                break :blk okValue(a, .{ .map = try a.dupe(E, &.{
                    .{ .key = "pass", .value = .{ .map = try a.dupe(E, &.{
                        .{ .key = "txid", .value = .{ .bytes = try a.dupe(u8, &x.pass.txid) } },
                        .{ .key = "envelope", .value = x.pass.envelope },
                        .{ .key = "pointer", .value = .{ .cid = x.pass.pointer } },
                        .{ .key = "blocks", .value = .{ .array = bs } },
                        .{ .key = "version", .value = .{ .uint = x.version } },
                        .{ .key = "status", .value = .{ .text = x.status } },
                    }) } },
                    .{ .key = "part", .value = try partValue(a, x.part) },
                }) });
            },
        };
    }
    if (std.mem.eql(u8, op, "reject")) {
        const t = v.getBytes("txid") orelse return error.BadFrame;
        if (t.len != 32) return error.BadFrame;
        const reason = v.getText("reason") orelse return error.BadFrame;
        const st = v.getBytes("statement") orelse return error.BadFrame;
        return switch (try module.rejectRecord(a, r, t[0..32].*, reason, try a.dupe(u8, &cv.cidOf(st)), st)) {
            .refused => |x| refusedValue(a, x),
            .ok => |p| okValue(a, .{ .map = try a.dupe(E, &.{
                .{ .key = "pass", .value = .{ .map = try a.dupe(E, &.{.{ .key = "txid", .value = .{ .bytes = t } }}) } },
                .{ .key = "part", .value = try partValue(a, p) },
            }) }),
        };
    }
    if (std.mem.eql(u8, op, "status")) {
        const t = v.getBytes("txid") orelse return error.BadFrame;
        if (t.len != 32) return error.BadFrame;
        const vout: ?u32 = if (v.get("vout")) |o| switch (o) {
            .uint => |n| std.math.cast(u32, n) orelse return error.BadFrame,
            .null => null,
            else => return error.BadFrame,
        } else null;
        const body: V = (try module.statusOf(a, r, t[0..32].*, vout)) orelse .null;
        return okValue(a, .{ .map = try a.dupe(E, &.{.{ .key = "status", .value = body }}) });
    }
    if (std.mem.eql(u8, op, "proof")) {
        const t = v.getBytes("txid") orelse return error.BadFrame;
        if (t.len != 32) return error.BadFrame;
        const path = v.getBytes("path") orelse return error.BadFrame;
        return switch (try module.proof(a, r, t[0..32].*, path)) {
            .refused => |x| refusedValue(a, x),
            .ok => |p| okValue(a, .{ .map = try a.dupe(E, &.{.{ .key = "part", .value = try partValue(a, p) }}) }),
        };
    }
    return error.BadFrame;
}

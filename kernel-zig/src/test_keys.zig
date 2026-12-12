// The index operations (plan-facts-index R-b) over memory, for the tests' in-memory backends
// (index_test.zig, runtime_test.zig): committed keys, and a batch of puts that lands at commit or is
// dropped at rollback. Reads read the committed keys, never the batch. As the Go host's stores
// (plan-ka-stage3 Part B): a read made while a batch is open is noted (`read`) and held at its
// commit — another answer refuses the batch (error.ConditionLost); the commit SETTLES the step the
// batch carries (`settle`, gohost/store/step.go Settle). Plan-ka-stage5: a call's noted reads can be
// taken out of the batch (`takeHolds`) and held again at its write (`putHolds`), so a host makes
// two passes before either writes.
const std = @import("std");
const cbor = @import("cbor");
const index = @import("index.zig");
const logm = @import("log.zig");
const Value = cbor.Value;

pub const Keys = struct {
    gpa: std.mem.Allocator,
    committed: std.StringHashMap([]u8),
    /// The open batch: key → value (gpa-owned).
    batch: ?std.StringHashMap(?[]u8) = null,
    /// The open batch's noted reads (`read`; gpa-owned bounds): compared with the committed keys at
    /// the commit (and by a backend at its pointer moves, `checkHolds`).
    holds: std.ArrayListUnmanaged(Hold) = .empty,

    pub const Hold = struct { lo: []u8, hi: ?[]u8, limit: usize, reverse: bool, got: [][]u8 };

    pub fn init(gpa: std.mem.Allocator) Keys {
        return .{ .gpa = gpa, .committed = std.StringHashMap([]u8).init(gpa) };
    }

    pub fn deinit(k: *Keys) void {
        k.dropBatch();
        freeAll(k.gpa, &k.committed);
        k.committed.deinit();
    }

    fn freeAll(gpa: std.mem.Allocator, m: *std.StringHashMap([]u8)) void {
        var it = m.iterator();
        while (it.next()) |e| {
            gpa.free(e.key_ptr.*);
            gpa.free(e.value_ptr.*);
        }
        m.clearRetainingCapacity();
    }

    fn dropBatch(k: *Keys) void {
        if (k.batch) |*b| {
            var it = b.iterator();
            while (it.next()) |e| {
                k.gpa.free(e.key_ptr.*);
                if (e.value_ptr.*) |v| k.gpa.free(v);
            }
            b.deinit();
        }
        k.batch = null;
        k.dropHolds();
    }

    fn dropHolds(k: *Keys) void {
        for (k.holds.items) |h| {
            k.gpa.free(h.lo);
            if (h.hi) |x| k.gpa.free(x);
            for (h.got) |g| k.gpa.free(g);
            k.gpa.free(h.got);
        }
        k.holds.clearAndFree(k.gpa);
    }

    /// A read the open batch relies on: held to the keys it found.
    fn hold(k: *Keys, lo: []const u8, hi: ?[]const u8, limit: usize, reverse: bool, got: []const index.KV) !void {
        const g = try k.gpa.alloc([]u8, got.len);
        for (got, g) |x, *y| y.* = try k.gpa.dupe(u8, x.key);
        try k.holds.append(k.gpa, .{ .lo = try k.gpa.dupe(u8, lo), .hi = if (hi) |x| try k.gpa.dupe(u8, x) else null, .limit = limit, .reverse = reverse, .got = g });
    }

    /// A read through the backend (keyRange): the committed keys; noted while a batch is open.
    pub fn read(k: *Keys, a: std.mem.Allocator, lo: []const u8, hi: ?[]const u8, limit: usize, reverse: bool) ![]index.KV {
        const rows = try k.range(a, lo, hi, limit, reverse);
        if (k.batch != null) try k.hold(lo, hi, limit, reverse, rows);
        return rows;
    }

    /// A read of one key through the backend (keyGet): noted while a batch is open, as the range
    /// [key, key ‖ 0), limit 1.
    pub fn readKey(k: *Keys, a: std.mem.Allocator, key: []const u8) !?[]u8 {
        if (k.batch != null) {
            const hi = try std.mem.concat(a, u8, &.{ key, &[_]u8{0} });
            _ = try k.read(a, key, hi, 1, false);
        }
        return k.get(a, key);
    }

    /// A settled step (`settle`): its CID and block.
    pub const Settled = struct { cid: []u8, bytes: []u8 };

    /// Part B, as the Go host's stores settle it (gohost/store/step.go Settle): the step the batch
    /// carries ({thread, at, fuel, arrival, facts: [{name, id}], ended, client?, kernel}, dag-cbor)
    /// after the newest committed `kernel/step` — the next tick, that step its parent — the settled
    /// step {parent?, tick, thread, at, fuel, arrival, facts, ended, client?, kernel} stated in the batch under `kernel/step` and
    /// `kernel/thread/<thread>` at (tick, 0), each fact at (tick, place). Its block (the caller puts it).
    pub fn settle(k: *Keys, a: std.mem.Allocator, step: []const u8) !Settled {
        const v = try cbor.decode(a, step);
        const thread = Value.cidOf(v.get("thread")) orelse return error.BadStep;
        const facts = v.get("facts") orelse return error.BadStep;
        if (facts != .array) return error.BadStep;
        const lo = try std.mem.concat(a, u8, &.{ "v", logm.STEP_FACT, &[_]u8{0} });
        const hi = try std.mem.concat(a, u8, &.{ "v", logm.STEP_FACT, &[_]u8{1} });
        const newest = try k.range(a, lo, hi, 1, true);
        var m = cbor.MapBuilder.init(a);
        var tick: i64 = 1;
        if (newest.len == 1) {
            const rest = newest[0].key[lo.len..];
            tick = @as(i64, @bitCast(std.mem.readInt(u64, rest[0..8], .big) ^ (1 << 63))) + 1;
            try m.put("parent", cbor.cidv(Value.cidOf(try cbor.decode(a, newest[0].value)) orelse return error.BadIndex));
        }
        try m.put("tick", cbor.int(tick));
        try m.put("thread", cbor.cidv(thread));
        try m.put("at", v.get("at") orelse return error.BadStep);
        try m.put("fuel", v.get("fuel") orelse return error.BadStep);
        try m.put("arrival", v.get("arrival") orelse return error.BadStep);
        try m.put("facts", facts);
        try m.put("ended", v.get("ended") orelse return error.BadStep);
        if (v.get("client")) |c| try m.put("client", c);
        try m.put("kernel", v.get("kernel") orelse return error.BadStep);
        const blk = try cbor.block(a, m.value());
        const link = try cbor.encode(a, cbor.cidv(blk.cid));
        try k.put(try factKey(a, logm.STEP_FACT, tick, 0), link);
        try k.put(try factKey(a, try logm.threadFactName(a, thread), tick, 0), link);
        for (facts.array, 0..) |f, i| {
            const it = logm.itemOf(f) orelse return error.BadStep;
            try k.put(try factKey(a, it.name, tick, @intCast(i + 1)), try cbor.encode(a, cbor.cidv(it.value)));
        }
        return .{ .cid = blk.cid, .bytes = blk.bytes };
    }

    fn factKey(a: std.mem.Allocator, name: []const u8, tick: i64, i: i64) ![]u8 {
        return std.mem.concat(a, u8, &.{ "v", try index.Index.eventKey(a, name, .{ .tick = tick, .i = i }) });
    }

    /// Every held read finds the keys it found, in order: else error.ConditionLost.
    pub fn checkHolds(k: *Keys) !void {
        var arena = std.heap.ArenaAllocator.init(k.gpa);
        defer arena.deinit();
        for (k.holds.items) |h| {
            const rows = try k.range(arena.allocator(), h.lo, h.hi, h.limit, h.reverse);
            if (rows.len != h.got.len) return error.ConditionLost;
            for (rows, h.got) |r, g| if (!std.mem.eql(u8, r.key, g)) return error.ConditionLost;
        }
    }

    /// A call's noted reads, detached from the open batch (plan-ka-stage5: a pass made now, written
    /// later — the host keeps them with the call's out): copied into `a`, the batch's freed (the
    /// batch stays open, holding none). Handed back at the write with `putHolds`.
    pub fn takeHolds(k: *Keys, a: std.mem.Allocator) ![]Hold {
        const out = try a.alloc(Hold, k.holds.items.len);
        for (k.holds.items, out) |h, *o| o.* = try dupeHold(a, h);
        k.dropHolds();
        return out;
    }

    /// A pass's noted reads, held again by the open batch: its write's conditions (copied in).
    pub fn putHolds(k: *Keys, hs: []const Hold) !void {
        for (hs) |h| try k.holds.append(k.gpa, try dupeHold(k.gpa, h));
    }

    fn dupeHold(a: std.mem.Allocator, h: Hold) !Hold {
        const got = try a.alloc([]u8, h.got.len);
        for (h.got, got) |g, *x| x.* = try a.dupe(u8, g);
        return .{ .lo = try a.dupe(u8, h.lo), .hi = if (h.hi) |x| try a.dupe(u8, x) else null, .limit = h.limit, .reverse = h.reverse, .got = got };
    }

    pub fn begin(k: *Keys) void {
        k.dropBatch();
        k.batch = std.StringHashMap(?[]u8).init(k.gpa);
    }

    pub fn rollback(k: *Keys) void {
        k.dropBatch();
    }

    pub fn commit(k: *Keys) !void {
        const b = k.batch orelse return;
        k.checkHolds() catch |err| {
            k.dropBatch();
            return err;
        };
        var it = b.iterator();
        while (it.next()) |e| {
            if (k.committed.fetchRemove(e.key_ptr.*)) |old| {
                k.gpa.free(old.key);
                k.gpa.free(old.value);
            }
            if (e.value_ptr.*) |v| try k.committed.put(try k.gpa.dupe(u8, e.key_ptr.*), try k.gpa.dupe(u8, v));
        }
        k.dropBatch();
    }

    pub fn get(k: *Keys, a: std.mem.Allocator, key: []const u8) !?[]u8 {
        const v = k.committed.get(key) orelse return null;
        return try a.dupe(u8, v);
    }

    pub fn range(k: *Keys, a: std.mem.Allocator, lo: []const u8, hi: ?[]const u8, limit: usize, reverse: bool) ![]index.KV {
        var out = std.array_list.Managed(index.KV).init(a);
        var it = k.committed.iterator();
        while (it.next()) |e| {
            const key = e.key_ptr.*;
            if (std.mem.order(u8, key, lo) == .lt) continue;
            if (hi) |h| if (std.mem.order(u8, key, h) != .lt) continue;
            try out.append(.{ .key = try a.dupe(u8, key), .value = try a.dupe(u8, e.value_ptr.*) });
        }
        const Cmp = struct {
            fn lt(rev: bool, x: index.KV, y: index.KV) bool {
                const o = std.mem.order(u8, x.key, y.key);
                return if (rev) o == .gt else o == .lt;
            }
        };
        std.mem.sort(index.KV, out.items, reverse, Cmp.lt);
        if (limit != 0 and out.items.len > limit) return out.items[0..limit];
        return out.items;
    }

    fn open(k: *Keys) !*std.StringHashMap(?[]u8) {
        if (k.batch) |*b| return b;
        return error.NoTransaction;
    }

    fn set(k: *Keys, key: []const u8, value: ?[]const u8) !void {
        const b = try k.open();
        const v: ?[]u8 = if (value) |x| try k.gpa.dupe(u8, x) else null;
        const gop = try b.getOrPut(key);
        if (gop.found_existing) {
            if (gop.value_ptr.*) |old| k.gpa.free(old);
        } else gop.key_ptr.* = try k.gpa.dupe(u8, key);
        gop.value_ptr.* = v;
    }

    pub fn put(k: *Keys, key: []const u8, value: []const u8) !void {
        return k.set(key, value);
    }
};

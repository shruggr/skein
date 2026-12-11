// The index operations (plan-facts-index R-b) over memory, for the tests' in-memory backends
// (index_test.zig, runtime_test.zig): committed keys, and a batch of puts, deletes and a clear
// that lands at commit or is dropped at rollback. Reads read the committed keys, never the batch.
const std = @import("std");
const index = @import("index.zig");

pub const Keys = struct {
    gpa: std.mem.Allocator,
    committed: std.StringHashMap([]u8),
    /// The open batch: key → value, or null for a delete (gpa-owned); `cleared`: a clear came first.
    batch: ?std.StringHashMap(?[]u8) = null,
    cleared: bool = false,
    /// The open batch's held reads (Backend.VT.hold; gpa-owned bounds): compared with the committed
    /// keys at the commit (and by a backend at its pointer moves, `checkHolds`).
    holds: std.ArrayListUnmanaged(Hold) = .empty,

    const Hold = struct { lo: []u8, hi: ?[]u8, limit: usize, reverse: bool, got: [][]u8 };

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
        k.cleared = false;
        for (k.holds.items) |h| {
            k.gpa.free(h.lo);
            if (h.hi) |x| k.gpa.free(x);
            for (h.got) |g| k.gpa.free(g);
            k.gpa.free(h.got);
        }
        k.holds.clearAndFree(k.gpa);
    }

    /// A read the open batch relies on (Backend.VT.hold).
    pub fn hold(k: *Keys, lo: []const u8, hi: ?[]const u8, limit: usize, reverse: bool, got: []const []const u8) !void {
        _ = try k.open();
        const g = try k.gpa.alloc([]u8, got.len);
        for (got, g) |x, *y| y.* = try k.gpa.dupe(u8, x);
        try k.holds.append(k.gpa, .{ .lo = try k.gpa.dupe(u8, lo), .hi = if (hi) |x| try k.gpa.dupe(u8, x) else null, .limit = limit, .reverse = reverse, .got = g });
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
        if (k.cleared) freeAll(k.gpa, &k.committed);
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

    pub fn del(k: *Keys, key: []const u8) !void {
        return k.set(key, null);
    }

    pub fn clear(k: *Keys) !void {
        const b = try k.open();
        var it = b.iterator();
        while (it.next()) |e| {
            k.gpa.free(e.key_ptr.*);
            if (e.value_ptr.*) |v| k.gpa.free(v);
        }
        b.clearRetainingCapacity();
        k.cleared = true;
    }
};

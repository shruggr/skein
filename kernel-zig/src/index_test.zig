// index.zig over an in-memory backend: the chains (heads, the route table, `on`) and the steps (stage
// S2: each stated under `kernel/step` and `kernel/thread/<T>`, its statements beside it), the two
// writes, the one guard, a write's own reads, and a rebuild that comes to the same keys.
const std = @import("std");
const cbor = @import("cbor");
const cidm = @import("cid");
const index = @import("index.zig");
const test_keys = @import("test_keys.zig");
const program = @import("program.zig");
const storem = @import("store.zig");
const logm = @import("log.zig");
const Value = cbor.Value;

const Mem = struct {
    gpa: std.mem.Allocator,
    blocks: std.StringHashMap([]u8),
    keys: test_keys.Keys,
    ptrs: std.StringHashMap([]u8),
    puts: usize = 0,

    fn init(gpa: std.mem.Allocator) Mem {
        return .{ .gpa = gpa, .blocks = std.StringHashMap([]u8).init(gpa), .keys = test_keys.Keys.init(gpa), .ptrs = std.StringHashMap([]u8).init(gpa) };
    }
    /// The `log` pointer (the log's tip), or null.
    fn ptr(m: *Mem) ?[]u8 {
        return m.ptrs.get(index.POINTER);
    }
    fn deinit(m: *Mem) void {
        var it = m.blocks.iterator();
        while (it.next()) |e| {
            m.gpa.free(e.key_ptr.*);
            m.gpa.free(e.value_ptr.*);
        }
        m.blocks.deinit();
        m.keys.deinit();
        var pi = m.ptrs.iterator();
        while (pi.next()) |e| {
            m.gpa.free(e.key_ptr.*);
            m.gpa.free(e.value_ptr.*);
        }
        m.ptrs.deinit();
    }
    fn self(ctx: *anyopaque) *Mem {
        return @ptrCast(@alignCast(ctx));
    }
    fn get(ctx: *anyopaque, a: std.mem.Allocator, cid: []const u8) anyerror!?[]u8 {
        const b = self(ctx).blocks.get(cid) orelse return null;
        return try a.dupe(u8, b);
    }
    fn has(ctx: *anyopaque, cid: []const u8) anyerror!bool {
        return self(ctx).blocks.contains(cid);
    }
    fn put(ctx: *anyopaque, cid: []const u8, bytes: []const u8) anyerror!void {
        const m = self(ctx);
        if (m.blocks.contains(cid)) return;
        m.puts += 1;
        try m.blocks.put(try m.gpa.dupe(u8, cid), try m.gpa.dupe(u8, bytes));
    }
    fn begin(ctx: *anyopaque) anyerror!void {
        self(ctx).keys.begin();
    }
    fn commit(ctx: *anyopaque) anyerror!void {
        try self(ctx).keys.commit();
    }
    fn rollback(ctx: *anyopaque) void {
        self(ctx).keys.rollback();
    }
    fn keyGet(ctx: *anyopaque, a: std.mem.Allocator, key: []const u8) anyerror!?[]u8 {
        return self(ctx).keys.get(a, key);
    }
    fn keyRange(ctx: *anyopaque, a: std.mem.Allocator, lo: []const u8, hi: ?[]const u8, limit: usize, reverse: bool) anyerror![]index.KV {
        return self(ctx).keys.range(a, lo, hi, limit, reverse);
    }
    fn keyPut(ctx: *anyopaque, key: []const u8, value: []const u8) anyerror!void {
        return self(ctx).keys.put(key, value);
    }
    fn keyDel(ctx: *anyopaque, key: []const u8) anyerror!void {
        return self(ctx).keys.del(key);
    }
    fn keyClear(ctx: *anyopaque) anyerror!void {
        return self(ctx).keys.clear();
    }
    fn pointer(ctx: *anyopaque, a: std.mem.Allocator, name: []const u8) anyerror!?[]u8 {
        const p = self(ctx).ptrs.get(name) orelse return null;
        return try a.dupe(u8, p);
    }
    /// No batches here: the compare is made at the move (WP-K2).
    fn setPointer(ctx: *anyopaque, name: []const u8, cid: []const u8, expected: ?[]const u8) anyerror!void {
        const m = self(ctx);
        const now = m.ptrs.get(name);
        const same = if (now == null or expected == null) now == null and expected == null else std.mem.eql(u8, now.?, expected.?);
        if (!same) return error.PointerMoved;
        try m.keys.checkHolds();
        if (m.ptrs.fetchRemove(name)) |old| {
            m.gpa.free(old.key);
            m.gpa.free(old.value);
        }
        try m.ptrs.put(try m.gpa.dupe(u8, name), try m.gpa.dupe(u8, cid));
    }
    const vt = index.Backend.VT{ .get = get, .has = has, .put = put, .begin = begin, .commit = commit, .rollback = rollback, .pointer = pointer, .setPointer = setPointer, .keyGet = keyGet, .keyRange = keyRange, .keyPut = keyPut, .keyDel = keyDel, .keyClear = keyClear, .source = noSource, .chainPart = noTx, .replay = noReplay, .hold = hold };
    fn noReplay(_: *anyopaque) anyerror!void {}
    fn hold(ctx: *anyopaque, lo: []const u8, hi: ?[]const u8, limit: usize, reverse: bool, digest: [32]u8) anyerror!void {
        return self(ctx).keys.hold(lo, hi, limit, reverse, digest);
    }
    fn noSource(_: *anyopaque, _: std.mem.Allocator, _: []const u8) anyerror!?index.Backend {
        return null;
    }
    fn noTx(_: *anyopaque, _: []const u8) anyerror!void {
        return error.ReadOnly;
    }
    fn backend(m: *Mem) index.Backend {
        return .{ .ctx = m, .vt = &vt };
    }
};

/// Every committed key and value, in key order, as text (two indexes compared key for key).
fn keyDump(a: std.mem.Allocator, b: index.Backend) ![]u8 {
    var out: std.ArrayList(u8) = .empty;
    for (try b.vt.keyRange(b.ctx, a, "", null, 0, false)) |kv| try out.print(a, "{x} = {x}\n", .{ kv.key, kv.value });
    return out.items;
}

/// A thread's opening (its CID is the thread).
fn thread(a: std.mem.Allocator, at: i64, nonce: []const u8) !Value {
    var m = cbor.MapBuilder.init(a);
    try m.put("kind", cbor.string("thread"));
    try m.put("at", cbor.int(at));
    try m.put("nonce", cbor.string(nonce));
    return m.value();
}

/// Stage S2: a step of `t` on the entry `in`, stating `items` (its `stated`), ending "continue now"
/// (the index reads only `thread` and `stated`): put at the next tick.
fn step(a: std.mem.Allocator, s: storem.Store, t: []const u8, in: []const u8, items: []const logm.Item) !storem.StepAt {
    var c = cbor.MapBuilder.init(a);
    try c.put("wait", .{ .array = &.{} });
    try c.put("method", cbor.string("next"));
    var end = cbor.MapBuilder.init(a);
    try end.put("continue", c.value());
    var m = cbor.MapBuilder.init(a);
    try m.put("thread", cbor.cidv(t));
    try m.put("in", cbor.cidv(in));
    try m.put("method", cbor.string("start"));
    const xs = try a.alloc(Value, items.len);
    for (items, xs) |x, *o| o.* = try logm.itemValue(a, x);
    try m.put("stated", .{ .array = xs });
    try m.put("launched", .{ .array = &.{} });
    try m.put("end", end.value());
    try m.put("fuel", cbor.int(0));
    return s.stepPut(a, m.value());
}

/// A head's chain opening and an update moving it to `tree`.
fn headOrigin(a: std.mem.Allocator, name: []const u8) !Value {
    var m = cbor.MapBuilder.init(a);
    try m.put("kind", cbor.string("head"));
    try m.put("name", cbor.string(name));
    return m.value();
}
fn headUpd(a: std.mem.Allocator, at: i64, tree: []const u8) !Value {
    var m = cbor.MapBuilder.init(a);
    try m.put("at", cbor.int(at));
    try m.put("tree", cbor.cidv(tree));
    return m.value();
}

test "index: chains (a head's) and steps — a commit writes the write's keys; the latest step is the last `kernel/step`; a reopened index reads the same" {
    const gpa = std.testing.allocator;
    var arena = std.heap.ArenaAllocator.init(gpa);
    defer arena.deinit();
    const a = arena.allocator();
    var mem = Mem.init(gpa);
    defer mem.deinit();
    const ix = try index.Index.init(gpa, mem.backend(), false);
    defer ix.deinit();
    const s = ix.store();

    const env = try cbor.cidOfValue(a, cbor.string("an envelope"));
    const h = try s.chainOpen(a, try headOrigin(a, "x/main"));
    const tree1 = try putV(s, a, cbor.string("tree 1"));
    const tree2 = try putV(s, a, cbor.string("tree 2"));
    _ = try s.chainAppend(a, h, try headUpd(a, 11, tree1));
    const u = try s.chainAppend(a, h, try headUpd(a, 12, tree2));
    try std.testing.expectEqualSlices(u8, u, (try s.chainTip(a, h)).?);
    try std.testing.expectEqualSlices(u8, tree2, (try s.headTree(a, "x/main")).?);
    try std.testing.expectError(error.NotFound, s.chainAppend(a, env, try headUpd(a, 1, tree1)));
    try std.testing.expectError(error.NoAt, s.chainAppend(a, h, .{ .map = &.{} }));

    // Two threads' steps: ticks 1, 2, 3, in the order put, whichever thread.
    const t1 = try putV(s, a, try thread(a, 10, "a"));
    const t2 = try putV(s, a, try thread(a, 5, "b"));
    try std.testing.expect((try s.latestStep(a)) == null);
    const s1 = try step(a, s, t1, env, &.{});
    const s2 = try step(a, s, t2, env, &.{});
    const s3 = try step(a, s, t1, env, &.{});
    try std.testing.expectEqual(@as(i64, 1), s1.tick);
    try std.testing.expectEqual(@as(i64, 2), s2.tick);
    try std.testing.expectEqual(@as(i64, 3), s3.tick);
    try std.testing.expectEqualSlices(u8, s3.cid, (try s.latestStep(a)).?.cid);
    try std.testing.expectEqualSlices(u8, s1.cid, (try s.firstStep(a)).?);
    // One record, two keys: `kernel/step` and `kernel/thread/<T>`, each at (tick, 0).
    const ks = try s.events(a, .{ .name = logm.STEP_FACT });
    try std.testing.expectEqual(@as(usize, 3), ks.len);
    const k1 = try s.events(a, .{ .name = try logm.threadFactName(a, t1) });
    try std.testing.expectEqual(@as(usize, 2), k1.len);
    try std.testing.expectEqualSlices(u8, s3.cid, k1[1].record);
    try std.testing.expectEqual(@as(i64, 3), k1[1].version.tick);
    try std.testing.expectEqual(@as(i64, 0), k1[1].version.i);
    // A step names its thread: else refused.
    try std.testing.expectError(error.BadStep, s.stepPut(a, .{ .map = &.{} }));

    // Nothing committed yet: the store holds no key; the write's own reads saw every change.
    try std.testing.expectEqualStrings("", try keyDump(a, mem.backend()));
    try s.commit();
    const want = try keyDump(a, mem.backend());
    try std.testing.expect(want.len > 0);
    // No log: no `log` pointer moved.
    try std.testing.expect(mem.ptr() == null);

    // reopen: the same keys answer the same
    const ix3 = try index.Index.init(gpa, mem.backend(), false);
    defer ix3.deinit();
    try std.testing.expect(!try ix3.load());
    try std.testing.expectEqualSlices(u8, u, (try ix3.store().chainTip(a, h)).?);
    try std.testing.expectEqualSlices(u8, tree2, (try ix3.store().headTree(a, "x/main")).?);
    const l = (try ix3.store().latestStep(a)).?;
    try std.testing.expectEqual(@as(i64, 3), l.tick);
    try std.testing.expectEqualSlices(u8, s3.cid, l.cid);
    try std.testing.expectEqualStrings(want, try keyDump(a, mem.backend()));
}

fn appendRequest(a: std.mem.Allocator, s: anytype, prev: *Value, n: *i64, request: []const u8, door: Value) !@import("store.zig").AppendResult {
    var e = cbor.MapBuilder.init(a);
    try e.put("kind", cbor.string("log"));
    try e.put("prev", prev.*);
    try e.put("time", .{ .array = try a.dupe(Value, &.{ cbor.int(1), cbor.int(n.*) }) });
    try e.put("request", .{ .cid = request });
    try e.put("door", door);
    const r = try s.logAppend(a, e.value());
    if (r == .ok) {
        prev.* = .{ .cid = r.ok };
        n.* += 1;
    }
    return r;
}

/// A fact's content (runtime stage B, objects: the stated fields, no name in it): {of, v} — the
/// test's own fields (`of` keeps two facts' contents apart).
fn evRec(a: std.mem.Allocator, of: []const u8, v: i64) !Value {
    var m = cbor.MapBuilder.init(a);
    try m.put("of", cbor.string(of));
    try m.put("v", cbor.int(v));
    return m.value();
}

/// A list item of a step's update: {name, value: <the content's link>}.
fn item(name: []const u8, c: []const u8) logm.Item {
    return .{ .name = name, .value = c };
}

fn putV(s: anytype, a: std.mem.Allocator, v: Value) ![]u8 {
    const blk = try cbor.block(a, v);
    try s.putBlock(blk.cid, blk.bytes);
    return blk.cid;
}

fn entry(a: std.mem.Allocator, s: anytype, n: i64) ![]u8 {
    var m = cbor.MapBuilder.init(a);
    try m.put("kind", cbor.string("test-entry"));
    try m.put("n", cbor.int(n));
    return putV(s, a, m.value());
}

test "index: the event index (0.5.0) — facts by name and version; prefix, after, limit, latest; committed and reopened, the same" {
    const gpa = std.testing.allocator;
    var arena = std.heap.ArenaAllocator.init(gpa);
    defer arena.deinit();
    const a = arena.allocator();
    var mem = Mem.init(gpa);
    defer mem.deinit();
    const ix = try index.Index.init(gpa, mem.backend(), false);
    defer ix.deinit();
    const s = ix.store();

    const t1 = try putV(s, a, try thread(a, 1, "a"));
    const t2 = try putV(s, a, try thread(a, 2, "b"));
    const e3 = try entry(a, s, 3);
    const e4 = try entry(a, s, 4);
    const x1 = try putV(s, a, try evRec(a, "x", 1));
    const y1 = try putV(s, a, try evRec(a, "y", 1));
    const o1 = try putV(s, a, try evRec(a, "o", 1));
    const x2 = try putV(s, a, try evRec(a, "x", 2));
    // Runtime stage B (objects): every item is a fact, its name the item's (whether a name is the
    // stating app's own is the kernel's check when it is stated: scheduler.zig factName).
    _ = try step(a, s, t1, e3, &.{ item("amm/pool/x", x1), item("amm/pool/y", y1) });
    _ = try step(a, s, t2, e3, &.{item("amm/output/o", o1)});
    _ = try step(a, s, t1, e4, &.{item("amm/pool/x", x2)});
    // The four facts, and each step's own two statements (`kernel/step`, `kernel/thread/<T>`).
    try std.testing.expectEqual(@as(usize, 4 + 3 * 2), (try ix.all(a, .events)).len);

    const x = try s.events(a, .{ .name = "amm/pool/x" });
    try std.testing.expectEqual(@as(usize, 2), x.len);
    try std.testing.expectEqualSlices(u8, x1, x[0].record);
    try std.testing.expectEqualSlices(u8, x2, x[1].record);
    // Stage S1: the version is the tick and the position (1: the step's first statement; 0 is the
    // step's own); no thread.
    try std.testing.expectEqual(@as(i64, 1), x[0].version.tick);
    try std.testing.expectEqual(@as(i64, 1), x[0].version.i);
    try std.testing.expectEqual(@as(i64, 3), x[1].version.tick);
    try std.testing.expectEqual(@as(i64, 1), x[1].version.i);
    // An exact name is not a prefix: amm/pool/x does not take amm/pool/xy (none here) nor amm/pool.
    try std.testing.expectEqual(@as(usize, 0), (try s.events(a, .{ .name = "amm/pool" })).len);
    // A prefix: every name it starts, newest last (by version, not by name).
    const pool = try s.events(a, .{ .name = "amm/pool/", .prefix = true });
    try std.testing.expectEqual(@as(usize, 3), pool.len);
    try std.testing.expectEqualSlices(u8, x1, pool[0].record);
    try std.testing.expectEqualSlices(u8, y1, pool[1].record);
    try std.testing.expectEqualSlices(u8, x2, pool[2].record);
    const all = try s.events(a, .{ .name = "amm/", .prefix = true });
    try std.testing.expectEqual(@as(usize, 4), all.len);
    // 0.8.0: by the step number, then `i`: t1's step (1) with x1 and y1, then t2's (2) with o1 — the
    // order the steps ran, whichever thread.
    try std.testing.expectEqualSlices(u8, x1, all[0].record);
    try std.testing.expectEqualSlices(u8, y1, all[1].record);
    try std.testing.expectEqualSlices(u8, o1, all[2].record);
    try std.testing.expectEqualSlices(u8, x2, all[3].record);
    // latest: the last per name.
    const latest = try s.events(a, .{ .name = "amm/", .prefix = true, .latest = true });
    try std.testing.expectEqual(@as(usize, 3), latest.len);
    try std.testing.expectEqualSlices(u8, x2, latest[2].record);
    // after: strictly after a version; limit: the first n.
    const after = try s.events(a, .{ .name = "amm/pool/", .prefix = true, .after = pool[0].version });
    try std.testing.expectEqual(@as(usize, 2), after.len);
    try std.testing.expectEqualSlices(u8, y1, after[0].record);
    const one = try s.events(a, .{ .name = "amm/pool/", .prefix = true, .after = pool[0].version, .limit = 1 });
    try std.testing.expectEqual(@as(usize, 1), one.len);
    try std.testing.expectEqualSlices(u8, y1, one[0].record);
    try std.testing.expectEqual(@as(usize, 0), (try s.events(a, .{ .name = "amm/pool/", .prefix = true, .after = pool[2].version })).len);

    // Committed and reopened: the same answers.
    try s.commit();
    const ix2 = try index.Index.init(gpa, mem.backend(), true);
    defer ix2.deinit();
    _ = try ix2.load();
    try sameRows(all, try ix2.store().events(a, .{ .name = "amm/", .prefix = true }));
    try sameRows(try s.events(a, .{ .name = "", .prefix = true }), try ix2.store().events(a, .{ .name = "", .prefix = true }));
    try sameRows(latest, try ix2.store().events(a, .{ .name = "amm/", .prefix = true, .latest = true }));
    try sameRows(one, try ix2.store().events(a, .{ .name = "amm/pool/", .prefix = true, .after = pool[0].version, .limit = 1 }));
}

fn sameRows(want: []const storem.EventRow, got: []const storem.EventRow) !void {
    try std.testing.expectEqual(want.len, got.len);
    for (want, got) |w, g| {
        try std.testing.expectEqualStrings(w.name, g.name);
        try std.testing.expectEqualSlices(u8, w.record, g.record);
        try std.testing.expectEqual(std.math.Order.eq, program.versionOrder(w.version, g.version));
    }
}

test "facts rows (kernel-app, heads): a fact whose content is no dag-cbor record (a git tree) is handed by its ID, `record` null — an own lookup and another source's; a record's row as before; an absent content still NotFound" {
    const gpa = std.testing.allocator;
    var arena = std.heap.ArenaAllocator.init(gpa);
    defer arena.deinit();
    const a = arena.allocator();
    var mem = Mem.init(gpa);
    defer mem.deinit();
    const ix = try index.Index.init(gpa, mem.backend(), false);
    defer ix.deinit();
    const s = ix.store();
    const tr = try @import("tree.zig").hashTree(a, &.{});
    try s.putBlock(tr.cid, tr.object);
    const rec = try putV(s, a, try evRec(a, "r", 1));
    const t = try putV(s, a, try thread(a, 1, "t"));
    const e = try entry(a, s, 1);
    _ = try step(a, s, t, e, &.{ item("x/r", rec), item("x/t", tr.cid) });
    try s.commit();
    // An own lookup (the `facts` import's and the host's `events` op's answer).
    const own = (try program.eventsValue(a, s, .{ .name = "x/", .prefix = true })).array;
    try std.testing.expectEqual(@as(usize, 2), own.len);
    try std.testing.expectEqualStrings("x/r", Value.str(own[0].get("name")).?);
    try std.testing.expectEqual(@as(i128, 1), own[0].get("record").?.get("v").?.int);
    try std.testing.expectEqualSlices(u8, rec, Value.cidOf(own[0].get("id")).?);
    try std.testing.expectEqualStrings("x/t", Value.str(own[1].get("name")).?);
    try std.testing.expect(own[1].get("record").? == .null);
    try std.testing.expectEqualSlices(u8, tr.cid, Value.cidOf(own[1].get("id")).?);
    try std.testing.expectEqual(@as(usize, 4), own[1].map.len);
    // Another source's rows (the chain slice's read of this store as that source).
    const src = (try program.sourceRowsValue(a, try index.Index.sourceRead(a, mem.backend(), .{ .name = "x/", .prefix = true }))).array;
    try std.testing.expectEqual(@as(usize, 2), src.len);
    try std.testing.expectEqual(@as(i128, 1), src[0].get("record").?.get("v").?.int);
    try std.testing.expect(src[1].get("record").? == .null);
    try std.testing.expectEqualSlices(u8, tr.cid, Value.cidOf(src[1].get("cid")).?);
    // A content not in the store: NotFound, as before (its codec decides only whether it is decoded).
    const gone = try cidm.create(a, cidm.GIT_RAW, cidm.SHA1, &([_]u8{7} ** 20));
    _ = try step(a, s, t, e, &.{item("x/gone", gone)});
    try std.testing.expectError(error.NotFound, program.eventsValue(a, s, .{ .name = "x/gone" }));
}

test "events (0.8.0): a step's own facts, read before its update, are exactly what the index answers after it — name, prefix, latest, after across the boundary, limit; by the step number" {
    const gpa = std.testing.allocator;
    var arena = std.heap.ArenaAllocator.init(gpa);
    defer arena.deinit();
    const a = arena.allocator();
    var mem = Mem.init(gpa);
    defer mem.deinit();
    const ix = try index.Index.init(gpa, mem.backend(), false);
    defer ix.deinit();
    const s = ix.store();

    const t1 = try putV(s, a, try thread(a, 1, "a"));
    const t2 = try putV(s, a, try thread(a, 2, "b"));
    const e3 = try entry(a, s, 3);
    const e5 = try entry(a, s, 5);
    const x0 = try putV(s, a, try evRec(a, "x", 0));
    const y0 = try putV(s, a, try evRec(a, "y", 0));
    const z5 = try putV(s, a, try evRec(a, "z", 5));
    const x5 = try putV(s, a, try evRec(a, "x", 50));
    // Committed: t1 step 1 at entry 3 (step number 1); t2 steps 1, 2 at entry 3, step 3 at entry 5 (step numbers 2, 3, 4).
    _ = try step(a, s, t1, e3, &.{ item("amm/pool/x", x0), item("amm/pool/y", y0) });
    _ = try step(a, s, t2, e3, &.{});
    _ = try step(a, s, t2, e3, &.{});
    _ = try step(a, s, t2, e5, &.{ item("amm/pool/z", z5), item("amm/pool/x", x5) });

    // The running step: t1's step 2 at entry 5, the instance's step 5 — stated p1 (x), p2 (y), p3 (x).
    const p1 = try putV(s, a, try evRec(a, "x", 1));
    const p2 = try putV(s, a, try evRec(a, "y", 2));
    const p3 = try putV(s, a, try evRec(a, "x", 3));
    const facts = [_]program.PendingFact{
        .{ .name = "amm/pool/x", .i = 1, .record = p1 },
        .{ .name = "amm/pool/y", .i = 2, .record = p2 },
        .{ .name = "amm/pool/x", .i = 3, .record = p3 },
    };
    var by = std.StringHashMap(std.ArrayListUnmanaged(u32)).init(a);
    try by.put("amm/pool/x", .{ .items = @constCast(&[_]u32{ 0, 2 }), .capacity = 2 });
    try by.put("amm/pool/y", .{ .items = @constCast(&[_]u32{1}), .capacity = 1 });
    const pd = program.Pending{ .tick = 5, .facts = &facts, .by_name = &by };
    const pd_scan = program.Pending{ .tick = 5, .facts = &facts };

    const committed_x = try s.events(a, .{ .name = "amm/pool/x" });
    // Position 0 of the running step: after every committed fact, before the step's own.
    const mid = storem.Version{ .tick = 5, .i = 0 };
    var qs = std.array_list.Managed(storem.EventsQuery).init(a);
    for ([_]bool{ false, true }) |latest| for ([_]?usize{ null, 1, 2, 3 }) |limit| for ([_]?storem.Version{ null, committed_x[0].version, mid }) |after| {
        try qs.append(.{ .name = "amm/pool/x", .latest = latest, .limit = limit, .after = after });
        try qs.append(.{ .name = "amm/pool/y", .latest = latest, .limit = limit, .after = after });
        try qs.append(.{ .name = "amm/pool/", .prefix = true, .latest = latest, .limit = limit, .after = after });
        try qs.append(.{ .name = "amm/", .prefix = true, .latest = latest, .limit = limit, .after = after });
        try qs.append(.{ .name = "amm/none", .latest = latest, .limit = limit, .after = after });
    };
    const before = try a.alloc([]storem.EventRow, qs.items.len);
    for (qs.items, before) |q, *b| {
        b.* = try program.eventsRows(a, s, q, pd);
        try sameRows(b.*, try program.eventsRows(a, s, q, pd_scan)); // the by-name map and the scan agree
    }
    // The examples by hand: x exact → x0 (step 1), t2's x5 (step 4), then this step's p1, p3 (step 5): the order the steps ran.
    try std.testing.expectEqual(@as(usize, 4), before[0].len);
    try std.testing.expectEqualSlices(u8, x5, before[0][1].record);
    try std.testing.expectEqualSlices(u8, p3, before[0][3].record);
    try std.testing.expectEqual(@as(i64, 3), before[0][3].version.i);
    try std.testing.expectEqual(@as(i64, 5), before[0][3].version.tick);

    // The step is stated: the index now holds its facts at the same versions, and answers the same
    // (its own record at position 0, under `kernel/`).
    const st = try step(a, s, t1, e5, &.{ item("amm/pool/x", p1), item("amm/pool/y", p2), item("amm/pool/x", p3) });
    try std.testing.expectEqual(@as(i64, 5), st.tick);
    for (qs.items, before) |q, b| try sameRows(try s.events(a, q), b);
    // Nothing pending: exactly the index.
    try sameRows(try s.events(a, .{ .name = "", .prefix = true }), try program.eventsRows(a, s, .{ .name = "", .prefix = true }, null));
}

/// A log entry at the index's next place, a request entry naming `body`'s record (unsigned: no unique key).
fn plainEntry(a: std.mem.Allocator, s: anytype, prev: *Value, n: *i64, body: []const u8) ![]const u8 {
    const r = try appendRequest(a, s, prev, n, try putV(s, a, cbor.string(body)), .{ .map = &.{} });
    return r.ok;
}

test "index (stage S2, design 2c): the two writes — write 1 an entry and its commit step, `log` moved to it; write 2 a step on its own, `log` unmoved; a reopened writer finds the latest step; a rollback drops a write" {
    var arena = std.heap.ArenaAllocator.init(std.testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    var mem = Mem.init(std.testing.allocator);
    defer mem.deinit();
    const ix = try index.Index.init(std.testing.allocator, mem.backend(), false);
    defer ix.deinit();
    const s = ix.store();
    var prev: Value = .null;
    var n: i64 = 0;
    const t = try putV(s, a, try thread(a, 1, "a"));

    // Write 1: the entry and its commit step — `log` moves to it.
    const e0 = try plainEntry(a, s, &prev, &n, "zero");
    const c0 = try step(a, s, t, e0, &.{});
    try s.commit();
    try std.testing.expectEqualSlices(u8, e0, mem.ptr().?);
    {
        const r = try index.Index.init(std.testing.allocator, mem.backend(), false);
        defer r.deinit();
        try std.testing.expect(try r.load());
        const l = (try r.store().latestStep(a)).?;
        try std.testing.expectEqual(@as(i64, 1), l.tick);
        try std.testing.expectEqualSlices(u8, c0.cid, l.cid);
        try std.testing.expectEqualSlices(u8, e0, (try r.store().logTip(a)).?);
    }
    // Write 2: its processing, on its own; `log` stays.
    const p0 = try step(a, s, t, e0, &.{});
    try s.commit();
    try std.testing.expectEqualSlices(u8, e0, mem.ptr().?);
    const at1 = try keyDump(a, mem.backend());

    // A second entry, its commit step and its processing, rolled back: nothing of it.
    _ = try plainEntry(a, s, &prev, &n, "one");
    _ = try step(a, s, t, prev.cid, &.{});
    _ = try step(a, s, t, prev.cid, &.{});
    s.rollback();
    const l1 = (try s.latestStep(a)).?;
    try std.testing.expectEqual(@as(i64, 2), l1.tick);
    try std.testing.expectEqualSlices(u8, p0.cid, l1.cid);
    try std.testing.expectEqualSlices(u8, e0, (try s.logTip(a)).?);
    try std.testing.expectEqualSlices(u8, e0, mem.ptr().?);
    try std.testing.expectEqualStrings(at1, try keyDump(a, mem.backend()));

    // Appended again (the same entry), saved; then processed.
    prev = .{ .cid = e0 };
    n = 1;
    const e1 = try plainEntry(a, s, &prev, &n, "one");
    _ = try step(a, s, t, e1, &.{});
    try s.commit();
    _ = try step(a, s, t, e1, &.{});
    try s.commit();
    try std.testing.expectEqualSlices(u8, e1, mem.ptr().?);

    // A reopened writer reads the position from the keys.
    const ix2 = try index.Index.init(std.testing.allocator, mem.backend(), false);
    defer ix2.deinit();
    try std.testing.expect(try ix2.load());
    try std.testing.expectEqual(@as(i64, 4), (try ix2.store().latestStep(a)).?.tick);
    try std.testing.expectEqualSlices(u8, e1, (try ix2.store().logTip(a)).?);
}

test "index (stage S2, the one guard): every write holds the latest `kernel/step` as this index loaded or last wrote it — a second writer's step, or entry, is refused ConditionLost and writes nothing; reloaded, it goes on from there; a new index expects no step, and no `log`" {
    var arena = std.heap.ArenaAllocator.init(std.testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    var mem = Mem.init(std.testing.allocator);
    defer mem.deinit();

    // Entry 0 and its commit step, written.
    const w0 = try index.Index.init(std.testing.allocator, mem.backend(), false);
    defer w0.deinit();
    var prev: Value = .null;
    var n: i64 = 0;
    const t = try putV(w0.store(), a, try thread(a, 1, "a"));
    const e0 = try plainEntry(a, w0.store(), &prev, &n, "zero");
    _ = try step(a, w0.store(), t, e0, &.{});
    try w0.store().commit();

    // Two writers loaded at that step.
    const wa = try index.Index.init(std.testing.allocator, mem.backend(), false);
    defer wa.deinit();
    try std.testing.expect(try wa.load());
    const wb = try index.Index.init(std.testing.allocator, mem.backend(), false);
    defer wb.deinit();
    try std.testing.expect(try wb.load());

    // A steps (a write 2: no entry).
    const sa = try step(a, wa.store(), t, e0, &.{});
    try wa.store().commit();
    const after_a = try keyDump(a, mem.backend());

    // B's step expects the step A stepped past: refused; nothing of B's write is written.
    _ = try step(a, wb.store(), t, e0, &.{item("x/b", e0)});
    try std.testing.expectError(error.ConditionLost, wb.store().commit());
    wb.store().rollback();
    try std.testing.expectEqualStrings(after_a, try keyDump(a, mem.backend()));
    // B's entry and its commit step: refused the same way; `log` unmoved.
    var pb: Value = .{ .cid = e0 };
    var nb: i64 = 1;
    _ = try plainEntry(a, wb.store(), &pb, &nb, "b");
    _ = try step(a, wb.store(), t, pb.cid, &.{});
    try std.testing.expectError(error.ConditionLost, wb.store().commit());
    wb.store().rollback();
    try std.testing.expectEqualSlices(u8, e0, mem.ptr().?);
    try std.testing.expectEqualStrings(after_a, try keyDump(a, mem.backend()));

    // B reloaded: it holds A's step, and its next step is the one after it.
    try wb.store().reload();
    try std.testing.expectEqualSlices(u8, sa.cid, (try wb.store().latestStep(a)).?.cid);
    const sb = try step(a, wb.store(), t, e0, &.{});
    try std.testing.expectEqual(sa.tick + 1, sb.tick);
    try wb.store().commit();

    // A new index over a store with no step expects none: a step put behind it refuses its write;
    // and one with no log expects no `log`: a `log` set behind it refuses its first entry.
    var fresh = Mem.init(std.testing.allocator);
    defer fresh.deinit();
    const wn = try index.Index.init(std.testing.allocator, fresh.backend(), false);
    defer wn.deinit();
    try std.testing.expect(!try wn.load());
    {
        const other = try index.Index.init(std.testing.allocator, fresh.backend(), false);
        defer other.deinit();
        _ = try step(a, other.store(), t, e0, &.{});
        try other.store().commit();
    }
    _ = try step(a, wn.store(), t, e0, &.{});
    try std.testing.expectError(error.ConditionLost, wn.store().commit());
    wn.store().rollback();
    var fresh2 = Mem.init(std.testing.allocator);
    defer fresh2.deinit();
    const wm = try index.Index.init(std.testing.allocator, fresh2.backend(), false);
    defer wm.deinit();
    try std.testing.expect(!try wm.load());
    try fresh2.backend().vt.setPointer(&fresh2, index.POINTER, e0, null);
    var pn: Value = .null;
    var nn: i64 = 0;
    const en = try plainEntry(a, wm.store(), &pn, &nn, "n");
    _ = try step(a, wm.store(), t, en, &.{});
    try std.testing.expectError(error.PointerMoved, wm.store().commit());
    try std.testing.expectEqualSlices(u8, e0, fresh2.ptr().?);
}

/// A head chain's update leaving the head naming no tree.
fn headNone(a: std.mem.Allocator, at: i64) !Value {
    var m = cbor.MapBuilder.init(a);
    try m.put("at", cbor.int(at));
    return m.value();
}

test "index: a write's own reads — the overlay over the store's keys: a put, a delete, ranges forward and reverse, a limit; rolled back, the store's" {
    var arena = std.heap.ArenaAllocator.init(std.testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    var mem = Mem.init(std.testing.allocator);
    defer mem.deinit();
    const ix = try index.Index.init(std.testing.allocator, mem.backend(), false);
    defer ix.deinit();
    const s = ix.store();
    // Five steps committed, each stating x/a; two heads naming trees.
    const t = try putV(s, a, try thread(a, 1, "t"));
    const e = try entry(a, s, 1);
    var vs: [6][]u8 = undefined;
    for (&vs, 0..) |*v, i| v.* = try putV(s, a, try evRec(a, "a", @intCast(i)));
    for (vs[0..5]) |v| _ = try step(a, s, t, e, &.{item("x/a", v)});
    const h1 = try s.chainOpen(a, try headOrigin(a, "x/h1"));
    const h2 = try s.chainOpen(a, try headOrigin(a, "x/h2"));
    _ = try s.chainAppend(a, h1, try headUpd(a, 1, vs[0]));
    _ = try s.chainAppend(a, h2, try headUpd(a, 2, vs[1]));
    try s.commit();
    // This write: a sixth step (keys put); x/h1 left naming none (a key deleted), x/h2 moved.
    _ = try step(a, s, t, e, &.{item("x/a", vs[5])});
    _ = try s.chainAppend(a, h1, try headNone(a, 3));
    _ = try s.chainAppend(a, h2, try headUpd(a, 4, vs[2]));
    try std.testing.expect((try s.headTree(a, "x/h1")) == null);
    try std.testing.expectEqualSlices(u8, vs[2], (try s.headTree(a, "x/h2")).?);
    // The latest (a reverse read) is the write's; a limit and `after` read over both.
    try std.testing.expectEqualSlices(u8, vs[5], (try s.events(a, .{ .name = "x/a", .latest = true }))[0].record);
    const all = try s.events(a, .{ .name = "x/a" });
    try std.testing.expectEqual(@as(usize, 6), all.len);
    const two = try s.events(a, .{ .name = "x/a", .after = all[3].version, .limit = 2 });
    try std.testing.expectEqual(@as(usize, 2), two.len);
    try std.testing.expectEqualSlices(u8, vs[5], two[1].record);
    // Rolled back: the store's.
    s.rollback();
    try std.testing.expectEqual(@as(usize, 5), (try s.events(a, .{ .name = "x/a" })).len);
    try std.testing.expectEqualSlices(u8, vs[4], (try s.events(a, .{ .name = "x/a", .latest = true }))[0].record);
    try std.testing.expectEqualSlices(u8, vs[0], (try s.headTree(a, "x/h1")).?);
    try std.testing.expectEqualSlices(u8, vs[1], (try s.headTree(a, "x/h2")).?);
}

test "index (stage S2): rebuildStart clears the keys in one write, `log` kept, no step held; the entries' steps stated again, each write its own, come to the same keys; a writer opened midway finds the latest step" {
    var arena = std.heap.ArenaAllocator.init(std.testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    var mem = Mem.init(std.testing.allocator);
    defer mem.deinit();
    const ix = try index.Index.init(std.testing.allocator, mem.backend(), false);
    defer ix.deinit();
    const s = ix.store();
    var prev: Value = .null;
    var n: i64 = 0;
    const t = try putV(s, a, try thread(a, 1, "x"));
    var es: [3][]const u8 = undefined;
    var vs: [3][]u8 = undefined;
    for (&es, &vs, 0..) |*e, *v, i| {
        v.* = try putV(s, a, try evRec(a, "n", @intCast(i)));
        e.* = try plainEntry(a, s, &prev, &n, if (i == 0) "e0" else if (i == 1) "e1" else "e2");
        _ = try step(a, s, t, e.*, &.{});
        try s.commit();
        _ = try step(a, s, t, e.*, &.{item("x/n", v.*)});
        try s.commit();
    }
    const full = try keyDump(a, mem.backend());

    // The rebuild's first write: the keys cleared but `m‖format`; `log` kept, no step.
    try ix.rebuildStart();
    try std.testing.expectEqualSlices(u8, es[2], mem.ptr().?);
    try std.testing.expectEqualStrings("6d666f726d6174 = 181b\n", try keyDump(a, mem.backend()));
    try std.testing.expect((try s.latestStep(a)) == null);
    try std.testing.expectEqualSlices(u8, es[2], (try s.logTip(a)).?);

    // Entry 0's two steps stated again (by hand, as the runtime's catch-up would), each its write.
    _ = try step(a, s, t, es[0], &.{});
    try s.commit();
    _ = try step(a, s, t, es[0], &.{item("x/n", vs[0])});
    try s.commit();
    try std.testing.expectEqualSlices(u8, es[2], mem.ptr().?);

    // Cut off here: a writer opened now finds the latest step — tick 2, on entry 0.
    const ix2 = try index.Index.init(std.testing.allocator, mem.backend(), false);
    defer ix2.deinit();
    try std.testing.expect(try ix2.load());
    const l = (try ix2.store().latestStep(a)).?;
    try std.testing.expectEqual(@as(i64, 2), l.tick);
    try std.testing.expectEqualSlices(u8, es[0], Value.cidOf((try ix2.store().get(a, l.cid)).?.get("in")).?);
    for (1..3) |i| {
        _ = try step(a, ix2.store(), t, es[i], &.{});
        try ix2.store().commit();
        _ = try step(a, ix2.store(), t, es[i], &.{item("x/n", vs[i])});
        try ix2.store().commit();
    }
    // The same keys as before the rebuild.
    try std.testing.expectEqualStrings(full, try keyDump(a, mem.backend()));
}

test "index (WP-K4): the events read seeks to `after` for one name — the same rows as reading every event of the name, for every `after` and `limit`; paging gives each once" {
    const gpa = std.testing.allocator;
    var arena = std.heap.ArenaAllocator.init(gpa);
    defer arena.deinit();
    const a = arena.allocator();
    var mem = Mem.init(gpa);
    defer mem.deinit();
    const ix = try index.Index.init(gpa, mem.backend(), false);
    defer ix.deinit();
    const s = ix.store();
    const t1 = try putV(s, a, try thread(a, 1, "a"));
    const t2 = try putV(s, a, try thread(a, 2, "b"));
    const e = try entry(a, s, 1);
    // Two names interleaved over 12 steps (several facts in some steps), and a name that extends one.
    var n: i64 = 10;
    while (n < 22) : (n += 1) {
        var list = std.array_list.Managed(logm.Item).init(a);
        try list.append(item("chain/watch/a/cb", try putV(s, a, try evRec(a, "a", n))));
        if (@mod(n, 3) == 0) try list.append(item("chain/watch/b/cb", try putV(s, a, try evRec(a, "b", n))));
        if (@mod(n, 4) == 0) try list.append(item("chain/watch/a/cb", try putV(s, a, try evRec(a, "a", n + 100))));
        if (@mod(n, 5) == 0) try list.append(item("chain/watch/a/cbx", try putV(s, a, try evRec(a, "ax", n))));
        _ = try step(a, s, if (@mod(n, 2) == 0) t1 else t2, e, list.items);
    }
    for ([_][]const u8{ "chain/watch/a/cb", "chain/watch/b/cb", "chain/watch/a/cbx" }) |name| {
        const every = try s.events(a, .{ .name = name });
        try std.testing.expect(every.len > 0);
        var cut: usize = 0;
        while (cut <= every.len) : (cut += 1) {
            const after: ?storem.Version = if (cut == 0) null else every[cut - 1].version;
            for ([_]?usize{ null, 1, 2, 5 }) |limit| {
                // The reference: every event of the name, those strictly after `after`, the first `limit`.
                var want = std.array_list.Managed(storem.EventRow).init(a);
                for (every) |r| if (after == null or r.version.order(after.?) == .gt) try want.append(r);
                const k = if (limit) |l| @min(l, want.items.len) else want.items.len;
                try sameRows(want.items[0..k], try s.events(a, .{ .name = name, .after = after, .limit = limit }));
                // latest with after: the last after it, if any.
                const lt = try s.events(a, .{ .name = name, .after = after, .latest = true });
                try std.testing.expectEqual(@as(usize, if (want.items.len > 0) 1 else 0), lt.len);
            }
        }
        // Paging by 2 from nothing: every event exactly once, in order.
        var got = std.array_list.Managed(storem.EventRow).init(a);
        var after: ?storem.Version = null;
        while (true) {
            const page = try s.events(a, .{ .name = name, .after = after, .limit = 2 });
            if (page.len == 0) break;
            try got.appendSlice(page);
            after = page[page.len - 1].version;
        }
        try sameRows(every, got.items);
    }
    // An `after` that is no event's version (between two): the same as the reference.
    const every = try s.events(a, .{ .name = "chain/watch/a/cb" });
    const mid = storem.Version{ .tick = every[2].version.tick, .i = every[2].version.i + 1 };
    var want = std.array_list.Managed(storem.EventRow).init(a);
    for (every) |r| if (r.version.order(mid) == .gt) try want.append(r);
    try sameRows(want.items, try s.events(a, .{ .name = "chain/watch/a/cb", .after = mid }));
}

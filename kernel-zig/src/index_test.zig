// index.zig over an in-memory backend: the steps (Part B: one per write, settled by the store at
// its commit — stated under `kernel/step` and `kernel/thread/<T>`, its facts beside it), the
// writes (plan-ka-stage5: the host's — the index only reads, and puts the format key with the first
// step), and what a write depends on (its reads).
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
    puts: usize = 0,

    fn init(gpa: std.mem.Allocator) Mem {
        return .{ .gpa = gpa, .blocks = std.StringHashMap([]u8).init(gpa), .keys = test_keys.Keys.init(gpa) };
    }
    fn deinit(m: *Mem) void {
        var it = m.blocks.iterator();
        while (it.next()) |e| {
            m.gpa.free(e.key_ptr.*);
            m.gpa.free(e.value_ptr.*);
        }
        m.blocks.deinit();
        m.keys.deinit();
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
    /// A call opened (as the host does): what it reads from here is held at its write.
    fn open(m: *Mem) void {
        m.keys.begin();
    }
    /// The host's write (plan-ka-stage5): the call's step (dag-cbor) settled, the format key the
    /// index puts with a step (formatPut), held to what the call read since `open` (opened here if
    /// it was not) — all or nothing (on an error nothing is written).
    fn write(m: *Mem, ix: *index.Index, step_: []const u8) !void {
        if (m.keys.batch == null) m.keys.begin();
        errdefer m.keys.rollback();
        try ix.formatPut();
        var arena = std.heap.ArenaAllocator.init(m.gpa);
        defer arena.deinit();
        const st = try m.keys.settle(arena.allocator(), step_);
        try m.keys.checkHolds();
        try put(m, st.cid, st.bytes);
        try m.keys.commit();
    }
    fn keyGet(ctx: *anyopaque, a: std.mem.Allocator, key: []const u8) anyerror!?[]u8 {
        return self(ctx).keys.readKey(a, key);
    }
    fn keyRange(ctx: *anyopaque, a: std.mem.Allocator, lo: []const u8, hi: ?[]const u8, limit: usize, reverse: bool) anyerror![]index.KV {
        return self(ctx).keys.read(a, lo, hi, limit, reverse);
    }
    fn keyPut(ctx: *anyopaque, key: []const u8, value: []const u8) anyerror!void {
        return self(ctx).keys.put(key, value);
    }
    const vt = index.Backend.VT{ .get = get, .has = has, .put = put, .keyGet = keyGet, .keyRange = keyRange, .keyPut = keyPut };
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

/// Part B: a step of `t` on the request `in`, stating `items` (its facts), ending "continue now":
/// its kernel part put, the step {thread, at, fuel, arrival, facts, ended, kernel} (dag-cbor) — not
/// written.
fn stepOnly(a: std.mem.Allocator, s: storem.Store, t: []const u8, in: []const u8, items: []const logm.Item) ![]const u8 {
    var c = cbor.MapBuilder.init(a);
    try c.put("wait", .{ .array = &.{} });
    try c.put("method", cbor.string("next"));
    var end = cbor.MapBuilder.init(a);
    try end.put("continue", c.value());
    var k = cbor.MapBuilder.init(a);
    try k.put("request", cbor.cidv(in));
    try k.put("method", cbor.string("start"));
    try k.put("launched", .{ .array = &.{} });
    try k.put("end", end.value());
    const xs = try a.alloc(Value, items.len);
    for (items, xs) |x, *o| o.* = try logm.itemValue(a, x);
    var m = cbor.MapBuilder.init(a);
    try m.put("thread", cbor.cidv(t));
    try m.put("at", cbor.int(0));
    try m.put("fuel", cbor.int(0));
    var arr = cbor.MapBuilder.init(a);
    try arr.put("request", cbor.cidv(in));
    try m.put("arrival", arr.value());
    try m.put("facts", .{ .array = xs });
    try m.put("ended", .{ .bool = false });
    try m.put("kernel", cbor.cidv(try s.put(a, k.value())));
    return cbor.encode(a, m.value());
}

/// The same, written (a write of its own, held to what was read since the call opened): the store
/// settles it. The settled step's tick and CID.
fn step(a: std.mem.Allocator, mem: *Mem, ix: *index.Index, t: []const u8, in: []const u8, items: []const logm.Item) !storem.StepAt {
    const st = try stepOnly(a, ix.store(), t, in, items);
    try mem.write(ix, st);
    return (try ix.store().latestStep(a)).?;
}

test "index (Part B): steps — each write's step settled by the store at its commit: the next tick, its parent the newest step; the newest step is the last `kernel/step`; a reopened index reads the same" {
    const gpa = std.testing.allocator;
    var arena = std.heap.ArenaAllocator.init(gpa);
    defer arena.deinit();
    const a = arena.allocator();
    var mem = Mem.init(gpa);
    defer mem.deinit();
    const ix = try index.Index.init(gpa, mem.backend());
    defer ix.deinit();
    const s = ix.store();

    const env = try cbor.cidOfValue(a, cbor.string("an envelope"));

    // Two threads' steps: ticks 1, 2, 3, in the order put, whichever thread.
    const t1 = try putV(s, a, try thread(a, 10, "a"));
    const t2 = try putV(s, a, try thread(a, 5, "b"));
    try std.testing.expect((try s.latestStep(a)) == null);
    const s1 = try step(a, &mem, ix, t1, env, &.{});
    const s2 = try step(a, &mem, ix, t2, env, &.{});
    const s3 = try step(a, &mem, ix, t1, env, &.{});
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
    // The settled step: its tick, its thread, its parent the step before it (none for the first).
    const st3 = (try s.get(a, s3.cid)).?;
    try std.testing.expectEqual(@as(i128, 3), st3.get("tick").?.int);
    try std.testing.expectEqualSlices(u8, t1, Value.cidOf(st3.get("thread")).?);
    try std.testing.expectEqualSlices(u8, s2.cid, Value.cidOf(st3.get("parent")).?);
    try std.testing.expect((try s.get(a, s1.cid)).?.get("parent") == null);
    // A step that names no thread is refused at the write (nothing written).
    try std.testing.expectError(error.BadStep, mem.write(ix, try cbor.encode(a, .{ .map = &.{} })));
    try std.testing.expectEqual(@as(i64, 3), (try s.latestStep(a)).?.tick);
    const want = try keyDump(a, mem.backend());
    try std.testing.expect(want.len > 0);

    // reopen: the same keys answer the same
    const ix3 = try index.Index.init(gpa, mem.backend());
    defer ix3.deinit();
    try std.testing.expect(try ix3.load()); // written: it has its format
    const l = (try ix3.store().latestStep(a)).?;
    try std.testing.expectEqual(@as(i64, 3), l.tick);
    try std.testing.expectEqualSlices(u8, s3.cid, l.cid);
    try std.testing.expectEqualStrings(want, try keyDump(a, mem.backend()));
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
    const ix = try index.Index.init(gpa, mem.backend());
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
    _ = try step(a, &mem, ix, t1, e3, &.{ item("amm/pool/x", x1), item("amm/pool/y", y1) });
    _ = try step(a, &mem, ix, t2, e3, &.{item("amm/output/o", o1)});
    _ = try step(a, &mem, ix, t1, e4, &.{item("amm/pool/x", x2)});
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

    // Reopened: the same answers.
    const ix2 = try index.Index.init(gpa, mem.backend());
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
        try std.testing.expectEqual(std.math.Order.eq, w.version.order(g.version));
    }
}

/// sameRows, `want` read while a step ran (its own facts at no tick yet), `got` once it settled at `tick`.
fn sameRowsAt(want: []const storem.EventRow, got: []const storem.EventRow, tick: i64) !void {
    const w = try std.testing.allocator.dupe(storem.EventRow, want);
    defer std.testing.allocator.free(w);
    for (w) |*r| if (r.version.tick == storem.Version.this_step) {
        r.version.tick = tick;
    };
    try sameRows(w, got);
}

test "facts rows by format: a dag-cbor record decoded; a git tree by its ID, `record` null; a bitcoin-tx block its bytes, null when not held; a zero hash null; an absent record or tree still NotFound" {
    const gpa = std.testing.allocator;
    var arena = std.heap.ArenaAllocator.init(gpa);
    defer arena.deinit();
    const a = arena.allocator();
    var mem = Mem.init(gpa);
    defer mem.deinit();
    const ix = try index.Index.init(gpa, mem.backend());
    defer ix.deinit();
    const s = ix.store();
    const tr = try @import("tree.zig").hashTree(a, &.{});
    try s.putBlock(tr.cid, tr.object);
    const rec = try putV(s, a, try evRec(a, "r", 1));
    const t = try putV(s, a, try thread(a, 1, "t"));
    const e = try entry(a, s, 1);
    _ = try step(a, &mem, ix, t, e, &.{ item("x/r", rec), item("x/t", tr.cid) });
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
    // A transaction (bitcoin-tx) held: its bytes; a merkle root (bitcoin-tx) not held: null; a
    // zero hash: null.
    const raw = "a transaction's bytes";
    const txc = try cidm.ofBitcoin(a, cidm.BITCOIN_TX, raw);
    try s.putBlock(txc, raw);
    const root = try cidm.create(a, cidm.BITCOIN_TX, cidm.DBL_SHA2_256, &([_]u8{9} ** 32));
    const zero = try cidm.create(a, cidm.BITCOIN_TX, cidm.DBL_SHA2_256, &([_]u8{0} ** 32));
    _ = try step(a, &mem, ix, t, e, &.{ item("y/tx", txc), item("y/root", root), item("y/zero", zero) });
    const by = (try program.eventsValue(a, s, .{ .name = "y/", .prefix = true })).array;
    try std.testing.expectEqual(@as(usize, 3), by.len);
    try std.testing.expectEqualStrings("y/tx", Value.str(by[0].get("name")).?);
    try std.testing.expectEqualStrings(raw, by[0].get("record").?.bytes);
    try std.testing.expectEqualStrings("y/root", Value.str(by[1].get("name")).?);
    try std.testing.expect(by[1].get("record").? == .null);
    try std.testing.expectEqualSlices(u8, root, Value.cidOf(by[1].get("id")).?);
    try std.testing.expect(by[2].get("record").? == .null);
    // A content not in the store: NotFound, as before (its codec decides only whether it is decoded).
    const gone = try cidm.create(a, cidm.GIT_RAW, cidm.SHA1, &([_]u8{7} ** 20));
    _ = try step(a, &mem, ix, t, e, &.{item("x/gone", gone)});
    try std.testing.expectError(error.NotFound, program.eventsValue(a, s, .{ .name = "x/gone" }));
}

test "events (0.8.0): a step's own facts, read before its update, are exactly what the index answers after it — name, prefix, latest, after across the boundary, limit; by the step number" {
    const gpa = std.testing.allocator;
    var arena = std.heap.ArenaAllocator.init(gpa);
    defer arena.deinit();
    const a = arena.allocator();
    var mem = Mem.init(gpa);
    defer mem.deinit();
    const ix = try index.Index.init(gpa, mem.backend());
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
    _ = try step(a, &mem, ix, t1, e3, &.{ item("amm/pool/x", x0), item("amm/pool/y", y0) });
    _ = try step(a, &mem, ix, t2, e3, &.{});
    _ = try step(a, &mem, ix, t2, e3, &.{});
    _ = try step(a, &mem, ix, t2, e5, &.{ item("amm/pool/z", z5), item("amm/pool/x", x5) });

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
    const pd = program.Pending{ .facts = &facts, .by_name = &by };
    const pd_scan = program.Pending{ .facts = &facts };

    const committed_x = try s.events(a, .{ .name = "amm/pool/x" });
    // After every committed fact, before the running step's own (at no tick yet: after every one).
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
    try std.testing.expectEqual(storem.Version.this_step, before[0][3].version.tick);
    // Handed as {i}: "this step, place i" (plan-ka-stage3 B.9).
    const hv = try storem.versionValue(a, before[0][3].version);
    try std.testing.expect(hv.get("tick") == null);
    try std.testing.expectEqual(@as(i128, 3), hv.get("i").?.int);

    // The step is settled: the index now holds its facts at its tick and the same places, and
    // answers the same (its own record at position 0, under `kernel/`).
    const st = try step(a, &mem, ix, t1, e5, &.{ item("amm/pool/x", p1), item("amm/pool/y", p2), item("amm/pool/x", p3) });
    try std.testing.expectEqual(@as(i64, 5), st.tick);
    for (qs.items, before) |q, b| try sameRowsAt(b, try s.events(a, q), st.tick);
    // Nothing pending: exactly the index.
    try sameRows(try s.events(a, .{ .name = "", .prefix = true }), try program.eventsRows(a, s, .{ .name = "", .prefix = true }, null));
}

test "index (design 2c, Part B; kernel-app stage 4): the writes — each a step of its own, settled at the next tick; the format key at the first; a rollback drops a write; a reopened writer finds the newest step" {
    var arena = std.heap.ArenaAllocator.init(std.testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    var mem = Mem.init(std.testing.allocator);
    defer mem.deinit();
    const ix = try index.Index.init(std.testing.allocator, mem.backend());
    defer ix.deinit();
    try std.testing.expect(!try ix.load()); // never written: no format key
    const s = ix.store();
    const t = try putV(s, a, try thread(a, 1, "a"));

    // Write 1: a step (the format key with it).
    const r0 = try putV(s, a, cbor.string("zero"));
    const c0 = try step(a, &mem, ix, t, r0, &.{});
    {
        const r = try index.Index.init(std.testing.allocator, mem.backend());
        defer r.deinit();
        try std.testing.expect(try r.load());
        const l = (try r.store().latestStep(a)).?;
        try std.testing.expectEqual(@as(i64, 1), l.tick);
        try std.testing.expectEqualSlices(u8, c0.cid, l.cid);
    }
    // Write 2: the next step, on its own.
    const p0 = try step(a, &mem, ix, t, r0, &.{});
    const at1 = try keyDump(a, mem.backend());

    // A third, not written (the host drops it): nothing of it.
    mem.open();
    _ = try stepOnly(a, s, t, try putV(s, a, cbor.string("one")), &.{item("x/one", r0)});
    mem.keys.rollback();
    const l1 = (try s.latestStep(a)).?;
    try std.testing.expectEqual(@as(i64, 2), l1.tick);
    try std.testing.expectEqualSlices(u8, p0.cid, l1.cid);
    try std.testing.expectEqualStrings(at1, try keyDump(a, mem.backend()));

    // Written again; then the next.
    _ = try step(a, &mem, ix, t, r0, &.{item("x/one", r0)});
    _ = try step(a, &mem, ix, t, r0, &.{});

    // A reopened writer reads the newest step from the keys.
    const ix2 = try index.Index.init(std.testing.allocator, mem.backend());
    defer ix2.deinit();
    try std.testing.expect(try ix2.load());
    try std.testing.expectEqual(@as(i64, 4), (try ix2.store().latestStep(a)).?.tick);
}

test "index (Part B): no step guard — two writers loaded at one step both land, at consecutive ticks, each its parent the step before; a write whose read changed is refused ConditionLost and writes nothing, and goes on once reloaded" {
    var arena = std.heap.ArenaAllocator.init(std.testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    var mem = Mem.init(std.testing.allocator);
    defer mem.deinit();

    // A first step, written.
    const w0 = try index.Index.init(std.testing.allocator, mem.backend());
    defer w0.deinit();
    const t = try putV(w0.store(), a, try thread(a, 1, "a"));
    const e0 = try putV(w0.store(), a, cbor.string("zero"));
    _ = try step(a, &mem, w0, t, e0, &.{});

    // Two writers loaded at that step.
    const wa = try index.Index.init(std.testing.allocator, mem.backend());
    defer wa.deinit();
    try std.testing.expect(try wa.load());
    const wb = try index.Index.init(std.testing.allocator, mem.backend());
    defer wb.deinit();
    try std.testing.expect(try wb.load());

    // A steps, then B, which read nothing A wrote: both land, B's at the next tick after A's.
    const sa = try step(a, &mem, wa, t, e0, &.{});
    const sb = try step(a, &mem, wb, t, e0, &.{item("x/b", e0)});
    try std.testing.expectEqual(sa.tick + 1, sb.tick);
    try std.testing.expectEqualSlices(u8, sa.cid, Value.cidOf((try wb.store().get(a, sb.cid)).?.get("parent")).?);

    // B reads x/b in its write; a newer version of x/b lands before B commits (another writer's,
    // put straight into the store's committed keys: this backend keeps one batch): B's write
    // depends on what it read, and is refused; nothing of it is written.
    mem.open();
    try std.testing.expectEqual(@as(usize, 1), (try wb.store().events(a, .{ .name = "x/b", .latest = true })).len);
    const behind = try std.mem.concat(a, u8, &.{ "v", try index.Index.eventKey(a, "x/b", .{ .tick = sb.tick + 50, .i = 1 }) });
    try mem.keys.committed.put(try mem.gpa.dupe(u8, behind), try mem.gpa.dupe(u8, try cbor.encode(a, cbor.cidv(t))));
    const after_a = try keyDump(a, mem.backend());
    const lost = try stepOnly(a, wb.store(), t, e0, &.{item("x/c", e0)});
    try std.testing.expectError(error.ConditionLost, mem.write(wb, lost));
    try std.testing.expectEqualStrings(after_a, try keyDump(a, mem.backend()));
    // Called again (the host's rerun), B goes on: its next step is the one after the newest.
    const sb2 = try step(a, &mem, wb, t, e0, &.{item("x/c", e0)});
    try std.testing.expectEqual(sb.tick + 1, sb2.tick);
}

test "index (WP-K4): the events read seeks to `after` for one name — the same rows as reading every event of the name, for every `after` and `limit`; paging gives each once" {
    const gpa = std.testing.allocator;
    var arena = std.heap.ArenaAllocator.init(gpa);
    defer arena.deinit();
    const a = arena.allocator();
    var mem = Mem.init(gpa);
    defer mem.deinit();
    const ix = try index.Index.init(gpa, mem.backend());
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
        _ = try step(a, &mem, ix, if (@mod(n, 2) == 0) t1 else t2, e, list.items);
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

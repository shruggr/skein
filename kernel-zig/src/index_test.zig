// index.zig over an in-memory backend: the maps follow chains, commits write only new nodes, and an import (the rebuild path)
// comes to the same state record as the incremental path.
const std = @import("std");
const cbor = @import("cbor");
const cidm = @import("cid");
const index = @import("index.zig");
const test_keys = @import("test_keys.zig");
const program = @import("program.zig");
const storem = @import("store.zig");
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
        if (m.ptrs.fetchRemove(name)) |old| {
            m.gpa.free(old.key);
            m.gpa.free(old.value);
        }
        try m.ptrs.put(try m.gpa.dupe(u8, name), try m.gpa.dupe(u8, cid));
    }
    const vt = index.Backend.VT{ .get = get, .has = has, .put = put, .begin = begin, .commit = commit, .rollback = rollback, .pointer = pointer, .setPointer = setPointer, .keyGet = keyGet, .keyRange = keyRange, .keyPut = keyPut, .keyDel = keyDel, .keyClear = keyClear, .source = noSource, .chainTx = noTx };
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

fn thread(a: std.mem.Allocator, at: i64, nonce: []const u8) !Value {
    var m = cbor.MapBuilder.init(a);
    try m.put("kind", cbor.string("thread"));
    try m.put("at", cbor.int(at));
    try m.put("nonce", cbor.string(nonce));
    return m.value();
}

fn upd(a: std.mem.Allocator, state: []const u8, at: i64, until: ?i64, awaits: ?[]const u8) !Value {
    var m = cbor.MapBuilder.init(a);
    try m.put("state", cbor.string(state));
    try m.put("at", cbor.int(at));
    if (until) |u| try m.put("until", cbor.int(u));
    if (awaits) |c| try m.put("awaits", try cbor.cidArray(a, &.{c}));
    return m.value();
}

test "index: maps follow chains; a commit writes the write's keys; a reopened index reads the same" {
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
    const t1 = try s.chainOpen(a, try thread(a, 10, "a"));
    const t2 = try s.chainOpen(a, try thread(a, 5, "b"));
    const t3 = try s.chainOpen(a, try thread(a, 7, "c"));
    try std.testing.expectEqual(@as(usize, 3), (try s.resting(a)).len);
    // 0.8.0: resting in (the tip's step number, origin) order — none has an update yet: the origins' bytes;
    // threads in (at, origin) order
    var least = t1;
    for ([_][]const u8{ t2, t3 }) |t| if (std.mem.order(u8, t, least) == .lt) {
        least = @constCast(t);
    };
    try std.testing.expectEqualSlices(u8, least, (try s.resting(a))[0]);
    try std.testing.expectEqualSlices(u8, t1, (try s.threads(a))[0]);

    _ = try s.chainAppend(a, t1, try upd(a, "running", 11, null, null));
    _ = try s.chainAppend(a, t1, try upd(a, "waiting", 12, 500, null));
    _ = try s.chainAppend(a, t2, try upd(a, "waiting", 13, null, env));
    _ = try s.chainAppend(a, t3, try upd(a, "finished", 14, null, null));
    try std.testing.expectEqual(@as(usize, 2), (try s.resting(a)).len);
    const aw = try s.awaiting(a, env);
    try std.testing.expectEqual(@as(usize, 1), aw.len);
    try std.testing.expectEqualSlices(u8, t2, aw[0]);
    try std.testing.expectEqual(@as(usize, 2), (try s.chainUpdates(a, t1)).?.len);
    try std.testing.expectError(error.NotFound, s.chainAppend(a, env, try upd(a, "x", 1, null, null)));
    try std.testing.expectError(error.NoAt, s.chainAppend(a, t1, .{ .map = &.{} }));

    // t1 runs on; t2's await stays
    const u = try s.chainAppend(a, t1, try upd(a, "running", 600, null, null));
    try std.testing.expectEqualSlices(u8, u, (try s.chainTip(a, t1)).?);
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
    try std.testing.expectEqual(@as(usize, 2), (try ix3.store().resting(a)).len);
    try std.testing.expectEqualSlices(u8, u, (try ix3.store().chainTip(a, t1)).?);
    try std.testing.expectEqual(@as(usize, 1), (try ix3.store().awaiting(a, env)).len);
    try std.testing.expectEqualStrings(want, try keyDump(a, mem.backend()));
}

test "index: a kept record's refs are edges with the record's own rel (#37)" {
    const gpa = std.testing.allocator;
    var arena = std.heap.ArenaAllocator.init(gpa);
    defer arena.deinit();
    const a = arena.allocator();
    var mem = Mem.init(gpa);
    defer mem.deinit();
    const ix = try index.Index.init(gpa, mem.backend(), false);
    defer ix.deinit();
    const s = ix.store();

    const t = try s.chainOpen(a, try thread(a, 10, "k"));
    const tx = try cbor.cidOfValue(a, cbor.string("a transaction"));
    const base = try cbor.cidOfValue(a, cbor.string("a record it was built on"));
    // A kept record that mentions tx and derives from `base`, and a kept block that is not a map.
    var ref1 = cbor.MapBuilder.init(a);
    try ref1.put("to", cbor.cidv(tx));
    try ref1.put("rel", cbor.string("mentions"));
    var ref2 = cbor.MapBuilder.init(a);
    try ref2.put("to", cbor.cidv(base));
    try ref2.put("rel", cbor.string("derives-from"));
    try ref2.put("locator", cbor.string("#0"));
    var rec = cbor.MapBuilder.init(a);
    try rec.put("kind", cbor.string("wallet-result"));
    try rec.put("refs", .{ .array = try a.dupe(Value, &.{ ref1.value(), ref2.value() }) });
    const kept = try cbor.block(a, rec.value());
    try Mem.put(&mem, kept.cid, kept.bytes);
    const plain = try cbor.block(a, cbor.string("no refs here"));
    try Mem.put(&mem, plain.cid, plain.bytes);
    var u = cbor.MapBuilder.init(a);
    try u.put("state", cbor.string("finished"));
    try u.put("at", cbor.int(11));
    try u.put("kept", try cbor.cidArray(a, &.{ plain.cid, kept.cid }));
    _ = try s.chainAppend(a, t, u.value());

    // edges: to ‖ from ‖ seq ‖ ord → [rel, locator]; `to` is the target's CID string.
    const edges = try ix.all(a, .edges);
    try std.testing.expectEqual(@as(usize, 2), edges.len);
    const tx_s = try cidm.format(a, tx);
    var seen: usize = 0;
    for (edges) |kv| {
        const v = kv.value.array;
        if (std.mem.indexOf(u8, kv.key, tx_s) != null) {
            try std.testing.expectEqualStrings("mentions", Value.str(v[0]).?);
            try std.testing.expect(v[1] == .null);
        } else {
            try std.testing.expectEqualStrings("derives-from", Value.str(v[0]).?);
            try std.testing.expectEqualStrings("#0", Value.str(v[1]).?);
        }
        seen += 1;
    }
    try std.testing.expectEqual(@as(usize, 2), seen);

    // Committed and reopened: the same edges.
    try s.commit();
    const ix2 = try index.Index.init(gpa, mem.backend(), true);
    defer ix2.deinit();
    _ = try ix2.load();
    try std.testing.expectEqual(@as(usize, 2), (try ix2.all(a, .edges)).len);
    try std.testing.expectEqual(@as(usize, 1), (try ix2.store().edges(a, tx, "mentions")).len);
}

fn hexBytes(a: std.mem.Allocator, s: []const u8) ![]u8 {
    const out = try a.alloc(u8, s.len / 2);
    _ = try std.fmt.hexToBytes(out, s);
    return out;
}

test "index: a kept bitcoin transaction's inputs are edges from the block (#42); a header none; edgesTo answers who spent txid:vout" {
    const gpa = std.testing.allocator;
    var arena = std.heap.ArenaAllocator.init(gpa);
    defer arena.deinit();
    const a = arena.allocator();
    var mem = Mem.init(gpa);
    defer mem.deinit();
    const ix = try index.Index.init(gpa, mem.backend(), false);
    defer ix.deinit();
    const s = ix.store();
    const bitcoin = @import("bitcoin.zig");

    // Mainnet block 170's header and its one spend (f4184fc5 spends 0437cd7f:0).
    const header = try hexBytes(a, "0100000055bd840a78798ad0da853f68974f3d183e2bd1db6a842c1feecf222a00000000ff104ccb05421ab93e63f8c3ce5c2c2e9dbb37de2764b3a3175c8166562cac7d51b96a49ffff001d283e9e70");
    const tx = try hexBytes(a, "0100000001c997a5e56e104102fa209c6a852dd90660a20b2d9c352423edce25857fcd3704000000004847304402204e45e16932b8af514961a1d3a1a25fdf3f4f7732e9d624c6c61548ab5fb8cd410220181522ec8eca07de4860a4acdd12909d831cc56cbbac4622082221a8768d1d0901ffffffff0200ca9a3b00000000434104ae1a62fe09c5f51b13905f07f06b99a2f7159b2225f374cd378d71302fa28414e7aab37397f554a7df5f142c21c1b7303b8a0626f1baded5c72a704f7e6cd84cac00286bee0000000043410411db93e1dcdb8a016b49840f8c53bc1eb68a382e97b1482ecad7b148a6909a5cb2e0eaddfb84ccf9744464f82e160bfa9b8b64f9d4c03f999b8643f656b412a3ac00000000");
    const hc = try cidm.ofBitcoin(a, cidm.BITCOIN_BLOCK, header);
    const tc = try cidm.ofBitcoin(a, cidm.BITCOIN_TX, tx);
    try s.putBlock(hc, header);
    try s.putBlock(tc, tx);
    // A block put but not kept indexes nothing.
    try std.testing.expectEqual(@as(usize, 0), (try ix.all(a, .edges)).len);

    // Two threads keep the transaction (the second adds nothing); the first keeps the header too.
    const t1 = try s.chainOpen(a, try thread(a, 10, "one"));
    const t2 = try s.chainOpen(a, try thread(a, 20, "two"));
    for ([_][]const u8{ t1, t2 }, 0..) |t, i| {
        var u = cbor.MapBuilder.init(a);
        try u.put("state", cbor.string("finished"));
        try u.put("at", cbor.int(30 + @as(i64, @intCast(i))));
        try u.put("kept", try cbor.cidArray(a, if (i == 0) &.{ tc, hc } else &.{tc}));
        _ = try s.chainAppend(a, t, u.value());
    }
    try std.testing.expectEqual(@as(usize, 1), (try ix.all(a, .edges)).len);

    // Who spent 0437cd7f:0 — a prefix scan on the target, the locator the vout.
    const spent = Value.cidOf((try bitcoin.decode(a, cidm.BITCOIN_TX, tx)).get("vin").?.array[0].get("txid")).?;
    const hits = try s.edges(a, spent, "spends");
    try std.testing.expectEqual(@as(usize, 1), hits.len);
    try std.testing.expectEqualSlices(u8, tc, hits[0].from);
    try std.testing.expectEqual(@as(i64, 0), hits[0].seq);
    try std.testing.expectEqual(@as(i128, 0), Value.intOf(hits[0].locator).?);
    try std.testing.expectEqual(@as(usize, 0), (try s.edges(a, spent, "mentions")).len);
    // The header, kept, contributes no edges (#42 decided 2026-09-30): not
    // to its previous header, not to its merkle root.
    const hv = try bitcoin.decode(a, cidm.BITCOIN_BLOCK, header);
    try std.testing.expectEqual(@as(usize, 0), (try s.edges(a, Value.cidOf(hv.get("previousblockhash")).?, null)).len);
    try std.testing.expectEqual(@as(usize, 0), (try s.edges(a, Value.cidOf(hv.get("merkleroot")).?, null)).len);

    // Committed and reopened: the same edge.
    try s.commit();
    const ix2 = try index.Index.init(gpa, mem.backend(), true);
    defer ix2.deinit();
    _ = try ix2.load();
    try std.testing.expectEqual(@as(usize, 1), (try ix2.store().edges(a, spent, "spends")).len);
}

fn appendRequest(a: std.mem.Allocator, s: anytype, prev: *Value, n: *i64, request: []const u8, door: Value) !@import("store.zig").AppendResult {
    var e = cbor.MapBuilder.init(a);
    try e.put("kind", cbor.string("log"));
    try e.put("prev", prev.*);
    try e.put("n", cbor.int(n.*));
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

test "index (skein next): a signed request record is admitted once — keyed on what arrived (door.received when a check rewrote it); a replay refused, nothing written; an unsigned one may recur" {
    const gpa = std.testing.allocator;
    var arena = std.heap.ArenaAllocator.init(gpa);
    defer arena.deinit();
    const a = arena.allocator();
    var mem = Mem.init(gpa);
    defer mem.deinit();
    const ix = try index.Index.init(gpa, mem.backend(), false);
    defer ix.deinit();
    const s = ix.store();

    var sig = cbor.MapBuilder.init(a);
    try sig.put("scheme", cbor.string("signed"));
    var rq = cbor.MapBuilder.init(a);
    try rq.put("kind", cbor.string("request"));
    try rq.put("payload", .{ .map = &.{} });
    try rq.put("signature", sig.value());
    const signed = try cbor.block(a, rq.value());
    try s.putBlock(signed.cid, signed.bytes);
    var uq = cbor.MapBuilder.init(a);
    try uq.put("kind", cbor.string("request"));
    try uq.put("payload", .{ .map = &.{} });
    const plain = try cbor.block(a, uq.value());
    try s.putBlock(plain.cid, plain.bytes);

    var sd = cbor.MapBuilder.init(a);
    try sd.put("scheme", cbor.string("signed"));
    const signed_door = sd.value();
    const none: Value = .{ .map = &.{} };
    var prev: Value = .null;
    var n: i64 = 0;
    try std.testing.expect((try appendRequest(a, s, &prev, &n, signed.cid, signed_door)) == .ok);
    const puts = mem.puts;
    const again = try appendRequest(a, s, &prev, &n, signed.cid, signed_door);
    try std.testing.expect(again == .rejected);
    try std.testing.expectEqualStrings("duplicate-envelope", again.rejected.reason.text());
    try std.testing.expectEqual(puts, mem.puts); // nothing written
    try std.testing.expectEqual(@as(usize, 1), (try ix.all(a, .log)).len);
    try std.testing.expect((try s.byUnique(a, signed.cid)) != null);
    // A content-proven (unsigned) arrival is not unique: its row's checks and the chain app judge it.
    try std.testing.expect((try appendRequest(a, s, &prev, &n, plain.cid, none)) == .ok);
    try std.testing.expect((try appendRequest(a, s, &prev, &n, plain.cid, none)) == .ok);
    try std.testing.expectEqual(@as(usize, 3), (try ix.all(a, .log)).len);
    // A rewritten signed request: keyed on door.received, whatever record the entry names.
    var rd = cbor.MapBuilder.init(a);
    try rd.put("scheme", cbor.string("signed"));
    try rd.put("received", .{ .cid = signed.cid });
    try std.testing.expect((try appendRequest(a, s, &prev, &n, plain.cid, rd.value())) == .rejected);
}

fn evRec(a: std.mem.Allocator, name: []const u8, app: ?[]const u8, v: i64) !Value {
    var m = cbor.MapBuilder.init(a);
    try m.put("kind", cbor.string("event"));
    try m.put("event", cbor.string(name));
    if (app) |x| try m.put("app", cbor.string(x));
    try m.put("v", cbor.int(v));
    return m.value();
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

fn emitting(a: std.mem.Allocator, at: i64, input: []const u8, emitted: []const []const u8) !Value {
    var m = cbor.MapBuilder.init(a);
    try m.put("state", cbor.string("finished"));
    try m.put("at", cbor.int(at));
    try m.put("input", cbor.cidv(input));
    try m.put("emitted", (try cbor.cidArray(a, emitted)).?);
    // 0.8.0: the instance's step number — here the step's time less 9 (the tests' steps run at 10, 11, …).
    try m.put("ord", cbor.int(at - 9));
    return m.value();
}

test "index: the event index (0.5.0) — facts by name and place; prefix, after, limit, latest; names not under their app apart; committed and reopened, the same" {
    const gpa = std.testing.allocator;
    var arena = std.heap.ArenaAllocator.init(gpa);
    defer arena.deinit();
    const a = arena.allocator();
    var mem = Mem.init(gpa);
    defer mem.deinit();
    const ix = try index.Index.init(gpa, mem.backend(), false);
    defer ix.deinit();
    const s = ix.store();

    const t1 = try s.chainOpen(a, try thread(a, 1, "a"));
    const t2 = try s.chainOpen(a, try thread(a, 2, "b"));
    const e3 = try entry(a, s, 3);
    const e4 = try entry(a, s, 4);
    const x1 = try putV(s, a, try evRec(a, "amm/pool/x", "amm", 1));
    const y1 = try putV(s, a, try evRec(a, "amm/pool/y", "amm", 1));
    const o1 = try putV(s, a, try evRec(a, "amm/output/o", "amm", 1));
    const sub = try putV(s, a, try evRec(a, "subscribe", "amm", 1)); // not under its app: not indexed
    const stray = try putV(s, a, try evRec(a, "chain/tx/z", "amm", 1)); // not under its app: not indexed
    const bare = try putV(s, a, try evRec(a, "amm/pool/x", null, 9)); // no app: not indexed
    const x2 = try putV(s, a, try evRec(a, "amm/pool/x", "amm", 2));
    _ = try s.chainAppend(a, t1, try emitting(a, 10, e3, &.{ x1, sub, y1, stray, bare }));
    _ = try s.chainAppend(a, t2, try emitting(a, 11, e3, &.{o1}));
    _ = try s.chainAppend(a, t1, try emitting(a, 12, e4, &.{x2}));
    try std.testing.expectEqual(@as(usize, 4), (try ix.all(a, .events)).len);

    const x = try s.events(a, .{ .name = "amm/pool/x" });
    try std.testing.expectEqual(@as(usize, 2), x.len);
    try std.testing.expectEqualSlices(u8, x1, x[0].record);
    try std.testing.expectEqualSlices(u8, x2, x[1].record);
    try std.testing.expectEqual(@as(i64, 1), x[0].place.s);
    try std.testing.expectEqual(@as(i64, 0), x[0].place.i);
    try std.testing.expectEqualSlices(u8, t1, x[0].place.thread);
    try std.testing.expectEqual(@as(i64, 3), x[1].place.s);
    // An exact name is not a prefix: amm/pool/x does not take amm/pool/xy (none here) nor amm/pool.
    try std.testing.expectEqual(@as(usize, 0), (try s.events(a, .{ .name = "amm/pool" })).len);
    // A prefix: every name it starts, newest last (by place, not by name).
    const pool = try s.events(a, .{ .name = "amm/pool/", .prefix = true });
    try std.testing.expectEqual(@as(usize, 3), pool.len);
    try std.testing.expectEqualSlices(u8, x1, pool[0].record);
    try std.testing.expectEqualSlices(u8, y1, pool[1].record);
    try std.testing.expectEqualSlices(u8, x2, pool[2].record);
    const all = try s.events(a, .{ .name = "", .prefix = true });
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
    // after: strictly after a place; limit: the first n.
    const after = try s.events(a, .{ .name = "amm/pool/", .prefix = true, .after = pool[0].place });
    try std.testing.expectEqual(@as(usize, 2), after.len);
    try std.testing.expectEqualSlices(u8, y1, after[0].record);
    const one = try s.events(a, .{ .name = "amm/pool/", .prefix = true, .after = pool[0].place, .limit = 1 });
    try std.testing.expectEqual(@as(usize, 1), one.len);
    try std.testing.expectEqualSlices(u8, y1, one[0].record);
    try std.testing.expectEqual(@as(usize, 0), (try s.events(a, .{ .name = "amm/pool/", .prefix = true, .after = pool[2].place })).len);

    // Committed and reopened: the same answers.
    try s.commit();
    const ix2 = try index.Index.init(gpa, mem.backend(), true);
    defer ix2.deinit();
    _ = try ix2.load();
    try sameRows(all, try ix2.store().events(a, .{ .name = "", .prefix = true }));
    try sameRows(latest, try ix2.store().events(a, .{ .name = "amm/", .prefix = true, .latest = true }));
    try sameRows(one, try ix2.store().events(a, .{ .name = "amm/pool/", .prefix = true, .after = pool[0].place, .limit = 1 }));
}

fn sameRows(want: []const storem.EventRow, got: []const storem.EventRow) !void {
    try std.testing.expectEqual(want.len, got.len);
    for (want, got) |w, g| {
        try std.testing.expectEqualStrings(w.name, g.name);
        try std.testing.expectEqualSlices(u8, w.record, g.record);
        try std.testing.expectEqual(std.math.Order.eq, program.placeOrder(w.place, g.place));
    }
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

    const t1 = try s.chainOpen(a, try thread(a, 1, "a"));
    const t2 = try s.chainOpen(a, try thread(a, 2, "b"));
    const e3 = try entry(a, s, 3);
    const e5 = try entry(a, s, 5);
    const x0 = try putV(s, a, try evRec(a, "amm/pool/x", "amm", 0));
    const y0 = try putV(s, a, try evRec(a, "amm/pool/y", "amm", 0));
    const z5 = try putV(s, a, try evRec(a, "amm/pool/z", "amm", 5));
    const x5 = try putV(s, a, try evRec(a, "amm/pool/x", "amm", 50));
    // Committed: t1 step 1 at entry 3 (step number 1); t2 steps 1, 2 at entry 3, step 3 at entry 5 (step numbers 2, 3, 4).
    _ = try s.chainAppend(a, t1, try emitting(a, 10, e3, &.{ x0, y0 }));
    const nf = try putV(s, a, try evRec(a, "subscribe", "amm", 0)); // not under its app: not indexed
    _ = try s.chainAppend(a, t2, try emitting(a, 11, e3, &.{nf}));
    _ = try s.chainAppend(a, t2, try emitting(a, 12, e3, &.{nf}));
    _ = try s.chainAppend(a, t2, try emitting(a, 13, e5, &.{ z5, x5 }));

    // The running step: t1's step 2 at entry 5, the instance's step 5 — emitted p1 (x), a name not under its app (not a fact), p2 (y), p3 (x).
    const p1 = try putV(s, a, try evRec(a, "amm/pool/x", "amm", 1));
    const sub = try putV(s, a, try evRec(a, "subscribe", "amm", 1));
    const p2 = try putV(s, a, try evRec(a, "amm/pool/y", "amm", 2));
    const p3 = try putV(s, a, try evRec(a, "amm/pool/x", "amm", 3));
    const facts = [_]program.PendingFact{
        .{ .name = "amm/pool/x", .i = 0, .record = p1 },
        .{ .name = "amm/pool/y", .i = 2, .record = p2 },
        .{ .name = "amm/pool/x", .i = 3, .record = p3 },
    };
    var by = std.StringHashMap(std.ArrayListUnmanaged(u32)).init(a);
    try by.put("amm/pool/x", .{ .items = @constCast(&[_]u32{ 0, 2 }), .capacity = 2 });
    try by.put("amm/pool/y", .{ .items = @constCast(&[_]u32{1}), .capacity = 1 });
    const pd = program.Pending{ .s = 5, .thread = t1, .facts = &facts, .by_name = &by };
    const pd_scan = program.Pending{ .s = 5, .thread = t1, .facts = &facts };

    const committed_x = try s.events(a, .{ .name = "amm/pool/x" });
    const mid = storem.Place{ .s = 5, .i = 0, .thread = t1 };
    var qs = std.array_list.Managed(storem.EventsQuery).init(a);
    for ([_]bool{ false, true }) |latest| for ([_]?usize{ null, 1, 2, 3 }) |limit| for ([_]?storem.Place{ null, committed_x[0].place, mid }) |after| {
        try qs.append(.{ .name = "amm/pool/x", .latest = latest, .limit = limit, .after = after });
        try qs.append(.{ .name = "amm/pool/y", .latest = latest, .limit = limit, .after = after });
        try qs.append(.{ .name = "amm/pool/", .prefix = true, .latest = latest, .limit = limit, .after = after });
        try qs.append(.{ .name = "", .prefix = true, .latest = latest, .limit = limit, .after = after });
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
    try std.testing.expectEqual(@as(i64, 3), before[0][3].place.i);
    try std.testing.expectEqual(@as(i64, 5), before[0][3].place.s);

    // The update is written: the index now holds them at the same places, and answers the same.
    _ = try s.chainAppend(a, t1, try emitting(a, 14, e5, &.{ p1, sub, p2, p3 }));
    for (qs.items, before) |q, b| try sameRows(try s.events(a, q), b);
    // Nothing pending: exactly the index.
    try sameRows(try s.events(a, .{ .name = "", .prefix = true }), try program.eventsRows(a, s, .{ .name = "", .prefix = true }, null));
}

/// A log entry at the index's next place, a request entry naming `body`'s record (unsigned: no unique key).
fn plainEntry(a: std.mem.Allocator, s: anytype, prev: *Value, n: *i64, body: []const u8) ![]const u8 {
    const r = try appendRequest(a, s, prev, n, try putV(s, a, cbor.string(body)), .{ .map = &.{} });
    return r.ok;
}

test "index (format 16, design 2c): the two writes — an entry is saved alone, the cursor not moved, and a reopened writer finds it unprocessed; its processing is saved on its own, `log` unmoved; a rollback drops a write" {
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

    // Write 1: the entry alone — `log` moves to it, the cursor (0) written with it.
    const e0 = try plainEntry(a, s, &prev, &n, "zero");
    try s.commit();
    try std.testing.expectEqualSlices(u8, e0, mem.ptr().?);
    {
        const r = try index.Index.init(std.testing.allocator, mem.backend(), false);
        defer r.deinit();
        try std.testing.expect(try r.load());
        try std.testing.expectEqual(@as(i64, 0), try r.store().cursorGet());
        try std.testing.expectEqualSlices(u8, e0, (try r.store().logTip(a)).?);
        try std.testing.expectEqual(@as(usize, 0), r.behind());
    }
    // Write 2: its processing, on its own; `log` stays.
    _ = try s.chainOpen(a, try thread(a, 1, "a"));
    try s.cursorSet(1);
    try s.commit();
    try std.testing.expectEqualSlices(u8, e0, mem.ptr().?);
    const at1 = try keyDump(a, mem.backend());

    // A second entry, processed, then rolled back: nothing of it; the position back to entry 0.
    _ = try plainEntry(a, s, &prev, &n, "one");
    _ = try s.chainOpen(a, try thread(a, 2, "b"));
    try s.cursorSet(2);
    s.rollback();
    try std.testing.expectEqual(@as(i64, 1), try s.cursorGet());
    try std.testing.expectEqualSlices(u8, e0, (try s.logTip(a)).?);
    try std.testing.expectEqual(@as(usize, 1), (try s.threads(a)).len);
    try std.testing.expectEqualSlices(u8, e0, mem.ptr().?);
    try std.testing.expectEqualStrings(at1, try keyDump(a, mem.backend()));

    // Appended again (the same entry), saved; then processed.
    prev = .{ .cid = e0 };
    n = 1;
    const e1 = try plainEntry(a, s, &prev, &n, "one");
    try s.commit();
    try s.cursorSet(2);
    try s.commit();
    try std.testing.expectEqualSlices(u8, e1, mem.ptr().?);

    // A reopened writer reads the position from the keys.
    const ix2 = try index.Index.init(std.testing.allocator, mem.backend(), false);
    defer ix2.deinit();
    try std.testing.expect(try ix2.load());
    try std.testing.expectEqual(@as(i64, 2), try ix2.store().cursorGet());
    try std.testing.expectEqualSlices(u8, e1, (try ix2.store().logTip(a)).?);
    try std.testing.expectEqual(@as(usize, 0), ix2.behind());
}

test "index (WP-K2): every write expects `log` as this index loaded or last wrote it — a second writer's write is refused PointerMoved and writes nothing; a new index expects no pointer" {
    var arena = std.heap.ArenaAllocator.init(std.testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    var mem = Mem.init(std.testing.allocator);
    defer mem.deinit();

    // Entry 0, written.
    const w0 = try index.Index.init(std.testing.allocator, mem.backend(), false);
    defer w0.deinit();
    var prev: Value = .null;
    var n: i64 = 0;
    const e0 = try plainEntry(a, w0.store(), &prev, &n, "zero");
    try w0.store().cursorSet(1);
    try w0.store().commit();

    // Two writers loaded at entry 0.
    const wa = try index.Index.init(std.testing.allocator, mem.backend(), false);
    defer wa.deinit();
    try std.testing.expect(try wa.load());
    const wb = try index.Index.init(std.testing.allocator, mem.backend(), false);
    defer wb.deinit();
    try std.testing.expect(try wb.load());

    // A writes entry 1.
    var pa: Value = .{ .cid = e0 };
    var na: i64 = 1;
    const ea = try plainEntry(a, wa.store(), &pa, &na, "a");
    try wa.store().cursorSet(2);
    try wa.store().commit();
    try std.testing.expectEqualSlices(u8, ea, mem.ptr().?);
    const after_a = try keyDump(a, mem.backend());

    // B's entry 1 expects entry 0 at `log`: refused; nothing of B's write is written.
    var pb: Value = .{ .cid = e0 };
    var nb: i64 = 1;
    _ = try plainEntry(a, wb.store(), &pb, &nb, "b");
    try wb.store().cursorSet(2);
    try std.testing.expectError(error.PointerMoved, wb.store().commit());
    wb.store().rollback();
    try std.testing.expectEqualSlices(u8, ea, mem.ptr().?);
    try std.testing.expectEqualStrings(after_a, try keyDump(a, mem.backend()));

    // A goes on.
    const eb = try plainEntry(a, wa.store(), &pa, &na, "a2");
    try wa.store().cursorSet(3);
    try wa.store().commit();
    try std.testing.expectEqualSlices(u8, eb, mem.ptr().?);

    // A new index over a store with no log expects none: a `log` set behind it refuses its first write.
    var fresh = Mem.init(std.testing.allocator);
    defer fresh.deinit();
    const wn = try index.Index.init(std.testing.allocator, fresh.backend(), false);
    defer wn.deinit();
    try std.testing.expect(!try wn.load());
    try fresh.backend().vt.setPointer(&fresh, index.POINTER, e0, null);
    var pn: Value = .null;
    var nn: i64 = 0;
    _ = try plainEntry(a, wn.store(), &pn, &nn, "n");
    try wn.store().cursorSet(1);
    try std.testing.expectError(error.PointerMoved, wn.store().commit());
    try std.testing.expectEqualSlices(u8, e0, fresh.ptr().?);
}

test "index: a write's own reads — the overlay over the store's keys: a put, a delete, ranges forward and reverse, a limit past the write's deletes" {
    var arena = std.heap.ArenaAllocator.init(std.testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    var mem = Mem.init(std.testing.allocator);
    defer mem.deinit();
    const ix = try index.Index.init(std.testing.allocator, mem.backend(), false);
    defer ix.deinit();
    const s = ix.store();
    // Five threads committed: five `threads` keys in the store.
    var ts: [5][]u8 = undefined;
    for (&ts, 0..) |*t, i| t.* = try s.chainOpen(a, try thread(a, @intCast(10 + i), "t"));
    try s.commit();
    // This write: the first two finish (their `resting` keys deleted), a sixth begins (a key put).
    for (ts[0..2]) |t| _ = try s.chainAppend(a, t, try upd(a, "finished", 20, null, null));
    const t6 = try s.chainOpen(a, try thread(a, 1, "first"));
    // resting (by step number 0, then origin): the store's five less two, plus the sixth.
    const r = try s.resting(a);
    try std.testing.expectEqual(@as(usize, 4), r.len);
    for (r) |x| for (ts[0..2]) |t| try std.testing.expect(!std.mem.eql(u8, x, t));
    // threads by at: the sixth (at 1) first; the newest-first read answers it last.
    const th = try s.threads(a);
    try std.testing.expectEqual(@as(usize, 6), th.len);
    try std.testing.expectEqualSlices(u8, t6, th[5]);
    // unstepped: resting under step number 0, a range with an upper bound, over the write's deletes.
    try std.testing.expectEqual(@as(usize, 4), (try s.unstepped(a)).len);
    // Rolled back: the store's five again.
    s.rollback();
    try std.testing.expectEqual(@as(usize, 5), (try s.resting(a)).len);
    try std.testing.expectEqual(@as(usize, 5), (try s.threads(a)).len);
}

test "index (R-c4, ruling 3): the signer's answers are pointers of their own — seen by the write that records them, set at its commit, never cleared by a rebuild; rebuildStart clears the keys in one write, `log` kept, the whole log the tail; a writer opened midway finds what is left" {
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
    var es: [3][]const u8 = undefined;
    const ans = try putV(s, a, cbor.string("an oracle record"));
    const t = try putV(s, a, cbor.string("a thread"));
    for (&es, 0..) |*e, i| {
        e.* = try plainEntry(a, s, &prev, &n, if (i == 0) "e0" else if (i == 1) "e1" else "e2");
        _ = try s.chainOpen(a, try thread(a, @intCast(i), "x"));
        if (i == 1) {
            try s.signerRecord(t, 4, 0, ans);
            try std.testing.expectEqualSlices(u8, ans, (try s.signerAnswer(a, t, 4, 0)).?);
            try std.testing.expect((try mem.backend().vt.pointer(&mem, a, try index.signerName(a, t, 4, 0))) == null);
            // The same answer again: nothing more; another for the same call: refused.
            try s.signerRecord(t, 4, 0, ans);
            try std.testing.expectError(error.SignerDiverged, s.signerRecord(t, 4, 0, es[0]));
        }
        try s.cursorSet(n);
        try s.commit();
    }
    const name = try index.signerName(a, t, 4, 0);
    try std.testing.expectEqualSlices(u8, ans, (try mem.backend().vt.pointer(&mem, a, name)).?);
    const full = try keyDump(a, mem.backend());

    // The rebuild's first write: the keys cleared but `m‖format`; `log` and the signer's answer kept.
    try ix.rebuildStart();
    try std.testing.expectEqualSlices(u8, es[2], mem.ptr().?);
    try std.testing.expectEqualSlices(u8, ans, (try mem.backend().vt.pointer(&mem, a, name)).?);
    try std.testing.expectEqualStrings("6d666f726d6174 = 12\n", try keyDump(a, mem.backend()));
    try std.testing.expectEqual(@as(usize, 3), ix.behind());
    try std.testing.expect((try s.logTip(a)) == null);
    try std.testing.expectEqual(@as(i64, 0), try s.cursorGet());
    // A new entry may not be appended while the log's own are not taken.
    try std.testing.expectError(error.LogBehind, appendRequest(a, s, &prev, &n, es[0], .{ .map = &.{} }));

    // Entry 0 taken (here processed by hand, as the runtime would), one write: `log` stays at the tip.
    try std.testing.expect(try ix.adoptTail());
    _ = try s.chainOpen(a, try thread(a, 0, "x"));
    try s.cursorSet(1);
    try s.commit();
    try std.testing.expectEqualSlices(u8, es[2], mem.ptr().?);
    try std.testing.expectEqualSlices(u8, es[0], (try s.logTip(a)).?);

    // Cut off here: a writer opened now finds the two left, from `log` back by `prev`.
    const ix2 = try index.Index.init(std.testing.allocator, mem.backend(), false);
    defer ix2.deinit();
    try std.testing.expect(try ix2.load());
    try std.testing.expectEqual(@as(usize, 2), ix2.behind());
    try std.testing.expectEqual(@as(i64, 1), try ix2.store().cursorGet());
    for (1..3) |i| {
        try std.testing.expect(try ix2.adoptTail());
        _ = try ix2.store().chainOpen(a, try thread(a, @intCast(i), "x"));
        try ix2.store().cursorSet(@intCast(i + 1));
        try ix2.store().commit();
    }
    try std.testing.expect(!try ix2.adoptTail());
    try std.testing.expectEqual(@as(usize, 0), ix2.behind());
    // The same keys as before the rebuild.
    try std.testing.expectEqualStrings(full, try keyDump(a, mem.backend()));
    // A read-only index never looks for a tail.
    const v = try index.Index.init(std.testing.allocator, mem.backend(), true);
    defer v.deinit();
    _ = try v.load();
    try std.testing.expectEqual(@as(usize, 0), v.behind());
}

/// A ping entry (the chain slice): its door.read {source, name, version, cid}.
fn appendPing(a: std.mem.Allocator, s: anytype, prev: *Value, n: *i64, source: []const u8, fact: []const u8, version: u64) !@import("store.zig").AppendResult {
    const rec = try putV(s, a, try evRec(a, fact, "chain", @intCast(version)));
    var vb: [8]u8 = undefined;
    std.mem.writeInt(u64, &vb, version, .big);
    var pkg = cbor.MapBuilder.init(a);
    try pkg.put("source", cbor.string(source));
    try pkg.put("fact", cbor.string(fact));
    const ev = try putV(s, a, pkg.value());
    var e = cbor.MapBuilder.init(a);
    try e.put("kind", cbor.string("log"));
    try e.put("prev", prev.*);
    try e.put("n", cbor.int(n.*));
    try e.put("time", .{ .array = try a.dupe(Value, &.{ cbor.int(1), cbor.int(n.*) }) });
    try e.put("event", .{ .cid = ev });
    try e.put("name", cbor.string("x/heard"));
    var r = cbor.MapBuilder.init(a);
    try r.put("source", cbor.string(source));
    try r.put("name", cbor.string(fact));
    try r.put("version", .{ .bytes = try a.dupe(u8, &vb) });
    try r.put("cid", .{ .cid = rec });
    var d = cbor.MapBuilder.init(a);
    try d.put("read", r.value());
    try e.put("door", d.value());
    const out = try s.logAppend(a, e.value());
    if (out == .ok) {
        prev.* = .{ .cid = out.ok };
        n.* += 1;
    }
    return out;
}

test "index (the chain slice): the taken map — per source and fact, the version a ping took and its entry, written with the entry; the append refuses a version at or below it (already-taken), nothing written; read again after a reopen" {
    const gpa = std.testing.allocator;
    var arena = std.heap.ArenaAllocator.init(gpa);
    defer arena.deinit();
    const a = arena.allocator();
    var mem = Mem.init(gpa);
    defer mem.deinit();
    const ix = try index.Index.init(gpa, mem.backend(), false);
    defer ix.deinit();
    const s = ix.store();
    var prev: Value = .null;
    var n: i64 = 0;
    try std.testing.expect((try s.taken(a, "chain", "chain/tx/ab")) == null);
    try std.testing.expect((try appendPing(a, s, &prev, &n, "chain", "chain/tx/ab", 5)) == .ok);
    const t = (try s.taken(a, "chain", "chain/tx/ab")).?;
    try std.testing.expectEqual(@as(u64, 5), std.mem.readInt(u64, t.version[0..8], .big));
    try std.testing.expectEqualSlices(u8, prev.cid, t.entry);
    try s.cursorSet(n);
    try s.commit();
    {
        const ro = try index.Index.init(gpa, mem.backend(), true);
        defer ro.deinit();
        _ = try ro.load();
        try std.testing.expectEqualSlices(u8, prev.cid, (try ro.store().taken(a, "chain", "chain/tx/ab")).?.entry);
    }
    // At or below: refused; nothing written.
    for ([_]u64{ 4, 5 }) |v| {
        const ptr = try a.dupe(u8, mem.ptr().?);
        const r = try appendPing(a, s, &prev, &n, "chain", "chain/tx/ab", v);
        try std.testing.expect(r == .rejected);
        try std.testing.expectEqualStrings("already-taken", r.rejected.reason.text());
        try std.testing.expectEqualSlices(u8, ptr, mem.ptr().?);
        try std.testing.expectEqual(@as(usize, 1), (try ix.all(a, .log)).len);
    }
    // Above (a gap), another fact, another source: taken.
    try std.testing.expect((try appendPing(a, s, &prev, &n, "chain", "chain/tx/ab", 9)) == .ok);
    try std.testing.expect((try appendPing(a, s, &prev, &n, "chain", "chain/tx/cd", 1)) == .ok);
    try std.testing.expect((try appendPing(a, s, &prev, &n, "peer", "chain/tx/ab", 1)) == .ok);
    try std.testing.expectEqual(@as(u64, 9), std.mem.readInt(u64, (try s.taken(a, "chain", "chain/tx/ab")).?.version[0..8], .big));
    // One value per source and fact.
    try std.testing.expectEqual(@as(usize, 3), (try ix.all(a, .taken)).len);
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
    const t1 = try s.chainOpen(a, try thread(a, 1, "a"));
    const t2 = try s.chainOpen(a, try thread(a, 2, "b"));
    const e = try entry(a, s, 1);
    // Two names interleaved over 12 steps (several facts in some steps), and a name that extends one.
    var step: i64 = 10;
    while (step < 22) : (step += 1) {
        var list = std.array_list.Managed([]const u8).init(a);
        try list.append(try putV(s, a, try evRec(a, "chain/watch/a/cb", "chain", step)));
        if (@mod(step, 3) == 0) try list.append(try putV(s, a, try evRec(a, "chain/watch/b/cb", "chain", step)));
        if (@mod(step, 4) == 0) try list.append(try putV(s, a, try evRec(a, "chain/watch/a/cb", "chain", step + 100)));
        if (@mod(step, 5) == 0) try list.append(try putV(s, a, try evRec(a, "chain/watch/a/cbx", "chain", step)));
        _ = try s.chainAppend(a, if (@mod(step, 2) == 0) t1 else t2, try emitting(a, step, e, list.items));
    }
    for ([_][]const u8{ "chain/watch/a/cb", "chain/watch/b/cb", "chain/watch/a/cbx" }) |name| {
        const every = try s.events(a, .{ .name = name });
        try std.testing.expect(every.len > 0);
        var cut: usize = 0;
        while (cut <= every.len) : (cut += 1) {
            const after: ?storem.Place = if (cut == 0) null else every[cut - 1].place;
            for ([_]?usize{ null, 1, 2, 5 }) |limit| {
                // The reference: every event of the name, those strictly after `after`, the first `limit`.
                var want = std.array_list.Managed(storem.EventRow).init(a);
                for (every) |r| if (after == null or r.place.order(after.?) == .gt) try want.append(r);
                const n = if (limit) |l| @min(l, want.items.len) else want.items.len;
                try sameRows(want.items[0..n], try s.events(a, .{ .name = name, .after = after, .limit = limit }));
                // latest with after: the last after it, if any.
                const lt = try s.events(a, .{ .name = name, .after = after, .latest = true });
                try std.testing.expectEqual(@as(usize, if (want.items.len > 0) 1 else 0), lt.len);
            }
        }
        // Paging by 2 from nothing: every event exactly once, in order.
        var got = std.array_list.Managed(storem.EventRow).init(a);
        var after: ?storem.Place = null;
        while (true) {
            const page = try s.events(a, .{ .name = name, .after = after, .limit = 2 });
            if (page.len == 0) break;
            try got.appendSlice(page);
            after = page[page.len - 1].place;
        }
        try sameRows(every, got.items);
    }
    // An `after` that is no event's place (between two): the same as the reference.
    const every = try s.events(a, .{ .name = "chain/watch/a/cb" });
    const mid = storem.Place{ .s = every[2].place.s, .i = every[2].place.i + 1, .thread = every[2].place.thread };
    var want = std.array_list.Managed(storem.EventRow).init(a);
    for (every) |r| if (r.place.order(mid) == .gt) try want.append(r);
    try sameRows(want.items, try s.events(a, .{ .name = "chain/watch/a/cb", .after = mid }));
}

test "WP-K9: unstepped is resting's step-number-0 range — the threads with no update (or no ord), in resting's order; a stepped one is not in it" {
    const gpa = std.testing.allocator;
    var arena = std.heap.ArenaAllocator.init(gpa);
    defer arena.deinit();
    const a = arena.allocator();
    var mem = Mem.init(gpa);
    defer mem.deinit();
    const ix = try index.Index.init(gpa, mem.backend(), false);
    defer ix.deinit();
    const s = ix.store();

    const t1 = try s.chainOpen(a, try thread(a, 10, "a"));
    const t2 = try s.chainOpen(a, try thread(a, 5, "b"));
    const t3 = try s.chainOpen(a, try thread(a, 7, "c"));
    // No update yet: all three, in resting's order.
    try std.testing.expectEqual(@as(usize, 3), (try s.unstepped(a)).len);
    for (try s.resting(a), try s.unstepped(a)) |x, y| try std.testing.expectEqualSlices(u8, x, y);
    // t1 stepped (an update with a step number): it rests, not unstepped. t2's update has no `ord`: still under 0.
    var u = cbor.MapBuilder.init(a);
    try u.put("state", cbor.string("waiting"));
    try u.put("at", cbor.int(11));
    try u.put("ord", cbor.int(1));
    _ = try s.chainAppend(a, t1, u.value());
    _ = try s.chainAppend(a, t2, try upd(a, "waiting", 12, null, null));
    try std.testing.expectEqual(@as(usize, 3), (try s.resting(a)).len);
    const un = try s.unstepped(a);
    try std.testing.expectEqual(@as(usize, 2), un.len);
    for (un) |x| try std.testing.expect(!std.mem.eql(u8, x, t1));
    _ = t3;
}

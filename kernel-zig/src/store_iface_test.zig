// The storage interface (index.zig `Backend`), once for every native backend: the only test that
// compares databases. The same scripted sequence — get / has / put, begin / commit / rollback,
// pointer / setPointer, then close and reopen — on SQLite (sqlite_store.zig) and on a RocksDB set
// (rocksdb_store.zig); each answer is written to a transcript, and the two transcripts are the same
// bytes. (The browser build's backend, web_store.zig, is the JS shim's: kernel-zig/web/kernel.js
// MemoryStore and src/host/store-sqlite.ts SqliteSetStore, compared by src/host/store-iface.test.ts.)
const std = @import("std");
const cbor = @import("cbor");
const index = @import("index.zig");
const SqliteStore = @import("sqlite_store.zig").SqliteStore;
const RocksStore = @import("rocksdb_store.zig").RocksStore;

const testing = std.testing;

/// What a test opens: a backend, and how to close it.
const Opened = struct {
    b: index.Backend,
    ctx: *anyopaque,
    close: *const fn (ctx: *anyopaque) void,
};

fn openSqlite(path: []const u8) !Opened {
    const s = try SqliteStore.open(testing.allocator, testing.io, path);
    return .{ .b = s.backend(), .ctx = s, .close = struct {
        fn f(p: *anyopaque) void {
            @as(*SqliteStore, @ptrCast(@alignCast(p))).close();
        }
    }.f };
}

fn openRocks(dir: []const u8) !Opened {
    const s = try RocksStore.open(testing.allocator, testing.io, dir, "iface");
    return .{ .b = s.backend(), .ctx = s, .close = struct {
        fn f(p: *anyopaque) void {
            @as(*RocksStore, @ptrCast(@alignCast(p))).close();
        }
    }.f };
}

/// One batch: put the block (`bc`, `bb`), move pointer `name` to `cid` expecting `expected`, commit.
/// The error's name when refused (at the move or at the commit, as the backend compares), else
/// "written".
fn moveName(B: index.Backend, bc: []const u8, bb: []const u8, name: []const u8, cid: []const u8, expected: ?[]const u8) ![]const u8 {
    try B.vt.begin(B.ctx);
    B.vt.put(B.ctx, bc, bb) catch |e| {
        B.vt.rollback(B.ctx);
        return @errorName(e);
    };
    B.vt.setPointer(B.ctx, name, cid, expected) catch |e| {
        B.vt.rollback(B.ctx);
        return @errorName(e);
    };
    B.vt.commit(B.ctx) catch |e| {
        B.vt.rollback(B.ctx);
        return @errorName(e);
    };
    return "written";
}

/// The script over one backend (`open` twice: the second time is the reopen); its transcript.
fn script(a: std.mem.Allocator, open: *const fn ([]const u8) anyerror!Opened, where: []const u8) ![]u8 {
    var out: std.ArrayList(u8) = .empty;
    const w = struct {
        fn line(o: *std.ArrayList(u8), al: std.mem.Allocator, what: []const u8, v: ?[]const u8) !void {
            try o.appendSlice(al, what);
            if (v) |x| {
                try o.appendSlice(al, " = ");
                for (x) |byte| try o.print(al, "{x:0>2}", .{byte});
            } else try o.appendSlice(al, " = none");
            try o.append(al, '\n');
        }
        fn text(o: *std.ArrayList(u8), al: std.mem.Allocator, what: []const u8, v: []const u8) !void {
            try o.print(al, "{s} = {s}\n", .{ what, v });
        }
        fn yes(o: *std.ArrayList(u8), al: std.mem.Allocator, what: []const u8, v: bool) !void {
            try o.print(al, "{s} = {}\n", .{ what, v });
        }
    };
    const x = try cbor.block(a, cbor.string("x: committed outside a batch"));
    const y = try cbor.block(a, cbor.string("y: in a batch rolled back"));
    const z = try cbor.block(a, cbor.string("z: in a batch committed"));
    const r = try cbor.block(a, cbor.string("r: in a batch refused"));

    {
        const s = try open(where);
        defer s.close(s.ctx);
        const B = s.b;
        try w.line(&out, a, "get x before", try B.vt.get(B.ctx, a, x.cid));
        try w.yes(&out, a, "has x before", try B.vt.has(B.ctx, x.cid));
        try w.line(&out, a, "pointer p before", try B.vt.pointer(B.ctx, a, "p"));
        try B.vt.put(B.ctx, x.cid, x.bytes);
        try B.vt.put(B.ctx, x.cid, x.bytes); // idempotent
        try w.line(&out, a, "get x", try B.vt.get(B.ctx, a, x.cid));
        try w.yes(&out, a, "has x", try B.vt.has(B.ctx, x.cid));
        try B.vt.setPointer(B.ctx, "p", x.cid, null);
        try w.line(&out, a, "pointer p", try B.vt.pointer(B.ctx, a, "p"));

        // A batch rolled back: read back inside it, gone after.
        try B.vt.begin(B.ctx);
        try B.vt.put(B.ctx, y.cid, y.bytes);
        try B.vt.setPointer(B.ctx, "p", y.cid, x.cid);
        try B.vt.setPointer(B.ctx, "q", y.cid, null);
        try w.line(&out, a, "in batch: get y", try B.vt.get(B.ctx, a, y.cid));
        try w.yes(&out, a, "in batch: has y", try B.vt.has(B.ctx, y.cid));
        try w.line(&out, a, "in batch: pointer p", try B.vt.pointer(B.ctx, a, "p"));
        B.vt.rollback(B.ctx);
        try w.line(&out, a, "rolled back: get y", try B.vt.get(B.ctx, a, y.cid));
        try w.yes(&out, a, "rolled back: has y", try B.vt.has(B.ctx, y.cid));
        try w.line(&out, a, "rolled back: pointer p", try B.vt.pointer(B.ctx, a, "p"));
        try w.line(&out, a, "rolled back: pointer q", try B.vt.pointer(B.ctx, a, "q"));

        // A batch committed.
        try B.vt.begin(B.ctx);
        try B.vt.put(B.ctx, z.cid, z.bytes);
        try B.vt.put(B.ctx, z.cid, z.bytes);
        try B.vt.setPointer(B.ctx, "p", z.cid, x.cid);
        try B.vt.commit(B.ctx);
        try w.line(&out, a, "committed: get z", try B.vt.get(B.ctx, a, z.cid));
        try w.line(&out, a, "committed: pointer p", try B.vt.pointer(B.ctx, a, "p"));

        // WP-K2: a move whose expected value is stale (p is z, not x): refused, nothing of its batch
        // written; a move expecting no pointer where there is one: refused; expecting none where there
        // is none, and expecting the value it holds: written.
        try w.text(&out, a, "stale expected", try moveName(B, r.cid, r.bytes, "p", r.cid, x.cid));
        try w.line(&out, a, "stale expected: get r", try B.vt.get(B.ctx, a, r.cid));
        try w.line(&out, a, "stale expected: pointer p", try B.vt.pointer(B.ctx, a, "p"));
        try w.text(&out, a, "expected none, p exists", try moveName(B, r.cid, r.bytes, "p", r.cid, null));
        try w.line(&out, a, "expected none, p exists: pointer p", try B.vt.pointer(B.ctx, a, "p"));
        try w.text(&out, a, "expected none, q absent", try moveName(B, x.cid, x.bytes, "q", x.cid, null));
        try w.line(&out, a, "expected none, q absent: pointer q", try B.vt.pointer(B.ctx, a, "q"));
        try w.text(&out, a, "expected z, p is z", try moveName(B, x.cid, x.bytes, "p", x.cid, z.cid));
        try w.line(&out, a, "expected z, p is z: pointer p", try B.vt.pointer(B.ctx, a, "p"));
    }
    {
        // Reopened: what was committed is there, nothing of the rollback.
        const s = try open(where);
        defer s.close(s.ctx);
        const B = s.b;
        for ([_]struct { []const u8, []const u8 }{ .{ "x", x.cid }, .{ "y", y.cid }, .{ "z", z.cid } }) |e| {
            try w.line(&out, a, try std.fmt.allocPrint(a, "reopened: get {s}", .{e[0]}), try B.vt.get(B.ctx, a, e[1]));
            try w.yes(&out, a, try std.fmt.allocPrint(a, "reopened: has {s}", .{e[0]}), try B.vt.has(B.ctx, e[1]));
        }
        try w.line(&out, a, "reopened: pointer p", try B.vt.pointer(B.ctx, a, "p"));
        try w.line(&out, a, "reopened: pointer q", try B.vt.pointer(B.ctx, a, "q"));
        try w.line(&out, a, "reopened: get r", try B.vt.get(B.ctx, a, r.cid));
    }
    return out.items;
}

test "the storage interface: SQLite and RocksDB answer the same script (put, get, has, batches rolled back and committed, pointers, reopen) with the same bytes" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    const base = if (std.c.getenv("TMPDIR")) |b| std.mem.span(b) else "/tmp";
    const dir = try std.fmt.allocPrint(a, "{s}/skein-store-iface-{d}", .{ base, std.c.getpid() });
    std.Io.Dir.cwd().deleteTree(testing.io, dir) catch {};
    try std.Io.Dir.cwd().createDirPath(testing.io, dir);
    defer std.Io.Dir.cwd().deleteTree(testing.io, dir) catch {};

    const sqlite = try script(a, openSqlite, try std.fmt.allocPrint(a, "{s}/s.db", .{dir}));
    const rocks = try script(a, openRocks, try std.fmt.allocPrint(a, "{s}/rocks", .{dir}));
    try testing.expectEqualStrings(sqlite, rocks);
    // The script reads what it wrote (not two empty transcripts).
    try testing.expect(std.mem.indexOf(u8, sqlite, "reopened: get z = ") != null and std.mem.indexOf(u8, sqlite, "reopened: get z = none") == null);
    try testing.expect(std.mem.indexOf(u8, sqlite, "reopened: get y = none") != null);
    // WP-K2: the compare, on both.
    for ([_][]const u8{ "stale expected = PointerMoved\n", "stale expected: get r = none\n", "expected none, p exists = PointerMoved\n", "expected none, q absent = written\n", "expected z, p is z = written\n", "reopened: get r = none\n" }) |want|
        try testing.expect(std.mem.indexOf(u8, sqlite, want) != null);
}

/// The index operations' script (plan-facts-index R-b) over one backend: writes only inside a batch;
/// committed, rolled back, deleted, cleared; ranges forward, reverse and limited; then reopen. Reads are
/// made outside a batch (the kernel never reads an engine's open batch: it holds its own changes).
fn keyScript(a: std.mem.Allocator, open: *const fn ([]const u8) anyerror!Opened, where: []const u8) ![]u8 {
    var out: std.ArrayList(u8) = .empty;
    const w = struct {
        fn hex(o: *std.ArrayList(u8), al: std.mem.Allocator, v: []const u8) !void {
            for (v) |byte| try o.print(al, "{x:0>2}", .{byte});
        }
        fn get(o: *std.ArrayList(u8), al: std.mem.Allocator, B: index.Backend, k: []const u8) !void {
            try o.print(al, "get {s} = ", .{k});
            if (try B.vt.keyGet(B.ctx, al, k)) |v| try hex(o, al, v) else try o.appendSlice(al, "none");
            try o.append(al, '\n');
        }
        fn range(o: *std.ArrayList(u8), al: std.mem.Allocator, B: index.Backend, lo: []const u8, hi: ?[]const u8, limit: usize, reverse: bool) !void {
            try o.print(al, "range [{s}, {s}) limit {d} reverse {} =", .{ lo, hi orelse "end", limit, reverse });
            for (try B.vt.keyRange(B.ctx, al, lo, hi, limit, reverse)) |kv| {
                try o.print(al, " {s}:", .{kv.key});
                try hex(o, al, kv.value);
            }
            try o.append(al, '\n');
        }
        fn all(o: *std.ArrayList(u8), al: std.mem.Allocator, B: index.Backend, what: []const u8) !void {
            try o.print(al, "{s}: ", .{what});
            try range(o, al, B, "", null, 0, false);
        }
    };
    {
        const s = try open(where);
        defer s.close(s.ctx);
        const B = s.b;
        const v = B.vt;
        try w.get(&out, a, B, "a1");
        try w.all(&out, a, B, "empty");
        // Outside a batch: refused, nothing written.
        try out.print(a, "put outside a batch = {s}\n", .{if (v.keyPut(B.ctx, "a1", "x")) |_| "written" else |e| @errorName(e)});
        try out.print(a, "clear outside a batch = {s}\n", .{if (v.keyClear(B.ctx)) |_| "written" else |e| @errorName(e)});

        try v.begin(B.ctx);
        for ([_][2][]const u8{ .{ "a1", "1" }, .{ "a2", "2" }, .{ "a3", "3" }, .{ "b1", "4" }, .{ "b2", "5" }, .{ "c", "" }, .{ "a\x00z", "6" } }) |kv| try v.keyPut(B.ctx, kv[0], kv[1]);
        try v.keyPut(B.ctx, "a2", "22"); // the last put of a key in a batch wins
        try v.commit(B.ctx);
        try w.get(&out, a, B, "a2");
        try w.get(&out, a, B, "c");
        try w.get(&out, a, B, "zz");
        try w.all(&out, a, B, "committed");
        try w.range(&out, a, B, "a", "b", 0, false);
        try w.range(&out, a, B, "a", "b", 0, true);
        try w.range(&out, a, B, "a", "b", 2, false);
        try w.range(&out, a, B, "a", "b", 1, true);
        try w.range(&out, a, B, "b", null, 0, false);
        try w.range(&out, a, B, "b", null, 1, true);
        try w.range(&out, a, B, "a2", "a3", 0, false);
        try w.range(&out, a, B, "b", "b", 0, false);
        try w.range(&out, a, B, "x", null, 0, true);

        // Rolled back: none of it.
        try v.begin(B.ctx);
        try v.keyPut(B.ctx, "a2", "rolled");
        try v.keyDel(B.ctx, "a1");
        try v.keyPut(B.ctx, "d", "7");
        try v.keyClear(B.ctx);
        v.rollback(B.ctx);
        try w.all(&out, a, B, "rolled back");

        // Deletes, an absent key's delete, a put after a delete.
        try v.begin(B.ctx);
        try v.keyDel(B.ctx, "a1");
        try v.keyDel(B.ctx, "nothing");
        try v.keyDel(B.ctx, "b1");
        try v.keyPut(B.ctx, "b1", "44");
        try v.commit(B.ctx);
        try w.all(&out, a, B, "deleted");

        // A clear, then a put in the same batch: only that put.
        try v.begin(B.ctx);
        try v.keyClear(B.ctx);
        try v.keyPut(B.ctx, "e", "8");
        try v.commit(B.ctx);
        try w.all(&out, a, B, "cleared");

        // The keys and the blocks and pointers in one batch; a refused pointer move drops the keys too.
        const x = try cbor.block(a, cbor.string("k: with keys"));
        try v.begin(B.ctx);
        try v.keyPut(B.ctx, "f", "9");
        try v.put(B.ctx, x.cid, x.bytes);
        try v.setPointer(B.ctx, "p", x.cid, null);
        try v.commit(B.ctx);
        try w.all(&out, a, B, "with a pointer");
        try out.print(a, "refused = {s}\n", .{blk: {
            v.begin(B.ctx) catch |e| break :blk @errorName(e);
            v.keyPut(B.ctx, "g", "10") catch |e| break :blk @errorName(e);
            v.setPointer(B.ctx, "p", x.cid, null) catch |e| {
                v.rollback(B.ctx);
                break :blk @errorName(e);
            };
            v.commit(B.ctx) catch |e| {
                v.rollback(B.ctx);
                break :blk @errorName(e);
            };
            break :blk "written";
        }});
        try w.all(&out, a, B, "after the refusal");
        // A clear leaves blocks and pointers.
        try v.begin(B.ctx);
        try v.keyClear(B.ctx);
        try v.commit(B.ctx);
        try w.all(&out, a, B, "cleared again");
        try out.print(a, "cleared again: pointer p kept = {}\n", .{(try v.pointer(B.ctx, a, "p")) != null});
        try out.print(a, "cleared again: block kept = {}\n", .{try v.has(B.ctx, x.cid)});
        try v.begin(B.ctx);
        try v.keyPut(B.ctx, "h", "11");
        try v.commit(B.ctx);
    }
    {
        const s = try open(where);
        defer s.close(s.ctx);
        try w.all(&out, a, s.b, "reopened");
    }
    return out.items;
}

test "the index operations: SQLite and RocksDB answer the same key script (batches committed, rolled back and refused; deletes; clears; ranges forward, reverse and limited; reopen) with the same bytes" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    const base = if (std.c.getenv("TMPDIR")) |b| std.mem.span(b) else "/tmp";
    const dir = try std.fmt.allocPrint(a, "{s}/skein-store-keys-{d}", .{ base, std.c.getpid() });
    std.Io.Dir.cwd().deleteTree(testing.io, dir) catch {};
    try std.Io.Dir.cwd().createDirPath(testing.io, dir);
    defer std.Io.Dir.cwd().deleteTree(testing.io, dir) catch {};

    const sqlite = try keyScript(a, openSqlite, try std.fmt.allocPrint(a, "{s}/s.db", .{dir}));
    const rocks = try keyScript(a, openRocks, try std.fmt.allocPrint(a, "{s}/rocks", .{dir}));
    try testing.expectEqualStrings(sqlite, rocks);
    for ([_][]const u8{
        "get a1 = none\nempty: range [, end) limit 0 reverse false =\n",
        "put outside a batch = NoTransaction\n",
        "clear outside a batch = NoTransaction\n",
        "get a2 = 3232\n",
        "get c = \n",
        "committed: range [, end) limit 0 reverse false = a\x00z:36 a1:31 a2:3232 a3:33 b1:34 b2:35 c:\n",
        "range [a, b) limit 2 reverse false = a\x00z:36 a1:31\n",
        "range [a, b) limit 1 reverse true = a3:33\n",
        "range [b, end) limit 1 reverse true = c:\n",
        "range [a2, a3) limit 0 reverse false = a2:3232\n",
        "range [b, b) limit 0 reverse false =\n",
        "rolled back: range [, end) limit 0 reverse false = a\x00z:36 a1:31 a2:3232 a3:33 b1:34 b2:35 c:\n",
        "deleted: range [, end) limit 0 reverse false = a\x00z:36 a2:3232 a3:33 b1:3434 b2:35 c:\n",
        "cleared: range [, end) limit 0 reverse false = e:38\n",
        "refused = PointerMoved\n",
        "after the refusal: range [, end) limit 0 reverse false = e:38 f:39\n",
        "cleared again: range [, end) limit 0 reverse false =\n",
        "cleared again: pointer p kept = true\n",
        "cleared again: block kept = true\n",
        "reopened: range [, end) limit 0 reverse false = h:3131\n",
    }) |want| {
        if (std.mem.indexOf(u8, sqlite, want) == null) {
            std.debug.print("missing: {s}\nin:\n{s}\n", .{ want, sqlite });
            return error.TestExpectedEqual;
        }
    }
}

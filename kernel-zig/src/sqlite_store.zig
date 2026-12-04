// The store as one SQLite file (issue #30; format 14, plan-facts-index R-b): the
// `blocks` table, the `pointers` table (`log` → the log's tip, and the signer's
// recorded answers, index.zig) and the `keys` table, the index's ordered keys
// (index.zig): every write the kernel makes is one SQLite transaction.
//
// A file in an older format — a `state` pointer (format 13 and before), or the
// tables of the format before #30 (`entries`, `chains`) — is refused at the
// open, not read (index.zig OLD_FORMAT_REFUSAL).
const std = @import("std");
const cbor = @import("cbor");
const cidm = @import("cid");
const sql = @import("sqlite.zig");
const storem = @import("store.zig");
const index = @import("index.zig");
const Value = cbor.Value;

pub const DDL =
    \\CREATE TABLE IF NOT EXISTS blocks (
    \\  cid   BLOB PRIMARY KEY,
    \\  bytes BLOB NOT NULL
    \\) WITHOUT ROWID;
    \\
    \\-- The mutable pointers: "log" → the log's tip; the signer's answers (index.zig).
    \\CREATE TABLE IF NOT EXISTS pointers (
    \\  name TEXT PRIMARY KEY,
    \\  cid  BLOB NOT NULL
    \\) WITHOUT ROWID;
    \\
    \\-- The index's keys (plan-facts-index R-b, R-d): ordered, written in the batch.
    \\CREATE TABLE IF NOT EXISTS keys (
    \\  k BLOB PRIMARY KEY,
    \\  v BLOB NOT NULL
    \\) WITHOUT ROWID;
    \\
;

pub const SqliteStore = struct {
    db: *sql.Db,
    alloc: std.mem.Allocator,
    ix: *index.Index,
    read_only: bool,

    /// An existing file for reading only: nothing is written. One in an older format: refused.
    pub fn openReadOnly(alloc: std.mem.Allocator, path: []const u8) !*SqliteStore {
        const db = try sql.Db.open(alloc, path, true);
        errdefer db.close();
        try db.exec("PRAGMA busy_timeout = 5000;");
        return init(alloc, db, path, true);
    }

    /// A store to run on, created if missing. A store in an older format is refused
    /// (index.zig OLD_FORMAT_REFUSAL), not read.
    pub fn open(alloc: std.mem.Allocator, io: std.Io, path: []const u8) !*SqliteStore {
        // Probed read only first: an older file is refused before anything is written to it.
        if (std.Io.Dir.cwd().statFile(io, path, .{})) |st| {
            if (st.size > 0) (try openReadOnly(alloc, path)).close();
        } else |_| {}
        const db = try sql.Db.open(alloc, path, false);
        errdefer db.close();
        try db.exec(
            \\
            \\      PRAGMA journal_mode = WAL;
            \\      PRAGMA synchronous = NORMAL;
            \\      PRAGMA busy_timeout = 5000;
            \\
        );
        try db.exec(DDL);
        return init(alloc, db, path, false);
    }

    fn init(alloc: std.mem.Allocator, db: *sql.Db, path: []const u8, read_only: bool) !*SqliteStore {
        const s = try alloc.create(SqliteStore);
        errdefer alloc.destroy(s);
        s.* = .{ .db = db, .alloc = alloc, .ix = undefined, .read_only = read_only };
        s.ix = try index.Index.init(alloc, s.backend(), read_only);
        errdefer s.ix.deinit();
        // The tables of the format before #30: an older format, not read.
        if (try s.hasTable("entries") or try s.hasTable("chains")) s.ix.old_format = true;
        if (!s.ix.old_format and try s.hasTable("pointers")) _ = try s.ix.load();
        if (s.ix.old_format) {
            if (index.log_refusals) std.log.err("{s}: {s}", .{ path, index.OLD_FORMAT_REFUSAL });
            return error.OldFormat;
        }
        return s;
    }

    /// Freed; nothing of an open write is written.
    pub fn close(s: *SqliteStore) void {
        s.ix.deinit();
        s.db.close();
        s.alloc.destroy(s);
    }

    pub fn store(s: *SqliteStore) storem.Store {
        return s.ix.store();
    }

    fn hasTable(s: *SqliteStore, name: []const u8) !bool {
        const st = try s.db.prepare("SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = ?");
        try st.bind(&.{.{ .text = name }});
        const r = try st.step();
        st.done();
        return r;
    }

    /// Every block of one codec (the replay tool copies modules this way).
    pub fn blocksOfCodec(s: *SqliteStore, a: std.mem.Allocator, codec: u64) ![][2][]u8 {
        const st = try s.db.prepare("SELECT cid, bytes FROM blocks ORDER BY cid");
        var out = std.array_list.Managed([2][]u8).init(a);
        while (try st.step()) {
            const c = st.blob(0);
            if (cidm.codecOf(c) != codec) continue;
            try out.append(.{ try a.dupe(u8, c), try a.dupe(u8, st.blob(1)) });
        }
        return out.items;
    }

    /// Every block's CID, in CID order (dump).
    pub fn allCids(s: *SqliteStore, a: std.mem.Allocator) ![][]u8 {
        const st = try s.db.prepare("SELECT cid FROM blocks ORDER BY cid");
        var out = std.array_list.Managed([]u8).init(a);
        while (try st.step()) try out.append(try a.dupe(u8, st.blob(0)));
        return out.items;
    }

    // -------------------------------------------------------- the backend

    /// The backend under the store's index (host_chain.zig writes the host chain through it, #156).
    pub fn backend(s: *SqliteStore) index.Backend {
        return .{ .ctx = s, .vt = &backend_vt };
    }

    const backend_vt = index.Backend.VT{
        .get = getFn,
        .has = hasFn,
        .put = putFn,
        .begin = beginFn,
        .commit = commitFn,
        .rollback = rollbackFn,
        .pointer = pointerFn,
        .setPointer = setPointerFn,
        .size = sizeFn,
        .keyGet = keyGetFn,
        .keyRange = keyRangeFn,
        .keyPut = keyPutFn,
        .keyDel = keyDelFn,
        .keyClear = keyClearFn,
    };

    // The index's keys: one table, written inside the transaction the batch is (BEGIN IMMEDIATE).
    // One file is one instance, so the table holds only its keys.

    fn keyGetFn(ctx: *anyopaque, a: std.mem.Allocator, key: []const u8) anyerror!?[]u8 {
        const st = try self(ctx).db.prepare("SELECT v FROM keys WHERE k = ?");
        try st.bind(&.{.{ .blob = key }});
        if (!try st.step()) return null;
        defer st.done();
        return try a.dupe(u8, st.blob(0));
    }

    fn keyRangeFn(ctx: *anyopaque, a: std.mem.Allocator, lo: []const u8, hi: ?[]const u8, limit: usize, reverse: bool) anyerror![]index.KV {
        const s = self(ctx);
        // Static SQL per shape (the statement cache keys on the text); LIMIT -1 is no limit.
        const st = if (hi != null)
            (if (reverse) try s.db.prepare("SELECT k, v FROM keys WHERE k >= ? AND k < ? ORDER BY k DESC LIMIT ?") else try s.db.prepare("SELECT k, v FROM keys WHERE k >= ? AND k < ? ORDER BY k LIMIT ?"))
        else
            (if (reverse) try s.db.prepare("SELECT k, v FROM keys WHERE k >= ? ORDER BY k DESC LIMIT ?") else try s.db.prepare("SELECT k, v FROM keys WHERE k >= ? ORDER BY k LIMIT ?"));
        const lim: i64 = if (limit == 0) -1 else @intCast(limit);
        if (hi) |h| try st.bind(&.{ .{ .blob = lo }, .{ .blob = h }, .{ .int = lim } }) else try st.bind(&.{ .{ .blob = lo }, .{ .int = lim } });
        var out = std.array_list.Managed(index.KV).init(a);
        while (try st.step()) try out.append(.{ .key = try a.dupe(u8, st.blob(0)), .value = try a.dupe(u8, st.blob(1)) });
        return out.items;
    }

    fn keyPutFn(ctx: *anyopaque, key: []const u8, value: []const u8) anyerror!void {
        const s = self(ctx);
        if (s.read_only) return error.ReadOnly;
        if (!s.db.inTransaction()) return error.NoTransaction;
        try (try s.db.prepare("INSERT INTO keys (k, v) VALUES (?, ?) ON CONFLICT (k) DO UPDATE SET v = excluded.v")).run(&.{ .{ .blob = key }, .{ .blob = value } });
    }

    fn keyDelFn(ctx: *anyopaque, key: []const u8) anyerror!void {
        const s = self(ctx);
        if (s.read_only) return error.ReadOnly;
        if (!s.db.inTransaction()) return error.NoTransaction;
        try (try s.db.prepare("DELETE FROM keys WHERE k = ?")).run(&.{.{ .blob = key }});
    }

    fn keyClearFn(ctx: *anyopaque) anyerror!void {
        const s = self(ctx);
        if (s.read_only) return error.ReadOnly;
        if (!s.db.inTransaction()) return error.NoTransaction;
        try (try s.db.prepare("DELETE FROM keys")).run(&.{});
    }

    /// #130: the bytes the file holds — its pages in use (page_count − freelist_count) × page_size.
    fn sizeFn(ctx: *anyopaque) anyerror!u64 {
        const s = self(ctx);
        var v: [3]i64 = undefined;
        for ([_][]const u8{ "PRAGMA page_count", "PRAGMA freelist_count", "PRAGMA page_size" }, &v) |q, *x| {
            const st = try s.db.prepare(q);
            x.* = if (try st.step()) st.int(0) else 0;
            st.done();
        }
        const pages = @max(0, v[0] - v[1]);
        return @intCast(pages * v[2]);
    }

    fn self(ctx: *anyopaque) *SqliteStore {
        return @ptrCast(@alignCast(ctx));
    }

    fn getFn(ctx: *anyopaque, a: std.mem.Allocator, cid: []const u8) anyerror!?[]u8 {
        const st = try self(ctx).db.prepare("SELECT bytes FROM blocks WHERE cid = ?");
        try st.bind(&.{.{ .blob = cid }});
        if (!try st.step()) return null;
        defer st.done();
        return try a.dupe(u8, st.blob(0));
    }

    fn hasFn(ctx: *anyopaque, cid: []const u8) anyerror!bool {
        const st = try self(ctx).db.prepare("SELECT 1 AS x FROM blocks WHERE cid = ?");
        try st.bind(&.{.{ .blob = cid }});
        const r = try st.step();
        st.done();
        return r;
    }

    fn putFn(ctx: *anyopaque, cid: []const u8, b: []const u8) anyerror!void {
        if (self(ctx).read_only) return error.ReadOnly;
        try (try self(ctx).db.prepare("INSERT OR IGNORE INTO blocks (cid, bytes) VALUES (?, ?)")).run(&.{ .{ .blob = cid }, .{ .blob = b } });
    }

    fn beginFn(ctx: *anyopaque) anyerror!void {
        try (try self(ctx).db.prepare("BEGIN IMMEDIATE")).run(&.{});
    }
    fn commitFn(ctx: *anyopaque) anyerror!void {
        try (try self(ctx).db.prepare("COMMIT")).run(&.{});
    }
    fn rollbackFn(ctx: *anyopaque) void {
        const s = self(ctx);
        if (s.db.inTransaction()) (s.db.prepare("ROLLBACK") catch return).run(&.{}) catch {};
    }

    fn pointerFn(ctx: *anyopaque, a: std.mem.Allocator, name: []const u8) anyerror!?[]u8 {
        const st = try self(ctx).db.prepare("SELECT cid FROM pointers WHERE name = ?");
        try st.bind(&.{.{ .text = name }});
        if (!try st.step()) return null;
        defer st.done();
        return try a.dupe(u8, st.blob(0));
    }

    /// WP-K2: compared inside the transaction the caller began (BEGIN IMMEDIATE: the write lock is held
    /// from the compare to the COMMIT); a mismatch is error.PointerMoved, and the caller's rollback
    /// drops the batch.
    fn setPointerFn(ctx: *anyopaque, name: []const u8, cid: []const u8, expected: ?[]const u8) anyerror!void {
        if (!try self(ctx).pointerIs(name, expected)) return error.PointerMoved;
        try (try self(ctx).db.prepare("INSERT INTO pointers (name, cid) VALUES (?, ?) ON CONFLICT (name) DO UPDATE SET cid = excluded.cid")).run(&.{ .{ .text = name }, .{ .blob = cid } });
    }

    /// The pointer `name` holds exactly `expected` (null: it does not exist).
    fn pointerIs(s: *SqliteStore, name: []const u8, expected: ?[]const u8) !bool {
        const st = try s.db.prepare("SELECT cid FROM pointers WHERE name = ?");
        try st.bind(&.{.{ .text = name }});
        if (!try st.step()) return expected == null;
        defer st.done();
        const e = expected orelse return false;
        return std.mem.eql(u8, st.blob(0), e);
    }
};

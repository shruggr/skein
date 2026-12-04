// Format 14 (plan-facts-index R-c, Q-R1): a store written before it — its index as trees under a
// `state` pointer, or the tables of the format before #30 — is refused by every backend, for writing
// and for reading, with one message, before anything is read or written; nothing reads the older
// format. A store in this format opens.
const std = @import("std");
const cbor = @import("cbor");
const index = @import("index.zig");
const sql = @import("sqlite.zig");
const SqliteStore = @import("sqlite_store.zig").SqliteStore;
const rocks = @import("rocksdb_store.zig");
const RocksStore = rocks.RocksStore;
const testing = std.testing;

/// The pointer an older store kept (`state`), at any CID (nothing reads what it names).
fn writeOldPointer(a: std.mem.Allocator, b: index.Backend) ![]u8 {
    const rec = try cbor.block(a, cbor.string("an old state record"));
    try b.vt.begin(b.ctx);
    try b.vt.put(b.ctx, rec.cid, rec.bytes);
    try b.vt.setPointer(b.ctx, index.OLD_POINTER, rec.cid, null);
    try b.vt.commit(b.ctx);
    return rec.cid;
}

fn tmpPath(a: std.mem.Allocator, tag: []const u8) ![]u8 {
    const base = std.c.getenv("TMPDIR");
    const dir = if (base) |x| std.mem.span(x) else "/tmp";
    return std.fmt.allocPrint(a, "{s}/skein-format-test-{s}-{d}", .{ dir, tag, std.c.getpid() });
}

/// The rows of `table` in a SQLite file, read past the store (nothing of the kernel opens it).
fn rows(path: []const u8, q: []const u8) !i64 {
    const db = try sql.Db.open(testing.allocator, path, true);
    defer db.close();
    const st = try db.prepare(q);
    _ = try st.step();
    defer st.done();
    return st.int(0);
}

test "format 14 (Q-R1): a store with a `state` pointer (format 13 and before) is refused — writer and read-only, SQLite and RocksDB alike, one message, nothing read or written; a pre-#30 file likewise; a store in this format opens" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    try testing.expect(std.mem.indexOf(u8, index.OLD_FORMAT_REFUSAL, "format 14") != null);
    index.log_refusals = false;
    defer index.log_refusals = true;

    // SQLite: an older file (its `state` pointer, no `keys` table).
    const path = try tmpPath(a, "sqlite.db");
    std.Io.Dir.cwd().deleteFile(testing.io, path) catch {};
    defer std.Io.Dir.cwd().deleteFile(testing.io, path) catch {};
    {
        const db = try sql.Db.open(testing.allocator, path, false);
        defer db.close();
        try db.exec("CREATE TABLE blocks (cid BLOB PRIMARY KEY, bytes BLOB NOT NULL) WITHOUT ROWID; CREATE TABLE pointers (name TEXT PRIMARY KEY, cid BLOB NOT NULL) WITHOUT ROWID; INSERT INTO pointers VALUES ('state', x'0171');");
    }
    try testing.expectError(error.OldFormat, SqliteStore.open(testing.allocator, testing.io, path));
    try testing.expectError(error.OldFormat, SqliteStore.openReadOnly(testing.allocator, path));
    // Nothing written: no `keys` table made, the pointer as it was.
    try testing.expectEqual(@as(i64, 0), try rows(path, "SELECT COUNT(*) FROM sqlite_master WHERE name = 'keys'"));
    try testing.expectEqual(@as(i64, 1), try rows(path, "SELECT COUNT(*) FROM pointers WHERE name = 'state'"));

    // SQLite: a file of the format before #30 (its `entries` table).
    const path2 = try tmpPath(a, "sqlite-pre30.db");
    std.Io.Dir.cwd().deleteFile(testing.io, path2) catch {};
    defer std.Io.Dir.cwd().deleteFile(testing.io, path2) catch {};
    {
        const db = try sql.Db.open(testing.allocator, path2, false);
        defer db.close();
        try db.exec("CREATE TABLE entries (n INTEGER PRIMARY KEY, cid BLOB, envelope BLOB);");
    }
    try testing.expectError(error.OldFormat, SqliteStore.open(testing.allocator, testing.io, path2));
    try testing.expectEqual(@as(i64, 0), try rows(path2, "SELECT COUNT(*) FROM sqlite_master WHERE name = 'keys'"));

    // RocksDB: a set with a `state` pointer.
    const dir = try tmpPath(a, "rocks");
    std.Io.Dir.cwd().deleteTree(testing.io, dir) catch {};
    defer std.Io.Dir.cwd().deleteTree(testing.io, dir) catch {};
    var old: []u8 = undefined;
    {
        const s = try RocksStore.open(testing.allocator, testing.io, dir, "ix");
        defer s.close();
        old = try writeOldPointer(a, s.backend());
    }
    try testing.expectError(error.OldFormat, RocksStore.open(testing.allocator, testing.io, dir, "ix"));
    try testing.expectError(error.OldFormat, RocksStore.openReadOnly(testing.allocator, testing.io, dir, "ix"));
    {
        const db = try rocks.Db.open(testing.allocator, testing.io, dir, true);
        defer db.close(testing.allocator);
        try testing.expectError(error.OldFormat, rocks.View.open(testing.allocator, db, "ix"));
        try testing.expectEqualSlices(u8, old, (try db.pointerOf(a, "ix", index.OLD_POINTER)).?);
        try testing.expect((try db.pointerOf(a, "ix", index.POINTER)) == null);
    }
    // A set in this format opens.
    {
        const s = try RocksStore.open(testing.allocator, testing.io, dir, "fresh");
        defer s.close();
        try testing.expect(!s.ix.old_format);
    }
}

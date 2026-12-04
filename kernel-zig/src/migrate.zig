// `skein-kernel migrate --from <store> --into rocksdb:<db dir> --set <handle>`
// (#158): a store copied into a set of the one-process kernel's RocksDB
// database (while `skein-kernel host` is down) — every block into `blocks` and
// the set's members, then the index's keys, then the pointers last (`log`, and
// the signer's recorded answers, index.zig; the set's size counted as the
// blocks go in). The source is a SQLite file. The records and keys are the same
// bytes: the log's tip and the CID list stay as they were. A target set that
// already has a log is refused; a source in an older format (refused at its
// open) or with no log too. The source is only read; nothing deletes it
// (`skein-host migrate-store` keeps a file beside, renamed).
const std = @import("std");
const cbor = @import("cbor");
const cidm = @import("cid");
const rocks = @import("rocksdb_store.zig");
const any = @import("any_store.zig");
const index = @import("index.zig");
const logm = @import("log.zig");
const Value = cbor.Value;

/// Blocks (and keys) per write transaction: the pointers move in the last one, so a set
/// half-copied (a crash) has no log and a second run completes it.
const BATCH = 4096;

pub fn main(gpa: std.mem.Allocator, io: std.Io, from: []const u8, into: []const u8, set: []const u8) !u8 {
    var arena = std.heap.ArenaAllocator.init(gpa);
    defer arena.deinit();
    const a = arena.allocator();

    const src = any.AnyStore.openReadOnly(gpa, io, from) catch |err| {
        if (err == error.OldFormat) std.debug.print("{s}: {s}: not migrated\n", .{ from, index.OLD_FORMAT_REFUSAL });
        return err;
    };
    defer src.close();
    const state = src.ix().logPointer() orelse {
        std.debug.print("{s}: no log: nothing to migrate\n", .{from});
        return 1;
    };

    if (!std.mem.startsWith(u8, into, any.ROCKS_PREFIX)) {
        std.debug.print("--into {s}: the target must be rocksdb:<db dir>\n", .{into});
        return 1;
    }
    const dir = into[any.ROCKS_PREFIX.len..];
    const db = try rocks.Db.open(gpa, io, dir, false);
    defer db.close(gpa);
    const dst = try rocks.RocksStore.openIn(gpa, db, set);
    defer dst.close();
    return copy(io, a, gpa, src, dst, state, into, set);
}

fn copy(io: std.Io, a: std.mem.Allocator, gpa: std.mem.Allocator, src: any.AnyStore, dst: anytype, state: []const u8, into: []const u8, set: []const u8) !u8 {
    if (try dst.hasLog()) {
        std.debug.print("{s}#{s}: the set has a log already: refused\n", .{ into, set });
        return 1;
    }

    const cids = try src.allCids(a);
    var batch = std.array_list.Managed([2][]const u8).init(gpa);
    defer batch.deinit();
    var i: usize = 0;
    while (i < cids.len) {
        var scratch = std.heap.ArenaAllocator.init(gpa);
        defer scratch.deinit();
        const sa = scratch.allocator();
        batch.clearRetainingCapacity();
        const end = @min(cids.len, i + BATCH);
        for (cids[i..end]) |c| {
            const b = (try src.store().bytes(sa, c)) orelse return error.MissingBlock;
            try batch.append(.{ c, b });
        }
        try dst.putBatch(batch.items, &.{}, &.{});
        i = end;
    }
    // The index's keys as they are (a function of the log: the same bytes).
    const b = src.backend();
    const keys = try b.vt.keyRange(b.ctx, a, "", null, 0, false);
    i = 0;
    while (i < keys.len) : (i += BATCH) try dst.putBatch(&.{}, keys[i..@min(keys.len, i + BATCH)], &.{});
    // The pointers last: the signer's recorded answers (named from the log side: every thread's
    // updates' `calls`), then `log`.
    var ptrs = std.array_list.Managed([2][]const u8).init(a);
    const st = src.store();
    for (try st.threads(a)) |t| for ((try st.chainUpdates(a, t)) orelse &.{}) |u| {
        const uv = (try st.get(a, u)) orelse continue;
        const calls = uv.get("calls") orelse continue;
        if (calls != .array) continue;
        for (calls.array) |c| {
            if (c != .cid) continue;
            const av = st.getOpt(a, c.cid);
            if (!logm.isSignerCall(av)) continue;
            const thread = Value.cidOf(av.?.get("thread")).?;
            const step: i64 = @intCast(Value.intOf(av.?.get("step")).?);
            const n: usize = @intCast(Value.intOf(av.?.get("i")).?);
            // Only what the source holds as the answer (its own pointer).
            const held = (try st.signerAnswer(a, thread, step, n)) orelse continue;
            if (!std.mem.eql(u8, held, c.cid)) continue;
            try ptrs.append(.{ try index.signerName(a, thread, step, n), c.cid });
        }
    };
    try ptrs.append(.{ index.POINTER, state });
    try dst.putBatch(&.{}, &.{}, ptrs.items);
    // The index read at the log just written: closing writes nothing.
    if (!try dst.ix.load()) return error.MissingState;

    const size = try dst.store().size();
    const out = try std.fmt.allocPrint(a, "{{\"set\":\"{s}\",\"blocks\":{d},\"size\":{d},\"log\":\"{s}\"}}\n", .{ set, cids.len, size, try cidm.format(a, state) });
    try std.Io.File.stdout().writeStreamingAll(io, out);
    return 0;
}

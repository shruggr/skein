// The wasm kernel's store backend: the blocks, the pointers and the index's
// ordered keys (plan-facts-index R-b) kept by the host (`skein_store`; the Go
// host's store). Transactions are the host's: begin buffers, commit makes the
// batch durable, rollback drops it. Key reads read the committed keys.
const std = @import("std");
const storem = @import("store.zig");
const index = @import("index.zig");
const cbor = @import("cbor");
const Value = cbor.Value;

// The shim's stores (`skein_store`), by id.
const shim = struct {
    /// The block's length, or -1 if absent; its bytes then come from take.
    extern "skein_store" fn get(store: u32, cid: [*]const u8, cid_len: usize) i32;
    extern "skein_store" fn take(ptr: [*]u8) void;
    extern "skein_store" fn has(store: u32, cid: [*]const u8, cid_len: usize) i32;
    /// 0 stored; < 0 refused (a read-only store).
    extern "skein_store" fn put(store: u32, cid: [*]const u8, cid_len: usize, bytes: [*]const u8, len: usize) i32;
    extern "skein_store" fn begin(store: u32) void;
    /// 0 written; -1 a store error; -2 (WP-K2) a pointer the batch moves no longer holds its expected
    /// value (`log`: the slot taken); -3 (K-5) a condition of the write no longer holds — the one
    /// guard (the latest `kernel/step` is no longer the one this writer held: another writer stepped
    /// first), the chain's for the transaction the batch names, or one the host attached for what the
    /// request's check read, of this instance or another source — nothing of the batch written.
    extern "skein_store" fn commit(store: u32) i32;
    extern "skein_store" fn rollback(store: u32) void;
    extern "skein_store" fn pointer_get(store: u32, name: [*]const u8, name_len: usize) i32;
    /// WP-K2: the move recorded in the batch with the CID the pointer must still hold when the batch
    /// commits (`expected_len` 0: the pointer must not exist). 0 recorded; < 0 refused (read only).
    extern "skein_store" fn pointer_set(store: u32, name: [*]const u8, name_len: usize, cid: [*]const u8, cid_len: usize, expected: [*]const u8, expected_len: usize) i32;
    /// The index operations (plan-facts-index R-b). key_get: the value's length, or -1 if absent;
    /// its bytes then come from take.
    extern "skein_store" fn key_get(store: u32, key: [*]const u8, key_len: usize) i32;
    /// The keys in [lo, hi) (hi_len 0: no upper bound), in key order or reverse (reverse 1), at most
    /// `limit` (0: all): the rows' length in bytes, each `u32 klen ‖ key ‖ u32 vlen ‖ value`
    /// (little-endian), by take; < 0 a store error.
    extern "skein_store" fn key_range(store: u32, lo: [*]const u8, lo_len: usize, hi: [*]const u8, hi_len: usize, limit: u32, reverse: u32) i32;
    /// Into the open batch: 0, or < 0 (no batch, or a read-only store).
    extern "skein_store" fn key_put(store: u32, key: [*]const u8, key_len: usize, value: [*]const u8, value_len: usize) i32;
    extern "skein_store" fn key_del(store: u32, key: [*]const u8, key_len: usize) i32;
    extern "skein_store" fn key_clear(store: u32) i32;
    /// The chain slice (the one read): a read-only store id over another source — another instance
    /// by its handle, or `chain` (I-4: through that source's gate) — read with get, has, key_get,
    /// key_range and take; < 0: no such source. No close: the host keeps it.
    extern "skein_store" fn source(name: [*]const u8, name_len: usize) i32;
    /// The chain module's part of the open batch (dag-cbor, chain_peer.zig): its fact writes become
    /// the store's conditions and puts in the chain area, committed with the batch. 0, or < 0 refused.
    /// The host refuses (commit -1) a batch carrying one that does not move `log`.
    extern "skein_store" fn chain_part(store: u32, part: [*]const u8, part_len: usize) i32;
    /// The open batch marked a replay (plan-host-events.md section 11): a write of a rebuild (its
    /// clearing write; each entry it indexes and processes again; one finished by the next writer).
    /// Called before its commit, which then writes it as any batch, its compares and holds the same,
    /// but counts no save of it: no number, no save index entry, no name key, nothing reported. An
    /// ordinary write is never marked. 0, or < 0 (no batch, or a read-only store).
    extern "skein_store" fn replay(store: u32) i32;
    /// A read of the store's own keys the open batch relies on: the keys in [lo, hi) (hi_len 0: no
    /// upper bound), in key order or reverse (reverse 1), at most `limit` (0: all), that found the
    /// keys at `got` (rows u32le klen ‖ key, as `key_range` frames them, without values; got_len 0:
    /// none), which the commit compares with the keys the same read of the committed keys finds;
    /// other keys refuse the commit (-3). 0, or < 0 (no batch, or a read-only store).
    extern "skein_store" fn hold(store: u32, lo: [*]const u8, lo_len: usize, hi: [*]const u8, hi_len: usize, limit: u32, reverse: u32, got: [*]const u8, got_len: usize) i32;
};

pub const WasmStore = struct {
    id: u32,
    alloc: std.mem.Allocator,
    ix: *index.Index,
    read_only: bool,

    /// The host's store `id`, its index loaded at its `log` pointer if there is one (a view: read
    /// only, its reads at the host's snapshot).
    pub fn open(alloc: std.mem.Allocator, id: u32, read_only: bool) !*WasmStore {
        const s = try alloc.create(WasmStore);
        errdefer alloc.destroy(s);
        s.* = .{ .id = id, .alloc = alloc, .ix = undefined, .read_only = read_only };
        s.ix = try index.Index.init(alloc, s.backend(), read_only);
        errdefer s.ix.deinit();
        _ = try s.ix.load();
        return s;
    }

    /// WP-K1: freed WITHOUT a commit (skein_close, a refused open): nothing of an open write is
    /// written.
    pub fn drop(s: *WasmStore) void {
        s.ix.deinit();
        s.alloc.destroy(s);
    }

    pub fn store(s: *WasmStore) storem.Store {
        return s.ix.store();
    }

    /// A read of the host's store `id` by CID (skein_boot's source: the files' blocks).
    pub fn readBlock(id: u32, a: std.mem.Allocator, cid: []const u8) !?[]u8 {
        const n = shim.get(id, cid.ptr, cid.len);
        if (n < 0) return null;
        const b = try a.alloc(u8, @intCast(n));
        shim.take(b.ptr);
        return b;
    }

    pub fn backend(s: *WasmStore) index.Backend {
        return .{ .ctx = s, .vt = &vt };
    }

    const vt = index.Backend.VT{
        .get = getFn,
        .has = hasFn,
        .put = putFn,
        .begin = beginFn,
        .commit = commitFn,
        .rollback = rollbackFn,
        .pointer = pointerFn,
        .setPointer = setPointerFn,
        .keyGet = keyGetFn,
        .keyRange = keyRangeFn,
        .keyPut = keyPutFn,
        .keyDel = keyDelFn,
        .keyClear = keyClearFn,
        .source = sourceFn,
        .chainPart = chainPartFn,
        .replay = replayFn,
        .hold = holdFn,
    };

    fn replayFn(ctx: *anyopaque) anyerror!void {
        if (shim.replay(self(ctx).id) < 0) return error.Store;
    }

    fn holdFn(ctx: *anyopaque, lo: []const u8, hi: ?[]const u8, limit: usize, reverse: bool, got: []const []const u8) anyerror!void {
        const s = self(ctx);
        const h: []const u8 = hi orelse "";
        var rows = std.array_list.Managed(u8).init(s.alloc);
        defer rows.deinit();
        for (got) |k| {
            var n: [4]u8 = undefined;
            std.mem.writeInt(u32, &n, @intCast(k.len), .little);
            try rows.appendSlice(&n);
            try rows.appendSlice(k);
        }
        if (shim.hold(s.id, lo.ptr, lo.len, h.ptr, h.len, @intCast(@min(limit, std.math.maxInt(u32))), @intFromBool(reverse), rows.items.ptr, rows.items.len) < 0) return error.Store;
    }

    fn chainPartFn(ctx: *anyopaque, part: []const u8) anyerror!void {
        if (shim.chain_part(self(ctx).id, part.ptr, part.len) < 0) return error.Store;
    }

    /// Another source's store (the chain slice): read only, by the host's id; null: no such source.
    fn sourceFn(_: *anyopaque, a: std.mem.Allocator, name: []const u8) anyerror!?index.Backend {
        const n = shim.source(name.ptr, name.len);
        if (n < 0) return null;
        const s = try a.create(WasmStore);
        s.* = .{ .id = @intCast(n), .alloc = a, .ix = undefined, .read_only = true };
        return .{ .ctx = s, .vt = &source_vt };
    }

    /// A source's backend: reads only (a write, a batch or a pointer move is refused; no source of its own).
    const source_vt = index.Backend.VT{
        .get = getFn,
        .has = hasFn,
        .put = putFn,
        .begin = refuseFn,
        .commit = refuseFn,
        .rollback = noopFn,
        .pointer = pointerFn,
        .setPointer = refuseMoveFn,
        .keyGet = keyGetFn,
        .keyRange = keyRangeFn,
        .keyPut = refusePutFn,
        .keyDel = refuseDelFn,
        .keyClear = refuseFn,
        .source = noSourceFn,
        .chainPart = refusePartFn,
        .replay = refuseFn,
        .hold = refuseHoldFn,
    };
    fn refuseHoldFn(_: *anyopaque, _: []const u8, _: ?[]const u8, _: usize, _: bool, _: []const []const u8) anyerror!void {
        return error.ReadOnly;
    }
    fn noSourceFn(_: *anyopaque, _: std.mem.Allocator, _: []const u8) anyerror!?index.Backend {
        return null;
    }
    fn refusePartFn(_: *anyopaque, _: []const u8) anyerror!void {
        return error.ReadOnly;
    }
    fn refuseFn(_: *anyopaque) anyerror!void {
        return error.ReadOnly;
    }
    fn noopFn(_: *anyopaque) void {}
    fn refuseMoveFn(_: *anyopaque, _: []const u8, _: []const u8, _: ?[]const u8) anyerror!void {
        return error.ReadOnly;
    }
    fn refusePutFn(_: *anyopaque, _: []const u8, _: []const u8) anyerror!void {
        return error.ReadOnly;
    }
    fn refuseDelFn(_: *anyopaque, _: []const u8) anyerror!void {
        return error.ReadOnly;
    }

    fn keyGetFn(ctx: *anyopaque, a: std.mem.Allocator, key: []const u8) anyerror!?[]u8 {
        const n = shim.key_get(self(ctx).id, key.ptr, key.len);
        if (n < 0) return null;
        const b = try a.alloc(u8, @intCast(n));
        if (n > 0) shim.take(b.ptr);
        return b;
    }

    fn keyRangeFn(ctx: *anyopaque, a: std.mem.Allocator, lo: []const u8, hi: ?[]const u8, limit: usize, reverse: bool) anyerror![]index.KV {
        const h: []const u8 = hi orelse "";
        const n = shim.key_range(self(ctx).id, lo.ptr, lo.len, h.ptr, h.len, @intCast(@min(limit, std.math.maxInt(u32))), @intFromBool(reverse));
        if (n < 0) return error.Store;
        const b = try a.alloc(u8, @intCast(n));
        if (n > 0) shim.take(b.ptr);
        var out = std.array_list.Managed(index.KV).init(a);
        var i: usize = 0;
        while (i < b.len) {
            if (b.len - i < 4) return error.Store;
            const kl = std.mem.readInt(u32, b[i..][0..4], .little);
            i += 4;
            if (b.len - i < kl + 4) return error.Store;
            const k = b[i .. i + kl];
            i += kl;
            const vl = std.mem.readInt(u32, b[i..][0..4], .little);
            i += 4;
            if (b.len - i < vl) return error.Store;
            try out.append(.{ .key = k, .value = b[i .. i + vl] });
            i += vl;
        }
        return out.items;
    }

    fn keyPutFn(ctx: *anyopaque, key: []const u8, value: []const u8) anyerror!void {
        if (shim.key_put(self(ctx).id, key.ptr, key.len, value.ptr, value.len) < 0) return error.Store;
    }
    fn keyDelFn(ctx: *anyopaque, key: []const u8) anyerror!void {
        if (shim.key_del(self(ctx).id, key.ptr, key.len) < 0) return error.Store;
    }
    fn keyClearFn(ctx: *anyopaque) anyerror!void {
        if (shim.key_clear(self(ctx).id) < 0) return error.Store;
    }

    fn self(ctx: *anyopaque) *WasmStore {
        return @ptrCast(@alignCast(ctx));
    }

    fn getFn(ctx: *anyopaque, a: std.mem.Allocator, cid: []const u8) anyerror!?[]u8 {
        const n = shim.get(self(ctx).id, cid.ptr, cid.len);
        if (n < 0) return null;
        const b = try a.alloc(u8, @intCast(n));
        shim.take(b.ptr);
        return b;
    }

    fn hasFn(ctx: *anyopaque, cid: []const u8) anyerror!bool {
        return shim.has(self(ctx).id, cid.ptr, cid.len) != 0;
    }

    fn putFn(ctx: *anyopaque, cid: []const u8, b: []const u8) anyerror!void {
        if (self(ctx).read_only) return error.ReadOnly;
        if (shim.put(self(ctx).id, cid.ptr, cid.len, b.ptr, b.len) < 0) return error.Store;
    }

    fn beginFn(ctx: *anyopaque) anyerror!void {
        shim.begin(self(ctx).id);
    }
    fn commitFn(ctx: *anyopaque) anyerror!void {
        const r = shim.commit(self(ctx).id);
        if (r == -2) return error.PointerMoved;
        // K-5: a condition of the write lost — the chain's for its transaction, or the host's on
        // what a check read of this instance or another source (one code): nothing of the batch written.
        if (r == -3) return error.ConditionLost;
        if (r < 0) return error.Store;
    }
    fn rollbackFn(ctx: *anyopaque) void {
        shim.rollback(self(ctx).id);
    }

    fn pointerFn(ctx: *anyopaque, a: std.mem.Allocator, name: []const u8) anyerror!?[]u8 {
        const n = shim.pointer_get(self(ctx).id, name.ptr, name.len);
        if (n < 0) return null;
        const b = try a.alloc(u8, @intCast(n));
        shim.take(b.ptr);
        return b;
    }

    fn setPointerFn(ctx: *anyopaque, name: []const u8, cid: []const u8, expected: ?[]const u8) anyerror!void {
        const e: []const u8 = expected orelse "";
        if (shim.pointer_set(self(ctx).id, name.ptr, name.len, cid.ptr, cid.len, e.ptr, e.len) < 0) return error.Store;
    }
};

// The browser build's store backend (issue #35): the key→bytes map and the
// `state` pointer (issue #30) kept by the JS shim — over IndexedDB for an
// instance, in memory for tests (kernel-zig/web/store.js). The index
// (index.zig) is the same as over SQLite; only the backend differs, the way
// sqlite_store.zig is the native one. Transactions are the shim's: begin
// buffers, commit makes the batch durable (write-behind to IndexedDB, in
// order), rollback drops it.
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
    /// value: nothing of the batch written.
    extern "skein_store" fn commit(store: u32) i32;
    extern "skein_store" fn rollback(store: u32) void;
    extern "skein_store" fn pointer_get(store: u32, name: [*]const u8, name_len: usize) i32;
    /// WP-K2: the move recorded in the batch with the CID the pointer must still hold when the batch
    /// commits (`expected_len` 0: the pointer must not exist). 0 recorded; < 0 refused (read only).
    extern "skein_store" fn pointer_set(store: u32, name: [*]const u8, name_len: usize, cid: [*]const u8, cid_len: usize, expected: [*]const u8, expected_len: usize) i32;
};

pub const WebStore = struct {
    id: u32,
    alloc: std.mem.Allocator,
    ix: *index.Index,
    read_only: bool,

    /// The shim's store `id`, its index loaded from the state pointer if there is one.
    pub fn open(alloc: std.mem.Allocator, id: u32, read_only: bool) !*WebStore {
        const s = try alloc.create(WebStore);
        errdefer alloc.destroy(s);
        s.* = .{ .id = id, .alloc = alloc, .ix = undefined, .read_only = read_only };
        s.ix = try index.Index.init(alloc, s.backend(), read_only);
        errdefer s.ix.deinit();
        _ = try s.ix.load();
        return s;
    }

    /// WP-K1: the shim's store `id` read only, its index loaded at the state record `at` (no pointer
    /// read): a view.
    pub fn openAt(alloc: std.mem.Allocator, id: u32, at: []const u8) !*WebStore {
        const s = try alloc.create(WebStore);
        errdefer alloc.destroy(s);
        s.* = .{ .id = id, .alloc = alloc, .ix = undefined, .read_only = true };
        s.ix = try index.Index.init(alloc, s.backend(), true);
        errdefer s.ix.deinit();
        try s.ix.loadAt(at);
        return s;
    }

    /// Holds a log in an older format than this kernel's (sqlite_store.zig predatesFuel).
    pub fn predatesFuel(s: *WebStore) bool {
        return s.ix.loaded_format < index.FORMAT and s.ix.work.tip.get() != null;
    }

    /// WP-K1: freed WITHOUT a commit (skein_close, a refused open): nothing of the working state is
    /// written.
    pub fn drop(s: *WebStore) void {
        s.ix.deinit();
        s.alloc.destroy(s);
    }

    /// Committed (a writer), then freed: skein_replay's stores.
    pub fn close(s: *WebStore) void {
        if (!s.read_only) s.ix.commitAll() catch {};
        s.ix.deinit();
        s.alloc.destroy(s);
    }

    pub fn store(s: *WebStore) storem.Store {
        return s.ix.store();
    }

    /// A checkpoint (issue #4): its blocks already put, the state record becomes this empty
    /// store's state (sqlite_store.zig restore).
    pub fn restore(s: *WebStore, state: []const u8) !void {
        if (s.read_only) return error.ReadOnly;
        if (s.ix.work.tip.get() != null or s.ix.work.cursor != 0) return error.StoreNotEmpty;
        var arena = std.heap.ArenaAllocator.init(s.alloc);
        defer arena.deinit();
        const a = arena.allocator();
        const b = (try getFn(s, a, state)) orelse return error.MissingState;
        const v = cbor.decode(a, b) catch return error.BadState;
        if (!std.mem.eql(u8, Value.str(v.get("kind")) orelse "", index.STATE_KIND)) return error.BadState;
        if ((Value.intOf(v.get("format")) orelse 0) != index.FORMAT) return error.PredatesFuel;
        try beginFn(s);
        errdefer rollbackFn(s);
        try setPointerFn(s, index.POINTER, state, s.ix.at.get());
        try commitFn(s);
        s.ix.forest.reset(true);
        if (!try s.ix.load()) return error.MissingState;
    }

    /// The shim's store `id` as a bare backend, no index over it (the host chain's store, #156:
    /// host_chain.zig keeps its record under a pointer of its own, outside any instance's log).
    pub fn bare(alloc: std.mem.Allocator, id: u32) !*WebStore {
        const s = try alloc.create(WebStore);
        s.* = .{ .id = id, .alloc = alloc, .ix = undefined, .read_only = false };
        return s;
    }

    /// A read of the shim's store `id` by CID (host_chain.zig Reader: an instance's set for chain-import).
    pub fn readBlock(id: u32, a: std.mem.Allocator, cid: []const u8) !?[]u8 {
        const n = shim.get(id, cid.ptr, cid.len);
        if (n < 0) return null;
        const b = try a.alloc(u8, @intCast(n));
        shim.take(b.ptr);
        return b;
    }

    pub fn backend(s: *WebStore) index.Backend {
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
    };

    fn self(ctx: *anyopaque) *WebStore {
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

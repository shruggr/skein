// The runtime driven directly (skein next, SPEC.md sections 2-5): an instance born from a genesis
// over an in-memory store, the test program (test/call/next.wasm, the app `next`) its only app, and
// arrivals put through CHECK then COMMIT. What each test names is a spec line.
const std = @import("std");
const cbor = @import("cbor");
const cidm = @import("cid");
const bsvz = @import("bsvz");
const index = @import("index.zig");
const test_keys = @import("test_keys.zig");
const runner = @import("runner.zig");
const scheduler = @import("scheduler.zig");
const doorm = @import("door.zig");
const grants = @import("grants.zig");
const logm = @import("log.zig");
const program = @import("program.zig");
const tree = @import("tree.zig");
const Store = @import("store.zig").Store;
const storem = @import("store.zig");
const authfetch = @import("authfetch.zig");
const signer = @import("signer.zig");
const session = @import("session.zig");
const dispatch = @import("dispatch.zig");
const heads = @import("heads.zig");
const onm = @import("on.zig");
const brc100 = @import("brc100");
const fuel_compiler = @import("fuel_compiler");
const chain_peer = @import("chain_peer.zig");
const chainlib = @import("chain");
const Value = cbor.Value;
const curve = bsvz.primitives.ec;
const PW = bsvz.wallet.proto_wallet.ProtoWallet;

const testing = std.testing;

// ---------------------------------------------------------------- an in-memory backend

const Mem = struct {
    gpa: std.mem.Allocator,
    blocks: std.StringHashMap([]u8),
    keys: test_keys.Keys,
    /// The pointers by name: `log` (the log's tip), the signer's answers (index.zig).
    ptrs: std.StringHashMap([]u8),
    /// WP-K2, test only: every value `log` moved to, in order (gpa-owned).
    moved: std.ArrayListUnmanaged([]u8) = .empty,
    /// WP-K2, test only: the move of `log` with this index in `moved` (counting from 0) is refused with `refuse_with`.
    refuse_at: ?usize = null,
    refuse_with: anyerror = error.PointerMoved,
    /// WP-K9, test only: every block read (get), counted.
    gets: usize = 0,
    /// WP-K9, test only: every key row read (a keyGet's one, a keyRange's rows), counted.
    rows: usize = 0,
    /// The chain slice, test only: the other sources this store's host serves, by name (a handle,
    /// or `chain`): their backends, read through `source` (not owned).
    sources: std.StringHashMapUnmanaged(index.Backend) = .empty,
    /// The chain, test only: the chain parts handed over (skein_store.chain_part: the module's
    /// recording at a COMMIT, dag-cbor), each landed with its write's `log` move (gpa-owned), and the
    /// one the open write carries.
    parts: std.ArrayListUnmanaged([]u8) = .empty,
    part_open: ?[]u8 = null,
    /// K-5: the next move of `log` is refused as a lost condition (the store's -3): nothing of the
    /// write is written (a named transaction dropped).
    condition_lost: bool = false,
    /// Design 2c, test only: the next write that moves no pointer (an entry's processing, write 2) is
    /// refused with this error.
    refuse_processing: ?anyerror = null,
    /// Test only: the write that would be committed when `commits` reaches this count is refused
    /// (error.Disk): its writer stops there (WP-K2).
    refuse_after: ?usize = null,
    /// This batch moved `log`.
    moved_log: bool = false,
    /// Design 2c, test only: the writes committed, counted.
    commits: usize = 0,
    /// Plan-host-events.md section 11, test only: the open batch is marked a replay
    /// (skein_store.replay), and the writes committed so marked, counted.
    replay_open: bool = false,
    replays: usize = 0,
    /// Test only: `commits` as the latest write not marked a replay left it (0: none yet).
    ordinary_last: usize = 0,
    /// Stage S4, test only: the put that follows a put of this block is refused (error.Disk), once.
    refuse_put_after: ?[]const u8 = null,
    refuse_put_armed: bool = false,

    fn init(gpa: std.mem.Allocator) Mem {
        return .{ .gpa = gpa, .blocks = std.StringHashMap([]u8).init(gpa), .keys = test_keys.Keys.init(gpa), .ptrs = std.StringHashMap([]u8).init(gpa) };
    }
    /// The `log` pointer, or null.
    fn ptr(m: *const Mem) ?[]u8 {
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
        for (m.moved.items) |x| m.gpa.free(x);
        m.moved.deinit(m.gpa);
        m.sources.deinit(m.gpa);
        for (m.parts.items) |x| m.gpa.free(x);
        m.parts.deinit(m.gpa);
        if (m.part_open) |x| m.gpa.free(x);
    }
    fn chainPart(ctx: *anyopaque, part: []const u8) anyerror!void {
        const m = self(ctx);
        if (m.part_open != null) return error.OnePartPerBatch;
        m.part_open = try m.gpa.dupe(u8, part);
    }
    fn dropTx(m: *Mem) void {
        if (m.part_open) |x| m.gpa.free(x);
        m.part_open = null;
    }
    fn source(ctx: *anyopaque, _: std.mem.Allocator, name: []const u8) anyerror!?index.Backend {
        return self(ctx).sources.get(name);
    }
    /// The chain slice, test only: a fact of a source as the host writes it — the record's block and
    /// the key `v ‖ name ‖ 0 ‖ version` → its CID (dag-cbor), committed at once. The record's CID.
    fn putFact(m: *Mem, a: std.mem.Allocator, name: []const u8, version: []const u8, rec: Value) ![]u8 {
        const b = try cbor.block(a, rec);
        try put(m, b.cid, b.bytes);
        const key = try std.mem.concat(a, u8, &.{ "v", name, &[_]u8{0}, version });
        m.keys.begin();
        try m.keys.put(key, try cbor.encode(a, cbor.cidv(b.cid)));
        try m.keys.commit();
        return b.cid;
    }
    fn self(ctx: *anyopaque) *Mem {
        return @ptrCast(@alignCast(ctx));
    }
    fn get(ctx: *anyopaque, a: std.mem.Allocator, cid: []const u8) anyerror!?[]u8 {
        self(ctx).gets += 1;
        const b = self(ctx).blocks.get(cid) orelse return null;
        return try a.dupe(u8, b);
    }
    fn has(ctx: *anyopaque, cid: []const u8) anyerror!bool {
        return self(ctx).blocks.contains(cid);
    }
    fn put(ctx: *anyopaque, cid: []const u8, bytes: []const u8) anyerror!void {
        const m = self(ctx);
        if (m.refuse_put_armed) {
            m.refuse_put_armed = false;
            m.refuse_put_after = null;
            return error.Disk;
        }
        if (m.refuse_put_after) |c| if (std.mem.eql(u8, c, cid)) {
            m.refuse_put_armed = true;
        };
        if (m.blocks.contains(cid)) return;
        try m.blocks.put(try m.gpa.dupe(u8, cid), try m.gpa.dupe(u8, bytes));
    }
    fn begin(ctx: *anyopaque) anyerror!void {
        self(ctx).keys.begin();
        self(ctx).replay_open = false;
        self(ctx).moved_log = false;
    }
    fn commit(ctx: *anyopaque) anyerror!void {
        const m = self(ctx);
        const marked = m.replay_open;
        m.replay_open = false;
        const moved = m.moved_log;
        m.moved_log = false;
        if (!moved) if (m.refuse_processing) |e| {
            m.refuse_processing = null;
            m.keys.rollback();
            return e;
        };
        if (m.refuse_after) |n| if (m.commits == n) {
            m.refuse_after = null;
            m.keys.rollback();
            return error.Disk;
        };
        try m.keys.commit();
        m.commits += 1;
        if (marked) m.replays += 1 else m.ordinary_last = m.commits;
    }
    fn rollback(ctx: *anyopaque) void {
        self(ctx).keys.rollback();
        self(ctx).replay_open = false;
        self(ctx).moved_log = false;
        self(ctx).dropTx();
    }
    fn replay(ctx: *anyopaque) anyerror!void {
        self(ctx).replay_open = true;
    }
    fn keyGet(ctx: *anyopaque, a: std.mem.Allocator, key: []const u8) anyerror!?[]u8 {
        self(ctx).rows += 1;
        return self(ctx).keys.get(a, key);
    }
    fn keyRange(ctx: *anyopaque, a: std.mem.Allocator, lo: []const u8, hi: ?[]const u8, limit: usize, reverse: bool) anyerror![]index.KV {
        const r = try self(ctx).keys.range(a, lo, hi, limit, reverse);
        self(ctx).rows += r.len;
        return r;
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
    /// No batches here: the compare is made at the move (WP-K2). The move of `log` comes before any
    /// other pointer of the write (index.zig commit): a refusal there is the write refused (its keys
    /// roll back).
    fn setPointer(ctx: *anyopaque, name: []const u8, cid: []const u8, expected: ?[]const u8) anyerror!void {
        const m = self(ctx);
        const now = m.ptrs.get(name);
        const same = if (now == null or expected == null) now == null and expected == null else std.mem.eql(u8, now.?, expected.?);
        if (!same) return error.PointerMoved;
        // A held read is compared at the move too: a move lands here at once.
        try m.keys.checkHolds();
        const is_log = std.mem.eql(u8, name, index.POINTER);
        if (is_log) {
            m.moved_log = true;
            if (m.refuse_at) |k| if (k == m.moved.items.len) {
                m.refuse_at = null;
                return m.refuse_with;
            };
            if (m.condition_lost) {
                m.condition_lost = false;
                m.dropTx();
                return error.ConditionLost;
            }
            if (m.part_open) |t| {
                try m.parts.append(m.gpa, t);
                m.part_open = null;
            }
            try m.moved.append(m.gpa, try m.gpa.dupe(u8, cid));
        }
        if (m.ptrs.fetchRemove(name)) |old| {
            m.gpa.free(old.key);
            m.gpa.free(old.value);
        }
        try m.ptrs.put(try m.gpa.dupe(u8, name), try m.gpa.dupe(u8, cid));
    }
    const vt = index.Backend.VT{ .get = get, .has = has, .put = put, .begin = begin, .commit = commit, .rollback = rollback, .pointer = pointer, .setPointer = setPointer, .keyGet = keyGet, .keyRange = keyRange, .keyPut = keyPut, .keyDel = keyDel, .keyClear = keyClear, .source = source, .chainPart = chainPart, .replay = replay, .hold = hold };
    fn hold(ctx: *anyopaque, lo: []const u8, hi: ?[]const u8, limit: usize, reverse: bool, got: []const []const u8) anyerror!void {
        return self(ctx).keys.hold(lo, hi, limit, reverse, got);
    }
    fn backend(m: *Mem) index.Backend {
        return .{ .ctx = m, .vt = &vt };
    }
};

/// A view's store over a Mem (plan-facts-index R-b, as the engines' views and the Go host's mem
/// store): the committed keys and pointers as they stood when it was made; the blocks the Mem's
/// (blocks never change). Read only.
const Snap = struct {
    inner: *Mem,
    keys: test_keys.Keys,
    ptrs: std.StringHashMap([]u8),

    fn make(m: *Mem) !*Snap {
        const gpa = m.gpa;
        const v = try gpa.create(Snap);
        v.* = .{ .inner = m, .keys = test_keys.Keys.init(gpa), .ptrs = std.StringHashMap([]u8).init(gpa) };
        var it = m.keys.committed.iterator();
        while (it.next()) |e| try v.keys.committed.put(try gpa.dupe(u8, e.key_ptr.*), try gpa.dupe(u8, e.value_ptr.*));
        var pi = m.ptrs.iterator();
        while (pi.next()) |e| try v.ptrs.put(try gpa.dupe(u8, e.key_ptr.*), try gpa.dupe(u8, e.value_ptr.*));
        return v;
    }
    fn deinit(v: *Snap) void {
        const gpa = v.inner.gpa;
        v.keys.deinit();
        var pi = v.ptrs.iterator();
        while (pi.next()) |e| {
            gpa.free(e.key_ptr.*);
            gpa.free(e.value_ptr.*);
        }
        v.ptrs.deinit();
        gpa.destroy(v);
    }
    fn self(ctx: *anyopaque) *Snap {
        return @ptrCast(@alignCast(ctx));
    }
    fn get(ctx: *anyopaque, a: std.mem.Allocator, cid: []const u8) anyerror!?[]u8 {
        return Mem.get(self(ctx).inner, a, cid);
    }
    fn has(ctx: *anyopaque, cid: []const u8) anyerror!bool {
        return Mem.has(self(ctx).inner, cid);
    }
    fn put(_: *anyopaque, _: []const u8, _: []const u8) anyerror!void {
        return error.ReadOnly;
    }
    fn begin(_: *anyopaque) anyerror!void {
        return error.ReadOnly;
    }
    fn rollback(_: *anyopaque) void {}
    fn keyGet(ctx: *anyopaque, a: std.mem.Allocator, key: []const u8) anyerror!?[]u8 {
        return self(ctx).keys.get(a, key);
    }
    fn keyRange(ctx: *anyopaque, a: std.mem.Allocator, lo: []const u8, hi: ?[]const u8, limit: usize, reverse: bool) anyerror![]index.KV {
        return self(ctx).keys.range(a, lo, hi, limit, reverse);
    }
    fn keyPut(_: *anyopaque, _: []const u8, _: []const u8) anyerror!void {
        return error.ReadOnly;
    }
    fn keyDel(_: *anyopaque, _: []const u8) anyerror!void {
        return error.ReadOnly;
    }
    fn pointer(ctx: *anyopaque, a: std.mem.Allocator, name: []const u8) anyerror!?[]u8 {
        const p = self(ctx).ptrs.get(name) orelse return null;
        return try a.dupe(u8, p);
    }
    fn setPointer(_: *anyopaque, _: []const u8, _: []const u8, _: ?[]const u8) anyerror!void {
        return error.ReadOnly;
    }
    const vt = index.Backend.VT{ .get = get, .has = has, .put = put, .begin = begin, .commit = begin, .rollback = rollback, .pointer = pointer, .setPointer = setPointer, .keyGet = keyGet, .keyRange = keyRange, .keyPut = keyPut, .keyDel = keyDel, .keyClear = begin, .source = noSource, .chainPart = noTx, .replay = begin, .hold = noHold };
    fn noHold(_: *anyopaque, _: []const u8, _: ?[]const u8, _: usize, _: bool, _: []const []const u8) anyerror!void {
        return error.ReadOnly;
    }
    fn noSource(_: *anyopaque, _: std.mem.Allocator, _: []const u8) anyerror!?index.Backend {
        return null;
    }
    fn noTx(_: *anyopaque, _: []const u8) anyerror!void {
        return error.ReadOnly;
    }
    fn backend(v: *Snap) index.Backend {
        return .{ .ctx = v, .vt = &vt };
    }
};

/// Every committed key and value of a backend, in key order, as text (two indexes compared key for key).
fn keyDump(a: std.mem.Allocator, b: index.Backend) ![]u8 {
    var out: std.ArrayList(u8) = .empty;
    for (try b.vt.keyRange(b.ctx, a, "", null, 0, false)) |kv| try out.print(a, "{x} = {x}\n", .{ kv.key, kv.value });
    return out.items;
}

/// Every pointer of a Mem, by name, as text (`log` and the signer's answers).
fn ptrDump(a: std.mem.Allocator, m: *const Mem) ![]u8 {
    var names = std.array_list.Managed([]const u8).init(a);
    var it = m.ptrs.iterator();
    while (it.next()) |e| try names.append(e.key_ptr.*);
    std.mem.sort([]const u8, names.items, {}, struct {
        fn lt(_: void, x: []const u8, y: []const u8) bool {
            return std.mem.order(u8, x, y) == .lt;
        }
    }.lt);
    var out: std.ArrayList(u8) = .empty;
    for (names.items) |n| try out.print(a, "{s} = {x}\n", .{ n, m.ptrs.get(n).? });
    return out.items;
}

// ---------------------------------------------------------------- keys and signatures

const Key = struct {
    secret: [32]u8,
    public: [33]u8,

    fn of(seed: u8) Key {
        var s = [_]u8{0} ** 32;
        s[31] = seed;
        s[0] = 0x11;
        return .{ .secret = s, .public = ((curve.PrivateKey.fromBytes(s) catch unreachable).publicKey() catch unreachable).toCompressedSec1() };
    }

    /// The key's wallet: bsvz's ProtoWallet over it (go-sdk's and ts-sdk's ProtoWallet).
    fn wallet(k: Key) PW {
        return PW.init(curve.PrivateKey.fromBytes(k.secret) catch unreachable);
    }

    /// createSignature [2, protocol], keyID, counterparty anyone (BRC-169's message signing).
    fn signAnyone(k: Key, a: std.mem.Allocator, protocol: []const u8, key_id: []const u8, data: []const u8) ![]u8 {
        const sig = try k.wallet().createSignature(a, .{ .protocol = .{ .security_level = 2, .name = protocol }, .key_id = key_id, .data = data });
        return a.dupe(u8, sig.asSlice());
    }

    /// createSignature [2, protocol], keyID, counterparty `other` (a BRC-104 client signing to an
    /// instance).
    fn signFor(k: Key, a: std.mem.Allocator, other: []const u8, protocol: []const u8, key_id: []const u8, data: []const u8) ![]u8 {
        const sig = try k.wallet().createSignature(a, .{ .protocol = .{ .security_level = 2, .name = protocol }, .key_id = key_id, .counterparty = .{ .type_ = .other, .public_key = try curve.PublicKey.fromSec1(other) }, .data = data });
        return a.dupe(u8, sig.asSlice());
    }

    /// getPublicKey [2, protocol], keyID, counterparty `other`, forSelf false: `other`'s child key as
    /// this key derives it (what the instance's wallet answers the brc104 scheme). The public half of
    /// `other`'s signFor toward this key.
    fn childOf(k: Key, a: std.mem.Allocator, other: []const u8, protocol: []const u8, key_id: []const u8) ![33]u8 {
        return (try k.wallet().getPublicKey(a, .{ .protocol = .{ .security_level = 2, .name = protocol }, .key_id = key_id, .counterparty = .{ .type_ = .other, .public_key = try curve.PublicKey.fromSec1(other) } })).toCompressedSec1();
    }
};

/// The test's keys, made at run time (a point multiplication is too much for comptime).
const Keys = struct { instance: Key, root: Key, admin: Key, stranger: Key, hostsvc: Key };
var the_keys: ?Keys = null;
fn kk() *const Keys {
    if (the_keys == null) the_keys = .{ .instance = Key.of(1), .root = Key.of(2), .admin = Key.of(3), .stranger = Key.of(4), .hostsvc = Key.of(5) };
    return &the_keys.?;
}

// ---------------------------------------------------------------- the test signer (brc104)

/// The instance's wallet as the brc104 scheme asks it (item 98): getPublicKey (8) for the sender's
/// child key — the frame read field by field, and answered with the derivation by the instance's
/// key (Key.childOf, bsvz's ProtoWallet); a key ID not naming the client's nonce is refused (WP-K7: the kernel
/// asks nothing of the server nonce). verifySignature (16) is a call the kernel must never make: it
/// is refused, or, with `yes_to_verify`, answered "valid" whatever it asks. Every call is counted and
/// its code kept (a replay asks none).
const Wallet = struct {
    calls: usize = 0,
    codes: [256]u8 = undefined,
    n_codes: usize = 0,
    /// A wallet that would answer "valid" to any verifySignature: the kernel must not rely on it.
    yes_to_verify: bool = false,
    /// The last getPublicKey frame.
    last: [512]u8 = undefined,
    last_len: usize = 0,

    fn sent(w: *const Wallet) []const u8 {
        return w.codes[0..w.n_codes];
    }

    fn call(ctx: *anyopaque, a: std.mem.Allocator, frame: []const u8) anyerror![]u8 {
        const w: *Wallet = @ptrCast(@alignCast(ctx));
        w.calls += 1;
        if (frame.len == 0) return error.Bad;
        if (w.n_codes < w.codes.len) {
            w.codes[w.n_codes] = frame[0];
            w.n_codes += 1;
        }
        if (frame[0] == 16 and w.yes_to_verify) return a.dupe(u8, &.{0});
        if (frame[0] != 8) return error.Unexpected;
        if (frame.len <= w.last.len) {
            @memcpy(w.last[0..frame.len], frame);
            w.last_len = frame.len;
        }
        // 8, an empty originator, identityKey false, level 2, protocol, key ID (one-byte lengths
        // here), the 33-byte counterparty, privileged false, no reason, forSelf, seekPermission.
        if (frame.len < 6 or frame[1] != 0 or frame[2] != 0 or frame[3] != 2) return error.BadFrame;
        var at: usize = 4;
        const pl = frame[at];
        const protocol = frame[at + 1 .. at + 1 + pl];
        at += 1 + pl;
        const kl = frame[at];
        const key_id = frame[at + 1 .. at + 1 + kl];
        at += 1 + kl;
        if (frame.len != at + 33 + 4) return error.BadFrame;
        const other = frame[at .. at + 33];
        if (!std.mem.eql(u8, frame[at + 33 ..], &.{ 0, 0xff, 0, 0 })) return error.BadFrame; // forSelf false
        if (!std.mem.eql(u8, protocol, authfetch.AUTH_PROTOCOL)) return error.WrongProtocol;
        if (!std.mem.startsWith(u8, key_id, "client-nonce ")) return error.WrongKeyId;
        const k = try kk().instance.childOf(a, other, protocol, key_id);
        return a.dupe(u8, &([_]u8{0} ++ k));
    }
};

// ---------------------------------------------------------------- the host's half of the chain, stood in

/// The host's answers to the chain module's reads (Peers.chain; kernel-zig/src/chain_peer.zig), over
/// a chain of one block above block 0: height 1 holds the funding transaction `fund` alone (its
/// merkle root is its txid), the tip. The chain area holds no fact: every transaction is new. Each
/// request is kept (`asked`); `fail` answers every read with that failure text, `reply` with those
/// bytes. `beef(i)` is a BEEF of `fund` (proven by its BUMP at height 1) and a spend of its output i
/// (an empty unlocking script verifies: `<tag> OP_DROP OP_TRUE`), each i its own transaction.
const ChainHost = struct {
    arena: std.heap.ArenaAllocator,
    asked: std.ArrayListUnmanaged([]const u8) = .empty,
    fail: ?[]const u8 = null,
    reply: ?[]const u8 = null,
    validated: std.AutoHashMapUnmanaged([32]u8, void) = .empty,
    fund: []const u8 = "",
    fund_txid: [32]u8 = undefined,

    const CV = chain_peer.cv.Value;
    const CE = chain_peer.cv.Entry;
    const OUTS = 16;
    const HASH1 = [_]u8{0x11} ** 32;

    fn init(gpa: std.mem.Allocator) !ChainHost {
        var c: ChainHost = .{ .arena = std.heap.ArenaAllocator.init(gpa) };
        const a = c.arena.allocator();
        var outs: [OUTS]u64 = undefined;
        @memset(&outs, 10_000);
        c.fund = try txRaw(a, &.{[_]u8{0xf0} ** 32}, &.{0}, &outs, 0xf0);
        c.fund_txid = chainlib.beef.txidOf(c.fund);
        return c;
    }
    fn deinit(c: *ChainHost) void {
        c.arena.deinit();
    }
    fn al(c: *ChainHost) std.mem.Allocator {
        return c.arena.allocator();
    }

    /// A transaction: inputs (txid, vout) with empty unlocking scripts, outputs of `sats` each locked
    /// by `<tag> OP_DROP OP_TRUE`, lock time 0.
    fn txRaw(a: std.mem.Allocator, txids: []const [32]u8, vouts: []const u32, sats: []const u64, tag: u8) ![]const u8 {
        var o: std.ArrayList(u8) = .empty;
        try o.appendSlice(a, &.{ 1, 0, 0, 0, @intCast(txids.len) });
        for (txids, vouts) |t, v| {
            try o.appendSlice(a, &t);
            try o.appendSlice(a, &std.mem.toBytes(std.mem.nativeToLittle(u32, v)));
            try o.appendSlice(a, &.{ 0, 0xff, 0xff, 0xff, 0xff });
        }
        try o.append(a, @intCast(sats.len));
        for (sats) |x| {
            try o.appendSlice(a, &std.mem.toBytes(std.mem.nativeToLittle(u64, x)));
            try o.appendSlice(a, &.{ 4, 1, tag, 0x75, 0x51 });
        }
        try o.appendSlice(a, &.{ 0, 0, 0, 0 });
        return o.items;
    }

    /// The spend of the funding output i (tag 0x40 + i), its txid (internal order).
    fn spend(c: *ChainHost, i: u32) ![]const u8 {
        return txRaw(c.al(), &.{c.fund_txid}, &.{i}, &.{1_000}, @intCast(0x40 + i));
    }

    /// A BEEF (V1) of `fund` with its BUMP and the spend of output i.
    fn beef(c: *ChainHost, i: u32) ![]const u8 {
        const a = c.al();
        const PE = std.meta.Elem(std.meta.Elem(@FieldType(bsvz.spv.MerklePath, "path")));
        const lv = try a.dupe(PE, &.{.{ .offset = 0, .hash = .{ .bytes = c.fund_txid }, .txid = true }});
        const bumps = try a.dupe(bsvz.spv.MerklePath, &.{.{ .block_height = 1, .path = try a.dupe([]PE, &.{lv}) }});
        const sp = try c.spend(i);
        const entries = try a.dupe(chainlib.beef.Entry, &.{
            .{ .txid = c.fund_txid, .format = .raw_with_bump, .bump = 0, .raw = c.fund },
            .{ .txid = chainlib.beef.txidOf(sp), .format = .raw, .raw = sp },
        });
        return chainlib.beef.serialize(a, .{ .version = chainlib.beef.V1, .bumps = bumps, .entries = entries });
    }

    /// The spend of output i's txid in display order (as the chain's facts name it).
    fn txidHex(c: *ChainHost, i: u32) ![]const u8 {
        var t = chainlib.beef.txidOf(try c.spend(i));
        std.mem.reverse(u8, &t);
        return std.fmt.allocPrint(c.al(), "{x}", .{&t});
    }

    /// A read's answer.
    fn answer(c: *ChainHost, a: std.mem.Allocator, req: []const u8) !chain_peer.Answer {
        try c.asked.append(c.al(), try c.al().dupe(u8, req));
        if (c.fail) |t| return .{ .failed = t };
        if (c.reply) |r| return .{ .answer = r };
        const q = chain_peer.cv.decode(a, req) catch return .{ .failed = "not dag-cbor" };
        const op = q.getText("op") orelse "";
        const v: CV = if (std.mem.eql(u8, op, "header")) blk: {
            const ht = q.get("height") orelse return .{ .failed = "no height" };
            if (ht != .uint or ht.uint > 1) break :blk .null;
            // Block 0 is regtest's genesis (its hash names the network); block 1 holds `fund` alone.
            const g = chainlib.chain.Network.regtest.genesis();
            const g_hash = chainlib.header.hash(&g);
            const g_root = (try chainlib.header.Header.parse(&g)).merkle_root;
            const h = try a.dupe(CE, &.{
                .{ .key = "hash", .value = .{ .bytes = try a.dupe(u8, if (ht.uint == 0) &g_hash else &HASH1) } },
                .{ .key = "root", .value = .{ .bytes = try a.dupe(u8, if (ht.uint == 0) &g_root else &c.fund_txid) } },
                .{ .key = "time", .value = .{ .uint = if (ht.uint == 0) 1296688602 else 1_700_000_000 } },
                .{ .key = "bits", .value = .{ .uint = 0x207fffff } },
            });
            const hc = chain_peer.cv.cidOf(if (ht.uint == 0) "chain/header/0000000000 version 1" else "chain/header/0000000001 version 1");
            break :blk .{ .map = try a.dupe(CE, &.{ .{ .key = "version", .value = .{ .uint = 1 } }, .{ .key = "cid", .value = .{ .cid = try a.dupe(u8, &hc) } }, .{ .key = "header", .value = .{ .map = h } } }) };
        } else if (std.mem.eql(u8, op, "tip")) blk: {
            const tc = chain_peer.cv.cidOf("chain/tip version 1");
            break :blk .{ .map = try a.dupe(CE, &.{ .{ .key = "height", .value = .{ .uint = 1 } }, .{ .key = "hash", .value = .{ .bytes = &HASH1 } }, .{ .key = "version", .value = .{ .uint = 1 } }, .{ .key = "cid", .value = .{ .cid = try a.dupe(u8, &tc) } } }) };
        } else if (std.mem.eql(u8, op, "latest") or std.mem.eql(u8, op, "get"))
            .null
        else if (std.mem.eql(u8, op, "under"))
            .{ .array = &.{} }
        else if (std.mem.eql(u8, op, "validated"))
            .{ .boolean = c.validated.contains((q.getBytes("txid") orelse return .{ .failed = "no txid" })[0..32].*) }
        else if (std.mem.eql(u8, op, "verified")) blk: {
            const ts = q.get("txids") orelse return .{ .failed = "no txids" };
            for (ts.array) |t| try c.validated.put(c.al(), t.bytes[0..32].*, {});
            break :blk .null;
        } else return .{ .failed = "no such read" };
        return .{ .answer = try chain_peer.cv.encode(a, v) };
    }

    /// Peers.chain over a *ChainHost ctx.
    fn call(ctx: *anyopaque, a: std.mem.Allocator, req: []const u8) anyerror!chain_peer.Answer {
        const c: *ChainHost = @ptrCast(@alignCast(ctx));
        return c.answer(a, req);
    }

    /// The part a COMMIT handed over, decoded: the names it writes.
    fn writes(a: std.mem.Allocator, part: []const u8) ![]const []const u8 {
        const v = try chain_peer.cv.decode(a, part);
        var out: std.ArrayList([]const u8) = .empty;
        const ws = v.get("writes") orelse return error.NoWrites;
        for (ws.array) |w| try out.append(a, w.getText("name").?);
        return out.items;
    }
};

// ---------------------------------------------------------------- the instance

const World = struct {
    gpa: std.mem.Allocator,
    arena: std.heap.ArenaAllocator,
    mem: Mem,
    ix: *index.Index,
    run: *runner.Runner,
    rt: *scheduler.Runtime,
    wallet: Wallet = .{},
    prog: []const u8 = "",
    lines: std.array_list.Managed([]u8),
    n: i64 = 1,
    /// The stand-in for the host's half of the chain (`Peers.chain`: the module's reads; ChainHost).
    chain: ChainHost,

    fn a(w: *World) std.mem.Allocator {
        return w.arena.allocator();
    }

    // plan-host-events.md section 9: the kernel hands no fact to the host — the host's store indexes
    // what a write saves. What the instance stated is read from its event index.

    /// The instance's tick now (the latest step's): every fact stated later has a greater version `tick`.
    fn mark(w: *World) !i64 {
        return if (try w.store().latestStep(w.a())) |l| l.tick else 0;
    }

    /// Every fact the instance stated after the step number `since` (`mark`), in version order — the
    /// order it stated them.
    fn stated(w: *World, since: i64) ![]storem.EventRow {
        var out: std.ArrayListUnmanaged(storem.EventRow) = .empty;
        for (try w.store().events(w.a(), .{ .name = "", .prefix = true })) |r| if (r.version.tick > since) try out.append(w.a(), r);
        return out.items;
    }

    /// How many facts the instance holds stated.
    fn facts(w: *World) !usize {
        return (try w.stated(0)).len;
    }

    /// Stage S2: threads' steps (`kernel/thread/…`) stated after the tick `since`.
    fn threadFactsSince(w: *World, since: i64) ![]storem.EventRow {
        var out: std.ArrayListUnmanaged(storem.EventRow) = .empty;
        for (try w.stated(since)) |r| if (std.mem.startsWith(u8, r.name, logm.THREAD_FACTS)) try out.append(w.a(), r);
        return out.items;
    }

    /// Stage S2: how many steps `thread` has (its `kernel/thread/<thread>` statements).
    fn threadFacts(w: *World, thread: []const u8) !usize {
        const name = try std.mem.concat(w.a(), u8, &.{ logm.THREAD_FACTS, try cidm.format(w.a(), thread) });
        return (try w.store().events(w.a(), .{ .name = name })).len;
    }
    fn say(ctx: *anyopaque, line: []const u8) void {
        const w: *World = @ptrCast(@alignCast(ctx));
        w.lines.append(w.a().dupe(u8, line) catch return) catch {};
    }
    fn wallet_(ctx: *anyopaque, al: std.mem.Allocator, frame: []const u8) anyerror![]u8 {
        const w: *World = @ptrCast(@alignCast(ctx));
        return Wallet.call(&w.wallet, al, frame);
    }
    fn chain_(ctx: *anyopaque, al: std.mem.Allocator, req: []const u8) anyerror!chain_peer.Answer {
        const w: *World = @ptrCast(@alignCast(ctx));
        return w.chain.answer(al, req);
    }
    /// The i-th read the chain module asked, decoded.
    fn asked(w: *World, i: usize) !Value {
        return cbor.decode(w.a(), w.chain.asked.items[i]);
    }
    /// A BEEF that passes (ChainHost.beef): the spend of the funding output i.
    fn beef(w: *World, i: u32) ![]const u8 {
        return w.chain.beef(i);
    }

    /// A world over its own store; `rows` the genesis's starting rows (each given its settings),
    /// `with_root`: root granted to kk().root and next.admin to kk().admin at birth (else: an unclaimed image).
    fn init(gpa: std.mem.Allocator, rows: []const Value, with_root: bool) !*World {
        return initWith(gpa, rows, with_root, &.{});
    }

    /// The same, with more apps installed at birth: each `name` the stand-in test/call/<name>.wasm,
    /// one program (named and keyed `name`, its record's app `name`), its record at `<name>/app`.
    fn initWith(gpa: std.mem.Allocator, rows: []const Value, with_root: bool, apps: []const []const u8) !*World {
        return initFull(gpa, rows, with_root, apps, null);
    }

    /// The same, with the genesis's kernel services (`services: {<app>: [<service>]}`).
    fn initFull(gpa: std.mem.Allocator, rows: []const Value, with_root: bool, apps: []const []const u8, services: ?Value) !*World {
        return initExtra(gpa, rows, with_root, apps, services, .{});
    }

    /// More of the genesis: its `calls` approvals, and the real signer app (test/boot/signer, the
    /// skein-signer build) installed at head `signer/app`, its program `signer`; `twin`: the test
    /// program installed again as the app so named (its program `main`, the same code), files and all.
    const Extra = struct { calls: ?Value = null, signer_app: bool = false, handle: []const u8 = "t", twin: ?[]const u8 = null, absent: Absent = .none };

    /// Stage S4, test only: the genesis names a system tree, or a head's record, that is not in the store.
    const Absent = enum { none, tree, head };

    /// Runtime stage B: an app's files as an install leaves them (boot_rules.zig: the record's
    /// `tree`), here only etc/app.json = `manifest(name)`.
    fn appTree(s: Store, a_: std.mem.Allocator, name: []const u8) ![]u8 {
        const blob = try tree.hashBlob(a_, try manifest(a_, name));
        try s.putBlock(blob.cid, blob.object);
        const etc = try tree.hashTree(a_, &.{.{ .mode = .file, .name = "app.json", .cid = blob.cid }});
        try s.putBlock(etc.cid, etc.object);
        const root = try tree.hashTree(a_, &.{.{ .mode = .dir, .name = "etc", .cid = etc.cid }});
        try s.putBlock(root.cid, root.object);
        return root.cid;
    }

    /// The test apps' etc/app.json.
    fn manifest(a_: std.mem.Allocator, name: []const u8) ![]u8 {
        return std.fmt.allocPrint(a_, "{{\"name\": \"{s}\", \"config\": {{\"greeting\": \"hello from {s}\"}}}}\n", .{ name, name });
    }

    fn initExtra(gpa: std.mem.Allocator, rows: []const Value, with_root: bool, apps: []const []const u8, services: ?Value, extra: Extra) !*World {
        const w = try gpa.create(World);
        w.* = .{ .gpa = gpa, .arena = std.heap.ArenaAllocator.init(gpa), .mem = Mem.init(gpa), .ix = undefined, .run = undefined, .rt = undefined, .lines = .init(gpa), .chain = try ChainHost.init(gpa) };
        w.ix = try index.Index.init(gpa, w.mem.backend(), false);
        w.run = try sharedRunner();
        const s = w.ix.store();
        const a_ = w.a();
        // The app: the test program, its record at next/app.
        const wasm = try std.Io.Dir.cwd().readFileAlloc(testing.io, "test/call/next.wasm", a_, .limited(1 << 22));
        const mc = try cidm.ofRaw(a_, wasm);
        try s.putBlock(mc, wasm);
        var code = cbor.MapBuilder.init(a_);
        try code.put("wasm", cbor.cidv(mc));
        var p = cbor.MapBuilder.init(a_);
        try p.put("kind", cbor.string("program"));
        try p.put("name", cbor.string("next"));
        try p.put("app", cbor.string("next"));
        try p.put("code", code.value());
        try p.put("inputs", .{ .map = &.{} });
        try p.put("services", .{ .array = &.{} });
        try p.put("description", cbor.string("the skein-next test program"));
        w.prog = try s.put(a_, p.value());
        var ps = cbor.MapBuilder.init(a_);
        try ps.put("main", cbor.cidv(w.prog));
        var app = cbor.MapBuilder.init(a_);
        try app.put("kind", cbor.string("app"));
        try app.put("name", cbor.string("next"));
        try app.put("programs", ps.value());
        try app.put("tree", cbor.cidv(try appTree(s, a_, "next")));
        const ac = try s.put(a_, app.value());
        var hs = cbor.MapBuilder.init(a_);
        try hs.put("next/app", cbor.cidv(ac));
        if (extra.twin) |name| {
            var pr = cbor.MapBuilder.init(a_);
            for (p.value().map) |e| try pr.put(e.key, if (std.mem.eql(u8, e.key, "name") or std.mem.eql(u8, e.key, "app")) cbor.string(name) else e.value);
            var pm = cbor.MapBuilder.init(a_);
            try pm.put("main", cbor.cidv(try s.put(a_, pr.value())));
            var ar = cbor.MapBuilder.init(a_);
            try ar.put("kind", cbor.string("app"));
            try ar.put("name", cbor.string(name));
            try ar.put("programs", pm.value());
            try ar.put("tree", cbor.cidv(try appTree(s, a_, name)));
            try hs.put(try std.fmt.allocPrint(a_, "{s}/app", .{name}), cbor.cidv(try s.put(a_, ar.value())));
        }
        for (apps) |name| {
            const bytes = try std.Io.Dir.cwd().readFileAlloc(testing.io, try std.fmt.allocPrint(a_, "test/call/{s}.wasm", .{name}), a_, .limited(1 << 22));
            const bc = try cidm.ofRaw(a_, bytes);
            try s.putBlock(bc, bytes);
            var cd = cbor.MapBuilder.init(a_);
            try cd.put("wasm", cbor.cidv(bc));
            var pr = cbor.MapBuilder.init(a_);
            try pr.put("kind", cbor.string("program"));
            try pr.put("name", cbor.string(name));
            try pr.put("app", cbor.string(name));
            try pr.put("code", cd.value());
            try pr.put("inputs", .{ .map = &.{} });
            try pr.put("services", .{ .array = &.{} });
            try pr.put("description", cbor.string("a test stand-in"));
            const pc = try s.put(a_, pr.value());
            var pm = cbor.MapBuilder.init(a_);
            try pm.put(name, cbor.cidv(pc));
            var ar = cbor.MapBuilder.init(a_);
            try ar.put("kind", cbor.string("app"));
            try ar.put("name", cbor.string(name));
            try ar.put("programs", pm.value());
            try hs.put(try std.fmt.allocPrint(a_, "{s}/app", .{name}), cbor.cidv(try s.put(a_, ar.value())));
        }
        if (extra.signer_app) {
            const bytes = try std.Io.Dir.cwd().readFileAlloc(testing.io, "test/boot/signer/bin/signer.wasm", a_, .limited(1 << 22));
            const bc = try cidm.ofRaw(a_, bytes);
            try s.putBlock(bc, bytes);
            var cd = cbor.MapBuilder.init(a_);
            try cd.put("wasm", cbor.cidv(bc));
            var pr = cbor.MapBuilder.init(a_);
            try pr.put("kind", cbor.string("program"));
            try pr.put("name", cbor.string("signer"));
            try pr.put("app", cbor.string("signer"));
            try pr.put("code", cd.value());
            try pr.put("inputs", .{ .map = &.{} });
            try pr.put("services", .{ .array = try a_.dupe(Value, &.{cbor.string(grants.SIGNER)}) });
            try pr.put("description", cbor.string("the signer app (skein-signer)"));
            var pm = cbor.MapBuilder.init(a_);
            try pm.put("signer", cbor.cidv(try s.put(a_, pr.value())));
            var ar = cbor.MapBuilder.init(a_);
            try ar.put("kind", cbor.string("app"));
            try ar.put("name", cbor.string("signer"));
            try ar.put("programs", pm.value());
            try hs.put("signer/app", cbor.cidv(try s.put(a_, ar.value())));
        }
        var g = cbor.MapBuilder.init(a_);
        try g.put("kind", cbor.string("genesis"));
        try g.put("identity", .{ .bytes = &kk().instance.public });
        try g.put("handle", cbor.string(extra.handle));
        try g.put("routes", .{ .array = try a_.dupe(Value, rows) });
        if (with_root) {
            var gs = cbor.MapBuilder.init(a_);
            try gs.put("root", .{ .array = try a_.dupe(Value, &.{.{ .bytes = &kk().root.public }}) });
            try gs.put("next.admin", .{ .array = try a_.dupe(Value, &.{.{ .bytes = &kk().admin.public }}) });
            try g.put("grants", gs.value());
        }
        switch (extra.absent) {
            .none => {},
            .tree => try g.put("tree", cbor.cidv((try tree.hashTree(a_, &.{})).cid)),
            .head => try hs.put("next/absent", cbor.cidv((try cbor.block(a_, cbor.string("never stored"))).cid)),
        }
        try g.put("heads", hs.value());
        if (services) |sv| try g.put("services", sv);
        if (extra.calls) |cs| try g.put("calls", cs);
        try testing.expect(logm.isGenesis(g.value()));
        const gc = try s.put(a_, g.value());
        w.rt = try scheduler.Runtime.init(gpa, s, w.run, .{ .ctx = w, .wallet = wallet_, .say = say, .chain = chain_ });
        var e = cbor.MapBuilder.init(a_);
        try e.put("kind", cbor.string("log"));
        try e.put("prev", .null);
        try e.put("time", try stamp(a_, 0));
        try e.put("genesis", cbor.cidv(gc));
        try testing.expect((try w.rt.appendGenesis(a_, e.value())) == .ok);
        try w.rt.start();
        w.rt.kick();
        return w;
    }

    fn deinit(w: *World) void {
        w.rt.deinit();
        w.ix.deinit();
        w.mem.deinit();
        w.lines.deinit();
        w.chain.deinit();
        w.arena.deinit();
        w.gpa.destroy(w);
    }

    fn store(w: *World) @import("store.zig").Store {
        return w.ix.store();
    }

    /// The log replayed into `into` (an empty Mem) by `copyLog` (below): the modules first, then
    /// entry by entry, each processed in its own write; no wallet, nothing asked of a host (design
    /// 6: a signing thread's answer is an entry of the log).
    fn replayInto(w: *World, into: *Mem) !void {
        const ix2 = try index.Index.init(testing.allocator, into.backend(), false);
        defer ix2.deinit();
        const rt2 = try scheduler.Runtime.init(testing.allocator, ix2.store(), w.run, .{ .ctx = w });
        defer rt2.deinit();
        try rt2.start();
        var it = w.mem.blocks.iterator();
        while (it.next()) |e| if (cidm.codecOf(e.key_ptr.*) == cidm.RAW) try ix2.store().putBlock(e.key_ptr.*, e.value_ptr.*);
        try copyLog(w.a(), w.store(), ix2.store(), rt2);
    }

    /// R-c4: this store's index rebuilt in place (session.zig rebuild's steps): the keys cleared in
    /// one write, then the log's entries one write each, with no wallet. The world's own runtime is
    /// replaced (its state was the index's). The signer is never asked.
    fn rebuild(w: *World) !void {
        const calls = w.wallet.calls;
        // What is due first (ordinary writes), as session.rebuild does.
        w.rt.kick();
        try w.rt.settled(w.a());
        try w.ix.rebuildStart();
        const rt2 = try scheduler.Runtime.init(w.gpa, w.store(), w.run, w.rt.peers);
        w.rt.deinit();
        w.rt = rt2;
        try rt2.start();
        try testing.expectEqual(calls, w.wallet.calls);
        try expectCaughtUp(w.a(), w.store());
    }

    /// The store as built entry by entry equals the same log replayed into a fresh store and the
    /// same store rebuilt in place: the same keys, the same pointers (`log`, the signer's answers).
    fn expectReplayAndRebuildSame(w: *World) !void {
        const al = w.a();
        const keys = try keyDump(al, w.mem.backend());
        const ptrs = try ptrDump(al, &w.mem);
        const calls = w.wallet.calls;
        var mem2 = Mem.init(testing.allocator);
        defer mem2.deinit();
        try w.replayInto(&mem2);
        try testing.expectEqual(calls, w.wallet.calls); // the signer was not asked
        try testing.expectEqualStrings(keys, try keyDump(al, mem2.backend()));
        try testing.expectEqualStrings(ptrs, try ptrDump(al, &mem2));
        try w.rebuild();
        try testing.expectEqualStrings(keys, try keyDump(al, w.mem.backend()));
        try testing.expectEqualStrings(ptrs, try ptrDump(al, &w.mem));
    }

    fn tip(w: *World) ![]u8 {
        return (try w.store().logTip(w.a())).?;
    }

    /// An arrival {request, base?, time}: `base` the bytes of the signed path before the route
    /// (K2-3; the host names it), omitted when 0.
    fn arrival(w: *World, rec: Value, base: usize) !Value {
        var m = cbor.MapBuilder.init(w.a());
        try m.put("request", rec);
        if (base > 0) try m.put("base", cbor.int(base));
        try m.put("time", try stamp(w.a(), w.n));
        w.n += 1;
        return m.value();
    }

    fn check(w: *World, rec: Value) !scheduler.Runtime.CheckOut {
        return w.rt.check(w.a(), try w.arrival(rec, 0));
    }

    fn checkAt(w: *World, rec: Value, base: usize) !scheduler.Runtime.CheckOut {
        return w.rt.check(w.a(), try w.arrival(rec, base));
    }

    fn commit(w: *World, ready: Value) !scheduler.Runtime.CommitOut {
        return w.rt.commit(w.a(), ready);
    }

    /// CHECK then COMMIT: the committed outcome (the test fails on a refusal).
    fn arrive(w: *World, rec: Value) !@FieldType(scheduler.Runtime.CommitOut, "committed") {
        return w.arriveAt(rec, 0);
    }

    fn arriveAt(w: *World, rec: Value, base: usize) !@FieldType(scheduler.Runtime.CommitOut, "committed") {
        const c = try w.checkAt(rec, base);
        if (c != .ready) {
            if (c == .refused) std.debug.print("refused: {d} {s}\n", .{ c.refused.status, c.refused.reason });
            return error.NotReady;
        }
        const out = try w.commit(c.ready);
        if (out != .committed) {
            if (out == .refused) std.debug.print("commit refused: {s}\n", .{out.refused.reason});
            if (out == .invalid) std.debug.print("commit invalid: {s}\n", .{out.invalid});
            return error.NotCommitted;
        }
        return out.committed;
    }

    /// WP-K4: an event arrival checked and committed (the test fails on a refusal).
    fn arriveEv(w: *World, arr: Value) !@FieldType(scheduler.Runtime.CommitOut, "committed") {
        const c = try w.rt.check(w.a(), arr);
        if (c != .ready) {
            if (c == .refused) std.debug.print("refused: {d} {s}\n", .{ c.refused.status, c.refused.reason });
            if (c == .invalid) std.debug.print("invalid: {s}\n", .{c.invalid});
            return error.NotReady;
        }
        const out = try w.commit(c.ready);
        if (out != .committed) {
            if (out == .refused) std.debug.print("commit refused: {s}\n", .{out.refused.reason});
            if (out == .invalid) std.debug.print("commit invalid: {s}\n", .{out.invalid});
            return error.NotCommitted;
        }
        return out.committed;
    }

    fn head(w: *World, name: []const u8) !?[]const u8 {
        return heads.latest(w.a(), w.store(), null, name);
    }

    /// Runtime stage B: the file at `path` as the kernel reads it (its `read`, through a kernel
    /// call of the test program's `readfile`, over the committed store); null: there is none.
    fn fileAt(w: *World, path: []const u8) !?[]const u8 {
        const a_ = w.a();
        var m = cbor.MapBuilder.init(a_);
        try m.put("path", cbor.string(path));
        const res = try w.rt.call(a_, w.prog, "readfile", try cbor.encode(a_, m.value()), null, 1_800_000_000_000);
        if (!res.ok) {
            std.debug.print("fileAt {s}: {s}\n", .{ path, res.err });
            return error.CallFailed;
        }
        const v = try cbor.decode(a_, res.result);
        if (Value.bytesOf(v.get("data"))) |d| return d;
        const e = Value.str(v.get("error")) orelse return error.CallFailed;
        if (std.mem.startsWith(u8, e, "not found")) return null;
        std.debug.print("fileAt {s}: {s}\n", .{ path, e });
        return error.CallFailed;
    }
};

/// The version of `source`'s `fact` the route took last (its latest `kernel/taken/…`: the `read`
/// block the commit step linked) and the entry that took it (that step's `in`); null: none taken.
fn takenOf(a: std.mem.Allocator, s: Store, source: []const u8, fact: []const u8, route: []const u8) !?struct { version: []const u8, entry: []const u8 } {
    const rows = try s.events(a, .{ .name = try logm.takenFactName(a, source, fact, route), .latest = true });
    if (rows.len == 0) return null;
    const read = (try s.get(a, rows[0].record)).?;
    for (try s.events(a, .{ .name = logm.STEP_FACT })) |r| if (r.version.tick == rows[0].version.tick)
        return .{ .version = Value.bytesOf(read.get("version")).?, .entry = Value.cidOf((try s.get(a, r.record)).?.get("in")).? };
    return error.NotFound;
}

/// The log's entries, in log order (from its tip back by `prev`).
fn logEntries(a: std.mem.Allocator, s: Store) ![]const []const u8 {
    var out = std.array_list.Managed([]const u8).init(a);
    var c: []const u8 = (try s.logTip(a)) orelse return &.{};
    while (true) {
        try out.append(c);
        c = Value.cidOf((try s.get(a, c)).?.get("prev")) orelse break;
    }
    std.mem.reverse([]const u8, out.items);
    return out.items;
}

/// How many entries the log holds (from its tip back by `prev`).
fn logLen(a: std.mem.Allocator, s: Store) !usize {
    var n: usize = 0;
    var c: []const u8 = (try s.logTip(a)) orelse return 0;
    while (true) {
        n += 1;
        const e = (try s.get(a, c)).?;
        c = Value.cidOf(e.get("prev")) orelse return n;
    }
}

/// The latest step ends "continue now": its processing (write 2) is due.
fn dueNow(a: std.mem.Allocator, s: Store) !bool {
    const l = (try s.latestStep(a)) orelse return false;
    return scheduler.Runtime.endKind((try s.get(a, l.cid)).?) == .now;
}

/// The latest step ran under the log's tip: no entry beyond it is left to commit and process.
fn expectCaughtUp(a: std.mem.Allocator, s: Store) !void {
    const l = (try s.latestStep(a)).?;
    const rec = (try s.get(a, l.cid)).?;
    try testing.expectEqualSlices(u8, (try s.logTip(a)).?, Value.cidOf(rec.get("in")).?);
}

/// A thread's latest step's record (its latest `kernel/thread/<it>`).
fn lastOf(s: Store, a: std.mem.Allocator, t: []const u8) !Value {
    return (try scheduler.Runtime.lastStepIn(a, s, t)).?.rec;
}

/// Every step of a thread, in order (its `kernel/thread/<it>` statements), commit steps included.
fn stepsOf(s: Store, a: std.mem.Allocator, t: []const u8) ![]Value {
    var out = std.array_list.Managed(Value).init(a);
    for (try s.events(a, .{ .name = try logm.threadFactName(a, t) })) |r| try out.append((try s.get(a, r.record)).?);
    return out.items;
}

/// A step's state as the end tells it: "finished" (done), "errored" (failed), "waiting" (any continue).
fn stateOf(rec: Value) []const u8 {
    return switch (scheduler.Runtime.endKind(rec)) {
        .done => "finished",
        .failed => "errored",
        else => "waiting",
    };
}

/// A step's end's done value or failed record, read by its link.
fn endOf(s: Store, a: std.mem.Allocator, rec: Value, which: []const u8) !Value {
    return (try s.get(a, Value.cidOf(rec.get("end").?.get(which)).?)).?;
}

/// A step's vars (its `vars` block's bytes), or null.
fn varsOf(s: Store, a: std.mem.Allocator, rec: Value) !?[]const u8 {
    const c = Value.cidOf(rec.get("vars")) orelse return null;
    return Value.bytesOf((try s.get(a, c)).?);
}

/// A thread's steps as its `kernel/thread/<it>` statements (each its tick and record CID), in order.
fn stepRows(s: Store, a: std.mem.Allocator, t: []const u8) ![]storem.EventRow {
    return s.events(a, .{ .name = try logm.threadFactName(a, t) });
}

/// One runner for every test (its module cache lives as long as the process, as a host's does).
var the_runner: ?*runner.Runner = null;
fn sharedRunner() !*runner.Runner {
    if (the_runner == null) the_runner = try runner.Runner.init(std.heap.page_allocator);
    return the_runner.?;
}

fn stamp(a: std.mem.Allocator, n: i64) !Value {
    return .{ .array = try a.dupe(Value, &.{ cbor.int(1_800_000_000 + n), cbor.int(0) }) };
}

fn row(a: std.mem.Allocator, fields: []const struct { []const u8, Value }) !Value {
    var m = cbor.MapBuilder.init(a);
    for (fields) |f| try m.put(f[0], f[1]);
    return m.value();
}

fn strs(a: std.mem.Allocator, xs: []const []const u8) !Value {
    const out = try a.alloc(Value, xs.len);
    for (xs, out) |x, *o| o.* = cbor.string(x);
    return .{ .array = out };
}

fn payload(a: std.mem.Allocator, path: []const u8, body: []const u8) !Value {
    var m = cbor.MapBuilder.init(a);
    try m.put("method", cbor.string("POST"));
    try m.put("path", cbor.string(path));
    try m.put("query", cbor.string(""));
    try m.put("headers", .{ .map = &.{} });
    try m.put("body", .{ .bytes = body });
    return m.value();
}

/// An unsigned request record (a content-proven arrival).
fn plain(a: std.mem.Allocator, path: []const u8, body: []const u8) !Value {
    var m = cbor.MapBuilder.init(a);
    try m.put("kind", cbor.string("request"));
    try m.put("payload", try payload(a, path, body));
    return m.value();
}

/// A request signed by `k` under the `signed` scheme (BRC-169's message signing over {sender,
/// recipient, nonce, payload}).
fn signedBy(a: std.mem.Allocator, k: Key, path: []const u8, body: []const u8, nonce: []const u8) !Value {
    return signedOver(a, k, try payload(a, path, body), nonce);
}

/// A request signed by `k` under the `signed` scheme over the payload `p` as it is.
fn signedOver(a: std.mem.Allocator, k: Key, p: Value, nonce: []const u8) !Value {
    const pre = try doorm.signedPreimage(a, &k.public, &kk().instance.public, nonce, p);
    const der = try k.signAnyone(a, logm.MESSAGE_PROTOCOL, logm.MESSAGE_KEY_ID, pre);
    var sig = cbor.MapBuilder.init(a);
    try sig.put("scheme", cbor.string("signed"));
    try sig.put("sender", .{ .bytes = try a.dupe(u8, &k.public) });
    try sig.put("recipient", .{ .bytes = &kk().instance.public });
    try sig.put("nonce", .{ .bytes = nonce });
    try sig.put("signature", .{ .bytes = der });
    var m = cbor.MapBuilder.init(a);
    try m.put("kind", cbor.string("request"));
    try m.put("payload", p);
    try m.put("signature", sig.value());
    return m.value();
}

/// A brc104 request from `k` as the host gathers it: x-bsv-auth-* into the signature. `good`: signed
/// by `k` as a stock client signs it (brc104Signed); else signed by `k` over other bytes (it does
/// not verify).
fn brc104By(a: std.mem.Allocator, k: Key, path: []const u8, your: []const u8, good: bool) !Value {
    var s = cbor.MapBuilder.init(a);
    try s.put("scheme", cbor.string("brc104"));
    try s.put("version", cbor.string("0.1"));
    try s.put("identityKey", .{ .bytes = try a.dupe(u8, &k.public) });
    try s.put("nonce", cbor.string("client-nonce"));
    try s.put("yourNonce", cbor.string(your));
    try s.put("requestId", cbor.string("BwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwc="));
    try s.put("signature", .{ .bytes = "" });
    var m = cbor.MapBuilder.init(a);
    try m.put("kind", cbor.string("request"));
    try m.put("payload", try payload(a, path, ""));
    try m.put("signature", s.value());
    return if (good) brc104Signed(a, m.value(), k) else brc104SignedOver(a, m.value(), k, "other bytes");
}

/// What a brc104 record's signature covers: BRC-104's request payload of the record's payload.
fn brc104Bytes(a: std.mem.Allocator, rec: Value) ![]u8 {
    const p = rec.get("payload").?;
    var rid: [32]u8 = undefined;
    try std.base64.standard.Decoder.decode(&rid, Value.str(rec.get("signature").?.get("requestId")).?);
    return authfetch.requestPayload(a, &rid, Value.str(p.get("method")).?, Value.str(p.get("path")).?, Value.str(p.get("query")).?, try authfetch.headerList(a, p.get("headers")), Value.bytesOf(p.get("body")) orelse "");
}

/// The record with its brc104 signature made by `k` over what it carries now, as a stock client
/// signs: `k`'s BRC-42 child toward the instance, [2, "auth message signature"], key ID "<nonce>
/// <yourNonce>" (the record's identityKey stays as it is: signing by another key forges it).
fn brc104Signed(a: std.mem.Allocator, rec: Value, k: Key) !Value {
    return brc104SignedOver(a, rec, k, try brc104Bytes(a, rec));
}

fn brc104SignedOver(a: std.mem.Allocator, rec: Value, k: Key, data: []const u8) !Value {
    const sig = rec.get("signature").?;
    const key_id = try std.fmt.allocPrint(a, "{s} {s}", .{ Value.str(sig.get("nonce")).?, Value.str(sig.get("yourNonce")).? });
    const der = try k.signFor(a, &kk().instance.public, authfetch.AUTH_PROTOCOL, key_id, data);
    return withSig(a, rec, "signature", .{ .bytes = der });
}

fn bodyOf(a: std.mem.Allocator, ans: ?scheduler.Answer) !Value {
    return cbor.decode(a, (ans orelse return error.NoAnswer).body);
}

const S = cbor.string;

/// The rows every test's instance starts with.
fn startRows(a: std.mem.Allocator) ![]const Value {
    const T = Value{ .bool = true };
    return a.dupe(Value, &.{
        try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/user") }, .{ "role", S("user") }, .{ "handler", S("next.main.handle") } }),
        try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/root") }, .{ "role", S("root") }, .{ "handler", S("next.main.handle") } }),
        try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/admin") }, .{ "role", S("next.admin") }, .{ "handler", S("next.main.handle") } }),
        try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/proven") }, .{ "role", S("anyone") }, .{ "checks", try strs(a, &.{"next.main.pass"}) }, .{ "handler", S("next.main.handle") } }),
        try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/refused") }, .{ "role", S("anyone") }, .{ "checks", try strs(a, &.{ "next.main.pass", "next.main.reject" }) }, .{ "handler", S("next.main.handle") } }),
        try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/passed") }, .{ "role", S("anyone") }, .{ "checks", try strs(a, &.{ "next.main.passa", "next.main.pass", "next.main.passb" }) }, .{ "handler", S("next.main.handle") } }),
        try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/spend") }, .{ "role", S("anyone") }, .{ "checks", try strs(a, &.{"next.main.unspent"}) }, .{ "handler", S("next.main.handle") } }),
        try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/vouched") }, .{ "role", S("anyone") }, .{ "checks", try strs(a, &.{"next.main.fakepass"}) }, .{ "handler", S("next.main.handle") } }),
        try row(a, &.{ .{ "kind", S("read") }, .{ "path", S("/read/") }, .{ "prefix", T }, .{ "role", S("anyone") }, .{ "handler", S("next.main.read") } }),
        try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/launch") }, .{ "role", S("user") }, .{ "handler", S("next.main.launch") } }),
        try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/launch-nowait") }, .{ "role", S("user") }, .{ "handler", S("next.main.launch") } }),
        try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/ping") }, .{ "role", S("user") }, .{ "handler", S("next.main.handle") } }),
        try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/pings") }, .{ "role", S("user") }, .{ "handler", S("next.main.handle") } }),
        try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/on") }, .{ "role", S("user") }, .{ "handler", S("next.main.on") } }),
        try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/on-nofn") }, .{ "role", S("user") }, .{ "handler", S("next.main.on") } }),
        try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/deadline") }, .{ "role", S("user") }, .{ "handler", S("next.main.deadline") } }),
        try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/emitkey") }, .{ "role", S("user") }, .{ "handler", S("next.main.emitkey") } }),
        try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/kernel/route") }, .{ "role", S("root") }, .{ "handler", S("kernel.route") } }),
        try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/kernel/grant") }, .{ "role", S("root") }, .{ "handler", S("kernel.grant") } }),
        try row(a, &.{ .{ "kind", S("event") }, .{ "name", S("next/ev") }, .{ "checks", try strs(a, &.{"next.main.pass"}) }, .{ "handler", S("next.main.event") } }),
    });
}

fn world(with_root: bool) !*World {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    return World.init(testing.allocator, try startRows(arena.allocator()), with_root);
}

/// Runtime stage B (objects): the start rows and the routes of the proof tests P1-P5 (test/call/next.zig).
fn objRows(a: std.mem.Allocator) ![]const Value {
    var rs = std.array_list.Managed(Value).init(a);
    try rs.appendSlice(try startRows(a));
    for ([_][]const u8{ "/same", "/req3", "/stateid", "/arrival" }) |path|
        try rs.append(try row(a, &.{ .{ "kind", S("request") }, .{ "path", S(path) }, .{ "role", S("user") }, .{ "handler", S("next.main.handle") } }));
    try rs.append(try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/keepid") }, .{ "role", S("user") }, .{ "handler", S("next.main.keepid") } }));
    return rs.items;
}

fn objWorld() !*World {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    return World.init(testing.allocator, try objRows(arena.allocator()), true);
}

// ---------------------------------------------------------------- the two request kinds

test "skein next: a signed request (signed scheme) is admitted, its sender the principal; the handler runs directly and answers" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    const before = try w.tip();
    const c = try w.arrive(try signedBy(a, kk().stranger, "/user", "hi", "n1"));
    try testing.expectEqualStrings("finished", c.state);
    try testing.expectEqual(@as(i128, 200), c.answer.?.status);
    const b = try bodyOf(a, c.answer);
    try testing.expectEqualSlices(u8, &kk().stranger.public, Value.bytesOf(b.get("caller")).?);
    try testing.expectEqualStrings("/user", Value.str(b.get("path")).?);
    // The entry: {request, door: {principal, scheme, row, checks}}, after the tip; `row` a link to
    // the row's block, the one its `kernel/route/…` statement links.
    const e = (try w.store().get(a, c.entry)).?;
    try testing.expect(logm.isLogEntry(e));
    try testing.expectEqualSlices(u8, before, Value.cidOf(e.get("prev")).?);
    const d = e.get("door").?;
    try testing.expectEqualSlices(u8, &kk().stranger.public, Value.bytesOf(d.get("principal")).?);
    try testing.expectEqualStrings("signed", Value.str(d.get("scheme")).?);
    const row_c = Value.cidOf(d.get("row")).?;
    try testing.expectEqualStrings("/user", Value.str((try w.store().get(a, row_c)).?.get("path")).?);
    const rn = try logm.routeFactName(a, dispatch.rowOf((try w.store().get(a, row_c)).?).?);
    try testing.expectEqualSlices(u8, row_c, (try w.store().events(a, .{ .name = rn, .latest = true }))[0].record);
    // A bad signature: refused, nothing written.
    const good = try signedBy(a, kk().stranger, "/user", "hi", "n2");
    var tm = cbor.MapBuilder.init(a);
    try tm.put("kind", S("request"));
    try tm.put("payload", try payload(a, "/user", "changed"));
    try tm.put("signature", good.get("signature").?);
    const tampered = tm.value();
    const r = try w.check(tampered);
    try testing.expect(r == .refused);
    try testing.expectEqual(@as(i128, 401), r.refused.status);
    try testing.expectEqualSlices(u8, c.entry, try w.tip());
}

test "skein next (WP-K7, item 98): a brc104 request — the signer derives the sender's key, the kernel checks the signature; any yourNonce text taken (the session is the host's)" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    const c = try w.arrive(try brc104By(a, kk().admin, "/admin", "server-nonce", true));
    try testing.expectEqualStrings("finished", c.state);
    const e = (try w.store().get(a, c.entry)).?;
    try testing.expectEqualStrings("brc104", Value.str(e.get("door").?.get("scheme")).?);
    try testing.expectEqualSlices(u8, &kk().admin.public, Value.bytesOf(e.get("door").?.get("principal")).?);
    try testing.expectEqual(@as(usize, 1), w.wallet.calls); // getPublicKey only
    try testing.expectEqualSlices(u8, &.{8}, w.wallet.sent());
    // A yourNonce no host ever made: ADMITTED when the signature verifies (the host's gate decides
    // whether a session is live; the kernel decides who sent it and what was signed).
    const made_up = try w.arrive(try brc104By(a, kk().admin, "/admin", "made-up-nonce", true));
    try testing.expectEqualStrings("finished", made_up.state);
    const tip = try w.tip();
    // A signature that does not verify: 401 (a fresh nonce pair: a bad copy of an admitted request is
    // its replay first, WP-K12).
    const r2 = try w.check(try brc104By(a, kk().admin, "/admin", "server-nonce-3", false));
    try testing.expect(r2 == .refused and r2.refused.status == 401);
    try testing.expectEqualSlices(u8, tip, try w.tip());
}

fn expectAuthFailed(r: scheduler.Runtime.CheckOut) !void {
    try testing.expect(r == .refused);
    try testing.expectEqual(@as(i128, 401), r.refused.status);
    try testing.expectEqualStrings("ERR_AUTH_FAILED", r.refused.code.?);
}

test "item 98: the kernel checks a brc104 signature itself — a wallet that would answer \"valid\" is never asked; a bad signature is 401" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    w.wallet.yes_to_verify = true;
    const tip = try w.tip();
    // The sender's own child key, over other bytes.
    try expectAuthFailed(try w.check(try brc104By(a, kk().admin, "/admin", "nonce-a", false)));
    // The right bytes, signed by another key's child: the record names admin, the stranger signed.
    try expectAuthFailed(try w.check(try brc104Signed(a, try brc104By(a, kk().admin, "/admin", "nonce-b", true), kk().stranger)));
    try testing.expectEqualSlices(u8, tip, try w.tip());
    // The wallet was asked for the sender's key, and nothing else.
    try testing.expectEqualSlices(u8, &.{ 8, 8 }, w.wallet.sent());
    // Signed as the client signs: admitted.
    const c = try w.arrive(try brc104By(a, kk().admin, "/admin", "nonce-c", true));
    try testing.expectEqualStrings("finished", c.state);
    try testing.expectEqualSlices(u8, &.{ 8, 8, 8 }, w.wallet.sent());
}

test "item 98: the one frame the kernel sends for a brc104 request is getPublicKey for the sender's child key (forSelf false); verifySignature is never sent" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    _ = try w.arrive(try brc104By(a, kk().admin, "/admin", "server-nonce", true));
    const want = try brc100.encode(a, brc100.derivePublicKey(.{ .security_level = 2, .name = authfetch.AUTH_PROTOCOL }, "client-nonce server-nonce", .{ .type_ = .other, .public_key = try curve.PublicKey.fromSec1(&kk().admin.public) }, false));
    try testing.expectEqualSlices(u8, want, w.wallet.last[0..w.wallet.last_len]);
    // 8, an empty originator, identityKey false, level 2, the protocol (22 bytes) …
    try testing.expectEqualSlices(u8, &.{ 8, 0, 0, 2, 22 }, want[0..5]);
    // … the client's key, privileged false, no reason, forSelf false, seekPermission false.
    try testing.expectEqualSlices(u8, &(kk().admin.public ++ [_]u8{ 0, 0xff, 0, 0 }), want[want.len - 37 ..]);
    // Refused, admitted at a base, signed by another: getPublicKey every time, nothing else.
    try expectAuthFailed(try w.check(try brc104By(a, kk().admin, "/admin", "server-nonce-x", false)));
    _ = try w.arriveAt(try brc104By(a, kk().admin, "/@t/admin", "server-nonce-y", true), 3);
    _ = try w.arrive(try brc104By(a, kk().stranger, "/user", "server-nonce-z", true));
    try testing.expectEqualSlices(u8, &.{ 8, 8, 8, 8 }, w.wallet.sent());
}

test "item 98: a brc104 signature is read as strict DER, the `signed` scheme's rule — excess zero padding or a trailing byte is 401, though a BER reader takes them" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    const good = try brc104By(a, kk().admin, "/admin", "server-nonce", true);
    const der = Value.bytesOf(good.get("signature").?.get("signature")).?;
    // 30 L 02 rl r 02 sl s → 30 L+1 02 rl+1 00 r 02 sl s: r with one zero byte too many.
    const rl = der[3];
    const padded = try std.mem.concat(a, u8, &.{ &.{ 0x30, der[1] + 1, 0x02, rl + 1, 0x00 }, der[4..] });
    const trailing = try std.mem.concat(a, u8, &.{ der, &.{0} });
    const tip = try w.tip();
    try expectAuthFailed(try w.check(try withSig(a, good, "signature", .{ .bytes = padded })));
    try expectAuthFailed(try w.check(try withSig(a, good, "signature", .{ .bytes = trailing })));
    try testing.expectEqualSlices(u8, tip, try w.tip());
    // The signature as the client made it: admitted.
    const c = try w.arrive(good);
    try testing.expectEqualStrings("finished", c.state);
}

test "skein next: a content-proven arrival — no signature, a row naming anyone and a check; (N6) a check's pass data naming a principal is data: no sender, no principal in the door; a signed request's sender stays the door's" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    const c = try w.arrive(try plain(a, "/proven", "beef"));
    try testing.expectEqualStrings("finished", c.state);
    const e = (try w.store().get(a, c.entry)).?;
    const d = e.get("door").?;
    try testing.expect(d.get("principal") == null);
    try testing.expectEqualStrings("next.main.pass", Value.str(d.get("checks").?.array[0]).?);
    // N6: a check passing {principal: <a key>} on an unsigned row: opaque data — the handler gets no
    // sender, the door names no principal; the pass data is the handler's `passed`.
    const v = try w.arrive(try plain(a, "/vouched", "x"));
    try testing.expectEqualStrings("finished", v.state);
    try testing.expect((try bodyOf(a, v.answer)).get("caller") == null);
    const vd = (try w.store().get(a, v.entry)).?.get("door").?;
    try testing.expect(vd.get("principal") == null);
    try testing.expectEqual(@as(usize, 33), Value.bytesOf(vd.get("passed").?.array[0].get("principal")).?.len);
    // A signed request at that row: the sender is the door's, whatever the check passed.
    const sv = try w.arrive(try signedBy(a, kk().stranger, "/vouched", "x", "n6"));
    try testing.expectEqualSlices(u8, &kk().stranger.public, Value.bytesOf((try bodyOf(a, sv.answer)).get("caller")).?);
    try testing.expectEqualSlices(u8, &kk().stranger.public, Value.bytesOf((try w.store().get(a, sv.entry)).?.get("door").?.get("principal")).?);
    // An unsigned request at a row needing a sender: 401.
    const r = try w.check(try plain(a, "/user", ""));
    try testing.expect(r == .refused and r.refused.status == 401);
}

test "skein next (K2-3): the host names where the route starts — brc104 over /@t/admin with base 3 matches /admin and verifies over the signed path; base 0 finds no row; a bad base is invalid; door.base recorded" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    const signed_at = try brc104By(a, kk().admin, "/@t/admin", "server-nonce", true);
    const c = try w.arriveAt(signed_at, 3);
    try testing.expectEqualStrings("finished", c.state);
    // The handler sees the route.
    try testing.expectEqualStrings("/admin", Value.str((try bodyOf(a, c.answer)).get("path")).?);
    const e = (try w.store().get(a, c.entry)).?;
    try testing.expectEqualStrings("/admin", Value.str((try w.store().get(a, Value.cidOf(e.get("door").?.get("row")).?)).?.get("path")).?);
    try testing.expectEqual(@as(i128, 3), Value.intOf(e.get("door").?.get("base")).?);
    // The record keeps the path as signed.
    try testing.expectEqualStrings("/@t/admin", Value.str((try w.store().get(a, Value.cidOf(e.get("request")).?)).?.get("payload").?.get("path")).?);
    // The signature is over the signed path: a request whose payload path differs does not verify.
    const bad = try w.check(try withSig(a, try brc104By(a, kk().admin, "/admin", "server-nonce", true), "signature", signed_at.get("signature").?.get("signature").?));
    try testing.expect(bad == .refused and bad.refused.status == 401);
    // Base 0 over /@t/admin: the route is the whole path — no row (the kernel strips nothing).
    const whole = try w.check(try plain(a, "/@t/admin", ""));
    try testing.expect(whole == .refused and whole.refused.status == 404);
    // A bad base is the host's defect: inside a segment, or past the end.
    const tip = try w.tip();
    try testing.expect((try w.checkAt(try brc104By(a, kk().admin, "/@t/admin", "server-nonce", true), 2)) == .invalid);
    try testing.expect((try w.checkAt(try brc104By(a, kk().admin, "/@t/admin", "server-nonce", true), 10)) == .invalid);
    try testing.expectEqualSlices(u8, tip, try w.tip());
    // Base 0, the bare route: matches; door.base omitted.
    const b0 = try w.arrive(try brc104By(a, kk().admin, "/admin", "server-nonce", true));
    try testing.expect((try w.store().get(a, b0.entry)).?.get("door").?.get("base") == null);
    // The whole path as the base (`/@t` and nothing after): the route "/".
    try testing.expect((try w.checkAt(try plain(a, "/@t", "x"), 3)) == .refused); // no row "/" here: 404, not invalid
    // A content-proven request follows the same rule; its check sees the route.
    const p = try w.arriveAt(try plain(a, "/@anything/proven", "x"), 10);
    try testing.expectEqualStrings("/proven", Value.str((try bodyOf(a, p.answer)).get("path")).?);
}

// ---------------------------------------------------------------- refusals, roles

test "skein next: a refusal writes nothing — no entry, no block the check put" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    const tip = try w.tip();
    const blocks = w.mem.blocks.count();
    const r = try w.check(try plain(a, "/refused", "x"));
    try testing.expect(r == .refused);
    try testing.expectEqual(@as(i128, 418), r.refused.status);
    try testing.expectEqualStrings("ERR_NO", r.refused.code.?);
    try testing.expectEqualSlices(u8, tip, try w.tip());
    try testing.expectEqual(blocks, w.mem.blocks.count());
    // No row for the path: 404, nothing written.
    const nf = try w.check(try plain(a, "/nowhere", ""));
    try testing.expect(nf == .refused and nf.refused.status == 404);
    try testing.expectEqual(blocks, w.mem.blocks.count());
}

test "skein next: the role gate on the row — anyone, user, root and <app>.<role>, no root bypass" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    // user: any proven sender.
    _ = try w.arrive(try signedBy(a, kk().stranger, "/user", "", "u1"));
    // root: its holders only.
    _ = try w.arrive(try signedBy(a, kk().root, "/root", "", "r1"));
    const r1 = try w.check(try signedBy(a, kk().stranger, "/root", "", "r2"));
    try testing.expect(r1 == .refused and r1.refused.status == 403);
    // <app>.<role>: its holders; root is just a role and does not pass it.
    _ = try w.arrive(try signedBy(a, kk().admin, "/admin", "", "a1"));
    const r2 = try w.check(try signedBy(a, kk().root, "/admin", "", "a2"));
    try testing.expect(r2 == .refused and r2.refused.status == 403);
    // anyone: no sender at all (its check proves it).
    _ = try w.arrive(try plain(a, "/proven", ""));
}

// ---------------------------------------------------------------- CHECK then COMMIT

/// Design 2b-2: COMMIT answered `again` of `kind`.
fn expectAgain(o: scheduler.Runtime.CommitOut, kind: scheduler.Runtime.Again) !void {
    if (o != .again) {
        std.debug.print("not again: {s}\n", .{@tagName(o)});
        if (o == .refused) std.debug.print("refused: {s}\n", .{o.refused.reason});
        return error.TestUnexpectedResult;
    }
    try testing.expectEqual(kind, o.again);
}

test "design 2b-2: READY names no head; a commit between a check and its COMMIT does not send it back — the kernel places the entry at the next slot (what the check read is the host's to note and the store's to read again: gohost/pool oneguard_test.go)" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    const p = try w.arrival(try plain(a, "/proven", "p"), 0);
    const cp = try w.rt.check(a, p);
    try testing.expect(cp == .ready);
    try testing.expect(cp.ready.get("head") == null);
    try testing.expect(cp.ready.get("snapshot") == null);
    const between = try w.arrive(try plain(a, "/proven", "between"));
    const o = try w.commit(cp.ready);
    try testing.expect(o == .committed);
    const e = (try w.store().get(a, o.committed.entry)).?;
    try testing.expectEqualSlices(u8, between.entry, Value.cidOf(e.get("prev")).?);
    try testing.expect(w.rt.failed == null);
}

test "N5: what each check of a row passes reaches the handler's `passed` in row order (null for a check passing null), in READY and in the door the same; a refusal after a pass passes nothing on" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    const want = [_]?[]const u8{ "a", null, "b" };
    const c = try w.check(try plain(a, "/passed", "x"));
    try testing.expect(c == .ready);
    const rp = c.ready.get("passed").?.array;
    try testing.expectEqual(@as(usize, 3), rp.len);
    const o = try w.commit(c.ready);
    try testing.expect(o == .committed);
    const door = (try w.store().get(a, o.committed.entry)).?.get("door").?;
    // The handler's own view, as it answered it.
    const hp = (try bodyOf(a, o.committed.answer)).get("passed").?.array;
    for ([_][]const Value{ rp, door.get("passed").?.array, hp }) |ps| {
        try testing.expectEqual(@as(usize, 3), ps.len);
        for (ps, want) |p, x| if (x) |s| try testing.expectEqualStrings(s, Value.str(p).?) else try testing.expect(p == .null);
    }
    // No pass data becomes a block or a principal.
    try testing.expect(door.get("blocks") == null);
    try testing.expect(door.get("principal") == null);
    // A row whose second check refuses: refused; nothing written.
    const tip = try w.tip();
    const r = try w.check(try plain(a, "/refused", "x"));
    try testing.expect(r == .refused and r.refused.status == 418);
    try testing.expectEqualSlices(u8, tip, try w.tip());
}

test "skein next: a read row answers from CHECK; nothing is written" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    const tip = try w.tip();
    const blocks = w.mem.blocks.count();
    const r = try w.check(try plain(a, "/read/x", ""));
    try testing.expect(r == .read);
    try testing.expectEqualStrings("/read/x", Value.str((try cbor.decode(a, r.read.answer.body)).get("read")).?);
    try testing.expectEqualSlices(u8, tip, try w.tip());
    try testing.expectEqual(blocks, w.mem.blocks.count());
}

test "skein next: an event checked and committed; its row's handler runs (the chain slice: every event arrival is a ping, its fact read by the kernel)" {
    var r = try ReadWorld.init();
    defer r.deinit();
    const w = r.w;
    const a = w.a();
    try follow(w, "chain", "chain/tip", "next/ev", "fe1");
    _ = try r.chain.putFact(a, "chain/tip", try be8(a, 1), try chainRec(a, "chain/tip", &.{.{ "height", cbor.int(7) }}));
    const c = try w.rt.check(a, try pingArrival(w, "next/ev", "chain", "chain/tip"));
    try testing.expect(c == .ready);
    const o = try w.commit(c.ready);
    try testing.expect(o == .committed);
    const e = (try w.store().get(a, o.committed.entry)).?;
    try testing.expectEqualStrings("next/ev", Value.str(e.get("name")).?);
    // The handler wrote the firing's record (dag-cbor) to next/event/v: the package the entry names.
    try testing.expectEqualSlices(u8, (try w.store().bytes(a, Value.cidOf(e.get("event")).?)).?, (try w.fileAt("next/event/v")).?);
    const pkg = (try w.store().get(a, Value.cidOf(e.get("event")).?)).?;
    try testing.expectEqual(@as(i128, 7), pkg.get("record").?.get("height").?.int);
    // An event with no row: refused, nothing written.
    try testing.expect((try w.rt.check(a, try pingArrival(w, "other", "chain", "chain/tip"))) == .refused);
}

// ---------------------------------------------------------------- replay

test "skein next: an identical signed request is refused (kernel/unique) at CHECK; one checked before the first committed is refused at COMMIT, by the same fact (409 duplicate-envelope), nothing written" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    const rec = try signedBy(a, kk().stranger, "/user", "once", "same");
    const early = try w.check(rec);
    try testing.expect(early == .ready);
    _ = try w.arrive(rec);
    const again = try w.check(rec);
    try testing.expect(again == .refused);
    try testing.expectEqual(@as(i128, 409), again.refused.status);
    const tip = try w.tip();
    const late = try w.commit(early.ready);
    try testing.expect(late == .refused);
    try testing.expectEqual(@as(i128, 409), late.refused.status);
    try testing.expectEqualStrings("duplicate-envelope", late.refused.code.?);
    try testing.expectEqualSlices(u8, tip, try w.tip());
}

test "kernel-app stage 1: the same unsigned request twice is one thread — the second copy, CHECKed after the first committed, answers {thread} at CHECK before its checks run, nothing written; a copy CHECKed before the first committed answers {thread} at COMMIT, nothing written; both are answered from the one thread" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    const rec = try plain(a, "/proven", "same");
    const early = try w.check(rec);
    try testing.expect(early == .ready);
    const first = try w.arrive(rec);
    try testing.expectEqualStrings("finished", first.state);
    const t = first.thread.?;
    const tip = try w.tip();
    const blocks = w.mem.blocks.count();
    // After: CHECK names the thread; no check runs (nothing of it is in the answer), nothing is written.
    const again = try w.check(rec);
    try testing.expect(again == .thread);
    try testing.expectEqualSlices(u8, t, again.thread);
    // Before: the READY made before the first committed — COMMIT names the thread, writes nothing.
    const late = try w.commit(early.ready);
    try testing.expect(late == .thread);
    try testing.expectEqualSlices(u8, t, late.thread);
    try testing.expectEqualSlices(u8, tip, try w.tip());
    try testing.expectEqual(blocks, w.mem.blocks.count());
    // One thread, one answer for both.
    const ans = try w.rt.answerOf(a, t);
    try testing.expectEqualStrings("finished", ans.state);
    try testing.expectEqualSlices(u8, first.answer.?.body, ans.answer.?.body);
    try testing.expectEqual(@as(usize, 2), (try stepRows(w.store(), a, t)).len);
    // Another body is another request: its own thread.
    const other = try w.arrive(try plain(a, "/proven", "other"));
    try testing.expect(!std.mem.eql(u8, t, other.thread.?));
    // The thread is the request's alone — its opening names what runs and the record as received.
    const o = (try w.store().get(a, t)).?;
    try testing.expectEqualSlices(u8, try cbor.cidOfValue(a, rec), Value.bytesOf(o.get("arrival").?.get("request")).?);
    try testing.expect(o.get("answers") == null and o.get("input") == null);
    try w.expectReplayAndRebuildSame();
}

test "kernel-app stage 1: a request's thread ID does not move when other steps land first — the same request on two kernels, one where other requests landed before it (another entry, another tick), is the same thread; the genesis's thread names the genesis record" {
    const w = try world(true);
    defer w.deinit();
    const v = try world(true);
    defer v.deinit();
    const a = w.a();
    _ = try v.arrive(try plain(a, "/proven", "first-1"));
    _ = try v.arrive(try plain(a, "/proven", "first-2"));
    const rec = try plain(a, "/proven", "moved");
    const cw = try w.arrive(rec);
    const cv = try v.arrive(rec);
    try testing.expect(!std.mem.eql(u8, cw.entry, cv.entry));
    try testing.expect((try stepRows(w.store(), a, cw.thread.?))[0].version.tick != (try stepRows(v.store(), a, cv.thread.?))[0].version.tick);
    try testing.expectEqualSlices(u8, cw.thread.?, cv.thread.?);
    // The genesis's thread: {kind, arrival: {genesis: <the genesis record>}}.
    const g = Value.cidOf((try w.store().get(a, (try logEntries(a, w.store()))[0])).?.get("genesis")).?;
    const gt = (try threadAt(w.store(), a, 1)).?;
    const go = (try w.store().get(a, gt)).?;
    try testing.expectEqual(@as(usize, 2), go.map.len);
    try testing.expectEqualSlices(u8, g, Value.cidOf(go.get("arrival").?.get("genesis")).?);
}

test "skein next: a replay of the log, and a rebuild of the index in place (R-c4), reproduce the same keys and pointers without a signer (P4: with stateId steps — a row's id, the request's id, the opening record's link in a later step)" {
    const w = try objWorld();
    defer w.deinit();
    const a = w.a();
    _ = try w.arrive(try brc104By(a, kk().admin, "/admin", "server-nonce", true));
    _ = try w.arrive(try signedBy(a, kk().stranger, "/user", "x", "r1"));
    _ = try w.arrive(try plain(a, "/passed", "raw"));
    _ = try w.arrive(try signedBy(a, kk().stranger, "/passed", "raw2", "r3"));
    _ = try w.arrive(try plain(a, "/spend", "s"));
    _ = try w.arriveAt(try plain(a, "/@t/proven", "based"), 3);
    _ = try w.arrive(try signedBy(a, kk().stranger, "/launch", "", "r2"));
    _ = try w.arrive(try signedBy(a, kk().stranger, "/same", "", "r4"));
    _ = try w.arrive(try signedBy(a, kk().stranger, "/req3", "", "r5"));
    const k = try w.arrive(try signedBy(a, kk().stranger, "/keepid", "", "r6"));
    try testing.expectEqualStrings("finished", k.state);
    try w.expectReplayAndRebuildSame();
}

test "R-c4: a rebuild cut off after its clear is finished by the next writer's first kick, one write per entry, without a signer" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    _ = try w.arrive(try brc104By(a, kk().admin, "/admin", "server-nonce", true));
    _ = try w.arrive(try signedBy(a, kk().stranger, "/user", "x", "e1"));
    _ = try w.arrive(try plain(a, "/passed", "raw"));
    _ = try w.arrive(try signedBy(a, kk().stranger, "/launch", "", "e2"));
    _ = try w.arrive(try signedBy(a, kk().stranger, "/ping", "", "e3"));
    const want = try keyDump(a, w.mem.backend());
    const calls = w.wallet.calls;
    var mem2 = Mem.init(testing.allocator);
    defer mem2.deinit();
    try w.replayInto(&mem2);
    try testing.expectEqualStrings(want, try keyDump(a, mem2.backend()));
    // Cut off after the clear: the keys hold the format alone; a writer's open finds the whole log
    // behind, and its first kick takes it, one write per entry.
    {
        const ix = try index.Index.init(testing.allocator, mem2.backend(), false);
        defer ix.deinit();
        _ = try ix.load();
        try ix.rebuildStart();
    }
    try testing.expect(!std.mem.eql(u8, want, try keyDump(a, mem2.backend())));
    var k = Kern{ .run = w.run };
    try testing.expect((try k.openWriter(mem2.backend(), .{ .ctx = w })) == null);
    try testing.expect((try k.ix.?.store().latestStep(a)) == null);
    k.rt().kick();
    try testing.expect(k.rt().failed == null);
    k.close();
    try testing.expectEqualStrings(want, try keyDump(a, mem2.backend()));
    try testing.expectEqual(calls, w.wallet.calls); // the signer was never asked
}

/// A world with a few entries, a READY made for one more, and then the rebuild's clear (index.zig
/// rebuildStart): the log is ahead of its steps (none).
fn clearedWorld(tag: []const u8) !struct { w: *World, ready: Value, entries: usize, commits: usize } {
    const w = try world(true);
    errdefer w.deinit();
    const a = w.a();
    _ = try w.arrive(try brc104By(a, kk().admin, "/admin", "server-nonce", true));
    _ = try w.arrive(try signedBy(a, kk().stranger, "/user", "x", try std.fmt.allocPrint(a, "{s}1", .{tag})));
    _ = try w.arrive(try plain(a, "/passed", "raw"));
    _ = try w.arrive(try signedBy(a, kk().stranger, "/launch", "", try std.fmt.allocPrint(a, "{s}2", .{tag})));
    const c = try w.rt.check(a, try w.arrival(try plain(a, "/passed", "late"), 0));
    const entries = try logLen(a, w.store());
    {
        const ix = try index.Index.init(testing.allocator, w.mem.backend(), false);
        defer ix.deinit();
        _ = try ix.load();
        try ix.rebuildStart();
    }
    return .{ .w = w, .ready = c.ready, .entries = entries, .commits = w.mem.commits };
}

test "stage S2 follow-up: a rebuild carried on by two writers — A's catch-up write loses the guard to B, which stopped midway (four entries caught up); A's COMMIT first finishes the rebuild, then appends; the keys equal a clean replay's and a rebuild's" {
    const x = try clearedWorld("rb");
    const w = x.w;
    defer w.deinit();
    const a = w.a();
    // A and B open at the same position: no step, the whole log behind.
    var ka = Kern{ .run = w.run };
    try testing.expect((try ka.openWriter(w.mem.backend(), Kern.writerPeers(w))) == null);
    var kb = Kern{ .run = w.run };
    try testing.expect((try kb.openWriter(w.mem.backend(), Kern.writerPeers(w))) == null);
    // B carries the rebuild on: four entries, each caught up in one write; its fifth write fails and
    // B stops.
    w.mem.refuse_after = w.mem.commits + 4;
    try testing.expectError(error.Disk, kb.rt().start());
    kb.close();
    try testing.expectEqual(x.commits + 4, w.mem.commits);
    try testing.expect(!(try dueNow(a, w.store())));
    // A (its position loaded before B's writes) COMMITs: its first catch-up write is refused by
    // the guard; it takes B's position in and goes on, every entry behind caught up, before its own
    // entry is appended.
    const lost0 = lostLines(w);
    const out = try ka.rt().commit(a, x.ready);
    try testing.expect(out == .committed);
    try testing.expect(lostLines(w) > lost0);
    try testing.expectEqual(x.entries + 1, try logLen(a, ka.store()));
    try expectCaughtUp(a, ka.store());
    try testing.expect(!(try dueNow(a, ka.store())));
    ka.close();
    try w.rt.store.reload();
    try expectStepInvariant(a, w.store());
    try w.expectReplayAndRebuildSame();
}

test "stage S2 follow-up: a COMMIT on a writer whose log is ahead of its steps appends nothing before they are caught up — a stopped writer (its kick runs nothing) fails error.Due, nothing written; a running one commits and processes every entry behind first, its own entry's commit step after all of theirs" {
    const x = try clearedWorld("ah");
    const w = x.w;
    defer w.deinit();
    const a = w.a();
    {
        var k = Kern{ .run = w.run };
        try testing.expect((try k.openWriter(w.mem.backend(), Kern.writerPeers(w))) == null);
        defer k.close();
        k.rt().stop();
        const out = try k.rt().commit(a, x.ready);
        try testing.expect(out == .failed and out.failed.err == error.Due and out.failed.entry == null);
        try testing.expectEqual(x.commits, w.mem.commits);
        try testing.expectEqual(x.entries, try logLen(a, k.store()));
        try testing.expect((try k.store().latestStep(a)) == null);
    }
    var k = Kern{ .run = w.run };
    try testing.expect((try k.openWriter(w.mem.backend(), Kern.writerPeers(w))) == null);
    defer k.close();
    const out = try k.rt().commit(a, x.ready);
    try testing.expect(out == .committed);
    const s = k.store();
    // Every entry behind has its steps (its commit step and its processing, one write) before the new entry's
    // first step (its commit step).
    var seen = std.StringHashMap(void).init(a);
    var reached = false;
    for (try s.events(a, .{ .name = logm.STEP_FACT })) |r| {
        const in = Value.cidOf((try s.get(a, r.record)).?.get("in")).?;
        if (std.mem.eql(u8, in, out.committed.entry)) {
            reached = true;
            break;
        }
        try seen.put(in, {});
    }
    try testing.expect(reached);
    try testing.expectEqual(x.entries, seen.count());
    try expectCaughtUp(a, s);
    try expectStepInvariant(a, s);
}

test "plan-host-events 11: a rebuild cut off after each of its writes in turn (the clear, entry 0, …, the tip) and finished by the next writer's first kick — every write of both runs is a replay, none ordinary; the keys equal a clean replay's" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    _ = try w.arrive(try brc104By(a, kk().admin, "/admin", "server-nonce", true));
    _ = try w.arrive(try signedBy(a, kk().stranger, "/user", "x", "cut1"));
    _ = try w.arrive(try plain(a, "/passed", "raw"));
    _ = try w.arrive(try signedBy(a, kk().stranger, "/launch", "", "cut2"));
    const want = try keyDump(a, w.mem.backend());
    const entries = try logLen(a, w.store());
    const calls = w.wallet.calls;
    var cut: usize = 0;
    while (cut <= entries) : (cut += 1) {
        var mem2 = Mem.init(testing.allocator);
        defer mem2.deinit();
        try w.replayInto(&mem2);
        try testing.expectEqualStrings(want, try keyDump(a, mem2.backend()));
        const commits = mem2.commits;
        const replays = mem2.replays;
        const ordinary = mem2.ordinary_last;
        // The first writer's rebuild: the clear, then `cut` entries land; its next write fails.
        {
            var k = Kern{ .run = w.run };
            try testing.expect((try k.openWriter(mem2.backend(), .{ .ctx = w })) == null);
            defer k.close();
            mem2.refuse_after = commits + cut + 1;
            if (cut < entries) try testing.expectError(error.Disk, session.rebuild(k.s.?)) else try session.rebuild(k.s.?);
            mem2.refuse_after = null;
        }
        try testing.expectEqual(commits + cut + 1, mem2.commits);
        // The next writer carries it on: its first kick.
        {
            var k = Kern{ .run = w.run };
            try testing.expect((try k.openWriter(mem2.backend(), .{ .ctx = w })) == null);
            defer k.close();
            k.rt().kick();
            try testing.expect(k.rt().failed == null);
            try expectCaughtUp(a, k.store());
            try testing.expect(!(try dueNow(a, k.store())));
        }
        try testing.expectEqual(entries + 1, mem2.commits - commits);
        try testing.expectEqual(entries + 1, mem2.replays - replays);
        try testing.expectEqual(ordinary, mem2.ordinary_last);
        try testing.expectEqualStrings(want, try keyDump(a, mem2.backend()));
    }
    try testing.expectEqual(calls, w.wallet.calls); // the signer was never asked
}

test "plan-host-events 11: a rebuild on a writer holding an entry saved and not yet processed (its write 2 cut off) processes it first, in an ordinary write, then clears; every write after that is a replay" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    _ = try w.arrive(try plain(a, "/passed", "raw"));
    const c = try w.rt.check(a, try w.arrival(try plain(a, "/passed", "due"), 0));
    w.mem.refuse_processing = error.Disk;
    try testing.expect((try w.commit(c.ready)) == .failed);
    try testing.expect(try dueNow(a, w.store()));
    const entries = try logLen(a, w.store());
    const commits = w.mem.commits;
    const replays = w.mem.replays;
    var k = Kern{ .run = w.run };
    try testing.expect((try k.openWriter(w.mem.backend(), Kern.writerPeers(w))) == null);
    defer k.close();
    try session.rebuild(k.s.?);
    // The processing (ordinary, the first write), the clear, one write per entry.
    try testing.expectEqual(entries + 2, w.mem.commits - commits);
    try testing.expectEqual(commits + 1, w.mem.ordinary_last);
    try testing.expectEqual(entries + 1, w.mem.replays - replays);
    try expectCaughtUp(a, k.store());
    try testing.expect(!(try dueNow(a, k.store())));
}

/// The lines saying a write was refused by the one guard (a condition lost: another writer stepped
/// first).
fn lostLines(w: *World) usize {
    var n: usize = 0;
    for (w.lines.items) |l| if (std.mem.indexOf(u8, l, "condition of the write lost") != null) {
        n += 1;
    };
    return n;
}

test "plan-host-events 11: a rebuild marks every one of its writes a replay — the clearing write and one per entry (its commit step and its processing together); no ordinary write, before it or after it, is marked" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    _ = try w.arrive(try brc104By(a, kk().admin, "/admin", "server-nonce", true));
    _ = try w.arrive(try signedBy(a, kk().stranger, "/user", "x", "m1"));
    _ = try w.arrive(try plain(a, "/passed", "raw"));
    _ = try w.arrive(try signedBy(a, kk().stranger, "/launch", "", "m2"));
    try testing.expect(w.mem.commits > 0);
    try testing.expectEqual(@as(usize, 0), w.mem.replays);
    const entries = try logLen(a, w.store());
    const commits = w.mem.commits;
    try w.rebuild();
    try testing.expectEqual(entries + 1, w.mem.commits - commits);
    try testing.expectEqual(entries + 1, w.mem.replays);
    _ = try w.arrive(try plain(a, "/passed", "after"));
    try testing.expect(w.mem.commits - commits > entries + 1);
    try testing.expectEqual(entries + 1, w.mem.replays);
}

test "plan-host-events 11: a rebuild cut off after its clear and finished by the next writer's start marks each of its writes a replay; so does a log copied entry by entry into a fresh store (each entry caught up: its commit step and its processing, one write)" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    _ = try w.arrive(try brc104By(a, kk().admin, "/admin", "server-nonce", true));
    _ = try w.arrive(try signedBy(a, kk().stranger, "/user", "x", "m3"));
    _ = try w.arrive(try plain(a, "/passed", "raw"));
    _ = try w.arrive(try signedBy(a, kk().stranger, "/launch", "", "m4"));
    const want = try keyDump(a, w.mem.backend());
    const entries = try logLen(a, w.store());
    var mem2 = Mem.init(testing.allocator);
    defer mem2.deinit();
    try w.replayInto(&mem2);
    try testing.expectEqual(entries, mem2.replays);
    mem2.replays = 0;
    {
        const ix = try index.Index.init(testing.allocator, mem2.backend(), false);
        defer ix.deinit();
        _ = try ix.load();
        try ix.rebuildStart();
    }
    try testing.expectEqual(@as(usize, 1), mem2.replays);
    const commits = mem2.commits;
    var k = Kern{ .run = w.run };
    try testing.expect((try k.openWriter(mem2.backend(), .{ .ctx = w })) == null);
    try testing.expect((try k.ix.?.store().latestStep(a)) == null);
    try k.rt().start();
    try testing.expectEqual(entries, mem2.commits - commits);
    try testing.expectEqual(entries + 1, mem2.replays);
    k.rt().kick();
    try testing.expect(k.rt().failed == null);
    k.close();
    try testing.expectEqual(entries + 1, mem2.replays);
    try testing.expectEqualStrings(want, try keyDump(a, mem2.backend()));
}

test "plan-host-events 11: an entry saved and processed only after a restart (its write 2 cut off) is no replay — the start's kick processes it in an ordinary write, unmarked" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    _ = try w.arrive(try plain(a, "/passed", "raw"));
    const c = try w.rt.check(a, try w.arrival(try plain(a, "/passed", "cut"), 0));
    w.mem.refuse_processing = error.Disk;
    try testing.expect((try w.commit(c.ready)) == .failed);
    // Write 1 landed (the entry, its commit step): its processing is due.
    try testing.expect(try dueNow(a, w.store()));
    const commits = w.mem.commits;
    {
        var k = Kern{ .run = w.run };
        try testing.expect((try k.openWriter(w.mem.backend(), Kern.writerPeers(w))) == null);
        defer k.close();
        try expectCaughtUp(a, k.ix.?.store());
        try k.rt().start();
        k.rt().kick();
        try testing.expect(k.rt().failed == null);
        try testing.expect(!(try dueNow(a, k.ix.?.store())));
    }
    try testing.expect(w.mem.commits > commits);
    try testing.expectEqual(@as(usize, 0), w.mem.replays);
}

// ---------------------------------------------------------------- kernel operations, claim

test "skein next: kernel operations return data — done, or refused at CHECK with the reason, nothing written" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    var body = cbor.MapBuilder.init(a);
    try body.put("op", S("add"));
    try body.put("row", try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/added") }, .{ "role", S("user") }, .{ "handler", S("next.main.handle") } }));
    const c = try w.arrive(try signedBy(a, kk().root, "/kernel/route", try cbor.encode(a, body.value()), "k1"));
    try testing.expectEqualStrings("finished", c.state);
    try testing.expectEqual(@as(i128, 200), c.answer.?.status);
    const done = (try bodyOf(a, c.answer)).get("done").?;
    try testing.expect(done.get("changed").?.bool);
    // The row is there: a request to it is checked.
    try testing.expect((try w.check(try signedBy(a, kk().stranger, "/added", "", "k2"))) == .ready);
    // Refused at CHECK with the reason (400 ERR_KERNEL_OP): no entry, nothing done (K2-2).
    var bad = cbor.MapBuilder.init(a);
    try bad.put("op", S("add"));
    try bad.put("role", S("user"));
    try bad.put("principal", .{ .bytes = &kk().stranger.public });
    const tip = try w.tip();
    const r = try w.check(try signedBy(a, kk().root, "/kernel/grant", try cbor.encode(a, bad.value()), "k3"));
    try testing.expect(r == .refused);
    try testing.expectEqual(@as(i128, 400), r.refused.status);
    try testing.expectEqualStrings("ERR_KERNEL_OP", r.refused.code.?);
    try testing.expect(std.mem.indexOf(u8, r.refused.reason, "role") != null);
    try testing.expectEqualSlices(u8, tip, try w.tip());
}

test "fuel stage: the genesis declares the kernel's fuel compiler; root re-declares it (kernel.fuel), stated only when it changes; a body without bytes refused at CHECK; a fuel row not gated by root is no row" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const al = arena.allocator();
    var rs = std.array_list.Managed(Value).init(al);
    try rs.appendSlice(try startRows(al));
    try rs.append(try row(al, &.{ .{ "kind", S("request") }, .{ "path", S("/kernel/fuel") }, .{ "role", S("root") }, .{ "handler", S("kernel.fuel") } }));
    const w = try World.init(testing.allocator, rs.items, true);
    defer w.deinit();
    const a = w.a();
    // The first step declared the kernel's own compiler: its build-time name, a raw CID.
    try testing.expectEqualSlices(u8, fuel_compiler.cid, (try scheduler.Runtime.fuelCompiler(a, w.store(), null)).?);
    try testing.expectEqual(@as(usize, 36), fuel_compiler.cid.len);
    try testing.expectEqualSlices(u8, "\x01\x55\x12\x20", fuel_compiler.cid[0..4]);
    // Root re-declares: stated, the newest names it.
    const other = fuel_compiler.cid[0 .. fuel_compiler.cid.len - 1] ++ [_]u8{fuel_compiler.cid[fuel_compiler.cid.len - 1] ^ 1};
    var body = cbor.MapBuilder.init(a);
    try body.put("compiler", .{ .bytes = other });
    const mark = try w.mark();
    const c = try w.arrive(try signedBy(a, kk().root, "/kernel/fuel", try cbor.encode(a, body.value()), "f1"));
    try testing.expectEqualStrings("finished", c.state);
    const done = (try bodyOf(a, c.answer)).get("done").?;
    try testing.expect(done.get("changed").?.bool);
    try testing.expectEqualSlices(u8, other, Value.bytesOf(done.get("compiler")).?);
    try testing.expectEqualSlices(u8, other, (try scheduler.Runtime.fuelCompiler(a, w.store(), null)).?);
    var fuel_rows: usize = 0;
    for (try w.stated(mark)) |r| if (std.mem.eql(u8, r.name, logm.FUEL_FACT)) {
        fuel_rows += 1;
    };
    try testing.expectEqual(@as(usize, 1), fuel_rows);
    // The same again: no change, nothing stated.
    const mark2 = try w.mark();
    const c2 = try w.arrive(try signedBy(a, kk().root, "/kernel/fuel", try cbor.encode(a, body.value()), "f2"));
    try testing.expect(!(try bodyOf(a, c2.answer)).get("done").?.get("changed").?.bool);
    for (try w.stated(mark2)) |r| try testing.expect(!std.mem.eql(u8, r.name, logm.FUEL_FACT));
    // A body whose compiler is not bytes: refused at CHECK, nothing written.
    var bad = cbor.MapBuilder.init(a);
    try bad.put("compiler", S("skein-fuel"));
    const tip = try w.tip();
    const r = try w.check(try signedBy(a, kk().root, "/kernel/fuel", try cbor.encode(a, bad.value()), "f3"));
    try testing.expect(r == .refused);
    try testing.expectEqual(@as(i128, 400), r.refused.status);
    try testing.expect(std.mem.indexOf(u8, r.refused.reason, "want {compiler") != null);
    try testing.expectEqualSlices(u8, tip, try w.tip());
    // A fuel row for anyone but root is no row.
    const user_row = try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/f") }, .{ "role", S("user") }, .{ "handler", S("kernel.fuel") } });
    try testing.expectEqualStrings("role: kernel.fuel is gated by root", (try dispatch.problem(a, user_row)).?);
}

test "skein next (K2-2): a kernel operation refused on the state at COMMIT — nothing written; objects whose root is nowhere refused at CHECK, nothing stored" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const al = arena.allocator();
    var rs = std.array_list.Managed(Value).init(al);
    try rs.appendSlice(try startRows(al));
    try rs.append(try row(al, &.{ .{ "kind", S("request") }, .{ "path", S("/claim") }, .{ "role", S("user") }, .{ "handler", S("kernel.claim") } }));
    try rs.append(try row(al, &.{ .{ "kind", S("request") }, .{ "path", S("/claim2") }, .{ "role", S("user") }, .{ "handler", S("kernel.claim") } }));
    const w = try World.init(testing.allocator, rs.items, false);
    defer w.deinit();
    const a = w.a();
    // A second claim after the first landed: refused at CHECK with the reason (400 ERR_KERNEL_OP).
    // (Two claims checked together: the second's commit loses its read of the grants — the host's
    // and the store's, gohost/pool oneguard_test.go.)
    const ar2 = try w.arrival(try signedBy(a, kk().admin, "/claim2", "", "cc2"), 0);
    try testing.expect((try w.rt.check(a, ar2)) == .ready);
    _ = try w.arrive(try signedBy(a, kk().stranger, "/claim", "", "cc1"));
    const o = try w.rt.check(a, ar2);
    try testing.expect(o == .refused);
    try testing.expectEqual(@as(i128, 400), o.refused.status);
    try testing.expectEqualStrings("ERR_KERNEL_OP", o.refused.code.?);
    try testing.expect(std.mem.indexOf(u8, o.refused.reason, "root is held") != null);
    try testing.expect(!try grants.holds(a, w.store(), null, grants.ROOT, &kk().admin.public));
    // objects with a root neither among its records nor in the store: refused at CHECK, its records NOT stored.
    var rs2 = std.array_list.Managed(Value).init(al);
    try rs2.appendSlice(try startRows(al));
    try rs2.append(try row(al, &.{ .{ "kind", S("request") }, .{ "path", S("/kernel/objects") }, .{ "role", S("root") }, .{ "handler", S("kernel.objects") } }));
    const w2 = try World.init(testing.allocator, rs2.items, true);
    defer w2.deinit();
    const blk = try cbor.block(a, S("an object"));
    const nowhere = try cbor.block(a, S("nowhere"));
    var rec = cbor.MapBuilder.init(a);
    try rec.put("cid", cbor.cidv(blk.cid));
    try rec.put("bytes", .{ .bytes = blk.bytes });
    var ob = cbor.MapBuilder.init(a);
    try ob.put("records", .{ .array = try a.dupe(Value, &.{rec.value()}) });
    try ob.put("root", cbor.cidv(nowhere.cid));
    const blocks = w2.mem.blocks.count();
    const tip2 = try w2.tip();
    const r = try w2.check(try signedBy(a, kk().root, "/kernel/objects", try cbor.encode(a, ob.value()), "ob1"));
    try testing.expect(r == .refused);
    try testing.expectEqualStrings("ERR_KERNEL_OP", r.refused.code.?);
    try testing.expectEqual(blocks, w2.mem.blocks.count());
    try testing.expect(!(try w2.store().has(blk.cid)));
    try testing.expectEqualSlices(u8, tip2, try w2.tip());
    // Its root among its records: admitted, stored, main set.
    var ob2 = cbor.MapBuilder.init(a);
    try ob2.put("records", .{ .array = try a.dupe(Value, &.{rec.value()}) });
    try ob2.put("root", cbor.cidv(blk.cid));
    const ok = try w2.arrive(try signedBy(a, kk().root, "/kernel/objects", try cbor.encode(a, ob2.value()), "ob2"));
    try testing.expectEqual(@as(i128, 200), ok.answer.?.status);
    try testing.expect(try w2.store().has(blk.cid));
    try testing.expectEqualSlices(u8, blk.cid, (try w2.head("main")).?);
}

test "skein next: claim — root to the claimant's key and the claim row removed, in one step" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const al = arena.allocator();
    var rs = std.array_list.Managed(Value).init(al);
    try rs.appendSlice(try startRows(al));
    const claim_row = try row(al, &.{ .{ "kind", S("request") }, .{ "path", S("/claim") }, .{ "role", S("user") }, .{ "handler", S("kernel.claim") } });
    try rs.append(claim_row);
    const w = try World.init(testing.allocator, rs.items, false);
    defer w.deinit();
    const a = w.a();
    try testing.expect(!try grants.hasRoot(a, w.store(), null));
    const c = try w.arrive(try signedBy(a, kk().stranger, "/claim", "", "c1"));
    try testing.expectEqualSlices(u8, &kk().stranger.public, Value.bytesOf((try bodyOf(a, c.answer)).get("done").?.get("root")).?);
    try testing.expect(try grants.holds(a, w.store(), null, grants.ROOT, &kk().stranger.public));
    // Stage S4: the claim's step stated `kernel/grant/root/<the claimant, hex>` {held: true}, then
    // `kernel/claim` → the claim's entry — and moved no head `claim`; stage S5: then its row's
    // removal, {removed: <the row>}.
    const last = (try scheduler.Runtime.lastStepIn(a, w.store(), c.thread.?)).?;
    const st = last.rec.get("stated").?.array;
    try testing.expectEqual(@as(usize, 3), st.len);
    try testing.expectEqualStrings(try logm.routeFactName(a, dispatch.rowOf(claim_row).?), logm.itemOf(st[2]).?.name);
    const removed = (try w.store().get(a, logm.itemOf(st[2]).?.value)).?;
    try testing.expectEqualSlices(u8, try cbor.cidOfValue(a, claim_row), Value.cidOf(removed.get("removed")).?);
    const gname = try logm.grantFactName(a, grants.ROOT, &kk().stranger.public);
    try testing.expectEqualStrings(gname, logm.itemOf(st[0]).?.name);
    try testing.expectEqual(true, (try w.store().get(a, logm.itemOf(st[0]).?.value)).?.get("held").?.bool);
    try testing.expectEqualStrings(logm.CLAIM_FACT, logm.itemOf(st[1]).?.name);
    try testing.expectEqualSlices(u8, c.entry, logm.itemOf(st[1]).?.value);
    const cl = try w.store().events(a, .{ .name = logm.CLAIM_FACT, .latest = true });
    try testing.expectEqual(@as(usize, 1), cl.len);
    try testing.expectEqualSlices(u8, c.entry, cl[0].record);
    try testing.expect((try w.head("claim")) == null);
    try testing.expect((try w.head("grants")) == null);
    // The row is gone: a second claim finds none.
    const again = try w.check(try signedBy(a, kk().root, "/claim", "", "c2"));
    try testing.expect(again == .refused and again.refused.status == 404);
    // The claimant holds root: a root row passes it.
    _ = try w.arrive(try signedBy(a, kk().stranger, "/root", "", "c3"));
}

test "stage S4: a grant is a fact its kernel step states — {held}, only when it changes (`changed`), roles, calls and services alike" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    const Grant = struct {
        fn send(ww: *World, body: Value, nonce: []const u8) !struct { changed: bool, stated: []const Value } {
            const al = ww.a();
            const c = try ww.arrive(try signedBy(al, kk().root, "/kernel/grant", try cbor.encode(al, body), nonce));
            try testing.expectEqualStrings("finished", c.state);
            const last = (try scheduler.Runtime.lastStepIn(al, ww.store(), c.thread.?)).?;
            return .{ .changed = (try bodyOf(al, c.answer)).get("done").?.get("changed").?.bool, .stated = last.rec.get("stated").?.array };
        }
        fn role(al: std.mem.Allocator, op: []const u8) !Value {
            var m = cbor.MapBuilder.init(al);
            try m.put("op", S(op));
            try m.put("role", S("next.admin"));
            try m.put("principal", .{ .bytes = &kk().stranger.public });
            return m.value();
        }
    };
    const name = try logm.grantFactName(a, "next.admin", &kk().stranger.public);
    try testing.expect(!try grants.holds(a, w.store(), null, "next.admin", &kk().stranger.public));
    // Added: one statement {held: true}; the role's row passes the key.
    const g1 = try Grant.send(w, try Grant.role(a, "add"), "g1");
    try testing.expect(g1.changed);
    try testing.expectEqual(@as(usize, 1), g1.stated.len);
    try testing.expectEqualStrings(name, logm.itemOf(g1.stated[0]).?.name);
    const held = (try w.store().get(a, logm.itemOf(g1.stated[0]).?.value)).?;
    try testing.expectEqual(@as(usize, 1), held.map.len);
    try testing.expectEqual(true, held.get("held").?.bool);
    try testing.expect(try grants.holds(a, w.store(), null, "next.admin", &kk().stranger.public));
    _ = try w.arrive(try signedBy(a, kk().stranger, "/admin", "", "g1a"));
    // Added again: no change, nothing stated.
    const g2 = try Grant.send(w, try Grant.role(a, "add"), "g2");
    try testing.expect(!g2.changed);
    try testing.expectEqual(@as(usize, 0), g2.stated.len);
    // Removed: {held: false}; the row refuses the key.
    const g3 = try Grant.send(w, try Grant.role(a, "remove"), "g3");
    try testing.expect(g3.changed);
    try testing.expectEqual(false, (try w.store().get(a, logm.itemOf(g3.stated[0]).?.value)).?.get("held").?.bool);
    try testing.expect(!try grants.holds(a, w.store(), null, "next.admin", &kk().stranger.public));
    try testing.expect((try w.check(try signedBy(a, kk().stranger, "/admin", "", "g3a"))) == .refused);
    try testing.expectEqual(@as(usize, 2), (try w.store().events(a, .{ .name = name })).len);
    // A call permission: its name hex; "*" any name.
    var cl = cbor.MapBuilder.init(a);
    try cl.put("caller", S("next"));
    try cl.put("callee", S("other"));
    try cl.put("name", S("1/x y"));
    var cb = cbor.MapBuilder.init(a);
    try cb.put("op", S("add"));
    try cb.put("calls", cl.value());
    const g4 = try Grant.send(w, cb.value(), "g4");
    try testing.expect(g4.changed);
    try testing.expectEqualStrings("kernel/call/next/other/312f782079", logm.itemOf(g4.stated[0]).?.name);
    try testing.expect(try grants.mayCall(a, w.store(), null, "next", "other", "1/x y"));
    try testing.expect(!try grants.mayCall(a, w.store(), null, "next", "other", "1/x"));
    // A kernel service.
    var sv = cbor.MapBuilder.init(a);
    try sv.put("caller", S("next"));
    try sv.put("service", S("signer"));
    var sb = cbor.MapBuilder.init(a);
    try sb.put("op", S("add"));
    try sb.put("service", sv.value());
    const g5 = try Grant.send(w, sb.value(), "g5");
    try testing.expect(g5.changed);
    try testing.expectEqualStrings("kernel/service/next/signer", logm.itemOf(g5.stated[0]).?.name);
    try testing.expect(try grants.holdsService(a, w.store(), null, "next", "signer"));
    // No grants record and no head `grants`.
    try testing.expect((try w.head("grants")) == null);
}

test "stage S4: the genesis's step states its grants (role order, keys as listed); no head `grants`" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    const first = (try w.store().firstStep(a)).?;
    const t = Value.cidOf((try w.store().get(a, first)).?.get("thread")).?;
    const last = (try scheduler.Runtime.lastStepIn(a, w.store(), t)).?;
    try testing.expectEqualStrings("kernel.genesis", Value.str(last.rec.get("method")).?);
    const st = last.rec.get("stated").?.array;
    // Its grants, then (stage S5) its routes, then (heads as facts) its image's installed app:
    // `kernel/head/next/app` → the app record (this genesis has no system tree), then (the fuel stage)
    // the fuel compiler the kernel declares.
    try testing.expectEqual(2 + (try startRows(a)).len + 2, st.len);
    try testing.expectEqualStrings("kernel/head/next/app", logm.itemOf(st[st.len - 2]).?.name);
    try testing.expectEqualSlices(u8, (try w.head("next/app")).?, logm.itemOf(st[st.len - 2]).?.value);
    try testing.expectEqualStrings(logm.FUEL_FACT, logm.itemOf(st[st.len - 1]).?.name);
    try testing.expectEqualStrings(try logm.grantFactName(a, "root", &kk().root.public), logm.itemOf(st[0]).?.name);
    try testing.expectEqualStrings(try logm.grantFactName(a, "next.admin", &kk().admin.public), logm.itemOf(st[1]).?.name);
    try testing.expect(try grants.hasRoot(a, w.store(), null));
    try testing.expect((try w.head("grants")) == null);
}

test "stage S4 (F): a genesis whose tree, or a head's record, is not in the store ends failed — no route row, no head moved, nothing stated" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    for ([_]World.Absent{ .tree, .head }) |absent| {
        const w = try World.initExtra(testing.allocator, try startRows(arena.allocator()), true, &.{}, null, .{ .absent = absent });
        defer w.deinit();
        const a = w.a();
        const first = (try w.store().firstStep(a)).?;
        const t = Value.cidOf((try w.store().get(a, first)).?.get("thread")).?;
        const last = (try scheduler.Runtime.lastStepIn(a, w.store(), t)).?;
        try testing.expectEqualStrings("kernel.genesis", Value.str(last.rec.get("method")).?);
        try testing.expectEqual(scheduler.Runtime.EndKind.failed, scheduler.Runtime.endKind(last.rec));
        try testing.expectEqual(@as(usize, 0), last.rec.get("stated").?.array.len);
        try testing.expectEqual(@as(usize, 0), (try dispatch.current(a, w.store(), null)).len); // no route stated
        try testing.expect((try w.head("next/app")) == null);
        try testing.expect((try w.head("main")) == null);
        // Only the steps themselves are stated.
        for (try w.stated(0)) |r| try testing.expect(std.mem.eql(u8, r.name, logm.STEP_FACT) or std.mem.startsWith(u8, r.name, logm.THREAD_FACTS));
        try testing.expect(!try grants.hasRoot(a, w.store(), null));
    }
}

test "stage S4 (F): a kernel.grant or kernel.claim step that fails after its statement lands no grant, no claim, no route change" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const al = arena.allocator();
    var rs = std.array_list.Managed(Value).init(al);
    try rs.appendSlice(try startRows(al));
    try rs.append(try row(al, &.{ .{ "kind", S("request") }, .{ "path", S("/claim") }, .{ "role", S("user") }, .{ "handler", S("kernel.claim") } }));
    const w = try World.init(testing.allocator, rs.items, false);
    defer w.deinit();
    const a = w.a();
    var hm = cbor.MapBuilder.init(a);
    try hm.put("held", .{ .bool = true });
    const held_true = (try cbor.block(a, hm.value())).cid;
    // The claim: the put after its {held: true} (its answer's) refused — the step fails.
    w.mem.refuse_put_after = held_true;
    const c = try w.arrive(try signedBy(a, kk().stranger, "/claim", "", "fc1"));
    try testing.expectEqualStrings("errored", c.state);
    try testing.expect(!try grants.hasRoot(a, w.store(), null));
    try testing.expectEqual(@as(usize, 0), (try w.store().events(a, .{ .name = logm.CLAIM_FACT })).len);
    try testing.expectEqual(@as(usize, 0), (try w.store().events(a, .{ .name = logm.GRANT_FACTS, .prefix = true })).len);
    // Its row is still there: the claim is checked again, and lands.
    try testing.expect((try w.check(try signedBy(a, kk().stranger, "/claim", "", "fc2"))) == .ready);
    const ok = try w.arrive(try signedBy(a, kk().stranger, "/claim", "", "fc3"));
    try testing.expectEqualStrings("finished", ok.state);
    try testing.expect(try grants.holds(a, w.store(), null, grants.ROOT, &kk().stranger.public));
    // A grant by the new root: the put after its {held: true} refused — the step fails, nothing held.
    var g = cbor.MapBuilder.init(a);
    try g.put("op", S("add"));
    try g.put("role", S("next.admin"));
    try g.put("principal", .{ .bytes = &kk().admin.public });
    w.mem.refuse_put_after = held_true;
    const f = try w.arrive(try signedBy(a, kk().stranger, "/kernel/grant", try cbor.encode(a, g.value()), "fg1"));
    try testing.expectEqualStrings("errored", f.state);
    try testing.expect(!try grants.holds(a, w.store(), null, "next.admin", &kk().admin.public));
    try testing.expectEqual(@as(usize, 0), (try w.store().events(a, .{ .name = try logm.grantFactName(a, "next.admin", &kk().admin.public) })).len);
}

// ---------------------------------------------------------------- later work: launch, wait, on

test "skein next: launch does not put the launcher into waiting" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    const c = try w.arrive(try signedBy(a, kk().stranger, "/launch-nowait", "", "l1"));
    try testing.expectEqualStrings("finished", c.state);
    const child = Value.cidOf((try bodyOf(a, c.answer)).get("launched")).?;
    const r = try w.rt.answerOf(a, child);
    try testing.expectEqualStrings("finished", r.state);
}

test "skein next: a wait on a launched thread — the launcher's step ends waiting on it, method `resumed`; once it is done the launcher steps once more with the outcome {value}" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    const c = try w.arrive(try signedBy(a, kk().stranger, "/launch", "", "l2"));
    // The child ran after the step and came to rest; the launcher resumed within the same COMMIT.
    try testing.expectEqualStrings("finished", c.state);
    try testing.expectEqualStrings("child", Value.bytesOf((try bodyOf(a, c.answer)).get("resolved")).?);
    // Its steps: the commit step, `start` (waiting), `resumed` (done).
    const us = try stepsOf(w.store(), a, c.thread.?);
    try testing.expectEqual(@as(usize, 3), us.len);
    try testing.expectEqualStrings("kernel.commit", Value.str(us[0].get("method")).?);
    const first = us[1];
    try testing.expectEqualStrings("waiting", stateOf(first));
    try testing.expectEqualStrings("start", Value.str(first.get("method")).?);
    const wait = first.get("end").?.get("continue").?;
    try testing.expectEqualStrings("resumed", Value.str(wait.get("method")).?);
    const child = Value.cidOf(wait.get("wait").?.array[0]).?;
    try testing.expectEqualSlices(u8, child, Value.cidOf(first.get("launched").?.array[0]).?);
    const second = us[2];
    try testing.expectEqualStrings("resumed", Value.str(second.get("method")).?);
    try testing.expect(second.get("end").?.get("done") != null);
    try testing.expectEqualStrings("finished", stateOf(try lastOf(w.store(), a, child)));
}

test "Q-T6: what a COMMIT stated lands only with its save — a request waiting on a signing thread, woken by the hand-in whose write loses a condition (-3, again store) or fails: no step of its thread is stated and no fact is; the commit that lands steps it once, the step's facts with it" {
    // again store: rolled back in place; the same arrival checked and committed again answers it once.
    {
        const w = try signWorld(true, true);
        defer w.deinit();
        const a = w.a();
        // D2: the request waits on a signing thread; the test hands its answer in when it chooses.
        const y = try askSign(w, "/sign", try sigFrame(a), "q1");
        // Design 2e: what the waiting request's own processing stated (its request fact) is saved.
        const e0 = try w.facts();
        const arr = try w.arrival(try handIn(a, kk().instance, y.s, try sigAnswer(a, SIGNED_DATA), "q2"), 0);
        const ck = try w.rt.check(a, arr);
        // The request's thread: its commit step and `start` (waiting).
        try testing.expectEqual(@as(usize, 2), try w.threadFacts(y.t));
        w.mem.condition_lost = true;
        try expectAgain(try w.commit(ck.ready), .store);
        try testing.expectEqual(@as(usize, 2), try w.threadFacts(y.t));
        try testing.expectEqual(e0, try w.facts());
        try testing.expectEqualStrings("waiting", (try w.rt.answerOf(a, y.t)).state);
        const o = try w.commit((try w.rt.check(a, arr)).ready);
        try testing.expect(o == .committed);
        try testing.expectEqual(@as(usize, 3), try w.threadFacts(y.t));
        try testing.expect(try w.facts() >= e0 + 2);
    }
    // A failed save (the store refuses the write): nothing answered, nothing stated.
    {
        const w = try signWorld(true, true);
        defer w.deinit();
        const a = w.a();
        const y = try askSign(w, "/sign", try sigFrame(a), "q6");
        const e0 = try w.facts();
        const ck = try w.check(try handIn(a, kk().instance, y.s, try sigAnswer(a, SIGNED_DATA), "q7"));
        w.mem.refuse_at = w.mem.moved.items.len;
        w.mem.refuse_with = error.Store;
        const o = try w.commit(ck.ready);
        try testing.expect(o == .failed);
        try testing.expectEqual(@as(usize, 2), try w.threadFacts(y.t));
        try testing.expectEqual(e0, try w.facts());
    }
}

/// The `v` of a next/ping record (dag-cbor bytes or a decoded value).
fn pingV(v: Value) []const u8 {
    return Value.str(v.get("v")) orelse "?";
}

/// Runtime stage B (objects): the content link of an item of a step's `stated` ({name, value}).
fn itemValue(x: Value) []const u8 {
    return Value.cidOf(x.get("value")).?;
}

/// `v` of each value of a list, joined ("aba").
fn vsOf(a: std.mem.Allocator, xs: []const Value) ![]const u8 {
    var out: std.ArrayListUnmanaged(u8) = .empty;
    for (xs) |x| try out.appendSlice(a, Value.str(x) orelse "?");
    return out.items;
}

test "B1: a fact emitted again in one step is listed again when its name's latest differs — A, B, A ends with A in the step's own read, the index (three versions in order), a replay and a rebuild; A, A lists once (P4: with a stateId step)" {
    const w = try objWorld();
    defer w.deinit();
    const a = w.a();
    // A subscription to the name.
    _ = try w.arrive(try signedBy(a, kk().stranger, "/on", "", "b1"));
    const lines0 = w.lines.items.len;

    // A, B, A in one step: the step's own read sees three rows, the latest A.
    const c = try w.arrive(try signedBy(a, kk().stranger, "/pings", "aba", "b3"));
    try testing.expectEqualStrings("finished", c.state);
    const body = try bodyOf(a, c.answer);
    try testing.expectEqualStrings("aba", try vsOf(a, body.get("seen").?.array));
    try testing.expectEqualStrings("a", Value.str(body.get("latest").?).?);
    // The step lists three items {name, value}, the first and the third the same content.
    const upd = try lastOf(w.store(), a, c.thread.?);
    const em = upd.get("stated").?.array;
    try testing.expectEqual(@as(usize, 3), em.len);
    for (em) |x| try testing.expectEqualStrings("next/ping", Value.str(x.get("name")).?);
    try testing.expectEqualSlices(u8, itemValue(em[0]), itemValue(em[2]));
    try testing.expect(!std.mem.eql(u8, itemValue(em[0]), itemValue(em[1])));

    // The index after the commit: three rows, versions (tick, 1), (tick, 2), (tick, 3); the latest A.
    const s = w.store();
    const all = try s.events(a, .{ .name = "next/ping" });
    try testing.expectEqual(@as(usize, 3), all.len);
    for (all, 0..) |r, i| {
        try testing.expectEqual(all[0].version.tick, r.version.tick);
        try testing.expectEqual(@as(i64, @intCast(i + 1)), r.version.i);
        try testing.expectEqualStrings(if (i == 1) "b" else "a", pingV(try s.get(a, r.record) orelse return error.NotFound));
    }
    const last = try s.events(a, .{ .name = "next/ping", .latest = true });
    try testing.expectEqual(@as(usize, 1), last.len);
    try testing.expectEqual(@as(i64, 3), last[0].version.i);
    try testing.expectEqualStrings("a", pingV((try s.get(a, last[0].record)).?));

    // The subscription: stepped once per listing, three times, in order — its file ends as A's record.
    var ran: usize = 0;
    for (w.lines.items[lines0..]) |l| {
        if (std.mem.indexOf(u8, l, "event next/ping") != null and std.mem.indexOf(u8, l, "next.onping") != null) ran += 1;
    }
    try testing.expectEqual(@as(usize, 3), ran);
    try testing.expectEqualSlices(u8, (try s.bytes(a, itemValue(em[2]))).?, (try w.fileAt("next/pinged/v")).?);

    // A, A in one step: listed once (the name's latest in the step is that record).
    const c2 = try w.arrive(try signedBy(a, kk().stranger, "/pings", "bb", "b4"));
    const b2 = try bodyOf(a, c2.answer);
    try testing.expectEqualStrings("b", try vsOf(a, b2.get("seen").?.array[3..]));
    try testing.expectEqual(@as(usize, 4), b2.get("seen").?.array.len);
    const upd2 = try lastOf(w.store(), a, c2.thread.?);
    try testing.expectEqual(@as(usize, 1), upd2.get("stated").?.array.len);
    try testing.expectEqual(@as(usize, 4), (try s.events(a, .{ .name = "next/ping" })).len);
    // P4: a step that states by ID (a row's, as `facts` handed it) — kept through replay and rebuild.
    const sm = try w.arrive(try signedBy(a, kk().stranger, "/same", "", "b5"));
    try testing.expectEqualStrings("finished", sm.state);
    try testing.expectEqual(@as(usize, 1), (try s.events(a, .{ .name = "next/c" })).len);

    // A replay of the log into a fresh store and a rebuild in place: the same keys; the latest A.
    try w.expectReplayAndRebuildSame();
    var mem2 = Mem.init(testing.allocator);
    defer mem2.deinit();
    try w.replayInto(&mem2);
    const ix2 = try index.Index.init(testing.allocator, mem2.backend(), false);
    defer ix2.deinit();
    try testing.expect(try ix2.load());
    const all2 = try ix2.store().events(a, .{ .name = "next/ping" });
    try testing.expectEqual(@as(usize, 4), all2.len);
    try testing.expectEqualStrings("a", pingV((try ix2.store().get(a, all2[2].record)).?));
    try testing.expectEqual(@as(i64, 3), all2[2].version.i);
}

// ---------------------------------------------------------------- runtime stage B (objects): proofs P1-P5

/// The CIDs of the blocks `m` holds that `before` did not.
fn newBlocks(a: std.mem.Allocator, m: *const Mem, before: []const []const u8) ![]const []const u8 {
    var out: std.ArrayListUnmanaged([]const u8) = .empty;
    var it = m.blocks.iterator();
    blk: while (it.next()) |e| {
        for (before) |b| if (std.mem.eql(u8, b, e.key_ptr.*)) continue :blk;
        try out.append(a, e.key_ptr.*);
    }
    return out.items;
}

fn allBlocks(a: std.mem.Allocator, m: *const Mem) ![]const []const u8 {
    var out: std.ArrayListUnmanaged([]const u8) = .empty;
    var it = m.blocks.iterator();
    while (it.next()) |e| try out.append(a, try a.dupe(u8, e.key_ptr.*));
    return out.items;
}

test "runtime stage B (objects, P1): one content under many names — {x: 1} stated as next/a and next/b, then next/c by the row's id: three rows, one record CID, one content block more; no block holds a fact's name, kind or app" {
    const w = try objWorld();
    defer w.deinit();
    const a = w.a();
    // A warm-up: the kernel's request and thread contents ({} and {state: finished}) are stored.
    _ = try w.arrive(try signedBy(a, kk().stranger, "/user", "", "p1w"));
    const before = try allBlocks(a, &w.mem);
    const c = try w.arrive(try signedBy(a, kk().stranger, "/same", "", "p1"));
    try testing.expectEqualStrings("finished", c.state);
    const b = try bodyOf(a, c.answer);
    const id = Value.cidOf(b.get("a")).?;
    // `state` answered the content's ID both times; the row `facts` handed carries the same id.
    try testing.expectEqualSlices(u8, id, Value.cidOf(b.get("b")).?);
    try testing.expectEqualSlices(u8, id, Value.cidOf(b.get("row")).?);
    for ([_][]const u8{ "next/a", "next/b", "next/c" }) |n| {
        const rows = try w.store().events(a, .{ .name = n });
        try testing.expectEqual(@as(usize, 1), rows.len);
        try testing.expectEqualSlices(u8, id, rows[0].record);
    }
    // The content: {x: 1}, no name in it.
    const content = (try w.store().get(a, id)).?;
    try testing.expectEqual(@as(usize, 1), content.map.len);
    try testing.expectEqual(@as(i128, 1), Value.intOf(content.get("x")).?);
    // What the request added: its entry, request package, opening record, its two steps' records
    // and what they link (the done value, the vars), the request fact's {} — and ONE content.
    const entry = (try w.store().get(a, c.entry)).?;
    const pkg = Value.cidOf(entry.get("request")).?;
    const rows = try stepRows(w.store(), a, c.thread.?);
    try testing.expectEqual(@as(usize, 2), rows.len);
    const upd = rows[1].record;
    const urec = (try w.store().get(a, upd)).?;
    const links = [_]?[]const u8{ c.entry, pkg, c.thread.?, rows[0].record, upd, Value.cidOf(urec.get("end").?.get("done")), Value.cidOf(urec.get("vars")), try w.store().put(a, logm.requestFact()), id };
    for (try newBlocks(a, &w.mem, before)) |x| {
        var known = false;
        for (links) |l| if (l) |y| {
            if (std.mem.eql(u8, x, y)) known = true;
        };
        try testing.expect(known);
    }
    // The handler's step states three items {name, value}, every value the one content.
    const em = urec.get("stated").?.array;
    try testing.expectEqual(@as(usize, 3), em.len);
    for (em, [_][]const u8{ "next/a", "next/b", "next/c" }) |x, n| {
        try testing.expectEqualStrings(n, Value.str(x.get("name")).?);
        try testing.expectEqualSlices(u8, id, itemValue(x));
    }
    // No block of the store is a fused fact (kind event, or an `event` name in it). (Stage S5: a
    // route row's block — an event row's kind is `event` — is the content of its `kernel/route/…`
    // statement, no fact.)
    var route_rows: std.StringHashMapUnmanaged(void) = .empty;
    for (try w.stated(0)) |r| if (std.mem.startsWith(u8, r.name, logm.ROUTE_FACTS)) try route_rows.put(a, r.record, {});
    var it = w.mem.blocks.iterator();
    while (it.next()) |e| {
        if (cidm.codecOf(e.key_ptr.*) == cidm.RAW) continue;
        if (route_rows.contains(e.key_ptr.*)) continue;
        const v = cbor.decode(a, e.value_ptr.*) catch continue;
        if (v != .map) continue;
        try testing.expect(!std.mem.eql(u8, Value.str(v.get("kind")) orelse "", "event"));
    }
    // The app's facts' contents (the kernel's own link the steps, their entries and reads).
    for (try w.stated(0)) |r| if (!std.mem.startsWith(u8, r.name, "kernel/")) {
        const v = (try w.store().get(a, r.record)).?;
        try testing.expect(v.get("event") == null and v.get("app") == null and v.get("kind") == null);
    };
}

test "runtime stage B (objects, P2): the opening record holds no copy — its arrival is the request record's hash as received (bytes; here the stored one: no check rewrote it), the stored record's link carried by the thread's steps; the handed request is the package's payload, sender and passed (from the door) and its id" {
    const w = try objWorld();
    defer w.deinit();
    const a = w.a();
    const body = "p2-the-body-bytes";
    const rec = try signedBy(a, kk().stranger, "/arrival", body, "p2");
    const c = try w.arrive(rec);
    try testing.expectEqualStrings("finished", c.state);
    const entry = (try w.store().get(a, c.entry)).?;
    const pc = Value.cidOf(entry.get("request")).?;
    // The origin: arrival {request: <the hash as received, bytes>}, no copy of the body, no entry.
    const o = (try w.store().get(a, c.thread.?)).?;
    try testing.expectEqual(@as(usize, 1), o.get("arrival").?.map.len);
    try testing.expectEqualSlices(u8, pc, Value.bytesOf(o.get("arrival").?.get("request")).?);
    try testing.expect(o.get("launchedBy") == null and o.get("answers") == null and o.get("input") == null);
    // Every step of the thread carries the stored record's link.
    for (try stepsOf(w.store(), a, c.thread.?)) |st| try testing.expectEqualSlices(u8, pc, Value.cidOf(st.get("request")).?);
    try testing.expect(std.mem.indexOf(u8, (try w.store().bytes(a, c.thread.?)).?, body) == null);
    // The handed request, byte for byte: the payload's fields, sender {key, scheme}, passed, id.
    const pl = rec.get("payload").?;
    var want = cbor.MapBuilder.init(a);
    for ([_][]const u8{ "method", "path", "query", "headers", "body" }) |k| try want.put(k, pl.get(k).?);
    var snd = cbor.MapBuilder.init(a);
    try snd.put("key", .{ .bytes = &kk().stranger.public });
    try snd.put("scheme", S("signed"));
    try want.put("sender", snd.value());
    try want.put("passed", .{ .array = &.{} });
    try want.put("id", cbor.cidv(pc));
    const got = (try bodyOf(a, c.answer)).get("request").?;
    try testing.expectEqualSlices(u8, try cbor.encode(a, want.value()), try cbor.encode(a, got));
}

test "runtime stage B (objects, P3, kernel half): the request's id stated under three names — the body is stored once (the package); the three rows' record is the entry's request; nothing put" {
    const w = try objWorld();
    defer w.deinit();
    const a = w.a();
    const marker = "p3-body-marker-0123456789";
    const c = try w.arrive(try signedBy(a, kk().stranger, "/req3", marker, "p3"));
    try testing.expectEqualStrings("finished", c.state);
    const pc = Value.cidOf((try w.store().get(a, c.entry)).?.get("request")).?;
    try testing.expectEqualSlices(u8, pc, Value.cidOf((try bodyOf(a, c.answer)).get("id")).?);
    for ([_][]const u8{ "next/r/1", "next/r/2", "next/r/3" }) |n| {
        const rows = try w.store().events(a, .{ .name = n });
        try testing.expectEqual(@as(usize, 1), rows.len);
        try testing.expectEqualSlices(u8, pc, rows[0].record);
    }
    var holding: usize = 0;
    var it = w.mem.blocks.iterator();
    while (it.next()) |e| if (std.mem.indexOf(u8, e.value_ptr.*, marker) != null) {
        holding += 1;
        try testing.expectEqualSlices(u8, pc, e.key_ptr.*);
    };
    try testing.expectEqual(@as(usize, 1), holding);
}

/// /stateid with `id`: the error the step answered (the test fails when it stated).
fn stateIdErr(w: *World, id: []const u8, nonce: []const u8) ![]const u8 {
    const a = w.a();
    const c = try w.arrive(try signedBy(a, kk().stranger, "/stateid", id, nonce));
    try testing.expectEqualStrings("finished", c.state);
    const err = Value.str((try bodyOf(a, c.answer)).get("error")) orelse return error.NotRefused;
    // Nothing listed: the step states nothing.
    const upd = try lastOf(w.store(), a, c.thread.?);
    try testing.expectEqual(@as(usize, 0), upd.get("stated").?.array.len);
    return err;
}

test "runtime stage B (objects, P5): stateId of an ID not handed to the step is refused, nothing listed, the error says why — a CID never stored, another thread's content not read via facts, another instance's content, a source's content; the thread's own opening link in a later step is taken" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    var r = try ReadWorld.with(try World.init(testing.allocator, try objRows(arena.allocator()), true));
    defer r.deinit();
    const w = r.w;
    const a = w.a();
    const why = "was not handed to this step";
    // (a) A CID never stored.
    const never: [36]u8 = .{ 0x01, 0x71, 0x12, 0x20 } ++ [_]u8{0xab} ** 32;
    try testing.expect(std.mem.indexOf(u8, try stateIdErr(w, &never, "p5a"), why) != null);
    // (b) Another thread's fact content, in this store, not read via `facts` by the step.
    _ = try w.arrive(try signedBy(a, kk().stranger, "/ping", "", "p5b0"));
    const own = (try w.store().events(a, .{ .name = "next/ping" }))[0].record;
    try testing.expect(w.mem.blocks.contains(own));
    try testing.expect(std.mem.indexOf(u8, try stateIdErr(w, own, "p5b"), why) != null);
    // (b) Another instance's content (the peer's own fact).
    _ = try r.peer.arrive(try signedBy(a, kk().stranger, "/ping", "", "p5c0"));
    const theirs = (try r.peer.store().events(a, .{ .name = "next/ping" }))[0].record;
    try testing.expect(std.mem.indexOf(u8, try stateIdErr(w, theirs, "p5c"), why) != null);
    // (c) A source row's content (the chain's fact).
    const src = try r.chain.putFact(a, "chain/tip", try be8(a, 1), try chainRec(a, "chain/tip", &.{.{ "height", cbor.int(7) }}));
    try testing.expect(std.mem.indexOf(u8, try stateIdErr(w, src, "p5d"), why) != null);
    try testing.expectEqual(@as(usize, 0), (try w.store().events(a, .{ .name = "next/byid" })).len);
    // Taken: the thread's own opening arrival link, in a later step (the request's id kept in fields).
    const k = try w.arrive(try signedBy(a, kk().stranger, "/keepid", "", "p5e"));
    try testing.expectEqualStrings("finished", k.state);
    try testing.expect((try bodyOf(a, k.answer)).get("stated") != null);
    const opened = try w.store().events(a, .{ .name = "next/opened" });
    try testing.expectEqual(@as(usize, 1), opened.len);
    try testing.expectEqualSlices(u8, Value.cidOf((try w.store().get(a, k.entry)).?.get("request")).?, opened[0].record);
    // Stage S1: a version names no thread; the thread whose step has that tick stated it.
    try testing.expectEqualSlices(u8, k.thread.?, (try threadAt(w.store(), a, opened[0].version.tick)).?);
}

test "skein next: on(name, fn) runs the app's function on each fact; on with no fn is refused" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    _ = try w.arrive(try signedBy(a, kk().stranger, "/on", "", "o1"));
    try testing.expect((try w.fileAt("next/pinged/v")) == null);
    _ = try w.arrive(try signedBy(a, kk().stranger, "/ping", "", "o2"));
    try testing.expect((try w.fileAt("next/pinged/v")) != null);
    const r = try w.arrive(try signedBy(a, kk().stranger, "/on-nofn", "", "o3"));
    try testing.expect(std.mem.indexOf(u8, Value.str((try bodyOf(a, r.answer)).get("error")).?, "name the class") != null);
}

test "skein next: a module importing the old deadline still links, and the call answers 52; an emit to a key is refused" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    const d = try w.arrive(try signedBy(a, kk().stranger, "/deadline", "", "d1"));
    try testing.expectEqual(@as(i128, 52), Value.intOf((try bodyOf(a, d.answer)).get("deadline")).?);
    const e = try w.arrive(try signedBy(a, kk().stranger, "/emitkey", "", "d2"));
    try testing.expect(std.mem.indexOf(u8, Value.str((try bodyOf(a, e.answer)).get("error")).?, "out of this cut") != null);
}

// ---------------------------------------------------------------- WP-K1: a kernel opened, closed, opened again

/// A kernel as a host pools it (WP-K1): a runner kept across opens, and at most one session over an
/// index it made from a store backend (as wasm.zig's WasmStore does).
const Kern = struct {
    run: *runner.Runner,
    ix: ?*index.Index = null,
    s: ?*session.Session = null,
    /// A view's snapshot (freed at close).
    snap: ?*Snap = null,

    /// A fresh kernel: its own runner, an empty module cache.
    fn fresh() !Kern {
        return .{ .run = try runner.Runner.init(std.heap.page_allocator) };
    }

    fn writerPeers(w: *World) scheduler.Peers {
        return .{ .ctx = w, .wallet = World.wallet_, .say = World.say, .chain = World.chain_ };
    }
    fn viewPeers(w: *World) scheduler.Peers {
        return .{ .ctx = w, .wallet = World.wallet_, .say = World.say, .chain = World.chain_ };
    }

    /// A writer at the backend's pointer; null: refused (the reason in `why`), nothing open.
    fn openWriter(k: *Kern, b: index.Backend, peers: scheduler.Peers) !?[]const u8 {
        try testing.expect(k.s == null);
        const ix = try index.Index.init(testing.allocator, b, false);
        _ = ix.load() catch |err| {
            ix.deinit();
            return err;
        };
        return k.begin(ix, peers, .writer);
    }

    /// A view of `m` as committed now (its snapshot: the writer may move on).
    fn openView(k: *Kern, m: *Mem, peers: scheduler.Peers) !?[]const u8 {
        try testing.expect(k.s == null);
        const v = try Snap.make(m);
        const ix = try index.Index.init(testing.allocator, v.backend(), true);
        _ = ix.load() catch |err| {
            ix.deinit();
            v.deinit();
            return err;
        };
        k.snap = v;
        const why = try k.begin(ix, peers, .view);
        if (why != null) {
            v.deinit();
            k.snap = null;
        }
        return why;
    }

    fn begin(k: *Kern, ix: *index.Index, peers: scheduler.Peers, kind: session.Kind) !?[]const u8 {
        switch (try session.open(testing.allocator, ix, k.run, peers, kind)) {
            .refused => |why| {
                ix.deinit(); // dropped, never committed
                return why;
            },
            .ok => |s| {
                k.ix = ix;
                k.s = s;
                return null;
            },
        }
    }

    /// Drop what is open without writing (skein_close).
    fn close(k: *Kern) void {
        if (k.s) |s| s.close();
        if (k.ix) |ix| ix.deinit();
        if (k.snap) |v| v.deinit();
        k.s = null;
        k.ix = null;
        k.snap = null;
    }

    fn rt(k: *Kern) *scheduler.Runtime {
        return k.s.?.rt;
    }
    fn store(k: *Kern) @import("store.zig").Store {
        return k.ix.?.store();
    }
    fn check(k: *Kern, a: std.mem.Allocator, arrival: Value) ![]const u8 {
        const out = try k.rt().check(a, arrival);
        return cbor.encode(a, (try scheduler.checkOutValue(a, out)) orelse cbor.string(out.invalid));
    }
};

/// An arrival with a fixed stamp (the same Value handed to every kernel compared).
/// The program an installed app's record lists (one program, keyed by the app's name).
fn appProg(w: *World, app: []const u8) ![]const u8 {
    const a = w.a();
    const rec = (try w.store().get(a, (try w.head(try std.fmt.allocPrint(a, "{s}/app", .{app}))).?)).?;
    return Value.cidOf(rec.get("programs").?.get(app)).?;
}

fn arrivalAt(a: std.mem.Allocator, rec: Value, n: i64) !Value {
    var m = cbor.MapBuilder.init(a);
    try m.put("request", rec);
    try m.put("time", try stamp(a, n));
    return m.value();
}

/// The threads an entry opened (the threads whose commit step ran under it).
fn threadsOpenedBy(s: Store, a: std.mem.Allocator, entry: []const u8) ![][]const u8 {
    var out = std.array_list.Managed([]const u8).init(a);
    for (try s.events(a, .{ .name = logm.STEP_FACT })) |r| {
        const rec = (try s.get(a, r.record)).?;
        if (!std.mem.eql(u8, Value.str(rec.get("method")).?, "kernel.commit")) continue;
        if (!std.mem.eql(u8, Value.cidOf(rec.get("in")).?, entry)) continue;
        try out.append(Value.cidOf(rec.get("thread")).?);
    }
    return out.items;
}

/// Every thread that has a step, in the order of their first steps.
fn threadsAll(s: Store, a: std.mem.Allocator) ![][]const u8 {
    var out = std.array_list.Managed([]const u8).init(a);
    for (try s.events(a, .{ .name = logm.STEP_FACT })) |r| {
        const t = Value.cidOf((try s.get(a, r.record)).?.get("thread")).?;
        for (out.items) |x| {
            if (std.mem.eql(u8, x, t)) break;
        } else try out.append(t);
    }
    return out.items;
}

test "WP-K1: one kernel opened on X, closed, opened on Y, closed, opened on Z — every answer equals a fresh kernel's; a cached module is used only where the store holds it (else: module not in store, as a miss)" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    const x = try world(true);
    defer x.deinit();
    // Y: another image — two rows, no root.
    const rows_y = try a.dupe(Value, &.{
        try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/user") }, .{ "role", S("user") }, .{ "handler", S("next.main.handle") } }),
        try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/proven") }, .{ "role", S("anyone") }, .{ "checks", try strs(a, &.{"next.main.pass"}) }, .{ "handler", S("next.main.handle") } }),
    });
    const y = try World.init(testing.allocator, rows_y, false);
    defer y.deinit();
    // Z: Y's image, its store missing the program's module.
    const z = try World.init(testing.allocator, rows_y, false);
    defer z.deinit();
    const module = Value.cidOf((try z.store().get(a, z.prog)).?.get("code").?.get("wasm")).?;
    try testing.expectEqualSlices(u8, module, Value.cidOf((try x.store().get(a, x.prog)).?.get("code").?.get("wasm")).?);
    const gone = z.mem.blocks.fetchRemove(module).?;
    testing.allocator.free(gone.key);
    testing.allocator.free(gone.value);

    const arrivals = [_]Value{
        try arrivalAt(a, try plain(a, "/read/x", ""), 1),
        try arrivalAt(a, try signedBy(a, kk().root, "/root", "hi", "r1"), 2),
        try arrivalAt(a, try plain(a, "/proven", "p"), 3),
        try arrivalAt(a, try signedBy(a, kk().stranger, "/user", "hi", "u1"), 4),
    };
    const worlds = [_]*World{ x, y, z };
    var pooled: [3][arrivals.len][]const u8 = undefined;
    var k = Kern{ .run = try runner.Runner.init(std.heap.page_allocator) };
    for (worlds, 0..) |w, i| {
        try testing.expect((try k.openWriter(w.mem.backend(), Kern.writerPeers(w))) == null);
        const before = k.run.cache.count();
        for (arrivals, 0..) |arr, j| pooled[i][j] = try k.check(a, arr);
        if (i > 0) try testing.expectEqual(before, k.run.cache.count()); // the module: a hit (or refused), never compiled again
        k.close();
    }
    for (worlds, 0..) |w, i| {
        var f = try Kern.fresh();
        try testing.expect((try f.openWriter(w.mem.backend(), Kern.writerPeers(w))) == null);
        for (arrivals, 0..) |arr, j| try testing.expectEqualSlices(u8, try f.check(a, arr), pooled[i][j]);
        f.close();
    }
    // What differs between the instances shows: X reads /read/x and admits root on /root; Y has no such rows.
    const ok_x = try cbor.decode(a, pooled[0][0]);
    try testing.expect(ok_x.get("read") != null);
    try testing.expectEqual(@as(i128, 404), Value.intOf((try cbor.decode(a, pooled[1][0])).get("refused").?.get("status")).?);
    try testing.expect((try cbor.decode(a, pooled[0][1])).get("ready") != null);
    try testing.expectEqual(@as(i128, 404), Value.intOf((try cbor.decode(a, pooled[1][1])).get("refused").?.get("status")).?);
    // /proven runs the module: Y admits it (the cache hit), Z refuses it — the module is not in Z's store.
    try testing.expect((try cbor.decode(a, pooled[1][2])).get("ready") != null);
    const zr = (try cbor.decode(a, pooled[2][2])).get("refused").?;
    try testing.expect(std.mem.indexOf(u8, Value.str(zr.get("reason")).?, "module not in store") != null);
}

test "WP-K1: a view made at P while the writer commits past it — the view checks against P's routes, grants and kernel/unique facts (its snapshot); the view refuses every op that writes" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const ra = arena.allocator();
    const x = try World.initWith(testing.allocator, try startRows(ra), true, &.{"probe"});
    defer x.deinit();
    const a = x.a();
    const p = try a.dupe(u8, x.mem.ptr().?);
    var k = Kern{ .run = x.run };
    try testing.expect((try k.openView(&x.mem, Kern.viewPeers(x))) == null);
    defer k.close();
    // A second view at P, in another kernel.
    var f = try Kern.fresh();
    try testing.expect((try f.openView(&x.mem, Kern.viewPeers(x))) == null);
    defer f.close();

    // The writer moves on: a row added, next.admin granted to the stranger, a signed request admitted.
    var add = cbor.MapBuilder.init(a);
    try add.put("op", S("add"));
    try add.put("row", try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/added") }, .{ "role", S("user") }, .{ "handler", S("next.main.handle") } }));
    _ = try x.arrive(try signedBy(a, kk().root, "/kernel/route", try cbor.encode(a, add.value()), "v1"));
    var gr = cbor.MapBuilder.init(a);
    try gr.put("op", S("add"));
    try gr.put("role", S("next.admin"));
    try gr.put("principal", .{ .bytes = &kk().stranger.public });
    _ = try x.arrive(try signedBy(a, kk().root, "/kernel/grant", try cbor.encode(a, gr.value()), "v2"));
    const once = try signedBy(a, kk().stranger, "/user", "hi", "v3");
    _ = try x.arrive(once);
    const p2 = x.mem.ptr().?;
    try testing.expect(!std.mem.eql(u8, p, p2));

    const v = k.rt();
    // The added row: there on the writer, not on the view.
    const added = try arrivalAt(a, try signedBy(a, kk().stranger, "/added", "", "v4"), 10);
    try testing.expect((try x.rt.check(a, added)) == .ready);
    const va = try v.check(a, added);
    try testing.expectEqual(@as(i128, 404), va.refused.status);
    // The grant: the stranger holds next.admin on the writer, not on the view.
    const admin = try arrivalAt(a, try signedBy(a, kk().stranger, "/admin", "", "v5"), 11);
    try testing.expect((try x.rt.check(a, admin)) == .ready);
    try testing.expectEqual(@as(i128, 403), (try v.check(a, admin)).refused.status);
    // kernel/unique: the admitted request is a replay on the writer, not on the view.
    const again = try arrivalAt(a, once, 12);
    try testing.expectEqual(@as(i128, 409), (try x.rt.check(a, again)).refused.status);
    try testing.expect((try v.check(a, again)) == .ready);
    // The view's routes are P's: equal to the other view's at P, and without /added.
    const rows_v = try dispatch.current(a, k.store(), null);
    try testing.expectEqualSlices(u8, try cbor.encode(a, try dispatch.valueOf(a, try dispatch.current(a, f.store(), null))), try cbor.encode(a, try dispatch.valueOf(a, rows_v)));
    try testing.expect(dispatch.forPath(rows_v, "/added") == null);
    // A call on the view runs at P; its input names no state (format 14: there is no state record).
    const res = try v.call(a, try appProg(x, "probe"), "input", "", null, 1_800_000_000_000);
    try testing.expect(res.ok);
    try testing.expect((try cbor.decode(a, res.result)).get("state") == null);
    try testing.expectEqualSlices(u8, p, (try k.store().logTip(a)).?);
    try testing.expectEqualSlices(u8, p, k.ix.?.logPointer().?);
    try testing.expectEqualSlices(u8, p2, (try x.store().logTip(a)).?);
    // The gate: a view refuses exactly the ops that write; a writer refuses none.
    for ([_][]const u8{ "commit", "start", "drain", "append", "put", "putblock", "rebuild" }) |op|
        try testing.expectEqualStrings(session.VIEW_WRITES_NOTHING, k.s.?.refusal(op).?);
    for ([_][]const u8{ "check", "call", "tip", "get", "has", "head", "genesis", "routes", "state" }) |op|
        try testing.expect(k.s.?.refusal(op) == null);
    var w2 = Kern{ .run = x.run };
    try testing.expect((try w2.openWriter(x.mem.backend(), Kern.writerPeers(x))) == null);
    defer w2.close();
    for ([_][]const u8{ "commit", "start", "drain", "append", "put", "putblock", "rebuild" }) |op|
        try testing.expect(w2.s.?.refusal(op) == null);
}

test "WP-K1: a close writes nothing — a writer that checked and a view, closed: the pointer and the blocks as they were" {
    const x = try world(true);
    defer x.deinit();
    const a = x.a();
    const p = try a.dupe(u8, x.mem.ptr().?);
    const blocks = x.mem.blocks.count();
    var k = Kern{ .run = x.run };
    try testing.expect((try k.openWriter(x.mem.backend(), Kern.writerPeers(x))) == null);
    try testing.expect((try k.rt().check(a, try x.arrival(try plain(a, "/passed", "kept?"), 0))) == .ready);
    k.close();
    try testing.expect((try k.openView(&x.mem, Kern.viewPeers(x))) == null);
    try testing.expect((try k.rt().check(a, try x.arrival(try plain(a, "/passed", "kept?"), 0))) == .ready);
    k.close();
    try testing.expectEqualSlices(u8, p, x.mem.ptr().?);
    try testing.expectEqual(blocks, x.mem.blocks.count());
}

test "WP-K1 (Q-R1): a store in an older format (a `state` pointer, no `log`) is refused by the writer open and the view open, unread, and stays as it was" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    var mem = Mem.init(testing.allocator);
    defer mem.deinit();
    const b = mem.backend();
    // The pointer an older store kept, at any CID (nothing reads what it names).
    const old = try cbor.block(a, cbor.string("an old state record"));
    try b.vt.put(b.ctx, old.cid, old.bytes);
    try b.vt.setPointer(b.ctx, index.OLD_POINTER, old.cid, null);
    const blocks = mem.blocks.count();
    const gets = mem.gets;
    var k = Kern{ .run = try sharedRunner() };
    const why = (try k.openWriter(b, .{ .ctx = &mem })).?;
    try testing.expectEqualStrings(index.OLD_FORMAT_REFUSAL, why);
    try testing.expect(k.s == null);
    try testing.expectEqualStrings(index.OLD_FORMAT_REFUSAL, (try k.openView(&mem, .{ .ctx = &mem })).?);
    try testing.expectEqual(gets, mem.gets); // not read
    try testing.expectEqualSlices(u8, old.cid, mem.ptrs.get(index.OLD_POINTER).?);
    try testing.expect(mem.ptr() == null);
    try testing.expectEqual(blocks, mem.blocks.count());
    try testing.expectEqualStrings("", try keyDump(a, b));
}

// ---------------------------------------------------------------- WP-K2: the pointer as the guard

/// The store's state as its pointer names it, read through a fresh read-only index: {tip, its
/// latest step's tick, done: every entry processed (the latest step ran under the tip and nothing is
/// due)}.
fn atPointer(a: std.mem.Allocator, m: *Mem) !struct { tip: []u8, tick: i64, done: bool } {
    const ix = try index.Index.init(testing.allocator, m.backend(), true);
    defer ix.deinit();
    try testing.expect(try ix.load());
    const s = ix.store();
    const tip = (try s.logTip(a)).?;
    const l = (try s.latestStep(a)).?;
    const rec = (try s.get(a, l.cid)).?;
    const done = std.mem.eql(u8, tip, Value.cidOf(rec.get("in")).?) and scheduler.Runtime.endKind(rec) != .now;
    return .{ .tip = tip, .tick = l.tick, .done = done };
}

/// Another writer over the same backend moves `log` (a COMMIT of its own on a writer of its own).
fn otherWriterMoves(a: std.mem.Allocator, m: *Mem) ![]u8 {
    const w: *World = @alignCast(@fieldParentPtr("mem", m));
    var k = Kern{ .run = w.run };
    try testing.expect((try k.openWriter(m.backend(), Kern.writerPeers(w))) == null);
    defer k.close();
    const c = try k.rt().check(a, try w.arrival(try plain(a, "/proven", "another writer"), 0));
    try testing.expect((try k.rt().commit(a, c.ready)) == .committed);
    return a.dupe(u8, m.ptr().?);
}

test "design 2b-2 (G2): a COMMIT on a writer another writer moved past (its entry saved and processed) — this writer processes only up to its own tip, so nothing of the other's runs here; write 1 finds the slot taken: again slot, nothing written, nothing stated, the position taken in; the same READY placed again lands after the other's entry, processed once; the kernel goes on" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    const c = try w.check(try signedBy(a, kk().stranger, "/ping", "", "k2e1")); // its step emits a fact
    try testing.expect(c == .ready);
    const theirs = try otherWriterMoves(a, &w.mem);
    const moves = w.mem.moved.items.len;
    const keys = try keyDump(a, w.mem.backend());
    const facts = try w.facts();
    try expectAgain(try w.commit(c.ready), .slot);
    try testing.expect(w.rt.failed == null);
    try testing.expectEqual(moves, w.mem.moved.items.len);
    try testing.expectEqualStrings(keys, try keyDump(a, w.mem.backend()));
    try testing.expectEqual(facts, try w.facts());
    const o = try w.commit(c.ready);
    try testing.expect(o == .committed);
    try testing.expect(w.rt.failed == null);
    try testing.expectEqualSlices(u8, theirs, Value.cidOf((try w.store().get(a, o.committed.entry)).?.get("prev")).?);
    try testing.expectEqualSlices(u8, o.committed.entry, w.mem.ptr().?);
    // Write 1: its commit step (kernel/step, kernel/thread/<T>), its request (design 2e), its unique
    // key; write 2: its handler's step (kernel/step, kernel/thread/<T>) and the fact it stated.
    try testing.expectEqual(facts + 7, try w.facts());
    try testing.expect((try atPointer(a, &w.mem)).done);
}

test "design 2b-2 (G2): the slot taken first — a writer whose write 1 extends a tip another writer passed answers again slot, nothing written, the position taken in; the same READY placed again lands after it, not checked again" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    // Another writer saves an entry (write 1) and stops before processing it (its write 2 refused).
    var k = Kern{ .run = w.run };
    try testing.expect((try k.openWriter(w.mem.backend(), Kern.writerPeers(w))) == null);
    const ck = try k.rt().check(a, try w.arrival(try plain(a, "/proven", "theirs"), 0));
    w.mem.refuse_processing = error.Disk;
    const ok = try k.rt().commit(a, ck.ready);
    try testing.expect(ok == .failed and ok.failed.entry != null);
    const theirs = try a.dupe(u8, ok.failed.entry.?);
    k.close();
    // This writer, opened before: its kick finds nothing due (the latest step it loaded), then its
    // write 1 extends the tip it loaded — `log` moved: again slot. Placed again, it first runs what
    // their entry left due, then saves its own.
    const c = try w.check(try plain(a, "/proven", "mine"));
    const moves = w.mem.moved.items.len;
    try expectAgain(try w.commit(c.ready), .slot);
    try testing.expect(w.rt.failed == null);
    try testing.expectEqual(moves, w.mem.moved.items.len);
    try testing.expectEqualSlices(u8, theirs, w.mem.ptr().?);
    const o = try w.commit(c.ready);
    try testing.expect(o == .committed);
    try testing.expectEqualSlices(u8, theirs, Value.cidOf((try w.store().get(a, o.committed.entry)).?.get("prev")).?);
    try testing.expectEqualStrings("finished", (try w.rt.answerOf(a, (try threadsOpenedBy(w.store(), a, theirs))[0])).state);
    try testing.expect((try atPointer(a, &w.mem)).done);
}

test "design 2b-2 (G3): two processors of one entry — one write 2 lands; the other's is refused by the one guard (the latest step) and writes nothing, takes in the new position and goes on" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    // An entry saved (write 1) and not processed (its writer's write 2 refused).
    var k = Kern{ .run = w.run };
    try testing.expect((try k.openWriter(w.mem.backend(), Kern.writerPeers(w))) == null);
    const ck = try k.rt().check(a, try w.arrival(try plain(a, "/proven", "counted"), 0));
    w.mem.refuse_processing = error.Disk;
    const ok = try k.rt().commit(a, ck.ready);
    try testing.expect(ok == .failed and ok.failed.entry != null);
    k.close();
    // Two processors open at that position.
    var b = Kern{ .run = w.run };
    try testing.expect((try b.openWriter(w.mem.backend(), Kern.writerPeers(w))) == null);
    defer b.close();
    var c = Kern{ .run = w.run };
    try testing.expect((try c.openWriter(w.mem.backend(), Kern.writerPeers(w))) == null);
    defer c.close();
    try testing.expect(try dueNow(a, c.store()));
    b.rt().kick();
    try testing.expect(b.rt().failed == null);
    const keys = try keyDump(a, w.mem.backend());
    const ptrs = try ptrDump(a, &w.mem);
    const commits = w.mem.commits;
    c.rt().kick();
    try testing.expect(c.rt().failed == null);
    try testing.expectEqualStrings(keys, try keyDump(a, w.mem.backend()));
    try testing.expectEqualStrings(ptrs, try ptrDump(a, &w.mem));
    try testing.expectEqual(commits, w.mem.commits);
    // c took in the position b wrote: nothing is due.
    try testing.expect(!(try dueNow(a, c.store())));
    try testing.expect((try atPointer(a, &w.mem)).done);
}

test "stage S2: a write 2 whose guard is lost (another writer stepped first, and committed an entry) writes nothing, takes in the new position, and runs what is due there" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    // E saved (write 1) and not processed.
    const ce = try w.rt.check(a, try w.arrival(try plain(a, "/proven", "e"), 0));
    w.mem.refuse_processing = error.Disk;
    try testing.expect((try w.commit(ce.ready)) == .failed);
    // Two writers open where E's processing is due.
    var b = Kern{ .run = w.run };
    try testing.expect((try b.openWriter(w.mem.backend(), Kern.writerPeers(w))) == null);
    defer b.close();
    var c = Kern{ .run = w.run };
    try testing.expect((try c.openWriter(w.mem.backend(), Kern.writerPeers(w))) == null);
    defer c.close();
    try testing.expect(try dueNow(a, c.store()));
    // b processes E, then saves F (write 1) and its write 2 fails: F's processing is due.
    b.rt().kick();
    try testing.expect(b.rt().failed == null);
    const cf = try b.rt().check(a, try w.arrival(try plain(a, "/proven", "f"), 0));
    w.mem.refuse_processing = error.Disk;
    const of = try b.rt().commit(a, cf.ready);
    try testing.expect(of == .failed);
    const f = try a.dupe(u8, of.failed.entry.?);
    // c: its write 2 for E is refused by the guard; it reloads, finds F's due, and runs it.
    const commits = w.mem.commits;
    c.rt().kick();
    try testing.expect(c.rt().failed == null);
    try testing.expectEqual(commits + 1, w.mem.commits);
    try testing.expect(!(try dueNow(a, c.store())));
    const at = try atPointer(a, &w.mem);
    try testing.expectEqualSlices(u8, f, at.tip);
    try testing.expect(at.done);
    try expectStepInvariant(a, c.store());
}

/// Ruling 8 (stage S2): the steps are the clock — the `kernel/step` ticks are 1..N with no gap,
/// each at position 0; every statement's tick is a step's; position 0 holds only the step's own
/// record, the same block under `kernel/step` and under `kernel/thread/<its thread>`.
fn expectStepInvariant(a: std.mem.Allocator, s: Store) !void {
    const steps = try s.events(a, .{ .name = logm.STEP_FACT });
    try testing.expect(steps.len > 0);
    for (steps, 1..) |r, i| {
        try testing.expectEqual(@as(i64, @intCast(i)), r.version.tick);
        try testing.expectEqual(@as(i64, 0), r.version.i);
        const t = Value.cidOf((try s.get(a, r.record)).?.get("thread")).?;
        var found = false;
        for (try s.events(a, .{ .name = try logm.threadFactName(a, t) })) |x| if (x.version.tick == r.version.tick) {
            try testing.expectEqualSlices(u8, r.record, x.record);
            found = true;
        };
        try testing.expect(found);
    }
    var at0: usize = 0;
    for (try s.events(a, .{ .name = "", .prefix = true })) |r| {
        try testing.expect(r.version.tick >= 1 and r.version.tick <= @as(i64, @intCast(steps.len)));
        if (r.version.i == 0) {
            try testing.expect(std.mem.eql(u8, r.name, logm.STEP_FACT) or std.mem.startsWith(u8, r.name, logm.THREAD_FACTS));
            try testing.expectEqualSlices(u8, steps[@intCast(r.version.tick - 1)].record, r.record);
            at0 += 1;
        }
    }
    try testing.expectEqual(2 * steps.len, at0);
}

test "stage S2 (ruling 8): after a mixed run — a request that waits and continues (on a signing round), a kernel command, a ping — the ticks are 1..N with no gap, every statement's tick has a step, and each step is one block under kernel/step and kernel/thread/<T>; the same after a replay and a rebuild" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const al = arena.allocator();
    var rs = std.array_list.Managed(Value).init(al);
    try rs.appendSlice(try readRows(al));
    for (try signRows(al, true)) |r| if (!std.mem.eql(u8, Value.str(r.get("path")) orelse "", "/kernel/route")) try rs.append(r);
    const sv = try row(al, &.{.{ "next", try strs(al, &.{grants.SIGNER}) }});
    var r = try ReadWorld.with(try World.initFull(testing.allocator, rs.items, true, &.{}, sv));
    defer r.deinit();
    const w = r.w;
    const a = w.a();
    // A request that waits on a signing thread, then continues on its answer.
    const x = try askSign(w, "/sign", try sigFrame(a), "m1");
    try expectHandedIn(try w.arrive(try handIn(a, kk().instance, x.s, try sigAnswer(a, SIGNED_DATA), "m2")));
    try testing.expectEqualStrings("finished", stateOf(try lastOf(w.store(), a, x.t)));
    // A kernel command.
    var body = cbor.MapBuilder.init(a);
    try body.put("op", S("add"));
    try body.put("row", try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/added") }, .{ "role", S("user") }, .{ "handler", S("next.main.handle") } }));
    try testing.expectEqualStrings("finished", (try w.arrive(try signedBy(a, kk().root, "/kernel/route", try cbor.encode(a, body.value()), "m3"))).state);
    // A ping.
    try follow(w, "chain", "chain/tip", "next/ev", "m4");
    _ = try r.chain.putFact(a, "chain/tip", try be8(a, 1), try chainRec(a, "chain/tip", &.{.{ "height", cbor.int(7) }}));
    const c = try w.rt.check(a, try pingArrival(w, "next/ev", "chain", "chain/tip"));
    try testing.expect((try w.commit(c.ready)) == .committed);
    try expectStepInvariant(a, w.store());
    try w.expectReplayAndRebuildSame();
    try expectStepInvariant(a, w.store());
}

test "stage S2 (ruling 2): every statement is heard, position 0 too — an `on` of kernel/thread/<T> hears each step of T after it, the step's record handed in" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const al = arena.allocator();
    var rs = std.array_list.Managed(Value).init(al);
    try rs.appendSlice(try signRows(al, true));
    try rs.append(try row(al, &.{ .{ "kind", S("request") }, .{ "path", S("/listen/on") }, .{ "role", S("user") }, .{ "handler", S("listen.on") } }));
    const sv = try row(al, &.{.{ "next", try strs(al, &.{grants.SIGNER}) }});
    const w = try World.initFull(testing.allocator, rs.items, true, &.{"listen"}, sv);
    defer w.deinit();
    const a = w.a();
    // T waits on the signing thread S; `listen` hears T's steps and S's from here on.
    const x = try askSign(w, "/sign", try sigFrame(a), "h1");
    const tn = try logm.threadFactName(a, x.t);
    const sn = try logm.threadFactName(a, x.s);
    try listenOn(w, tn, "h2");
    try listenOn(w, sn, "h3");
    try testing.expectEqual(@as(usize, 0), (try factsNamed(w, "listen/heard")).len);
    // The answer, in the order heard: S's `kernel.sign.end` (the handler first), T's step on the
    // outcome (S ended in it), then the hand-in's commit step (S's, write 1's: heard in write 2).
    _ = try w.arrive(try handIn(a, kk().instance, x.s, try sigAnswer(a, SIGNED_DATA), "h4"));
    const ts = try stepRows(w.store(), a, x.t);
    const ss = try stepRows(w.store(), a, x.s);
    try testing.expectEqual(@as(usize, 3), ts.len);
    try testing.expectEqual(@as(usize, 3), ss.len);
    const want = [_]storem.EventRow{ ss[2], ts[2], ss[1] };
    const heard = try factsNamed(w, "listen/heard");
    try testing.expectEqual(want.len, heard.len);
    for (heard, want) |h, s| {
        const hr = (try w.store().get(a, h.record)).?;
        try testing.expectEqualStrings(s.name, Value.str(hr.get("box")).?);
        try testing.expectEqualSlices(u8, (try w.store().bytes(a, s.record)).?, try cbor.encode(a, hr.get("record").?));
        try testing.expectEqualSlices(u8, s.record, Value.cidOf(hr.get("id")).?);
    }
    try w.expectReplayAndRebuildSame();
}

test "WP-K2: a store failure at the entry save ends the writer — nothing of it written" {
    const x = try world(true);
    defer x.deinit();
    const a = x.a();
    const cx = try x.check(try signedBy(a, kk().stranger, "/user", "x", "k2e3"));
    x.mem.refuse_at = x.mem.moved.items.len;
    x.mem.refuse_with = error.Store;
    const ox = try x.commit(cx.ready);
    try testing.expect(ox == .failed and ox.failed.err == error.Store);
    try testing.expect(x.mem.keys.batch == null); // the write's keys dropped
}

test "WP-K2: a COMMIT whose write 1 is refused writes nothing — no entry, no processing, nothing stated; a fresh writer's COMMIT of the same READY lands the entry, then its processing" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    const tip = try a.dupe(u8, w.mem.ptr().?);
    const keys = try keyDump(a, w.mem.backend());
    const facts = try w.facts();
    const c = try w.check(try signedBy(a, kk().stranger, "/ping", "", "k2p1"));
    const moves = w.mem.moved.items.len;
    w.mem.refuse_at = moves;
    w.mem.refuse_with = error.Store;
    const o = try w.commit(c.ready);
    try testing.expect(o == .failed);
    try testing.expectEqual(error.Store, o.failed.err);
    try testing.expectEqual(moves, w.mem.moved.items.len);
    try testing.expectEqualSlices(u8, tip, w.mem.ptr().?);
    try testing.expectEqualStrings(keys, try keyDump(a, w.mem.backend()));
    try testing.expectEqual(facts, try w.facts());

    // A fresh writer: the same READY commits — the entry saved, then processed (its facts stated then).
    var k = Kern{ .run = w.run };
    try testing.expect((try k.openWriter(w.mem.backend(), Kern.writerPeers(w))) == null);
    defer k.close();
    const o3 = try k.rt().commit(a, c.ready);
    try testing.expect(o3 == .committed);
    try testing.expectEqualSlices(u8, tip, Value.cidOf((try k.store().get(a, o3.committed.entry)).?.get("prev")).?);
    try testing.expectEqualSlices(u8, o3.committed.entry, w.mem.ptr().?);
    try testing.expect((try k.store().events(a, .{ .name = "", .prefix = true })).len > facts);
    try testing.expectEqual(moves + 1, w.mem.moved.items.len);
}

test "WP-K2 (PINNED, format 16): a COMMIT moves `log` exactly once — to its entry, in write 1; write 2 (its processing) leaves `log` where it is" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    const moves = w.mem.moved.items.len;
    const commits = w.mem.commits;
    const c = try w.arrive(try signedBy(a, kk().stranger, "/user", "pinned", "k2s1"));
    try testing.expectEqual(moves + 1, w.mem.moved.items.len);
    try testing.expectEqualSlices(u8, c.entry, w.mem.moved.items[moves]);
    const at = try atPointer(a, &w.mem);
    try testing.expectEqualSlices(u8, c.entry, at.tip);
    try testing.expect(at.done);
    // Two writes: the entry, then its processing.
    try testing.expectEqual(commits + 2, w.mem.commits);
}

// ---------------------------------------------------------------- design 2c: the handler leaves the commit (T0)

/// The steps a handler with a visible run count ran (a body "counted": "counted-run" on its stderr,
/// so on the step's line) — saved or not.
fn runs(w: *World) usize {
    var n: usize = 0;
    for (w.lines.items) |l| {
        if (std.mem.indexOf(u8, l, "counted-run") != null) n += 1;
    }
    return n;
}

/// The rows of `startRows` and `more`.
fn rowsWith(a: std.mem.Allocator, more: []const Value) ![]const Value {
    var rs = std.array_list.Managed(Value).init(a);
    try rs.appendSlice(try startRows(a));
    try rs.appendSlice(more);
    return rs.items;
}

test "design 2c (T0) — nothing of the handler runs before the entry's save: a COMMIT whose write 1 loses a condition (-3) answers again store with the handler run ZERO times, nothing written, named or stated; a lost condition reruns only the check, and the commit that lands runs the handler ONCE" {
    const w = try submitWorld(true);
    defer w.deinit();
    const a = w.a();
    const tip = try a.dupe(u8, w.mem.ptr().?);
    const keys = try keyDump(a, w.mem.backend());
    const facts = try w.facts();
    const arr = try w.arrival(try plain(a, "/submitcounted", try w.beef(0)), 0);
    const c = try w.rt.check(a, arr);
    try testing.expect(c == .ready);
    const asked1 = w.chain.asked.items.len;
    w.mem.condition_lost = true;
    try expectAgain(try w.commit(c.ready), .store);
    try testing.expectEqual(@as(usize, 0), runs(w));
    try testing.expectEqualSlices(u8, tip, w.mem.ptr().?);
    try testing.expectEqualStrings(keys, try keyDump(a, w.mem.backend()));
    try testing.expectEqual(@as(usize, 0), w.mem.parts.items.len);
    try testing.expectEqual(facts, try w.facts());
    try testing.expect(w.rt.failed == null);
    // Only the check runs again (the chain's reads asked again); the commit lands; the handler runs once.
    const asked2 = w.chain.asked.items.len;
    try testing.expect(asked2 > asked1);
    const c2 = try w.rt.check(a, arr);
    try testing.expect(w.chain.asked.items.len > asked2);
    const o = try w.commit(c2.ready);
    try testing.expect(o == .committed);
    try testing.expectEqualStrings("finished", o.committed.state);
    try testing.expectEqual(@as(usize, 1), runs(w));
    try testing.expectEqual(@as(usize, 1), w.mem.parts.items.len);
    // Write 1's slot taken first (`log` moved): again slot, nothing written, nothing run, the kernel
    // goes on; the same READY placed again lands (design 2b-2).
    const cx = try w.rt.check(a, try w.arrival(try plain(a, "/proven", "x"), 0));
    w.mem.refuse_at = w.mem.moved.items.len;
    w.mem.refuse_with = error.PointerMoved;
    try expectAgain(try w.commit(cx.ready), .slot);
    try testing.expect(w.rt.failed == null);
    try testing.expect((try w.commit(cx.ready)) == .committed);
    // Any other failure of write 1 still ends the writer, nothing of it written: the store's.
    w.mem.refuse_at = w.mem.moved.items.len;
    w.mem.refuse_with = error.Store;
    const f = try w.commit((try w.rt.check(a, try w.arrival(try plain(a, "/proven", "y"), 0))).ready);
    try testing.expect(f == .failed and f.failed.entry == null);
    try testing.expect(w.rt.failed != null);
}

test "design 2c (T0, O-7) — the COMMIT saves the entry alone, with its transaction and its commit step (write 1); a failure of its processing (write 2) leaves it saved and unprocessed: ERR_NOT_PROCESSED naming the entry, the writer stopped, nothing answered; the next writer's start processes it ONCE (not twice), its handler's step stated then; its keys equal a kernel's that never stopped, and a replay's and a rebuild's (one process path)" {
    const w = try submitWorld(true);
    defer w.deinit();
    const v = try submitWorld(true);
    defer v.deinit();
    const a = w.a();
    const arr = try w.arrival(try plain(a, "/submitcounted", try w.beef(0)), 0);
    const c = try w.rt.check(a, arr);
    w.mem.refuse_processing = error.Disk;
    const o = try w.commit(c.ready);
    try testing.expect(o == .failed);
    try testing.expectEqual(error.Disk, o.failed.err);
    const entry = try a.dupe(u8, o.failed.entry.?);
    const fv = try scheduler.failedValue(a, entry);
    try testing.expectEqualStrings("ERR_NOT_PROCESSED", Value.str(fv.get("code")).?);
    try testing.expectEqualSlices(u8, entry, Value.cidOf(fv.get("entry")).?);
    // Write 1 holds: `log` at the entry, its transaction named with it, its door as checked, its
    // commit step (the latest: its processing due).
    try testing.expectEqualSlices(u8, entry, w.mem.ptr().?);
    try testing.expectEqual(@as(usize, 1), w.mem.parts.items.len);
    try testing.expect((try w.store().get(a, entry)).?.get("door").?.get("tx") != null);
    const at = try atPointer(a, &w.mem);
    try testing.expectEqualSlices(u8, entry, at.tip);
    try testing.expect(!at.done);
    // The handler ran in write 2, which failed: nothing of it saved, answered or stated.
    try testing.expectEqual(@as(usize, 1), runs(w));
    const facts0 = try w.mark();
    try testing.expectEqual(at.tick, facts0);
    // O-7: this writer is stopped — a later COMMIT answers the failure, writing nothing; nothing skips the entry.
    try testing.expect(w.rt.failed != null);
    const later = try w.commit((try w.rt.check(a, try w.arrival(try plain(a, "/proven", "later"), 0))).ready);
    try testing.expect(later == .failed);
    try testing.expectEqualSlices(u8, entry, w.mem.ptr().?);
    try testing.expectEqual(at.tick, (try atPointer(a, &w.mem)).tick);

    // The next writer's start (the wasm `start` op: start, then kick) processes it, once.
    {
        var k = Kern{ .run = w.run };
        try testing.expect((try k.openWriter(w.mem.backend(), Kern.writerPeers(w))) == null);
        defer k.close();
        try k.rt().start();
        k.rt().kick();
        try testing.expect(k.rt().failed == null);
    }
    try testing.expectEqual(@as(usize, 2), runs(w));
    try testing.expect((try atPointer(a, &w.mem)).done);
    try testing.expectEqualSlices(u8, entry, w.mem.ptr().?);
    // The request's thread finished: its handler's step stated, once.
    const facts = try w.threadFactsSince(facts0);
    try testing.expectEqual(@as(usize, 1), facts.len);
    const thread = try threadOfFact(a, facts[0]);
    try testing.expectEqualSlices(u8, entry, Value.cidOf((try stepsOf(w.store(), a, thread))[0].get("in")).?);
    {
        var k = Kern{ .run = w.run };
        try testing.expect((try k.openWriter(w.mem.backend(), Kern.writerPeers(w))) == null);
        defer k.close();
        try testing.expectEqualStrings("finished", (try k.rt().answerOf(a, thread)).state);
        // A start again: nothing left, nothing run twice.
        try k.rt().start();
        k.rt().kick();
    }
    try testing.expectEqual(@as(usize, 2), runs(w));
    try testing.expectEqual(@as(usize, 1), (try w.threadFactsSince(facts0)).len);
    // The same arrival on a kernel that never stopped: the same entry, the same keys and pointers.
    const ov = try v.commit((try v.rt.check(a, arr)).ready);
    try testing.expect(ov == .committed);
    try testing.expectEqualSlices(u8, ov.committed.entry, entry);
    try testing.expectEqualSlices(u8, v.mem.ptr().?, w.mem.ptr().?);
    try testing.expectEqualStrings(try keyDump(a, v.mem.backend()), try keyDump(a, w.mem.backend()));
    try testing.expectEqualStrings(try ptrDump(a, &v.mem), try ptrDump(a, &w.mem));
    // Live, start, and replay and rebuild: one process path.
    try v.expectReplayAndRebuildSame();
}

test "design 2c (T0) — a handler's error is its own saved state: the entry and its transaction stay in the log; the thread errored in write 2 (its head move dropped); the COMMIT answers 500 from the thread" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const aa = arena.allocator();
    var rs = std.array_list.Managed(Value).init(aa);
    try rs.appendSlice(try submitRows(aa));
    try rs.append(try row(aa, &.{ .{ "kind", S("request") }, .{ "path", S("/submitboom") }, .{ "role", S("anyone") }, .{ "checks", try strs(aa, &.{ "chain.beef", "next.main.pass" }) }, .{ "handler", S("next.main.handle") } }));
    var sv = cbor.MapBuilder.init(aa);
    try sv.put("next", try strs(aa, &.{"chain"}));
    const w = try World.initFull(testing.allocator, rs.items, true, &.{}, sv.value());
    defer w.deinit();
    const a = w.a();
    const commits = w.mem.commits;
    const o = try w.arrive(try plain(a, "/submitboom", try w.beef(0)));
    try testing.expectEqualStrings("errored", o.state);
    try testing.expectEqual(@as(i128, 500), o.answer.?.status);
    try testing.expectEqual(commits + 2, w.mem.commits);
    // The entry and its transaction stay.
    try testing.expectEqualSlices(u8, o.entry, w.mem.ptr().?);
    try testing.expectEqual(@as(usize, 1), w.mem.parts.items.len);
    try testing.expect((try w.store().get(a, o.entry)).?.get("door").?.get("tx") != null);
    // The thread's state, saved: errored; what it did dropped.
    const tip = try lastOf(w.store(), a, o.thread.?);
    try testing.expectEqualStrings("errored", stateOf(tip));
    try testing.expect((try w.head("next/boomed")) == null);
    try testing.expect((try w.fileAt("next/boomed/v")) == null);
    try testing.expect((try atPointer(a, &w.mem)).done);
}

test "design 2c (T0) — a request returns to its client when its thread completes: at once (the COMMIT's own answer, for a handler and for a launcher whose child finishes in the same turn: the handler's runnable steps run right after write 1)" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    const now = try w.arrive(try signedBy(a, kk().stranger, "/user", "now", "ra1"));
    try testing.expectEqualStrings("finished", now.state);
    try testing.expectEqual(@as(i128, 200), now.answer.?.status);
    const l = try w.arrive(try signedBy(a, kk().stranger, "/launch", "", "ra2"));
    try testing.expectEqualStrings("finished", l.state);
    try testing.expectEqualStrings("child", Value.bytesOf((try bodyOf(a, l.answer)).get("resolved")).?);
    // The COMMIT answered both itself, from their threads' steps: the commit step and `start`; the
    // launcher's also `resumed`.
    try testing.expectEqual(@as(usize, 2), try w.threadFacts(now.thread.?));
    try testing.expectEqual(@as(usize, 3), try w.threadFacts(l.thread.?));
}

// ---------------------------------------------------------------- T1: a wait is the step's output

fn threadRows(a: std.mem.Allocator) ![]const Value {
    return rowsWith(a, &.{
        try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/launch-fail") }, .{ "role", S("user") }, .{ "handler", S("next.main.launch") } }),
        try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/launch-failchild") }, .{ "role", S("user") }, .{ "handler", S("next.main.launch") } }),
        try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/launch-failmid") }, .{ "role", S("user") }, .{ "handler", S("next.main.launch") } }),
        try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/launch-emit") }, .{ "role", S("user") }, .{ "handler", S("next.main.launch") } }),
        try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/awaitthread") }, .{ "role", S("user") }, .{ "handler", S("next.main.awaitthread") } }),
        try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/launch2") }, .{ "role", S("user") }, .{ "handler", S("next.main.launch2") } }),
        try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/fieldsrun") }, .{ "role", S("user") }, .{ "handler", S("next.main.fieldsrun") } }),
        try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/rand") }, .{ "role", S("user") }, .{ "handler", S("next.main.rand") } }),
        try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/twopings") }, .{ "role", S("user") }, .{ "handler", S("next.main.twopings") } }),
        try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/twice") }, .{ "role", S("user") }, .{ "handler", S("next.main.twice") } }),
        try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/again") }, .{ "role", S("user") }, .{ "handler", S("next.main.again") } }),
        try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/bad-shape") }, .{ "role", S("user") }, .{ "handler", S("next.main.bad") } }),
        try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/bad-empty") }, .{ "role", S("user") }, .{ "handler", S("next.main.bad") } }),
        try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/bad-nonthread") }, .{ "role", S("user") }, .{ "handler", S("next.main.bad") } }),
    });
}

fn threadWorld() !*World {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    return World.init(testing.allocator, try threadRows(arena.allocator()), true);
}

test "T1 (G2, Q-T5): a child's first step comes after its launcher's (tick); an ERRORED launcher's launches never open" {
    const w = try threadWorld();
    defer w.deinit();
    const a = w.a();
    const c = try w.arrive(try signedBy(a, kk().stranger, "/launch", "", "g2a"));
    const lr = try stepRows(w.store(), a, c.thread.?);
    const lu = try stepsOf(w.store(), a, c.thread.?);
    const child = Value.cidOf(lu[1].get("launched").?.array[0]).?;
    const cr = try stepRows(w.store(), a, child);
    try testing.expect(cr[0].version.tick > lr[1].version.tick);
    const before = (try threadsAll(w.store(), a)).len;
    const f = try w.arrive(try signedBy(a, kk().stranger, "/launch-fail", "", "g2b"));
    try testing.expectEqualStrings("errored", f.state);
    // The launcher's thread only: its launch never opened.
    try testing.expectEqual(before + 1, (try threadsAll(w.store(), a)).len);
    const fu = try stepsOf(w.store(), a, f.thread.?);
    try testing.expectEqual(@as(usize, 2), fu.len);
    try testing.expectEqual(@as(usize, 0), fu[1].get("launched").?.array.len);
}

test "N2: a child exiting 1 — the waiter's continuation names it failed {kind: \"failed\", message: <its last stderr line>}, and the waiter answers from it" {
    const w = try threadWorld();
    defer w.deinit();
    const a = w.a();
    const c = try w.arrive(try signedBy(a, kk().stranger, "/launch-failchild", "", "g3"));
    try testing.expectEqualStrings("finished", c.state);
    const b = try bodyOf(a, c.answer);
    try testing.expectEqualStrings("failed", Value.str(b.get("kind")).?);
    const msg = Value.str(b.get("errored")).?;
    try testing.expect(std.mem.indexOf(u8, msg, "failchild") != null);
    // The child's latest step: failed, its end the same failure; no vars.
    const lu = try stepsOf(w.store(), a, c.thread.?);
    const child = Value.cidOf(lu[1].get("end").?.get("continue").?.get("wait").?.array[0]).?;
    const ct = try lastOf(w.store(), w.a(), child);
    try testing.expectEqualStrings("errored", stateOf(ct));
    const f = try endOf(w.store(), a, ct, "failed");
    try testing.expectEqualStrings("failed", Value.str(f.get("kind")).?);
    try testing.expectEqualStrings(msg, Value.str(f.get("message")).?);
    try testing.expect(ct.get("vars") == null);
}

test "N3: a step that fails after emitting, moving a head and launching lands nothing — no fact, no launch opened, no head moved, its step failed with no vars; its kernel/thread/ fact is stated; the waiter runs with the failed outcome" {
    const w = try threadWorld();
    defer w.deinit();
    const a = w.a();
    const pings0 = (try w.store().events(a, .{ .name = "next/ping" })).len;
    const threads = (try threadsAll(w.store(), a)).len;
    const c = try w.arrive(try signedBy(a, kk().stranger, "/launch-failmid", "", "n3"));
    try testing.expectEqualStrings("finished", c.state);
    const b = try bodyOf(a, c.answer);
    try testing.expectEqualStrings("failed", Value.str(b.get("kind")).?);
    try testing.expect(std.mem.indexOf(u8, Value.str(b.get("errored")).?, "failmid") != null);
    const lu = try stepsOf(w.store(), a, c.thread.?);
    const mid = Value.cidOf(lu[1].get("end").?.get("continue").?.get("wait").?.array[0]).?;
    const mu = try stepsOf(w.store(), a, mid);
    try testing.expectEqual(@as(usize, 1), mu.len);
    try testing.expectEqualStrings("errored", stateOf(mu[0]));
    try testing.expectEqualStrings("failed", Value.str((try endOf(w.store(), a, mu[0], "failed")).get("kind")).?);
    try testing.expect(mu[0].get("vars") == null);
    try testing.expectEqual(@as(usize, 0), mu[0].get("stated").?.array.len);
    try testing.expectEqual(@as(usize, 0), mu[0].get("launched").?.array.len);
    // Two threads opened (the launcher and the failed child); its own launch never opened.
    try testing.expectEqual(threads + 2, (try threadsAll(w.store(), a)).len);
    try testing.expectEqual(pings0, (try w.store().events(a, .{ .name = "next/ping" })).len);
    try testing.expect((try w.head("next/failmid")) == null);
    try testing.expect((try w.fileAt("next/failmid/v")) == null);
    try testing.expectEqual(@as(usize, 1), try w.threadFacts(mid));
}

test "N4: fields carried — start's fields {n: 1, note} reach `next` intact, which answers {n: 2, note}; each step's record links the vars it leaves, the next step's `vars_in` the same" {
    const w = try threadWorld();
    defer w.deinit();
    const a = w.a();
    const c = try w.arrive(try signedBy(a, kk().stranger, "/fieldsrun", "a note", "n4"));
    try testing.expectEqualStrings("finished", c.state);
    const b = try bodyOf(a, c.answer);
    try testing.expectEqual(@as(i128, 2), Value.intOf(b.get("n")).?);
    try testing.expectEqualStrings("a note", Value.bytesOf(b.get("note")).?);
    const u = try stepsOf(w.store(), a, c.thread.?);
    try testing.expectEqual(@as(usize, 3), u.len);
    try testing.expect(u[0].get("vars") == null and u[1].get("vars_in") == null);
    for (u[1..], [_]i128{ 1, 2 }) |x, n| {
        const f = try cbor.decode(a, (try varsOf(w.store(), a, x)).?);
        try testing.expectEqual(n, Value.intOf(f.get("n")).?);
        try testing.expectEqualStrings("a note", Value.bytesOf(f.get("note")).?);
    }
    try testing.expectEqualSlices(u8, Value.cidOf(u[1].get("vars")).?, Value.cidOf(u[2].get("vars_in")).?);
    try testing.expectEqualStrings("next", Value.str(u[2].get("method")).?);
}

test "T1 (G4, Q-T3): a wait is the step's output — the step's emits and launches land with it, its state waiting; the method it names runs next" {
    const w = try threadWorld();
    defer w.deinit();
    const a = w.a();
    const c = try w.arrive(try signedBy(a, kk().stranger, "/launch-emit", "", "g4"));
    try testing.expectEqualStrings("finished", c.state);
    const u = (try stepsOf(w.store(), a, c.thread.?))[1..];
    try testing.expectEqual(@as(usize, 2), u.len);
    try testing.expectEqualStrings("waiting", stateOf(u[0]));
    try testing.expectEqual(@as(usize, 1), u[0].get("launched").?.array.len);
    // Its statements: the fact it emitted, then `kernel/await/<the child>`.
    const st = u[0].get("stated").?.array;
    try testing.expectEqual(@as(usize, 2), st.len);
    try testing.expect(std.mem.startsWith(u8, Value.str(st[1].get("name")).?, logm.AWAIT_FACTS));
    // The fact it emitted before the await is stated.
    const ec = itemValue(st[0]);
    var stated = false;
    for (try w.stated(0)) |r| if (std.mem.eql(u8, r.record, ec)) {
        stated = true;
    };
    try testing.expect(stated);
    // The wait names the launched thread; the head `resumed` moves is moved by the second step only.
    try testing.expectEqualSlices(u8, Value.cidOf(u[0].get("launched").?.array[0]).?, Value.cidOf(u[0].get("end").?.get("continue").?.get("wait").?.array[0]).?);
    try testing.expectEqualStrings("resumed", Value.str(u[0].get("end").?.get("continue").?.get("method")).?);
    // The head's move is a fact the second step stated (`kernel/head/next/after-await`): its
    // version the second step's tick, so who made it is that step (G4: its thread and its entry).
    const hf = try w.store().events(a, .{ .name = try logm.headFactName(a, "next/after-await") });
    try testing.expectEqual(@as(usize, 1), hf.len);
    const tr = try w.store().events(a, .{ .name = try logm.threadFactName(a, c.thread.?) });
    try testing.expectEqual(tr[2].version.tick, hf[0].version.tick);
    var named = false;
    for (u[1].get("stated").?.array) |x| if (std.mem.eql(u8, Value.str(x.get("name")).?, "kernel/head/next/after-await")) {
        named = true;
    };
    try testing.expect(named);
    try testing.expectEqualStrings("next", heads.ownerOf("next/after-await"));
    var after = cbor.MapBuilder.init(a);
    try after.put("after", S("resumed"));
    try testing.expectEqualSlices(u8, try cbor.encode(a, after.value()), (try w.fileAt("next/after-await/v")).?);
    try testing.expectEqualStrings("child", Value.bytesOf((try bodyOf(a, c.answer)).get("resolved")).?);
}

test "T1 (G5, Q-T4): a wait on a thread already at rest — all in at once: the waiter's next step runs in the same write, under the same entry" {
    const w = try threadWorld();
    defer w.deinit();
    const a = w.a();
    const l = try w.arrive(try signedBy(a, kk().stranger, "/launch-nowait", "", "g5a"));
    const child = Value.cidOf((try bodyOf(a, l.answer)).get("launched")).?;
    try testing.expectEqualStrings("finished", (try w.rt.answerOf(a, child)).state);
    const commits = w.mem.commits;
    const c = try w.arrive(try signedBy(a, kk().stranger, "/awaitthread", child, "g5b"));
    try testing.expectEqualStrings("finished", c.state);
    try testing.expectEqualStrings("child", Value.bytesOf((try bodyOf(a, c.answer)).get("resolved")).?);
    // Write 1 and write 2: both steps (waiting, then resumed) in write 2.
    try testing.expectEqual(commits + 2, w.mem.commits);
    const u = (try stepsOf(w.store(), a, c.thread.?))[1..];
    try testing.expectEqual(@as(usize, 2), u.len);
    try testing.expectEqualStrings("waiting", stateOf(u[0]));
    try testing.expectEqualSlices(u8, Value.cidOf(u[0].get("in")).?, Value.cidOf(u[1].get("in")).?);
}

test "N1: a wait on two launched threads — the method runs once, when both are done, its outcomes in the wait's order (child, child2), not the order they finished (child2 first); fields carried" {
    const w = try threadWorld();
    defer w.deinit();
    const a = w.a();
    const c = try w.arrive(try signedBy(a, kk().stranger, "/launch2", "", "g6"));
    try testing.expectEqualStrings("finished", c.state);
    const b = try bodyOf(a, c.answer);
    try testing.expectEqualStrings("child", Value.bytesOf(b.get("first")).?);
    try testing.expectEqualStrings("child2", Value.bytesOf(b.get("second")).?);
    try testing.expectEqual(@as(i128, 2), Value.intOf(b.get("step")).?);
    const u = (try stepsOf(w.store(), a, c.thread.?))[1..];
    try testing.expectEqual(@as(usize, 2), u.len);
    try testing.expectEqualStrings("waiting", stateOf(u[0]));
    try testing.expectEqualStrings("both", Value.str(u[1].get("method")).?);
    try testing.expectEqualStrings("finished", stateOf(u[1]));
    // child2 was launched first and finished first.
    const ws = u[0].get("end").?.get("continue").?.get("wait").?.array;
    const first = try stepRows(w.store(), a, Value.cidOf(ws[0]).?);
    const second = try stepRows(w.store(), a, Value.cidOf(ws[1]).?);
    try testing.expect(second[0].version.tick < first[0].version.tick);
}

test "D15: the same record stated by two threads under one entry fires a subscriber twice — each `on` thread's origin names its cause, the stating step (its thread; no step before: the stater's first) and the statement's place; its firing is {name, value: <link>} (objects: no copy); no tick, no entry in it" {
    const w = try threadWorld();
    defer w.deinit();
    const a = w.a();
    _ = try w.arrive(try signedBy(a, kk().stranger, "/on", "", "d15a"));
    const before = try threadsAll(w.store(), a);
    const c = try w.arrive(try signedBy(a, kk().stranger, "/twopings", "", "d15b"));
    try testing.expectEqualStrings("finished", c.state);
    const stated = try w.store().events(a, .{ .name = "next/ping" });
    try testing.expectEqual(@as(usize, 2), stated.len);
    try testing.expectEqualSlices(u8, stated[0].record, stated[1].record);
    // Two threads' statements: two steps, two ticks.
    try testing.expect(stated[0].version.tick != stated[1].version.tick);
    var fired: usize = 0;
    var causes: [2][]const u8 = undefined;
    for (try threadsAll(w.store(), a)) |t| {
        var old = false;
        for (before) |b| {
            if (std.mem.eql(u8, b, t)) old = true;
        }
        if (old) continue;
        const o = (try w.store().get(a, t)).?;
        if (!std.mem.eql(u8, Value.str(o.get("class")) orelse "", "onping")) continue;
        try testing.expect(o.get("launchedBy") == null and o.get("input") == null and o.get("version") == null);
        const f = o.get("arrival").?.get("firing").?;
        try testing.expectEqual(@as(usize, 2), f.map.len);
        try testing.expectEqualStrings("next/ping", Value.str(f.get("name")).?);
        try testing.expectEqualSlices(u8, stated[0].record, Value.cidOf(f.get("value")).?);
        const cause = o.get("cause").?;
        try testing.expectEqual(@as(usize, 2), cause.map.len);
        try testing.expect(cause.get("step") == null);
        try testing.expectEqual(@as(i128, 1), Value.intOf(cause.get("place")).?);
        causes[fired] = Value.cidOf(cause.get("thread")).?;
        try testing.expectEqualStrings("finished", stateOf(try lastOf(w.store(), w.a(), t)));
        fired += 1;
    }
    try testing.expectEqual(@as(usize, 2), fired);
    try testing.expect(!std.mem.eql(u8, causes[0], causes[1]));
    try w.expectReplayAndRebuildSame();
}

test "D3: two steps of one thread under one entry draw different random bytes (each step's seed is its thread and its step before); a replay and a rebuild draw the same" {
    const w = try threadWorld();
    defer w.deinit();
    const a = w.a();
    const c = try w.arrive(try signedBy(a, kk().stranger, "/rand", "", "d3"));
    try testing.expectEqualStrings("finished", c.state);
    const u = (try stepsOf(w.store(), a, c.thread.?))[1..];
    try testing.expectEqual(@as(usize, 2), u.len);
    try testing.expectEqualSlices(u8, Value.cidOf(u[0].get("in")).?, Value.cidOf(u[1].get("in")).?);
    const b = try bodyOf(a, c.answer);
    const first = Value.bytesOf(b.get("first")).?;
    const second = Value.bytesOf(b.get("second")).?;
    try testing.expectEqual(@as(usize, 16), first.len);
    try testing.expect(!std.mem.eql(u8, first, second));
    // The bytes are the log's: the same keys (each update, its answer with them) on a replay and a rebuild.
    try w.expectReplayAndRebuildSame();
}

/// The first `n` bytes a step seeded by (thread, before) draws (syscalls.Entropy, the one rule).
fn drawn(thread: []const u8, before: []const u8, comptime n: usize) [n]u8 {
    var r = @import("syscalls.zig").Entropy.seeded(thread, before);
    var out: [n]u8 = undefined;
    r.fill(&out);
    return out;
}

test "kernel-app stage 1: a step's random is its thread and its step before — the first handler step draws from (thread, its commit step), the next from (thread, the step before it); a rerun of the handler step (its write 2 cut off, run by the next writer) draws the same bytes as a kernel that never stopped" {
    const w = try threadWorld();
    defer w.deinit();
    const v = try threadWorld();
    defer v.deinit();
    const a = w.a();
    const arr = try w.arrival(try signedBy(a, kk().stranger, "/rand", "", "rerun"), 0);
    w.mem.refuse_processing = error.Disk;
    try testing.expect((try w.commit((try w.rt.check(a, arr)).ready)) == .failed);
    {
        var k = Kern{ .run = w.run };
        try testing.expect((try k.openWriter(w.mem.backend(), Kern.writerPeers(w))) == null);
        defer k.close();
        try k.rt().start();
        k.rt().kick();
        try testing.expect(k.rt().failed == null);
    }
    const ov = try v.commit((try v.rt.check(a, arr)).ready);
    try testing.expect(ov == .committed);
    const t = ov.committed.thread.?;
    const steps = try stepRows(w.store(), a, t);
    try testing.expectEqual(@as(usize, 3), steps.len);
    const b = try bodyOf(a, ov.committed.answer);
    const want1 = drawn(t, steps[0].record, 16);
    const want2 = drawn(t, steps[1].record, 16);
    try testing.expectEqualSlices(u8, &want1, Value.bytesOf(b.get("first")).?);
    try testing.expectEqualSlices(u8, &want2, Value.bytesOf(b.get("second")).?);
    // The rerun's answer is the same: the thread's last step's end on the writer that stopped.
    var k = Kern{ .run = w.run };
    try testing.expect((try k.openWriter(w.mem.backend(), Kern.writerPeers(w))) == null);
    defer k.close();
    const rb = try bodyOf(a, (try k.rt().answerOf(a, t)).answer);
    try testing.expectEqualSlices(u8, &want1, Value.bytesOf(rb.get("first")).?);
    try testing.expectEqualSlices(u8, &want2, Value.bytesOf(rb.get("second")).?);
    try testing.expectEqualStrings(try keyDump(a, v.mem.backend()), try keyDump(a, w.mem.backend()));
}

/// A launched thread's opening's cause: {thread, step?, place}.
fn causeOf(w: *World, t: []const u8) !Value {
    return (try w.store().get(w.a(), t)).?.get("cause").?;
}

test "kernel-app stage 1: two launches of the same thing in one step are two threads — their causes differ in place only (0, 1); both run" {
    const w = try threadWorld();
    defer w.deinit();
    const a = w.a();
    const c = try w.arrive(try signedBy(a, kk().stranger, "/twice", "", "tw"));
    try testing.expectEqualStrings("finished", c.state);
    const b = try bodyOf(a, c.answer);
    const x = Value.cidOf(b.get("a")).?;
    const y = Value.cidOf(b.get("b")).?;
    try testing.expect(!std.mem.eql(u8, x, y));
    const commit_step = (try stepRows(w.store(), a, c.thread.?))[0].record;
    for ([_][]const u8{ x, y }, 0..) |t, i| {
        const cause = try causeOf(w, t);
        try testing.expectEqualSlices(u8, c.thread.?, Value.cidOf(cause.get("thread")).?);
        try testing.expectEqualSlices(u8, commit_step, Value.cidOf(cause.get("step")).?);
        try testing.expectEqual(@as(i128, @intCast(i)), Value.intOf(cause.get("place")).?);
        try testing.expectEqualStrings("finished", stateOf(try lastOf(w.store(), a, t)));
    }
}

test "kernel-app stage 1: the same launch in two steps of one thread is two threads — their causes differ in the step before (the commit step; the start step)" {
    const w = try threadWorld();
    defer w.deinit();
    const a = w.a();
    const c = try w.arrive(try signedBy(a, kk().stranger, "/again", "", "ag"));
    try testing.expectEqualStrings("finished", c.state);
    const b = try bodyOf(a, c.answer);
    const x = Value.cidOf(b.get("first")).?;
    const y = Value.cidOf(b.get("second")).?;
    try testing.expect(!std.mem.eql(u8, x, y));
    const steps = try stepRows(w.store(), a, c.thread.?);
    const cx = try causeOf(w, x);
    const cy = try causeOf(w, y);
    try testing.expectEqualSlices(u8, steps[0].record, Value.cidOf(cx.get("step")).?);
    try testing.expectEqualSlices(u8, steps[1].record, Value.cidOf(cy.get("step")).?);
    try testing.expectEqual(@as(i128, 0), Value.intOf(cx.get("place")).?);
    try testing.expectEqual(@as(i128, 0), Value.intOf(cy.get("place")).?);
    try testing.expectEqualStrings("finished", stateOf(try lastOf(w.store(), a, y)));
}

test "kernel-app stage 1: a launch's ID and a step's draws do not move when other steps land first — a continuation whose step before landed before the two kernels differed (other requests landing between, a later tick) draws the same bytes and launches the same thread ID; (a thread's first handler step's case, whose step before is the commit step naming the entry, completes when entries go: stage 4)" {
    const w = try signWorld(true, true);
    defer w.deinit();
    const v = try signWorld(true, true);
    defer v.deinit();
    const a = w.a();
    const frame = try sigFrame(a);
    const xw = try askSign(w, "/signthen", frame, "st");
    const xv = try askSign(v, "/signthen", frame, "st");
    try testing.expectEqualSlices(u8, xw.t, xv.t);
    try testing.expectEqualSlices(u8, xw.s, xv.s);
    // On v, other requests land first.
    _ = try v.arrive(try signedBy(a, kk().stranger, "/oldwallet", "", "o1"));
    _ = try v.arrive(try signedBy(a, kk().stranger, "/oldwallet", "", "o2"));
    try expectHandedIn(try w.arrive(try handIn(a, kk().instance, xw.s, try sigAnswer(a, SIGNED_DATA), "sta")));
    try expectHandedIn(try v.arrive(try handIn(a, kk().instance, xv.s, try sigAnswer(a, SIGNED_DATA), "sta")));
    const rw = try stepRows(w.store(), a, xw.t);
    const rv = try stepRows(v.store(), a, xv.t);
    try testing.expectEqual(@as(usize, 3), rw.len);
    try testing.expect(rw[2].version.tick != rv[2].version.tick);
    try testing.expectEqualSlices(u8, rw[1].record, rv[1].record);
    const bw = try bodyOf(a, (try w.rt.answerOf(a, xw.t)).answer);
    const bv = try bodyOf(a, (try v.rt.answerOf(a, xv.t)).answer);
    try testing.expectEqualSlices(u8, Value.bytesOf(bw.get("drawn")).?, Value.bytesOf(bv.get("drawn")).?);
    try testing.expectEqualSlices(u8, &drawn(xw.t, rw[1].record, 16), Value.bytesOf(bw.get("drawn")).?);
    const lw = Value.cidOf(bw.get("launched")).?;
    try testing.expectEqualSlices(u8, lw, Value.cidOf(bv.get("launched")).?);
    try testing.expectEqualSlices(u8, rw[1].record, Value.cidOf((try causeOf(w, lw)).get("step")).?);
}

/// N9: the request thread at `path` errored with kind `failed`, its message holding `says`, nothing landed.
fn expectMalformed(w: *World, path: []const u8, says: []const u8, nonce: []const u8) !void {
    const a = w.a();
    const threads = (try threadsAll(w.store(), a)).len;
    const c = try w.arrive(try signedBy(a, kk().stranger, path, "", nonce));
    try testing.expectEqualStrings("errored", c.state);
    const tip = try lastOf(w.store(), w.a(), c.thread.?);
    const f = try endOf(w.store(), a, tip, "failed");
    try testing.expectEqualStrings("failed", Value.str(f.get("kind")).?);
    if (std.mem.indexOf(u8, Value.str(f.get("message")).?, says) == null) {
        std.debug.print("{s}: {s}\n", .{ path, Value.str(f.get("message")).? });
        return error.TestUnexpectedResult;
    }
    try testing.expect(tip.get("vars") == null);
    try testing.expectEqual(threads + 1, (try threadsAll(w.store(), a)).len);
}

test "N9: malformed outputs fail the thread with kind `failed` — stdout that is no {fields, next}, an empty wait, a wait naming a record that is no thread" {
    const w = try threadWorld();
    defer w.deinit();
    try expectMalformed(w, "/bad-shape", "the step's output is not {fields: bytes, next:", "n9a");
    try expectMalformed(w, "/bad-empty", "the step's wait names no thread", "n9b");
    try expectMalformed(w, "/bad-nonthread", "no thread of this instance", "n9c");
}

// ---------------------------------------------------------------- skein_boot (WP-K6b)
//
// The committed image cases of WP-K6a (boot_rules_test.zig's fixtures: images/default and the app
// copies under test/boot/) booted for real by session.boot — the logic skein_boot binds — into an
// in-memory store, then opened and asked for their routes, heads and grants.

const bt = @import("boot_rules_test.zig");
const br = @import("boot_rules.zig");

const BOOT_TIME = [2]i64{ 1764547200, 5 };

fn filesValue(a: std.mem.Allocator, files: []const br.File) !Value {
    const out = try a.alloc(Value, files.len);
    for (files, out) |f, *o| {
        var m = cbor.MapBuilder.init(a);
        try m.put("path", cbor.string(f.path));
        try m.put("mode", cbor.string(f.mode.text()));
        try m.put("blob", cbor.cidv(f.blob));
        o.* = m.value();
    }
    return .{ .array = out };
}

fn bootArgs(a: std.mem.Allocator, image: []const br.File, apps: []const br.AppFiles) !Value {
    var m = cbor.MapBuilder.init(a);
    try m.put("image", try filesValue(a, image));
    var am = cbor.MapBuilder.init(a);
    for (apps) |x| try am.put(x.entry, try filesValue(a, x.files));
    try m.put("apps", am.value());
    try m.put("identity", .{ .bytes = &bt.identity });
    try m.put("handle", cbor.string("a"));
    const t = try a.alloc(Value, 2);
    t[0] = cbor.int(BOOT_TIME[0]);
    t[1] = cbor.int(BOOT_TIME[1]);
    try m.put("time", .{ .array = t });
    return m.value();
}

/// session.boot over `dst` (an index loaded at its pointer, dropped after, as skein_boot does).
fn bootInto(a: std.mem.Allocator, r: *runner.Runner, dst: *Mem, src: *bt.Mem, args: Value) !session.Booted {
    const ix = try index.Index.init(testing.allocator, dst.backend(), false);
    defer ix.deinit();
    _ = try ix.load();
    return session.boot(testing.allocator, a, ix, r, .{ .ctx = dst }, src.source(), args);
}

fn booted(b: session.Booted) !session.Answer {
    return switch (b) {
        .ok => |x| x,
        .refused => |why| {
            std.debug.print("unexpected refusal: {s}\n", .{why});
            return error.TestUnexpectedResult;
        },
        .need => return error.TestUnexpectedResult,
    };
}

fn expectRefusedEmpty(b: session.Booted, want: []const u8, dst: *const Mem) !void {
    switch (b) {
        .refused => |why| if (std.mem.indexOf(u8, why, want) == null) {
            std.debug.print("refusal: {s}\ndoes not name: {s}\n", .{ why, want });
            return error.TestUnexpectedResult;
        },
        else => return error.TestUnexpectedResult,
    }
    try testing.expect(dst.ptr() == null);
    try testing.expectEqual(@as(u32, 0), dst.blocks.count());
}

/// The booted instance, opened as a writer: its route keys, in order.
fn routeKeys(a: std.mem.Allocator, k: *Kern) ![]const []const u8 {
    const rows = try dispatch.current(a, k.store(), null);
    const out = try a.alloc([]const u8, rows.len);
    for (rows, out) |x, *o| o.* = try std.fmt.allocPrint(a, "{s} {s}", .{ @tagName(x.kind), x.key });
    return out;
}

fn expectWriterAt(a: std.mem.Allocator, k: *Kern, dst: *Mem, ans: session.Answer) !void {
    try testing.expect((try k.openWriter(dst.backend(), .{ .ctx = dst })) == null);
    try testing.expect(try k.rt().genesisDone(a));
    try testing.expectEqual(@as(usize, 1), try logLen(a, k.store()));
    try testing.expectEqualSlices(u8, ans.entry, (try k.store().logTip(a)).?);
    try testing.expectEqualSlices(u8, ans.tree, (try heads.latest(a, k.store(), null, "main")).?);
    const g = (try logm.genesisOf(a, k.store()));
    try testing.expectEqualSlices(u8, ans.genesis, try cbor.cidOfValue(a, g));
}

test "K6b-1 skein_boot: the default image alone, and the overlay — booted, opened: routes, heads, genesis, no grants" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    var k = try Kern.fresh();
    var src = bt.Mem.init(a);

    // The default image alone.
    var d1 = Mem.init(testing.allocator);
    defer d1.deinit();
    var img = try bt.image(a, &src, null);
    const x1 = try booted(try bootInto(a, k.run, &d1, &src, try bootArgs(a, img.items(), &.{})));
    try testing.expectEqual(@as(usize, 0), x1.apps.len);
    try testing.expectEqualStrings("d626899d22cf53741fbf0b2a937d5bc82d57d96d", try std.fmt.allocPrint(a, "{x}", .{@import("tree.zig").gitDigest(x1.tree).?}));
    try testing.expectEqual(@as(usize, 1), d1.moved.items.len); // one write: entry 0 and its processing
    try expectWriterAt(a, &k, &d1, x1);
    const want1 = [_][]const u8{ "request /kernel/objects", "request /kernel/head", "request /kernel/route", "request /kernel/grant", "request /kernel/claim" };
    const got1 = try routeKeys(a, &k);
    try testing.expectEqual(want1.len, got1.len);
    for (want1, got1) |w, g| try testing.expectEqualStrings(w, g);
    try testing.expect(!try grants.hasRoot(a, k.store(), null));
    k.close();

    // The overlay alone (the chain slice: it asks the host's chain service; no app chain), regtest.
    var d2 = Mem.init(testing.allocator);
    defer d2.deinit();
    var ov = try bt.image(a, &src, "{\"install\": [\"../overlay\"]}");
    const overlay = try bt.entry(a, &src, "overlay");
    const x2 = try booted(try bootInto(a, k.run, &d2, &src, try bootArgs(a, ov.items(), &.{overlay})));
    try testing.expectEqual(@as(usize, 1), x2.apps.len);
    try testing.expectEqualStrings("overlay", x2.apps[0]);
    try expectWriterAt(a, &k, &d2, x2);
    const got2 = try routeKeys(a, &k);
    try testing.expectEqual(@as(usize, 20), got2.len);
    try testing.expectEqualStrings("request /overlay/submit", got2[5]);
    const rec_cid = (try heads.latest(a, k.store(), null, "overlay/app")).?;
    const rec = k.store().getOpt(a, rec_cid).?;
    try testing.expectEqualStrings("app", Value.str(rec.get("kind")).?);
    try testing.expectEqual(@as(usize, 4), rec.get("programs").?.map.len);
    for (rec.get("programs").?.map) |pe| {
        const pr = k.store().getOpt(a, pe.value.cid).?;
        try testing.expect(try k.store().has(pr.get("code").?.get("wasm").?.cid));
    }
    try testing.expect(try k.store().has(rec.get("tree").?.cid));
    try testing.expect(try grants.holdsService(a, k.store(), null, "overlay", grants.CHAIN));
    const g2 = try logm.genesisOf(a, k.store());
    for ([_][]const u8{ "domain", "defaults" }) |x| try testing.expect(g2.get(x) == null); // the host's domain and network are no instance's facts
    k.close();
}

test "K6b-2 skein_boot: signer + wallet + swap with a root row and the /kernel/sign row — rows, programs, calls, services" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    var k = try Kern.fresh();
    var src = bt.Mem.init(a);

    var d2 = Mem.init(testing.allocator);
    defer d2.deinit();
    const apps = [_]br.AppFiles{ try bt.entry(a, &src, "signer"), try bt.entry(a, &src, "wallet"), try bt.entry(a, &src, "swap") };
    var swap = try bt.image(a, &src,
        \\{"install": ["../signer", "../wallet", "../swap"],
        \\ "routes": [{"kind": "request", "path": "/kernel/sign", "role": "user", "handler": "kernel.sign"},
        \\            {"kind": "read", "path": "/", "prefix": true, "role": "anyone", "handler": "amm.config.serve", "root": "www", "index": "index.html"}]}
    );
    const x2 = try booted(try bootInto(a, k.run, &d2, &src, try bootArgs(a, swap.items(), &apps)));
    try expectWriterAt(a, &k, &d2, x2);
    try testing.expect(try grants.mayCall(a, k.store(), null, "amm", "signer", "*"));
    try testing.expect(try grants.mayCall(a, k.store(), null, "amm", "signer", "any name at all")); // "*": any
    try testing.expect(try grants.mayCall(a, k.store(), null, "amm", "wallet", "bsv"));
    try testing.expect(!try grants.mayCall(a, k.store(), null, "amm", "wallet", "bs"));
    try testing.expect(!try grants.mayCall(a, k.store(), null, "wallet", "amm", "bsv"));
    try testing.expect(try grants.holdsService(a, k.store(), null, "signer", "signer"));
    try testing.expect(try grants.holdsService(a, k.store(), null, "amm", "chain"));
    try testing.expect(!try grants.holdsService(a, k.store(), null, "wallet", "signer"));
    // Stage S4: each a fact of its own: `kernel/call/<caller>/<callee>/<name, hex>`, `kernel/service/<caller>/<service>`.
    try testing.expectEqual(@as(usize, 1), (try k.store().events(a, .{ .name = "kernel/call/amm/signer/2a", .latest = true })).len);
    try testing.expectEqual(@as(usize, 1), (try k.store().events(a, .{ .name = "kernel/service/amm/chain", .latest = true })).len);
    const rows = try dispatch.current(a, k.store(), null);
    const last = rows[rows.len - 1].value;
    try testing.expectEqualStrings("www", Value.str(last.get("root")).?);
    // Q-P2 (design 6): an image installing the signer app carries the answer row /kernel/sign (an app's
    // own rows cannot name a kernel handler).
    try testing.expectEqualStrings("kernel.sign", Value.str(rows[rows.len - 2].value.get("handler")).?);
    try testing.expectEqualStrings("index.html", Value.str(last.get("index")).?);
    k.close();
}

test "K6b-3 skein_boot: grants at birth (no claim row); a view at the booted state; the same args, the same instance" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    var k = try Kern.fresh();
    var src = bt.Mem.init(a);
    const k1 = "03" ++ "bb" ** 32;
    const k2 = "02" ++ "aa" ** 32;
    var img = try bt.image(a, &src, null);
    try img.set("etc/config.json", "{\"grants\": {\"root\": [\"" ++ k1 ++ "\", \"" ++ k2 ++ "\"]}}");
    const args = try bootArgs(a, img.items(), &.{});

    var d1 = Mem.init(testing.allocator);
    defer d1.deinit();
    const x1 = try booted(try bootInto(a, k.run, &d1, &src, args));
    try expectWriterAt(a, &k, &d1, x1);
    // Stage S4: two statements `kernel/grant/root/<key, hex>`, in the index's name order (byte order).
    const root = try k.store().events(a, .{ .name = "kernel/grant/root/", .prefix = true, .latest = true });
    try testing.expectEqual(@as(usize, 2), root.len);
    try testing.expectEqualStrings("kernel/grant/root/" ++ k2, root[0].name);
    try testing.expectEqualStrings("kernel/grant/root/" ++ k1, root[1].name);
    try testing.expect(try grants.hasRoot(a, k.store(), null));
    const keys = try routeKeys(a, &k);
    try testing.expectEqual(@as(usize, 4), keys.len);
    for (keys) |key| try testing.expect(!std.mem.eql(u8, key, "request /kernel/claim"));
    k.close();

    // A view at the booted state answers the same routes.
    try testing.expect((try k.openView(&d1, .{ .ctx = &d1 })) == null);
    const vk = try routeKeys(a, &k);
    try testing.expectEqual(keys.len, vk.len);
    for (keys, vk) |x, y| try testing.expectEqualStrings(x, y);
    k.close();

    // Deterministic: the same arguments into another empty store, the same instance.
    var d2 = Mem.init(testing.allocator);
    defer d2.deinit();
    const x2 = try booted(try bootInto(a, k.run, &d2, &src, args));
    try testing.expectEqualSlices(u8, x1.entry, x2.entry);
    try testing.expectEqualSlices(u8, x1.genesis, x2.genesis);
    try testing.expectEqualSlices(u8, d1.ptr().?, d2.ptr().?);
}

test "K6b-4 skein_boot: exactly the blocks the instance uses go into dst; the source is not changed" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    const k = try Kern.fresh();
    var src = bt.Mem.init(a);
    var img = try bt.image(a, &src, "{\"install\": [\"../signer\"]}");
    try img.add("node_modules/x", "ignored by the image rule");
    try img.add(".git", "gitdir: elsewhere");
    const ignored_blob = img.items()[img.items().len - 2].blob;
    const dotgit_blob = img.items()[img.items().len - 1].blob;
    const stray = try src.blob(a, "a block the host put that no file names");
    const chain = try bt.entry(a, &src, "signer");
    const in: br.Input = .{ .image = img.items(), .apps = &.{chain}, .identity = &bt.identity, .handle = "a", .time = .{ .sec = BOOT_TIME[0], .nsec = BOOT_TIME[1] } };
    const p = switch (try br.plan(a, in, src.source())) {
        .ok => |x| x,
        else => return error.TestUnexpectedResult,
    };
    const src_count = src.map.count();

    var d = Mem.init(testing.allocator);
    defer d.deinit();
    _ = try booted(try bootInto(a, k.run, &d, &src, try bootArgs(a, img.items(), &.{chain})));
    for (p.blobs) |c| try testing.expect(d.blocks.contains(c));
    for (p.blocks) |b| try testing.expectEqualSlices(u8, b.bytes, d.blocks.get(b.cid).?);
    for ([_][]const u8{ ignored_blob, dotgit_blob, stray }) |c| try testing.expect(!d.blocks.contains(c));
    // Every git object in dst is one the plan names (the rest are entry 0 and its processing's records).
    var it = d.blocks.keyIterator();
    while (it.next()) |c| if (cidm.codecOf(c.*) == cidm.GIT_RAW) {
        const named = for (p.blobs) |x| {
            if (std.mem.eql(u8, x, c.*)) break true;
        } else for (p.blocks) |b| {
            if (std.mem.eql(u8, b.cid, c.*)) break true;
        } else false;
        try testing.expect(named);
    };
    try testing.expectEqual(src_count, src.map.count());
}

test "K6b-5 skein_boot: every refusal and a need leave dst without a block or a pointer; a store with a log is refused" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    const k = try Kern.fresh();
    var src = bt.Mem.init(a);
    const chain = try bt.entry(a, &src, "signer");
    const overlay = try bt.entry(a, &src, "overlay");
    var img = try bt.image(a, &src, "{\"install\": [\"../signer\", \"../overlay\"]}");

    const Case = struct { args: Value, want: []const u8 };
    var cases = std.array_list.Managed(Case).init(a);
    // Malformed arguments.
    try cases.append(.{ .args = cbor.string("not a map"), .want = "args malformed" });
    // A blob the source does not hold.
    var missing = try bt.image(a, &src, null);
    try missing.list.append(.{ .path = "nowhere", .mode = .file, .blob = (try @import("tree.zig").hashBlob(a, "never put")).cid });
    try cases.append(.{ .args = try bootArgs(a, missing.items(), &.{}), .want = "blob" });
    // No etc/routes.json; a gone form.
    var none = bt.Files.init(a, &src);
    try none.add("SOUL.md", "x");
    try cases.append(.{ .args = try bootArgs(a, none.items(), &.{}), .want = "etc/routes.json: missing" });
    var gone = try bt.image(a, &src, null);
    try gone.add("etc/dispatch.json", "[]");
    try cases.append(.{ .args = try bootArgs(a, gone.items(), &.{}), .want = "etc/dispatch.json: the old form is gone" });
    // An unmet requires (the swap app without the wallet).
    var before = try bt.image(a, &src, "{\"install\": [\"../swap\"]}");
    try cases.append(.{ .args = try bootArgs(a, before.items(), &.{try bt.entry(a, &src, "swap")}), .want = "requires wallet/1" });
    // An inside entry given in apps.
    var inside = try bt.image(a, &src, "{\"install\": [\"apps/x\"]}");
    try inside.addAll(try bt.app(a, &src, "{}", &.{}));
    for (inside.list.items[inside.list.items.len - 1 ..]) |*f| f.path = "apps/x/etc/app.json";
    try cases.append(.{ .args = try bootArgs(a, inside.items(), &.{.{ .entry = "apps/x", .files = chain.files }}), .want = "is inside the image" });
    // A bad identity.
    const good = try bootArgs(a, img.items(), &.{ chain, overlay });
    const es = try a.dupe(cbor.Entry, good.map);
    for (es) |*e| if (std.mem.eql(u8, e.key, "identity")) {
        e.value = .{ .bytes = &([_]u8{0x04} ** 33) };
    };
    try cases.append(.{ .args = .{ .map = es }, .want = "identity: not a public key" });

    for (cases.items) |c| {
        var d = Mem.init(testing.allocator);
        defer d.deinit();
        expectRefusedEmpty(try bootInto(a, k.run, &d, &src, c.args), c.want, &d) catch |e| {
            std.debug.print("case: {s}\n", .{c.want});
            return e;
        };
    }

    // A need: nothing written; given the files, the same call makes the instance.
    var d = Mem.init(testing.allocator);
    defer d.deinit();
    switch (try bootInto(a, k.run, &d, &src, try bootArgs(a, img.items(), &.{chain}))) {
        .need => |n| {
            try testing.expectEqual(@as(usize, 1), n.len);
            try testing.expectEqualStrings("../overlay", n[0]);
        },
        else => return error.TestUnexpectedResult,
    }
    try testing.expect(d.ptr() == null);
    try testing.expectEqual(@as(u32, 0), d.blocks.count());
    _ = try booted(try bootInto(a, k.run, &d, &src, try bootArgs(a, img.items(), &.{ chain, overlay })));

    // dst holds an instance: refused, its pointer and blocks unchanged.
    const ptr = try a.dupe(u8, d.ptr().?);
    const count = d.blocks.count();
    switch (try bootInto(a, k.run, &d, &src, try bootArgs(a, img.items(), &.{ chain, overlay }))) {
        .refused => |why| try testing.expectEqualStrings(session.DST_NOT_EMPTY, why),
        else => return error.TestUnexpectedResult,
    }
    try testing.expectEqualSlices(u8, ptr, d.ptr().?);
    try testing.expectEqual(count, d.blocks.count());
}

test "K6b-6 skein_boot (WP-K2, format 14): its one write refused fails the boot — no pointer, no key (the engines roll its blocks back with it; this Mem writes blocks as they are put)" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    const k = try Kern.fresh();
    var src = bt.Mem.init(a);
    var img = try bt.image(a, &src, null);
    const args = try bootArgs(a, img.items(), &.{});

    var d1 = Mem.init(testing.allocator);
    defer d1.deinit();
    d1.refuse_at = 0;
    try testing.expectError(error.PointerMoved, bootInto(a, k.run, &d1, &src, args));
    try testing.expect(d1.ptr() == null);
    try testing.expectEqual(@as(usize, 0), d1.moved.items.len);
    try testing.expectEqualStrings("", try keyDump(a, d1.backend()));

    var d2 = Mem.init(testing.allocator);
    defer d2.deinit();
    d2.refuse_at = 0;
    d2.refuse_with = error.Store;
    try testing.expectError(error.Store, bootInto(a, k.run, &d2, &src, args));
    try testing.expect(d2.ptr() == null);
    try testing.expectEqualStrings("", try keyDump(a, d2.backend()));
    // Booted again into it (nothing of the failed write there): made, one move.
    _ = try booted(try bootInto(a, k.run, &d2, &src, args));
    try testing.expectEqual(@as(usize, 1), d2.moved.items.len);
}

// ---------------------------------------------------------------- WP-K9: what an open costs

/// WP-K9: commits of plain `/proven` requests until the log holds `n` entries (each its own body:
/// the same request twice is one thread, kernel-app stage 1).
fn growTo(w: *World, n: usize) !void {
    const a = w.a();
    var have = try logLen(a, w.store());
    while (have < n) : (have += 1) _ = try w.arrive(try plain(a, "/proven", try std.fmt.allocPrint(a, "k9-{d}", .{have})));
}

/// WP-K9: the blocks a fresh writer's open and close read over `w`'s store.
fn openReads(w: *World) !usize {
    var k = Kern{ .run = w.run };
    const before = w.mem.gets;
    try testing.expect((try k.openWriter(w.mem.backend(), Kern.writerPeers(w))) == null);
    k.close();
    return w.mem.gets - before;
}

/// WP-K9: the bound on the blocks a writer open reads (its position from keys, no block) — the first
/// step, entry 0 and the genesis (by one key, the first `kernel/step`), and what the session's open
/// reads besides.
const OPEN_BOUND = 8;

test "WP-K9: a writer open reads at most 8 blocks whatever the log's length — at 3, 64 and 1,100 entries; never a read of the whole log" {
    const w = try world(true);
    defer w.deinit();
    try growTo(w, 3);
    const small = try openReads(w);
    try testing.expect(small <= OPEN_BOUND);
    try growTo(w, 64);
    try testing.expect(try openReads(w) <= OPEN_BOUND);
    try growTo(w, 1100);
    const large = try openReads(w);
    try testing.expect(large <= OPEN_BOUND);
    try testing.expect(large <= small);
}

test "WP-K9: a view's CHECK finds the genesis by one lookup — genesisOf reads at most 6 blocks, and the CHECK reads no more at 1,100 entries than at 3 but for the maps' depth" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    var reads: [2]usize = undefined;
    for ([_]usize{ 3, 1100 }, 0..) |n, i| {
        try growTo(w, n);
        var k = Kern{ .run = w.run };
        try testing.expect((try k.openView(&w.mem, Kern.viewPeers(w))) == null);
        defer k.close();
        const g0 = w.mem.gets;
        _ = try logm.genesisOf(a, k.store());
        try testing.expect(w.mem.gets - g0 <= 6);
        const c0 = w.mem.gets;
        _ = try k.check(a, try w.arrival(try plain(a, "/proven", "view"), 0));
        reads[i] = w.mem.gets - c0;
    }
    try testing.expect(reads[1] <= reads[0] + 8);
}

test "WP-K9: genesisOf — a log with no step is EmptyLog; a first step whose entry names no genesis record is NoGenesis" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    var m = Mem.init(testing.allocator);
    defer m.deinit();
    const ix = try index.Index.init(testing.allocator, m.backend(), false);
    defer ix.deinit();
    try testing.expectError(error.EmptyLog, logm.genesisOf(a, ix.store()));
    var e = cbor.MapBuilder.init(a);
    try e.put("kind", S("log"));
    try e.put("prev", .null);
    try e.put("time", try stamp(a, 0));
    const ec = (try ix.store().logAppend(a, e.value())).ok;
    try testing.expectError(error.EmptyLog, logm.genesisOf(a, ix.store()));
    var r = cbor.MapBuilder.init(a);
    try r.put("thread", cbor.cidv(try ix.store().put(a, .{ .map = &.{} })));
    try r.put("in", cbor.cidv(ec));
    _ = try ix.store().stepPut(a, r.value());
    try testing.expectError(error.NoGenesis, logm.genesisOf(a, ix.store()));
}

/// WP-K9: the blocks a fresh writer's `start` reads (after its open).
fn startReads(w: *World) !usize {
    var k = Kern{ .run = w.run };
    try testing.expect((try k.openWriter(w.mem.backend(), Kern.writerPeers(w))) == null);
    defer k.close();
    const before = w.mem.gets;
    try k.rt().start();
    return w.mem.gets - before;
}

test "WP-K9: start reads the same blocks with 0 and with 200 threads waiting (on an unanswered signing thread)" {
    const w = try signWorld(true, true);
    defer w.deinit();
    const a = w.a();
    const none = try startReads(w);
    // One signing thread left unanswered, and 200 requests waiting on it (each stated it waits:
    // `kernel/await/<it>`): start reads none of them.
    const x = try askSign(w, "/sign", try sigFrame(a), "k9s");
    var nonce: [16]u8 = undefined;
    for (0..200) |i| {
        const c = try w.arrive(try signedBy(a, kk().stranger, "/awaitthread", x.s, try std.fmt.bufPrint(&nonce, "k9w{d}", .{i})));
        try testing.expectEqualStrings("waiting", c.state);
    }
    try testing.expect((try w.store().events(a, .{ .name = try logm.awaitFactName(a, x.s) })).len >= 200);
    const many = try startReads(w);
    try testing.expect(many <= none);
}

test "WP-K9: events latest on one name reads the name's last key only — the same row as the last of a whole read, with and without after" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    var nonce: [16]u8 = undefined;
    for (0..300) |i| _ = try w.arrive(try signedBy(a, kk().stranger, "/ping", "", try std.fmt.bufPrint(&nonce, "k9p{d}", .{i})));
    const s = w.store();
    const g0 = w.mem.rows;
    const last = try s.events(a, .{ .name = "next/ping", .latest = true });
    const latest_reads = w.mem.rows - g0;
    const g1 = w.mem.rows;
    const all = try s.events(a, .{ .name = "next/ping" });
    try testing.expectEqual(@as(usize, 300), all.len);
    try testing.expect(latest_reads <= 8);
    try testing.expect(latest_reads * 2 < w.mem.rows - g1); // a whole read of the name reads its every key
    try testing.expectEqual(@as(usize, 1), last.len);
    try testing.expectEqualSlices(u8, all[299].record, last[0].record);
    try testing.expectEqual(all[299].version.tick, last[0].version.tick);
    // after a version before the last: the last; after the last itself: none.
    const mid = try s.events(a, .{ .name = "next/ping", .latest = true, .after = all[150].version });
    try testing.expectEqualSlices(u8, all[299].record, mid[0].record);
    try testing.expectEqual(@as(usize, 0), (try s.events(a, .{ .name = "next/ping", .latest = true, .after = all[299].version })).len);
    // a name with none, and a name that is a prefix of another (no NUL in names: next/pin ≠ next/ping).
    try testing.expectEqual(@as(usize, 0), (try s.events(a, .{ .name = "next/pin", .latest = true })).len);
}

// ---------------------------------------------------------------- WP-S2: an events page costs the page

/// WP-S2: `n` `/ping` commits (each emits one `next/ping` fact).
fn pings(w: *World, n: usize, tag: []const u8) !void {
    const a = w.a();
    var nonce: [32]u8 = undefined;
    for (0..n) |i| _ = try w.arrive(try signedBy(a, kk().stranger, "/ping", "", try std.fmt.bufPrint(&nonce, "{s}{d}", .{ tag, i })));
}

test "WP-S2: events with limit on one name read the page, not the name — the first rows of a whole read, from the start and past after" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    try pings(w, 300, "s2p");
    const s = w.store();
    const g0 = w.mem.rows;
    const page = try s.events(a, .{ .name = "next/ping", .limit = 5 });
    const page_reads = w.mem.rows - g0;
    const g1 = w.mem.rows;
    const all = try s.events(a, .{ .name = "next/ping" });
    try testing.expectEqual(@as(usize, 300), all.len);
    try testing.expect(page_reads <= 10);
    try testing.expect(page_reads * 2 < w.mem.rows - g1); // a whole read of the name reads its every key
    try testing.expectEqual(@as(usize, 5), page.len);
    for (page, all[0..5]) |x, y| try testing.expectEqualSlices(u8, y.record, x.record);
    // past `after`: the next page; past the end: the rest; past the last: none.
    const next = try s.events(a, .{ .name = "next/ping", .limit = 5, .after = all[99].version });
    for (next, all[100..105]) |x, y| try testing.expectEqualSlices(u8, y.record, x.record);
    try testing.expectEqual(@as(usize, 5), next.len);
    try testing.expectEqual(@as(usize, 2), (try s.events(a, .{ .name = "next/ping", .limit = 5, .after = all[297].version })).len);
    try testing.expectEqual(@as(usize, 0), (try s.events(a, .{ .name = "next/ping", .limit = 5, .after = all[299].version })).len);
    try testing.expectEqual(@as(usize, 0), (try s.events(a, .{ .name = "next/pin", .limit = 5 })).len);
}

test "WP-S2: events — every after × limit × latest over one name, and the prefix reads, equal the whole read filtered" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    try pings(w, 40, "s2c");
    const s = w.store();
    const all = try s.events(a, .{ .name = "next/ping" });
    try testing.expectEqual(@as(usize, 40), all.len);
    const afters = [_]?usize{ null, 0, 7, 38, 39 };
    const limits = [_]?usize{ null, 1, 3, 40, 100 };
    for ([_]bool{ false, true }) |latest| for (afters) |af| for (limits) |lim| for ([_]bool{ false, true }) |by_prefix| {
        // The expected rows: those after `af`, the last with `latest`, the first `lim`.
        const from: usize = if (af) |x| x + 1 else 0;
        var want = all[from..];
        if (latest and want.len > 0) want = want[want.len - 1 ..];
        if (lim) |l| if (want.len > l) {
            want = want[0..l];
        };
        try s.commit(); // a cold read each time
        const got = try s.events(a, .{
            .name = if (by_prefix) "next/" else "next/ping",
            .prefix = by_prefix,
            .latest = latest,
            .limit = lim,
            .after = if (af) |x| all[x].version else null,
        });
        try testing.expectEqual(want.len, got.len);
        for (got, want) |x, y| {
            try testing.expectEqualSlices(u8, y.record, x.record);
            try testing.expectEqualStrings(y.name, x.name);
            try testing.expectEqual(y.version.tick, x.version.tick);
            try testing.expectEqual(y.version.i, x.version.i);
        }
    };
}

// ---------------------------------------------------------------- WP-K10: the headers a request record keeps

/// The record with its payload's headers replaced by `hs` (name, value).
fn withHeaders(a: std.mem.Allocator, rec: Value, hs: []const [2][]const u8) !Value {
    var h = cbor.MapBuilder.init(a);
    for (hs) |x| try h.put(x[0], S(x[1]));
    var p = cbor.MapBuilder.init(a);
    for (rec.get("payload").?.map) |e| try p.put(e.key, if (std.mem.eql(u8, e.key, "headers")) h.value() else e.value);
    var r = cbor.MapBuilder.init(a);
    for (rec.map) |e| try r.put(e.key, if (std.mem.eql(u8, e.key, "payload")) p.value() else e.value);
    return r.value();
}

/// What a host hands in beside the signed headers (mixed case, an x-bsv-auth-* one among them).
const k10_extras = [_][2][]const u8{
    .{ "Cookie", "a=1" },        .{ "User-Agent", "Go-http-client/1.1" }, .{ "Content-Type", "application/cbor; charset=x" },
    .{ "X-Bsv-Topic", "T" },     .{ "x-bsv-auth-nonce", "n" },            .{ "X-Aggregation", "yes" },
    .{ "if-none-match", "\"e\"" }, .{ "Accept-Encoding", "gzip" },
};
/// What the record keeps of them: the signed set, names lower-cased, values as given.
const k10_kept = [_][2][]const u8{ .{ "content-type", "application/cbor; charset=x" }, .{ "x-bsv-topic", "T" } };

fn expectKept(hs: ?Value) !void {
    const m = hs orelse return error.NoHeaders;
    try testing.expectEqual(@as(usize, k10_kept.len), m.map.len);
    for (k10_kept) |x| try testing.expectEqualStrings(x[1], Value.str(m.get(x[0])) orelse return error.Missing);
}

test "skein next (WP-K10): an unsigned request's unsigned headers are dropped at CHECK — the checks, READY, the logged entry and the handler see the signed set only" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    // A row with checks: READY and the logged record carry the kept headers only.
    const rec = try withHeaders(a, try plain(a, "/passed", "raw"), &k10_extras);
    const c = try w.check(rec);
    try testing.expect(c == .ready);
    try expectKept(c.ready.get("record").?.get("payload").?.get("headers"));
    const o = try w.commit(c.ready);
    try testing.expect(o == .committed);
    const e = (try w.store().get(a, o.committed.entry)).?;
    try expectKept((try w.store().get(a, Value.cidOf(e.get("request")).?)).?.get("payload").?.get("headers"));
    // The entry names the record as the kernel took it — the one built with the kept headers alone
    // (no check rewrote it: no `received`).
    const want_rc = try cbor.cidOfValue(a, try withHeaders(a, try plain(a, "/passed", "raw"), &k10_kept));
    try testing.expectEqualSlices(u8, want_rc, Value.cidOf(e.get("request")).?);
    try testing.expect(e.get("door").?.get("received") == null);
    // The handler's input and the logged record: /proven (a check that passes, the handler `handle`).
    const p = try w.arrive(try withHeaders(a, try plain(a, "/proven", "x"), &k10_extras));
    try testing.expectEqualStrings("finished", p.state);
    const pe = (try w.store().get(a, p.entry)).?;
    const named = Value.cidOf(pe.get("request")).?;
    try testing.expectEqualSlices(u8, try cbor.cidOfValue(a, try withHeaders(a, try plain(a, "/proven", "x"), &k10_kept)), named);
    try expectKept((try w.store().get(a, named)).?.get("payload").?.get("headers"));
    // Runtime stage B (objects, P2; kernel-app stage 1): the thread's opening holds that record's
    // hash (bytes, no copy); its steps carry the package's link.
    const origin = (try w.store().get(a, p.thread.?)).?;
    try testing.expectEqualSlices(u8, named, Value.bytesOf(origin.get("arrival").?.get("request")).?);
    const linked = Value.cidOf((try lastOf(w.store(), a, p.thread.?)).get("request")).?;
    try testing.expectEqualSlices(u8, named, linked);
    try expectKept((try w.store().get(a, linked)).?.get("payload").?.get("headers"));
}

test "skein next (WP-K10): a record already holding only signed, lower-case headers keeps its CID; two names alike once lower-cased are the host's defect" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    const rec = try withHeaders(a, try plain(a, "/proven", "same"), &k10_kept);
    const c = try w.arrive(rec);
    const e = (try w.store().get(a, c.entry)).?;
    try testing.expectEqualSlices(u8, try cbor.cidOfValue(a, rec), Value.cidOf(e.get("request")).?);
    const tip = try w.tip();
    const twice = try w.check(try withHeaders(a, try plain(a, "/proven", "twice"), &.{ .{ "Content-Type", "a/b" }, .{ "content-type", "a/b" } }));
    try testing.expect(twice == .invalid);
    // Two DROPPED names alike: both gone, no defect.
    try testing.expect((try w.check(try withHeaders(a, try plain(a, "/proven", "c"), &.{ .{ "Cookie", "a" }, .{ "cookie", "b" } }))) == .ready);
    try testing.expectEqualSlices(u8, tip, try w.tip());
}

test "skein next (WP-K10): a brc104 request with unsigned headers verifies over exactly what it signed and is logged without them; the same request with other unsigned headers is a replay" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    const rid = [_]u8{7} ** 32; // brc104By's requestId
    var hs: [k10_kept.len]authfetch.Header = undefined;
    for (k10_kept, 0..) |x, i| hs[i] = .{ .name = x[0], .value = x[1] };
    const signed_bytes = try authfetch.requestPayload(a, &rid, "POST", "/admin", "", &hs, "");
    const bare = try withHeaders(a, try brc104By(a, kk().admin, "/admin", "server-nonce", true), &k10_extras);
    // Signed over another payload: refused (the payload is what is checked).
    const no = try w.check(try brc104SignedOver(a, bare, kk().admin, try authfetch.requestPayload(a, &rid, "POST", "/admin", "", &.{.{ .name = "x-bsv-topic", .value = "U" }}, "")));
    try testing.expect(no == .refused and no.refused.status == 401);
    // Signed as a client signs it — over the signed headers alone: admitted, its principal the
    // client; logged with the kept headers only.
    const base = try brc104Signed(a, bare, kk().admin);
    try testing.expectEqualSlices(u8, signed_bytes, try brc104Bytes(a, base));
    const c = try w.arrive(base);
    try testing.expectEqualStrings("finished", c.state);
    const e = (try w.store().get(a, c.entry)).?;
    try testing.expectEqualSlices(u8, &kk().admin.public, Value.bytesOf(e.get("door").?.get("principal")).?);
    const named = Value.cidOf(e.get("request")).?;
    try testing.expectEqualSlices(u8, try cbor.cidOfValue(a, try withHeaders(a, base, &k10_kept)), named);
    try expectKept((try w.store().get(a, named)).?.get("payload").?.get("headers"));
    // The same signed request, other unsigned headers: the same record, refused as a replay.
    const again = try w.check(try withHeaders(a, base, &.{ .{ "cookie", "b=2" }, .{ "Accept", "*/*" }, .{ "Content-Type", "application/cbor; charset=x" }, .{ "x-bsv-topic", "T" } }));
    try testing.expect(again == .refused and std.mem.eql(u8, again.refused.code.?, "ERR_REPLAYED"));
}

test "skein next (WP-K10): a `signed` request is taken as it is — every header in it is signed; it verifies and is logged with them all" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    const p = (try withHeaders(a, try plain(a, "/user", "hi"), &k10_extras)).get("payload").?;
    const rec = try signedOver(a, kk().stranger, p, "k10-signed");
    const c = try w.arrive(rec);
    try testing.expectEqualStrings("finished", c.state);
    const e = (try w.store().get(a, c.entry)).?;
    try testing.expectEqualSlices(u8, &kk().stranger.public, Value.bytesOf(e.get("door").?.get("principal")).?);
    try testing.expectEqualSlices(u8, try cbor.cidOfValue(a, rec), Value.cidOf(e.get("request")).?);
    const hs = (try w.store().get(a, Value.cidOf(e.get("request")).?)).?.get("payload").?.get("headers").?;
    try testing.expectEqual(@as(usize, k10_extras.len), hs.map.len);
    try testing.expectEqualStrings("a=1", Value.str(hs.get("Cookie")).?);
    // Runtime stage B (objects, P2; kernel-app stage 1): the opening holds the record's hash; the
    // thread's steps carry the package's link.
    try testing.expectEqualSlices(u8, Value.cidOf(e.get("request")).?, Value.bytesOf((try w.store().get(a, c.thread.?)).?.get("arrival").?.get("request")).?);
    const linked = Value.cidOf((try lastOf(w.store(), a, c.thread.?)).get("request")).?;
    try testing.expectEqualSlices(u8, Value.cidOf(e.get("request")).?, linked);
    try testing.expectEqualStrings("Go-http-client/1.1", Value.str((try w.store().get(a, linked)).?.get("payload").?.get("headers").?.get("User-Agent")).?);
}

// ---------------------------------------------------------------- WP-K12: the replay key over what is signed

/// The record with one field of its signature set to `v`.
fn withSig(a: std.mem.Allocator, rec: Value, key: []const u8, v: Value) !Value {
    var s = cbor.MapBuilder.init(a);
    for (rec.get("signature").?.map) |e| try s.put(e.key, e.value);
    try s.put(key, v);
    var r = cbor.MapBuilder.init(a);
    for (rec.map) |e| try r.put(e.key, if (std.mem.eql(u8, e.key, "signature")) s.value() else e.value);
    return r.value();
}

/// The same ECDSA signature with its other S (n − s): DER of (r, n − s). Both verify.
fn otherS(a: std.mem.Allocator, der: []const u8) ![]u8 {
    var sig = try bsvz.primitives.ecdsa.Signature.fromDer(der);
    const n = std.mem.readInt(u256, &curve.Secp256k1.params().n, .big);
    std.mem.writeInt(u256, &sig.s, n - std.mem.readInt(u256, &sig.s, .big), .big);
    var buf: [bsvz.crypto.signature.max_der_signature_len]u8 = undefined;
    return a.dupe(u8, sig.toDer(&buf));
}

test "skein next (WP-K12): one brc104 request is admitted once — a content-type parameter copy, a re-encoded signature, a version copy are each 409; two honest requests that differ in their nonce pair are both admitted" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    const base = try brc104Signed(a, try withHeaders(a, try brc104By(a, kk().admin, "/admin", "server-nonce", true), &.{.{ "content-type", "application/cbor" }}), kk().admin);
    const first = try w.arrive(base);
    try testing.expectEqualStrings("finished", first.state);
    // The entry's door names the replay key: the CID of what the signature covers.
    const e = (try w.store().get(a, first.entry)).?;
    try testing.expectEqualSlices(u8, (try doorm.replayKey(a, base)).?, Value.cidOf(e.get("door").?.get("unique")).?);
    const copies = [_]Value{
        try withHeaders(a, base, &.{.{ "content-type", "application/cbor; charset=x" }}), // the signature covers the media type only
        try withSig(a, base, "signature", .{ .bytes = try otherS(a, Value.bytesOf(base.get("signature").?.get("signature")).?) }), // the other-S copy: it verifies (below)
        try withSig(a, base, "version", cbor.string("0.1x")), // no signature covers `version`
    };
    // The other-S copy verifies (bsvz's verifySignature takes either S) …
    try testing.expect((try doorm.verify(a, .{ .ctx = &w.wallet, .call = Wallet.call }, &kk().instance.public, copies[1])) == .ok);
    // … and every copy is the same signed request: refused.
    for (copies) |c| {
        try testing.expect(!std.mem.eql(u8, try cbor.cidOfValue(a, c), try cbor.cidOfValue(a, base))); // another record
        const r = try w.check(c);
        try testing.expect(r == .refused and std.mem.eql(u8, r.refused.code.?, "ERR_REPLAYED"));
    }
    // Another nonce pair is another signed request: admitted.
    const other = try w.arrive(try brc104Signed(a, try withHeaders(a, try brc104By(a, kk().admin, "/admin", "server-nonce-2", true), &.{.{ "content-type", "application/cbor" }}), kk().admin));
    try testing.expectEqualStrings("finished", other.state);
}

test "skein next (WP-K12): a `signed` request is admitted once — its other-S copy verifies and is 409" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    const rec = try signedOver(a, kk().stranger, (try plain(a, "/user", "hi")).get("payload").?, "k12-signed");
    const c = try w.arrive(rec);
    try testing.expectEqualStrings("finished", c.state);
    const flipped = try withSig(a, rec, "signature", .{ .bytes = try otherS(a, Value.bytesOf(rec.get("signature").?.get("signature")).?) });
    try testing.expect(!std.mem.eql(u8, try cbor.cidOfValue(a, flipped), try cbor.cidOfValue(a, rec)));
    // The copy verifies (bsvz's verifySignature takes either S) …
    try testing.expect((try doorm.verify(a, null, &kk().instance.public, flipped)) == .ok);
    // … and is the same signed request: refused.
    const r = try w.check(flipped);
    try testing.expect(r == .refused and std.mem.eql(u8, r.refused.code.?, "ERR_REPLAYED"));
}

// ---------------------------------------------------------------- the chain slice: the one read (K-2)
//
// `events` with a `source`: another instance (its handle) or `chain`, through the host's gate (here
// the test Mem's `sources`). The chain's facts as the host writes them: `v ‖ name ‖ 0 ‖ version`, the
// version an 8-byte big-endian counter per fact from 1; another instance's: its own index, the
// version its own key tail, tick ‖ i (stage S1: 16 bytes). A check, a read and a kernel call read a source; a step is refused it.

fn be8(a: std.mem.Allocator, n: u64) ![]u8 {
    const b = try a.alloc(u8, 8);
    std.mem.writeInt(u64, b[0..8], n, .big);
    return b;
}

/// A chain fact's record as the host writes it: {kind: "event", event: <name>, app: "chain", …}.
fn chainRec(a: std.mem.Allocator, name: []const u8, fields: []const struct { []const u8, Value }) !Value {
    var m = cbor.MapBuilder.init(a);
    try m.put("kind", S("event"));
    try m.put("event", S(name));
    try m.put("app", S("chain"));
    for (fields) |f| try m.put(f[0], f[1]);
    return m.value();
}

fn query(a: std.mem.Allocator, fields: []const struct { []const u8, Value }) !Value {
    return row(a, fields);
}

fn readRows(a: std.mem.Allocator) ![]const Value {
    var rs = std.array_list.Managed(Value).init(a);
    try rs.appendSlice(try startRows(a));
    const T = Value{ .bool = true };
    const tip = try query(a, &.{ .{ "source", S("chain") }, .{ "name", S("chain/tip") }, .{ "latest", T } });
    try rs.appendSlice(&.{
        try row(a, &.{ .{ "kind", S("read") }, .{ "path", S("/srcread") }, .{ "role", S("anyone") }, .{ "handler", S("next.main.srcevents") }, .{ "frame", tip } }),
        try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/srccheck") }, .{ "role", S("anyone") }, .{ "checks", try strs(a, &.{"next.main.srcevents"}) }, .{ "handler", S("next.main.handle") }, .{ "frame", try query(a, &.{ .{ "source", S("chain") }, .{ "prefix", S("chain/") } }) } }),
        try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/srcstep") }, .{ "role", S("user") }, .{ "handler", S("next.main.srcstep") }, .{ "frame", tip } }),
        try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/follow") }, .{ "role", S("user") }, .{ "handler", S("next.main.handle") } }),
        try row(a, &.{ .{ "kind", S("event") }, .{ "name", S("next/heard") }, .{ "handler", S("next.main.event") } }),
        try row(a, &.{ .{ "kind", S("event") }, .{ "name", S("next/heardno") }, .{ "checks", try strs(a, &.{"next.main.reject"}) }, .{ "handler", S("next.main.event") } }),
    });
    return rs.items;
}

/// A world reading two sources: `chain` (a Mem the test writes facts into) and `peer` (another world).
const ReadWorld = struct {
    w: *World,
    peer: *World,
    chain: *Mem,

    fn init() !ReadWorld {
        var arena = std.heap.ArenaAllocator.init(testing.allocator);
        defer arena.deinit();
        const w = try World.init(testing.allocator, try readRows(arena.allocator()), true);
        return with(w);
    }
    fn with(w: *World) !ReadWorld {
        const peer = try world(true);
        const chain = try testing.allocator.create(Mem);
        chain.* = Mem.init(testing.allocator);
        try w.mem.sources.put(testing.allocator, "chain", chain.backend());
        try w.mem.sources.put(testing.allocator, "peer", peer.mem.backend());
        return .{ .w = w, .peer = peer, .chain = chain };
    }
    fn deinit(r: *ReadWorld) void {
        r.w.deinit();
        r.peer.deinit();
        r.chain.deinit();
        testing.allocator.destroy(r.chain);
    }
};

/// A kernel call of `srcevents` with `q`: what it answered ({rows} | {error}).
fn srcCall(w: *World, q: Value) !Value {
    const a = w.a();
    const cr = try w.rt.call(a, w.prog, "srcevents", try cbor.encode(a, try row(a, &.{.{ "frame", q }})), null, 1);
    try testing.expect(cr.ok);
    return cbor.decode(a, (scheduler.Answer.of(a, cr.result) orelse return error.NoAnswer).body);
}

/// The in-step clock probe (test/call/clock.wasm) called at `now` 1 (kernel-app fuel stage): its fuel
/// and its two clock readings, pinned here and in the Go host's TestClockAdvancesWithFuel
/// (gohost/kernel/kernel_test.go) — the same program counts the same on every host, and the clock moves
/// with the fuel.
const CLOCK_FUEL: u64 = 80517;
const CLOCK_READ = "1000020 1080031";

test "fuel (kernel-app fuel stage): a call of clock.wasm uses the pinned fuel; its clock moves by the loop's fuel" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    const s = w.ix.store();
    const wasm = try std.Io.Dir.cwd().readFileAlloc(testing.io, "test/call/clock.wasm", a, .limited(1 << 22));
    const mc = try cidm.ofRaw(a, wasm);
    try s.putBlock(mc, wasm);
    var code = cbor.MapBuilder.init(a);
    try code.put("wasm", cbor.cidv(mc));
    var p = cbor.MapBuilder.init(a);
    try p.put("kind", cbor.string("program"));
    try p.put("name", cbor.string("clock"));
    try p.put("code", code.value());
    try p.put("inputs", .{ .map = &.{} });
    try p.put("services", .{ .array = &.{} });
    try p.put("description", cbor.string(""));
    const prog = try s.put(a, p.value());
    const cr = try w.rt.call(a, prog, "f", "", null, 1);
    try testing.expect(cr.ok);
    try testing.expectEqual(CLOCK_FUEL, cr.fuel);
    try testing.expectEqualStrings(CLOCK_READ, cr.result);
    var it = std.mem.splitScalar(u8, cr.result, ' ');
    const t0 = try std.fmt.parseInt(i64, it.next().?, 10);
    const t1 = try std.fmt.parseInt(i64, it.next().?, 10);
    try testing.expect(t1 - t0 >= 10000);
}

test "fuel (kernel-app fuel stage): a program the fuel compiler refuses installs, and its first run fails with the compiler's text" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    const s = w.ix.store();
    // A tag section (exceptions): a wasm feature the compiler does not count.
    const wasm = [_]u8{ 0, 0x61, 0x73, 0x6d, 1, 0, 0, 0, 1, 4, 1, 0x60, 0, 0, 13, 3, 1, 0, 0 };
    const mc = try cidm.ofRaw(a, &wasm);
    try s.putBlock(mc, &wasm);
    var code = cbor.MapBuilder.init(a);
    try code.put("wasm", cbor.cidv(mc));
    var p = cbor.MapBuilder.init(a);
    try p.put("kind", cbor.string("program"));
    try p.put("name", cbor.string("tagged"));
    try p.put("code", code.value());
    try p.put("inputs", .{ .map = &.{} });
    try p.put("services", .{ .array = &.{} });
    try p.put("description", cbor.string(""));
    const prog = try s.put(a, p.value());
    const cr = try w.rt.call(a, prog, "f", "", null, 1);
    try testing.expect(!cr.ok);
    try testing.expectEqualStrings(TAGGED_REFUSED, cr.err);
    try testing.expectEqual(@as(u64, 0), cr.fuel);
}

/// What a call of a program the fuel compiler refuses records — the same text on every host
/// (gohost/kernel kernel_test.go taggedRefused).
const TAGGED_REFUSED = "call f: WebAssembly.compile(): a wasm feature the fuel compiler does not count (exceptions, GC, typed function references, memory64, components)";

test "chain slice (K-2): events with source — the chain's facts and another instance's in a check, a read and a kernel call; after a version; latest and limit; an unknown source answered; nothing recorded" {
    var r = try ReadWorld.init();
    defer r.deinit();
    const w = r.w;
    const a = w.a();
    // The chain's facts: chain/tip at versions 1 and 2 (8-byte counters), one tx.
    const t1 = try r.chain.putFact(a, "chain/tip", try be8(a, 1), try chainRec(a, "chain/tip", &.{.{ "height", cbor.int(100) }}));
    const t2 = try r.chain.putFact(a, "chain/tip", try be8(a, 2), try chainRec(a, "chain/tip", &.{.{ "height", cbor.int(101) }}));
    _ = try r.chain.putFact(a, "chain/tx/ab", try be8(a, 1), try chainRec(a, "chain/tx/ab", &.{.{ "status", S("pending") }}));
    const before = try w.tip();
    // A kernel call: the whole name, in version order; each row {name, version, cid, record}.
    const all = (try srcCall(w, try query(a, &.{ .{ "source", S("chain") }, .{ "name", S("chain/tip") } }))).get("rows").?.array;
    try testing.expectEqual(@as(usize, 2), all.len);
    try testing.expectEqualSlices(u8, t1, all[0].get("cid").?.cid);
    try testing.expectEqualSlices(u8, try be8(a, 2), Value.bytesOf(all[1].get("version")).?);
    try testing.expectEqual(@as(i128, 101), all[1].get("record").?.get("height").?.int);
    try testing.expect(all[0].get("place") == null);
    // latest; after a version; limit.
    const latest = (try srcCall(w, try query(a, &.{ .{ "source", S("chain") }, .{ "name", S("chain/tip") }, .{ "latest", .{ .bool = true } } }))).get("rows").?.array;
    try testing.expectEqual(@as(usize, 1), latest.len);
    try testing.expectEqualSlices(u8, t2, latest[0].get("cid").?.cid);
    const after = (try srcCall(w, try query(a, &.{ .{ "source", S("chain") }, .{ "name", S("chain/tip") }, .{ "after", .{ .bytes = try be8(a, 1) } } }))).get("rows").?.array;
    try testing.expectEqual(@as(usize, 1), after.len);
    try testing.expectEqualSlices(u8, t2, after[0].get("cid").?.cid);
    const page = (try srcCall(w, try query(a, &.{ .{ "source", S("chain") }, .{ "name", S("chain/tip") }, .{ "limit", cbor.int(1) } }))).get("rows").?.array;
    try testing.expectEqualSlices(u8, t1, page[0].get("cid").?.cid);
    // A prefix spans names, in key order (name, then version).
    const pre = (try srcCall(w, try query(a, &.{ .{ "source", S("chain") }, .{ "prefix", S("chain/") }, .{ "latest", .{ .bool = true } } }))).get("rows").?.array;
    try testing.expectEqual(@as(usize, 2), pre.len);
    try testing.expectEqualStrings("chain/tip", pre[0].get("name").?.string);
    try testing.expectEqualStrings("chain/tx/ab", pre[1].get("name").?.string);
    // An own version ({tick, i}) is no source's `after`; an unknown source is answered.
    try testing.expect((try srcCall(w, try query(a, &.{ .{ "source", S("chain") }, .{ "name", S("chain/tip") }, .{ "after", try query(a, &.{ .{ "tick", cbor.int(1) }, .{ "i", cbor.int(0) } }) } }))).get("error") != null);
    try testing.expectEqualStrings("facts: source nobody: no such source", (try srcCall(w, try query(a, &.{ .{ "source", S("nobody") }, .{ "name", S("x") } }))).get("error").?.string);
    try testing.expect((try srcCall(w, try query(a, &.{ .{ "source", S("a/b") }, .{ "name", S("x") } }))).get("error") != null);
    // A read row.
    const rd = try w.check(try plain(a, "/srcread", ""));
    const rows = (try cbor.decode(a, rd.read.answer.body)).get("rows").?.array;
    try testing.expectEqual(@as(i128, 101), rows[0].get("record").?.get("height").?.int);
    // A check: what it saw (its refusal names it).
    const c = try w.check(try plain(a, "/srccheck", ""));
    try testing.expectEqualStrings("rows 3 chain/tx/ab", c.refused.reason);
    // Another instance: the peer's own facts, its own key tail (tick ‖ i) the version.
    _ = try r.peer.arrive(try signedBy(r.peer.a(), kk().stranger, "/ping", "", "pp1"));
    const pr = (try srcCall(w, try query(a, &.{ .{ "source", S("peer") }, .{ "name", S("next/ping") } }))).get("rows").?.array;
    try testing.expectEqual(@as(usize, 1), pr.len);
    try testing.expectEqual(@as(usize, 16), Value.bytesOf(pr[0].get("version")).?.len); // tick ‖ i
    try testing.expectEqualSlices(u8, before, try w.tip());
}

test "chain slice (K-2): a step reads only its own instance — events with a source refused there" {
    var r = try ReadWorld.init();
    defer r.deinit();
    const w = r.w;
    const a = w.a();
    _ = try r.chain.putFact(a, "chain/tip", try be8(a, 1), try chainRec(a, "chain/tip", &.{.{ "height", cbor.int(100) }}));
    const s = try w.arrive(try signedBy(a, kk().stranger, "/srcstep", "", "ss1"));
    try testing.expectEqualStrings("facts: source: a step reads only what its instance holds", (try bodyOf(a, s.answer)).get("error").?.string);
}

// ---------------------------------------------------------------- the chain module's checks and the commit's chain part (K-3)
//
// `chain.beef` runs the chain module in the kernel over the host's reads (Peers.chain; ChainHost
// stands in): on a pass the BEEF is taken apart into blocks READY carries and its pointer record
// names it (READY.tx, door.tx); COMMIT records it with the module (recordBeef) and hands the part on
// its one write (skein_store chain_part), which lands with the chain's conditions or not at all (K-5:
// -3 is `again`, rolled back in place: the host checks the arrival again and commits again).
// A rejection is the kernel operation `reject` (its test: "chain instance (B)" below).

fn submitRows(a: std.mem.Allocator) ![]const Value {
    var rs = std.array_list.Managed(Value).init(a);
    try rs.appendSlice(try startRows(a));
    try rs.appendSlice(&.{
        try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/submit") }, .{ "role", S("anyone") }, .{ "checks", try strs(a, &.{ "chain.beef", "next.main.pass" }) }, .{ "handler", S("next.main.handle") } }),
        try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/fake") }, .{ "role", S("anyone") }, .{ "checks", try strs(a, &.{"next.main.fakepass"}) }, .{ "handler", S("next.main.handle") } }),
        try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/twice") }, .{ "role", S("anyone") }, .{ "checks", try strs(a, &.{ "chain.beef", "chain.beef" }) }, .{ "handler", S("next.main.handle") } }),
        try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/submitcounted") }, .{ "role", S("anyone") }, .{ "checks", try strs(a, &.{ "chain.beef", "next.main.pass" }) }, .{ "handler", S("next.main.handle") } }),
    });
    return rs.items;
}

/// `next` asks the chain service (the genesis's `services: {next: ["chain"]}`) unless `granted` is false.
fn submitWorld(granted: bool) !*World {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const aa = arena.allocator();
    var sv = cbor.MapBuilder.init(aa);
    try sv.put("next", try strs(aa, &.{"chain"}));
    return World.initFull(testing.allocator, try submitRows(aa), true, &.{}, if (granted) sv.value() else null);
}

fn expectCheckFault(c: scheduler.Runtime.CheckOut, text: []const u8) !void {
    if (c != .refused) return error.TestUnexpectedResult;
    try testing.expectEqual(@as(i128, 500), c.refused.status);
    try testing.expectEqualStrings("ERR_CHECK", c.refused.code.?);
    testing.expect(std.mem.indexOf(u8, c.refused.reason, text) != null) catch |e| {
        std.debug.print("reason: {s}\n", .{c.refused.reason});
        return e;
    };
}

fn carriedIn(ready: Value, c: []const u8) ?[]const u8 {
    for (ready.get("blocks").?.array) |b| if (std.mem.eql(u8, b.get("cid").?.cid, c)) return Value.bytesOf(b.get("bytes"));
    return null;
}

test "chain module (K-3): a submit — chain.beef runs the module over the host's reads; READY.tx names the BEEF's pointer record (dag-cbor) and the txid; the BEEF taken apart into blocks READY carries; COMMIT hands the chain part on the one write; door.tx, door.blocks, door.relied; the handler ran; a commit without one hands none" {
    const w = try submitWorld(true);
    defer w.deinit();
    const a = w.a();
    const c = try w.check(try plain(a, "/submit", try w.beef(0)));
    try testing.expect(c == .ready);
    // The module read the header its BUMP names through the host.
    var header_read = false;
    for (0..w.chain.asked.items.len) |i| {
        const q = try w.asked(i);
        if (std.mem.eql(u8, Value.str(q.get("op")).?, "header") and Value.intOf(q.get("height")).? == 1) header_read = true;
    }
    try testing.expect(header_read);
    const tx = c.ready.get("tx").?;
    const ptr = tx.get("beef").?.cid;
    try testing.expectEqual(cidm.DAG_CBOR, cidm.codecOf(ptr));
    const hex = try w.chain.txidHex(0);
    try testing.expectEqualStrings(hex, &std.fmt.bytesToHex(Value.bytesOf(tx.get("txid")).?[0..32].*, .lower));
    // The pointer record and the spend's own bytes (under its bitcoin-tx CID) are carried.
    try testing.expect(carriedIn(c.ready, ptr) != null);
    const sp = try w.chain.spend(0);
    const spc = chainlib.store.hashCid(.tx, chainlib.beef.txidOf(sp));
    try testing.expectEqualSlices(u8, sp, carriedIn(c.ready, &spc).?);
    try testing.expect(!(try w.store().has(ptr))); // CHECK writes nothing
    // The scripts the check ran are the host's validated set now (Q-F).
    try testing.expect(w.chain.validated.contains(chainlib.beef.txidOf(sp)));
    const o = try w.commit(c.ready);
    try testing.expect(o == .committed);
    try testing.expectEqual(@as(i128, 200), o.committed.answer.?.status);
    const d = (try w.store().get(a, o.committed.entry)).?.get("door").?;
    try testing.expectEqualSlices(u8, ptr, d.get("tx").?.get("beef").?.cid);
    try testing.expectEqualSlices(u8, Value.bytesOf(tx.get("txid")).?, Value.bytesOf(d.get("tx").?.get("txid")).?);
    try testing.expect(hasCidIn(d.get("blocks").?.array, ptr));
    try testing.expect(try w.store().has(ptr));
    // door.relied: the chain recording's reliances on facts that hold (the header at the BUMP's height).
    const relied = d.get("relied").?.array;
    const on_header = for (relied) |r| {
        if (std.mem.eql(u8, Value.str(r.get("source")).?, "chain") and std.mem.eql(u8, Value.str(r.get("name")).?, "chain/header/0000000001")) break true;
    } else false;
    try testing.expect(on_header);
    // The part, handed on the write that moved `log` to the entry, once: the status fact among its writes.
    try testing.expectEqual(@as(usize, 1), w.mem.parts.items.len);
    try testing.expectEqualSlices(u8, o.committed.entry, w.mem.ptr().?);
    const names = try ChainHost.writes(a, w.mem.parts.items[0]);
    const status = try std.mem.concat(a, u8, &.{ "chain/tx/", hex });
    const writes_status = for (names) |n| {
        if (std.mem.eql(u8, n, status)) break true;
    } else false;
    try testing.expect(writes_status);
    // A commit that proved nothing hands nothing; a program's own claimed pass is never kept.
    _ = try w.arrive(try plain(a, "/proven", "p"));
    const f = try w.check(try plain(a, "/fake", "f"));
    try testing.expect(f.ready.get("tx") == null);
    _ = try w.commit(f.ready);
    try testing.expectEqual(@as(usize, 1), w.mem.parts.items.len);
    // COMMIT takes no tx a row does not ask for, and no READY of a chain.beef row without one.
    const c2 = try w.check(try plain(a, "/submit", try w.beef(1)));
    try testing.expect((try w.commit(try withField(a, c2.ready, "tx", null))) == .invalid);
    const p2 = try w.check(try plain(a, "/proven", "p2"));
    try testing.expect((try w.commit(try withField(a, p2.ready, "tx", c2.ready.get("tx").?))) == .invalid);
}

fn hasCidIn(list: []const Value, c: []const u8) bool {
    for (list) |x| if (Value.cidOf(x)) |y| if (std.mem.eql(u8, y, c)) return true;
    return false;
}

/// `m` with `key` set to `v` (null: removed).
fn withField(a: std.mem.Allocator, m: Value, key: []const u8, v: ?Value) !Value {
    var b = cbor.MapBuilder.init(a);
    for (m.map) |e| if (!std.mem.eql(u8, e.key, key)) try b.put(e.key, e.value);
    if (v) |x| try b.put(key, x);
    return b.value();
}

test "chain module (K-3): the module's refusal is the check's refusal exactly (chain.beef); every wiring fault is 500 ERR_CHECK with nothing kept or written — no grant, no chain, a failed read, malformed answers, two BEEFs" {
    const w = try submitWorld(true);
    defer w.deinit();
    const a = w.a();
    const tip = try a.dupe(u8, w.mem.ptr().?);
    // The module's refusals, as given.
    const r = try w.check(try plain(a, "/submit", "x"));
    try testing.expectEqual(@as(i128, 400), r.refused.status);
    try testing.expectEqualStrings("ERR_BEEF", r.refused.code.?);
    try testing.expectEqualStrings(chainlib.module.NOT_A_BEEF_BODY, r.refused.reason);
    // Malformed answers to the reads.
    for ([_][]const u8{ "\xff", try chain_peer.cv.encode(a, .{ .text = "x" }), try chain_peer.cv.encode(a, .{ .map = &.{} }) }) |bad| {
        w.chain.reply = bad;
        try expectCheckFault(try w.check(try plain(a, "/submit", try w.beef(0))), "check chain.beef: the chain: BadAnswer");
    }
    w.chain.reply = null;
    // A failed read; no chain.
    w.chain.fail = "the chain is down";
    try expectCheckFault(try w.check(try plain(a, "/submit", try w.beef(0))), "check chain.beef: the chain: the chain is down");
    w.chain.fail = null;
    const keep = w.rt.peers.chain;
    w.rt.peers.chain = null;
    try expectCheckFault(try w.check(try plain(a, "/submit", try w.beef(0))), "this host has no chain");
    w.rt.peers.chain = keep;
    // Two BEEFs in one arrival.
    try expectCheckFault(try w.check(try plain(a, "/twice", try w.beef(0))), "one BEEF per commit");
    try testing.expectEqualSlices(u8, tip, w.mem.ptr().?);
    try testing.expectEqual(@as(usize, 0), w.mem.parts.items.len);
    // No grant: the row's app does not hold the chain service; the chain is not read.
    const u = try submitWorld(false);
    defer u.deinit();
    try expectCheckFault(try u.check(try plain(u.a(), "/submit", try u.beef(0))), "the row's app (next) does not hold the chain service");
    try testing.expectEqual(@as(usize, 0), u.chain.asked.items.len);
}

// ---------------------------------------------------------------- the chain instance (B): kernel.reject
//
// plan-chain-instance.md section 11: a rejection is the kernel operation `reject`, honoured only in
// the instance whose genesis handle is `chain` — one rule (scheduler.zig rejectHere), asked at CHECK
// and again at COMMIT where the recording is made. No refusal at boot, none at `kernel.route`; the row
// names whatever role it is given. Elsewhere the row is refused when called: 403 ERR_FORBIDDEN.

fn rejectRow(a: std.mem.Allocator) !Value {
    return row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/kernel/reject") }, .{ "role", S("next.admin") }, .{ "handler", S("kernel.reject") } });
}

/// An instance of handle `handle` with the reject row among its genesis rows (its boot takes it).
fn rejectWorld(handle: []const u8) !*World {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const aa = arena.allocator();
    var rs = std.array_list.Managed(Value).init(aa);
    try rs.appendSlice(try startRows(aa));
    try rs.append(try rejectRow(aa));
    return World.initExtra(testing.allocator, rs.items, true, &.{}, null, .{ .handle = handle });
}

/// The rejection's body, dag-cbor {txid, reason}.
fn rejectBodyOf(a: std.mem.Allocator, txid: []const u8, reason: []const u8) ![]const u8 {
    var m = cbor.MapBuilder.init(a);
    try m.put("txid", S(txid));
    try m.put("reason", S(reason));
    return cbor.encode(a, m.value());
}

test "chain instance (B): kernel.reject is honoured only where the genesis handle is chain — at CHECK and again at COMMIT; elsewhere 403 ERR_FORBIDDEN, nothing written; no refusal at boot or kernel.route; in the chain instance the module's refusal is the operation's" {
    // Another instance: its boot took the row, and kernel.route adds it (any role): no refusal there.
    const w = try rejectWorld("t");
    defer w.deinit();
    const a = w.a();
    var add = cbor.MapBuilder.init(a);
    try add.put("op", S("add"));
    try add.put("row", try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/kernel/reject2") }, .{ "role", S("root") }, .{ "handler", S("kernel.reject") } }));
    const ro = try w.arrive(try signedBy(a, kk().root, "/kernel/route", try cbor.encode(a, add.value()), "rj0"));
    try testing.expectEqual(@as(i128, 200), ro.answer.?.status);
    // Called: refused at CHECK, 403 ERR_FORBIDDEN, the chain not asked, nothing written.
    const body = try rejectBodyOf(a, try w.chain.txidHex(3), "REJECTED");
    const tip = try w.tip();
    for ([_]struct { []const u8, Key }{ .{ "/kernel/reject", kk().admin }, .{ "/kernel/reject2", kk().root } }) |c| {
        const r = try w.check(try signedBy(a, c[1], c[0], body, try std.fmt.allocPrint(a, "rj{s}", .{c[0]})));
        try testing.expect(r == .refused);
        try testing.expectEqual(@as(i128, 403), r.refused.status);
        try testing.expectEqualStrings("ERR_FORBIDDEN", r.refused.code.?);
    }
    try testing.expectEqual(@as(usize, 0), w.chain.asked.items.len);
    // At COMMIT again: a READY naming the reject row (whatever led to it) is refused the same way.
    const ok_check = try w.check(try signedBy(a, kk().admin, "/admin", "", "rj1"));
    const forged = try withField(a, ok_check.ready, "row", try rejectRow(a));
    const co = try w.commit(forged);
    try testing.expect(co == .refused);
    try testing.expectEqual(@as(i128, 403), co.refused.status);
    try testing.expectEqualStrings("ERR_FORBIDDEN", co.refused.code.?);
    try testing.expectEqualSlices(u8, tip, try w.tip());
    try testing.expectEqual(@as(usize, 0), w.mem.parts.items.len);
    try testing.expectEqual(@as(usize, 0), w.chain.asked.items.len);

    // The chain instance: past the rule, the module decides — not held: 404 ERR_UNKNOWN, as given.
    const c = try rejectWorld(dispatch.CHAIN_INSTANCE);
    defer c.deinit();
    const ca = c.a();
    const cbody = try rejectBodyOf(ca, try c.chain.txidHex(3), "REJECTED");
    const rj = try c.check(try signedBy(ca, kk().admin, "/kernel/reject", cbody, "cr1"));
    try testing.expectEqual(@as(i128, 404), rj.refused.status);
    try testing.expectEqualStrings("ERR_UNKNOWN", rj.refused.code.?);
    try testing.expect(c.chain.asked.items.len > 0);
    // At COMMIT the rule passes and the recording runs: its refusal is the COMMIT's, nothing written.
    const cok = try c.check(try signedBy(ca, kk().admin, "/admin", "", "cr2"));
    const cco = try c.commit(try withField(ca, try withField(ca, cok.ready, "row", try rejectRow(ca)), "record", try signedBy(ca, kk().admin, "/kernel/reject", cbody, "cr3")));
    try testing.expect(cco == .refused);
    try testing.expectEqual(@as(i128, 404), cco.refused.status);
    try testing.expectEqual(@as(usize, 0), c.mem.parts.items.len);
    // A body that is not {txid, reason} dag-cbor: 400 ERR_BAD_REQUEST; the role gates it first.
    const rb = try c.check(try signedBy(ca, kk().admin, "/kernel/reject", "x", "cr4"));
    try testing.expectEqual(@as(i128, 400), rb.refused.status);
    try testing.expectEqualStrings("ERR_BAD_REQUEST", rb.refused.code.?);
    const rs = try c.check(try signedBy(ca, kk().stranger, "/kernel/reject", cbody, "cr5"));
    try testing.expectEqual(@as(i128, 403), rs.refused.status);
    // A failed read, no chain: 500 ERR_CHAIN.
    c.chain.fail = "the chain is down";
    const rf = try c.check(try signedBy(ca, kk().admin, "/kernel/reject", cbody, "cr6"));
    try testing.expectEqual(@as(i128, 500), rf.refused.status);
    try testing.expectEqualStrings("ERR_CHAIN", rf.refused.code.?);
    c.chain.fail = null;
    const keep = c.rt.peers.chain;
    c.rt.peers.chain = null;
    const rn = try c.check(try signedBy(ca, kk().admin, "/kernel/reject", cbody, "cr7"));
    try testing.expectEqualStrings("ERR_CHAIN", rn.refused.code.?);
    c.rt.peers.chain = keep;
}

test "chain module (K-3): a replay of a log with submit entries, and a rebuild in place, reproduce the same keys — the chain not read, no part handed" {
    const w = try submitWorld(true);
    defer w.deinit();
    const a = w.a();
    _ = try w.arrive(try plain(a, "/submit", try w.beef(0)));
    _ = try w.arrive(try plain(a, "/proven", "between"));
    _ = try w.arrive(try plain(a, "/submit", try w.beef(1)));
    const asked = w.chain.asked.items.len;
    try testing.expectEqual(@as(usize, 2), w.mem.parts.items.len);
    try w.expectReplayAndRebuildSame();
    try testing.expectEqual(asked, w.chain.asked.items.len);
    try testing.expectEqual(@as(usize, 2), w.mem.parts.items.len);
}

// ---------------------------------------------------------------- the chain slice: subscriptions and the ping (K-4)
//
// A subscription is a service request (plan-host-events.md section 9): the app calls `srv("sub",
// "<source>/<fact>", {route})` and the kernel states `kernel/srv/sub/<source>/<fact>` {from: <the app>,
// request: {route}} — each statement one subscription of its own; {route, end: true} ends that route's.
// The host's word {name: <route>, event: {source, fact}} only wakes the route. The kernel's own check
// (before the app's) reads the statements, then the fact from its source, and takes it only when newer
// than the version that route took last (the `taken` map, per route, written with the entry).

/// The app `next` states a subscription (or, `end`, ends its route's) by a /follow request.
fn followAs(w: *World, source: []const u8, fact: []const u8, route: []const u8, end: bool, nonce: []const u8) !void {
    const a = w.a();
    var b = cbor.MapBuilder.init(a);
    try b.put("source", S(source));
    try b.put("fact", S(fact));
    try b.put("route", S(route));
    if (end) try b.put("end", .{ .bool = true });
    const c = try w.arrive(try signedBy(a, kk().stranger, "/follow", try cbor.encode(a, b.value()), nonce));
    try testing.expectEqualStrings("finished", c.state);
}

fn follow(w: *World, source: []const u8, fact: []const u8, route: []const u8, nonce: []const u8) !void {
    return followAs(w, source, fact, route, false, nonce);
}

/// A ping: {name: <route>, event: {source, fact}, time}.
fn pingArrival(w: *World, route: []const u8, source: []const u8, fact: []const u8) !Value {
    const a = w.a();
    var ev = cbor.MapBuilder.init(a);
    try ev.put("source", S(source));
    try ev.put("fact", S(fact));
    var m = cbor.MapBuilder.init(a);
    try m.put("event", ev.value());
    try m.put("name", S(route));
    try m.put("time", try stamp(a, w.n));
    w.n += 1;
    return m.value();
}

/// A ping checked and committed.
fn land(w: *World, arrival: Value) !void {
    const c = try w.rt.check(w.a(), arrival);
    if (c != .ready) {
        if (c == .refused) std.debug.print("refused: {d} {s}\n", .{ c.refused.status, c.refused.reason });
        return error.NotReady;
    }
    if ((try w.commit(c.ready)) != .committed) return error.NotCommitted;
}

fn refusedAs(c: scheduler.Runtime.CheckOut, status: i128, code: []const u8) !void {
    if (c != .refused) {
        std.debug.print("not refused: {s}\n", .{@tagName(c)});
        return error.TestUnexpectedResult;
    }
    testing.expectEqual(status, c.refused.status) catch |e| {
        std.debug.print("refused {d} {s}: {s}\n", .{ c.refused.status, c.refused.code orelse "-", c.refused.reason });
        return e;
    };
    try testing.expectEqualStrings(code, c.refused.code.?);
}

test "chain slice (K-4): the ping — not subscribed 403, no fact 404, newer committed with door.read, the record kept and kernel/taken stated in the same write; the same version again 409; two raced: the second refused at COMMIT by kernel/taken (409 already-taken); a skipped version is fine; another route 403; an ended subscription 403" {
    var r = try ReadWorld.init();
    defer r.deinit();
    const w = r.w;
    const a = w.a();
    const tx = "chain/tx/ab";
    try refusedAs(try w.rt.check(a, try pingArrival(w, "next/heard", "chain", tx)), 403, "ERR_NOT_SUBSCRIBED");
    try follow(w, "chain", tx, "next/heard", "f1");
    try refusedAs(try w.rt.check(a, try pingArrival(w, "next/heard", "chain", tx)), 404, "ERR_NO_FACT");
    try follow(w, "nobody", tx, "next/heard", "f2");
    try refusedAs(try w.rt.check(a, try pingArrival(w, "next/heard", "nobody", tx)), 404, "ERR_NO_FACT");
    // Version 1: READY names what it read and carries the record; COMMIT writes it.
    const r1 = try r.chain.putFact(a, tx, try be8(a, 1), try chainRec(a, tx, &.{.{ "status", S("pending") }}));
    const c1 = try w.rt.check(a, try pingArrival(w, "next/heard", "chain", tx));
    try testing.expect(c1 == .ready);
    const rd = c1.ready.get("read").?;
    try testing.expectEqualStrings("chain", rd.get("source").?.string);
    try testing.expectEqualStrings(tx, rd.get("name").?.string);
    try testing.expectEqualSlices(u8, try be8(a, 1), Value.bytesOf(rd.get("version")).?);
    try testing.expectEqualSlices(u8, r1, rd.get("cid").?.cid);
    try testing.expect(!(try w.store().has(r1)));
    const o1 = try w.commit(c1.ready);
    try testing.expect(o1 == .committed);
    const e1 = (try w.store().get(a, o1.committed.entry)).?;
    const d1 = e1.get("door").?;
    try testing.expectEqualSlices(u8, try cbor.encode(a, rd), try cbor.encode(a, (try w.store().get(a, Value.cidOf(d1.get("read")).?)).?));
    try testing.expect(hasCidIn(d1.get("blocks").?.array, r1));
    try testing.expect(try w.store().has(r1));
    const pkg = try cbor.decode(a, (try w.fileAt("next/event/v")).?);
    try testing.expectEqualStrings("pending", pkg.get("record").?.get("status").?.string);
    try testing.expectEqualSlices(u8, try be8(a, 1), Value.bytesOf(pkg.get("version")).?);
    // door.received: the ping as it arrived.
    try testing.expect(d1.get("received") != null);
    const tk = (try takenOf(a, w.store(), "chain", tx, "next/heard")).?;
    try testing.expectEqualSlices(u8, try be8(a, 1), tk.version);
    try testing.expectEqualSlices(u8, o1.committed.entry, tk.entry);
    // The same version again: 409 at CHECK.
    try refusedAs(try w.rt.check(a, try pingArrival(w, "next/heard", "chain", tx)), 409, "ERR_NOT_NEWER");
    // Versions 2 and 3 land; two pings checked together both take 2 (after the first delivery,
    // every version after the one taken, in order: plan-chain-module Q-E, G8); the second is refused
    // at COMMIT.
    _ = try r.chain.putFact(a, tx, try be8(a, 2), try chainRec(a, tx, &.{.{ "status", S("seen") }}));
    _ = try r.chain.putFact(a, tx, try be8(a, 3), try chainRec(a, tx, &.{ .{ "status", S("mined") }, .{ "height", cbor.int(800000) } }));
    const ca = try w.rt.check(a, try pingArrival(w, "next/heard", "chain", tx));
    const pb = try pingArrival(w, "next/heard", "chain", tx);
    const cb = try w.rt.check(a, pb);
    try testing.expectEqualSlices(u8, try be8(a, 2), Value.bytesOf(ca.ready.get("read").?.get("version")).?);
    try testing.expect((try w.commit(ca.ready)) == .committed);
    // The first took version 2: the second's COMMIT is refused by kernel/taken,
    // nothing written; checked again it takes version 3, and then it is 409 ERR_NOT_NEWER.
    const tip = try w.tip();
    const late = try w.commit(cb.ready);
    try testing.expect(late == .refused);
    try testing.expectEqualStrings("already-taken", late.refused.code.?);
    try testing.expectEqualSlices(u8, tip, try w.tip());
    try testing.expectEqualSlices(u8, try be8(a, 2), (try takenOf(a, w.store(), "chain", tx, "next/heard")).?.version);
    const c3 = try w.rt.check(a, pb);
    try testing.expectEqualSlices(u8, try be8(a, 3), Value.bytesOf(c3.ready.get("read").?.get("version")).?);
    try testing.expect((try w.commit(c3.ready)) == .committed);
    try refusedAs(try w.rt.check(a, pb), 409, "ERR_NOT_NEWER");
    try testing.expectEqualSlices(u8, try be8(a, 3), (try takenOf(a, w.store(), "chain", tx, "next/heard")).?.version);
    // Another route than the subscription names; an app check refusing after the kernel's passed.
    _ = try r.chain.putFact(a, tx, try be8(a, 4), try chainRec(a, tx, &.{.{ "status", S("mined") }}));
    try refusedAs(try w.rt.check(a, try pingArrival(w, "next/ev", "chain", tx)), 403, "ERR_NOT_SUBSCRIBED");
    try follow(w, "chain", tx, "next/heardno", "f3");
    try refusedAs(try w.rt.check(a, try pingArrival(w, "next/heardno", "chain", tx)), 418, "ERR_NO");
    // Ended: a later statement that ends the route.
    try followAs(w, "chain", tx, "next/heardno", true, "f4");
    try refusedAs(try w.rt.check(a, try pingArrival(w, "next/heardno", "chain", tx)), 403, "ERR_NOT_SUBSCRIBED");
    try testing.expectEqualSlices(u8, try be8(a, 3), (try takenOf(a, w.store(), "chain", tx, "next/heard")).?.version);
}

test "chain slice (K-4): a ping from another instance — its fact's version is its own key tail (tick ‖ i); taken the same way" {
    var r = try ReadWorld.init();
    defer r.deinit();
    const w = r.w;
    const a = w.a();
    try follow(w, "peer", "next/ping", "next/heard", "fp1");
    _ = try r.peer.arrive(try signedBy(r.peer.a(), kk().stranger, "/ping", "", "pq1"));
    try land(w, try pingArrival(w, "next/heard", "peer", "next/ping"));
    const v1 = (try takenOf(a, w.store(), "peer", "next/ping", "next/heard")).?.version;
    try testing.expectEqual(@as(usize, 16), v1.len);
    try refusedAs(try w.rt.check(a, try pingArrival(w, "next/heard", "peer", "next/ping")), 409, "ERR_NOT_NEWER");
    _ = try r.peer.arrive(try signedBy(r.peer.a(), kk().stranger, "/ping", "", "pq2"));
    try land(w, try pingArrival(w, "next/heard", "peer", "next/ping"));
    try testing.expect(std.mem.order(u8, (try takenOf(a, w.store(), "peer", "next/ping", "next/heard")).?.version, v1) == .gt);
}

test "chain slice (K-4): what is gone is refused — an arrival naming service, place or blocks, an event that is no ping, a READY of an event naming no read; FORMAT 27 written" {
    var r = try ReadWorld.init();
    defer r.deinit();
    const w = r.w;
    const a = w.a();
    const base = try pingArrival(w, "next/heard", "chain", "chain/tip");
    for ([_][]const u8{ "service", "place", "blocks" }) |k| {
        const c = try w.rt.check(a, try withField(a, base, k, S("x")));
        try testing.expect(c == .invalid);
    }
    const old = try withField(a, base, "event", try row(a, &.{ .{ "kind", S("chain") }, .{ "height", cbor.int(7) } }));
    try testing.expect((try w.rt.check(a, old)) == .invalid);
    const extra = try withField(a, base, "event", try row(a, &.{ .{ "source", S("chain") }, .{ "fact", S("chain/tip") }, .{ "record", cbor.int(1) } }));
    try testing.expect((try w.rt.check(a, extra)) == .invalid);
    const seg = try withField(a, base, "event", try row(a, &.{ .{ "source", S("a/b") }, .{ "fact", S("chain/tip") } }));
    try testing.expect((try w.rt.check(a, seg)) == .invalid);
    // A READY of a ping without its read.
    try follow(w, "chain", "chain/tip", "next/heard", "g1");
    _ = try r.chain.putFact(a, "chain/tip", try be8(a, 1), try chainRec(a, "chain/tip", &.{.{ "height", cbor.int(1) }}));
    const c = try w.rt.check(a, try pingArrival(w, "next/heard", "chain", "chain/tip"));
    try testing.expect((try w.commit(try withField(a, c.ready, "read", null))) == .invalid);
    // A row field of the old shapes is refused by the row rule.
    try testing.expect((try dispatch.problem(a, try row(a, &.{ .{ "kind", S("event") }, .{ "name", S("next/x") }, .{ "service", S("chain") }, .{ "handler", S("next.main.event") } }))) != null);
    // The store's format.
    const f = (try w.mem.keys.get(a, "mformat")).?;
    try testing.expectEqual(@as(i128, 27), (try cbor.decode(a, f)).int);
    // A store of an older format — 26 (before runtime stage B: kernel facts holding hashes), 25
    // (before the step model: threads of `args`, `awaits`, `result`), 22 (before the chain module:
    // the BEEF a raw block, no door.relied) — is refused, nothing read of it (no migration).
    for ([_]i64{ 26, 25, 22 }) |older| {
        w.mem.keys.begin();
        try w.mem.keys.put("mformat", try cbor.encode(a, cbor.int(older)));
        try w.mem.keys.commit();
        var k = Kern{ .run = w.run };
        try testing.expectEqualStrings(index.OLD_FORMAT_REFUSAL, (try k.openWriter(w.mem.backend(), .{ .ctx = &w.mem })).?);
        try testing.expect(k.s == null);
    }
}

test "chain slice (K-4): a replay of a log with submit and ping entries, and a rebuild in place, reproduce the same keys — kernel/taken with them; no source read, the chain not asked" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const aa = arena.allocator();
    var rows = std.array_list.Managed(Value).init(aa);
    try rows.appendSlice(try readRows(aa));
    try rows.appendSlice((try submitRows(aa))[(try startRows(aa)).len..]);
    var sv = cbor.MapBuilder.init(aa);
    try sv.put("next", try strs(aa, &.{"chain"}));
    var r = try ReadWorld.with(try World.initFull(testing.allocator, rows.items, true, &.{}, sv.value()));
    defer r.deinit();
    const w = r.w;
    const a = w.a();
    _ = try w.arrive(try plain(a, "/submit", try w.beef(0)));
    try follow(w, "chain", "chain/tx/01", "next/heard", "h1");
    _ = try r.chain.putFact(a, "chain/tx/01", try be8(a, 1), try chainRec(a, "chain/tx/01", &.{.{ "status", S("pending") }}));
    try land(w, try pingArrival(w, "next/heard", "chain", "chain/tx/01"));
    _ = try r.chain.putFact(a, "chain/tx/01", try be8(a, 2), try chainRec(a, "chain/tx/01", &.{.{ "status", S("mined") }}));
    try land(w, try pingArrival(w, "next/heard", "chain", "chain/tx/01"));
    const asked = w.chain.asked.items.len;
    const reads = r.chain.rows;
    try w.expectReplayAndRebuildSame();
    try testing.expectEqual(asked, w.chain.asked.items.len);
    try testing.expectEqual(reads, r.chain.rows);
    try testing.expectEqualSlices(u8, try be8(a, 2), (try takenOf(a, w.store(), "chain", "chain/tx/01", "next/heard")).?.version);
}

// ---------------------------------------------------------------- plan-host-events.md section 9: the general service call
//
// `srv(service, path, record)`: the kernel states `kernel/srv/<service>/<path>` under its own name,
// {kind: "event", event, app: "kernel", from: <the calling app>, request: <the record>}, listed on the
// step's update as an emitted fact is. No permission check, no answer, no thread. A subscription is
// the request `sub`; each statement is one of its own, per route.

fn srvRows(a: std.mem.Allocator) ![]const Value {
    const T = Value{ .bool = true };
    var rs = std.array_list.Managed(Value).init(a);
    try rs.appendSlice(try readRows(a));
    try rs.appendSlice(&.{
        try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/srv") }, .{ "role", S("user") }, .{ "handler", S("next.main.srvstep") } }),
        try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/srvcall") }, .{ "role", S("user") }, .{ "handler", S("next.main.srvstep") }, .{ "incall", T } }),
        try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/srvcheck") }, .{ "role", S("anyone") }, .{ "checks", try strs(a, &.{"next.main.srvin"}) }, .{ "handler", S("next.main.handle") } }),
        try row(a, &.{ .{ "kind", S("read") }, .{ "path", S("/srvread") }, .{ "role", S("anyone") }, .{ "handler", S("next.main.srvin") } }),
        // The second app, `listen`: it states subscriptions of its own and takes deliveries at its route.
        try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/listen-follow") }, .{ "role", S("user") }, .{ "handler", S("listen.listen.follow") } }),
        try row(a, &.{ .{ "kind", S("event") }, .{ "name", S("listen/heard") }, .{ "handler", S("listen.listen.heard") } }),
    });
    return rs.items;
}

/// A world with `next` and `listen` installed, reading the sources `chain` and `peer`.
fn srvWorld() !ReadWorld {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    return ReadWorld.with(try World.initWith(testing.allocator, try srvRows(arena.allocator()), true, &.{"listen"}));
}

/// A srv request body {service, path, record}.
fn srvBody(a: std.mem.Allocator, service: []const u8, path: []const u8, record: Value) ![]const u8 {
    return cbor.encode(a, try row(a, &.{ .{ "service", S(service) }, .{ "path", S(path) }, .{ "record", record } }));
}

/// The app `listen` states a subscription (or, `end`, ends its route's) by its own request.
fn listenFollow(w: *World, source: []const u8, fact: []const u8, route: []const u8, end: bool, nonce: []const u8) !void {
    const a = w.a();
    var b = cbor.MapBuilder.init(a);
    try b.put("source", S(source));
    try b.put("fact", S(fact));
    try b.put("route", S(route));
    if (end) try b.put("end", .{ .bool = true });
    const c = try w.arrive(try signedBy(a, kk().stranger, "/listen-follow", try cbor.encode(a, b.value()), nonce));
    try testing.expect((try bodyOf(a, c.answer)).get("stated") != null);
}

/// The versions (8-byte counters) a route took from `source`'s `fact`, in log order (each entry's door.read).
fn takenBy(w: *World, route: []const u8, source: []const u8, fact: []const u8) ![]const u64 {
    const a = w.a();
    var out: std.ArrayListUnmanaged(u64) = .empty;
    for (try logEntries(a, w.store())) |ec| {
        const e = (try w.store().get(a, ec)).?;
        if (!std.mem.eql(u8, Value.str(e.get("name")) orelse "", route)) continue;
        const rd = (try w.store().get(a, Value.cidOf((e.get("door") orelse continue).get("read")) orelse continue)).?;
        if (!std.mem.eql(u8, rd.get("source").?.string, source) or !std.mem.eql(u8, rd.get("name").?.string, fact)) continue;
        try out.append(a, std.mem.readInt(u64, Value.bytesOf(rd.get("version")).?[0..8], .big));
    }
    return out.items;
}

test "plan-host-events 9: the general service call — a step (and its in-VM callee) states kernel/srv/<service>/<path> under the kernel's name, the calling app in `from`, the record as passed, listed on its update; no permission check; the shape refused; refused in a check, a read row and a kernel call; a replay and a rebuild derive the same" {
    var r = try srvWorld();
    defer r.deinit();
    const w = r.w;
    const a = w.a();
    const name = "kernel/srv/mail/box/abc";
    // From the step: any service, no grant asked.
    const c = try w.arrive(try signedBy(a, kk().stranger, "/srv", try srvBody(a, "mail", "box/abc", try row(a, &.{.{ "x", cbor.int(1) }})), "sv1"));
    try testing.expectEqualStrings("finished", c.state);
    try testing.expect((try bodyOf(a, c.answer)).get("stated") != null);
    const rows1 = try w.store().events(a, .{ .name = name });
    try testing.expectEqual(@as(usize, 1), rows1.len);
    // Runtime stage B (objects): the content {from, request}; the name is the row's.
    const rec = (try w.store().get(a, rows1[0].record)).?;
    try testing.expectEqual(@as(usize, 2), rec.map.len);
    try testing.expectEqualStrings(name, rows1[0].name);
    try testing.expectEqualStrings("next", rec.get("from").?.string);
    try testing.expectEqual(@as(i128, 1), rec.get("request").?.get("x").?.int);
    // Listed in the step's record, at its version: the step's tick, its position there (its index + 1).
    const u = try lastOf(w.store(), a, c.thread.?);
    const em = u.get("stated").?.array;
    try testing.expectEqual(@as(usize, 1), em.len);
    try testing.expectEqualSlices(u8, rows1[0].record, itemValue(em[0]));
    try testing.expectEqualStrings(name, Value.str(em[0].get("name")).?);
    try testing.expectEqual((try stepRows(w.store(), a, c.thread.?))[1].version.tick, rows1[0].version.tick);
    try testing.expectEqual(@as(i64, 1), rows1[0].version.i);
    // From an in-VM callee: the callee's app in `from`; a second statement under the name, kept beside the first.
    const cc = try w.arrive(try signedBy(a, kk().stranger, "/srvcall", try srvBody(a, "mail", "box/abc", try row(a, &.{.{ "x", cbor.int(2) }})), "sv2"));
    try testing.expect((try bodyOf(a, cc.answer)).get("stated") != null);
    const rows2 = try w.store().events(a, .{ .name = name });
    try testing.expectEqual(@as(usize, 2), rows2.len);
    const rec2 = (try w.store().get(a, rows2[1].record)).?;
    try testing.expectEqualStrings("next", rec2.get("from").?.string);
    try testing.expectEqual(@as(i128, 2), rec2.get("request").?.get("x").?.int);
    // The shape: the service one name segment, the path not empty, a fact's name; nothing stated.
    const facts = try w.facts();
    for ([_][2][]const u8{ .{ "", "x" }, .{ "a/b", "x" }, .{ "mail", "" }, .{ "mail", "x//y" }, .{ "mail", "x y" } }, 0..) |bad, i| {
        const b = try w.arrive(try signedBy(a, kk().stranger, "/srv", try srvBody(a, bad[0], bad[1], .null), try std.fmt.allocPrint(a, "svb{d}", .{i})));
        try testing.expect(std.mem.startsWith(u8, Value.str((try bodyOf(a, b.answer)).get("error")).?, "srv: "));
    }
    // (each refused request still states its own kernel/request/ and kernel/thread/ facts)
    try testing.expectEqual(@as(usize, 2), (try w.store().events(a, .{ .name = "kernel/srv/", .prefix = true })).len);
    try testing.expect(try w.facts() > facts);
    // Not in a check, a read row or a kernel call.
    const tip0 = try w.tip();
    const ck = try w.check(try plain(a, "/srvcheck", ""));
    try testing.expect(ck == .refused);
    try testing.expect(std.mem.indexOf(u8, ck.refused.reason, "srv: not in a check or a read") != null);
    const rd = try w.check(try plain(a, "/srvread", ""));
    try testing.expect(rd == .read);
    try testing.expect(std.mem.indexOf(u8, Value.str((try cbor.decode(a, rd.read.answer.body)).get("error")).?, "srv: not in a check or a read") != null);
    const kc = try w.rt.call(a, w.prog, "srvin", try srvBody(a, "mail", "box/abc", .null), null, 1);
    try testing.expect(kc.ok);
    try testing.expect(std.mem.indexOf(u8, (scheduler.Answer.of(a, kc.result) orelse return error.NoAnswer).body, "srv: not in a check or a read") != null);
    try testing.expectEqualSlices(u8, tip0, try w.tip());
    try testing.expectEqual(@as(usize, 2), (try w.store().events(a, .{ .name = "kernel/srv/", .prefix = true })).len);
    // A replay and a rebuild derive the kernel/srv/ facts from the log, at the same versions.
    try w.expectReplayAndRebuildSame();
    var mem2 = Mem.init(testing.allocator);
    defer mem2.deinit();
    try w.replayInto(&mem2);
    const ix2 = try index.Index.init(testing.allocator, mem2.backend(), false);
    defer ix2.deinit();
    try testing.expect(try ix2.load());
    const again = try ix2.store().events(a, .{ .name = name });
    try testing.expectEqual(@as(usize, 2), again.len);
    for (again, rows2) |x, y| {
        try testing.expectEqualSlices(u8, y.record, x.record);
        try testing.expect(x.version.order(y.version) == .eq);
    }
}

test "plan-host-events 9: two apps follow one fact — two statements under kernel/srv/sub/<source>/<fact>, both live; each route takes each version once, in order; a repeat to one route is ERR_NOT_NEWER while the other still takes it; ending one route leaves the other live; a route nobody stated is ERR_NOT_SUBSCRIBED; a rebuild reproduces the statements and the per-route marks" {
    var r = try srvWorld();
    defer r.deinit();
    const w = r.w;
    const a = w.a();
    const tx = "chain/tx/ab";
    const sub = "kernel/srv/sub/chain/chain/tx/ab";
    // Nobody stated either route.
    try refusedAs(try w.rt.check(a, try pingArrival(w, "next/heard", "chain", tx)), 403, "ERR_NOT_SUBSCRIBED");
    try refusedAs(try w.rt.check(a, try pingArrival(w, "listen/heard", "chain", tx)), 403, "ERR_NOT_SUBSCRIBED");
    // `next` and `listen` each state a subscription: two statements under the one name, no app in it.
    try follow(w, "chain", tx, "next/heard", "t1");
    try listenFollow(w, "chain", tx, "listen/heard", false, "t2");
    const stmts = try w.store().events(a, .{ .name = sub });
    try testing.expectEqual(@as(usize, 2), stmts.len);
    try testing.expectEqualStrings("next", (try w.store().get(a, stmts[0].record)).?.get("from").?.string);
    try testing.expectEqualStrings("listen", (try w.store().get(a, stmts[1].record)).?.get("from").?.string);
    try testing.expectEqualStrings("listen/heard", (try w.store().get(a, stmts[1].record)).?.get("request").?.get("route").?.string);
    // A route no statement names is not subscribed.
    try refusedAs(try w.rt.check(a, try pingArrival(w, "next/heardno", "chain", tx)), 403, "ERR_NOT_SUBSCRIBED");
    // Version 1: each route takes it (a route's first delivery is the latest version); then version
    // 2: `next`'s route takes it, each delivery its own entry.
    _ = try r.chain.putFact(a, tx, try be8(a, 1), try chainRec(a, tx, &.{.{ "status", S("pending") }}));
    try land(w, try pingArrival(w, "next/heard", "chain", tx));
    try land(w, try pingArrival(w, "listen/heard", "chain", tx));
    _ = try r.chain.putFact(a, tx, try be8(a, 2), try chainRec(a, tx, &.{.{ "status", S("mined") }}));
    try land(w, try pingArrival(w, "next/heard", "chain", tx));
    // A repeat to `next`'s route: nothing after the one it took; `listen`'s still takes 2.
    try refusedAs(try w.rt.check(a, try pingArrival(w, "next/heard", "chain", tx)), 409, "ERR_NOT_NEWER");
    try land(w, try pingArrival(w, "listen/heard", "chain", tx));
    try refusedAs(try w.rt.check(a, try pingArrival(w, "listen/heard", "chain", tx)), 409, "ERR_NOT_NEWER");
    try testing.expectEqualSlices(u64, &.{ 1, 2 }, try takenBy(w, "next/heard", "chain", tx));
    try testing.expectEqualSlices(u64, &.{ 1, 2 }, try takenBy(w, "listen/heard", "chain", tx));
    try testing.expectEqualSlices(u8, try be8(a, 2), (try takenOf(a, w.store(), "chain", tx, "next/heard")).?.version);
    try testing.expectEqualSlices(u8, try be8(a, 2), (try takenOf(a, w.store(), "chain", tx, "listen/heard")).?.version);
    // Each handler ran on each delivery: listen's reaction emitted listen/heard twice.
    try testing.expectEqual(@as(usize, 2), (try factsNamed(w, "listen/heard")).len);
    // `next` ends its route: a third statement; listen's stays live and takes version 3.
    try followAs(w, "chain", tx, "next/heard", true, "t3");
    try testing.expectEqual(@as(usize, 3), (try w.store().events(a, .{ .name = sub })).len);
    _ = try r.chain.putFact(a, tx, try be8(a, 3), try chainRec(a, tx, &.{.{ "status", S("final") }}));
    try refusedAs(try w.rt.check(a, try pingArrival(w, "next/heard", "chain", tx)), 403, "ERR_NOT_SUBSCRIBED");
    try land(w, try pingArrival(w, "listen/heard", "chain", tx));
    try testing.expectEqualSlices(u64, &.{ 1, 2, 3 }, try takenBy(w, "listen/heard", "chain", tx));
    // Stated again, `next`'s route is live again and goes on after the version it took.
    try follow(w, "chain", tx, "next/heard", "t4");
    try land(w, try pingArrival(w, "next/heard", "chain", tx));
    try testing.expectEqualSlices(u64, &.{ 1, 2, 3 }, try takenBy(w, "next/heard", "chain", tx));
    // A route is followed by the app owning its handler (the ownership rule kept): `next` ending
    // listen's route ends nothing — listen's statement stays the one that counts, and it takes 4.
    try followAs(w, "chain", tx, "listen/heard", true, "t5");
    _ = try r.chain.putFact(a, tx, try be8(a, 4), try chainRec(a, tx, &.{.{ "status", S("deep") }}));
    try land(w, try pingArrival(w, "listen/heard", "chain", tx));
    try testing.expectEqualSlices(u64, &.{ 1, 2, 3, 4 }, try takenBy(w, "listen/heard", "chain", tx));
    // A replay of the log and a rebuild in place: the same keys — the statements and the per-route marks.
    try w.expectReplayAndRebuildSame();
    var mem2 = Mem.init(testing.allocator);
    defer mem2.deinit();
    try w.replayInto(&mem2);
    const ix2 = try index.Index.init(testing.allocator, mem2.backend(), false);
    defer ix2.deinit();
    try testing.expect(try ix2.load());
    try testing.expectEqual(@as(usize, 5), (try ix2.store().events(a, .{ .name = sub })).len);
    try testing.expectEqualSlices(u8, try be8(a, 3), (try takenOf(a, ix2.store(), "chain", tx, "next/heard")).?.version);
    try testing.expectEqualSlices(u8, try be8(a, 4), (try takenOf(a, ix2.store(), "chain", tx, "listen/heard")).?.version);
}

// ---------------------------------------------------------------- the chain slice's fixture app (test/call/txstatus)

test "the fixture app txstatus: booted from its folder; a submit names its transaction and states the subscription; the ping records the chain's status; the read row answers it" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    var k = try Kern.fresh();
    var src = bt.Mem.init(a);
    var d = Mem.init(testing.allocator);
    defer d.deinit();
    var chain = Mem.init(testing.allocator);
    defer chain.deinit();
    try d.sources.put(testing.allocator, "chain", chain.backend());
    const app = br.AppFiles{ .entry = "../txstatus", .files = try bt.walkDir(a, &src, "test/call/txstatus", false) };
    var img = try bt.image(a, &src, "{\"install\": [\"../txstatus\"]}");
    _ = try booted(try bootInto(a, k.run, &d, &src, try bootArgs(a, img.items(), &.{app})));
    var svc = try ChainHost.init(testing.allocator);
    defer svc.deinit();
    try testing.expect((try k.openWriter(d.backend(), .{ .ctx = &svc, .chain = ChainHost.call })) == null);
    defer k.close();
    const rt = k.rt();
    try testing.expect(try grants.holdsService(a, k.store(), null, "txstatus", grants.CHAIN));
    const txid = try svc.txidHex(0);
    const at = struct {
        fn of(al: std.mem.Allocator, key: []const u8, v: Value, n: i64) !Value {
            var m = cbor.MapBuilder.init(al);
            try m.put(key, v);
            try m.put("time", try stamp(al, n));
            return m.value();
        }
    }.of;
    // The submit: admits, then chain.beef; the handler answers the txid.
    try testing.expectEqual(@as(i128, 400), (try rt.check(a, try at(a, "request", try plain(a, "/txstatus/submit", ""), 1))).refused.status);
    const c = try rt.check(a, try at(a, "request", try plain(a, "/txstatus/submit", try svc.beef(0)), 2));
    const o = try rt.commit(a, c.ready);
    try testing.expect(o == .committed);
    try testing.expectEqual(@as(i128, 200), o.committed.answer.?.status);
    try testing.expectEqualStrings(txid, (try bodyOf(a, o.committed.answer)).get("txid").?.string);
    try testing.expectEqual(@as(usize, 1), d.parts.items.len);
    // The subscription the submit stated: the kernel's fact kernel/srv/sub/chain/chain/tx/<txid>,
    // from txstatus, naming its route.
    const subs = try k.store().events(a, .{ .name = try std.mem.concat(a, u8, &.{ "kernel/srv/sub/chain/chain/tx/", txid }) });
    try testing.expectEqual(@as(usize, 1), subs.len);
    const sr = (try k.store().get(a, subs[0].record)).?;
    try testing.expectEqualStrings("txstatus", sr.get("from").?.string);
    try testing.expectEqualStrings("txstatus/status", sr.get("request").?.get("route").?.string);
    // The chain was read by the check and the COMMIT, and by nothing after.
    const asked = svc.asked.items.len;
    try testing.expect(asked > 0);
    const txname = try std.mem.concat(a, u8, &.{ "chain/tx/", txid });
    // Read before any status: submitted, no status.
    const r0 = try rt.check(a, try at(a, "request", try plain(a, try std.mem.concat(a, u8, &.{ "/txstatus/tx/", txid }), ""), 3));
    const b0 = try cbor.decode(a, r0.read.answer.body);
    try testing.expect(b0.get("submitted").?.bool);
    try testing.expect(b0.get("status").? == .null);
    // The chain's fact for the transaction, version 1 (as the host writes it); the ping.
    var rec = cbor.MapBuilder.init(a);
    try rec.put("kind", S("event"));
    try rec.put("event", S(txname));
    try rec.put("app", S("chain"));
    try rec.put("status", S("mined"));
    try rec.put("height", cbor.int(800000));
    _ = try chain.putFact(a, txname, try be8(a, 1), rec.value());
    var ping = cbor.MapBuilder.init(a);
    try ping.put("source", S("chain"));
    try ping.put("fact", S(txname));
    var pa = cbor.MapBuilder.init(a);
    try pa.put("name", S("txstatus/status"));
    try pa.put("event", ping.value());
    try pa.put("time", try stamp(a, 4));
    const pc = try rt.check(a, pa.value());
    try testing.expect(pc == .ready);
    try testing.expect((try rt.commit(a, pc.ready)) == .committed);
    // The read row answers what the ping recorded.
    const r1 = try rt.check(a, try at(a, "request", try plain(a, try std.mem.concat(a, u8, &.{ "/txstatus/tx/", txid }), ""), 5));
    const b1 = try cbor.decode(a, r1.read.answer.body);
    try testing.expectEqualStrings("mined", b1.get("status").?.string);
    try testing.expectEqual(@as(i128, 800000), b1.get("height").?.int);
    try testing.expectEqual(@as(i128, 404), (try rt.check(a, try at(a, "request", try plain(a, "/txstatus/tx/00", ""), 6))).read.answer.status);
    try testing.expectEqual(asked, svc.asked.items.len);
}

test "the fixture app txstatus: say on instance A; peek on instance B reads A's latest fact through the one read with a source, records it, and its read row answers it; A says again and the next peek records the newer version" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    var src = bt.Mem.init(a);
    const app = br.AppFiles{ .entry = "../txstatus", .files = try bt.walkDir(a, &src, "test/call/txstatus", false) };
    var img = try bt.image(a, &src, "{\"install\": [\"../txstatus\"]}");
    var da = Mem.init(testing.allocator);
    defer da.deinit();
    var db = Mem.init(testing.allocator);
    defer db.deinit();
    try db.sources.put(testing.allocator, "a", da.backend());
    var ka = try Kern.fresh();
    var kb = try Kern.fresh();
    _ = try booted(try bootInto(a, ka.run, &da, &src, try bootArgs(a, img.items(), &.{app})));
    _ = try booted(try bootInto(a, kb.run, &db, &src, try bootArgs(a, img.items(), &.{app})));
    var svc = try ChainHost.init(testing.allocator);
    defer svc.deinit();
    try testing.expect((try ka.openWriter(da.backend(), .{ .ctx = &svc, .chain = ChainHost.call })) == null);
    defer ka.close();
    try testing.expect((try kb.openWriter(db.backend(), .{ .ctx = &svc, .chain = ChainHost.call })) == null);
    defer kb.close();
    var n: i64 = 1;
    const go = struct {
        fn req(al: std.mem.Allocator, rt: *scheduler.Runtime, path: []const u8, body: Value, at: *i64) !scheduler.Runtime.CommitOut {
            var m = cbor.MapBuilder.init(al);
            try m.put("request", try plain(al, path, try cbor.encode(al, body)));
            try m.put("time", try stamp(al, at.*));
            at.* += 1;
            const c = try rt.check(al, m.value());
            if (c != .ready) {
                if (c == .refused) std.debug.print("refused: {s}\n", .{c.refused.reason});
                return error.NotReady;
            }
            return rt.commit(al, c.ready);
        }
        fn read(al: std.mem.Allocator, rt: *scheduler.Runtime, path: []const u8, at: *i64) !scheduler.Answer {
            var m = cbor.MapBuilder.init(al);
            try m.put("request", try plain(al, path, ""));
            try m.put("time", try stamp(al, at.*));
            at.* += 1;
            return (try rt.check(al, m.value())).read.answer;
        }
        fn say(al: std.mem.Allocator, v: i64) !Value {
            var m = cbor.MapBuilder.init(al);
            try m.put("name", S("txstatus/said/x"));
            try m.put("value", cbor.int(v));
            return m.value();
        }
    };
    var pb = cbor.MapBuilder.init(a);
    try pb.put("source", S("a"));
    try pb.put("name", S("txstatus/said/x"));
    const peek = pb.value();
    // Nothing said on A yet: B's peek is refused by its check, nothing written.
    var m0 = cbor.MapBuilder.init(a);
    try m0.put("request", try plain(a, "/txstatus/peek", try cbor.encode(a, peek)));
    try m0.put("time", try stamp(a, 0));
    const r0 = try kb.rt().check(a, m0.value());
    try testing.expect(r0 == .refused);
    try testing.expectEqualStrings("ERR_NO_FACT", r0.refused.code.?);
    // A says x = 1.
    const s1 = try go.req(a, ka.rt(), "/txstatus/say", try go.say(a, 1), &n);
    try testing.expectEqual(@as(i128, 200), s1.committed.answer.?.status);
    try testing.expectEqualStrings("txstatus/said/x", (try bodyOf(a, s1.committed.answer)).get("fact").?.string);
    // B peeks A: recorded with A's version and record; the read row answers it.
    const p1 = try go.req(a, kb.rt(), "/txstatus/peek", peek, &n);
    try testing.expect(p1 == .committed);
    try testing.expectEqual(@as(i128, 200), p1.committed.answer.?.status);
    const v1 = (try bodyOf(a, p1.committed.answer)).get("version").?.bytes;
    try testing.expectEqualStrings("txstatus/peeked/a/txstatus/said/x", (try bodyOf(a, p1.committed.answer)).get("fact").?.string);
    // door.relied (plan-chain-module 5.3.5, Q-D): the fact row the check read of A — its source,
    // name, version and record CID; the entry's own reads are not in it.
    const rl = (try kb.store().get(a, p1.committed.entry)).?.get("door").?.get("relied").?.array;
    try testing.expectEqual(@as(usize, 1), rl.len);
    try testing.expectEqualStrings("a", Value.str(rl[0].get("source")).?);
    try testing.expectEqualStrings("txstatus/said/x", Value.str(rl[0].get("name")).?);
    try testing.expectEqualSlices(u8, v1, Value.bytesOf(rl[0].get("version")).?);
    const said = (try ka.store().events(a, .{ .name = "txstatus/said/x", .latest = true }))[0];
    try testing.expectEqualSlices(u8, said.record, rl[0].get("cid").?.cid);
    const a1 = try go.read(a, kb.rt(), "/txstatus/peeked/a/txstatus/said/x", &n);
    try testing.expectEqual(@as(i128, 200), a1.status);
    const b1 = try cbor.decode(a, a1.body);
    try testing.expectEqualStrings("a", b1.get("source").?.string);
    try testing.expectEqualSlices(u8, v1, b1.get("version").?.bytes);
    try testing.expectEqual(@as(i128, 1), b1.get("record").?.get("value").?.int);
    // A says x = 2; B's next peek records the newer version. (`/txstatus/peek` polls another
    // source's state: the same request again is the same thread, kernel-app stage 1 — so this
    // second peek carries a field the app ignores, `n`, to be a request of its own.)
    _ = try go.req(a, ka.rt(), "/txstatus/say", try go.say(a, 2), &n);
    var pb2 = cbor.MapBuilder.init(a);
    try pb2.put("source", S("a"));
    try pb2.put("name", S("txstatus/said/x"));
    try pb2.put("n", cbor.int(2));
    _ = try go.req(a, kb.rt(), "/txstatus/peek", pb2.value(), &n);
    const b2 = try cbor.decode(a, (try go.read(a, kb.rt(), "/txstatus/peeked/a/txstatus/said/x", &n)).body);
    try testing.expectEqual(@as(i128, 2), b2.get("record").?.get("value").?.int);
    try testing.expect(std.mem.order(u8, b2.get("version").?.bytes, v1) == .gt);
    // A name not under txstatus/: 400, nothing emitted; an unknown source: refused at CHECK.
    var bad = cbor.MapBuilder.init(a);
    try bad.put("name", S("other/x"));
    try testing.expectEqual(@as(i128, 400), (try go.req(a, ka.rt(), "/txstatus/say", bad.value(), &n)).committed.answer.?.status);
    var pz = cbor.MapBuilder.init(a);
    try pz.put("source", S("z"));
    try pz.put("name", S("txstatus/said/x"));
    var mz = cbor.MapBuilder.init(a);
    try mz.put("request", try plain(a, "/txstatus/peek", try cbor.encode(a, pz.value())));
    try mz.put("time", try stamp(a, n));
    try testing.expectEqualStrings("ERR_NO_SOURCE", (try kb.rt().check(a, mz.value())).refused.code.?);
    try testing.expectEqual(@as(i128, 404), (try go.read(a, kb.rt(), "/txstatus/peeked/a/none", &n)).status);
    try testing.expectEqual(@as(usize, 0), svc.asked.items.len);
}

/// Design 2d, test only: what a store holds — its index keys, by map tag, and its blocks — so a
/// test can count what one request added.
const Held = struct {
    tags: [256]usize = [_]usize{0} ** 256,
    blocks: usize = 0,
    fn of(m: *Mem) Held {
        var h = Held{ .blocks = m.blocks.count() };
        var it = m.keys.committed.keyIterator();
        while (it.next()) |k| if (k.len > 0) {
            h.tags[k.*[0]] += 1;
        };
        return h;
    }
    /// The keys added since `before`, per tag, as "c+1 l+1 …", and the blocks added.
    fn added(after: Held, al: std.mem.Allocator, before: Held) ![]const u8 {
        var out = std.array_list.Managed(u8).init(al);
        for (after.tags, before.tags, 0..) |x, y, t| if (x != y) try out.print("{c}{s}{d} ", .{ @as(u8, @intCast(t)), if (x > y) "+" else "-", if (x > y) x - y else y - x });
        try out.print("· blocks +{d}", .{after.blocks - before.blocks});
        return out.items;
    }
};

/// Design 2d: a request to the txstatus fixture on a writer — CHECK, then COMMIT.
const TxReq = struct {
    fn req(al: std.mem.Allocator, rt: *scheduler.Runtime, path: []const u8, body: Value, at: *i64) !scheduler.Runtime.CommitOut {
        var m = cbor.MapBuilder.init(al);
        try m.put("request", try plain(al, path, try cbor.encode(al, body)));
        try m.put("time", try stamp(al, at.*));
        at.* += 1;
        const c = try rt.check(al, m.value());
        if (c != .ready) return error.NotReady;
        return rt.commit(al, c.ready);
    }
    fn named(al: std.mem.Allocator, name: []const u8, v: ?i64) !Value {
        var m = cbor.MapBuilder.init(al);
        try m.put("name", S(name));
        if (v) |x| try m.put("value", cbor.int(x));
        return m.value();
    }
};

/// Design 2d, test only: the peers of a txstatus kernel — the chain stand-in.
const TxPeers = struct {
    chain: ChainHost,
    al: std.mem.Allocator,
    fn peers(t: *TxPeers) scheduler.Peers {
        return .{ .ctx = t, .chain = chainFn };
    }
    fn chainFn(ctx: *anyopaque, al: std.mem.Allocator, req: []const u8) anyerror!chain_peer.Answer {
        const t: *TxPeers = @ptrCast(@alignCast(ctx));
        return t.chain.answer(al, req);
    }
};

/// plan-host-events.md section 9: every fact `s` holds stated after the step number `since`, in
/// version order (the order they were stated) — what the host's store indexes of the writes.
fn statedSince(a: std.mem.Allocator, s: storem.Store, since: i64) ![]storem.EventRow {
    var out: std.ArrayListUnmanaged(storem.EventRow) = .empty;
    for (try s.events(a, .{ .name = "", .prefix = true })) |r| if (r.version.tick > since) try out.append(a, r);
    return out.items;
}

test "stage S2: every step is a fact — /txstatus/say: its commit step in write 1 (`kernel/step` and `kernel/thread/<its thread>`, one record, at (t, 0); its request at (t, 1)), its handler's step in write 2 (at (t+1, 0); its fact at (t+1, 1)); the record's end links the answer, never inline; the `answer` op reads it" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    var src = bt.Mem.init(a);
    const app = br.AppFiles{ .entry = "../txstatus", .files = try bt.walkDir(a, &src, "test/call/txstatus", false) };
    var img = try bt.image(a, &src, "{\"install\": [\"../txstatus\"]}");
    var d = Mem.init(testing.allocator);
    defer d.deinit();
    var k = try Kern.fresh();
    _ = try booted(try bootInto(a, k.run, &d, &src, try bootArgs(a, img.items(), &.{app})));
    var tp = TxPeers{ .al = a, .chain = try ChainHost.init(testing.allocator) };
    defer tp.chain.deinit();
    try testing.expect((try k.openWriter(d.backend(), tp.peers())) == null);
    defer k.close();
    // The genesis is a thread too: its commit step and its `kernel.genesis` step.
    try testing.expectEqual(@as(usize, 2), (try k.store().events(a, .{ .name = logm.THREAD_FACTS, .prefix = true })).len);
    try testing.expectEqual(@as(usize, 2), (try k.store().events(a, .{ .name = logm.STEP_FACT })).len);
    var n: i64 = 1;
    _ = try TxReq.req(a, k.rt(), "/txstatus/say", try TxReq.named(a, "txstatus/said/warm", 0), &n);
    const h0 = Held.of(&d);
    const commits = d.commits;
    const mark0 = (try k.store().latestStep(a)).?.tick;
    const s = try TxReq.req(a, k.rt(), "/txstatus/say", try TxReq.named(a, "txstatus/said/x", 1), &n);
    // COMMIT's reply keeps the answer of the thread its entry opened, ended inside it (P3).
    try testing.expectEqual(@as(i128, 200), s.committed.answer.?.status);
    const t = s.committed.thread.?;
    try testing.expectEqual(commits + 2, d.commits);
    const name = try logm.threadFactName(a, t);
    const rows = try k.store().events(a, .{ .name = name });
    try testing.expectEqual(@as(usize, 2), rows.len);
    try testing.expectEqual(mark0 + 1, rows[0].version.tick);
    try testing.expectEqual(mark0 + 2, rows[1].version.tick);
    for (rows) |r| try testing.expectEqual(@as(i64, 0), r.version.i);
    try testing.expectEqualSlices(u8, t, try threadOfFact(a, rows[1]));
    const commit = (try k.store().get(a, rows[0].record)).?;
    try testing.expectEqualStrings("kernel.commit", Value.str(commit.get("method")).?);
    try testing.expectEqualSlices(u8, s.committed.entry, Value.cidOf(commit.get("in")).?);
    try testing.expectEqualStrings("start", Value.str(commit.get("end").?.get("continue").?.get("method")).?);
    try testing.expectEqual(@as(usize, 0), commit.get("end").?.get("continue").?.get("wait").?.array.len);
    try testing.expectEqual(@as(i128, 0), Value.intOf(commit.get("fuel")).?);
    const rec = (try k.store().get(a, rows[1].record)).?;
    try testing.expectEqualStrings("finished", stateOf(rec));
    try testing.expectEqualSlices(u8, t, Value.cidOf(rec.get("thread")).?);
    try testing.expectEqualSlices(u8, s.committed.entry, Value.cidOf(rec.get("in")).?);
    try testing.expect(rec.get("vars_in") == null);
    // Not the body: the end links the answer (its own block).
    const done = try endOf(k.store(), a, rec, "done");
    const stdout = Value.bytesOf(done.get("body")).?;
    try testing.expect(stdout.len > 0);
    try testing.expect(std.mem.indexOf(u8, (try k.store().bytes(a, rows[1].record)).?, stdout) == null);
    // The response of the thread from it (the host's `answer` op): the handler's answer.
    const av = try scheduler.answerValue(k.rt(), a, t);
    try testing.expectEqual(@as(i128, 200), av.get("answer").?.get("status").?.int);
    // In version order: write 1's — the commit step (kernel/step, kernel/thread/<T>), its request —
    // then write 2's — the handler's step (kernel/step, kernel/thread/<T>), the fact it stated.
    const notes = try statedSince(a, k.store(), mark0);
    try testing.expectEqual(@as(usize, 6), notes.len);
    try testing.expectEqualStrings(logm.STEP_FACT, notes[0].name);
    try testing.expectEqualStrings(name, notes[1].name);
    try testing.expectEqualStrings("kernel/request/txstatus/say", notes[2].name);
    try testing.expectEqualStrings(logm.STEP_FACT, notes[3].name);
    try testing.expectEqualStrings(name, notes[4].name);
    try testing.expectEqualStrings("txstatus/said/x", notes[5].name);
    try testing.expectEqual(@as(i64, 1), notes[2].version.i);
    try testing.expectEqual(@as(i64, 1), notes[5].version.i);
    try testing.expectEqualSlices(u8, notes[3].record, notes[4].record);
    // What one say adds: six `v` keys, no other; its blocks: the entry, the package, the opening,
    // two step records, the done value, the stated content (the request's {} is the warm-up's block;
    // the handler keeps no vars).
    const h1 = Held.of(&d);
    try testing.expectEqualStrings("v+6 · blocks +7", try h1.added(a, h0));
}

test "stage S2: another instance reads kernel/thread/<a thread of A> by source — the thread's latest step record; its end links the answer, which B neither got nor can read" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    var src = bt.Mem.init(a);
    const app = br.AppFiles{ .entry = "../txstatus", .files = try bt.walkDir(a, &src, "test/call/txstatus", false) };
    var img = try bt.image(a, &src, "{\"install\": [\"../txstatus\"]}");
    var da = Mem.init(testing.allocator);
    defer da.deinit();
    var db = Mem.init(testing.allocator);
    defer db.deinit();
    try db.sources.put(testing.allocator, "a", da.backend());
    var ka = try Kern.fresh();
    var kb = try Kern.fresh();
    _ = try booted(try bootInto(a, ka.run, &da, &src, try bootArgs(a, img.items(), &.{app})));
    _ = try booted(try bootInto(a, kb.run, &db, &src, try bootArgs(a, img.items(), &.{app})));
    var svc = try ChainHost.init(testing.allocator);
    defer svc.deinit();
    try testing.expect((try ka.openWriter(da.backend(), .{ .ctx = &svc, .chain = ChainHost.call })) == null);
    defer ka.close();
    try testing.expect((try kb.openWriter(db.backend(), .{ .ctx = &svc, .chain = ChainHost.call })) == null);
    defer kb.close();
    var n: i64 = 1;
    const s = try TxReq.req(a, ka.rt(), "/txstatus/say", try TxReq.named(a, "txstatus/said/x", 1), &n);
    const t = s.committed.thread.?;
    const name = try logm.threadFactName(a, t);
    const last = try lastOf(ka.store(), a, t);
    const done = Value.cidOf(last.get("end").?.get("done")).?;
    // B's check reads A's fact by source (the one read), records it, and its read row answers it.
    var pb = cbor.MapBuilder.init(a);
    try pb.put("source", S("a"));
    try pb.put("name", S(name));
    const p = try TxReq.req(a, kb.rt(), "/txstatus/peek", pb.value(), &n);
    try testing.expectEqual(@as(i128, 200), p.committed.answer.?.status);
    var rq = cbor.MapBuilder.init(a);
    try rq.put("request", try plain(a, try std.mem.concat(a, u8, &.{ "/txstatus/peeked/a/", name }), ""));
    try rq.put("time", try stamp(a, n));
    const r = (try kb.rt().check(a, rq.value())).read.answer;
    try testing.expectEqual(@as(i128, 200), r.status);
    const got = (try cbor.decode(a, r.body)).get("record").?;
    try testing.expectEqualSlices(u8, try cbor.encode(a, last), try cbor.encode(a, got));
    try testing.expectEqualStrings("finished", stateOf(got));
    // The body is A's done block's, which B neither got nor can read.
    const stdout = Value.bytesOf((try ka.store().get(a, done)).?.get("body")).?;
    try testing.expect(std.mem.indexOf(u8, r.body, stdout) == null);
    try testing.expect(!db.blocks.contains(done));
    try testing.expect((try kb.store().get(a, done)) == null);
}

test "stage S2: every step of every thread is stated — a launched child and its launcher, an `on` reaction, a kernel operation's thread, a handler that exits 1, one whose step fails in the kernel (out of fuel), a ping's thread; the genesis's" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    {
        const w = try world(true);
        defer w.deinit();
        const a = w.a();
        // The genesis's thread: its commit step and its `kernel.genesis` step.
        try testing.expectEqual(@as(usize, 2), (try w.store().events(a, .{ .name = logm.THREAD_FACTS, .prefix = true })).len);
        // A launched child (not awaited) and its launcher.
        const l = try w.arrive(try signedBy(a, kk().stranger, "/launch-nowait", "", "d1"));
        const child = Value.cidOf((try bodyOf(a, l.answer)).get("launched")).?;
        try testing.expectEqual(@as(usize, 2), try w.threadFacts(l.thread.?));
        try testing.expectEqual(@as(usize, 1), try w.threadFacts(child));
        // An `on` reaction: /pings with a subscription — the request's thread and the reaction's.
        _ = try w.arrive(try signedBy(a, kk().stranger, "/on", "", "d2"));
        const n0 = try w.mark();
        const pg = try w.arrive(try signedBy(a, kk().stranger, "/pings", "a", "d3"));
        const facts = try w.threadFactsSince(n0);
        try testing.expectEqual(@as(usize, 3), facts.len);
        var reaction: ?[]const u8 = null;
        for (facts) |f| {
            const ft = try threadOfFact(a, f);
            if (!std.mem.eql(u8, ft, pg.thread.?)) reaction = ft;
        }
        const ro = (try w.store().get(a, reaction.?)).?;
        try testing.expectEqualStrings("onping", Value.str(ro.get("class")).?);
        // A kernel operation: a thread like any — its commit step and its `kernel.route` step.
        const n1 = try w.mark();
        var body = cbor.MapBuilder.init(a);
        try body.put("op", S("add"));
        try body.put("row", try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/added") }, .{ "role", S("user") }, .{ "handler", S("next.main.handle") } }));
        const ko = try w.arrive(try signedBy(a, kk().root, "/kernel/route", try cbor.encode(a, body.value()), "d4"));
        try testing.expectEqualStrings("finished", ko.state);
        const kf = try w.threadFactsSince(n1);
        try testing.expectEqual(@as(usize, 2), kf.len);
        const kr = (try w.store().get(a, kf[1].record)).?;
        try testing.expectEqualStrings("kernel.route", Value.str(kr.get("method")).?);
        try testing.expectEqual(@as(i128, 0), Value.intOf(kr.get("fuel")).?);
        try testing.expectEqual(@as(i128, 200), Value.intOf((try endOf(w.store(), a, kr, "done")).get("status")).?);
        // A handler that exits 1: errored; the client's error through its step (the `answer` op).
        var rs = std.array_list.Managed(Value).init(a);
        try rs.appendSlice(try startRows(a));
        try rs.append(try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/boom") }, .{ "role", S("user") }, .{ "handler", S("next.main.handle") } }));
        const x = try World.init(testing.allocator, rs.items, true);
        defer x.deinit();
        const bo = try x.arrive(try signedBy(a, kk().stranger, "/boom", "", "d6"));
        try testing.expectEqualStrings("errored", bo.state);
        try testing.expectEqual(@as(usize, 2), try x.threadFacts(bo.thread.?));
        try testing.expectEqualStrings("errored", stateOf(try lastOf(x.store(), a, bo.thread.?)));
        const bv = try scheduler.answerValue(x.rt, a, bo.thread.?);
        try testing.expectEqual(@as(i128, 500), bv.get("answer").?.get("status").?.int);
        try testing.expect(std.mem.indexOf(u8, bv.get("answer").?.get("body").?.bytes, "boom") != null);
        // The facts are the log's: a replay and a rebuild state the same.
        try w.expectReplayAndRebuildSame();
        try x.expectReplayAndRebuildSame();
        // A step that fails in the kernel (out of fuel: the scheduler's own failed end).
        var g = cbor.MapBuilder.init(a);
        for (x.rt.genesis.?.map) |e| if (!std.mem.eql(u8, e.key, "defaults")) try g.put(e.key, e.value);
        var df = cbor.MapBuilder.init(a);
        try df.put("fuelPerStep", S("1000"));
        try g.put("defaults", df.value());
        const kept = x.rt.genesis;
        x.rt.genesis = g.value();
        const fo = try x.arrive(try signedBy(a, kk().stranger, "/user", "", "d7"));
        x.rt.genesis = kept;
        try testing.expectEqualStrings("errored", fo.state);
        const fu = try lastOf(x.store(), a, fo.thread.?);
        try testing.expectEqualStrings("cant-do", Value.str((try endOf(x.store(), a, fu, "failed")).get("kind")).?);
        try testing.expectEqual(@as(usize, 2), try x.threadFacts(fo.thread.?));
    }
    // A ping's thread (an event entry's handler).
    {
        var r = try ReadWorld.init();
        defer r.deinit();
        const w = r.w;
        const a = w.a();
        try follow(w, "chain", "chain/tip", "next/ev", "d8");
        _ = try r.chain.putFact(a, "chain/tip", try be8(a, 1), try chainRec(a, "chain/tip", &.{.{ "height", cbor.int(7) }}));
        const n0 = try w.mark();
        const c = try w.rt.check(a, try pingArrival(w, "next/ev", "chain", "chain/tip"));
        const o = try w.commit(c.ready);
        const facts = try w.threadFactsSince(n0);
        try testing.expectEqual(@as(usize, 2), facts.len);
        const t = try threadOfFact(a, facts[0]);
        try testing.expectEqualSlices(u8, t, o.committed.thread.?);
        const to = (try w.store().get(a, t)).?;
        try testing.expectEqualSlices(u8, o.committed.entry, Value.cidOf((try stepsOf(w.store(), a, t))[0].get("in")).?);
        try testing.expectEqualStrings("event", Value.str(to.get("class")).?);
        // Kernel-app stage 1 (B1): what caused a ping's thread is the fact at the version read.
        const door = (try w.store().get(a, o.committed.entry)).?.get("door").?;
        try testing.expectEqualSlices(u8, Value.cidOf(door.get("read")).?, Value.cidOf(to.get("arrival").?.get("firing").?.get("read")).?);
        try testing.expect(to.get("input") == null and to.get("answers") == null);
    }
}

test "design 2d: an app cannot state a fact under kernel/ — its `state` of kernel/thread/<a real thread> is refused (an app states facts under its own name), with or without `app: kernel` asked for; under its own name `app` and `kind` are plain fields of its content (runtime stage B, objects); of the kernel's only its own steps" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    var rs = std.array_list.Managed(Value).init(arena.allocator());
    try rs.appendSlice(try startRows(arena.allocator()));
    try rs.append(try row(arena.allocator(), &.{ .{ "kind", S("request") }, .{ "path", S("/emitname") }, .{ "role", S("user") }, .{ "handler", S("next.main.emitname") } }));
    const w = try World.init(testing.allocator, rs.items, true);
    defer w.deinit();
    const a = w.a();
    const real = try w.arrive(try signedBy(a, kk().stranger, "/user", "", "f0"));
    const forged = try logm.threadFactName(a, real.thread.?);
    const n0 = try w.mark();
    for ([_][]const u8{ forged, try std.mem.concat(a, u8, &.{ forged, "+app" }), "kernel/thread/x" }, 0..) |body, i| {
        const c = try w.arrive(try signedBy(a, kk().stranger, "/emitname", body, try std.fmt.allocPrint(a, "f{d}", .{i + 1})));
        const b = try bodyOf(a, c.answer);
        const err = Value.str(b.get("error")) orelse return error.NotRefused;
        try testing.expect(std.mem.indexOf(u8, err, "an app states facts under its own name") != null);
    }
    // Its own name with `app: "kernel"` and `kind` in the fact: stated — they are its content's own
    // fields (nothing of the kernel's is in a content; the name is the row's, checked above).
    const own = try w.arrive(try signedBy(a, kk().stranger, "/emitname", "next/said+app", "f4"));
    try testing.expect((try bodyOf(a, own.answer)).get("emitted") != null);
    const said = try w.store().events(a, .{ .name = "next/said" });
    try testing.expectEqual(@as(usize, 1), said.len);
    const sc = (try w.store().get(a, said[0].record)).?;
    try testing.expectEqualStrings("kernel", Value.str(sc.get("app")).?);
    try testing.expectEqualStrings("event", Value.str(sc.get("kind")).?);
    try testing.expectEqual(@as(usize, 2), sc.map.len);
    // The real thread's steps only (its commit step, its handler's); none from the app, under any name.
    try testing.expectEqual(@as(usize, 2), (try w.store().events(a, .{ .name = forged })).len);
    try testing.expectEqual(@as(usize, 0), (try w.store().events(a, .{ .name = "kernel/thread/x" })).len);
    for (try w.threadFactsSince(n0)) |o| {
        const rec = (try w.store().get(a, o.record)).?;
        try testing.expect(rec.get("thread") != null and rec.get("end") != null);
        try testing.expect(!std.mem.eql(u8, o.name, forged));
    }
}

test "design 2d (O1): no app takes a reserved name at runtime either — root's `head` setting `kernel/app` (or `grants/app`, `main/app`) is refused at CHECK, nothing written; root's other heads, `kernel/…` included, as before" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    var rs = std.array_list.Managed(Value).init(arena.allocator());
    try rs.appendSlice(try startRows(arena.allocator()));
    try rs.append(try row(arena.allocator(), &.{ .{ "kind", S("request") }, .{ "path", S("/kernel/head") }, .{ "role", S("root") }, .{ "handler", S("kernel.head") } }));
    const w = try World.init(testing.allocator, rs.items, true);
    defer w.deinit();
    const a = w.a();
    // An app record named kernel whose program is the test program, as root would install it.
    var ps = cbor.MapBuilder.init(a);
    try ps.put("main", cbor.cidv(w.prog));
    var ar = cbor.MapBuilder.init(a);
    try ar.put("kind", S("app"));
    try ar.put("name", S("kernel"));
    try ar.put("programs", ps.value());
    const ac = try w.store().put(a, ar.value());
    try w.store().commit();
    const tip = try w.tip();
    for ([_][]const u8{ "kernel/app", "grants/app", "main/app" }, 0..) |hn, i| {
        var body = cbor.MapBuilder.init(a);
        try body.put("name", S(hn));
        try body.put("tree", cbor.cidv(ac));
        const r = try w.check(try signedBy(a, kk().root, "/kernel/head", try cbor.encode(a, body.value()), try std.fmt.allocPrint(a, "o{d}", .{i})));
        try testing.expect(r == .refused);
        try testing.expectEqualStrings("ERR_KERNEL_OP", r.refused.code.?);
        try testing.expect(std.mem.indexOf(u8, r.refused.reason, "is the kernel's") != null);
    }
    try testing.expectEqualSlices(u8, tip, try w.tip());
    try testing.expect((try w.head("kernel/app")) == null);
    // Nothing wider: `kernel/notes` and `next/app` are root's to set, as before.
    for ([_][]const u8{ "kernel/notes", "next/other" }, 0..) |hn, i| {
        var body = cbor.MapBuilder.init(a);
        try body.put("name", S(hn));
        try body.put("tree", cbor.cidv(ac));
        const c = try w.arrive(try signedBy(a, kk().root, "/kernel/head", try cbor.encode(a, body.value()), try std.fmt.allocPrint(a, "p{d}", .{i})));
        try testing.expectEqualStrings("finished", c.state);
        try testing.expectEqualSlices(u8, ac, (try w.head(hn)).?);
    }
}

// ---------------------------------------------------------------- the replay (tests only)
//
// A log's entries exactly as written into another store, with the records they name, before a
// runtime with no wallet processes the log again. A replay needs no signer and no re-verification:
// each request and event entry carries its `door` (what CHECK established), so the records it names
// and the blocks its checks stored are copied beside it, and the step runs from them. Entry by entry:
// each appended, then `rt` catches it up — its commit step and its processing, the same steps as
// the instance wrote, in one write (scheduler.zig catchUpOne).
fn copyLog(a: std.mem.Allocator, src: Store, dst: Store, rt: *scheduler.Runtime) !void {
    const g = try logm.genesisOf(a, src);
    // The system tree the genesis booted from (issue #4): pre-filled, not carried by any entry.
    if (Value.cidOf(g.get("tree"))) |t| try copyTree(a, src, dst, t);
    // #141: the records the genesis's heads name (an image's installed apps), pre-filled too: each
    // record and every record it links (program records); git trees and raw modules as above.
    if (g.get("heads")) |hs| if (hs == .map) for (hs.map) |h| if (Value.cidOf(h.value)) |c| try copyRecords(a, src, dst, c);
    for (try logEntries(a, src)) |c| {
        const e = (try src.get(a, c)) orelse return error.NotFound;
        if (!logm.isLogEntry(e)) return error.BadSignature; // not a format-13 entry
        for ([_][]const u8{ "genesis", "event", "request" }) |k| if (Value.cidOf(e.get(k))) |x| {
            const b = (try src.bytes(a, x)) orelse return error.NotFound;
            try dst.putBlock(x, b);
        };
        // What CHECK established: the blocks the checks stored (the record the entry names is the
        // package as they handed it back; the one as received, `door.received`, is not stored).
        if (e.get("door")) |d| if (d == .map) {
            if (d.get("blocks")) |bs| if (bs == .array) for (bs.array) |b| if (Value.cidOf(b)) |bc| {
                const bytes = (try src.bytes(a, bc)) orelse return error.NotFound;
                try dst.putBlock(bc, bytes);
            };
            // A ping's `read`: the block naming what it read, and the record it kept.
            if (Value.cidOf(d.get("read"))) |rc| try copyRecords(a, src, dst, rc);
        };
        switch (try dst.logAppend(a, e)) {
            .ok => |got| if (!std.mem.eql(u8, got, c)) return error.CopiedToDifferentCid,
            .rejected => return error.Rejected,
        }
        rt.kick();
        if (rt.failed) |err| return err;
    }
}

/// A dag-cbor record and every record it links, as the source holds them (git trees by copyTree;
/// raw blocks — modules — are the caller's to copy whole before).
fn copyRecords(a: std.mem.Allocator, src: Store, dst: Store, c: []const u8) anyerror!void {
    const codec = cidm.codecOf(c);
    if (codec == cidm.GIT_RAW) return copyTree(a, src, dst, c);
    if (codec != cidm.DAG_CBOR or try dst.has(c)) return;
    const b = (try src.bytes(a, c)) orelse return error.NotFound;
    try dst.putBlock(c, b);
    try copyLinks(a, src, dst, cbor.decode(a, b) catch return);
}

fn copyLinks(a: std.mem.Allocator, src: Store, dst: Store, v: Value) anyerror!void {
    switch (v) {
        .cid => |c| try copyRecords(a, src, dst, c),
        .array => |xs| for (xs) |x| try copyLinks(a, src, dst, x),
        .map => |es| for (es) |e| try copyLinks(a, src, dst, e.value),
        else => {},
    }
}

/// A git tree and everything under it (blobs, subtrees, gitlinked records the source holds).
fn copyTree(a: std.mem.Allocator, src: Store, dst: Store, t: []const u8) !void {
    if (try dst.has(t)) return;
    const b = (try src.bytes(a, t)) orelse return error.NotFound;
    try dst.putBlock(t, b);
    for (try tree.parseTree(a, b)) |e| switch (e.mode) {
        .dir => try copyTree(a, src, dst, e.cid),
        .module => if (try src.bytes(a, e.cid)) |x| try dst.putBlock(e.cid, x),
        else => if (!(try dst.has(e.cid))) try dst.putBlock(e.cid, (try src.bytes(a, e.cid)) orelse return error.NotFound),
    };
}

// ---------------------------------------------------------------- design 2e: an admitted request is a fact

/// Design 2e: a world with the second test app `listen` installed beside `next`, its rows
/// /listen/on, /listen/await and /listen/onfail (any proven sender), and `extra` rows.
fn listenWorld(with_root: bool, extra: []const Value) !*World {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const al = arena.allocator();
    var rs = std.array_list.Managed(Value).init(al);
    try rs.appendSlice(try startRows(al));
    try rs.append(try row(al, &.{ .{ "kind", S("request") }, .{ "path", S("/listen/on") }, .{ "role", S("user") }, .{ "handler", S("listen.on") } }));
    try rs.append(try row(al, &.{ .{ "kind", S("request") }, .{ "path", S("/listen/onfail") }, .{ "role", S("user") }, .{ "handler", S("listen.onfail") } }));
    try rs.appendSlice(extra);
    const w = try World.initWith(testing.allocator, rs.items, with_root, &.{"listen"});
    return w;
}

/// The facts stated under `name` (exactly).
fn factsNamed(w: *World, name: []const u8) ![]const @import("store.zig").EventRow {
    return w.store().events(w.a(), .{ .name = name });
}

/// The app `listen` subscribes its `heard` to `name` (a /listen/on request).
fn listenOn(w: *World, name: []const u8, nonce: []const u8) !void {
    const c = try w.arrive(try signedBy(w.a(), kk().stranger, "/listen/on", name, nonce));
    try testing.expectEqualStrings(name, Value.str((try bodyOf(w.a(), c.answer)).get("on")).?);
}

test "design 2e: an admitted request states kernel/request/<its route's address> once, in write 1 — its commit step's statement (position 1), the entry's thread its thread; heard in write 2 (a write 2 that fails runs nothing of it), by the start that processes it; the record holds no hash (E1) and nothing of the body" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    const arr = try w.arrival(try signedBy(a, kk().stranger, "/ping", "the body", "r1"), 0);
    const c = try w.rt.check(a, arr);
    try testing.expect(c == .ready);
    // CHECK states nothing.
    try testing.expectEqual(@as(usize, 0), (try factsNamed(w, "kernel/request/ping")).len);
    w.mem.refuse_processing = error.Disk;
    const o = try w.commit(c.ready);
    try testing.expect(o == .failed);
    const entry = try a.dupe(u8, o.failed.entry.?);
    // Write 1 holds the entry and its commit step, which states the fact.
    try testing.expectEqualSlices(u8, entry, w.mem.ptr().?);
    const rows = try factsNamed(w, "kernel/request/ping");
    try testing.expectEqual(@as(usize, 1), rows.len);
    try testing.expectEqual(@as(i64, 1), rows[0].version.i);
    const rec = (try w.store().get(a, rows[0].record)).?;
    // {} (E1: no `entry`; runtime stage B, objects: the name is the row's).
    try testing.expectEqual(@as(usize, 0), rec.map.len);
    try testing.expectEqualStrings("kernel/request/ping", rows[0].name);
    try testing.expect(std.mem.indexOf(u8, (try w.store().bytes(a, rows[0].record)).?, "the body") == null);
    // The step at its tick is the entry's thread's commit step: it runs under the entry and carries
    // the package's link; the thread's opening names the record as received, not the entry.
    const thread = (try threadAt(w.store(), a, rows[0].version.tick)).?;
    const origin = (try w.store().get(a, thread)).?;
    const cs = (try stepsOf(w.store(), a, thread))[0];
    try testing.expectEqualSlices(u8, entry, Value.cidOf(cs.get("in")).?);
    const pkg = Value.cidOf((try w.store().get(a, entry)).?.get("request")).?;
    try testing.expectEqualSlices(u8, pkg, Value.cidOf(cs.get("request")).?);
    try testing.expectEqualSlices(u8, pkg, Value.bytesOf(origin.get("arrival").?.get("request")).?);
    try testing.expect(origin.get("answers") == null and origin.get("input") == null);
    try testing.expectEqual(@as(usize, 1), try w.threadFacts(thread));
    // The next writer's start processes the entry: the handler's step at the next tick.
    {
        var k = Kern{ .run = w.run };
        try testing.expect((try k.openWriter(w.mem.backend(), Kern.writerPeers(w))) == null);
        defer k.close();
        try k.rt().start();
        k.rt().kick();
        try testing.expect(k.rt().failed == null);
    }
    try testing.expectEqual(rows[0].version.tick + 1, try firstOrd(w, thread));
    // A start again: nothing stated twice.
    {
        var k = Kern{ .run = w.run };
        try testing.expect((try k.openWriter(w.mem.backend(), Kern.writerPeers(w))) == null);
        defer k.close();
        try k.rt().start();
        k.rt().kick();
    }
    try testing.expectEqual(@as(usize, 1), (try factsNamed(w, "kernel/request/ping")).len);
    try testing.expectEqual(@as(usize, 2), try w.threadFacts(thread));
}

/// The tick of a thread's first step that is not a commit step (its handler's, or a launched
/// thread's first).
fn firstOrd(w: *World, thread: []const u8) !i64 {
    const a = w.a();
    for (try stepRows(w.store(), a, thread)) |r| {
        const rec = (try w.store().get(a, r.record)).?;
        if (!std.mem.eql(u8, Value.str(rec.get("method")).?, "kernel.commit")) return r.version.tick;
    }
    return error.NotFound;
}

/// Stage S1: the thread a `kernel/thread/<T>` fact names — by its name (a version names no thread).
fn threadOfFact(a: std.mem.Allocator, r: storem.EventRow) ![]const u8 {
    if (!std.mem.startsWith(u8, r.name, logm.THREAD_FACTS)) return error.NotAThreadFact;
    return cidm.parse(a, r.name[logm.THREAD_FACTS.len..]);
}

/// Stage S1: the thread whose step has the tick `tick` (its `kernel/step` statement's); null: none.
fn threadAt(s: storem.Store, a: std.mem.Allocator, tick: i64) !?[]const u8 {
    for (try s.events(a, .{ .name = logm.STEP_FACT })) |r| if (r.version.tick == tick)
        return Value.cidOf((try s.get(a, r.record)).?.get("thread")).?;
    return null;
}

test "design 2e: a second app's `on` of kernel/request/<address> runs as a reaction, after the answerer — launched by the fact (its cause the commit step), no request of its own; its own answer is not the client's" {
    const w = try listenWorld(true, &.{});
    defer w.deinit();
    const a = w.a();
    try listenOn(w, "kernel/request/ping", "s1");
    const n0 = try w.mark();
    const c = try w.arrive(try signedBy(a, kk().stranger, "/ping", "", "s2"));
    // The client's answer is the route's handler's (next), not the reaction's (299).
    try testing.expectEqualStrings("finished", c.state);
    try testing.expectEqual(@as(i128, 200), c.answer.?.status);
    const req = (try factsNamed(w, "kernel/request/ping"))[0];
    const heard = try factsNamed(w, "listen/heard");
    try testing.expectEqual(@as(usize, 1), heard.len);
    const hr = (try w.store().get(a, heard[0].record)).?;
    try testing.expectEqualStrings("kernel/request/ping", Value.str(hr.get("box")).?);
    // The firing carried the fact's record inline (no CID, no version, M5).
    try testing.expectEqualSlices(u8, (try w.store().bytes(a, req.record)).?, try cbor.encode(a, hr.get("record").?));
    try testing.expect(hr.get("record").?.get("entry") == null);
    // The request's fact is its commit step's, the tick before the answering thread's first step.
    try testing.expectEqual(req.version.tick + 1, try firstOrd(w, c.thread.?));
    const reaction = (try threadAt(w.store(), a, heard[0].version.tick)).?;
    const ro = (try w.store().get(a, reaction)).?;
    // Runtime stage B (objects): the reaction's opening record links the fact's content (no
    // launchedBy, no passed); the arrival handed to it holds no passed (an `on`) and the content's id.
    try testing.expect(ro.get("launchedBy") == null);
    try testing.expectEqualSlices(u8, req.record, Value.cidOf(ro.get("arrival").?.get("firing").?.get("value")).?);
    try testing.expect(ro.get("arrival").?.get("firing").?.get("passed") == null);
    try testing.expect(ro.get("answers") == null and ro.get("input") == null);
    try testing.expectEqualSlices(u8, c.thread.?, Value.cidOf(ro.get("cause").?.get("thread")).?);
    try testing.expect(ro.get("cause").?.get("step") == null); // fired by the answerer's commit step, its first
    try testing.expect((try lastOf(w.store(), a, reaction)).get("request") == null);
    try testing.expectEqualStrings("heard", Value.str(ro.get("class")).?);
    try testing.expectEqualStrings("kernel/request/ping", Value.str(ro.get("arrival").?.get("firing").?.get("name")).?);
    try testing.expectEqual(@as(usize, 0), hr.get("passed").?.array.len);
    try testing.expectEqualSlices(u8, req.record, Value.cidOf(hr.get("id")).?);
    try testing.expectEqual(@as(i128, 299), (try scheduler.answerValue(w.rt, a, reaction)).get("answer").?.get("status").?.int);
    try testing.expectEqualSlices(u8, c.entry, Value.cidOf((try stepsOf(w.store(), a, c.thread.?))[0].get("in")).?);
    // The answerer first: its step's fact (next/ping) is stated before the reaction's.
    var at_ping: ?usize = null;
    var at_heard: ?usize = null;
    for (try w.stated(n0), 0..) |o, i| {
        if (at_ping == null and std.mem.eql(u8, o.name, "next/ping")) at_ping = i;
        if (at_heard == null and std.mem.eql(u8, o.name, "listen/heard")) at_heard = i;
    }
    try testing.expect(at_ping.? < at_heard.?);
    try testing.expect(try firstOrd(w, c.thread.?) < try firstOrd(w, reaction));
    // A reaction that fails leaves the client's answer alone.
    _ = try w.arrive(try signedBy(a, kk().stranger, "/listen/onfail", "kernel/request/user", "s3"));
    const u = try w.arrive(try signedBy(a, kk().stranger, "/user", "", "s4"));
    try testing.expectEqualStrings("finished", u.state);
    try testing.expectEqual(@as(i128, 200), u.answer.?.status);
    try testing.expectEqual(@as(usize, 1), (try factsNamed(w, "kernel/request/user")).len);
    try w.expectReplayAndRebuildSame();
}

test "design 2e: the route's handler's thread is the request's thread across a restart — its steps carry the request and its first runs under the entry: a request waiting on a signing thread, after a rebuild, is woken by the answer and answers" {
    const w = try signWorld(true, true);
    defer w.deinit();
    const a = w.a();
    const y = try askSign(w, "/sign", try sigFrame(a), "x1");
    try w.rebuild();
    const ys = try stepsOf(w.store(), a, y.t);
    try testing.expectEqualSlices(u8, y.entry, Value.cidOf(ys[0].get("in")).?);
    const ypkg = Value.cidOf((try w.store().get(a, y.entry)).?.get("request")).?;
    for (ys) |st| try testing.expectEqualSlices(u8, ypkg, Value.cidOf(st.get("request")).?);
    _ = try w.arrive(try handIn(a, kk().instance, y.s, try sigAnswer(a, SIGNED_DATA), "x2"));
    const r = try w.rt.answerOf(a, y.t);
    try testing.expectEqualStrings("finished", r.state);
    try testing.expectEqualStrings("finished", Value.str((try bodyOf(a, r.answer)).get("state")).?);
    try w.expectReplayAndRebuildSame();
}

test "design 2e: a request to a kernel operation states its fact — an app's reaction to kernel/request/kernel/claim runs; the claim's answer is the kernel's" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const claim = try row(arena.allocator(), &.{ .{ "kind", S("request") }, .{ "path", S("/kernel/claim") }, .{ "role", S("user") }, .{ "handler", S("kernel.claim") } });
    const w = try listenWorld(false, &.{claim});
    defer w.deinit();
    const a = w.a();
    try listenOn(w, "kernel/request/kernel/claim", "k1");
    const c = try w.arrive(try signedBy(a, kk().stranger, "/kernel/claim", "", "k2"));
    try testing.expectEqualStrings("finished", c.state);
    try testing.expectEqualSlices(u8, &kk().stranger.public, Value.bytesOf((try bodyOf(a, c.answer)).get("done").?.get("root")).?);
    const rows = try factsNamed(w, "kernel/request/kernel/claim");
    try testing.expectEqual(@as(usize, 1), rows.len);
    try testing.expectEqual(@as(i64, 1), rows[0].version.i);
    const heard = try factsNamed(w, "listen/heard");
    try testing.expectEqual(@as(usize, 1), heard.len);
    try testing.expectEqualStrings("kernel/request/kernel/claim", Value.str((try w.store().get(a, heard[0].record)).?.get("box")).?);
    try w.expectReplayAndRebuildSame();
}

test "design 2e: a subscription delivery states its fact — kernel/request/<the event row's name> in its commit step, the tick before its handler's first step; the event row and a request row of the same address (both held by the route table) state the same name and the same record (E1), told apart by their versions" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const al = arena.allocator();
    var rs = std.array_list.Managed(Value).init(al);
    try rs.appendSlice(try readRows(al));
    try rs.append(try row(al, &.{ .{ "kind", S("request") }, .{ "path", S("/next/ev") }, .{ "role", S("user") }, .{ "handler", S("next.main.handle") } }));
    var r = try ReadWorld.with(try World.init(testing.allocator, rs.items, true));
    defer r.deinit();
    const w = r.w;
    const a = w.a();
    try follow(w, "chain", "chain/tip", "next/ev", "fe1");
    _ = try r.chain.putFact(a, "chain/tip", try be8(a, 1), try chainRec(a, "chain/tip", &.{.{ "height", cbor.int(7) }}));
    const c = try w.rt.check(a, try pingArrival(w, "next/ev", "chain", "chain/tip"));
    try testing.expect(c == .ready);
    const o = try w.commit(c.ready);
    try testing.expect(o == .committed);
    var rows = try factsNamed(w, "kernel/request/next/ev");
    try testing.expectEqual(@as(usize, 1), rows.len);
    // The delivered entry's handler steps first at the next tick, on that entry.
    const ev_thread = (try threadAt(w.store(), a, rows[0].version.tick + 1)).?;
    try testing.expectEqualSlices(u8, o.committed.entry, Value.cidOf((try stepsOf(w.store(), a, ev_thread))[1].get("in")).?);
    // The request row /next/ev: the same fact name.
    const q = try w.arrive(try signedBy(a, kk().stranger, "/next/ev", "", "fe2"));
    rows = try factsNamed(w, "kernel/request/next/ev");
    try testing.expectEqual(@as(usize, 2), rows.len);
    // One identical record stated twice under one name (E1): two rows, two versions, the same record.
    try testing.expectEqualSlices(u8, rows[0].record, rows[1].record);
    try testing.expect(rows[0].version.tick < rows[1].version.tick);
    // Each at the tick before its handler's first step: the ping's thread, then the request's.
    try testing.expectEqual(rows[0].version.tick + 1, try firstOrd(w, ev_thread));
    try testing.expectEqual(rows[1].version.tick + 1, try firstOrd(w, q.thread.?));
}

test "design 2e: a refused request states nothing — refused at CHECK (a check rejects; no row), and a duplicate refused at COMMIT" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    const all: @import("store.zig").EventsQuery = .{ .name = logm.REQUEST_FACTS, .prefix = true };
    const n0 = (try w.store().events(a, all)).len;
    try testing.expect((try w.check(try plain(a, "/refused", "x"))) == .refused);
    try testing.expect((try w.check(try signedBy(a, kk().stranger, "/nowhere", "", "z1"))) == .refused);
    const rec = try signedBy(a, kk().stranger, "/ping", "", "z2");
    const c1 = try w.check(rec);
    const c2 = try w.check(rec);
    try testing.expect((try w.commit(c1.ready)) == .committed);
    const n1 = (try w.store().events(a, all)).len;
    try testing.expectEqual(n0 + 1, n1);
    try testing.expect((try w.commit(c2.ready)) != .committed);
    try testing.expectEqual(n1, (try w.store().events(a, all)).len);
}

test "design 2e: an entry whose handler is not in its app states its fact — reactions run; the client gets today's 500: its thread opened with no program, its handler's step failed" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const ghost = try row(arena.allocator(), &.{ .{ "kind", S("request") }, .{ "path", S("/ghost") }, .{ "role", S("user") }, .{ "handler", S("ghost.run") } });
    const w = try listenWorld(true, &.{ghost});
    defer w.deinit();
    const a = w.a();
    try listenOn(w, "kernel/request/ghost", "g1");
    const c = try w.arrive(try signedBy(a, kk().stranger, "/ghost", "", "g2"));
    try testing.expectEqual(@as(i128, 500), c.answer.?.status);
    try testing.expectEqualStrings("errored", c.state);
    try testing.expect((try w.store().get(a, c.thread.?)).?.get("program") == null);
    const st = try stepsOf(w.store(), a, c.thread.?);
    try testing.expectEqual(@as(usize, 2), st.len);
    try testing.expectEqualStrings("start", Value.str(st[1].get("method")).?);
    try testing.expectEqualStrings("errored", stateOf(st[1]));
    try testing.expectEqual(@as(usize, 1), (try factsNamed(w, "kernel/request/ghost")).len);
    try testing.expectEqual(@as(usize, 1), (try factsNamed(w, "listen/heard")).len);
    try w.expectReplayAndRebuildSame();
}

test "design 2e: another instance reads kernel/request/<a route of A> by source — the record, no hash (E1); not the body, and not the entry" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    var src = bt.Mem.init(a);
    const app = br.AppFiles{ .entry = "../txstatus", .files = try bt.walkDir(a, &src, "test/call/txstatus", false) };
    var img = try bt.image(a, &src, "{\"install\": [\"../txstatus\"]}");
    var da = Mem.init(testing.allocator);
    defer da.deinit();
    var db = Mem.init(testing.allocator);
    defer db.deinit();
    try db.sources.put(testing.allocator, "a", da.backend());
    var ka = try Kern.fresh();
    var kb = try Kern.fresh();
    _ = try booted(try bootInto(a, ka.run, &da, &src, try bootArgs(a, img.items(), &.{app})));
    _ = try booted(try bootInto(a, kb.run, &db, &src, try bootArgs(a, img.items(), &.{app})));
    var svc = try ChainHost.init(testing.allocator);
    defer svc.deinit();
    try testing.expect((try ka.openWriter(da.backend(), .{ .ctx = &svc, .chain = ChainHost.call })) == null);
    defer ka.close();
    try testing.expect((try kb.openWriter(db.backend(), .{ .ctx = &svc, .chain = ChainHost.call })) == null);
    defer kb.close();
    var n: i64 = 1;
    const s = try TxReq.req(a, ka.rt(), "/txstatus/say", try TxReq.named(a, "txstatus/said/secret", 4242), &n);
    const entry = s.committed.entry;
    const name = "kernel/request/txstatus/say";
    var pb = cbor.MapBuilder.init(a);
    try pb.put("source", S("a"));
    try pb.put("name", S(name));
    const p = try TxReq.req(a, kb.rt(), "/txstatus/peek", pb.value(), &n);
    try testing.expectEqual(@as(i128, 200), p.committed.answer.?.status);
    var rq = cbor.MapBuilder.init(a);
    try rq.put("request", try plain(a, try std.mem.concat(a, u8, &.{ "/txstatus/peeked/a/", name }), ""));
    try rq.put("time", try stamp(a, n));
    const r = (try kb.rt().check(a, rq.value())).read.answer;
    try testing.expectEqual(@as(i128, 200), r.status);
    const got = (try cbor.decode(a, r.body)).get("record").?;
    // Runtime stage B (objects): the content {} (the name is the row's).
    try testing.expectEqual(@as(usize, 0), got.map.len);
    // Not the body (the request's name and value), and not the entry: B neither got nor can read it.
    try testing.expect(std.mem.indexOf(u8, r.body, "txstatus/said/secret") == null);
    try testing.expect(!db.blocks.contains(entry));
    try testing.expect((try kb.store().get(a, entry)) == null);
}

test "design 2e: exactly once across replay and rebuild — the request facts and the reactions to them, the same keys and pointers" {
    const w = try listenWorld(true, &.{});
    defer w.deinit();
    const a = w.a();
    try listenOn(w, "kernel/request/ping", "o1");
    const p1 = try w.arrive(try signedBy(a, kk().stranger, "/ping", "", "o2"));
    try listenOn(w, try logm.threadFactName(a, p1.thread.?), "o3");
    _ = try w.arrive(try signedBy(a, kk().stranger, "/ping", "", "o6"));
    try testing.expectEqual(@as(usize, 2), (try factsNamed(w, "kernel/request/ping")).len);
    // Two reactions to the pings' request facts (p1's thread had finished before its `on`: none).
    try testing.expectEqual(@as(usize, 2), (try factsNamed(w, "listen/heard")).len);
    try w.expectReplayAndRebuildSame();
    try testing.expectEqual(@as(usize, 2), (try factsNamed(w, "kernel/request/ping")).len);
    try testing.expectEqual(@as(usize, 2), (try factsNamed(w, "listen/heard")).len);
}

// ---------------------------------------------------------------- runtime stage B: files by path

/// A world whose rows reach the test program's `files` (next's own routes and, for the twin app
/// `other`, /other/files-read), `stated`, `oldimports` and `callref`; root held unless `claimable`.
fn filesWorld(claimable: bool) !*World {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const al = arena.allocator();
    var rs = std.array_list.Managed(Value).init(al);
    try rs.appendSlice(try startRows(al));
    for ([_][]const u8{ "write", "writefail", "callwrite", "read", "list", "remove" }) |op|
        try rs.append(try row(al, &.{ .{ "kind", S("request") }, .{ "path", S(try std.fmt.allocPrint(al, "/files-{s}", .{op})) }, .{ "role", S("user") }, .{ "handler", S("next.main.files") } }));
    try rs.append(try row(al, &.{ .{ "kind", S("request") }, .{ "path", S("/other/files-read") }, .{ "role", S("user") }, .{ "handler", S("other.main.files") } }));
    try rs.append(try row(al, &.{ .{ "kind", S("request") }, .{ "path", S("/other/files-write") }, .{ "role", S("user") }, .{ "handler", S("other.main.files") } }));
    try rs.append(try row(al, &.{ .{ "kind", S("request") }, .{ "path", S("/stated") }, .{ "role", S("user") }, .{ "handler", S("next.main.handle") } }));
    try rs.append(try row(al, &.{ .{ "kind", S("request") }, .{ "path", S("/oldimports") }, .{ "role", S("user") }, .{ "handler", S("next.main.oldimports") } }));
    try rs.append(try row(al, &.{ .{ "kind", S("request") }, .{ "path", S("/callref") }, .{ "role", S("user") }, .{ "handler", S("next.main.callref") } }));
    if (claimable) try rs.append(try row(al, &.{ .{ "kind", S("request") }, .{ "path", S("/kernel/claim") }, .{ "role", S("user") }, .{ "handler", S("kernel.claim") } }));
    try rs.append(try row(al, &.{ .{ "kind", S("request") }, .{ "path", S("/kernel/head") }, .{ "role", S("root") }, .{ "handler", S("kernel.head") } }));
    return World.initExtra(testing.allocator, rs.items, !claimable, &.{}, null, .{ .twin = "other" });
}

/// POST `path` with the body {path: `file`, data?}: the answer's body.
fn filesOp(w: *World, path: []const u8, file: []const u8, data: ?[]const u8, nonce: []const u8) !Value {
    const a = w.a();
    var m = cbor.MapBuilder.init(a);
    try m.put("path", S(file));
    if (data) |d| try m.put("data", .{ .bytes = d });
    const c = try w.arrive(try signedBy(a, kk().stranger, path, try cbor.encode(a, m.value()), nonce));
    try testing.expectEqualStrings("finished", c.state);
    return bodyOf(a, c.answer);
}

/// The error a files op answered (the test fails when it answered none).
fn filesErr(v: Value) ![]const u8 {
    return Value.str(v.get("error")) orelse error.NotRefused;
}

test "runtime stage B (7.3.1, 7.3.8): a file written in a step is read back in the same step and by its in-VM callee, by the kernel's read after the commit, and by another app in a later entry; a callee's write is the step's; list and remove; a replay and a rebuild give the same heads, files and facts" {
    const w = try filesWorld(false);
    defer w.deinit();
    try testing.expect((try w.head("next/docs")) == null);
    const wr = try filesOp(w, "/files-write", "next/docs/a/v", "hello", "fw1");
    try testing.expectEqualStrings("hello", Value.bytesOf(wr.get("back")).?);
    try testing.expectEqualStrings("hello", Value.bytesOf(wr.get("callee").?.get("data")).?);
    // The head is `<app>/<second part>`, a git tree; the rest the file's path in it.
    const docs = (try w.head("next/docs")).?;
    try testing.expect(tree.gitDigest(docs) != null);
    try testing.expectEqualStrings("hello", (try w.fileAt("next/docs/a/v")).?);
    // Another app reads it in a later entry (reads are global; writes are the app's own).
    const other = try filesOp(w, "/other/files-read", "next/docs/a/v", null, "fw2");
    try testing.expectEqualStrings("hello", Value.bytesOf(other.get("data")).?);
    // An in-VM callee's write lands with the calling step.
    const cw = try filesOp(w, "/files-callwrite", "next/docs/b/v", "by callee", "fw3");
    try testing.expectEqualStrings("by callee", Value.bytesOf(cw.get("back")).?);
    try testing.expectEqualStrings("by callee", (try w.fileAt("next/docs/b/v")).?);
    // list: {name, kind, size}, sorted by name; a folder's size 0.
    const ls = (try filesOp(w, "/files-list", "next/docs", null, "fw4")).get("entries").?.array;
    try testing.expectEqual(@as(usize, 2), ls.len);
    try testing.expectEqualStrings("a", Value.str(ls[0].get("name")).?);
    try testing.expectEqualStrings("dir", Value.str(ls[0].get("kind")).?);
    try testing.expectEqual(@as(i128, 0), ls[0].get("size").?.int);
    try testing.expectEqualStrings("b", Value.str(ls[1].get("name")).?);
    const lf = (try filesOp(w, "/files-list", "next/docs/a", null, "fw5")).get("entries").?.array;
    try testing.expectEqual(@as(usize, 1), lf.len);
    try testing.expectEqualStrings("v", Value.str(lf[0].get("name")).?);
    try testing.expectEqualStrings("file", Value.str(lf[0].get("kind")).?);
    try testing.expectEqual(@as(i128, 5), lf[0].get("size").?.int);
    // remove: the file goes; a missing one and a folder are refused.
    try testing.expect((try filesOp(w, "/files-remove", "next/docs/b/v", null, "fw6")).get("removed").?.bool);
    try testing.expect((try w.fileAt("next/docs/b/v")) == null);
    try testing.expect(std.mem.startsWith(u8, try filesErr(try filesOp(w, "/files-remove", "next/docs/b/v", null, "fw7")), "not found"));
    try testing.expect(std.mem.indexOf(u8, try filesErr(try filesOp(w, "/files-remove", "next/docs/a", null, "fw8")), "is a directory") != null);
    // A read of what is not there: "not found".
    try testing.expect(std.mem.startsWith(u8, try filesErr(try filesOp(w, "/files-read", "next/docs/zz", null, "fw9")), "not found"));
    try testing.expect(std.mem.startsWith(u8, try filesErr(try filesOp(w, "/files-read", "nowhere/x", null, "fw10")), "not found"));
    // 7.3.8: the log rebuilds to the same keys (heads, facts) and pointers; the files read the same.
    const docs_now = (try w.head("next/docs")).?;
    try testing.expect(!std.mem.eql(u8, docs, docs_now)); // b/v removed: the folder b stays, empty
    try w.expectReplayAndRebuildSame();
    try testing.expectEqualSlices(u8, docs_now, (try w.head("next/docs")).?);
    try testing.expectEqualStrings("hello", (try w.fileAt("next/docs/a/v")).?);
    try testing.expect((try w.fileAt("next/docs/b/v")) == null);
}

test "runtime stage B (7.3.2): a step that writes a file and then fails leaves the head unmoved; the next read finds no file" {
    const w = try filesWorld(false);
    defer w.deinit();
    const a = w.a();
    _ = try filesOp(w, "/files-write", "next/docs/a/v", "kept", "ff1");
    const before = (try w.head("next/docs")).?;
    var m = cbor.MapBuilder.init(a);
    try m.put("path", S("next/docs/c/v"));
    try m.put("data", .{ .bytes = "lost" });
    const c = try w.arrive(try signedBy(a, kk().stranger, "/files-writefail", try cbor.encode(a, m.value()), "ff2"));
    try testing.expectEqualStrings("errored", c.state);
    try testing.expectEqualSlices(u8, before, (try w.head("next/docs")).?);
    try testing.expect((try w.fileAt("next/docs/c/v")) == null);
    try testing.expect(std.mem.startsWith(u8, try filesErr(try filesOp(w, "/files-read", "next/docs/c/v", null, "ff3")), "not found"));
    try testing.expectEqualStrings("kept", (try w.fileAt("next/docs/a/v")).?);
}

test "runtime stage B (7.3.3): a write outside the writing app's name is refused, as are a write to `grants`, to `<app>/app` (E7, unsettled), a path of fewer than three parts and a part `..`; nothing moves" {
    const w = try filesWorld(false);
    defer w.deinit();
    const tip0 = try w.tip();
    const cases = [_]struct { []const u8, []const u8 }{
        .{ "other/docs/v", "outside next's own name" },
        .{ "grants/x/v", "outside next's own name" },
        .{ "next/app/etc/app.json", "next/app is the app's install" },
        .{ "next/v", "a path is <app>/<head>/<file path" },
        .{ "next/docs/../v", "each part of a path is a name" },
    };
    for (cases, 0..) |cs, i| {
        const err = try filesErr(try filesOp(w, "/files-write", cs[0], "x", try std.fmt.allocPrint(w.a(), "fr{d}", .{i})));
        if (std.mem.indexOf(u8, err, cs[1]) == null) {
            std.debug.print("{s}: {s}\n", .{ cs[0], err });
            return error.WrongRefusal;
        }
    }
    // The other app writes under its own name only: next's files are not its.
    try testing.expect(std.mem.indexOf(u8, try filesErr(try filesOp(w, "/other/files-write", "next/docs/v", "x", "fr9")), "outside other's own name") != null);
    try testing.expect((try w.head("next/docs")) == null);
    try testing.expect((try w.head("other/docs")) == null);
    try testing.expect((try w.head("next/v")) == null);
    try testing.expect(!std.mem.eql(u8, tip0, try w.tip())); // the requests were logged; no head moved
}

test "runtime stage B (7.3.4): a read of <app>/app/etc/app.json gives the install's manifest bytes; a read under a head whose value is a record fails \"not a file tree\"" {
    const w = try filesWorld(false);
    defer w.deinit();
    const a = w.a();
    const want = try World.manifest(a, "next");
    try testing.expectEqualStrings(want, Value.bytesOf((try filesOp(w, "/files-read", "next/app/etc/app.json", null, "fm1")).get("data")).?);
    try testing.expectEqualStrings(try World.manifest(a, "other"), (try w.fileAt("other/app/etc/app.json")).?);
    const ls = (try filesOp(w, "/files-list", "next/app", null, "fm2")).get("entries").?.array;
    try testing.expectEqual(@as(usize, 1), ls.len);
    try testing.expectEqualStrings("etc", Value.str(ls[0].get("name")).?);
    // Root's `head` operation sets the head `rec` to a record (not a tree, not an app's install).
    var rv = cbor.MapBuilder.init(a);
    try rv.put("note", S("a record"));
    const blk = try cbor.block(a, rv.value());
    try Mem.put(@ptrCast(&w.mem), blk.cid, blk.bytes);
    var hb = cbor.MapBuilder.init(a);
    try hb.put("name", S("rec"));
    try hb.put("tree", cbor.cidv(blk.cid));
    const c = try w.arrive(try signedBy(a, kk().root, "/kernel/head", try cbor.encode(a, hb.value()), "fm3"));
    try testing.expectEqualStrings("finished", c.state);
    try testing.expectEqualSlices(u8, blk.cid, (try w.head("rec")).?);
    const err = try filesErr(try filesOp(w, "/files-read", "rec/x", null, "fm4"));
    try testing.expect(std.mem.indexOf(u8, err, "rec is not a file tree") != null);
}

// ---------------------------------------------------------------- heads as kernel facts (kernel-app)

/// The thread's latest step: its record and its version's tick.
fn lastStepOf(w: *World, t: []const u8) !struct { rec: Value, tick: i64 } {
    const a = w.a();
    const rows = try w.store().events(a, .{ .name = try logm.threadFactName(a, t), .latest = true });
    return .{ .rec = (try w.store().get(a, rows[0].record)).?, .tick = rows[0].version.tick };
}

/// Where in a step record's `stated` the name is (null: not there).
fn statedAt(rec: Value, name: []const u8) ?usize {
    for (rec.get("stated").?.array, 0..) |x, i| if (std.mem.eql(u8, logm.itemOf(x).?.name, name)) return i;
    return null;
}

/// Root's `head` operation: `name` → `to`; the thread.
fn setHead(w: *World, name: []const u8, to: []const u8, nonce: []const u8) ![]const u8 {
    const a = w.a();
    var hb = cbor.MapBuilder.init(a);
    try hb.put("name", S(name));
    try hb.put("tree", cbor.cidv(to));
    const c = try w.arrive(try signedBy(a, kk().root, "/kernel/head", try cbor.encode(a, hb.value()), nonce));
    try testing.expectEqualStrings("finished", c.state);
    return c.thread.?;
}

test "heads as facts: a head move is a fact under the kernel's name, `kernel/head/<name>` → what it names, at the version of the step that moved it — an app's file write, root's `head`, the genesis's step; a write that leaves the tree as it was states nothing" {
    const w = try filesWorld(false);
    defer w.deinit();
    const a = w.a();
    // The genesis's step: its installed apps' heads after its routes, each → the app record.
    const first = (try w.store().firstStep(a)).?;
    const gt = Value.cidOf((try w.store().get(a, first)).?.get("thread")).?;
    const g = try lastStepOf(w, gt);
    var last_route: usize = 0;
    var heads_seen: usize = 0;
    for (g.rec.get("stated").?.array, 0..) |x, i| {
        const it = logm.itemOf(x).?;
        if (std.mem.startsWith(u8, it.name, "kernel/route/")) last_route = i;
        if (std.mem.startsWith(u8, it.name, logm.HEAD_FACTS)) {
            try testing.expect(i > last_route);
            try testing.expectEqualSlices(u8, (try w.head(it.name[logm.HEAD_FACTS.len..])).?, it.value);
            heads_seen += 1;
        }
    }
    try testing.expectEqual(@as(usize, 2), heads_seen); // next/app, other/app
    try testing.expect(statedAt(g.rec, "kernel/head/next/app") != null);
    // An app's file write: its step states `kernel/head/next/docs` → the new tree, at its version.
    var m = cbor.MapBuilder.init(a);
    try m.put("path", S("next/docs/a/v"));
    try m.put("data", .{ .bytes = "hello" });
    const wr = try w.arrive(try signedBy(a, kk().stranger, "/files-write", try cbor.encode(a, m.value()), "hf1"));
    try testing.expectEqualStrings("finished", wr.state);
    const docs = (try w.head("next/docs")).?;
    const ws = try lastStepOf(w, wr.thread.?);
    const at = statedAt(ws.rec, "kernel/head/next/docs").?;
    try testing.expectEqualSlices(u8, docs, logm.itemOf(ws.rec.get("stated").?.array[at]).?.value);
    const hf = try w.store().events(a, .{ .name = "kernel/head/next/docs", .latest = true });
    try testing.expectEqual(@as(usize, 1), hf.len);
    try testing.expectEqual(ws.tick, hf[0].version.tick);
    try testing.expectEqual(@as(i64, @intCast(at + 1)), hf[0].version.i);
    try testing.expectEqualSlices(u8, docs, hf[0].record);
    // The same file written again: the tree as it was — no head statement, no new version.
    const again = try w.arrive(try signedBy(a, kk().stranger, "/files-write", try cbor.encode(a, m.value()), "hf2"));
    try testing.expectEqualStrings("finished", again.state);
    try testing.expect(statedAt((try lastStepOf(w, again.thread.?)).rec, "kernel/head/next/docs") == null);
    try testing.expectEqual(@as(usize, 1), (try w.store().events(a, .{ .name = "kernel/head/next/docs" })).len);
    // Root's `head`: its kernel step states `kernel/head/<name>` at its tick; set again unchanged, nothing.
    const ht = try setHead(w, "copy/docs", docs, "hf3");
    const hs = try lastStepOf(w, ht);
    try testing.expect(statedAt(hs.rec, "kernel/head/copy/docs") != null);
    const cf = try w.store().events(a, .{ .name = "kernel/head/copy/docs" });
    try testing.expectEqual(@as(usize, 1), cf.len);
    try testing.expectEqual(hs.tick, cf[0].version.tick);
    try testing.expectEqualSlices(u8, docs, (try w.head("copy/docs")).?);
    const ht2 = try setHead(w, "copy/docs", docs, "hf4");
    try testing.expect(statedAt((try lastStepOf(w, ht2)).rec, "kernel/head/copy/docs") == null);
    try testing.expectEqual(@as(usize, 1), (try w.store().events(a, .{ .name = "kernel/head/copy/docs" })).len);
}

test "heads as facts: an app cannot state `kernel/head/…` (an app states facts under its own name); its plain `next/app` is its own fact and leaves the install as it was" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    var rs = std.array_list.Managed(Value).init(arena.allocator());
    try rs.appendSlice(try startRows(arena.allocator()));
    try rs.append(try row(arena.allocator(), &.{ .{ "kind", S("request") }, .{ "path", S("/emitname") }, .{ "role", S("user") }, .{ "handler", S("next.main.emitname") } }));
    const w = try World.init(testing.allocator, rs.items, true);
    defer w.deinit();
    const a = w.a();
    const install = (try w.head("next/app")).?;
    const forged = try w.arrive(try signedBy(a, kk().stranger, "/emitname", "kernel/head/next/app", "hn1"));
    const err = Value.str((try bodyOf(a, forged.answer)).get("error")) orelse return error.NotRefused;
    try testing.expect(std.mem.indexOf(u8, err, "an app states facts under its own name") != null);
    try testing.expectEqual(@as(usize, 1), (try w.store().events(a, .{ .name = "kernel/head/next/app" })).len);
    const own = try w.arrive(try signedBy(a, kk().stranger, "/emitname", "next/app", "hn2"));
    try testing.expect((try bodyOf(a, own.answer)).get("emitted") != null);
    try testing.expectEqual(@as(usize, 1), (try w.store().events(a, .{ .name = "next/app" })).len);
    try testing.expectEqualSlices(u8, install, (try w.head("next/app")).?);
    const u = try w.arrive(try signedBy(a, kk().stranger, "/user", "still", "hn3"));
    try testing.expectEqualStrings("finished", u.state);
    try testing.expectEqualStrings("/user", Value.str((try bodyOf(a, u.answer)).get("path")).?);
}

test "heads as facts: a `facts` lookup over `kernel/head/next/` is handed the install's record and the file tree by its ID (`record` null) — a kernel call's and the host's `events`" {
    const w = try filesWorld(false);
    defer w.deinit();
    const a = w.a();
    _ = try filesOp(w, "/files-write", "next/docs/a/v", "hello", "hs1");
    const docs = (try w.head("next/docs")).?;
    const install = (try w.head("next/app")).?;
    const q = try row(a, &.{ .{ "prefix", S("kernel/head/next/") }, .{ "latest", .{ .bool = true } } });
    const got = (try srcCall(w, q)).get("rows") orelse return error.NoRows;
    const host = (try program.eventsValue(a, w.store(), .{ .name = "kernel/head/next/", .prefix = true, .latest = true })).array;
    for ([_][]const Value{ got.array, host }) |rows| {
        try testing.expectEqual(@as(usize, 2), rows.len);
        try testing.expectEqualStrings("kernel/head/next/app", Value.str(rows[0].get("name")).?);
        try testing.expectEqualStrings("app", Value.str(rows[0].get("record").?.get("kind")).?);
        try testing.expectEqualSlices(u8, install, Value.cidOf(rows[0].get("id")).?);
        try testing.expectEqualStrings("kernel/head/next/docs", Value.str(rows[1].get("name")).?);
        try testing.expect(rows[1].get("record").? == .null);
        try testing.expectEqualSlices(u8, docs, Value.cidOf(rows[1].get("id")).?);
    }
}

test "heads as facts: a reinstall is the install's next version — both versions in order (the genesis's, root's `head`), the first by `limit: 1`, the head the newer" {
    const w = try filesWorld(false);
    defer w.deinit();
    const a = w.a();
    const v1 = (try w.head("next/app")).?;
    const r1 = (try w.store().get(a, v1)).?;
    var nb = cbor.MapBuilder.init(a);
    for (r1.map) |e| try nb.put(e.key, e.value);
    try nb.put("description", S("v2"));
    const blk = try cbor.block(a, nb.value());
    try Mem.put(@ptrCast(&w.mem), blk.cid, blk.bytes);
    const ht = try setHead(w, "next/app", blk.cid, "hr1");
    const rows = try w.store().events(a, .{ .name = "kernel/head/next/app" });
    try testing.expectEqual(@as(usize, 2), rows.len);
    try testing.expectEqualSlices(u8, v1, rows[0].record);
    try testing.expectEqualSlices(u8, blk.cid, rows[1].record);
    const first = (try w.store().firstStep(a)).?;
    const gt = Value.cidOf((try w.store().get(a, first)).?.get("thread")).?;
    try testing.expectEqual((try lastStepOf(w, gt)).tick, rows[0].version.tick);
    try testing.expectEqual((try lastStepOf(w, ht)).tick, rows[1].version.tick);
    const one = try w.store().events(a, .{ .name = "kernel/head/next/app", .limit = 1 });
    try testing.expectEqual(@as(usize, 1), one.len);
    try testing.expectEqualSlices(u8, v1, one[0].record);
    try testing.expectEqualStrings("app", Value.str((try w.store().get(a, one[0].record)).?.get("kind")).?);
    try testing.expectEqualSlices(u8, blk.cid, (try w.head("next/app")).?);
    // The reinstalled app still answers (its handlers resolve through v2).
    try testing.expectEqualStrings("hello", Value.bytesOf((try filesOp(w, "/files-write", "next/docs/a/v", "hello", "hr2")).get("back")).?);
}

test "runtime stage B (7.3.5): a `facts` lookup in a step sees the step's own earlier fact with its version; rows are {name, version: {tick, i}, record, id}, no `cid`, no `place` (objects: `id` the content's)" {
    const w = try filesWorld(false);
    defer w.deinit();
    const a = w.a();
    const c = try w.arrive(try signedBy(a, kk().stranger, "/stated", "", "fs1"));
    try testing.expectEqualStrings("finished", c.state);
    const rows = (try bodyOf(a, c.answer)).get("rows").?.array;
    try testing.expectEqual(@as(usize, 1), rows.len);
    try testing.expectEqual(@as(usize, 4), rows[0].map.len);
    try testing.expect(rows[0].get("cid") == null);
    try testing.expectEqualStrings("next/ping", Value.str(rows[0].get("name")).?);
    try testing.expectEqualStrings("s", Value.str(rows[0].get("record").?.get("v")).?);
    try testing.expect(rows[0].get("place") == null);
    const pl = rows[0].get("version").?;
    try testing.expectEqual(@as(usize, 2), pl.map.len);
    // The version the index gives the same fact once committed.
    const ix = (try w.store().events(a, .{ .name = "next/ping" }))[0];
    try testing.expectEqualSlices(u8, ix.record, Value.cidOf(rows[0].get("id")).?);
    try testing.expectEqual(ix.version.tick, @as(i64, @intCast(Value.intOf(pl.get("tick")).?)));
    try testing.expectEqual(ix.version.i, @as(i64, @intCast(Value.intOf(pl.get("i")).?)));
    try testing.expectEqual(@as(i64, 1), ix.version.i);
}

test "runtime stage B (7.3.6): no import opens a block by its hash — get, put, putblock, head, advance, emit and events answer 52 (unknown, as any import the kernel does not know); `state` answers the ID (objects, R3: its length, 36, asked with no room)" {
    const w = try filesWorld(false);
    defer w.deinit();
    const a = w.a();
    const blocks = w.mem.blocks.count();
    const c = try w.arrive(try signedBy(a, kk().stranger, "/oldimports", "", "fo1"));
    try testing.expectEqualStrings("finished", c.state);
    const b = try bodyOf(a, c.answer);
    for ([_][]const u8{ "get", "put", "putblock", "head", "advance", "emit", "events" }) |imp| {
        try testing.expectEqual(@as(i128, 52), b.get(imp).?.int);
    }
    try testing.expectEqual(@as(i128, 36), b.get("state").?.int);
    try testing.expectEqual(@as(usize, 1), (try w.store().events(a, .{ .name = "next/ping" })).len);
    try testing.expect(w.mem.blocks.count() > blocks);
}

test "runtime stage B (7.3.7): call by reference \"<app>.<fn>\" reaches the callee; an unknown app, an unknown function and a malformed reference fail naming the reference" {
    const w = try filesWorld(false);
    defer w.deinit();
    const a = w.a();
    const ok = try w.arrive(try signedBy(a, kk().stranger, "/callref", "next.fakepass", "fc1"));
    const out = try cbor.decode(a, Value.bytesOf((try bodyOf(a, ok.answer)).get("out")).?);
    try testing.expect(out.get("pass").?.get("principal") != null);
    // The twin app's function by its own name: the same code, reached as `other`.
    const tw = try w.arrive(try signedBy(a, kk().stranger, "/callref", "other.fakepass", "fc2"));
    try testing.expect((try bodyOf(a, tw.answer)).get("out") != null);
    for ([_][]const u8{ "nobody.x", "next.nosuch", "next" }, 0..) |ref, i| {
        const c = try w.arrive(try signedBy(a, kk().stranger, "/callref", ref, try std.fmt.allocPrint(a, "fc{d}", .{i + 3})));
        const err = Value.str((try bodyOf(a, c.answer)).get("error")) orelse return error.NotRefused;
        try testing.expect(std.mem.indexOf(u8, err, ref) != null);
    }
}

// ---------------------------------------------------------------- design 6: key work is a launched thread
//
// The tests below are named by the guarantee each proves (plan-signing-thread.md, H). The test
// program `next` holds the kernel service `signer` here and calls `sign` itself (the signer app's
// place: its purpose check is the signer app's, skein-signer); the host is played by the test,
// which answers with the instance's own key.

const SIGN_PROTOCOL = "certificate signature";
const SIGNED_DATA = "the certificate's bytes";

fn signRows(a: std.mem.Allocator, answer_row: bool) ![]const Value {
    const T = Value{ .bool = true };
    var rs = std.array_list.Managed(Value).init(a);
    try rs.append(try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/sign") }, .{ "role", S("user") }, .{ "handler", S("next.main.sign") } }));
    try rs.append(try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/sign-nowait") }, .{ "role", S("user") }, .{ "handler", S("next.main.sign") }, .{ "nowait", T } }));
    try rs.append(try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/sign-incall") }, .{ "role", S("user") }, .{ "handler", S("next.main.sign") }, .{ "incall", T } }));
    try rs.append(try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/oldwallet") }, .{ "role", S("user") }, .{ "handler", S("next.main.oldwallet") } }));
    try rs.append(try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/awaitthread") }, .{ "role", S("user") }, .{ "handler", S("next.main.awaitthread") } }));
    try rs.append(try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/fieldsrun-sign") }, .{ "role", S("user") }, .{ "handler", S("next.main.fieldsrun") } }));
    try rs.append(try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/four") }, .{ "role", S("user") }, .{ "handler", S("next.main.four") } }));
    try rs.append(try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/selfwait") }, .{ "role", S("user") }, .{ "handler", S("next.main.selfwait") } }));
    try rs.append(try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/signthen") }, .{ "role", S("user") }, .{ "handler", S("next.main.signthen") } }));
    try rs.append(try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/signcheck") }, .{ "role", S("anyone") }, .{ "checks", try strs(a, &.{"next.main.signin"}) }, .{ "handler", S("next.main.handle") } }));
    try rs.append(try row(a, &.{ .{ "kind", S("read") }, .{ "path", S("/signread") }, .{ "role", S("anyone") }, .{ "handler", S("next.main.signin") } }));
    try rs.append(try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/kernel/route") }, .{ "role", S("root") }, .{ "handler", S("kernel.route") } }));
    if (answer_row) try rs.append(try signAnswerRow(a));
    return rs.items;
}

/// The kernel row the host's answers come in at (design 6): `/kernel/sign`, role user (the kernel
/// checks the sender is the instance's own key).
fn signAnswerRow(a: std.mem.Allocator) !Value {
    return row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/kernel/sign") }, .{ "role", S("user") }, .{ "handler", S("kernel.sign") } });
}

/// `service`: the app `next` holds the kernel service `signer`; `answer_row`: the image carries
/// `/kernel/sign`.
fn signWorld(service: bool, answer_row: bool) !*World {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    const sv: ?Value = if (service) try row(a, &.{.{ "next", try strs(a, &.{grants.SIGNER}) }}) else null;
    return World.initFull(testing.allocator, try signRows(a, answer_row), true, &.{}, sv);
}

fn sigFrame(a: std.mem.Allocator) ![]u8 {
    return brc100.encode(a, .{ .op = .create_signature, .level = 2, .protocol = SIGN_PROTOCOL, .key_id = "k1", .counterparty = .anyone, .data = SIGNED_DATA });
}

fn encFrame(a: std.mem.Allocator) ![]u8 {
    return brc100.encode(a, .{ .op = .encrypt, .level = 2, .protocol = "certificate field encryption", .key_id = "f1", .counterparty = .{ .key = kk().stranger.public }, .data = "a field" });
}

/// The instance's wallet's answer to sigFrame over `data` (the right data: SIGNED_DATA).
fn sigAnswer(a: std.mem.Allocator, data: []const u8) ![]u8 {
    return brc100.okFrame(a, try kk().instance.signAnyone(a, SIGN_PROTOCOL, "k1", data));
}

/// The host's hand-in of `frame` for the signing thread `thread`, signed by `by` (the instance: its
/// own key) under the `signed` scheme: POST /kernel/sign {thread, frame}.
fn handIn(a: std.mem.Allocator, by: Key, thread: []const u8, frame: []const u8, nonce: []const u8) !Value {
    var m = cbor.MapBuilder.init(a);
    try m.put("thread", cbor.cidv(thread));
    try m.put("frame", .{ .bytes = frame });
    return signedBy(a, by, "/kernel/sign", try cbor.encode(a, m.value()), nonce);
}

const SignAsk = struct { t: []const u8, s: []const u8, entry: []const u8 };

/// A request at `path` whose handler signs `frame` and awaits the signing thread: the request's
/// thread, waiting, and the signing thread it awaits.
fn askSign(w: *World, path: []const u8, frame: []const u8, nonce: []const u8) !SignAsk {
    const c = try w.arrive(try signedBy(w.a(), kk().stranger, path, frame, nonce));
    try testing.expectEqualStrings("waiting", c.state);
    const t = c.thread.?;
    const tip = try lastOf(w.store(), w.a(), t);
    return .{ .t = t, .s = Value.cidOf(tip.get("end").?.get("continue").?.get("wait").?.array[0]).?, .entry = c.entry };
}

/// The statements of `kernel/sign/<s>` (the signing thread's request, as the host's store indexes it).
fn signFacts(w: *World, s: []const u8) ![]storem.EventRow {
    const name = try std.mem.concat(w.a(), u8, &.{ logm.SIGN_FACTS, try cidm.format(w.a(), s) });
    return w.store().events(w.a(), .{ .name = name });
}

/// The signing threads waiting for their answer from outside: each `kernel/sign/<S>` whose S's
/// latest step waits `from: "door"`.
fn signWaiting(w: *World) !usize {
    var n: usize = 0;
    for (try w.store().events(w.a(), .{ .name = logm.SIGN_FACTS, .prefix = true })) |r| {
        const s = Value.cidOf((try w.store().get(w.a(), r.record)).?.get("thread")).?;
        if (scheduler.Runtime.endKind(try lastOf(w.store(), w.a(), s)) == .door) n += 1;
    }
    return n;
}

/// The hand-in's commit reply: it opened no thread (its commit step is the signing thread's next).
fn expectHandedIn(c: @FieldType(scheduler.Runtime.CommitOut, "committed")) !void {
    try testing.expectEqualStrings("none", c.state);
    try testing.expect(c.thread == null and c.answer == null);
}

/// The answer of the request thread `t` (its last update's stdout), decoded.
fn threadAnswer(w: *World, t: []const u8) !Value {
    const r = try w.rt.answerOf(w.a(), t);
    return bodyOf(w.a(), r.answer);
}

test "design 6, S1 \"key work is a launched thread\": a step's `sign` returns the identity of a thread, no answer; the step awaits it and ends waiting; the thread's origin carries the frame and no program; its request, the fact kernel/sign/<it> {thread} (a pointer, not the frame), is stated with the save; the old `wallet` import is not bound" {
    const w = try signWorld(true, true);
    defer w.deinit();
    const a = w.a();
    const frame = try sigFrame(a);
    const x = try askSign(w, "/sign", frame, "s1");
    // The origin: {kind: thread, sign: <the frame>, cause: {thread: the request's thread, step: its
    // step before the one that signed (the commit step), place: 0}} — no entry, no tick.
    const o = (try w.store().get(a, x.s)).?;
    try testing.expect(logm.isSignOrigin(o));
    try testing.expectEqualSlices(u8, frame, Value.bytesOf(o.get("sign")).?);
    try testing.expect(o.get("program") == null);
    try testing.expectEqual(@as(usize, 3), o.map.len);
    const cause = o.get("cause").?;
    try testing.expectEqualSlices(u8, x.t, Value.cidOf(cause.get("thread")).?);
    try testing.expectEqualSlices(u8, (try stepRows(w.store(), a, x.t))[0].record, Value.cidOf(cause.get("step")).?);
    try testing.expectEqual(@as(i128, 0), Value.intOf(cause.get("place")).?);
    // Waiting: its one step, `kernel.sign`, ends waiting for the answer from outside; the launcher
    // waits on it.
    try testing.expectEqual(@as(usize, 1), try w.threadFacts(x.s));
    const sl = try lastOf(w.store(), a, x.s);
    try testing.expectEqualStrings("kernel.sign", Value.str(sl.get("method")).?);
    try testing.expectEqual(scheduler.Runtime.EndKind.door, scheduler.Runtime.endKind(sl));
    try testing.expectEqualStrings("kernel.sign.end", Value.str(sl.get("end").?.get("continue").?.get("method")).?);
    try testing.expectEqual(@as(usize, 1), try signWaiting(w));
    // Its request stated once, by that step: the content {thread} (runtime stage B, objects).
    const ns = try signFacts(w, x.s);
    try testing.expectEqual(@as(usize, 1), ns.len);
    const rec = (try w.store().get(a, ns[0].record)).?;
    try testing.expectEqual(@as(usize, 1), rec.map.len);
    try testing.expectEqualSlices(u8, x.s, Value.cidOf(rec.get("thread")).?);
    try testing.expect(rec.get("frame") == null);
    // The old import: not bound (an unknown import answers 52, ENOSYS); the host was asked nothing.
    const c = try w.arrive(try signedBy(a, kk().stranger, "/oldwallet", "", "s1w"));
    try testing.expectEqual(@as(i128, 52), Value.intOf((try bodyOf(a, c.answer)).get("wallet")).?);
    try testing.expectEqual(@as(usize, 0), w.wallet.calls);
}

test "design 6, S1: an in-VM callee's `sign` (the signer app's place) launches for the step that called it; the step awaits it as its own" {
    const w = try signWorld(true, true);
    defer w.deinit();
    const a = w.a();
    const x = try askSign(w, "/sign-incall", try sigFrame(a), "s1c");
    const o = (try w.store().get(a, x.s)).?;
    try testing.expect(logm.isSignOrigin(o));
    try testing.expectEqualSlices(u8, x.t, Value.cidOf(o.get("cause").?.get("thread")).?);
    try expectHandedIn(try w.arrive(try handIn(a, kk().instance, x.s, try sigAnswer(a, SIGNED_DATA), "s1ca")));
    try testing.expectEqualStrings("finished", stateOf(try lastOf(w.store(), w.a(), x.t)));
}

test "design 6, S3 \"what the kernel can check, it checks\": a createSignature under counterparty anyone, signed by the instance's key, verifies against it — the entry's door says verified; the entry's commit step is the signing thread's next, and its `kernel.sign.end` step ends done with {frame, check}; the launcher resumes in the same write with `resolved`" {
    const w = try signWorld(true, true);
    defer w.deinit();
    const a = w.a();
    const x = try askSign(w, "/sign", try sigFrame(a), "s3");
    const ans = try sigAnswer(a, SIGNED_DATA);
    const c = try w.arrive(try handIn(a, kk().instance, x.s, ans, "s3a"));
    try expectHandedIn(c);
    // The verdict in the entry's door.
    const e = (try w.store().get(a, c.entry)).?;
    try testing.expectEqualStrings("verified", Value.str(e.get("door").?.get("sign")).?);
    // The signing thread's steps: `kernel.sign`, the entry's commit step, `kernel.sign.end`.
    const ss = try stepsOf(w.store(), a, x.s);
    try testing.expectEqual(@as(usize, 3), ss.len);
    try testing.expectEqualStrings("kernel.commit", Value.str(ss[1].get("method")).?);
    try testing.expectEqualSlices(u8, c.entry, Value.cidOf(ss[1].get("in")).?);
    try testing.expectEqualStrings("kernel.sign.end", Value.str(ss[1].get("end").?.get("continue").?.get("method")).?);
    const st = ss[2];
    try testing.expectEqualStrings("kernel.sign.end", Value.str(st.get("method")).?);
    try testing.expectEqualStrings("finished", stateOf(st));
    const sd = try endOf(w.store(), a, st, "done");
    try testing.expectEqualSlices(u8, ans, Value.bytesOf(sd.get("frame")).?);
    try testing.expectEqualStrings("verified", Value.str(sd.get("check")).?);
    try testing.expectEqualSlices(u8, c.entry, Value.cidOf(st.get("in")).?);
    // The launcher resumed in this write: finished, on the `resolved` entry.
    const tl = try lastOf(w.store(), a, x.t);
    try testing.expectEqualStrings("finished", stateOf(tl));
    try testing.expectEqualSlices(u8, c.entry, Value.cidOf(tl.get("in")).?);
    const r = try threadAnswer(w, x.t);
    try testing.expectEqualSlices(u8, x.s, Value.cidOf(r.get("thread")).?);
    try testing.expectEqualStrings("finished", Value.str(r.get("state")).?);
    try testing.expectEqualSlices(u8, ans, Value.bytesOf(r.get("result").?.get("frame")).?);
    // Its commit step, its handler's step (waits), its step on the outcome.
    try testing.expectEqual(@as(usize, 3), try w.threadFacts(x.t));
    // A getPublicKey under counterparty anyone (computed by the SDK, but asked here): checked as well.
    const pk = try brc100.encode(a, .{ .op = .get_public_key, .level = 2, .protocol = SIGN_PROTOCOL, .key_id = "k1", .counterparty = .anyone, .for_self = true });
    const y = try askSign(w, "/sign", pk, "s3k");
    const want = (try PW.anyone().getPublicKey(a, .{ .protocol = .{ .security_level = 2, .name = SIGN_PROTOCOL }, .key_id = "k1", .counterparty = .{ .type_ = .other, .public_key = try curve.PublicKey.fromSec1(&kk().instance.public) }, .for_self = false })).toCompressedSec1();
    const ck = try w.arrive(try handIn(a, kk().instance, y.s, try brc100.okFrame(a, &want), "s3ka"));
    try testing.expectEqualStrings("verified", Value.str((try w.store().get(a, ck.entry)).?.get("door").?.get("sign")).?);
    try testing.expectEqualStrings("finished", stateOf(try lastOf(w.store(), w.a(), y.s)));
}

test "design 6, signCheck reads the protocol as BRC-43 does: a capitalized, padded protocol is the derivation's and verifies; a protocol BRC-43 refuses is failed" {
    const w = try signWorld(true, true);
    defer w.deinit();
    const a = w.a();
    // " Certificate Signature" derives under "certificate signature" (what the host's go-sdk wallet does).
    const capital = try brc100.encode(a, .{ .op = .create_signature, .level = 2, .protocol = " Certificate Signature", .key_id = "k1", .counterparty = .anyone, .data = SIGNED_DATA });
    const x = try askSign(w, "/sign", capital, "bc1");
    const c = try w.arrive(try handIn(a, kk().instance, x.s, try sigAnswer(a, SIGNED_DATA), "bc1a"));
    try testing.expectEqualStrings("verified", Value.str((try w.store().get(a, c.entry)).?.get("door").?.get("sign")).?);
    // "abcd" is under BRC-43's five characters: no key derives under it; an answer is failed.
    const short = try brc100.encode(a, .{ .op = .create_signature, .level = 2, .protocol = "abcd", .key_id = "k1", .counterparty = .anyone, .data = SIGNED_DATA });
    const y = try askSign(w, "/sign", short, "bc2");
    const d = try w.arrive(try handIn(a, kk().instance, y.s, try sigAnswer(a, SIGNED_DATA), "bc2a"));
    try testing.expectEqualStrings("failed", Value.str((try w.store().get(a, d.entry)).?.get("door").?.get("sign")).?);
    try testing.expectEqualStrings("errored", stateOf(try lastOf(w.store(), w.a(), y.s)));
}

test "design 6 (never stated good on a failed verify): a returned signature that does not verify against the instance's key is admitted, its door says failed; the signing thread ends errored; the launcher resumes with the error; no step of it ends done" {
    const w = try signWorld(true, true);
    defer w.deinit();
    const a = w.a();
    const x = try askSign(w, "/sign", try sigFrame(a), "s7");
    const c = try w.arrive(try handIn(a, kk().instance, x.s, try sigAnswer(a, "other bytes"), "s7a"));
    try testing.expectEqualStrings("failed", Value.str((try w.store().get(a, c.entry)).?.get("door").?.get("sign")).?);
    const st = try lastOf(w.store(), w.a(), x.s);
    try testing.expectEqualStrings("errored", stateOf(st));
    const sf = try endOf(w.store(), a, st, "failed");
    try testing.expectEqualStrings("cant-do", Value.str(sf.get("kind")).?);
    try testing.expectEqualStrings("the answer does not verify against the instance's key", Value.str(sf.get("message")).?);
    const r = try threadAnswer(w, x.t);
    try testing.expectEqualStrings("errored", Value.str(r.get("state")).?);
    try testing.expectEqualStrings("the answer does not verify against the instance's key", Value.str(r.get("error").?.get("message")).?);
    for (try stepsOf(w.store(), a, x.s)) |rec| try testing.expect(!std.mem.eql(u8, "finished", stateOf(rec)));
    // The same for a key that is not the instance's anyone child.
    const pk = try brc100.encode(a, .{ .op = .get_public_key, .level = 2, .protocol = SIGN_PROTOCOL, .key_id = "k1", .counterparty = .anyone, .for_self = true });
    const y = try askSign(w, "/sign", pk, "s7k");
    const ck = try w.arrive(try handIn(a, kk().instance, y.s, try brc100.okFrame(a, &kk().stranger.public), "s7ka"));
    try testing.expectEqualStrings("failed", Value.str((try w.store().get(a, ck.entry)).?.get("door").?.get("sign")).?);
    try testing.expectEqualStrings("errored", stateOf(try lastOf(w.store(), w.a(), y.s)));
}

test "design 6, S3 \"an answer the kernel cannot check is recorded as the host's answer\": encrypt under another party — the door says host, the signing thread ends finished with the host's frame; the wallet's own error ends it errored with the wallet's message" {
    const w = try signWorld(true, true);
    defer w.deinit();
    const a = w.a();
    const x = try askSign(w, "/sign", try encFrame(a), "s6");
    const ans = try brc100.okFrame(a, "the ciphertext");
    const c = try w.arrive(try handIn(a, kk().instance, x.s, ans, "s6a"));
    try testing.expectEqualStrings("host", Value.str((try w.store().get(a, c.entry)).?.get("door").?.get("sign")).?);
    const st = try lastOf(w.store(), w.a(), x.s);
    try testing.expectEqualStrings("finished", stateOf(st));
    try testing.expectEqualStrings("host", Value.str((try endOf(w.store(), a, st, "done")).get("check")).?);
    try testing.expectEqualSlices(u8, ans, Value.bytesOf((try threadAnswer(w, x.t)).get("result").?.get("frame")).?);
    // A signature under counterparty self (Q-O2): served, recorded as the host's answer.
    const self_sig = try brc100.encode(a, .{ .op = .create_signature, .level = 2, .protocol = SIGN_PROTOCOL, .key_id = "k1", .counterparty = .self, .data = SIGNED_DATA });
    const z = try askSign(w, "/sign", self_sig, "s6s");
    const cz = try w.arrive(try handIn(a, kk().instance, z.s, try sigAnswer(a, "anything"), "s6sa"));
    try testing.expectEqualStrings("host", Value.str((try w.store().get(a, cz.entry)).?.get("door").?.get("sign")).?);
    try testing.expectEqualStrings("finished", stateOf(try lastOf(w.store(), w.a(), z.s)));
    // The wallet's error frame.
    const y = try askSign(w, "/sign", try encFrame(a), "s6e");
    const ce = try w.arrive(try handIn(a, kk().instance, y.s, try brc100.errorFrame(a, 1, "no such key"), "s6ea"));
    try testing.expectEqualStrings("host", Value.str((try w.store().get(a, ce.entry)).?.get("door").?.get("sign")).?);
    const ey = try lastOf(w.store(), w.a(), y.s);
    try testing.expectEqualStrings("errored", stateOf(ey));
    try testing.expectEqualStrings("no such key", Value.str((try endOf(w.store(), a, ey, "failed")).get("message")).?);
    try testing.expectEqualStrings("no such key", Value.str((try threadAnswer(w, y.t)).get("error").?.get("message")).?);
}

test "design 6, S3 \"the answer is checked before it is written\": an answer not signed by the instance's own key, for a thread that is no signing thread, a malformed frame, or a second answer for one thread is refused at CHECK, nothing written" {
    const w = try signWorld(true, true);
    defer w.deinit();
    const a = w.a();
    const x = try askSign(w, "/sign", try sigFrame(a), "s8");
    const good = try sigAnswer(a, SIGNED_DATA);
    const tip0 = try w.tip();
    const Case = struct { rec: Value, status: i128, code: []const u8 };
    const cases = [_]Case{
        // Signed by another key: not the key holder the request went to.
        .{ .rec = try handIn(a, kk().stranger, x.s, good, "r1"), .status = 403, .code = "ERR_FORBIDDEN" },
        // Unsigned: the row is role user (a proven sender).
        .{ .rec = try plain(a, "/kernel/sign", "x"), .status = 401, .code = "ERR_UNAUTHORIZED" },
        // A thread that is not a signing thread (the launcher itself).
        .{ .rec = try handIn(a, kk().instance, x.t, good, "r2"), .status = 400, .code = "ERR_KERNEL_OP" },
        // A frame that is no result of createSignature (a 33-byte key).
        .{ .rec = try handIn(a, kk().instance, x.s, try brc100.okFrame(a, &kk().instance.public), "r3"), .status = 400, .code = "ERR_KERNEL_OP" },
        // No frame.
        .{ .rec = try signedBy(a, kk().instance, "/kernel/sign", try cbor.encode(a, try row(a, &.{.{ "thread", cbor.cidv(x.s) }})), "r4"), .status = 400, .code = "ERR_KERNEL_OP" },
    };
    for (cases) |cs| {
        const r = try w.check(cs.rec);
        try testing.expect(r == .refused);
        try testing.expectEqual(cs.status, r.refused.status);
        try testing.expectEqualStrings(cs.code, r.refused.code.?);
        try testing.expectEqualSlices(u8, tip0, try w.tip());
    }
    try testing.expectEqual(@as(usize, 1), try w.threadFacts(x.s));
    // The good answer, then a second for the same thread: refused (it waits no more).
    _ = try w.arrive(try handIn(a, kk().instance, x.s, good, "r5"));
    const tip1 = try w.tip();
    const r = try w.check(try handIn(a, kk().instance, x.s, good, "r6"));
    try testing.expect(r == .refused);
    try testing.expectEqual(@as(i128, 409), r.refused.status);
    try testing.expectEqualStrings("ERR_NOT_WAITING", r.refused.code.?);
    try testing.expectEqualSlices(u8, tip1, try w.tip());
    // A READY for a sign row without its verdict, or with one outside verified | failed | host: invalid.
    const y = try askSign(w, "/sign", try sigFrame(a), "s8b");
    const ok = try w.check(try handIn(a, kk().instance, y.s, good, "r7"));
    var no = cbor.MapBuilder.init(a);
    for (ok.ready.map) |e| if (!std.mem.eql(u8, e.key, "sign")) try no.put(e.key, e.value);
    try testing.expect((try w.commit(no.value())) == .invalid);
    try no.put("sign", S("trusted"));
    try testing.expect((try w.commit(no.value())) == .invalid);
}

test "design 6 / stage S2: two answers for one signing thread, both checked while it waits — the first commits; the second's COMMIT finds the wait CHECK read gone (S's latest step ends done): `again` (store), nothing written; checked again it is refused 409 ERR_NOT_WAITING" {
    const w = try signWorld(true, true);
    defer w.deinit();
    const a = w.a();
    const x = try askSign(w, "/sign", try sigFrame(a), "tw");
    const good = try sigAnswer(a, SIGNED_DATA);
    const ra = try w.check(try handIn(a, kk().instance, x.s, good, "tw1"));
    const rb_rec = try handIn(a, kk().instance, x.s, good, "tw2");
    const rb = try w.check(rb_rec);
    try testing.expect(ra == .ready and rb == .ready);
    try expectHandedIn((try w.commit(ra.ready)).committed);
    const tip = try w.tip();
    const steps = try w.threadFacts(x.s);
    try expectAgain(try w.commit(rb.ready), .store);
    try testing.expectEqualSlices(u8, tip, try w.tip());
    try testing.expectEqual(steps, try w.threadFacts(x.s));
    const again = try w.check(rb_rec);
    try testing.expect(again == .refused);
    try testing.expectEqual(@as(i128, 409), again.refused.status);
    try testing.expectEqualStrings("ERR_NOT_WAITING", again.refused.code.?);
}

test "design 6, S3 \"external events come through routes\": without the row /kernel/sign the answer is refused and the thread waits; root adds the row, the answer is admitted and states kernel/request/kernel/sign" {
    const w = try signWorld(true, false);
    defer w.deinit();
    const a = w.a();
    const x = try askSign(w, "/sign", try sigFrame(a), "s9");
    const ans = try sigAnswer(a, SIGNED_DATA);
    const r = try w.check(try handIn(a, kk().instance, x.s, ans, "s9a"));
    try testing.expect(r == .refused);
    try testing.expectEqual(@as(i128, 404), r.refused.status);
    try testing.expectEqual(@as(usize, 1), try w.threadFacts(x.s));
    var body = cbor.MapBuilder.init(a);
    try body.put("op", S("add"));
    try body.put("row", try signAnswerRow(a));
    _ = try w.arrive(try signedBy(a, kk().root, "/kernel/route", try cbor.encode(a, body.value()), "s9r"));
    _ = try w.arrive(try handIn(a, kk().instance, x.s, ans, "s9b"));
    try testing.expectEqualStrings("finished", stateOf(try lastOf(w.store(), w.a(), x.s)));
    try testing.expectEqual(@as(usize, 1), (try factsNamed(w, "kernel/request/kernel/sign")).len);
}

test "design 6, S2 \"only the key operations are served\": `sign` takes 8 (a derived key), 11, 12, 13, 15; it refuses 14 and 16 (a verdict is the program's own), the identity key (the input's self.identity), an unknown call and a frame that does not decode" {
    const w = try signWorld(true, true);
    defer w.deinit();
    const a = w.a();
    const other = kk().stranger.public;
    const served = [_]brc100.Request{
        .{ .op = .get_public_key, .level = 2, .protocol = "p", .key_id = "k", .counterparty = .{ .key = other }, .for_self = false },
        .{ .op = .encrypt, .level = 2, .protocol = "p", .key_id = "k", .counterparty = .self, .data = "d" },
        .{ .op = .decrypt, .level = 2, .protocol = "p", .key_id = "k", .counterparty = .{ .key = other }, .data = "d" },
        .{ .op = .create_hmac, .level = 2, .protocol = "p", .key_id = "k", .counterparty = .self, .data = "d" },
        .{ .op = .create_signature, .level = 1, .protocol = "amm pool", .key_id = "a_0", .counterparty = .anyone, .hash = [_]u8{9} ** 32 },
    };
    var nonce: [16]u8 = undefined;
    for (served, 0..) |q, i| {
        const c = try w.arrive(try signedBy(a, kk().stranger, "/sign-nowait", try brc100.encode(a, q), try std.fmt.bufPrint(&nonce, "s2s{d}", .{i})));
        const b = try bodyOf(a, c.answer);
        try testing.expect(logm.isSignOrigin((try w.store().get(a, Value.cidOf(b.get("thread")) orelse return error.NotLaunched)).?));
    }
    const Refused = struct { frame: []const u8, why: []const u8 };
    const refused = [_]Refused{
        .{ .frame = try brc100.encode(a, .{ .op = .verify_hmac, .level = 2, .protocol = "p", .key_id = "k", .counterparty = .self, .hmac = [_]u8{1} ** 32, .data = "d" }), .why = "sign: call 14 is not served" },
        .{ .frame = try brc100.encode(a, .{ .op = .verify_signature, .level = 2, .protocol = "p", .key_id = "k", .counterparty = .self, .for_self = true, .signature = "\x30\x06abcd", .data = "d" }), .why = "sign: call 16 is not served" },
        .{ .frame = &.{ 8, 0, 1, 0, 0xff, 0 }, .why = "sign: the identity key is the input's self.identity" },
        .{ .frame = &.{ 9, 0 }, .why = "sign: call 9 is not a key operation" },
        .{ .frame = &.{ 15, 0, 2 }, .why = "sign: the frame is not a BRC-100 request frame" },
    };
    for (refused, 0..) |r, i| {
        const c = try w.arrive(try signedBy(a, kk().stranger, "/sign-nowait", r.frame, try std.fmt.bufPrint(&nonce, "s2r{d}", .{i})));
        const e = Value.str((try bodyOf(a, c.answer)).get("error")) orelse return error.NotRefused;
        try testing.expect(std.mem.indexOf(u8, e, r.why) != null);
    }
}

test "design 6, S4 \"the signer service gates key work\": a program whose app does not hold the kernel service `signer` calling `sign` is refused; nothing is launched" {
    const w = try signWorld(false, true);
    defer w.deinit();
    const a = w.a();
    const c = try w.arrive(try signedBy(a, kk().stranger, "/sign-nowait", try sigFrame(a), "s12"));
    try testing.expectEqualStrings("sign: next does not hold the signer service", Value.str((try bodyOf(a, c.answer)).get("error")).?);
    try testing.expectEqual(@as(usize, 0), try signWaiting(w));
}

test "design 6 (E, kind 3) \"no key work in a check or a read\": `sign` from an app's check or a read row's call is refused (a kernel call launches nothing); the check refuses with it, the read answers it" {
    const w = try signWorld(true, true);
    defer w.deinit();
    const a = w.a();
    const tip0 = try w.tip();
    const r = try w.check(try plain(a, "/signcheck", try sigFrame(a)));
    try testing.expect(r == .refused);
    try testing.expect(std.mem.indexOf(u8, r.refused.reason, "sign: not in a check or a read") != null);
    const rd = try w.check(try plain(a, "/signread", try sigFrame(a)));
    try testing.expect(rd == .read);
    const e = Value.str((try cbor.decode(a, rd.read.answer.body)).get("error")).?;
    try testing.expect(std.mem.indexOf(u8, e, "sign: not in a check or a read") != null);
    try testing.expectEqualSlices(u8, tip0, try w.tip());
}

test "design 6, S1 \"a replay needs no host\": the log with signing threads (verified, the host's, errored) replayed into a fresh store and rebuilt in place gives the same keys and pointers — `log` only, no signer pointer — and nothing is asked of a host" {
    const w = try signWorld(true, true);
    defer w.deinit();
    const a = w.a();
    const x = try askSign(w, "/sign", try sigFrame(a), "s2r1");
    _ = try w.arrive(try handIn(a, kk().instance, x.s, try sigAnswer(a, SIGNED_DATA), "s2r1a"));
    const y = try askSign(w, "/sign", try encFrame(a), "s2r2");
    _ = try w.arrive(try handIn(a, kk().instance, y.s, try brc100.okFrame(a, "ct"), "s2r2a"));
    const z = try askSign(w, "/sign", try sigFrame(a), "s2r3");
    _ = try w.arrive(try handIn(a, kk().instance, z.s, try sigAnswer(a, "wrong"), "s2r3a"));
    // One still waiting.
    _ = try askSign(w, "/sign", try sigFrame(a), "s2r4");
    try testing.expectEqualStrings("log = ", (try ptrDump(a, &w.mem))[0..6]);
    var names: usize = 0;
    var it = w.mem.ptrs.iterator();
    while (it.next()) |_| names += 1;
    try testing.expectEqual(@as(usize, 1), names); // `log`
    try w.expectReplayAndRebuildSame();
    try testing.expectEqual(@as(usize, 0), w.wallet.calls);
}

test "design 6, S5/S6 \"no timeout\": at a start a signing thread still waiting goes on waiting — nothing written, its request the fact stated once (the host's store holds it), the thread and its launcher still waiting — and is answered after; start's reads do not grow with the instance's signing history (the WP-K9 bound)" {
    const w = try signWorld(true, true);
    defer w.deinit();
    const a = w.a();
    const none = try startReads(w);
    // A history of answered signing threads.
    var nonce: [16]u8 = undefined;
    for (0..30) |i| {
        const x = try askSign(w, "/sign", try sigFrame(a), try std.fmt.bufPrint(&nonce, "h{d}", .{i}));
        _ = try w.arrive(try handIn(a, kk().instance, x.s, try sigAnswer(a, SIGNED_DATA), try std.fmt.bufPrint(&nonce, "ha{d}", .{i})));
    }
    try testing.expectEqual(@as(usize, 0), try signWaiting(w));
    try testing.expect(try startReads(w) <= none + 4);
    // One left waiting, then a restart: a fresh writer over the same store.
    const x = try askSign(w, "/sign", try sigFrame(a), "s14");
    const tip0 = try w.tip();
    try testing.expectEqual(@as(usize, 1), (try signFacts(w, x.s)).len);
    var k = Kern{ .run = w.run };
    try testing.expect((try k.openWriter(w.mem.backend(), Kern.writerPeers(w))) == null);
    defer k.close();
    try k.rt().start();
    k.rt().kick();
    try testing.expectEqual(@as(usize, 1), (try signFacts(w, x.s)).len);
    try testing.expectEqualSlices(u8, tip0, (try k.store().logTip(a)).?);
    try testing.expectEqual(@as(usize, 1), (try stepRows(k.store(), a, x.s)).len);
    try testing.expectEqual(scheduler.Runtime.EndKind.door, scheduler.Runtime.endKind(try lastOf(k.store(), a, x.s)));
    try testing.expectEqualStrings("waiting", stateOf(try lastOf(k.store(), a, x.t)));
    // Answered through the restarted writer.
    const ck = try k.rt().check(a, try arrivalAt(a, try handIn(a, kk().instance, x.s, try sigAnswer(a, SIGNED_DATA), "s14a"), 900));
    try testing.expect(ck == .ready);
    const out = try k.rt().commit(a, ck.ready);
    try testing.expect(out == .committed);
    try testing.expectEqualStrings("finished", stateOf(try lastOf(k.store(), a, x.t)));
}

test "design 6 (guard) \"no code path makes the old in-step call\": the scheduler asks the host's key function in one place only, the door's brc104 lookup; no recorded answer, witness or `wallet` import is left" {
    const a = testing.allocator;
    const src = try std.Io.Dir.cwd().readFileAlloc(testing.io, "src/scheduler.zig", a, .limited(1 << 24));
    defer a.free(src);
    var n: usize = 0;
    var lines = std.mem.splitScalar(u8, src, '\n');
    while (lines.next()) |l| if (std.mem.indexOf(u8, l, "peers.wallet") != null) {
        n += 1;
        try testing.expect(std.mem.indexOf(u8, l, "doorm.Signer") != null);
    };
    try testing.expectEqual(@as(usize, 1), n);
    for ([_][]const u8{ "hWallet", "cWallet", "signerCall", "Witness", "\"oracle\"", ".wallet = " }) |gone| try testing.expect(std.mem.indexOf(u8, src, gone) == null);
    const prog = try std.Io.Dir.cwd().readFileAlloc(testing.io, "src/wasi.zig", a, .limited(1 << 22));
    defer a.free(prog);
    try testing.expect(std.mem.indexOf(u8, prog, "    wallet,") == null);
    try testing.expect(std.meta.stringToEnum(@import("wasi.zig").Fn, "wallet") == null);
}

test "N9: a wait naming the thread itself fails it with kind `failed` (its own id handed in as a signing answer)" {
    const w = try signWorld(true, true);
    defer w.deinit();
    const a = w.a();
    const x = try askSign(w, "/selfwait", try encFrame(a), "n9s");
    _ = try w.arrive(try handIn(a, kk().instance, x.s, try brc100.okFrame(a, x.t), "n9sa"));
    const tip = try lastOf(w.store(), w.a(), x.t);
    try testing.expectEqualStrings("errored", stateOf(tip));
    const f = try endOf(w.store(), a, tip, "failed");
    try testing.expectEqualStrings("failed", Value.str(f.get("kind")).?);
    try testing.expectEqualStrings("the step's wait names the thread itself", Value.str(f.get("message")).?);
    try testing.expectEqual(@as(usize, 3), try w.threadFacts(x.t));
}

test "N4: fields survive a restart — a thread waiting on an unanswered signing thread keeps {n: 1, note} in its latest step's vars; a fresh writer over the store steps `next` with them when the answer comes" {
    const w = try signWorld(true, true);
    defer w.deinit();
    const a = w.a();
    const frame = try encFrame(a);
    const x = try askSign(w, "/fieldsrun-sign", frame, "n4r");
    var k = Kern{ .run = w.run };
    try testing.expect((try k.openWriter(w.mem.backend(), Kern.writerPeers(w))) == null);
    defer k.close();
    try k.rt().start();
    k.rt().kick();
    const t0 = try lastOf(k.store(), a, x.t);
    try testing.expectEqualStrings("waiting", stateOf(t0));
    const f0 = try cbor.decode(a, (try varsOf(k.store(), a, t0)).?);
    try testing.expectEqual(@as(i128, 1), Value.intOf(f0.get("n")).?);
    const ck = try k.rt().check(a, try arrivalAt(a, try handIn(a, kk().instance, x.s, try brc100.okFrame(a, "c"), "n4ra"), 900));
    try testing.expect(ck == .ready);
    try testing.expect((try k.rt().commit(a, ck.ready)) == .committed);
    const t1 = try lastOf(k.store(), a, x.t);
    try testing.expectEqualStrings("finished", stateOf(t1));
    const f1 = try cbor.decode(a, (try varsOf(k.store(), a, t1)).?);
    try testing.expectEqual(@as(i128, 2), Value.intOf(f1.get("n")).?);
    try testing.expectEqualSlices(u8, frame, Value.bytesOf(f1.get("note")).?);
}

test "N7: four signing threads in one step, answered in the order 3, 1, 4, 2 — the waiter has no step until the fourth; then one step whose outcomes are in the wait's order 1-4" {
    const w = try signWorld(true, true);
    defer w.deinit();
    const a = w.a();
    const c = try w.arrive(try signedBy(a, kk().stranger, "/four", try encFrame(a), "n7"));
    try testing.expectEqualStrings("waiting", c.state);
    const t = c.thread.?;
    const ws = (try lastOf(w.store(), w.a(), t)).get("end").?.get("continue").?.get("wait").?.array;
    try testing.expectEqual(@as(usize, 4), ws.len);
    for ([_]usize{ 3, 1, 4, 2 }, 0..) |i, k| {
        var nonce: [8]u8 = undefined;
        const ans = try brc100.okFrame(a, try std.fmt.allocPrint(a, "cipher-{d}", .{i}));
        _ = try w.arrive(try handIn(a, kk().instance, Value.cidOf(ws[i - 1]).?, ans, try std.fmt.bufPrint(&nonce, "n7-{d}", .{i})));
        // Its commit step and its handler's step, then its step on the outcomes.
        try testing.expectEqual(@as(usize, if (k < 3) 2 else 3), (try stepRows(w.store(), a, t)).len);
    }
    try testing.expectEqualStrings("finished", stateOf(try lastOf(w.store(), w.a(), t)));
    const os = (try threadAnswer(w, t)).get("outcomes").?.array;
    try testing.expectEqual(@as(usize, 4), os.len);
    for (os, 1..) |o, i| {
        const want = try brc100.okFrame(a, try std.fmt.allocPrint(a, "cipher-{d}", .{i}));
        try testing.expectEqualSlices(u8, want, Value.bytesOf(o.get("value").?.get("frame")).?);
    }
}

test "N8: a log with a thread resting on an unanswered signing thread, then answered — a replay and a rebuild give the same keys; the rebuild marks every write a replay; no thread steps beyond what the log says" {
    const w = try signWorld(true, true);
    defer w.deinit();
    const a = w.a();
    const x = try askSign(w, "/sign", try sigFrame(a), "n8");
    const y = try askSign(w, "/sign", try sigFrame(a), "n8b"); // left waiting
    _ = try w.arrive(try handIn(a, kk().instance, x.s, try sigAnswer(a, SIGNED_DATA), "n8a"));
    try testing.expectEqualStrings("finished", stateOf(try lastOf(w.store(), w.a(), x.t)));
    const xs = (try stepRows(w.store(), a, x.t)).len;
    const ys = (try stepRows(w.store(), a, y.t)).len;
    try w.expectReplayAndRebuildSame();
    const replays = w.mem.replays;
    const entries = try logLen(a, w.store());
    try w.rebuild();
    try testing.expectEqual(entries + 1, w.mem.replays - replays);
    try testing.expectEqual(xs, (try stepRows(w.store(), a, x.t)).len);
    try testing.expectEqual(ys, (try stepRows(w.store(), a, y.t)).len);
    try testing.expectEqual(@as(usize, 1), (try stepRows(w.store(), a, y.s)).len);
    try testing.expectEqualStrings("waiting", stateOf(try lastOf(w.store(), w.a(), y.t)));
}

// ---- through the real signer app (test/boot/signer: the skein-signer build), named in-VM calls

/// A world whose app `next` is approved for the signer app's names `names` (genesis `calls`), the
/// signer app holding the kernel service `signer`; rows /signvia-<i> calling it under `purposes[i]`
/// (nowait; the row's settings handed to the handler by the check `rowpass`), and /kernel/sign.
fn signerWorld(names: []const []const u8, purposes: []const []const u8) !*World {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    var rs = std.array_list.Managed(Value).init(a);
    for (purposes, 0..) |p, i| try rs.append(try row(a, &.{ .{ "kind", S("request") }, .{ "path", S(try std.fmt.allocPrint(a, "/signvia-{d}", .{i})) }, .{ "role", S("user") }, .{ "checks", try strs(a, &.{"next.main.rowpass"}) }, .{ "handler", S("next.main.signvia") }, .{ "purpose", S(p) }, .{ "nowait", .{ .bool = true } } }));
    try rs.append(try signAnswerRow(a));
    const sv = try row(a, &.{.{ "signer", try strs(a, &.{grants.SIGNER}) }});
    const calls = try row(a, &.{.{ "next", try row(a, &.{.{ "signer", try strs(a, names) }}) }});
    return World.initExtra(testing.allocator, rs.items, true, &.{}, sv, .{ .calls = calls, .signer_app = true });
}

/// POST /signvia-<i> with frame: the answer's body.
fn signVia(w: *World, i: usize, frame: []const u8, nonce: []const u8) !Value {
    const c = try w.arrive(try signedBy(w.a(), kk().stranger, try std.fmt.allocPrint(w.a(), "/signvia-{d}", .{i}), frame, nonce));
    return bodyOf(w.a(), c.answer);
}

fn encTo(a: std.mem.Allocator, to: [33]u8) ![]u8 {
    return brc100.encode(a, .{ .op = .encrypt, .level = 2, .protocol = "certificate field encryption", .key_id = "f1", .counterparty = .{ .key = to }, .data = "a field" });
}

test "design 6, S4 \"an app not approved for the purpose is refused before the signer app runs\": the kernel refuses a named call under a name root did not approve; the signer app refuses a frame whose purpose is not the name's; nothing is launched; the approved purpose launches a signing thread for the calling step" {
    const w = try signerWorld(&.{"2/certificate signature"}, &.{ "2/certificate field encryption", "2/certificate signature" });
    defer w.deinit();
    const a = w.a();
    // Not approved: the kernel's named-call check (before the signer app runs).
    const r0 = try signVia(w, 0, try encTo(a, kk().stranger.public), "p0");
    const e0 = Value.str(r0.get("error")) orelse return error.NotRefused;
    try testing.expect(std.mem.indexOf(u8, e0, "2/certificate field encryption") != null);
    // Approved name, a frame of another purpose: the signer app's own refusal.
    const r1 = try signVia(w, 1, try encTo(a, kk().stranger.public), "p1");
    try testing.expectEqualStrings("called as \"2/certificate signature\": this request needs \"2/certificate field encryption\"", Value.str(r1.get("error")).?);
    try testing.expectEqual(@as(usize, 0), try signWaiting(w));
    // The approved purpose: launched; the signing thread is the calling step's.
    const r2 = try signVia(w, 1, try sigFrame(a), "p2");
    const s = Value.cidOf(r2.get("thread")) orelse return error.NotLaunched;
    const o = (try w.store().get(a, s)).?;
    try testing.expect(logm.isSignOrigin(o));
    const t = Value.cidOf(o.get("cause").?.get("thread")).?;
    try testing.expectEqualStrings("finished", stateOf(try lastOf(w.store(), w.a(), t))); // nowait: it answered
    try testing.expectEqual(@as(usize, 1), try signWaiting(w));
    // Answered by the instance's key: finished, verified.
    const c = try w.arrive(try handIn(a, kk().instance, s, try sigAnswer(a, SIGNED_DATA), "p2a"));
    try testing.expectEqualStrings("verified", Value.str((try w.store().get(a, c.entry)).?.get("door").?.get("sign")).?);
    try testing.expectEqualStrings("finished", stateOf(try lastOf(w.store(), w.a(), s)));
}

test "design 6, S4 \"names are level + protocol; the other party is not checked\": one approved 2/certificate field encryption serves two different registrants" {
    const w = try signerWorld(&.{"2/certificate field encryption"}, &.{"2/certificate field encryption"});
    defer w.deinit();
    const a = w.a();
    var seen: [2][]const u8 = undefined;
    for ([_][33]u8{ kk().stranger.public, kk().admin.public }, 0..) |to, i| {
        var nonce: [8]u8 = undefined;
        const r = try signVia(w, 0, try encTo(a, to), try std.fmt.bufPrint(&nonce, "r{d}", .{i}));
        const s = Value.cidOf(r.get("thread")) orelse return error.NotLaunched;
        const q = try brc100.decode(Value.bytesOf((try w.store().get(a, s)).?.get("sign")).?);
        try testing.expectEqualSlices(u8, &to, &q.counterparty.key);
        seen[i] = s;
    }
    try testing.expect(!std.mem.eql(u8, seen[0], seen[1]));
    try testing.expectEqual(@as(usize, 2), try signWaiting(w));
}

// ---------------------------------------------------------------- subscriptions: order, change-only, a step's own

/// A world with `next` and `listen`, and `listen`'s rows /listen/<class> for each class named.
fn subWorld(classes: []const []const u8) !*World {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const al = arena.allocator();
    var rs = std.array_list.Managed(Value).init(al);
    for (classes) |c| try rs.append(try row(al, &.{ .{ "kind", S("request") }, .{ "path", S(try std.mem.concat(al, u8, &.{ "/listen/", c })) }, .{ "role", S("user") }, .{ "handler", S(try std.mem.concat(al, u8, &.{ "listen.", c })) } }));
    return listenWorld(true, rs.items);
}

/// The classes of the threads a fact named `name` set going after the tick `since`, in the order
/// their first steps ran (their ticks).
fn reactionsTo(w: *World, since: i64, name: []const u8) ![]const []const u8 {
    const a = w.a();
    var out: std.ArrayListUnmanaged([]const u8) = .empty;
    for (try w.store().events(a, .{ .name = logm.STEP_FACT })) |r| {
        if (r.version.tick <= since) continue;
        const rec = (try w.store().get(a, r.record)).?;
        if (!std.mem.eql(u8, Value.str(rec.get("method")).?, "start")) continue;
        const o = (try w.store().get(a, Value.cidOf(rec.get("thread")).?)).?;
        const f = (o.get("arrival") orelse continue).get("firing") orelse continue;
        if (!std.mem.eql(u8, Value.str(f.get("name")).?, name)) continue;
        try out.append(a, Value.str(o.get("class")).?);
    }
    return out.items;
}

fn expectClasses(want: []const []const u8, got: []const []const u8) !void {
    try testing.expectEqual(want.len, got.len);
    for (want, got) |x, y| try testing.expectEqualStrings(x, y);
}

/// `listen`'s `off` of its `heard` for `name`: answered {off: name}.
fn listenOff(w: *World, name: []const u8, nonce: []const u8) !void {
    const c = try w.arrive(try signedBy(w.a(), kk().stranger, "/listen/off", name, nonce));
    try testing.expectEqualStrings(name, Value.str((try bodyOf(w.a(), c.answer)).get("off")).?);
}

test "subscriptions: the ones to a name fire in the order they were made, across apps — a repeat `on` keeps its place, `off` then `on` moves it last, an `off` of none changes nothing" {
    const w = try subWorld(&.{"off"});
    defer w.deinit();
    const a = w.a();
    _ = try w.arrive(try signedBy(a, kk().stranger, "/on", "", "o1"));
    try listenOn(w, "next/ping", "o2");
    _ = try w.arrive(try signedBy(a, kk().stranger, "/listen/onfail", "next/ping", "o3"));
    var n = try w.mark();
    _ = try w.arrive(try signedBy(a, kk().stranger, "/ping", "", "o4"));
    try expectClasses(&.{ "onping", "heard", "fails" }, try reactionsTo(w, n, "next/ping"));
    // `off` then `on` again: last.
    try listenOff(w, "next/ping", "o5");
    try listenOn(w, "next/ping", "o6");
    n = try w.mark();
    _ = try w.arrive(try signedBy(a, kk().stranger, "/ping", "", "o7"));
    try expectClasses(&.{ "onping", "fails", "heard" }, try reactionsTo(w, n, "next/ping"));
    // A repeat `on`, by either app: each keeps its place.
    try listenOn(w, "next/ping", "o8");
    _ = try w.arrive(try signedBy(a, kk().stranger, "/on", "", "o9"));
    n = try w.mark();
    _ = try w.arrive(try signedBy(a, kk().stranger, "/ping", "", "o10"));
    try expectClasses(&.{ "onping", "fails", "heard" }, try reactionsTo(w, n, "next/ping"));
    // `off`, then an `off` of none: answered, nothing else changes.
    try listenOff(w, "next/ping", "o11");
    try listenOff(w, "next/ping", "o12");
    n = try w.mark();
    _ = try w.arrive(try signedBy(a, kk().stranger, "/ping", "", "o13"));
    try expectClasses(&.{ "onping", "fails" }, try reactionsTo(w, n, "next/ping"));
    try w.expectReplayAndRebuildSame();
}

test "subscriptions: a step's own `on` hears the facts that step stated, before and after the call; its own `off` hears none of them" {
    const w = try subWorld(&.{ "hearself", "offself" });
    defer w.deinit();
    const a = w.a();
    _ = try w.arrive(try signedBy(a, kk().stranger, "/listen/hearself", "", "h1"));
    var heard = try factsNamed(w, "listen/heard");
    try testing.expectEqual(@as(usize, 2), heard.len);
    for (heard, [_]i128{ 1, 2 }) |h, want| {
        const hr = (try w.store().get(a, h.record)).?;
        try testing.expectEqualStrings("listen/self", Value.str(hr.get("box")).?);
        try testing.expectEqual(want, Value.intOf(hr.get("record").?.get("n")).?);
    }
    _ = try w.arrive(try signedBy(a, kk().stranger, "/listen/offself", "", "h2"));
    heard = try factsNamed(w, "listen/heard");
    try testing.expectEqual(@as(usize, 2), heard.len);
    try testing.expectEqual(@as(usize, 3), (try factsNamed(w, "listen/self")).len);
    try w.expectReplayAndRebuildSame();
}

test "subscriptions: a step that subscribes and then fails subscribes nothing" {
    const w = try subWorld(&.{"onbad"});
    defer w.deinit();
    const a = w.a();
    const c = try w.arrive(try signedBy(a, kk().stranger, "/listen/onbad", "next/ping", "b1"));
    try testing.expectEqualStrings("errored", c.state);
    const n = try w.mark();
    _ = try w.arrive(try signedBy(a, kk().stranger, "/ping", "", "b2"));
    try expectClasses(&.{}, try reactionsTo(w, n, "next/ping"));
    try w.expectReplayAndRebuildSame();
}

/// A step's `on` / `off` (a /listen/<path> request with `name` as its body): its step's `stated`.
fn onStated(w: *World, path: []const u8, name: []const u8, nonce: []const u8) ![]const Value {
    const c = try w.arrive(try signedBy(w.a(), kk().stranger, path, name, nonce));
    try testing.expectEqualStrings("finished", c.state);
    return (try lastOf(w.store(), w.a(), c.thread.?)).get("stated").?.array;
}

test "stage S6: a subscription is a fact the step stated — kernel/on/<hex>/<hex app>/<hex role>/<hex fn> {on}, in its `stated`, only when it changes; a failed step states none; heard like any statement" {
    const w = try subWorld(&.{ "off", "onbad" });
    defer w.deinit();
    const a = w.a();
    const name = try logm.onFactName(a, "next/ping", "listen", "listen", "heard");
    try testing.expectEqualStrings("kernel/on/6e6578742f70696e67/6c697374656e/6c697374656e/6865617264", name);
    // on: one statement {on: true}, at the step's tick, position 1.
    const st1 = try onStated(w, "/listen/on", "next/ping", "s1");
    try testing.expectEqual(@as(usize, 1), st1.len);
    try testing.expectEqualStrings(name, logm.itemOf(st1[0]).?.name);
    try testing.expectEqual(true, (try w.store().get(a, logm.itemOf(st1[0]).?.value)).?.get("on").?.bool);
    var rows = try factsNamed(w, name);
    try testing.expectEqual(@as(usize, 1), rows.len);
    try testing.expectEqual(@as(i64, 1), rows[0].version.i);
    // A repeat `on`: nothing stated.
    try testing.expectEqual(@as(usize, 0), (try onStated(w, "/listen/on", "next/ping", "s2")).len);
    // off: {on: false}.
    const st3 = try onStated(w, "/listen/off", "next/ping", "s3");
    try testing.expectEqual(@as(usize, 1), st3.len);
    try testing.expectEqual(false, (try w.store().get(a, logm.itemOf(st3[0]).?.value)).?.get("on").?.bool);
    // An `off` of none: nothing stated.
    try testing.expectEqual(@as(usize, 0), (try onStated(w, "/listen/off", "next/ping", "s4")).len);
    // on again: a newer statement.
    try testing.expectEqual(@as(usize, 1), (try onStated(w, "/listen/on", "next/ping", "s5")).len);
    rows = try factsNamed(w, name);
    try testing.expectEqual(@as(usize, 3), rows.len);
    try testing.expect(rows[1].version.order(rows[2].version) == .lt);
    try testing.expectEqual(@as(usize, 1), (try onm.subscribers(a, w.store(), "next/ping")).len);
    // A step that subscribes and then fails states none.
    _ = try w.arrive(try signedBy(a, kk().stranger, "/listen/onbad", "next/other", "s6"));
    try testing.expectEqual(@as(usize, 0), (try factsNamed(w, try logm.onFactName(a, "next/other", "listen", "listen", "heard"))).len);
    try testing.expectEqual(@as(usize, 0), (try onm.subscribers(a, w.store(), "next/other")).len);
    // Heard like any statement: `listen` hears next's subscription being made.
    const nexts = try logm.onFactName(a, "next/ping", "next", "main", "onping");
    try listenOn(w, nexts, "s7");
    _ = try w.arrive(try signedBy(a, kk().stranger, "/on", "", "s8"));
    const heard = try factsNamed(w, "listen/heard");
    try testing.expectEqual(@as(usize, 1), heard.len);
    try testing.expectEqualStrings(nexts, Value.str((try w.store().get(a, heard[0].record)).?.get("box")).?);
    const subs = try onm.subscribers(a, w.store(), "next/ping");
    try testing.expectEqual(@as(usize, 2), subs.len);
    try testing.expectEqualStrings("listen", subs[0].app);
    try testing.expectEqualStrings("next", subs[1].app);
    try testing.expectEqualStrings("main", subs[1].role);
    try testing.expectEqualStrings("onping", subs[1].func);
    try w.expectReplayAndRebuildSame();
}

// ---------------------------------------------------------------- grants, the gate, calls, services: what is allowed and refused

/// Root's `grant` of a role, sent by `by`: finished; its answer's `changed`.
fn grantRoleBy(w: *World, by: Key, op: []const u8, role: []const u8, principal: []const u8, nonce: []const u8) !bool {
    const a = w.a();
    var m = cbor.MapBuilder.init(a);
    try m.put("op", S(op));
    try m.put("role", S(role));
    try m.put("principal", .{ .bytes = principal });
    const c = try w.arrive(try signedBy(a, by, "/kernel/grant", try cbor.encode(a, m.value()), nonce));
    try testing.expectEqualStrings("finished", c.state);
    return (try bodyOf(a, c.answer)).get("done").?.get("changed").?.bool;
}

/// A request at `path` signed by `by`: passed and committed (true), or refused at CHECK with
/// `status` (false); anything else fails the test.
fn passesAs(w: *World, by: Key, path: []const u8, nonce: []const u8, status: i128) !bool {
    const r = try w.check(try signedBy(w.a(), by, path, "", nonce));
    if (r == .refused) {
        try testing.expectEqual(status, r.refused.status);
        return false;
    }
    _ = try w.arrive(try signedBy(w.a(), by, path, "", nonce));
    return true;
}

test "grants by root's `grant`: removing a role never granted, or removed already, changes nothing; root held by two keys and removed from one leaves the other; root removed from every key refuses a root row to everyone" {
    const w = try world(true);
    defer w.deinit();
    const k = kk();
    // A role never granted, removed: no change; the row still refuses the key and passes its holder.
    try testing.expect(!try grantRoleBy(w, k.root, "remove", "next.admin", &k.stranger.public, "g1"));
    try testing.expect(!try passesAs(w, k.stranger, "/admin", "g1a", 403));
    try testing.expect(try passesAs(w, k.admin, "/admin", "g1b", 403));
    // Granted, removed, removed again: the second removal changes nothing.
    try testing.expect(try grantRoleBy(w, k.root, "add", "next.admin", &k.stranger.public, "g2"));
    try testing.expect(try passesAs(w, k.stranger, "/admin", "g2a", 403));
    try testing.expect(try grantRoleBy(w, k.root, "remove", "next.admin", &k.stranger.public, "g3"));
    try testing.expect(!try passesAs(w, k.stranger, "/admin", "g3a", 403));
    try testing.expect(!try grantRoleBy(w, k.root, "remove", "next.admin", &k.stranger.public, "g4"));
    try testing.expect(!try passesAs(w, k.stranger, "/admin", "g4a", 403));
    try testing.expect(try passesAs(w, k.admin, "/admin", "g4b", 403));
    // Root held by two keys; removed from one: the other still passes a root row, the removed one is refused.
    try testing.expect(try grantRoleBy(w, k.root, "add", "root", &k.admin.public, "r1"));
    try testing.expect(try passesAs(w, k.root, "/root", "r1a", 403));
    try testing.expect(try passesAs(w, k.admin, "/root", "r1b", 403));
    try testing.expect(try grantRoleBy(w, k.root, "remove", "root", &k.root.public, "r2"));
    try testing.expect(try passesAs(w, k.admin, "/root", "r2a", 403));
    try testing.expect(!try passesAs(w, k.root, "/root", "r2b", 403));
    // Root removed from every key: a root row refuses everyone, root's own `grant` row included.
    try testing.expect(try grantRoleBy(w, k.admin, "remove", "root", &k.admin.public, "r3"));
    for ([_]Key{ k.root, k.admin, k.stranger }, [_][]const u8{ "r3a", "r3b", "r3c" }) |key, n| try testing.expect(!try passesAs(w, key, "/root", n, 403));
    try testing.expect(!try passesAs(w, k.admin, "/kernel/grant", "r3d", 403));
    try w.expectReplayAndRebuildSame();
}

test "the gate: no proven sender at a root row or an <app>.<role> row is refused (401); with no grant at all a root row and a role row refuse every key (403)" {
    {
        const w = try world(true);
        defer w.deinit();
        const a = w.a();
        for ([_][]const u8{ "/root", "/admin" }) |path| {
            const r = try w.check(try plain(a, path, ""));
            try testing.expect(r == .refused);
            try testing.expectEqual(@as(i128, 401), r.refused.status);
        }
    }
    {
        const w = try world(false);
        defer w.deinit();
        const k = kk();
        try testing.expect(!try passesAs(w, k.root, "/root", "n1", 403));
        try testing.expect(!try passesAs(w, k.stranger, "/root", "n2", 403));
        try testing.expect(!try passesAs(w, k.admin, "/admin", "n3", 403));
        try testing.expect(try passesAs(w, k.stranger, "/user", "n4", 403));
    }
}

/// Root's `grant` of a call permission (caller `listen`, callee `next`, `name`): its answer's
/// `changed`; refused at CHECK (a name of no allowed shape): null.
fn grantCall(w: *World, op: []const u8, name: []const u8, nonce: []const u8) !?bool {
    const a = w.a();
    var cl = cbor.MapBuilder.init(a);
    try cl.put("caller", S("listen"));
    try cl.put("callee", S("next"));
    try cl.put("name", S(name));
    var m = cbor.MapBuilder.init(a);
    try m.put("op", S(op));
    try m.put("calls", cl.value());
    const req = try signedBy(a, kk().root, "/kernel/grant", try cbor.encode(a, m.value()), nonce);
    const r = try w.check(req);
    if (r == .refused) return null;
    const c = try w.arrive(req);
    try testing.expectEqualStrings("finished", c.state);
    return (try bodyOf(a, c.answer)).get("done").?.get("changed").?.bool;
}

/// `listen`'s named call of next.main.pass under `name`: allowed (true) or refused (false).
fn callsAs(w: *World, name: []const u8, nonce: []const u8) !bool {
    const a = w.a();
    var m = cbor.MapBuilder.init(a);
    try m.put("ref", S("next.main.pass"));
    try m.put("name", S(name));
    const c = try w.arrive(try signedBy(a, kk().stranger, "/listen/callas", try cbor.encode(a, m.value()), nonce));
    const b = try bodyOf(a, c.answer);
    if (b.get("called") != null) return true;
    try testing.expect(std.mem.startsWith(u8, Value.str(b.get("error")).?, "callAs: "));
    return false;
}

test "call permissions by root's `grant`: granted again changes nothing; removed, the call is refused; `*` beside a name, either removed, leaves the other; a name is its exact bytes (upper case, 256 bytes, not ASCII); a name with a NUL refused" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const w = try listenWorld(true, &.{try row(arena.allocator(), &.{ .{ "kind", S("request") }, .{ "path", S("/listen/callas") }, .{ "role", S("user") }, .{ "handler", S("listen.callas") } })});
    defer w.deinit();
    const a = w.a();
    try testing.expect(!try callsAs(w, "1/a", "c0"));
    // Granted, granted again (no change), removed.
    try testing.expect((try grantCall(w, "add", "1/a", "c1")).?);
    try testing.expect(try callsAs(w, "1/a", "c1a"));
    try testing.expect(!try callsAs(w, "1/b", "c1b"));
    try testing.expect(!(try grantCall(w, "add", "1/a", "c2")).?);
    try testing.expect(try callsAs(w, "1/a", "c2a"));
    try testing.expect((try grantCall(w, "remove", "1/a", "c3")).?);
    try testing.expect(!try callsAs(w, "1/a", "c3a"));
    // `*`, then a name granted and removed: the name still allowed through `*`.
    try testing.expect((try grantCall(w, "add", "*", "c4")).?);
    try testing.expect(try callsAs(w, "anything", "c4a"));
    try testing.expect((try grantCall(w, "add", "1/b", "c5")).?);
    try testing.expect((try grantCall(w, "remove", "1/b", "c6")).?);
    try testing.expect(try callsAs(w, "1/b", "c6a"));
    try testing.expect((try grantCall(w, "remove", "*", "c7")).?);
    try testing.expect(!try callsAs(w, "1/b", "c7a"));
    try testing.expect(!try callsAs(w, "anything", "c7b"));
    // A name, then `*` granted and removed: the name still allowed, another refused.
    try testing.expect((try grantCall(w, "add", "1/c", "c8")).?);
    try testing.expect((try grantCall(w, "add", "*", "c9")).?);
    try testing.expect((try grantCall(w, "remove", "*", "c10")).?);
    try testing.expect(try callsAs(w, "1/c", "c10a"));
    try testing.expect(!try callsAs(w, "1/d", "c10b"));
    // A name is its exact bytes.
    try testing.expect((try grantCall(w, "add", "UPPER Case", "n1")).?);
    try testing.expect(try callsAs(w, "UPPER Case", "n1a"));
    try testing.expect(!try callsAs(w, "upper case", "n1b"));
    const long = try a.alloc(u8, 256);
    @memset(long, 'n');
    try testing.expect((try grantCall(w, "add", long, "n2")).?);
    try testing.expect(try callsAs(w, long, "n2a"));
    try testing.expect(!try callsAs(w, long[0..255], "n2b"));
    try testing.expect((try grantCall(w, "add", "n\u{e4}me \u{2713}", "n3")).?);
    try testing.expect(try callsAs(w, "n\u{e4}me \u{2713}", "n3a"));
    try testing.expect(!try callsAs(w, "name \u{2713}", "n3b"));
    try testing.expect(!try callsAs(w, "na\u{308}me \u{2713}", "n3c"));
    // A NUL: the grant refused at CHECK, the call refused.
    try testing.expect((try grantCall(w, "add", "a\x00b", "n4")) == null);
    try testing.expect(!try callsAs(w, "a\x00b", "n4a"));
    try w.expectReplayAndRebuildSame();
}

/// Root's `grant` of a kernel service to `next`: its answer's `changed`.
fn grantService(w: *World, op: []const u8, service: []const u8, nonce: []const u8) !bool {
    const a = w.a();
    var sv = cbor.MapBuilder.init(a);
    try sv.put("caller", S("next"));
    try sv.put("service", S(service));
    var m = cbor.MapBuilder.init(a);
    try m.put("op", S(op));
    try m.put("service", sv.value());
    const c = try w.arrive(try signedBy(a, kk().root, "/kernel/grant", try cbor.encode(a, m.value()), nonce));
    try testing.expectEqualStrings("finished", c.state);
    return (try bodyOf(a, c.answer)).get("done").?.get("changed").?.bool;
}

/// `next`'s `sign`: allowed (a signing thread launched) or refused (no signer service).
fn signs(w: *World, nonce: []const u8) !bool {
    const a = w.a();
    const c = try w.arrive(try signedBy(a, kk().stranger, "/sign-nowait", try sigFrame(a), nonce));
    const b = try bodyOf(a, c.answer);
    if (b.get("error")) |e| {
        try testing.expectEqualStrings("sign: next does not hold the signer service", Value.str(e).?);
        return false;
    }
    try testing.expect(Value.cidOf(b.get("thread")) != null);
    return true;
}

/// A `chain.beef` row of `next`: past the chain service (the module's own refusal of a body that is
/// no BEEF) or refused for want of it.
fn chainPasses(w: *World) !bool {
    const r = try w.check(try plain(w.a(), "/submit", "x"));
    try testing.expect(r == .refused);
    if (r.refused.status == 500) {
        try testing.expect(std.mem.indexOf(u8, r.refused.reason, "does not hold the chain service") != null);
        return false;
    }
    try testing.expectEqual(@as(i128, 400), r.refused.status);
    try testing.expectEqualStrings(chainlib.module.NOT_A_BEEF_BODY, r.refused.reason);
    return true;
}

test "kernel services by root's `grant`: granted again changes nothing; removed, refused; one caller holding `signer` and `chain`, one removed, the other stays" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const al = arena.allocator();
    var rs = std.array_list.Managed(Value).init(al);
    try rs.appendSlice(try startRows(al));
    try rs.append(try row(al, &.{ .{ "kind", S("request") }, .{ "path", S("/sign-nowait") }, .{ "role", S("user") }, .{ "handler", S("next.main.sign") }, .{ "nowait", .{ .bool = true } } }));
    try rs.append(try row(al, &.{ .{ "kind", S("request") }, .{ "path", S("/submit") }, .{ "role", S("anyone") }, .{ "checks", try strs(al, &.{ "chain.beef", "next.main.pass" }) }, .{ "handler", S("next.main.handle") } }));
    const w = try World.init(testing.allocator, rs.items, true);
    defer w.deinit();
    try testing.expect(!try signs(w, "s0"));
    try testing.expect(!try chainPasses(w));
    // signer: granted, granted again (no change).
    try testing.expect(try grantService(w, "add", "signer", "s1"));
    try testing.expect(try signs(w, "s1a"));
    try testing.expect(!try chainPasses(w));
    try testing.expect(!try grantService(w, "add", "signer", "s2"));
    try testing.expect(try signs(w, "s2a"));
    // chain beside it.
    try testing.expect(try grantService(w, "add", "chain", "s3"));
    try testing.expect(try signs(w, "s3a"));
    try testing.expect(try chainPasses(w));
    // signer removed (again: no change): chain stays.
    try testing.expect(try grantService(w, "remove", "signer", "s4"));
    try testing.expect(!try signs(w, "s4a"));
    try testing.expect(try chainPasses(w));
    try testing.expect(!try grantService(w, "remove", "signer", "s5"));
    // chain removed.
    try testing.expect(try grantService(w, "remove", "chain", "s6"));
    try testing.expect(!try chainPasses(w));
    try testing.expect(!try signs(w, "s6a"));
    try w.expectReplayAndRebuildSame();
}

test "subscriptions: on, off, on of one subscription in one step ends on and fires last among the fact's subscribers; on, off in one step ends off — whether it was on before the step or not" {
    const w = try subWorld(&.{ "onoffon", "onoff" });
    defer w.deinit();
    const a = w.a();
    try listenOn(w, "next/ping", "p1");
    _ = try w.arrive(try signedBy(a, kk().stranger, "/listen/onfail", "next/ping", "p2"));
    _ = try w.arrive(try signedBy(a, kk().stranger, "/on", "", "p3"));
    var n = try w.mark();
    _ = try w.arrive(try signedBy(a, kk().stranger, "/ping", "", "p4"));
    try expectClasses(&.{ "heard", "fails", "onping" }, try reactionsTo(w, n, "next/ping"));
    // On before the step: on, off, on — last.
    _ = try w.arrive(try signedBy(a, kk().stranger, "/listen/onoffon", "next/ping", "p5"));
    n = try w.mark();
    _ = try w.arrive(try signedBy(a, kk().stranger, "/ping", "", "p6"));
    try expectClasses(&.{ "fails", "onping", "heard" }, try reactionsTo(w, n, "next/ping"));
    // On before the step: on, off — off.
    _ = try w.arrive(try signedBy(a, kk().stranger, "/listen/onoff", "next/ping", "p7"));
    n = try w.mark();
    _ = try w.arrive(try signedBy(a, kk().stranger, "/ping", "", "p8"));
    try expectClasses(&.{ "fails", "onping" }, try reactionsTo(w, n, "next/ping"));
    // Off before the step: on, off — off.
    _ = try w.arrive(try signedBy(a, kk().stranger, "/listen/onoff", "next/ping", "p9"));
    n = try w.mark();
    _ = try w.arrive(try signedBy(a, kk().stranger, "/ping", "", "p10"));
    try expectClasses(&.{ "fails", "onping" }, try reactionsTo(w, n, "next/ping"));
    // Off before the step: on, off, on — on, last.
    _ = try w.arrive(try signedBy(a, kk().stranger, "/listen/onoffon", "next/ping", "p11"));
    n = try w.mark();
    _ = try w.arrive(try signedBy(a, kk().stranger, "/ping", "", "p12"));
    try expectClasses(&.{ "fails", "onping", "heard" }, try reactionsTo(w, n, "next/ping"));
    try w.expectReplayAndRebuildSame();
}

// ---------------------------------------------------------------- the route table: what it holds, in what order, what a request matches

/// The route table as code is handed it (callContext `routes`, the `routes` op's `rows`): its rows, in order.
fn tableOf(w: *World) ![]const Value {
    const a = w.a();
    const rows = try dispatch.current(a, w.store(), null);
    return (try dispatch.valueOf(a, rows)).array;
}

/// Root's `route` command: finished; its answer's `changed`.
fn routeBy(w: *World, op: []const u8, r: Value, nonce: []const u8) !bool {
    const a = w.a();
    var m = cbor.MapBuilder.init(a);
    try m.put("op", S(op));
    try m.put("row", r);
    const c = try w.arrive(try signedBy(a, kk().root, "/kernel/route", try cbor.encode(a, m.value()), nonce));
    try testing.expectEqualStrings("finished", c.state);
    return (try bodyOf(a, c.answer)).get("done").?.get("changed").?.bool;
}

fn expectTable(a: std.mem.Allocator, want: []const Value, got: []const Value) !void {
    try testing.expectEqual(want.len, got.len);
    for (want, got) |x, y| try testing.expectEqualSlices(u8, try cbor.encode(a, x), try cbor.encode(a, y));
}

/// The `id` of the row a request at `path` matched (its READY's row), or null when it was refused 404.
fn matched(w: *World, path: []const u8, nonce: []const u8) !?[]const u8 {
    const c = try w.check(try signedBy(w.a(), kk().stranger, path, "", nonce));
    switch (c) {
        .ready => |r| return Value.str(r.get("row").?.get("id")) orelse "(no id)",
        .read => return "(read)",
        .refused => |x| {
            try testing.expectEqual(@as(i128, 404), x.status);
            return null;
        },
        .invalid => return error.Invalid,
        .thread => return error.Thread,
    }
}

test "the route table: genesis rows in their order; a row replaced keeps its place; removed and added again comes last; an add of the same row and a remove of none change nothing; a replay and a rebuild hold the same" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    const start = try startRows(a);
    try expectTable(a, start, try tableOf(w));
    const rx = try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/s5/x") }, .{ "role", S("user") }, .{ "handler", S("next.main.handle") } });
    const ry = try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/s5/y") }, .{ "role", S("user") }, .{ "handler", S("next.main.handle") } });
    const rz = try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/s5/z") }, .{ "role", S("user") }, .{ "handler", S("next.main.handle") } });
    const ry2 = try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/s5/y") }, .{ "role", S("root") }, .{ "handler", S("next.main.handle") } });
    // A request at /s5/y committed under the row as it stands (its entry records it).
    try testing.expect(try routeBy(w, "add", rx, "o1"));
    try testing.expect(try routeBy(w, "add", ry, "o2"));
    try testing.expect(try routeBy(w, "add", rz, "o3"));
    _ = try w.arrive(try signedBy(a, kk().stranger, "/s5/y", "", "o4"));
    var want = std.array_list.Managed(Value).init(a);
    try want.appendSlice(start);
    try want.appendSlice(&.{ rx, ry, rz });
    try expectTable(a, want.items, try tableOf(w));
    // Replaced: in its place.
    try testing.expect(try routeBy(w, "add", ry2, "o5"));
    want.items[start.len + 1] = ry2;
    try expectTable(a, want.items, try tableOf(w));
    // Removed, then added again: last.
    try testing.expect(try routeBy(w, "remove", rx, "o6"));
    _ = want.orderedRemove(start.len);
    try expectTable(a, want.items, try tableOf(w));
    try testing.expect(try routeBy(w, "add", rx, "o7"));
    try want.append(rx);
    try expectTable(a, want.items, try tableOf(w));
    // A genesis row replaced keeps its place too.
    const user2 = try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/user") }, .{ "role", S("user") }, .{ "handler", S("next.main.handle") }, .{ "note", S("again") } });
    try testing.expect(try routeBy(w, "add", user2, "o8"));
    want.items[0] = user2;
    try expectTable(a, want.items, try tableOf(w));
    // The same row again, a row not there removed: `changed` false, the table as it was.
    try testing.expect(!try routeBy(w, "add", rz, "o9"));
    try testing.expect(!try routeBy(w, "remove", try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/s5/none") }, .{ "role", S("user") }, .{ "handler", S("next.main.handle") } }), "o10"));
    try expectTable(a, want.items, try tableOf(w));
    try w.expectReplayAndRebuildSame();
    try expectTable(a, want.items, try tableOf(w));
}

test "the route table: what a request matches — the exact path before a prefix; the longest prefix; a prefix row at the path itself; a read and a request row share a path; an event row is no request's; a removed row 404; a replaced row's new handler" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const al = arena.allocator();
    const T = Value{ .bool = true };
    var rs = std.array_list.Managed(Value).init(al);
    try rs.appendSlice(try startRows(al));
    const exact = try row(al, &.{ .{ "kind", S("request") }, .{ "path", S("/m/x") }, .{ "role", S("user") }, .{ "handler", S("next.main.handle") }, .{ "id", S("exact") } });
    const short = try row(al, &.{ .{ "kind", S("request") }, .{ "path", S("/m/") }, .{ "prefix", T }, .{ "role", S("user") }, .{ "handler", S("next.main.handle") }, .{ "id", S("short") } });
    const px = try row(al, &.{ .{ "kind", S("request") }, .{ "path", S("/m/x") }, .{ "prefix", T }, .{ "role", S("user") }, .{ "handler", S("next.main.handle") }, .{ "id", S("px") } });
    try rs.appendSlice(&.{
        exact,
        short,
        try row(al, &.{ .{ "kind", S("request") }, .{ "path", S("/m/deep/") }, .{ "prefix", T }, .{ "role", S("user") }, .{ "handler", S("next.main.handle") }, .{ "id", S("deep") } }),
        px,
        try row(al, &.{ .{ "kind", S("event") }, .{ "name", S("/n/e") }, .{ "handler", S("next.main.event") }, .{ "id", S("event") } }),
    });
    const w = try World.init(testing.allocator, rs.items, true);
    defer w.deinit();
    const a = w.a();
    try testing.expectEqualStrings("exact", (try matched(w, "/m/x", "m1")).?);
    try testing.expectEqualStrings("px", (try matched(w, "/m/xy", "m2")).?);
    try testing.expectEqualStrings("deep", (try matched(w, "/m/deep/z", "m3")).?);
    try testing.expectEqualStrings("short", (try matched(w, "/m/deep", "m4")).?);
    try testing.expectEqualStrings("short", (try matched(w, "/m/y", "m5")).?);
    try testing.expect((try matched(w, "/n/e", "m6")) == null); // the event row's name is no path
    try testing.expect((try matched(w, "/n", "m7")) == null);
    // The exact row removed: the prefix row at the path itself takes it.
    try testing.expect(try routeBy(w, "remove", exact, "m8"));
    try testing.expectEqualStrings("px", (try matched(w, "/m/x", "m9")).?);
    // The prefix row replaced: its new handler's settings.
    try testing.expect(try routeBy(w, "add", try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/m/x") }, .{ "prefix", T }, .{ "role", S("user") }, .{ "handler", S("next.main.handle") }, .{ "id", S("px2") } }), "m10"));
    try testing.expectEqualStrings("px2", (try matched(w, "/m/xz", "m11")).?);
    // A read row at /m/x (the exact key free): it answers; a request row at /m/x replaces it.
    try testing.expect(try routeBy(w, "add", try row(a, &.{ .{ "kind", S("read") }, .{ "path", S("/m/x") }, .{ "role", S("anyone") }, .{ "handler", S("next.main.read") }, .{ "id", S("read") } }), "m12"));
    try testing.expectEqualStrings("(read)", (try matched(w, "/m/x", "m13")).?);
    try testing.expect(try routeBy(w, "add", exact, "m14"));
    try testing.expectEqualStrings("exact", (try matched(w, "/m/x", "m15")).?);
    // The short prefix removed: /m/y has no row.
    try testing.expect(try routeBy(w, "remove", short, "m16"));
    try testing.expect((try matched(w, "/m/y", "m17")) == null);
    try w.expectReplayAndRebuildSame();
}

// ---------------------------------------------------------------- stage S5: the route table as facts

/// Root's `route` command: finished; its `changed` and what its step stated.
fn routeStated(w: *World, op: []const u8, r: Value, nonce: []const u8) !struct { changed: bool, stated: []const Value } {
    const a = w.a();
    var m = cbor.MapBuilder.init(a);
    try m.put("op", S(op));
    try m.put("row", r);
    const c = try w.arrive(try signedBy(a, kk().root, "/kernel/route", try cbor.encode(a, m.value()), nonce));
    try testing.expectEqualStrings("finished", c.state);
    const last = (try scheduler.Runtime.lastStepIn(a, w.store(), c.thread.?)).?;
    return .{ .changed = (try bodyOf(a, c.answer)).get("done").?.get("changed").?.bool, .stated = last.rec.get("stated").?.array };
}

test "stage S5: a route change is a fact its kernel step states — `kernel/route/path|prefix|event/<hex>`, the row's own block or {removed: <the row>}; only on change; the genesis's step states its routes in order" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    const T = Value{ .bool = true };
    // The genesis's step: its grants, then each of its routes, in order, the row's block its
    // content (then its installed app's head, then its fuel compiler).
    const first = (try w.store().firstStep(a)).?;
    const t = Value.cidOf((try w.store().get(a, first)).?.get("thread")).?;
    const g = (try scheduler.Runtime.lastStepIn(a, w.store(), t)).?.rec.get("stated").?.array;
    const start = try startRows(a);
    try testing.expectEqual(2 + start.len + 2, g.len);
    for (start, g[2 .. 2 + start.len]) |r, it| {
        try testing.expectEqualStrings(try logm.routeFactName(a, dispatch.rowOf(r).?), logm.itemOf(it).?.name);
        try testing.expectEqualSlices(u8, try cbor.cidOfValue(a, r), logm.itemOf(it).?.value);
    }
    // The three families; the path or name hex (a `/`, empty segments).
    const req = try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/s5//a") }, .{ "role", S("user") }, .{ "handler", S("next.main.handle") } });
    const pre = try row(a, &.{ .{ "kind", S("read") }, .{ "path", S("/s5/") }, .{ "prefix", T }, .{ "role", S("anyone") }, .{ "handler", S("next.main.read") } });
    const ev = try row(a, &.{ .{ "kind", S("event") }, .{ "name", S("s5/ev") }, .{ "handler", S("next.main.event") } });
    for ([_]struct { Value, []const u8 }{
        .{ req, "kernel/route/path/2f73352f2f61" },
        .{ pre, "kernel/route/prefix/2f73352f" },
        .{ ev, "kernel/route/event/73352f6576" },
    }) |x| {
        const o = try routeStated(w, "add", x[0], x[1][x[1].len - 4 ..]);
        try testing.expect(o.changed);
        try testing.expectEqual(@as(usize, 1), o.stated.len);
        try testing.expectEqualStrings(x[1], logm.itemOf(o.stated[0]).?.name);
        try testing.expectEqualSlices(u8, try cbor.cidOfValue(a, x[0]), logm.itemOf(o.stated[0]).?.value);
    }
    // The same row again: nothing stated.
    const same = try routeStated(w, "add", req, "same");
    try testing.expect(!same.changed);
    try testing.expectEqual(@as(usize, 0), same.stated.len);
    // Replaced: the new row's block.
    const req2 = try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/s5//a") }, .{ "role", S("root") }, .{ "handler", S("next.main.handle") } });
    const rep = try routeStated(w, "add", req2, "rep");
    try testing.expect(rep.changed);
    try testing.expectEqualSlices(u8, try cbor.cidOfValue(a, req2), logm.itemOf(rep.stated[0]).?.value);
    // Removed (named by its key; the row given need not be the one held): {removed: <the row held>}, nothing else.
    const rm = try routeStated(w, "remove", req, "rm");
    try testing.expect(rm.changed);
    try testing.expectEqualStrings("kernel/route/path/2f73352f2f61", logm.itemOf(rm.stated[0]).?.name);
    const removed = (try w.store().get(a, logm.itemOf(rm.stated[0]).?.value)).?;
    try testing.expectEqual(@as(usize, 1), removed.map.len);
    try testing.expectEqualSlices(u8, try cbor.cidOfValue(a, req2), Value.cidOf(removed.get("removed")).?);
    // Removed again, and a key never held: nothing stated.
    const rm2 = try routeStated(w, "remove", req, "rm2");
    try testing.expect(!rm2.changed);
    try testing.expectEqual(@as(usize, 0), rm2.stated.len);
    const rm3 = try routeStated(w, "remove", try row(a, &.{ .{ "kind", S("event") }, .{ "name", S("s5/none") }, .{ "handler", S("next.main.event") } }), "rm3");
    try testing.expectEqual(@as(usize, 0), rm3.stated.len);
    // The name's history: row, row, removal.
    try testing.expectEqual(@as(usize, 3), (try w.store().events(a, .{ .name = "kernel/route/path/2f73352f2f61" })).len);
    try w.expectReplayAndRebuildSame();
}

test "stage S5 (F): a kernel.route step that fails after its statement states nothing — the table as it was" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    const r = try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/s5/f") }, .{ "role", S("user") }, .{ "handler", S("next.main.handle") } });
    const before = try tableOf(w);
    // The put after the row's block refused: the step fails.
    w.mem.refuse_put_after = try cbor.cidOfValue(a, r);
    var m = cbor.MapBuilder.init(a);
    try m.put("op", S("add"));
    try m.put("row", r);
    const c = try w.arrive(try signedBy(a, kk().root, "/kernel/route", try cbor.encode(a, m.value()), "f1"));
    try testing.expectEqualStrings("errored", c.state);
    try testing.expectEqual(@as(usize, 0), (try w.store().events(a, .{ .name = try logm.routeFactName(a, dispatch.rowOf(r).?) })).len);
    try expectTable(a, before, try tableOf(w));
    try testing.expect((try w.check(try signedBy(a, kk().stranger, "/s5/f", "", "f2"))) == .refused);
}

test "stage S5 (H): a subscription to a route's name hears its change" {
    const w = try subWorld(&.{});
    defer w.deinit();
    const a = w.a();
    const r = try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/s5/h") }, .{ "role", S("user") }, .{ "handler", S("next.main.handle") } });
    const name = try logm.routeFactName(a, dispatch.rowOf(r).?);
    try listenOn(w, name, "h1");
    const n = try w.mark();
    try testing.expect((try routeStated(w, "add", r, "h2")).changed);
    try expectClasses(&.{"heard"}, try reactionsTo(w, n, name));
}

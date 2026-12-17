// The runtime driven directly: an instance born from a genesis
// over an in-memory store, the test program (test/call/next.wasm, the app `next`) its only app, and
// arrivals put through the admitting call and its write.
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
const authm = @import("auth.zig");
const signer = @import("signer.zig");
const vfsm = @import("vfs.zig");
const dispatch = @import("dispatch.zig");
const heads = @import("heads.zig");
const onm = @import("on.zig");
const brc100 = @import("brc100");
const fuel_compiler = @import("fuel_compiler");
const chain_methods = @import("chain_methods.zig");
const signer_ops = @import("signer_ops.zig");
const chainlib = @import("chain");
const Value = cbor.Value;
const curve = bsvz.primitives.ec;
const PW = bsvz.wallet.proto_wallet.ProtoWallet;

const testing = std.testing;

// ---------------------------------------------------------------- an in-memory host store

/// The host's buffer of ONE call (plan-ka-stage5 C-5): what the call puts — blocks and keys — read
/// back first by that call, written with its step or dropped; and (an `{image}` call's, C-2) the
/// given side: blocks the call reads, never written unless it puts them. Arena-owned (the pass's).
const Buf = struct {
    a: std.mem.Allocator,
    blocks: std.StringHashMapUnmanaged([]const u8) = .empty,
    keys: std.StringHashMapUnmanaged([]const u8) = .empty,
    given: ?*const Given = null,

    fn block(b: *const Buf, cid: []const u8) ?[]const u8 {
        if (b.blocks.get(cid)) |x| return x;
        if (b.given) |g| if (g.get(cid)) |x| return x;
        return null;
    }
    fn putBlock(b: *Buf, cid: []const u8, bytes: []const u8) !void {
        if (b.blocks.contains(cid)) return;
        try b.blocks.put(b.a, try b.a.dupe(u8, cid), try b.a.dupe(u8, bytes));
    }
    fn putKey(b: *Buf, key: []const u8, value: []const u8) !void {
        try b.keys.put(b.a, try b.a.dupe(u8, key), try b.a.dupe(u8, value));
    }
};

/// A call's given side: blocks by CID.
const Given = std.StringHashMapUnmanaged([]const u8);

const Mem = struct {
    gpa: std.mem.Allocator,
    blocks: std.StringHashMap([]u8),
    keys: test_keys.Keys,
    /// The call open on this store (plan-ka-stage5): its puts go here, its reads read it first.
    /// None: setup (the test's own puts, as a host writes facts of its own) writes directly.
    buf: ?*Buf = null,
    /// Kernel-app stage 4, test only: every ARRIVAL write landed — one whose step admits an arrival
    /// (`kernel.commit`) or is the instance's first (`kernel.genesis`) — its step's kernel part, in
    /// order (gpa-owned).
    arrived: std.ArrayListUnmanaged([]u8) = .empty,
    /// WP-K2, test only: the arrival write with this index in `arrived` (counting from 0) is refused with `refuse_with`.
    refuse_at: ?usize = null,
    refuse_with: anyerror = error.Store,
    /// WP-K9, test only: every block read (get), counted.
    gets: usize = 0,
    /// WP-K9, test only: every key row read (a keyGet's one, a keyRange's rows), counted.
    rows: usize = 0,
    /// The chain slice, test only: the other sources this store's host serves, by name (a handle,
    /// or `chain`): their backends, read through `source` (not owned).
    sources: std.StringHashMapUnmanaged(index.Backend) = .empty,
    /// The chain, test only: the halves the host joined to an arrival write (the module's whole half
    /// for the call's BEEF, dag-cbor), each landed with its write (gpa-owned).
    parts: std.ArrayListUnmanaged([]u8) = .empty,
    /// K-5: the next arrival write is refused as a lost condition (the store's -3): nothing of the
    /// write is written (a named transaction dropped).
    condition_lost: bool = false,
    /// Design 2c, test only: the next write that is no arrival write (a due write) is refused with
    /// this error.
    refuse_processing: ?anyerror = null,
    /// Test only: the write that would be committed when `commits` reaches this count is refused
    /// (error.Disk).
    refuse_after: ?usize = null,
    /// Design 2c, test only: the writes committed, counted.
    commits: usize = 0,
    /// Stage S4, test only: the put that follows a put of this block is refused (error.Disk), once.
    refuse_put_after: ?[]const u8 = null,
    refuse_put_armed: bool = false,
    /// Test only: the error the last refused write was refused with (refuse_at, refuse_processing,
    /// refuse_after), so a due call's refused write is told from a kernel failure.
    refused: ?anyerror = null,
    /// Test only: the reruns of the host's last write (plan-ka-stage5 5: a read changed, the call
    /// made again with the same in).
    reruns: usize = 0,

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
        for (m.arrived.items) |x| m.gpa.free(x);
        m.arrived.deinit(m.gpa);
        m.sources.deinit(m.gpa);
        for (m.parts.items) |x| m.gpa.free(x);
        m.parts.deinit(m.gpa);
    }
    fn source(ctx: *anyopaque, _: std.mem.Allocator, name: []const u8) anyerror!?index.Backend {
        return self(ctx).sources.get(name);
    }
    /// The chain slice, test only: a fact of a source as the host writes it — the record's block and
    /// the key `v ‖ name ‖ 0 ‖ version` → its CID (dag-cbor), committed at once. The record's CID.
    fn putFact(m: *Mem, a: std.mem.Allocator, name: []const u8, version: []const u8, rec: Value) ![]u8 {
        const b = try cbor.block(a, rec);
        try m.putDirect(b.cid, b.bytes);
        const key = try std.mem.concat(a, u8, &.{ "v", name, &[_]u8{0}, version });
        m.keys.begin();
        try m.keys.put(key, try cbor.encode(a, cbor.cidv(b.cid)));
        try m.keys.commit();
        return b.cid;
    }
    fn self(ctx: *anyopaque) *Mem {
        return @ptrCast(@alignCast(ctx));
    }
    fn putDirect(m: *Mem, cid: []const u8, bytes: []const u8) !void {
        if (m.blocks.contains(cid)) return;
        try m.blocks.put(try m.gpa.dupe(u8, cid), try m.gpa.dupe(u8, bytes));
    }
    /// A block as the open call reads it: its buffer (and given side) first, then the store's.
    fn block(m: *Mem, cid: []const u8) ?[]const u8 {
        if (m.buf) |b| if (b.block(cid)) |x| return x;
        return m.blocks.get(cid);
    }
    fn get(ctx: *anyopaque, a: std.mem.Allocator, cid: []const u8) anyerror!?[]u8 {
        self(ctx).gets += 1;
        const b = self(ctx).block(cid) orelse return null;
        return try a.dupe(u8, b);
    }
    fn has(ctx: *anyopaque, cid: []const u8) anyerror!bool {
        return self(ctx).block(cid) != null;
    }
    /// The kernel's put: into the open call's buffer (outside a call: the store, setup).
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
        if (m.buf) |b| {
            if (m.blocks.contains(cid)) return;
            return b.putBlock(cid, bytes);
        }
        return m.putDirect(cid, bytes);
    }
    fn keyGet(ctx: *anyopaque, a: std.mem.Allocator, key: []const u8) anyerror!?[]u8 {
        const m = self(ctx);
        m.rows += 1;
        if (m.buf) |b| if (b.keys.get(key)) |v| return try a.dupe(u8, v);
        return m.keys.readKey(a, key);
    }
    fn keyRange(ctx: *anyopaque, a: std.mem.Allocator, lo: []const u8, hi: ?[]const u8, limit: usize, reverse: bool) anyerror![]index.KV {
        const r = try self(ctx).keys.read(a, lo, hi, limit, reverse);
        self(ctx).rows += r.len;
        return r;
    }
    fn keyPut(ctx: *anyopaque, key: []const u8, value: []const u8) anyerror!void {
        const m = self(ctx);
        if (m.buf) |b| return b.putKey(key, value);
        return m.keys.put(key, value);
    }
    const vt = index.Backend.VT{ .get = get, .has = has, .put = put, .keyGet = keyGet, .keyRange = keyRange, .keyPut = keyPut, .source = source };
    fn backend(m: *Mem) index.Backend {
        return .{ .ctx = m, .vt = &vt };
    }

    /// The step's kernel part, when the step is an arrival's (`kernel.commit`) or the first
    /// (`kernel.genesis`); else null.
    fn arrivalOf(m: *Mem, a: std.mem.Allocator, buf: *const Buf, step: []const u8) !?[]const u8 {
        const st = try cbor.decode(a, step);
        const kc = Value.cidOf(st.get("kernel")) orelse return null;
        const k = try cbor.decode(a, buf.block(kc) orelse m.blocks.get(kc) orelse return null);
        const method = Value.str(k.get("method")) orelse "";
        if (std.mem.eql(u8, method, "kernel.commit") or std.mem.eql(u8, method, "kernel.genesis")) return kc;
        return null;
    }

    /// THE HOST'S WRITE (plan-ka-stage5 0, 5): a call's buffer and its one step in ONE write, held
    /// to what the call read (`holds`) — the step settled (test_keys settle), the buffer's keys (the
    /// format key among them) and blocks, the chain's half the host kept with the call. A read that
    /// changed: error.ConditionLost, nothing written. The test's refusals keep their meaning:
    /// `refuse_at`, `condition_lost` (an arrival write), `refuse_processing` (any other), `refuse_after`.
    fn write(m: *Mem, buf: *const Buf, holds: []const test_keys.Keys.Hold, step: []const u8, half: ?[]const u8) !void {
        var arena = std.heap.ArenaAllocator.init(m.gpa);
        defer arena.deinit();
        const arrival = try m.arrivalOf(arena.allocator(), buf, step);
        if (arrival != null) {
            if (m.refuse_at) |k| if (k == m.arrived.items.len) {
                m.refuse_at = null;
                m.refused = m.refuse_with;
                return m.refuse_with;
            };
            if (m.condition_lost) {
                m.condition_lost = false;
                return error.ConditionLost;
            }
        } else if (m.refuse_processing) |e| {
            m.refuse_processing = null;
            if (e != error.ConditionLost) m.refused = e;
            return e;
        }
        if (m.refuse_after) |n| if (m.commits == n) {
            m.refuse_after = null;
            m.refused = error.Disk;
            return error.Disk;
        };
        m.keys.begin();
        errdefer m.keys.rollback();
        try m.keys.putHolds(holds);
        // Part B: the step settled, as the host's store does (test_keys.zig settle).
        const st = try m.keys.settle(arena.allocator(), step);
        var kit = buf.keys.iterator();
        while (kit.next()) |e| try m.keys.put(e.key_ptr.*, e.value_ptr.*);
        try m.keys.commit();
        var bit = buf.blocks.iterator();
        while (bit.next()) |e| try m.putDirect(e.key_ptr.*, e.value_ptr.*);
        try m.putDirect(st.cid, st.bytes);
        m.commits += 1;
        if (arrival != null) {
            if (half) |h| try m.parts.append(m.gpa, try m.gpa.dupe(u8, h));
            try m.arrived.append(m.gpa, try m.gpa.dupe(u8, st.cid));
        }
    }
};

/// A view's store over a Mem (plan-facts-index R-b, as the engines' views and the Go host's mem
/// store): the committed keys as they stood when it was made; the blocks the Mem's (blocks never
/// change). A call over it reads that snapshot; what it puts goes to its buffer (plan-ka-stage5:
/// a call has one kind whatever store it reads).
const Snap = struct {
    inner: *Mem,
    keys: test_keys.Keys,
    buf: ?*Buf = null,

    fn make(m: *Mem) !*Snap {
        const gpa = m.gpa;
        const v = try gpa.create(Snap);
        v.* = .{ .inner = m, .keys = test_keys.Keys.init(gpa) };
        var it = m.keys.committed.iterator();
        while (it.next()) |e| try v.keys.committed.put(try gpa.dupe(u8, e.key_ptr.*), try gpa.dupe(u8, e.value_ptr.*));
        return v;
    }
    fn deinit(v: *Snap) void {
        const gpa = v.inner.gpa;
        v.keys.deinit();
        gpa.destroy(v);
    }
    fn self(ctx: *anyopaque) *Snap {
        return @ptrCast(@alignCast(ctx));
    }
    fn get(ctx: *anyopaque, a: std.mem.Allocator, cid: []const u8) anyerror!?[]u8 {
        if (self(ctx).buf) |b| if (b.block(cid)) |x| return try a.dupe(u8, x);
        return Mem.get(self(ctx).inner, a, cid);
    }
    fn has(ctx: *anyopaque, cid: []const u8) anyerror!bool {
        if (self(ctx).buf) |b| if (b.block(cid) != null) return true;
        return Mem.has(self(ctx).inner, cid);
    }
    fn put(ctx: *anyopaque, cid: []const u8, bytes: []const u8) anyerror!void {
        const b = self(ctx).buf orelse return error.ReadOnly;
        if (self(ctx).inner.blocks.contains(cid)) return;
        return b.putBlock(cid, bytes);
    }
    fn keyGet(ctx: *anyopaque, a: std.mem.Allocator, key: []const u8) anyerror!?[]u8 {
        if (self(ctx).buf) |b| if (b.keys.get(key)) |v| return try a.dupe(u8, v);
        return self(ctx).keys.readKey(a, key);
    }
    fn keyRange(ctx: *anyopaque, a: std.mem.Allocator, lo: []const u8, hi: ?[]const u8, limit: usize, reverse: bool) anyerror![]index.KV {
        return self(ctx).keys.read(a, lo, hi, limit, reverse);
    }
    fn keyPut(ctx: *anyopaque, key: []const u8, value: []const u8) anyerror!void {
        const b = self(ctx).buf orelse return error.ReadOnly;
        return b.putKey(key, value);
    }
    const vt = index.Backend.VT{ .get = get, .has = has, .put = put, .keyGet = keyGet, .keyRange = keyRange, .keyPut = keyPut, .source = noSource };
    fn noSource(_: *anyopaque, _: std.mem.Allocator, _: []const u8) anyerror!?index.Backend {
        return null;
    }
    fn backend(v: *Snap) index.Backend {
        return .{ .ctx = v, .vt = &vt };
    }
};

/// What a call reads: the instance's store (a writer's), or a view's snapshot of it.
const Side = union(enum) {
    mem: *Mem,
    snap: *Snap,

    /// The call opened: its buffer bound, its reads noted from here.
    fn open(s: Side, buf: *Buf) void {
        switch (s) {
            .mem => |m| {
                m.buf = buf;
                m.keys.begin();
            },
            .snap => |v| {
                v.buf = buf;
                v.keys.begin();
            },
        }
    }
    /// The call closed: its noted reads taken (into `a`), its buffer unbound; nothing written.
    fn close(s: Side, a: std.mem.Allocator) ![]test_keys.Keys.Hold {
        const keys = switch (s) {
            .mem => |m| &m.keys,
            .snap => |v| &v.keys,
        };
        defer s.abort();
        return keys.takeHolds(a);
    }
    fn abort(s: Side) void {
        switch (s) {
            .mem => |m| {
                m.buf = null;
                m.keys.rollback();
            },
            .snap => |v| {
                v.buf = null;
                v.keys.rollback();
            },
        }
    }
    fn backend(s: Side) index.Backend {
        return switch (s) {
            .mem => |m| m.backend(),
            .snap => |v| v.backend(),
        };
    }
    /// The store a pass made here is written to: the instance's.
    fn writer(s: Side) *Mem {
        return switch (s) {
            .mem => |m| m,
            .snap => |v| v.inner,
        };
    }
};

/// The newest settled step of a Mem's store, read through a fresh index (kernel-app stage 4: what
/// the old `log` pointer told — a write that lands moves it, one refused leaves it).
fn newestStep(a: std.mem.Allocator, m: *Mem) !?[]u8 {
    const ix = try index.Index.init(testing.allocator, m.backend());
    defer ix.deinit();
    _ = try ix.load();
    return if (try ix.store().latestStep(a)) |l| l.cid else null;
}

/// Every committed key and value of a backend, in key order, as text (two indexes compared key for key).
fn keyDump(a: std.mem.Allocator, b: index.Backend) ![]u8 {
    var out: std.ArrayList(u8) = .empty;
    for (try b.vt.keyRange(b.ctx, a, "", null, 0, false)) |kv| try out.print(a, "{x} = {x}\n", .{ kv.key, kv.value });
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

/// The instance's wallet as the kernel asks it. The brc104 scheme (item 98): getPublicKey (8) for
/// the sender's child key — the frame read field by field, and answered with the derivation by the
/// instance's key (Key.childOf, bsvz's ProtoWallet); a key ID not naming the client's nonce is
/// refused (WP-K7: the kernel asks nothing of the server nonce). verifySignature (16) is a call the
/// kernel must never make: it is refused, or, with `yes_to_verify`, answered "valid" whatever it
/// asks. A signing thread's step (kernel-app stage 8, signStep): any other frame, answered by
/// skein's signer over the instance's key (signer_ops.answer: the very code the host's signer
/// module runs; its error an error frame, code 1), its encrypt drawing from the asking runtime's
/// stream (World.drawNext, as the host's `skein_draw`), or with `reply` when set; `down`: the host
/// has no wallet (a Zig error: the host's fault). Every call is counted and its code kept (a replay
/// asks none).
const Wallet = struct {
    calls: usize = 0,
    codes: [256]u8 = undefined,
    n_codes: usize = 0,
    /// A wallet that would answer "valid" to any verifySignature: the kernel must not rely on it.
    yes_to_verify: bool = false,
    /// The last getPublicKey frame.
    last: [512]u8 = undefined,
    last_len: usize = 0,
    /// A signing step's answer, as set: this frame for every one.
    reply: ?[]const u8 = null,
    /// The host has no wallet for the instance: every call fails (error.NoWallet).
    down: bool = false,
    /// The signing steps' calls (not the door's), counted.
    signs: usize = 0,

    fn sent(w: *const Wallet) []const u8 {
        return w.codes[0..w.n_codes];
    }

    fn call(ctx: *anyopaque, a: std.mem.Allocator, frame: []const u8) anyerror![]u8 {
        const w: *Wallet = @ptrCast(@alignCast(ctx));
        if (w.down) return error.NoWallet;
        w.calls += 1;
        if (frame.len == 0) return error.Bad;
        if (w.n_codes < w.codes.len) {
            w.codes[w.n_codes] = frame[0];
            w.n_codes += 1;
        }
        if (frame[0] == 16 and w.yes_to_verify) return a.dupe(u8, &.{0});
        if (!isDoorAsk(frame)) return w.signAnswer(a, frame);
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
        // The brc104 door's ask (the auth protocol, key ID "client-nonce <yourNonce>"), or the
        // default door's for a signature part whose counterparty is this instance (MESSAGE_PROTOCOL).
        if (std.mem.eql(u8, protocol, authfetch.AUTH_PROTOCOL)) {
            if (!std.mem.startsWith(u8, key_id, "client-nonce ")) return error.WrongKeyId;
        } else if (!std.mem.eql(u8, protocol, MESSAGE_PROTOCOL)) return error.WrongProtocol;
        const k = try kk().instance.childOf(a, other, protocol, key_id);
        return a.dupe(u8, &([_]u8{0} ++ k));
    }

    /// Whether a frame is a door's getPublicKey (the brc104 door's auth protocol; the default door's
    /// MESSAGE_PROTOCOL), not a signing step's.
    fn isDoorAsk(frame: []const u8) bool {
        if (frame[0] != 8) return false;
        const q = brc100.decode(frame) catch return true;
        return std.mem.eql(u8, q.protocol, authfetch.AUTH_PROTOCOL) or std.mem.eql(u8, q.protocol, MESSAGE_PROTOCOL);
    }

    /// A signing step's frame answered (`reply`, else skein's signer over the instance's key).
    fn signAnswer(w: *Wallet, a: std.mem.Allocator, frame: []const u8) ![]u8 {
        w.signs += 1;
        if (w.reply) |r| return a.dupe(u8, r);
        const wd: *World = @fieldParentPtr("wallet", w);
        return signer_ops.answer(a, kk().instance.secret, frame, .{ .ctx = wd, .next = World.drawNext }, null);
    }
};

// ---------------------------------------------------------------- the host's half of the chain, stood in

/// The host's half of the chain, stood in: its one host function `chain.check` (Peers.chain_check;
/// `check`) runs the chain module's methods natively (chain_methods.zig, as the host runs its wasm)
/// over the host's answers to the module's reads, keeps the half of a pass (`half`, which the
/// World's admitting write joins it to its arrival write, as the host does), and answers {pass} | {refused}. The
/// chain: one block above block 0: height 1 holds the funding transaction `fund` alone (its
/// merkle root is its txid), the tip. The chain area holds no fact: every transaction is new. Each
/// read is kept (`asked`); `fail` answers every read with that failure text, `reply` with those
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
    /// The half of the last `chain.check` that passed (dag-cbor, arena-owned), kept with the call
    /// until the admitting step's write carries it (World.commit); null: none.
    half: ?[]const u8 = null,
    /// `chain.check` requests answered, counted.
    checks: usize = 0,
    /// `chain.drop` calls (plan-ka-chain 8, M-15: a failed step's chain calls), counted; each drops
    /// `half`.
    drops: usize = 0,
    /// Block 1 as a block of two transactions: this leaf at offset 0 (a transaction not ours, whose
    /// bytes nobody has) and `fund` at offset 1 — the BUMP names a sibling hash. null: `fund` alone.
    sibling: ?[32]u8 = null,

    const CV = chain_methods.cv.Value;
    const CE = chain_methods.cv.Entry;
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

    /// Block 1's merkle root: `fund`'s txid alone, or the parent of `sibling` and it.
    fn fundRoot(c: *const ChainHost) [32]u8 {
        const s = c.sibling orelse return c.fund_txid;
        var one: [32]u8 = undefined;
        var h = std.crypto.hash.sha2.Sha256.init(.{});
        h.update(&s);
        h.update(&c.fund_txid);
        h.final(&one);
        var root: [32]u8 = undefined;
        std.crypto.hash.sha2.Sha256.hash(&one, &root, .{});
        return root;
    }

    /// A BEEF (V1) of `fund` with its BUMP and the spend of output i.
    fn beef(c: *ChainHost, i: u32) ![]const u8 {
        const a = c.al();
        const PE = std.meta.Elem(std.meta.Elem(@FieldType(bsvz.spv.MerklePath, "path")));
        const lv = if (c.sibling) |sib|
            try a.dupe(PE, &.{ .{ .offset = 0, .hash = .{ .bytes = sib } }, .{ .offset = 1, .hash = .{ .bytes = c.fund_txid }, .txid = true } })
        else
            try a.dupe(PE, &.{.{ .offset = 0, .hash = .{ .bytes = c.fund_txid }, .txid = true }});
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
    fn answer(c: *ChainHost, a: std.mem.Allocator, req: []const u8) !chain_methods.Answer {
        try c.asked.append(c.al(), try c.al().dupe(u8, req));
        if (c.fail) |t| return .{ .failed = t };
        if (c.reply) |r| return .{ .answer = r };
        const q = chain_methods.cv.decode(a, req) catch return .{ .failed = "not dag-cbor" };
        const op = q.getText("op") orelse "";
        const v: CV = if (std.mem.eql(u8, op, "header")) blk: {
            const ht = q.get("height") orelse return .{ .failed = "no height" };
            if (ht != .uint or ht.uint > 1) break :blk .null;
            // Block 0 is regtest's genesis (its hash names the network); block 1 holds `fund` (alone,
            // or after `sibling`).
            const g = chainlib.chain.Network.regtest.genesis();
            const g_hash = chainlib.header.hash(&g);
            const g_root = (try chainlib.header.Header.parse(&g)).merkle_root;
            const h = try a.dupe(CE, &.{
                .{ .key = "hash", .value = .{ .bytes = try a.dupe(u8, if (ht.uint == 0) &g_hash else &HASH1) } },
                .{ .key = "root", .value = .{ .bytes = try a.dupe(u8, if (ht.uint == 0) &g_root else &c.fundRoot()) } },
                .{ .key = "time", .value = .{ .uint = if (ht.uint == 0) 1296688602 else 1_700_000_000 } },
                .{ .key = "bits", .value = .{ .uint = 0x207fffff } },
            });
            const hc = chain_methods.cv.cidOf(if (ht.uint == 0) "chain/header/height/0000000000 version 1" else "chain/header/height/0000000001 version 1");
            break :blk .{ .map = try a.dupe(CE, &.{ .{ .key = "version", .value = .{ .uint = 1 } }, .{ .key = "cid", .value = .{ .cid = try a.dupe(u8, &hc) } }, .{ .key = "header", .value = .{ .map = h } } }) };
        } else if (std.mem.eql(u8, op, "height")) blk: {
            const hash = q.getBytes("hash") orelse return .{ .failed = "no hash" };
            const g = chainlib.chain.Network.regtest.genesis();
            if (std.mem.eql(u8, hash, &chainlib.header.hash(&g))) break :blk .{ .uint = 0 };
            if (std.mem.eql(u8, hash, &HASH1)) break :blk .{ .uint = 1 };
            break :blk .null;
        } else if (std.mem.eql(u8, op, "tip")) blk: {
            const tc = chain_methods.cv.cidOf("chain/tip version 1");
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
        return .{ .answer = try chain_methods.cv.encode(a, v) };
    }

    /// The module's reads over a *ChainHost ctx.
    fn call(ctx: *anyopaque, a: std.mem.Allocator, req: []const u8) anyerror!chain_methods.Answer {
        const c: *ChainHost = @ptrCast(@alignCast(ctx));
        return c.answer(a, req);
    }

    /// `chain.check` (kernel-app section 6), as the host answers it: `{beef}` → the module's `beef`,
    /// `{proof: {txid, bump}}` → its `proof`, `{header}` → its `header`; a pass's part kept as `half`,
    /// {pass} answered; a refusal answered as it is; the module's failure (a read's text) is the
    /// call's failure.
    fn check(c: *ChainHost, a: std.mem.Allocator, req: []const u8) !doorm.PeerAnswer {
        c.checks += 1;
        c.half = null;
        const q = chain_methods.cv.decode(a, req) catch return .{ .failed = "not dag-cbor" };
        const op: []const u8, const v: CV = if (q.get("beef")) |b|
            .{ "beef", .{ .map = try a.dupe(CE, &.{.{ .key = "beef", .value = b }}) } }
        else if (q.get("proof")) |p|
            .{ "proof", p }
        else if (q.get("header")) |h|
            .{ "header", .{ .map = try a.dupe(CE, &.{.{ .key = "header", .value = h }}) } }
        else
            return .{ .failed = "not a chain.check request" };
        const frame: CV = .{ .map = try a.dupe(CE, &.{ .{ .key = "op", .value = .{ .text = op } }, .{ .key = "v", .value = v } }) };
        var reads = chain_methods.Reads{ .ask = .{ .ctx = c, .call = call } };
        const out = chain_methods.handle(a, &reads, try chain_methods.cv.encode(a, frame)) catch |err|
            return .{ .failed = reads.failed orelse @errorName(err) };
        if (out.get("refused") != null) return .{ .answer = try chain_methods.cv.encode(a, out) };
        const ok = out.get("ok") orelse return .{ .failed = "BadAnswer" };
        c.half = try c.al().dupe(u8, try chain_methods.cv.encode(a, ok.get("part") orelse return .{ .failed = "BadAnswer" }));
        return .{ .answer = try chain_methods.cv.encode(a, .{ .map = try a.dupe(CE, &.{.{ .key = "pass", .value = ok.get("pass") orelse return .{ .failed = "BadAnswer" } }}) }) };
    }

    /// Peers.chain_check over a *ChainHost ctx.
    fn checkFn(ctx: *anyopaque, a: std.mem.Allocator, req: []const u8) anyerror!doorm.PeerAnswer {
        const c: *ChainHost = @ptrCast(@alignCast(ctx));
        return c.check(a, req);
    }

    /// A half the host joined to a write, decoded: the names it writes.
    fn writes(a: std.mem.Allocator, part: []const u8) ![]const []const u8 {
        const v = try chain_methods.cv.decode(a, part);
        var out: std.ArrayList([]const u8) = .empty;
        const ws = v.get("writes") orelse return error.NoWrites;
        for (ws.array) |w| try out.append(a, w.getText("name").?);
        return out.items;
    }
};

// ---------------------------------------------------------------- the host's calls (plan-ka-stage5)

const Stamp = @import("syscalls.zig").Stamp;
const EnterOut = scheduler.Runtime.EnterOut;

/// What one call made (a PASS, plan-ka-stage5 0): the `in` it was made on ({arrival, time}; the
/// first step's call: none, `first` instead), the kernel's out, the call's buffer, the reads it
/// held (detached: a host may make two passes before either writes), the chain half the host kept
/// with it. Nothing of it is written until the host's write (Host.write).
const Pass = struct {
    in: Value,
    out: EnterOut,
    buf: *Buf,
    holds: []test_keys.Keys.Hold,
    half: ?[]const u8 = null,
    first: ?First = null,
    /// The first step's call: whether that step ended failed.
    failed: bool = false,
    /// The store the pass is written to (its blocks read through `block` when not in the buffer).
    mem: *Mem,

    /// The pass's step (dag-cbor value), read as the tests read an admitting step.
    fn step(p: Pass) Value {
        return p.out.commit.step.?;
    }
    /// A block the pass reads: its buffer's, else the store's.
    fn block(p: Pass, a: std.mem.Allocator, cid: []const u8) !Value {
        return cbor.decode(a, p.buf.block(cid) orelse p.mem.blocks.get(cid) orelse return error.NotFound);
    }
    /// The step's kernel part.
    fn kernel(p: Pass, a: std.mem.Allocator) !Value {
        return p.block(a, Value.cidOf(p.step().get("kernel")).?);
    }
    /// The door the step's kernel part links (an admitting step's).
    fn door(p: Pass, a: std.mem.Allocator) !Value {
        return p.block(a, Value.cidOf((try p.kernel(a)).get("door")).?);
    }
    /// The request record the step's arrival names (an admitting step's).
    fn request(p: Pass, a: std.mem.Allocator) !Value {
        return p.block(a, Value.cidOf(p.step().get("arrival").?.get("request")).?);
    }
    /// The records the step states under `name`, in its order.
    fn statedAs(p: Pass, a: std.mem.Allocator, name: []const u8) ![]Value {
        var out = std.array_list.Managed(Value).init(a);
        for (p.step().get("facts").?.array) |f| {
            const it = logm.itemOf(f) orelse continue;
            if (std.mem.eql(u8, it.name, name)) try out.append(try p.block(a, it.value));
        }
        return out.items;
    }
    /// Whether the call's buffer carries the block `cid`, and its bytes.
    fn carried(p: Pass, cid: []const u8) ?[]const u8 {
        return p.buf.block(cid);
    }
};

/// The instance's first step's call (World.init): the image record and the time.
const First = struct { image: []const u8, time: Stamp };

/// A due call's outcome: a step built and written, or nothing (204).
const Due = enum { stepped, nothing };

/// THE TEST HOST: where its calls read (`side`: the instance's store, or a view's snapshot of it),
/// the runner (its module cache kept across calls and instances, as a host's), the peers, the
/// World whose chain host keeps a pass's half (null: no World), a reading index over the side
/// (what is written, outside any call), and an `{image}` call's given side.
const Host = struct {
    a: std.mem.Allocator,
    side: Side,
    run: *runner.Runner,
    peers: scheduler.Peers,
    world: ?*World = null,
    ix: *index.Index,
    given: ?*const Given = null,
    /// The chain stand-in whose half the host keeps with a pass (a World's own when null).
    chain: ?*ChainHost = null,

    fn chainOf(h: Host) ?*ChainHost {
        return h.chain orelse if (h.world) |w| &w.chain else null;
    }

    fn store(h: Host) Store {
        return h.ix.store();
    }

    /// ONE CALL (as wasm.zig skein_enter): the call opened (its buffer bound, its reads noted), a
    /// fresh index over the side loaded (a store in an older format: error.OldFormat, nothing read
    /// further), a fresh kernel, `enter` (or the first step, `first`); the format key put with a
    /// step (formatPut); the call closed — its reads taken with the pass, nothing written.
    fn call(h: Host, in: Value, first: ?First) !Pass {
        const buf = try h.a.create(Buf);
        buf.* = .{ .a = h.a, .given = h.given };
        h.side.open(buf);
        errdefer h.side.abort();
        const ix = try index.Index.init(testing.allocator, h.side.backend());
        defer ix.deinit();
        _ = try ix.load();
        if (ix.old_format) return error.OldFormat;
        const rt = try scheduler.Runtime.init(testing.allocator, ix.store(), h.run, h.peers);
        defer rt.deinit();
        if (h.world) |w| w.call_rt = rt;
        if (h.chainOf()) |c| c.half = null;
        defer if (h.world) |w| {
            w.call_rt = null;
        };
        var out: EnterOut = undefined;
        var failed = false;
        if (first) |f| {
            const made = try rt.firstStepIn(h.a, f.image, f.time);
            failed = made.failed;
            out = .{ .commit = .{ .thread = made.thread, .step = rt.step_out } };
        } else out = try rt.enter(h.a, in);
        if (out == .commit and out.commit.step != null) try ix.formatPut();
        const half: ?[]const u8 = if (h.chainOf()) |c| (if (c.half) |x| try h.a.dupe(u8, x) else null) else null;
        const holds = try h.side.close(h.a);
        return .{ .in = in, .out = out, .buf = buf, .holds = holds, .half = half, .first = first, .failed = failed, .mem = h.side.writer() };
    }

    fn pass(h: Host, in: Value) !Pass {
        return h.call(in, null);
    }

    /// THE HOST'S WRITE of a pass (plan-ka-stage5 0, 5): a pass with a step — its buffer and step in
    /// one write held to its reads (Mem.write); a read that changed (error.ConditionLost): `enter`
    /// called again with the same in (the same time), the pass replaced, until a pass is written or
    /// builds no step. A pass with no step writes nothing. The reruns, counted.
    fn write(h: Host, p: *Pass) !usize {
        if (h.side == .snap) return error.ViewWritesNothing; // (the test host's: a view's pass is never written)
        var reruns: usize = 0;
        defer h.side.writer().reruns = reruns;
        while (true) {
            const st = switch (p.out) {
                .commit => |c| c.step orelse return reruns,
                else => return reruns,
            };
            h.side.writer().write(p.buf, p.holds, try cbor.encode(h.a, st), p.half) catch |err| switch (err) {
                error.ConditionLost => {
                    reruns += 1;
                    p.* = try h.call(p.in, p.first);
                    continue;
                },
                else => return err,
            };
            return reruns;
        }
    }

    /// A DUE CALL, a call of its own, written: `t`'s next step, or nothing (204).
    fn due(h: Host, t: []const u8, time: Stamp) !Due {
        var p = try h.pass(try dueIn(h.a, t, time));
        _ = try h.write(&p);
        switch (p.out) {
            .commit => |c| return if (c.step != null) .stepped else error.DueFollowed,
            .response => |r| {
                if (r.status == 204) return .nothing;
                std.debug.print("due answered {d}: {s}\n", .{ r.status, r.body });
                return error.DueAnswered;
            },
            .invalid => |x| {
                std.debug.print("due invalid: {s}\n", .{x});
                return error.Invalid;
            },
        }
    }

    /// The state and answer a thread's newest step gives it ("new": no step yet).
    fn answerOf(h: Host, t: []const u8) !scheduler.Runtime.RequestAnswer {
        const l = (try scheduler.Runtime.lastStepIn(h.a, h.store(), t)) orelse return .{ .state = "new" };
        const rt = try scheduler.Runtime.init(testing.allocator, h.store(), h.run, h.peers);
        defer rt.deinit();
        return rt.answerIn(h.a, l.rec);
    }

    /// The newest step's tick (0: none).
    fn mark(h: Host) !i64 {
        return if (try h.store().latestStep(h.a)) |l| l.tick else 0;
    }

    fn enter(h: Host, in: Value) !Checked {
        return checkedOf(h.a, try h.pass(in));
    }
};

/// A pass as the tests read it (one pass): a step built (`ready`, for the
/// host's write), the thread the arrival belongs to and nothing built (`thread`), a refusal (its
/// rendered JSON read back: status, code, description), another response (`read`), `invalid`.
const Checked = union(enum) {
    ready: Pass,
    refused: scheduler.Refusal,
    read: struct { answer: scheduler.Answer },
    invalid: []const u8,
    thread: []const u8,
};

fn checkedOf(a: std.mem.Allocator, p: Pass) !Checked {
    return switch (p.out) {
        .commit => |c| if (c.step != null) .{ .ready = p } else .{ .thread = c.thread },
        .response => |r| if (try refusalOf(a, r)) |x| .{ .refused = x } else .{ .read = .{ .answer = r } },
        .invalid => |x| .{ .invalid = x },
    };
}

/// A response that is a refusal (D-11: the kernel renders it — status, type application/json, no
/// headers, body {"status":"error","code"?,"description"}): read back; else null.
fn refusalOf(a: std.mem.Allocator, r: scheduler.Answer) !?scheduler.Refusal {
    if (!std.mem.eql(u8, r.type orelse "", "application/json")) return null;
    const j = std.json.parseFromSliceLeaky(std.json.Value, a, r.body, .{}) catch return null;
    if (j != .object) return null;
    const st = j.object.get("status") orelse return null;
    if (st != .string or !std.mem.eql(u8, st.string, "error")) return null;
    const code: ?[]const u8 = if (j.object.get("code")) |c| (if (c == .string) c.string else null) else null;
    const d = j.object.get("description") orelse return null;
    if (d != .string) return null;
    try testing.expect(r.headers != null and r.headers.? == .map and r.headers.?.map.len == 0);
    return .{ .status = r.status, .code = code, .reason = d.string };
}

/// The call's time (ns) from a test stamp.
fn nsOf(t: Stamp) Value {
    return cbor.int(t.ns());
}

/// An in's time, as a stamp.
fn timeOf(in: Value) Stamp {
    const n: i64 = @intCast(Value.intOf(in.get("time")).?);
    return .{ .sec = @divFloor(n, 1_000_000_000), .nsec = @mod(n, 1_000_000_000) };
}

/// {arrival: {<kind>: v}, time}.
fn inOf(a: std.mem.Allocator, kind: []const u8, v: Value, time: Value) !Value {
    var arr = cbor.MapBuilder.init(a);
    try arr.put(kind, v);
    var m = cbor.MapBuilder.init(a);
    try m.put("arrival", arr.value());
    try m.put("time", time);
    return m.value();
}

/// A request's in: {arrival: {request: {record, base?}}, time} (`base`: the bytes of the signed path
/// before the route, K2-3; left out when 0).
fn reqIn(a: std.mem.Allocator, rec: Value, base: usize, time: Value) !Value {
    var r = cbor.MapBuilder.init(a);
    try r.put("record", rec);
    if (base > 0) try r.put("base", cbor.int(base));
    return inOf(a, "request", r.value(), time);
}

/// A due call's in.
fn dueIn(a: std.mem.Allocator, t: []const u8, time: Stamp) !Value {
    return inOf(a, "due", cbor.cidv(t), nsOf(time));
}

// ---------------------------------------------------------------- the instance

const World = struct {
    gpa: std.mem.Allocator,
    arena: std.heap.ArenaAllocator,
    mem: Mem,
    /// A reading index over the store (what is written; outside any call).
    ix: *index.Index,
    run: *runner.Runner,
    wallet: Wallet = .{},
    prog: []const u8 = "",
    lines: std.array_list.Managed([]u8),
    n: i64 = 1,
    /// The stand-in for the host's half of the chain (`Peers.chain_check`; ChainHost).
    chain: ChainHost,
    /// The kernel of the call in progress (its wallet may draw from it).
    call_rt: ?*scheduler.Runtime = null,
    /// A host with no chain (its peers name no `chain_check`).
    no_chain: bool = false,
    /// plan-ka-brc104: what the kernel handed the test signer (`brc104.sign`), each call's dag-cbor in.
    signs: std.ArrayListUnmanaged([]const u8) = .empty,
    /// The test signer fails with this text.
    sign_fail: ?[]const u8 = null,
    /// The sessions the World's handshakes made (`sid`): "<key, hex> <label>" → our session nonce.
    sessions: std.StringHashMapUnmanaged([]const u8) = .empty,

    fn a(w: *World) std.mem.Allocator {
        return w.arena.allocator();
    }

    fn peers(w: *World) scheduler.Peers {
        return .{ .ctx = w, .wallet = wallet_, .say = say, .chain_check = if (w.no_chain) null else chain_, .chain_drop = drop_, .brc104 = sign_ };
    }

    /// The test host over this instance's store.
    fn host(w: *World) Host {
        return .{ .a = w.a(), .side = .{ .mem = &w.mem }, .run = w.run, .peers = w.peers(), .world = w, .ix = w.ix };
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

    /// Stage S2: threads' steps (`kernel/thread/…` at place 0; a marker, at a place > 0, is
    /// another step's statement) stated after the tick `since`.
    fn threadFactsSince(w: *World, since: i64) ![]storem.EventRow {
        var out: std.ArrayListUnmanaged(storem.EventRow) = .empty;
        for (try w.stated(since)) |r| if (r.version.i == 0 and std.mem.startsWith(u8, r.name, logm.THREAD_FACTS)) try out.append(w.a(), r);
        return out.items;
    }

    /// Stage S2: how many steps `thread` has (its `kernel/thread/<thread>` statements at place 0).
    fn threadFacts(w: *World, thread: []const u8) !usize {
        return (try stepRows(w.store(), w.a(), thread)).len;
    }
    fn say(ctx: *anyopaque, line: []const u8) void {
        const w: *World = @ptrCast(@alignCast(ctx));
        w.lines.append(w.a().dupe(u8, line) catch return) catch {};
    }
    fn wallet_(ctx: *anyopaque, al: std.mem.Allocator, frame: []const u8) anyerror![]u8 {
        const w: *World = @ptrCast(@alignCast(ctx));
        return Wallet.call(&w.wallet, al, frame);
    }
    /// The signer's draw, as the host's `skein_draw` answers it: the next bytes of the stream of the
    /// wallet call in progress — on the kernel of the call in progress; none drawing: error.NotDrawing.
    fn drawNext(ctx: *anyopaque, out: *[32]u8) anyerror!void {
        const w: *World = @ptrCast(@alignCast(ctx));
        if (w.call_rt) |rt| if (rt.drawing != null) return rt.draw(out);
        return error.NotDrawing;
    }
    /// A draw asked of a kernel outside any step (a fresh kernel over the store, no call open).
    fn drawOutside(w: *World, out: *[32]u8) !void {
        const rt = try scheduler.Runtime.init(testing.allocator, w.store(), w.run, w.peers());
        defer rt.deinit();
        return rt.draw(out);
    }
    /// The test signer of brc104 answers: records what it is handed; answers a fixed part, its nonce
    /// the call's count ("n1", "n2", …), or fails with `sign_fail`.
    fn sign_(ctx: *anyopaque, al: std.mem.Allocator, req: []const u8) anyerror!doorm.PeerAnswer {
        const w: *World = @ptrCast(@alignCast(ctx));
        try w.signs.append(w.a(), try w.a().dupe(u8, req));
        if (w.sign_fail) |t| return .{ .failed = try al.dupe(u8, t) };
        var m = cbor.MapBuilder.init(al);
        try m.put("version", cbor.string("0.1"));
        try m.put("identityKey", .{ .bytes = &kk().instance.public });
        try m.put("nonce", cbor.string(try std.fmt.allocPrint(al, "n{d}", .{w.signs.items.len})));
        try m.put("signature", .{ .bytes = "sig" });
        return .{ .answer = try cbor.encode(al, m.value()) };
    }
    fn chain_(ctx: *anyopaque, al: std.mem.Allocator, req: []const u8) anyerror!doorm.PeerAnswer {
        const w: *World = @ptrCast(@alignCast(ctx));
        return w.chain.check(al, req);
    }
    fn drop_(ctx: *anyopaque) anyerror!void {
        const w: *World = @ptrCast(@alignCast(ctx));
        w.chain.drops += 1;
        w.chain.half = null;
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
    const Extra = struct { calls: ?Value = null, signer_app: bool = false, handle: []const u8 = "t", twin: ?[]const u8 = null, absent: Absent = .none, defaults: ?Value = null, wasms: []const Wasm = &.{}, kernel: ?[]const u8 = null };

    /// An app installed at birth from these module bytes (as `apps`, its one program keyed `name`).
    const Wasm = struct { name: []const u8, bytes: []const u8 };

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
        w.* = .{ .gpa = gpa, .arena = std.heap.ArenaAllocator.init(gpa), .mem = Mem.init(gpa), .ix = undefined, .run = undefined, .lines = .init(gpa), .chain = try ChainHost.init(gpa) };
        w.ix = try index.Index.init(gpa, w.mem.backend());
        w.run = try sharedRunner();
        const s = w.ix.store();
        const a_ = w.a();
        // The BEEF type module (a raw block, as an install puts a manifest's `types`): the BEEF rows
        // name it.
        {
            const bw = try beefTypeWasm(a_);
            try s.putBlock(try cidm.ofRaw(a_, bw), bw);
        }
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
        var mods = std.array_list.Managed(Wasm).init(a_);
        for (apps) |name| try mods.append(.{ .name = name, .bytes = try std.Io.Dir.cwd().readFileAlloc(testing.io, try std.fmt.allocPrint(a_, "test/call/{s}.wasm", .{name}), a_, .limited(1 << 22)) });
        try mods.appendSlice(extra.wasms);
        for (mods.items) |md| {
            const name = md.name;
            const bytes = md.bytes;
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
        // plan-ka-kernelcode K-D8: the kernel app as the image builder makes it from etc/kernel.wasm
        // (`extra.kernel`: its bytes, a stand-in: nothing here runs it), last of the heads.
        if (extra.kernel) |bytes| {
            const bc = try cidm.ofRaw(a_, bytes);
            try s.putBlock(bc, bytes);
            var cd = cbor.MapBuilder.init(a_);
            try cd.put("wasm", cbor.cidv(bc));
            var pr = cbor.MapBuilder.init(a_);
            try pr.put("kind", cbor.string("program"));
            try pr.put("name", cbor.string("kernel"));
            try pr.put("code", cd.value());
            try pr.put("inputs", .{ .map = &.{} });
            try pr.put("services", .{ .array = &.{} });
            try pr.put("description", cbor.string("kernel (from the system tree)"));
            try pr.put("app", cbor.string("kernel"));
            var pm = cbor.MapBuilder.init(a_);
            try pm.put("kernel", cbor.cidv(try s.put(a_, pr.value())));
            var ar = cbor.MapBuilder.init(a_);
            try ar.put("kind", cbor.string("app"));
            try ar.put("name", cbor.string("kernel"));
            try ar.put("programs", pm.value());
            try hs.put("kernel/app", cbor.cidv(try s.put(a_, ar.value())));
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
        if (extra.defaults) |d| try g.put("defaults", d);
        try testing.expect(logm.isGenesis(g.value()));
        const gc = try s.put(a_, g.value());
        // Kernel-app stage 4: the instance's first step, made from the image record (one step), in a
        // call of the test host's and written as any call's.
        const h = w.host();
        var first = try h.call(.null, .{ .image = gc, .time = DUE_AT });
        _ = try h.write(&first);
        // (An image whose tree or a head's record is absent: the first step ends failed, stage S4 (F).)
        try testing.expect(first.failed == (extra.absent != .none));
        return w;
    }

    fn deinit(w: *World) void {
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

    /// The newest settled step (kernel-app stage 4: nothing written leaves it as it was).
    fn tip(w: *World) ![]u8 {
        return (try w.store().latestStep(w.a())).?.cid;
    }

    /// A request's in at the World's next time: {arrival: {request: {record, base?}}, time}.
    fn arrival(w: *World, rec: Value, base: usize) !Value {
        const in = try reqIn(w.a(), rec, base, try stamp(w.a(), w.n));
        w.n += 1;
        return in;
    }

    /// One call (a pass, not written).
    fn enter(w: *World, in: Value) !Checked {
        return w.host().enter(in);
    }

    fn check(w: *World, rec: Value) !Checked {
        return w.enter(try w.arrival(rec, 0));
    }

    fn checkAt(w: *World, rec: Value, base: usize) !Checked {
        return w.enter(try w.arrival(rec, base));
    }

    /// The host's write of a pass, then its due service; the answer read as the host reads it.
    fn commit(w: *World, ready: Pass) !Out {
        return commitDue(w.host(), ready);
    }

    /// The host's write of a pass alone, no due service.
    fn writeOnly(w: *World, ready: Pass) !Out {
        return writeOnly_(w.host(), ready);
    }

    /// A due call of the World's (a call of its own, written).
    fn due(w: *World, t: []const u8, time: Stamp) !Due {
        return w.host().due(t, time);
    }

    fn answerOf(w: *World, t: []const u8) !scheduler.Runtime.RequestAnswer {
        return w.host().answerOf(t);
    }

    /// BRC-103's handshake by `k` at /.well-known/auth (the row `kernel.session`), its initialNonce
    /// the base64 of `label`: admitted and its step run (once per key and label); our session nonce
    /// (base64), as the initialResponse names it — the yourNonce of `k`'s brc104 requests on it. The
    /// wallet's counts are left as they were before it (the handshake's frame is its own tests').
    fn sid(w: *World, k: Key, label: []const u8) ![]const u8 {
        const al = w.a();
        const name = try std.fmt.allocPrint(al, "{x} {s}", .{ &k.public, label });
        if (w.sessions.get(name)) |n| return n;
        const calls = w.wallet.calls;
        const codes = w.wallet.n_codes;
        const n_signs = w.wallet.signs;
        const c = try w.arrive(try plain(al, "/.well-known/auth", try initialRequestBy(al, k, label)));
        w.wallet.calls = calls;
        w.wallet.n_codes = codes;
        w.wallet.signs = n_signs;
        if (c.answer.?.status != 200) return error.NoSession;
        const j = try std.json.parseFromSliceLeaky(std.json.Value, al, c.answer.?.body, .{});
        const ours = j.object.get("initialNonce").?.string;
        try w.sessions.put(al, name, ours);
        return ours;
    }

    /// A pass then its write: the committed outcome (the test fails on a refusal).
    fn arrive(w: *World, rec: Value) !Committed {
        return w.arriveAt(rec, 0);
    }

    fn arriveAt(w: *World, rec: Value, base: usize) !Committed {
        return w.arriveEv(try w.arrival(rec, base));
    }

    /// WP-K4: any arrival's in passed and written (the test fails on a refusal).
    fn arriveEv(w: *World, in: Value) !Committed {
        const c = try w.enter(in);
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

    /// Runtime stage B: the file at `path` as the kernel reads it (a head — the path's first two
    /// parts when they name one, else its first — its tree, the rest resolved in it by the kernel's
    /// own reader, vfs.zig), over what is written; null: there is none.
    fn fileAt(w: *World, path: []const u8) !?[]const u8 {
        return fileIn(w.a(), w.store(), path);
    }
};

/// A file of the committed store, read as the kernel reads one (scheduler.zig pathNode: the head,
/// its tree — a git tree or an app record's `tree` — the rest resolved by vfs.zig); null: no head,
/// or no such step.
fn fileIn(a: std.mem.Allocator, s: Store, path: []const u8) !?[]const u8 {
    var parts = std.array_list.Managed([]const u8).init(a);
    var it = std.mem.splitScalar(u8, path, '/');
    while (it.next()) |x| if (x.len > 0) try parts.append(x);
    if (parts.items.len == 0) return error.NoHead;
    var value: ?[]const u8 = null;
    var rest: []const []const u8 = &.{};
    if (parts.items.len >= 2) {
        if (try heads.latest(a, s, null, try std.mem.concat(a, u8, &.{ parts.items[0], "/", parts.items[1] }))) |v| {
            value = v;
            rest = parts.items[2..];
        }
    }
    if (value == null) {
        value = (try heads.latest(a, s, null, parts.items[0])) orelse return null;
        rest = parts.items[1..];
    }
    const root = blk: {
        if (tree.gitDigest(value.?) != null) break :blk value.?;
        const r = s.getOpt(a, value.?) orelse return error.NotATree;
        break :blk Value.cidOf(r.get("tree")) orelse return error.NotATree;
    };
    const v = try vfsm.Vfs.init(a, s, root);
    const node = v.resolve(v.root, try std.mem.join(a, "/", rest), false) catch |err| switch (err) {
        error.Errno => if (v.errno == vfsm.E.NOENT) return null else return err,
        else => return err,
    };
    return v.content(node) catch |err| switch (err) {
        error.Errno => if (v.errno == vfsm.E.NOENT) return null else return err,
        else => return err,
    };
}

/// The version of `source`'s `fact` the route took last (its latest `kernel/taken/…`: the `read`
/// block the commit step linked) and the step that took it (that admitting step); null:
/// none taken.
fn takenOf(a: std.mem.Allocator, s: Store, source: []const u8, fact: []const u8, route: []const u8) !?struct { version: []const u8, admitted: []const u8 } {
    const rows = try s.events(a, .{ .name = try logm.takenFactName(a, source, fact, route), .latest = true });
    if (rows.len == 0) return null;
    const read = (try s.get(a, rows[0].record)).?;
    for (try s.events(a, .{ .name = logm.STEP_FACT })) |r| if (r.version.tick == rows[0].version.tick)
        return .{ .version = Value.bytesOf(read.get("version")).?, .admitted = r.record };
    return error.NotFound;
}

/// How many arrivals the instance admitted: its steps that admit one (`kernel.commit`) and its first.
fn admittedCount(a: std.mem.Allocator, s: Store) !usize {
    var n: usize = 0;
    for (try s.events(a, .{ .name = logm.STEP_FACT })) |r| {
        const k = (try s.get(a, Value.cidOf((try s.get(a, r.record)).?.get("kernel")).?)).?;
        const m = Value.str(k.get("method")).?;
        if (std.mem.eql(u8, m, "kernel.commit") or std.mem.eql(u8, m, "kernel.genesis")) n += 1;
    }
    return n;
}

/// The time the tests' due calls are told (kernel-app stage 4: a step's `at` and clock are its call's),
/// the World's first arrival's.
const DUE_AT = Stamp{ .sec = 1_800_000_000, .nsec = 0 };

/// Kernel-app stage 3, the test host's due service: every `kernel/thread/<T>` row with a tick after
/// `from` (a thread's own step at place 0, a marker at a place > 0), in version order, told once —
/// one due call for its thread, a call of its own — first in, first out, until no new row is told.
fn runDue(h: Host, from: i64) !void {
    return runDueAt(h, from, DUE_AT);
}

/// runDue, each due call told `time`.
fn runDueAt(h: Host, from: i64, time: Stamp) !void {
    var seen = from;
    while (true) {
        var arena = std.heap.ArenaAllocator.init(testing.allocator);
        defer arena.deinit();
        const a = arena.allocator();
        var rows = std.array_list.Managed(storem.EventRow).init(a);
        for (try h.store().events(a, .{ .name = logm.THREAD_FACTS, .prefix = true })) |r| if (r.version.tick > seen) try rows.append(r);
        if (rows.items.len == 0) return;
        std.mem.sort(storem.EventRow, rows.items, {}, struct {
            fn lt(_: void, x: storem.EventRow, y: storem.EventRow) bool {
                return x.version.tick < y.version.tick or (x.version.tick == y.version.tick and x.version.i < y.version.i);
            }
        }.lt);
        for (rows.items) |r| {
            const t = if (r.version.i == 0) Value.cidOf((try h.store().get(a, r.record)).?.get("thread")).? else r.record;
            _ = try h.due(t, time);
        }
        seen = rows.items[rows.items.len - 1].version.tick;
    }
}

/// A pass written, as the host hands it on: for a step written, its thread's answer once the due
/// service has run what the write left due (answerOf). `admitted`: the written step (its settled record's ID)
/// (for an arrival: its admitting step, which links the request and the door, kernel-app stage 4).
/// `reruns`: the times the write found a read changed and the call was made again (plan-ka-stage5
/// 5). `due_failed`: a due call's write the store refused (the arrival's step stays written, its
/// thread due).
const Committed = struct { admitted: []const u8, thread: ?[]const u8 = null, state: []const u8, answer: ?scheduler.Answer = null, reruns: usize = 0, due_failed: ?anyerror = null };
const Out = union(enum) {
    committed: Committed,
    refused: scheduler.Refusal,
    read: struct { answer: scheduler.Answer },
    invalid: []const u8,
    /// No step written: the arrival's thread (the call again followed it).
    thread: []const u8,
};

/// The host's write of a pass (its reruns, if a read changed), then the due service told the
/// call's time; the answer read as the host reads it. The write's own failure fails the call.
fn commitDue(h: Host, ready: Pass) !Out {
    return writePass(h, ready, true);
}

/// The host's write of a pass alone (no due service): its step's thread, its state as written.
fn writeOnly_(h: Host, ready: Pass) !Out {
    return writePass(h, ready, false);
}

fn writePass(h: Host, ready: Pass, due_service: bool) !Out {
    var p = ready;
    const from = try h.mark();
    const m = h.side.writer();
    const reruns = try h.write(&p);
    switch (p.out) {
        .commit => |c| {
            if (c.step == null) return .{ .thread = c.thread };
            const adm = try admittedStep(h.a, h.store());
            m.refused = null;
            var due_failed: ?anyerror = null;
            if (due_service) runDueAt(h, from, timeOf(p.in)) catch |err| {
                if (m.refused == null or m.refused.? != err) return err;
                due_failed = err;
            };
            const r = try h.answerOf(c.thread);
            return .{ .committed = .{ .admitted = adm, .thread = c.thread, .state = r.state, .answer = r.answer, .reruns = reruns, .due_failed = due_failed } };
        },
        .response => |r| return if (try refusalOf(h.a, r)) |x| .{ .refused = x } else .{ .read = .{ .answer = r } },
        .invalid => |x| return .{ .invalid = x },
    }
}

/// The newest settled step (its record's ID): right after a write, its step. (A settled step, not
/// its kernel part: two admitting steps by one door ending alike link the same kernel part.)
fn admittedStep(a: std.mem.Allocator, s: Store) ![]const u8 {
    return (try s.latestStep(a)).?.cid;
}

/// The admitting step `admitted` (its settled record's ID), read.
fn settledOf(s: Store, a: std.mem.Allocator, admitted: []const u8) !Value {
    return (try s.get(a, admitted)) orelse error.NotFound;
}

/// The kernel part an admitting step (`admitted`) links: its ID.
fn admKernel(s: Store, a: std.mem.Allocator, admitted: []const u8) ![]const u8 {
    return Value.cidOf((try settledOf(s, a, admitted)).get("kernel")).?;
}

/// The stored request record an admitting step's arrival links.
fn admRequest(s: Store, a: std.mem.Allocator, admitted: []const u8) ![]const u8 {
    return Value.cidOf((try settledOf(s, a, admitted)).get("arrival").?.get("request")).?;
}

/// The door an admitting step's kernel part links, read.
fn admDoor(s: Store, a: std.mem.Allocator, admitted: []const u8) !Value {
    return (try s.get(a, try admDoorLink(s, a, admitted))).?;
}

/// The latest step ends "continue now": its handler's due call is due.
fn dueNow(a: std.mem.Allocator, s: Store) !bool {
    const l = (try s.latestStep(a)) orelse return false;
    return scheduler.Runtime.endKind(try stepView(a, s, l.cid)) == .now;
}

/// A thread's latest step's record (its latest `kernel/thread/<it>`).
fn lastOf(s: Store, a: std.mem.Allocator, t: []const u8) !Value {
    return stepView(a, s, (try scheduler.Runtime.lastStepIn(a, s, t)).?.cid);
}

/// THE WALK (plan-ka-step-contract), as an app reads it: the step at `tick` (`kernel/step` after
/// {tick, i: -1}, limit 1) → its thread's first row (`kernel/thread/<T>`, limit 1) → that step's
/// arrival, as factView hands it.
fn creationArrival(a: std.mem.Allocator, s: Store, tick: i64) !Value {
    return creationArrivalWith(a, s, null, tick);
}

/// The same, a typed body hydrated with `hyd`.
fn creationArrivalWith(a: std.mem.Allocator, s: Store, hyd: ?scheduler.Runtime.Hyd, tick: i64) !Value {
    const sr = try program.eventsValue(a, s, .{ .name = logm.STEP_FACT, .after = .{ .tick = tick, .i = -1 }, .limit = 1 });
    try testing.expectEqual(@as(usize, 1), sr.array.len);
    const v0 = try scheduler.Runtime.factView(a, s, hyd, 0, Value.cidOf(sr.array[0].get("id")).?);
    try testing.expectEqual(@as(i128, tick), Value.intOf(v0.get("tick")).?);
    const tr = try program.eventsValue(a, s, .{ .name = try logm.threadFactName(a, Value.cidOf(v0.get("thread")).?), .limit = 1 });
    const first = tr.array[0];
    return (try scheduler.Runtime.factView(a, s, hyd, @intCast(Value.intOf(first.get("version").?.get("i")).?), Value.cidOf(first.get("id")).?)).get("arrival").?;
}

/// A step as the tests read it (Part B): the settled step's fields (tick, parent?, thread, at, fuel,
/// arrival, facts, ended, client?, kernel) and its kernel part's (vars_in?, door?, method, launched,
/// vars?, end, stderr?) in one map — no name is in both.
fn stepView(a: std.mem.Allocator, s: Store, settled: []const u8) !Value {
    const p = try logm.stepParts(a, s, settled);
    var m = cbor.MapBuilder.init(a);
    for (p.settled.map) |e| try m.put(e.key, e.value);
    for (p.kernel.map) |e| try m.put(e.key, e.value);
    return m.value();
}

/// Every step of a thread, in order (its `kernel/thread/<it>` statements), commit steps included.
fn stepsOf(s: Store, a: std.mem.Allocator, t: []const u8) ![]Value {
    var out = std.array_list.Managed(Value).init(a);
    for (try stepRows(s, a, t)) |r| try out.append(try stepView(a, s, r.record));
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

/// A thread's steps as its `kernel/thread/<it>` statements at place 0 (each its tick and record
/// CID), in order; a marker naming it (a place > 0) is another step's statement.
fn stepRows(s: Store, a: std.mem.Allocator, t: []const u8) ![]storem.EventRow {
    var out = std.array_list.Managed(storem.EventRow).init(a);
    for (try s.events(a, .{ .name = try logm.threadFactName(a, t) })) |r| if (r.version.i == 0) try out.append(r);
    return out.items;
}

/// A step's own statements (its `stated`, the markers — `kernel/thread/<it>` — left out).
fn ownStated(rec: Value) []const Value {
    const all = rec.get("facts").?.array;
    var n: usize = all.len;
    while (n > 0 and std.mem.startsWith(u8, Value.str(all[n - 1].get("name")) orelse "", logm.THREAD_FACTS)) n -= 1;
    return all[0..n];
}

/// One runner for every test (its module cache lives as long as the process, as a host's does).
var the_runner: ?*runner.Runner = null;
fn sharedRunner() !*runner.Runner {
    if (the_runner == null) the_runner = try runner.Runner.init(std.heap.page_allocator);
    return the_runner.?;
}

/// The time of the World's n-th call (ns): 1_800_000_000 + n s.
fn stamp(a: std.mem.Allocator, n: i64) !Value {
    _ = a;
    return cbor.int(@as(i128, 1_800_000_000 + n) * 1_000_000_000);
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

/// The protocol the tests' signed requests use (as the host's senders do: [2, "metanet handles
/// envelope"]).
const MESSAGE_PROTOCOL = "metanet handles envelope";

/// A request signed by `k` for the default door (`kernel.full`): the signature part {sender,
/// protocol, keyID, counterparty: anyone, signature} over the payload's dag-cbor; `key_id` the key ID.
fn signedBy(a: std.mem.Allocator, k: Key, path: []const u8, body: []const u8, key_id: []const u8) !Value {
    return signedOver(a, k, try payload(a, path, body), key_id);
}

/// A request signed by `k` (counterparty anyone) over the payload `p` as it is.
fn signedOver(a: std.mem.Allocator, k: Key, p: Value, key_id: []const u8) !Value {
    return signedOverTo(a, k, null, p, key_id);
}

/// The same, its counterparty `counterparty` (null: anyone): `k`'s child key toward it signs.
fn signedOverTo(a: std.mem.Allocator, k: Key, counterparty: ?[]const u8, p: Value, key_id: []const u8) !Value {
    const data = try doorm.signedData(a, p);
    const der = if (counterparty) |cp| try k.signFor(a, cp, MESSAGE_PROTOCOL, key_id, data) else try k.signAnyone(a, MESSAGE_PROTOCOL, key_id, data);
    var sig = cbor.MapBuilder.init(a);
    try sig.put("sender", .{ .bytes = try a.dupe(u8, &k.public) });
    const proto = try a.alloc(Value, 2);
    proto[0] = cbor.int(2);
    proto[1] = cbor.string(MESSAGE_PROTOCOL);
    try sig.put("protocol", .{ .array = proto });
    try sig.put("keyID", cbor.string(key_id));
    try sig.put("counterparty", if (counterparty) |cp| Value{ .bytes = cp } else cbor.string("anyone"));
    try sig.put("signature", .{ .bytes = der });
    var m = cbor.MapBuilder.init(a);
    try m.put("kind", cbor.string("request"));
    try m.put("payload", p);
    try m.put("signature", sig.value());
    return m.value();
}

/// BRC-103's initialRequest by `k` (a stock client's body), its initialNonce the base64 of `label`.
fn initialRequestBy(a: std.mem.Allocator, k: Key, label: []const u8) ![]u8 {
    const e = std.base64.standard.Encoder;
    const nonce = try a.alloc(u8, e.calcSize(label.len));
    _ = e.encode(nonce, label);
    return std.fmt.allocPrint(a, "{{\"version\":\"0.1\",\"messageType\":\"initialRequest\",\"identityKey\":\"{x}\",\"initialNonce\":\"{s}\",\"requestedCertificates\":{{\"certifiers\":[],\"types\":{{}}}}}}", .{ &k.public, nonce });
}

/// A brc104 request from `k` as the host hands it: its x-bsv-auth-* headers among the request's
/// headers (the brc104 door reads them). `good`: signed by `k` as a stock client signs it
/// (brc104Signed); else signed by `k` over other bytes (it does not verify).
fn brc104By(a: std.mem.Allocator, k: Key, path: []const u8, your: []const u8, good: bool) !Value {
    var h = cbor.MapBuilder.init(a);
    try h.put("x-bsv-auth-version", cbor.string("0.1"));
    try h.put("x-bsv-auth-identity-key", cbor.string(try std.fmt.allocPrint(a, "{x}", .{&k.public})));
    try h.put("x-bsv-auth-nonce", cbor.string("client-nonce"));
    try h.put("x-bsv-auth-your-nonce", cbor.string(your));
    try h.put("x-bsv-auth-request-id", cbor.string("BwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwc="));
    try h.put("x-bsv-auth-signature", cbor.string("00"));
    var p = cbor.MapBuilder.init(a);
    for ((try payload(a, path, "")).map) |e| try p.put(e.key, if (std.mem.eql(u8, e.key, "headers")) h.value() else e.value);
    var m = cbor.MapBuilder.init(a);
    try m.put("kind", cbor.string("request"));
    try m.put("payload", p.value());
    return if (good) brc104Signed(a, m.value(), k) else brc104SignedOver(a, m.value(), k, "other bytes");
}

/// One of a brc104 request's x-bsv-auth-* headers.
fn authHeader(rec: Value, name: []const u8) []const u8 {
    return Value.str(rec.get("payload").?.get("headers").?.get(name)).?;
}

/// What a brc104 request's signature covers: BRC-104's request payload of the record's payload.
fn brc104Bytes(a: std.mem.Allocator, rec: Value) ![]u8 {
    const p = rec.get("payload").?;
    var rid: [32]u8 = undefined;
    try std.base64.standard.Decoder.decode(&rid, authHeader(rec, "x-bsv-auth-request-id"));
    return authfetch.requestPayload(a, &rid, Value.str(p.get("method")).?, Value.str(p.get("path")).?, Value.str(p.get("query")).?, try authfetch.headerList(a, p.get("headers")), Value.bytesOf(p.get("body")) orelse "");
}

/// The request with its x-bsv-auth-signature made by `k` over what it carries now, as a stock client
/// signs: `k`'s BRC-42 child toward the instance, [2, "auth message signature"], key ID "<nonce>
/// <yourNonce>" (the identity key header stays as it is: signing by another key forges it).
fn brc104Signed(a: std.mem.Allocator, rec: Value, k: Key) !Value {
    return brc104SignedOver(a, rec, k, try brc104Bytes(a, rec));
}

fn brc104SignedOver(a: std.mem.Allocator, rec: Value, k: Key, data: []const u8) !Value {
    const key_id = try std.fmt.allocPrint(a, "{s} {s}", .{ authHeader(rec, "x-bsv-auth-nonce"), authHeader(rec, "x-bsv-auth-your-nonce") });
    const der = try k.signFor(a, &kk().instance.public, authfetch.AUTH_PROTOCOL, key_id, data);
    return withSig(a, rec, "signature", .{ .bytes = der });
}

/// A request's signature bytes: its signature part's, or its x-bsv-auth-signature header's (hex).
fn sigOf(a: std.mem.Allocator, rec: Value) ![]const u8 {
    if (rec.get("signature")) |sig| return Value.bytesOf(sig.get("signature")).?;
    const h = authHeader(rec, "x-bsv-auth-signature");
    const out = try a.alloc(u8, h.len / 2);
    _ = try std.fmt.hexToBytes(out, h);
    return out;
}

/// The brc104 signature part the brc104 door builds from a request's headers (door.zig
/// brc104Build), and the record it stores.
fn brc104Stored(a: std.mem.Allocator, rec: Value) !Value {
    return (try doorm.brc104Build(a, rec)).ok.record;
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
        try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/.well-known/auth") }, .{ "role", S("anyone") }, .{ "handler", S("kernel.session") } }),
        try row(a, &.{ .{ "kind", S("event") }, .{ "name", S("next/ev") }, .{ "checks", try strs(a, &.{"next.main.pass"}) }, .{ "handler", S("next.main.event") } }),
        // The brc104 door's rows (a row proves what its door proves: a wallet's BRC-104 request).
        try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/b/user") }, .{ "role", S("user") }, .{ "door", S("kernel.brc104") }, .{ "handler", S("next.main.handle") } }),
        try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/b/root") }, .{ "role", S("root") }, .{ "door", S("kernel.brc104") }, .{ "handler", S("next.main.handle") } }),
        try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/b/admin") }, .{ "role", S("next.admin") }, .{ "door", S("kernel.brc104") }, .{ "handler", S("next.main.handle") } }),
        try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/b/refused") }, .{ "role", S("anyone") }, .{ "door", S("kernel.brc104") }, .{ "checks", try strs(a, &.{ "next.main.pass", "next.main.reject" }) }, .{ "handler", S("next.main.handle") } }),
        try row(a, &.{ .{ "kind", S("read") }, .{ "path", S("/b/read/") }, .{ "prefix", T }, .{ "role", S("anyone") }, .{ "door", S("kernel.brc104") }, .{ "handler", S("next.main.read") } }),
        try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/b/kernel/route") }, .{ "role", S("root") }, .{ "door", S("kernel.brc104") }, .{ "handler", S("kernel.route") } }),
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

test "skein next: a signed request (the default door, kernel.full) is admitted, its sender the principal; the handler runs directly and answers" {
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
    // The admitting step: its arrival links the request, its kernel part {door: {principal, scheme,
    // row, checks}} and no `request`; its parent the step before; `row` a link to the row's block,
    // the one its `kernel/route/…` statement links.
    _ = try admRequest(w.store(), a, c.admitted);
    try testing.expect((try w.store().get(a, try admKernel(w.store(), a, c.admitted))).?.get("request") == null);
    try testing.expectEqualSlices(u8, before, Value.cidOf((try settledOf(w.store(), a, c.admitted)).get("parent")).?);
    const d = try admDoor(w.store(), a, c.admitted);
    try testing.expectEqualSlices(u8, &kk().stranger.public, Value.bytesOf(d.get("principal")).?);
    try testing.expectEqualStrings("kernel.full", Value.str(d.get("scheme")).?);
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
    const after = try w.tip();
    const r = try w.check(tampered);
    try testing.expect(r == .refused);
    try testing.expectEqual(@as(i128, 401), r.refused.status);
    try testing.expectEqualSlices(u8, after, try w.tip());
}

/// The session `ours` names (kernel/session/<hex>), as stated.
fn sessionFact(w: *World, ours: []const u8) !?Value {
    const a = w.a();
    var b: [authm.SESSION_NONCE]u8 = undefined;
    try std.base64.standard.Decoder.decode(&b, ours);
    const rows = try w.store().events(a, .{ .name = try logm.sessionFactName(a, &b), .latest = true });
    if (rows.len == 0) return null;
    return try w.store().get(a, rows[0].record);
}

test "session door: the handshake is the instance's step — POST /.well-known/auth: an admitting step, then ONE kernel.session step whose answer is the initialResponse (plain), signed by the instance's wallet over theirs ‖ ours; ours = SHA-384 of the stored request record; kernel/session/<hex> stated" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    const before = w.wallet.signs;
    const rec = try plain(a, "/.well-known/auth", try initialRequestBy(a, kk().admin, "hello-nonce"));
    const c = try w.arrive(rec);
    try testing.expectEqualStrings("finished", c.state);
    // One wallet frame: createSignature (15), asked by the step.
    try testing.expectEqual(before + 1, w.wallet.signs);
    try testing.expectEqualSlices(u8, &.{15}, w.wallet.sent());
    // Two steps: the admitting step and the handler's one (kernel.session, fuel 0).
    try testing.expectEqual(@as(usize, 2), try w.threadFacts(c.thread.?));
    const ans = c.answer.?;
    try testing.expectEqual(@as(i128, 200), ans.status);
    try testing.expectEqualStrings("application/json", ans.type.?);
    try testing.expect(ans.signature == null);
    try testing.expect((try clientOf(w, c.thread.?)).get("signature") == null);
    const j = (try std.json.parseFromSliceLeaky(std.json.Value, a, ans.body, .{})).object;
    try testing.expectEqualStrings("initialResponse", j.get("messageType").?.string);
    try testing.expectEqualStrings(try std.fmt.allocPrint(a, "{x}", .{&kk().instance.public}), j.get("identityKey").?.string);
    const theirs = j.get("yourNonce").?.string;
    try testing.expectEqualStrings("aGVsbG8tbm9uY2U=", theirs);
    // Ours: SHA-384 of the stored request record's dag-cbor bytes (its admitting step's arrival).
    const stored = try admRequest(w.store(), a, c.admitted);
    var want: [48]u8 = undefined;
    std.crypto.hash.sha2.Sha384.hash((try w.store().bytes(a, stored)).?, &want, .{});
    const ours = j.get("initialNonce").?.string;
    var got: [48]u8 = undefined;
    try std.base64.standard.Decoder.decode(&got, ours);
    try testing.expectEqualSlices(u8, &want, &got);
    // The signature: the instance's, toward the client, over theirs ‖ ours, key ID "<theirs> <ours>".
    const sig_items = j.get("signature").?.array.items;
    const der = try a.alloc(u8, sig_items.len);
    for (sig_items, der) |x, *o| o.* = @intCast(x.integer);
    const instance_from_client = bsvz.wallet.proto_wallet.ProtoWallet.init(try bsvz.primitives.ec.PrivateKey.fromBytes(kk().admin.secret));
    try instance_from_client.verifySignature(a, .{ .protocol = .{ .security_level = 2, .name = authfetch.AUTH_PROTOCOL }, .key_id = try std.fmt.allocPrint(a, "{s} {s}", .{ theirs, ours }), .counterparty = .{ .type_ = .other, .public_key = try curve.PublicKey.fromSec1(&kk().instance.public) }, .data = try std.mem.concat(a, u8, &.{ "hello-nonce", &want }), .signature = der });
    // The session, a fact of the instance.
    const f = (try sessionFact(w, ours)).?;
    try testing.expectEqualStrings(ours, Value.str(f.get("nonce")).?);
    try testing.expectEqualSlices(u8, &kk().admin.public, Value.bytesOf(f.get("peer")).?);
    try testing.expectEqualStrings(theirs, Value.str(f.get("peer_nonce")).?);
    // It re-checks from the store alone, plus one key derivation by the instance (forSelf: not an
    // attestation): the answer stored as the step's `client`, the two nonces, the client's key.
    const stored_ans = try clientOf(w, c.thread.?);
    try testing.expectEqualSlices(u8, ans.body, Value.bytesOf(stored_ans.get("body")).?);
    const inst = bsvz.wallet.proto_wallet.ProtoWallet.init(try bsvz.primitives.ec.PrivateKey.fromBytes(kk().instance.secret));
    try inst.verifySignature(a, .{ .protocol = .{ .security_level = 2, .name = authfetch.AUTH_PROTOCOL }, .key_id = try std.fmt.allocPrint(a, "{s} {s}", .{ Value.str(f.get("peer_nonce")).?, Value.str(f.get("nonce")).? }), .counterparty = .{ .type_ = .other, .public_key = try curve.PublicKey.fromSec1(Value.bytesOf(f.get("peer")).?) }, .for_self = true, .data = try std.mem.concat(a, u8, &.{ "hello-nonce", &want }), .signature = der });
}

test "session door: the handshake's refusals — not an initialRequest: 400 ERR_AUTH_MALFORMED / ERR_AUTH_UNSUPPORTED, plain, nothing written, no wallet frame" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    const tip = try w.tip();
    const k = kk().admin;
    const cases = [_]struct { body: []const u8, code: []const u8 }{
        .{ .body = "", .code = "ERR_AUTH_MALFORMED" },
        .{ .body = "{", .code = "ERR_AUTH_MALFORMED" },
        .{ .body = try std.fmt.allocPrint(a, "{{\"version\":\"0.1\",\"messageType\":\"general\",\"identityKey\":\"{x}\",\"initialNonce\":\"AAAA\"}}", .{&k.public}), .code = "ERR_AUTH_UNSUPPORTED" },
        .{ .body = try std.fmt.allocPrint(a, "{{\"version\":\"0.2\",\"messageType\":\"initialRequest\",\"identityKey\":\"{x}\",\"initialNonce\":\"AAAA\"}}", .{&k.public}), .code = "ERR_AUTH_MALFORMED" },
        .{ .body = "{\"version\":\"0.1\",\"messageType\":\"initialRequest\",\"identityKey\":\"04\",\"initialNonce\":\"AAAA\"}", .code = "ERR_AUTH_MALFORMED" },
        .{ .body = try std.fmt.allocPrint(a, "{{\"version\":\"0.1\",\"messageType\":\"initialRequest\",\"identityKey\":\"{x}\",\"initialNonce\":\"not base64!\"}}", .{&k.public}), .code = "ERR_AUTH_MALFORMED" },
    };
    for (cases) |cs| {
        const r = try w.check(try plain(a, "/.well-known/auth", cs.body));
        try testing.expect(r == .refused);
        try testing.expectEqual(@as(i128, 400), r.refused.status);
        try testing.expectEqualStrings(cs.code, r.refused.code.?);
    }
    try testing.expectEqualSlices(u8, tip, try w.tip());
    try testing.expectEqual(@as(usize, 0), w.wallet.calls);
    try testing.expectEqual(@as(usize, 0), w.signs.items.len);
}

test "session door: the same handshake again is the same thread — no step, the same answer byte for byte, one session" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    const rec = try plain(a, "/.well-known/auth", try initialRequestBy(a, kk().stranger, "again"));
    const first = try w.arrive(rec);
    const tip = try w.tip();
    const n_signs = w.wallet.signs;
    const r = try w.check(rec);
    try testing.expect(r == .thread);
    try testing.expectEqualSlices(u8, first.thread.?, r.thread);
    const again = try w.answerOf(first.thread.?);
    try testing.expectEqualSlices(u8, first.answer.?.body, again.answer.?.body);
    try testing.expectEqualSlices(u8, tip, try w.tip());
    try testing.expectEqual(n_signs, w.wallet.signs);
    try testing.expectEqual(@as(usize, 1), try sessionCount(w));
}

test "session door: a brc104 request is admitted only on a session of this instance — a made-up yourNonce, or another key's session: 401 ERR_SESSION, plain, no wallet asked; on its own session: admitted" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    const mine = try w.sid(kk().admin, "admin-session");
    const theirs = try w.sid(kk().stranger, "stranger-session");
    const tip = try w.tip();
    // A yourNonce no handshake made (not even 48 bytes), and one of 48 bytes no handshake made.
    for ([_][]const u8{ "made-up-nonce", "QUFB" ** 16 }) |your| {
        const r = try w.check(try brc104By(a, kk().admin, "/b/admin", your, true));
        try testing.expect(r == .refused and r.refused.status == 401);
        try testing.expectEqualStrings("ERR_SESSION", r.refused.code.?);
    }
    // Another key's session.
    const other = try w.check(try brc104By(a, kk().admin, "/b/admin", theirs, true));
    try testing.expect(other == .refused and other.refused.status == 401);
    try testing.expectEqualStrings("ERR_SESSION", other.refused.code.?);
    try testing.expectEqual(@as(usize, 0), w.wallet.calls);
    try testing.expectEqualSlices(u8, tip, try w.tip());
    // Its own session: the signer derives the sender's key, the kernel checks the signature.
    const c = try w.arrive(try brc104By(a, kk().admin, "/b/admin", mine, true));
    try testing.expectEqualStrings("finished", c.state);
    const ed = try admDoor(w.store(), a, c.admitted);
    try testing.expectEqualStrings("kernel.brc104", Value.str(ed.get("scheme")).?);
    try testing.expectEqualSlices(u8, &kk().admin.public, Value.bytesOf(ed.get("principal")).?);
    try testing.expectEqual(@as(usize, 1), w.wallet.calls); // getPublicKey only
    try testing.expectEqualSlices(u8, &.{8}, w.wallet.sent());
    // A signature that does not verify, on the session: 401 ERR_AUTH_FAILED.
    const tip2 = try w.tip();
    const r2 = try w.check(try brc104By(a, kk().admin, "/b/admin", try w.sid(kk().admin, "admin-session-3"), false));
    try testing.expect(r2 == .refused and r2.refused.status == 401);
    try testing.expectEqualStrings("ERR_AUTH_FAILED", r2.refused.code.?);
    _ = tip2;
}

/// plan-ka-brc104: the `client` of thread t's ending step (its newest), read as the host reads it.
fn clientOf(w: *World, t: []const u8) !Value {
    const a = w.a();
    const l = (try scheduler.Runtime.lastStepIn(a, w.store(), t)).?;
    return (try w.store().get(a, Value.cidOf(l.settled.get("client")).?)).?;
}

test "plan-ka-brc104 3, 3.1 (session door): the ending step of a brc104 request's thread asks the host's signer once with exactly {peer, peer_nonce, request_id, status, headers, body} — peer_nonce the client's initialNonce from the session fact — and its `client` carries the part {scheme, version, identityKey, nonce, yourNonce, requestId, signature}" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    const your = try w.sid(kk().admin, "server-nonce");
    const rec = try brc104By(a, kk().admin, "/b/admin", your, true);
    const c = try w.arrive(rec);
    try testing.expectEqualStrings("finished", c.state);
    try testing.expectEqual(@as(usize, 1), w.signs.items.len);
    const in = try cbor.decode(a, w.signs.items[0]);
    try testing.expectEqual(@as(usize, 6), in.map.len);
    const sig = (try brc104Stored(a, rec)).get("signature").?;
    try testing.expectEqualSlices(u8, &kk().admin.public, Value.bytesOf(in.get("peer")).?);
    try testing.expectEqualStrings("c2VydmVyLW5vbmNl", Value.str(in.get("peer_nonce")).?); // base64 "server-nonce"
    try testing.expectEqualStrings(Value.str(sig.get("requestId")).?, Value.str(in.get("request_id")).?);
    const ans = c.answer.?;
    try testing.expectEqual(ans.status, Value.intOf(in.get("status")).?);
    try testing.expectEqualSlices(u8, ans.body, Value.bytesOf(in.get("body")).?);
    try testing.expect(in.get("headers").? == .map);
    const part = (try clientOf(w, c.thread.?)).get("signature").?;
    try testing.expectEqual(@as(usize, 7), part.map.len);
    try testing.expectEqualStrings("brc104", Value.str(part.get("scheme")).?);
    try testing.expectEqualStrings("0.1", Value.str(part.get("version")).?);
    try testing.expectEqualSlices(u8, &kk().instance.public, Value.bytesOf(part.get("identityKey")).?);
    try testing.expectEqualStrings("n1", Value.str(part.get("nonce")).?);
    try testing.expectEqualStrings("c2VydmVyLW5vbmNl", Value.str(part.get("yourNonce")).?);
    try testing.expectEqualStrings(Value.str(sig.get("requestId")).?, Value.str(part.get("requestId")).?);
    try testing.expectEqualStrings("sig", Value.bytesOf(part.get("signature")).?);
}

test "plan-ka-brc104 7.3-2: no signer call for an unsigned or a `signed` request; their ending steps' `client` has no signature" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    const u = try w.arrive(try plain(a, "/proven", "u"));
    try testing.expect((try clientOf(w, u.thread.?)).get("signature") == null);
    const sd = try w.arrive(try signedBy(a, kk().admin, "/admin", "", "s1"));
    try testing.expectEqualStrings("finished", sd.state);
    try testing.expect((try clientOf(w, sd.thread.?)).get("signature") == null);
    try testing.expectEqual(@as(usize, 0), w.signs.items.len);
}

test "session door 7.3-7, 7.3-8: every answer with no commit to a brc104 request is plain — no session, a bad signature, a role, no row, a check's refusal, a replay, a kernel op's refusal, a read row's answer: no signature part, the signer never asked" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    const h = w.host();
    const your = try w.sid(kk().admin, "refusals");
    const stranger = try w.sid(kk().stranger, "refusals");
    const cases = [_]struct { rec: Value, status: i128 }{
        .{ .rec = try brc104By(a, kk().admin, "/b/admin", "no-such-session", true), .status = 401 },
        .{ .rec = try brc104By(a, kk().admin, "/b/admin", your, false), .status = 401 },
        .{ .rec = try brc104By(a, kk().stranger, "/b/admin", stranger, true), .status = 403 },
        .{ .rec = try brc104By(a, kk().stranger, "/b/root", stranger, true), .status = 403 },
        .{ .rec = try brc104By(a, kk().admin, "/b/nowhere", your, true), .status = 404 },
        .{ .rec = try brc104By(a, kk().admin, "/b/refused", your, true), .status = 418 },
        .{ .rec = try brc104By(a, kk().root, "/b/kernel/route", try w.sid(kk().root, "refusals"), true), .status = 400 },
    };
    for (cases) |cs| {
        const p = try h.pass(try w.arrival(cs.rec, 0));
        if (p.out != .response) std.debug.print("not a response: {s}\n", .{@tagName(p.out)});
        try testing.expect(p.out == .response);
        try testing.expectEqual(cs.status, p.out.response.status);
        try testing.expect(p.out.response.signature == null);
    }
    // A replay: the admitted request again.
    const good = try brc104By(a, kk().admin, "/b/admin", your, true);
    _ = try w.arrive(good);
    try testing.expectEqual(@as(usize, 1), w.signs.items.len); // its ending step's
    const copy = try h.pass(try w.arrival(good, 0));
    try testing.expect(copy.out == .response and copy.out.response.status == 409);
    try testing.expect(copy.out.response.signature == null);
    // A read row's answer to a brc104 request: as the read stated it, plain.
    const rd = try h.pass(try w.arrival(try brc104By(a, kk().admin, "/b/read/x", your, true), 0));
    try testing.expect(rd.out == .response and rd.out.response.status == 200);
    try testing.expect(rd.out.response.signature == null);
    try testing.expectEqual(@as(usize, 1), w.signs.items.len);
}

test "plan-ka-brc104 C-2 (a), D-6: the signer cannot sign (its failure) — the step lands, the thread ends, its `client` has no signature part; nothing refused" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    const your = try w.sid(kk().admin, "server-nonce");
    w.sign_fail = "the host's signer failed";
    const c = try w.arrive(try brc104By(a, kk().admin, "/b/admin", your, true));
    try testing.expectEqualStrings("finished", c.state);
    try testing.expectEqual(@as(usize, 1), w.signs.items.len);
    try testing.expect((try clientOf(w, c.thread.?)).get("signature") == null);
}

fn expectAuthFailed(r: Checked) !void {
    try testing.expect(r == .refused);
    try testing.expectEqual(@as(i128, 401), r.refused.status);
    try testing.expectEqualStrings("ERR_AUTH_FAILED", r.refused.code.?);
}

test "item 98: the kernel checks a brc104 signature itself — a wallet that would answer \"valid\" is never asked; a bad signature is 401" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    w.wallet.yes_to_verify = true;
    const na = try w.sid(kk().admin, "nonce-a");
    const nb = try w.sid(kk().admin, "nonce-b");
    const nc = try w.sid(kk().admin, "nonce-c");
    const tip = try w.tip();
    // The sender's own child key, over other bytes.
    try expectAuthFailed(try w.check(try brc104By(a, kk().admin, "/b/admin", na, false)));
    // The right bytes, signed by another key's child: the record names admin, the stranger signed.
    try expectAuthFailed(try w.check(try brc104Signed(a, try brc104By(a, kk().admin, "/b/admin", nb, true), kk().stranger)));
    try testing.expectEqualSlices(u8, tip, try w.tip());
    // The wallet was asked for the sender's key, and nothing else.
    try testing.expectEqualSlices(u8, &.{ 8, 8 }, w.wallet.sent());
    // Signed as the client signs: admitted.
    const c = try w.arrive(try brc104By(a, kk().admin, "/b/admin", nc, true));
    try testing.expectEqualStrings("finished", c.state);
    try testing.expectEqualSlices(u8, &.{ 8, 8, 8 }, w.wallet.sent());
}

test "item 98: the one frame the kernel sends for a brc104 request is getPublicKey for the sender's child key (forSelf false); verifySignature is never sent" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    const your = try w.sid(kk().admin, "server-nonce");
    _ = try w.arrive(try brc104By(a, kk().admin, "/b/admin", your, true));
    const want = try brc100.encode(a, brc100.derivePublicKey(.{ .security_level = 2, .name = authfetch.AUTH_PROTOCOL }, try std.fmt.allocPrint(a, "client-nonce {s}", .{your}), .{ .type_ = .other, .public_key = try curve.PublicKey.fromSec1(&kk().admin.public) }, false));
    try testing.expectEqualSlices(u8, want, w.wallet.last[0..w.wallet.last_len]);
    // 8, an empty originator, identityKey false, level 2, the protocol (22 bytes) …
    try testing.expectEqualSlices(u8, &.{ 8, 0, 0, 2, 22 }, want[0..5]);
    // … the client's key, privileged false, no reason, forSelf false, seekPermission false.
    try testing.expectEqualSlices(u8, &(kk().admin.public ++ [_]u8{ 0, 0xff, 0, 0 }), want[want.len - 37 ..]);
    // Refused, admitted at a base, signed by another: getPublicKey every time, nothing else.
    const x = try w.sid(kk().admin, "server-nonce-x");
    const y = try w.sid(kk().admin, "server-nonce-y");
    const z = try w.sid(kk().stranger, "server-nonce-z");
    try expectAuthFailed(try w.check(try brc104By(a, kk().admin, "/b/admin", x, false)));
    _ = try w.arriveAt(try brc104By(a, kk().admin, "/@t/b/admin", y, true), 3);
    _ = try w.arrive(try brc104By(a, kk().stranger, "/b/user", z, true));
    try testing.expectEqualSlices(u8, &.{ 8, 8, 8, 8 }, w.wallet.sent());
}

test "item 98: a brc104 signature is read as strict DER, the default door's rule — excess zero padding or a trailing byte is 401, though a BER reader takes them" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    const good = try brc104By(a, kk().admin, "/b/admin", try w.sid(kk().admin, "server-nonce"), true);
    const der = try sigOf(a, good);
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
    const ed = try admDoor(w.store(), a, c.admitted);
    const d = ed;
    try testing.expect(d.get("principal") == null);
    try testing.expectEqualStrings("next.main.pass", Value.str(d.get("checks").?.array[0]).?);
    // N6: a check passing {principal: <a key>} on an unsigned row: opaque data — the handler gets no
    // sender, the door names no principal; the pass data is the handler's `passed`.
    const v = try w.arrive(try plain(a, "/vouched", "x"));
    try testing.expectEqualStrings("finished", v.state);
    try testing.expect((try bodyOf(a, v.answer)).get("caller") == null);
    const vd = (try admDoor(w.store(), a, v.admitted));
    try testing.expect(vd.get("principal") == null);
    try testing.expectEqual(@as(usize, 33), Value.bytesOf(vd.get("passed").?.array[0].get("principal")).?.len);
    // A signed request at that row: the sender is the door's, whatever the check passed.
    const sv = try w.arrive(try signedBy(a, kk().stranger, "/vouched", "x", "n6"));
    try testing.expectEqualSlices(u8, &kk().stranger.public, Value.bytesOf((try bodyOf(a, sv.answer)).get("caller")).?);
    try testing.expectEqualSlices(u8, &kk().stranger.public, Value.bytesOf((try admDoor(w.store(), a, sv.admitted)).get("principal")).?);
    // An unsigned request at a row needing a sender: 401.
    const r = try w.check(try plain(a, "/user", ""));
    try testing.expect(r == .refused and r.refused.status == 401);
}

test "skein next (K2-3): the host names where the route starts — brc104 over /@t/b/admin with base 3 matches /b/admin and verifies over the signed path; base 0 finds no row; a bad base is invalid; door.base recorded" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    const signed_at = try brc104By(a, kk().admin, "/@t/b/admin", try w.sid(kk().admin, "server-nonce"), true);
    const c = try w.arriveAt(signed_at, 3);
    try testing.expectEqualStrings("finished", c.state);
    // The handler sees the route.
    try testing.expectEqualStrings("/b/admin", Value.str((try bodyOf(a, c.answer)).get("path")).?);
    const ed = try admDoor(w.store(), a, c.admitted);
    try testing.expectEqualStrings("/b/admin", Value.str((try w.store().get(a, Value.cidOf(ed.get("row")).?)).?.get("path")).?);
    try testing.expectEqual(@as(i128, 3), Value.intOf(ed.get("base")).?);
    // The record keeps the path as signed.
    try testing.expectEqualStrings("/@t/b/admin", Value.str((try w.store().get(a, try admRequest(w.store(), a, c.admitted))).?.get("payload").?.get("path")).?);
    // The signature is over the signed path: a request whose payload path differs does not verify.
    const bad = try w.check(try withSig(a, try brc104By(a, kk().admin, "/b/admin", try w.sid(kk().admin, "server-nonce"), true), "signature", .{ .bytes = try sigOf(a, signed_at) }));
    try testing.expect(bad == .refused and bad.refused.status == 401);
    // Base 0 over /@t/admin: the route is the whole path — no row (the kernel strips nothing).
    const whole = try w.check(try plain(a, "/@t/admin", ""));
    try testing.expect(whole == .refused and whole.refused.status == 404);
    // A bad base is the host's defect: inside a segment, or past the end.
    const tip = try w.tip();
    try testing.expect((try w.checkAt(try brc104By(a, kk().admin, "/@t/b/admin", try w.sid(kk().admin, "server-nonce"), true), 2)) == .invalid);
    try testing.expect((try w.checkAt(try brc104By(a, kk().admin, "/@t/b/admin", try w.sid(kk().admin, "server-nonce"), true), 12)) == .invalid);
    try testing.expectEqualSlices(u8, tip, try w.tip());
    // Base 0, the bare route: matches; door.base omitted.
    const b0 = try w.arrive(try brc104By(a, kk().admin, "/b/admin", try w.sid(kk().admin, "server-nonce"), true));
    try testing.expect((try admDoor(w.store(), a, b0.admitted)).get("base") == null);
    // The whole path as the base (`/@t` and nothing after): the route "/".
    try testing.expect((try w.checkAt(try plain(a, "/@t", "x"), 3)) == .refused); // no row "/" here: 404, not invalid
    // A content-proven request follows the same rule; its check sees the route.
    const p = try w.arriveAt(try plain(a, "/@anything/proven", "x"), 10);
    try testing.expectEqualStrings("/proven", Value.str((try bodyOf(a, p.answer)).get("path")).?);
}

// ---------------------------------------------------------------- refusals, roles

test "skein next: a refusal writes nothing — no step, no block the check put" {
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

test "the kernel's own refusal is answered with the body the kernel renders — {\"status\":\"error\",\"code\",\"description\"}, JSON, no code when it has none" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    const out = (try scheduler.enterOutValue(a, (try w.host().pass(try w.arrival(try plain(a, "/nowhere", "x"), 0))).out)).?;
    const resp = out.get("response").?;
    try testing.expectEqual(@as(i128, 404), Value.intOf(resp.get("status")).?);
    try testing.expectEqualStrings("application/json", Value.str(resp.get("type")).?);
    try testing.expectEqual(@as(usize, 0), resp.get("headers").?.map.len);
    const body = Value.bytesOf(resp.get("body")).?;
    try testing.expectEqualStrings("{\"status\":\"error\",\"code\":\"ERR_NOT_FOUND\",\"description\":\"no row for this path\"}", body);
    const quoted = try (scheduler.Refusal{ .status = 404, .reason = "no \"row\"\n" }).response(a);
    try testing.expectEqualStrings("{\"status\":\"error\",\"description\":\"no \\\"row\\\"\\n\"}", quoted.body);
}

/// The start rows and the rows whose checks answer the request themselves (test/call/next.zig:
/// answers, answersno, untilspent, badanswer, oldrefuse), one of them at the brc104 door.
fn answerRows(a: std.mem.Allocator) ![]const Value {
    var rs = std.array_list.Managed(Value).init(a);
    try rs.appendSlice(try startRows(a));
    for ([_][2][]const u8{ .{ "/answers", "next.main.answers" }, .{ "/answersno", "next.main.answersno" }, .{ "/untilspent", "next.main.untilspent" }, .{ "/badanswer", "next.main.badanswer" }, .{ "/oldrefuse", "next.main.oldrefuse" } }) |x|
        try rs.append(try row(a, &.{ .{ "kind", S("request") }, .{ "path", S(x[0]) }, .{ "role", S("anyone") }, .{ "checks", try strs(a, &.{ "next.main.pass", x[1] }) }, .{ "handler", S("next.main.handle") } }));
    try rs.append(try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/b/answers") }, .{ "role", S("anyone") }, .{ "door", S("kernel.brc104") }, .{ "checks", try strs(a, &.{ "next.main.pass", "next.main.answers" }) }, .{ "handler", S("next.main.handle") } }));
    return rs.items;
}

fn answerWorld() !*World {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    return World.init(testing.allocator, try answerRows(arena.allocator()), true);
}

/// The call's answer to `rec`, as the kernel gives it to the host ({response: …}).
fn responseOf(w: *World, rec: Value) !Value {
    const a = w.a();
    const out = (try scheduler.enterOutValue(a, (try w.host().pass(try w.arrival(rec, 0))).out)).?;
    if (out.get("response") == null) std.debug.print("not a response: {any}\n", .{out});
    return out.get("response").?;
}

test "check response: a check answers the request itself — 200, its own type, header and JSON body, answered exactly as given, nothing added (no signature part), nothing written" {
    const w = try answerWorld();
    defer w.deinit();
    const a = w.a();
    const tip = try w.tip();
    const blocks = w.mem.blocks.count();
    const resp = try responseOf(w, try plain(a, "/answers", "x"));
    try testing.expectEqual(@as(usize, 4), resp.map.len); // status, type, headers, body: nothing more
    try testing.expectEqual(@as(i128, 200), Value.intOf(resp.get("status")).?);
    try testing.expectEqualStrings("application/json", Value.str(resp.get("type")).?);
    try testing.expectEqual(@as(usize, 1), resp.get("headers").?.map.len);
    try testing.expectEqualStrings("1", Value.str(resp.get("headers").?.get("x-check")).?);
    try testing.expectEqualStrings("{\"outputs\":[]}", Value.bytesOf(resp.get("body")).?);
    try testing.expect(resp.get("signature") == null);
    try testing.expectEqualSlices(u8, tip, try w.tip());
    try testing.expectEqual(blocks, w.mem.blocks.count());
    // Its own error shape: as given, no header, no refusal the kernel rendered.
    const no = try w.check(try plain(a, "/answersno", "x"));
    try testing.expect(no == .read);
    try testing.expectEqual(@as(i128, 402), no.read.answer.status);
    try testing.expectEqualStrings("text/plain", no.read.answer.type.?);
    try testing.expect(no.read.answer.headers == null);
    try testing.expectEqualStrings("pay first", no.read.answer.body);
    try testing.expectEqualSlices(u8, tip, try w.tip());
    try testing.expectEqual(blocks, w.mem.blocks.count());
}

test "check response: the same on a kernel.brc104 row — answered as given and plain (no signature part, the signer never asked), nothing written, the signed request not admitted (no once-only fact)" {
    const w = try answerWorld();
    defer w.deinit();
    const a = w.a();
    const your = try w.sid(kk().admin, "answers");
    const tip = try w.tip();
    const asked = w.signs.items.len;
    const rec = try brc104By(a, kk().admin, "/b/answers", your, true);
    const resp = try responseOf(w, rec);
    try testing.expectEqual(@as(i128, 200), Value.intOf(resp.get("status")).?);
    try testing.expectEqualStrings("{\"outputs\":[]}", Value.bytesOf(resp.get("body")).?);
    try testing.expectEqualStrings("1", Value.str(resp.get("headers").?.get("x-check")).?);
    try testing.expect(resp.get("signature") == null);
    try testing.expectEqual(asked, w.signs.items.len);
    try testing.expectEqualSlices(u8, tip, try w.tip());
    // Nothing was admitted: the same signed request again meets the check again (no 409 replay).
    const again = try responseOf(w, rec);
    try testing.expectEqual(@as(i128, 200), Value.intOf(again.get("status")).?);
    try testing.expectEqualSlices(u8, tip, try w.tip());
}

test "check response: the identical request sent again after a check's response runs the check again — no thread is found, the second answer is the check's again; once the state it reads changes, the same request is admitted" {
    const w = try answerWorld();
    defer w.deinit();
    const a = w.a();
    const rec = try plain(a, "/untilspent", "same");
    for (0..2) |_| {
        const c = try w.check(rec);
        try testing.expect(c == .read);
        try testing.expectEqual(@as(i128, 200), c.read.answer.status);
        try testing.expectEqualStrings("not yet", c.read.answer.body);
    }
    _ = try w.arrive(try plain(a, "/spend", "s")); // its handler writes next/spent/v
    const c = try w.enter(try w.arrival(rec, 0));
    try testing.expect(c == .ready);
}

test "check response: a response that is no answer (no status) is the check's fault, 500 ERR_CHECK; {refuse} is no check answer any more (500 ERR_CHECK); nothing written" {
    const w = try answerWorld();
    defer w.deinit();
    const a = w.a();
    const tip = try w.tip();
    try expectCheckFault(try w.check(try plain(a, "/badanswer", "x")), "check next.main.badanswer: response is not {status, type?, headers?, body}");
    try expectCheckFault(try w.check(try plain(a, "/oldrefuse", "x")), "check next.main.oldrefuse answered neither response nor pass");
    try testing.expectEqualSlices(u8, tip, try w.tip());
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

// ---------------------------------------------------------------- the admitting call and its write

test "design 2b-2: the admitting step names no head; a commit between a check and its write does not send it back — its admitting step lands after the one between (what the check read is the host's to note and the store's to read again: gohost/pool oneguard_test.go)" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    const p = try w.arrival(try plain(a, "/proven", "p"), 0);
    const cp = try w.enter(p);
    try testing.expect(cp == .ready);
    try testing.expect(cp.ready.step().get("head") == null);
    try testing.expect((try cp.ready.kernel(a)).get("head") == null);
    try testing.expect((try cp.ready.kernel(a)).get("snapshot") == null);
    const between = try w.arrive(try plain(a, "/proven", "between"));
    const o = try w.commit(cp.ready);
    try testing.expect(o == .committed);
    // Landed after the one between (and its handler's step): at a later tick.
    try testing.expect((try settledOf(w.store(), a, o.committed.admitted)).get("tick").?.int > (try settledOf(w.store(), a, between.admitted)).get("tick").?.int);
}

test "N5: what each check of a row passes reaches the handler's `passed` in row order (null for a check passing null), in the admitting step and in the door the same; a refusal after a pass passes nothing on" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    const want = [_]?[]const u8{ "a", null, "b" };
    const c = try w.check(try plain(a, "/passed", "x"));
    try testing.expect(c == .ready);
    const rp = (try c.ready.door(a)).get("passed").?.array;
    try testing.expectEqual(@as(usize, 3), rp.len);
    const o = try w.commit(c.ready);
    try testing.expect(o == .committed);
    const door = (try admDoor(w.store(), a, o.committed.admitted));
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

test "skein next: a read row answers from the admitting call; nothing is written" {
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
    const c = try w.enter(try pingArrival(w, "next/ev", "chain", "chain/tip"));
    try testing.expect(c == .ready);
    const o = try w.commit(c.ready);
    try testing.expect(o == .committed);
    // The admitting step: its thread's opening names the firing — the route and the event
    // (kernel-app stage 1).
    const e = (try w.store().get(a, Value.cidOf((try settledOf(w.store(), a, o.committed.admitted)).get("thread")).?)).?.get("arrival").?.get("firing").?;
    try testing.expectEqualStrings("next/ev", Value.str(e.get("name")).?);
    // The handler wrote the firing's record (dag-cbor) to next/event/v: the package the firing names,
    // its record read by its link (plan-ka-step-contract: the stored package links the record, `cid`,
    // and does not keep it inline as well).
    const kept = (try w.store().get(a, Value.cidOf(e.get("value")).?)).?;
    try testing.expect(kept.get("record") == null);
    const pkg = try cbor.decode(a, (try w.fileAt("next/event/v")).?);
    try testing.expectEqual(@as(i128, 7), pkg.get("record").?.get("height").?.int);
    try testing.expectEqualSlices(u8, (try w.store().bytes(a, Value.cidOf(kept.get("cid")).?)).?, try cbor.encode(a, pkg.get("record").?));
    for (kept.map) |x| try testing.expectEqualSlices(u8, try cbor.encode(a, x.value), try cbor.encode(a, pkg.get(x.key).?));
    // An event with no row: refused, nothing written.
    try testing.expect((try w.enter(try pingArrival(w, "other", "chain", "chain/tip"))) == .refused);
}

// ---------------------------------------------------------------- replay

test "skein next: an identical signed request is refused (kernel/unique) in the admitting call; one passed before the first was written is refused at its write by the same fact, and its call again answers 409 ERR_REPLAYED (D-5), nothing written" {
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
    try testing.expectEqual(@as(usize, 1), w.mem.reruns);
    try testing.expect(late == .refused);
    try testing.expectEqual(@as(i128, 409), late.refused.status);
    try testing.expectEqualStrings("ERR_REPLAYED", late.refused.code.?);
    try testing.expectEqualSlices(u8, tip, try w.tip());
}

test "kernel-app stage 1: the same unsigned request twice is one thread — the second copy, passed after the first was written, answers {thread} before its checks run, nothing written; a copy passed before the first was written is refused at its write and its call again answers {thread} (D-18: one rerun), nothing written; both are answered from the one thread" {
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
    // After: the admitting call names the thread; no check runs (nothing of it is in the answer), nothing is written.
    const again = try w.check(rec);
    try testing.expect(again == .thread);
    try testing.expectEqualSlices(u8, t, again.thread);
    // Before: the pass made before the first was written — its write refused (a read changed), the
    // call again names the thread, nothing written.
    const late = try w.commit(early.ready);
    try testing.expectEqual(@as(usize, 1), w.mem.reruns);
    try testing.expect(late == .thread);
    try testing.expectEqualSlices(u8, t, late.thread);
    try testing.expectEqualSlices(u8, tip, try w.tip());
    try testing.expectEqual(blocks, w.mem.blocks.count());
    // One thread, one answer for both.
    const ans = try w.answerOf(t);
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
}

test "kernel-app stage 1: a request's thread ID does not move when other steps land first — the same request on two kernels, one where other requests landed before it (another tick), is the same thread; the image's thread names the image record" {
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
    try testing.expect((try stepRows(w.store(), a, cw.thread.?))[0].version.tick != (try stepRows(v.store(), a, cv.thread.?))[0].version.tick);
    try testing.expectEqualSlices(u8, cw.thread.?, cv.thread.?);
    // The image's thread (the first step's): {kind, arrival: {image: <the image record>}}.
    const gt = (try threadAt(w.store(), a, 1)).?;
    const go = (try w.store().get(a, gt)).?;
    try testing.expectEqual(@as(usize, 2), go.map.len);
    try testing.expect(logm.isGenesis(try w.store().get(a, Value.cidOf(go.get("arrival").?.get("image")).?)));
}

/// The lines saying a write was refused (a condition lost: what it or its check read changed).
fn lostLines(w: *World) usize {
    var n: usize = 0;
    for (w.lines.items) |l| if (std.mem.indexOf(u8, l, "condition of the write lost") != null) {
        n += 1;
    };
    return n;
}

test "plan-host-events 11: a request admitted and handled only after a restart (its handler's due call cut off) — the next writer's due call runs its handler in an ordinary write" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    _ = try w.arrive(try plain(a, "/passed", "raw"));
    const c = try w.enter(try w.arrival(try plain(a, "/passed", "cut"), 0));
    w.mem.refuse_processing = error.Disk;
    const o = try w.commit(c.ready);
    try testing.expect(o == .committed and o.committed.due_failed != null);
    // The admitting step landed: its handler's due call is due.
    try testing.expect(try dueNow(a, w.store()));
    const commits = w.mem.commits;
    {
        var k = try Kern.writer(w.run, w);
        defer k.close();
        try runDue(k.host(), 0);
        try testing.expect(!(try dueNow(a, k.store())));
    }
    try testing.expect(w.mem.commits > commits);
}

// ---------------------------------------------------------------- kernel operations, claim

test "skein next: kernel operations return data — done, or refused in the admitting call with the reason, nothing written" {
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
    // Refused in the admitting call with the reason (400 ERR_KERNEL_OP): no step, nothing done (K2-2).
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

test "fuel stage: the genesis declares the kernel's fuel compiler; root re-declares it (kernel.fuel), stated only when it changes; a body without bytes refused in the admitting call; a fuel row not gated by root is no row" {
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
    // A body whose compiler is not bytes: refused in the admitting call, nothing written.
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

test "skein next (K2-2): a kernel operation refused on the state at its step — nothing written; objects whose root is nowhere refused in the admitting call, nothing stored" {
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
    // A second claim after the first landed: refused in the admitting call with the reason (400 ERR_KERNEL_OP).
    // (Two claims checked together: the second's commit loses its read of the grants — the host's
    // and the store's, gohost/pool oneguard_test.go.)
    const ar2 = try w.arrival(try signedBy(a, kk().admin, "/claim2", "", "cc2"), 0);
    try testing.expect((try w.enter(ar2)) == .ready);
    _ = try w.arrive(try signedBy(a, kk().stranger, "/claim", "", "cc1"));
    const o = try w.enter(ar2);
    try testing.expect(o == .refused);
    try testing.expectEqual(@as(i128, 400), o.refused.status);
    try testing.expectEqualStrings("ERR_KERNEL_OP", o.refused.code.?);
    try testing.expect(std.mem.indexOf(u8, o.refused.reason, "root is held") != null);
    try testing.expect(!try grants.holds(a, w.store(), null, grants.ROOT, &kk().admin.public));
    // objects with a root neither among its records nor in the store: refused in the admitting call, its records NOT stored.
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

test "plan-ka-onestep 9: two claims admitted at one state — the claim step decides: one root, one kernel/claim; the other ends done with the admitting call's refusal (400 ERR_KERNEL_OP), stating nothing" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const al = arena.allocator();
    var rs = std.array_list.Managed(Value).init(al);
    try rs.appendSlice(try startRows(al));
    try rs.append(try row(al, &.{ .{ "kind", S("request") }, .{ "path", S("/claim") }, .{ "role", S("user") }, .{ "handler", S("kernel.claim") } }));
    const w = try World.init(testing.allocator, rs.items, false);
    defer w.deinit();
    const a = w.a();
    // Both checked at one state (no root), both admitted: the admitting call's verdict promises nothing.
    const rx = try w.enter(try w.arrival(try signedBy(a, kk().stranger, "/claim", "", "rc1"), 0));
    const ry = try w.enter(try w.arrival(try signedBy(a, kk().admin, "/claim", "", "rc2"), 0));
    try testing.expect(rx == .ready and ry == .ready);
    const cx = try w.writeOnly(rx.ready);
    const cy = try w.writeOnly(ry.ready);
    try testing.expect(cx == .committed and cy == .committed);
    const tx = cx.committed.thread.?;
    const ty = cy.committed.thread.?;
    // Each thread's one step, in turn: the first grants root; the second reads root held.
    const mark = try w.mark();
    _ = try w.due(tx, DUE_AT);
    const between = try w.mark();
    _ = try w.due(ty, DUE_AT);
    const x = try w.answerOf(tx);
    const y = try w.answerOf(ty);
    try testing.expectEqualStrings("finished", x.state);
    try testing.expectEqual(@as(i128, 200), x.answer.?.status);
    try testing.expectEqualSlices(u8, &kk().stranger.public, Value.bytesOf((try bodyOf(a, x.answer)).get("done").?.get("root")).?);
    // The second: done (finished, not errored), with the refusal the admitting call gives — its status, code and
    // reason, as the host answers a refusal.
    try testing.expectEqualStrings("finished", y.state);
    try testing.expectEqual(@as(i128, 400), y.answer.?.status);
    try testing.expectEqualStrings("application/json", y.answer.?.type.?);
    try testing.expectEqualStrings("{\"status\":\"error\",\"code\":\"ERR_KERNEL_OP\",\"description\":\"root is held already: this instance is claimed\"}", y.answer.?.body);
    // One root grant, one `kernel/claim`, the first claimant's; the second's step stated nothing.
    try testing.expectEqual(@as(usize, 1), (try w.store().events(a, .{ .name = try logm.grantFactsOf(a, grants.ROOT), .prefix = true })).len);
    try testing.expectEqual(@as(usize, 1), (try factsNamed(w, logm.CLAIM_FACT)).len);
    try testing.expect(try grants.holds(a, w.store(), null, grants.ROOT, &kk().stranger.public));
    try testing.expect(!try grants.holds(a, w.store(), null, grants.ROOT, &kk().admin.public));
    // The second step's write: its own step only (`kernel/thread/<T>` at place 0, the step fact) —
    // no statement of its own.
    _ = mark;
    for (try w.stated(between)) |r| try testing.expect(r.version.i == 0 and (std.mem.startsWith(u8, r.name, logm.THREAD_FACTS) or std.mem.eql(u8, r.name, logm.STEP_FACT)));
}

test "plan-ka-onestep 9: objects admitted together with no main — the first step sets main; the second reads main there and moves nothing (its root check passes over the state it reads)" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const al = arena.allocator();
    var rs = std.array_list.Managed(Value).init(al);
    try rs.appendSlice(try startRows(al));
    try rs.append(try row(al, &.{ .{ "kind", S("request") }, .{ "path", S("/kernel/objects") }, .{ "role", S("root") }, .{ "handler", S("kernel.objects") } }));
    const w = try World.init(testing.allocator, rs.items, true);
    defer w.deinit();
    const a = w.a();
    try testing.expect((try w.head("main")) == null);
    var bodies: [2][]const u8 = undefined;
    var roots: [2][]const u8 = undefined;
    for (&bodies, &roots, 0..) |*b, *r, i| {
        const blk = try cbor.block(a, cbor.int(@as(i64, @intCast(i))));
        var rec = cbor.MapBuilder.init(a);
        try rec.put("cid", cbor.cidv(blk.cid));
        try rec.put("bytes", .{ .bytes = blk.bytes });
        var ob = cbor.MapBuilder.init(a);
        try ob.put("records", .{ .array = try a.dupe(Value, &.{rec.value()}) });
        try ob.put("root", cbor.cidv(blk.cid));
        b.* = try cbor.encode(a, ob.value());
        r.* = blk.cid;
    }
    const r1 = try w.enter(try w.arrival(try signedBy(a, kk().root, "/kernel/objects", bodies[0], "oc1"), 0));
    const r2 = try w.enter(try w.arrival(try signedBy(a, kk().root, "/kernel/objects", bodies[1], "oc2"), 0));
    try testing.expect(r1 == .ready and r2 == .ready);
    const c1 = try w.writeOnly(r1.ready);
    const c2 = try w.writeOnly(r2.ready);
    _ = try w.due(c1.committed.thread.?, DUE_AT);
    _ = try w.due(c2.committed.thread.?, DUE_AT);
    const x = try w.answerOf(c1.committed.thread.?);
    const y = try w.answerOf(c2.committed.thread.?);
    try testing.expectEqual(@as(i128, 200), x.answer.?.status);
    try testing.expectEqual(@as(i128, 200), y.answer.?.status);
    try testing.expectEqualSlices(u8, roots[0], Value.cidOf((try bodyOf(a, x.answer)).get("done").?.get("main")).?);
    try testing.expect((try bodyOf(a, y.answer)).get("done").?.get("main") == null);
    try testing.expectEqualSlices(u8, roots[0], (try w.head("main")).?);
    try testing.expect(try w.store().has(roots[1]));
}

test "plan-ka-onestep 9: what the state decides of a kernel operation (kernelOpState, the step's first reads): root held refuses a claim and a claim row's add; a head's tree must be in the store; objects' root, while there is no main" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const al = arena.allocator();
    var rs = std.array_list.Managed(Value).init(al);
    try rs.appendSlice(try startRows(al));
    const w = try World.init(testing.allocator, rs.items, true);
    defer w.deinit();
    const a = w.a();
    const st = scheduler.Runtime.kernelOpState;
    // Root is held (with_root).
    try testing.expectEqualStrings("root is held already: this instance is claimed", (try st(a, w.store(), "claim", .{ .map = &.{} }, null)).?);
    const claim_row = try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/c") }, .{ "role", S("user") }, .{ "handler", S("kernel.claim") } });
    var add = cbor.MapBuilder.init(a);
    try add.put("op", S("add"));
    try add.put("row", claim_row);
    try testing.expect(std.mem.indexOf(u8, (try st(a, w.store(), "route", add.value(), null)).?, "root is held already") != null);
    var remove = cbor.MapBuilder.init(a);
    try remove.put("op", S("remove"));
    try remove.put("row", claim_row);
    try testing.expect((try st(a, w.store(), "route", remove.value(), null)) == null);
    // A tree not in the store; then in it.
    const blk = try cbor.block(a, S("a tree"));
    var hb = cbor.MapBuilder.init(a);
    try hb.put("name", S("x/app"));
    try hb.put("tree", cbor.cidv(blk.cid));
    try testing.expect(std.mem.indexOf(u8, (try st(a, w.store(), "head", hb.value(), null)).?, "is not in the store") != null);
    // Objects whose root is nowhere, with no main: refused; among its records: passes.
    var ob = cbor.MapBuilder.init(a);
    try ob.put("records", .{ .array = &.{} });
    try ob.put("root", cbor.cidv(blk.cid));
    try testing.expect(std.mem.indexOf(u8, (try st(a, w.store(), "objects", ob.value(), null)).?, "is not in the store") != null);
    try w.store().putBlock(blk.cid, blk.bytes);
    try testing.expect((try st(a, w.store(), "head", hb.value(), null)) == null);
    try testing.expect((try st(a, w.store(), "objects", ob.value(), null)) == null);
    // No state precondition: grant, fuel.
    try testing.expect((try st(a, w.store(), "grant", .{ .map = &.{} }, null)) == null);
    try testing.expect((try st(a, w.store(), "fuel", .{ .map = &.{} }, null)) == null);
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
    // `kernel/claim` → the claim's admitting step — and moved no head `claim`; stage S5: then its row's
    // removal, {removed: <the row>}.
    const last = (try scheduler.Runtime.lastStepIn(a, w.store(), c.thread.?)).?;
    const st = last.settled.get("facts").?.array;
    try testing.expectEqual(@as(usize, 3), st.len);
    try testing.expectEqualStrings(try logm.routeFactName(a, dispatch.rowOf(claim_row).?), logm.itemOf(st[2]).?.name);
    const removed = (try w.store().get(a, logm.itemOf(st[2]).?.value)).?;
    try testing.expectEqualSlices(u8, try cbor.cidOfValue(a, claim_row), Value.cidOf(removed.get("removed")).?);
    const gname = try logm.grantFactName(a, grants.ROOT, &kk().stranger.public);
    try testing.expectEqualStrings(gname, logm.itemOf(st[0]).?.name);
    try testing.expectEqual(true, (try w.store().get(a, logm.itemOf(st[0]).?.value)).?.get("held").?.bool);
    try testing.expectEqualStrings(logm.CLAIM_FACT, logm.itemOf(st[1]).?.name);
    // `kernel/claim` {} (plan-ka-step-contract: no fact's content is a kernel part); the claimant is
    // read by the walk — the fact's step, its thread's first step: the claim's request, its sender.
    try testing.expectEqualSlices(u8, try cbor.cidOfValue(a, logm.requestFact()), logm.itemOf(st[1]).?.value);
    const cl = try w.store().events(a, .{ .name = logm.CLAIM_FACT, .latest = true });
    try testing.expectEqual(@as(usize, 1), cl.len);
    const req = (try creationArrival(a, w.store(), cl[0].version.tick)).get("request").?;
    try testing.expectEqualSlices(u8, &kk().stranger.public, Value.bytesOf(req.get("sender").?.get("key")).?);
    try testing.expectEqualStrings("/claim", Value.str(req.get("path")).?);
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
            return .{ .changed = (try bodyOf(al, c.answer)).get("done").?.get("changed").?.bool, .stated = last.settled.get("facts").?.array };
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

test "plan-ka-kernelcode 11: the first step states the kernel app's head then `kernel/code`, after the image's other heads; then the fuel compiler and the instance's self" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const kbytes = "\x00asm\x01\x00\x00\x00";
    const w = try World.initExtra(testing.allocator, try startRows(arena.allocator()), true, &.{}, null, .{ .kernel = kbytes });
    defer w.deinit();
    const a = w.a();
    const first = (try w.store().firstStep(a)).?;
    const t = Value.cidOf((try w.store().get(a, first)).?.get("thread")).?;
    const st = (try scheduler.Runtime.lastStepIn(a, w.store(), t)).?.settled.get("facts").?.array;
    try testing.expectEqualStrings("kernel/head/next/app", logm.itemOf(st[st.len - 6]).?.name);
    try testing.expectEqualStrings("kernel/head/kernel/app", logm.itemOf(st[st.len - 5]).?.name);
    try testing.expectEqualSlices(u8, (try w.head("kernel/app")).?, logm.itemOf(st[st.len - 5]).?.value);
    try testing.expectEqualStrings(logm.CODE_FACT, logm.itemOf(st[st.len - 4]).?.name);
    try testing.expectEqualSlices(u8, try cidm.ofRaw(a, kbytes), logm.codeOf((try w.store().get(a, logm.itemOf(st[st.len - 4]).?.value)).?).?);
    try testing.expectEqualStrings(logm.FUEL_FACT, logm.itemOf(st[st.len - 3]).?.name);
    try testing.expectEqualStrings(logm.IDENTITY_FACT, logm.itemOf(st[st.len - 2]).?.name);
    try testing.expectEqualStrings(logm.HANDLE_FACT, logm.itemOf(st[st.len - 1]).?.name);
}

test "stage S4: the genesis's step states its grants (role order, keys as listed); no head `grants`" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    const first = (try w.store().firstStep(a)).?;
    const t = Value.cidOf((try w.store().get(a, first)).?.get("thread")).?;
    const last = (try scheduler.Runtime.lastStepIn(a, w.store(), t)).?;
    try testing.expectEqualStrings("kernel.genesis", Value.str(last.rec.get("method")).?);
    const st = last.settled.get("facts").?.array;
    // Its grants, then (stage S5) its routes, then (heads as facts) its image's installed app:
    // `kernel/head/next/app` → the app record (this genesis has no system tree), then (the fuel stage)
    // the fuel compiler the kernel declares, then (stage 4) its identity and handle (no defaults).
    try testing.expectEqual(2 + (try startRows(a)).len + 4, st.len);
    try testing.expectEqualStrings("kernel/head/next/app", logm.itemOf(st[st.len - 4]).?.name);
    try testing.expectEqualSlices(u8, (try w.head("next/app")).?, logm.itemOf(st[st.len - 4]).?.value);
    try testing.expectEqualStrings(logm.FUEL_FACT, logm.itemOf(st[st.len - 3]).?.name);
    try testing.expectEqualStrings(logm.IDENTITY_FACT, logm.itemOf(st[st.len - 2]).?.name);
    try testing.expectEqualStrings(logm.HANDLE_FACT, logm.itemOf(st[st.len - 1]).?.name);
    try testing.expectEqualStrings(try logm.grantFactName(a, "root", &kk().root.public), logm.itemOf(st[0]).?.name);
    try testing.expectEqualStrings(try logm.grantFactName(a, "next.admin", &kk().admin.public), logm.itemOf(st[1]).?.name);
    try testing.expect(try grants.hasRoot(a, w.store(), null));
    try testing.expect((try w.head("grants")) == null);
}

test "kernel-app stage 4: the first step states the instance's self last — `kernel/identity`, `kernel/handle`, `kernel/defaults` (when the image has defaults), each the image record's; a step and a call are handed `self` from them" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    var df = cbor.MapBuilder.init(a);
    try df.put("greeting", S("hi"));
    const w = try World.initExtra(testing.allocator, try startRows(a), true, &.{}, null, .{ .handle = "selfy", .defaults = df.value() });
    defer w.deinit();
    const first = (try w.store().firstStep(a)).?;
    const t = Value.cidOf((try w.store().get(a, first)).?.get("thread")).?;
    const last = (try scheduler.Runtime.lastStepIn(a, w.store(), t)).?;
    const st = last.settled.get("facts").?.array;
    const names = [_][]const u8{ logm.FUEL_FACT, logm.IDENTITY_FACT, logm.HANDLE_FACT, logm.DEFAULTS_FACT };
    for (names, st[st.len - 4 ..]) |n, x| try testing.expectEqualStrings(n, logm.itemOf(x).?.name);
    const idv = (try w.store().get(a, logm.itemOf(st[st.len - 3]).?.value)).?;
    try testing.expectEqualSlices(u8, &kk().instance.public, Value.bytesOf(idv.get("key")).?);
    const hv = (try w.store().get(a, logm.itemOf(st[st.len - 2]).?.value)).?;
    try testing.expectEqualStrings("selfy", Value.str(hv.get("handle")).?);
    const dv = (try w.store().get(a, logm.itemOf(st[st.len - 1]).?.value)).?;
    try testing.expectEqualStrings("hi", Value.str(dv.get("greeting")).?);
    const me = (try scheduler.Runtime.selfOf(a, w.store(), null)).?;
    try testing.expectEqualSlices(u8, &kk().instance.public, me.identity);
    try testing.expectEqualStrings("selfy", me.handle);
    try testing.expectEqualStrings("hi", Value.str(me.defaults.?.get("greeting")).?);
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
        try testing.expectEqual(@as(usize, 0), last.settled.get("facts").?.array.len);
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
    const r = try w.answerOf(child);
    try testing.expectEqualStrings("finished", r.state);
}

test "skein next: a wait on a launched thread — the launcher's step ends waiting on it, method `resumed`; once it is done the launcher steps once more with the outcome {value}" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    const c = try w.arrive(try signedBy(a, kk().stranger, "/launch", "", "l2"));
    // The child ran after the step and came to rest; the launcher resumed within the same call.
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

test "Q-T6 (stage 8): what a signing step stated lands only with its save — a request waiting on a signing thread whose due write loses a condition (-3) runs the step again in the same call (the wallet asked again, the same answer) and lands it once; a due write that fails states nothing, and the thread stays due" {
    // A lost condition: rolled back in place; the step run again lands once.
    {
        const w = try signWorld(true);
        defer w.deinit();
        const a = w.a();
        const c = try commitOnly(w, try signedBy(a, kk().stranger, "/sign", try sigFrame(a), "q1"));
        try testing.expectEqual(Due.stepped, try w.due(c.thread, DUE_AT));
        const s = try awaitedOf(w, c.thread);
        // The request's thread: its commit step and `start` (waiting).
        try testing.expectEqual(@as(usize, 2), try w.threadFacts(c.thread));
        w.mem.refuse_processing = error.ConditionLost;
        try testing.expectEqual(Due.stepped, try w.due(s, DUE_AT));
        try testing.expectEqual(@as(usize, 1), w.mem.reruns);
        try testing.expectEqual(@as(usize, 2), w.wallet.signs);
        const d = try signEnd(w, s, "finished");
        try testing.expectEqualSlices(u8, try sigAnswer(a, SIGNED_DATA), Value.bytesOf(d.get("frame")).?);
        try testing.expectEqual(Due.stepped, try w.due(c.thread, DUE_AT));
        try testing.expectEqual(@as(usize, 3), try w.threadFacts(c.thread));
    }
    // A failed save (the store refuses the write): nothing stated; S stays due.
    {
        const w = try signWorld(true);
        defer w.deinit();
        const a = w.a();
        const c = try commitOnly(w, try signedBy(a, kk().stranger, "/sign", try sigFrame(a), "q6"));
        try testing.expectEqual(Due.stepped, try w.due(c.thread, DUE_AT));
        const s = try awaitedOf(w, c.thread);
        const e0 = try w.facts();
        w.mem.refuse_processing = error.Store;
        try testing.expectError(error.Store, w.due(s, DUE_AT));
        try testing.expectEqual(@as(usize, 0), try w.threadFacts(s));
        try testing.expectEqual(@as(usize, 2), try w.threadFacts(c.thread));
        try testing.expectEqual(e0, try w.facts());
    }
}

/// The `v` of a next/ping record (dag-cbor bytes or a decoded value).
fn pingV(v: Value) []const u8 {
    return Value.str(v.get("v")) orelse "?";
}

/// Runtime stage B (objects): the content link of an item of a settled step's `facts` ({name, id}).
fn itemValue(x: Value) []const u8 {
    return Value.cidOf(x.get("id")).?;
}

/// `v` of each value of a list, joined ("aba").
fn vsOf(a: std.mem.Allocator, xs: []const Value) ![]const u8 {
    var out: std.ArrayListUnmanaged(u8) = .empty;
    for (xs) |x| try out.appendSlice(a, Value.str(x) orelse "?");
    return out.items;
}

test "B1: a fact emitted again in one step is listed again when its name's latest differs — A, B, A ends with A in the step's own read and the index (three versions in order); A, A lists once (P4: with a stateId step)" {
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
    const em = ownStated(upd);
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
    try testing.expectEqual(@as(usize, 1), ownStated(upd2).len);
    try testing.expectEqual(@as(usize, 4), (try s.events(a, .{ .name = "next/ping" })).len);
    // P4: a step that states by ID (a row's, as `facts` handed it).
    const sm = try w.arrive(try signedBy(a, kk().stranger, "/same", "", "b5"));
    try testing.expectEqualStrings("finished", sm.state);
    try testing.expectEqual(@as(usize, 1), (try s.events(a, .{ .name = "next/c" })).len);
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
    // What the request added: its door (stage 4: a block), request package, opening record, its two
    // steps (each a settled step and the kernel part it links) and what they link (the done value,
    // the vars), the request fact's {} — and ONE content.
    const entry = (try w.store().get(a, try admKernel(w.store(), a, c.admitted))).?;
    const pkg = try admRequest(w.store(), a, c.admitted);
    const rows = try stepRows(w.store(), a, c.thread.?);
    try testing.expectEqual(@as(usize, 2), rows.len);
    const upd = rows[1].record;
    const urec = try stepView(a, w.store(), upd);
    const k0 = Value.cidOf((try w.store().get(a, rows[0].record)).?.get("kernel"));
    const links = [_]?[]const u8{ Value.cidOf(entry.get("door")), pkg, c.thread.?, rows[0].record, k0, upd, Value.cidOf(urec.get("kernel")), Value.cidOf(urec.get("end").?.get("done")), Value.cidOf(urec.get("vars")), try w.store().put(a, logm.requestFact()), id };
    for (try newBlocks(a, &w.mem, before)) |x| {
        var known = false;
        for (links) |l| if (l) |y| {
            if (std.mem.eql(u8, x, y)) known = true;
        };
        try testing.expect(known);
    }
    // The handler's step states three items {name, value}, every value the one content.
    const em = urec.get("facts").?.array;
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
    // The app's facts' contents (the kernel's own link the steps, their requests and reads).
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
    const pc = try admRequest(w.store(), a, c.admitted);
    // The origin: arrival {request: <the hash as received, bytes>}, no copy of the body.
    const o = (try w.store().get(a, c.thread.?)).?;
    try testing.expectEqual(@as(usize, 1), o.get("arrival").?.map.len);
    try testing.expectEqualSlices(u8, pc, Value.bytesOf(o.get("arrival").?.get("request")).?);
    try testing.expect(o.get("launchedBy") == null and o.get("answers") == null and o.get("input") == null);
    // No step's notes hold the stored record's link: the thread's later steps read it from its first
    // step's arrival.
    for (try stepsOf(w.store(), a, c.thread.?)) |st| try testing.expect(st.get("request") == null);
    try testing.expect(std.mem.indexOf(u8, (try w.store().bytes(a, c.thread.?)).?, body) == null);
    // The handed request, byte for byte: the payload's fields, sender {key, scheme}, passed, id.
    const pl = rec.get("payload").?;
    var want = cbor.MapBuilder.init(a);
    for ([_][]const u8{ "method", "path", "query", "headers", "body" }) |k| try want.put(k, pl.get(k).?);
    var snd = cbor.MapBuilder.init(a);
    try snd.put("key", .{ .bytes = &kk().stranger.public });
    try snd.put("scheme", S("kernel.full"));
    try want.put("sender", snd.value());
    try want.put("passed", .{ .array = &.{} });
    try want.put("id", cbor.cidv(pc));
    const got = (try bodyOf(a, c.answer)).get("request").?;
    try testing.expectEqualSlices(u8, try cbor.encode(a, want.value()), try cbor.encode(a, got));
}

test "runtime stage B (objects, P3, kernel half): the request's id stated under three names — the body is stored once (the package); the three rows' record is the admitting step's request; nothing put" {
    const w = try objWorld();
    defer w.deinit();
    const a = w.a();
    const marker = "p3-body-marker-0123456789";
    const c = try w.arrive(try signedBy(a, kk().stranger, "/req3", marker, "p3"));
    try testing.expectEqualStrings("finished", c.state);
    const pc = try admRequest(w.store(), a, c.admitted);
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
    try testing.expectEqual(@as(usize, 0), upd.get("facts").?.array.len);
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
    try testing.expectEqualSlices(u8, try admRequest(w.store(), a, k.admitted), opened[0].record);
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

// ---------------------------------------------------------------- WP-K1: one kernel, many calls, many instances

/// A kernel as a host pools it (WP-K1; plan-ka-stage5: nothing is opened — each arrival is one
/// call): a runner kept across calls and instances (its module cache), and the store its calls
/// read — the instance's (`writer`: its passes written by the host) or a view's snapshot of it
/// (`view`: the store as it stood when the view was made; its passes never written).
const Kern = struct {
    run: *runner.Runner,
    a: std.mem.Allocator,
    mem: *Mem,
    peers: scheduler.Peers,
    world: ?*World = null,
    snap: ?*Snap = null,
    ix: *index.Index,
    /// The chain stand-in its peers ask (a World's own when null).
    chain: ?*ChainHost = null,

    /// A fresh runner: an empty module cache.
    fn fresh() !*runner.Runner {
        return runner.Runner.init(std.heap.page_allocator);
    }

    /// Calls over the instance's store (World w's peers).
    fn writer(run: *runner.Runner, w: *World) !Kern {
        return .{ .run = run, .a = w.a(), .mem = &w.mem, .peers = w.peers(), .world = w, .ix = try index.Index.init(testing.allocator, w.mem.backend()) };
    }

    /// Calls over a store with no World (`peers` its own); `view`: over a view of it.
    fn over(run: *runner.Runner, a: std.mem.Allocator, m: *Mem, peers: scheduler.Peers, view_: bool) !Kern {
        const v: ?*Snap = if (view_) try Snap.make(m) else null;
        const b = if (v) |x| x.backend() else m.backend();
        return .{ .run = run, .a = a, .mem = m, .peers = peers, .snap = v, .ix = try index.Index.init(testing.allocator, b) };
    }

    /// Calls over a store with no World whose one peer is the chain stand-in `svc`.
    fn chained(run: *runner.Runner, a: std.mem.Allocator, m: *Mem, svc: *ChainHost) !Kern {
        var k = try over(run, a, m, .{ .ctx = svc, .chain_check = ChainHost.checkFn }, false);
        k.chain = svc;
        return k;
    }

    /// Calls over a view of w's store as written now (its snapshot: the instance may move on).
    fn view(run: *runner.Runner, w: *World) !Kern {
        const v = try Snap.make(&w.mem);
        return .{ .run = run, .a = w.a(), .mem = &w.mem, .peers = w.peers(), .world = w, .snap = v, .ix = try index.Index.init(testing.allocator, v.backend()) };
    }

    fn close(k: *Kern) void {
        k.ix.deinit();
        if (k.snap) |v| v.deinit();
        k.snap = null;
    }

    fn host(k: *Kern) Host {
        const side: Side = if (k.snap) |v| .{ .snap = v } else .{ .mem = k.mem };
        return .{ .a = k.a, .side = side, .run = k.run, .peers = k.peers, .world = k.world, .ix = k.ix, .chain = k.chain };
    }
    fn store(k: *Kern) Store {
        return k.ix.store();
    }
    fn enter(k: *Kern, in: Value) !Checked {
        return k.host().enter(in);
    }
    /// One call's out as the host reads it (enterOutValue, dag-cbor; `invalid`: its text).
    fn check(k: *Kern, a: std.mem.Allocator, in: Value) ![]const u8 {
        const p = try k.host().pass(in);
        return cbor.encode(a, (try scheduler.enterOutValue(a, p.out)) orelse cbor.string(p.out.invalid));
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
    return reqIn(a, rec, 0, try stamp(a, n));
}

/// The door link an admitting step (`entry`, its settled record's ID) names in its kernel part.
fn entryDoor(s: Store, a: std.mem.Allocator, entry: []const u8) ![]const u8 {
    return admDoorLink(s, a, entry);
}

/// The door link an admitting step's kernel part names.
fn admDoorLink(s: Store, a: std.mem.Allocator, admitted: []const u8) ![]const u8 {
    return Value.cidOf((try s.get(a, try admKernel(s, a, admitted))).?.get("door")).?;
}

/// A step's (stepView's) door link.
fn doorLink(st: Value) []const u8 {
    return Value.cidOf(st.get("door")).?;
}

/// The threads an admitting step opened (the threads whose commit step links its door).
fn threadsOpenedBy(s: Store, a: std.mem.Allocator, entry: []const u8) ![][]const u8 {
    var out = std.array_list.Managed([]const u8).init(a);
    for (try s.events(a, .{ .name = logm.STEP_FACT })) |r| {
        const rec = try stepView(a, s, r.record);
        if (!std.mem.eql(u8, Value.str(rec.get("method")).?, "kernel.commit")) continue;
        if (!std.mem.eql(u8, Value.cidOf(rec.get("door")) orelse continue, try entryDoor(s, a, entry))) continue;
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

test "WP-K1: one kernel's runner called on X, then Y, then Z — every answer equals a fresh kernel's; a cached module is used only where the store holds it (else: module not in store, as a miss)" {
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
    const run = try Kern.fresh();
    for (worlds, 0..) |w, i| {
        var k = try Kern.writer(run, w);
        defer k.close();
        const before = run.cache.count();
        for (arrivals, 0..) |arr, j| pooled[i][j] = try k.check(a, arr);
        if (i > 0) try testing.expectEqual(before, run.cache.count()); // the module: a hit (or refused), never compiled again
    }
    for (worlds, 0..) |w, i| {
        var f = try Kern.writer(try Kern.fresh(), w);
        defer f.close();
        for (arrivals, 0..) |arr, j| try testing.expectEqualSlices(u8, try f.check(a, arr), pooled[i][j]);
    }
    // What differs between the instances shows: X reads /read/x and admits root on /root; Y has no such rows.
    const ok_x = (try cbor.decode(a, pooled[0][0])).get("response").?;
    try testing.expectEqual(@as(i128, 200), Value.intOf(ok_x.get("status")).?);
    try testing.expect((try cbor.decode(a, Value.bytesOf(ok_x.get("body")).?)).get("read") != null);
    try testing.expectEqual(@as(i128, 404), Value.intOf((try cbor.decode(a, pooled[1][0])).get("response").?.get("status")).?);
    try testing.expect((try cbor.decode(a, pooled[0][1])).get("commit").?.get("batch") != null);
    try testing.expectEqual(@as(i128, 404), Value.intOf((try cbor.decode(a, pooled[1][1])).get("response").?.get("status")).?);
    // /proven runs the module: Y admits it (the cache hit), Z refuses it — the module is not in Z's store.
    try testing.expect((try cbor.decode(a, pooled[1][2])).get("commit").?.get("batch") != null);
    const zr = (try cbor.decode(a, pooled[2][2])).get("response").?;
    try testing.expect(std.mem.indexOf(u8, Value.bytesOf(zr.get("body")).?, "module not in store") != null);
}

test "WP-K1: a view made at P while the instance moves past it — a call over the view checks against P's routes, grants and kernel/unique facts (its snapshot)" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const ra = arena.allocator();
    const x = try World.initWith(testing.allocator, try startRows(ra), true, &.{"probe"});
    defer x.deinit();
    const a = x.a();
    const p = (try newestStep(a, &x.mem)).?;
    var k = try Kern.view(x.run, x);
    defer k.close();
    // A second view at P, over another runner.
    var f = try Kern.view(try Kern.fresh(), x);
    defer f.close();

    // The instance moves on: a row added, next.admin granted to the stranger, a signed request admitted.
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
    const p2 = (try newestStep(a, &x.mem)).?;
    try testing.expect(!std.mem.eql(u8, p, p2));

    // The added row: there on the instance, not on the view.
    const added = try arrivalAt(a, try signedBy(a, kk().stranger, "/added", "", "v4"), 10);
    try testing.expect((try x.enter(added)) == .ready);
    const va = try k.enter(added);
    try testing.expectEqual(@as(i128, 404), va.refused.status);
    // The grant: the stranger holds next.admin on the instance, not on the view.
    const admin = try arrivalAt(a, try signedBy(a, kk().stranger, "/admin", "", "v5"), 11);
    try testing.expect((try x.enter(admin)) == .ready);
    try testing.expectEqual(@as(i128, 403), (try k.enter(admin)).refused.status);
    // kernel/unique: the admitted request is a replay on the instance, not on the view.
    const again = try arrivalAt(a, once, 12);
    try testing.expectEqual(@as(i128, 409), (try x.enter(again)).refused.status);
    try testing.expect((try k.enter(again)) == .ready);
    // The view's routes are P's: equal to the other view's at P, and without /added.
    const rows_v = try dispatch.current(a, k.store(), null);
    try testing.expectEqualSlices(u8, try cbor.encode(a, try dispatch.valueOf(a, try dispatch.current(a, f.store(), null))), try cbor.encode(a, try dispatch.valueOf(a, rows_v)));
    try testing.expect(dispatch.forPath(rows_v, "/added") == null);
    try testing.expectEqualSlices(u8, p, (try k.store().latestStep(a)).?.cid);
    try testing.expectEqualSlices(u8, p2, (try x.store().latestStep(a)).?.cid);
}

test "WP-K1: a pass not written writes nothing — a call over the store and one over a view, dropped: the newest step and the blocks as they were" {
    const x = try world(true);
    defer x.deinit();
    const a = x.a();
    const p = (try newestStep(a, &x.mem)).?;
    const blocks = x.mem.blocks.count();
    var k = try Kern.writer(x.run, x);
    try testing.expect((try k.enter(try x.arrival(try plain(a, "/passed", "kept?"), 0))) == .ready);
    k.close();
    var v = try Kern.view(x.run, x);
    try testing.expect((try v.enter(try x.arrival(try plain(a, "/passed", "kept?"), 0))) == .ready);
    v.close();
    try testing.expectEqualSlices(u8, p, (try newestStep(a, &x.mem)).?);
    try testing.expectEqual(blocks, x.mem.blocks.count());
}

test "WP-K1 (Q-R1): a store in an older format (its format key another than FORMAT) — a call over it and over a view of it fails (OLD_FORMAT_REFUSAL, wasm.zig skein_enter), unread, and the store stays as it was" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    var mem = Mem.init(testing.allocator);
    defer mem.deinit();
    const b = mem.backend();
    // The format key an older store kept (format 28: the one before kernel-app stage 4).
    const old = try cbor.block(a, cbor.string("an old step"));
    try b.vt.put(b.ctx, old.cid, old.bytes);
    mem.keys.begin();
    try mem.keys.put("mformat", try cbor.encode(a, cbor.int(index.FORMAT - 1)));
    try mem.keys.commit();
    const keys = try keyDump(a, b);
    const blocks = mem.blocks.count();
    const gets = mem.gets;
    const in = try arrivalAt(a, try plain(a, "/proven", "x"), 1);
    var k = try Kern.over(try sharedRunner(), a, &mem, .{ .ctx = &mem }, false);
    try testing.expectError(error.OldFormat, k.enter(in));
    k.close();
    var v = try Kern.over(try sharedRunner(), a, &mem, .{ .ctx = &mem }, true);
    try testing.expectError(error.OldFormat, v.enter(in));
    v.close();
    try testing.expectEqual(gets, mem.gets); // not read
    try testing.expectEqual(blocks, mem.blocks.count());
    try testing.expectEqualStrings(keys, try keyDump(a, b));
}

// ---------------------------------------------------------------- WP-K2: passes and writes

/// The store as it stands, read through a fresh index: {tip: the newest admitting step (its
/// settled record's ID: the last arrival admitted), the latest step's tick, done: every arrival processed
/// (the latest step is of the last admitted thread and nothing is due)}.
fn atPointer(a: std.mem.Allocator, m: *Mem) !struct { tip: []const u8, tick: i64, done: bool } {
    const ix = try index.Index.init(testing.allocator, m.backend());
    defer ix.deinit();
    try testing.expect(try ix.load());
    const s = ix.store();
    const steps = try s.events(a, .{ .name = logm.STEP_FACT });
    var i = steps.len;
    var tip_thread: []const u8 = undefined;
    const tip = while (i > 0) {
        i -= 1;
        const st = (try s.get(a, steps[i].record)).?;
        const kc = Value.cidOf(st.get("kernel")).?;
        const meth = Value.str((try s.get(a, kc)).?.get("method")).?;
        if (std.mem.eql(u8, meth, "kernel.commit") or std.mem.eql(u8, meth, "kernel.genesis")) {
            tip_thread = Value.cidOf(st.get("thread")).?;
            break steps[i].record;
        }
    } else return error.NoArrival;
    const l = (try s.latestStep(a)).?;
    const rec = try stepView(a, s, l.cid);
    // The latest step is of the last admitted thread (the genesis's: the first step's).
    const same = std.mem.eql(u8, tip_thread, Value.cidOf(rec.get("thread")).?);
    const done = same and scheduler.Runtime.endKind(rec) != .now;
    return .{ .tip = tip, .tick = l.tick, .done = done };
}

/// Another kernel over the same store steps first (a request's pass written, and its handler's due
/// call): the newest step after it.
fn otherWriterMoves(a: std.mem.Allocator, m: *Mem) ![]u8 {
    const w: *World = @alignCast(@fieldParentPtr("mem", m));
    var k = try Kern.writer(w.run, w);
    defer k.close();
    const c = try k.enter(try w.arrival(try plain(a, "/proven", "another writer"), 0));
    try testing.expect((try commitDue(k.host(), c.ready)) == .committed);
    return (try newestStep(a, m)).?;
}

test "design 2b-2 (G2; kernel-app stage 4): a pass made before another kernel stepped past (its request admitted and its handler run) — no slot to take: it is written at once (no rerun), its admitting step's parent the other's newest step; nothing of the other's runs here" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    const c = try w.check(try signedBy(a, kk().stranger, "/ping", "", "k2e1")); // its step emits a fact
    try testing.expect(c == .ready);
    const theirs = try otherWriterMoves(a, &w.mem);
    const moves = w.mem.arrived.items.len;
    const facts = try w.facts();
    const o = try w.commit(c.ready);
    try testing.expect(o == .committed);
    try testing.expectEqual(@as(usize, 0), o.committed.reruns);
    try testing.expectEqual(moves + 1, w.mem.arrived.items.len);
    try testing.expectEqualSlices(u8, theirs, Value.cidOf((try settledOf(w.store(), a, o.committed.admitted)).get("parent")).?);
    // The admitting write: its commit step (kernel/step, kernel/thread/<T>), its request (design 2e), its unique
    // key; the due write: its handler's step (kernel/step, kernel/thread/<T>) and the fact it stated.
    try testing.expectEqual(facts + 7, try w.facts());
    try testing.expect((try atPointer(a, &w.mem)).done);
}

test "design 2b-2 (G2; kernel-app stage 4): another kernel admits a request and its handler's due write fails — a pass of this host's is written at once (no rerun), not passed again; their thread is the due service's" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    // Another kernel admits a request; its handler's due write is refused.
    var k = try Kern.writer(w.run, w);
    const ck = try k.enter(try w.arrival(try plain(a, "/proven", "theirs"), 0));
    w.mem.refuse_processing = error.Disk;
    const ok = try commitDue(k.host(), ck.ready);
    try testing.expect(ok == .committed and ok.committed.due_failed != null);
    const theirs = ok.committed.thread.?;
    const their_step = (try newestStep(a, &w.mem)).?;
    k.close();
    // This host's: its write lands after theirs.
    const c = try w.check(try plain(a, "/proven", "mine"));
    const moves = w.mem.arrived.items.len;
    const o = try w.commit(c.ready);
    try testing.expect(o == .committed);
    try testing.expectEqual(@as(usize, 0), o.committed.reruns);
    try testing.expectEqual(moves + 1, w.mem.arrived.items.len);
    try testing.expectEqualSlices(u8, their_step, Value.cidOf((try settledOf(w.store(), a, o.committed.admitted)).get("parent")).?);
    try testing.expectEqualStrings("finished", o.committed.state);
    // Their thread: run by the walk (the due service told again), once.
    try runDue(w.host(), 0);
    try testing.expectEqualStrings("finished", (try w.answerOf(theirs)).state);
    try testing.expectEqual(@as(usize, 2), (try stepRows(w.store(), a, theirs)).len);
}

test "design 2b-2 (G3): two due calls for one request's thread, both passed before either is written — one handler step lands; the other's write is refused (a read changed) and its call again finds nothing due (204), writing nothing" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    // A request admitted and not handled (its handler's due write refused).
    var k = try Kern.writer(w.run, w);
    const ck = try k.enter(try w.arrival(try plain(a, "/proven", "counted"), 0));
    w.mem.refuse_processing = error.Disk;
    const ok = try commitDue(k.host(), ck.ready);
    try testing.expect(ok == .committed and ok.committed.due_failed != null);
    const t = ok.committed.thread.?;
    k.close();
    // Two due calls at that position, both passed first.
    try testing.expect(try dueNow(a, w.store()));
    var pb = try w.host().pass(try dueIn(a, t, DUE_AT));
    var pc = try w.host().pass(try dueIn(a, t, DUE_AT));
    try testing.expect(pb.out == .commit and pb.out.commit.step != null);
    try testing.expect(pc.out == .commit and pc.out.commit.step != null);
    try testing.expectEqual(@as(usize, 0), try w.host().write(&pb));
    const keys = try keyDump(a, w.mem.backend());
    const commits = w.mem.commits;
    try testing.expectEqual(@as(usize, 1), try w.host().write(&pc));
    try testing.expect(pc.out == .response and pc.out.response.status == 204);
    try testing.expectEqualStrings(keys, try keyDump(a, w.mem.backend()));
    try testing.expectEqual(commits, w.mem.commits);
    // The thread stepped once: its commit step and its handler's.
    try testing.expectEqual(@as(usize, 2), (try stepRows(w.store(), a, t)).len);
    try testing.expect((try atPointer(a, &w.mem)).done);
}

test "stage S2: a due call whose write finds its reads changed (another call stepped the thread first, and admitted a request) writes nothing; its call again finds nothing due; the walk runs what is due there" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    // E saved and not processed.
    const ce = try w.enter(try w.arrival(try plain(a, "/proven", "e"), 0));
    w.mem.refuse_processing = error.Disk;
    const oe = try w.commit(ce.ready);
    try testing.expect(oe == .committed and oe.committed.due_failed != null);
    const et = oe.committed.thread.?;
    // A due call for E passed where E's handler's due call is due (c), not yet written.
    try testing.expect(try dueNow(a, w.store()));
    var pc = try w.host().pass(try dueIn(a, et, DUE_AT));
    try testing.expect(pc.out == .commit and pc.out.commit.step != null);
    // Another (b) runs E's handler, then admits F and F's due write fails: F's handler's due call is due.
    try testing.expectEqual(Due.stepped, try w.due(et, DUE_AT));
    const cf = try w.enter(try w.arrival(try plain(a, "/proven", "f"), 0));
    w.mem.refuse_processing = error.Disk;
    const of = try w.commit(cf.ready);
    try testing.expect(of == .committed and of.committed.due_failed != null);
    const f = of.committed.admitted;
    // c's write: refused (E stepped since), its call again finds nothing due; the walk finds F's
    // due, and runs it.
    const commits = w.mem.commits;
    try testing.expectEqual(@as(usize, 1), try w.host().write(&pc));
    try testing.expect(pc.out == .response and pc.out.response.status == 204);
    try runDue(w.host(), 0);
    try testing.expectEqual(commits + 1, w.mem.commits);
    try testing.expect(!(try dueNow(a, w.store())));
    const at = try atPointer(a, &w.mem);
    try testing.expectEqualSlices(u8, f, at.tip);
    try testing.expect(at.done);
    try expectStepInvariant(a, w.store());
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

test "stage S2 (ruling 8): after a mixed run — a request that waits and continues (on a signing thread), a kernel command, a ping — the ticks are 1..N with no gap, every statement's tick has a step, and each step is one block under kernel/step and kernel/thread/<T>" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const al = arena.allocator();
    var rs = std.array_list.Managed(Value).init(al);
    try rs.appendSlice(try readRows(al));
    for (try signRows(al)) |r| if (!std.mem.eql(u8, Value.str(r.get("path")) orelse "", "/kernel/route")) try rs.append(r);
    const sv = try row(al, &.{.{ "next", try strs(al, &.{grants.SIGNER}) }});
    var r = try ReadWorld.with(try World.initFull(testing.allocator, rs.items, true, &.{}, sv));
    defer r.deinit();
    const w = r.w;
    const a = w.a();
    // A request that waits on a signing thread, then continues on its answer.
    const x = try askSign(w, "/sign", try sigFrame(a), "m1");
    try testing.expectEqualStrings("finished", stateOf(try lastOf(w.store(), a, x.t)));
    // A kernel command.
    var body = cbor.MapBuilder.init(a);
    try body.put("op", S("add"));
    try body.put("row", try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/added") }, .{ "role", S("user") }, .{ "handler", S("next.main.handle") } }));
    try testing.expectEqualStrings("finished", (try w.arrive(try signedBy(a, kk().root, "/kernel/route", try cbor.encode(a, body.value()), "m3"))).state);
    // A ping.
    try follow(w, "chain", "chain/tip", "next/ev", "m4");
    _ = try r.chain.putFact(a, "chain/tip", try be8(a, 1), try chainRec(a, "chain/tip", &.{.{ "height", cbor.int(7) }}));
    const c = try w.enter(try pingArrival(w, "next/ev", "chain", "chain/tip"));
    try testing.expect((try w.commit(c.ready)) == .committed);
    try expectStepInvariant(a, w.store());
    try expectStepInvariant(a, w.store());
}

test "stage S2 (ruling 2): every statement is heard, position 0 too — an `on` of kernel/thread/<T> hears each step of T after it, the step's record handed in (read when it runs), and the markers naming T" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const al = arena.allocator();
    var rs = std.array_list.Managed(Value).init(al);
    try rs.appendSlice(try signRows(al));
    try rs.append(try row(al, &.{ .{ "kind", S("request") }, .{ "path", S("/listen/on") }, .{ "role", S("user") }, .{ "handler", S("listen.on") } }));
    const sv = try row(al, &.{.{ "next", try strs(al, &.{grants.SIGNER}) }});
    const w = try World.initFull(testing.allocator, rs.items, true, &.{"listen"}, sv);
    defer w.deinit();
    const a = w.a();
    // T waits on the signing thread S (not yet run: its due call is the test's); `listen` hears
    // T's steps and S's from here on.
    const c = try commitOnly(w, try signedBy(a, kk().stranger, "/sign", try sigFrame(a), "h1"));
    try testing.expectEqual(Due.stepped, try w.due(c.thread, DUE_AT));
    const xt = c.thread;
    const xs = try awaitedOf(w, c.thread);
    const tn = try logm.threadFactName(a, xt);
    const sn = try logm.threadFactName(a, xs);
    try listenOn(w, tn, "h2");
    try listenOn(w, sn, "h3");
    try testing.expectEqual(@as(usize, 0), (try factsNamed(w, "listen/heard")).len);
    // S's due call, then what it sets going, in the order heard (kernel-app stage 3: each by its own
    // due call, in the order the facts were stated): S's one step `kernel.sign`, the marker it
    // states making T due (`kernel/thread/<T>` at a place > 0: a statement of T's name as any), then
    // T's step on the outcome.
    const from = try w.mark();
    try testing.expectEqual(Due.stepped, try w.due(xs, DUE_AT));
    try runDue(w.host(), from);
    const ts = try stepRows(w.store(), a, xt);
    const ss = try stepRows(w.store(), a, xs);
    try testing.expectEqual(@as(usize, 3), ts.len);
    try testing.expectEqual(@as(usize, 1), ss.len);
    var mark: ?storem.EventRow = null;
    for (try w.store().events(a, .{ .name = tn })) |r| if (r.version.i != 0 and r.version.tick == ss[0].version.tick) {
        mark = r;
    };
    try testing.expectEqualSlices(u8, xt, mark.?.record);
    const want = [_]storem.EventRow{ ss[0], mark.?, ts[2] };
    const heard = try factsNamed(w, "listen/heard");
    try testing.expectEqual(want.len, heard.len);
    // Each record handed as an app reads the fact (plan-ka-step-contract: a step's contract, a
    // marker's opening), never the kernel's own part.
    for (heard, want) |h, s| {
        const hr = (try w.store().get(a, h.record)).?;
        try testing.expectEqualStrings(s.name, Value.str(hr.get("box")).?);
        try testing.expectEqualSlices(u8, try cbor.encode(a, try scheduler.Runtime.factView(a, w.store(), null, s.version.i, s.record)), try cbor.encode(a, hr.get("record").?));
        try testing.expect(hr.get("record").?.get("kernel") == null);
        try testing.expectEqualSlices(u8, s.record, Value.cidOf(hr.get("id")).?);
    }
}

test "WP-K2: a store failure at the admitting write fails the call — nothing of it written" {
    const x = try world(true);
    defer x.deinit();
    const a = x.a();
    const cx = try x.check(try signedBy(a, kk().stranger, "/user", "x", "k2e3"));
    x.mem.refuse_at = x.mem.arrived.items.len;
    x.mem.refuse_with = error.Store;
    try testing.expectError(error.Store, x.commit(cx.ready));
    try testing.expect(x.mem.keys.batch == null); // the write's keys dropped
}

test "WP-K2: a pass whose write is refused writes nothing — no admitting step, no handler's due call, nothing stated; the same pass written again (by another kernel's host) lands its admitting step, then the handler's due call" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    const tip = (try newestStep(a, &w.mem)).?;
    const keys = try keyDump(a, w.mem.backend());
    const facts = try w.facts();
    const c = try w.check(try signedBy(a, kk().stranger, "/ping", "", "k2p1"));
    const moves = w.mem.arrived.items.len;
    w.mem.refuse_at = moves;
    w.mem.refuse_with = error.Store;
    try testing.expectError(error.Store, w.commit(c.ready));
    try testing.expectEqual(moves, w.mem.arrived.items.len);
    try testing.expectEqualSlices(u8, tip, (try newestStep(a, &w.mem)).?);
    try testing.expectEqualStrings(keys, try keyDump(a, w.mem.backend()));
    try testing.expectEqual(facts, try w.facts());

    // Another kernel's host: the same pass written — admitted, then processed (its facts stated then).
    var k = try Kern.writer(w.run, w);
    defer k.close();
    const o3 = try commitDue(k.host(), c.ready);
    try testing.expect(o3 == .committed);
    try testing.expectEqualSlices(u8, tip, Value.cidOf((try settledOf(k.store(), a, o3.committed.admitted)).get("parent")).?);
    try testing.expectEqualSlices(u8, o3.committed.admitted, (try atPointer(a, &w.mem)).tip);
    try testing.expect((try k.store().events(a, .{ .name = "", .prefix = true })).len > facts);
    try testing.expectEqual(moves + 1, w.mem.arrived.items.len);
}

test "WP-K2 (PINNED; kernel-app stage 4): an admitting call is exactly one arrival write — its admitting step, the admitting write; its due write (the handler's due call) is none" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    const moves = w.mem.arrived.items.len;
    const commits = w.mem.commits;
    const c = try w.arrive(try signedBy(a, kk().stranger, "/user", "pinned", "k2s1"));
    try testing.expectEqual(moves + 1, w.mem.arrived.items.len);
    try testing.expectEqualSlices(u8, c.admitted, w.mem.arrived.items[moves]);
    const at = try atPointer(a, &w.mem);
    try testing.expectEqualSlices(u8, c.admitted, at.tip);
    try testing.expect(at.done);
    // Two writes: the admitting step, then the handler's due call.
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

test "design 2c (T0) — nothing of the handler runs before the admitting write: a pass whose write loses a condition (-3) writes nothing, named or stated, with the handler run ZERO times; the host calls again with the same in (the check runs again), that pass's write lands, and the handler runs ONCE" {
    const w = try submitWorld(true);
    defer w.deinit();
    const a = w.a();
    const tip = (try newestStep(a, &w.mem)).?;
    const keys = try keyDump(a, w.mem.backend());
    const facts = try w.facts();
    const arr = try w.arrival(try plain(a, "/submitcounted", try w.beef(0)), 0);
    const c = try w.enter(arr);
    try testing.expect(c == .ready);
    const asked1 = w.chain.asked.items.len;
    // The host's write of the pass (Mem.write, as Host.write makes it): its condition lost.
    w.mem.condition_lost = true;
    try testing.expectError(error.ConditionLost, w.mem.write(c.ready.buf, c.ready.holds, try cbor.encode(a, c.ready.step()), c.ready.half));
    try testing.expectEqual(@as(usize, 0), runs(w));
    try testing.expectEqualSlices(u8, tip, (try newestStep(a, &w.mem)).?);
    try testing.expectEqualStrings(keys, try keyDump(a, w.mem.backend()));
    try testing.expectEqual(@as(usize, 0), w.mem.parts.items.len);
    try testing.expectEqual(facts, try w.facts());
    // The write asked the chain nothing (the half the host kept with the pass rode its write, and
    // was dropped with it). The call made again (the same in): the check runs again (the chain
    // asked again, a fresh half); its write lands; the handler runs once.
    const asked2 = w.chain.asked.items.len;
    try testing.expectEqual(asked1, asked2);
    const c2 = try w.enter(arr);
    try testing.expect(w.chain.asked.items.len > asked2);
    const o = try w.commit(c2.ready);
    try testing.expect(o == .committed);
    try testing.expectEqualStrings("finished", o.committed.state);
    try testing.expectEqual(@as(usize, 1), runs(w));
    try testing.expectEqual(@as(usize, 1), w.mem.parts.items.len);
    // The host's own rerun gives the same: a lost condition, the call again, its write lands.
    const arr3 = try w.arrival(try plain(a, "/submitcounted", try w.beef(1)), 0);
    w.mem.condition_lost = true;
    const o3 = try w.commit((try w.enter(arr3)).ready);
    try testing.expect(o3 == .committed);
    try testing.expectEqual(@as(usize, 1), o3.committed.reruns);
    try testing.expectEqual(@as(usize, 2), runs(w));
    try testing.expectEqual(@as(usize, 2), w.mem.parts.items.len);
    // Any other failure of the write fails the call, nothing of it written: the store's.
    w.mem.refuse_at = w.mem.arrived.items.len;
    w.mem.refuse_with = error.Store;
    try testing.expectError(error.Store, w.commit((try w.enter(try w.arrival(try plain(a, "/proven", "y"), 0))).ready));
}

test "design 2c (T0) — the arrival's write saves the admitting step alone, with its transaction; a failure of the handler's due call's write leaves it saved and unhandled: committed, nothing answered; the next due service runs its handler ONCE (not twice), its handler's step stated then; its keys equal those of a store whose due write never failed" {
    const w = try submitWorld(true);
    defer w.deinit();
    const v = try submitWorld(true);
    defer v.deinit();
    const a = w.a();
    const arr = try w.arrival(try plain(a, "/submitcounted", try w.beef(0)), 0);
    const c = try w.enter(arr);
    w.mem.refuse_processing = error.Disk;
    const o = try w.commit(c.ready);
    try testing.expect(o == .committed);
    try testing.expectEqual(error.Disk, o.committed.due_failed.?);
    try testing.expect(o.committed.answer == null);
    const entry = o.committed.admitted;
    const admitted = o.committed.admitted;
    // The admitting write holds: the admitting step (the latest: its handler's due call due), its transaction named
    // with it, its door as checked.
    try testing.expectEqualSlices(u8, entry, (try newestStep(a, &w.mem)).?);
    try testing.expectEqual(@as(usize, 1), w.mem.parts.items.len);
    try testing.expectEqual(@as(usize, 1), (try factsNamed(w, try followName(w, "sub", 0))).len);
    _ = admitted;
    const at = try atPointer(a, &w.mem);
    try testing.expectEqualSlices(u8, entry, at.tip);
    try testing.expect(!at.done);
    // The handler ran in its due call, whose write failed: nothing of it saved, answered or stated.
    try testing.expectEqual(@as(usize, 1), runs(w));
    const facts0 = try w.mark();
    try testing.expectEqual(at.tick, facts0);
    // The next due service (told again, over another kernel's host) processes it, once.
    {
        var k = try Kern.writer(w.run, w);
        defer k.close();
        try runDueAt(k.host(), 0, timeOf(arr)); // M2: the due call told the time the uncut one was
    }
    try testing.expectEqual(@as(usize, 2), runs(w));
    try testing.expect((try atPointer(a, &w.mem)).done);
    try testing.expectEqualSlices(u8, entry, (try atPointer(a, &w.mem)).tip);
    // The request's thread finished: its handler's step stated, once.
    const facts = try w.threadFactsSince(facts0);
    try testing.expectEqual(@as(usize, 1), facts.len);
    const thread = try threadOfFact(a, facts[0]);
    try testing.expectEqualSlices(u8, try entryDoor(w.store(), a, entry), doorLink((try stepsOf(w.store(), a, thread))[0]));
    {
        var k = try Kern.writer(w.run, w);
        defer k.close();
        try testing.expectEqualStrings("finished", (try k.host().answerOf(thread)).state);
        // Told again: nothing left, nothing run twice.
        try runDueAt(k.host(), 0, timeOf(arr)); // M2: the due call told the time the uncut one was
    }
    try testing.expectEqual(@as(usize, 2), runs(w));
    try testing.expectEqual(@as(usize, 1), (try w.threadFactsSince(facts0)).len);
    // The same arrival on a store whose due write never failed: the same admitting step, the same keys.
    const ov = try v.commit((try v.enter(arr)).ready);
    try testing.expect(ov == .committed);
    try testing.expectEqualSlices(u8, ov.committed.admitted, entry);
    try testing.expectEqualSlices(u8, (try newestStep(a, &v.mem)).?, (try newestStep(a, &w.mem)).?);
    try testing.expectEqualStrings(try keyDump(a, v.mem.backend()), try keyDump(a, w.mem.backend()));
}

test "design 2c (T0) — a handler's error is its own saved state: the admitting step and its transaction stay; the thread errored in its due write (its head move dropped); the admitting call answers 500 from the thread" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const aa = arena.allocator();
    var rs = std.array_list.Managed(Value).init(aa);
    try rs.appendSlice(try submitRows(aa));
    try rs.append(try row(aa, &.{ .{ "kind", S("request") }, .{ "path", S("/submitboom") }, .{ "role", S("anyone") }, .{ "type", S(try beefType(aa)) }, .{ "checks", try strs(aa, &.{ "next.main.beef", "next.main.pass" }) }, .{ "handler", S("next.main.handle") } }));
    var sv = cbor.MapBuilder.init(aa);
    try sv.put("next", try strs(aa, &.{"chain"}));
    try sv.put("sub", try strs(aa, &.{"chain"}));
    const w = try World.initFull(testing.allocator, rs.items, true, &.{"sub"}, sv.value());
    defer w.deinit();
    const a = w.a();
    const commits = w.mem.commits;
    const o = try w.arrive(try plain(a, "/submitboom", try w.beef(0)));
    try testing.expectEqualStrings("errored", o.state);
    try testing.expectEqual(@as(i128, 500), o.answer.?.status);
    try testing.expectEqual(commits + 2, w.mem.commits);
    // The admitting step and its transaction stay.
    try testing.expectEqualSlices(u8, o.admitted, (try atPointer(a, &w.mem)).tip);
    try testing.expectEqual(@as(usize, 1), w.mem.parts.items.len);
    try testing.expectEqual(@as(usize, 1), (try factsNamed(w, try followName(w, "next", 0))).len);
    // The thread's state, saved: errored; what it did dropped.
    const tip = try lastOf(w.store(), a, o.thread.?);
    try testing.expectEqualStrings("errored", stateOf(tip));
    try testing.expect((try w.head("next/boomed")) == null);
    try testing.expect((try w.fileAt("next/boomed/v")) == null);
    try testing.expect((try atPointer(a, &w.mem)).done);
}

test "design 2c (T0) — a request returns to its client when its thread completes: the handler runs by its due call (the harness's `w.arrive` drains due calls), and the answer is the thread's, for a handler and for a launcher whose child finishes in the same turn" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    const now = try w.arrive(try signedBy(a, kk().stranger, "/user", "now", "ra1"));
    try testing.expectEqualStrings("finished", now.state);
    try testing.expectEqual(@as(i128, 200), now.answer.?.status);
    const l = try w.arrive(try signedBy(a, kk().stranger, "/launch", "", "ra2"));
    try testing.expectEqualStrings("finished", l.state);
    try testing.expectEqualStrings("child", Value.bytesOf((try bodyOf(a, l.answer)).get("resolved")).?);
    // The calls answered both, from their threads' steps: the commit step and `start`; the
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
    try testing.expectEqual(@as(usize, 0), ownStated(mu[0]).len);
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
    // Its statements: the fact it emitted, then `kernel/await/<the child>`; then the marker of the
    // thread it launched (`kernel/thread/<the child>`).
    const all = u[0].get("facts").?.array;
    try testing.expectEqual(@as(usize, 3), all.len);
    try testing.expectEqualStrings(try logm.threadFactName(a, Value.cidOf(u[0].get("launched").?.array[0]).?), Value.str(all[2].get("name")).?);
    const st = ownStated(u[0]);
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
    // version the second step's tick, so who made it is that step (G4: its thread and its request).
    const hf = try w.store().events(a, .{ .name = try logm.headFactName(a, "next/after-await") });
    try testing.expectEqual(@as(usize, 1), hf.len);
    const tr = try stepRows(w.store(), a, c.thread.?);
    try testing.expectEqual(tr[2].version.tick, hf[0].version.tick);
    var named = false;
    for (u[1].get("facts").?.array) |x| if (std.mem.eql(u8, Value.str(x.get("name")).?, "kernel/head/next/after-await")) {
        named = true;
    };
    try testing.expect(named);
    try testing.expectEqualStrings("next", heads.ownerOf("next/after-await"));
    var after = cbor.MapBuilder.init(a);
    try after.put("after", S("resumed"));
    try testing.expectEqualSlices(u8, try cbor.encode(a, after.value()), (try w.fileAt("next/after-await/v")).?);
    try testing.expectEqualStrings("child", Value.bytesOf((try bodyOf(a, c.answer)).get("resolved")).?);
}

test "T1 (G5, Q-T4): a wait on a thread already at rest — all in at once: the waiter's next step runs at once (its own place-0 row makes it due: its own due call), under the same request" {
    const w = try threadWorld();
    defer w.deinit();
    const a = w.a();
    const l = try w.arrive(try signedBy(a, kk().stranger, "/launch-nowait", "", "g5a"));
    const child = Value.cidOf((try bodyOf(a, l.answer)).get("launched")).?;
    try testing.expectEqualStrings("finished", (try w.answerOf(child)).state);
    const commits = w.mem.commits;
    const c = try w.arrive(try signedBy(a, kk().stranger, "/awaitthread", child, "g5b"));
    try testing.expectEqualStrings("finished", c.state);
    try testing.expectEqualStrings("child", Value.bytesOf((try bodyOf(a, c.answer)).get("resolved")).?);
    // The admitting write, then one write per step (waiting, then resumed), each its own due call.
    try testing.expectEqual(commits + 3, w.mem.commits);
    const u = (try stepsOf(w.store(), a, c.thread.?))[1..];
    try testing.expectEqual(@as(usize, 2), u.len);
    try testing.expectEqualStrings("waiting", stateOf(u[0]));
    // The door is the admitting step's; the handler's steps read it from there.
    try testing.expect(u[0].get("door") == null and u[1].get("door") == null);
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

test "D15: the same record stated by two threads under one request fires a subscriber twice — each `on` thread's origin names its cause, the stating step (its thread; no step before: the stater's first) and the statement's place; its firing is {name, value: <link>} (objects: no copy); no tick in it" {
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
}

test "D3: two steps of one thread under one request draw different random bytes (each step's seed is its thread and its step before)" {
    const w = try threadWorld();
    defer w.deinit();
    const a = w.a();
    const c = try w.arrive(try signedBy(a, kk().stranger, "/rand", "", "d3"));
    try testing.expectEqualStrings("finished", c.state);
    const u = (try stepsOf(w.store(), a, c.thread.?))[1..];
    try testing.expectEqual(@as(usize, 2), u.len);
    try testing.expect(u[0].get("door") == null and u[1].get("door") == null);
    const b = try bodyOf(a, c.answer);
    const first = Value.bytesOf(b.get("first")).?;
    const second = Value.bytesOf(b.get("second")).?;
    try testing.expectEqual(@as(usize, 16), first.len);
    try testing.expect(!std.mem.eql(u8, first, second));
}

/// The first `n` bytes a step seeded by (thread, before) draws (syscalls.Entropy, the one rule).
fn drawn(thread: []const u8, before: []const u8, comptime n: usize) [n]u8 {
    var r = @import("syscalls.zig").Entropy.seeded(thread, before);
    var out: [n]u8 = undefined;
    r.fill(&out);
    return out;
}

test "kernel-app stage 1: a step's random is its thread and its step before — the first handler step draws from (thread, its commit step), the next from (thread, the step before it); a rerun of the handler step (its due write refused, run by the next due service) draws the same bytes as a store whose due write never failed" {
    const w = try threadWorld();
    defer w.deinit();
    const v = try threadWorld();
    defer v.deinit();
    const a = w.a();
    const arr = try w.arrival(try signedBy(a, kk().stranger, "/rand", "", "rerun"), 0);
    w.mem.refuse_processing = error.Disk;
    const o = try w.commit((try w.enter(arr)).ready);
    try testing.expect(o == .committed and o.committed.due_failed != null);
    {
        var k = try Kern.writer(w.run, w);
        defer k.close();
        try runDueAt(k.host(), 0, timeOf(arr)); // M2: told the time the uncut call was
    }
    const ov = try v.commit((try v.enter(arr)).ready);
    try testing.expect(ov == .committed);
    const t = ov.committed.thread.?;
    const steps = try stepRows(w.store(), a, t);
    try testing.expectEqual(@as(usize, 3), steps.len);
    const b = try bodyOf(a, ov.committed.answer);
    const want1 = drawn(t, steps[0].record, 16);
    const want2 = drawn(t, steps[1].record, 16);
    try testing.expectEqualSlices(u8, &want1, Value.bytesOf(b.get("first")).?);
    try testing.expectEqualSlices(u8, &want2, Value.bytesOf(b.get("second")).?);
    // The rerun's answer is the same: the thread's last step's end on the store whose due write failed.
    var k = try Kern.writer(w.run, w);
    defer k.close();
    const rb = try bodyOf(a, (try k.host().answerOf(t)).answer);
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

test "kernel-app stage 1: a launch's ID and a step's draws do not move when other steps land first — a continuation whose step before landed before the two kernels differed (other requests landing between, a later tick) draws the same bytes and launches the same thread ID; (a thread's first handler step's case, whose step before is the commit step: stage 4)" {
    const w = try signWorld(true);
    defer w.deinit();
    const v = try signWorld(true);
    defer v.deinit();
    const a = w.a();
    const frame = try sigFrame(a);
    // Each request's handler step waits on its signing thread, not yet run (its due call the test's).
    var xs: [2]SignAsk = undefined;
    for ([_]*World{ w, v }, &xs) |k, *x| {
        const c = try commitOnly(k, try signedBy(a, kk().stranger, "/signthen", frame, "st"));
        try testing.expectEqual(Due.stepped, try k.due(c.thread, DUE_AT));
        x.* = .{ .t = c.thread, .s = try awaitedOf(k, c.thread), .admitted = "" };
    }
    const xw = xs[0];
    const xv = xs[1];
    try testing.expectEqualSlices(u8, xw.t, xv.t);
    try testing.expectEqualSlices(u8, xw.s, xv.s);
    // On v, other requests land first.
    _ = try v.arrive(try signedBy(a, kk().stranger, "/oldwallet", "", "o1"));
    _ = try v.arrive(try signedBy(a, kk().stranger, "/oldwallet", "", "o2"));
    for ([_]*World{ w, v }, xs) |k, x| {
        try testing.expectEqual(Due.stepped, try k.due(x.s, DUE_AT));
        try testing.expectEqual(Due.stepped, try k.due(x.t, DUE_AT));
    }
    const rw = try stepRows(w.store(), a, xw.t);
    const rv = try stepRows(v.store(), a, xv.t);
    try testing.expectEqual(@as(usize, 3), rw.len);
    try testing.expect(rw[2].version.tick != rv[2].version.tick);
    try testing.expectEqualSlices(u8, rw[1].record, rv[1].record);
    const bw = try bodyOf(a, (try w.answerOf(xw.t)).answer);
    const bv = try bodyOf(a, (try v.answerOf(xv.t)).answer);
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

// ---------------------------------------------------------------- the `{image}` call (WP-K6b)
//
// The committed image cases of WP-K6a (boot_rules_test.zig's fixtures: images/default and the app
// copies under test/boot/) booted for real by an `{image}` call (plan-ka-stage5 C-2: the input object
// and the files' blobs on the call's given side) into an in-memory store, written as any call's,
// then asked for their routes, heads and grants.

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
    return m.value();
}

/// The boot call's answer as the tests read it: the instance made (its image record, its root
/// tree, the apps the image record installs), a refusal (its description), or a need (the entries
/// whose files were not handed).
const BootAnswer = struct { genesis: []const u8, tree: []const u8, apps: []const []const u8 };
const Booted = union(enum) { ok: BootAnswer, refused: []const u8, need: []const []const u8 };

/// An `{image}` call over `dst` (plan-ka-stage5 C-2), as a host makes it: the boot input object
/// (`args`) and every blob the source holds handed on the call's given side (read like any block,
/// written only if the call puts it), the call's time BOOT_TIME; its step written as any call's
/// (a read changed: called again).
fn bootInto(a: std.mem.Allocator, r: *runner.Runner, dst: *Mem, src: *bt.Mem, args: Value) !Booted {
    var given: Given = .empty;
    const ib = try cbor.block(a, args);
    try given.put(a, ib.cid, ib.bytes);
    var it = src.map.iterator();
    while (it.next()) |e| try given.put(a, e.key_ptr.*, e.value_ptr.*);
    const ix = try index.Index.init(testing.allocator, dst.backend());
    defer ix.deinit();
    const h = Host{ .a = a, .side = .{ .mem = dst }, .run = r, .peers = .{ .ctx = dst }, .ix = ix, .given = &given };
    var p = try h.pass(try inOf(a, "image", cbor.cidv(ib.cid), nsOf(.{ .sec = BOOT_TIME[0], .nsec = BOOT_TIME[1] })));
    _ = try h.write(&p);
    switch (p.out) {
        .commit => |c| {
            const g = Value.cidOf((try h.store().get(a, c.thread)).?.get("arrival").?.get("image")).?;
            const gr = (try h.store().get(a, g)).?;
            var apps = std.array_list.Managed([]const u8).init(a);
            if (gr.get("heads")) |hs| for (hs.map) |e| if (std.mem.endsWith(u8, e.key, "/app")) try apps.append(e.key[0 .. e.key.len - 4]);
            return .{ .ok = .{ .genesis = g, .tree = Value.cidOf(gr.get("tree")).?, .apps = apps.items } };
        },
        .response => |x| {
            if (x.status == 200) {
                const need = (try cbor.decode(a, x.body)).get("need").?.array;
                const out = try a.alloc([]const u8, need.len);
                for (need, out) |n, *o| o.* = Value.str(n).?;
                return .{ .need = out };
            }
            return .{ .refused = ((try refusalOf(a, x)) orelse return error.NotARefusal).reason };
        },
        .invalid => |why| return .{ .refused = why },
    }
}

/// A runner kept across boots, and the kernel's calls over a booted store while one is open.
const BootKern = struct {
    run: *runner.Runner,
    k: ?Kern = null,

    fn fresh() !BootKern {
        return .{ .run = try Kern.fresh() };
    }
    /// Calls over `dst` (a view of it: `view`).
    fn openOn(b: *BootKern, a: std.mem.Allocator, dst: *Mem, view: bool) !void {
        b.k = try Kern.over(b.run, a, dst, .{ .ctx = dst }, view);
    }
    fn close(b: *BootKern) void {
        if (b.k) |*k| k.close();
        b.k = null;
    }
    fn store(b: *BootKern) Store {
        return b.k.?.store();
    }
    fn host(b: *BootKern) Host {
        return b.k.?.host();
    }
};

fn booted(b: Booted) !BootAnswer {
    return switch (b) {
        .ok => |x| x,
        .refused => |why| {
            std.debug.print("unexpected refusal: {s}\n", .{why});
            return error.TestUnexpectedResult;
        },
        .need => return error.TestUnexpectedResult,
    };
}

fn expectRefusedEmpty(b: Booted, want: []const u8, dst: *Mem) !void {
    switch (b) {
        .refused => |why| if (std.mem.indexOf(u8, why, want) == null) {
            std.debug.print("refusal: {s}\ndoes not name: {s}\n", .{ why, want });
            return error.TestUnexpectedResult;
        },
        else => return error.TestUnexpectedResult,
    }
    try testing.expect((try newestStep(testing.allocator, dst)) == null);
    try testing.expectEqual(@as(u32, 0), dst.blocks.count());
}

/// The booted instance, as its calls read it: its route keys, in order.
fn routeKeys(a: std.mem.Allocator, k: *BootKern) ![]const []const u8 {
    const rows = try dispatch.current(a, k.store(), null);
    const out = try a.alloc([]const u8, rows.len);
    for (rows, out) |x, *o| o.* = try std.fmt.allocPrint(a, "{s} {s}", .{ @tagName(x.kind), x.key });
    return out;
}

fn expectWriterAt(a: std.mem.Allocator, k: *BootKern, dst: *Mem, ans: BootAnswer) !void {
    try k.openOn(a, dst, false);
    // Kernel-app stage 4 (M6): boot wrote ONE step — the first, tick 1, no parent, of the image's
    // thread ({kind: "thread", arrival: {image: <the boot answer's genesis>}}), method
    // `kernel.genesis`, ended: done, and nothing more is due.
    const l = (try k.store().latestStep(a)).?;
    try testing.expectEqual(@as(i64, 1), l.tick);
    const st = (try k.store().get(a, l.cid)).?;
    try testing.expect(st.get("parent") == null);
    try testing.expect(st.get("ended").?.bool);
    try testing.expectEqualStrings("kernel.genesis", Value.str((try k.store().get(a, Value.cidOf(st.get("kernel")).?)).?.get("method")).?);
    const it = Value.cidOf(st.get("thread")).?;
    try testing.expectEqualSlices(u8, ans.genesis, Value.cidOf((try k.store().get(a, it)).?.get("arrival").?.get("image")).?);
    try testing.expectEqualStrings("finished", (try k.host().answerOf(it)).state);
    try testing.expectEqual(Due.nothing, try k.host().due(it, DUE_AT));
    try testing.expectEqual(@as(usize, 1), try admittedCount(a, k.store()));
    try testing.expectEqualSlices(u8, ans.tree, (try heads.latest(a, k.store(), null, "main")).?);
    // Kernel-app stage 4: the image record's identity and handle are the instance's facts.
    const g = k.store().getOpt(a, ans.genesis).?;
    try testing.expect(logm.isGenesis(g));
    const me = (try scheduler.Runtime.selfOf(a, k.store(), null)).?;
    try testing.expectEqualSlices(u8, Value.bytesOf(g.get("identity")).?, me.identity);
    try testing.expectEqualStrings(Value.str(g.get("handle")).?, me.handle);
    try testing.expectEqual(g.get("defaults") == null, me.defaults == null);
}

test "K6b-1 the {image} call: the default image alone, and the overlay — booted, opened: routes, heads, genesis, no grants" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    var k = try BootKern.fresh();
    var src = bt.Mem.init(a);

    // The default image alone.
    var d1 = Mem.init(testing.allocator);
    defer d1.deinit();
    var img = try bt.image(a, &src, null);
    const x1 = try booted(try bootInto(a, k.run, &d1, &src, try bootArgs(a, img.items(), &.{})));
    try testing.expectEqual(@as(usize, 0), x1.apps.len);
    try testing.expectEqualStrings("bc25e6c54c1c21fe61ca1c50ae05eb9e4680b0db", try std.fmt.allocPrint(a, "{x}", .{@import("tree.zig").gitDigest(x1.tree).?}));
    try testing.expectEqual(@as(usize, 1), d1.arrived.items.len); // one write: the first step
    try expectWriterAt(a, &k, &d1, x1);
    const want1 = [_][]const u8{ "request /kernel/objects", "request /kernel/head", "request /kernel/route", "request /kernel/grant", "request /kernel/claim", "request /.well-known/auth" };
    const got1 = try routeKeys(a, &k);
    try testing.expectEqual(want1.len, got1.len);
    for (want1, got1) |w, g| try testing.expectEqualStrings(w, g);
    try testing.expect(!try grants.hasRoot(a, k.store(), null));
    k.close();

    // The overlay after the chain app (its submit row names chain.beef; the chain app holds the
    // host's chain service), regtest.
    var d2 = Mem.init(testing.allocator);
    defer d2.deinit();
    var ov = try bt.image(a, &src, "{\"install\": [\"../chain\", \"../overlay\"]}");
    const chain_app = try bt.entry(a, &src, "chain");
    const overlay = try bt.entry(a, &src, "overlay");
    const x2 = try booted(try bootInto(a, k.run, &d2, &src, try bootArgs(a, ov.items(), &.{ chain_app, overlay })));
    try testing.expectEqual(@as(usize, 2), x2.apps.len);
    try testing.expectEqualStrings("chain", x2.apps[0]);
    try testing.expectEqualStrings("overlay", x2.apps[1]);
    try expectWriterAt(a, &k, &d2, x2);
    const got2 = try routeKeys(a, &k);
    try testing.expectEqual(@as(usize, 6 + 4 + 10), got2.len);
    try testing.expectEqualStrings("request /chain/proof/", got2[6]);
    try testing.expectEqualStrings("request /overlay/submit", got2[6 + 4]);
    const rec_cid = (try heads.latest(a, k.store(), null, "overlay/app")).?;
    const rec = k.store().getOpt(a, rec_cid).?;
    try testing.expectEqualStrings("app", Value.str(rec.get("kind")).?);
    try testing.expectEqual(@as(usize, 4), rec.get("programs").?.map.len);
    for (rec.get("programs").?.map) |pe| {
        const pr = k.store().getOpt(a, pe.value.cid).?;
        try testing.expect(try k.store().has(pr.get("code").?.get("wasm").?.cid));
    }
    try testing.expect(try k.store().has(rec.get("tree").?.cid));
    try testing.expect(try grants.holdsService(a, k.store(), null, "chain", grants.CHAIN));
    try testing.expect(!try grants.holdsService(a, k.store(), null, "overlay", grants.CHAIN));
    const g2 = k.store().getOpt(a, x2.genesis).?;
    for ([_][]const u8{ "domain", "defaults" }) |x| try testing.expect(g2.get(x) == null); // the host's domain and network are no instance's facts
    try testing.expect((try scheduler.Runtime.selfOf(a, k.store(), null)).?.defaults == null);
    k.close();
}

test "K6b-2 the {image} call: chain + signer + wallet + swap with a read row — rows, programs, calls, services" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    var k = try BootKern.fresh();
    var src = bt.Mem.init(a);

    var d2 = Mem.init(testing.allocator);
    defer d2.deinit();
    const apps = [_]br.AppFiles{ try bt.entry(a, &src, "chain"), try bt.entry(a, &src, "signer"), try bt.entry(a, &src, "wallet"), try bt.entry(a, &src, "swap") };
    var swap = try bt.image(a, &src,
        \\{"install": ["../chain", "../signer", "../wallet", "../swap"],
        \\ "routes": [{"kind": "read", "path": "/", "prefix": true, "role": "anyone", "handler": "amm.config.serve", "root": "www", "index": "index.html"}]}
    );
    const x2 = try booted(try bootInto(a, k.run, &d2, &src, try bootArgs(a, swap.items(), &apps)));
    try expectWriterAt(a, &k, &d2, x2);
    try testing.expect(try grants.mayCall(a, k.store(), null, "amm", "signer", "*"));
    try testing.expect(try grants.mayCall(a, k.store(), null, "amm", "signer", "any name at all")); // "*": any
    try testing.expect(try grants.mayCall(a, k.store(), null, "amm", "wallet", "bsv"));
    try testing.expect(!try grants.mayCall(a, k.store(), null, "amm", "wallet", "bs"));
    try testing.expect(!try grants.mayCall(a, k.store(), null, "wallet", "amm", "bsv"));
    try testing.expect(try grants.holdsService(a, k.store(), null, "signer", "signer"));
    try testing.expect(try grants.holdsService(a, k.store(), null, "chain", "chain"));
    try testing.expect(!try grants.holdsService(a, k.store(), null, "amm", "chain"));
    try testing.expect(!try grants.holdsService(a, k.store(), null, "wallet", "signer"));
    // Stage S4: each a fact of its own: `kernel/call/<caller>/<callee>/<name, hex>`, `kernel/service/<caller>/<service>`.
    try testing.expectEqual(@as(usize, 1), (try k.store().events(a, .{ .name = "kernel/call/amm/signer/2a", .latest = true })).len);
    try testing.expectEqual(@as(usize, 1), (try k.store().events(a, .{ .name = "kernel/service/chain/chain", .latest = true })).len);
    const rows = try dispatch.current(a, k.store(), null);
    const last = rows[rows.len - 1].value;
    try testing.expectEqualStrings("www", Value.str(last.get("root")).?);
    // Stage 8: no kernel row answers a signing thread (its one step asks the wallet).
    for (rows) |r| try testing.expect(!std.mem.eql(u8, Value.str(r.value.get("handler")) orelse "", "kernel.sign"));
    try testing.expectEqualStrings("index.html", Value.str(last.get("index")).?);
    k.close();
}

test "K6b-3 the {image} call: grants at birth (no claim row); a view at the booted state; the same args, the same instance" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    var k = try BootKern.fresh();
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
    try testing.expectEqual(@as(usize, 5), keys.len);
    for (keys) |key| try testing.expect(!std.mem.eql(u8, key, "request /kernel/claim"));
    k.close();

    // A view at the booted state answers the same routes.
    try k.openOn(a, &d1, true);
    const vk = try routeKeys(a, &k);
    try testing.expectEqual(keys.len, vk.len);
    for (keys, vk) |x, y| try testing.expectEqualStrings(x, y);
    k.close();

    // Deterministic: the same arguments into another empty store, the same instance.
    var d2 = Mem.init(testing.allocator);
    defer d2.deinit();
    const x2 = try booted(try bootInto(a, k.run, &d2, &src, args));
    try testing.expectEqualSlices(u8, x1.genesis, x2.genesis);
    try testing.expectEqualSlices(u8, (try newestStep(a, &d1)).?, (try newestStep(a, &d2)).?);
}

test "K6b-4 the {image} call: exactly the blocks the instance uses go into dst; the source is not changed" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    const k = try BootKern.fresh();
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
    // Every git object in dst is one the plan names (the rest are the first step's records).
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

test "K6b-5 the {image} call: every refusal and a need leave dst without a block or a pointer; a store with a step is refused" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    const k = try BootKern.fresh();
    var src = bt.Mem.init(a);
    const chain = try bt.entry(a, &src, "chain");
    const overlay = try bt.entry(a, &src, "overlay");
    var img = try bt.image(a, &src, "{\"install\": [\"../chain\", \"../overlay\"]}");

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
    // Stage 8: a row naming the gone kernel operation `sign` (the old hand-in row).
    var signrow = try bt.image(a, &src,
        \\{"install": ["../chain"],
        \\ "routes": [{"kind": "request", "path": "/kernel/sign", "role": "user", "handler": "kernel.sign"}]}
    );
    try cases.append(.{ .args = try bootArgs(a, signrow.items(), &.{chain}), .want = "a kernel operation is objects, head, route, grant, claim, session or fuel" });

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
    try testing.expect((try newestStep(a, &d)) == null);
    try testing.expectEqual(@as(u32, 0), d.blocks.count());
    _ = try booted(try bootInto(a, k.run, &d, &src, try bootArgs(a, img.items(), &.{ chain, overlay })));

    // dst holds an instance: refused, its steps and blocks unchanged.
    const ptr = (try newestStep(a, &d)).?;
    const count = d.blocks.count();
    switch (try bootInto(a, k.run, &d, &src, try bootArgs(a, img.items(), &.{ chain, overlay }))) {
        .refused => |why| try testing.expectEqualStrings(scheduler.Runtime.DST_NOT_EMPTY, why),
        else => return error.TestUnexpectedResult,
    }
    try testing.expectEqualSlices(u8, ptr, (try newestStep(a, &d)).?);
    try testing.expectEqual(count, d.blocks.count());
}

test "K6b-6 the {image} call (WP-K2): its one write losing a condition is made again (one rerun) and lands once; refused by the store, it fails the boot — no step, no key" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    const k = try BootKern.fresh();
    var src = bt.Mem.init(a);
    var img = try bt.image(a, &src, null);
    const args = try bootArgs(a, img.items(), &.{});

    var d1 = Mem.init(testing.allocator);
    defer d1.deinit();
    d1.condition_lost = true;
    _ = try booted(try bootInto(a, k.run, &d1, &src, args));
    try testing.expectEqual(@as(usize, 1), d1.reruns);
    try testing.expectEqual(@as(usize, 1), d1.arrived.items.len);
    try testing.expectEqual(@as(usize, 1), d1.commits);

    var d2 = Mem.init(testing.allocator);
    defer d2.deinit();
    d2.refuse_at = 0;
    d2.refuse_with = error.Store;
    try testing.expectError(error.Store, bootInto(a, k.run, &d2, &src, args));
    try testing.expect((try newestStep(a, &d2)) == null);
    try testing.expectEqualStrings("", try keyDump(a, d2.backend()));
    // Booted again into it (nothing of the failed write there): made, one arrival write.
    _ = try booted(try bootInto(a, k.run, &d2, &src, args));
    try testing.expectEqual(@as(usize, 1), d2.arrived.items.len);
}

// ---------------------------------------------------------------- WP-K9: what an open costs

/// WP-K9: commits of plain `/proven` requests until the instance admitted `n` arrivals, its first
/// step counted (each its own body: the same request twice is one thread, kernel-app stage 1).
fn growTo(w: *World, n: usize) !void {
    const a = w.a();
    var have = try admittedCount(a, w.store());
    while (have < n) : (have += 1) _ = try w.arrive(try plain(a, "/proven", try std.fmt.allocPrint(a, "k9-{d}", .{have})));
}

/// WP-K9 (plan-ka-stage5: nothing is opened — what every call reads before its arrival's own work):
/// the blocks a call that finds nothing to do (a due call naming no thread: 204) reads over `w`'s
/// store — the index's load and the instance's self.
fn openReads(w: *World) !usize {
    const a = w.a();
    const before = w.mem.gets;
    const none = (try cbor.block(a, cbor.string("no thread"))).cid;
    try testing.expectEqual(Due.nothing, try w.due(none, DUE_AT));
    return w.mem.gets - before;
}

/// WP-K9: the bound on the blocks a call reads before its arrival's work (its position from keys,
/// no block) — the instance's self by its facts, and what the call's opening reads besides.
const OPEN_BOUND = 8;

test "WP-K9: a call's opening reads at most 8 blocks whatever the number of steps — at 3, 64 and 1,100 requests; never a read of every step" {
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

test "WP-K9: a view's admitting call finds the instance's self by its facts — selfOf, and the admitting call, read no more at 1,100 requests than at 3 but for the maps' depth" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    var reads: [2]usize = undefined;
    var selfs: [2]usize = undefined;
    for ([_]usize{ 3, 1100 }, 0..) |n, i| {
        try growTo(w, n);
        var k = try Kern.view(w.run, w);
        defer k.close();
        const g0 = w.mem.gets;
        _ = (try scheduler.Runtime.selfOf(a, k.store(), null)).?;
        selfs[i] = w.mem.gets - g0;
        const c0 = w.mem.gets;
        _ = try k.check(a, try w.arrival(try plain(a, "/proven", "view"), 0));
        reads[i] = w.mem.gets - c0;
    }
    try testing.expect(selfs[1] <= selfs[0] + 8);
    try testing.expect(reads[1] <= reads[0] + 8);
}

test "kernel-app stage 4: selfOf — a store with no first step has no self" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    var m = Mem.init(testing.allocator);
    defer m.deinit();
    const ix = try index.Index.init(testing.allocator, m.backend());
    defer ix.deinit();
    try testing.expect((try scheduler.Runtime.selfOf(a, ix.store(), null)) == null);
}

test "WP-K9: a call's opening reads the same blocks with 0 and with 200 threads waiting (on a signing thread not yet run)" {
    const w = try signWorld(true);
    defer w.deinit();
    const a = w.a();
    const none = try openReads(w);
    // One signing thread not yet run (its due call not made), and 200 requests waiting on it (each
    // stated it waits: `kernel/await/<it>`): the open reads none of them.
    const ck = try commitOnly(w, try signedBy(a, kk().stranger, "/sign", try sigFrame(a), "k9s"));
    try testing.expectEqual(Due.stepped, try w.due(ck.thread, DUE_AT));
    const x = .{ .s = try awaitedOf(w, ck.thread) };
    var nonce: [16]u8 = undefined;
    for (0..200) |i| {
        const c = try w.arrive(try signedBy(a, kk().stranger, "/awaitthread", x.s, try std.fmt.bufPrint(&nonce, "k9w{d}", .{i})));
        try testing.expectEqualStrings("waiting", c.state);
    }
    try testing.expect((try w.store().events(a, .{ .name = try logm.awaitFactName(a, x.s) })).len >= 200);
    const many = try openReads(w);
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

/// The record with these headers added to its own (a name it holds already: replaced).
fn withMoreHeaders(a: std.mem.Allocator, rec: Value, hs: []const [2][]const u8) !Value {
    var h = cbor.MapBuilder.init(a);
    for (rec.get("payload").?.get("headers").?.map) |e| try h.put(e.key, e.value);
    for (hs) |x| try h.put(x[0], S(x[1]));
    var p = cbor.MapBuilder.init(a);
    for (rec.get("payload").?.map) |e| try p.put(e.key, if (std.mem.eql(u8, e.key, "headers")) h.value() else e.value);
    var r = cbor.MapBuilder.init(a);
    for (rec.map) |e| try r.put(e.key, if (std.mem.eql(u8, e.key, "payload")) p.value() else e.value);
    return r.value();
}

/// What a host hands in (names lower-cased, as the host gives them): headers a BRC-104 request signs
/// and headers it does not.
const k10_extras = [_][2][]const u8{
    .{ "cookie", "a=1" },        .{ "user-agent", "Go-http-client/1.1" }, .{ "content-type", "application/cbor; charset=x" },
    .{ "x-bsv-topic", "T" },     .{ "x-aggregation", "yes" },             .{ "if-none-match", "\"e\"" },
    .{ "accept-encoding", "gzip" },
};
/// What the brc104 door keeps of them: the signed set.
const k10_kept = [_][2][]const u8{ .{ "content-type", "application/cbor; charset=x" }, .{ "x-bsv-topic", "T" } };

fn expectHeaders(hs: ?Value, want: []const [2][]const u8) !void {
    const m = hs orelse return error.NoHeaders;
    try testing.expectEqual(want.len, m.map.len);
    for (want) |x| try testing.expectEqualStrings(x[1], Value.str(m.get(x[0])) orelse return error.Missing);
}

test "doors: the default door (a row that names none) keeps the request whole — every header reaches the checks, the stored request and the handler; the stored record is the request as it arrived, and its hash the thread's" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    // A row with checks: what they were handed and the stored record carry every header.
    const rec = try withHeaders(a, try plain(a, "/passed", "raw"), &k10_extras);
    const c = try w.check(rec);
    try testing.expect(c == .ready);
    try expectHeaders((try c.ready.request(a)).get("payload").?.get("headers"), &k10_extras);
    const o = try w.commit(c.ready);
    try testing.expect(o == .committed);
    const ed = try admDoor(w.store(), a, o.committed.admitted);
    try testing.expectEqualSlices(u8, try cbor.cidOfValue(a, rec), try admRequest(w.store(), a, o.committed.admitted));
    try testing.expect(ed.get("received") == null);
    try testing.expect(ed.get("principal") == null and ed.get("unique") == null);
    // The handler's input and the stored record: /proven (a check that passes, the handler `handle`).
    const p = try w.arrive(try withHeaders(a, try plain(a, "/proven", "x"), &k10_extras));
    try testing.expectEqualStrings("finished", p.state);
    const named = try admRequest(w.store(), a, p.admitted);
    try testing.expectEqualSlices(u8, try cbor.cidOfValue(a, try withHeaders(a, try plain(a, "/proven", "x"), &k10_extras)), named);
    try expectHeaders((try w.store().get(a, named)).?.get("payload").?.get("headers"), &k10_extras);
    // The thread's opening holds that record's hash (bytes, no copy); its steps carry the link.
    const origin = (try w.store().get(a, p.thread.?)).?;
    try testing.expectEqualSlices(u8, named, Value.bytesOf(origin.get("arrival").?.get("request")).?);
    try testing.expect((try lastOf(w.store(), a, p.thread.?)).get("request") == null);
    // The same body with other headers is another request: another thread.
    const q = try w.arrive(try withHeaders(a, try plain(a, "/proven", "x"), &.{.{ "user-agent", "other" }}));
    try testing.expect(!std.mem.eql(u8, p.thread.?, q.thread.?));
}

test "doors: a brc104 request at a brc104 row verifies over exactly what it signed and is stored with the signed headers only; the same request with other unsigned headers is a replay" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    const rid = [_]u8{7} ** 32; // brc104By's requestId
    var hs: [k10_kept.len]authfetch.Header = undefined;
    for (k10_kept, 0..) |x, i| hs[i] = .{ .name = x[0], .value = x[1] };
    const signed_bytes = try authfetch.requestPayload(a, &rid, "POST", "/b/admin", "", &hs, "");
    const bare = try withMoreHeaders(a, try brc104By(a, kk().admin, "/b/admin", try w.sid(kk().admin, "server-nonce"), true), &k10_extras);
    // Signed over another payload: refused (the payload is what is checked).
    const no = try w.check(try brc104SignedOver(a, bare, kk().admin, try authfetch.requestPayload(a, &rid, "POST", "/b/admin", "", &.{.{ .name = "x-bsv-topic", .value = "U" }}, "")));
    try testing.expect(no == .refused and no.refused.status == 401);
    // Signed as a client signs it — over the signed headers alone: admitted, its principal the
    // client; stored with the kept headers and the signature part the door read from the headers.
    const base = try brc104Signed(a, bare, kk().admin);
    try testing.expectEqualSlices(u8, signed_bytes, try brc104Bytes(a, base));
    const c = try w.arrive(base);
    try testing.expectEqualStrings("finished", c.state);
    const ed = try admDoor(w.store(), a, c.admitted);
    try testing.expectEqualSlices(u8, &kk().admin.public, Value.bytesOf(ed.get("principal")).?);
    try testing.expectEqualStrings("kernel.brc104", Value.str(ed.get("scheme")).?);
    const named = (try admRequest(w.store(), a, c.admitted));
    try testing.expectEqualSlices(u8, try cbor.cidOfValue(a, try brc104Stored(a, base)), named);
    const stored = (try w.store().get(a, named)).?;
    try expectHeaders(stored.get("payload").?.get("headers"), &k10_kept);
    try testing.expectEqualStrings("brc104", Value.str(stored.get("signature").?.get("scheme")).?);
    try testing.expectEqualSlices(u8, &kk().admin.public, Value.bytesOf(stored.get("signature").?.get("identityKey")).?);
    // The same signed request, other unsigned headers: refused as a replay.
    const again = try w.check(try withMoreHeaders(a, base, &.{ .{ "cookie", "b=2" }, .{ "accept", "*/*" } }));
    try testing.expect(again == .refused and std.mem.eql(u8, again.refused.code.?, "ERR_REPLAYED"));
    // Malformed auth headers: 400 at the door, nothing written.
    const bad = try w.check(try withMoreHeaders(a, base, &.{.{ "x-bsv-auth-request-id", "short" }}));
    try testing.expect(bad == .refused and bad.refused.status == 400);
    try testing.expectEqualStrings("ERR_AUTH_MALFORMED", bad.refused.code.?);
}

test "doors: a signed request at the default door is taken whole — every header in it is signed; it verifies and is stored with them all" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    const p = (try withHeaders(a, try plain(a, "/user", "hi"), &k10_extras)).get("payload").?;
    const rec = try signedOver(a, kk().stranger, p, "k10-signed");
    const c = try w.arrive(rec);
    try testing.expectEqualStrings("finished", c.state);
    const ed = try admDoor(w.store(), a, c.admitted);
    try testing.expectEqualSlices(u8, &kk().stranger.public, Value.bytesOf(ed.get("principal")).?);
    try testing.expectEqualSlices(u8, try cbor.cidOfValue(a, rec), (try admRequest(w.store(), a, c.admitted)));
    const hs = (try w.store().get(a, (try admRequest(w.store(), a, c.admitted)))).?.get("payload").?.get("headers").?;
    try expectHeaders(hs, &k10_extras);
    // The opening holds the record's hash; the thread's steps carry the package's link.
    try testing.expectEqualSlices(u8, (try admRequest(w.store(), a, c.admitted)), Value.bytesOf((try w.store().get(a, c.thread.?)).?.get("arrival").?.get("request")).?);
    try testing.expect((try lastOf(w.store(), a, c.thread.?)).get("request") == null);
}

// ---------------------------------------------------------------- WP-K12: the replay key over what is signed

/// The record with one field of its signature set to `v`: of its signature part (the default door's)
/// when it has one, else of its x-bsv-auth-* headers (`x-bsv-auth-<key>`; bytes as hex).
fn withSig(a: std.mem.Allocator, rec: Value, key: []const u8, v: Value) !Value {
    var r = cbor.MapBuilder.init(a);
    if (rec.get("signature")) |sig| {
        var s = cbor.MapBuilder.init(a);
        for (sig.map) |e| try s.put(e.key, e.value);
        try s.put(key, v);
        for (rec.map) |e| try r.put(e.key, if (std.mem.eql(u8, e.key, "signature")) s.value() else e.value);
        return r.value();
    }
    const p = rec.get("payload").?;
    var h = cbor.MapBuilder.init(a);
    for (p.get("headers").?.map) |e| try h.put(e.key, e.value);
    const name = try std.fmt.allocPrint(a, "x-bsv-auth-{s}", .{if (std.mem.eql(u8, key, "version")) "version" else key});
    try h.put(name, if (v == .bytes) cbor.string(try std.fmt.allocPrint(a, "{x}", .{v.bytes})) else v);
    var pm = cbor.MapBuilder.init(a);
    for (p.map) |e| try pm.put(e.key, if (std.mem.eql(u8, e.key, "headers")) h.value() else e.value);
    for (rec.map) |e| try r.put(e.key, if (std.mem.eql(u8, e.key, "payload")) pm.value() else e.value);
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

/// The default door's replay key of a signed record (door.zig fullReplayKey).
fn signedKey(a: std.mem.Allocator, rec: Value) ![]u8 {
    return doorm.fullReplayKey(a, doorm.signedPart(rec.get("signature").?).ok, rec.get("payload").?);
}

test "skein next (WP-K12): one brc104 request is admitted once — a content-type parameter copy and a re-encoded signature are each 409; two honest requests that differ in their nonce pair are both admitted" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    const base = try brc104Signed(a, try withMoreHeaders(a, try brc104By(a, kk().admin, "/b/admin", try w.sid(kk().admin, "server-nonce"), true), &.{.{ "content-type", "application/cbor" }}), kk().admin);
    const first = try w.arrive(base);
    try testing.expectEqualStrings("finished", first.state);
    // The admitting step's door names the replay key: the CID of what the signature covers.
    const ed = try admDoor(w.store(), a, first.admitted);
    try testing.expectEqualSlices(u8, (try doorm.brc104ReplayKey(a, try brc104Stored(a, base))).?, Value.cidOf(ed.get("unique")).?);
    const sig_der = try a.alloc(u8, authHeader(base, "x-bsv-auth-signature").len / 2);
    _ = try std.fmt.hexToBytes(sig_der, authHeader(base, "x-bsv-auth-signature"));
    const copies = [_]Value{
        try withMoreHeaders(a, base, &.{.{ "content-type", "application/cbor; charset=x" }}), // the signature covers the media type only
        try withSig(a, base, "signature", .{ .bytes = try otherS(a, sig_der) }), // the other-S copy: it verifies (below)
    };
    // The other-S copy verifies (bsvz's verifySignature takes either S) …
    try testing.expect((try doorm.brc104(a, .{ .ctx = &w.wallet, .call = Wallet.call }, try brc104Stored(a, copies[1]))) == .ok);
    // … and every copy is the same signed request: refused.
    for (copies) |c| {
        try testing.expect(!std.mem.eql(u8, try cbor.cidOfValue(a, c), try cbor.cidOfValue(a, base))); // another record
        const r = try w.check(c);
        try testing.expect(r == .refused and std.mem.eql(u8, r.refused.code.?, "ERR_REPLAYED"));
    }
    // Another nonce pair is another signed request: admitted.
    const other = try w.arrive(try brc104Signed(a, try withMoreHeaders(a, try brc104By(a, kk().admin, "/b/admin", try w.sid(kk().admin, "server-nonce-2"), true), &.{.{ "content-type", "application/cbor" }}), kk().admin));
    try testing.expectEqualStrings("finished", other.state);
}

test "skein next (WP-K12): a request signed for the default door is admitted once — its other-S copy verifies and is 409" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    const rec = try signedOver(a, kk().stranger, (try plain(a, "/user", "hi")).get("payload").?, "k12-signed");
    const c = try w.arrive(rec);
    try testing.expectEqualStrings("finished", c.state);
    const flipped = try withSig(a, rec, "signature", .{ .bytes = try otherS(a, Value.bytesOf(rec.get("signature").?.get("signature")).?) });
    try testing.expect(!std.mem.eql(u8, try cbor.cidOfValue(a, flipped), try cbor.cidOfValue(a, rec)));
    // The copy verifies (bsvz's verifySignature takes either S) …
    try testing.expect((try doorm.full(a, null, &kk().instance.public, doorm.signedPart(flipped.get("signature").?).ok, flipped.get("payload").?)) == .ok);
    // … and is the same signed request: refused.
    const r = try w.check(flipped);
    try testing.expect(r == .refused and std.mem.eql(u8, r.refused.code.?, "ERR_REPLAYED"));
}

test "doors: the default door's signature part — counterparty anyone verified with public keys alone, at two instances (admitted once at each); counterparty this instance's key: the wallet derives the sender's key; another key: 401; a field missing: 400; tampered: 401; no part: no sender, the role decides" {
    const w1 = try world(true);
    defer w1.deinit();
    const w2 = try world(true);
    defer w2.deinit();
    const a = w1.a();
    const pl = (try plain(a, "/user", "hi")).get("payload").?;
    // Anyone: verified at either instance, no wallet asked; admitted once at each.
    const st = try signedOverTo(a, kk().stranger, null, pl, "anyone-1");
    for ([_]*World{ w1, w2 }) |w| {
        const calls = w.wallet.calls;
        const c = try w.arrive(st);
        try testing.expectEqualStrings("finished", c.state);
        try testing.expectEqual(calls, w.wallet.calls);
        const d = try admDoor(w.store(), a, c.admitted);
        try testing.expectEqualSlices(u8, &kk().stranger.public, Value.bytesOf(d.get("principal")).?);
        try testing.expectEqualStrings("kernel.full", Value.str(d.get("scheme")).?);
        try testing.expectEqualSlices(u8, try signedKey(a, st), Value.cidOf(d.get("unique")).?);
        const r = try w.check(st);
        try testing.expect(r == .refused and std.mem.eql(u8, r.refused.code.?, "ERR_REPLAYED"));
    }
    // This instance's key: the wallet is asked for the sender's child key (getPublicKey, 8) and the
    // kernel verifies; admitted.
    const to_me = try signedOverTo(a, kk().stranger, &kk().instance.public, pl, "to-instance-1");
    const before = w1.wallet.n_codes;
    const m = try w1.arrive(to_me);
    try testing.expectEqualStrings("finished", m.state);
    try testing.expectEqualSlices(u8, &.{8}, w1.wallet.sent()[before..]);
    try testing.expectEqualSlices(u8, &kk().stranger.public, Value.bytesOf((try admDoor(w1.store(), a, m.admitted)).get("principal")).?);
    // … with no wallet to derive with: 401.
    {
        w2.wallet.down = true;
        defer w2.wallet.down = false;
        const r = try w2.check(try signedOverTo(a, kk().stranger, &kk().instance.public, pl, "to-instance-2"));
        try testing.expect(r == .refused and r.refused.status == 401);
    }
    // Another key: it cannot be verified here, 401.
    const elsewhere = try w1.check(try signedOverTo(a, kk().stranger, &kk().admin.public, pl, "addressed"));
    try testing.expect(elsewhere == .refused and elsewhere.refused.status == 401);
    try testing.expectEqualStrings("full: the counterparty is another key (only anyone or this instance's key can be verified here)", elsewhere.refused.reason);
    // A field missing: 400.
    for ([_][]const u8{ "sender", "protocol", "keyID", "counterparty", "signature" }) |k| {
        const full = try signedOverTo(a, kk().stranger, null, pl, "missing");
        var sm = cbor.MapBuilder.init(a);
        for (full.get("signature").?.map) |e| if (!std.mem.eql(u8, e.key, k)) try sm.put(e.key, e.value);
        var rm = cbor.MapBuilder.init(a);
        try rm.put("kind", S("request"));
        try rm.put("payload", pl);
        try rm.put("signature", sm.value());
        const r = try w1.check(rm.value());
        try testing.expect(r == .refused and r.refused.status == 400);
        try testing.expectEqualStrings("ERR_AUTH_MALFORMED", r.refused.code.?);
    }
    // Tampered (another key ID than signed): 401.
    const tampered = try withSig(a, try signedOverTo(a, kk().stranger, null, pl, "kid-a"), "keyID", S("kid-b"));
    const t = try w1.check(tampered);
    try testing.expect(t == .refused and t.refused.status == 401);
    try testing.expectEqualStrings("full: the signature does not verify", t.refused.reason);
    // No part: no sender — a `user` row refuses 401; an `anyone` row's checks decide.
    const none = try w1.check(try plain(a, "/user", "hi"));
    try testing.expect(none == .refused and none.refused.status == 401);
    try testing.expectEqualStrings("ERR_UNAUTHORIZED", none.refused.code.?);
}

test "doors: a signature the row's door does not prove gives no sender, and the role decides — a brc104 request at a default-door row, a default signature part at a brc104 row" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    const sid = try w.sid(kk().admin, "cross");
    // A brc104 request at /user (the default door): its auth headers are only headers; no sender.
    const b = try w.check(try brc104By(a, kk().admin, "/user", sid, true));
    try testing.expect(b == .refused and b.refused.status == 401);
    try testing.expectEqualStrings("ERR_UNAUTHORIZED", b.refused.code.?);
    // At /proven (anyone, a check): admitted, no principal, every header stored.
    const pb = try w.arrive(try brc104By(a, kk().admin, "/proven", sid, true));
    try testing.expectEqualStrings("finished", pb.state);
    const pd = try admDoor(w.store(), a, pb.admitted);
    try testing.expect(pd.get("principal") == null and pd.get("unique") == null);
    try testing.expect((try w.store().get(a, try admRequest(w.store(), a, pb.admitted))).?.get("payload").?.get("headers").?.get("x-bsv-auth-signature") != null);
    // A default signature part at /b/user (the brc104 door): no sender, 401.
    const s = try w.check(try signedBy(a, kk().stranger, "/b/user", "hi", "cross-1"));
    try testing.expect(s == .refused and s.refused.status == 401);
    try testing.expectEqualStrings("ERR_UNAUTHORIZED", s.refused.code.?);
    // At /b/refused (anyone, the brc104 door): let in with no sender, the checks decide (418), the
    // record stored with no signature part — the door read none from the headers.
    const sr = try w.check(try signedBy(a, kk().stranger, "/b/refused", "hi", "cross-2"));
    try testing.expect(sr == .refused and sr.refused.status == 418);
}

// ---------------------------------------------------------------- the chain slice: the one read (K-2)
//
// `events` with a `source`: the chain area, `chain`, through the host's gate (here the test Mem's
// `sources`); a handle is no source (no instance reads another). The chain's facts as the host
// writes them: `v ‖ name ‖ 0 ‖ version`, the version an 8-byte big-endian counter per fact from 1. A
// check, a read and a kernel call read the chain; a step is refused it.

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
        // A delivery from an instance is passed in as a request to its route: request rows.
        try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/heard") }, .{ "role", S("anyone") }, .{ "checks", try strs(a, &.{"next.main.pass"}) }, .{ "handler", S("next.main.event") } }),
        try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/heard2") }, .{ "role", S("anyone") }, .{ "checks", try strs(a, &.{"next.main.pass"}) }, .{ "handler", S("next.main.event") } }),
        try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/heardno") }, .{ "role", S("anyone") }, .{ "checks", try strs(a, &.{"next.main.reject"}) }, .{ "handler", S("next.main.event") } }),
        try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/heardans") }, .{ "role", S("anyone") }, .{ "checks", try strs(a, &.{"next.main.answers"}) }, .{ "handler", S("next.main.event") } }),
        try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/heardu") }, .{ "role", S("user") }, .{ "checks", try strs(a, &.{"next.main.pass"}) }, .{ "handler", S("next.main.event") } }),
        try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/hearda") }, .{ "role", S("next.admin") }, .{ "checks", try strs(a, &.{"next.main.pass"}) }, .{ "handler", S("next.main.event") } }),
    });
    return rs.items;
}

/// A world reading the chain area (`chain`: a Mem the test writes facts into), beside another world,
/// `peer`, whose facts reach it only as deliveries (its host serves no source by a handle).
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
        return .{ .w = w, .peer = peer, .chain = chain };
    }
    fn deinit(r: *ReadWorld) void {
        r.w.deinit();
        r.peer.deinit();
        r.chain.deinit();
        testing.allocator.destroy(r.chain);
    }
};

/// A read row at `path` whose handler `next.main.srcevents` reads by its frame `q` (plan-ka-stage5
/// D-8: a read-only route in the place of the kernel's `call` op).
fn srcRow(a: std.mem.Allocator, path: []const u8, q: Value) !Value {
    return row(a, &.{ .{ "kind", S("read") }, .{ "path", S(path) }, .{ "role", S("anyone") }, .{ "handler", S("next.main.srcevents") }, .{ "frame", q } });
}

/// The read at `path` (a srcRow): what it answered ({rows} | {error}).
fn srcCall(w: *World, path: []const u8) !Value {
    const a = w.a();
    const rd = try w.check(try plain(a, path, ""));
    if (rd != .read) return error.NotARead;
    try testing.expectEqual(@as(i128, 200), rd.read.answer.status);
    return cbor.decode(a, rd.read.answer.body);
}

/// The chain slice (K-2): the queries the test reads, each at its read row `/srcq/<i>`.
fn srcQueries(a: std.mem.Allocator) ![]const Value {
    const T = Value{ .bool = true };
    return a.dupe(Value, &.{
        try query(a, &.{ .{ "source", S("chain") }, .{ "name", S("chain/tip") } }),
        try query(a, &.{ .{ "source", S("chain") }, .{ "name", S("chain/tip") }, .{ "latest", T } }),
        try query(a, &.{ .{ "source", S("chain") }, .{ "name", S("chain/tip") }, .{ "after", .{ .bytes = try be8(a, 1) } } }),
        try query(a, &.{ .{ "source", S("chain") }, .{ "name", S("chain/tip") }, .{ "limit", cbor.int(1) } }),
        try query(a, &.{ .{ "source", S("chain") }, .{ "prefix", S("chain/") }, .{ "latest", T } }),
        try query(a, &.{ .{ "source", S("chain") }, .{ "name", S("chain/tip") }, .{ "after", try query(a, &.{ .{ "tick", cbor.int(1) }, .{ "i", cbor.int(0) } }) } }),
        try query(a, &.{ .{ "source", S("nobody") }, .{ "name", S("x") } }),
        try query(a, &.{ .{ "source", S("a/b") }, .{ "name", S("x") } }),
        try query(a, &.{ .{ "source", S("peer") }, .{ "name", S("next/ping") } }),
    });
}

/// The in-step clock probe (test/call/clock.wasm) run as a handler step at 1 ms (kernel-app fuel
/// stage): its fuel (the step's `fuel`) and its two clock readings (the step's kept stderr: a read
/// inside a step is the step's time plus 1 ns per fuel unit used so far), pinned here and in the Go
/// host's TestClockAdvancesWithFuel (gohost/kernel/kernel_test.go) — the same program counts the same
/// on every host, and the clock moves with the fuel.
const CLOCK_FUEL: u64 = 80517;
const CLOCK_READ = "1000020 1080031";

/// Kernel-app fuel stage: a world whose app `name` is these module bytes, a read row `/<name>` and a
/// request row `/<name>step` (role user) running its `f`.
fn fuelWorld(name: []const u8, bytes: []const u8) !*World {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const al = arena.allocator();
    const h = try std.fmt.allocPrint(al, "{s}.{s}.f", .{ name, name });
    var rs = std.array_list.Managed(Value).init(al);
    try rs.appendSlice(try startRows(al));
    try rs.append(try row(al, &.{ .{ "kind", S("read") }, .{ "path", S(try std.fmt.allocPrint(al, "/{s}", .{name})) }, .{ "role", S("anyone") }, .{ "handler", S(h) } }));
    try rs.append(try row(al, &.{ .{ "kind", S("request") }, .{ "path", S(try std.fmt.allocPrint(al, "/{s}step", .{name})) }, .{ "role", S("user") }, .{ "handler", S(h) } }));
    return World.initExtra(testing.allocator, rs.items, true, &.{}, null, .{ .wasms = &.{.{ .name = name, .bytes = bytes }} });
}

/// The call time 1 ms (the old `call`'s `now` 1), ns.
const AT_1MS = 1_000_000;

test "fuel (kernel-app fuel stage): clock.wasm's run uses the pinned fuel and reads the pinned times (a handler step's `fuel` and stderr, at 1 ms); run by a read row its empty stdout (no {status, body}) is answered 500" {
    const wasm = try std.Io.Dir.cwd().readFileAlloc(testing.io, "test/call/clock.wasm", testing.allocator, .limited(1 << 22));
    defer testing.allocator.free(wasm);
    const w = try fuelWorld("clock", wasm);
    defer w.deinit();
    const a = w.a();
    // A handler step running clock.wasm: its output is no step output (it ends failed), its fuel kept.
    const c = try w.arriveEv(try reqIn(a, try signedBy(a, kk().stranger, "/clockstep", "", "clk1"), 0, cbor.int(AT_1MS)));
    try testing.expectEqualStrings("errored", c.state);
    const st = try lastOf(w.store(), a, c.thread.?);
    try testing.expectEqual(@as(i128, CLOCK_FUEL), Value.intOf(st.get("fuel")).?);
    const err_out = Value.bytesOf((try w.store().get(a, Value.cidOf(st.get("stderr")).?)).?).?;
    try testing.expectEqualStrings(CLOCK_READ, err_out);
    // A read row at 1 ms: the kernel answers that its stdout is no answer.
    const r = try w.enter(try reqIn(a, try plain(a, "/clock", ""), 0, cbor.int(AT_1MS)));
    try testing.expect(r == .read);
    try testing.expectEqual(@as(i128, 500), r.read.answer.status);
    try testing.expectEqualStrings("the read's handler answered no {status, body}", Value.str((try cbor.decode(a, r.read.answer.body)).get("error")).?);
}

test "fuel (kernel-app fuel stage): a program the fuel compiler refuses installs, and its first run fails with the compiler's text (a read row's answer), using no fuel (a handler step's `fuel`)" {
    // A tag section (exceptions): a wasm feature the compiler does not count.
    const wasm = [_]u8{ 0, 0x61, 0x73, 0x6d, 1, 0, 0, 0, 1, 4, 1, 0x60, 0, 0, 13, 3, 1, 0, 0 };
    const w = try fuelWorld("tagged", &wasm);
    defer w.deinit();
    const a = w.a();
    const r = try w.check(try plain(a, "/tagged", ""));
    try testing.expect(r == .read);
    try testing.expectEqual(@as(i128, 500), r.read.answer.status);
    try testing.expectEqualStrings(TAGGED_REFUSED, Value.str((try cbor.decode(a, r.read.answer.body)).get("error")).?);
    const c = try w.arrive(try signedBy(a, kk().stranger, "/taggedstep", "", "tg1"));
    try testing.expectEqualStrings("errored", c.state);
    try testing.expectEqual(@as(i128, 0), Value.intOf((try lastOf(w.store(), a, c.thread.?)).get("fuel")).?);
}

/// What a call of a program the fuel compiler refuses records — the same text on every host
/// (gohost/kernel kernel_test.go taggedRefused).
const TAGGED_REFUSED = "call f: WebAssembly.compile(): a wasm feature the fuel compiler does not count (exceptions, GC, typed function references, memory64, components)";

// ---------------------------------------------------------------- the step as an app reads it

/// plan-ka-step-contract: the start rows, the app `clock` (clock.wasm: a request row `/clockstep`,
/// role user) and a read row `/facts` whose handler (next.wasm's srcevents) reads the `facts` the
/// request's body names — an app's read of the instance's facts, as any app reads them.
fn contractWorld(clock: []const u8) !*World {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const al = arena.allocator();
    var rs = std.array_list.Managed(Value).init(al);
    try rs.appendSlice(try startRows(al));
    try rs.append(try row(al, &.{ .{ "kind", S("request") }, .{ "path", S("/clockstep") }, .{ "role", S("user") }, .{ "handler", S("clock.clock.f") } }));
    try rs.append(try row(al, &.{ .{ "kind", S("read") }, .{ "path", S("/facts") }, .{ "role", S("anyone") }, .{ "handler", S("next.main.srcevents") } }));
    try rs.append(try row(al, &.{ .{ "kind", S("request") }, .{ "path", S("/stateid") }, .{ "role", S("user") }, .{ "handler", S("next.main.handle") } }));
    return World.initExtra(testing.allocator, rs.items, true, &.{}, null, .{ .wasms = &.{.{ .name = "clock", .bytes = clock }} });
}

/// The rows an app's `facts` read of `q` answers (the read row `/facts`).
fn appFacts(w: *World, q: Value) ![]const Value {
    const a = w.a();
    const rd = try w.check(try plain(a, "/facts", try cbor.encode(a, q)));
    try testing.expect(rd == .read);
    try testing.expectEqual(@as(i128, 200), rd.read.answer.status);
    const b = try cbor.decode(a, rd.read.answer.body);
    if (b.get("error")) |e| {
        std.debug.print("facts: {s}\n", .{Value.str(e) orelse "?"});
        return error.FactsFailed;
    }
    return b.get("rows").?.array;
}

/// The step at `tick` as an app reads it: `kernel/step` after {tick, i: -1}, limit 1.
fn appStepAt(w: *World, tick: i128) !Value {
    const a = w.a();
    const rows = try appFacts(w, try query(a, &.{ .{ "name", S(logm.STEP_FACT) }, .{ "after", try query(a, &.{ .{ "tick", cbor.int(tick) }, .{ "i", cbor.int(-1) } }) }, .{ "limit", cbor.int(1) } }));
    try testing.expectEqual(@as(usize, 1), rows.len);
    try testing.expectEqual(tick, Value.intOf(rows[0].get("version").?.get("tick")).?);
    try testing.expectEqual(@as(i128, 0), Value.intOf(rows[0].get("version").?.get("i")).?);
    return rows[0].get("record").?;
}

/// Thread `t`'s first row as an app reads it (`kernel/thread/<t>`, limit 1): the row.
fn appThreadFirst(w: *World, t: []const u8) !Value {
    const a = w.a();
    const rows = try appFacts(w, try query(a, &.{ .{ "name", S(try logm.threadFactName(a, t)) }, .{ "limit", cbor.int(1) } }));
    try testing.expectEqual(@as(usize, 1), rows.len);
    return rows[0];
}

/// What the kernel keeps as its own (the kernel part's names, the door's): none in a view.
fn expectContractOnly(v: Value) !void {
    for ([_][]const u8{ "kernel", "door", "passed", "method", "vars", "vars_in", "launched", "end", "stderr", "request", "checks", "principal" }) |k|
        try testing.expect(v.get(k) == null);
    const arr = v.get("arrival").?;
    if (arr.get("request")) |r| for ([_][]const u8{ "passed", "door", "checks", "principal", "signature" }) |k| try testing.expect(r.get(k) == null);
}

test "plan-ka-step-contract: an app reads a step by a fact's version (kernel/step after {tick, -1}, limit 1) — its time, its fuel, its own arrival; the thread's first step holds the request, its sender and body (signed, brc104, unsigned); the kernel's own part is not handed" {
    const wasm = try std.Io.Dir.cwd().readFileAlloc(testing.io, "test/call/clock.wasm", testing.allocator, .limited(1 << 22));
    defer testing.allocator.free(wasm);
    const w = try contractWorld(wasm);
    defer w.deinit();
    const a = w.a();
    // A signed request to clock.wasm's handler at 1 ms: the handler step, its fuel the pinned one.
    const c = try w.arriveEv(try reqIn(a, try signedBy(a, kk().stranger, "/clockstep", "tick tock", "sc1"), 0, cbor.int(AT_1MS)));
    const last = (try scheduler.Runtime.lastStepIn(a, w.store(), c.thread.?)).?;
    const tick = Value.intOf(last.settled.get("tick")).?;
    const sv = try appStepAt(w, tick);
    try expectContractOnly(sv);
    try testing.expectEqual(tick, Value.intOf(sv.get("tick")).?);
    try testing.expectEqualSlices(u8, c.thread.?, Value.cidOf(sv.get("thread")).?);
    try testing.expectEqual(@as(i128, 1), Value.intOf(sv.get("at")).?);
    try testing.expectEqual(@as(i128, CLOCK_FUEL), Value.intOf(sv.get("fuel")).?);
    try testing.expect(sv.get("arrival").?.get("due").? == .null);
    try testing.expect(sv.get("ended").?.bool);
    // The answer its client is given, read by its link.
    try testing.expectEqual(@as(i128, 500), Value.intOf(sv.get("client").?.get("status")).?);
    // Its thread's first step: the admitting step, holding the request — the sender its door
    // proved, the body as sent; no fuel (a kernel step).
    const first = try appThreadFirst(w, c.thread.?);
    try testing.expectEqual(@as(i128, 0), Value.intOf(first.get("version").?.get("i")).?);
    const cv = first.get("record").?;
    try expectContractOnly(cv);
    try testing.expectEqual(@as(i128, 1), Value.intOf(cv.get("at")).?);
    try testing.expectEqual(@as(i128, 0), Value.intOf(cv.get("fuel")).?);
    try testing.expect(!cv.get("ended").?.bool);
    const rq = cv.get("arrival").?.get("request").?;
    try testing.expectEqualStrings("/clockstep", Value.str(rq.get("path")).?);
    try testing.expectEqualStrings("tick tock", Value.bytesOf(rq.get("body")).?);
    try testing.expectEqualSlices(u8, &kk().stranger.public, Value.bytesOf(rq.get("sender").?.get("key")).?);
    try testing.expectEqualStrings("kernel.full", Value.str(rq.get("sender").?.get("scheme")).?);
    // Its id: the stored request record, the block its arrival links (one block).
    try testing.expectEqualSlices(u8, try admRequest(w.store(), a, c.admitted), Value.cidOf(rq.get("id")).?);

    // A brc104 request, on its session: its sender the session's key.
    const sid = try w.sid(kk().admin, "contract");
    const b = try w.arrive(try brc104By(a, kk().admin, "/b/admin", sid, true));
    try testing.expectEqualStrings("finished", b.state);
    const bv = (try appThreadFirst(w, b.thread.?)).get("record").?;
    const brq = bv.get("arrival").?.get("request").?;
    try testing.expectEqualStrings("/b/admin", Value.str(brq.get("path")).?);
    try testing.expectEqualSlices(u8, &kk().admin.public, Value.bytesOf(brq.get("sender").?.get("key")).?);
    try testing.expectEqualStrings("kernel.brc104", Value.str(brq.get("sender").?.get("scheme")).?);
    // Its ending step's client answer: 200, with the signature part its client was given.
    const bl = (try scheduler.Runtime.lastStepIn(a, w.store(), b.thread.?)).?;
    const bend = try appStepAt(w, Value.intOf(bl.settled.get("tick")).?);
    try testing.expectEqual(@as(i128, 200), Value.intOf(bend.get("client").?.get("status")).?);
    try testing.expect(bend.get("client").?.get("signature") != null);

    // An unsigned request: no sender.
    const u = try w.arrive(try plain(a, "/proven", "an unsigned body"));
    const urq = (try appThreadFirst(w, u.thread.?)).get("record").?.get("arrival").?.get("request").?;
    try testing.expectEqualStrings("an unsigned body", Value.bytesOf(urq.get("body")).?);
    try testing.expect(urq.get("sender") == null);
}

test "plan-ka-step-contract: nothing is stored twice — a request's body is in one block (its stored record), the step links it as its arrival; no call opens a hash it was not handed (the kernel part, another thread's request)" {
    const wasm = try std.Io.Dir.cwd().readFileAlloc(testing.io, "test/call/clock.wasm", testing.allocator, .limited(1 << 22));
    defer testing.allocator.free(wasm);
    const w = try contractWorld(wasm);
    defer w.deinit();
    const a = w.a();
    // clock.wasm's handler step answers nothing of the body (next.wasm's echoes it in its answer).
    const marker = "a body stored once, 7f3c9e";
    const c = try w.arrive(try signedBy(a, kk().stranger, "/clockstep", marker, "once1"));
    try testing.expectEqualStrings("errored", c.state);
    var n: usize = 0;
    var it = w.mem.blocks.valueIterator();
    while (it.next()) |v| {
        if (std.mem.indexOf(u8, v.*, marker) != null) n += 1;
    }
    try testing.expectEqual(@as(usize, 1), n);
    // The admitting step's arrival links that one block; its kernel part holds no `request`.
    const req = try admRequest(w.store(), a, c.admitted);
    try testing.expect((try w.store().get(a, try admKernel(w.store(), a, c.admitted))).?.get("request") == null);
    try testing.expect(std.mem.indexOf(u8, (try w.store().bytes(a, req)).?, marker) != null);
    // stateId of the kernel part's ID and of that request's ID from another thread's step: refused
    // (neither was handed to it); a step reads only what it is handed.
    for ([_][]const u8{ try admKernel(w.store(), a, c.admitted), req }) |id| {
        const s = try w.arrive(try signedBy(a, kk().stranger, "/stateid", id, try std.fmt.allocPrint(a, "sid-{x}", .{id[id.len - 4 ..]})));
        try testing.expectEqualStrings("finished", s.state);
        try testing.expect((try bodyOf(a, s.answer)).get("error") != null);
    }
}

test "plan-ka-step-context (N5): a three-step thread's notes — the admitting step's hold the door, no step's holds the request; its later steps read both from its first step" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    const c = try w.arrive(try signedBy(a, kk().stranger, "/launch", "", "n5"));
    try testing.expectEqualStrings("finished", c.state);
    const us = try stepsOf(w.store(), a, c.thread.?);
    try testing.expectEqual(@as(usize, 3), us.len);
    // The first: its arrival the stored request, its notes the door.
    try testing.expectEqualStrings("kernel.commit", Value.str(us[0].get("method")).?);
    try testing.expectEqualSlices(u8, try admRequest(w.store(), a, c.admitted), Value.cidOf(us[0].get("arrival").?.get("request")).?);
    try testing.expectEqualSlices(u8, try admDoorLink(w.store(), a, c.admitted), doorLink(us[0]));
    // No step's notes hold the request; none after the first holds the door.
    for (us) |st| try testing.expect(st.get("request") == null);
    for (us[1..]) |st| try testing.expect(st.get("door") == null);
    // The launched child's step: neither.
    const child = Value.cidOf(us[1].get("launched").?.array[0]).?;
    for (try stepsOf(w.store(), a, child)) |st| try testing.expect(st.get("request") == null and st.get("door") == null);
}

test "plan-ka-step-contract: a woken step's arrival links the ending steps of the threads it waited for, and an app reads their outcomes; a launched thread's first row is its opening, its launch value" {
    const wasm = try std.Io.Dir.cwd().readFileAlloc(testing.io, "test/call/clock.wasm", testing.allocator, .limited(1 << 22));
    defer testing.allocator.free(wasm);
    const w = try contractWorld(wasm);
    defer w.deinit();
    const a = w.a();
    const c = try w.arrive(try signedBy(a, kk().stranger, "/launch", "", "lw1"));
    try testing.expectEqualStrings("finished", c.state);
    const last = (try scheduler.Runtime.lastStepIn(a, w.store(), c.thread.?)).?;
    // Stored: {continuation: [<the child's ending step>]}.
    const ends = last.settled.get("arrival").?.get("continuation").?.array;
    try testing.expectEqual(@as(usize, 1), ends.len);
    const child_end = (try w.store().get(a, Value.cidOf(ends[0]).?)).?;
    try testing.expect(child_end.get("ended").?.bool);
    const child = Value.cidOf(child_end.get("thread")).?;
    // Read: {continuation: {outcomes: [{value: "child"}]}}, as the handler was handed it.
    const v = try appStepAt(w, Value.intOf(last.settled.get("tick")).?);
    try expectContractOnly(v);
    const outs = v.get("arrival").?.get("continuation").?.get("outcomes").?.array;
    try testing.expectEqual(@as(usize, 1), outs.len);
    try testing.expectEqualStrings("child", Value.bytesOf(outs[0].get("value")).?);
    // The child's first row: the marker the launching step stated — the child's opening.
    const fr = try appThreadFirst(w, child);
    try testing.expect(Value.intOf(fr.get("version").?.get("i")).? > 0);
    try testing.expectEqualStrings("go", Value.str(fr.get("record").?.get("arrival").?.get("launched").?.get("value")) orelse Value.bytesOf(fr.get("record").?.get("arrival").?.get("launched").?.get("value")).?);
}

test "chain slice (K-2): events with source — the chain's facts in a check and reads; after a version; latest and limit; a handle as source is a malformed query (no instance reads another), whatever that instance holds; nothing recorded" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const al = arena.allocator();
    var rs = std.array_list.Managed(Value).init(al);
    try rs.appendSlice(try readRows(al));
    for (try srcQueries(al), 0..) |q, i| try rs.append(try srcRow(al, try std.fmt.allocPrint(al, "/srcq/{d}", .{i}), q));
    var r = try ReadWorld.with(try World.init(testing.allocator, rs.items, true));
    defer r.deinit();
    const w = r.w;
    const a = w.a();
    // The chain's facts: chain/tip at versions 1 and 2 (8-byte counters), one tx.
    const t1 = try r.chain.putFact(a, "chain/tip", try be8(a, 1), try chainRec(a, "chain/tip", &.{.{ "height", cbor.int(100) }}));
    const t2 = try r.chain.putFact(a, "chain/tip", try be8(a, 2), try chainRec(a, "chain/tip", &.{.{ "height", cbor.int(101) }}));
    _ = try r.chain.putFact(a, "chain/proof/tx/ab", try be8(a, 1), try chainRec(a, "chain/proof/tx/ab", &.{.{ "status", S("pending") }}));
    const before = try w.tip();
    // A read: the whole name, in version order; each row {name, version, cid, record}.
    const all = (try srcCall(w, "/srcq/0")).get("rows").?.array;
    try testing.expectEqual(@as(usize, 2), all.len);
    try testing.expectEqualSlices(u8, t1, all[0].get("cid").?.cid);
    try testing.expectEqualSlices(u8, try be8(a, 2), Value.bytesOf(all[1].get("version")).?);
    try testing.expectEqual(@as(i128, 101), all[1].get("record").?.get("height").?.int);
    try testing.expect(all[0].get("place") == null);
    // latest; after a version; limit.
    const latest = (try srcCall(w, "/srcq/1")).get("rows").?.array;
    try testing.expectEqual(@as(usize, 1), latest.len);
    try testing.expectEqualSlices(u8, t2, latest[0].get("cid").?.cid);
    const after = (try srcCall(w, "/srcq/2")).get("rows").?.array;
    try testing.expectEqual(@as(usize, 1), after.len);
    try testing.expectEqualSlices(u8, t2, after[0].get("cid").?.cid);
    const page = (try srcCall(w, "/srcq/3")).get("rows").?.array;
    try testing.expectEqualSlices(u8, t1, page[0].get("cid").?.cid);
    // A prefix spans names, in key order (name, then version).
    const pre = (try srcCall(w, "/srcq/4")).get("rows").?.array;
    try testing.expectEqual(@as(usize, 2), pre.len);
    try testing.expectEqualStrings("chain/proof/tx/ab", pre[0].get("name").?.string);
    try testing.expectEqualStrings("chain/tip", pre[1].get("name").?.string);
    // An own version ({tick, i}) is no source's `after`; a handle is no source: the query's shape.
    try testing.expect((try srcCall(w, "/srcq/5")).get("error") != null);
    try testing.expectEqualStrings(program.EVENTS_WANT, (try srcCall(w, "/srcq/6")).get("error").?.string);
    try testing.expectEqualStrings(program.EVENTS_WANT, (try srcCall(w, "/srcq/7")).get("error").?.string);
    // A read row.
    const rd = try w.check(try plain(a, "/srcread", ""));
    const rows = (try cbor.decode(a, rd.read.answer.body)).get("rows").?.array;
    try testing.expectEqual(@as(i128, 101), rows[0].get("record").?.get("height").?.int);
    // A check: what it saw (its refusal names it).
    const c = try w.check(try plain(a, "/srccheck", ""));
    try testing.expectEqualStrings("rows 3 chain/tip", c.refused.reason);
    // Another instance holding the fact named: still the query's shape (nothing of it is read).
    _ = try r.peer.arrive(try signedBy(r.peer.a(), kk().stranger, "/ping", "", "pp1"));
    try testing.expectEqualStrings(program.EVENTS_WANT, (try srcCall(w, "/srcq/8")).get("error").?.string);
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

// ---------------------------------------------------------------- the chain stage: a BEEF row's check and the half riding the commit
//
// A check on a row of the BEEF type hands the BEEF object to the chain's one host function through
// `submit` (the chain app's `chain.beef`; here the test app `sub`'s `sub.beef`, which holds the chain
// service): `chain.check` (Peers.chain_check; ChainHost runs the chain module's methods natively, as
// the host runs its wasm) checks it and works out its whole half, kept by the host with the call; on a
// pass the admitting step follows the transaction, `<app>/tx/<txid hex>`, its content the request's
// stored body typed with the row's type. The host's join adds the half to the admitting step's one
// write (World.commit), which lands with the chain's conditions or not at all.

/// The BEEF type module (the SDK's, as the fixture beefsdk carries it: test/call/beefsdk/bin/beef.wasm):
/// its bytes; every World holds it (a raw block), as an install of an app whose manifest names it does.
fn beefTypeWasm(a: std.mem.Allocator) ![]const u8 {
    return std.Io.Dir.cwd().readFileAlloc(testing.io, "test/call/beefsdk/bin/beef.wasm", a, .limited(1 << 24));
}

/// The BEEF type's name as a row names it (`type`: its raw CID's text).
fn beefType(a: std.mem.Allocator) ![]const u8 {
    return cidm.format(a, try cidm.ofRaw(a, try beefTypeWasm(a)));
}

/// The BEEF object a BEEF's wire bytes make (the SDK's chain.record.Object.fromWire), as a value.
fn beefObject(a: std.mem.Allocator, wire: []const u8) !Value {
    const o = (try chainlib.record.Object.fromWire(a, wire)).ok;
    return cbor.decode(a, try o.encode(a));
}

fn submitRows(a: std.mem.Allocator) ![]const Value {
    var rs = std.array_list.Managed(Value).init(a);
    try rs.appendSlice(try startRows(a));
    try rs.appendSlice(&.{
        try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/submit") }, .{ "role", S("anyone") }, .{ "type", S(try beefType(a)) }, .{ "checks", try strs(a, &.{ "sub.beef", "next.main.pass" }) }, .{ "handler", S("next.main.handle") } }),
        try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/fake") }, .{ "role", S("anyone") }, .{ "checks", try strs(a, &.{"next.main.fakepass"}) }, .{ "handler", S("next.main.handle") } }),
        try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/notype") }, .{ "role", S("anyone") }, .{ "checks", try strs(a, &.{ "sub.check", "next.main.pass" }) }, .{ "handler", S("next.main.handle") } }),
        try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/submitcounted") }, .{ "role", S("anyone") }, .{ "type", S(try beefType(a)) }, .{ "checks", try strs(a, &.{ "sub.beef", "next.main.pass" }) }, .{ "handler", S("next.main.handle") } }),
        try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/submitanswers") }, .{ "role", S("anyone") }, .{ "type", S(try beefType(a)) }, .{ "checks", try strs(a, &.{ "sub.beef", "next.main.answers" }) }, .{ "handler", S("next.main.handle") } }),
    });
    return rs.items;
}

/// `sub` installed beside `next`; it holds the chain service (the genesis's `services: {sub:
/// ["chain"]}`) unless `granted` is false.
fn submitWorld(granted: bool) !*World {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const aa = arena.allocator();
    var sv = cbor.MapBuilder.init(aa);
    try sv.put("sub", try strs(aa, &.{"chain"}));
    return World.initFull(testing.allocator, try submitRows(aa), true, &.{"sub"}, if (granted) sv.value() else null);
}

fn expectCheckFault(c: Checked, text: []const u8) !void {
    if (c != .refused) return error.TestUnexpectedResult;
    try testing.expectEqual(@as(i128, 500), c.refused.status);
    try testing.expectEqualStrings("ERR_CHECK", c.refused.code.?);
    testing.expect(std.mem.indexOf(u8, c.refused.reason, text) != null) catch |e| {
        std.debug.print("reason: {s}\n", .{c.refused.reason});
        return e;
    };
}

/// The txid a chain pass names ({txid: bytes(32), internal order}), as display-order hex.
fn passHex(a: std.mem.Allocator, p: Value) ![]const u8 {
    var t = Value.bytesOf(p.get("txid")).?[0..32].*;
    std.mem.reverse(u8, &t);
    return a.dupe(u8, &std.fmt.bytesToHex(t, .lower));
}

/// The follow fact `<app>/tx/<txid hex>` of the spend of the funding output i.
fn followName(w: *World, app: []const u8, i: u32) ![]const u8 {
    return std.fmt.allocPrint(w.a(), "{s}/tx/{s}", .{ app, try w.chain.txidHex(i) });
}

/// The types the step's kernel part records ({i, type}).
fn stepTypes(p: Pass, a: std.mem.Allocator) ![]const Value {
    const t = (try p.kernel(a)).get("types") orelse return &.{};
    return t.array;
}

test "the chain stage: a submit — a BEEF row's check hands the object to the chain's one host function (submit {beef}); the pass {txid}, the check's `passed` entry; the BEEF taken apart into blocks the call's buffer carries; the half the host kept with the pass rides the admitting step's write, once; door.blocks; the follow fact <app>/tx/<txid>, the request's stored body typed with the row's type; the handler ran; a commit without one carries none" {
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
    const hex = try w.chain.txidHex(0);
    const door = try c.ready.door(a);
    try testing.expect(door.get("tx") == null);
    const passed = door.get("passed").?.array;
    try testing.expectEqualStrings(hex, try passHex(a, passed[0]));
    try testing.expectEqual(@as(usize, 1), passed[0].map.len);
    // The stored body (the BEEF type's envelope) links the pointer record; it and the spend's own
    // bytes (under its bitcoin-tx CID) are carried.
    const body = (try c.ready.request(a)).get("payload").?.get("body").?;
    const ptr = body.get("beef").?.cid;
    try testing.expectEqual(cidm.DAG_CBOR, cidm.codecOf(ptr));
    try testing.expect(c.ready.carried(ptr) != null);
    const sp = try w.chain.spend(0);
    const spc = chainlib.store.hashCid(.tx, chainlib.beef.txidOf(sp));
    try testing.expectEqualSlices(u8, sp, c.ready.carried(&spc).?);
    try testing.expect(!(try w.store().has(ptr))); // a pass writes nothing
    // The scripts the check ran are the host's validated set now (Q-F).
    try testing.expect(w.chain.validated.contains(chainlib.beef.txidOf(sp)));
    // The follow fact, stated by the admitting step: the stored body, typed with the row's type.
    const fname = try followName(w, "sub", 0);
    const fs = try c.ready.statedAs(a, fname);
    try testing.expectEqual(@as(usize, 1), fs.len);
    try testing.expectEqualSlices(u8, try cbor.encode(a, body), try cbor.encode(a, fs[0]));
    const types = try stepTypes(c.ready, a);
    try testing.expectEqual(@as(usize, 1), types.len);
    try testing.expectEqualSlices(u8, try cidm.parse(a, try beefType(a)), Value.cidOf(types[0].get("type")).?);
    const pos = for (c.ready.step().get("facts").?.array, 1..) |f, i| {
        if (std.mem.eql(u8, (logm.itemOf(f) orelse continue).name, fname)) break i;
    } else return error.TestUnexpectedResult;
    try testing.expectEqual(@as(i128, @intCast(pos)), Value.intOf(types[0].get("i")).?);
    const o = try w.commit(c.ready);
    try testing.expect(o == .committed);
    try testing.expectEqual(@as(i128, 200), o.committed.answer.?.status);
    const d = (try admDoor(w.store(), a, o.committed.admitted));
    try testing.expect(hasCidIn(d.get("blocks").?.array, ptr));
    try testing.expect(try w.store().has(ptr));
    // door.relied names no chain fact: the chain's reliances are its half's conditions (the header at
    // the BUMP's height among them), the host's.
    try testing.expect(d.get("relied") == null);
    const half = try chain_methods.cv.decode(a, w.mem.parts.items[0]);
    const on_header = for (half.get("relied").?.array) |r| {
        if (std.mem.eql(u8, r.getText("name").?, "chain/header/height/0000000001")) break true;
    } else false;
    try testing.expect(on_header);
    const followed = try w.store().events(a, .{ .name = fname });
    try testing.expectEqual(@as(usize, 1), followed.len);
    // The half, carried by the admitting step's write, once: the funding transaction's proof among its writes.
    try testing.expectEqual(@as(usize, 1), w.mem.parts.items.len);
    try testing.expectEqualSlices(u8, o.committed.admitted, (try atPointer(a, &w.mem)).tip);
    var fund_hex = w.chain.fund_txid;
    std.mem.reverse(u8, &fund_hex);
    const proof_name = try std.mem.concat(a, u8, &.{ "chain/proof/tx/", &std.fmt.bytesToHex(fund_hex, .lower) });
    const writes_proof = for (try ChainHost.writes(a, w.mem.parts.items[0])) |n| {
        if (std.mem.eql(u8, n, proof_name)) break true;
    } else false;
    try testing.expect(writes_proof);
    // A commit that proved nothing hands nothing; a program's own claimed pass is never kept.
    _ = try w.arrive(try plain(a, "/proven", "p"));
    const f = try w.check(try plain(a, "/fake", "f"));
    try testing.expectEqual(@as(usize, 0), (try stepTypes(f.ready, a)).len);
    _ = try w.commit(f.ready);
    try testing.expectEqual(@as(usize, 1), w.mem.parts.items.len);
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

test "check response: a BEEF row whose chain check passed and whose next check answers 200 (the overlay's empty STEAK) — answered as given; nothing written: no step, no follow fact, the chain's half not written" {
    const w = try submitWorld(true);
    defer w.deinit();
    const a = w.a();
    const tip = (try newestStep(a, &w.mem)).?;
    const facts = try w.facts();
    const asked = w.chain.asked.items.len;
    const c = try w.check(try plain(a, "/submitanswers", try w.beef(0)));
    try testing.expect(c == .read);
    try testing.expectEqual(@as(i128, 200), c.read.answer.status);
    try testing.expectEqualStrings("{\"outputs\":[]}", c.read.answer.body);
    try testing.expect(w.chain.asked.items.len > asked); // the chain was asked, and passed
    try testing.expectEqualSlices(u8, tip, (try newestStep(a, &w.mem)).?);
    try testing.expectEqual(facts, try w.facts());
    try testing.expectEqual(@as(usize, 0), w.mem.parts.items.len);
}

test "the chain stage: the chain's refusal is the check's refusal exactly (a BEEF row's check); every wiring fault is 500 ERR_CHECK with nothing kept or written — no grant, no chain, a failed read, malformed answers, a BEEF passed on a row that names no type" {
    const w = try submitWorld(true);
    defer w.deinit();
    const a = w.a();
    const tip = (try newestStep(a, &w.mem)).?;
    // The BEEF type's refusal of bytes that are no BEEF, as given (before any check runs).
    const r = try w.check(try plain(a, "/submit", "x"));
    try testing.expectEqual(@as(i128, 400), r.refused.status);
    try testing.expectEqualStrings("ERR_BEEF", r.refused.code.?);
    try testing.expectEqualStrings(chainlib.record.NOT_A_BEEF_BODY, r.refused.reason);
    // The chain's refusal of the object, as given: a BEEF whose one transaction spends one the
    // chain does not hold (MissingInput, 409 ERR_HELD).
    const lone = try ChainHost.txRaw(a, &.{[_]u8{0xee} ** 32}, &.{0}, &.{1_000}, 0x77);
    const r2 = try w.check(try plain(a, "/submit", try chainlib.beef.serialize(a, .{ .version = chainlib.beef.V1, .bumps = &.{}, .entries = try a.dupe(chainlib.beef.Entry, &.{.{ .txid = chainlib.beef.txidOf(lone), .format = .raw, .raw = lone }}) })));
    try testing.expectEqual(@as(i128, 409), r2.refused.status);
    try testing.expectEqualStrings("ERR_HELD", r2.refused.code.?);
    try testing.expect(std.mem.startsWith(u8, r2.refused.reason, "MissingInput"));
    // Malformed answers to the reads.
    for ([_][]const u8{ "\xff", try chain_methods.cv.encode(a, .{ .text = "x" }), try chain_methods.cv.encode(a, .{ .map = &.{} }) }) |bad| {
        w.chain.reply = bad;
        try expectCheckFault(try w.check(try plain(a, "/submit", try w.beef(0))), "check sub.beef: the chain: BadAnswer");
    }
    w.chain.reply = null;
    // A failed read; no chain.
    w.chain.fail = "the chain is down";
    try expectCheckFault(try w.check(try plain(a, "/submit", try w.beef(0))), "check sub.beef: the chain: the chain is down");
    w.chain.fail = null;
    w.no_chain = true;
    try expectCheckFault(try w.check(try plain(a, "/submit", try w.beef(0))), "this host has no chain");
    w.no_chain = false;
    // A BEEF a check's submit passed on a row that names no type: the wiring fault.
    try expectCheckFault(try w.check(try plain(a, "/notype", try beefsBody(a, &.{try w.beef(0)}))), "check sub.check: the row names no type");
    try testing.expectEqualSlices(u8, tip, (try newestStep(a, &w.mem)).?);
    try testing.expectEqual(@as(usize, 0), w.mem.parts.items.len);
    // No grant: the check's app does not hold the chain service (the import's error: the check
    // fails); the chain is not read.
    const u = try submitWorld(false);
    defer u.deinit();
    try expectCheckFault(try u.check(try plain(u.a(), "/submit", try u.beef(0))), "check sub.beef failed");
    try testing.expectEqual(@as(usize, 0), u.chain.asked.items.len);
}

// ---------------------------------------------------------------- plan-ka-chain 8: the chain call `submit`
//
// A program hands a submission — a BEEF, a proof or a header — to the chain's one host function
// itself (`submit`): from a step, a check and their in-VM callees, any number per step. The test app
// `sub` (test/call/sub.zig) submits what its request names. The stand-in chain (ChainHost) answers
// each call alone; the host's join of several halves is the Go host's (8.2).

fn submitterRows(a: std.mem.Allocator) ![]const Value {
    var rs = std.array_list.Managed(Value).init(a);
    try rs.appendSlice(try startRows(a));
    try rs.appendSlice(&.{
        try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/s") }, .{ "role", S("anyone") }, .{ "checks", try strs(a, &.{"next.main.pass"}) }, .{ "handler", S("sub.submit") } }),
        try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/sfail") }, .{ "role", S("anyone") }, .{ "checks", try strs(a, &.{"next.main.pass"}) }, .{ "handler", S("sub.fail") } }),
        try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/svia") }, .{ "role", S("anyone") }, .{ "checks", try strs(a, &.{"next.main.pass"}) }, .{ "handler", S("sub.via") } }),
        try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/scheck") }, .{ "role", S("anyone") }, .{ "checks", try strs(a, &.{"sub.check"}) }, .{ "handler", S("next.main.handle") } }),
        try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/sviacheck") }, .{ "role", S("anyone") }, .{ "type", S(try beefType(a)) }, .{ "checks", try strs(a, &.{"sub.viacheck"}) }, .{ "handler", S("next.main.handle") } }),
        try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/sbeef") }, .{ "role", S("anyone") }, .{ "type", S(try beefType(a)) }, .{ "checks", try strs(a, &.{"sub.beef"}) }, .{ "handler", S("next.main.handle") } }),
        try row(a, &.{ .{ "kind", S("read") }, .{ "path", S("/sread") }, .{ "role", S("anyone") }, .{ "handler", S("sub.via") } }),
    });
    return rs.items;
}

/// `sub` installed beside `next`; it holds the chain service (the genesis's `services: {sub:
/// ["chain"]}`) unless `granted` is false.
fn submitterWorld(granted: bool) !*World {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const aa = arena.allocator();
    var sv = cbor.MapBuilder.init(aa);
    try sv.put("sub", try strs(aa, &.{"chain"}));
    return World.initFull(testing.allocator, try submitterRows(aa), true, &.{"sub"}, if (granted) sv.value() else null);
}

/// The request body `sub` reads: dag-cbor {beefs: [<BEEF object>]}.
fn beefsBody(a: std.mem.Allocator, bs: []const []const u8) ![]const u8 {
    return inputsBody(a, bs, &.{});
}

/// The request body `sub` reads: dag-cbor {beefs: [<BEEF object>], inputs: [<a submission>]}.
fn inputsBody(a: std.mem.Allocator, bs: []const []const u8, inputs: []const Value) ![]const u8 {
    const vs = try a.alloc(Value, bs.len);
    // Each BEEF as the object its bytes make; bytes that are no BEEF stay bytes (no BEEF object).
    for (bs, vs) |b, *v| v.* = switch (try chainlib.record.Object.fromWire(a, b)) {
        .ok => |o| try cbor.decode(a, try o.encode(a)),
        .refused => .{ .bytes = b },
    };
    var m = cbor.MapBuilder.init(a);
    try m.put("beefs", .{ .array = vs });
    try m.put("inputs", .{ .array = try a.dupe(Value, inputs) });
    return cbor.encode(a, m.value());
}

/// The follow facts `sub` states for the spend of the funding output i: `sub/tx/<txid hex>`.
fn followsOf(w: *World, i: u32) ![]const storem.EventRow {
    return factsNamed(w, try followName(w, "sub", i));
}

/// A request to `path` with `body` committed; its thread's handler step run by one due call.
fn submitterHandled(w: *World, path: []const u8, body: []const u8) ![]const u8 {
    const c = try commitOnly(w, try plain(w.a(), path, body));
    try testing.expectEqual(Due.stepped, try w.due(c.thread, DUE_AT));
    return c.thread;
}

fn answersIn(v: Value) []const Value {
    return v.get("answers").?.array;
}

/// A BEEF's pass as `submit` hands it, for the spend of the funding output i: {txid (internal order)}.
fn expectPassOf(w: *World, x: Value, i: u32) !void {
    const p = x.get("pass") orelse {
        std.debug.print("not a pass: {any}\n", .{x});
        return error.TestUnexpectedResult;
    };
    try testing.expectEqualStrings(try w.chain.txidHex(i), try passHex(w.a(), p));
    try testing.expectEqual(@as(usize, 1), p.map.len);
}

/// A refusal as `submit` hands it: its status and code.
fn expectRefusedAs(x: Value, status: i128, code: []const u8) !void {
    const no = x.get("refused") orelse {
        std.debug.print("not refused: {any}\n", .{x});
        return error.TestUnexpectedResult;
    };
    try testing.expectEqual(status, Value.intOf(no.get("status")).?);
    try testing.expectEqualStrings(code, Value.str(no.get("code")).?);
}

test "plan-ka-chain 8: `submit` in a step — a BEEF's pass is handed {txid} and the step states nothing for it; the same BEEF twice is asked twice; a header's pass {height}; the chain's refusals (a BEEF, a proof, a header) handed as they are; an app not holding the chain service gets the import's error and the chain is not asked; a step that ends done asks no chain.drop" {
    const w = try submitterWorld(true);
    defer w.deinit();
    const a = w.a();
    const b0 = try w.beef(0);
    const from = try w.mark();
    const genesis = chainlib.chain.Network.regtest.genesis();
    var hdr_in = cbor.MapBuilder.init(a);
    try hdr_in.put("header", .{ .bytes = &genesis });
    const t = try submitterHandled(w, "/s", try inputsBody(a, &.{ b0, b0, try w.beef(1) }, &.{hdr_in.value()}));
    try testing.expectEqualStrings("finished", stateOf(try lastOf(w.store(), a, t)));
    const xs = answersIn(try threadAnswer(w, t));
    try testing.expectEqual(@as(usize, 4), xs.len);
    try expectPassOf(w, xs[0], 0);
    try expectPassOf(w, xs[1], 0);
    try expectPassOf(w, xs[2], 1);
    // A header: our best chain's at height 0.
    try testing.expectEqual(@as(i128, 0), Value.intOf(xs[3].get("pass").?.get("height")).?);
    try testing.expectEqual(@as(usize, 4), w.chain.checks);
    // A step's submit states nothing: no follow fact.
    for (try w.stated(from)) |st| try testing.expect(!std.mem.startsWith(u8, st.name, "sub/tx/"));
    try testing.expectEqual(@as(usize, 0), w.chain.drops);
    // The chain's refusals, as they are: a BEEF that is none, a proof whose BUMP is malformed, a
    // header that is not 80 bytes.
    var bad_proof = cbor.MapBuilder.init(a);
    var pv = cbor.MapBuilder.init(a);
    try pv.put("txid", .{ .bytes = &chainlib.beef.txidOf(try w.chain.spend(0)) });
    try pv.put("bump", S("no BUMP"));
    try bad_proof.put("proof", pv.value());
    var short = cbor.MapBuilder.init(a);
    try short.put("header", .{ .bytes = "short" });
    const r = answersIn(try threadAnswer(w, try submitterHandled(w, "/s", try inputsBody(a, &.{"x"}, &.{ bad_proof.value(), short.value() }))));
    try expectRefusedAs(r[0], 400, "ERR_BEEF");
    try testing.expectEqualStrings(chainlib.module.NOT_A_BEEF_OBJECT, Value.str(r[0].get("refused").?.get("reason")).?);
    try expectRefusedAs(r[1], 422, "ERR_PROOF");
    try expectRefusedAs(r[2], 400, "ERR_HEADER");
    // Not held: the import fails (-1, its text), the chain is not asked.
    const u = try submitterWorld(false);
    defer u.deinit();
    const ux = answersIn(try threadAnswer(u, try submitterHandled(u, "/s", try beefsBody(u.a(), &.{try u.beef(0)}))));
    try testing.expectEqualStrings("submit: the calling app (sub) does not hold the chain service", Value.str(ux[0].get("error")).?);
    try testing.expectEqual(@as(usize, 0), u.chain.checks);
}

test "plan-ka-chain 8: `submit` in an in-VM callee of a step is its caller's — its pass handed, nothing stated for it" {
    const w = try submitterWorld(true);
    defer w.deinit();
    const a = w.a();
    const t = try submitterHandled(w, "/svia", try beefsBody(a, &.{try w.beef(2)}));
    try testing.expectEqualStrings("finished", stateOf(try lastOf(w.store(), a, t)));
    try expectPassOf(w, answersIn(try threadAnswer(w, t))[0], 2);
    try testing.expectEqual(@as(usize, 1), w.chain.checks);
    try testing.expectEqual(@as(usize, 0), (try followsOf(w, 2)).len);
}

test "plan-ka-chain 8: `submit` in a check (and its in-VM callee) on a BEEF row — the pass's ADMITTING step states the follow fact <app>/tx/<txid>, typed; on a row that names no type, 500 ERR_CHECK" {
    const w = try submitterWorld(true);
    defer w.deinit();
    const a = w.a();
    const c = try w.check(try plain(a, "/sbeef", try w.beef(0)));
    try testing.expect(c == .ready);
    const fs = try c.ready.statedAs(a, try followName(w, "sub", 0));
    try testing.expectEqual(@as(usize, 1), fs.len);
    try testing.expectEqualSlices(u8, try cbor.encode(a, (try c.ready.request(a)).get("payload").?.get("body").?), try cbor.encode(a, fs[0]));
    try testing.expectEqual(@as(usize, 1), (try stepTypes(c.ready, a)).len);
    try testing.expectEqual(@as(usize, 0), (try followsOf(w, 0)).len); // a pass writes nothing
    const o = try w.commit(c.ready);
    try testing.expect(o == .committed);
    const f = try followsOf(w, 0);
    try testing.expectEqual(@as(usize, 1), f.len);
    const at = for (try w.store().events(a, .{ .name = logm.STEP_FACT })) |r| {
        if (r.version.tick == f[0].version.tick) break r.record;
    } else return error.TestUnexpectedResult;
    try testing.expectEqualSlices(u8, o.committed.admitted, at);
    // Through the check's in-VM callee: the follow under the callee's app.
    const v = try w.check(try plain(a, "/sviacheck", try w.beef(3)));
    try testing.expect(v == .ready);
    try testing.expectEqual(@as(usize, 1), (try v.ready.statedAs(a, try followName(w, "sub", 3))).len);
    try testing.expect((try w.commit(v.ready)) == .committed);
    try testing.expectEqual(@as(usize, 1), (try followsOf(w, 3)).len);
    // Followed already: a later BEEF of the same transaction (another request: the same BEEF as V2)
    // states nothing again.
    var v2 = try chainlib.beef.parse(a, try w.beef(0));
    v2.version = chainlib.beef.V2;
    const again = try w.check(try plain(a, "/sbeef", try chainlib.beef.serialize(a, v2)));
    try testing.expect(again == .ready);
    try testing.expectEqual(@as(usize, 0), (try again.ready.statedAs(a, try followName(w, "sub", 0))).len);
    // A row that names no type: the BEEF passed, the check's pass a wiring fault.
    try expectCheckFault(try w.check(try plain(a, "/scheck", try beefsBody(a, &.{try w.beef(1)}))), "check sub.check: the row names no type");
}

test "plan-ka-chain 8 (M-16): `submit` in a read row is the import's read-only error — the chain is not asked" {
    const w = try submitterWorld(true);
    defer w.deinit();
    const a = w.a();
    const want = "submit: a call reads only (no entry, no writes)";
    const r = try w.check(try plain(a, "/sread", try beefsBody(a, &.{try w.beef(0)})));
    try testing.expect(r == .read);
    try testing.expectEqualStrings(want, Value.str(answersIn(try cbor.decode(a, r.read.answer.body))[0].get("error")).?);
    try testing.expectEqual(@as(usize, 0), w.chain.checks);
}

test "plan-ka-chain 8 (M-15): a step that submits and then fails — chain.drop is asked (the frame's chain half dropped) before the failed step is written" {
    const w = try submitterWorld(true);
    defer w.deinit();
    const a = w.a();
    const t = try submitterHandled(w, "/sfail", try beefsBody(a, &.{try w.beef(0)}));
    try testing.expectEqualStrings("errored", stateOf(try lastOf(w.store(), a, t)));
    try testing.expectEqual(@as(usize, 1), w.chain.checks);
    try testing.expectEqual(@as(usize, 1), w.chain.drops);
    try testing.expect(w.chain.half == null);
}

test "plan-ka-chain 8 (M-17): a host fault on `submit` — in a step the due call fails (error.ChainFault) though the program caught the error and ended done, nothing written, the thread stays due; in a check 500 ERR_CHECK though the app's check passed" {
    const w = try submitterWorld(true);
    defer w.deinit();
    const a = w.a();
    const c = try commitOnly(w, try plain(a, "/s", try beefsBody(a, &.{try w.beef(0)})));
    const tip = try w.tip();
    const n = try w.threadFacts(c.thread);
    w.chain.fail = "the chain is down";
    try testing.expectError(error.ChainFault, w.due(c.thread, DUE_AT));
    try testing.expectEqualSlices(u8, tip, try w.tip());
    try testing.expectEqual(n, try w.threadFacts(c.thread));
    // A fresh writer over the same store, its chain up: the thread is due and lands once.
    w.chain.fail = null;
    var k = try Kern.writer(w.run, w);
    defer k.close();
    try runDue(k.host(), 0);
    try testing.expectEqualStrings("finished", stateOf(try lastOf(k.store(), a, c.thread)));
    try testing.expectEqual(@as(usize, 1), (try stepRows(k.store(), a, c.thread)).len - 1);
    // In a check.
    const v = try submitterWorld(true);
    defer v.deinit();
    v.chain.fail = "the chain is down";
    try expectCheckFault(try v.check(try plain(v.a(), "/scheck", try beefsBody(v.a(), &.{try v.beef(0)}))), "check sub.check: the chain: the chain is down");
}

// ---------------------------------------------------------------- the chain slice: subscriptions and the ping (K-4)
//
// A subscription is a service request (plan-host-events.md section 9): the app calls `srv("sub",
// "<source>/<fact>", {route})` and the kernel states `kernel/srv/sub/<source>/<fact>` {from: <the app>,
// request: {route}} — each statement one subscription of its own; {route, end: true} ends that route's.
// From another instance the host DELIVERS the fact: {route, version, record}; the kernel's own check
// (before the app's) reads the statements and takes it only when its version is newer than the one
// that route took last (the `taken` map, per route, written with the admitting step) — nothing of
// the source instance is read. From the chain area (source `chain`) the arrival {route} only wakes the
// route and the kernel reads the chain's fact itself.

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

/// A ping, the `sub` service's answer: {arrival: {answer: {from: "sub", name:
/// "kernel/srv/sub/<source>/<fact>", body: {route}}}, time}.
fn pingArrival(w: *World, route: []const u8, source: []const u8, fact: []const u8) !Value {
    const a = w.a();
    var body = cbor.MapBuilder.init(a);
    try body.put("route", S(route));
    const v = try pingAnswer(a, try std.mem.concat(a, u8, &.{ "kernel/srv/sub/", source, "/", fact }), body.value());
    const in = try inOf(a, "answer", v, try stamp(a, w.n));
    w.n += 1;
    return in;
}

/// {from: "sub", name, body}.
fn pingAnswer(a: std.mem.Allocator, name: []const u8, body: Value) !Value {
    var m = cbor.MapBuilder.init(a);
    try m.put("from", S("sub"));
    try m.put("name", S(name));
    try m.put("body", body);
    return m.value();
}

/// A delivery from an instance, the `sub` answer with the fact: {arrival: {answer: {from: "sub", name:
/// "kernel/srv/sub/<source>/<fact>", body: {route, version, record}}}, time}.
fn deliveryArrival(w: *World, route: []const u8, source: []const u8, fact: []const u8, version: []const u8, record: Value) !Value {
    const a = w.a();
    var body = cbor.MapBuilder.init(a);
    try body.put("route", S(route));
    try body.put("version", .{ .bytes = version });
    try body.put("record", record);
    const v = try pingAnswer(a, try std.mem.concat(a, u8, &.{ "kernel/srv/sub/", source, "/", fact }), body.value());
    const in = try inOf(a, "answer", v, try stamp(a, w.n));
    w.n += 1;
    return in;
}

/// A fact of `src` as its host hands it to a subscriber: the version (its key tail, tick ‖ i) and
/// the record of its `nth` version (counting from 0; null: the latest), read from src's own store.
const Handed = struct { version: []const u8, record: Value, cid: []const u8 };
fn handed(a: std.mem.Allocator, src: *World, fact: []const u8, nth: ?usize) !Handed {
    const rows = try src.store().events(a, .{ .name = fact });
    const r = rows[nth orelse rows.len - 1];
    return .{ .version = try index.Index.versionKey(a, r.version), .record = (try src.store().get(a, r.record)).?, .cid = r.record };
}

/// A delivery of `src`'s fact (its `nth` version, null the latest) to `w`'s route, from the source
/// named `source`.
fn deliveryOf(w: *World, src: *World, route: []const u8, source: []const u8, fact: []const u8, nth: ?usize) !Value {
    const h = try handed(w.a(), src, fact, nth);
    return deliveryArrival(w, route, source, fact, h.version, h.record);
}

/// A ping checked and committed.
fn land(w: *World, arrival: Value) !void {
    const c = try w.enter(arrival);
    if (c != .ready) {
        if (c == .refused) std.debug.print("refused: {d} {s}\n", .{ c.refused.status, c.refused.reason });
        return error.NotReady;
    }
    if ((try w.commit(c.ready)) != .committed) return error.NotCommitted;
}

fn refusedAs(c: Checked, status: i128, code: []const u8) !void {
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

test "chain slice (K-4): a subscription to the chain area (its arrival only wakes the route; the kernel reads the chain) — not subscribed 403, no fact 404, newer committed with door.read, the record kept and kernel/taken stated in the same write; the same version again 409; two raced: the second's write loses its condition on kernel/taken and its rerun takes the next version; a skipped version is fine; another route 403; an ended subscription 403" {
    var r = try ReadWorld.init();
    defer r.deinit();
    const w = r.w;
    const a = w.a();
    const tx = "chain/proof/tx/ab";
    try refusedAs(try w.enter(try pingArrival(w, "next/heard", "chain", tx)), 403, "ERR_NOT_SUBSCRIBED");
    try follow(w, "chain", tx, "next/heard", "f1");
    try refusedAs(try w.enter(try pingArrival(w, "next/heard", "chain", tx)), 404, "ERR_NO_FACT");
    // Version 1: the pass's door names what it read and its buffer carries the record; the write writes it.
    const r1 = try r.chain.putFact(a, tx, try be8(a, 1), try chainRec(a, tx, &.{.{ "status", S("pending") }}));
    const c1 = try w.enter(try pingArrival(w, "next/heard", "chain", tx));
    try testing.expect(c1 == .ready);
    const rd = try c1.ready.block(a, Value.cidOf((try c1.ready.door(a)).get("read")).?);
    try testing.expectEqualStrings("chain", rd.get("source").?.string);
    try testing.expectEqualStrings(tx, rd.get("name").?.string);
    try testing.expectEqualSlices(u8, try be8(a, 1), Value.bytesOf(rd.get("version")).?);
    try testing.expectEqualSlices(u8, r1, rd.get("cid").?.cid);
    try testing.expect(!(try w.store().has(r1)));
    const o1 = try w.commit(c1.ready);
    try testing.expect(o1 == .committed);
    const e1d = try admDoor(w.store(), a, o1.committed.admitted);
    const d1 = e1d;
    try testing.expectEqualSlices(u8, try cbor.encode(a, rd), try cbor.encode(a, (try w.store().get(a, Value.cidOf(d1.get("read")).?)).?));
    try testing.expect(hasCidIn(d1.get("blocks").?.array, r1));
    try testing.expect(try w.store().has(r1));
    const pkg = try cbor.decode(a, (try w.fileAt("next/event/v")).?);
    try testing.expectEqualStrings("pending", pkg.get("record").?.get("status").?.string);
    try testing.expectEqualSlices(u8, try be8(a, 1), Value.bytesOf(pkg.get("version")).?);
    // No door.received (format 38): the ping only woke the route; what was read is `read`.
    try testing.expect(d1.get("received") == null);
    const tk = (try takenOf(a, w.store(), "chain", tx, "next/heard")).?;
    try testing.expectEqualSlices(u8, try be8(a, 1), tk.version);
    try testing.expectEqualSlices(u8, o1.committed.admitted, tk.admitted);
    // The same version again: 409 in the admitting call.
    try refusedAs(try w.enter(try pingArrival(w, "next/heard", "chain", tx)), 409, "ERR_NOT_NEWER");
    // Versions 2 and 3 land; two pings passed together both take 2 (after the first delivery,
    // every version after the one taken, in order: plan-chain-module Q-E, G8); the second's write
    // loses its condition.
    _ = try r.chain.putFact(a, tx, try be8(a, 2), try chainRec(a, tx, &.{.{ "status", S("seen") }}));
    _ = try r.chain.putFact(a, tx, try be8(a, 3), try chainRec(a, tx, &.{ .{ "status", S("mined") }, .{ "height", cbor.int(800000) } }));
    const ca = try w.enter(try pingArrival(w, "next/heard", "chain", tx));
    const pb = try pingArrival(w, "next/heard", "chain", tx);
    const cb = try w.enter(pb);
    try testing.expectEqualSlices(u8, try be8(a, 2), Value.bytesOf((try ca.ready.block(a, Value.cidOf((try ca.ready.door(a)).get("read")).?)).get("version")).?);
    try testing.expectEqualSlices(u8, try be8(a, 2), Value.bytesOf((try cb.ready.block(a, Value.cidOf((try cb.ready.door(a)).get("read")).?)).get("version")).?);
    try testing.expect((try w.commit(ca.ready)) == .committed);
    try testing.expectEqualSlices(u8, try be8(a, 2), (try takenOf(a, w.store(), "chain", tx, "next/heard")).?.version);
    // The first took version 2: the second's write loses its condition on kernel/taken, nothing of
    // it written; its rerun (the same in) takes version 3; then the same ping is 409 ERR_NOT_NEWER.
    const late = try w.commit(cb.ready);
    try testing.expect(late == .committed);
    try testing.expectEqual(@as(usize, 1), late.committed.reruns);
    try testing.expectEqualSlices(u8, try be8(a, 3), (try takenOf(a, w.store(), "chain", tx, "next/heard")).?.version);
    try refusedAs(try w.enter(pb), 409, "ERR_NOT_NEWER");
    try testing.expectEqualSlices(u8, try be8(a, 3), (try takenOf(a, w.store(), "chain", tx, "next/heard")).?.version);
    // Another route than the subscription names; an app check refusing after the kernel's passed.
    _ = try r.chain.putFact(a, tx, try be8(a, 4), try chainRec(a, tx, &.{.{ "status", S("mined") }}));
    try refusedAs(try w.enter(try pingArrival(w, "next/ev", "chain", tx)), 403, "ERR_NOT_SUBSCRIBED");
    try follow(w, "chain", tx, "next/heardno", "f3");
    try refusedAs(try w.enter(try pingArrival(w, "next/heardno", "chain", tx)), 418, "ERR_NO");
    // Ended: a later statement that ends the route.
    try followAs(w, "chain", tx, "next/heardno", true, "f4");
    try refusedAs(try w.enter(try pingArrival(w, "next/heardno", "chain", tx)), 403, "ERR_NOT_SUBSCRIBED");
    try testing.expectEqualSlices(u8, try be8(a, 3), (try takenOf(a, w.store(), "chain", tx, "next/heard")).?.version);
}

test "a delivery from another instance: the fact arrives whole — not subscribed 403; taken from the arrival (door.read its version, the record's block kept, kernel/taken stated), nothing of the source read (its host serves no source by a handle); the handler handed the package; the same version 409, an older one 409, the next taken; a refusing check writes nothing and the next change is taken" {
    var r = try ReadWorld.init();
    defer r.deinit();
    const w = r.w;
    const a = w.a();
    _ = try r.peer.arrive(try signedBy(r.peer.a(), kk().stranger, "/ping", "", "dp1"));
    // Not subscribed: 403, nothing written.
    const tip0 = try w.tip();
    try refusedAs(try w.enter(try deliveryOf(w, r.peer, "/heard", "peer", "next/ping", null)), 403, "ERR_NOT_SUBSCRIBED");
    try testing.expectEqualSlices(u8, tip0, try w.tip());
    try follow(w, "peer", "next/ping", "/heard", "dfp1");
    // Version 1, delivered: taken; what was taken is what arrived.
    const h1 = try handed(a, r.peer, "next/ping", null);
    try testing.expectEqual(@as(usize, 16), h1.version.len); // tick ‖ i
    const c1 = try w.enter(try deliveryArrival(w, "/heard", "peer", "next/ping", h1.version, h1.record));
    try testing.expect(c1 == .ready);
    const rd = try c1.ready.block(a, Value.cidOf((try c1.ready.door(a)).get("read")).?);
    try testing.expectEqualStrings("peer", rd.get("source").?.string);
    try testing.expectEqualStrings("next/ping", rd.get("name").?.string);
    try testing.expectEqualSlices(u8, h1.version, Value.bytesOf(rd.get("version")).?);
    try testing.expectEqualSlices(u8, h1.cid, rd.get("cid").?.cid); // the kernel's own cid of the record: the source's
    const o1 = try w.commit(c1.ready);
    try testing.expect(o1 == .committed);
    const d1 = try admDoor(w.store(), a, o1.committed.admitted);
    try testing.expect(hasCidIn(d1.get("blocks").?.array, h1.cid));
    try testing.expect(try w.store().has(h1.cid));
    // The arrival is the package itself: no `received` (no check rewrote it).
    try testing.expect(d1.get("received") == null);
    const tk1 = (try takenOf(a, w.store(), "peer", "next/ping", "/heard")).?;
    try testing.expectEqualSlices(u8, h1.version, tk1.version);
    // The handler: handed the package {source, name, version, cid, record}.
    const pkg = try cbor.decode(a, (try w.fileAt("next/event/v")).?);
    try testing.expectEqualStrings("peer", pkg.get("source").?.string);
    try testing.expectEqualSlices(u8, h1.version, Value.bytesOf(pkg.get("version")).?);
    try testing.expectEqualSlices(u8, try cbor.encode(a, h1.record), try cbor.encode(a, pkg.get("record").?));
    // plan-ka-step-contract: the stored package links the record (`cid`), the record a block of its
    // own, not kept inline as well — nothing stored twice; the admitting step's arrival links the
    // package, and an app reading that step gets the package with its record.
    const st1 = try settledOf(w.store(), a, o1.committed.admitted);
    const pl = Value.cidOf(st1.get("arrival").?.get("firing")).?;
    const kept = (try w.store().get(a, pl)).?;
    try testing.expect(kept.get("record") == null);
    try testing.expectEqualSlices(u8, h1.cid, Value.cidOf(kept.get("cid")).?);
    try testing.expectEqual(@as(usize, 4), kept.map.len); // {source, name, version, cid}
    const fv = (try creationArrival(a, w.store(), @intCast(Value.intOf(st1.get("tick")).?))).get("firing").?;
    try testing.expectEqualStrings("/heard", Value.str(fv.get("name")).?);
    try testing.expectEqualSlices(u8, try cbor.encode(a, pkg), try cbor.encode(a, fv.get("record").?));
    try testing.expectEqualSlices(u8, pl, Value.cidOf(fv.get("id")).?);
    // The same version again: 409, nothing written.
    const tip1 = try w.tip();
    try refusedAs(try w.enter(try deliveryArrival(w, "/heard", "peer", "next/ping", h1.version, h1.record)), 409, "ERR_NOT_NEWER");
    try testing.expectEqualSlices(u8, tip1, try w.tip());
    // Versions 2 and 3 of the peer's fact; 3 delivered first (taken), then 2: older than the one taken, 409.
    _ = try r.peer.arrive(try signedBy(r.peer.a(), kk().stranger, "/ping", "x", "dp2"));
    _ = try r.peer.arrive(try signedBy(r.peer.a(), kk().stranger, "/ping", "y", "dp3"));
    try land(w, try deliveryOf(w, r.peer, "/heard", "peer", "next/ping", 2));
    try refusedAs(try w.enter(try deliveryOf(w, r.peer, "/heard", "peer", "next/ping", 1)), 409, "ERR_NOT_NEWER");
    try testing.expectEqualSlices(u8, (try handed(a, r.peer, "next/ping", 2)).version, (try takenOf(a, w.store(), "peer", "next/ping", "/heard")).?.version);
    // A route whose check refuses: nothing written, its taken mark unchanged; the next change is
    // checked on its own (here refused again by the same check: it refuses every firing).
    try follow(w, "peer", "next/ping", "/heardno", "dfp2");
    const tip3 = try w.tip();
    try refusedAs(try w.enter(try deliveryOf(w, r.peer, "/heard", "peer", "next/ping", 2)), 409, "ERR_NOT_NEWER");
    try refusedAs(try w.enter(try deliveryOf(w, r.peer, "/heardno", "peer", "next/ping", 2)), 418, "ERR_NO");
    try testing.expectEqualSlices(u8, tip3, try w.tip());
    try testing.expect((try takenOf(a, w.store(), "peer", "next/ping", "/heardno")) == null);
    // Nothing of the source is read: `peer` is no source this world's host serves (ReadWorld); every
    // version above was taken from its arrival alone.
    _ = try r.peer.arrive(try signedBy(r.peer.a(), kk().stranger, "/ping", "z", "dp4"));
    try land(w, try deliveryOf(w, r.peer, "/heard", "peer", "next/ping", null));
    try testing.expectEqualSlices(u8, (try handed(a, r.peer, "next/ping", null)).version, (try takenOf(a, w.store(), "peer", "next/ping", "/heard")).?.version);
}

test "check response: a delivered fact whose route's check answers a response — the response is the call's answer (the host's to note), nothing written, nothing taken" {
    var r = try ReadWorld.init();
    defer r.deinit();
    const w = r.w;
    const a = w.a();
    _ = try r.peer.arrive(try signedBy(r.peer.a(), kk().stranger, "/ping", "", "da1"));
    try follow(w, "peer", "next/ping", "/heardans", "dfa1");
    const tip = try w.tip();
    const c = try w.enter(try deliveryOf(w, r.peer, "/heardans", "peer", "next/ping", null));
    try testing.expect(c == .read);
    try testing.expectEqual(@as(i128, 200), c.read.answer.status);
    try testing.expectEqualStrings("{\"outputs\":[]}", c.read.answer.body);
    try testing.expectEqualSlices(u8, tip, try w.tip());
    try testing.expect((try takenOf(a, w.store(), "peer", "next/ping", "/heardans")) == null);
}

test "a delivery from another instance, two writers sharing no queue: v1 and v2 passed at one state — v2's write lands first, v1's write is refused on its read of kernel/taken/… and its rerun answers 409 (v1 never taken); v1 first, v2's rerun takes v2; the same version twice: one lands, the other's rerun 409; an ending statement landing between a delivery's pass and its write: the rerun answers 403" {
    var r = try ReadWorld.init();
    defer r.deinit();
    const w = r.w;
    const a = w.a();
    var kb = try Kern.writer(try Kern.fresh(), w);
    defer kb.close();
    const ha = w.host();
    const hb = kb.host();
    const taken = try logm.takenFactName(a, "peer", "next/ping", "/heard");
    try follow(w, "peer", "next/ping", "/heard", "rw0");
    for ([_][]const u8{ "a", "b", "c", "d", "e" }, 0..) |b, i| _ = try r.peer.arrive(try signedBy(r.peer.a(), kk().stranger, "/ping", b, try std.fmt.allocPrint(a, "rwp{d}", .{i})));
    // Round 1: v1 on A, v2 on B, both passed at one state; B's write first, then A's.
    var p1 = try ha.pass(try deliveryOf(w, r.peer, "/heard", "peer", "next/ping", 0));
    var p2 = try hb.pass(try deliveryOf(w, r.peer, "/heard", "peer", "next/ping", 1));
    try testing.expect(p1.out == .commit and p1.out.commit.step != null);
    try testing.expect(p2.out == .commit and p2.out.commit.step != null);
    try testing.expect(holdsOn(p1, taken) and holdsOn(p2, taken));
    try testing.expectEqual(@as(usize, 0), try hb.write(&p2));
    const after2 = Saved.of(&w.mem);
    try testing.expectEqual(@as(usize, 1), try ha.write(&p1));
    try refusedAs(try checkedOf(a, p1), 409, "ERR_NOT_NEWER");
    try after2.same(&w.mem);
    try testing.expectEqualSlices(u8, (try handed(a, r.peer, "next/ping", 1)).version, (try takenOf(a, w.store(), "peer", "next/ping", "/heard")).?.version);
    // Round 2: v3 on A, v4 on B; A's write first: B's write refused on its taken read, its rerun takes v4.
    var p3 = try ha.pass(try deliveryOf(w, r.peer, "/heard", "peer", "next/ping", 2));
    var p4 = try hb.pass(try deliveryOf(w, r.peer, "/heard", "peer", "next/ping", 3));
    try testing.expectEqual(@as(usize, 0), try ha.write(&p3));
    try testing.expectEqual(@as(usize, 1), try hb.write(&p4));
    try testing.expect(p4.out == .commit and p4.out.commit.step != null);
    try testing.expectEqualSlices(u8, (try handed(a, r.peer, "next/ping", 3)).version, (try takenOf(a, w.store(), "peer", "next/ping", "/heard")).?.version);
    // Round 3: v5 twice, on A and on B; one lands, the other's rerun answers 409.
    var p5a = try ha.pass(try deliveryOf(w, r.peer, "/heard", "peer", "next/ping", 4));
    var p5b = try hb.pass(try deliveryOf(w, r.peer, "/heard", "peer", "next/ping", 4));
    try testing.expectEqual(@as(usize, 0), try ha.write(&p5a));
    const after5 = Saved.of(&w.mem);
    try testing.expectEqual(@as(usize, 1), try hb.write(&p5b));
    try refusedAs(try checkedOf(a, p5b), 409, "ERR_NOT_NEWER");
    try after5.same(&w.mem);
    try testing.expectEqual(@as(usize, 4), (try w.store().events(a, .{ .name = taken })).len);
    // Round 4: a delivery passed on B; the route's subscription ended on A before B's write: B's rerun 403.
    _ = try r.peer.arrive(try signedBy(r.peer.a(), kk().stranger, "/ping", "f", "rwp9"));
    var p6 = try hb.pass(try deliveryOf(w, r.peer, "/heard", "peer", "next/ping", null));
    try testing.expect(p6.out == .commit and p6.out.commit.step != null);
    try followAs(w, "peer", "next/ping", "/heard", true, "rw1");
    const ended = Saved.of(&w.mem);
    try testing.expectEqual(@as(usize, 1), try hb.write(&p6));
    try refusedAs(try checkedOf(a, p6), 403, "ERR_NOT_SUBSCRIBED");
    try ended.same(&w.mem);
}

// ---------------------------------------------------------------- a delivery meets the request door
//
// A fact delivered from another instance is passed in as a request to the subscriber's route (a
// request row): after the bookkeeping (subscribed, newer than taken: they prove nothing), THE DOOR a
// request meets — the route's row's door: a fact that is a request record is handed to it (the
// default door: a signature part verified, admitted once by its replay key); anything else has no
// proven sender — then the row's role, then its checks. What passes today: a signed request record
// at a row whose role its signer holds; an unsigned fact (plain data) only at a row whose role is
// `anyone`, judged by that row's checks.

/// A delivery of `record` at `version` (8 bytes, n) of the peer's fact next/msg to `route`.
fn msgDelivery(w: *World, route: []const u8, n: u64, record: Value) !Value {
    return deliveryArrival(w, route, "peer", "next/msg", try be8(w.a(), n), record);
}

test "a delivery meets the request door: (i) a signed request record addressed to this instance at a `user` row with a check — admitted, its signer the door's principal, its replay key stated; (ii) at a row whose role the signer lacks — 403 by the gate; (iii) an unsigned plain fact at an `anyone` row — admitted (no principal), and refused by a row's check; (iv) at a `user` row — 401; (v) signed to another key as counterparty — 401 by the default door's own rule; (vi) the same signed record again — the replay key's 409, at the same route and another; a read row is no delivery's row (404); each refusal writes nothing" {
    var r = try ReadWorld.init();
    defer r.deinit();
    const w = r.w;
    const a = w.a();
    for ([_][]const u8{ "/heard", "/heard2", "/heardno", "/heardu", "/hearda", "/srcread" }, 0..) |route, i|
        try follow(w, "peer", "next/msg", route, try std.fmt.allocPrint(a, "md{d}", .{i}));
    const signed = try signedBy(a, kk().stranger, "/messagebox/sendMessage", "hello", "msg1");
    const data = try row(a, &.{.{ "text", S("hello") }});
    const nothing = struct {
        fn refusedNothing(ww: *World, in: Value, status: i128, code: []const u8) !void {
            const tip = try ww.tip();
            try refusedAs(try ww.enter(in), status, code);
            try testing.expectEqualSlices(u8, tip, try ww.tip());
        }
    }.refusedNothing;
    // (i) Signed, addressed here, at /heardu (role user, a check): admitted.
    const c = try w.enter(try msgDelivery(w, "/heardu", 1, signed));
    try testing.expect(c == .ready);
    const o = try w.commit(c.ready);
    try testing.expect(o == .committed);
    const d = try admDoor(w.store(), a, o.committed.admitted);
    try testing.expectEqualSlices(u8, &kk().stranger.public, Value.bytesOf(d.get("principal")).?);
    try testing.expectEqualStrings("kernel.full", d.get("scheme").?.string);
    const uk = Value.cidOf(d.get("unique")).?;
    try testing.expectEqualSlices(u8, try signedKey(a, signed), uk);
    try testing.expect((try w.store().events(a, .{ .name = try logm.uniqueFactName(a, uk) })).len == 1);
    try testing.expectEqualSlices(u8, try be8(a, 1), (try takenOf(a, w.store(), "peer", "next/msg", "/heardu")).?.version);
    // (ii) Signed by the same sender (another message), at /hearda (role next.admin, not held): 403.
    const signed2 = try signedBy(a, kk().stranger, "/messagebox/sendMessage", "again", "msg2");
    try nothing(w, try msgDelivery(w, "/hearda", 1, signed2), 403, "ERR_FORBIDDEN");
    try testing.expect((try takenOf(a, w.store(), "peer", "next/msg", "/hearda")) == null);
    // (iii) Unsigned plain data at /heard (anyone, a passing check): admitted, no principal; at
    // /heardno (anyone, a refusing check): refused by the check.
    const p = try w.enter(try msgDelivery(w, "/heard", 1, data));
    try testing.expect(p == .ready);
    const po = try w.commit(p.ready);
    const pd = try admDoor(w.store(), a, po.committed.admitted);
    try testing.expect(pd.get("principal") == null and pd.get("unique") == null);
    try nothing(w, try msgDelivery(w, "/heardno", 1, data), 418, "ERR_NO");
    // (iv) Unsigned at /heardu (user): no proven sender, 401 — a request record unsigned the same.
    try nothing(w, try msgDelivery(w, "/heardu", 2, data), 401, "ERR_UNAUTHORIZED");
    try nothing(w, try msgDelivery(w, "/heardu", 2, try plain(a, "/messagebox/sendMessage", "x")), 401, "ERR_UNAUTHORIZED");
    // (v) Signed by the stranger to another key as counterparty: the default door refuses it, 401.
    const elsewhere = try signedOverTo(a, kk().stranger, &kk().admin.public, try payload(a, "/messagebox/sendMessage", "hi"), "msg3");
    const ev = try w.enter(try msgDelivery(w, "/heardu", 2, elsewhere));
    try refusedAs(ev, 401, "ERR_AUTH_FAILED");
    try testing.expectEqualStrings("full: the counterparty is another key (only anyone or this instance's key can be verified here)", ev.refused.reason);
    // (vi) The signed record of (i) again: as a newer version at /heardu, and at /heard2 — the replay
    // key's 409; the same version at /heardu — the taken mark's 409, before the door.
    try nothing(w, try msgDelivery(w, "/heardu", 3, signed), 409, "ERR_REPLAYED");
    try nothing(w, try msgDelivery(w, "/heard2", 1, signed), 409, "ERR_REPLAYED");
    try nothing(w, try msgDelivery(w, "/heardu", 1, signed), 409, "ERR_NOT_NEWER");
    // A read row (and no row) is no delivery's row: 404.
    try nothing(w, try msgDelivery(w, "/srcread", 1, data), 404, "ERR_NOT_FOUND");
    try nothing(w, try msgDelivery(w, "/nowhere", 1, data), 404, "ERR_NOT_FOUND");
}

test "a delivery's door from two writers sharing no queue: the signer's role revoked between the pass and its write — the write is refused on the grant it read and the rerun answers 403; one signed record at two routes passed at one state — one lands, the other's rerun answers the replay key's 409" {
    var r = try ReadWorld.init();
    defer r.deinit();
    const w = r.w;
    const a = w.a();
    var kb = try Kern.writer(try Kern.fresh(), w);
    defer kb.close();
    const ha = w.host();
    const hb = kb.host();
    for ([_][]const u8{ "/hearda", "/heard", "/heard2" }, 0..) |route, i|
        try follow(w, "peer", "next/msg", route, try std.fmt.allocPrint(a, "dr{d}", .{i}));
    try testing.expect(try grantRoleBy(w, kk().root, "add", "next.admin", &kk().stranger.public, "drg1"));
    // Round 1: B passes the delivery (the gate reads the grant); A removes the grant; B's write.
    const s1 = try signedBy(a, kk().stranger, "/messagebox/sendMessage", "one", "drm1");
    var pb = try hb.pass(try msgDelivery(w, "/hearda", 1, s1));
    try testing.expect(pb.out == .commit and pb.out.commit.step != null);
    try testing.expect(try grantRoleBy(w, kk().root, "remove", "next.admin", &kk().stranger.public, "drg2"));
    const removed = Saved.of(&w.mem);
    try testing.expectEqual(@as(usize, 1), try hb.write(&pb));
    try refusedAs(try checkedOf(a, pb), 403, "ERR_FORBIDDEN");
    try removed.same(&w.mem);
    // Round 2: one signed record at /heard on A and at /heard2 on B, both passed at one state.
    const s2 = try signedBy(a, kk().stranger, "/messagebox/sendMessage", "two", "drm2");
    var qa = try ha.pass(try msgDelivery(w, "/heard", 1, s2));
    var qb = try hb.pass(try msgDelivery(w, "/heard2", 1, s2));
    try testing.expect(qa.out == .commit and qa.out.commit.step != null);
    try testing.expect(qb.out == .commit and qb.out.commit.step != null);
    try testing.expectEqual(@as(usize, 0), try ha.write(&qa));
    const landed = Saved.of(&w.mem);
    try testing.expectEqual(@as(usize, 1), try hb.write(&qb));
    try refusedAs(try checkedOf(a, qb), 409, "ERR_REPLAYED");
    try landed.same(&w.mem);
    try testing.expect((try takenOf(a, w.store(), "peer", "next/msg", "/heard2")) == null);
}

test "chain slice (K-4): what is gone is refused — an arrival naming service, place or blocks, a subscription's arrival that is not {from: \"sub\", name: kernel/srv/sub/<source>/<fact>, body: {route}} (source chain) or body {route, version, record} (an instance); FORMAT 38 written" {
    var r = try ReadWorld.init();
    defer r.deinit();
    const w = r.w;
    const a = w.a();
    const base = try pingArrival(w, "next/heard", "chain", "chain/tip");
    const ans = base.get("arrival").?.get("answer").?;
    for ([_][]const u8{ "service", "place", "blocks" }) |k| {
        const c = try w.enter(try withField(a, base, "arrival", try withField(a, base.get("arrival").?, k, S("x"))));
        try testing.expect(c == .invalid);
    }
    const at = base.get("time").?;
    const route = try row(a, &.{.{ "route", S("next/heard") }});
    // A name that is no subscription's; a body with more than its route; no body.
    const old = try pingAnswer(a, "chain/tip", route);
    try testing.expect((try w.enter(try inOf(a, "answer", old, at))) == .invalid);
    const extra = try pingAnswer(a, "kernel/srv/sub/chain/chain/tip", try row(a, &.{ .{ "route", S("next/heard") }, .{ "record", cbor.int(1) } }));
    try testing.expect((try w.enter(try inOf(a, "answer", extra, at))) == .invalid);
    try testing.expect((try w.enter(try inOf(a, "answer", try withField(a, ans, "body", null), at))) == .invalid);
    const seg = try pingAnswer(a, "kernel/srv/sub/chain", route);
    try testing.expect((try w.enter(try inOf(a, "answer", seg, at))) == .invalid);
    // From an instance: the fact is delivered, never only a route; the version bytes, not empty; the
    // record there; nothing more. The chain area's arrival carries no fact.
    const peer_name = "kernel/srv/sub/peer/next/ping";
    try testing.expect((try w.enter(try inOf(a, "answer", try pingAnswer(a, peer_name, route), at))) == .invalid);
    const rec = try row(a, &.{.{ "x", cbor.int(1) }});
    for ([_][]const struct { []const u8, Value }{
        &.{ .{ "route", S("next/heard") }, .{ "version", .{ .bytes = "" } }, .{ "record", rec } },
        &.{ .{ "route", S("next/heard") }, .{ "version", S("v1") }, .{ "record", rec } },
        &.{ .{ "route", S("next/heard") }, .{ "version", .{ .bytes = "v1" } } },
        &.{ .{ "route", S("next/heard") }, .{ "version", .{ .bytes = "v1" } }, .{ "record", rec }, .{ "cid", cbor.int(1) } },
    }) |fields| {
        try testing.expect((try w.enter(try inOf(a, "answer", try pingAnswer(a, peer_name, try row(a, fields)), at))) == .invalid);
    }
    const chain_fact = try pingAnswer(a, "kernel/srv/sub/chain/chain/tip", try row(a, &.{ .{ "route", S("next/heard") }, .{ "version", .{ .bytes = "v1" } }, .{ "record", rec } }));
    try testing.expect((try w.enter(try inOf(a, "answer", chain_fact, at))) == .invalid);
    // A row field of the old shapes is refused by the row rule.
    try testing.expect((try dispatch.problem(a, try row(a, &.{ .{ "kind", S("event") }, .{ "name", S("next/x") }, .{ "service", S("chain") }, .{ "handler", S("next.main.event") } }))) != null);
    // The store's format.
    const f = (try w.mem.keys.get(a, "mformat")).?;
    try testing.expectEqual(@as(i128, 38), (try cbor.decode(a, f)).int);
    // A store of an older format — 37 (before the doors: the host gathered the auth headers, the
    // fixed strip, door.received), 36 (before the chain app: kernel.beef, the status arrival), 32 (before the session facts: the host kept BRC-103 sessions), 26 (before runtime stage B: kernel facts holding hashes), 25
    // (before the step model: threads of `args`, `awaits`, `result`), 22 (before the chain module:
    // the BEEF a raw block, no door.relied) — is refused, nothing read of it (no migration).
    for ([_]i64{ 37, 36, 32, 26, 25, 22 }) |older| {
        w.mem.keys.begin();
        try w.mem.keys.put("mformat", try cbor.encode(a, cbor.int(older)));
        try w.mem.keys.commit();
        try testing.expectError(error.OldFormat, w.enter(try pingArrival(w, "next/heard", "chain", "chain/tip")));
    }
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

/// The versions (8-byte counters) a route took from `source`'s `fact`, in the order taken (each
/// admitting step's `kernel/taken/…` statement → its read).
fn takenBy(w: *World, route: []const u8, source: []const u8, fact: []const u8) ![]const u64 {
    const a = w.a();
    var out: std.ArrayListUnmanaged(u64) = .empty;
    for (try w.store().events(a, .{ .name = try logm.takenFactName(a, source, fact, route) })) |r| {
        const rd = (try w.store().get(a, r.record)).?;
        try out.append(a, std.mem.readInt(u64, Value.bytesOf(rd.get("version")).?[0..8], .big));
    }
    return out.items;
}

test "plan-host-events 9: the general service call — a step (and its in-VM callee) states kernel/srv/<service>/<path> under the kernel's name, the calling app in `from`, the record as passed, listed on its update; no permission check; the shape refused; refused in a check and a read row" {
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
    const em = u.get("facts").?.array;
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
    // Not in a check or a read row.
    const tip0 = try w.tip();
    const ck = try w.check(try plain(a, "/srvcheck", ""));
    try testing.expect(ck == .refused);
    try testing.expect(std.mem.indexOf(u8, ck.refused.reason, "srv: not in a check or a read") != null);
    const rd = try w.check(try plain(a, "/srvread", ""));
    try testing.expect(rd == .read);
    try testing.expect(std.mem.indexOf(u8, Value.str((try cbor.decode(a, rd.read.answer.body)).get("error")).?, "srv: not in a check or a read") != null);
    try testing.expectEqualSlices(u8, tip0, try w.tip());
    try testing.expectEqual(@as(usize, 2), (try w.store().events(a, .{ .name = "kernel/srv/", .prefix = true })).len);
}

test "plan-host-events 9: two apps follow one fact — two statements under kernel/srv/sub/<source>/<fact>, both live; each route takes each version once, in order; a repeat to one route is ERR_NOT_NEWER while the other still takes it; ending one route leaves the other live; a route nobody stated is ERR_NOT_SUBSCRIBED" {
    var r = try srvWorld();
    defer r.deinit();
    const w = r.w;
    const a = w.a();
    const tx = "chain/proof/tx/ab";
    const sub = "kernel/srv/sub/chain/chain/proof/tx/ab";
    // Nobody stated either route.
    try refusedAs(try w.enter(try pingArrival(w, "next/heard", "chain", tx)), 403, "ERR_NOT_SUBSCRIBED");
    try refusedAs(try w.enter(try pingArrival(w, "listen/heard", "chain", tx)), 403, "ERR_NOT_SUBSCRIBED");
    // `next` and `listen` each state a subscription: two statements under the one name, no app in it.
    try follow(w, "chain", tx, "next/heard", "t1");
    try listenFollow(w, "chain", tx, "listen/heard", false, "t2");
    const stmts = try w.store().events(a, .{ .name = sub });
    try testing.expectEqual(@as(usize, 2), stmts.len);
    try testing.expectEqualStrings("next", (try w.store().get(a, stmts[0].record)).?.get("from").?.string);
    try testing.expectEqualStrings("listen", (try w.store().get(a, stmts[1].record)).?.get("from").?.string);
    try testing.expectEqualStrings("listen/heard", (try w.store().get(a, stmts[1].record)).?.get("request").?.get("route").?.string);
    // A route no statement names is not subscribed.
    try refusedAs(try w.enter(try pingArrival(w, "next/heardno", "chain", tx)), 403, "ERR_NOT_SUBSCRIBED");
    // Version 1: each route takes it (a route's first delivery is the latest version); then version
    // 2: `next`'s route takes it, each delivery its own arrival.
    _ = try r.chain.putFact(a, tx, try be8(a, 1), try chainRec(a, tx, &.{.{ "status", S("pending") }}));
    try land(w, try pingArrival(w, "next/heard", "chain", tx));
    try land(w, try pingArrival(w, "listen/heard", "chain", tx));
    _ = try r.chain.putFact(a, tx, try be8(a, 2), try chainRec(a, tx, &.{.{ "status", S("mined") }}));
    try land(w, try pingArrival(w, "next/heard", "chain", tx));
    // A repeat to `next`'s route: nothing after the one it took; `listen`'s still takes 2.
    try refusedAs(try w.enter(try pingArrival(w, "next/heard", "chain", tx)), 409, "ERR_NOT_NEWER");
    try land(w, try pingArrival(w, "listen/heard", "chain", tx));
    try refusedAs(try w.enter(try pingArrival(w, "listen/heard", "chain", tx)), 409, "ERR_NOT_NEWER");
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
    try refusedAs(try w.enter(try pingArrival(w, "next/heard", "chain", tx)), 403, "ERR_NOT_SUBSCRIBED");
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
}

// ---------------------------------------------------------------- the chain slice's fixture app (test/call/txstatus)

/// The txstatus fixture booted into `d` from the default image over the chain app (test/boot/chain,
/// installed first: its rows name chain.beef and call chain.follow).
fn bootTxstatus(a: std.mem.Allocator, run: *runner.Runner, d: *Mem) !void {
    var src = bt.Mem.init(a);
    const chain_app = br.AppFiles{ .entry = "../chain", .files = try bt.walkDir(a, &src, "test/boot/chain", false) };
    const app = br.AppFiles{ .entry = "../txstatus", .files = try bt.walkDir(a, &src, "test/call/txstatus", false) };
    var img = try bt.image(a, &src, "{\"install\": [\"../chain\", \"../txstatus\"]}");
    _ = try booted(try bootInto(a, run, d, &src, try bootArgs(a, img.items(), &.{ chain_app, app })));
}

test "the fixture app txstatus: booted from its folder over the chain app; a submit's row names chain.beef — the admitting step follows the transaction (chain/tx/<txid>, the request's body typed BEEF: read back as the BEEF object) and the handler `on`s the follow fact; a handler's chain.follow (an in-VM call of the chain app) follows a BEEF it made from bytes; bytes that are no BEEF are the type's refusal, nothing called; the read row answers what it holds" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    const run = try Kern.fresh();
    var d = Mem.init(testing.allocator);
    defer d.deinit();
    try bootTxstatus(a, run, &d);
    var svc = try ChainHost.init(testing.allocator);
    defer svc.deinit();
    var k = try Kern.chained(run, a, &d, &svc);
    defer k.close();
    // The chain app is the one holder of the chain service.
    try testing.expect(try grants.holdsService(a, k.store(), null, "chain", grants.CHAIN));
    try testing.expect(!try grants.holdsService(a, k.store(), null, "txstatus", grants.CHAIN));
    const txid = try svc.txidHex(0);
    const at = struct {
        fn of(al: std.mem.Allocator, key: []const u8, v: Value, n: i64) !Value {
            if (std.mem.eql(u8, key, "request")) return reqIn(al, v, 0, try stamp(al, n));
            return inOf(al, key, v, try stamp(al, n));
        }
    }.of;
    // The submit: the BEEF type maps the body (an empty one is no BEEF: its refusal, 400 ERR_BEEF),
    // admits, then chain.beef; the handler answers the txid.
    const empty = (try k.enter(try at(a, "request", try plain(a, "/txstatus/submit", ""), 1))).refused;
    try testing.expectEqual(@as(i128, 400), empty.status);
    try testing.expectEqualStrings("ERR_BEEF", empty.code.?);
    const c = try k.enter(try at(a, "request", try plain(a, "/txstatus/submit", try svc.beef(0)), 2));
    // The host's join: the half kept with the pass rides its write.
    const o = try commitDue(k.host(), c.ready);
    try testing.expect(o == .committed);
    try testing.expectEqual(@as(i128, 200), o.committed.answer.?.status);
    try testing.expectEqualStrings(txid, (try bodyOf(a, o.committed.answer)).get("txid").?.string);
    // The handler was handed the BEEF object (the type's hydrate), whose wire bytes are the bytes sent.
    var sent_sha: [32]u8 = undefined;
    std.crypto.hash.sha2.Sha256.hash(try svc.beef(0), &sent_sha, .{});
    try testing.expectEqualSlices(u8, &sent_sha, Value.bytesOf((try bodyOf(a, o.committed.answer)).get("sha256")).?);
    try testing.expectEqual(@as(usize, 1), d.parts.items.len);
    // The instance follows the transaction: chain/tx/<txid>, one version (the admitting step's).
    const followed = try std.mem.concat(a, u8, &.{ "chain/tx/", txid });
    try testing.expectEqual(@as(usize, 1), (try k.store().events(a, .{ .name = followed })).len);
    const asked = svc.asked.items.len;
    try testing.expect(asked > 0);
    // The read: submitted, the follow fact read back as the BEEF object (a typed BEEF statement),
    // nothing heard yet.
    const r0 = try k.enter(try at(a, "request", try plain(a, try std.mem.concat(a, u8, &.{ "/txstatus/tx/", txid }), ""), 3));
    const b0 = try cbor.decode(a, r0.read.answer.body);
    try testing.expect(b0.get("submitted").?.bool);
    try testing.expectEqualStrings("beef", b0.get("followed").?.string);
    try testing.expect(b0.get("heard").? == .null);
    try testing.expectEqual(@as(i128, 404), (try k.enter(try at(a, "request", try plain(a, "/txstatus/tx/00", ""), 4))).read.answer.status);
    try testing.expectEqual(asked, svc.asked.items.len);
    // A program's BEEF object made from bytes (/txstatus/make: chain.record.Object.fromWire in the
    // handler), handed to the chain app's call function chain.follow: the chain passes it; the call
    // follows the transaction. Bytes that are no BEEF: the BEEF type's refusal, answered, nothing
    // called.
    const made = try commitDue(k.host(), (try k.enter(try at(a, "request", try plain(a, "/txstatus/make", try svc.beef(2)), 12))).ready);
    try testing.expectEqual(@as(i128, 200), made.committed.answer.?.status);
    const txid2 = try svc.txidHex(2);
    try testing.expectEqualStrings(txid2, (try bodyOf(a, made.committed.answer)).get("txid").?.string);
    try testing.expect(svc.asked.items.len > asked);
    try testing.expectEqual(@as(usize, 1), (try k.store().events(a, .{ .name = try std.mem.concat(a, u8, &.{ "chain/tx/", txid2 }) })).len);
    const r2 = try k.enter(try at(a, "request", try plain(a, try std.mem.concat(a, u8, &.{ "/txstatus/tx/", txid2 }), ""), 13));
    try testing.expectEqualStrings("beef", (try cbor.decode(a, r2.read.answer.body)).get("followed").?.string);
    const checks = svc.checks;
    const nb = try commitDue(k.host(), (try k.enter(try at(a, "request", try plain(a, "/txstatus/make", "not a beef"), 14))).ready);
    try testing.expectEqual(@as(i128, 400), nb.committed.answer.?.status);
    try testing.expectEqualStrings(chainlib.record.NOT_A_BEEF_BODY, (try bodyOf(a, nb.committed.answer)).get("reason").?.string);
    try testing.expectEqual(checks, svc.checks);
}

/// The fixture app beefsdk (test/call/beefsdk: a BEEF row naming chain.beef, written with the SDK)
/// booted into `d` from its folder (its build output left out), over the chain app (installed first).
fn bootBeefSdk(a: std.mem.Allocator, run: *runner.Runner, d: *Mem) !void {
    var src = bt.Mem.init(a);
    const chain_app = br.AppFiles{ .entry = "../chain", .files = try bt.walkDir(a, &src, "test/boot/chain", false) };
    const app = br.AppFiles{ .entry = "../beefsdk", .files = try bt.walkDir(a, &src, "test/call/beefsdk", true) };
    var img = try bt.image(a, &src, "{\"install\": [\"../chain\", \"../beefsdk\"]}");
    _ = try booted(try bootInto(a, run, d, &src, try bootArgs(a, img.items(), &.{ chain_app, app })));
}

fn sha256Of(b: []const u8) [32]u8 {
    var h: [32]u8 = undefined;
    std.crypto.hash.sha2.Sha256.hash(b, &h, .{});
    return h;
}

/// The BEEF `svc.beef(i)` (V1) in another form: V2 (the same entries), or Atomic (BRC-95: its magic,
/// the subject's txid, internal order, then the BEEF).
const BeefForm = enum { v1, v2, atomic };

fn beefAs(a: std.mem.Allocator, svc: *ChainHost, i: u32, form: BeefForm) ![]const u8 {
    const v1 = try svc.beef(i);
    switch (form) {
        .v1 => return v1,
        .v2 => {
            var b = try chainlib.beef.parse(a, v1);
            b.version = chainlib.beef.V2;
            return chainlib.beef.serialize(a, b);
        },
        .atomic => {
            var out: std.ArrayList(u8) = .empty;
            try out.appendSlice(a, &std.mem.toBytes(std.mem.nativeToLittle(u32, chainlib.beef.ATOMIC)));
            try out.appendSlice(a, &chainlib.beef.txidOf(try svc.spend(i)));
            try out.appendSlice(a, v1);
            return out.items;
        },
    }
}

test "the BEEF on the type mechanism: a BEEF row naming chain.beef written with the SDK (beefsdk), end to end (V1, V2, Atomic) — the body mapped by the type: the stored envelope {form, beef, txid, subject?} where the body was, the blocks the type's map names (the pointer record without block or proves, each transaction, each merkle node) the very blocks the admitting step carries; door.type the BEEF type; the follow fact chain/tx/<txid> the envelope, typed BEEF; the check and the handler handed the BEEF object and ids [the pointer record, each transaction], its wire bytes the bytes sent exactly; chain.beef's `passed` entry the chain's pass {txid}; no block is the BEEF whole; two BEEFs sharing a parent put it once; the admitting step read by an app hydrated" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    const run = try Kern.fresh();
    var d = Mem.init(testing.allocator);
    defer d.deinit();
    try bootBeefSdk(a, run, &d);
    var svc = try ChainHost.init(testing.allocator);
    defer svc.deinit();
    var k = try Kern.chained(run, a, &d, &svc);
    defer k.close();
    const parent = chainlib.store.hashCid(.tx, svc.fund_txid);
    const beef_type = try cidm.ofRaw(a, try beefTypeWasm(a));
    for ([_]BeefForm{ .v1, .v2, .atomic }, 0..) |form, n| {
        const i: u32 = @intCast(n);
        const sent = try beefAs(a, &svc, i, form);
        // What the type's map makes of the bytes (the SDK's record.take): the blocks, the envelope.
        const taken = (try chainlib.record.take(a, sent)).ok.stored;
        const c = try k.enter(try reqIn(a, try plain(a, "/beefsdk/take", sent), 0, try stamp(a, @intCast(n + 1))));
        // The parent the three BEEFs share is put by the first admit only; the later ones find it held.
        try testing.expectEqual(n == 0, c.ready.buf.blocks.contains(&parent));
        // The chain names no blocks of its own: what the admitting step carries is the type's map,
        // each block once (no second copy).
        for (taken.blocks) |b| {
            if (std.mem.eql(u8, b.cid, &parent) and n > 0) continue;
            try testing.expectEqualSlices(u8, b.bytes, c.ready.buf.blocks.get(b.cid) orelse return error.TestUnexpectedResult);
        }
        const o = try commitDue(k.host(), c.ready);
        try testing.expectEqualStrings("finished", o.committed.state);
        for (taken.blocks) |b| try testing.expect(try k.store().has(b.cid));
        const b = try bodyOf(a, o.committed.answer);
        const sha = sha256Of(sent);
        const subject = chainlib.beef.txidOf(try svc.spend(i));
        var display = subject;
        std.mem.reverse(u8, &display);
        // The handler (sk.ArrivalOf(sk.Value): the object; chain.record.Object; sk.Passed.of over
        // passed[0]): the object's wire bytes are the bytes sent; ids [the pointer record, the
        // parent, the subject].
        try testing.expectEqualSlices(u8, &sha, Value.bytesOf(b.get("sha256")).?);
        try testing.expectEqualSlices(u8, &subject, Value.bytesOf(b.get("subject")).?);
        try testing.expectEqualSlices(u8, &subject, Value.bytesOf(b.get("txid")).?);
        try testing.expectEqualStrings(if (form == .atomic) "atomic" else "beef", Value.str(b.get("form")).?);
        const ids = b.get("ids").?.array;
        try testing.expectEqual(@as(usize, 3), ids.len);
        try testing.expectEqualSlices(u8, taken.pointer, Value.cidOf(ids[0]).?);
        try testing.expectEqualSlices(u8, &parent, Value.cidOf(ids[1]).?);
        try testing.expectEqualSlices(u8, &chainlib.store.hashCid(.tx, subject), Value.cidOf(ids[2]).?);
        // The check after chain.beef (sk.CheckInputOf(sk.Value)), what it passed on.
        try testing.expectEqualSlices(u8, &sha, Value.bytesOf(b.get("seen").?.get("sha256")).?);
        try testing.expectEqualSlices(u8, &subject, Value.bytesOf(b.get("seen").?.get("subject")).?);
        try testing.expectEqualSlices(u8, taken.pointer, Value.cidOf(b.get("seen").?.get("ids").?.array[0]).?);
        // The request record as stored: the envelope where the body was, its shape as before the
        // type ({form, beef, txid, subject? for an enveloped form}).
        const rec = (try k.store().get(a, try admRequest(k.store(), a, o.committed.admitted))).?;
        const env = rec.get("payload").?.get("body").?;
        try testing.expect(env == .map);
        try testing.expectEqual(@as(usize, if (form == .atomic) 4 else 3), env.map.len);
        try testing.expectEqualStrings(if (form == .atomic) "atomic" else "beef", Value.str(env.get("form")).?);
        try testing.expectEqualStrings(&std.fmt.bytesToHex(display, .lower), Value.str(env.get("txid")).?);
        try testing.expectEqualSlices(u8, taken.pointer, Value.cidOf(env.get("beef")).?);
        if (form == .atomic) try testing.expectEqualSlices(u8, &chainlib.store.hashCid(.tx, subject), Value.cidOf(env.get("subject")).?);
        try testing.expectEqualSlices(u8, try cbor.encode(a, try cbor.decode(a, try chainlib.cbor.encode(a, taken.envelope))), try cbor.encode(a, env));
        // The door: its type the BEEF type; no tx; passed[0] the chain's pass {txid}.
        const door = try admDoor(k.store(), a, o.committed.admitted);
        try testing.expectEqualSlices(u8, beef_type, Value.cidOf(door.get("type")).?);
        try testing.expect(door.get("tx") == null);
        const p0 = door.get("passed").?.array[0];
        try testing.expectEqual(@as(usize, 1), p0.map.len);
        try testing.expectEqualSlices(u8, &subject, Value.bytesOf(p0.get("txid")).?);
        // The follow fact chain/tx/<txid hex>: one statement, the stored envelope.
        const fs = try k.store().events(a, .{ .name = try std.mem.concat(a, u8, &.{ "chain/tx/", &std.fmt.bytesToHex(display, .lower) }) });
        try testing.expectEqual(@as(usize, 1), fs.len);
        try testing.expectEqualSlices(u8, try cbor.cidOfValue(a, env), fs[0].record);
        // The pointer record: the one parent block named; its BUMP with no block and no proves.
        const ptr = (try k.store().get(a, taken.pointer)).?;
        try testing.expectEqualSlices(u8, &parent, Value.cidOf(ptr.get("txs").?.array[0]).?);
        const b0 = ptr.get("bumps").?.array[0];
        try testing.expect(b0.get("block") == null and b0.get("proves") == null);
        // No block of the store is the BEEF's bytes.
        var it = d.blocks.valueIterator();
        while (it.next()) |v| try testing.expect(!std.mem.eql(u8, v.*, sent));
        // plan-ka-step-contract: an app reading the admitting step gets the request's body as the
        // handler does: the BEEF object (hydrated by the door's type), whose wire is the bytes sent.
        const adm = try settledOf(k.store(), a, o.committed.admitted);
        // plan-ka-step-context (N7): the handler's step, the thread's second, holds no request and no
        // door in its notes; it read both from the thread's first step.
        const hs = try lastOf(k.store(), a, o.committed.thread.?);
        try testing.expect(hs.get("request") == null and hs.get("door") == null);
        const rq = (try creationArrivalWith(a, k.store(), .{ .runner = run }, @intCast(Value.intOf(adm.get("tick")).?))).get("request").?;
        try testing.expectEqualSlices(u8, sent, try chainlib.record.wireOfObject(a, try chainlib.cbor.decode(a, try cbor.encode(a, rq.get("body").?))));
        try testing.expectEqualSlices(u8, taken.pointer, Value.cidOf(rq.get("ids").?.array[0]).?);
        try testing.expectEqualStrings("/beefsdk/take", Value.str(rq.get("path")).?);
    }
    // Bytes that are not a BEEF, and a BEEF not in its canonical encoding: the type's refusal, 400
    // ERR_BEEF with the existing texts; nothing admitted.
    for ([_][]const u8{ "{\"not\": \"beef\"}", "" }) |body| {
        const r = try k.enter(try reqIn(a, try plain(a, "/beefsdk/take", body), 0, try stamp(a, 9)));
        try testing.expect(r == .refused);
        try testing.expectEqual(@as(i128, 400), r.refused.status);
        try testing.expectEqualStrings("ERR_BEEF", r.refused.code.?);
        try testing.expectEqualStrings(chainlib.record.NOT_A_BEEF_BODY, r.refused.reason);
    }
    const nc = try nonCanonical(a, try svc.beef(5));
    const r = try k.enter(try reqIn(a, try plain(a, "/beefsdk/take", nc), 0, try stamp(a, 10)));
    try testing.expect(r == .refused);
    try testing.expectEqual(@as(i128, 400), r.refused.status);
    try testing.expectEqualStrings("ERR_BEEF", r.refused.code.?);
    try testing.expectEqualStrings(chainlib.record.NOT_CANONICAL, r.refused.reason);
}

test "the BEEF on the type mechanism: a BEEF whose BUMP is of a block of two transactions — its pointer record links the sibling's hash, a block nobody holds — is admitted (the type's hydrate over the blocks that are there), its handler handed the object, and the admitting step hydrated later from what the instance holds" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    const run = try Kern.fresh();
    var d = Mem.init(testing.allocator);
    defer d.deinit();
    try bootBeefSdk(a, run, &d);
    var svc = try ChainHost.init(testing.allocator);
    defer svc.deinit();
    svc.sibling = [_]u8{0x5a} ** 32;
    var k = try Kern.chained(run, a, &d, &svc);
    defer k.close();
    const sent = try svc.beef(0);
    const taken = (try chainlib.record.take(a, sent)).ok.stored;
    const sibling = chainlib.store.hashCid(.tx, svc.sibling.?);
    // The sibling's hash is a link of the pointer record, and no block: neither the type's map gives
    // it nor does the instance hold it.
    const ptr = try chainlib.cbor.decode(a, for (taken.blocks) |b| {
        if (std.mem.eql(u8, b.cid, taken.pointer)) break b.bytes;
    } else return error.TestUnexpectedResult);
    const leaf0 = ptr.get("bumps").?.array[0].get("levels").?.array[0].array[0];
    try testing.expectEqualSlices(u8, &sibling, leaf0.getCid("hash").?);
    for (taken.blocks) |b| try testing.expect(!std.mem.eql(u8, b.cid, &sibling));
    const c = try k.enter(try reqIn(a, try plain(a, "/beefsdk/take", sent), 0, try stamp(a, 1)));
    const o = try commitDue(k.host(), c.ready);
    try testing.expectEqualStrings("finished", o.committed.state);
    try testing.expect(!try k.store().has(&sibling));
    // The handler was handed the object: its wire is the bytes sent; the chain passed it.
    const b = try bodyOf(a, o.committed.answer);
    const sha = sha256Of(sent);
    try testing.expectEqualSlices(u8, &sha, Value.bytesOf(b.get("sha256")).?);
    try testing.expectEqualSlices(u8, &chainlib.beef.txidOf(try svc.spend(0)), Value.bytesOf(b.get("txid")).?);
    // Read later, the admitting step hydrates from what the instance holds (the sibling not among it).
    const adm = try settledOf(k.store(), a, o.committed.admitted);
    const rq = (try creationArrivalWith(a, k.store(), .{ .runner = run }, @intCast(Value.intOf(adm.get("tick")).?))).get("request").?;
    try testing.expectEqualSlices(u8, sent, try chainlib.record.wireOfObject(a, try chainlib.cbor.decode(a, try cbor.encode(a, rq.get("body").?))));
}

/// A V1 BEEF re-encoded with its BUMP count as a non-minimal varint (0xfd + two bytes): the same BEEF,
/// not in its canonical encoding.
fn nonCanonical(a: std.mem.Allocator, v1: []const u8) ![]const u8 {
    // V1: version (4), the BUMP count (1 byte for 1).
    try testing.expectEqual(@as(u8, 1), v1[4]);
    return std.mem.concat(a, u8, &.{ v1[0..4], &.{ 0xfd, 1, 0 }, v1[5..] });
}

test "the BEEF on the type mechanism: a chain.beef row's handler's step run twice over the same state is the same step (the object hydrated from the blocks each time); a block the type's stored form links not held is the host's fault — the due call fails, nothing written" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    const run = try Kern.fresh();
    var d = Mem.init(testing.allocator);
    defer d.deinit();
    try bootBeefSdk(a, run, &d);
    var svc = try ChainHost.init(testing.allocator);
    defer svc.deinit();
    var k = try Kern.chained(run, a, &d, &svc);
    defer k.close();
    const h = k.host();
    // Admitted only: the handler's step is due.
    const sent = try svc.beef(3);
    const in = try reqIn(a, try plain(a, "/beefsdk/take", sent), 0, try stamp(a, 1));
    const o = try writeOnly_(h, (try k.enter(in)).ready);
    const t = o.committed.thread.?;
    // Two passes of the one due call before either writes: the same step, byte for byte.
    var p1 = try h.pass(try dueIn(a, t, timeOf(in)));
    const p2 = try h.pass(try dueIn(a, t, timeOf(in)));
    try testing.expectEqualSlices(u8, try cbor.encode(a, try p1.kernel(a)), try cbor.encode(a, try p2.kernel(a)));
    _ = try h.write(&p1);
    const ans = (try h.answerOf(t)).answer;
    try testing.expectEqualSlices(u8, &sha256Of(sent), Value.bytesOf((try bodyOf(a, ans)).get("sha256")).?);
    // Another BEEF admitted, then its pointer record taken from the store (a host that lost it):
    // its handler's due call fails with the host's fault and writes nothing.
    const sent2 = try svc.beef(4);
    const in2 = try reqIn(a, try plain(a, "/beefsdk/take", sent2), 0, try stamp(a, 2));
    const t2 = (try writeOnly_(h, (try k.enter(in2)).ready)).committed.thread.?;
    const gone = (try chainlib.record.take(a, sent2)).ok.stored.pointer;
    const kv = d.blocks.fetchRemove(gone).?;
    d.gpa.free(kv.key);
    d.gpa.free(kv.value);
    const before = try h.mark();
    try testing.expectError(error.BlockNotHeld, h.pass(try dueIn(a, t2, timeOf(in2))));
    try testing.expectEqual(before, try h.mark());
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

/// Design 2d: a request to the txstatus fixture on a writer — a pass, then the host's write.
const TxReq = struct {
    fn req(al: std.mem.Allocator, k: *Kern, path: []const u8, body: Value, at: *i64) !Out {
        const c = try k.enter(try reqIn(al, try plain(al, path, try cbor.encode(al, body)), 0, try stamp(al, at.*)));
        at.* += 1;
        if (c != .ready) return error.NotReady;
        return commitDue(k.host(), c.ready);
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
        return .{ .ctx = t, .chain_check = chainFn };
    }
    fn chainFn(ctx: *anyopaque, al: std.mem.Allocator, req: []const u8) anyerror!doorm.PeerAnswer {
        const t: *TxPeers = @ptrCast(@alignCast(ctx));
        return t.chain.check(al, req);
    }
};

/// plan-host-events.md section 9: every fact `s` holds stated after the step number `since`, in
/// version order (the order they were stated) — what the host's store indexes of the writes.
fn statedSince(a: std.mem.Allocator, s: storem.Store, since: i64) ![]storem.EventRow {
    var out: std.ArrayListUnmanaged(storem.EventRow) = .empty;
    for (try s.events(a, .{ .name = "", .prefix = true })) |r| if (r.version.tick > since) try out.append(a, r);
    return out.items;
}

test "stage S2: every step is a fact — /txstatus/say: its commit step in the admitting write (`kernel/step` and `kernel/thread/<its thread>`, one record, at (t, 0); its request at (t, 1)), its handler's step in its due write (at (t+1, 0); its fact at (t+1, 1)); the record's end links the answer, never inline; the thread's answer reads it" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    var d = Mem.init(testing.allocator);
    defer d.deinit();
    const run = try Kern.fresh();
    try bootTxstatus(a, run, &d);
    var tp = TxPeers{ .al = a, .chain = try ChainHost.init(testing.allocator) };
    defer tp.chain.deinit();
    var k = try Kern.chained(run, a, &d, &tp.chain);
    defer k.close();
    // The image's thread is a thread too: its one step, `kernel.genesis` (kernel-app stage 4, M6).
    try testing.expectEqual(@as(usize, 1), (try k.store().events(a, .{ .name = logm.THREAD_FACTS, .prefix = true })).len);
    try testing.expectEqual(@as(usize, 1), (try k.store().events(a, .{ .name = logm.STEP_FACT })).len);
    var n: i64 = 1;
    _ = try TxReq.req(a, &k, "/txstatus/say", try TxReq.named(a, "txstatus/said/warm", 0), &n);
    const h0 = Held.of(&d);
    const commits = d.commits;
    const mark0 = (try k.store().latestStep(a)).?.tick;
    const s = try TxReq.req(a, &k, "/txstatus/say", try TxReq.named(a, "txstatus/said/x", 1), &n);
    // The admitting call's reply keeps the answer of the thread it opened, ended inside it (P3).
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
    const commit = try stepView(a, k.store(), rows[0].record);
    try testing.expectEqualStrings("kernel.commit", Value.str(commit.get("method")).?);
    try testing.expectEqualSlices(u8, try admDoorLink(k.store(), a, s.committed.admitted), doorLink(commit));
    try testing.expectEqualStrings("start", Value.str(commit.get("end").?.get("continue").?.get("method")).?);
    try testing.expectEqual(@as(usize, 0), commit.get("end").?.get("continue").?.get("wait").?.array.len);
    try testing.expectEqual(@as(i128, 0), Value.intOf(commit.get("fuel")).?);
    const rec = try stepView(a, k.store(), rows[1].record);
    try testing.expectEqualStrings("finished", stateOf(rec));
    try testing.expectEqualSlices(u8, t, Value.cidOf(rec.get("thread")).?);
    try testing.expect(rec.get("door") == null);
    try testing.expect(rec.get("vars_in") == null);
    // Not the body: the end links the answer (its own block).
    const done = try endOf(k.store(), a, rec, "done");
    const stdout = Value.bytesOf(done.get("body")).?;
    try testing.expect(stdout.len > 0);
    try testing.expect(std.mem.indexOf(u8, (try k.store().bytes(a, rows[1].record)).?, stdout) == null);
    // The response of the thread from it (its newest step's answer): the handler's answer.
    const av = try k.host().answerOf(t);
    try testing.expectEqual(@as(i128, 200), av.answer.?.status);
    // In version order: the admitting write's — the commit step (kernel/step, kernel/thread/<T>), its request —
    // then the due write's — the handler's step (kernel/step, kernel/thread/<T>), the fact it stated.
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
    // What one say adds: six `v` keys, no other; its blocks: the package, the opening, two settled
    // steps, the handler step's kernel part, the done value, the stated content (the request's {},
    // its door and its commit step's kernel part — {door, method, end}, the same as the warm-up's —
    // are the warm-up's blocks; the handler keeps no vars; kernel-app stage 4, format 35).
    const h1 = Held.of(&d);
    try testing.expectEqualStrings("v+6 · blocks +7", try h1.added(a, h0));
}

test "stage S2: every step of every thread is stated — a launched child and its launcher, an `on` reaction, a kernel operation's thread, a handler that exits 1, one whose step fails in the kernel (out of fuel), a ping's thread; the image's" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    {
        const w = try world(true);
        defer w.deinit();
        const a = w.a();
        // The image's thread: its one step, `kernel.genesis` (kernel-app stage 4, M6).
        try testing.expectEqual(@as(usize, 1), (try w.store().events(a, .{ .name = logm.THREAD_FACTS, .prefix = true })).len);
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
        const kr = try stepView(a, w.store(), kf[1].record);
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
        const bv = try x.answerOf(bo.thread.?);
        try testing.expectEqual(@as(i128, 500), bv.answer.?.status);
        try testing.expect(std.mem.indexOf(u8, bv.answer.?.body, "boom") != null);
        // A step that fails in the kernel (out of fuel: the scheduler's own failed end), in an
        // instance whose defaults (`kernel/defaults`) give each step 1000 fuel.
        var df = cbor.MapBuilder.init(a);
        try df.put("fuelPerStep", S("1000"));
        const y = try World.initExtra(testing.allocator, try startRows(a), true, &.{}, null, .{ .defaults = df.value() });
        defer y.deinit();
        const fo = try y.arrive(try signedBy(a, kk().stranger, "/user", "", "d7"));
        try testing.expectEqualStrings("errored", fo.state);
        const fu = try lastOf(y.store(), a, fo.thread.?);
        try testing.expectEqualStrings("cant-do", Value.str((try endOf(y.store(), a, fu, "failed")).get("kind")).?);
        try testing.expectEqual(@as(usize, 2), try y.threadFacts(fo.thread.?));
    }
    // A ping's thread (an event row's handler).
    {
        var r = try ReadWorld.init();
        defer r.deinit();
        const w = r.w;
        const a = w.a();
        try follow(w, "chain", "chain/tip", "next/ev", "d8");
        _ = try r.chain.putFact(a, "chain/tip", try be8(a, 1), try chainRec(a, "chain/tip", &.{.{ "height", cbor.int(7) }}));
        const n0 = try w.mark();
        const c = try w.enter(try pingArrival(w, "next/ev", "chain", "chain/tip"));
        const o = try w.commit(c.ready);
        const facts = try w.threadFactsSince(n0);
        try testing.expectEqual(@as(usize, 2), facts.len);
        const t = try threadOfFact(a, facts[0]);
        try testing.expectEqualSlices(u8, t, o.committed.thread.?);
        const to = (try w.store().get(a, t)).?;
        try testing.expectEqualSlices(u8, try admDoorLink(w.store(), a, o.committed.admitted), doorLink((try stepsOf(w.store(), a, t))[0]));
        try testing.expectEqualStrings("event", Value.str(to.get("class")).?);
        // Kernel-app stage 1 (B1): what caused a ping's thread is the fact at the version read.
        const door = (try admDoor(w.store(), a, o.committed.admitted));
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
        const rec = try stepView(a, w.store(), o.record);
        try testing.expect(rec.get("thread") != null and rec.get("end") != null);
        try testing.expect(!std.mem.eql(u8, o.name, forged));
    }
}

test "design 2d (O1): no app takes a reserved name at runtime either — root's `head` setting `grants/app` or `main/app` is refused, nothing written; root's other heads, `kernel/…` included, as before (`kernel/app` is the kernel's install: plan-ka-kernelcode)" {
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
    const tip = try w.tip();
    for ([_][]const u8{ "grants/app", "main/app" }, 0..) |hn, i| {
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

test "plan-ka-kernelcode 9: root's `head` setting `kernel/app` to a record whose program `kernel` names code C states the head then `kernel/code` → {code: C}, the answer carrying `code`; the same record again states nothing; a record naming no kernel code states the head alone" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    var rs = std.array_list.Managed(Value).init(arena.allocator());
    try rs.appendSlice(try startRows(arena.allocator()));
    try rs.append(try row(arena.allocator(), &.{ .{ "kind", S("request") }, .{ "path", S("/kernel/head") }, .{ "role", S("root") }, .{ "handler", S("kernel.head") } }));
    const w = try World.init(testing.allocator, rs.items, true);
    defer w.deinit();
    const a = w.a();
    // The kernel's code: a raw block (any bytes: nothing here runs it), its program record, its app record.
    const bytes = "\x00asm\x01\x00\x00\x00kernel-c";
    const code = try cidm.ofRaw(a, bytes);
    try w.store().putBlock(code, bytes);
    const appOf = struct {
        fn f(al: std.mem.Allocator, ww: *World, c: ?[]const u8) ![]const u8 {
            var ps = cbor.MapBuilder.init(al);
            if (c) |cc| {
                var wasm = cbor.MapBuilder.init(al);
                try wasm.put("wasm", cbor.cidv(cc));
                var pr = cbor.MapBuilder.init(al);
                try pr.put("kind", S("program"));
                try pr.put("name", S("kernel"));
                try pr.put("code", wasm.value());
                try ps.put("kernel", cbor.cidv(try ww.store().put(al, pr.value())));
            } else try ps.put("main", cbor.cidv(ww.prog));
            var ar = cbor.MapBuilder.init(al);
            try ar.put("kind", S("app"));
            try ar.put("name", S("kernel"));
            try ar.put("programs", ps.value());
            return ww.store().put(al, ar.value());
        }
    }.f;
    const send = struct {
        fn f(ww: *World, rec: []const u8, nonce: []const u8) !struct { answer: Value, stated: []const Value } {
            const al = ww.a();
            var body = cbor.MapBuilder.init(al);
            try body.put("name", S("kernel/app"));
            try body.put("tree", cbor.cidv(rec));
            const c = try ww.arrive(try signedBy(al, kk().root, "/kernel/head", try cbor.encode(al, body.value()), nonce));
            try testing.expectEqualStrings("finished", c.state);
            const last = (try scheduler.Runtime.lastStepIn(al, ww.store(), c.thread.?)).?;
            return .{ .answer = (try bodyOf(al, c.answer)).get("done").?, .stated = last.settled.get("facts").?.array };
        }
    }.f;
    const rec = try appOf(a, w, code);
    const r1 = try send(w, rec, "k1");
    try testing.expectEqual(@as(usize, 2), r1.stated.len);
    try testing.expectEqualStrings("kernel/head/kernel/app", logm.itemOf(r1.stated[0]).?.name);
    try testing.expectEqualSlices(u8, rec, logm.itemOf(r1.stated[0]).?.value);
    try testing.expectEqualStrings(logm.CODE_FACT, logm.itemOf(r1.stated[1]).?.name);
    try testing.expectEqualSlices(u8, code, logm.codeOf((try w.store().get(a, logm.itemOf(r1.stated[1]).?.value)).?).?);
    try testing.expectEqualSlices(u8, code, Value.cidOf(r1.answer.get("code")).?);
    // The same record again: nothing stated, no `code` in the answer.
    const r2 = try send(w, rec, "k2");
    try testing.expectEqual(@as(usize, 0), r2.stated.len);
    try testing.expect(r2.answer.get("code") == null);
    // A record naming no kernel code (K-N1): the head moves, `kernel/code` is not stated.
    const plain_rec = try appOf(a, w, null);
    const r3 = try send(w, plain_rec, "k3");
    try testing.expectEqual(@as(usize, 1), r3.stated.len);
    try testing.expectEqualStrings("kernel/head/kernel/app", logm.itemOf(r3.stated[0]).?.name);
    try testing.expect(r3.answer.get("code") == null);
    // Back to the first record: the head moves, and its code is the newest `kernel/code` already.
    const r4 = try send(w, rec, "k4");
    try testing.expectEqual(@as(usize, 1), r4.stated.len);
    try testing.expect(r4.answer.get("code") == null);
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

test "design 2e: an admitted request states kernel/request/<its route's address> once, in the admitting write — its commit step's statement (position 1), the request's thread its thread; heard in the handler's due call (one that fails runs nothing of it), by the next writer's that runs it; the record holds no hash (E1) and nothing of the body" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    const arr = try w.arrival(try signedBy(a, kk().stranger, "/ping", "the body", "r1"), 0);
    const c = try w.enter(arr);
    try testing.expect(c == .ready);
    // The admitting call states nothing.
    try testing.expectEqual(@as(usize, 0), (try factsNamed(w, "kernel/request/ping")).len);
    w.mem.refuse_processing = error.Disk;
    const o = try w.commit(c.ready);
    try testing.expect(o == .committed and o.committed.due_failed != null);
    const entry = o.committed.admitted;
    // The admitting write holds the admitting step, which states the fact.
    try testing.expectEqualSlices(u8, entry, (try atPointer(a, &w.mem)).tip);
    const rows = try factsNamed(w, "kernel/request/ping");
    try testing.expectEqual(@as(usize, 1), rows.len);
    try testing.expectEqual(@as(i64, 1), rows[0].version.i);
    const rec = (try w.store().get(a, rows[0].record)).?;
    // {} (E1: no hash; runtime stage B, objects: the name is the row's).
    try testing.expectEqual(@as(usize, 0), rec.map.len);
    try testing.expectEqualStrings("kernel/request/ping", rows[0].name);
    try testing.expect(std.mem.indexOf(u8, (try w.store().bytes(a, rows[0].record)).?, "the body") == null);
    // The step at its tick is the request's thread's commit step: it carries
    // the package's link; the thread's opening names the record as received, not the stored one.
    const thread = (try threadAt(w.store(), a, rows[0].version.tick)).?;
    const origin = (try w.store().get(a, thread)).?;
    const cs = (try stepsOf(w.store(), a, thread))[0];
    try testing.expectEqualSlices(u8, try entryDoor(w.store(), a, entry), doorLink(cs));
    const pkg = try admRequest(w.store(), a, entry);
    try testing.expectEqualSlices(u8, pkg, Value.cidOf(cs.get("arrival").?.get("request")).?);
    try testing.expect(cs.get("request") == null);
    try testing.expectEqualSlices(u8, pkg, Value.bytesOf(origin.get("arrival").?.get("request")).?);
    try testing.expect(origin.get("answers") == null and origin.get("input") == null);
    try testing.expectEqual(@as(usize, 1), try w.threadFacts(thread));
    // The next writer's due call runs the handler: the handler's step at the next tick.
    {
        var k = try Kern.writer(w.run, w);
        defer k.close();
        try runDue(k.host(), 0);
    }
    try testing.expectEqual(rows[0].version.tick + 1, try firstOrd(w, thread));
    // Told again: nothing stated twice.
    {
        var k = try Kern.writer(w.run, w);
        defer k.close();
        try runDue(k.host(), 0);
    }
    try testing.expectEqual(@as(usize, 1), (try factsNamed(w, "kernel/request/ping")).len);
    try testing.expectEqual(@as(usize, 2), try w.threadFacts(thread));
}

/// The tick of a thread's first step that is not a commit step (its handler's, or a launched
/// thread's first).
fn firstOrd(w: *World, thread: []const u8) !i64 {
    const a = w.a();
    for (try stepRows(w.store(), a, thread)) |r| {
        const rec = try stepView(a, w.store(), r.record);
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
    try testing.expectEqual(@as(i128, 299), (try w.answerOf(reaction)).answer.?.status);
    try testing.expectEqualSlices(u8, try admDoorLink(w.store(), a, c.admitted), doorLink((try stepsOf(w.store(), a, c.thread.?))[0]));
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
}

test "design 2e: the route's handler's thread is the request's thread — its steps carry the request and its first runs on the request: a request waiting on a signing thread is woken by its end and answers" {
    const w = try signWorld(true);
    defer w.deinit();
    const a = w.a();
    const y = try askSign(w, "/sign", try sigFrame(a), "x1");
    const ys = try stepsOf(w.store(), a, y.t);
    try testing.expectEqualSlices(u8, try admDoorLink(w.store(), a, y.admitted), doorLink(ys[0]));
    const ypkg = try admRequest(w.store(), a, y.admitted);
    try testing.expectEqualSlices(u8, ypkg, Value.cidOf(ys[0].get("arrival").?.get("request")).?);
    for (ys) |st| try testing.expect(st.get("request") == null);
    const r = try w.answerOf(y.t);
    try testing.expectEqualStrings("finished", r.state);
    try testing.expectEqualStrings("finished", Value.str((try bodyOf(a, r.answer)).get("state")).?);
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
    const c = try w.enter(try pingArrival(w, "next/ev", "chain", "chain/tip"));
    try testing.expect(c == .ready);
    const o = try w.commit(c.ready);
    try testing.expect(o == .committed);
    var rows = try factsNamed(w, "kernel/request/next/ev");
    try testing.expectEqual(@as(usize, 1), rows.len);
    // The delivered request's handler steps first at the next tick, on that request.
    const ev_thread = (try threadAt(w.store(), a, rows[0].version.tick + 1)).?;
    try testing.expectEqualSlices(u8, try admDoorLink(w.store(), a, o.committed.admitted), doorLink((try stepsOf(w.store(), a, ev_thread))[0]));
    try testing.expect((try stepsOf(w.store(), a, ev_thread))[1].get("door") == null);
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

test "design 2e: a refused request states nothing — refused in the admitting call (a check rejects; no row), and a duplicate refused at its write" {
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

test "design 2e: a request whose handler is not in its app states its fact — reactions run; the client gets today's 500: its thread opened with no program, its handler's step failed" {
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
}

// ---------------------------------------------------------------- runtime stage B: files by path

/// A world whose rows reach the test program's `files` (next's own routes and, for the twin app
/// `other`, /other/files-read), `stated`, `oldimports` and `callref`; root held unless `claimable`.
fn filesWorld(claimable: bool) !*World {
    return filesWorldWith(claimable, &.{});
}

/// The same, with more rows.
fn filesWorldWith(claimable: bool, more: []const Value) !*World {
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
    try rs.appendSlice(more);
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

test "runtime stage B (7.3.1, 7.3.8): a file written in a step is read back in the same step and by its in-VM callee, by the kernel's read after the commit, and by another app in a later request; a callee's write is the step's; list and remove" {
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
    // Another app reads it in a later request (reads are global; writes are the app's own).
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
    // 7.3.8: the files read the same.
    const docs_now = (try w.head("next/docs")).?;
    try testing.expect(!std.mem.eql(u8, docs, docs_now)); // b/v removed: the folder b stays, empty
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
    return .{ .rec = try stepView(a, w.store(), rows[0].record), .tick = rows[0].version.tick };
}

/// Where in a step record's `stated` the name is (null: not there).
fn statedAt(rec: Value, name: []const u8) ?usize {
    for (rec.get("facts").?.array, 0..) |x, i| if (std.mem.eql(u8, logm.itemOf(x).?.name, name)) return i;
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
    for (g.rec.get("facts").?.array, 0..) |x, i| {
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
    try testing.expectEqualSlices(u8, docs, logm.itemOf(ws.rec.get("facts").?.array[at]).?.value);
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

test "heads as facts: a `facts` lookup over `kernel/head/next/` is handed the install's record and the file tree by its ID (`record` null) — a read's and the host's `events`" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const q = try row(arena.allocator(), &.{ .{ "prefix", S("kernel/head/next/") }, .{ "latest", .{ .bool = true } } });
    const w = try filesWorldWith(false, &.{try srcRow(arena.allocator(), "/headsq", q)});
    defer w.deinit();
    const a = w.a();
    _ = try filesOp(w, "/files-write", "next/docs/a/v", "hello", "hs1");
    const docs = (try w.head("next/docs")).?;
    const install = (try w.head("next/app")).?;
    const got = (try srcCall(w, "/headsq")).get("rows") orelse return error.NoRows;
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

test "runtime stage B (7.3.5): a `facts` lookup in a step sees the step's own earlier fact with its version; rows are {name, version, record, id}, no `cid`, no `place` (objects: `id` the content's); the step's own fact's version is {i} (plan-ka-stage3: this step, place i — its tick the store's at the settle)" {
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
    try testing.expectEqual(@as(usize, 1), pl.map.len);
    try testing.expect(pl.get("tick") == null);
    // The place the index gives the same fact once settled (at the step's tick).
    const ix = (try w.store().events(a, .{ .name = "next/ping" }))[0];
    try testing.expectEqualSlices(u8, ix.record, Value.cidOf(rows[0].get("id")).?);
    try testing.expectEqual((try lastStepOf(w, c.thread.?)).tick, ix.version.tick);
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
// The tests below are named by the guarantee each proves (plan-signing-thread.md, H; kernel-app
// stage 8, plan-ka-wallet.md). The test program `next` holds the kernel service `signer` here and
// calls `sign` itself (the signer app's place: its purpose check is the signer app's,
// skein-signer); the instance's wallet is the World's (Wallet: bsvz's ProtoWallet over the
// instance's key, as the host's go-sdk wallet), asked by the signing thread's one step.

const SIGN_PROTOCOL = "certificate signature";
const SIGNED_DATA = "the certificate's bytes";

fn signRows(a: std.mem.Allocator) ![]const Value {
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
    return rs.items;
}

/// `service`: the app `next` holds the kernel service `signer`.
fn signWorld(service: bool) !*World {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    const sv: ?Value = if (service) try row(a, &.{.{ "next", try strs(a, &.{grants.SIGNER}) }}) else null;
    return World.initFull(testing.allocator, try signRows(a), true, &.{}, sv);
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

const SignAsk = struct { t: []const u8, s: []const u8, admitted: []const u8 };

/// A request at `path` whose handler signs `frame` and awaits the signing thread: the request's
/// thread and the signing thread its handler's step awaited (both run by their due calls in the
/// arrival's job).
fn askSign(w: *World, path: []const u8, frame: []const u8, nonce: []const u8) !SignAsk {
    const c = try w.arrive(try signedBy(w.a(), kk().stranger, path, frame, nonce));
    const t = c.thread.?;
    return .{ .t = t, .s = try awaitedOf(w, t), .admitted = c.admitted };
}

/// The signing thread a request thread's handler step (its second) awaited.
fn awaitedOf(w: *World, t: []const u8) ![]const u8 {
    const ss = try stepsOf(w.store(), w.a(), t);
    return Value.cidOf(ss[1].get("end").?.get("continue").?.get("wait").?.array[0]).?;
}

/// How many signing steps (`kernel.sign`) the instance holds.
fn signSteps(w: *World) !usize {
    var n: usize = 0;
    for (try w.store().events(w.a(), .{ .name = logm.STEP_FACT })) |r| {
        if (std.mem.eql(u8, Value.str((try stepView(w.a(), w.store(), r.record)).get("method")) orelse "", "kernel.sign")) n += 1;
    }
    return n;
}

/// No fact under `kernel/sign/` (the old signing request) is stated.
fn expectNoSignFacts(w: *World) !void {
    try testing.expectEqual(@as(usize, 0), (try w.store().events(w.a(), .{ .name = "kernel/sign/", .prefix = true })).len);
}

/// The signing thread `s` has one step, `kernel.sign`, ended as `state`; its done value (finished)
/// or its failure (errored).
fn signEnd(w: *World, s: []const u8, state: []const u8) !Value {
    const ss = try stepsOf(w.store(), w.a(), s);
    try testing.expectEqual(@as(usize, 1), ss.len);
    try testing.expectEqualStrings("kernel.sign", Value.str(ss[0].get("method")).?);
    try testing.expectEqualStrings(state, stateOf(ss[0]));
    return endOf(w.store(), w.a(), ss[0], if (std.mem.eql(u8, state, "finished")) "done" else "failed");
}

/// The answer of the request thread `t` (its last update's stdout), decoded.
fn threadAnswer(w: *World, t: []const u8) !Value {
    const r = try w.answerOf(t);
    return bodyOf(w.a(), r.answer);
}

test "design 6, S1 \"key work is a launched thread\" (stage 8: no host round trip): a step's `sign` returns the identity of a thread; the step awaits it; the thread's origin carries the frame and no program; its one step `kernel.sign` asks the instance's wallet mid-step and ends done with {frame, check}; no request is stated for the host, nothing comes back in; the old `wallet` import is not bound" {
    const w = try signWorld(true);
    defer w.deinit();
    const a = w.a();
    const frame = try sigFrame(a);
    const x = try askSign(w, "/sign", frame, "s1");
    // The origin: {kind: thread, sign: <the frame>, cause: {thread: the request's thread, step: its
    // step before the one that signed (the commit step), place: 0}} — no tick.
    const o = (try w.store().get(a, x.s)).?;
    try testing.expect(logm.isSignOrigin(o));
    try testing.expectEqualSlices(u8, frame, Value.bytesOf(o.get("sign")).?);
    try testing.expect(o.get("program") == null);
    try testing.expectEqual(@as(usize, 3), o.map.len);
    const cause = o.get("cause").?;
    try testing.expectEqualSlices(u8, x.t, Value.cidOf(cause.get("thread")).?);
    try testing.expectEqualSlices(u8, (try stepRows(w.store(), a, x.t))[0].record, Value.cidOf(cause.get("step")).?);
    try testing.expectEqual(@as(i128, 0), Value.intOf(cause.get("place")).?);
    // Its one step asked the wallet once and ended done with the wallet's frame, verified.
    const d = try signEnd(w, x.s, "finished");
    try testing.expectEqualSlices(u8, try sigAnswer(a, SIGNED_DATA), Value.bytesOf(d.get("frame")).?);
    try testing.expectEqualStrings("verified", Value.str(d.get("check")).?);
    try testing.expectEqual(@as(usize, 1), w.wallet.signs);
    try testing.expectEqualSlices(u8, &.{15}, w.wallet.sent());
    try expectNoSignFacts(w);
    // The launcher resumed on it: the waiter's continuation got the frame.
    try testing.expectEqualStrings("finished", stateOf(try lastOf(w.store(), a, x.t)));
    try testing.expectEqualSlices(u8, try sigAnswer(a, SIGNED_DATA), Value.bytesOf((try threadAnswer(w, x.t)).get("result").?.get("frame")).?);
    // The old import: not bound (an unknown import answers 52, ENOSYS); the wallet was asked nothing more.
    const c = try w.arrive(try signedBy(a, kk().stranger, "/oldwallet", "", "s1w"));
    try testing.expectEqual(@as(i128, 52), Value.intOf((try bodyOf(a, c.answer)).get("wallet")).?);
    try testing.expectEqual(@as(usize, 1), w.wallet.calls);
}

test "design 6, S1: an in-VM callee's `sign` (the signer app's place) launches for the step that called it; the step awaits it as its own" {
    const w = try signWorld(true);
    defer w.deinit();
    const a = w.a();
    const x = try askSign(w, "/sign-incall", try sigFrame(a), "s1c");
    const o = (try w.store().get(a, x.s)).?;
    try testing.expect(logm.isSignOrigin(o));
    try testing.expectEqualSlices(u8, x.t, Value.cidOf(o.get("cause").?.get("thread")).?);
    _ = try signEnd(w, x.s, "finished");
    try testing.expectEqualStrings("finished", stateOf(try lastOf(w.store(), w.a(), x.t)));
}

test "design 6, S3 \"what the kernel can check, it checks\": a createSignature under counterparty anyone, by the instance's key, verifies against it — the signing step ends done with {frame, check: verified}; the launcher resumes with it; a getPublicKey under counterparty anyone is checked as well" {
    const w = try signWorld(true);
    defer w.deinit();
    const a = w.a();
    const x = try askSign(w, "/sign", try sigFrame(a), "s3");
    const ans = try sigAnswer(a, SIGNED_DATA);
    const sd = try signEnd(w, x.s, "finished");
    try testing.expectEqualSlices(u8, ans, Value.bytesOf(sd.get("frame")).?);
    try testing.expectEqualStrings("verified", Value.str(sd.get("check")).?);
    // The launcher resumed by its own due call: finished, under its OWN request's door (M3), which
    // its first step holds (its later steps read it there).
    const tl = try lastOf(w.store(), a, x.t);
    try testing.expectEqualStrings("finished", stateOf(tl));
    try testing.expect(tl.get("door") == null);
    try testing.expectEqualSlices(u8, try admDoorLink(w.store(), a, x.admitted), doorLink((try stepsOf(w.store(), a, x.t))[0]));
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
    const yd = try signEnd(w, y.s, "finished");
    try testing.expectEqualStrings("verified", Value.str(yd.get("check")).?);
    try testing.expectEqualSlices(u8, try brc100.okFrame(a, &want), Value.bytesOf(yd.get("frame")).?);
}

test "design 6, the verdict reads the protocol as BRC-43 does: a capitalized, padded protocol is the derivation's and verifies; under a protocol BRC-43 refuses the wallet answers its error, and a signature handed back all the same is failed" {
    const w = try signWorld(true);
    defer w.deinit();
    const a = w.a();
    // " Certificate Signature" derives under "certificate signature" (what the host's go-sdk wallet does).
    const capital = try brc100.encode(a, .{ .op = .create_signature, .level = 2, .protocol = " Certificate Signature", .key_id = "k1", .counterparty = .anyone, .data = SIGNED_DATA });
    const x = try askSign(w, "/sign", capital, "bc1");
    try testing.expectEqualStrings("verified", Value.str((try signEnd(w, x.s, "finished")).get("check")).?);
    // "abcd" is under BRC-43's five characters: no key derives under it — the wallet's error.
    const short = try brc100.encode(a, .{ .op = .create_signature, .level = 2, .protocol = "abcd", .key_id = "k1", .counterparty = .anyone, .data = SIGNED_DATA });
    const y = try askSign(w, "/sign", short, "bc2");
    try testing.expectEqualStrings("cant-do", Value.str((try signEnd(w, y.s, "errored")).get("kind")).?);
    // A wallet that signs it all the same: the kernel's verdict is failed.
    w.wallet.reply = try sigAnswer(a, SIGNED_DATA);
    const z = try askSign(w, "/sign", short, "bc3");
    try testing.expectEqualStrings("the answer does not verify against the instance's key", Value.str((try signEnd(w, z.s, "errored")).get("message")).?);
}

test "design 6 (never stated good on a failed verify): a signature from the wallet that does not verify against the instance's key ends the signing step failed; the launcher resumes with the error; no step of it ends done" {
    const w = try signWorld(true);
    defer w.deinit();
    const a = w.a();
    w.wallet.reply = try sigAnswer(a, "other bytes");
    const x = try askSign(w, "/sign", try sigFrame(a), "s7");
    const sf = try signEnd(w, x.s, "errored");
    try testing.expectEqualStrings("cant-do", Value.str(sf.get("kind")).?);
    try testing.expectEqualStrings("the answer does not verify against the instance's key", Value.str(sf.get("message")).?);
    const r = try threadAnswer(w, x.t);
    try testing.expectEqualStrings("errored", Value.str(r.get("state")).?);
    try testing.expectEqualStrings("the answer does not verify against the instance's key", Value.str(r.get("error").?.get("message")).?);
    // The same for a key that is not the instance's anyone child.
    w.wallet.reply = try brc100.okFrame(a, &kk().stranger.public);
    const pk = try brc100.encode(a, .{ .op = .get_public_key, .level = 2, .protocol = SIGN_PROTOCOL, .key_id = "k1", .counterparty = .anyone, .for_self = true });
    const y = try askSign(w, "/sign", pk, "s7k");
    _ = try signEnd(w, y.s, "errored");
}

test "design 6, S3 \"an answer the kernel cannot check is recorded as the host's answer\": encrypt under another party — check host, the signing step ends finished with the wallet's frame; a signature under counterparty self is host as well" {
    const w = try signWorld(true);
    defer w.deinit();
    const a = w.a();
    const x = try askSign(w, "/sign", try encFrame(a), "s6");
    const sd = try signEnd(w, x.s, "finished");
    try testing.expectEqualStrings("host", Value.str(sd.get("check")).?);
    try testing.expectEqualSlices(u8, Value.bytesOf(sd.get("frame")).?, Value.bytesOf((try threadAnswer(w, x.t)).get("result").?.get("frame")).?);
    // A signature under counterparty self (Q-O2): served, recorded as the host's answer.
    const self_sig = try brc100.encode(a, .{ .op = .create_signature, .level = 2, .protocol = SIGN_PROTOCOL, .key_id = "k1", .counterparty = .self, .data = SIGNED_DATA });
    const z = try askSign(w, "/sign", self_sig, "s6s");
    try testing.expectEqualStrings("host", Value.str((try signEnd(w, z.s, "finished")).get("check")).?);
}

test "stage 8 \"a wallet failure is a recorded failure of that step\": the wallet's error frame, or a frame that is no result of the call, ends the signing step failed (cant-do) with its text; the waiter's outcome is that failure; a later due call writes nothing" {
    const w = try signWorld(true);
    defer w.deinit();
    const a = w.a();
    // The wallet's own error (decrypt of a ciphertext too short to be one).
    const dec = try brc100.encode(a, .{ .op = .decrypt, .level = 2, .protocol = "certificate field encryption", .key_id = "f1", .counterparty = .{ .key = kk().stranger.public }, .data = "0123456789" });
    const x = try askSign(w, "/sign", dec, "wf1");
    const xf = try signEnd(w, x.s, "errored");
    try testing.expectEqualStrings("cant-do", Value.str(xf.get("kind")).?);
    const msg = Value.str(xf.get("message")).?;
    try testing.expect(msg.len > 0);
    try testing.expectEqualStrings(msg, Value.str((try threadAnswer(w, x.t)).get("error").?.get("message")).?);
    // An error frame as set.
    w.wallet.reply = try brc100.errorFrame(a, 1, "no such key");
    const y = try askSign(w, "/sign", try encFrame(a), "wf2");
    try testing.expectEqualStrings("no such key", Value.str((try signEnd(w, y.s, "errored")).get("message")).?);
    try testing.expectEqualStrings("no such key", Value.str((try threadAnswer(w, y.t)).get("error").?.get("message")).?);
    // M-6: a frame that is no result of the call (a 33-byte key for createSignature).
    w.wallet.reply = try brc100.okFrame(a, &kk().instance.public);
    const z = try askSign(w, "/sign", try sigFrame(a), "wf3");
    try testing.expectEqualStrings("the wallet's answer is not a result of call 15", Value.str((try signEnd(w, z.s, "errored")).get("message")).?);
    // Ended: a due call again writes nothing, asks nothing.
    const asks = w.wallet.calls;
    const commits = w.mem.commits;
    try testing.expectEqual(Due.nothing, try w.due(z.s, DUE_AT));
    try testing.expectEqual(commits, w.mem.commits);
    try testing.expectEqual(asks, w.wallet.calls);
}

test "stage 8 (M-7) \"a host with no wallet is the host's fault\": the signing step's due call fails, nothing is written; the thread stays due, and a writer whose host has a wallet steps it once" {
    const w = try signWorld(true);
    defer w.deinit();
    const a = w.a();
    const c = try commitOnly(w, try signedBy(a, kk().stranger, "/sign", try sigFrame(a), "nw1"));
    try testing.expectEqual(Due.stepped, try w.due(c.thread, DUE_AT));
    const s = try awaitedOf(w, c.thread);
    const tip0 = try w.tip();
    w.wallet.down = true;
    try testing.expectError(error.NoWallet, w.due(s, DUE_AT));
    try testing.expectEqualSlices(u8, tip0, try w.tip());
    try testing.expectEqual(@as(usize, 0), try w.threadFacts(s));
    // A fresh writer over the same store, its host's wallet up: S is due and lands once.
    w.wallet.down = false;
    var k = try Kern.writer(w.run, w);
    defer k.close();
    try runDue(k.host(), 0);
    try testing.expectEqual(@as(usize, 1), (try stepRows(k.store(), a, s)).len);
    try testing.expectEqualStrings("finished", stateOf(try lastOf(k.store(), a, s)));
    try testing.expectEqualStrings("finished", stateOf(try lastOf(k.store(), a, c.thread)));
}

test "stage 8 \"a rerun gets the same answer\": two kernels over the same state (two worlds made alike) run a signing thread's step — getPublicKey, createHMAC, createSignature, decrypt, encrypt (its number the step's own draw, plan-ka-signer) — and their step records are the same" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    const ct = try kk().stranger.wallet().encrypt(a, .{ .protocol = .{ .security_level = 2, .name = "certificate field encryption" }, .key_id = "f1", .counterparty = .{ .type_ = .other, .public_key = try curve.PublicKey.fromSec1(&kk().instance.public) }, .plaintext = "a field" });
    const frames = [_][]const u8{
        try brc100.encode(a, .{ .op = .get_public_key, .level = 2, .protocol = SIGN_PROTOCOL, .key_id = "k1", .counterparty = .{ .key = kk().stranger.public }, .for_self = false }),
        try brc100.encode(a, .{ .op = .create_hmac, .level = 2, .protocol = SIGN_PROTOCOL, .key_id = "k1", .counterparty = .self, .data = "d" }),
        try sigFrame(a),
        try brc100.encode(a, .{ .op = .decrypt, .level = 2, .protocol = "certificate field encryption", .key_id = "f1", .counterparty = .{ .key = kk().stranger.public }, .data = ct }),
        try encFrame(a),
    };
    for (frames, 0..) |f, i| {
        var ss: [2][]const u8 = undefined;
        var ks: [2][]const u8 = undefined;
        for (0..2) |j| {
            const w = try signWorld(true);
            defer w.deinit();
            var nonce: [8]u8 = undefined;
            const c = try commitOnly(w, try signedBy(w.a(), kk().stranger, "/sign", f, try std.fmt.bufPrint(&nonce, "rr{d}", .{i})));
            try testing.expectEqual(Due.stepped, try w.due(c.thread, DUE_AT));
            const s = try awaitedOf(w, c.thread);
            try testing.expectEqual(Due.stepped, try w.due(s, DUE_AT));
            const st = try lastOf(w.store(), w.a(), s);
            try testing.expectEqualStrings("finished", stateOf(st));
            try testing.expectEqual(@as(usize, 1), w.wallet.signs);
            ss[j] = try a.dupe(u8, s);
            ks[j] = try a.dupe(u8, Value.cidOf(st.get("kernel")).?);
        }
        try testing.expectEqualSlices(u8, ss[0], ss[1]);
        try testing.expectEqualSlices(u8, ks[0], ks[1]);
    }
}

/// The stranger's decryption of `ct` (encrypted by the instance to the stranger under encFrame's
/// derivation), with bsvz's ProtoWallet — the counterparty's side of BRC-2.
fn strangerReads(a: std.mem.Allocator, ct: []const u8) ![]const u8 {
    return kk().stranger.wallet().decrypt(a, .{ .protocol = .{ .security_level = 2, .name = "certificate field encryption" }, .key_id = "f1", .counterparty = .{ .type_ = .other, .public_key = try curve.PublicKey.fromSec1(&kk().instance.public) }, .ciphertext = ct });
}

/// The IV the rule gives (plan-ka-signer 2.3): HMAC-SHA256(the symmetric key encFrame derives,
/// draw ‖ "a field").
fn encIv(a: std.mem.Allocator, draw: [32]u8) ![32]u8 {
    const kd = bsvz.primitives.key_deriver.KeyDeriver.init(try curve.PrivateKey.fromBytes(kk().instance.secret));
    const key = (try kd.deriveSymmetricKey(a, .{ .security_level = 2, .name = "certificate field encryption" }, "f1", .{ .type_ = .other, .public_key = try curve.PublicKey.fromSec1(&kk().stranger.public) })).toBytes();
    return signer_ops.ivOf(key, draw, "a field");
}

test "plan-ka-signer \"encrypt takes the kernel's draw\": a signing thread's encrypt is answered with the step's own stream — its first 32 bytes, seeded(S, \"\") (S's one step is its first) — as the IV's number; the IV is the rule's; the counterparty decrypts it; no wallet call is drawing outside the step (the kernel refuses a draw)" {
    const w = try signWorld(true);
    defer w.deinit();
    const a = w.a();
    var buf: [32]u8 = undefined;
    try testing.expectError(error.NotDrawing, w.drawOutside(&buf));
    // The test fixes the order: the handler's step (it launches S), then S's own due call.
    const c = try commitOnly(w, try signedBy(a, kk().stranger, "/sign", try encFrame(a), "ed1"));
    try testing.expectEqual(Due.stepped, try w.due(c.thread, DUE_AT));
    const s = try awaitedOf(w, c.thread);
    try testing.expectEqual(Due.stepped, try w.due(s, DUE_AT));
    const d = try signEnd(w, s, "finished");
    try testing.expectEqualStrings("host", Value.str(d.get("check")).?);
    const ct = brc100.result(Value.bytesOf(d.get("frame")).?).ok;
    var draw: [32]u8 = undefined;
    var e = @import("syscalls.zig").Entropy.seeded(s, "");
    e.fill(&draw);
    try testing.expectEqualSlices(u8, &(try encIv(a, draw)), ct[0..32]);
    try testing.expectEqualStrings("a field", try strangerReads(a, ct));
    try testing.expect(w.call_rt == null);
    try testing.expectError(error.NotDrawing, w.drawOutside(&buf));
}

test "plan-ka-signer \"two launches, two numbers\": a step that signs one encrypt frame four times launches four signing threads, four streams: four different IVs, each the rule's for its own thread's draw, each decrypted by the counterparty" {
    const w = try signWorld(true);
    defer w.deinit();
    const a = w.a();
    const c = try commitOnly(w, try signedBy(a, kk().stranger, "/four", try encFrame(a), "ed4"));
    // The test fixes the order: the handler's step, each signing thread's own due call, the waiter's.
    try testing.expectEqual(Due.stepped, try w.due(c.thread, DUE_AT));
    const ws = (try lastOf(w.store(), a, c.thread)).get("end").?.get("continue").?.get("wait").?.array;
    try testing.expectEqual(@as(usize, 4), ws.len);
    var ivs: [4][32]u8 = undefined;
    for (ws, 0..) |x, i| {
        const s = Value.cidOf(x).?;
        try testing.expectEqual(Due.stepped, try w.due(s, DUE_AT));
        const ct = brc100.result(Value.bytesOf((try signEnd(w, s, "finished")).get("frame")).?).ok;
        var draw: [32]u8 = undefined;
        var e = @import("syscalls.zig").Entropy.seeded(s, "");
        e.fill(&draw);
        try testing.expectEqualSlices(u8, &(try encIv(a, draw)), ct[0..32]);
        try testing.expectEqualStrings("a field", try strangerReads(a, ct));
        ivs[i] = ct[0..32].*;
        for (ivs[0..i]) |o| try testing.expect(!std.mem.eql(u8, &o, &ivs[i]));
    }
    try testing.expectEqual(Due.stepped, try w.due(c.thread, DUE_AT));
    try testing.expectEqualStrings("finished", stateOf(try lastOf(w.store(), a, c.thread)));
}

test "design 6, S2 \"only the key operations are served\": `sign` takes 8 (a derived key), 11, 12, 13, 15; it refuses 14 and 16 (a verdict is the program's own), the identity key (the context's self.identity), an unknown call and a frame that does not decode — the wallet asked nothing for a refused one" {
    const w = try signWorld(true);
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
    const asks = w.wallet.calls;
    const Refused = struct { frame: []const u8, why: []const u8 };
    const refused = [_]Refused{
        .{ .frame = try brc100.encode(a, .{ .op = .verify_hmac, .level = 2, .protocol = "p", .key_id = "k", .counterparty = .self, .hmac = [_]u8{1} ** 32, .data = "d" }), .why = "sign: call 14 is not served" },
        .{ .frame = try brc100.encode(a, .{ .op = .verify_signature, .level = 2, .protocol = "p", .key_id = "k", .counterparty = .self, .for_self = true, .signature = "\x30\x06abcd", .data = "d" }), .why = "sign: call 16 is not served" },
        .{ .frame = &.{ 8, 0, 1, 0, 0xff, 0 }, .why = "sign: the identity key is the context's self.identity" },
        .{ .frame = &.{ 9, 0 }, .why = "sign: call 9 is not a key operation" },
        .{ .frame = &.{ 15, 0, 2 }, .why = "sign: the frame is not a BRC-100 request frame" },
    };
    for (refused, 0..) |r, i| {
        const c = try w.arrive(try signedBy(a, kk().stranger, "/sign-nowait", r.frame, try std.fmt.bufPrint(&nonce, "s2r{d}", .{i})));
        const e = Value.str((try bodyOf(a, c.answer)).get("error")) orelse return error.NotRefused;
        try testing.expect(std.mem.indexOf(u8, e, r.why) != null);
    }
    try testing.expectEqual(asks, w.wallet.calls);
}

test "design 6, S4 \"the signer service gates key work\": a program whose app does not hold the kernel service `signer` calling `sign` is refused; nothing is launched, the wallet asked nothing" {
    const w = try signWorld(false);
    defer w.deinit();
    const a = w.a();
    const c = try w.arrive(try signedBy(a, kk().stranger, "/sign-nowait", try sigFrame(a), "s12"));
    try testing.expectEqualStrings("sign: next does not hold the signer service", Value.str((try bodyOf(a, c.answer)).get("error")).?);
    try testing.expectEqual(@as(usize, 0), try signSteps(w));
    try testing.expectEqual(@as(usize, 0), w.wallet.calls);
}

test "design 6 (E, kind 3) \"no key work in a check or a read\": `sign` from an app's check or a read row's call is refused (a kernel call launches nothing); the check refuses with it, the read answers it; the wallet asked nothing" {
    const w = try signWorld(true);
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
    try testing.expectEqual(@as(usize, 0), w.wallet.calls);
}

test "design 6 (WP-K9 bound): a writer's open reads do not grow with the instance's signing history" {
    const w = try signWorld(true);
    defer w.deinit();
    const a = w.a();
    const none = try openReads(w);
    var nonce: [16]u8 = undefined;
    for (0..30) |i| _ = try askSign(w, "/sign", try sigFrame(a), try std.fmt.bufPrint(&nonce, "h{d}", .{i}));
    try testing.expectEqual(@as(usize, 30), try signSteps(w));
    try testing.expect(try openReads(w) <= none + 4);
}

test "design 6 (guard) \"the wallet is asked in three places only\": the kernel doors' key derivation (one helper, doorSigner), the signing step and the handshake's step; no recorded answer, witness or `wallet` import is left" {
    const a = testing.allocator;
    const src = try std.Io.Dir.cwd().readFileAlloc(testing.io, "src/scheduler.zig", a, .limited(1 << 24));
    defer a.free(src);
    var n: usize = 0;
    var lines = std.mem.splitScalar(u8, src, '\n');
    while (lines.next()) |l| if (std.mem.indexOf(u8, l, "peers.wallet") != null) {
        n += 1;
        try testing.expect(std.mem.indexOf(u8, l, "doorm.Signer") != null or std.mem.indexOf(u8, l, "orelse return error.NoWallet") != null);
    };
    try testing.expectEqual(@as(usize, 3), n);
    for ([_][]const u8{ "hWallet", "cWallet", "signerCall", "Witness", "\"oracle\"", ".wallet = ", "signCheck", "kernel.sign.end" }) |gone| try testing.expect(std.mem.indexOf(u8, src, gone) == null);
    const prog = try std.Io.Dir.cwd().readFileAlloc(testing.io, "src/wasi.zig", a, .limited(1 << 22));
    defer a.free(prog);
    try testing.expect(std.mem.indexOf(u8, prog, "    wallet,") == null);
    try testing.expect(std.meta.stringToEnum(@import("wasi.zig").Fn, "wallet") == null);
}

test "N9: a wait naming the thread itself fails it with kind `failed` (its own id the wallet's answer)" {
    const w = try signWorld(true);
    defer w.deinit();
    const a = w.a();
    const c = try commitOnly(w, try signedBy(a, kk().stranger, "/selfwait", try encFrame(a), "n9s"));
    w.wallet.reply = try brc100.okFrame(a, c.thread);
    try runDue(w.host(), 0);
    const tip = try lastOf(w.store(), w.a(), c.thread);
    try testing.expectEqualStrings("errored", stateOf(tip));
    const f = try endOf(w.store(), a, tip, "failed");
    try testing.expectEqualStrings("failed", Value.str(f.get("kind")).?);
    try testing.expectEqualStrings("the step's wait names the thread itself", Value.str(f.get("message")).?);
    try testing.expectEqual(@as(usize, 3), try w.threadFacts(c.thread));
}

test "N4: fields survive a restart — a thread waiting on a signing thread not yet run keeps {n: 1, note} in its latest step's vars; a fresh writer over the store steps the signing thread and `next` with them" {
    const w = try signWorld(true);
    defer w.deinit();
    const a = w.a();
    const frame = try encFrame(a);
    const c = try commitOnly(w, try signedBy(a, kk().stranger, "/fieldsrun-sign", frame, "n4r"));
    try testing.expectEqual(Due.stepped, try w.due(c.thread, DUE_AT));
    const t0 = try lastOf(w.store(), a, c.thread);
    try testing.expectEqualStrings("waiting", stateOf(t0));
    const f0 = try cbor.decode(a, (try varsOf(w.store(), a, t0)).?);
    try testing.expectEqual(@as(i128, 1), Value.intOf(f0.get("n")).?);
    var k = try Kern.writer(w.run, w);
    defer k.close();
    try runDue(k.host(), 0);
    const t1 = try lastOf(k.store(), a, c.thread);
    try testing.expectEqualStrings("finished", stateOf(t1));
    const f1 = try cbor.decode(a, (try varsOf(k.store(), a, t1)).?);
    try testing.expectEqual(@as(i128, 2), Value.intOf(f1.get("n")).?);
    try testing.expectEqualSlices(u8, frame, Value.bytesOf(f1.get("note")).?);
}

test "N7: four signing threads in one step, each stepped by its own due call in the order 3, 1, 4, 2 — the waiter has no step until the fourth; then one step whose outcomes are in the wait's order 1-4" {
    const w = try signWorld(true);
    defer w.deinit();
    const a = w.a();
    const c = try commitOnly(w, try signedBy(a, kk().stranger, "/four", try encFrame(a), "n7"));
    const t = c.thread;
    try testing.expectEqual(Due.stepped, try w.due(t, DUE_AT));
    const ws = (try lastOf(w.store(), w.a(), t)).get("end").?.get("continue").?.get("wait").?.array;
    try testing.expectEqual(@as(usize, 4), ws.len);
    for ([_]usize{ 3, 1, 4, 2 }, 0..) |i, k| {
        w.wallet.reply = try brc100.okFrame(a, try std.fmt.allocPrint(a, "cipher-{d}", .{i}));
        try testing.expectEqual(Due.stepped, try w.due(Value.cidOf(ws[i - 1]).?, DUE_AT));
        try testing.expectEqual(if (k < 3) Due.nothing else Due.stepped, try w.due(t, DUE_AT));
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

// ---- through the real signer app (test/boot/signer: the skein-signer build), named in-VM calls

/// A world whose app `next` is approved for the signer app's names `names` (genesis `calls`), the
/// signer app holding the kernel service `signer`; rows /signvia-<i> calling it under `purposes[i]`
/// (nowait; the row's settings handed to the handler by the check `rowpass`).
fn signerWorld(names: []const []const u8, purposes: []const []const u8) !*World {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    var rs = std.array_list.Managed(Value).init(a);
    for (purposes, 0..) |p, i| try rs.append(try row(a, &.{ .{ "kind", S("request") }, .{ "path", S(try std.fmt.allocPrint(a, "/signvia-{d}", .{i})) }, .{ "role", S("user") }, .{ "checks", try strs(a, &.{"next.main.rowpass"}) }, .{ "handler", S("next.main.signvia") }, .{ "purpose", S(p) }, .{ "nowait", .{ .bool = true } } }));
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

test "design 6, S4 \"an app not approved for the purpose is refused before the signer app runs\": the kernel refuses a named call under a name root did not approve; the signer app refuses a frame whose purpose is not the name's; nothing is launched and the wallet asked nothing; the approved purpose launches a signing thread for the calling step, which the wallet answers, verified" {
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
    try testing.expectEqual(@as(usize, 0), try signSteps(w));
    try testing.expectEqual(@as(usize, 0), w.wallet.calls);
    // The approved purpose: launched; the signing thread is the calling step's.
    const r2 = try signVia(w, 1, try sigFrame(a), "p2");
    const s = Value.cidOf(r2.get("thread")) orelse return error.NotLaunched;
    const o = (try w.store().get(a, s)).?;
    try testing.expect(logm.isSignOrigin(o));
    const t = Value.cidOf(o.get("cause").?.get("thread")).?;
    try testing.expectEqualStrings("finished", stateOf(try lastOf(w.store(), w.a(), t))); // nowait: it answered
    // Its one step: the wallet's answer, verified.
    try testing.expectEqualStrings("verified", Value.str((try signEnd(w, s, "finished")).get("check")).?);
    try testing.expectEqual(@as(usize, 1), w.wallet.signs);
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
        try testing.expectEqualStrings("host", Value.str((try signEnd(w, s, "finished")).get("check")).?);
        seen[i] = s;
    }
    try testing.expect(!std.mem.eql(u8, seen[0], seen[1]));
    try testing.expectEqual(@as(usize, 2), try signSteps(w));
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
        const rec = try stepView(a, w.store(), r.record);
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
}

/// A step's `on` / `off` (a /listen/<path> request with `name` as its body): its step's `stated`.
fn onStated(w: *World, path: []const u8, name: []const u8, nonce: []const u8) ![]const Value {
    const c = try w.arrive(try signedBy(w.a(), kk().stranger, path, name, nonce));
    try testing.expectEqualStrings("finished", c.state);
    return (try lastOf(w.store(), w.a(), c.thread.?)).get("facts").?.array;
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
    try testing.expectEqual(@as(usize, 1), (try onm.subscribersWith(a, w.store(), "next/ping", null)).len);
    // A step that subscribes and then fails states none.
    _ = try w.arrive(try signedBy(a, kk().stranger, "/listen/onbad", "next/other", "s6"));
    try testing.expectEqual(@as(usize, 0), (try factsNamed(w, try logm.onFactName(a, "next/other", "listen", "listen", "heard"))).len);
    try testing.expectEqual(@as(usize, 0), (try onm.subscribersWith(a, w.store(), "next/other", null)).len);
    // Heard like any statement: `listen` hears next's subscription being made.
    const nexts = try logm.onFactName(a, "next/ping", "next", "main", "onping");
    try listenOn(w, nexts, "s7");
    _ = try w.arrive(try signedBy(a, kk().stranger, "/on", "", "s8"));
    const heard = try factsNamed(w, "listen/heard");
    try testing.expectEqual(@as(usize, 1), heard.len);
    try testing.expectEqualStrings(nexts, Value.str((try w.store().get(a, heard[0].record)).?.get("box")).?);
    const subs = try onm.subscribersWith(a, w.store(), "next/ping", null);
    try testing.expectEqual(@as(usize, 2), subs.len);
    try testing.expectEqualStrings("listen", subs[0].app);
    try testing.expectEqualStrings("next", subs[1].app);
    try testing.expectEqualStrings("main", subs[1].role);
    try testing.expectEqualStrings("onping", subs[1].func);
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

/// A request at `path` signed by `by`: passed and committed (true), or refused in the admitting call with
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
/// `changed`; refused in the admitting call (a name of no allowed shape): null.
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
    // A NUL: the grant refused in the admitting call, the call refused.
    try testing.expect((try grantCall(w, "add", "a\x00b", "n4")) == null);
    try testing.expect(!try callsAs(w, "a\x00b", "n4a"));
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

/// A BEEF row whose check (`next.main.beef`) submits: past the chain service (the chain's own refusal
/// of a BEEF whose one transaction spends one it does not hold: MissingInput) or refused for want of it.
fn chainPasses(w: *World) !bool {
    const a = w.a();
    const lone = try ChainHost.txRaw(a, &.{[_]u8{0xee} ** 32}, &.{0}, &.{1_000}, 0x77);
    const bytes = try chainlib.beef.serialize(a, .{ .version = chainlib.beef.V1, .bumps = &.{}, .entries = try a.dupe(chainlib.beef.Entry, &.{.{ .txid = chainlib.beef.txidOf(lone), .format = .raw, .raw = lone }}) });
    const r = try w.check(try plain(a, "/submit", bytes));
    try testing.expect(r == .refused);
    if (r.refused.status == 500) {
        try testing.expect(std.mem.indexOf(u8, r.refused.reason, "does not hold the chain service") != null);
        return false;
    }
    try testing.expectEqual(@as(i128, 409), r.refused.status);
    try testing.expect(std.mem.startsWith(u8, r.refused.reason, "MissingInput"));
    return true;
}

test "kernel services by root's `grant`: granted again changes nothing; removed, refused; one caller holding `signer` and `chain`, one removed, the other stays" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const al = arena.allocator();
    var rs = std.array_list.Managed(Value).init(al);
    try rs.appendSlice(try startRows(al));
    try rs.append(try row(al, &.{ .{ "kind", S("request") }, .{ "path", S("/sign-nowait") }, .{ "role", S("user") }, .{ "handler", S("next.main.sign") }, .{ "nowait", .{ .bool = true } } }));
    try rs.append(try row(al, &.{ .{ "kind", S("request") }, .{ "path", S("/submit") }, .{ "role", S("anyone") }, .{ "type", S(try beefType(al)) }, .{ "checks", try strs(al, &.{ "next.main.beef", "next.main.pass" }) }, .{ "handler", S("next.main.handle") } }));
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

/// The `id` of the row a request at `path` matched (its pass's door's row), or null when it was refused 404.
fn matched(w: *World, path: []const u8, nonce: []const u8) !?[]const u8 {
    const c = try w.check(try signedBy(w.a(), kk().stranger, path, "", nonce));
    switch (c) {
        .ready => |r| return Value.str((try r.block(w.a(), Value.cidOf((try r.door(w.a())).get("row")).?)).get("id")) orelse "(no id)",
        .read => return "(read)",
        .refused => |x| {
            try testing.expectEqual(@as(i128, 404), x.status);
            return null;
        },
        .invalid => return error.Invalid,
        .thread => return error.Thread,
    }
}

test "the route table: genesis rows in their order; a row replaced keeps its place; removed and added again comes last; an add of the same row and a remove of none change nothing" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    const start = try startRows(a);
    try expectTable(a, start, try tableOf(w));
    const rx = try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/s5/x") }, .{ "role", S("user") }, .{ "handler", S("next.main.handle") } });
    const ry = try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/s5/y") }, .{ "role", S("user") }, .{ "handler", S("next.main.handle") } });
    const rz = try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/s5/z") }, .{ "role", S("user") }, .{ "handler", S("next.main.handle") } });
    const ry2 = try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/s5/y") }, .{ "role", S("root") }, .{ "handler", S("next.main.handle") } });
    // A request at /s5/y committed under the row as it stands (its door records it).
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
    return .{ .changed = (try bodyOf(a, c.answer)).get("done").?.get("changed").?.bool, .stated = last.settled.get("facts").?.array };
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
    const g = (try scheduler.Runtime.lastStepIn(a, w.store(), t)).?.settled.get("facts").?.array;
    const start = try startRows(a);
    try testing.expectEqual(2 + start.len + 4, g.len); // + the app head, the fuel compiler, identity and handle (stage 4)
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

// ---------------------------------------------------------------- kernel-app stage 3: markers and due calls

/// The step of `thread` at its place-0 row `i` (0: its first): its record.
fn stepOfAt(w: *World, thread: []const u8, i: usize) !Value {
    return (try stepsOf(w.store(), w.a(), thread))[i];
}

/// The markers a step states (its `stated` items under `kernel/thread/`), each {name, value}.
fn markersOf(rec: Value) []const Value {
    const all = rec.get("facts").?.array;
    return all[ownStated(rec).len..];
}

/// The admitting call alone (no due call): the committed outcome.
fn commitOnly(w: *World, rec: Value) !struct { thread: []const u8, state: []const u8 } {
    const c = try w.checkAt(rec, 0);
    if (c != .ready) return error.NotReady;
    const o = try w.writeOnly(c.ready);
    if (o != .committed) return error.NotCommitted;
    return .{ .thread = o.committed.thread.?, .state = o.committed.state };
}

test "kernel-app stage 3: an admitting call ends at its commit step — the handler runs only by the thread's due call; a due call on a thread not due (ended, unknown) writes nothing" {
    const w = try threadWorld();
    defer w.deinit();
    const a = w.a();
    const commits = w.mem.commits;
    const c = try commitOnly(w, try signedBy(a, kk().stranger, "/launch-nowait", "", "m1"));
    try testing.expectEqual(commits + 1, w.mem.commits);
    try testing.expectEqualStrings("waiting", c.state);
    try testing.expectEqual(@as(usize, 1), try w.threadFacts(c.thread));
    // The commit step is the thread's own place-0 row, ending "continue now": it is due.
    try testing.expectEqual(Due.stepped, try w.due(c.thread, DUE_AT));
    try testing.expectEqual(commits + 2, w.mem.commits);
    try testing.expectEqualStrings("finished", (try w.answerOf(c.thread)).state);
    // Ended: a due call again writes nothing.
    try testing.expectEqual(Due.nothing, try w.due(c.thread, DUE_AT));
    try testing.expectEqual(commits + 2, w.mem.commits);
    // No thread: nothing.
    const none = (try cbor.block(a, cbor.string("no thread"))).cid;
    try testing.expectEqual(Due.nothing, try w.due(none, DUE_AT));
    try testing.expectEqual(commits + 2, w.mem.commits);
}

test "kernel-app stage 3 (A.4 1): a launch — the launching step states the launched thread's marker (`kernel/thread/<it>` → its opening, after its own statements); the thread has no step until its due call" {
    const w = try threadWorld();
    defer w.deinit();
    const a = w.a();
    const c = try commitOnly(w, try signedBy(a, kk().stranger, "/launch-nowait", "", "m2"));
    _ = try w.due(c.thread, DUE_AT);
    const h = try lastOf(w.store(), a, c.thread);
    const child = Value.cidOf(h.get("launched").?.array[0]).?;
    const ms = markersOf(h);
    try testing.expectEqual(@as(usize, 1), ms.len);
    try testing.expectEqualStrings(try logm.threadFactName(a, child), Value.str(ms[0].get("name")).?);
    try testing.expectEqualSlices(u8, child, logm.itemOf(ms[0]).?.value);
    // At a place > 0 of the launching step's tick, the same name as the child's own steps.
    const rows = try w.store().events(a, .{ .name = try logm.threadFactName(a, child) });
    try testing.expectEqual(@as(usize, 1), rows.len);
    try testing.expect(rows[0].version.i > 0);
    try testing.expectEqual((try stepRows(w.store(), a, c.thread))[1].version.tick, rows[0].version.tick);
    try testing.expectEqualStrings("new", (try w.answerOf(child)).state);
    try testing.expectEqual(Due.stepped, try w.due(child, DUE_AT));
    try testing.expectEqualStrings("finished", (try w.answerOf(child)).state);
    // The notes of a step after the admitting one hold no door (the admitting step's do); a launched
    // thread's hold neither a request nor a door.
    try testing.expect(h.get("door") == null);
    try testing.expect((try stepOfAt(w, c.thread, 0)).get("door") != null);
    try testing.expect((try stepOfAt(w, child, 0)).get("door") == null);
    try testing.expect((try stepOfAt(w, child, 0)).get("request") == null);
    try testing.expectEqual(Due.nothing, try w.due(child, DUE_AT));
}

test "kernel-app stage 3 (A.4 3): a subscriber fired by a stated fact — the stating step puts its opening ({firing: {name, value}}, its cause) and states its marker; it runs by its due call, handed the firing" {
    const w = try objWorld();
    defer w.deinit();
    const a = w.a();
    _ = try w.arrive(try signedBy(a, kk().stranger, "/on", "", "m3a"));
    const c = try commitOnly(w, try signedBy(a, kk().stranger, "/ping", "", "m3b"));
    _ = try w.due(c.thread, DUE_AT);
    const h = try lastOf(w.store(), a, c.thread);
    const own = ownStated(h);
    const ms = markersOf(h);
    try testing.expectEqual(@as(usize, 1), ms.len);
    const sub = logm.itemOf(ms[0]).?.value;
    const o = (try w.store().get(a, sub)).?;
    try testing.expectEqualStrings("next/ping", Value.str(o.get("arrival").?.get("firing").?.get("name")).?);
    try testing.expectEqualSlices(u8, logm.itemOf(own[own.len - 1]).?.value, Value.cidOf(o.get("arrival").?.get("firing").?.get("value")).?);
    try testing.expectEqualSlices(u8, c.thread, Value.cidOf(o.get("cause").?.get("thread")).?);
    try testing.expectEqualStrings("new", (try w.answerOf(sub)).state);
    try testing.expect((try w.fileAt("next/pinged/v")) == null);
    try testing.expectEqual(Due.stepped, try w.due(sub, DUE_AT));
    try testing.expect((try w.fileAt("next/pinged/v")) != null);
}

test "kernel-app stage 3 (A.4 4): a subscriber of kernel/thread/<T> at place 0 — its opening names no value ({firing: {name}}, caused at place 0); it reads the step it heard when it runs" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const al = arena.allocator();
    var rs = std.array_list.Managed(Value).init(al);
    try rs.appendSlice(try signRows(al));
    try rs.append(try row(al, &.{ .{ "kind", S("request") }, .{ "path", S("/listen/on") }, .{ "role", S("user") }, .{ "handler", S("listen.on") } }));
    const sv = try row(al, &.{.{ "next", try strs(al, &.{grants.SIGNER}) }});
    const w = try World.initFull(testing.allocator, rs.items, true, &.{"listen"}, sv);
    defer w.deinit();
    const a = w.a();
    const ck = try commitOnly(w, try signedBy(a, kk().stranger, "/sign", try sigFrame(a), "m4a"));
    try testing.expectEqual(Due.stepped, try w.due(ck.thread, DUE_AT));
    const x = .{ .s = try awaitedOf(w, ck.thread) };
    try listenOn(w, try logm.threadFactName(a, x.s), "m4b");
    // S's one step (its due call) is its place-0 row: it states the listener's marker.
    try testing.expectEqual(Due.stepped, try w.due(x.s, DUE_AT));
    // (Its other marker: the waiter's, its wait all in.)
    const cs = (try stepsOf(w.store(), a, x.s))[0];
    const ms = markersOf(cs);
    try testing.expectEqual(@as(usize, 2), ms.len);
    const l = for (ms) |m| {
        const v = logm.itemOf(m).?.value;
        if (!std.mem.eql(u8, v, ck.thread)) break v;
    } else return error.NoListener;
    const o = (try w.store().get(a, l)).?;
    const f = o.get("arrival").?.get("firing").?;
    try testing.expectEqualStrings(try logm.threadFactName(a, x.s), Value.str(f.get("name")).?);
    try testing.expect(f.get("value") == null);
    try testing.expectEqual(@as(i128, 0), Value.intOf(o.get("cause").?.get("place")).?);
    // Run (with what S's step left due): the listener records the step it heard.
    try runDue(w.host(), 0);
    const heard = try factsNamed(w, "listen/heard");
    try testing.expect(heard.len >= 1);
    const hr = (try w.store().get(a, heard[0].record)).?;
    try testing.expectEqualSlices(u8, (try stepRows(w.store(), a, x.s))[0].record, Value.cidOf(hr.get("id")).?);
}

test "kernel-app stage 3 (A.4 5): a waiter — the step that ends the thread it waits on states its marker when its wait is all in; one still waiting on another is not marked" {
    const w = try threadWorld();
    defer w.deinit();
    const a = w.a();
    const c = try commitOnly(w, try signedBy(a, kk().stranger, "/launch2", "", "m5"));
    _ = try w.due(c.thread, DUE_AT); // launches child2 then child, waits on both
    const h = try lastOf(w.store(), a, c.thread);
    try testing.expectEqualStrings("waiting", stateOf(h));
    const l = h.get("launched").?.array;
    const first = Value.cidOf(l[0]).?;
    const second = Value.cidOf(l[1]).?;
    // The first to end: its wait is not all in — no marker for the waiter.
    _ = try w.due(first, DUE_AT);
    try testing.expectEqual(@as(usize, 0), markersOf(try lastOf(w.store(), a, first)).len);
    try testing.expectEqual(Due.nothing, try w.due(c.thread, DUE_AT));
    // The second: all in — the waiter's marker.
    _ = try w.due(second, DUE_AT);
    const ms = markersOf(try lastOf(w.store(), a, second));
    try testing.expectEqual(@as(usize, 1), ms.len);
    try testing.expectEqualSlices(u8, c.thread, logm.itemOf(ms[0]).?.value);
    try testing.expectEqual(Due.stepped, try w.due(c.thread, DUE_AT));
    try testing.expectEqualStrings("finished", (try w.answerOf(c.thread)).state);
}

test "kernel-app stage 3 (ruling 2): woken twice — W waits on S1, is woken by the marker S1's end states, runs, waits on S2, and is woken by the marker S2's end states: two markers of one content at two steps, both kept; W's second continuation lands" {
    const w = try signWorld(true);
    defer w.deinit();
    const a = w.a();
    // S2: a signing thread not yet run (another request waits on it; its due call the test's).
    const cy = try commitOnly(w, try signedBy(a, kk().stranger, "/sign", try sigFrame(a), "wt1"));
    try testing.expectEqual(Due.stepped, try w.due(cy.thread, DUE_AT));
    const y = .{ .s = try awaitedOf(w, cy.thread) };
    // W: waits on S1; its `self` then waits on the thread S1's answer names (S2: the wallet's answer as set).
    w.wallet.reply = try brc100.okFrame(a, y.s);
    const x = try askSign(w, "/selfwait", try encFrame(a), "wt2");
    w.wallet.reply = null;
    const wn = try logm.threadFactName(a, x.t);
    var marks: usize = 0;
    for (try w.store().events(a, .{ .name = wn })) |r| if (r.version.i != 0) {
        marks += 1;
    };
    try testing.expectEqual(@as(usize, 1), marks);
    try testing.expectEqual(@as(usize, 3), try w.threadFacts(x.t)); // commit, start (waits S1), self (waits S2)
    try testing.expectEqualStrings("waiting", stateOf(try lastOf(w.store(), a, x.t)));
    // S2's step: its end marks W again — the same name and content at a later step.
    try testing.expectEqual(Due.stepped, try w.due(y.s, DUE_AT));
    try testing.expectEqual(Due.stepped, try w.due(x.t, DUE_AT));
    var rows = std.array_list.Managed(storem.EventRow).init(a);
    for (try w.store().events(a, .{ .name = wn })) |r| if (r.version.i != 0) try rows.append(r);
    try testing.expectEqual(@as(usize, 2), rows.items.len);
    try testing.expect(rows.items[0].version.tick < rows.items[1].version.tick);
    try testing.expectEqualSlices(u8, rows.items[0].record, rows.items[1].record);
    try testing.expectEqualSlices(u8, x.t, rows.items[1].record);
    // W ran the second time: its fourth step (the method `self` named) landed, after the second marker.
    const ws = try stepRows(w.store(), a, x.t);
    try testing.expectEqual(@as(usize, 4), ws.len);
    try testing.expect(ws[3].version.tick > rows.items[1].version.tick);
}

test "kernel-app stage 4 (time): a handler step's `at` is its own due call's time, not the request's; the admitting step's is its own call's; a due call whose write loses its condition is made again by the host with the same time" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    const arr = try w.arrival(try plain(a, "/proven", "timed"), 0);
    const c = try w.writeOnly((try w.enter(arr)).ready);
    try testing.expect(c == .committed);
    const t = c.committed.thread.?;
    const later = Stamp{ .sec = 1_900_000_000, .nsec = 7_000_000 };
    // The due write's condition is lost once (the store's -3): the host makes the due call again
    // with the same in (the same time), and writes that.
    w.mem.refuse_processing = error.ConditionLost;
    try testing.expectEqual(Due.stepped, try w.due(t, later));
    try testing.expect(w.mem.refuse_processing == null);
    try testing.expectEqual(@as(usize, 1), w.mem.reruns);
    const ss = try stepsOf(w.store(), a, t);
    try testing.expectEqual(@as(usize, 2), ss.len);
    try testing.expectEqual(@as(i128, timeOf(arr).ms()), Value.intOf(ss[0].get("at")).?);
    try testing.expectEqual(@as(i128, later.ms()), Value.intOf(ss[1].get("at")).?);
    // The handler step's notes hold neither the request nor the door: it reads both from the
    // admitting step (its arrival, its door).
    _ = doorLink(ss[0]);
    try testing.expect(ss[0].get("arrival").?.get("request") != null);
    try testing.expect(ss[1].get("door") == null and ss[1].get("request") == null);
}

test "kernel-app stage 4 (time): an admitting call stamped before the newest step's `at` is neither raised nor refused — its step's `at` is its own call's time, settled after the newest step" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    const newest = (try w.store().latestStep(a)).?;
    const newest_at = Value.intOf((try stepView(a, w.store(), newest.cid)).get("at")).?;
    // An arrival stamped a day before the first step's time.
    const early = Stamp{ .sec = 1_800_000_000 - 86_400, .nsec = 0 };
    const ck = try w.enter(try reqIn(a, try plain(a, "/proven", "early"), 0, nsOf(early)));
    try testing.expect(ck == .ready);
    const out = try w.commit(ck.ready);
    try testing.expect(out == .committed);
    try testing.expectEqual(@as(i128, 200), out.committed.answer.?.status);
    const st = try settledOf(w.store(), a, out.committed.admitted);
    const at = Value.intOf(st.get("at")).?;
    try testing.expectEqual(@as(i128, early.ms()), at);
    try testing.expect(at < newest_at);
    try testing.expectEqual(@as(i128, newest.tick + 1), Value.intOf(st.get("tick")).?);
    try testing.expectEqualSlices(u8, newest.cid, Value.cidOf(st.get("parent")).?);
}

test "kernel-app stage 4 (§4.3 1, 2): an instance runs from its first step alone — one step, tick 1, no parent, the image's thread ({kind: thread, arrival: {image}}), kernel.genesis, ended; no log record among its blocks; a request then lands after it and answers" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    const rows = try w.store().events(a, .{ .name = logm.STEP_FACT });
    try testing.expectEqual(@as(usize, 1), rows.len);
    const first = (try w.store().latestStep(a)).?;
    try testing.expectEqual(@as(i64, 1), first.tick);
    const v = try stepView(a, w.store(), first.cid);
    try testing.expect(v.get("parent") == null);
    try testing.expect(v.get("ended").?.bool);
    try testing.expectEqualStrings("kernel.genesis", Value.str(v.get("method")).?);
    try testing.expectEqualStrings("finished", stateOf(v));
    const opening = (try w.store().get(a, Value.cidOf(v.get("thread")).?)).?;
    try testing.expectEqualStrings("thread", Value.str(opening.get("kind")).?);
    try testing.expectEqual(@as(usize, 1), opening.get("arrival").?.map.len);
    const image = Value.cidOf(opening.get("arrival").?.get("image")).?;
    try testing.expect(logm.isGenesis(w.store().getOpt(a, image)));
    var it = w.mem.blocks.iterator();
    while (it.next()) |e| {
        const b = cbor.decode(a, e.value_ptr.*) catch continue;
        if (b == .map) if (Value.str(b.get("kind"))) |k| try testing.expect(!std.mem.eql(u8, k, "log"));
    }
    const c = try w.arrive(try plain(a, "/proven", "after the first step"));
    try testing.expectEqual(@as(i128, 200), c.answer.?.status);
    const adm = try settledOf(w.store(), a, c.admitted);
    try testing.expectEqual(@as(i128, 2), Value.intOf(adm.get("tick")).?);
    try testing.expectEqualSlices(u8, first.cid, Value.cidOf(adm.get("parent")).?);
    try testing.expectEqual(@as(usize, 2), try admittedCount(a, w.store()));
}

// ---------------------------------------------------------------- plan-ka-stage5 7.1: the new tests, and the races
//
// One call per `enter`; a pass is written by the host's write, held to the reads the pass noted; a
// write whose reads changed is refused (the store's -3) and the host calls `enter` again with the
// same in (the same time). The race tests fix the interleaving themselves: two writers that share no
// queue (two kernels with runners of their own over one store; a view's pass written by the writer),
// every pass made before the writes it races, the writes in the order each test names.

/// The counts a write changes: the store's blocks, committed keys, writes.
const Saved = struct {
    blocks: usize,
    keys: usize,
    commits: usize,
    fn of(m: *Mem) Saved {
        return .{ .blocks = m.blocks.count(), .keys = m.keys.committed.count(), .commits = m.commits };
    }
    fn same(x: Saved, m: *Mem) !void {
        try testing.expectEqual(x, Saved.of(m));
    }
};

/// Whether a pass holds a read of a fact under `prefix` (a read whose range starts at "v" ‖ name).
fn holdsOn(p: Pass, prefix: []const u8) bool {
    for (p.holds) |h| if (h.lo.len > 1 and h.lo[0] == 'v' and std.mem.startsWith(u8, h.lo[1..], prefix)) return true;
    return false;
}

/// A pass's holds on facts under `prefix`, alone.
fn holdsOnly(a: std.mem.Allocator, p: Pass, prefix: []const u8) ![]test_keys.Keys.Hold {
    var out = std.array_list.Managed(test_keys.Keys.Hold).init(a);
    for (p.holds) |h| if (h.lo.len > 1 and h.lo[0] == 'v' and std.mem.startsWith(u8, h.lo[1..], prefix)) try out.append(h);
    return out.items;
}

/// The thread a pass's out names.
fn threadOfPass(p: Pass) []const u8 {
    return p.out.commit.thread;
}

/// The status and dag-cbor body `code` of a thread's answer (its newest step's).
fn answerCode(h: Host, t: []const u8) !struct { status: i128, code: ?[]const u8 } {
    const r = try h.answerOf(t);
    const ans = r.answer orelse return error.NoAnswer;
    const b = cbor.decode(h.a, ans.body) catch return .{ .status = ans.status, .code = null };
    return .{ .status = ans.status, .code = if (b == .map) Value.str(b.get("code")) else null };
}

test "7.1-1: a read-only route — its call answers {response}; the host's write of it writes nothing: the store saves nothing" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    const before = Saved.of(&w.mem);
    const tip = try w.tip();
    var p = try w.host().pass(try w.arrival(try plain(a, "/read/x", ""), 0));
    try testing.expect(p.out == .response);
    try testing.expectEqual(@as(i128, 200), p.out.response.status);
    try testing.expectEqual(@as(usize, 0), try w.host().write(&p));
    try before.same(&w.mem);
    try testing.expectEqualSlices(u8, tip, try w.tip());
}

test "7.1-2 (race b): the same unsigned request twice at once — two writers each make a pass before either writes: both build a step for one thread T; the first write lands; the second is refused (its read of kernel/thread/<T> changed) and its rerun answers {commit: {thread: T}} with no step, nothing written; both are answered from T" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    var kb = try Kern.writer(try Kern.fresh(), w);
    defer kb.close();
    const ha = w.host();
    const hb = kb.host();
    const rec = try plain(a, "/proven", "twice");
    // The interleaving: pass A, pass B (each over the store as it stands: nothing of T), write A, write B.
    var pa = try ha.pass(try w.arrival(rec, 0));
    var pb = try hb.pass(try w.arrival(rec, 0));
    try testing.expect(pa.out == .commit and pa.out.commit.step != null);
    try testing.expect(pb.out == .commit and pb.out.commit.step != null);
    const t = threadOfPass(pa);
    try testing.expectEqualSlices(u8, t, threadOfPass(pb));
    try testing.expect(holdsOn(pb, try logm.threadFactName(a, t)));
    try testing.expectEqual(@as(usize, 0), try ha.write(&pa));
    const after_a = Saved.of(&w.mem);
    const tip = try w.tip();
    // Held to its read of kernel/thread/<T> alone, B's write is refused: that read is what makes it.
    try testing.expectError(error.ConditionLost, w.mem.write(pb.buf, try holdsOnly(a, pb, try logm.threadFactName(a, t)), try cbor.encode(a, pb.step()), pb.half));
    try testing.expectEqual(@as(usize, 1), try hb.write(&pb));
    try testing.expect(pb.out == .commit and pb.out.commit.step == null);
    try testing.expectEqualSlices(u8, t, pb.out.commit.thread);
    try after_a.same(&w.mem);
    try testing.expectEqualSlices(u8, tip, try w.tip());
    // One thread, one admitting step; its handler by its own due call; both callers read T's answer.
    try testing.expectEqual(@as(usize, 1), try w.threadFacts(t));
    try testing.expectEqual(Due.stepped, try w.due(t, DUE_AT));
    try testing.expectEqual(@as(i128, 200), (try answerCode(ha, t)).status);
    try testing.expectEqual(@as(i128, 200), (try answerCode(hb, t)).status);
}

test "7.1-3 (race a): /spend twice — both admitted before either handler runs; Tx's due call answers 200 and writes next/spent/v; Ty's due call, made after, reads it and its handler answers 409 ERR_SPENT, no refusal" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    var kb = try Kern.writer(try Kern.fresh(), w);
    defer kb.close();
    const ha = w.host();
    const hb = kb.host();
    // The interleaving: x's pass and y's pass (unspent reads next/spent/v: absent, both), write x,
    // write y (no handler has run: y's reads unchanged), then Tx's due call, then Ty's.
    var px = try ha.pass(try w.arrival(try plain(a, "/spend", "x"), 0));
    var py = try hb.pass(try w.arrival(try plain(a, "/spend", "y"), 0));
    try testing.expect(px.out == .commit and px.out.commit.step != null);
    try testing.expect(py.out == .commit and py.out.commit.step != null);
    try testing.expectEqual(@as(usize, 0), try ha.write(&px));
    try testing.expectEqual(@as(usize, 0), try hb.write(&py));
    const tx = threadOfPass(px);
    const ty = threadOfPass(py);
    try testing.expectEqual(Due.stepped, try ha.due(tx, DUE_AT));
    try testing.expectEqual(@as(usize, 0), w.mem.reruns);
    try testing.expectEqual(Due.stepped, try hb.due(ty, DUE_AT));
    try testing.expectEqual(@as(usize, 0), w.mem.reruns);
    const ax = try answerCode(ha, tx);
    try testing.expectEqual(@as(i128, 200), ax.status);
    const ay = try answerCode(ha, ty);
    try testing.expectEqual(@as(i128, 409), ay.status);
    try testing.expectEqualStrings("ERR_SPENT", ay.code.?);
}

test "7.1-3 (race a, the overlap): /spend twice, both admitted; both due passes made before either is written — Tx's write lands; Ty's is refused on its read of next/spent/v, and its rerun (the same in, the same time) reads the file and its handler answers 409, written as Ty's ending step (held to its read of the next/spent head alone, still refused)" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    var kb = try Kern.writer(try Kern.fresh(), w);
    defer kb.close();
    const ha = w.host();
    const hb = kb.host();
    const tx = (try commitOnly(w, try plain(a, "/spend", "x"))).thread;
    const ty = (try commitOnly(w, try plain(a, "/spend", "y"))).thread;
    // The interleaving: Tx's due pass on writer A, Ty's due pass on writer B (each handler reads
    // next/spent/v: absent), write Tx, write Ty.
    const ty_at = Stamp{ .sec = DUE_AT.sec + 5, .nsec = 0 };
    var pdx = try ha.pass(try dueIn(a, tx, DUE_AT));
    var pdy = try hb.pass(try dueIn(a, ty, ty_at));
    try testing.expect(pdx.out == .commit and pdx.out.commit.step != null);
    try testing.expect(pdy.out == .commit and pdy.out.commit.step != null);
    try testing.expectEqual(@as(usize, 0), try ha.write(&pdx));
    try testing.expectEqual(@as(i128, 200), (try answerCode(ha, tx)).status);
    // The handler's read of the file is a read of the heads it resolves through (kernel/head/next…).
    try testing.expect(holdsOn(pdy, "kernel/head/next"));
    try testing.expectError(error.ConditionLost, w.mem.write(pdy.buf, try holdsOnly(a, pdy, "kernel/head/next"), try cbor.encode(a, pdy.step()), pdy.half));
    try testing.expectEqual(@as(usize, 1), try hb.write(&pdy));
    const ay = try answerCode(ha, ty);
    try testing.expectEqual(@as(i128, 409), ay.status);
    try testing.expectEqualStrings("ERR_SPENT", ay.code.?);
    // Ty's ending step is the rerun's, at Ty's own call's time.
    const ss = try stepsOf(w.store(), a, ty);
    try testing.expectEqual(@as(usize, 2), ss.len);
    try testing.expectEqual(@as(i128, ty_at.ms()), Value.intOf(ss[1].get("at")).?);
}

test "race c: a read changed under a view pass — y's view pass reads next/spent/v absent; Tx's handler step then writes it; y's pass, written by the writer, is refused on that read (held to it alone, still refused), and its rerun on the writer (the same in, the same time) is refused 409 ERR_SPENT by the check: y never admitted, nothing written" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    const tx = (try commitOnly(w, try plain(a, "/spend", "x"))).thread;
    // The interleaving: y's pass over a view made now; Tx's due call written; y's pass written.
    var v = try Kern.view(try Kern.fresh(), w);
    defer v.close();
    var py = try v.host().pass(try w.arrival(try plain(a, "/spend", "y"), 0));
    try testing.expect(py.out == .commit and py.out.commit.step != null);
    try testing.expectEqual(Due.stepped, try w.due(tx, DUE_AT));
    try testing.expectEqual(@as(i128, 200), (try answerCode(w.host(), tx)).status);
    const before = Saved.of(&w.mem);
    const tip = try w.tip();
    // The check's read of the file (the heads it resolves through) alone refuses the write.
    try testing.expect(holdsOn(py, "kernel/head/next"));
    try testing.expectError(error.ConditionLost, w.mem.write(py.buf, try holdsOnly(a, py, "kernel/head/next"), try cbor.encode(a, py.step()), py.half));
    try testing.expectEqual(@as(usize, 1), try w.host().write(&py));
    const r = (try checkedOf(a, py)).refused;
    try testing.expectEqual(@as(i128, 409), r.status);
    try testing.expectEqualStrings("ERR_SPENT", r.code.?);
    try before.same(&w.mem);
    try testing.expectEqualSlices(u8, tip, try w.tip());
}

test "race d: the same SIGNED envelope twice from two writers — both passes admit it (each holds its read of kernel/unique/<key>); the first write lands; the second is refused on that read (held to it alone, still refused), and its rerun answers 409 ERR_REPLAYED; nothing second is written" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    var kb = try Kern.writer(try Kern.fresh(), w);
    defer kb.close();
    const ha = w.host();
    const hb = kb.host();
    const rec = try signedBy(a, kk().stranger, "/user", "once", "race-d");
    // The interleaving: pass A, pass B, write A, write B.
    var pa = try ha.pass(try w.arrival(rec, 0));
    var pb = try hb.pass(try w.arrival(rec, 0));
    try testing.expect(pa.out == .commit and pa.out.commit.step != null);
    try testing.expect(pb.out == .commit and pb.out.commit.step != null);
    try testing.expect(holdsOn(pb, logm.UNIQUE_FACTS));
    try testing.expectEqual(@as(usize, 0), try ha.write(&pa));
    const after_a = Saved.of(&w.mem);
    const tip = try w.tip();
    // Held to its kernel/unique read alone, B's write is refused: that read is what makes it.
    try testing.expectError(error.ConditionLost, w.mem.write(pb.buf, try holdsOnly(a, pb, logm.UNIQUE_FACTS), try cbor.encode(a, pb.step()), pb.half));
    try testing.expectEqual(@as(usize, 1), try hb.write(&pb));
    const r = (try checkedOf(a, pb)).refused;
    try testing.expectEqual(@as(i128, 409), r.status);
    try testing.expectEqualStrings("ERR_REPLAYED", r.code.?);
    try after_a.same(&w.mem);
    try testing.expectEqualSlices(u8, tip, try w.tip());
    try testing.expectEqual(@as(usize, 1), (try w.store().events(a, .{ .name = logm.UNIQUE_FACTS, .prefix = true })).len);
}

/// How many `kernel/session/…` facts w's instance states.
fn sessionCount(w: *World) !usize {
    var n: usize = 0;
    for (try w.stated(0)) |row_| if (std.mem.startsWith(u8, row_.name, logm.SESSION_FACTS)) {
        n += 1;
    };
    return n;
}

/// Two handshakes (keys x and y) whose admitting passes are made on two writers before either is
/// written, written x first when `x_first`; then both kernel.session passes before either write,
/// written in the same order: every write lands (no rerun), two session facts.
fn twoHandshakes(x_first: bool) !void {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    var kb = try Kern.writer(try Kern.fresh(), w);
    defer kb.close();
    const ha = w.host();
    const hb = kb.host();
    var px = try ha.pass(try w.arrival(try plain(a, "/.well-known/auth", try initialRequestBy(a, kk().admin, "x-nonce")), 0));
    var py = try hb.pass(try w.arrival(try plain(a, "/.well-known/auth", try initialRequestBy(a, kk().stranger, "y-nonce")), 0));
    try testing.expect(px.out == .commit and px.out.commit.step != null);
    try testing.expect(py.out == .commit and py.out.commit.step != null);
    if (x_first) {
        try testing.expectEqual(@as(usize, 0), try ha.write(&px));
        try testing.expectEqual(@as(usize, 0), try hb.write(&py));
    } else {
        try testing.expectEqual(@as(usize, 0), try hb.write(&py));
        try testing.expectEqual(@as(usize, 0), try ha.write(&px));
    }
    const tx = threadOfPass(px);
    const ty = threadOfPass(py);
    const ty_at = Stamp{ .sec = DUE_AT.sec + 5, .nsec = 0 };
    var pdx = try ha.pass(try dueIn(a, tx, DUE_AT));
    var pdy = try hb.pass(try dueIn(a, ty, ty_at));
    try testing.expect(pdx.out == .commit and pdx.out.commit.step != null);
    try testing.expect(pdy.out == .commit and pdy.out.commit.step != null);
    if (x_first) {
        try testing.expectEqual(@as(usize, 0), try ha.write(&pdx));
        try testing.expectEqual(@as(usize, 0), try hb.write(&pdy));
    } else {
        try testing.expectEqual(@as(usize, 0), try hb.write(&pdy));
        try testing.expectEqual(@as(usize, 0), try ha.write(&pdx));
    }
    try testing.expectEqual(@as(usize, 0), w.mem.reruns);
    try testing.expectEqual(@as(i128, 200), (try answerCode(ha, tx)).status);
    try testing.expectEqual(@as(i128, 200), (try answerCode(ha, ty)).status);
    try testing.expectEqual(@as(usize, 2), try sessionCount(w));
}

test "session door 7.3-4: two handshakes at once from two writers sharing no queue — both admitting passes made before either write, written in either order: both land; both kernel.session passes made before either write: both land; two session facts" {
    try twoHandshakes(true);
    try twoHandshakes(false);
}

test "session door 7.3-4: the same handshake twice at once from two writers sharing no queue — both passes build a step for one thread T; the first write lands; the second is refused on its read of kernel/thread/<T> and its rerun follows T, nothing written; T's one kernel.session step states one session" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    var kb = try Kern.writer(try Kern.fresh(), w);
    defer kb.close();
    const ha = w.host();
    const hb = kb.host();
    const rec = try plain(a, "/.well-known/auth", try initialRequestBy(a, kk().admin, "twice"));
    var pa = try ha.pass(try w.arrival(rec, 0));
    var pb = try hb.pass(try w.arrival(rec, 0));
    try testing.expect(pa.out == .commit and pa.out.commit.step != null);
    try testing.expect(pb.out == .commit and pb.out.commit.step != null);
    const t = threadOfPass(pa);
    try testing.expectEqualSlices(u8, t, threadOfPass(pb));
    try testing.expectEqual(@as(usize, 0), try ha.write(&pa));
    const after_a = Saved.of(&w.mem);
    try testing.expectError(error.ConditionLost, w.mem.write(pb.buf, try holdsOnly(a, pb, try logm.threadFactName(a, t)), try cbor.encode(a, pb.step()), pb.half));
    try testing.expectEqual(@as(usize, 1), try hb.write(&pb));
    try testing.expect(pb.out == .commit and pb.out.commit.step == null);
    try testing.expectEqualSlices(u8, t, pb.out.commit.thread);
    try after_a.same(&w.mem);
    try testing.expectEqual(Due.stepped, try w.due(t, DUE_AT));
    try testing.expectEqual(@as(i128, 200), (try answerCode(hb, t)).status);
    try testing.expectEqual(@as(usize, 1), try sessionCount(w));
}

test "race e: two pings taking the same version from two writers — both passes take it (each holds its read of kernel/taken/…); one write lands; the other is refused on that read (held to it alone, still refused) and its rerun decides: 409 ERR_NOT_NEWER with nothing newer, nothing written; with a newer version, it takes that one" {
    var r = try ReadWorld.init();
    defer r.deinit();
    const w = r.w;
    const a = w.a();
    var kb = try Kern.writer(try Kern.fresh(), w);
    defer kb.close();
    const ha = w.host();
    const hb = kb.host();
    const tx = "chain/proof/tx/ab";
    const taken = try logm.takenFactName(a, "chain", tx, "next/heard");
    try follow(w, "chain", tx, "next/heard", "re1");
    _ = try r.chain.putFact(a, tx, try be8(a, 1), try chainRec(a, tx, &.{.{ "status", S("pending") }}));
    // Round 1, the interleaving: pass A, pass B (both take version 1), write A, write B.
    var pa = try ha.pass(try pingArrival(w, "next/heard", "chain", tx));
    var pb = try hb.pass(try pingArrival(w, "next/heard", "chain", tx));
    try testing.expect(pa.out == .commit and pa.out.commit.step != null);
    try testing.expect(pb.out == .commit and pb.out.commit.step != null);
    try testing.expect(holdsOn(pb, taken));
    try testing.expectEqual(@as(usize, 0), try ha.write(&pa));
    try testing.expectEqualSlices(u8, try be8(a, 1), (try takenOf(a, w.store(), "chain", tx, "next/heard")).?.version);
    const after_a = Saved.of(&w.mem);
    try testing.expectError(error.ConditionLost, w.mem.write(pb.buf, try holdsOnly(a, pb, taken), try cbor.encode(a, pb.step()), pb.half));
    try testing.expectEqual(@as(usize, 1), try hb.write(&pb));
    const no = (try checkedOf(a, pb)).refused;
    try testing.expectEqual(@as(i128, 409), no.status);
    try testing.expectEqualStrings("ERR_NOT_NEWER", no.code.?);
    try after_a.same(&w.mem);
    // Round 2: versions 2 and 3 there; pass A, pass B (both take 2), write A, write B: B's rerun takes 3.
    _ = try r.chain.putFact(a, tx, try be8(a, 2), try chainRec(a, tx, &.{.{ "status", S("seen") }}));
    _ = try r.chain.putFact(a, tx, try be8(a, 3), try chainRec(a, tx, &.{.{ "status", S("mined") }}));
    var qa = try ha.pass(try pingArrival(w, "next/heard", "chain", tx));
    var qb = try hb.pass(try pingArrival(w, "next/heard", "chain", tx));
    try testing.expect(qa.out == .commit and qb.out == .commit);
    try testing.expectEqual(@as(usize, 0), try ha.write(&qa));
    try testing.expectEqualSlices(u8, try be8(a, 2), (try takenOf(a, w.store(), "chain", tx, "next/heard")).?.version);
    try testing.expectEqual(@as(usize, 1), try hb.write(&qb));
    try testing.expect(qb.out == .commit and qb.out.commit.step != null);
    try testing.expectEqualSlices(u8, try be8(a, 3), (try takenOf(a, w.store(), "chain", tx, "next/heard")).?.version);
    try testing.expectEqual(@as(usize, 3), (try w.store().events(a, .{ .name = taken })).len);
}

test "7.1-4: a due call with nothing to do (its thread ended) answers 204; nothing is written" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    const c = try w.arrive(try plain(a, "/proven", "done"));
    try testing.expectEqualStrings("finished", c.state);
    const before = Saved.of(&w.mem);
    const tip = try w.tip();
    var p = try w.host().pass(try dueIn(a, c.thread.?, DUE_AT));
    try testing.expect(p.out == .response);
    try testing.expectEqual(@as(i128, 204), p.out.response.status);
    try testing.expectEqual(@as(usize, 0), try w.host().write(&p));
    try before.same(&w.mem);
    try testing.expectEqualSlices(u8, tip, try w.tip());
}

test "7.1-5: {image} on a made instance answers 409 ERR_MADE, nothing written; {image} whose given side holds a blob the plan does not name — that blob is not in the call's buffer, nor written; the boot input object is not either" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    const run = try Kern.fresh();
    var src = bt.Mem.init(a);
    var img = try bt.image(a, &src, null);
    const stray = try src.blob(a, "a blob no plan names");
    const args = try bootArgs(a, img.items(), &.{});
    var d = Mem.init(testing.allocator);
    defer d.deinit();
    // The call made by hand, as bootInto makes it, so its buffer is read before the write.
    var given: Given = .empty;
    const ib = try cbor.block(a, args);
    try given.put(a, ib.cid, ib.bytes);
    var it = src.map.iterator();
    while (it.next()) |e| try given.put(a, e.key_ptr.*, e.value_ptr.*);
    try testing.expect(given.contains(stray));
    const ix = try index.Index.init(testing.allocator, d.backend());
    defer ix.deinit();
    const h = Host{ .a = a, .side = .{ .mem = &d }, .run = run, .peers = .{ .ctx = &d }, .ix = ix, .given = &given };
    const in = try inOf(a, "image", cbor.cidv(ib.cid), nsOf(.{ .sec = BOOT_TIME[0], .nsec = BOOT_TIME[1] }));
    var p = try h.pass(in);
    try testing.expect(p.out == .commit and p.out.commit.step != null);
    try testing.expect(p.buf.blocks.get(stray) == null);
    try testing.expect(p.buf.blocks.get(ib.cid) == null);
    try testing.expectEqual(@as(usize, 0), try h.write(&p));
    try testing.expect(!d.blocks.contains(stray));
    try testing.expect(!d.blocks.contains(ib.cid));
    // Made: the same call again answers 409, nothing written.
    const before = Saved.of(&d);
    var q = try h.pass(in);
    const r = (try checkedOf(a, q)).refused;
    try testing.expectEqual(@as(i128, 409), r.status);
    try testing.expectEqualStrings("ERR_MADE", r.code.?);
    try testing.expectEqualStrings(scheduler.Runtime.DST_NOT_EMPTY, r.reason);
    try testing.expectEqual(@as(usize, 0), try h.write(&q));
    try before.same(&d);
}

test "7.1-7: a ping as a `sub` answer — admitted, kernel/taken/<source>/<fact>/<route> stated by its admitting step; the same version again answers 409 ERR_NOT_NEWER, nothing written" {
    var r = try ReadWorld.init();
    defer r.deinit();
    const w = r.w;
    const a = w.a();
    const tx = "chain/proof/tx/cd";
    try follow(w, "chain", tx, "next/heard", "p71");
    const rc = try r.chain.putFact(a, tx, try be8(a, 1), try chainRec(a, tx, &.{.{ "status", S("pending") }}));
    const c = try w.enter(try pingArrival(w, "next/heard", "chain", tx));
    try testing.expect(c == .ready);
    const o = try w.commit(c.ready);
    try testing.expect(o == .committed);
    const tk = (try takenOf(a, w.store(), "chain", tx, "next/heard")).?;
    try testing.expectEqualSlices(u8, try be8(a, 1), tk.version);
    try testing.expectEqualSlices(u8, o.committed.admitted, tk.admitted);
    try testing.expect(try w.store().has(rc));
    const before = Saved.of(&w.mem);
    var p = try w.host().pass(try pingArrival(w, "next/heard", "chain", tx));
    const no = (try checkedOf(a, p)).refused;
    try testing.expectEqual(@as(i128, 409), no.status);
    try testing.expectEqualStrings("ERR_NOT_NEWER", no.code.?);
    try testing.expectEqual(@as(usize, 0), try w.host().write(&p));
    try before.same(&w.mem);
}

test "7.1-8: a refused write (a lost condition, nothing changed) — `enter` again with the same arrival and time gives the same step, and that step is the one written" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    var p = try w.host().pass(try w.arrival(try signedBy(a, kk().stranger, "/proven", "again", "s78"), 0));
    try testing.expect(p.out == .commit and p.out.commit.step != null);
    const first = try cbor.encode(a, p.step());
    w.mem.condition_lost = true;
    try testing.expectEqual(@as(usize, 1), try w.host().write(&p));
    try testing.expectEqualSlices(u8, first, try cbor.encode(a, p.step()));
    try testing.expectEqualSlices(u8, try admKernel(w.store(), a, try admittedStep(a, w.store())), Value.cidOf(p.step().get("kernel")).?);
}

// ---------------------------------------------------------------- plan-ka-step-context: context()

/// The step-context probe (test/call/context.wasm) as the app `ctx`: request rows `/ask` and `/wake`
/// (role user), `/askc` (anyone, its check `ctx.ctx.see`), the read row `/see`, and next's `/facts`.
fn contextWorld(a: std.mem.Allocator) !*World {
    const wasm = try std.Io.Dir.cwd().readFileAlloc(testing.io, "test/call/context.wasm", a, .limited(1 << 22));
    var rs = std.array_list.Managed(Value).init(a);
    try rs.appendSlice(try startRows(a));
    try rs.append(try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/ask") }, .{ "role", S("user") }, .{ "handler", S("ctx.ctx.ask") } }));
    try rs.append(try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/wake") }, .{ "role", S("user") }, .{ "handler", S("ctx.ctx.wake") } }));
    try rs.append(try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/b/wake") }, .{ "role", S("user") }, .{ "door", S("kernel.brc104") }, .{ "handler", S("ctx.ctx.wake") } }));
    try rs.append(try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/askc") }, .{ "role", S("anyone") }, .{ "checks", try strs(a, &.{"ctx.ctx.see"}) }, .{ "handler", S("ctx.ctx.ask") } }));
    try rs.append(try row(a, &.{ .{ "kind", S("read") }, .{ "path", S("/see") }, .{ "role", S("anyone") }, .{ "handler", S("ctx.ctx.see") } }));
    try rs.append(try row(a, &.{ .{ "kind", S("read") }, .{ "path", S("/facts") }, .{ "role", S("anyone") }, .{ "handler", S("next.main.srcevents") } }));
    return World.initExtra(testing.allocator, rs.items, true, &.{}, null, .{ .handle = "ctxi", .wasms = &.{.{ .name = "ctx", .bytes = wasm }} });
}

/// `self` as `context()` answers it: the instance's `kernel/handle` and `kernel/identity`.
fn expectSelf(w: *World, self: Value) !void {
    const a = w.a();
    const me = (try scheduler.Runtime.selfOf(a, w.store(), null)).?;
    try testing.expectEqual(@as(usize, 2), self.map.len);
    try testing.expectEqualStrings(me.handle, Value.str(self.get("handle")).?);
    try testing.expectEqualStrings("ctxi", Value.str(self.get("handle")).?);
    try testing.expectEqualSlices(u8, me.identity, Value.bytesOf(self.get("identity")).?);
    try testing.expectEqualSlices(u8, &kk().instance.public, Value.bytesOf(self.get("identity")).?);
}

/// A step's own `context()`: {thread, class, method, arrival, fields?, self} — the thread `t`, the
/// routing, the input's arrival kind and fields as handed (`in`), and the instance.
fn expectStepContext(w: *World, ctx: Value, in: Value, t: []const u8) !void {
    const a = w.a();
    try testing.expectEqualSlices(u8, t, Value.cidOf(ctx.get("thread")).?);
    try testing.expectEqualStrings(Value.str(in.get("class")).?, Value.str(ctx.get("class")).?);
    try testing.expectEqualStrings(Value.str(in.get("method")).?, Value.str(ctx.get("method")).?);
    const arr = ctx.get("arrival").?;
    try testing.expectEqual(@as(usize, 1), arr.map.len);
    const kind = arr.map[0].key;
    try testing.expect(!std.mem.eql(u8, kind, "at"));
    try testing.expectEqualSlices(u8, try cbor.encode(a, arr.map[0].value), try cbor.encode(a, in.get("arrival").?.get(kind).?));
    if (in.get("fields")) |f| {
        try testing.expectEqualSlices(u8, Value.bytesOf(f).?, Value.bytesOf(ctx.get("fields")).?);
    } else try testing.expect(ctx.get("fields") == null);
    try testing.expectEqual(@as(usize, 5 + @as(usize, if (ctx.get("fields") != null) 1 else 0)), ctx.map.len);
    try expectSelf(w, ctx.get("self").?);
}

test "plan-ka-step-context (N2): context() in a step answers its thread, its routing, its input and fields as handed, and the instance — a request step (`ask`), a launched thread's (`kid`), a woken step (`woke`); an in-VM callee's answers {thread, self}" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const w = try contextWorld(arena.allocator());
    defer w.deinit();
    const a = w.a();
    // `ask`: a request thread's first handler step, and its callee `peek`.
    const c = try w.arriveEv(try reqIn(a, try signedBy(a, kk().stranger, "/ask", "hi", "cx1"), 0, cbor.int(AT_1MS)));
    try testing.expectEqualStrings("finished", c.state);
    const r = try bodyOf(a, c.answer);
    const hs = (try stepsOf(w.store(), a, c.thread.?))[1];
    try testing.expectEqualSlices(u8, c.thread.?, Value.cidOf(hs.get("thread")).?);
    try expectStepContext(w, r.get("context").?, r.get("input").?, c.thread.?);
    try testing.expectEqualStrings("ask", Value.str(r.get("context").?.get("class")).?);
    try testing.expectEqualStrings("start", Value.str(r.get("context").?.get("method")).?);
    try testing.expectEqualStrings("/ask", Value.str(r.get("context").?.get("arrival").?.get("request").?.get("path")).?);
    const callee = r.get("callee").?.get("context").?;
    try testing.expectEqual(@as(usize, 2), callee.map.len);
    try testing.expectEqualSlices(u8, c.thread.?, Value.cidOf(callee.get("thread")).?);
    try expectSelf(w, callee.get("self").?);

    // `wake` launches `kid` and waits; `woke` runs on kid's outcome.
    const k = try w.arriveEv(try reqIn(a, try signedBy(a, kk().stranger, "/wake", "", "cx2"), 0, cbor.int(AT_1MS)));
    try testing.expectEqualStrings("finished", k.state);
    const wr = try bodyOf(a, k.answer);
    const win = wr.get("input").?;
    try expectStepContext(w, wr.get("context").?, win, k.thread.?);
    try testing.expectEqualStrings("woke", Value.str(wr.get("context").?.get("method")).?);
    try testing.expect(wr.get("context").?.get("arrival").?.get("continuation") != null);
    // kid's report, its done value, is woke's one outcome.
    const kr = win.get("arrival").?.get("continuation").?.get("outcomes").?.array[0].get("value").?;
    const kid = Value.cidOf((try stepsOf(w.store(), a, k.thread.?))[1].get("end").?.get("continue").?.get("wait").?.array[0]).?;
    try expectStepContext(w, kr.get("context").?, kr.get("input").?, kid);
    try testing.expectEqualStrings("kid", Value.str(kr.get("context").?.get("class")).?);
    try testing.expect(kr.get("context").?.get("arrival").?.get("launched") != null);
}

test "plan-ka-step-context (N3, the context): context() in a check and in a read answers {self} — no step runs, no thread" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const w = try contextWorld(arena.allocator());
    defer w.deinit();
    const a = w.a();
    // The check passes its report on; the handler is handed it as passed[0].
    const c = try w.arriveEv(try reqIn(a, try plain(a, "/askc", "c"), 0, cbor.int(AT_1MS)));
    try testing.expectEqualStrings("finished", c.state);
    const ck = (try bodyOf(a, c.answer)).get("input").?.get("arrival").?.get("request").?.get("passed").?.array[0];
    const cc = ck.get("context").?;
    try testing.expectEqual(@as(usize, 1), cc.map.len);
    try expectSelf(w, cc.get("self").?);
    try testing.expect(ck.get("input").?.get("check").?.bool);
    // The read row: its report is its answer.
    const rd = try w.enter(try reqIn(a, try plain(a, "/see", ""), 0, cbor.int(AT_1MS)));
    try testing.expect(rd == .read);
    try testing.expectEqual(@as(i128, 200), rd.read.answer.status);
    const rr = try cbor.decode(a, rd.read.answer.body);
    const rc = rr.get("context").?;
    try testing.expectEqual(@as(usize, 1), rc.map.len);
    try expectSelf(w, rc.get("self").?);
    try testing.expect(rr.get("input").?.get("read").?.bool);
}

/// What a handler is handed (plan-ka-step-context N1): its routing, its input and its variables —
/// {kind: "step", class, method, fields?, arrival: {<one kind>}}; no `self`, no time.
fn expectStepInput(in: Value, class: []const u8, method: []const u8) !void {
    for (in.map) |e| {
        const known = for ([_][]const u8{ "kind", "class", "method", "fields", "arrival" }) |k| {
            if (std.mem.eql(u8, e.key, k)) break true;
        } else false;
        if (!known) std.debug.print("a step's input holds {s}\n", .{e.key});
        try testing.expect(known);
    }
    try testing.expectEqualStrings("step", Value.str(in.get("kind")).?);
    try testing.expectEqualStrings(class, Value.str(in.get("class")).?);
    try testing.expectEqualStrings(method, Value.str(in.get("method")).?);
    const arr = in.get("arrival").?;
    try testing.expectEqual(@as(usize, 1), arr.map.len);
    try testing.expect(arr.get("at") == null);
}

test "plan-ka-step-context (N1): a handler is handed its routing, its input and its variables only — `ask`'s, `kid`'s and `woke`'s inputs hold kind, class, method, fields? and one arrival; no `self`, no `at`" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const w = try contextWorld(arena.allocator());
    defer w.deinit();
    const a = w.a();
    const c = try w.arriveEv(try reqIn(a, try signedBy(a, kk().stranger, "/ask", "hi", "cn1"), 0, cbor.int(AT_1MS)));
    const r = try bodyOf(a, c.answer);
    try expectStepInput(r.get("input").?, "ask", "start");
    try testing.expect(r.get("input").?.get("fields") == null); // a thread's first step: none
    try testing.expect(r.get("input").?.get("arrival").?.get("request") != null);
    // The callee is handed its call: no `self`, no `now`.
    const ci = r.get("callee").?.get("input").?;
    try testing.expectEqualStrings("call", Value.str(ci.get("kind")).?);
    try testing.expect(ci.get("self") == null and ci.get("now") == null);
    const k = try w.arriveEv(try reqIn(a, try signedBy(a, kk().stranger, "/wake", "", "cn2"), 0, cbor.int(AT_1MS)));
    const wr = try bodyOf(a, k.answer);
    try expectStepInput(wr.get("input").?, "wake", "woke");
    try testing.expect(wr.get("input").?.get("arrival").?.get("continuation") != null);
    const kr = wr.get("input").?.get("arrival").?.get("continuation").?.get("outcomes").?.array[0].get("value").?;
    try expectStepInput(kr.get("input").?, "kid", "start");
    try testing.expect(kr.get("input").?.get("arrival").?.get("launched") != null);
}

test "plan-ka-step-context (N3, the input): a check's and a read's input hold no `now` and no `self`" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const w = try contextWorld(arena.allocator());
    defer w.deinit();
    const a = w.a();
    const c = try w.arriveEv(try reqIn(a, try plain(a, "/askc", "c3"), 0, cbor.int(AT_1MS)));
    const ck = (try bodyOf(a, c.answer)).get("input").?.get("arrival").?.get("request").?.get("passed").?.array[0];
    const ci = ck.get("input").?;
    try testing.expectEqualStrings("call", Value.str(ci.get("kind")).?);
    try testing.expect(ci.get("now") == null and ci.get("self") == null);
    try testing.expect(ci.get("routes") != null);
    const rd = try w.enter(try reqIn(a, try plain(a, "/see", ""), 0, cbor.int(AT_1MS)));
    try testing.expect(rd == .read);
    const ri = (try cbor.decode(a, rd.read.answer.body)).get("input").?;
    try testing.expect(ri.get("now") == null and ri.get("self") == null);
}

test "plan-ka-step-context (N4): the time is read from the clock — a step's reading is at least its settled `at` and at most `at` plus its fuel (1 ns a unit); a check's and a read's at least the call's time; nothing in an input holds a time" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const w = try contextWorld(arena.allocator());
    defer w.deinit();
    const a = w.a();
    const c = try w.arriveEv(try reqIn(a, try signedBy(a, kk().stranger, "/ask", "t", "cn4"), 0, cbor.int(AT_1MS)));
    const r = try bodyOf(a, c.answer);
    const hs = (try stepsOf(w.store(), a, c.thread.?))[1];
    const at_ns = Value.intOf(hs.get("at")).? * 1_000_000;
    const fuel = Value.intOf(hs.get("fuel")).?;
    const now = Value.intOf(r.get("now")).?;
    try testing.expectEqual(@as(i128, AT_1MS), at_ns);
    try testing.expect(now >= at_ns and now <= at_ns + fuel);
    const ck = (try w.arriveEv(try reqIn(a, try plain(a, "/askc", "t4"), 0, cbor.int(AT_1MS))));
    const cr = (try bodyOf(a, ck.answer)).get("input").?.get("arrival").?.get("request").?.get("passed").?.array[0];
    try testing.expect(Value.intOf(cr.get("now")).? >= AT_1MS);
    const rd = try w.enter(try reqIn(a, try plain(a, "/see", ""), 0, cbor.int(AT_1MS)));
    try testing.expect(Value.intOf((try cbor.decode(a, rd.read.answer.body)).get("now")).? >= AT_1MS);
}

test "plan-ka-step-context (N6): a brc104 request to a handler that waits — its answer is signed at the thread's ending step, which reads the request and the door from the thread's first step" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const w = try contextWorld(arena.allocator());
    defer w.deinit();
    const a = w.a();
    const sid = try w.sid(kk().admin, "n6");
    const b = try w.arrive(try brc104By(a, kk().admin, "/b/wake", sid, true));
    try testing.expectEqualStrings("finished", b.state);
    const us = try stepsOf(w.store(), a, b.thread.?);
    try testing.expectEqual(@as(usize, 3), us.len);
    try testing.expect(us[0].get("door") != null);
    for (us[1..]) |u| try testing.expect(u.get("door") == null and u.get("request") == null);
    try testing.expect(us[1].get("client") == null);
    const end = try appStepAt(w, Value.intOf(us[2].get("tick")).?);
    try testing.expectEqual(@as(i128, 200), Value.intOf(end.get("client").?.get("status")).?);
    try testing.expect(end.get("client").?.get("signature") != null);
}

// ---------------------------------------------------------------- request types by hash

fn bootTyped(a: std.mem.Allocator, run: *runner.Runner, d: *Mem) !void {
    var src = bt.Mem.init(a);
    const app = br.AppFiles{ .entry = "../typed", .files = try bt.walkDir(a, &src, "test/call/typed", true) };
    var img = try bt.image(a, &src, "{\"install\": [\"../typed\"]}");
    _ = try booted(try bootInto(a, run, d, &src, try bootArgs(a, img.items(), &.{app})));
}

/// A type module of the fixture app `typed` (bin/<name>.wasm): its raw CID.
fn typedModule(a: std.mem.Allocator, name: []const u8) ![]const u8 {
    const bytes = try std.Io.Dir.cwd().readFileAlloc(testing.io, try std.fmt.allocPrint(a, "test/call/typed/bin/{s}.wasm", .{name}), a, .unlimited);
    return cidm.ofRaw(a, bytes);
}

/// The fixture's row for `path`, as its manifest names it.
fn typedRowType(a: std.mem.Allocator, path: []const u8) ![]const u8 {
    const text = try std.Io.Dir.cwd().readFileAlloc(testing.io, "test/call/typed/etc/app.json", a, .unlimited);
    const j = try std.json.parseFromSliceLeaky(std.json.Value, a, text, .{});
    for (j.object.get("routes").?.array.items) |r| if (std.mem.eql(u8, r.object.get("path").?.string, path)) return r.object.get("type").?.string;
    return error.NotFound;
}

fn hasHex(a: std.mem.Allocator, xs: Value, c: []const u8) bool {
    _ = a;
    for (xs.array) |x| if (std.mem.eql(u8, Value.cidOf(x) orelse "", c)) return true;
    return false;
}

test "request types by hash: the fixture's manifest names each type by the CID of its module file (the BRC-33 type is the SDK's), and install puts each as a raw block the app record names" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    for ([_][2][]const u8{ .{ "/typed/split", "split" }, .{ "/typed/brc33", "brc33" } }) |x| {
        try testing.expectEqualStrings(try cidm.format(a, try typedModule(a, x[1])), try typedRowType(a, x[0]));
    }
    const run = try Kern.fresh();
    var d = Mem.init(testing.allocator);
    defer d.deinit();
    try bootTyped(a, run, &d);
    var k = try Kern.over(run, a, &d, .{ .ctx = &d }, false);
    defer k.close();
    const rec = (try @import("on.zig").appRecord(a, k.store(), "typed")).?;
    const ts = rec.get("types").?;
    try testing.expectEqual(@as(usize, 2), ts.array.len);
    for ([_][]const u8{ "split", "brc33" }, ts.array) |n, l| {
        const m = try typedModule(a, n);
        try testing.expectEqualSlices(u8, m, Value.cidOf(l).?);
        try testing.expect(try k.store().has(m));
    }
}

test "request types by hash: a typed row end to end — map, hydrate, the stored form, door.type; the check and the handler handed the object and ids; the handler's stateId of a handed id; a typed fact stated and read back hydrated with the kernel part's `types`; the admitting step read by an app hydrated" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    const run = try Kern.fresh();
    var d = Mem.init(testing.allocator);
    defer d.deinit();
    try bootTyped(a, run, &d);
    var k = try Kern.over(run, a, &d, .{ .ctx = &d }, false);
    defer k.close();
    const split = try typedModule(a, "split");
    const sent = "a,bb,c";
    const c = try k.enter(try reqIn(a, try plain(a, "/typed/split", sent), 0, try stamp(a, 1)));
    const o = try commitDue(k.host(), c.ready);
    try testing.expectEqualStrings("finished", o.committed.state);
    const b = try bodyOf(a, o.committed.answer);
    const part = (try cbor.block(a, S("a"))).cid;
    // The stored request: the body is the type's stored form ({parts: [<link>]}), its blocks held.
    const rq = (try k.store().get(a, try admRequest(k.store(), a, o.committed.admitted))).?;
    const stored = rq.get("payload").?.get("body").?;
    try testing.expectEqual(@as(usize, 3), stored.get("parts").?.array.len);
    try testing.expectEqualSlices(u8, part, Value.cidOf(stored.get("parts").?.array[0]).?);
    try testing.expect(try k.store().has(part));
    // The door names the type and lists its blocks; no `received` (format 38: the stored record,
    // door-built and body-mapped, is the request — its hash the thread's).
    const door = try admDoor(k.store(), a, o.committed.admitted);
    try testing.expectEqualSlices(u8, split, Value.cidOf(door.get("type")).?);
    try testing.expect(hasHex(a, door.get("blocks").?, part));
    try testing.expect(door.get("received") == null);
    // The handler: the object and its ids; the check before it was handed the same.
    const obj = b.get("object").?;
    try testing.expectEqualStrings("bb", Value.str(obj.get("parts").?.array[1]).?);
    try testing.expectEqual(@as(usize, 3), b.get("ids").?.array.len);
    try testing.expectEqualSlices(u8, part, Value.cidOf(b.get("ids").?.array[0]).?);
    try testing.expectEqual(@as(i128, 3), Value.intOf(b.get("seen").?.get("ids")).?);
    try testing.expectEqualSlices(u8, try cbor.encode(a, obj), try cbor.encode(a, b.get("seen").?.get("object").?));
    // stateId of a handed id: `typed/part` names the part's block.
    const pr = try program.eventsValue(a, k.store(), .{ .name = "typed/part" });
    try testing.expectEqualSlices(u8, part, Value.cidOf(pr.array[0].get("id")).?);
    // The typed fact: stated as its stored form, read back (in the step) as the object with its ids.
    try testing.expectEqualStrings("y", Value.str(b.get("note").?.get("parts").?.array[1]).?);
    try testing.expectEqual(@as(usize, 2), b.get("note_ids").?.array.len);
    const nr = try program.eventsValue(a, k.store(), .{ .name = "typed/note" });
    const note = nr.array[0];
    try testing.expectEqualSlices(u8, Value.cidOf(b.get("note_id")).?, Value.cidOf(note.get("id")).?);
    try testing.expect(note.get("record").?.get("parts").?.array[0] == .cid);
    // The handler's step's kernel part: types [{i, type}] at the note's place.
    const hs = try lastOf(k.store(), a, o.committed.thread.?);
    const ts = hs.get("types").?.array;
    try testing.expectEqual(@as(usize, 1), ts.len);
    try testing.expectEqual(Value.intOf(note.get("version").?.get("i")).?, Value.intOf(ts[0].get("i")).?);
    try testing.expectEqualSlices(u8, split, Value.cidOf(ts[0].get("type")).?);
    // An app reading the facts later (a check's or a step's `facts`): the note hydrated.
    const hyd = scheduler.Runtime.Hyd{ .runner = run };
    const later = try scheduler.Runtime.viewRows(a, k.store(), hyd, nr);
    try testing.expectEqualStrings("x", Value.str(later.array[0].get("record").?.get("parts").?.array[0]).?);
    try testing.expectEqual(@as(usize, 2), later.array[0].get("ids").?.array.len);
    // The admitting step as an app reads it (the handler's walk, and a read later): the object.
    try testing.expectEqualSlices(u8, try cbor.encode(a, obj), try cbor.encode(a, b.get("walked").?));
    try testing.expectEqual(@as(usize, 3), b.get("walked_ids").?.array.len);
    const adm = try settledOf(k.store(), a, o.committed.admitted);
    const sv = try scheduler.Runtime.factView(a, k.store(), hyd, 0, try admittedFactId(a, k.store(), Value.intOf(adm.get("tick")).?));
    try testing.expectEqualStrings("a", Value.str(sv.get("arrival").?.get("request").?.get("body").?.get("parts").?.array[0]).?);
    // With no runner a typed body is not read: the type's fault.
    try testing.expectError(error.TypeFault, scheduler.Runtime.factView(a, k.store(), null, 0, try admittedFactId(a, k.store(), Value.intOf(adm.get("tick")).?)));
}

test "request types by hash: a TYPED fact's firing is handed the type's object — an `on` subscriber of `typed/note` (the type `split`) gets the hydrated record, not the stored form; its thread's opening read by an app the same" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    const run = try Kern.fresh();
    var d = Mem.init(testing.allocator);
    defer d.deinit();
    try bootTyped(a, run, &d);
    var k = try Kern.over(run, a, &d, .{ .ctx = &d }, false);
    defer k.close();
    // The first take subscribes `heard` to typed/note; the second states a note that lands after it.
    for ([_][]const u8{ "a,bb,c", "d,e" }, 0..) |body, n| {
        const c = try k.enter(try reqIn(a, try plain(a, "/typed/split", body), 0, try stamp(a, @intCast(n + 1))));
        try testing.expectEqualStrings("finished", (try commitDue(k.host(), c.ready)).committed.state);
    }
    try runDue(k.host(), 0);
    const heard = try program.eventsValue(a, k.store(), .{ .name = "typed/heard" });
    try testing.expect(heard.array.len >= 1);
    const notes = try program.eventsValue(a, k.store(), .{ .name = "typed/note" });
    for (heard.array) |h| {
        const rec = h.get("record").?.get("record").?;
        // The object (split's: its parts as text), not the stored form (its parts as links).
        try testing.expectEqualStrings("x", Value.str(rec.get("parts").?.array[0]).?);
        try testing.expectEqualStrings("y", Value.str(rec.get("parts").?.array[1]).?);
        // Its id the note's stored form's.
        const id = Value.cidOf(h.get("record").?.get("id")).?;
        var found = false;
        for (notes.array) |x| found = found or std.mem.eql(u8, id, Value.cidOf(x.get("id")).?);
        try testing.expect(found);
    }
    // The heard thread's opening read by an app (a marker at a place > 0): the firing's record the
    // object, with ids.
    const hyd = scheduler.Runtime.Hyd{ .runner = run };
    var opened = false;
    for (try k.store().events(a, .{ .name = logm.THREAD_FACTS, .prefix = true })) |r| {
        if (r.version.i == 0) continue;
        const v = try scheduler.Runtime.factView(a, k.store(), hyd, r.version.i, r.record);
        const f = (v.get("arrival") orelse continue).get("firing") orelse continue;
        if (!std.mem.eql(u8, Value.str(f.get("name")) orelse "", "typed/note")) continue;
        try testing.expectEqualStrings("y", Value.str(f.get("record").?.get("parts").?.array[1]).?);
        try testing.expectEqual(@as(usize, 2), f.get("ids").?.array.len);
        opened = true;
    }
    try testing.expect(opened);
}

/// The `kernel/step` row's id at `tick`.
fn admittedFactId(a: std.mem.Allocator, s: Store, tick: i128) ![]const u8 {
    const sr = try program.eventsValue(a, s, .{ .name = logm.STEP_FACT, .after = .{ .tick = @intCast(tick), .i = -1 }, .limit = 1 });
    return Value.cidOf(sr.array[0].get("id")).?;
}

test "request types by hash: the type's own refusal from map is answered as given; a check's refusal after it; nothing written" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    const run = try Kern.fresh();
    var d = Mem.init(testing.allocator);
    defer d.deinit();
    try bootTyped(a, run, &d);
    var k = try Kern.over(run, a, &d, .{ .ctx = &d }, false);
    defer k.close();
    const before = (try k.store().latestStep(a)).?.cid;
    const e = try k.enter(try reqIn(a, try plain(a, "/typed/split", ""), 0, try stamp(a, 1)));
    try testing.expect(e == .refused);
    try testing.expectEqual(@as(i128, 400), e.refused.status);
    try testing.expectEqualStrings("ERR_EMPTY", e.refused.code.?);
    try testing.expectEqualStrings("split: an empty body has no parts", e.refused.reason);
    const no = try k.enter(try reqIn(a, try plain(a, "/typed/split", "a,no"), 0, try stamp(a, 2)));
    try testing.expectEqual(@as(i128, 403), no.refused.status);
    try testing.expectEqualStrings("ERR_NO", no.refused.code.?);
    try testing.expectEqualSlices(u8, before, (try k.store().latestStep(a)).?.cid);
}

test "check response, through the SDK: a check's .refuse is the SDK's standard error, byte for byte the kernel's own (Refusal.response) — JSON.stringify's escaping, with and without a code; a check's .response answered as given; nothing written" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    const run = try Kern.fresh();
    var d = Mem.init(testing.allocator);
    defer d.deinit();
    try bootTyped(a, run, &d);
    var k = try Kern.over(run, a, &d, .{ .ctx = &d }, false);
    defer k.close();
    const before = (try k.store().latestStep(a)).?.cid;
    const reason = "no \"row\"\\\n\x01\x1fé\xff end";
    for ([_]?[]const u8{ "ERR_\"Q\"", null }, 0..) |code, i| {
        var rec = try plain(a, "/typed/standard", reason);
        if (code) |c| rec = try withHeaders(a, rec, &.{.{ "x-code", c }});
        const p = try k.host().pass(try reqIn(a, rec, 0, try stamp(a, @intCast(i + 1))));
        try testing.expect(p.out == .response);
        const want = try (scheduler.Refusal{ .status = 422, .code = code, .reason = reason }).response(a);
        try testing.expectEqualStrings(want.body, p.out.response.body);
        try testing.expectEqualSlices(u8, try cbor.encode(a, try want.value(a)), try cbor.encode(a, try p.out.response.value(a)));
    }
    const own = try k.host().pass(try reqIn(a, try plain(a, "/typed/own", "x"), 0, try stamp(a, 3)));
    try testing.expect(own.out == .response);
    try testing.expectEqual(@as(i128, 200), own.out.response.status);
    try testing.expectEqualStrings("application/json", own.out.response.type.?);
    try testing.expectEqualStrings("1", Value.str(own.out.response.headers.?.get("x-check")).?);
    try testing.expectEqualStrings("{\"outputs\":[]}", own.out.response.body);
    try testing.expectEqualSlices(u8, before, (try k.store().latestStep(a)).?.cid);
}

test "request types by hash: the BRC-33 type (the SDK's) on a row — a JSON send and a BRC-231 send stored and handed back exactly; its refusals the messagebox's" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    const run = try Kern.fresh();
    var d = Mem.init(testing.allocator);
    defer d.deinit();
    try bootTyped(a, run, &d);
    var k = try Kern.over(run, a, &d, .{ .ctx = &d }, false);
    defer k.close();
    const json_send = " {\"message\": {\"recipient\":\"02aa\", \"messageBox\":\"inbox\", \"body\":\"{\\\"z\\\": 1, \\\"a\\\": 2}\"}}";
    const o = try commitDue(k.host(), (try k.enter(try reqIn(a, try plain(a, "/typed/brc33", json_send), 0, try stamp(a, 1)))).ready);
    try testing.expectEqualStrings("finished", o.committed.state);
    const b = try bodyOf(a, o.committed.answer);
    const m = b.get("object").?.get("message").?.get("body").?;
    try testing.expectEqual(@as(i128, 1), Value.intOf(m.get("z")).?);
    try testing.expectEqual(@as(usize, 1), b.get("ids").?.array.len);
    try testing.expectEqualSlices(u8, (try cbor.block(a, m)).cid, Value.cidOf(b.get("ids").?.array[0]).?);
    // The request as sent comes back from its stored form: re-admitting the same bytes is the same
    // request (its thread followed, nothing new).
    const again = try k.enter(try reqIn(a, try plain(a, "/typed/brc33", json_send), 0, try stamp(a, 2)));
    try testing.expect(again == .thread);
    // dag-cbor (BRC-231).
    var inner = cbor.MapBuilder.init(a);
    try inner.put("text", S("hi"));
    var msg = cbor.MapBuilder.init(a);
    try msg.put("messageBox", S("inbox"));
    try msg.put("body", .{ .bytes = try cbor.encode(a, inner.value()) });
    var top = cbor.MapBuilder.init(a);
    try top.put("message", msg.value());
    const cb = try cbor.encode(a, top.value());
    const oc = try commitDue(k.host(), (try k.enter(try reqIn(a, try withHeaders(a, try plain(a, "/typed/brc33", cb), &.{.{ "content-type", "application/cbor" }}), 0, try stamp(a, 3)))).ready);
    try testing.expectEqualStrings("finished", oc.committed.state);
    try testing.expectEqualStrings("hi", Value.str((try bodyOf(a, oc.committed.answer)).get("object").?.get("message").?.get("body").?.get("text")).?);
    // Refusals.
    const r1 = try k.enter(try reqIn(a, try plain(a, "/typed/brc33", "{\"payload\":1}"), 0, try stamp(a, 4)));
    try testing.expectEqualStrings("ERR_MESSAGE_REQUIRED", r1.refused.code.?);
    const r2 = try k.enter(try reqIn(a, try plain(a, "/typed/brc33", "{\"message\":{\"body\":\"a\",\"body\":\"b\"}}"), 0, try stamp(a, 5)));
    try testing.expectEqualStrings("ERR_BAD_BODY", r2.refused.code.?);
    try testing.expectEqualStrings("The body is not dag-cbor or JSON.", r2.refused.reason);
}

test "request types by hash: a row that names no type is as before — its body bytes as sent, no `ids`, no door type, the step's kernel part no `types`" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    const run = try Kern.fresh();
    var d = Mem.init(testing.allocator);
    defer d.deinit();
    try bootTyped(a, run, &d);
    var k = try Kern.over(run, a, &d, .{ .ctx = &d }, false);
    defer k.close();
    const o = try commitDue(k.host(), (try k.enter(try reqIn(a, try plain(a, "/typed/plain", "raw,bytes"), 0, try stamp(a, 1)))).ready);
    try testing.expectEqualStrings("finished", o.committed.state);
    const b = try bodyOf(a, o.committed.answer);
    try testing.expectEqualStrings("raw,bytes", Value.bytesOf(b.get("body")).?);
    try testing.expectEqual(@as(i128, 0), Value.intOf(b.get("ids")).?);
    const rq = (try k.store().get(a, try admRequest(k.store(), a, o.committed.admitted))).?;
    try testing.expectEqualStrings("raw,bytes", Value.bytesOf(rq.get("payload").?.get("body")).?);
    const door = try admDoor(k.store(), a, o.committed.admitted);
    try testing.expect(door.get("type") == null and door.get("received") == null);
    try testing.expect((try lastOf(k.store(), a, o.committed.thread.?)).get("types") == null);
}

test "doors: an app's door (typed.keep) keeps one named header — the check and the handler see it, another header is gone; the stored record is the one the door built (its hash the thread's: the same request with other headers is the same thread); no sender, nothing of the door written" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    const run = try Kern.fresh();
    var d = Mem.init(testing.allocator);
    defer d.deinit();
    try bootTyped(a, run, &d);
    var k = try Kern.over(run, a, &d, .{ .ctx = &d }, false);
    defer k.close();
    const hs = [_][2][]const u8{ .{ "x-keep", "kept" }, .{ "x-drop", "dropped" }, .{ "cookie", "c=1" } };
    const rec = try withHeaders(a, try plain(a, "/typed/kept", "b"), &hs);
    const o = try commitDue(k.host(), (try k.enter(try reqIn(a, rec, 0, try stamp(a, 1)))).ready);
    try testing.expectEqualStrings("finished", o.committed.state);
    const b = try bodyOf(a, o.committed.answer);
    // The handler and the check (its pass) saw the kept header only.
    try expectHeaders(b.get("headers"), &.{.{ "x-keep", "kept" }});
    try expectHeaders(b.get("seen"), &.{.{ "x-keep", "kept" }});
    // Stored: the request the door built.
    const want = try withHeaders(a, try plain(a, "/typed/kept", "b"), &.{.{ "x-keep", "kept" }});
    try testing.expectEqualSlices(u8, try cbor.cidOfValue(a, want), try admRequest(k.store(), a, o.committed.admitted));
    const door = try admDoor(k.store(), a, o.committed.admitted);
    try testing.expect(door.get("principal") == null and door.get("unique") == null and door.get("scheme") == null);
    // The same request with other dropped headers: the same stored record, the same thread.
    const again = try k.enter(try reqIn(a, try withHeaders(a, try plain(a, "/typed/kept", "b"), &.{ .{ "x-keep", "kept" }, .{ "x-drop", "other" } }), 0, try stamp(a, 2)));
    try testing.expect(again == .thread);
    try testing.expectEqualSlices(u8, o.committed.thread.?, again.thread);
}

test "doors: a page file's read through the default door — the request's if-none-match reaches the read (304), none: 200 with its etag" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    const run = try Kern.fresh();
    var d = Mem.init(testing.allocator);
    defer d.deinit();
    try bootTyped(a, run, &d);
    var k = try Kern.over(run, a, &d, .{ .ctx = &d }, false);
    defer k.close();
    const fresh = try k.enter(try reqIn(a, try withHeaders(a, try plain(a, "/typed/page", ""), &.{ .{ "if-none-match", "\"v1\"" }, .{ "user-agent", "b" } }), 0, try stamp(a, 1)));
    try testing.expect(fresh == .read);
    try testing.expectEqual(@as(i128, 304), fresh.read.answer.status);
    const full = try k.enter(try reqIn(a, try plain(a, "/typed/page", ""), 0, try stamp(a, 2)));
    try testing.expect(full == .read);
    try testing.expectEqual(@as(i128, 200), full.read.answer.status);
    try testing.expectEqualStrings("<p>page</p>", full.read.answer.body);
}

// ---------------------------------------------------------------- a step's request (`request`)
//
// A step hands a request to a route of its own instance, built as stored (no door, no type map, no
// sender): its thread is the call's own (an opening with the step as its `cause`, as a launch's);
// its first step, by its own due call, admits it (`kernel.commit`: the row, the role with no
// sender, the body read back by the row's type, the checks); its handler runs next; the step that
// made it waits on it and is woken with the outcome — the handler's done value, or the answer that
// turned it away, recorded as the thread's end.

/// The rows of the step-request tests: the chain stage's (sub installed, the BEEF type held) and the
/// callers and targets.
fn askRows(a: std.mem.Allocator) ![]const Value {
    var rs = std.array_list.Managed(Value).init(a);
    try rs.appendSlice(try submitRows(a));
    const pass = try strs(a, &.{"next.main.pass"});
    for ([_][]const u8{ "/ask", "/ask-nowait", "/ask-incall", "/ask-fail" }) |p|
        try rs.append(try row(a, &.{ .{ "kind", S("request") }, .{ "path", S(p) }, .{ "role", S("anyone") }, .{ "checks", pass }, .{ "handler", S("next.main.ask") } }));
    for ([_][]const u8{ "/asktyped", "/asktyped-rejected", "/asktyped-subject" }) |p|
        try rs.append(try row(a, &.{ .{ "kind", S("request") }, .{ "path", S(p) }, .{ "role", S("anyone") }, .{ "type", S(try beefType(a)) }, .{ "checks", try strs(a, &.{ "sub.beef", "next.main.pass" }) }, .{ "handler", S("next.main.ask") } }));
    try rs.append(try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/submitrejected") }, .{ "role", S("anyone") }, .{ "type", S(try beefType(a)) }, .{ "checks", try strs(a, &.{ "sub.beef", "next.main.reject" }) }, .{ "handler", S("next.main.handle") } }));
    try rs.append(try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/answered") }, .{ "role", S("anyone") }, .{ "checks", try strs(a, &.{"next.main.answers"}) }, .{ "handler", S("next.main.handle") } }));
    try rs.append(try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/checkfails") }, .{ "role", S("anyone") }, .{ "checks", try strs(a, &.{"next.main.nofn"}) }, .{ "handler", S("next.main.handle") } }));
    try rs.append(try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/askcheck") }, .{ "role", S("anyone") }, .{ "checks", try strs(a, &.{"next.main.askin"}) }, .{ "handler", S("next.main.handle") } }));
    try rs.append(try row(a, &.{ .{ "kind", S("read") }, .{ "path", S("/askread") }, .{ "role", S("anyone") }, .{ "handler", S("next.main.askin") } }));
    try rs.append(try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/askdoor") }, .{ "role", S("anyone") }, .{ "door", S("next.main.askin") }, .{ "checks", try strs(a, &.{"next.main.pass"}) }, .{ "handler", S("next.main.handle") } }));
    // A row whose type is the test program itself: as a type module it makes a request.
    const nw = try std.Io.Dir.cwd().readFileAlloc(testing.io, "test/call/next.wasm", a, .limited(1 << 22));
    try rs.append(try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/asktypemod") }, .{ "role", S("anyone") }, .{ "type", S(try cidm.format(a, try cidm.ofRaw(a, nw))) }, .{ "checks", try strs(a, &.{"next.main.pass"}) }, .{ "handler", S("next.main.handle") } }));
    return rs.items;
}

fn askWorld() !*World {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const aa = arena.allocator();
    var sv = cbor.MapBuilder.init(aa);
    try sv.put("sub", try strs(aa, &.{"chain"}));
    return World.initFull(testing.allocator, try askRows(aa), true, &.{"sub"}, sv.value());
}

/// A caller's body: dag-cbor {requests: [<payload>…]}.
fn asking(a: std.mem.Allocator, ps: []const Value) ![]const u8 {
    var m = cbor.MapBuilder.init(a);
    try m.put("requests", .{ .array = try a.dupe(Value, ps) });
    return cbor.encode(a, m.value());
}

/// A payload with a body that is a value (not bytes).
fn payloadValue(a: std.mem.Allocator, path: []const u8, body: Value) !Value {
    var m = cbor.MapBuilder.init(a);
    try m.put("method", cbor.string("POST"));
    try m.put("path", cbor.string(path));
    try m.put("query", cbor.string(""));
    try m.put("headers", .{ .map = &.{} });
    try m.put("body", body);
    return m.value();
}

/// The caller's answer (`all`): its outcomes.
fn askOutcomes(a: std.mem.Allocator, c: Committed) ![]const Value {
    try testing.expectEqualStrings("finished", c.state);
    const b = try bodyOf(a, c.answer);
    return (b.get("outcomes") orelse {
        std.debug.print("caller answered: {any}\n", .{b});
        return error.TestUnexpectedResult;
    }).array;
}

/// An outcome's value as an answer (status, type, headers, body).
fn outcomeAnswer(o: Value) !scheduler.Answer {
    const v = o.get("value") orelse return error.TestUnexpectedResult;
    return scheduler.Answer.ofValue(v) orelse error.TestUnexpectedResult;
}

/// The thread IDs a `/ask-nowait` caller answered.
fn askedThreads(a: std.mem.Allocator, c: Committed) ![]const []const u8 {
    const b = try bodyOf(a, c.answer);
    const ts = (b.get("threads") orelse {
        std.debug.print("caller answered: {any}\n", .{b});
        return error.TestUnexpectedResult;
    }).array;
    const out = try a.alloc([]const u8, ts.len);
    for (ts, out) |t, *o| o.* = Value.cidOf(t).?;
    return out;
}

/// Every row of `kernel/thread/<t>`, in order (its markers and its own steps).
fn requestThreadRows(a: std.mem.Allocator, s: Store, t: []const u8) ![]storem.EventRow {
    return s.events(a, .{ .name = try logm.threadFactName(a, t) });
}

test "a step's request: its own thread — the opening {kind, program, class, arrival: {request: <the stored record's hash>}, cause: {thread, step?, place}}; the caller launched it and stated its marker; its first step kernel.commit admits it (no principal, the row's checks, `passed`), its handler runs next and is the caller's outcome; the thread's rows the marker then the admitting step; the walk reaches the request by the row after the marker" {
    const w = try askWorld();
    defer w.deinit();
    const a = w.a();
    const p = try payload(a, "/passed", "inside");
    const c = try w.arrive(try plain(a, "/ask-nowait", try asking(a, &.{p})));
    const ts = try askedThreads(a, c);
    try testing.expectEqual(@as(usize, 1), ts.len);
    const t = ts[0];
    // The opening: the request's stored record by its hash, the caller's step as its cause.
    const o = (try w.store().get(a, t)).?;
    var r = cbor.MapBuilder.init(a);
    try r.put("kind", cbor.string("request"));
    try r.put("payload", p);
    const rc = try cbor.cidOfValue(a, r.value());
    try testing.expectEqualSlices(u8, rc, Value.bytesOf(o.get("arrival").?.get("request")).?);
    try testing.expectEqual(@as(usize, 1), o.get("arrival").?.map.len);
    try testing.expectEqualStrings("handle", Value.str(o.get("class")).?);
    try testing.expect(Value.cidOf(o.get("program")) != null);
    const cause = o.get("cause").?;
    try testing.expectEqualSlices(u8, c.thread.?, Value.cidOf(cause.get("thread")).?);
    try testing.expectEqual(@as(i128, 0), Value.intOf(cause.get("place")).?);
    // The caller's first step launched it.
    const caller = (try stepsOf(w.store(), a, c.thread.?));
    const launched = caller[1].get("launched").?.array;
    try testing.expectEqual(@as(usize, 1), launched.len);
    try testing.expectEqualSlices(u8, t, Value.cidOf(launched[0]).?);
    // Its rows: the caller's marker, then its admitting step, then its handler's step.
    const rows = try requestThreadRows(a, w.store(), t);
    try testing.expectEqual(@as(usize, 3), rows.len);
    try testing.expect(rows[0].version.i > 0);
    try testing.expectEqualSlices(u8, t, rows[0].record);
    try testing.expectEqual(@as(i64, 0), rows[1].version.i);
    const adm = try stepView(a, w.store(), rows[1].record);
    try testing.expectEqualStrings("kernel.commit", Value.str(adm.get("method")).?);
    try testing.expectEqualSlices(u8, rc, Value.cidOf(adm.get("arrival").?.get("request")).?);
    try testing.expectEqual(@as(i128, 0), Value.intOf(adm.get("fuel")).?);
    const door = (try w.store().get(a, Value.cidOf(adm.get("door")).?)).?;
    try testing.expect(door.get("principal") == null and door.get("unique") == null);
    try testing.expectEqual(@as(usize, 3), door.get("checks").?.array.len);
    // The handler, handed `passed` as from outside; the thread done with its answer.
    const st = try w.answerOf(t);
    try testing.expectEqualStrings("finished", st.state);
    const hb = try bodyOf(a, st.answer);
    const passed = hb.get("passed").?.array;
    try testing.expectEqualStrings("a", passed[0].string);
    try testing.expectEqualStrings("b", passed[2].string);
    // The walk from the handler's step: its thread's first row is the marker (the opening); the row
    // after it, the admitting step, holds the request as its handler was handed it.
    const hstep = try stepView(a, w.store(), rows[2].record);
    const tick: i64 = @intCast(Value.intOf(hstep.get("tick")).?);
    const first = try creationArrival(a, w.store(), tick);
    try testing.expect(first.get("request") != null);
    try testing.expectEqualSlices(u8, rc, Value.bytesOf(first.get("request").?).?);
    const after = try program.eventsValue(a, w.store(), .{ .name = try logm.threadFactName(a, t), .after = rows[0].version, .limit = 1 });
    const made = try scheduler.Runtime.factView(a, w.store(), null, 0, Value.cidOf(after.array[0].get("id")).?);
    const req = made.get("arrival").?.get("request").?;
    try testing.expectEqualStrings("/passed", Value.str(req.get("path")).?);
    try testing.expectEqualStrings("inside", Value.bytesOf(req.get("body")).?);
    try testing.expect(req.get("sender") == null or req.get("sender").? == .null);
    // Waited on: the caller woken with the handler's done value.
    const d = try w.arrive(try plain(a, "/ask", try asking(a, &.{try payload(a, "/proven", "waited")})));
    const os = try askOutcomes(a, d);
    try testing.expectEqual(@as(usize, 1), os.len);
    const ans = try outcomeAnswer(os[0]);
    try testing.expectEqual(@as(i128, 200), ans.status);
    const ab = try cbor.decode(a, ans.body);
    try testing.expectEqualStrings("/proven", Value.str(ab.get("path")).?);
    try testing.expectEqualStrings("waited", Value.bytesOf(ab.get("body")).?);
}

test "a step's request: two alike in one step are two threads (places 0 and 1), each admitted on its own; the same stored record from outside is a third thread, the outside request's own (requestThread), judged on its own; an in-VM callee of the step makes one as the step does" {
    const w = try askWorld();
    defer w.deinit();
    const a = w.a();
    const p = try payload(a, "/proven", "twice");
    const c = try w.arrive(try plain(a, "/ask-nowait", try asking(a, &.{ p, p })));
    const ts = try askedThreads(a, c);
    try testing.expectEqual(@as(usize, 2), ts.len);
    try testing.expect(!std.mem.eql(u8, ts[0], ts[1]));
    for (ts, 0..) |t, i| {
        const o = (try w.store().get(a, t)).?;
        try testing.expectEqual(@as(i128, @intCast(i)), Value.intOf(o.get("cause").?.get("place")).?);
        try testing.expectEqualStrings("finished", (try w.answerOf(t)).state);
        var n: usize = 0;
        for (try stepRows(w.store(), a, t)) |r| {
            if (std.mem.eql(u8, Value.str((try stepView(a, w.store(), r.record)).get("method")).?, "kernel.commit")) n += 1;
        }
        try testing.expectEqual(@as(usize, 1), n);
    }
    const out = try w.arrive(try plain(a, "/proven", "twice"));
    try testing.expect(!std.mem.eql(u8, out.thread.?, ts[0]) and !std.mem.eql(u8, out.thread.?, ts[1]));
    try testing.expect((try w.store().get(a, out.thread.?)).?.get("cause") == null);
    // The inside admission's kernel part is the outside one's: the same door block, method and
    // arrival (the stored record).
    const inner = try stepView(a, w.store(), (try stepRows(w.store(), a, ts[0]))[0].record);
    const outer = try stepView(a, w.store(), out.admitted);
    try testing.expectEqualSlices(u8, try admDoorLink(w.store(), a, out.admitted), Value.cidOf(inner.get("door")).?);
    try testing.expectEqualStrings(Value.str(outer.get("method")).?, Value.str(inner.get("method")).?);
    try testing.expectEqualSlices(u8, try cbor.encode(a, outer.get("arrival").?), try cbor.encode(a, inner.get("arrival").?));
    // Made by an in-VM callee of the step: as the step's own.
    const both = try w.arrive(try plain(a, "/ask-incall", try asking(a, &.{p})));
    try testing.expectEqual(@as(i128, 200), (try outcomeAnswer((try askOutcomes(a, both))[0])).status);
}

test "a step's request turned away: no row (404), a role with no sender (401), a check's refusal, a check's own response, a check that fails (500) — the admitting step written, the thread done with that answer byte for byte as the outside call answers it, nothing stated; the caller woken with it; its door block when a row was found; the same request from outside judged again" {
    const w = try askWorld();
    defer w.deinit();
    const a = w.a();
    const cases = [_]struct { path: []const u8, status: i128 }{
        .{ .path = "/nowhere", .status = 404 },
        .{ .path = "/user", .status = 401 },
        .{ .path = "/root", .status = 401 },
        .{ .path = "/refused", .status = 418 },
        .{ .path = "/answered", .status = 200 },
        .{ .path = "/checkfails", .status = 500 },
    };
    for (cases, 0..) |k, i| {
        const body = try std.fmt.allocPrint(a, "b{d}", .{i});
        // From outside: refused or answered, nothing written.
        const tip = (try newestStep(a, &w.mem)).?;
        const out = try w.host().pass(try reqIn(a, try plain(a, k.path, body), 0, try stamp(a, @intCast(100 + i))));
        try testing.expect(out.out == .response);
        try testing.expectEqualSlices(u8, tip, (try newestStep(a, &w.mem)).?);
        const want = out.out.response;
        // From a step: the thread ends done with the same answer.
        const c = try w.arrive(try plain(a, "/ask-nowait", try asking(a, &.{try payload(a, k.path, body)})));
        const t = (try askedThreads(a, c))[0];
        const rows = try stepRows(w.store(), a, t);
        try testing.expectEqual(@as(usize, 1), rows.len);
        const adm = try stepView(a, w.store(), rows[0].record);
        try testing.expectEqualStrings("kernel.commit", Value.str(adm.get("method")).?);
        try testing.expectEqualStrings("finished", stateOf(adm));
        try testing.expectEqual(@as(usize, 0), ownStated(adm).len);
        const got = scheduler.Answer.ofValue(try endOf(w.store(), a, adm, "done")).?;
        try testing.expectEqual(k.status, got.status);
        try testing.expectEqual(want.status, got.status);
        try testing.expectEqualStrings(want.type orelse "", got.type orelse "");
        try testing.expectEqualStrings(want.body, got.body);
        // The client answer, as for any request thread's ending step.
        try testing.expect(adm.get("client") != null);
        try testing.expectEqual(i == 0, adm.get("door") == null);
        if (i == 3) {
            const door = (try w.store().get(a, Value.cidOf(adm.get("door")).?)).?;
            try testing.expectEqual(@as(usize, 2), door.get("checks").?.array.len);
            try testing.expectEqual(@as(usize, 1), door.get("passed").?.array.len);
        }
        // Waited on: the caller woken with it.
        const d = try w.arrive(try plain(a, "/ask", try asking(a, &.{try payload(a, k.path, body)})));
        const ans = try outcomeAnswer((try askOutcomes(a, d))[0]);
        try testing.expectEqual(want.status, ans.status);
        try testing.expectEqualStrings(want.body, ans.body);
        // From outside again: judged again, nothing written.
        const again = try w.host().pass(try reqIn(a, try plain(a, k.path, body), 0, try stamp(a, @intCast(200 + i))));
        try testing.expect(again.out == .response);
    }
}

test "a step's request to a read row: its admitting step runs the read (no sender) and ends done with the read's answer; to a kernel row of role root: 401" {
    const w = try askWorld();
    defer w.deinit();
    const a = w.a();
    const d = try w.arrive(try plain(a, "/ask", try asking(a, &.{try payload(a, "/read/x", "")})));
    const ans = try outcomeAnswer((try askOutcomes(a, d))[0]);
    try testing.expectEqual(@as(i128, 200), ans.status);
    try testing.expectEqualStrings("/read/x", Value.str((try cbor.decode(a, ans.body)).get("read")).?);
    const k = try w.arrive(try plain(a, "/ask", try asking(a, &.{try payload(a, "/kernel/route", "")})));
    try testing.expectEqual(@as(i128, 401), (try outcomeAnswer((try askOutcomes(a, k))[0])).status);
}

test "the request import: a step's in-VM callee makes one; a check, a read, a door and a type module may not (a call reads only; a type module is pure); a request not of the shape, or naming an ID not handed to the step, fails the import" {
    const w = try askWorld();
    defer w.deinit();
    const a = w.a();
    // From a check: the check's own refusal with the import's error.
    const r = try w.check(try plain(a, "/askcheck", "x"));
    try testing.expect(r == .refused);
    try testing.expectEqualStrings("ERR_ASK", r.refused.code.?);
    try testing.expect(std.mem.indexOf(u8, r.refused.reason, "request: a call reads only") != null);
    // From a read.
    const rd = try w.check(try plain(a, "/askread", ""));
    try testing.expect(rd == .read);
    try testing.expect(std.mem.indexOf(u8, Value.str((try cbor.decode(a, rd.read.answer.body)).get("error")).?, "request: a call reads only") != null);
    // From a door: the door's own refusal with the import's error.
    const dr = try w.check(try plain(a, "/askdoor", "x"));
    try testing.expect(dr == .refused);
    try testing.expectEqualStrings("ERR_ASK", dr.refused.code.?);
    try testing.expect(std.mem.indexOf(u8, dr.refused.reason, "request: a call reads only") != null);
    // From a type module (its map): the module's fault names the import's error.
    const tr = try w.check(try plain(a, "/asktypemod", "x"));
    try testing.expect(tr == .refused);
    testing.expect(std.mem.indexOf(u8, tr.refused.reason, "a type module is pure: request") != null) catch |e| {
        std.debug.print("reason: {s}\n", .{tr.refused.reason});
        return e;
    };
    // Not of the shape.
    var bad = cbor.MapBuilder.init(a);
    try bad.put("method", cbor.string("POST"));
    try bad.put("path", cbor.string("proven"));
    try bad.put("query", cbor.string(""));
    try bad.put("headers", .{ .map = &.{} });
    try bad.put("body", .{ .bytes = "" });
    for ([_]Value{ bad.value(), cbor.string("x"), try withField(a, try payload(a, "/proven", ""), "body", null) }) |p| {
        const c = try w.arrive(try plain(a, "/ask", try asking(a, &.{p})));
        try testing.expect(std.mem.startsWith(u8, Value.str((try bodyOf(a, c.answer)).get("error")).?, "request: "));
    }
    // An ID not handed to the step: refused, naming it.
    const stranger = try cbor.cidOfValue(a, cbor.string("never handed"));
    const c = try w.arrive(try plain(a, "/ask", try asking(a, &.{try payloadValue(a, "/proven", wrap(a, "x", cbor.cidv(stranger)))})));
    const e = Value.str((try bodyOf(a, c.answer)).get("error")).?;
    try testing.expect(std.mem.indexOf(u8, e, "was not handed to this step") != null);
}

fn wrap(a: std.mem.Allocator, key: []const u8, v: Value) Value {
    var m = cbor.MapBuilder.init(a);
    m.put(key, v) catch @panic("oom");
    return m.value();
}

test "a step's request on a row of the BEEF type: the stored form rebuilt from the object and ids[0] read back by the type — the checks (the chain's among them) and the handler handed the object and its ids; the follow fact not stated again; a stored form the type faults on ends the thread 500 ERR_CHECK naming it" {
    const w = try askWorld();
    defer w.deinit();
    const a = w.a();
    const c = try w.arrive(try plain(a, "/asktyped", try w.beef(0)));
    const ans = try outcomeAnswer((try askOutcomes(a, c))[0]);
    try testing.expectEqual(@as(i128, 200), ans.status);
    const hb = try cbor.decode(a, ans.body);
    try testing.expectEqualStrings(try w.chain.txidHex(0), Value.str(hb.get("body").?.get("txid")).?);
    // One follow fact: the caller's admission stated it; the inside admission found it.
    try testing.expectEqual(@as(usize, 1), (try w.store().events(a, .{ .name = try followName(w, "sub", 0) })).len);
    // A stored form that is no BEEF envelope.
    const f = try w.arrive(try plain(a, "/ask", try asking(a, &.{try payloadValue(a, "/submit", wrap(a, "x", cbor.int(1)))})));
    const fa = try outcomeAnswer((try askOutcomes(a, f))[0]);
    try testing.expectEqual(@as(i128, 500), fa.status);
    try testing.expect(std.mem.indexOf(u8, fa.body, "ERR_CHECK") != null);
    try testing.expect(std.mem.indexOf(u8, fa.body, "not a BEEF envelope") != null);
}

test "a step's request and the chain: a check's submit passed, then a later check turned it away — the admitting step is written, so the frame's chain half is dropped (chain.drop); a chain fault in its checks is the host's (nothing written, the thread stays due) and a later due call admits it" {
    const w = try askWorld();
    defer w.deinit();
    const a = w.a();
    const drops = w.chain.drops;
    const c = try w.arrive(try plain(a, "/asktyped-rejected", try w.beef(1)));
    const ans = try outcomeAnswer((try askOutcomes(a, c))[0]);
    try testing.expectEqual(@as(i128, 418), ans.status);
    try testing.expectEqual(drops + 1, w.chain.drops);
    // A chain fault: the caller admitted and its step run, then the request's due call fails.
    const r = try w.check(try plain(a, "/asktyped", try w.beef(2)));
    try testing.expect(r == .ready);
    const o = try w.writeOnly(r.ready);
    const caller = o.committed.thread.?;
    try testing.expect((try w.due(caller, DUE_AT)) == .stepped);
    const steps = try stepsOf(w.store(), a, caller);
    const t = Value.cidOf(steps[steps.len - 1].get("launched").?.array[0]).?;
    w.chain.fail = "the chain is down";
    try testing.expectError(error.ChainFault, w.due(t, DUE_AT));
    try testing.expectEqual(@as(usize, 0), (try stepRows(w.store(), a, t)).len);
    w.chain.fail = null;
    try testing.expect((try w.due(t, DUE_AT)) == .stepped);
    try testing.expectEqual(@as(usize, 1), (try stepRows(w.store(), a, t)).len);
}

test "a step's request from a step that fails: nothing of it is written — no marker, no opening, no launched; only the caller's own rows" {
    const w = try askWorld();
    defer w.deinit();
    const a = w.a();
    const before = try w.store().events(a, .{ .name = logm.THREAD_FACTS, .prefix = true });
    const c = try w.arrive(try plain(a, "/ask-fail", try asking(a, &.{try payload(a, "/proven", "never")})));
    try testing.expectEqualStrings("errored", c.state);
    const after = try w.store().events(a, .{ .name = logm.THREAD_FACTS, .prefix = true });
    const own = try logm.threadFactName(a, c.thread.?);
    var new: usize = 0;
    for (after) |r| {
        const seen = for (before) |b| {
            if (std.mem.eql(u8, b.name, r.name) and b.version.tick == r.version.tick and b.version.i == r.version.i) break true;
        } else false;
        if (seen) continue;
        new += 1;
        try testing.expectEqualStrings(own, r.name);
    }
    try testing.expect(new > 0);
    for (try stepsOf(w.store(), a, c.thread.?)) |st| {
        if (st.get("launched")) |l| try testing.expectEqual(@as(usize, 0), l.array.len);
    }
}

test "a step's request whose stored form the row's type faults on while a block it links deeper is not held (a BUMP's sibling hash, held by no one): the type's fault, not the host's — the thread ends done 500 ERR_CHECK naming it, the caller wakes with it" {
    const w = try askWorld();
    defer w.deinit();
    const a = w.a();
    w.chain.sibling = [_]u8{0x5a} ** 32;
    // A V1 BEEF (its BUMP of two transactions) handed on as a Subject envelope: no Subject BEEF over
    // a V1 record (NotARecord), and the record links the sibling's hash, which no store holds.
    const c = try w.arrive(try plain(a, "/asktyped-subject", try w.beef(0)));
    try testing.expect(!(try w.store().has(&chainlib.store.hashCid(.tx, w.chain.sibling.?))));
    const ans = try outcomeAnswer((try askOutcomes(a, c))[0]);
    try testing.expectEqual(@as(i128, 500), ans.status);
    try testing.expect(std.mem.indexOf(u8, ans.body, "ERR_CHECK") != null);
    testing.expect(std.mem.indexOf(u8, ans.body, "NotARecord") != null) catch |e| {
        std.debug.print("body: {s}\n", .{ans.body});
        return e;
    };
}

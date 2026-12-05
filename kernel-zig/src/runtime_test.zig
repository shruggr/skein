// The runtime driven directly (skein next, SPEC.md sections 2-5): an instance born from a genesis
// over an in-memory store, the test program (test/call/next.wasm, the app `next`) its only app, and
// arrivals put through CHECK then COMMIT. What each test names is a spec line.
const std = @import("std");
const cbor = @import("cbor");
const cidm = @import("cid");
const secp = @import("secp");
const index = @import("index.zig");
const test_keys = @import("test_keys.zig");
const runner = @import("runner.zig");
const scheduler = @import("scheduler.zig");
const doorm = @import("door.zig");
const grants = @import("grants.zig");
const logm = @import("log.zig");
const copylog = @import("copylog.zig");
const authfetch = @import("authfetch.zig");
const session = @import("session.zig");
const dispatch = @import("dispatch.zig");
const Value = cbor.Value;
const Secp = std.crypto.ecc.Secp256k1;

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
        if (m.blocks.contains(cid)) return;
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
    /// No batches here: the compare is made at the move (WP-K2). A move of `log` is the write's
    /// last step (index.zig commit): a refusal there is the write refused (its keys roll back).
    fn setPointer(ctx: *anyopaque, name: []const u8, cid: []const u8, expected: ?[]const u8) anyerror!void {
        const m = self(ctx);
        const now = m.ptrs.get(name);
        const same = if (now == null or expected == null) now == null and expected == null else std.mem.eql(u8, now.?, expected.?);
        if (!same) return error.PointerMoved;
        const is_log = std.mem.eql(u8, name, index.POINTER);
        if (is_log) {
            if (m.refuse_at) |k| if (k == m.moved.items.len) {
                m.refuse_at = null;
                return m.refuse_with;
            };
            try m.moved.append(m.gpa, try m.gpa.dupe(u8, cid));
        }
        if (m.ptrs.fetchRemove(name)) |old| {
            m.gpa.free(old.key);
            m.gpa.free(old.value);
        }
        try m.ptrs.put(try m.gpa.dupe(u8, name), try m.gpa.dupe(u8, cid));
    }
    const vt = index.Backend.VT{ .get = get, .has = has, .put = put, .begin = begin, .commit = commit, .rollback = rollback, .pointer = pointer, .setPointer = setPointer, .keyGet = keyGet, .keyRange = keyRange, .keyPut = keyPut, .keyDel = keyDel, .keyClear = keyClear };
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
    const vt = index.Backend.VT{ .get = get, .has = has, .put = put, .begin = begin, .commit = begin, .rollback = rollback, .pointer = pointer, .setPointer = setPointer, .keyGet = keyGet, .keyRange = keyRange, .keyPut = keyPut, .keyDel = keyDel, .keyClear = begin };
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
        const p = Secp.basePoint.mul(s, .big) catch unreachable;
        return .{ .secret = s, .public = p.toCompressedSec1() };
    }

    /// A signature by this key's BRC-42 "anyone" child for [level, protocol], keyID (BRC-169's
    /// message signing): the child's secret is the key's plus HMAC(invoice, the shared point — the
    /// key itself, the counterparty's secret being 1).
    fn signAnyone(k: Key, buf: []u8, protocol: []const u8, key_id: []const u8, data: []const u8) ![]u8 {
        var inv: [256]u8 = undefined;
        const invoice = try std.fmt.bufPrint(&inv, "2-{s}-{s}", .{ protocol, key_id });
        var h: [32]u8 = undefined;
        std.crypto.auth.hmac.sha2.HmacSha256.create(&h, invoice, &k.public);
        var wide: [48]u8 = [_]u8{0} ** 48;
        @memcpy(wide[16..], &h);
        const t = Secp.scalar.reduce48(wide, .big);
        const child = try Secp.scalar.add(k.secret, t, .big);
        const E = std.crypto.sign.ecdsa.EcdsaSecp256k1Sha256;
        const kp = try E.KeyPair.fromSecretKey(try E.SecretKey.fromBytes(child));
        const sig = try kp.sign(data, null);
        var der: [E.Signature.der_encoded_length_max]u8 = undefined;
        const d = sig.toDer(&der);
        @memcpy(buf[0..d.len], d);
        return buf[0..d.len];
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

/// The instance's wallet as the brc104 scheme asks it: verifySignature (16) passes for the signature
/// "GOOD" over a payload naming the right key id (WP-K7: the kernel asks nothing of the server nonce).
/// Every call is counted (a replay asks none).
const Wallet = struct {
    calls: usize = 0,
    /// KF1: when set, a signature verifies only over a payload holding this path (as the client signed it).
    want_path: ?[]const u8 = null,
    /// WP-K10: when set, a signature verifies only over exactly this payload (the bytes the client signed).
    want_payload: ?[]const u8 = null,
    last_key_id: [128]u8 = undefined,
    last_key_len: usize = 0,

    fn call(ctx: *anyopaque, a: std.mem.Allocator, frame: []const u8) anyerror![]u8 {
        const w: *Wallet = @ptrCast(@alignCast(ctx));
        w.calls += 1;
        if (frame.len == 0) return error.Bad;
        if (frame[0] == 16) {
            if (std.mem.indexOf(u8, frame, "GOOD") == null) return error.SignatureNotValid;
            if (std.mem.indexOf(u8, frame, "client-nonce ") == null) return error.WrongKeyId;
            if (w.want_path) |p| if (std.mem.indexOf(u8, frame, p) == null) return error.SignatureNotValid;
            if (w.want_payload) |p| if (std.mem.indexOf(u8, frame, p) == null) return error.SignatureNotValid;
            return a.dupe(u8, &.{0});
        }
        return error.Unexpected;
    }
};

// ---------------------------------------------------------------- the instance

const Answered = struct { thread: []u8, entry: []u8 };

const World = struct {
    gpa: std.mem.Allocator,
    arena: std.heap.ArenaAllocator,
    mem: Mem,
    ix: *index.Index,
    run: *runner.Runner,
    rt: *scheduler.Runtime,
    wallet: Wallet = .{},
    prog: []const u8 = "",
    answered: std.array_list.Managed(Answered),
    lines: std.array_list.Managed([]u8),
    n: i64 = 1,
    /// WP-K2: emit notices counted (a test sets `rt.peers.emit = World.emit_`).
    emits: usize = 0,
    /// B1: the emit notices themselves, in order (their message, address and place).
    notices: std.ArrayListUnmanaged(scheduler.Outgoing) = .empty,
    /// WP-K5: the stand-in for the host's chain service (`Peers.chain`, chain_): every request it was
    /// asked (dag-cbor), and what it answers — `chain_fail` a failure text; `{op: "events"}` →
    /// `chain_events` as given, else {rows: chain_rows}; a register → `chain_reply` as given, else
    /// {pass: {ticket: 16 × the request's number}}.
    chain_asked: std.ArrayListUnmanaged([]const u8) = .empty,
    chain_fail: ?[]const u8 = null,
    chain_reply: ?Value = null,
    chain_events: ?Value = null,
    chain_rows: []const Value = &.{},
    chain_n: u8 = 0,
    /// The stand-in for the host's facts service (`Peers.facts`, facts_): every query it was asked
    /// (dag-cbor), and what it answers — `facts_fail` a failure text; `facts_answer` as given; else
    /// {rows: facts_rows}.
    facts_asked: std.ArrayListUnmanaged([]const u8) = .empty,
    facts_fail: ?[]const u8 = null,
    facts_answer: ?Value = null,
    facts_rows: []const Value = &.{},

    fn a(w: *World) std.mem.Allocator {
        return w.arena.allocator();
    }

    fn onAnswer(ctx: *anyopaque, thread: []const u8, entry: []const u8) void {
        const w: *World = @ptrCast(@alignCast(ctx));
        w.answered.append(.{ .thread = w.a().dupe(u8, thread) catch return, .entry = w.a().dupe(u8, entry) catch return }) catch {};
    }
    fn emit_(ctx: *anyopaque, o: scheduler.Outgoing) void {
        const w: *World = @ptrCast(@alignCast(ctx));
        w.emits += 1;
        const al = w.a();
        const kept: scheduler.Outgoing = .{
            .message = al.dupe(u8, o.message) catch return,
            .body = al.dupe(u8, o.body) catch return,
            .transport = al.dupe(u8, o.transport) catch return,
            .address = al.dupe(u8, o.address) catch return,
            .place = if (o.place) |p| .{ .s = p.s, .i = p.i, .thread = al.dupe(u8, p.thread) catch return } else null,
        };
        w.notices.append(al, kept) catch {};
    }
    fn say(ctx: *anyopaque, line: []const u8) void {
        const w: *World = @ptrCast(@alignCast(ctx));
        w.lines.append(w.a().dupe(u8, line) catch return) catch {};
    }
    fn wallet_(ctx: *anyopaque, al: std.mem.Allocator, frame: []const u8) anyerror![]u8 {
        const w: *World = @ptrCast(@alignCast(ctx));
        return Wallet.call(&w.wallet, al, frame);
    }
    fn chain_(ctx: *anyopaque, al: std.mem.Allocator, req: Value) anyerror!scheduler.PeerAnswer {
        const w: *World = @ptrCast(@alignCast(ctx));
        try w.chain_asked.append(w.a(), try cbor.encode(w.a(), req));
        if (w.chain_fail) |t| return .{ .failed = t };
        if (std.mem.eql(u8, Value.str(req.get("op")) orelse "", "events")) {
            if (w.chain_events) |v| return .{ .answer = v };
            var m = cbor.MapBuilder.init(al);
            try m.put("rows", .{ .array = try al.dupe(Value, w.chain_rows) });
            return .{ .answer = m.value() };
        }
        if (w.chain_reply) |v| return .{ .answer = v };
        w.chain_n += 1;
        var t = cbor.MapBuilder.init(al);
        try t.put("ticket", .{ .bytes = try al.dupe(u8, &([_]u8{w.chain_n} ** 16)) });
        var m = cbor.MapBuilder.init(al);
        try m.put("pass", t.value());
        return .{ .answer = m.value() };
    }
    fn facts_(ctx: *anyopaque, al: std.mem.Allocator, q: Value) anyerror!scheduler.PeerAnswer {
        const w: *World = @ptrCast(@alignCast(ctx));
        try w.facts_asked.append(w.a(), try cbor.encode(w.a(), q));
        if (w.facts_fail) |t| return .{ .failed = t };
        if (w.facts_answer) |v| return .{ .answer = v };
        var m = cbor.MapBuilder.init(al);
        try m.put("rows", .{ .array = try al.dupe(Value, w.facts_rows) });
        return .{ .answer = m.value() };
    }
    /// WP-K5: the i-th request the chain service was asked, decoded.
    fn asked(w: *World, i: usize) !Value {
        return cbor.decode(w.a(), w.chain_asked.items[i]);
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

    /// WP-K5: the same, with the genesis's kernel services (`services: {<app>: [<service>]}`).
    fn initFull(gpa: std.mem.Allocator, rows: []const Value, with_root: bool, apps: []const []const u8, services: ?Value) !*World {
        const w = try gpa.create(World);
        w.* = .{ .gpa = gpa, .arena = std.heap.ArenaAllocator.init(gpa), .mem = Mem.init(gpa), .ix = undefined, .run = undefined, .rt = undefined, .answered = .init(gpa), .lines = .init(gpa) };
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
        const ac = try s.put(a_, app.value());
        var hs = cbor.MapBuilder.init(a_);
        try hs.put("next/app", cbor.cidv(ac));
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
            try pr.put("description", cbor.string("a chain-stage stand-in"));
            const pc = try s.put(a_, pr.value());
            var pm = cbor.MapBuilder.init(a_);
            try pm.put(name, cbor.cidv(pc));
            var ar = cbor.MapBuilder.init(a_);
            try ar.put("kind", cbor.string("app"));
            try ar.put("name", cbor.string(name));
            try ar.put("programs", pm.value());
            try hs.put(try std.fmt.allocPrint(a_, "{s}/app", .{name}), cbor.cidv(try s.put(a_, ar.value())));
        }
        // The rows, each carrying the program's CID as a handler setting (`prog`: what `launch` runs).
        const rs = try a_.alloc(Value, rows.len);
        for (rows, rs) |r, *o| {
            var m = cbor.MapBuilder.init(a_);
            for (r.map) |e| try m.put(e.key, e.value);
            try m.put("prog", cbor.cidv(w.prog));
            o.* = m.value();
        }
        var g = cbor.MapBuilder.init(a_);
        try g.put("kind", cbor.string("genesis"));
        try g.put("identity", .{ .bytes = &kk().instance.public });
        try g.put("handle", cbor.string("t"));
        try g.put("domain", cbor.string("localhost"));
        try g.put("routes", .{ .array = rs });
        if (with_root) {
            var gs = cbor.MapBuilder.init(a_);
            try gs.put("root", .{ .array = try a_.dupe(Value, &.{.{ .bytes = &kk().root.public }}) });
            try gs.put("next.admin", .{ .array = try a_.dupe(Value, &.{.{ .bytes = &kk().admin.public }}) });
            try g.put("grants", gs.value());
        }
        try g.put("heads", hs.value());
        if (services) |sv| try g.put("services", sv);
        try testing.expect(logm.isGenesis(g.value()));
        const gc = try s.put(a_, g.value());
        w.rt = try scheduler.Runtime.init(gpa, s, w.run, .{ .ctx = w, .wallet = wallet_, .on_answer = onAnswer, .say = say, .chain = chain_, .facts = facts_ });
        var e = cbor.MapBuilder.init(a_);
        try e.put("kind", cbor.string("log"));
        try e.put("prev", .null);
        try e.put("n", cbor.int(0));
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
        w.answered.deinit();
        w.lines.deinit();
        w.arena.deinit();
        w.gpa.destroy(w);
    }

    fn store(w: *World) @import("store.zig").Store {
        return w.ix.store();
    }

    /// The log replayed into `into` (an empty Mem), as `skein-kernel replay` does (copylog.zig): the
    /// modules first, then entry by entry, each processed in its own write; no wallet, the signer's
    /// answers from this store.
    fn replayInto(w: *World, into: *Mem) !void {
        return w.replayOnto(into.backend());
    }

    /// The same, onto any backend (an engine's store).
    fn replayOnto(w: *World, b: index.Backend) !void {
        const ix2 = try index.Index.init(testing.allocator, b, false);
        defer ix2.deinit();
        const rt2 = try scheduler.Runtime.init(testing.allocator, ix2.store(), w.run, .{ .ctx = w });
        defer rt2.deinit();
        rt2.witness = try scheduler.Witness.from(testing.allocator, w.store());
        defer rt2.witness.?.deinit();
        try rt2.start();
        var it = w.mem.blocks.iterator();
        while (it.next()) |e| if (cidm.codecOf(e.key_ptr.*) == cidm.RAW) try ix2.store().putBlock(e.key_ptr.*, e.value_ptr.*);
        try copylog.copyLog(w.a(), w.store(), ix2.store(), .{ .ctx = rt2, .f = copylog.kickEach });
        if (rt2.failed) |err| return err;
    }

    /// R-c4: this store's index rebuilt in place (session.zig rebuild's steps): the keys cleared in
    /// one write, then the log's entries one write each, with no wallet. The world's own runtime is
    /// replaced (its state was the index's). The signer is never asked.
    fn rebuild(w: *World) !void {
        const calls = w.wallet.calls;
        try w.ix.rebuildStart();
        const rt2 = try scheduler.Runtime.init(w.gpa, w.store(), w.run, w.rt.peers);
        w.rt.deinit();
        w.rt = rt2;
        rt2.started = true;
        rt2.catchUp();
        if (rt2.failed) |err| return err;
        try testing.expectEqual(calls, w.wallet.calls);
        try testing.expectEqual(@as(usize, 0), w.ix.behind());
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

    fn head(w: *World, name: []const u8) !?[]u8 {
        return w.store().headTree(w.a(), name);
    }
};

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
    const sigbuf = try a.alloc(u8, 80);
    const der = try k.signAnyone(sigbuf, logm.MESSAGE_PROTOCOL, logm.MESSAGE_KEY_ID, pre);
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

/// A brc104 request from `k` as the host gathers it: x-bsv-auth-* into the signature.
fn brc104By(a: std.mem.Allocator, k: Key, path: []const u8, your: []const u8, sig: []const u8) !Value {
    var s = cbor.MapBuilder.init(a);
    try s.put("scheme", cbor.string("brc104"));
    try s.put("version", cbor.string("0.1"));
    try s.put("identityKey", .{ .bytes = try a.dupe(u8, &k.public) });
    try s.put("nonce", cbor.string("client-nonce"));
    try s.put("yourNonce", cbor.string(your));
    try s.put("requestId", cbor.string("BwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwc="));
    try s.put("signature", .{ .bytes = sig });
    var m = cbor.MapBuilder.init(a);
    try m.put("kind", cbor.string("request"));
    try m.put("payload", try payload(a, path, ""));
    try m.put("signature", s.value());
    return m.value();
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
        try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/stored") }, .{ "role", S("anyone") }, .{ "checks", try strs(a, &.{"next.main.store"}) }, .{ "handler", S("next.main.handle") } }),
        try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/spend") }, .{ "role", S("anyone") }, .{ "checks", try strs(a, &.{"next.main.pass"}) }, .{ "recheck", S("next.main.unspent") }, .{ "handler", S("next.main.handle") } }),
        try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/vouched") }, .{ "role", S("anyone") }, .{ "checks", try strs(a, &.{"next.main.principal"}) }, .{ "handler", S("next.main.handle") } }),
        try row(a, &.{ .{ "kind", S("read") }, .{ "path", S("/read/") }, .{ "prefix", T }, .{ "role", S("anyone") }, .{ "handler", S("next.main.read") } }),
        try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/launch") }, .{ "role", S("user") }, .{ "handler", S("next.main.launch") } }),
        try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/launch-nowait") }, .{ "role", S("user") }, .{ "handler", S("next.main.launch") }, .{ "nowait", T } }),
        try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/awaitname") }, .{ "role", S("user") }, .{ "handler", S("next.main.awaitname") } }),
        try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/ping") }, .{ "role", S("user") }, .{ "handler", S("next.main.handle") } }),
        try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/pings") }, .{ "role", S("user") }, .{ "handler", S("next.main.handle") } }),
        try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/on") }, .{ "role", S("user") }, .{ "handler", S("next.main.on") } }),
        try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/on-nofn") }, .{ "role", S("user") }, .{ "handler", S("next.main.on") }, .{ "nofn", T } }),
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
    // The entry: {request, door: {principal, scheme, row, checks}}, after the tip.
    const e = (try w.store().get(a, c.entry)).?;
    try testing.expect(logm.isLogEntry(e));
    try testing.expectEqualSlices(u8, before, Value.cidOf(e.get("prev")).?);
    const d = e.get("door").?;
    try testing.expectEqualSlices(u8, &kk().stranger.public, Value.bytesOf(d.get("principal")).?);
    try testing.expectEqualStrings("signed", Value.str(d.get("scheme")).?);
    try testing.expectEqualStrings("/user", Value.str(d.get("row").?.get("path")).?);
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

test "skein next (WP-K7): a brc104 request — the signature checked through the signer; any yourNonce text taken (the session is the host's)" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    const c = try w.arrive(try brc104By(a, kk().admin, "/admin", "server-nonce", "GOOD"));
    try testing.expectEqualStrings("finished", c.state);
    const e = (try w.store().get(a, c.entry)).?;
    try testing.expectEqualStrings("brc104", Value.str(e.get("door").?.get("scheme")).?);
    try testing.expectEqualSlices(u8, &kk().admin.public, Value.bytesOf(e.get("door").?.get("principal")).?);
    try testing.expectEqual(@as(usize, 1), w.wallet.calls); // verifySignature only
    // A yourNonce no host ever made: ADMITTED when the signature verifies (the host's gate decides
    // whether a session is live; the kernel decides who sent it and what was signed).
    const made_up = try w.arrive(try brc104By(a, kk().admin, "/admin", "made-up-nonce", "GOOD"));
    try testing.expectEqualStrings("finished", made_up.state);
    const tip = try w.tip();
    // A signature that does not verify: 401 (a fresh nonce pair: a bad copy of an admitted request is
    // its replay first, WP-K12).
    const r2 = try w.check(try brc104By(a, kk().admin, "/admin", "server-nonce-3", "BAD!"));
    try testing.expect(r2 == .refused and r2.refused.status == 401);
    try testing.expectEqualSlices(u8, tip, try w.tip());
}

test "skein next: a content-proven arrival — no signature, a row naming anyone and a check; the check's principal handed on" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    const c = try w.arrive(try plain(a, "/proven", "beef"));
    try testing.expectEqualStrings("finished", c.state);
    const e = (try w.store().get(a, c.entry)).?;
    const d = e.get("door").?;
    try testing.expect(d.get("principal") == null);
    try testing.expectEqualStrings("next.main.pass", Value.str(d.get("checks").?.array[0]).?);
    // A check may pass a principal on: the handler's caller.
    const v = try w.arrive(try plain(a, "/vouched", &kk().hostsvc.public));
    try testing.expectEqualSlices(u8, &kk().hostsvc.public, Value.bytesOf((try bodyOf(a, v.answer)).get("caller")).?);
    // An unsigned request at a row needing a sender: 401.
    const r = try w.check(try plain(a, "/user", ""));
    try testing.expect(r == .refused and r.refused.status == 401);
}

test "skein next (K2-3): the host names where the route starts — brc104 over /@t/admin with base 3 matches /admin and verifies over the signed path; base 0 finds no row; a bad base is invalid; door.base recorded" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    w.wallet.want_path = "/@t/admin";
    const c = try w.arriveAt(try brc104By(a, kk().admin, "/@t/admin", "server-nonce", "GOOD"), 3);
    try testing.expectEqualStrings("finished", c.state);
    // The handler sees the route.
    try testing.expectEqualStrings("/admin", Value.str((try bodyOf(a, c.answer)).get("path")).?);
    const e = (try w.store().get(a, c.entry)).?;
    try testing.expectEqualStrings("/admin", Value.str(e.get("door").?.get("row").?.get("path")).?);
    try testing.expectEqual(@as(i128, 3), Value.intOf(e.get("door").?.get("base")).?);
    // The record keeps the path as signed.
    try testing.expectEqualStrings("/@t/admin", Value.str((try w.store().get(a, Value.cidOf(e.get("request")).?)).?.get("payload").?.get("path")).?);
    // The signature is over the signed path: a request whose payload path differs does not verify.
    const bad = try w.check(try brc104By(a, kk().admin, "/admin", "server-nonce", "GOOD"));
    try testing.expect(bad == .refused and bad.refused.status == 401);
    w.wallet.want_path = null;
    // Base 0 over /@t/admin: the route is the whole path — no row (the kernel strips nothing).
    const whole = try w.check(try plain(a, "/@t/admin", ""));
    try testing.expect(whole == .refused and whole.refused.status == 404);
    // A bad base is the host's defect: inside a segment, or past the end.
    const tip = try w.tip();
    try testing.expect((try w.checkAt(try brc104By(a, kk().admin, "/@t/admin", "server-nonce", "GOOD"), 2)) == .invalid);
    try testing.expect((try w.checkAt(try brc104By(a, kk().admin, "/@t/admin", "server-nonce", "GOOD"), 10)) == .invalid);
    try testing.expectEqualSlices(u8, tip, try w.tip());
    // Base 0, the bare route: matches; door.base omitted.
    const b0 = try w.arrive(try brc104By(a, kk().admin, "/admin", "server-nonce", "GOOD"));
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

test "skein next: CHECK then COMMIT with a recheck that refuses — the second spend of two checked together writes nothing" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    const c1 = try w.check(try plain(a, "/spend", "one"));
    const c2 = try w.check(try plain(a, "/spend", "two"));
    try testing.expect(c1 == .ready and c2 == .ready);
    const o1 = try w.commit(c1.ready);
    try testing.expect(o1 == .committed);
    try testing.expect((try w.head("next/spent")) != null);
    const tip = try w.tip();
    const o2 = try w.commit(c2.ready);
    try testing.expect(o2 == .refused);
    try testing.expectEqualStrings("already spent", o2.refused.reason);
    try testing.expectEqualSlices(u8, tip, try w.tip());
}

test "skein next (KF2): COMMIT refuses a READY whose row changed or went since CHECK, nothing written" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    const c = try w.check(try signedBy(a, kk().stranger, "/user", "", "kf2a"));
    try testing.expect(c == .ready);
    // Root removes the row between the check and the commit.
    var body = cbor.MapBuilder.init(a);
    try body.put("op", S("remove"));
    try body.put("row", c.ready.get("row").?);
    _ = try w.arrive(try signedBy(a, kk().root, "/kernel/route", try cbor.encode(a, body.value()), "kf2b"));
    const tip = try w.tip();
    const o = try w.commit(c.ready);
    try testing.expect(o == .refused);
    try testing.expectEqualStrings("ERR_ROUTE_CHANGED", o.refused.code.?);
    try testing.expectEqualSlices(u8, tip, try w.tip());
    // Changed in place (same key, another row record): refused too.
    const c2 = try w.check(try signedBy(a, kk().admin, "/admin", "", "kf2c"));
    var b2 = cbor.MapBuilder.init(a);
    try b2.put("op", S("add"));
    try b2.put("row", try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/admin") }, .{ "role", S("root") }, .{ "handler", S("next.main.handle") } }));
    _ = try w.arrive(try signedBy(a, kk().root, "/kernel/route", try cbor.encode(a, b2.value()), "kf2d"));
    const o2 = try w.commit(c2.ready);
    try testing.expect(o2 == .refused and std.mem.eql(u8, o2.refused.code.?, "ERR_ROUTE_CHANGED"));
}

test "skein next (KF3): blocks a check names are carried in READY and written only at COMMIT; the entry names the package as handed back, the record as received is not stored" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    // The raw bytes the check replaces (a BEEF's, in the real chain.beef; here the test check's stand-in).
    const raw = "RAW-BEEF-BYTES-" ** 4;
    const received = try plain(a, "/stored", raw);
    const rc = try cbor.cidOfValue(a, received);
    const c = try w.check(received);
    try testing.expect(c == .ready);
    const bs = c.ready.get("blocks").?.array;
    try testing.expectEqual(@as(usize, 1), bs.len);
    const bc = Value.cidOf(bs[0].get("cid")).?;
    try testing.expect(Value.bytesOf(bs[0].get("bytes")) != null);
    try testing.expect(!(try w.store().has(bc)));
    const o = try w.commit(c.ready);
    try testing.expect(o == .committed);
    try testing.expect(try w.store().has(bc));
    const e = (try w.store().get(a, o.committed.entry)).?;
    const d = e.get("door").?;
    try testing.expectEqualSlices(u8, bc, Value.cidOf(d.get("blocks").?.array[0]).?);
    // The entry names the rewritten record (stored); door.received the one as received (NOT stored).
    const named = Value.cidOf(e.get("request")).?;
    try testing.expect(!std.mem.eql(u8, named, rc));
    const handed = (try w.store().get(a, named)).?;
    try testing.expectEqualSlices(u8, bc, Value.cidOf(handed.get("payload").?.get("body")).?);
    try testing.expectEqualSlices(u8, rc, Value.cidOf(d.get("received")).?);
    try testing.expect(!(try w.store().has(rc)));
    try testing.expect(d.get("request") == null);
    // No block of the store holds the raw bytes.
    var it = w.mem.blocks.iterator();
    while (it.next()) |b| try testing.expect(std.mem.indexOf(u8, b.value_ptr.*, raw) == null);
    try testing.expectEqualSlices(u8, bc, Value.cidOf((try bodyOf(a, o.committed.answer)).get("body")).?);
    // A signed request a check rewrites: admitted once all the same (the unique mark keys on what arrived).
    const sr = try signedBy(a, kk().stranger, "/stored", raw, "kf3");
    _ = try w.arrive(sr);
    const again = try w.check(sr);
    try testing.expect(again == .refused and again.refused.status == 409);
    // Not rewritten: the entry names the record as received, no `received`.
    const p = try w.arrive(try plain(a, "/proven", "kept"));
    const pe = (try w.store().get(a, p.entry)).?;
    try testing.expect(pe.get("door").?.get("received") == null);
    try testing.expect(try w.store().has(Value.cidOf(pe.get("request")).?));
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

test "skein next: an event checked and committed; its row's handler runs" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    var ev = cbor.MapBuilder.init(a);
    try ev.put("kind", S("chain"));
    try ev.put("height", cbor.int(7));
    var arr = cbor.MapBuilder.init(a);
    try arr.put("event", ev.value());
    try arr.put("name", S("next/ev"));
    try arr.put("time", try stamp(a, 99));
    const c = try w.rt.check(a, arr.value());
    try testing.expect(c == .ready);
    const o = try w.commit(c.ready);
    try testing.expect(o == .committed);
    const e = (try w.store().get(a, o.committed.entry)).?;
    try testing.expectEqualStrings("next/ev", Value.str(e.get("name")).?);
    try testing.expectEqualSlices(u8, Value.cidOf(e.get("event")).?, (try w.head("next/event")).?);
    // An event with no row: refused, nothing written.
    var arr2 = cbor.MapBuilder.init(a);
    try arr2.put("event", ev.value());
    try arr2.put("name", S("other"));
    try arr2.put("time", try stamp(a, 100));
    try testing.expect((try w.rt.check(a, arr2.value())) == .refused);
}

// ---------------------------------------------------------------- replay

test "skein next: an identical signed request is refused (the unique map), at CHECK and at COMMIT" {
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
    const late = try w.commit(early.ready);
    try testing.expect(late == .refused);
    // A content-proven arrival may come again (its checks judge it).
    _ = try w.arrive(try plain(a, "/proven", "same"));
    _ = try w.arrive(try plain(a, "/proven", "same"));
}

test "skein next: a replay of the log, and a rebuild of the index in place (R-c4), reproduce the same keys and pointers without a signer" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    _ = try w.arrive(try brc104By(a, kk().admin, "/admin", "server-nonce", "GOOD"));
    _ = try w.arrive(try signedBy(a, kk().stranger, "/user", "x", "r1"));
    _ = try w.arrive(try plain(a, "/stored", "raw"));
    _ = try w.arrive(try signedBy(a, kk().stranger, "/stored", "raw2", "r3"));
    _ = try w.arrive(try plain(a, "/spend", "s"));
    _ = try w.arriveAt(try plain(a, "/@t/proven", "based"), 3);
    _ = try w.arrive(try signedBy(a, kk().stranger, "/launch", "", "r2"));
    try w.expectReplayAndRebuildSame();
}

/// R-c4 on an engine's store: its index rebuilt in place (session.zig rebuild's steps, no wallet).
fn rebuildOn(w: *World, b: index.Backend) !void {
    const ix = try index.Index.init(testing.allocator, b, false);
    defer ix.deinit();
    try testing.expect(try ix.load());
    try ix.rebuildStart();
    const rt = try scheduler.Runtime.init(testing.allocator, ix.store(), w.run, .{ .ctx = w });
    defer rt.deinit();
    rt.started = true;
    rt.catchUp();
    if (rt.failed) |err| return err;
    try testing.expectEqual(@as(usize, 0), ix.behind());
}

test "R-c4 (every engine): the log replayed into SQLite and into RocksDB holds the keys of the store built entry by entry; each rebuilt in place holds them again; a rebuild cut off after its clear is finished by the next writer's first kick" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    _ = try w.arrive(try brc104By(a, kk().admin, "/admin", "server-nonce", "GOOD"));
    _ = try w.arrive(try signedBy(a, kk().stranger, "/user", "x", "e1"));
    _ = try w.arrive(try plain(a, "/stored", "raw"));
    _ = try w.arrive(try signedBy(a, kk().stranger, "/launch", "", "e2"));
    _ = try w.arrive(try signedBy(a, kk().stranger, "/ping", "", "e3"));
    const want = try keyDump(a, w.mem.backend());
    const calls = w.wallet.calls;
    const base = if (std.c.getenv("TMPDIR")) |x| std.mem.span(x) else "/tmp";
    const dir = try std.fmt.allocPrint(a, "{s}/skein-rebuild-engines-{d}", .{ base, std.c.getpid() });
    std.Io.Dir.cwd().deleteTree(testing.io, dir) catch {};
    try std.Io.Dir.cwd().createDirPath(testing.io, dir);
    defer std.Io.Dir.cwd().deleteTree(testing.io, dir) catch {};
    const SqliteStore = @import("sqlite_store.zig").SqliteStore;
    const rocks = @import("rocksdb_store.zig");
    {
        const st = try SqliteStore.open(testing.allocator, testing.io, try std.fmt.allocPrint(a, "{s}/s.db", .{dir}));
        defer st.close();
        try w.replayOnto(st.backend());
        try testing.expectEqualStrings(want, try keyDump(a, st.backend()));
        try rebuildOn(w, st.backend());
        try testing.expectEqualStrings(want, try keyDump(a, st.backend()));
    }
    {
        const st = try rocks.RocksStore.open(testing.allocator, testing.io, try std.fmt.allocPrint(a, "{s}/rocks", .{dir}), "t");
        defer st.close();
        try w.replayOnto(st.backend());
        try testing.expectEqualStrings(want, try keyDump(a, st.backend()));
        try rebuildOn(w, st.backend());
        try testing.expectEqualStrings(want, try keyDump(a, st.backend()));
        // Cut off after the clear: the keys hold the format alone; a writer's open finds the whole log
        // behind, and its first kick takes it, one write per entry.
        {
            const ix = try index.Index.init(testing.allocator, st.backend(), false);
            defer ix.deinit();
            _ = try ix.load();
            try ix.rebuildStart();
        }
        try testing.expect(!std.mem.eql(u8, want, try keyDump(a, st.backend())));
        var k = Kern{ .run = w.run };
        try testing.expect((try k.openWriter(st.backend(), .{ .ctx = w })) == null);
        try testing.expect(k.ix.?.behind() > 0);
        k.rt().kick();
        try testing.expect(k.rt().failed == null);
        k.close();
        try testing.expectEqualStrings(want, try keyDump(a, st.backend()));
    }
    try testing.expectEqual(calls, w.wallet.calls); // the signer was never asked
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
    try testing.expectEqualStrings("kernel", c.state);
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
    // Two claims checked on an unclaimed instance: both pass CHECK.
    const c2 = try w.check(try signedBy(a, kk().admin, "/claim2", "", "cc2"));
    try testing.expect(c2 == .ready);
    _ = try w.arrive(try signedBy(a, kk().stranger, "/claim", "", "cc1"));
    // Root is held now: the second, its row unchanged, is refused at COMMIT, nothing written.
    const tip = try w.tip();
    const o = try w.commit(c2.ready);
    try testing.expect(o == .refused);
    try testing.expectEqual(@as(i128, 400), o.refused.status);
    try testing.expectEqualStrings("ERR_KERNEL_OP", o.refused.code.?);
    try testing.expect(std.mem.indexOf(u8, o.refused.reason, "root is held") != null);
    try testing.expectEqualSlices(u8, tip, try w.tip());
    try testing.expect(!grants.holds(try grants.load(a, w.store()), grants.ROOT, &kk().admin.public));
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
    try rs.append(try row(al, &.{ .{ "kind", S("request") }, .{ "path", S("/claim") }, .{ "role", S("user") }, .{ "handler", S("kernel.claim") } }));
    const w = try World.init(testing.allocator, rs.items, false);
    defer w.deinit();
    const a = w.a();
    try testing.expect(!grants.hasRoot(try grants.load(a, w.store())));
    const c = try w.arrive(try signedBy(a, kk().stranger, "/claim", "", "c1"));
    try testing.expectEqualSlices(u8, &kk().stranger.public, Value.bytesOf((try bodyOf(a, c.answer)).get("done").?.get("root")).?);
    try testing.expect(grants.holds(try grants.load(a, w.store()), grants.ROOT, &kk().stranger.public));
    // The row is gone: a second claim finds none.
    const again = try w.check(try signedBy(a, kk().root, "/claim", "", "c2"));
    try testing.expect(again == .refused and again.refused.status == 404);
    // The claimant holds root: a root row passes it.
    _ = try w.arrive(try signedBy(a, kk().stranger, "/root", "", "c3"));
}

// ---------------------------------------------------------------- later work: launch, await, on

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

test "skein next: await on a thread — the launcher awaits the thread it launched and resumes once with its result" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    const c = try w.arrive(try signedBy(a, kk().stranger, "/launch", "", "l2"));
    // The child ran after the step and came to rest; the launcher resumed within the same COMMIT.
    try testing.expectEqualStrings("finished", c.state);
    try testing.expectEqualStrings("child", Value.bytesOf((try bodyOf(a, c.answer)).get("resolved")).?);
}

test "skein next: await on a fact's name — the thread resumes once when the fact lands; the host is told (answered)" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    const c = try w.arrive(try signedBy(a, kk().stranger, "/awaitname", "", "w1"));
    try testing.expectEqualStrings("waiting", c.state);
    try testing.expect(c.answer == null);
    _ = try w.arrive(try signedBy(a, kk().stranger, "/ping", "", "w2"));
    const r = try w.rt.answerOf(a, c.thread.?);
    try testing.expectEqualStrings("finished", r.state);
    try testing.expectEqualStrings("next/ping", Value.str((try bodyOf(a, r.answer)).get("woke")).?);
    try testing.expectEqual(@as(usize, 1), w.answered.items.len);
    try testing.expectEqualSlices(u8, c.thread.?, w.answered.items[0].thread);
    try testing.expectEqualSlices(u8, c.entry, w.answered.items[0].entry);
    // Once: a second fact wakes nothing more.
    _ = try w.arrive(try signedBy(a, kk().stranger, "/ping", "", "w3"));
    try testing.expectEqual(@as(usize, 1), w.answered.items.len);
}

/// The `v` of a next/ping record (dag-cbor bytes or a decoded value).
fn pingV(v: Value) []const u8 {
    return Value.str(v.get("v")) orelse "?";
}

/// `v` of each value of a list, joined ("aba").
fn vsOf(a: std.mem.Allocator, xs: []const Value) ![]const u8 {
    var out: std.ArrayListUnmanaged(u8) = .empty;
    for (xs) |x| try out.appendSlice(a, Value.str(x) orelse "?");
    return out.items;
}

test "B1: a fact emitted again in one step is listed again when its name's latest differs — A, B, A ends with A in the step's own read, the index, a replay and a rebuild; the host's notices carry three places in order; A, A lists once" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    w.rt.peers.emit = World.emit_;
    // A subscription to the name, and a thread awaiting it.
    _ = try w.arrive(try signedBy(a, kk().stranger, "/on", "", "b1"));
    const waiting = try w.arrive(try signedBy(a, kk().stranger, "/awaitname", "", "b2"));
    try testing.expectEqualStrings("waiting", waiting.state);
    const lines0 = w.lines.items.len;
    const n0 = w.notices.items.len;

    // A, B, A in one step: the step's own read sees three rows, the latest A.
    const c = try w.arrive(try signedBy(a, kk().stranger, "/pings", "aba", "b3"));
    try testing.expectEqualStrings("finished", c.state);
    const body = try bodyOf(a, c.answer);
    try testing.expectEqualStrings("aba", try vsOf(a, body.get("seen").?.array));
    try testing.expectEqualStrings("a", Value.str(body.get("latest").?).?);
    // The update lists three records, the first and the third the same CID.
    const tipc = (try w.store().chainTip(a, c.thread.?)).?;
    const upd = (try w.store().get(a, tipc)).?;
    const em = upd.get("emitted").?.array;
    try testing.expectEqual(@as(usize, 3), em.len);
    try testing.expectEqualSlices(u8, Value.cidOf(em[0]).?, Value.cidOf(em[2]).?);
    try testing.expect(!std.mem.eql(u8, Value.cidOf(em[0]).?, Value.cidOf(em[1]).?));

    // The index after the commit: three rows, places (s, 0), (s, 1), (s, 2); the latest A.
    const s = w.store();
    const all = try s.events(a, .{ .name = "next/ping" });
    try testing.expectEqual(@as(usize, 3), all.len);
    for (all, 0..) |r, i| {
        try testing.expectEqual(all[0].place.s, r.place.s);
        try testing.expectEqual(@as(i64, @intCast(i)), r.place.i);
        try testing.expectEqualStrings(if (i == 1) "b" else "a", pingV(try s.get(a, r.record) orelse return error.NotFound));
    }
    const last = try s.events(a, .{ .name = "next/ping", .latest = true });
    try testing.expectEqual(@as(usize, 1), last.len);
    try testing.expectEqual(@as(i64, 2), last[0].place.i);
    try testing.expectEqualStrings("a", pingV((try s.get(a, last[0].record)).?));

    // The host's notices: three next/ping events, places strictly increasing, the third A.
    var notes: std.ArrayListUnmanaged(scheduler.Outgoing) = .empty;
    for (w.notices.items[n0..]) |o| if (std.mem.eql(u8, o.address, "next/ping")) try notes.append(a, o);
    try testing.expectEqual(@as(usize, 3), notes.items.len);
    for (notes.items, 0..) |o, i| {
        const p = o.place.?;
        try testing.expectEqual(all[0].place.s, p.s);
        try testing.expectEqual(@as(i64, @intCast(i)), p.i);
        try testing.expectEqualStrings(if (i == 1) "b" else "a", pingV(try cbor.decode(a, o.message)));
    }

    // The subscription: stepped once per listing, three times, in order — its head ends at A's record.
    var ran: usize = 0;
    for (w.lines.items[lines0..]) |l| {
        if (std.mem.indexOf(u8, l, "event next/ping") != null and std.mem.indexOf(u8, l, "next.onping") != null) ran += 1;
    }
    try testing.expectEqual(@as(usize, 3), ran);
    try testing.expectEqualSlices(u8, Value.cidOf(em[2]).?, (try w.head("next/pinged")).?);
    // The awaiting thread: woken once (by the first listing), as before.
    const r = try w.rt.answerOf(a, waiting.thread.?);
    try testing.expectEqualStrings("finished", r.state);
    try testing.expectEqualStrings("next/ping", Value.str((try bodyOf(a, r.answer)).get("woke")).?);
    try testing.expectEqual(@as(usize, 1), w.answered.items.len);

    // A, A in one step: listed once (the name's latest in the step is that record).
    const c2 = try w.arrive(try signedBy(a, kk().stranger, "/pings", "bb", "b4"));
    const b2 = try bodyOf(a, c2.answer);
    try testing.expectEqualStrings("b", try vsOf(a, b2.get("seen").?.array[3..]));
    try testing.expectEqual(@as(usize, 4), b2.get("seen").?.array.len);
    const upd2 = (try w.store().get(a, (try w.store().chainTip(a, c2.thread.?)).?)).?;
    try testing.expectEqual(@as(usize, 1), upd2.get("emitted").?.array.len);
    try testing.expectEqual(@as(usize, 4), (try s.events(a, .{ .name = "next/ping" })).len);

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
    try testing.expectEqual(@as(i64, 2), all2[2].place.i);
}

test "skein next: on(name, fn) runs the app's function on each fact; on with no fn is refused" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    _ = try w.arrive(try signedBy(a, kk().stranger, "/on", "", "o1"));
    try testing.expect((try w.head("next/pinged")) == null);
    _ = try w.arrive(try signedBy(a, kk().stranger, "/ping", "", "o2"));
    try testing.expect((try w.head("next/pinged")) != null);
    const r = try w.arrive(try signedBy(a, kk().stranger, "/on-nofn", "", "o3"));
    try testing.expect(std.mem.indexOf(u8, Value.str((try bodyOf(a, r.answer)).get("error")).?, "await") != null);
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

// ---------------------------------------------------------------- the chain stage (K3)
//
// Over two stand-ins (test/call/chain.zig, caller.zig; build-stage.sh): the app `chain` — its side
// of plan-chain-stage.md section I in miniature over stand-in "BEEFs" (any bytes; "BAD…" is not
// one; "FAIL…" does not record) — and the app `caller`, whose check hands the BEEFs of its own field
// to the chain app's validate.

fn stageRows(a: std.mem.Allocator) ![]const Value {
    var rs = std.array_list.Managed(Value).init(a);
    try rs.appendSlice(try startRows(a));
    try rs.appendSlice(&.{
        try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/door1") }, .{ "role", S("anyone") }, .{ "checks", try strs(a, &.{"chain.beef"}) }, .{ "handler", S("caller.handle") } }),
        try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/door2") }, .{ "role", S("anyone") }, .{ "checks", try strs(a, &.{"caller.check"}) }, .{ "handler", S("caller.handle") } }),
        try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/foreign") }, .{ "role", S("anyone") }, .{ "checks", try strs(a, &.{"caller.foreign"}) }, .{ "handler", S("caller.handle") } }),
        try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/fakeptr") }, .{ "role", S("anyone") }, .{ "checks", try strs(a, &.{"caller.fakeptr"}) }, .{ "handler", S("caller.handle") } }),
        try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/door2fail") }, .{ "role", S("anyone") }, .{ "checks", try strs(a, &.{"caller.check"}) }, .{ "handler", S("caller.fail") } }),
        try row(a, &.{ .{ "kind", S("event") }, .{ "name", S("caller/ev") }, .{ "checks", try strs(a, &.{"caller.check"}) }, .{ "handler", S("caller.handle") } }),
    });
    return rs.items;
}

fn stageWorld() !*World {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    return World.initWith(testing.allocator, try stageRows(arena.allocator()), true, &.{ "chain", "caller" });
}

/// A body of the caller's message: dag-cbor {beefs: [bytes]}.
fn beefsBody(a: std.mem.Allocator, beefs: []const []const u8) ![]u8 {
    const xs = try a.alloc(Value, beefs.len);
    for (beefs, xs) |b, *x| x.* = .{ .bytes = b };
    var m = cbor.MapBuilder.init(a);
    try m.put("beefs", .{ .array = xs });
    return cbor.encode(a, m.value());
}

fn doorOf(w: *World, entry: []const u8) !Value {
    return (try w.store().get(w.a(), entry)).?.get("door").?;
}

/// The program an installed app's record lists (one program, keyed by the app's name).
fn appProg(w: *World, app: []const u8) ![]const u8 {
    const a = w.a();
    const rec = (try w.store().get(a, (try w.head(try std.fmt.allocPrint(a, "{s}/app", .{app}))).?)).?;
    return Value.cidOf(rec.get("programs").?.get(app)).?;
}

/// The threads of `prog` (optionally only those driven by `entry`).
fn threadsOf(w: *World, prog: []const u8, entry: ?[]const u8) ![][]const u8 {
    const a = w.a();
    var out = std.array_list.Managed([]const u8).init(a);
    for (try w.store().threads(a)) |t| {
        const o = (try w.store().get(a, t)) orelse continue;
        if (!std.mem.eql(u8, Value.cidOf(o.get("program")) orelse "", prog)) continue;
        if (entry) |e| if (!std.mem.eql(u8, Value.cidOf(o.get("input")) orelse "", e)) continue;
        try out.append(t);
    }
    return out.items;
}

/// The pointers chain/state records (empty: no chain/state).
fn recordedPointers(w: *World) ![]const Value {
    const h = (try w.head("chain/state")) orelse return &.{};
    return (try w.store().get(w.a(), h)).?.get("recorded").?.array;
}

fn hasCid(list: []const Value, c: []const u8) bool {
    for (list) |x| if (Value.cidOf(x)) |y| if (std.mem.eql(u8, y, c)) return true;
    return false;
}

test "skein next (K3): door 1 (chain.beef, the row check) and door 2 (another app's check calling validate) — the chain app's envelope in READY and door.chain, its pointer in door.blocks, recorded before the handler runs" {
    const w = try stageWorld();
    defer w.deinit();
    const a = w.a();
    // Door 1.
    const c1 = try w.check(try plain(a, "/door1", "BEEF-one"));
    try testing.expect(c1 == .ready);
    try testing.expectEqual(@as(usize, 1), c1.ready.get("chain").?.array.len);
    const o1 = try w.commit(c1.ready);
    try testing.expect(o1 == .committed);
    try testing.expectEqualStrings("finished", o1.committed.state);
    const d1 = try doorOf(w, o1.committed.entry);
    const ch1 = d1.get("chain").?.array;
    try testing.expectEqual(@as(usize, 1), ch1.len);
    const p1 = Value.cidOf(ch1[0].get("beef")).?;
    try testing.expect(hasCid(d1.get("blocks").?.array, p1));
    // The package handed on names the envelope as its body.
    const named = (try w.store().get(a, Value.cidOf((try w.store().get(a, o1.committed.entry)).?.get("request")).?)).?;
    try testing.expectEqualSlices(u8, try cbor.encode(a, ch1[0]), try cbor.encode(a, named.get("payload").?.get("body").?));
    // The record step ran first: the handler found chain/state recording it.
    const seen = Value.cidOf((try bodyOf(a, o1.committed.answer)).get("state")).?;
    try testing.expectEqualSlices(u8, (try w.head("chain/state")).?, seen);
    try testing.expect(hasCid(try recordedPointers(w), p1));
    try testing.expectEqual(@as(usize, 1), (try threadsOf(w, try appProg(w, "chain"), o1.committed.entry)).len);
    // Door 2: the caller's check names no block; the kernel kept what validate answered.
    const c2 = try w.arrive(try plain(a, "/door2", try beefsBody(a, &.{"BEEF-two"})));
    const d2 = try doorOf(w, c2.entry);
    const ch2 = d2.get("chain").?.array;
    try testing.expectEqual(@as(usize, 1), ch2.len);
    const p2 = Value.cidOf(ch2[0].get("beef")).?;
    try testing.expect(hasCid(d2.get("blocks").?.array, p2));
    try testing.expect(d2.get("received") == null); // the caller handed no package back
    try testing.expect(hasCid(try recordedPointers(w), p2));
    try testing.expectEqualSlices(u8, (try w.head("chain/state")).?, Value.cidOf((try bodyOf(a, c2.answer)).get("state")).?);
    // A BEEF the chain app refuses, at either door: its refusal, nothing written.
    const tip = try w.tip();
    const r1 = try w.check(try plain(a, "/door1", "BAD-one"));
    try testing.expect(r1 == .refused and r1.refused.status == 400 and std.mem.eql(u8, r1.refused.code.?, "ERR_BEEF"));
    const r2 = try w.check(try plain(a, "/door2", try beefsBody(a, &.{ "BEEF-fine", "BAD-two" })));
    try testing.expect(r2 == .refused and r2.refused.status == 400 and std.mem.eql(u8, r2.refused.code.?, "ERR_BEEF"));
    try testing.expectEqualSlices(u8, tip, try w.tip());
}

test "skein next (K3): two validates in one arrival — two envelopes, in order; the same BEEF twice — one" {
    const w = try stageWorld();
    defer w.deinit();
    const a = w.a();
    const two = try w.arrive(try plain(a, "/door2", try beefsBody(a, &.{ "BEEF-A", "BEEF-B" })));
    const ch = (try doorOf(w, two.entry)).get("chain").?.array;
    try testing.expectEqual(@as(usize, 2), ch.len);
    for ([_][]const u8{ "BEEF-A", "BEEF-B" }, ch) |want, e| {
        const p = (try w.store().get(a, Value.cidOf(e.get("beef")).?)).?;
        try testing.expectEqualStrings(want, Value.bytesOf(p.get("beef")).?);
    }
    try testing.expectEqual(@as(usize, 2), (try recordedPointers(w)).len);
    const same = try w.arrive(try plain(a, "/door2", try beefsBody(a, &.{ "BEEF-C", "BEEF-C" })));
    try testing.expectEqual(@as(usize, 1), (try doorOf(w, same.entry)).get("chain").?.array.len);
    try testing.expectEqual(@as(usize, 3), (try recordedPointers(w)).len);
}

test "skein next (K3): only the chain app fills the slot — a foreign check's pass.envelope refused 500 with nothing written; a pointer a foreign check puts and names is in door.blocks only: no door.chain, no record step" {
    const w = try stageWorld();
    defer w.deinit();
    const a = w.a();
    const tip = try w.tip();
    const blocks = w.mem.blocks.count();
    const r = try w.check(try plain(a, "/foreign", "x"));
    try testing.expect(r == .refused);
    try testing.expectEqual(@as(i128, 500), r.refused.status);
    try testing.expectEqualStrings("ERR_CHECK", r.refused.code.?);
    try testing.expect(std.mem.indexOf(u8, r.refused.reason, "only the chain app") != null);
    try testing.expectEqualSlices(u8, tip, try w.tip());
    try testing.expectEqual(blocks, w.mem.blocks.count());
    // The fake pointer: carried as the check's block, never as the chain stage's.
    const f = try w.arrive(try plain(a, "/fakeptr", "x"));
    const d = try doorOf(w, f.entry);
    try testing.expectEqual(@as(usize, 1), d.get("blocks").?.array.len);
    const fake = (try w.store().get(a, Value.cidOf(d.get("blocks").?.array[0]).?)).?;
    try testing.expectEqualStrings("FAKE", Value.bytesOf(fake.get("beef")).?);
    try testing.expect(d.get("chain") == null);
    try testing.expect((try w.head("chain/state")) == null);
    try testing.expectEqual(@as(usize, 0), (try threadsOf(w, try appProg(w, "chain"), null)).len);
    try testing.expect(Value.cidOf((try bodyOf(a, f.answer)).get("state")) == null);
}

test "skein next (K3): the chain app's recheck at COMMIT refuses — exactly its refusal, nothing written" {
    const w = try stageWorld();
    defer w.deinit();
    const a = w.a();
    // The same BEEF checked twice before either commits: both READY; the second's recheck refuses.
    const c1 = try w.check(try plain(a, "/door1", "BEEF-dup"));
    const c2 = try w.check(try plain(a, "/door2", try beefsBody(a, &.{"BEEF-dup"})));
    try testing.expect(c1 == .ready and c2 == .ready);
    try testing.expect((try w.commit(c1.ready)) == .committed);
    const tip = try w.tip();
    const state = (try w.head("chain/state")).?;
    const o = try w.commit(c2.ready);
    try testing.expect(o == .refused);
    try testing.expectEqual(@as(i128, 409), o.refused.status);
    try testing.expectEqualStrings("ERR_SPENT", o.refused.code.?);
    try testing.expectEqualStrings("recorded already (the stand-in's switch)", o.refused.reason);
    try testing.expectEqualSlices(u8, tip, try w.tip());
    try testing.expectEqualSlices(u8, state, (try w.head("chain/state")).?);
}

test "skein next (K3, ruling 2): a record that does not finish fails the COMMIT — nothing of it written (no entry, no record step, no handler); the kernel writes nothing more; a fresh writer goes on and commits what follows" {
    const w = try stageWorld();
    defer w.deinit();
    const a = w.a();
    const tip = try a.dupe(u8, try w.tip());
    const keys = try keyDump(a, w.mem.backend());
    const c = try w.check(try plain(a, "/door1", "FAIL-one"));
    try testing.expect(c == .ready);
    const o = try w.commit(c.ready);
    try testing.expect(o == .failed);
    try testing.expectEqual(error.ChainStage, o.failed.err);
    try testing.expectEqualStrings(scheduler.FAILED_NOT_APPENDED, Value.str((try scheduler.failedValue(a)).get("code")).?);
    // Nothing written: the log, the keys, the pointer as before; no record step, no handler.
    try testing.expectEqualSlices(u8, tip, try w.tip());
    try testing.expectEqualSlices(u8, tip, w.mem.ptr().?);
    try testing.expectEqualStrings(keys, try keyDump(a, w.mem.backend()));
    try testing.expect((try w.head("chain/state")) == null);
    try testing.expectEqual(error.ChainStage, w.rt.failed.?);
    // This kernel writes nothing more: a later COMMIT answers the failure.
    const later = try w.check(try plain(a, "/door2", try beefsBody(a, &.{"BEEF-later"})));
    try testing.expect((try w.commit(later.ready)) == .failed);
    try testing.expectEqualSlices(u8, tip, w.mem.ptr().?);
    // A fresh writer (the host's retry): the failing record fails again, nothing written; a good one commits.
    var k = Kern{ .run = w.run };
    try testing.expect((try k.openWriter(w.mem.backend(), Kern.writerPeers(w))) == null);
    defer k.close();
    const again = try k.rt().commit(a, (try k.rt().check(a, try w.arrival(try plain(a, "/door1", "FAIL-one"), 0))).ready);
    try testing.expect(again == .failed);
    try testing.expectEqualSlices(u8, tip, w.mem.ptr().?);
    k.close();
    try testing.expect((try k.openWriter(w.mem.backend(), Kern.writerPeers(w))) == null);
    const good = try k.rt().commit(a, (try k.rt().check(a, try w.arrival(try plain(a, "/door2", try beefsBody(a, &.{"BEEF-later"})), 0))).ready);
    try testing.expect(good == .committed);
    try testing.expectEqualSlices(u8, good.committed.entry, w.mem.ptr().?);
    try testing.expectEqualSlices(u8, tip, Value.cidOf((try k.store().get(a, good.committed.entry)).?.get("prev")).?);
}

test "skein next (K3): a failing handler after a good record — the entry stays, the chain state moved, the cursor moves (as any failing handler)" {
    const w = try stageWorld();
    defer w.deinit();
    const a = w.a();
    const c = try w.arrive(try plain(a, "/door2fail", try beefsBody(a, &.{"BEEF-F"})));
    try testing.expectEqualStrings("errored", c.state);
    try testing.expectEqual(@as(i128, 500), c.answer.?.status);
    try testing.expectEqualSlices(u8, c.entry, try w.tip());
    const p = Value.cidOf((try doorOf(w, c.entry)).get("chain").?.array[0].get("beef")).?;
    try testing.expect(hasCid(try recordedPointers(w), p));
    try testing.expect(w.rt.failed == null);
    try testing.expectEqual(Value.intOf((try w.store().get(a, c.entry)).?.get("n")).? + 1, w.rt.cursor);
    _ = try w.arrive(try plain(a, "/door1", "BEEF-after")); // the instance goes on
}

test "skein next (K3): an event row whose check validates — captured as a request's, door.chain written, recorded before its handler" {
    const w = try stageWorld();
    defer w.deinit();
    const a = w.a();
    var ev = cbor.MapBuilder.init(a);
    try ev.put("kind", S("deploy"));
    try ev.put("beefs", .{ .array = try a.dupe(Value, &.{.{ .bytes = "BEEF-event" }}) });
    var arr = cbor.MapBuilder.init(a);
    try arr.put("event", ev.value());
    try arr.put("name", S("caller/ev"));
    try arr.put("time", try stamp(a, 50));
    const c = try w.rt.check(a, arr.value());
    try testing.expect(c == .ready);
    try testing.expectEqual(@as(usize, 1), c.ready.get("chain").?.array.len);
    const o = try w.commit(c.ready);
    try testing.expect(o == .committed);
    const d = try doorOf(w, o.committed.entry);
    const p = Value.cidOf(d.get("chain").?.array[0].get("beef")).?;
    try testing.expect(hasCid(d.get("blocks").?.array, p));
    try testing.expect(hasCid(try recordedPointers(w), p));
    try testing.expectEqual(@as(usize, 1), (try threadsOf(w, try appProg(w, "chain"), o.committed.entry)).len);
    try testing.expectEqual(@as(usize, 1), (try threadsOf(w, try appProg(w, "caller"), o.committed.entry)).len);
}

test "skein next (K3): a replay of a log with chain-stage entries — the record applied again from door.chain — and a rebuild in place reproduce the same keys" {
    const w = try stageWorld();
    defer w.deinit();
    const a = w.a();
    _ = try w.arrive(try plain(a, "/door1", "BEEF-r1"));
    _ = try w.arrive(try plain(a, "/door2", try beefsBody(a, &.{ "BEEF-r2", "BEEF-r3" })));
    _ = try w.arrive(try plain(a, "/fakeptr", "x"));
    _ = try w.arrive(try plain(a, "/door2fail", try beefsBody(a, &.{"BEEF-r4"})));
    _ = try w.arriveAt(try plain(a, "/@t/door1", "BEEF-r5"), 3);
    try w.expectReplayAndRebuildSame();
}

// ---------------------------------------------------------------- WP-K1: a kernel opened, closed, opened again

/// A kernel as a host pools it (WP-K1): a runner kept across opens, and at most one session over an
/// index it made from a store backend (as web.zig's WebStore does).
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
        return .{ .ctx = w, .wallet = World.wallet_, .on_answer = World.onAnswer, .say = World.say };
    }
    fn viewPeers(w: *World) scheduler.Peers {
        return .{ .ctx = w, .wallet = World.wallet_, .say = World.say, .chain = World.chain_, .facts = World.facts_ };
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
fn arrivalAt(a: std.mem.Allocator, rec: Value, n: i64) !Value {
    var m = cbor.MapBuilder.init(a);
    try m.put("request", rec);
    try m.put("time", try stamp(a, n));
    return m.value();
}

/// The threads of program `prog` started by `entry`, read through `s`.
fn threadsIn(a: std.mem.Allocator, s: @import("store.zig").Store, prog: []const u8, entry: []const u8) ![][]const u8 {
    var out = std.array_list.Managed([]const u8).init(a);
    for (try s.threads(a)) |t| {
        const o = (try s.get(a, t)) orelse continue;
        if (!std.mem.eql(u8, Value.cidOf(o.get("program")) orelse "", prog)) continue;
        if (!std.mem.eql(u8, Value.cidOf(o.get("input")) orelse "", entry)) continue;
        try out.append(t);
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

test "WP-K1: a view made at P while the writer commits past it — the view checks against P's routes, grants and unique map (its snapshot); the view refuses every op that writes" {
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
    // The unique map: the admitted request is a replay on the writer, not on the view.
    const again = try arrivalAt(a, once, 12);
    try testing.expectEqual(@as(i128, 409), (try x.rt.check(a, again)).refused.status);
    try testing.expect((try v.check(a, again)) == .ready);
    // The view's routes are P's: equal to the other view's at P, and without /added.
    const rows_v = (try dispatch.current(a, k.store())).?;
    try testing.expectEqualSlices(u8, try cbor.encode(a, try dispatch.valueOf(a, (try dispatch.current(a, f.store())).?)), try cbor.encode(a, try dispatch.valueOf(a, rows_v)));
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
    for ([_][]const u8{ "check", "call", "tip", "get", "has", "head", "genesis", "routes", "state", "idle" }) |op|
        try testing.expect(k.s.?.refusal(op) == null);
    var w2 = Kern{ .run = x.run };
    try testing.expect((try w2.openWriter(x.mem.backend(), Kern.writerPeers(x))) == null);
    defer w2.close();
    for ([_][]const u8{ "commit", "start", "drain", "append", "put", "putblock", "rebuild" }) |op|
        try testing.expect(w2.s.?.refusal(op) == null);
}

test "WP-K1 (format 14): an entry never lands without its processing — a COMMIT on a runtime that does not process (not started) leaves its entry unwritten: the write is refused Unprocessed, nothing of it in the store; a writer opened after finds nothing left over" {
    const x = try world(true);
    defer x.deinit();
    const a = x.a();
    const tip = try a.dupe(u8, x.mem.ptr().?);
    const keys = try keyDump(a, x.mem.backend());
    // A runtime not started: its COMMIT appends into the write and kick does nothing (no write made).
    const rt2 = try scheduler.Runtime.init(testing.allocator, x.store(), x.run, .{ .ctx = x, .wallet = World.wallet_, .say = World.say });
    defer rt2.deinit();
    const c1 = try x.check(try signedBy(a, kk().stranger, "/user", "first", "L1"));
    _ = try rt2.commit(a, c1.ready);
    try testing.expectError(error.Unprocessed, x.store().commit());
    x.store().rollback();
    try testing.expectEqualSlices(u8, tip, x.mem.ptr().?);
    try testing.expectEqualStrings(keys, try keyDump(a, x.mem.backend()));

    var k = Kern{ .run = x.run };
    try testing.expect((try k.openWriter(x.mem.backend(), Kern.writerPeers(x))) == null);
    defer k.close();
    try testing.expect(k.rt().started);
    const n = Value.intOf((try k.store().get(a, tip)).?.get("n")).?;
    try testing.expectEqual(@as(i64, @intCast(n + 1)), k.rt().cursor);
    // The same arrival commits now, after the tip.
    const c2 = try k.rt().check(a, try x.arrival(try signedBy(a, kk().stranger, "/user", "first", "L1"), 0));
    const o2 = try k.rt().commit(a, c2.ready);
    try testing.expect(o2 == .committed);
    try testing.expectEqualSlices(u8, tip, Value.cidOf((try k.store().get(a, o2.committed.entry)).?.get("prev")).?);
    try testing.expectEqual(@as(i64, @intCast(n + 2)), k.rt().cursor);
    try testing.expectEqualStrings("finished", o2.committed.state);
}

test "WP-K1: a close writes nothing — a writer that checked and a view, closed: the pointer and the blocks as they were" {
    const x = try world(true);
    defer x.deinit();
    const a = x.a();
    const p = try a.dupe(u8, x.mem.ptr().?);
    const blocks = x.mem.blocks.count();
    var k = Kern{ .run = x.run };
    try testing.expect((try k.openWriter(x.mem.backend(), Kern.writerPeers(x))) == null);
    try testing.expect((try k.rt().check(a, try x.arrival(try plain(a, "/stored", "kept?"), 0))) == .ready);
    k.close();
    try testing.expect((try k.openView(&x.mem, Kern.viewPeers(x))) == null);
    try testing.expect((try k.rt().check(a, try x.arrival(try plain(a, "/stored", "kept?"), 0))) == .ready);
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

/// The store's state as its pointer names it, read through a fresh read-only index: {tip, cursor}.
fn atPointer(a: std.mem.Allocator, m: *Mem) !struct { tip: []u8, cursor: i64 } {
    const ix = try index.Index.init(testing.allocator, m.backend(), true);
    defer ix.deinit();
    try testing.expect(try ix.load());
    return .{ .tip = (try ix.store().logTip(a)).?, .cursor = try ix.store().cursorGet() };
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

test "WP-K2: a COMMIT whose write finds `log` moved fails — nothing of it in the log or the keys (ERR_NOT_APPENDED), the other writer's state kept, nothing emitted or answered; the kernel then answers that failure to every later COMMIT and writes nothing more" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    w.rt.peers.emit = World.emit_;
    const c = try w.check(try signedBy(a, kk().stranger, "/ping", "", "k2e1")); // its step emits a fact
    try testing.expect(c == .ready);
    const theirs = try otherWriterMoves(a, &w.mem);
    const keys = try keyDump(a, w.mem.backend());
    const moves = w.mem.moved.items.len;
    const answered = w.answered.items.len;
    const o = try w.commit(c.ready);
    try testing.expect(o == .failed);
    try testing.expectEqual(error.PointerMoved, o.failed.err);
    try testing.expectEqualSlices(u8, theirs, w.mem.ptr().?);
    try testing.expectEqual(moves, w.mem.moved.items.len);
    try testing.expectEqualSlices(u8, theirs, (try atPointer(a, &w.mem)).tip);
    try testing.expectEqualStrings(keys, try keyDump(a, w.mem.backend()));
    try testing.expectEqual(@as(usize, 0), w.emits);
    try testing.expectEqual(answered, w.answered.items.len);
    try testing.expectEqual(error.PointerMoved, w.rt.failed.?);
    try testing.expectEqualStrings(scheduler.FAILED_NOT_APPENDED, Value.str((try scheduler.failedValue(a)).get("code")).?);
    // Inert: a later COMMIT answers the kept failure (nothing of it appended), kick writes nothing.
    const c2 = try w.check(try signedBy(a, kk().stranger, "/user", "later", "k2e2"));
    const o2 = try w.commit(c2.ready);
    try testing.expect(o2 == .failed and o2.failed.err == error.PointerMoved);
    w.rt.kick();
    try testing.expectEqual(moves, w.mem.moved.items.len);
    try testing.expectError(error.PointerMoved, w.rt.appendGenesis(a, .null));
    // A store failure at the entry save is the same case, under its own name.
    const x = try world(true);
    defer x.deinit();
    const cx = try x.check(try signedBy(a, kk().stranger, "/user", "x", "k2e3"));
    x.mem.refuse_at = x.mem.moved.items.len;
    x.mem.refuse_with = error.Store;
    const ox = try x.commit(cx.ready);
    try testing.expect(ox == .failed and ox.failed.err == error.Store);
    try testing.expect(x.mem.keys.batch == null); // the write's keys dropped
}

test "WP-K2 (format 14): a COMMIT whose one write is refused writes nothing — no entry, no processing, nothing emitted; a fresh writer's COMMIT of the same READY (the host's one retry) lands entry and processing together" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    w.rt.peers.emit = World.emit_;
    const tip = try a.dupe(u8, w.mem.ptr().?);
    const keys = try keyDump(a, w.mem.backend());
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
    try testing.expectEqual(@as(usize, 0), w.emits);

    // A fresh writer: the same READY commits — the entry and its processing in one write (its fact emitted then).
    var k = Kern{ .run = w.run };
    var peers = Kern.writerPeers(w);
    peers.emit = World.emit_;
    try testing.expect((try k.openWriter(w.mem.backend(), peers)) == null);
    defer k.close();
    const o3 = try k.rt().commit(a, c.ready);
    try testing.expect(o3 == .committed);
    try testing.expectEqualSlices(u8, tip, Value.cidOf((try k.store().get(a, o3.committed.entry)).?.get("prev")).?);
    try testing.expectEqualSlices(u8, o3.committed.entry, w.mem.ptr().?);
    try testing.expect(w.emits >= 1);
    try testing.expectEqual(moves + 1, w.mem.moved.items.len);
}

test "WP-K2 (PINNED, format 14): a COMMIT moves `log` exactly once — to its entry, in the write that holds the entry's processing (the cursor past it)" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    const moves = w.mem.moved.items.len;
    const c = try w.arrive(try signedBy(a, kk().stranger, "/user", "pinned", "k2s1"));
    try testing.expectEqual(moves + 1, w.mem.moved.items.len);
    try testing.expectEqualSlices(u8, c.entry, w.mem.moved.items[moves]);
    const at = try atPointer(a, &w.mem);
    try testing.expectEqualSlices(u8, c.entry, at.tip);
    const n = Value.intOf((try w.store().get(a, c.entry)).?.get("n")).?;
    try testing.expectEqual(@as(i64, @intCast(n + 1)), at.cursor);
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

fn bootArgs(a: std.mem.Allocator, image: []const br.File, apps: []const br.AppFiles, network: ?[]const u8) !Value {
    var m = cbor.MapBuilder.init(a);
    try m.put("image", try filesValue(a, image));
    var am = cbor.MapBuilder.init(a);
    for (apps) |x| try am.put(x.entry, try filesValue(a, x.files));
    try m.put("apps", am.value());
    try m.put("identity", .{ .bytes = &bt.identity });
    try m.put("handle", cbor.string("a"));
    try m.put("domain", cbor.string("localhost"));
    if (network) |n| try m.put("network", cbor.string(n));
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
    const rows = (try dispatch.current(a, k.store())) orelse &.{};
    const out = try a.alloc([]const u8, rows.len);
    for (rows, out) |x, *o| o.* = try std.fmt.allocPrint(a, "{s} {s}", .{ @tagName(x.kind), x.key });
    return out;
}

fn expectWriterAt(a: std.mem.Allocator, k: *Kern, dst: *Mem, ans: session.Answer) !void {
    try testing.expect((try k.openWriter(dst.backend(), .{ .ctx = dst })) == null);
    try testing.expectEqual(@as(i64, 1), try k.store().cursorGet());
    try testing.expectEqualSlices(u8, ans.entry, (try k.store().logTip(a)).?);
    try testing.expectEqualSlices(u8, ans.tree, (try k.store().headTree(a, "main")).?);
    const g = (try logm.genesisOf(a, k.store()));
    try testing.expectEqualSlices(u8, ans.genesis, try cbor.cidOfValue(a, g));
}

test "K6b-1 skein_boot: the default image alone and the node image — booted, opened: routes, heads, genesis, no grants" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    var k = try Kern.fresh();
    var src = bt.Mem.init(a);

    // The default image alone.
    var d1 = Mem.init(testing.allocator);
    defer d1.deinit();
    var img = try bt.image(a, &src, null);
    const x1 = try booted(try bootInto(a, k.run, &d1, &src, try bootArgs(a, img.items(), &.{}, null)));
    try testing.expectEqual(@as(usize, 0), x1.apps.len);
    try testing.expect(!x1.own_chain);
    try testing.expectEqualStrings("d626899d22cf53741fbf0b2a937d5bc82d57d96d", try std.fmt.allocPrint(a, "{x}", .{@import("tree.zig").gitDigest(x1.tree).?}));
    try testing.expectEqual(@as(usize, 1), d1.moved.items.len); // one write: entry 0 and its processing
    try expectWriterAt(a, &k, &d1, x1);
    const want1 = [_][]const u8{ "request /kernel/objects", "request /kernel/head", "request /kernel/route", "request /kernel/grant", "request /kernel/claim" };
    const got1 = try routeKeys(a, &k);
    try testing.expectEqual(want1.len, got1.len);
    for (want1, got1) |w, g| try testing.expectEqualStrings(w, g);
    try testing.expect(!grants.hasRoot(try grants.load(a, k.store())));
    k.close();

    // The node image: the chain app, regtest.
    var d2 = Mem.init(testing.allocator);
    defer d2.deinit();
    var node = try bt.image(a, &src, "{\"install\": [\"../chain\"]}");
    const chain = try bt.entry(a, &src, "chain");
    const x2 = try booted(try bootInto(a, k.run, &d2, &src, try bootArgs(a, node.items(), &.{chain}, "regtest")));
    try testing.expect(x2.own_chain);
    try testing.expectEqual(@as(usize, 1), x2.apps.len);
    try testing.expectEqualStrings("chain", x2.apps[0]);
    try expectWriterAt(a, &k, &d2, x2);
    const got2 = try routeKeys(a, &k);
    try testing.expectEqual(@as(usize, 8), got2.len);
    try testing.expectEqualStrings("event chain", got2[5]);
    try testing.expectEqualStrings("event chain/proof", got2[6]);
    try testing.expectEqualStrings("request /chain/rejected", got2[7]);
    const rec_cid = (try k.store().headTree(a, "chain/app")).?;
    const rec = k.store().getOpt(a, rec_cid).?;
    try testing.expectEqualStrings("app", Value.str(rec.get("kind")).?);
    const prog = k.store().getOpt(a, rec.get("programs").?.get("chain").?.cid).?;
    try testing.expect(try k.store().has(prog.get("code").?.get("wasm").?.cid));
    try testing.expect(try k.store().has(rec.get("tree").?.cid));
    const g2 = try logm.genesisOf(a, k.store());
    try testing.expectEqualStrings("regtest", Value.str(g2.get("defaults").?.get("walletNetwork")).?);
    k.close();
}

test "K6b-2 skein_boot: the overlay as it is today, and chain + signer + wallet + swap with a root row — rows, programs, calls, services" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    var k = try Kern.fresh();
    var src = bt.Mem.init(a);

    var d1 = Mem.init(testing.allocator);
    defer d1.deinit();
    const chain = try bt.entry(a, &src, "chain");
    const overlay = try bt.entry(a, &src, "overlay");
    var img = try bt.image(a, &src, "{\"install\": [\"../chain\", \"../overlay\"]}");
    const x1 = try booted(try bootInto(a, k.run, &d1, &src, try bootArgs(a, img.items(), &.{ chain, overlay }, null)));
    try testing.expectEqual(@as(usize, 2), x1.apps.len);
    try testing.expectEqualStrings("overlay", x1.apps[1]);
    try expectWriterAt(a, &k, &d1, x1);
    const keys = try routeKeys(a, &k);
    try testing.expectEqual(@as(usize, 23), keys.len);
    try testing.expectEqualStrings("request /overlay/submit", keys[8]);
    const rec = k.store().getOpt(a, (try k.store().headTree(a, "overlay/app")).?).?;
    try testing.expectEqual(@as(usize, 4), rec.get("programs").?.map.len);
    for (rec.get("programs").?.map) |p| {
        const pr = k.store().getOpt(a, p.value.cid).?;
        try testing.expect(try k.store().has(pr.get("code").?.get("wasm").?.cid));
    }
    k.close();

    var d2 = Mem.init(testing.allocator);
    defer d2.deinit();
    const apps = [_]br.AppFiles{ chain, try bt.entry(a, &src, "signer"), try bt.entry(a, &src, "wallet"), try bt.entry(a, &src, "swap") };
    var swap = try bt.image(a, &src,
        \\{"install": ["../chain", "../signer", "../wallet", "../swap"],
        \\ "routes": [{"kind": "read", "path": "/", "prefix": true, "role": "anyone", "handler": "amm.config.serve", "root": "www", "index": "index.html"}]}
    );
    const x2 = try booted(try bootInto(a, k.run, &d2, &src, try bootArgs(a, swap.items(), &apps, null)));
    try expectWriterAt(a, &k, &d2, x2);
    const grec = try grants.load(a, k.store());
    try testing.expect(grants.mayCall(grec, "amm", "signer", "*"));
    try testing.expect(grants.mayCall(grec, "amm", "wallet", "bsv"));
    try testing.expect(grants.holdsService(grec, "signer", "signer"));
    try testing.expect(!grants.holdsService(grec, "amm", "chain"));
    const rows = (try dispatch.current(a, k.store())).?;
    const last = rows[rows.len - 1].value;
    try testing.expectEqualStrings("www", Value.str(last.get("root")).?);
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
    const args = try bootArgs(a, img.items(), &.{}, "test");

    var d1 = Mem.init(testing.allocator);
    defer d1.deinit();
    const x1 = try booted(try bootInto(a, k.run, &d1, &src, args));
    try expectWriterAt(a, &k, &d1, x1);
    const root = grants.holders(try grants.load(a, k.store()), "root");
    try testing.expectEqual(@as(usize, 2), root.len);
    try testing.expectEqual(@as(u8, 0x02), root[0].bytes[0]); // byte order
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
    var img = try bt.image(a, &src, "{\"install\": [\"../chain\"]}");
    try img.add("node_modules/x", "ignored by the image rule");
    try img.add(".git", "gitdir: elsewhere");
    const ignored_blob = img.items()[img.items().len - 2].blob;
    const dotgit_blob = img.items()[img.items().len - 1].blob;
    const stray = try src.blob(a, "a block the host put that no file names");
    const chain = try bt.entry(a, &src, "chain");
    const in: br.Input = .{ .image = img.items(), .apps = &.{chain}, .identity = &bt.identity, .handle = "a", .domain = "localhost", .time = .{ .sec = BOOT_TIME[0], .nsec = BOOT_TIME[1] } };
    const p = switch (try br.plan(a, in, src.source())) {
        .ok => |x| x,
        else => return error.TestUnexpectedResult,
    };
    const src_count = src.map.count();

    var d = Mem.init(testing.allocator);
    defer d.deinit();
    _ = try booted(try bootInto(a, k.run, &d, &src, try bootArgs(a, img.items(), &.{chain}, null)));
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
    var k = try Kern.fresh();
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
    try cases.append(.{ .args = try bootArgs(a, missing.items(), &.{}, null), .want = "blob" });
    // No etc/routes.json; a gone form.
    var none = bt.Files.init(a, &src);
    try none.add("SOUL.md", "x");
    try cases.append(.{ .args = try bootArgs(a, none.items(), &.{}, null), .want = "etc/routes.json: missing" });
    var gone = try bt.image(a, &src, null);
    try gone.add("etc/dispatch.json", "[]");
    try cases.append(.{ .args = try bootArgs(a, gone.items(), &.{}, null), .want = "etc/dispatch.json: the old form is gone" });
    // An unmet requires (the overlay before chain).
    var before = try bt.image(a, &src, "{\"install\": [\"../overlay\", \"../chain\"]}");
    try cases.append(.{ .args = try bootArgs(a, before.items(), &.{ overlay, chain }, null), .want = "requires chain/1" });
    // An inside entry given in apps.
    var inside = try bt.image(a, &src, "{\"install\": [\"apps/x\"]}");
    try inside.addAll(try bt.app(a, &src, "{}", &.{}));
    for (inside.list.items[inside.list.items.len - 1 ..]) |*f| f.path = "apps/x/etc/app.json";
    try cases.append(.{ .args = try bootArgs(a, inside.items(), &.{.{ .entry = "apps/x", .files = chain.files }}, null), .want = "is inside the image" });
    // A bad identity.
    const good = try bootArgs(a, img.items(), &.{ chain, overlay }, null);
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

    // FLIPPED by WP-K5 (with WP-K4's rows): the A5-shaped overlay boots — no app chain, its handler-less
    // rows in `routes` in the fixture's order, the overlay holding the chain service.
    {
        const a5 = try bt.entry(a, &src, "overlay-a5");
        var a5img = try bt.image(a, &src, "{\"install\": [\"../overlay-a5\"]}");
        var d5 = Mem.init(testing.allocator);
        defer d5.deinit();
        const x5 = try booted(try bootInto(a, k.run, &d5, &src, try bootArgs(a, a5img.items(), &.{a5}, null)));
        try testing.expect(!x5.own_chain);
        try expectWriterAt(a, &k, &d5, x5);
        const keys = try routeKeys(a, &k);
        try testing.expectEqual(@as(usize, 5 + bt.a5_keys.len), keys.len);
        const rows = (try dispatch.current(a, k.store())).?;
        for (bt.a5_keys, rows[5..]) |w, r| {
            const kd = @import("boot_manifest.zig").Key.of(r.value);
            try testing.expectEqualStrings(w, try kd.show(a));
        }
        try testing.expect(rows[5].handlerLess() and rows[6].handlerLess());
        try testing.expectEqualStrings("overlay/chain", rows[5].callback.?);
        try testing.expect(grants.holdsService(try grants.load(a, k.store()), "overlay", grants.CHAIN));
        k.close();
    }

    // A need: nothing written; given the files, the same call makes the instance.
    var d = Mem.init(testing.allocator);
    defer d.deinit();
    switch (try bootInto(a, k.run, &d, &src, try bootArgs(a, img.items(), &.{chain}, null))) {
        .need => |n| {
            try testing.expectEqual(@as(usize, 1), n.len);
            try testing.expectEqualStrings("../overlay", n[0]);
        },
        else => return error.TestUnexpectedResult,
    }
    try testing.expect(d.ptr() == null);
    try testing.expectEqual(@as(u32, 0), d.blocks.count());
    _ = try booted(try bootInto(a, k.run, &d, &src, try bootArgs(a, img.items(), &.{ chain, overlay }, null)));

    // dst holds an instance: refused, its pointer and blocks unchanged.
    const ptr = try a.dupe(u8, d.ptr().?);
    const count = d.blocks.count();
    switch (try bootInto(a, k.run, &d, &src, try bootArgs(a, img.items(), &.{ chain, overlay }, null))) {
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
    const args = try bootArgs(a, img.items(), &.{}, null);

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

// ---------------------------------------------------------------- WP-K4: the service channel, the marker

/// The rows of a K4 instance: today's, a callback event row taking the chain service (`next/svc`,
/// with a check) and a second (`next/svc2`), a service request row (the node's register row's
/// shape), and request rows with no handler.
fn k4World() !*World {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    var rows = std.array_list.Managed(Value).init(a);
    try rows.appendSlice(try startRows(a));
    try rows.appendSlice(&.{
        try row(a, &.{ .{ "kind", S("event") }, .{ "name", S("next/svc") }, .{ "service", S("chain") }, .{ "checks", try strs(a, &.{"next.main.pass"}) }, .{ "handler", S("next.main.event") } }),
        try row(a, &.{ .{ "kind", S("event") }, .{ "name", S("next/svc2") }, .{ "service", S("chain") }, .{ "handler", S("next.main.event") } }),
        try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/register") }, .{ "role", S("anyone") }, .{ "service", S("chain") }, .{ "checks", try strs(a, &.{"next.main.pass"}) }, .{ "handler", S("next.main.handle") } }),
        try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/submit") }, .{ "role", S("anyone") }, .{ "checks", try strs(a, &.{"next.main.pass"}) }, .{ "callback", S("next/svc") }, .{ "answer", S("/read/submitted") } }),
        try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/submit-bad") }, .{ "role", S("anyone") }, .{ "checks", try strs(a, &.{"next.main.pass"}) }, .{ "callback", S("next/ev") } }),
        try row(a, &.{ .{ "kind", S("request") }, .{ "path", S("/submit-refused") }, .{ "role", S("anyone") }, .{ "checks", try strs(a, &.{"next.main.reject"}) }, .{ "callback", S("next/svc") } }),
    });
    return World.init(testing.allocator, rows.items, true);
}

/// The node's thread (any CID: a place's `thread` orders nothing).
fn nodeThread(a: std.mem.Allocator) ![]u8 {
    var m = cbor.MapBuilder.init(a);
    try m.put("kind", S("thread"));
    try m.put("of", S("the node"));
    return cbor.cidOfValue(a, m.value());
}

fn placeV(a: std.mem.Allocator, s: i64, i: i64) !Value {
    var m = cbor.MapBuilder.init(a);
    try m.put("s", cbor.int(s));
    try m.put("i", cbor.int(i));
    try m.put("thread", cbor.cidv(try nodeThread(a)));
    return m.value();
}

/// A raw block for an event to carry: its CID and bytes.
fn rawBlock(a: std.mem.Allocator, text: []const u8) !scheduler.Runtime.Carried {
    const bytes = try a.dupe(u8, text);
    return .{ .cid = try cidm.ofRaw(a, bytes), .bytes = bytes };
}

const SvcOpts = struct { flagged: bool = true, place: ?Value = null, blocks: []const scheduler.Runtime.Carried = &.{}, name: []const u8 = "next/svc" };

/// The arrival the host builds for a node's event: {event, name, time, service, place, blocks}.
fn svcEvent(w: *World, s: i64, i: i64, o: SvcOpts) !Value {
    const a = w.a();
    var ev = cbor.MapBuilder.init(a);
    try ev.put("kind", S("event"));
    try ev.put("app", S("chain"));
    try ev.put("event", S("chain/watch/t/next/svc"));
    try ev.put("v", cbor.int(s * 1000 + i));
    var m = cbor.MapBuilder.init(a);
    try m.put("event", ev.value());
    try m.put("name", S(o.name));
    try m.put("time", try stamp(a, w.n));
    w.n += 1;
    if (o.flagged) try m.put("service", S("chain"));
    if (o.place) |p| try m.put("place", p) else if (o.flagged) try m.put("place", try placeV(a, s, i));
    if (o.blocks.len > 0) {
        const bs = try a.alloc(Value, o.blocks.len);
        for (o.blocks, bs) |b, *x| {
            var bm = cbor.MapBuilder.init(a);
            try bm.put("cid", cbor.cidv(b.cid));
            try bm.put("bytes", .{ .bytes = b.bytes });
            x.* = bm.value();
        }
        try m.put("blocks", .{ .array = bs });
    }
    return m.value();
}

/// A map with `key` set to `v` (null: removed).
fn withKey(a: std.mem.Allocator, m: Value, key: []const u8, v: ?Value) !Value {
    var b = cbor.MapBuilder.init(a);
    for (m.map) |e| if (!std.mem.eql(u8, e.key, key)) try b.put(e.key, e.value);
    if (v) |x| try b.put(key, x);
    return b.value();
}

fn refusedWith(c: scheduler.Runtime.CheckOut, status: i128, code: []const u8) !void {
    if (c != .refused) {
        std.debug.print("not refused: {s}\n", .{@tagName(c)});
        if (c == .invalid) std.debug.print("invalid: {s}\n", .{c.invalid});
        return error.TestUnexpectedResult;
    }
    try testing.expectEqual(status, c.refused.status);
    try testing.expectEqualStrings(code, c.refused.code.?);
}

fn markerOf(w: *World, name: []const u8) !?i64 {
    const d = (try w.store().delivered(w.a(), name)) orelse return null;
    return d.place.s;
}

test "WP-K4: a service event — flagged, with its place and blocks — enters its service row; READY carries the service and the place; COMMIT writes the blocks, the door lists them and names the place; the marker is that place" {
    const w = try k4World();
    defer w.deinit();
    const a = w.a();
    const b1 = try rawBlock(a, "tx one");
    const b2 = try rawBlock(a, "tx two");
    try testing.expect(!(try w.store().has(b1.cid)));
    try testing.expect((try markerOf(w, "next/svc")) == null);
    const c = try w.rt.check(a, try svcEvent(w, 5, 1, .{ .blocks = &.{ b1, b2, b1 } }));
    try testing.expect(c == .ready);
    try testing.expectEqualStrings("chain", Value.str(c.ready.get("service")).?);
    try testing.expectEqual(@as(i128, 5), Value.intOf(c.ready.get("place").?.get("s")).?);
    try testing.expectEqual(@as(usize, 2), c.ready.get("blocks").?.array.len);
    const o = try w.commit(c.ready);
    try testing.expect(o == .committed);
    try testing.expect(try w.store().has(b1.cid));
    try testing.expect(try w.store().has(b2.cid));
    const e = (try w.store().get(a, o.committed.entry)).?;
    const d = e.get("door").?;
    try testing.expectEqualSlices(u8, b1.cid, Value.cidOf(d.get("blocks").?.array[0]).?);
    try testing.expectEqualSlices(u8, b2.cid, Value.cidOf(d.get("blocks").?.array[1]).?);
    try testing.expectEqual(@as(i128, 5), Value.intOf(d.get("place").?.get("s")).?);
    try testing.expectEqual(@as(i128, 1), Value.intOf(d.get("place").?.get("i")).?);
    try testing.expect(d.get("service") == null); // the door's row names it
    try testing.expectEqualStrings("chain", Value.str(d.get("row").?.get("service")).?);
    // The callback row's handler ran on it.
    try testing.expectEqualSlices(u8, Value.cidOf(e.get("event")).?, (try w.head("next/event")).?);
    const m = (try w.store().delivered(a, "next/svc")).?;
    try testing.expectEqual(@as(i64, 5), m.place.s);
    try testing.expectEqual(@as(i64, 1), m.place.i);
    try testing.expectEqualSlices(u8, o.committed.entry, m.entry);
}

test "WP-K4: the service gate, both ways — 403 ERR_SERVICE, nothing written" {
    const w = try k4World();
    defer w.deinit();
    const a = w.a();
    const tip = try w.tip();
    const blocks = w.mem.blocks.count();
    // A service row takes no arrival that is not flagged (an event; a request at the register row).
    try refusedWith(try w.rt.check(a, try svcEvent(w, 5, 0, .{ .flagged = false })), 403, scheduler.ERR_SERVICE);
    try refusedWith(try w.check(try plain(a, "/register", "beef")), 403, scheduler.ERR_SERVICE);
    // A flagged arrival enters no ordinary row (an event row, a request row).
    try refusedWith(try w.rt.check(a, try svcEvent(w, 5, 0, .{ .name = "next/ev" })), 403, scheduler.ERR_SERVICE);
    var fr = cbor.MapBuilder.init(a);
    try fr.put("request", try plain(a, "/proven", "x"));
    try fr.put("time", try stamp(a, 50));
    try fr.put("service", S("chain"));
    try refusedWith(try w.rt.check(a, fr.value()), 403, scheduler.ERR_SERVICE);
    try testing.expectEqualSlices(u8, tip, try w.tip());
    try testing.expectEqual(blocks, w.mem.blocks.count());
    // The register row's shape: a flagged request is checked and committed (no place: a request).
    try fr.put("request", try plain(a, "/register", "beef"));
    const c = try w.rt.check(a, fr.value());
    try testing.expect(c == .ready);
    try testing.expectEqualStrings("chain", Value.str(c.ready.get("service")).?);
    try testing.expect(c.ready.get("place") == null);
    try testing.expect((try w.commit(c.ready)) == .committed);
}

test "WP-K4: malformed service arrivals are the host's defect (invalid): blocks without a service or on a request, a bad block hash, a place where none belongs or missing, an unknown service" {
    const w = try k4World();
    defer w.deinit();
    const a = w.a();
    const b1 = try rawBlock(a, "tx one");
    const isInvalid = struct {
        fn f(c: scheduler.Runtime.CheckOut) !void {
            if (c != .invalid) return error.TestUnexpectedResult;
        }
    }.f;
    // blocks without the flag
    try isInvalid(try w.rt.check(a, try svcEvent(w, 5, 0, .{ .flagged = false, .blocks = &.{b1} })));
    // a block whose bytes do not hash to its CID
    try isInvalid(try w.rt.check(a, try svcEvent(w, 5, 0, .{ .blocks = &.{.{ .cid = b1.cid, .bytes = "other" }} })));
    // a place on an event not flagged
    try isInvalid(try w.rt.check(a, try svcEvent(w, 5, 0, .{ .flagged = false, .place = try placeV(a, 5, 0) })));
    // a service event without a place; with a malformed one
    try isInvalid(try w.rt.check(a, try withKey(a, try svcEvent(w, 5, 0, .{}), "place", null)));
    try isInvalid(try w.rt.check(a, try svcEvent(w, 5, 0, .{ .place = try placeV(a, 0, 0) })));
    try isInvalid(try w.rt.check(a, try svcEvent(w, 5, 0, .{ .place = try placeV(a, 5, -1) })));
    try isInvalid(try w.rt.check(a, try svcEvent(w, 5, 0, .{ .place = try withKey(a, try placeV(a, 5, 0), "thread", S("x")) })));
    // an unknown service
    try isInvalid(try w.rt.check(a, try withKey(a, try svcEvent(w, 5, 0, .{}), "service", S("signer"))));
    // a request with blocks or a place
    var bs = cbor.MapBuilder.init(a);
    try bs.put("cid", cbor.cidv(b1.cid));
    try bs.put("bytes", .{ .bytes = b1.bytes });
    var fr = cbor.MapBuilder.init(a);
    try fr.put("request", try plain(a, "/register", "beef"));
    try fr.put("time", try stamp(a, 60));
    try fr.put("service", S("chain"));
    try isInvalid(try w.rt.check(a, try withKey(a, fr.value(), "blocks", .{ .array = try a.dupe(Value, &.{bs.value()}) })));
    try isInvalid(try w.rt.check(a, try withKey(a, fr.value(), "place", try placeV(a, 5, 0))));
}

test "WP-K4: COMMIT checks the READY's service against the row and its place — invalid otherwise, nothing written" {
    const w = try k4World();
    defer w.deinit();
    const a = w.a();
    const c = try w.rt.check(a, try svcEvent(w, 5, 0, .{}));
    try testing.expect(c == .ready);
    const tip = try w.tip();
    const bad = [_]Value{
        try withKey(a, c.ready, "service", null),
        try withKey(a, c.ready, "place", null),
        try withKey(a, c.ready, "place", try placeV(a, 0, 0)),
    };
    for (bad) |r| try testing.expect((try w.commit(r)) == .invalid);
    // A request READY that names a service its row does not take, or a place.
    const rq = try w.check(try plain(a, "/proven", "p"));
    try testing.expect(rq == .ready);
    try testing.expect((try w.commit(try withKey(a, rq.ready, "service", S("chain")))) == .invalid);
    try testing.expect((try w.commit(try withKey(a, rq.ready, "place", try placeV(a, 5, 0)))) == .invalid);
    try testing.expectEqualSlices(u8, tip, try w.tip());
    try testing.expect((try w.commit(c.ready)) == .committed);
}

test "WP-K4: a request row with no handler — its callback must be a service event row; its checks run; then 500 ERR_CHECK (WP-K5 hands the registration on); nothing written; COMMIT never takes one" {
    const w = try k4World();
    defer w.deinit();
    const a = w.a();
    const tip = try w.tip();
    const blocks = w.mem.blocks.count();
    const ok = try w.check(try plain(a, "/submit", "beef"));
    try refusedWith(ok, 500, "ERR_CHECK");
    try testing.expect(std.mem.indexOf(u8, ok.refused.reason, "its checks made none") != null);
    const bad = try w.check(try plain(a, "/submit-bad", "beef"));
    try refusedWith(bad, 500, "ERR_CHECK");
    try testing.expect(std.mem.indexOf(u8, bad.refused.reason, "callback next/ev") != null);
    try refusedWith(try w.check(try plain(a, "/submit-refused", "beef")), 418, "ERR_NO");
    try testing.expectEqualSlices(u8, tip, try w.tip());
    try testing.expectEqual(blocks, w.mem.blocks.count());
    // A READY made by hand for the handler-less row: invalid.
    const rq = try w.check(try plain(a, "/proven", "p"));
    const rows = (try dispatch.current(a, w.store())).?;
    const hl = dispatch.forPath(rows, "/submit").?;
    var forged = try withKey(a, rq.ready, "row", hl.value);
    forged = try withKey(a, forged, "record", try plain(a, "/submit", "p"));
    const o = try w.commit(forged);
    try testing.expect(o == .invalid);
    try testing.expect(std.mem.indexOf(u8, o.invalid, "no handler") != null);
    try testing.expectEqualSlices(u8, tip, try w.tip());
}

test "WP-K4 (the marker): in order; a repeat refused 409 ERR_DELIVERED at CHECK and at COMMIT, nothing written; the same place twice refused; a gap allowed; one marker per callback" {
    const w = try k4World();
    defer w.deinit();
    const a = w.a();
    _ = try w.arriveEv(try svcEvent(w, 5, 0, .{}));
    try testing.expectEqual(@as(?i64, 5), try markerOf(w, "next/svc"));
    // A READY for (7, 0), made before (9, 2) is logged, committed after it: refused at COMMIT.
    const early = try w.rt.check(a, try svcEvent(w, 7, 0, .{}));
    try testing.expect(early == .ready);
    _ = try w.arriveEv(try svcEvent(w, 9, 2, .{})); // a gap (6 … 8) is no fault
    try testing.expectEqual(@as(?i64, 9), try markerOf(w, "next/svc"));
    const tip = try w.tip();
    const ptr = try a.dupe(u8, w.mem.ptr().?);
    const blocks = w.mem.blocks.count();
    const late = try w.commit(early.ready);
    try testing.expect(late == .refused);
    try testing.expectEqual(@as(i128, 409), late.refused.status);
    try testing.expectEqualStrings(scheduler.ERR_DELIVERED, late.refused.code.?);
    // At CHECK: below, equal (the same place again), and below in `i` within the same step.
    try refusedWith(try w.rt.check(a, try svcEvent(w, 5, 0, .{})), 409, scheduler.ERR_DELIVERED);
    try refusedWith(try w.rt.check(a, try svcEvent(w, 9, 2, .{})), 409, scheduler.ERR_DELIVERED);
    try refusedWith(try w.rt.check(a, try svcEvent(w, 9, 1, .{})), 409, scheduler.ERR_DELIVERED);
    try testing.expectEqualSlices(u8, tip, try w.tip());
    try testing.expectEqualSlices(u8, ptr, w.mem.ptr().?);
    try testing.expectEqual(blocks, w.mem.blocks.count());
    // Above in `i` within the same step: taken.
    _ = try w.arriveEv(try svcEvent(w, 9, 3, .{}));
    // Per callback: next/svc2 has its own marker — a place logged for next/svc is new to it.
    try testing.expect((try markerOf(w, "next/svc2")) == null);
    _ = try w.arriveEv(try svcEvent(w, 5, 0, .{ .name = "next/svc2" }));
    try testing.expectEqual(@as(?i64, 5), try markerOf(w, "next/svc2"));
    try testing.expectEqual(@as(i64, 3), (try w.store().delivered(a, "next/svc")).?.place.i);
}

test "WP-K4 (the marker): one write — the entry, its marker and its processing land together; a write that fails leaves the marker where it was; a fresh writer refuses a redelivery of what landed and takes the event that did not" {
    const w = try k4World();
    defer w.deinit();
    const a = w.a();
    const moves = w.mem.moved.items.len;
    try testing.expect((try keyOf(w, "d", "next/svc")) == null); // never taken one: no key
    const e5 = try w.arriveEv(try svcEvent(w, 5, 0, .{}));
    try testing.expectEqual(moves + 1, w.mem.moved.items.len);
    try testing.expectEqualSlices(u8, e5.entry, w.mem.ptr().?);
    try testing.expect((try keyOf(w, "d", "next/svc")) != null); // in the entry's own write

    // The write of the next service event refused: nothing of it, its marker neither.
    const c = try w.rt.check(a, try svcEvent(w, 8, 0, .{}));
    w.mem.refuse_at = w.mem.moved.items.len;
    w.mem.refuse_with = error.Store;
    const o = try w.commit(c.ready);
    try testing.expect(o == .failed);
    w.mem.refuse_at = null;
    // A fresh writer at the pointer: the marker is (5, 0); the redelivery of 5 refused; 8 taken.
    var k = Kern{ .run = w.run };
    try testing.expect((try k.openWriter(w.mem.backend(), Kern.writerPeers(w))) == null);
    defer k.close();
    try testing.expectEqual(@as(i64, 5), (try k.store().delivered(a, "next/svc")).?.place.s);
    try testing.expectEqualSlices(u8, e5.entry, (try k.store().delivered(a, "next/svc")).?.entry);
    const again = try k.rt().check(a, try svcEvent(w, 5, 0, .{}));
    try refusedWith(again, 409, scheduler.ERR_DELIVERED);
    const next = try k.rt().check(a, try svcEvent(w, 8, 0, .{}));
    try testing.expect(next == .ready);
    const on = try k.rt().commit(a, next.ready);
    try testing.expect(on == .committed);
    try testing.expectEqualSlices(u8, e5.entry, Value.cidOf((try k.store().get(a, on.committed.entry)).?.get("prev")).?);
    try testing.expectEqual(@as(i64, 8), (try k.store().delivered(a, "next/svc")).?.place.s);
}

/// The committed value of map `tag`'s key `key` in `w`'s store (a fresh read-only index's view of it), or null.
fn keyOf(w: *World, comptime tag: []const u8, key: []const u8) !?[]u8 {
    const a = w.a();
    const b = w.mem.backend();
    return b.vt.keyGet(b.ctx, a, try std.mem.concat(a, u8, &.{ tag, key }));
}

test "WP-K4 (the marker): read on a view after reopening — the host resumes from it; an instance that never took a service event has none and saves no `delivered` key" {
    const w = try k4World();
    defer w.deinit();
    const a = w.a();
    // Never taken one: null, and no key, also after an ordinary commit.
    _ = try w.arrive(try plain(a, "/proven", "p"));
    try testing.expect((try markerOf(w, "next/svc")) == null);
    try testing.expect((try keyOf(w, "d", "next/svc")) == null);
    _ = try w.arriveEv(try svcEvent(w, 4, 0, .{}));
    _ = try w.arriveEv(try svcEvent(w, 6, 1, .{}));
    // A view at the pointer (another kernel, as the host reads it): the last place.
    var k = Kern{ .run = w.run };
    try testing.expect((try k.openView(&w.mem, Kern.viewPeers(w))) == null);
    const d = (try k.store().delivered(a, "next/svc")).?;
    try testing.expectEqual(@as(i64, 6), d.place.s);
    try testing.expectEqual(@as(i64, 1), d.place.i);
    try testing.expect((try k.store().delivered(a, "next/other")) == null);
    // CHECK on the view refuses what is delivered and takes what follows.
    try refusedWith(try k.rt().check(a, try svcEvent(w, 6, 1, .{})), 409, scheduler.ERR_DELIVERED);
    try testing.expect((try k.rt().check(a, try svcEvent(w, 6, 2, .{}))) == .ready);
    k.close();
    // A new writer: the same.
    try testing.expect((try k.openWriter(w.mem.backend(), Kern.writerPeers(w))) == null);
    defer k.close();
    try refusedWith(try k.rt().check(a, try svcEvent(w, 6, 1, .{})), 409, scheduler.ERR_DELIVERED);
    const c = try k.rt().check(a, try svcEvent(w, 7, 0, .{}));
    try testing.expect((try k.rt().commit(a, c.ready)) == .committed);
    try testing.expectEqual(@as(i64, 7), (try k.store().delivered(a, "next/svc")).?.place.s);
}

test "WP-K4: a replay of a log with service entries, and a rebuild in place, reproduce the same keys — the marker and the carried blocks with it" {
    const w = try k4World();
    defer w.deinit();
    const a = w.a();
    const b1 = try rawBlock(a, "tx one");
    _ = try w.arrive(try plain(a, "/proven", "p"));
    _ = try w.arriveEv(try svcEvent(w, 3, 0, .{ .blocks = &.{b1} }));
    _ = try w.arriveEv(try svcEvent(w, 5, 2, .{ .name = "next/svc2" }));
    _ = try w.arriveEv(try svcEvent(w, 9, 0, .{}));
    // The carried block is in the replay only by the log (the modules alone copied first).
    var mem2 = Mem.init(testing.allocator);
    defer mem2.deinit();
    try w.replayInto(&mem2);
    try testing.expect(mem2.blocks.contains(b1.cid));
    const ix2 = try index.Index.init(testing.allocator, mem2.backend(), true);
    defer ix2.deinit();
    _ = try ix2.load();
    try testing.expectEqual(@as(i64, 9), (try ix2.store().delivered(a, "next/svc")).?.place.s);
    try testing.expectEqual(@as(i64, 5), (try ix2.store().delivered(a, "next/svc2")).?.place.s);
    try w.expectReplayAndRebuildSame();
}

// ---------------------------------------------------------------- WP-K5: the chain service

/// WP-K5: rows over the chain service — handler-less request rows whose checks name `chain.beef`
/// (callback `next/svc`, a service event row of the app `next`), the places it is refused, and rows
/// whose checks, recheck, read handler and step use the `chain` import.
fn k5Rows(a: std.mem.Allocator) ![]const Value {
    var rows = std.array_list.Managed(Value).init(a);
    try rows.appendSlice(try startRows(a));
    const cb = .{ "callback", S("next/svc") };
    const any = .{ "role", S("anyone") };
    const req = .{ "kind", S("request") };
    try rows.appendSlice(&.{
        try row(a, &.{ .{ "kind", S("event") }, .{ "name", S("next/svc") }, .{ "service", S("chain") }, .{ "handler", S("next.main.event") } }),
        try row(a, &.{ req, .{ "path", S("/submit") }, any, .{ "checks", try strs(a, &.{ "next.main.pass", "chain.beef" }) }, cb, .{ "answer", S("/read/submitted") } }),
        try row(a, &.{ req, .{ "path", S("/submit2") }, any, .{ "checks", try strs(a, &.{ "chain.beef", "chain.beef" }) }, cb }),
        try row(a, &.{ req, .{ "path", S("/submit-later") }, any, .{ "checks", try strs(a, &.{ "chain.beef", "next.main.reject" }) }, cb }),
        try row(a, &.{ req, .{ "path", S("/submit-store") }, any, .{ "checks", try strs(a, &.{ "next.main.store", "chain.beef" }) }, cb }),
        try row(a, &.{ req, .{ "path", S("/submit-validate") }, any, .{ "checks", try strs(a, &.{"chain.validate"}) }, cb }),
        try row(a, &.{ req, .{ "path", S("/submit-fake") }, any, .{ "checks", try strs(a, &.{"next.main.fakepass"}) }, cb }),
        try row(a, &.{ req, .{ "path", S("/handled") }, any, .{ "checks", try strs(a, &.{"chain.beef"}) }, .{ "handler", S("next.main.handle") } }),
        try row(a, &.{ req, .{ "path", S("/rechecked") }, any, .{ "checks", try strs(a, &.{"next.main.pass"}) }, .{ "recheck", S("chain.beef") }, .{ "handler", S("next.main.handle") } }),
        try row(a, &.{ .{ "kind", S("event") }, .{ "name", S("next/beefev") }, .{ "checks", try strs(a, &.{"chain.beef"}) }, .{ "handler", S("next.main.event") } }),
        try row(a, &.{ req, .{ "path", S("/state") }, any, .{ "checks", try strs(a, &.{"next.main.chainevents"}) }, .{ "handler", S("next.main.handle") } }),
        try row(a, &.{ req, .{ "path", S("/state-recheck") }, any, .{ "checks", try strs(a, &.{"next.main.pass"}) }, .{ "recheck", S("next.main.chainevents") }, .{ "handler", S("next.main.handle") } }),
        try row(a, &.{ req, .{ "path", S("/state-step") }, any, .{ "checks", try strs(a, &.{"next.main.pass"}) }, .{ "handler", S("next.main.chainstep") } }),
        try row(a, &.{ .{ "kind", S("read") }, .{ "path", S("/state-read") }, any, .{ "handler", S("next.main.chainevents") } }),
    });
    return rows.items;
}

/// `{<app>: ["chain"]}`: the genesis's kernel services.
fn chainGrant(a: std.mem.Allocator, app: []const u8) !Value {
    var m = cbor.MapBuilder.init(a);
    try m.put(app, try strs(a, &.{"chain"}));
    return m.value();
}

/// A world over k5Rows; `granted`: next holds the chain service; `apps`: more apps installed (e.g. chain).
fn k5World(granted: bool, apps: []const []const u8) !*World {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    return World.initFull(testing.allocator, try k5Rows(a), true, apps, if (granted) try chainGrant(a, "next") else null);
}

/// Nothing written since `tip` / `blocks`.
fn expectUnwritten(w: *World, tip: []const u8, blocks: u32) !void {
    try testing.expectEqualSlices(u8, tip, try w.tip());
    try testing.expectEqual(blocks, w.mem.blocks.count());
}

fn refusedNaming(c: scheduler.Runtime.CheckOut, status: i128, code: []const u8, text: []const u8) !void {
    try refusedWith(c, status, code);
    if (std.mem.indexOf(u8, c.refused.reason, text) == null) {
        std.debug.print("reason: {s}\ndoes not name: {s}\n", .{ c.refused.reason, text });
        return error.TestUnexpectedResult;
    }
}

test "WP-K5: a handler-less row's chain.beef asks the host's chain service; CHECK ends with the hand-off — the service's pass exactly as given, the checks, the row; nothing written; the same on a view" {
    const w = try k5World(true, &.{});
    defer w.deinit();
    const a = w.a();
    const tip = try w.tip();
    const blocks = w.mem.blocks.count();
    const c = try w.check(try plain(a, "/submit", "the beef"));
    if (c != .handoff) {
        if (c == .refused) std.debug.print("refused: {s}\n", .{c.refused.reason});
        return error.TestUnexpectedResult;
    }
    const h = c.handoff;
    try testing.expectEqual(@as(usize, 1), h.chain.len);
    try testing.expectEqualSlices(u8, &([_]u8{1} ** 16), h.chain[0].get("ticket").?.bytes);
    try testing.expectEqual(@as(usize, 1), h.chain[0].map.len);
    try testing.expectEqual(@as(usize, 2), h.checks.len);
    try testing.expectEqualStrings("next.main.pass", h.checks[0].string);
    try testing.expectEqualStrings("chain.beef", h.checks[1].string);
    try testing.expect(h.fuel > 0);
    try testing.expectEqualStrings("/submit", Value.str(h.row.get("path")).?);
    try testing.expectEqualStrings("next/svc", Value.str(h.row.get("callback")).?);
    try testing.expectEqualStrings("/read/submitted", Value.str(h.row.get("answer")).?);
    // The one request: {op: "register", body: <the request's body>, callback: <the row's>}.
    try testing.expectEqual(@as(usize, 1), w.chain_asked.items.len);
    const q = try w.asked(0);
    try testing.expectEqual(@as(usize, 3), q.map.len);
    try testing.expectEqualStrings("register", q.get("op").?.string);
    try testing.expectEqualStrings("the beef", q.get("body").?.bytes);
    try testing.expectEqualStrings("next/svc", q.get("callback").?.string);
    try expectUnwritten(w, tip, blocks);
    // The host frame: {handoff: {chain, checks, fuel, row}}.
    const fv = (try scheduler.checkOutValue(a, c)).?.get("handoff").?;
    try testing.expectEqualSlices(u8, try cbor.encode(a, h.chain[0]), try cbor.encode(a, fv.get("chain").?.array[0]));
    try testing.expect(fv.get("row") != null and fv.get("checks") != null and fv.get("fuel") != null and fv.get("principal") == null);
    // The hand-off is not a READY: COMMIT takes it as invalid.
    try testing.expect((try w.commit(fv)) == .invalid);
    try expectUnwritten(w, tip, blocks);
    // Two chain.beef checks: two requests, both passes in order.
    const two = try w.check(try plain(a, "/submit2", "b"));
    try testing.expectEqual(@as(usize, 2), two.handoff.chain.len);
    try testing.expectEqual(@as(u8, 2), two.handoff.chain[0].get("ticket").?.bytes[0]);
    try testing.expectEqual(@as(u8, 3), two.handoff.chain[1].get("ticket").?.bytes[0]);
    // On a view of the same state: the same hand-off.
    var k = try Kern.fresh();
    try testing.expect((try k.openView(&w.mem, Kern.viewPeers(w))) == null);
    defer k.close();
    const v = try k.rt().check(a, try w.arrival(try plain(a, "/submit", "the beef"), 0));
    try testing.expect(v == .handoff);
    try testing.expectEqual(@as(u8, 4), v.handoff.chain[0].get("ticket").?.bytes[0]);
    try expectUnwritten(w, tip, blocks);
}

test "WP-K5: the service's reject is the check's refusal as given; a later check refusing drops the pass; a program's own claimed pass is never kept" {
    const w = try k5World(true, &.{});
    defer w.deinit();
    const a = w.a();
    const tip = try w.tip();
    const blocks = w.mem.blocks.count();
    var rj = cbor.MapBuilder.init(a);
    try rj.put("status", cbor.int(400));
    try rj.put("code", S("ERR_BEEF"));
    try rj.put("reason", S("MissingInput"));
    w.chain_reply = try row(a, &.{.{ "reject", rj.value() }});
    const r = try w.check(try plain(a, "/submit", "x"));
    try refusedWith(r, 400, "ERR_BEEF");
    try testing.expectEqualStrings("MissingInput", r.refused.reason);
    w.chain_reply = null;
    const later = try w.check(try plain(a, "/submit-later", "x"));
    try refusedWith(later, 418, "ERR_NO");
    try testing.expectEqual(@as(usize, 2), w.chain_asked.items.len); // asked, then dropped
    try refusedNaming(try w.check(try plain(a, "/submit-fake", "x")), 500, "ERR_CHECK", "its checks made none");
    try testing.expectEqual(@as(usize, 2), w.chain_asked.items.len);
    try expectUnwritten(w, tip, blocks);
}

test "WP-K5: every wiring fault of the service is 500 ERR_CHECK, nothing kept or written — no grant, a row or a recheck it does not serve, a function but beef, a body not bytes, no service, a failure, a malformed answer" {
    const nog = try k5World(false, &.{});
    defer nog.deinit();
    try refusedNaming(try nog.check(try plain(nog.a(), "/submit", "x")), 500, "ERR_CHECK", "check chain.beef: next does not hold the chain service");
    try testing.expectEqual(@as(usize, 0), nog.chain_asked.items.len);

    const w = try k5World(true, &.{});
    defer w.deinit();
    const a = w.a();
    const tip = try w.tip();
    const blocks = w.mem.blocks.count();
    const only = "only a handler-less row's check reaches the chain service";
    try refusedNaming(try w.check(try plain(a, "/handled", "x")), 500, "ERR_CHECK", only);
    var ev = cbor.MapBuilder.init(a);
    try ev.put("event", try row(a, &.{.{ "kind", S("event") }}));
    try ev.put("name", S("next/beefev"));
    try ev.put("time", try stamp(a, 99));
    try refusedNaming(try w.rt.check(a, ev.value()), 500, "ERR_CHECK", only);
    const rc = try w.check(try plain(a, "/rechecked", "x"));
    const ro = try w.commit(rc.ready);
    try testing.expect(ro == .refused);
    try testing.expectEqual(@as(i128, 500), ro.refused.status);
    try testing.expectEqualStrings("ERR_CHECK", ro.refused.code.?);
    try testing.expect(std.mem.indexOf(u8, ro.refused.reason, "recheck chain.beef: " ++ only) != null);
    try refusedNaming(try w.check(try plain(a, "/submit-validate", "x")), 500, "ERR_CHECK", "check chain.validate: the chain service answers only chain.beef");
    try refusedNaming(try w.check(try plain(a, "/submit-store", "x")), 500, "ERR_CHECK", "the chain service takes the request body's bytes");
    try testing.expectEqual(@as(usize, 0), w.chain_asked.items.len);
    w.chain_fail = "node down";
    try refusedNaming(try w.check(try plain(a, "/submit", "x")), 500, "ERR_CHECK", "check chain.beef: the chain service failed: node down");
    w.chain_fail = null;
    const neither = "answered neither {pass: {ticket}} nor {reject: {status, code?, reason}}";
    const bads = [_]Value{
        S("not a map"),
        try row(a, &.{.{ "pass", try row(a, &.{.{ "ticket", .{ .bytes = "short" } }}) }}),
        try row(a, &.{.{ "pass", try row(a, &.{ .{ "ticket", .{ .bytes = &([_]u8{9} ** 16) } }, .{ "txids", .{ .array = &.{} } } }) }}),
        try row(a, &.{.{ "reject", try row(a, &.{.{ "status", cbor.int(400) }}) }}),
        try row(a, &.{.{ "other", cbor.int(1) }}),
    };
    for (bads) |b| {
        w.chain_reply = b;
        try refusedNaming(try w.check(try plain(a, "/submit", "x")), 500, "ERR_CHECK", neither);
    }
    w.chain_reply = null;
    w.rt.peers.chain = null;
    try refusedNaming(try w.check(try plain(a, "/submit", "x")), 500, "ERR_CHECK", "check chain.beef: this host has no chain service");
    try expectUnwritten(w, tip, blocks);
}

test "WP-K5: an instance with its own app chain and a handler-less row — refused 500 before any check runs, the host not asked" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const w = try World.initFull(testing.allocator, try k5Rows(arena.allocator()), true, &.{"chain"}, try chainGrant(arena.allocator(), "next"));
    defer w.deinit();
    const r = try w.check(try plain(w.a(), "/submit", "x"));
    try refusedNaming(r, 500, "ERR_CHECK", "/submit: a row with no handler, in an instance with its own app chain: that wiring is not built (step 1)");
    try testing.expectEqual(@as(u64, 0), r.refused.fuel);
    try testing.expectEqual(@as(usize, 0), w.chain_asked.items.len);
}

test "WP-K5: root's grant takes the chain service; an unknown service is refused naming the kernel's services" {
    const w = try k5World(false, &.{});
    defer w.deinit();
    const a = w.a();
    var svc = cbor.MapBuilder.init(a);
    try svc.put("caller", S("next"));
    try svc.put("service", S("chain"));
    var gr = cbor.MapBuilder.init(a);
    try gr.put("op", S("add"));
    try gr.put("service", svc.value());
    _ = try w.arrive(try signedBy(a, kk().root, "/kernel/grant", try cbor.encode(a, gr.value()), "g1"));
    try testing.expect(grants.holdsService(try grants.load(a, w.store()), "next", grants.CHAIN));
    try testing.expect(try w.check(try plain(a, "/submit", "x")) == .handoff);
    var bad = cbor.MapBuilder.init(a);
    try bad.put("caller", S("next"));
    try bad.put("service", S("oracle"));
    var gb = cbor.MapBuilder.init(a);
    try gb.put("op", S("add"));
    try gb.put("service", bad.value());
    const r = try w.check(try signedBy(a, kk().root, "/kernel/grant", try cbor.encode(a, gb.value()), "g2"));
    try refusedNaming(r, 400, "ERR_KERNEL_OP", "service \"oracle\": not a kernel service (signer, chain, facts)");
}

// ---------------------------------------------------------------- WP-K9: what an open costs

/// WP-K9: commits of plain `/proven` requests until the log holds `n` entries.
fn growTo(w: *World, n: usize) !void {
    const a = w.a();
    while (true) {
        const tip = (try w.store().get(a, try w.tip())).?;
        if (Value.intOf(tip.get("n")).? + 1 >= n) return;
        _ = try w.arrive(try plain(a, "/proven", "k9"));
    }
}

/// WP-K9: the blocks a fresh writer's open and close read over `w`'s store.
fn openReads(w: *World) !usize {
    var k = Kern{ .run = w.run };
    const before = w.mem.gets;
    try testing.expect((try k.openWriter(w.mem.backend(), Kern.writerPeers(w))) == null);
    k.close();
    return w.mem.gets - before;
}

/// WP-K9: the bound on the blocks a writer open reads (format 14: its position from keys, no block) —
/// entry 0 and the genesis (by one key, the log map's), and what the session's open reads besides.
const OPEN_BOUND = 8;

test "WP-K9: a writer open reads at most 8 blocks whatever the log's length (the bound holds up to ~1M entries: 4 levels of the log map) — at 3, 64 and 1,100 entries; never a read of the whole log" {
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
    try testing.expect(large <= small + 2); // the log map's depth, nothing more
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

test "WP-K9: genesisOf — an empty log is EmptyLog; an entry 0 that names no genesis record is NoGenesis" {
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
    try e.put("n", cbor.int(0));
    const ec = (try ix.store().logAppend(a, e.value())).ok;
    try testing.expectError(error.NoGenesis, logm.genesisOf(a, ix.store()));
    try testing.expectEqualSlices(u8, ec, (try ix.store().logAt(a, 0)).?);
    try testing.expect((try ix.store().logAt(a, 1)) == null);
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

test "WP-K9: start reads the same blocks with 0 and with 200 threads waiting, and still steps a thread whose first step never ended" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    const none = try startReads(w);
    var nonce: [16]u8 = undefined;
    for (0..200) |i| {
        const c = try w.arrive(try signedBy(a, kk().stranger, "/awaitname", "", try std.fmt.bufPrint(&nonce, "k9w{d}", .{i})));
        try testing.expectEqualStrings("waiting", c.state);
    }
    try testing.expect((try w.store().resting(a)).len >= 200);
    const many = try startReads(w);
    try testing.expect(many <= none + 4);
    // A thread launched whose first step never ended (as processRequest launches one; no step ran).
    var args = cbor.MapBuilder.init(a);
    try args.put("fn", S("handle"));
    try args.put("method", S("POST"));
    try args.put("path", S("/proven"));
    try args.put("query", S(""));
    try args.put("headers", .{ .map = &.{} });
    try args.put("body", .{ .bytes = "" });
    var o = cbor.MapBuilder.init(a);
    try o.put("kind", S("thread"));
    try o.put("program", cbor.cidv(w.prog));
    try o.put("args", args.value());
    try o.put("input", cbor.cidv(try w.tip()));
    try o.put("at", cbor.int(1));
    const t = try w.store().chainOpen(a, o.value());
    try w.store().commit();
    try testing.expectEqual(@as(usize, 1), (try w.store().unstepped(a)).len);
    var k = Kern{ .run = w.run };
    try testing.expect((try k.openWriter(w.mem.backend(), Kern.writerPeers(w))) == null);
    defer k.close();
    try k.rt().start();
    try testing.expect(!std.mem.eql(u8, t, (try k.store().chainTip(a, t)).?)); // stepped
    try testing.expectEqual(@as(usize, 0), (try k.store().unstepped(a)).len);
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
    try testing.expectEqual(all[299].place.s, last[0].place.s);
    // after a place before the last: the last; after the last itself: none.
    const mid = try s.events(a, .{ .name = "next/ping", .latest = true, .after = all[150].place });
    try testing.expectEqualSlices(u8, all[299].record, mid[0].record);
    try testing.expectEqual(@as(usize, 0), (try s.events(a, .{ .name = "next/ping", .latest = true, .after = all[299].place })).len);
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
    const next = try s.events(a, .{ .name = "next/ping", .limit = 5, .after = all[99].place });
    for (next, all[100..105]) |x, y| try testing.expectEqualSlices(u8, y.record, x.record);
    try testing.expectEqual(@as(usize, 5), next.len);
    try testing.expectEqual(@as(usize, 2), (try s.events(a, .{ .name = "next/ping", .limit = 5, .after = all[297].place })).len);
    try testing.expectEqual(@as(usize, 0), (try s.events(a, .{ .name = "next/ping", .limit = 5, .after = all[299].place })).len);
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
            .after = if (af) |x| all[x].place else null,
        });
        try testing.expectEqual(want.len, got.len);
        for (got, want) |x, y| {
            try testing.expectEqualSlices(u8, y.record, x.record);
            try testing.expectEqualStrings(y.name, x.name);
            try testing.expectEqual(y.place.s, x.place.s);
            try testing.expectEqual(y.place.i, x.place.i);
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
    // A check's input: /stored's check hands back the request it was given (its body replaced).
    const rec = try withHeaders(a, try plain(a, "/stored", "raw"), &k10_extras);
    const c = try w.check(rec);
    try testing.expect(c == .ready);
    try expectKept(c.ready.get("record").?.get("payload").?.get("headers"));
    try expectKept(c.ready.get("request").?.get("payload").?.get("headers"));
    const o = try w.commit(c.ready);
    try testing.expect(o == .committed);
    const e = (try w.store().get(a, o.committed.entry)).?;
    try expectKept((try w.store().get(a, Value.cidOf(e.get("request")).?)).?.get("payload").?.get("headers"));
    // door.received: the record as the kernel took it — the one built with the kept headers alone.
    const want_rc = try cbor.cidOfValue(a, try withHeaders(a, try plain(a, "/stored", "raw"), &k10_kept));
    try testing.expectEqualSlices(u8, want_rc, Value.cidOf(e.get("door").?.get("received")).?);
    // The handler's input and the logged record: /proven (a check that passes, the handler `handle`).
    const p = try w.arrive(try withHeaders(a, try plain(a, "/proven", "x"), &k10_extras));
    try testing.expectEqualStrings("finished", p.state);
    const pe = (try w.store().get(a, p.entry)).?;
    const named = Value.cidOf(pe.get("request")).?;
    try testing.expectEqualSlices(u8, try cbor.cidOfValue(a, try withHeaders(a, try plain(a, "/proven", "x"), &k10_kept)), named);
    try expectKept((try w.store().get(a, named)).?.get("payload").?.get("headers"));
    const origin = (try w.store().get(a, p.thread.?)).?;
    try expectKept(origin.get("args").?.get("headers"));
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
    const base = try brc104By(a, kk().admin, "/admin", "server-nonce", "GOOD");
    // The test signer verifies only over another payload: refused (the payload is what is checked).
    w.wallet.want_payload = try authfetch.requestPayload(a, &rid, "POST", "/admin", "", &.{.{ .name = "x-bsv-topic", .value = "U" }}, "");
    const no = try w.check(try withHeaders(a, base, &k10_extras));
    try testing.expect(no == .refused and no.refused.status == 401);
    // Over the signed headers: admitted, its principal the client; logged with the kept headers only.
    w.wallet.want_payload = signed_bytes;
    const c = try w.arrive(try withHeaders(a, base, &k10_extras));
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
    try testing.expectEqualStrings("Go-http-client/1.1", Value.str((try w.store().get(a, c.thread.?)).?.get("args").?.get("headers").?.get("User-Agent")).?);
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
    const E = std.crypto.sign.ecdsa.EcdsaSecp256k1Sha256;
    const sig = try E.Signature.fromDer(der);
    const n: u256 = 0xFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFEBAAEDCE6AF48A03BBFD25E8CD0364141;
    const s = std.mem.readInt(u256, &sig.s, .big);
    var flipped = sig;
    std.mem.writeInt(u256, &flipped.s, n - s, .big);
    var buf: [E.Signature.der_encoded_length_max]u8 = undefined;
    return a.dupe(u8, flipped.toDer(&buf));
}

test "skein next (WP-K12): one brc104 request is admitted once — a content-type parameter copy, a re-encoded signature, a version copy are each 409; two honest requests that differ in their nonce pair are both admitted" {
    const w = try world(true);
    defer w.deinit();
    const a = w.a();
    const base = try withHeaders(a, try brc104By(a, kk().admin, "/admin", "server-nonce", "GOOD"), &.{.{ "content-type", "application/cbor" }});
    const first = try w.arrive(base);
    try testing.expectEqualStrings("finished", first.state);
    // The entry's door names the replay key: the CID of what the signature covers.
    const e = (try w.store().get(a, first.entry)).?;
    try testing.expectEqualSlices(u8, (try doorm.replayKey(a, base)).?, Value.cidOf(e.get("door").?.get("unique")).?);
    const copies = [_]Value{
        try withHeaders(a, base, &.{.{ "content-type", "application/cbor; charset=x" }}), // the signature covers the media type only
        try withSig(a, base, "signature", .{ .bytes = "GOOD, re-encoded" }), // the test signer verifies it, as go-sdk does a high-S or BER copy
        try withSig(a, base, "version", cbor.string("0.1x")), // no signature covers `version`
    };
    for (copies) |c| {
        try testing.expect(!std.mem.eql(u8, try cbor.cidOfValue(a, c), try cbor.cidOfValue(a, base))); // another record
        const r = try w.check(c);
        try testing.expect(r == .refused and std.mem.eql(u8, r.refused.code.?, "ERR_REPLAYED"));
    }
    // Another nonce pair is another signed request: admitted.
    const other = try w.arrive(try withHeaders(a, try brc104By(a, kk().admin, "/admin", "server-nonce-2", "GOOD"), &.{.{ "content-type", "application/cbor" }}));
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
    // The copy verifies (the kernel's secp takes either S) …
    try testing.expect((try doorm.verify(a, null, &kk().instance.public, flipped)) == .ok);
    // … and is the same signed request: refused.
    const r = try w.check(flipped);
    try testing.expect(r == .refused and std.mem.eql(u8, r.refused.code.?, "ERR_REPLAYED"));
}

/// What the `chainevents` check saw (its refusal's reason).
fn seenBy(w: *World, path: []const u8) ![]const u8 {
    const c = try w.check(try plain(w.a(), path, "x"));
    try refusedWith(c, 418, "ERR_SEEN");
    return c.refused.reason;
}

/// A kernel call of `chainevents` with `frame`: what it answered ({rows} | {error}).
fn chainCall(w: *World, frame: Value) !Value {
    const a = w.a();
    const cr = try w.rt.call(a, w.prog, "chainevents", try cbor.encode(a, try row(a, &.{.{ "frame", frame }})), null, 1);
    try testing.expect(cr.ok);
    return cbor.decode(a, (scheduler.Answer.of(a, cr.result) orelse return error.NoAnswer).body);
}

test "overlay-facts step 1: the chain import {op: events} — the node's facts through the service in a check, a read and a kernel call; refused in a step and a recheck; the grant, the frame, the name and the answer checked; nothing recorded" {
    const w = try k5World(true, &.{});
    defer w.deinit();
    const a = w.a();
    try testing.expectEqualStrings("rows 0 -", try seenBy(w, "/state"));
    w.chain_rows = &.{try row(a, &.{ .{ "name", S("chain/tip") }, .{ "record", try row(a, &.{.{ "height", cbor.int(7) }}) } })};
    try testing.expectEqualStrings("rows 1 chain/tip", try seenBy(w, "/state"));
    // The request: the frame as the program gave it.
    const q0 = try w.asked(0);
    try testing.expectEqual(@as(usize, 3), q0.map.len);
    try testing.expectEqualStrings("events", q0.get("op").?.string);
    try testing.expectEqualStrings("chain/tip", q0.get("name").?.string);
    try testing.expect(q0.get("latest").?.bool);
    // A read row's handler.
    const rd = try w.check(try plain(a, "/state-read", ""));
    try testing.expect(rd == .read);
    const rows = (try cbor.decode(a, rd.read.answer.body)).get("rows").?;
    try testing.expectEqual(@as(usize, 1), rows.array.len);
    try testing.expectEqual(@as(i128, 7), Value.intOf(rows.array[0].get("record").?.get("height")).?);
    // A kernel call, by prefix.
    const pre = try chainCall(w, try row(a, &.{ .{ "op", S("events") }, .{ "prefix", S("chain/tx/") } }));
    try testing.expectEqual(@as(usize, 1), pre.get("rows").?.array.len);
    try testing.expectEqualStrings("chain/tx/", (try w.asked(w.chain_asked.items.len - 1)).get("prefix").?.string);
    const asked = w.chain_asked.items.len;
    // A step: refused (and its in-VM callees, which run on the step's host).
    const st = try w.arrive(try plain(a, "/state-step", "x"));
    try testing.expectEqualStrings("chain: a step reads only what its instance holds", (try bodyOf(a, st.answer)).get("error").?.string);
    // A recheck: refused (the COMMIT's refusal carries what the recheck saw).
    const rc = try w.check(try plain(a, "/state-recheck", "x"));
    const ro = try w.commit(rc.ready);
    try testing.expect(ro == .refused);
    try testing.expectEqualStrings("error chain: a step reads only what its instance holds", ro.refused.reason);
    try testing.expectEqual(asked, w.chain_asked.items.len);
    // The frame: only {op: "events", …a query}; only names under chain/.
    const want = "chain: want {op: \"events\", name: <a name> | prefix: <a name prefix>, after?, limit?, latest?}";
    try testing.expectEqualStrings(want, (try chainCall(w, try row(a, &.{.{ "op", S("state") }}))).get("error").?.string);
    try testing.expectEqualStrings(want, (try chainCall(w, try row(a, &.{.{ "op", S("events") }}))).get("error").?.string);
    try testing.expectEqualStrings("chain: reads only the node's facts (names under chain/)", (try chainCall(w, try row(a, &.{ .{ "op", S("events") }, .{ "name", S("next/ping") } }))).get("error").?.string);
    try testing.expectEqual(asked, w.chain_asked.items.len);
    // The service's answer: a map with an array `rows`; its failure's text.
    w.chain_events = try row(a, &.{.{ "nope", cbor.int(1) }});
    try testing.expectEqualStrings("error chain: the chain service answered no {rows: [...]}", try seenBy(w, "/state"));
    w.chain_events = null;
    w.chain_fail = "node down";
    try testing.expectEqualStrings("error chain: the chain service failed: node down", try seenBy(w, "/state"));
    w.chain_fail = null;
    w.rt.peers.chain = null;
    try testing.expectEqualStrings("error chain: this host has no chain service", try seenBy(w, "/state"));
    // Without the grant.
    const nog = try k5World(false, &.{});
    defer nog.deinit();
    try testing.expectEqualStrings("error chain: next does not hold the chain service", try seenBy(nog, "/state"));
    try testing.expectEqual(@as(usize, 0), nog.chain_asked.items.len);
}

test "overlay-facts step 1: the chain import in an instance with its own app chain — its own index; the service never asked" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const aa = arena.allocator();
    var rows = std.array_list.Managed(Value).init(aa);
    try rows.appendSlice(try stageRows(aa));
    try rows.append(try row(aa, &.{ .{ "kind", S("request") }, .{ "path", S("/state") }, .{ "role", S("anyone") }, .{ "checks", try strs(aa, &.{"next.main.chainevents"}) }, .{ "handler", S("next.main.handle") } }));
    const w = try World.initFull(testing.allocator, rows.items, true, &.{ "chain", "caller" }, try chainGrant(aa, "next"));
    defer w.deinit();
    w.chain_rows = &.{try row(w.a(), &.{.{ "name", S("chain/tip") }})};
    try testing.expectEqualStrings("rows 0 -", try seenBy(w, "/state"));
    try testing.expectEqual(@as(usize, 0), w.chain_asked.items.len);
}

// ---------------------------------------------------------------- the facts service (S1-a)

/// Rows over the facts service: checks, a recheck, a read handler and a step using the `facts` import
/// (test program next's factsevents, factskeep, factsstep).
fn factsRows(a: std.mem.Allocator) ![]const Value {
    var rows = std.array_list.Managed(Value).init(a);
    try rows.appendSlice(try startRows(a));
    const any = .{ "role", S("anyone") };
    const req = .{ "kind", S("request") };
    try rows.appendSlice(&.{
        try row(a, &.{ req, .{ "path", S("/facts") }, any, .{ "checks", try strs(a, &.{"next.main.factsevents"}) }, .{ "handler", S("next.main.handle") } }),
        try row(a, &.{ req, .{ "path", S("/facts-keep") }, any, .{ "checks", try strs(a, &.{"next.main.factskeep"}) }, .{ "handler", S("next.main.handle") } }),
        try row(a, &.{ req, .{ "path", S("/facts-recheck") }, any, .{ "checks", try strs(a, &.{"next.main.pass"}) }, .{ "recheck", S("next.main.factsevents") }, .{ "handler", S("next.main.handle") } }),
        try row(a, &.{ req, .{ "path", S("/facts-step") }, any, .{ "checks", try strs(a, &.{"next.main.pass"}) }, .{ "handler", S("next.main.factsstep") } }),
        try row(a, &.{ .{ "kind", S("read") }, .{ "path", S("/facts-read") }, any, .{ "handler", S("next.main.factsevents") } }),
    });
    return rows.items;
}

/// A world over factsRows; `granted`: next holds the facts service.
fn factsWorld(granted: bool) !*World {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    var g: ?Value = null;
    if (granted) {
        var m = cbor.MapBuilder.init(a);
        try m.put("next", try strs(a, &.{"facts"}));
        g = m.value();
    }
    return World.initFull(testing.allocator, try factsRows(a), true, &.{}, g);
}

/// A kernel call of `factsevents` with `frame`: what it answered ({rows} | {error}).
fn factsCall(w: *World, frame: Value) !Value {
    const a = w.a();
    const cr = try w.rt.call(a, w.prog, "factsevents", try cbor.encode(a, try row(a, &.{.{ "frame", frame }})), null, 1);
    try testing.expect(cr.ok);
    return cbor.decode(a, (scheduler.Answer.of(a, cr.result) orelse return error.NoAnswer).body);
}

test "S1-a: the facts import — the wired instance's facts through the host's facts service in a check, a read and a kernel call, any names; the query as given, no instance named; refused in a step and a recheck; the grant, the query and the answer checked; nothing recorded" {
    const w = try factsWorld(true);
    defer w.deinit();
    const a = w.a();
    const tip0 = try w.tip();
    const blocks0 = w.mem.blocks.count();
    try testing.expectEqualStrings("rows 0 -", try seenBy(w, "/facts"));
    w.facts_rows = &.{try row(a, &.{ .{ "name", S("next/ping") }, .{ "record", try row(a, &.{.{ "state", S("applied") }}) } })};
    try testing.expectEqualStrings("rows 1 next/ping", try seenBy(w, "/facts"));
    // The request: exactly the program's query (no op, no instance).
    const q0 = try cbor.decode(a, w.facts_asked.items[0]);
    try testing.expectEqual(@as(usize, 2), q0.map.len);
    try testing.expectEqualStrings("next/ping", q0.get("name").?.string);
    try testing.expect(q0.get("latest").?.bool);
    // A read row's handler.
    const rd = try w.check(try plain(a, "/facts-read", ""));
    try testing.expect(rd == .read);
    const rows = (try cbor.decode(a, rd.read.answer.body)).get("rows").?;
    try testing.expectEqual(@as(usize, 1), rows.array.len);
    try testing.expectEqualStrings("applied", rows.array[0].get("record").?.get("state").?.string);
    // A kernel call, by prefix: any name (not only chain/).
    const pre = try factsCall(w, try row(a, &.{.{ "prefix", S("ov/topic/output/") }}));
    try testing.expectEqual(@as(usize, 1), pre.get("rows").?.array.len);
    try testing.expectEqualStrings("ov/topic/output/", (try cbor.decode(a, w.facts_asked.items[w.facts_asked.items.len - 1])).get("prefix").?.string);
    const asked = w.facts_asked.items.len;
    // Nothing recorded by the reads.
    try expectUnwritten(w, tip0, blocks0);
    // A step: refused.
    const st = try w.arrive(try plain(a, "/facts-step", "x"));
    try testing.expectEqualStrings("facts: a step reads only what its instance holds", (try bodyOf(a, st.answer)).get("error").?.string);
    // A recheck: refused (the COMMIT's refusal carries what the recheck saw).
    const rc = try w.check(try plain(a, "/facts-recheck", "x"));
    const ro = try w.commit(rc.ready);
    try testing.expect(ro == .refused);
    try testing.expectEqualStrings("error facts: a step reads only what its instance holds", ro.refused.reason);
    try testing.expectEqual(asked, w.facts_asked.items.len);
    // The query: only an `events` query.
    const want = "facts: want {name: <a name> | prefix: <a name prefix>, after?, limit?, latest?}";
    try testing.expectEqualStrings(want, (try factsCall(w, try row(a, &.{.{ "latest", .{ .bool = true } }}))).get("error").?.string);
    try testing.expectEqualStrings(want, (try factsCall(w, try row(a, &.{ .{ "name", S("a") }, .{ "prefix", S("b") } }))).get("error").?.string);
    try testing.expectEqual(asked, w.facts_asked.items.len);
    // The service's answer: a map with an array `rows`; its failure's text; none.
    w.facts_answer = try row(a, &.{.{ "nope", cbor.int(1) }});
    try testing.expectEqualStrings("error facts: the facts service answered no {rows: [...]}", try seenBy(w, "/facts"));
    w.facts_answer = null;
    w.facts_fail = "no instance wired";
    try testing.expectEqualStrings("error facts: the facts service failed: no instance wired", try seenBy(w, "/facts"));
    w.facts_fail = null;
    w.rt.peers.facts = null;
    try testing.expectEqualStrings("error facts: this host has no facts service", try seenBy(w, "/facts"));
    // Without the grant: the service is never asked.
    const nog = try factsWorld(false);
    defer nog.deinit();
    try testing.expectEqualStrings("error facts: next does not hold the facts service", try seenBy(nog, "/facts"));
    try testing.expectEqual(@as(usize, 0), nog.facts_asked.items.len);
    // The chain service's grant is not the facts service's.
    const chg = try k5World(true, &.{});
    defer chg.deinit();
    const c = try chg.rt.call(chg.a(), chg.prog, "factsevents", try cbor.encode(chg.a(), try row(chg.a(), &.{})), null, 1);
    try testing.expect(c.ok);
    try testing.expectEqualStrings("facts: next does not hold the facts service", (try cbor.decode(chg.a(), (scheduler.Answer.of(chg.a(), c.result) orelse return error.NoAnswer).body)).get("error").?.string);
}

test "S1-a: a check keeps what it read of the wired instance as its own block — named in pass.blocks, written with the entry, in door.blocks; the log replays and rebuilds to the same state with no facts service" {
    const w = try factsWorld(true);
    defer w.deinit();
    const a = w.a();
    const rec = try row(a, &.{ .{ "state", S("applied") }, .{ "outputsToAdmit", .{ .array = try a.dupe(Value, &.{cbor.int(0)}) } } });
    w.facts_rows = &.{try row(a, &.{ .{ "name", S("next/ping") }, .{ "record", rec } })};
    const want = try cbor.cidOfValue(a, rec);
    try testing.expect((try w.store().get(a, want)) == null);
    const r = try w.arrive(try plain(a, "/facts-keep", "x"));
    try testing.expectEqualStrings("finished", r.state);
    // The block is the instance's own now, and the entry lists it.
    try testing.expect((try w.store().get(a, want)) != null);
    const e = (try w.store().get(a, r.entry)).?;
    const listed = e.get("door").?.get("blocks").?.array;
    try testing.expectEqual(@as(usize, 1), listed.len);
    try testing.expectEqualSlices(u8, want, Value.cidOf(listed[0]).?);
    try testing.expectEqual(@as(usize, 1), w.facts_asked.items.len); // the check only; the step reads nothing of it
    w.rt.peers.facts = null;
    try w.expectReplayAndRebuildSame();
    try testing.expectEqual(@as(usize, 1), w.facts_asked.items.len);
}

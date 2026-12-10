// The kernel's index (issue #30; format 27, plan-facts-index R-c): what SQLite's
// chains/updates/entries tables were, as ORDERED KEYS the store keeps beside its blocks and
// pointers — the index operations of the storage interface (Backend: keyGet, keyRange, keyPut,
// keyDel, keyClear; each engine does them its own way). Each query shape the scheduler asks is its
// own map, a one-byte tag before the map's key, so that the question is a lookup, a range or a
// prefix (numbers are 8-byte big-endian with the sign bit flipped, so they order as numbers; CIDs
// are prefix-free in binary, so concatenations of them split unambiguously; strings are
// uvarint-length-prefixed). The value is dag-cbor (null for the maps that only hold keys):
//
//   c chains    origin                     → {tip, seq, kind?}   (the tip of each of the head,
//                                                                dispatch and `on` chains; threads are no
//                                                                chains: their steps are facts)
//   h heads     name                       → tree CID            (named heads)
//   v events    name ‖ 0 ‖ tick ‖ i        → content CID         (the facts: every statement, keyed by
//                                                                its name (raw bytes, then a 0) and its
//                                                                version — the tick of the step that
//                                                                stated it and its position in that
//                                                                step (0 the step's own statement: its
//                                                                record under `kernel/step` and
//                                                                `kernel/thread/<T>`; 1, 2, … its
//                                                                `stated`, in order); the value links the
//                                                                content, so one content under many names
//                                                                is one block)
//   o on        name ‖ 0 ‖ seq             → update CID          (0.5.2: the subscriptions the steps made,
//                                                                on.zig — an `on` puts its update at the name
//                                                                and its seq, an `off` deletes every key under
//                                                                the name whose update names its app)
//   m meta      "format"                   → 27                  (this index's format)
//
// Every map is a function of the log: two runtimes
// that consumed the same log hold the same keys, and an index rebuilt from the log (`rebuild`)
// holds the keys the one kept up to date entry by entry holds.
//
// THE CLOCK (stage S2): every step is stated — `kernel/step` and `kernel/thread/<its thread>` at
// (tick, 0), one record, two keys — and the tick is the version of the latest `kernel/step`: nothing
// takes a tick without a step. A thread's state is its latest statement under its name.
//
// THE WRITES (design 2c and 2b-2). One pointer: `log` names the log's tip (the last entry's CID).
// An entry is saved ALONE with its commit step (write 1: its blocks, the step that commits it, the
// transaction it names), moving `log` — the slot; then what that leaves due runs in a write of its
// own (write 2). Each write: the blocks go into the store's open batch as they are put (and are read
// back from it), the index changes are held here (the overlay, below), and `commit` puts the overlay
// into the batch, holds THE ONE GUARD — the latest `kernel/step` this writer loaded or last wrote is
// still the latest (Backend.hold: the store reads it again at its commit) — moves `log` "from what
// this writer loaded or last wrote, only if still it" when it moves, and commits — all or nothing.
// `rollback` drops it all. A write refused (another writer stepped, or took the slot, first) wrote
// nothing: `reload` takes in the stored position and the writer goes on.
//
// A step's own uncommitted changes are seen by its own reads: the overlay (key → value | deleted,
// and a `cleared` mark) answers a point read first; a range read merges it over the store's rows.
//
// REBUILD (`rebuildStart`, then the runtime's catch-up): one write clears the keys (and writes
// `m‖format`), leaving `log` where it is; then the log's entries, found from `log` back by `prev`
// (blocks, not index), are committed and processed again, two writes each. An open that finds the
// log beyond its latest step's entry (a rebuild cut off) carries on the same way. Every write of a
// rebuild is marked a REPLAY to the store (Backend.replay): its entries were saved and numbered when
// first written, so the store numbers, indexes and reports none of it again (plan-host-events.md
// section 11).
const std = @import("std");
const cbor = @import("cbor");
const storem = @import("store.zig");
const logm = @import("log.zig");
const onm = @import("on.zig");
const Value = cbor.Value;

/// What the index needs of a store: blocks by CID, named pointers, and ordered keys.
pub const Backend = struct {
    ctx: *anyopaque,
    vt: *const VT,

    pub const VT = struct {
        get: *const fn (ctx: *anyopaque, a: std.mem.Allocator, cid: []const u8) anyerror!?[]u8,
        has: *const fn (ctx: *anyopaque, cid: []const u8) anyerror!bool,
        put: *const fn (ctx: *anyopaque, cid: []const u8, bytes: []const u8) anyerror!void,
        begin: *const fn (ctx: *anyopaque) anyerror!void,
        commit: *const fn (ctx: *anyopaque) anyerror!void,
        rollback: *const fn (ctx: *anyopaque) void,
        pointer: *const fn (ctx: *anyopaque, a: std.mem.Allocator, name: []const u8) anyerror!?[]u8,
        /// WP-K2: the move "from `expected` to `cid` only if the pointer is still `expected`" (null: the
        /// pointer must not exist yet). A mismatch is refused with error.PointerMoved and nothing of the
        /// batch is written — at this call or at `commit`, as the backend compares.
        setPointer: *const fn (ctx: *anyopaque, name: []const u8, cid: []const u8, expected: ?[]const u8) anyerror!void,

        // The index operations (plan-facts-index R-b): ordered keys of the store's own, beside its
        // blocks and pointers. Reads read the committed keys (a view: its snapshot); writes go into
        // the open batch (outside one: error.NoTransaction) and land with it, all or nothing.
        // `keyClear` clears the store's keys only: never a block, never a pointer.
        /// The value at `key`, or null.
        keyGet: *const fn (ctx: *anyopaque, a: std.mem.Allocator, key: []const u8) anyerror!?[]u8,
        /// The keys in [lo, hi) in key order (reverse: from the last), at most `limit` (0: all).
        /// hi null: no upper bound.
        keyRange: *const fn (ctx: *anyopaque, a: std.mem.Allocator, lo: []const u8, hi: ?[]const u8, limit: usize, reverse: bool) anyerror![]KV,
        keyPut: *const fn (ctx: *anyopaque, key: []const u8, value: []const u8) anyerror!void,
        keyDel: *const fn (ctx: *anyopaque, key: []const u8) anyerror!void,
        keyClear: *const fn (ctx: *anyopaque) anyerror!void,

        /// The chain slice: a read-only backend over another source — another instance by its handle, or `chain` — read with
        /// get/has/keyGet/keyRange; null: no such source. Its keys are an index's (the events map,
        /// `v ‖ name ‖ 0 ‖ version` → the record's CID as dag-cbor); its blocks hold the records.
        /// A backend with no other source (a source's own) answers null.
        source: *const fn (ctx: *anyopaque, a: std.mem.Allocator, name: []const u8) anyerror!?Backend,
        /// The chain module's part of the open batch (plan-chain-module.md 5.2.4-5: its fact writes, the
        /// blocks, what it relied on; dag-cbor, chain_peer.zig), committed with it into the chain area.
        /// Only a batch that moves `log` carries one. The batch's commit then answers
        /// error.ConditionLost when a condition of it no longer holds (the chain's, or the host's on
        /// another source's keys a check read): nothing written. A read-only backend refuses it.
        chainPart: *const fn (ctx: *anyopaque, part: []const u8) anyerror!void,
        /// The open batch marked a REPLAY (plan-host-events.md section 11): a write of a rebuild
        /// (its clearing write, and each entry it indexes and processes again), which states nothing
        /// new. The store commits it as any batch and counts no save of it: no number, no save index
        /// entry, no name key, nothing reported. Outside a batch, or a read-only backend: refused.
        replay: *const fn (ctx: *anyopaque) anyerror!void,
        /// A read of the store's own keys the open batch relies on (design 2b-2: "commit these writes
        /// if what was read is unchanged"): `keyRange(lo, hi, limit, reverse)` answered rows whose
        /// `rowsDigest` is `digest`. At the commit the store reads the same range again from its
        /// committed keys; a different answer refuses the batch with error.ConditionLost, nothing
        /// written. Outside a batch, or a read-only backend: refused.
        hold: *const fn (ctx: *anyopaque, lo: []const u8, hi: ?[]const u8, limit: usize, reverse: bool, digest: [32]u8) anyerror!void,
    };
};

/// One key and its value, as `keyRange` answers them.
pub const KV = struct { key: []u8, value: []u8 };

/// The digest of a `keyRange` answer, as the store compares a held read (Backend.VT.hold; the Go
/// host's store.Digest): SHA-256 over u32be(len key) ‖ key ‖ u32be(len value) ‖ value per row, in
/// the order answered.
pub fn rowsDigest(rows: []const KV) [32]u8 {
    var h = std.crypto.hash.sha2.Sha256.init(.{});
    var n: [4]u8 = undefined;
    for (rows) |r| {
        std.mem.writeInt(u32, &n, @intCast(r.key.len), .big);
        h.update(&n);
        h.update(r.key);
        std.mem.writeInt(u32, &n, @intCast(r.value.len), .big);
        h.update(&n);
        h.update(r.value);
    }
    return h.finalResult();
}

/// One key of a map (without its tag) and its value, decoded.
pub const Row = struct { key: []const u8, value: Value };

pub const Map = enum(u8) {
    chains,
    heads,
    events,
    on,
    meta,

    /// The map's tag: the first byte of each of its keys.
    pub fn tag(m: Map) u8 {
        return switch (m) {
            .chains => 'c',
            .heads => 'h',
            .events => 'v',
            .on => 'o',
            .meta => 'm',
        };
    }
};

/// The store format this kernel writes (see the header): 2 = unsigned entries, keys as bytes (#33);
/// 3 = messages as `mail` records, no envelopes, emits or outcomes (#40);
/// 4 = recorded `http`/`libp2p` calls carry the host's attestation, the genesis its `attest` key (#62);
/// 5 = every package a transport carries in is a `request` entry, the middleware stepped on it; sessions
/// are records (head `sessions`); a message or event a middleware routes is unique by the `unique` map (#68);
/// 6 = one outbound primitive, `emit` (#70, #67): a step's update lists the signed messages it emitted
/// (`emitted`), no recorded `http`/`libp2p` calls and no attestations; the signer's answers are `oracle`
/// records; the address book (head `peers`) names each recipient's transport; the genesis names no `attest` key;
/// 7 = broadcast out is an event (#65); 8 = the kernel's four tables (#77); 9 = routes, filters, roles (#143);
/// 10 = the BEEF envelope beside the pointer record (#146); 11 = the instance's step number (0.8.0);
/// 12 = skein next (2026-11-13); 13 = skein next K2 and the chain stage (2026-11-30), WP-K4's `delivered`;
/// 14 = the index as ordered keys beside the log (plan-facts-index, 2026-12-04): no state record and no
/// index trees; the pointer `log` names the log's tip; an entry is written with its processing in one
/// write; the signer's answers are pointers of their own. A store written before format 14 (a `state`
/// pointer) is refused: this kernel does not read it.
/// 15 = the chain slice (2026-12-05): no chain stage, no service events (`delivered` gone); every
/// event entry is a ping naming what it read (door.read) and the `taken` map (tag `d`) keeps, per
/// source and fact, the version taken; a request entry may name a transaction (door.tx).
/// 16 = the handler is not part of the commit (design 2c, 2026-12-06): an entry is saved alone and
/// processed in a write of its own; the entries processed are a stored key (`m‖cursor`), and an index
/// may hold an entry not yet processed.
/// 17 = one guard (design 2b-2, 2026-12-06): the processor's position — the entries processed and
/// the step number — is the pointer `cursor`, moved "from what this writer loaded, only if still it"
/// as `log` is; no `m‖cursor` or `m‖steps` key.
/// 18 = the host's domain and network leave the genesis (David, 2026-12-07): a genesis names no
/// `domain` (refused, log.zig gone_fields) and no `defaults.walletNetwork` from the host; a step's
/// and a call's `self` is {handle, identity}. A store made before has a genesis naming its domain.
/// 19 = no relationship table (David, 2026-12-07): the `edges` map (tag `e`) and the `edges` import
/// are gone — who spends an output is the chain service's fact. A store made before holds `e` keys.
/// 20 = a thread finishing is a fact (design 2d, David, 2026-12-07): a thread's update that finished
/// or errored states `kernel/thread/<the thread>` in the event index (its record {state, update}, at
/// the update's step number, after its own facts). A store made before lacks those keys.
/// 21 = an admitted request is a kernel fact (design 2e, David, 2026-12-07): every admitted entry
/// that came through the route table states `kernel/request/<its route's address>` {entry} when it is
/// processed, at a step number of its own (the entry's CID for the thread); the answerer's origin
/// carries `answers: <the entry>`. A store made before lacks those keys and numbers its steps otherwise.
/// 22 = key work is a launched thread (design 6, David, 2026-12-07): no recorded signer answers (no
/// `oracle` records, no `signer/` pointers, no update `calls`); a signing thread's origin carries
/// `sign: <the frame>`, its request is the fact `kernel/sign/<the thread>` {thread}, and its answer
/// is an entry at the kernel row `/kernel/sign` (door.sign: verified | failed | host). A store made
/// before holds signer pointers and its steps' answers outside the log.
/// 23 = the chain module (plan-chain-module.md 5.3.5, David, 2026-12-08): a BEEF is taken apart —
/// `door.tx` = {beef: <its pointer record's CID (dag-cbor)>, txid}, its transactions, merkle nodes and
/// pointer record blocks of the entry, no raw block; a ping takes the version AFTER the one taken
/// (`door.read`), every version in order; `door.relied` [{source, name, version, cid}] names every
/// fact the decision stood on (the chain recording's reliances, the fact rows a check read of
/// another source). A store made before names raw BEEF blocks and records no reliances.
/// 24 = the chain instance (plan-chain-instance.md section 11, David, 2026-12-08): a rejection is an
/// entry at the chain instance's (handle `chain`) kernel row `/kernel/reject` (`kernel.reject`: no
/// checks; `door.relied` the recording's reliances), honoured only there. A store made before holds the
/// app `feedback` and rows naming the check `chain.reject`.
/// 25 = host events (plan-host-events.md section 9, David, 2026-12-08): a step's service request is
/// the kernel's fact `kernel/srv/<service>/<path>` {from, request}, listed on its update; a
/// subscription is the request `kernel/srv/sub/<source>/<fact>` {route} (each statement one of its
/// own; {route, end: true} ends it), and the `taken` map is keyed per route (`source ‖ 0 ‖ fact ‖ 0 ‖
/// route`). A store made before holds `<app>/subscription/` facts and `taken` keys per source and fact.
/// 26 = the step model (runtime stage A, 2026-12-10): a thread is fields plus a class's methods; its
/// origin names `class` and `arrival` (no `args`), its update `method`, `end` ({done} | {wait,
/// method} | {failed}), `fields` and `stderr` (no `result`, `error`, `awaits`, `restsOn` or `kept`);
/// the awaits keys come from a waiting tip's `end.wait`, and none rest on a fact's name; a door names
/// `passed`. A store made before holds threads of the older shape.
/// 27 = no hashes in an app's view (runtime stage B, 2026-12-10): a `kernel/thread/<id>` fact's
/// record has no `update`, a `kernel/request/<route>` fact's no `entry`; an app's files are git trees
/// at heads `<app>/<head>` it writes by path (no record-valued app heads); a fact's key ends in its
/// version, `tick ‖ i` (stage S1: no thread; position 0 the step's own statement, its facts 1, 2, …).
/// A store made before holds facts of the older shape. Stage S2 (2026-12-10), the format kept: every
/// step stated under `kernel/step` and `kernel/thread/<T>` (the clock: no `cursor` pointer); the
/// commit a step (`kernel/request`, `kernel/unique`, `kernel/taken` its statements); waits stated
/// (`kernel/await/<S>`); no thread chains and no `l`, `u`, `p`, `t`, `r`, `a`, `d` maps; no entry `n`.
pub const FORMAT: i64 = 27;

/// Why a store in another format than FORMAT is refused (one written before format 14 included), one line.
pub const OLD_FORMAT_REFUSAL = "a store written in an older format: refused — this kernel reads only the format it writes and does not migrate an older one";

/// The pointer naming the log's tip.
pub const POINTER = "log";
/// The pointer a store before format 14 kept its state record under (its presence alone refuses the store).
pub const OLD_POINTER = "state";
/// A CID held by value.
pub const Root = struct {
    buf: [64]u8 = undefined,
    len: u8 = 0,

    pub fn of(c: ?[]const u8) Root {
        var r = Root{};
        if (c) |x| {
            @memcpy(r.buf[0..x.len], x);
            r.len = @intCast(x.len);
        }
        return r;
    }
    pub fn get(r: *const Root) ?[]const u8 {
        return if (r.len == 0) null else r.buf[0..r.len];
    }
};

/// The index's own position: the log's tip (null: none) and the latest step — its tick (0: none)
/// and its record.
const Pos = struct {
    tip: Root = .{},
    tick: i64 = 0,
    step: Root = .{},
};

pub const Index = struct {
    gpa: std.mem.Allocator,
    backend: Backend,
    read_only: bool,
    /// Scratch for reads (reset at each commit and rollback).
    arena: std.heap.ArenaAllocator,
    /// The write's index changes, full key (tag ‖ map key) → dag-cbor value | null (deleted); keys
    /// and values in `ov_arena`.
    overlay: std.StringHashMapUnmanaged(?[]u8) = .empty,
    ov_arena: std.heap.ArenaAllocator,
    /// The write cleared every key first (a rebuild).
    cleared: bool = false,
    /// The store's batch is open (opened at the write's first block or at its commit).
    batch: bool = false,
    pos: Pos = .{},
    committed: Pos = .{},
    /// The `log` pointer as loaded or last written (what the next commit expects it to be).
    log_ptr: Root = .{},
    /// The store holds a `state` pointer and no `log`: written before format 14 (refused, unread).
    old_format: bool = false,
    /// The chain module's part of this write (dag-cbor, in ov_arena), handed to the batch at the
    /// commit, before `log` moves; null: none.
    chain_part: ?[]const u8 = null,
    /// This write is a rebuild's (the runtime's catch-up: scheduler.zig `replaying`): its batch is
    /// marked a replay at the commit.
    replay: bool = false,

    pub fn init(gpa: std.mem.Allocator, backend: Backend, read_only: bool) !*Index {
        const ix = try gpa.create(Index);
        ix.* = .{
            .gpa = gpa,
            .backend = backend,
            .read_only = read_only,
            .arena = std.heap.ArenaAllocator.init(gpa),
            .ov_arena = std.heap.ArenaAllocator.init(gpa),
        };
        return ix;
    }

    /// Freed; an open batch is dropped (nothing of an uncommitted write is written).
    pub fn deinit(ix: *Index) void {
        if (ix.batch) ix.backend.vt.rollback(ix.backend.ctx);
        ix.overlay.deinit(ix.gpa);
        ix.ov_arena.deinit();
        ix.arena.deinit();
        ix.gpa.destroy(ix);
    }

    /// The `log` pointer as this index last saw it (the log's tip), or null.
    pub fn logPointer(ix: *Index) ?[]const u8 {
        return ix.log_ptr.get();
    }

    // ------------------------------------------------------------ open

    /// Read the store's position: the `log` pointer, the format (a meta key), the latest step (the
    /// last `kernel/step` key). A store with a `state` pointer and no `log` was written before format
    /// 14: `old_format`, nothing read (the caller refuses it). Called again by `reload` (a write
    /// refused because another writer stepped or moved `log` first). true: the store has a log.
    pub fn load(ix: *Index) !bool {
        const s = ix.scratch();
        defer ix.resetScratch();
        const lp = try ix.backend.vt.pointer(ix.backend.ctx, s, POINTER);
        if (lp == null) if (try ix.backend.vt.pointer(ix.backend.ctx, s, OLD_POINTER)) |_| {
            ix.old_format = true;
            return false;
        };
        const fmt = try ix.metaInt(s, "format");
        if (fmt) |f| if (f != FORMAT) {
            ix.old_format = true;
            return false;
        };
        if (lp != null and fmt == null) return error.BadIndex;
        var p = Pos{ .tip = Root.of(lp) };
        const lo = try stepLo(s);
        const last = try ix.backend.vt.keyRange(ix.backend.ctx, s, lo, try stepHi(s), 1, true);
        if (last.len == 1) {
            const rest = last[0].key[lo.len..];
            if (rest.len != 16 or readBe64(rest[8..16]) != 0) return error.BadIndex;
            p.tick = readBe64(rest[0..8]);
            const v = cbor.decode(s, last[0].value) catch return error.BadIndex;
            p.step = Root.of(Value.cidOf(v) orelse return error.BadIndex);
        }
        ix.log_ptr = Root.of(lp);
        ix.pos = p;
        ix.committed = p;
        return lp != null;
    }

    /// The keys of `kernel/step` (its full keys, the map's tag first): [lo, hi).
    fn stepLo(a: std.mem.Allocator) ![]u8 {
        return cat(a, .{ &[_]u8{Map.events.tag()}, logm.STEP_FACT, &[_]u8{0} });
    }
    fn stepHi(a: std.mem.Allocator) ![]u8 {
        return cat(a, .{ &[_]u8{Map.events.tag()}, logm.STEP_FACT, &[_]u8{1} });
    }

    /// THE ONE GUARD (stage S2), held on the open batch: the latest `kernel/step` is still the one
    /// this writer loaded or last wrote (none: there is none) — the store reads it again at the
    /// commit and refuses the batch (error.ConditionLost) when another writer stepped first.
    fn holdGuard(ix: *Index, a: std.mem.Allocator) !void {
        const b = ix.backend;
        const lo = try stepLo(a);
        var row: [1]KV = undefined;
        var rows: []const KV = &.{};
        if (ix.committed.step.get()) |c| {
            row[0] = .{ .key = try cat(a, .{ lo, try versionKey(a, .{ .tick = ix.committed.tick, .i = 0 }) }), .value = try cbor.encode(a, .{ .cid = c }) };
            rows = &row;
        }
        try b.vt.hold(b.ctx, lo, try stepHi(a), 1, true, rowsDigest(rows));
    }

    /// The position as the store holds it again (design 2b-2: a write refused because another writer
    /// stepped or moved `log` first wrote nothing): the write dropped, everything `load` reads read
    /// again. The index goes on from there.
    pub fn reload(ix: *Index) !void {
        ix.rollback();
        _ = try ix.load();
    }

    fn metaInt(ix: *Index, a: std.mem.Allocator, name: []const u8) !?i64 {
        const k = try cat(a, .{ &[_]u8{Map.meta.tag()}, name });
        const b = (try ix.backend.vt.keyGet(ix.backend.ctx, a, k)) orelse return null;
        const v = cbor.decode(a, b) catch return error.BadIndex;
        return @intCast(Value.intOf(v) orelse return error.BadIndex);
    }

    // ------------------------------------------------------------ the write

    fn ensureBatch(ix: *Index) !void {
        if (ix.batch) return;
        try ix.backend.vt.begin(ix.backend.ctx);
        ix.batch = true;
    }

    fn changed(ix: *Index) bool {
        const p = ix.pos;
        const c = ix.committed;
        return ix.overlay.count() > 0 or ix.cleared or !optEq(p.tip.get(), c.tip.get()) or p.tick != c.tick;
    }

    /// The write: the overlay into the batch; the one guard held (holdGuard) — by every write, one
    /// that changed nothing too (a writer whose position another writer stepped past learns it
    /// here); `log` moved from the tip this index loaded or last wrote, only if still it (a write
    /// that saves an entry: the slot); committed. On any error nothing is written: the caller rolls
    /// back (error.ConditionLost: another writer stepped first; error.PointerMoved: another writer
    /// took the slot first — `reload`, and go on).
    pub fn commit(ix: *Index) !void {
        if (ix.read_only) return;
        const b = ix.backend;
        const s = ix.scratch();
        if (ix.changed() and ix.log_ptr.get() == null and ix.committed.tip.get() == null) try ix.metaPut("format", FORMAT);
        try ix.ensureBatch();
        if (ix.cleared) try b.vt.keyClear(b.ctx);
        var it = ix.overlay.iterator();
        while (it.next()) |e| {
            if (e.value_ptr.*) |v| try b.vt.keyPut(b.ctx, e.key_ptr.*, v) else try b.vt.keyDel(b.ctx, e.key_ptr.*);
        }
        try ix.holdGuard(s);
        const to = ix.pos.tip.get();
        const moves = !optEq(to, ix.log_ptr.get());
        // The chain module's part of this write, handed to the batch (only a write that moves `log`
        // to a new entry carries one).
        if (ix.chain_part) |p| {
            if (!moves) return error.PartWithoutEntry;
            try b.vt.chainPart(b.ctx, p);
        }
        if (moves) try b.vt.setPointer(b.ctx, POINTER, to.?, ix.log_ptr.get());
        if (ix.replay) try b.vt.replay(b.ctx);
        ix.batch = false;
        try b.vt.commit(b.ctx);
        ix.log_ptr = Root.of(to);
        ix.committed = ix.pos;
        ix.resetWrite();
    }

    /// Nothing of the write is written: the batch dropped, the overlay and the position back to the
    /// last commit.
    pub fn rollback(ix: *Index) void {
        if (ix.batch) ix.backend.vt.rollback(ix.backend.ctx);
        ix.batch = false;
        ix.pos = ix.committed;
        ix.resetWrite();
    }

    fn resetWrite(ix: *Index) void {
        ix.chain_part = null;
        ix.replay = false;
        ix.overlay.clearRetainingCapacity();
        _ = ix.ov_arena.reset(.retain_capacity);
        ix.cleared = false;
        ix.resetScratch();
    }

    fn resetScratch(ix: *Index) void {
        _ = ix.arena.reset(.retain_capacity);
    }

    fn metaPut(ix: *Index, name: []const u8, n: i64) !void {
        try ix.mapPut(.meta, name, cbor.int(n));
    }

    /// REBUILD, the first write: every key cleared and the format written, `log` left where it is (its
    /// guard the latest step loaded); the index then holds no step, and the log's entries are
    /// committed and processed again by the runtime from `log` back by `prev` (scheduler.zig
    /// catchUp). The write is marked a replay (Backend.replay), as each of the catch-up's. Only on a
    /// store in this format with a log.
    pub fn rebuildStart(ix: *Index) !void {
        if (ix.read_only) return error.ReadOnly;
        const lp = ix.log_ptr.get() orelse return error.NoLog;
        ix.rollback();
        const s = ix.scratch();
        const b = ix.backend;
        try ix.ensureBatch();
        errdefer ix.rollback();
        try b.vt.keyClear(b.ctx);
        try b.vt.keyPut(b.ctx, try cat(s, .{ &[_]u8{Map.meta.tag()}, "format" }), try cbor.encode(s, cbor.int(FORMAT)));
        try ix.holdGuard(s);
        try b.vt.replay(b.ctx);
        ix.batch = false;
        try b.vt.commit(b.ctx);
        ix.pos = .{ .tip = Root.of(lp) };
        ix.committed = ix.pos;
        ix.resetWrite();
    }

    // ------------------------------------------------------------ keys

    fn be64(out: *std.array_list.Managed(u8), n: i64) !void {
        var b: [8]u8 = undefined;
        std.mem.writeInt(u64, &b, @as(u64, @bitCast(n)) ^ (1 << 63), .big);
        try out.appendSlice(&b);
    }

    fn strKey(out: *std.array_list.Managed(u8), s: []const u8) !void {
        var v: u64 = s.len;
        while (v >= 0x80) : (v >>= 7) try out.append(@as(u8, @truncate(v)) | 0x80);
        try out.append(@truncate(v));
        try out.appendSlice(s);
    }

    fn cat(a: std.mem.Allocator, parts: anytype) ![]u8 {
        var out = std.array_list.Managed(u8).init(a);
        inline for (parts) |p| {
            switch (@TypeOf(p)) {
                i64 => try be64(&out, p),
                else => try out.appendSlice(p),
            }
        }
        return out.items;
    }


    // ------------------------------------------------------------ map helpers

    /// tag ‖ key.
    fn fullKey(a: std.mem.Allocator, m: Map, key: []const u8) ![]u8 {
        const k = try a.alloc(u8, key.len + 1);
        k[0] = m.tag();
        @memcpy(k[1..], key);
        return k;
    }

    fn mapGet(ix: *Index, a: std.mem.Allocator, m: Map, key: []const u8) !?Value {
        const k = try fullKey(a, m, key);
        if (ix.overlay.get(k)) |ov| return if (ov) |b| try cbor.decode(a, b) else null;
        if (ix.cleared) return null;
        const b = (try ix.backend.vt.keyGet(ix.backend.ctx, a, k)) orelse return null;
        return try cbor.decode(a, b);
    }
    fn mapSet(ix: *Index, m: Map, key: []const u8, v: ?Value) !void {
        const oa = ix.ov_arena.allocator();
        const k = try fullKey(oa, m, key);
        const b: ?[]u8 = if (v) |x| try cbor.encode(oa, x) else null;
        try ix.overlay.put(ix.gpa, k, b);
    }
    fn mapPut(ix: *Index, m: Map, key: []const u8, v: Value) !void {
        return ix.mapSet(m, key, v);
    }
    fn mapDel(ix: *Index, m: Map, key: []const u8) !void {
        return ix.mapSet(m, key, null);
    }

    /// The least key after every key `p` starts (null: none — p is empty or all 0xff).
    fn successor(a: std.mem.Allocator, p: []const u8) !?[]u8 {
        var i = p.len;
        while (i > 0) : (i -= 1) if (p[i - 1] != 0xff) {
            const s = try a.dupe(u8, p[0..i]);
            s[i - 1] += 1;
            return s;
        };
        return null;
    }

    /// The map's keys in [lo, hi) (lo null: from the first; hi null: to the last), in key order or
    /// reverse, at most `limit` (null: all): the store's rows with the write's own changes over them.
    fn range(ix: *Index, a: std.mem.Allocator, m: Map, lo: ?[]const u8, hi: ?[]const u8, limit: ?usize, reverse: bool) ![]Row {
        const flo = try fullKey(a, m, lo orelse "");
        const fhi = if (hi) |h| try fullKey(a, m, h) else try a.dupe(u8, &[_]u8{m.tag() + 1});
        const In = struct {
            fn in(k: []const u8, l: []const u8, h: []const u8) bool {
                return std.mem.order(u8, k, l) != .lt and std.mem.order(u8, k, h) == .lt;
            }
        };
        var dels: usize = 0;
        var mine = std.StringHashMap(?[]u8).init(a);
        var it = ix.overlay.iterator();
        while (it.next()) |e| if (In.in(e.key_ptr.*, flo, fhi)) {
            try mine.put(e.key_ptr.*, e.value_ptr.*);
            if (e.value_ptr.* == null) dels += 1;
        };
        const rows: []KV = if (ix.cleared) &.{} else try ix.backend.vt.keyRange(ix.backend.ctx, a, flo, fhi, if (limit) |l| l + dels else 0, reverse);
        var out = std.array_list.Managed(KV).init(a);
        for (rows) |r| if (!mine.contains(r.key)) try out.append(r);
        var mi = mine.iterator();
        while (mi.next()) |e| if (e.value_ptr.*) |v| try out.append(.{ .key = @constCast(e.key_ptr.*), .value = v });
        const Ord = struct {
            fn lt(rev: bool, x: KV, y: KV) bool {
                const o = std.mem.order(u8, x.key, y.key);
                return if (rev) o == .gt else o == .lt;
            }
        };
        if (mine.count() > 0) std.mem.sort(KV, out.items, reverse, Ord.lt);
        const n = if (limit) |l| @min(l, out.items.len) else out.items.len;
        const res = try a.alloc(Row, n);
        for (out.items[0..n], res) |kv, *r| r.* = .{ .key = kv.key[1..], .value = cbor.decode(a, kv.value) catch return error.BadIndex };
        return res;
    }
    fn scan(ix: *Index, a: std.mem.Allocator, m: Map, lo: ?[]const u8, hi: ?[]const u8) ![]Row {
        return ix.range(a, m, lo, hi, null, false);
    }
    fn scanPrefix(ix: *Index, a: std.mem.Allocator, m: Map, prefix: []const u8) ![]Row {
        return ix.range(a, m, prefix, try successor(a, prefix), null, false);
    }

    fn blockValue(ix: *Index, a: std.mem.Allocator, c: []const u8) !Value {
        const b = (try ix.backend.vt.get(ix.backend.ctx, a, c)) orelse return error.NotFound;
        return cbor.decode(a, b);
    }

    fn putValue(ix: *Index, a: std.mem.Allocator, v: Value) ![]u8 {
        const blk = try cbor.block(a, v);
        if (ix.read_only) return error.ReadOnly;
        try ix.ensureBatch(); // into the write: nothing of it lands outside its commit
        try ix.backend.vt.put(ix.backend.ctx, blk.cid, blk.bytes);
        return blk.cid;
    }

    // ------------------------------------------------------------ derivation

    fn readBe64(b: *const [8]u8) i64 {
        return @bitCast(std.mem.readInt(u64, b, .big) ^ (1 << 63));
    }

    fn isKind(v: Value, k: []const u8) bool {
        return std.mem.eql(u8, Value.str(v.get("kind")) orelse return false, k);
    }

    fn optEq(x: ?[]const u8, y: ?[]const u8) bool {
        if (x == null or y == null) return x == null and y == null;
        return std.mem.eql(u8, x.?, y.?);
    }

    fn headKey(a: std.mem.Allocator, name: []const u8) ![]u8 {
        var k = std.array_list.Managed(u8).init(a);
        try strKey(&k, name);
        return k.items;
    }

    fn moveHead(ix: *Index, a: std.mem.Allocator, o: Value, tip: Value) !void {
        const name = Value.str(o.get("name")) orelse return;
        const k = try headKey(a, name);
        if (Value.cidOf(tip.get("tree"))) |t| try ix.mapPut(.heads, k, .{ .cid = t }) else try ix.mapDel(.heads, k);
    }

    fn chainValue(a: std.mem.Allocator, tip: []const u8, seq: i64, kind: ?[]const u8) !Value {
        var m = cbor.MapBuilder.init(a);
        try m.put("tip", .{ .cid = tip });
        try m.put("seq", cbor.int(seq));
        try m.put("kind", cbor.optStr(kind));
        return m.value();
    }

    /// register(): the chain at its origin. false if already there.
    fn register(ix: *Index, a: std.mem.Allocator, cid: []const u8, o: Value) !bool {
        if (try ix.mapGet(a, .chains, cid) != null) return false;
        try ix.mapPut(.chains, cid, try chainValue(a, cid, 0, Value.str(o.get("kind"))));
        return true;
    }

    /// 0.5.2: an update of the {kind: "on"} chain into the `on` map (on.zig): an `on` at
    /// name ‖ 0 ‖ seq, an `off` (0.5.3) deleting the name's key whose update names the same app,
    /// role and fn.
    fn writeOn(ix: *Index, a: std.mem.Allocator, origin: []const u8, seq: i64, cid: []const u8, u: Value) !void {
        const row = (try ix.mapGet(a, .chains, origin)) orelse return;
        if (!std.mem.eql(u8, Value.str(row.get("kind")) orelse "", onm.KIND)) return;
        const name = Value.str(u.get("name")) orelse return;
        const app = Value.str(u.get("app")) orelse return;
        const op = Value.str(u.get("op")) orelse return;
        if (std.mem.eql(u8, op, "on")) return ix.mapPut(.on, try cat(a, .{ name, &[_]u8{0}, seq }), .{ .cid = cid });
        if (!std.mem.eql(u8, op, "off")) return;
        const role = Value.str(u.get("role")) orelse return;
        const func = Value.str(u.get("fn")) orelse return;
        for (try ix.scanPrefix(a, .on, try cat(a, .{ name, &[_]u8{0} }))) |kv| {
            const uc = Value.cidOf(kv.value) orelse continue;
            const was = try ix.blockValue(a, uc);
            if (std.mem.eql(u8, Value.str(was.get("app")) orelse "", app) and
                std.mem.eql(u8, Value.str(was.get("role")) orelse "", role) and
                std.mem.eql(u8, Value.str(was.get("fn")) orelse "", func)) try ix.mapDel(.on, kv.key);
        }
    }

    /// 0.5.2: the subscriptions to `name` exactly, in key order (the order they were made).
    pub fn subscribersOf(ix: *Index, a: std.mem.Allocator, name: []const u8) ![]storem.Subscriber {
        const s = ix.scratch();
        const prefix = try cat(s, .{ name, &[_]u8{0} });
        var out = std.array_list.Managed(storem.Subscriber).init(a);
        for (try ix.scanPrefix(s, .on, prefix)) |kv| {
            if (kv.key.len != prefix.len + 8) continue;
            const uc = Value.cidOf(kv.value) orelse return error.BadIndex;
            const sub = onm.subOf(try ix.blockValue(s, uc), readBe64(kv.key[prefix.len..][0..8])) orelse return error.BadIndex;
            try out.append(.{ .app = try a.dupe(u8, sub.app), .role = try a.dupe(u8, sub.role), .func = try a.dupe(u8, sub.func), .seq = sub.seq });
        }
        return out.items;
    }

    /// A version as the event index orders it: tick ‖ i (numbers as every map's).
    pub fn versionKey(a: std.mem.Allocator, v: storem.Version) ![]u8 {
        return cat(a, .{ v.tick, v.i });
    }

    /// An event index key: the name, a 0, the version.
    pub fn eventKey(a: std.mem.Allocator, name: []const u8, v: storem.Version) ![]u8 {
        return cat(a, .{ name, &[_]u8{0}, try versionKey(a, v) });
    }

    const VersionedRow = struct { name: []const u8, version_key: []const u8, version: storem.Version, record: []const u8 };

    fn parseEventKey(key: []const u8, v: Value) !VersionedRow {
        const z = std.mem.indexOfScalar(u8, key, 0) orelse return error.BadIndex;
        const rest = key[z + 1 ..];
        if (rest.len != 16) return error.BadIndex;
        return .{
            .name = key[0..z],
            .version_key = rest,
            .version = .{ .tick = readBe64(rest[0..8]), .i = readBe64(rest[8..16]) },
            .record = Value.cidOf(v) orelse return error.BadIndex,
        };
    }


    /// The event index read (0.5.0): the events under a name (or every name a prefix starts),
    /// strictly after `after`, the last per name with `latest`, the first `limit`; newest last.
    pub fn eventsRead(ix: *Index, a: std.mem.Allocator, q: storem.EventsQuery) ![]storem.EventRow {
        const s = ix.scratch();
        const prefix = if (q.prefix) q.name else try cat(s, .{ q.name, &[_]u8{0} });
        const after: ?[]const u8 = if (q.after) |v| try versionKey(s, v) else null;
        var rows = std.array_list.Managed(VersionedRow).init(s);
        // WP-K4: one name and `after`: the read starts just past `after` (the least key above
        // name ‖ 0 ‖ version(after) is that key ‖ 0) instead of reading every event of the name — the
        // same rows, a cost that follows what comes after it. A prefix spans names: read whole.
        const lo = if (!q.prefix and after != null) try cat(s, .{ prefix, after.?, &[_]u8{0} }) else prefix;
        const hi = try successor(s, prefix);
        const kvs = if (!q.prefix and q.latest)
            // WP-K9: the last of one name: one backward step from the name's end.
            try ix.range(s, .events, lo, hi, 1, true)
        else if (!q.prefix and q.limit != null)
            // WP-S2: the first `limit` of one name: a page costs the page.
            try ix.range(s, .events, lo, hi, q.limit.?, false)
        else
            try ix.range(s, .events, lo, hi, null, false);
        for (kvs) |kv| {
            const r = try parseEventKey(kv.key, kv.value);
            if (after) |x| if (std.mem.order(u8, r.version_key, x) != .gt) continue;
            // The keys come by name, then version: the last of a name replaces the one before.
            if (q.latest and rows.items.len > 0 and std.mem.eql(u8, rows.items[rows.items.len - 1].name, r.name)) {
                rows.items[rows.items.len - 1] = r;
                continue;
            }
            try rows.append(r);
        }
        std.mem.sort(VersionedRow, rows.items, {}, struct {
            fn lt(_: void, x: VersionedRow, y: VersionedRow) bool {
                return std.mem.order(u8, x.version_key, y.version_key) == .lt;
            }
        }.lt);
        const n = if (q.limit) |l| @min(l, rows.items.len) else rows.items.len;
        const out = try a.alloc(storem.EventRow, n);
        for (rows.items[0..n], out) |r, *o| o.* = .{
            .name = try a.dupe(u8, r.name),
            .version = r.version,
            .record = try a.dupe(u8, r.record),
        };
        return out;
    }

    /// The chain slice (the one read): the event index read of another source's backend `b`, over its
    /// committed keys (no overlay: nothing of this write is the source's). A key is `v ‖ name ‖ 0 ‖
    /// version`, the version any length ≥ 1 (I-2: opaque; this reads no tick in it). One name and
    /// `after_version`: from the least key above it; `latest`: one backward step; `limit`: the page.
    /// In key order (name, then version); the record read through the source by its CID.
    pub fn sourceRead(a: std.mem.Allocator, b: Backend, q: storem.EventsQuery) ![]storem.SourceRow {
        const tag = [_]u8{Map.events.tag()};
        const prefix = if (q.prefix) try cat(a, .{ &tag, q.name }) else try cat(a, .{ &tag, q.name, &[_]u8{0} });
        const after = q.after_version;
        const lo = if (!q.prefix and after != null) try cat(a, .{ prefix, after.?, &[_]u8{0} }) else prefix;
        const hi = try successor(a, prefix);
        const kvs = if (!q.prefix and q.latest)
            try b.vt.keyRange(b.ctx, a, lo, hi, 1, true)
        else if (!q.prefix and q.limit != null)
            try b.vt.keyRange(b.ctx, a, lo, hi, q.limit.?, false)
        else
            try b.vt.keyRange(b.ctx, a, lo, hi, 0, false);
        const Raw = struct { name: []const u8, version: []const u8, value: []const u8 };
        var rows = std.array_list.Managed(Raw).init(a);
        for (kvs) |kv| {
            if (kv.key.len < 1 or kv.key[0] != tag[0]) return error.BadSource;
            const key = kv.key[1..];
            const z = std.mem.indexOfScalar(u8, key, 0) orelse return error.BadSource;
            const r = Raw{ .name = key[0..z], .version = key[z + 1 ..], .value = kv.value };
            if (r.version.len == 0) return error.BadSource;
            if (after) |x| if (std.mem.order(u8, r.version, x) != .gt) continue;
            if (q.latest and rows.items.len > 0 and std.mem.eql(u8, rows.items[rows.items.len - 1].name, r.name)) {
                rows.items[rows.items.len - 1] = r;
                continue;
            }
            try rows.append(r);
        }
        const n = if (q.limit) |l| @min(l, rows.items.len) else rows.items.len;
        const out = try a.alloc(storem.SourceRow, n);
        for (rows.items[0..n], out) |r, *o| {
            const c = Value.cidOf(cbor.decode(a, r.value) catch return error.BadSource) orelse return error.BadSource;
            o.* = .{
                .name = try a.dupe(u8, r.name),
                .version = try a.dupe(u8, r.version),
                .cid = try a.dupe(u8, c),
                .record = (try b.vt.get(b.ctx, a, c)) orelse return error.SourceRecordMissing,
            };
        }
        return out;
    }

    /// move(): the chain's tip is now `tip` (at `seq`); the maps that follow tips follow.
    fn move(ix: *Index, a: std.mem.Allocator, origin: []const u8, o: Value, old_tip: []const u8, tip: []const u8, seq: i64) !void {
        const kind = Value.str(o.get("kind"));
        try ix.mapPut(.chains, origin, try chainValue(a, tip, seq, kind));
        if (std.mem.eql(u8, old_tip, tip)) return;
        if (isKind(o, "head")) try ix.moveHead(a, o, try ix.blockValue(a, tip));
    }

    // ------------------------------------------------------------ the Store

    pub fn store(ix: *Index) storem.Store {
        return .{ .ctx = ix, .vt = &vtable };
    }

    const vtable = storem.VTable{
        .bytes = bytesFn,
        .has = hasFn,
        .putBlock = putBlockFn,
        .chainOpen = chainOpenFn,
        .chainAppend = chainAppendFn,
        .chainTip = chainTipFn,
        .logAppend = logAppendFn,
        .logTip = logTipFn,
        .stepPut = stepPutFn,
        .latestStep = latestStepFn,
        .firstStep = firstStepFn,
        .headTree = headTreeFn,
        .commit = commitFn,
        .rollback = rollbackFn,
        .reload = reloadFn,
        .events = eventsFn,
        .sourceEvents = sourceEventsFn,
        .chainPart = chainPartFn,
        .subscribers = subscribersFn,
        .replay = replayFn,
    };

    /// Stage S2: a step stated (store.zig stepPut) — its record put, stated under `kernel/step` and
    /// `kernel/thread/<its thread>` at (tick, 0), the tick the next after the latest step's, and its
    /// `stated` items ({name, value: <link>}) each at (tick, its position: 1, 2, …), in the write.
    fn stepPutFn(ctx: *anyopaque, a: std.mem.Allocator, record: Value) anyerror!storem.StepAt {
        const ix = self(ctx);
        if (ix.read_only) return error.ReadOnly;
        const s = ix.scratch();
        const thread = Value.cidOf(record.get("thread")) orelse return error.BadStep;
        const cid = try ix.putValue(a, record);
        const t = ix.pos.tick + 1;
        const link = Value{ .cid = cid };
        try ix.mapPut(.events, try eventKey(s, logm.STEP_FACT, .{ .tick = t, .i = 0 }), link);
        try ix.mapPut(.events, try eventKey(s, try logm.threadFactName(s, thread), .{ .tick = t, .i = 0 }), link);
        if (record.get("stated")) |st| {
            if (st != .array) return error.BadStep;
            for (st.array, 0..) |x, i| {
                const it = logm.itemOf(x) orelse return error.BadStep;
                try ix.mapPut(.events, try eventKey(s, it.name, .{ .tick = t, .i = @intCast(i + 1) }), .{ .cid = it.value });
            }
        }
        ix.pos.tick = t;
        ix.pos.step = Root.of(cid);
        return .{ .tick = t, .cid = cid };
    }

    fn latestStepFn(ctx: *anyopaque, a: std.mem.Allocator) anyerror!?storem.StepAt {
        const ix = self(ctx);
        const c = ix.pos.step.get() orelse return null;
        return .{ .tick = ix.pos.tick, .cid = try a.dupe(u8, c) };
    }

    /// The first `kernel/step` (one forward step from the name's start), or null.
    fn firstStepFn(ctx: *anyopaque, a: std.mem.Allocator) anyerror!?[]u8 {
        const ix = self(ctx);
        const s = ix.scratch();
        const prefix = try cat(s, .{ logm.STEP_FACT, &[_]u8{0} });
        const rows = try ix.range(s, .events, prefix, try successor(s, prefix), 1, false);
        if (rows.len == 0) return null;
        return try a.dupe(u8, Value.cidOf(rows[0].value) orelse return error.BadIndex);
    }

    fn subscribersFn(ctx: *anyopaque, a: std.mem.Allocator, name: []const u8) anyerror![]storem.Subscriber {
        return self(ctx).subscribersOf(a, name);
    }

    fn eventsFn(ctx: *anyopaque, a: std.mem.Allocator, q: storem.EventsQuery) anyerror![]storem.EventRow {
        return self(ctx).eventsRead(a, q);
    }

    fn chainPartFn(ctx: *anyopaque, part: []const u8) anyerror!void {
        const ix = self(ctx);
        if (ix.read_only) return error.ReadOnly;
        if (ix.chain_part != null) return error.OnePartPerWrite;
        ix.chain_part = try ix.ov_arena.allocator().dupe(u8, part);
    }

    fn sourceEventsFn(ctx: *anyopaque, a: std.mem.Allocator, q: storem.EventsQuery) anyerror!?[]storem.SourceRow {
        const ix = self(ctx);
        const b = (try ix.backend.vt.source(ix.backend.ctx, a, q.source orelse return error.NoSource)) orelse return null;
        return try sourceRead(a, b, q);
    }

    fn self(ctx: *anyopaque) *Index {
        return @ptrCast(@alignCast(ctx));
    }

    /// Scratch for one operation (reset at the next commit or rollback).
    fn scratch(ix: *Index) std.mem.Allocator {
        return ix.arena.allocator();
    }

    fn bytesFn(ctx: *anyopaque, a: std.mem.Allocator, cid: []const u8) anyerror!?[]u8 {
        const ix = self(ctx);
        return ix.backend.vt.get(ix.backend.ctx, a, cid);
    }
    fn hasFn(ctx: *anyopaque, cid: []const u8) anyerror!bool {
        const ix = self(ctx);
        return ix.backend.vt.has(ix.backend.ctx, cid);
    }
    /// A block into the write's batch (opened here at its first block): it lands with the write's
    /// commit, or not at all.
    fn putBlockFn(ctx: *anyopaque, cid: []const u8, b: []const u8) anyerror!void {
        const ix = self(ctx);
        if (ix.read_only) return error.ReadOnly;
        try ix.ensureBatch();
        return ix.backend.vt.put(ix.backend.ctx, cid, b);
    }

    fn chainOpenFn(ctx: *anyopaque, a: std.mem.Allocator, origin: Value) anyerror![]u8 {
        const ix = self(ctx);
        const cid = try ix.putValue(a, origin);
        _ = try ix.register(ix.scratch(), cid, origin);
        return cid;
    }

    fn chainAppendFn(ctx: *anyopaque, a: std.mem.Allocator, origin: []const u8, body: Value) anyerror![]u8 {
        const ix = self(ctx);
        const s = ix.scratch();
        const row = (try ix.mapGet(s, .chains, origin)) orelse return error.NotFound;
        const tip = Value.cidOf(row.get("tip")).?;
        const seq: i64 = @intCast((Value.intOf(row.get("seq")) orelse 0) + 1);
        if (!Value.isNumber(body.get("at"))) return error.NoAt;
        var m = cbor.MapBuilder.init(a);
        for (body.map) |e| try m.put(e.key, e.value);
        try m.put("origin", .{ .cid = origin });
        try m.put("prev", .{ .cid = tip });
        try m.put("seq", .{ .int = seq });
        const update = m.value();
        const cid = try ix.putValue(a, update);
        try ix.writeOn(s, origin, seq, cid, update);
        try ix.move(s, origin, try ix.blockValue(s, origin), tip, cid, seq);
        return cid;
    }

    fn chainTipFn(ctx: *anyopaque, a: std.mem.Allocator, origin: []const u8) anyerror!?[]u8 {
        const ix = self(ctx);
        const row = (try ix.mapGet(ix.scratch(), .chains, origin)) orelse return null;
        return try a.dupe(u8, Value.cidOf(row.get("tip")).?);
    }

    /// The next entry, into the write (not saved here: the write's commit saves it — a COMMIT's
    /// write 1): it extends the tip (its `prev`, its time not before the tip's), else refused.
    fn logAppendFn(ctx: *anyopaque, a: std.mem.Allocator, entry: Value) anyerror!storem.AppendResult {
        const ix = self(ctx);
        var ok_prev: bool = undefined;
        var ok_time = true;
        const prev = entry.get("prev");
        if (ix.pos.tip.get()) |t| {
            ok_prev = prev != null and prev.? == .cid and std.mem.eql(u8, prev.?.cid, t);
            const tip = try ix.blockValue(a, t);
            ok_time = stampNs(entry.get("time")) >= stampNs(tip.get("time"));
        } else {
            ok_prev = prev != null and prev.? == .null;
        }
        if (!ok_prev or !ok_time) {
            return .{ .rejected = .{ .reason = .out_of_order, .message = try std.fmt.allocPrint(a, "log: the entry does not extend the tip{s}", .{if (ok_time) "" else " (stamped before it)"}) } };
        }
        const cid = try ix.putValue(a, entry);
        ix.pos.tip = Root.of(cid);
        return .{ .ok = cid };
    }

    fn stampNs(v: ?Value) i128 {
        const t = v orelse return -1;
        if (t != .array or t.array.len != 2) return -1;
        const sec = Value.intOf(t.array[0]) orelse return -1;
        const ns = Value.intOf(t.array[1]) orelse return -1;
        return sec * 1_000_000_000 + ns;
    }

    /// The index's tip (the log's, but while a rebuild is under way).
    fn logTipFn(ctx: *anyopaque, a: std.mem.Allocator) anyerror!?[]u8 {
        const ix = self(ctx);
        return if (ix.pos.tip.get()) |t| try a.dupe(u8, t) else null;
    }

    fn headTreeFn(ctx: *anyopaque, a: std.mem.Allocator, name: []const u8) anyerror!?[]u8 {
        const ix = self(ctx);
        const s = ix.scratch();
        const v = (try ix.mapGet(s, .heads, try headKey(s, name))) orelse return null;
        return try a.dupe(u8, v.cid);
    }

    fn commitFn(ctx: *anyopaque) anyerror!void {
        return self(ctx).commit();
    }

    fn reloadFn(ctx: *anyopaque) anyerror!void {
        return self(ctx).reload();
    }

    fn rollbackFn(ctx: *anyopaque) void {
        self(ctx).rollback();
    }

    fn replayFn(ctx: *anyopaque) void {
        self(ctx).replay = true;
    }

    // ------------------------------------------------------------ reading it all (dump)

    pub fn all(ix: *Index, a: std.mem.Allocator, m: Map) ![]Row {
        return ix.scan(a, m, null, null);
    }
};

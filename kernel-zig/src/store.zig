// The store interface the kernel sees: blocks, chains, the input log, the
// live worklist. One implementation (index.zig): the index as ordered keys
// beside the log, over a key→bytes backend with named pointers — the host's
// store (wasm_store.zig) in the wasm kernel, in memory in the tests. Everything
// returned is allocated from the caller's allocator.
const std = @import("std");
const cbor = @import("cbor");
const Value = cbor.Value;

pub const Rejected = enum {
    bad_signature,
    duplicate_seq,
    duplicate_envelope,
    duplicate_outcome,
    out_of_order,
    /// The chain slice: a ping whose fact's version is not newer than the one this instance took last
    /// for that source and fact (the `taken` map, index.zig): a version is taken once, in order.
    already_taken,
    pub fn text(r: Rejected) []const u8 {
        return switch (r) {
            .bad_signature => "bad-signature",
            .duplicate_seq => "duplicate-seq",
            .duplicate_envelope => "duplicate-envelope",
            .duplicate_outcome => "duplicate-outcome",
            .out_of_order => "out-of-order",
            .already_taken => "already-taken",
        };
    }
};

pub const AppendResult = union(enum) { ok: []u8, rejected: struct { reason: Rejected, message: []u8 } };

/// An event's place (0.8.0): the instance's step number of the update that lists it (`s`: every
/// thread update the scheduler appends takes the next one, its `ord`), the record's index in that
/// update's `emitted` (`i`) — the order, `s` then `i` — and the thread's origin (binary CID), which
/// orders nothing: it finds the update. The stream's id `<s>.<i>.<thread>`.
pub const Place = struct {
    s: i64,
    i: i64,
    thread: []const u8,

    /// The order of places: `s`, then `i`, then the thread's bytes (which never decide: one update
    /// has one step number). The event index's key order (index.zig eventKey) and `after`'s.
    pub fn order(x: Place, y: Place) std.math.Order {
        if (x.s != y.s) return std.math.order(x.s, y.s);
        if (x.i != y.i) return std.math.order(x.i, y.i);
        return std.mem.order(u8, x.thread, y.thread);
    }
};

/// WP-K4: a place as records and frames write it, {s, i, thread: <cid>} (`s` ≥ 1, `i` ≥ 0); null
/// when it is not one.
pub fn placeOf(v: ?Value) ?Place {
    const p = v orelse return null;
    if (p != .map) return null;
    const sn = Value.intOf(p.get("s")) orelse return null;
    const i = Value.intOf(p.get("i")) orelse return null;
    const t = Value.cidOf(p.get("thread")) orelse return null;
    if (sn < 1 or sn > std.math.maxInt(i64) or i < 0 or i > std.math.maxInt(i64)) return null;
    return .{ .s = @intCast(sn), .i = @intCast(i), .thread = t };
}

pub fn placeValue(a: std.mem.Allocator, p: Place) !Value {
    var m = cbor.MapBuilder.init(a);
    try m.put("s", cbor.int(p.s));
    try m.put("i", cbor.int(p.i));
    try m.put("thread", .{ .cid = p.thread });
    return m.value();
}

/// A read of the event index (0.5.0): the events under `name` exactly, or (`prefix`) every name
/// that starts with it; only those strictly after `after`; with `latest`, the last per name; at
/// most `limit` (the first, in log order).
///
/// The chain slice (the one read): `source` names another source — another instance by its handle,
/// or `chain` (one path segment) — read through that source's gate (I-4); its facts have no place but
/// a version, opaque bytes (I-2: "newer" sorts after), and `after_version` stands for `after`.
pub const EventsQuery = struct {
    name: []const u8,
    prefix: bool = false,
    after: ?Place = null,
    limit: ?usize = null,
    latest: bool = false,
    source: ?[]const u8 = null,
    after_version: ?[]const u8 = null,
};

/// The chain slice: the version of a fact a ping took (opaque bytes), and the entry that took it.
pub const Taken = struct { version: []u8, entry: []u8 };

/// One fact of another source (the chain slice): its name, its version (opaque bytes, the key's
/// tail after `name ‖ 0`), its record's CID and the record's bytes (read through the source).
pub const SourceRow = struct { name: []u8, version: []u8, cid: []u8, record: []u8 };

/// One indexed event: its name, its place, its record's CID.
pub const EventRow = struct { name: []u8, place: Place, record: []u8 };

/// One subscription to a name (0.5.2, the `on` map: on.zig): the app, its program's role and the
/// function, and the seq of the {kind: "on"} chain's update that made it — the order they were made.
pub const Subscriber = struct { app: []u8, role: []u8, func: []u8, seq: i64 };

pub const VTable = struct {
    bytes: *const fn (ctx: *anyopaque, a: std.mem.Allocator, cid: []const u8) anyerror!?[]u8,
    has: *const fn (ctx: *anyopaque, cid: []const u8) anyerror!bool,
    putBlock: *const fn (ctx: *anyopaque, cid: []const u8, bytes: []const u8) anyerror!void,
    chainOpen: *const fn (ctx: *anyopaque, a: std.mem.Allocator, origin: Value) anyerror![]u8,
    chainAppend: *const fn (ctx: *anyopaque, a: std.mem.Allocator, origin: []const u8, body: Value) anyerror![]u8,
    /// null: no such chain (NotFound).
    chainTip: *const fn (ctx: *anyopaque, a: std.mem.Allocator, origin: []const u8) anyerror!?[]u8,
    /// Updates only, in seq order (without the origin). null: no such chain.
    chainUpdates: *const fn (ctx: *anyopaque, a: std.mem.Allocator, origin: []const u8) anyerror!?[][]u8,
    logAppend: *const fn (ctx: *anyopaque, a: std.mem.Allocator, entry: Value) anyerror!AppendResult,
    logTip: *const fn (ctx: *anyopaque, a: std.mem.Allocator) anyerror!?[]u8,
    logFrom: *const fn (ctx: *anyopaque, a: std.mem.Allocator, from: i64) anyerror![][]u8,
    /// WP-K9: the entry at `n` — one lookup in the log map, never the log — or null.
    logAt: *const fn (ctx: *anyopaque, a: std.mem.Allocator, n: i64) anyerror!?[]u8,
    /// The entry whose unique key is `cid` (a signed request record: index.zig uniqueOf).
    logByUnique: *const fn (ctx: *anyopaque, a: std.mem.Allocator, cid: []const u8) anyerror!?[]u8,
    resting: *const fn (ctx: *anyopaque, a: std.mem.Allocator) anyerror![][]u8,
    /// WP-K9: the resting threads whose tip has step number 0 — no update yet (or an update with no `ord`):
    /// the ones `start` can step, in `resting`'s order, without reading every thread that rests.
    unstepped: *const fn (ctx: *anyopaque, a: std.mem.Allocator) anyerror![][]u8,
    awaiting: *const fn (ctx: *anyopaque, a: std.mem.Allocator, envelope: []const u8) anyerror![][]u8,
    threads: *const fn (ctx: *anyopaque, a: std.mem.Allocator) anyerror![][]u8,
    /// The tree a named head names, or null if it never moved.
    headTree: *const fn (ctx: *anyopaque, a: std.mem.Allocator, name: []const u8) anyerror!?[]u8,
    cursorGet: *const fn (ctx: *anyopaque) anyerror!i64,
    /// Sets the cursor (an entry is processed); saved by the write's commit.
    cursorSet: *const fn (ctx: *anyopaque, n: i64) anyerror!void,
    /// THE WRITE (index.zig commit): the blocks, the entry saved or the entries processed and the
    /// index changes since the last commit, all or nothing. error.PointerMoved: another writer moved
    /// `log` (the slot) or `cursor` (the processor's position) first — nothing written; `reload`.
    /// On an error the caller rolls back.
    commit: *const fn (ctx: *anyopaque) anyerror!void,
    /// Nothing of the write since the last commit is written.
    rollback: *const fn (ctx: *anyopaque) void,
    /// Design 2b-2: the write dropped and the position the store holds taken in again (the `log`
    /// tip, the processor's `cursor`): after a write another writer's move refused.
    reload: *const fn (ctx: *anyopaque) anyerror!void,
    /// 0.5.0: the event index read (index.zig `events`), newest last.
    events: *const fn (ctx: *anyopaque, a: std.mem.Allocator, q: EventsQuery) anyerror![]EventRow,
    /// The chain slice: the event index read of another source (`q.source`), in key order (name, then
    /// version); null: no such source.
    sourceEvents: *const fn (ctx: *anyopaque, a: std.mem.Allocator, q: EventsQuery) anyerror!?[]SourceRow,
    /// The chain slice: names, on the write, the transaction it commits to the chain — `beef` the CID
    /// of the BEEF's bytes as one raw block put in the same write. The write's commit then lands with
    /// the chain's or not at all (error.ConditionLost: a condition of the write lost, nothing written).
    chainTx: *const fn (ctx: *anyopaque, beef: []const u8) anyerror!void,
    /// The chain slice: the version of `fact` this instance last took from `source` (a ping entry's
    /// door.read) and the entry that took it; null: none taken.
    taken: *const fn (ctx: *anyopaque, a: std.mem.Allocator, source: []const u8, fact: []const u8) anyerror!?Taken,
    /// 0.5.2: the subscriptions to `name` exactly (index.zig `on`), in the order they were made.
    subscribers: *const fn (ctx: *anyopaque, a: std.mem.Allocator, name: []const u8) anyerror![]Subscriber,
    /// 0.5.4: the threads resting on event name `name` (index.zig `awaits`), in the order they began resting.
    restingOn: *const fn (ctx: *anyopaque, a: std.mem.Allocator, name: []const u8) anyerror![][]u8,
    /// 0.8.0: the greatest step number (`ord`) of any thread update so far, or of a fact stated
    /// with `stateFact` (design 2e); 0: none.
    lastStep: *const fn (ctx: *anyopaque) anyerror!i64,
    /// Design 2e: a fact the kernel states with no thread update listing it (an admitted entry's,
    /// when the entry is processed: log.zig requestFact) — its record put, its key in the event
    /// index at `place` (whose step number `place.s` the instance's step number then is), in the
    /// open write. The record's CID.
    stateFact: *const fn (ctx: *anyopaque, a: std.mem.Allocator, name: []const u8, record: Value, place: Place) anyerror![]u8,
    /// A rebuild under way (index.zig): the next entry the log holds beyond the index, into the
    /// write (its processing the caller's, in the same write); false: none.
    adoptTail: *const fn (ctx: *anyopaque) anyerror!bool,
    /// The signer's recorded answer for (thread, step, call): its {kind: "oracle"} record's CID, or null.
    signerAnswer: *const fn (ctx: *anyopaque, a: std.mem.Allocator, thread: []const u8, step: i64, i: usize) anyerror!?[]u8,
    /// A signer answer recorded by this write (kept outside the index: a replay cannot make it again).
    signerRecord: *const fn (ctx: *anyopaque, thread: []const u8, step: i64, i: usize, rec: []const u8) anyerror!void,
};

pub const Store = struct {
    ctx: *anyopaque,
    vt: *const VTable,

    pub fn bytes(s: Store, a: std.mem.Allocator, cid: []const u8) !?[]u8 {
        return s.vt.bytes(s.ctx, a, cid);
    }
    /// The decoded record, or null if absent. A block that is not dag-cbor fails.
    pub fn get(s: Store, a: std.mem.Allocator, cid: []const u8) !?Value {
        const b = (try s.bytes(a, cid)) orelse return null;
        return try cbor.decode(a, b);
    }
    /// store.get(c).catch(() => undefined): null for absent or undecodable.
    pub fn getOpt(s: Store, a: std.mem.Allocator, cid: []const u8) ?Value {
        return s.get(a, cid) catch null;
    }
    pub fn has(s: Store, cid: []const u8) !bool {
        return s.vt.has(s.ctx, cid);
    }
    pub fn putBlock(s: Store, cid: []const u8, b: []const u8) !void {
        return s.vt.putBlock(s.ctx, cid, b);
    }
    pub fn put(s: Store, a: std.mem.Allocator, v: Value) ![]u8 {
        const blk = try cbor.block(a, v);
        try s.putBlock(blk.cid, blk.bytes);
        return blk.cid;
    }
    pub fn chainOpen(s: Store, a: std.mem.Allocator, origin: Value) ![]u8 {
        return s.vt.chainOpen(s.ctx, a, origin);
    }
    pub fn chainAppend(s: Store, a: std.mem.Allocator, origin: []const u8, body: Value) ![]u8 {
        return s.vt.chainAppend(s.ctx, a, origin, body);
    }
    pub fn chainTip(s: Store, a: std.mem.Allocator, origin: []const u8) !?[]u8 {
        return s.vt.chainTip(s.ctx, a, origin);
    }
    pub fn chainUpdates(s: Store, a: std.mem.Allocator, origin: []const u8) !?[][]u8 {
        return s.vt.chainUpdates(s.ctx, a, origin);
    }
    pub fn logAppend(s: Store, a: std.mem.Allocator, entry: Value) !AppendResult {
        return s.vt.logAppend(s.ctx, a, entry);
    }
    pub fn logTip(s: Store, a: std.mem.Allocator) !?[]u8 {
        return s.vt.logTip(s.ctx, a);
    }
    pub fn logFrom(s: Store, a: std.mem.Allocator, from: i64) ![][]u8 {
        return s.vt.logFrom(s.ctx, a, from);
    }
    pub fn logAt(s: Store, a: std.mem.Allocator, n: i64) !?[]u8 {
        return s.vt.logAt(s.ctx, a, n);
    }
    pub fn byUnique(s: Store, a: std.mem.Allocator, cid: []const u8) !?[]u8 {
        return s.vt.logByUnique(s.ctx, a, cid);
    }
    pub fn resting(s: Store, a: std.mem.Allocator) ![][]u8 {
        return s.vt.resting(s.ctx, a);
    }
    pub fn unstepped(s: Store, a: std.mem.Allocator) ![][]u8 {
        return s.vt.unstepped(s.ctx, a);
    }
    pub fn awaiting(s: Store, a: std.mem.Allocator, envelope: []const u8) ![][]u8 {
        return s.vt.awaiting(s.ctx, a, envelope);
    }
    pub fn threads(s: Store, a: std.mem.Allocator) ![][]u8 {
        return s.vt.threads(s.ctx, a);
    }
    pub fn headTree(s: Store, a: std.mem.Allocator, name: []const u8) !?[]u8 {
        return s.vt.headTree(s.ctx, a, name);
    }
    pub fn cursorGet(s: Store) !i64 {
        return s.vt.cursorGet(s.ctx);
    }
    pub fn cursorSet(s: Store, n: i64) !void {
        return s.vt.cursorSet(s.ctx, n);
    }
    pub fn commit(s: Store) !void {
        return s.vt.commit(s.ctx);
    }
    pub fn rollback(s: Store) void {
        s.vt.rollback(s.ctx);
    }
    pub fn reload(s: Store) !void {
        return s.vt.reload(s.ctx);
    }
    pub fn adoptTail(s: Store) !bool {
        return s.vt.adoptTail(s.ctx);
    }
    pub fn signerAnswer(s: Store, a: std.mem.Allocator, thread: []const u8, step: i64, i: usize) !?[]u8 {
        return s.vt.signerAnswer(s.ctx, a, thread, step, i);
    }
    pub fn signerRecord(s: Store, thread: []const u8, step: i64, i: usize, rec: []const u8) !void {
        return s.vt.signerRecord(s.ctx, thread, step, i, rec);
    }
    pub fn events(s: Store, a: std.mem.Allocator, q: EventsQuery) ![]EventRow {
        return s.vt.events(s.ctx, a, q);
    }
    pub fn sourceEvents(s: Store, a: std.mem.Allocator, q: EventsQuery) !?[]SourceRow {
        return s.vt.sourceEvents(s.ctx, a, q);
    }
    pub fn chainTx(s: Store, beef: []const u8) !void {
        return s.vt.chainTx(s.ctx, beef);
    }
    pub fn taken(s: Store, a: std.mem.Allocator, source: []const u8, fact: []const u8) !?Taken {
        return s.vt.taken(s.ctx, a, source, fact);
    }
    pub fn subscribers(s: Store, a: std.mem.Allocator, name: []const u8) ![]Subscriber {
        return s.vt.subscribers(s.ctx, a, name);
    }
    pub fn lastStep(s: Store) !i64 {
        return s.vt.lastStep(s.ctx);
    }
    pub fn restingOn(s: Store, a: std.mem.Allocator, name: []const u8) ![][]u8 {
        return s.vt.restingOn(s.ctx, a, name);
    }
    pub fn stateFact(s: Store, a: std.mem.Allocator, name: []const u8, record: Value, place: Place) ![]u8 {
        return s.vt.stateFact(s.ctx, a, name, record, place);
    }
};

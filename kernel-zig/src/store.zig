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
    /// The chain slice: a ping whose fact's version is not newer than the one its route took last
    /// for that source and fact (its latest `kernel/taken/…`): a version is taken once per route, in order.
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

/// A fact's version: the tick of the step that stated it (every step takes the next one: the tick is
/// the version of the latest `kernel/step`) and the statement's position in that step (`i`: 0 the
/// step's own statement — its record under `kernel/step` and `kernel/thread/<T>` — then 1, 2, … what
/// the step stated, its `stated`, in order). The order, `tick` then `i`; the event index's key tail.
pub const Version = struct {
    tick: i64,
    i: i64,

    /// The order of versions: `tick`, then `i`. The event index's key order (index.zig eventKey)
    /// and `after`'s.
    pub fn order(x: Version, y: Version) std.math.Order {
        if (x.tick != y.tick) return std.math.order(x.tick, y.tick);
        return std.math.order(x.i, y.i);
    }
};

/// A version as rows and records hand it: {tick, i}.
pub fn versionValue(a: std.mem.Allocator, v: Version) !Value {
    var m = cbor.MapBuilder.init(a);
    try m.put("tick", cbor.int(v.tick));
    try m.put("i", cbor.int(v.i));
    return m.value();
}

/// A read of the event index (0.5.0): the events under `name` exactly, or (`prefix`) every name
/// that starts with it; only those strictly after `after`; with `latest`, the last per name; at
/// most `limit` (the first, in log order).
///
/// The chain slice (the one read): `source` names another source — another instance by its handle,
/// or `chain` (one path segment) — read through that source's gate (I-4); its facts' versions are
/// opaque bytes (I-2: "newer" sorts after), and `after_version` stands for `after`.
pub const EventsQuery = struct {
    name: []const u8,
    prefix: bool = false,
    after: ?Version = null,
    limit: ?usize = null,
    latest: bool = false,
    source: ?[]const u8 = null,
    after_version: ?[]const u8 = null,
};

/// The latest step (stage S2): its tick (the version of the latest `kernel/step`) and its record's CID.
pub const StepAt = struct { tick: i64, cid: []u8 };

/// One fact of another source (the chain slice): its name, its version (opaque bytes, the key's
/// tail after `name ‖ 0`), its record's CID and the record's bytes (read through the source).
pub const SourceRow = struct { name: []u8, version: []u8, cid: []u8, record: []u8 };

/// One indexed event: its name, its version, its record's CID.
pub const EventRow = struct { name: []u8, version: Version, record: []u8 };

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
    logAppend: *const fn (ctx: *anyopaque, a: std.mem.Allocator, entry: Value) anyerror!AppendResult,
    logTip: *const fn (ctx: *anyopaque, a: std.mem.Allocator) anyerror!?[]u8,
    /// Stage S2: a step stated — its record put, and stated under `kernel/step` and
    /// `kernel/thread/<its thread>` at (tick, 0), the tick the next after the latest step's, and each
    /// of its `stated` items at (tick, 1..), in the open write. The record's CID and its tick.
    stepPut: *const fn (ctx: *anyopaque, a: std.mem.Allocator, record: Value) anyerror!StepAt,
    /// The latest step (this write's included), or null: none.
    latestStep: *const fn (ctx: *anyopaque, a: std.mem.Allocator) anyerror!?StepAt,
    /// The first step's record (the genesis is the first step), or null: none.
    firstStep: *const fn (ctx: *anyopaque, a: std.mem.Allocator) anyerror!?[]u8,
    /// The tree a named head names, or null if it never moved.
    headTree: *const fn (ctx: *anyopaque, a: std.mem.Allocator, name: []const u8) anyerror!?[]u8,
    /// THE WRITE (index.zig commit): the blocks, the entry saved and the steps stated since the last
    /// commit, all or nothing, held to the one guard (the latest `kernel/step` this writer read is
    /// still the latest: else error.ConditionLost) and, a write that saves an entry, to `log` (another
    /// writer moved it first: error.PointerMoved) — nothing written; `reload`. On an error the caller
    /// rolls back.
    commit: *const fn (ctx: *anyopaque) anyerror!void,
    /// Nothing of the write since the last commit is written.
    rollback: *const fn (ctx: *anyopaque) void,
    /// Design 2b-2: the write dropped and the position the store holds taken in again (the `log`
    /// tip, the latest step): after a write the guard or another writer's move refused.
    reload: *const fn (ctx: *anyopaque) anyerror!void,
    /// 0.5.0: the event index read (index.zig `events`), newest last.
    events: *const fn (ctx: *anyopaque, a: std.mem.Allocator, q: EventsQuery) anyerror![]EventRow,
    /// The chain slice: the event index read of another source (`q.source`), in key order (name, then
    /// version); null: no such source.
    sourceEvents: *const fn (ctx: *anyopaque, a: std.mem.Allocator, q: EventsQuery) anyerror!?[]SourceRow,
    /// The chain module's part of the write (dag-cbor: its fact writes, blocks, reliances). The
    /// write's commit then lands with the chain's or not at all (error.ConditionLost: a condition of
    /// the write lost, nothing written).
    chainPart: *const fn (ctx: *anyopaque, part: []const u8) anyerror!void,
    /// The chain slice: the version of `fact` from `source` this instance last took at the event
    /// route `route` (a ping entry's door.read and its name) and the entry that took it; null: none
    /// taken there (plan-host-events.md section 9: the mark is per route).
    /// 0.5.2: the subscriptions to `name` exactly (index.zig `on`), in the order they were made.
    subscribers: *const fn (ctx: *anyopaque, a: std.mem.Allocator, name: []const u8) anyerror![]Subscriber,
    /// The open write is a rebuild's (scheduler.zig catchUp): its commit marks it a replay to the
    /// store (index.zig Backend.replay: no number, nothing reported).
    replay: *const fn (ctx: *anyopaque) void,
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
    pub fn logAppend(s: Store, a: std.mem.Allocator, entry: Value) !AppendResult {
        return s.vt.logAppend(s.ctx, a, entry);
    }
    pub fn logTip(s: Store, a: std.mem.Allocator) !?[]u8 {
        return s.vt.logTip(s.ctx, a);
    }
    pub fn stepPut(s: Store, a: std.mem.Allocator, record: Value) !StepAt {
        return s.vt.stepPut(s.ctx, a, record);
    }
    pub fn latestStep(s: Store, a: std.mem.Allocator) !?StepAt {
        return s.vt.latestStep(s.ctx, a);
    }
    pub fn firstStep(s: Store, a: std.mem.Allocator) !?[]u8 {
        return s.vt.firstStep(s.ctx, a);
    }
    pub fn headTree(s: Store, a: std.mem.Allocator, name: []const u8) !?[]u8 {
        return s.vt.headTree(s.ctx, a, name);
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
    pub fn replay(s: Store) void {
        s.vt.replay(s.ctx);
    }
    pub fn events(s: Store, a: std.mem.Allocator, q: EventsQuery) ![]EventRow {
        return s.vt.events(s.ctx, a, q);
    }
    pub fn sourceEvents(s: Store, a: std.mem.Allocator, q: EventsQuery) !?[]SourceRow {
        return s.vt.sourceEvents(s.ctx, a, q);
    }
    pub fn chainPart(s: Store, part: []const u8) !void {
        return s.vt.chainPart(s.ctx, part);
    }
    pub fn subscribers(s: Store, a: std.mem.Allocator, name: []const u8) ![]Subscriber {
        return s.vt.subscribers(s.ctx, a, name);
    }
};

// The store interface the kernel sees: blocks, the facts, the input log, the
// live worklist. One implementation (index.zig): the index as ordered keys
// beside the log, over a key→bytes backend with named pointers — the host's
// store (wasm_store.zig) in the wasm kernel, in memory in the tests. Everything
// returned is allocated from the caller's allocator.
const std = @import("std");
const cbor = @import("cbor");
/// The name every step is stated under (log.zig STEP_FACT).
const STEP_FACT = @import("log.zig").STEP_FACT;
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

/// A fact's version: the tick of the step that stated it (the store gives each step the next one
/// when it settles it: the tick is the version of the newest `kernel/step`) and the statement's
/// position in that step (`i`: 0 the step itself — the settled step under `kernel/step` and
/// `kernel/thread/<T>` — then 1, 2, … its facts, in order). The order, `tick` then `i`; the event
/// index's key tail. A fact the running step stated is at no tick yet: `this_step` (it sorts after
/// every settled one), handed as {i} (versionValue: "this step, place i").
pub const Version = struct {
    tick: i64,
    i: i64,

    /// The tick of the running step's own facts: none yet (the store gives it at the commit).
    pub const this_step: i64 = std.math.maxInt(i64);

    /// The order of versions: `tick`, then `i`. The event index's key order (index.zig eventKey)
    /// and `after`'s.
    pub fn order(x: Version, y: Version) std.math.Order {
        if (x.tick != y.tick) return std.math.order(x.tick, y.tick);
        return std.math.order(x.i, y.i);
    }
};

/// A version as rows and records hand it: {tick, i}; the running step's own: {i}.
pub fn versionValue(a: std.mem.Allocator, v: Version) !Value {
    var m = cbor.MapBuilder.init(a);
    if (v.tick != Version.this_step) try m.put("tick", cbor.int(v.tick));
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

/// The newest step: its tick (the version of the newest `kernel/step`) and its settled record's CID.
pub const StepAt = struct { tick: i64, cid: []u8 };

/// One fact of another source (the chain slice): its name, its version (opaque bytes, the key's
/// tail after `name ‖ 0`), its record's CID and the record's bytes (read through the source).
pub const SourceRow = struct { name: []u8, version: []u8, cid: []u8, record: []u8 };

/// One indexed event: its name, its version, its record's CID.
pub const EventRow = struct { name: []u8, version: Version, record: []u8 };

pub const VTable = struct {
    bytes: *const fn (ctx: *anyopaque, a: std.mem.Allocator, cid: []const u8) anyerror!?[]u8,
    has: *const fn (ctx: *anyopaque, cid: []const u8) anyerror!bool,
    putBlock: *const fn (ctx: *anyopaque, cid: []const u8, bytes: []const u8) anyerror!void,
    logAppend: *const fn (ctx: *anyopaque, a: std.mem.Allocator, entry: Value) anyerror!AppendResult,
    logTip: *const fn (ctx: *anyopaque, a: std.mem.Allocator) anyerror!?[]u8,
    /// Part B: the one step the open write settles — {thread, facts: [{name, id}], ended, client?,
    /// kernel: <the kernel's part>} — handed to the store with its commit, which settles it (its
    /// tick, its parent; index.zig header). A second in one write: error.OneStepPerWrite.
    stepPut: *const fn (ctx: *anyopaque, step: Value) anyerror!void,
    /// The write opened before its first read (B.7): what it reads from here is what it depends on.
    begin: *const fn (ctx: *anyopaque) anyerror!void,
    /// THE WRITE (index.zig commit): the blocks, the entry saved and the step it settles, all or
    /// nothing, held to what the write read since its begin (a read it depends on changed:
    /// error.ConditionLost) and, a write that saves an entry, to `log` (another writer moved it first:
    /// error.PointerMoved) — nothing written; `reload`. On an error the caller rolls back.
    commit: *const fn (ctx: *anyopaque) anyerror!void,
    /// Nothing of the write since the last commit is written.
    rollback: *const fn (ctx: *anyopaque) void,
    /// Design 2b-2: the write dropped and the position the store holds taken in again (the `log`
    /// tip): after a write a changed read or another writer's move refused.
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
    pub fn logAppend(s: Store, a: std.mem.Allocator, entry: Value) !AppendResult {
        return s.vt.logAppend(s.ctx, a, entry);
    }
    pub fn logTip(s: Store, a: std.mem.Allocator) !?[]u8 {
        return s.vt.logTip(s.ctx, a);
    }
    pub fn stepPut(s: Store, step: Value) !void {
        return s.vt.stepPut(s.ctx, step);
    }
    pub fn begin(s: Store) !void {
        return s.vt.begin(s.ctx);
    }
    /// The newest settled step, read through `events` (kernel/step, latest): its tick and its
    /// record's CID; null: none.
    pub fn latestStep(s: Store, a: std.mem.Allocator) !?StepAt {
        const rows = try s.events(a, .{ .name = STEP_FACT, .latest = true });
        if (rows.len == 0) return null;
        return .{ .tick = rows[0].version.tick, .cid = rows[0].record };
    }
    /// The first settled step's CID (the genesis is the first step), read through `events` (kernel/step,
    /// limit 1); null: none.
    pub fn firstStep(s: Store, a: std.mem.Allocator) !?[]u8 {
        const rows = try s.events(a, .{ .name = STEP_FACT, .limit = 1 });
        if (rows.len == 0) return null;
        return rows[0].record;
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
    pub fn events(s: Store, a: std.mem.Allocator, q: EventsQuery) ![]EventRow {
        return s.vt.events(s.ctx, a, q);
    }
    pub fn sourceEvents(s: Store, a: std.mem.Allocator, q: EventsQuery) !?[]SourceRow {
        return s.vt.sourceEvents(s.ctx, a, q);
    }
    pub fn chainPart(s: Store, part: []const u8) !void {
        return s.vt.chainPart(s.ctx, part);
    }
};

// The store interface the kernel sees: blocks and the facts (the settled steps among them). One
// implementation (index.zig): the index as ordered keys beside the blocks, over a key→bytes
// backend — the host's store (wasm_store.zig) in the wasm kernel, in memory in the tests.
// Everything returned is allocated from the caller's allocator.
const std = @import("std");
const cbor = @import("cbor");
/// The name every step is stated under (log.zig STEP_FACT).
const STEP_FACT = @import("log.zig").STEP_FACT;
const Index = @import("index.zig").Index;
const Value = cbor.Value;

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
/// The chain slice (the one read): `source` names the chain area, `chain` (CHAIN_SOURCE), read
/// through its gate (I-4); its facts' versions are opaque bytes (I-2: "newer" sorts after), and
/// `after_version` stands for `after`. No instance reads another: no handle is a source.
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

/// The one source a read may name: the chain area's facts (the chain slice).
pub const CHAIN_SOURCE = "chain";

/// One fact of the chain area (the chain slice): its name, its version (opaque bytes, the key's
/// tail after `name ‖ 0`), its record's CID and the record's bytes (read through the source).
pub const SourceRow = struct { name: []u8, version: []u8, cid: []u8, record: []u8 };

/// One indexed event: its name, its version, its record's CID.
pub const EventRow = struct { name: []u8, version: Version, record: []u8 };

pub const Store = struct {
    ix: *Index,

    pub fn bytes(s: Store, a: std.mem.Allocator, cid: []const u8) !?[]u8 {
        return s.ix.backend.vt.get(s.ix.backend.ctx, a, cid);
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
        return s.ix.backend.vt.has(s.ix.backend.ctx, cid);
    }
    /// A block into the host's buffer of the call: it lands with the call's step, or not at all.
    pub fn putBlock(s: Store, cid: []const u8, b: []const u8) !void {
        return s.ix.backend.vt.put(s.ix.backend.ctx, cid, b);
    }
    pub fn put(s: Store, a: std.mem.Allocator, v: Value) ![]u8 {
        const blk = try cbor.block(a, v);
        try s.putBlock(blk.cid, blk.bytes);
        return blk.cid;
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
    /// The event index read (index.zig `eventsRead`), newest last.
    pub fn events(s: Store, a: std.mem.Allocator, q: EventsQuery) ![]EventRow {
        return s.ix.eventsRead(a, q);
    }
    /// The chain slice: the event index read of the chain area (`q.source`), in key order (name, then
    /// version); null: the host serves no chain.
    pub fn sourceEvents(s: Store, a: std.mem.Allocator, q: EventsQuery) !?[]SourceRow {
        const b = (try s.ix.backend.vt.source(s.ix.backend.ctx, a, q.source orelse return error.NoSource)) orelse return null;
        return try Index.sourceRead(a, b, q);
    }
};

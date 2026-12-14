// The kernel's index (issue #30; format 34, plan-facts-index R-c): ORDERED KEYS the store keeps
// beside its blocks — the index operations of the storage interface (Backend: keyGet,
// keyRange, keyPut; each engine does them its own way). Each query shape the scheduler asks is its
// own map, a one-byte tag before the map's key, so that the question is a lookup, a range or a
// prefix (numbers are 8-byte big-endian with the sign bit flipped, so they order as numbers; CIDs
// are prefix-free in binary, so concatenations of them split unambiguously; strings are
// uvarint-length-prefixed). The value is dag-cbor (null for the maps that only hold keys):
//
//   v events    name ‖ 0 ‖ tick ‖ i        → content CID         (the facts: every statement, keyed by
//                                                                its name (raw bytes, then a 0) and its
//                                                                version — the tick of the step that
//                                                                stated it and its position in that
//                                                                step (0 the step itself: the settled
//                                                                step under `kernel/step` and
//                                                                `kernel/thread/<T>`; 1, 2, … its
//                                                                facts, in order); the value links the
//                                                                content, so one content under many names
//                                                                is one block; heads, grants, routes,
//                                                                subscriptions are facts like any:
//                                                                no other map)
//   m meta      "format"                   → 38                  (this index's format, FORMAT)
//
// Every map is a function of the steps: two stores that settled the same steps hold the same keys.
//
// THE COMMIT SETTLES THE STEP (kernel-app-agreed-2026-12-10 section 3; plan-ka-stage3 Part B): a
// write carries at most ONE step — {thread, facts: [{name, id}], ended, client?, kernel: <the
// kernel's own part>}, naming no tick and no parent — handed to the store with the write's commit.
// The store settles it there: the next tick after the newest `kernel/step`, the parent that step,
// the settled step {parent?, tick, thread, facts, ended, client?, kernel} a block stated under
// `kernel/step` and `kernel/thread/<T>` at (tick, 0), each fact at (tick, its place). The store
// writes every `v` key; this index writes only the format key (at the first write) and reads.
//
// THE WRITE IS THE HOST'S (plan-ka-stage5): the kernel opens, commits and rolls back nothing. A
// call (wasm.zig skein_enter) reads the store; its blocks and the format key go to the host's
// buffer for that call (`put`, `keyPut`, read back by `get`); the one step it builds is handed out
// with its answer. The host writes the buffer and the step in one write, held to what the call read.
//
const std = @import("std");
const cbor = @import("cbor");
const storem = @import("store.zig");
const cidm = @import("cid");
const Value = cbor.Value;

/// What the index needs of a store: blocks by CID and ordered keys.
pub const Backend = struct {
    ctx: *anyopaque,
    vt: *const VT,

    pub const VT = struct {
        get: *const fn (ctx: *anyopaque, a: std.mem.Allocator, cid: []const u8) anyerror!?[]u8,
        has: *const fn (ctx: *anyopaque, cid: []const u8) anyerror!bool,
        put: *const fn (ctx: *anyopaque, cid: []const u8, bytes: []const u8) anyerror!void,

        // The index operations (plan-facts-index R-b): ordered keys of the store's own, beside its
        // blocks. Reads read the committed keys (a view: its snapshot); a write goes to the host's
        // buffer of the call and lands with the call's step, or not at all.
        /// The value at `key`, or null.
        keyGet: *const fn (ctx: *anyopaque, a: std.mem.Allocator, key: []const u8) anyerror!?[]u8,
        /// The keys in [lo, hi) in key order (reverse: from the last), at most `limit` (0: all).
        /// hi null: no upper bound.
        keyRange: *const fn (ctx: *anyopaque, a: std.mem.Allocator, lo: []const u8, hi: ?[]const u8, limit: usize, reverse: bool) anyerror![]KV,
        keyPut: *const fn (ctx: *anyopaque, key: []const u8, value: []const u8) anyerror!void,

        /// The chain slice: a read-only backend over the chain area (`chain`; no instance reads another) — read with
        /// get/has/keyGet/keyRange; null: no such source. Its keys are an index's (the events map,
        /// `v ‖ name ‖ 0 ‖ version` → the record's CID as dag-cbor); its blocks hold the records.
        /// A backend with no other source (a source's own) answers null.
        source: *const fn (ctx: *anyopaque, a: std.mem.Allocator, name: []const u8) anyerror!?Backend,
    };
};

/// One key and its value, as `keyRange` answers them.
pub const KV = struct { key: []u8, value: []u8 };

/// One key of a map (without its tag) and its value, decoded.
pub const Row = struct { key: []const u8, value: Value };

pub const Map = enum(u8) {
    events,
    meta,

    /// The map's tag: the first byte of each of its keys.
    pub fn tag(m: Map) u8 {
        return switch (m) {
            .events => 'v',
            .meta => 'm',
        };
    }
};

/// The store format this kernel writes (see the header): the maps `v`, `m`; every
/// step settled by the store — {parent?, tick, thread, at, fuel, arrival, facts, ended, client?,
/// kernel} — stated under
/// `kernel/step` and `kernel/thread/<T>` at its version (tick, 0), its facts at (tick, 1, 2, …) — the
/// commit step's `kernel/request`, `kernel/unique`, `kernel/taken`, a follow fact (format 30;
/// format 37: `<app>/tx/<txid>`), a wait's `kernel/await/<S>`, a head's `kernel/head/<name>` (an app's files git trees at heads `<app>/<head>`); no pointer (an
/// instance is its settled steps); a signing thread one step that asked the wallet (format 31: no
/// `kernel/sign/<S>`, no end waiting `from` outside, no door `sign`); a status taken kept as links
/// (format 32, plan-ka-beef-boundary: no answer block — the status thread's opening names the answer
/// by its hash, bytes; the follow fact's `last` links the chain's status record; kernel.beef's door
/// `passed` entry is the chain's pass); a BRC-103 session a fact of the instance (format 33: the
/// handshake's step states `kernel/session/<hex>`; a brc104 answer's signature part names its
/// `yourNonce`); the step the contract with the host (format 34, plan-ka-step-contract: the settled
/// step holds its time, its fuel and its own arrival, a link to the block it arrived as; the kernel's
/// own part holds neither; `kernel/unique/<hex>` and `kernel/claim` state {}); the kernel's own part
/// without the notes' leftovers (format 35, plan-ka-step-context: no step's part holds `request`, and
/// only a thread's admitting step's holds `door`; the later steps read both from the thread's first
/// step); request types by hash (format 36: a request row may name a type, and its request is
/// stored with the type's stored form as its body, the door naming the type, `door.type`; a step that
/// states a typed fact names each one's type in its own part, `types: [{i, type}]`; and the BEEF one
/// such type, whose map stores the envelope and blocks, the pointer record's BUMPs without `block`
/// and `proves`); the chain app (format 37, plan-ka-chain-rework: no kernel.beef, no door `tx`, no
/// status arrival, no kernel.reject; a BEEF a check's `submit` passes is followed under the
/// submitting app, `<app>/tx/<txid hex>`, its content the request's stored body typed with the row's
/// type, in the admitting step's `types`); the doors (format 38, plan-ka-doors: a row names its door,
/// which builds the stored request — no fixed header strip, so a stored request keeps what its door
/// kept; the admitting step's arrival is the stored request, `door.received` gone, and an unsigned
/// request's thread is the hash of that stored record; `door.scheme` names the door that proved the
/// principal; the default door's signature part {sender, protocol, keyID, counterparty, signature}
/// and its once-only key replace the `signed` scheme's). A store in any other format is refused
/// (OLD_FORMAT_REFUSAL); the history of the formats is in the repository's log.
pub const FORMAT: i64 = 38;

/// Why a store in another format than FORMAT is refused, one line.
pub const OLD_FORMAT_REFUSAL = "a store written in an older format: refused — this kernel reads only the format it writes and does not migrate an older one";

pub const Index = struct {
    gpa: std.mem.Allocator,
    backend: Backend,
    /// Scratch for reads (reset after each read that uses it).
    arena: std.heap.ArenaAllocator,
    /// The store holds its format key (it was written): the call that builds the first step puts it
    /// (formatPut).
    formatted: bool = false,
    /// The store is in another format than FORMAT (refused, unread).
    old_format: bool = false,

    pub fn init(gpa: std.mem.Allocator, backend: Backend) !*Index {
        const ix = try gpa.create(Index);
        ix.* = .{ .gpa = gpa, .backend = backend, .arena = std.heap.ArenaAllocator.init(gpa) };
        return ix;
    }

    pub fn deinit(ix: *Index) void {
        ix.arena.deinit();
        ix.gpa.destroy(ix);
    }

    // ------------------------------------------------------------ open

    /// Read the store's format (a meta key): absent, a store never written; another than FORMAT:
    /// `old_format`, nothing more read (the caller refuses it).
    /// true: the store was written (it has its format).
    pub fn load(ix: *Index) !bool {
        const s = ix.scratch();
        defer ix.resetScratch();
        const fmt = try ix.metaInt(s, "format");
        if (fmt) |f| if (f != FORMAT) {
            ix.old_format = true;
            return false;
        };
        ix.formatted = fmt != null;
        return ix.formatted;
    }

    fn metaInt(ix: *Index, a: std.mem.Allocator, name: []const u8) !?i64 {
        const k = try cat(a, .{ &[_]u8{Map.meta.tag()}, name });
        const b = (try ix.backend.vt.keyGet(ix.backend.ctx, a, k)) orelse return null;
        const v = cbor.decode(a, b) catch return error.BadIndex;
        return @intCast(Value.intOf(v) orelse return error.BadIndex);
    }

    // ------------------------------------------------------------ the format key

    /// The format key, put by the call that builds a step on a store that holds none yet (its first
    /// step): into the host's buffer, written with that step.
    pub fn formatPut(ix: *Index) !void {
        if (ix.formatted) return;
        const s = ix.scratch();
        defer ix.resetScratch();
        try ix.backend.vt.keyPut(ix.backend.ctx, try fullKey(s, .meta, "format"), try cbor.encode(s, cbor.int(FORMAT)));
    }

    fn resetScratch(ix: *Index) void {
        _ = ix.arena.reset(.retain_capacity);
    }

    // ------------------------------------------------------------ keys

    fn be64(out: *std.array_list.Managed(u8), n: i64) !void {
        var b: [8]u8 = undefined;
        std.mem.writeInt(u64, &b, @as(u64, @bitCast(n)) ^ (1 << 63), .big);
        try out.appendSlice(&b);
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
    /// reverse, at most `limit` (null: all): the store's committed rows (a step's own facts are its
    /// Said, program.zig eventsRows).
    fn range(ix: *Index, a: std.mem.Allocator, m: Map, lo: ?[]const u8, hi: ?[]const u8, limit: ?usize, reverse: bool) ![]Row {
        const flo = try fullKey(a, m, lo orelse "");
        const fhi = if (hi) |h| try fullKey(a, m, h) else try a.dupe(u8, &[_]u8{m.tag() + 1});
        const rows: []KV = try ix.backend.vt.keyRange(ix.backend.ctx, a, flo, fhi, limit orelse 0, reverse);
        const res = try a.alloc(Row, rows.len);
        for (rows, res) |kv, *r| r.* = .{ .key = kv.key[1..], .value = cbor.decode(a, kv.value) catch return error.BadIndex };
        return res;
    }
    fn scan(ix: *Index, a: std.mem.Allocator, m: Map, lo: ?[]const u8, hi: ?[]const u8) ![]Row {
        return ix.range(a, m, lo, hi, null, false);
    }

    // ------------------------------------------------------------ derivation

    fn readBe64(b: *const [8]u8) i64 {
        return @bitCast(std.mem.readInt(u64, b, .big) ^ (1 << 63));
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

    /// The chain slice (the one read): the event index read of the chain area's backend `b`, over its
    /// committed keys (no overlay: nothing of this write is the chain's). A key is `v ‖ name ‖ 0 ‖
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
            // A ZERO HASH (X7: "nothing is there") has no block behind it: no record bytes.
            const p = cidm.parts(c) catch return error.BadSource;
            const zero = p.digest.len > 0 and std.mem.allEqual(u8, p.digest, 0);
            o.* = .{
                .name = try a.dupe(u8, r.name),
                .version = try a.dupe(u8, r.version),
                .cid = try a.dupe(u8, c),
                .record = if (zero) try a.alloc(u8, 0) else (try b.vt.get(b.ctx, a, c)) orelse return error.SourceRecordMissing,
            };
        }
        return out;
    }

    // ------------------------------------------------------------ the Store

    pub fn store(ix: *Index) storem.Store {
        return .{ .ix = ix };
    }

    /// Scratch for one read (reset after it).
    fn scratch(ix: *Index) std.mem.Allocator {
        return ix.arena.allocator();
    }

    // ------------------------------------------------------------ reading it all (dump)

    pub fn all(ix: *Index, a: std.mem.Allocator, m: Map) ![]Row {
        return ix.scan(a, m, null, null);
    }
};

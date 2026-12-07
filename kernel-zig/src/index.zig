// The kernel's index (issue #30; format 18, plan-facts-index R-c): what SQLite's
// chains/updates/edges/entries tables were, as ORDERED KEYS the store keeps beside its blocks and
// pointers — the index operations of the storage interface (Backend: keyGet, keyRange, keyPut,
// keyDel, keyClear; each engine does them its own way). Each query shape the scheduler asks is its
// own map, a one-byte tag before the map's key, so that the question is a lookup, a range or a
// prefix (numbers are 8-byte big-endian with the sign bit flipped, so they order as numbers; CIDs
// are prefix-free in binary, so concatenations of them split unambiguously; strings are
// uvarint-length-prefixed). The value is dag-cbor (null for the maps that only hold keys):
//
//   l log       n                          → entry CID           (the entries by n)
//   u unique    request record CID         → entry CID           (skein next: a SIGNED request record's entry —
//                                                                an identical signed request is admitted once)
//   c chains    origin                     → {tip, seq, kind?}   (every chain's tip)
//   p updates   origin ‖ seq               → update CID          (a chain's history)
//   t threads   at ‖ origin                → null                (thread chains, by origin.at)
//   r resting   ord ‖ origin               → null                (threads not finished: what start resumes, 0.8.0: in
//                                                                the order of their tips' step numbers; 0: no update yet)
//   a awaits    thread ‖ at ‖ origin       → null                (skein next: threads awaiting a thread, `awaits`;
//               name ‖ 0 ‖ s ‖ origin                            and threads awaiting a fact's name, `restsOn`,
//                                                                s the step number of the update that began the wait)
//   e edges     to ‖ from ‖ seq ‖ ord      → [rel, locator?]     (pointers out of chains, by target;
//                                                                an update's own, then its kept records' `refs`;
//                                                                and a kept bitcoin transaction's inputs, from the
//                                                                block at seq 0 (#42, bitcoin.zig): `spends`
//                                                                (locator = vout); headers and merkle nodes: none)
//   h heads     name                       → tree CID            (named heads)
//   v events    name ‖ 0 ‖ s ‖ i ‖ thread  → record CID          (0.5.0: the event index — every fact a
//                                                                step emitted, keyed by its name (raw bytes,
//                                                                then a 0) and its place (0.8.0): the step
//                                                                number of the update listing it (its `ord`),
//                                                                the record's index in `emitted`, the thread)
//   d taken     source ‖ 0 ‖ fact          → {version, entry}    (the chain slice: per source and fact, the
//                                                                version the last ping entry took — its
//                                                                door.read — and that entry; a ping is
//                                                                logged only for a newer version)
//   o on        name ‖ 0 ‖ seq             → update CID          (0.5.2: the subscriptions the steps made,
//                                                                on.zig — an `on` puts its update at the name
//                                                                and its seq, an `off` deletes every key under
//                                                                the name whose update names its app)
//   m meta      "format"                   → 18                  (this index's format)
//
// Every map is a function of the log: two runtimes
// that consumed the same log hold the same keys, and an index rebuilt from the log (`rebuild`)
// holds the keys the one kept up to date entry by entry holds.
//
// THE WRITES (format 17, design 2c and 2b-2). Two pointers: `log` names the log's tip (the last
// entry's CID; there is no state record) and `cursor` the processor's position (the entries
// processed and the instance's step number so far, the greatest `ord`, 0.8.0). An entry is saved
// ALONE (write 1: its blocks, its log keys, the transaction it names), moving `log` — the slot; then
// processed — every step it drives, their records — in a write of its own (write 2), moving
// `cursor` past it. Each write: the blocks go into the store's open batch as they are put (and are
// read back from it), the index changes are held here (the overlay, below), and `commit` puts the
// overlay into the batch, moves each pointer it moves "from what this writer loaded or last wrote,
// only if still it", and commits — all or nothing. `rollback` drops it all. A move refused (another
// writer moved the pointer first) wrote nothing: `reload` takes in the stored position and the
// writer goes on. An entry saved and not processed (a write 2 cut off) is found again from `cursor`.
//
// A step's own uncommitted changes are seen by its own reads: the overlay (key → value | deleted,
// and a `cleared` mark) answers a point read first; a range read merges it over the store's rows.
//
// The signer's recorded answers are not index (a replay cannot make them again): each is a pointer
// of its own, `signer/<thread hex>/<step>/<call>` → the {kind: "oracle"} record, set in the write of
// the step that made the call, never cleared. A replay or a rebuild serves them from there.
//
// REBUILD (`rebuildStart`, then the runtime's ordinary catch-up): one write clears the keys (and
// writes `m‖format`), leaving `log` where it is; then the entries the log holds beyond the index's
// own tip (found from `log` back by `prev`: blocks, not index) are indexed and processed one write
// each. An open that finds the index behind `log` (a rebuild cut off) carries on the same way.
const std = @import("std");
const cbor = @import("cbor");
const cidm = @import("cid");
const storem = @import("store.zig");
const bitcoin = @import("bitcoin.zig");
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
        /// The chain slice: names, on the open batch, the transaction it commits to the chain (`beef`: the CID of the BEEF as one raw
        /// block in the same batch). Only a batch that moves `log` names one. The batch's commit then
        /// answers error.ConditionLost when a condition of it no longer holds (the chain's for this
        /// transaction, or the host's on another source's keys a check read): nothing written.
        /// A read-only backend refuses it (error.ReadOnly).
        chainTx: *const fn (ctx: *anyopaque, beef: []const u8) anyerror!void,
    };
};

/// One key and its value, as `keyRange` answers them.
pub const KV = struct { key: []u8, value: []u8 };

/// One key of a map (without its tag) and its value, decoded.
pub const Row = struct { key: []const u8, value: Value };

pub const Map = enum(u8) {
    log,
    unique,
    chains,
    updates,
    threads,
    resting,
    awaits,
    edges,
    heads,
    events,
    on,
    taken,
    meta,

    /// The map's tag: the first byte of each of its keys.
    pub fn tag(m: Map) u8 {
        return switch (m) {
            .log => 'l',
            .unique => 'u',
            .chains => 'c',
            .updates => 'p',
            .threads => 't',
            .resting => 'r',
            .awaits => 'a',
            .edges => 'e',
            .heads => 'h',
            .events => 'v',
            .on => 'o',
            .taken => 'd',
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
pub const FORMAT: i64 = 18;

/// Why a store written before format 14 is refused, one line.
pub const OLD_FORMAT_REFUSAL = "a store written before format 14 (its index as trees under a `state` record): refused — this kernel keeps the index as keys beside the log and does not read the older format";

/// The pointer naming the log's tip.
pub const POINTER = "log";
/// The pointer naming the processor's position (format 17): the entries processed and the step
/// number, 16 bytes (`cursorValue`).
pub const CURSOR = "cursor";
/// The pointer a store before format 14 kept its state record under (its presence alone refuses the store).
pub const OLD_POINTER = "state";
/// A signer answer's pointer: `signer/<thread hex>/<step>/<call>`.
pub const SIGNER_PREFIX = "signer/";

pub fn signerName(a: std.mem.Allocator, thread: []const u8, step: i64, i: usize) ![]u8 {
    return std.fmt.allocPrint(a, SIGNER_PREFIX ++ "{x}/{d}/{d}", .{ thread, step, i });
}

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

/// The index's own position: the last entry it holds (null: none) and its n, the entries processed
/// (the stored cursor: at most the entries it holds), the greatest step number.
const Pos = struct {
    tip: Root = .{},
    tip_n: i64 = -1,
    cursor: i64 = 0,
    steps: i64 = 0,
    /// How many of `tail` the index holds now.
    tail_pos: usize = 0,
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
    /// The signer answers the write records (pointer name → record CID, in `ov_arena`).
    signers: std.ArrayListUnmanaged([2][]const u8) = .empty,
    /// The store's batch is open (opened at the write's first block or at its commit).
    batch: bool = false,
    pos: Pos = .{},
    committed: Pos = .{},
    /// The `log` pointer as loaded or last written (what the next commit expects it to be).
    log_ptr: Root = .{},
    /// The store holds the `cursor` pointer (the processor's position, as `committed` has it).
    cursor_held: bool = false,
    /// The entries the log holds beyond the index's own tip, in log order (gpa-owned): a rebuild
    /// not finished. Indexed and processed one write each (`adoptTail`).
    tail: [][]u8 = &.{},
    /// The store holds a `state` pointer and no `log`: written before format 14 (refused, unread).
    old_format: bool = false,
    /// The chain slice: the transaction this write commits to the chain (its BEEF block's CID), named
    /// on the batch at the commit, before `log` moves; none: empty.
    chain_tx: Root = .{},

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
        ix.freeTail();
        ix.overlay.deinit(ix.gpa);
        ix.signers.deinit(ix.gpa);
        ix.ov_arena.deinit();
        ix.arena.deinit();
        ix.gpa.destroy(ix);
    }

    fn freeTail(ix: *Index) void {
        for (ix.tail) |c| ix.gpa.free(c);
        if (ix.tail.len > 0) ix.gpa.free(ix.tail);
        ix.tail = &.{};
    }

    /// The `log` pointer as this index last saw it (the log's tip), or null.
    pub fn logPointer(ix: *Index) ?[]const u8 {
        return ix.log_ptr.get();
    }

    /// Entries the log holds that the index does not yet (a rebuild not finished).
    pub fn behind(ix: *Index) usize {
        return ix.tail.len - ix.pos.tail_pos;
    }

    // ------------------------------------------------------------ open

    /// Read the store's position: the `log` pointer, the format (a meta key), the processor's position
    /// (the `cursor` pointer: the entries processed and the step number), the index's own tip (its last
    /// log key). A store with a `state` pointer and no `log` was written before format 14:
    /// `old_format`, nothing read (the caller refuses it). A writer finds the entries the log holds
    /// beyond the index's tip (a rebuild cut off), from `log` back by `prev`. Called again by `reload`
    /// (a write refused because another writer moved a pointer first). true: the store has a log.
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
        var p = Pos{};
        const cp = try ix.backend.vt.pointer(ix.backend.ctx, s, CURSOR);
        if (cp) |c| {
            const at = cursorOf(c) orelse return error.BadIndex;
            p.cursor = at.cursor;
            p.steps = at.steps;
        } else if (lp != null) return error.BadIndex;
        const last = try ix.backend.vt.keyRange(ix.backend.ctx, s, &.{Map.log.tag()}, &.{Map.log.tag() + 1}, 1, true);
        if (last.len == 1) {
            if (last[0].key.len != 9) return error.BadIndex;
            p.tip_n = readBe64(last[0].key[1..9]);
            const v = cbor.decode(s, last[0].value) catch return error.BadIndex;
            p.tip = Root.of(Value.cidOf(v) orelse return error.BadIndex);
        }
        if (p.cursor < 0 or p.cursor > p.tip_n + 1) return error.BadIndex;
        ix.log_ptr = Root.of(lp);
        ix.cursor_held = cp != null;
        ix.freeTail();
        if (lp != null and !ix.read_only and !optEq(p.tip.get(), lp)) try ix.findTail(s, lp.?, p);
        ix.pos = p;
        ix.committed = p;
        return lp != null;
    }

    /// The position as the store holds it again (design 2b-2: a write refused because another writer
    /// moved `log` or `cursor` first wrote nothing): the write dropped, everything `load` reads read
    /// again. The index goes on from there.
    pub fn reload(ix: *Index) !void {
        ix.rollback();
        _ = try ix.load();
    }

    /// The `cursor` pointer's value: the entries processed, then the step number, each 8 bytes
    /// big-endian.
    fn cursorValue(p: Pos) [16]u8 {
        var b: [16]u8 = undefined;
        std.mem.writeInt(u64, b[0..8], @intCast(p.cursor), .big);
        std.mem.writeInt(u64, b[8..16], @intCast(p.steps), .big);
        return b;
    }

    fn cursorOf(b: []const u8) ?struct { cursor: i64, steps: i64 } {
        if (b.len != 16) return null;
        const c = std.mem.readInt(u64, b[0..8], .big);
        const st = std.mem.readInt(u64, b[8..16], .big);
        if (c > std.math.maxInt(i64) or st > std.math.maxInt(i64)) return null;
        return .{ .cursor = @intCast(c), .steps = @intCast(st) };
    }

    fn metaInt(ix: *Index, a: std.mem.Allocator, name: []const u8) !?i64 {
        const k = try cat(a, .{ &[_]u8{Map.meta.tag()}, name });
        const b = (try ix.backend.vt.keyGet(ix.backend.ctx, a, k)) orelse return null;
        const v = cbor.decode(a, b) catch return error.BadIndex;
        return @intCast(Value.intOf(v) orelse return error.BadIndex);
    }

    /// The entries from `from` back by `prev` to (not including) the index's tip, in log order.
    fn findTail(ix: *Index, a: std.mem.Allocator, from: []const u8, p: Pos) !void {
        var list = std.array_list.Managed([]u8).init(ix.gpa);
        errdefer {
            for (list.items) |c| ix.gpa.free(c);
            list.deinit();
        }
        var c: []const u8 = from;
        while (true) {
            const e = try ix.blockValue(a, c);
            const n = Value.intOf(e.get("n")) orelse return error.BadLog;
            if (n == p.tip_n) {
                if (!optEq(p.tip.get(), c)) return error.BadLog; // the log and the index part ways
                break;
            }
            if (n < p.tip_n) return error.BadLog;
            try list.append(try ix.gpa.dupe(u8, c));
            if (n == 0) break;
            c = Value.cidOf(e.get("prev")) orelse return error.BadLog;
        }
        std.mem.reverse([]u8, list.items);
        ix.tail = try list.toOwnedSlice();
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
        return ix.overlay.count() > 0 or ix.cleared or ix.signers.items.len > 0 or !optEq(p.tip.get(), c.tip.get()) or
            p.steps != c.steps or p.cursor != c.cursor or p.tail_pos != c.tail_pos;
    }

    /// The write: the overlay into the batch; `log` moved from the tip this index loaded or last
    /// wrote, only if still it (a write that saves an entry: the slot); `cursor` moved from the
    /// position this index loaded or last wrote, only if still it (a write that processes: the
    /// processor's guard); the signer answers' pointers; committed. On any error nothing is written:
    /// the caller rolls back (error.PointerMoved: another writer moved `log` or `cursor` first —
    /// `reload`, and go on). Nothing changed: an open batch (blocks only) is committed as it is.
    pub fn commit(ix: *Index) !void {
        if (ix.read_only) return;
        if (!ix.changed()) {
            if (ix.batch) {
                ix.batch = false;
                try ix.backend.vt.commit(ix.backend.ctx);
            }
            ix.resetWrite();
            return;
        }
        const b = ix.backend;
        if (ix.log_ptr.get() == null and ix.committed.tip.get() == null) try ix.metaPut("format", FORMAT);
        try ix.ensureBatch();
        if (ix.cleared) try b.vt.keyClear(b.ctx);
        var it = ix.overlay.iterator();
        while (it.next()) |e| {
            if (e.value_ptr.*) |v| try b.vt.keyPut(b.ctx, e.key_ptr.*, v) else try b.vt.keyDel(b.ctx, e.key_ptr.*);
        }
        // The log's tip: the index's, unless the log holds entries beyond it (a rebuild under way:
        // `log` stays where it is).
        const to: ?[]const u8 = if (ix.pos.tail_pos < ix.tail.len) ix.log_ptr.get() else ix.pos.tip.get();
        const moves = !optEq(to, ix.log_ptr.get());
        // The chain slice: the transaction this write commits to the chain, named on the batch (only
        // a write that moves `log` to a new entry names one).
        if (ix.chain_tx.get()) |c| {
            if (!moves) return error.TxWithoutEntry;
            try b.vt.chainTx(b.ctx, c);
        }
        if (moves) try b.vt.setPointer(b.ctx, POINTER, to.?, ix.log_ptr.get());
        // The processor's position (format 17): moved when it moves, and set with the first entry.
        const at = ix.pos.cursor != ix.committed.cursor or ix.pos.steps != ix.committed.steps;
        if (at or !ix.cursor_held) {
            const now = cursorValue(ix.pos);
            const was = cursorValue(ix.committed);
            try b.vt.setPointer(b.ctx, CURSOR, &now, if (ix.cursor_held) &was else null);
        }
        for (ix.signers.items) |x| try b.vt.setPointer(b.ctx, x[0], x[1], null);
        ix.batch = false;
        try b.vt.commit(b.ctx);
        ix.log_ptr = Root.of(to);
        ix.cursor_held = true;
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
        ix.chain_tx = .{};
        ix.overlay.clearRetainingCapacity();
        ix.signers.clearRetainingCapacity();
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

    /// REBUILD, the first write: every key cleared and the format written, `log` left where it is,
    /// `cursor` back to none processed; the index then holds no entry, and the log's entries are its tail, from `log` back
    /// by `prev` — indexed and processed one write each by the runtime (scheduler.zig catchUp). Only
    /// on a store in this format with a log.
    pub fn rebuildStart(ix: *Index) !void {
        if (ix.read_only) return error.ReadOnly;
        const lp = ix.log_ptr.get() orelse return error.NoLog;
        ix.rollback();
        const s = ix.scratch();
        var tail_from = Pos{};
        tail_from.tip_n = -1;
        ix.freeTail();
        try ix.findTail(s, lp, tail_from);
        const b = ix.backend;
        try ix.ensureBatch();
        errdefer ix.rollback();
        try b.vt.keyClear(b.ctx);
        try b.vt.keyPut(b.ctx, try cat(s, .{ &[_]u8{Map.meta.tag()}, "format" }), try cbor.encode(s, cbor.int(FORMAT)));
        // The processor's position back to none processed, from the one loaded (its guard).
        const none = cursorValue(.{});
        const was = cursorValue(ix.committed);
        try b.vt.setPointer(b.ctx, CURSOR, &none, if (ix.cursor_held) &was else null);
        ix.batch = false;
        try b.vt.commit(b.ctx);
        ix.cursor_held = true;
        ix.pos = .{};
        ix.committed = ix.pos;
        ix.resetWrite();
    }

    /// The next entry of the tail into the index (its log and unique keys), as an append
    /// would have put it; false when there is none. Its processing is the caller's, in this write.
    pub fn adoptTail(ix: *Index) !bool {
        if (ix.pos.tail_pos >= ix.tail.len) return false;
        const c = ix.tail[ix.pos.tail_pos];
        const s = ix.scratch();
        const e = try ix.blockValue(s, c);
        const n = Value.intOf(e.get("n")) orelse return error.BadLog;
        if (n != ix.pos.tip_n + 1) return error.BadLog;
        try ix.importEntry(@intCast(n), c, try ix.uniqueOf(s, e), takenOf(e));
        ix.pos.tail_pos += 1;
        return true;
    }

    /// A signer answer recorded in this write (its pointer set at the commit), unless the store
    /// holds it already.
    fn signerRecord(ix: *Index, thread: []const u8, step: i64, i: usize, rec: []const u8) !void {
        const a = ix.ov_arena.allocator();
        const name = try signerName(a, thread, step, i);
        if (try ix.signerFind(ix.scratch(), name)) |held| {
            if (std.mem.eql(u8, held, rec)) return;
            return error.SignerDiverged;
        }
        try ix.signers.append(ix.gpa, .{ name, try a.dupe(u8, rec) });
    }

    fn signerFind(ix: *Index, a: std.mem.Allocator, name: []const u8) !?[]u8 {
        for (ix.signers.items) |x| if (std.mem.eql(u8, x[0], name)) return try a.dupe(u8, x[1]);
        return ix.backend.vt.pointer(ix.backend.ctx, a, name);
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

    /// A number as SQLite would hold it for ordering: ints as is, floats floored, else the least.
    fn numOf(v: ?Value) i64 {
        const x = v orelse return std.math.minInt(i64);
        return switch (x) {
            .int => |i| @intCast(std.math.clamp(i, std.math.minInt(i64), std.math.maxInt(i64))),
            .float => |f| @intFromFloat(@floor(std.math.clamp(f, -9.2e18, 9.2e18))),
            else => std.math.minInt(i64),
        };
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

    const EdgeRow = struct { to: []const u8, rel: []const u8, locator: ?Value };

    fn edge(a: std.mem.Allocator, out: *std.array_list.Managed(EdgeRow), to: ?Value, rel: []const u8, locator: ?Value) !void {
        const t = to orelse return;
        const loc: ?Value = if (locator) |l| (if (l == .string) l else null) else null;
        switch (t) {
            .cid => |c| try out.append(.{ .to = try cidm.format(a, c), .rel = rel, .locator = loc }),
            .string => |x| try out.append(.{ .to = x, .rel = rel, .locator = loc }),
            else => {},
        }
    }

    fn originEdges(a: std.mem.Allocator, b: Value) ![]EdgeRow {
        var out = std.array_list.Managed(EdgeRow).init(a);
        if (b.get("refs")) |refs| if (refs == .array) {
            for (refs.array) |r| {
                if (r != .map) continue;
                const rel = Value.str(r.get("rel")) orelse continue;
                try edge(a, &out, r.get("to"), rel, r.get("locator"));
            }
        };
        try edge(a, &out, b.get("launchedBy"), "launched-by", null);
        return out.items;
    }

    fn updateEdges(a: std.mem.Allocator, u: Value) ![]EdgeRow {
        var out = std.array_list.Managed(EdgeRow).init(a);
        const rest: ?Value = if (u.get("rest")) |r| (if (r == .map) r else null) else null;
        const ws = [_]?Value{ u.get("waitingOn"), if (rest) |r| r.get("waitingOn") else null };
        for (ws) |w| if (w) |x| if (x == .array) {
            for (x.array) |t| try edge(a, &out, t, "depends-on", null);
        };
        try edge(a, &out, u.get("resolution"), "resolves", null);
        if (u.get("emit")) |e| if (e == .map) {
            if (Value.str(e.get("type"))) |ty| if (std.mem.eql(u8, ty, "launched")) try edge(a, &out, e.get("thread"), "launched", null);
        };
        return out.items;
    }

    /// The update's edges, then those its kept records declare: a kept record
    /// with `refs: [{to, rel, locator?}]` (the shape an origin's refs have)
    /// gives an edge from the thread at this seq with the record's own `rel`
    /// — how a program says what a record it keeps stands on (#37: `spends`,
    /// `admits`, `derives-from` propagate a rejection; `mentions` does not).
    /// A kept block that is not a dag-cbor map (a transaction, a tree) has none.
    fn updateEdgesWithKept(ix: *Index, a: std.mem.Allocator, u: Value) ![]EdgeRow {
        var out = std.array_list.Managed(EdgeRow).init(a);
        try out.appendSlice(try updateEdges(a, u));
        const kept = u.get("kept") orelse return out.items;
        if (kept != .array) return out.items;
        for (kept.array) |k| {
            const c = Value.cidOf(k) orelse continue;
            const bytes = (try ix.backend.vt.get(ix.backend.ctx, a, c)) orelse continue;
            const r = cbor.decode(a, bytes) catch continue;
            if (r != .map) continue;
            const refs = r.get("refs") orelse continue;
            if (refs != .array) continue;
            for (refs.array) |x| {
                if (x != .map) continue;
                const rel = Value.str(x.get("rel")) orelse continue;
                try edge(a, &out, x.get("to"), rel, x.get("locator"));
            }
        }
        return out.items;
    }

    fn writeEdges(ix: *Index, a: std.mem.Allocator, from: []const u8, seq: i64, edges: []const EdgeRow) !void {
        for (edges, 0..) |e, i| {
            var k = std.array_list.Managed(u8).init(a);
            try strKey(&k, e.to);
            try k.appendSlice(from);
            try be64(&k, seq);
            try be64(&k, @intCast(i));
            // INSERT OR IGNORE: the first row at (from, seq, ord) stays.
            if (try ix.mapGet(a, .edges, k.items) != null) continue;
            const v = try a.alloc(Value, 2);
            v[0] = cbor.string(e.rel);
            v[1] = e.locator orelse .null;
            try ix.mapPut(.edges, k.items, .{ .array = v });
        }
    }

    /// The edges of a kept bitcoin block (#42, bitcoin.zig `edgesOf`: a
    /// transaction's inputs only) as edge rows: from the block itself at seq 0
    /// (like an origin's own), so a block kept again, by any thread, adds
    /// nothing. A header, a merkle node, not a bitcoin block, or malformed: none.
    pub fn bitcoinEdges(a: std.mem.Allocator, c: []const u8, bytes: []const u8) ![]EdgeRow {
        const ls = try bitcoin.edgesOf(a, c, bytes);
        const out = try a.alloc(EdgeRow, ls.len);
        for (ls, out) |l, *r| r.* = .{
            .to = try cidm.format(a, l.to),
            .rel = l.rel,
            .locator = if (l.locator) |n| cbor.int(n) else null,
        };
        return out;
    }

    /// The edges of the bitcoin blocks an update keeps (`kept`).
    fn writeKeptBitcoin(ix: *Index, a: std.mem.Allocator, u: Value) !void {
        const kept = u.get("kept") orelse return;
        if (kept != .array) return;
        for (kept.array) |k| {
            const c = Value.cidOf(k) orelse continue;
            if (!bitcoin.isBitcoin(c)) continue;
            const bytes = (try ix.backend.vt.get(ix.backend.ctx, a, c)) orelse continue;
            try ix.writeEdges(a, c, 0, try bitcoinEdges(a, c, bytes));
        }
    }

    /// The length of the binary CID at the front of `b` (binary CIDs are prefix-free).
    fn cidLen(b: []const u8) ?usize {
        if (b.len >= 34 and b[0] == 0x12 and b[1] == 0x20) return 34;
        var pos: usize = 0;
        for (0..3) |_| _ = cidm.readUvarint(b, &pos) catch return null;
        const n = cidm.readUvarint(b, &pos) catch return null;
        if (n > b.len - pos) return null;
        return pos + @as(usize, @intCast(n));
    }

    /// The edges into `to` (binary), `rel` only if given, in key order.
    pub fn edgesTo(ix: *Index, a: std.mem.Allocator, to: []const u8, rel: ?[]const u8) ![]storem.Edge {
        const s = ix.scratch();
        var prefix = std.array_list.Managed(u8).init(s);
        try strKey(&prefix, try cidm.format(s, to));
        var out = std.array_list.Managed(storem.Edge).init(a);
        for (try ix.scanPrefix(s, .edges, prefix.items)) |kv| {
            const rest = kv.key[prefix.items.len..];
            const n = cidLen(rest) orelse return error.BadIndex;
            if (rest.len != n + 16 or kv.value != .array or kv.value.array.len != 2) return error.BadIndex;
            const r = Value.str(kv.value.array[0]) orelse return error.BadIndex;
            if (rel) |want| if (!std.mem.eql(u8, want, r)) continue;
            const loc = kv.value.array[1];
            try out.append(.{
                .from = try a.dupe(u8, rest[0..n]),
                .seq = readBe64(rest[n..][0..8]),
                .ord = readBe64(rest[n + 8 ..][0..8]),
                .rel = try a.dupe(u8, r),
                .locator = switch (loc) {
                    .null => null,
                    .int => loc,
                    .string => |x| .{ .string = try a.dupe(u8, x) },
                    else => return error.BadIndex,
                },
            });
        }
        return out.items;
    }

    fn readBe64(b: *const [8]u8) i64 {
        return @bitCast(std.mem.readInt(u64, b, .big) ^ (1 << 63));
    }

    fn isKind(v: Value, k: []const u8) bool {
        return std.mem.eql(u8, Value.str(v.get("kind")) orelse return false, k);
    }

    /// The keys a thread holds in resting/awaits, given its origin and tip (null: no updates).
    const ThreadKeys = struct { resting: ?[]u8, awaits: [][]u8 };

    fn threadKeys(a: std.mem.Allocator, origin: []const u8, o: Value, t: ?Value) !ThreadKeys {
        const at = numOf(o.get("at"));
        const state: ?[]const u8 = if (t) |x| Value.str(x.get("state")) else null;
        const finished = state != null and std.mem.eql(u8, state.?, "finished");
        var keys = ThreadKeys{ .resting = null, .awaits = &.{} };
        // 0.8.0: by the tip's step number (what start resumes, in the order they came to rest).
        if (!finished) keys.resting = try cat(a, .{ if (t) |x| ordOf(x) else @as(i64, 0), origin });
        if (t) |x| {
            var list = std.array_list.Managed([]u8).init(a);
            if (x.get("awaits")) |aw| if (aw == .array) {
                for (aw.array) |c| if (c == .cid) try list.append(try cat(a, .{ c.cid, at, origin }));
            };
            // 0.5.4: a waiting thread resting on event names (`restsOn` [{name, s}]): name ‖ 0 ‖ (0.8.0)
            // the step number of the update that began the rest ‖ origin.
            if (state != null and std.mem.eql(u8, state.?, "waiting")) if (x.get("restsOn")) |rs| if (rs == .array) {
                for (rs.array) |r| {
                    const nm = Value.str(r.get("name")) orelse continue;
                    try list.append(try cat(a, .{ nm, &[_]u8{0}, numOf(r.get("s")), origin }));
                }
            };
            keys.awaits = list.items;
        }
        return keys;
    }

    /// 0.8.0: a thread update's step number (`ord`); 0: none (a chain that is no thread's run).
    fn ordOf(u: Value) i64 {
        return @intCast(std.math.clamp(Value.intOf(u.get("ord")) orelse 0, 0, std.math.maxInt(i64)));
    }

    fn optEq(x: ?[]const u8, y: ?[]const u8) bool {
        if (x == null or y == null) return x == null and y == null;
        return std.mem.eql(u8, x.?, y.?);
    }

    fn inList(list: []const []u8, k: []const u8) bool {
        for (list) |x| if (std.mem.eql(u8, x, k)) return true;
        return false;
    }

    /// A thread's keys from its tip `old` to its tip `new` (null: the origin);
    /// `fresh`: it held none before (registered just now).
    fn moveThread(ix: *Index, a: std.mem.Allocator, origin: []const u8, o: Value, fresh: bool, old: ?Value, new: ?Value) !void {
        const was: ThreadKeys = if (fresh) .{ .resting = null, .awaits = &.{} } else try threadKeys(a, origin, o, old);
        const now = try threadKeys(a, origin, o, new);
        if (!optEq(was.resting, now.resting)) {
            if (was.resting) |k| try ix.mapDel(.resting, k);
            if (now.resting) |k| try ix.mapPut(.resting, k, .null);
        }
        for (was.awaits) |k| if (!inList(now.awaits, k)) try ix.mapDel(.awaits, k);
        for (now.awaits) |k| if (!inList(was.awaits, k)) try ix.mapPut(.awaits, k, .null);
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

    /// register(): the chain at its origin, its origin's edges. false if already there.
    fn register(ix: *Index, a: std.mem.Allocator, cid: []const u8, o: Value) !bool {
        if (try ix.mapGet(a, .chains, cid) != null) return false;
        try ix.mapPut(.chains, cid, try chainValue(a, cid, 0, Value.str(o.get("kind"))));
        try ix.writeEdges(a, cid, 0, try originEdges(a, o));
        if (isKind(o, "thread")) {
            try ix.mapPut(.threads, try cat(a, .{ numOf(o.get("at")), cid }), .null);
            try ix.moveThread(a, cid, o, true, null, null);
        }
        return true;
    }

    /// One update of a chain, recorded (not yet the tip).
    fn recordUpdate(ix: *Index, a: std.mem.Allocator, origin: []const u8, seq: i64, cid: []const u8, u: Value) !void {
        try ix.mapPut(.updates, try cat(a, .{ origin, seq }), .{ .cid = cid });
        try ix.writeEdges(a, origin, seq, try ix.updateEdgesWithKept(a, u));
        try ix.writeKeptBitcoin(a, u);
        try ix.writeEvents(a, origin, u);
        // 0.8.0: the instance's step number so far.
        const o = ordOf(u);
        if (o > ix.pos.steps) ix.pos.steps = o;
        try ix.writeOn(a, origin, seq, cid, u);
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

    /// 0.5.0: the facts an update lists in `emitted` (log.zig indexedName) into the event index,
    /// each at its place (0.8.0): the update's step number (`ord`), its index, the thread. An update
    /// with no `ord` (no thread's run) places nothing.
    fn writeEvents(ix: *Index, a: std.mem.Allocator, origin: []const u8, u: Value) !void {
        const emitted = u.get("emitted") orelse return;
        if (emitted != .array or emitted.array.len == 0) return;
        const o = ordOf(u);
        if (o == 0) return;
        for (emitted.array, 0..) |x, i| {
            const c = Value.cidOf(x) orelse continue;
            const bytes = (try ix.backend.vt.get(ix.backend.ctx, a, c)) orelse continue;
            const rec = cbor.decode(a, bytes) catch continue;
            const name = logm.indexedName(rec) orelse continue;
            try ix.mapPut(.events, try eventKey(a, name, .{ .s = o, .i = @intCast(i), .thread = origin }), .{ .cid = c });
        }
    }

    /// A place as the event index orders it: s ‖ i ‖ thread (numbers as every map's; the thread last,
    /// ordering nothing: (s, i) is one fact's).
    pub fn placeKey(a: std.mem.Allocator, p: storem.Place) ![]u8 {
        return cat(a, .{ p.s, p.i, p.thread });
    }

    /// An event index key: the name, a 0, the place.
    pub fn eventKey(a: std.mem.Allocator, name: []const u8, p: storem.Place) ![]u8 {
        return cat(a, .{ name, &[_]u8{0}, try placeKey(a, p) });
    }

    const PlacedRow = struct { name: []const u8, place_key: []const u8, place: storem.Place, record: []const u8 };

    fn parseEventKey(key: []const u8, v: Value) !PlacedRow {
        const z = std.mem.indexOfScalar(u8, key, 0) orelse return error.BadIndex;
        const rest = key[z + 1 ..];
        if (rest.len <= 16) return error.BadIndex;
        return .{
            .name = key[0..z],
            .place_key = rest,
            .place = .{ .s = readBe64(rest[0..8]), .i = readBe64(rest[8..16]), .thread = rest[16..] },
            .record = Value.cidOf(v) orelse return error.BadIndex,
        };
    }


    /// The event index read (0.5.0): the events under a name (or every name a prefix starts),
    /// strictly after `after`, the last per name with `latest`, the first `limit`; newest last.
    pub fn eventsRead(ix: *Index, a: std.mem.Allocator, q: storem.EventsQuery) ![]storem.EventRow {
        const s = ix.scratch();
        const prefix = if (q.prefix) q.name else try cat(s, .{ q.name, &[_]u8{0} });
        const after: ?[]const u8 = if (q.after) |p| try placeKey(s, p) else null;
        var rows = std.array_list.Managed(PlacedRow).init(s);
        // WP-K4: one name and `after`: the read starts just past `after` (the least key above
        // name ‖ 0 ‖ place(after) is that key ‖ 0) instead of reading every event of the name — the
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
            if (after) |x| if (std.mem.order(u8, r.place_key, x) != .gt) continue;
            // The keys come by name, then place: the last of a name replaces the one before.
            if (q.latest and rows.items.len > 0 and std.mem.eql(u8, rows.items[rows.items.len - 1].name, r.name)) {
                rows.items[rows.items.len - 1] = r;
                continue;
            }
            try rows.append(r);
        }
        std.mem.sort(PlacedRow, rows.items, {}, struct {
            fn lt(_: void, x: PlacedRow, y: PlacedRow) bool {
                return std.mem.order(u8, x.place_key, y.place_key) == .lt;
            }
        }.lt);
        const n = if (q.limit) |l| @min(l, rows.items.len) else rows.items.len;
        const out = try a.alloc(storem.EventRow, n);
        for (rows.items[0..n], out) |r, *o| o.* = .{
            .name = try a.dupe(u8, r.name),
            .place = .{ .s = r.place.s, .i = r.place.i, .thread = try a.dupe(u8, r.place.thread) },
            .record = try a.dupe(u8, r.record),
        };
        return out;
    }

    /// The chain slice (the one read): the event index read of another source's backend `b`, over its
    /// committed keys (no overlay: nothing of this write is the source's). A key is `v ‖ name ‖ 0 ‖
    /// version`, the version any length ≥ 1 (I-2: opaque; this reads no place in it). One name and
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
        const t = try ix.blockValue(a, tip);
        if (isKind(o, "thread")) {
            const old: ?Value = if (std.mem.eql(u8, old_tip, origin)) null else try ix.blockValue(a, old_tip);
            try ix.moveThread(a, origin, o, false, old, t);
        } else if (isKind(o, "head")) try ix.moveHead(a, o, t);
    }

    /// A log entry at n into the index (and the record it is unique by, if any): it is the index's tip.
    fn importEntry(ix: *Index, n: i64, cid: []const u8, uniq: ?[]const u8, taken: ?TakenOf) !void {
        const a = ix.scratch();
        try ix.mapPut(.log, try cat(a, .{n}), .{ .cid = cid });
        if (uniq) |u| try ix.mapPut(.unique, u, .{ .cid = cid });
        if (taken) |t| {
            var m = cbor.MapBuilder.init(a);
            try m.put("version", .{ .bytes = t.version });
            try m.put("entry", .{ .cid = cid });
            try ix.mapPut(.taken, try t.key(a), m.value());
        }
        ix.pos.tip = Root.of(cid);
        ix.pos.tip_n = n;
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
        .chainUpdates = chainUpdatesFn,
        .logAppend = logAppendFn,
        .logTip = logTipFn,
        .logFrom = logFromFn,
        .logAt = logAtFn,
        .logByUnique = logByUniqueFn,
        .resting = restingFn,
        .unstepped = unsteppedFn,
        .awaiting = awaitingFn,
        .threads = threadsFn,
        .headTree = headTreeFn,
        .cursorGet = cursorGetFn,
        .cursorSet = cursorSetFn,
        .commit = commitFn,
        .rollback = rollbackFn,
        .reload = reloadFn,
        .edges = edgesFn,
        .events = eventsFn,
        .sourceEvents = sourceEventsFn,
        .chainTx = chainTxFn,
        .taken = takenFn,
        .subscribers = subscribersFn,
        .restingOn = restingOnFn,
        .lastStep = lastStepFn,
        .adoptTail = adoptTailFn,
        .signerAnswer = signerAnswerFn,
        .signerRecord = signerRecordFn,
    };

    fn lastStepFn(ctx: *anyopaque) anyerror!i64 {
        return self(ctx).pos.steps;
    }

    /// 0.5.4: the threads resting on event name `name` (the waits index), in the order they began
    /// resting (0.8.0: the step number of the update that began it).
    fn restingOnFn(ctx: *anyopaque, a: std.mem.Allocator, name: []const u8) anyerror![][]u8 {
        const ix = self(ctx);
        const s = ix.scratch();
        const prefix = try cat(s, .{ name, &[_]u8{0} });
        var out = std.array_list.Managed([]u8).init(a);
        for (try ix.scanPrefix(s, .awaits, prefix)) |kv| {
            if (kv.key.len <= prefix.len + 8) continue;
            try out.append(try a.dupe(u8, kv.key[prefix.len + 8 ..]));
        }
        return out.items;
    }

    fn subscribersFn(ctx: *anyopaque, a: std.mem.Allocator, name: []const u8) anyerror![]storem.Subscriber {
        return self(ctx).subscribersOf(a, name);
    }

    fn eventsFn(ctx: *anyopaque, a: std.mem.Allocator, q: storem.EventsQuery) anyerror![]storem.EventRow {
        return self(ctx).eventsRead(a, q);
    }

    fn chainTxFn(ctx: *anyopaque, beef: []const u8) anyerror!void {
        const ix = self(ctx);
        if (ix.read_only) return error.ReadOnly;
        if (ix.chain_tx.get() != null) return error.OneTxPerWrite; // I-5: one BEEF per commit
        ix.chain_tx = Root.of(beef);
    }

    fn sourceEventsFn(ctx: *anyopaque, a: std.mem.Allocator, q: storem.EventsQuery) anyerror!?[]storem.SourceRow {
        const ix = self(ctx);
        const b = (try ix.backend.vt.source(ix.backend.ctx, a, q.source orelse return error.NoSource)) orelse return null;
        return try sourceRead(a, b, q);
    }

    fn edgesFn(ctx: *anyopaque, a: std.mem.Allocator, to: []const u8, rel: ?[]const u8) anyerror![]storem.Edge {
        return self(ctx).edgesTo(a, to, rel);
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
        try ix.recordUpdate(s, origin, seq, cid, update);
        try ix.move(s, origin, try ix.blockValue(s, origin), tip, cid, seq);
        return cid;
    }

    fn chainTipFn(ctx: *anyopaque, a: std.mem.Allocator, origin: []const u8) anyerror!?[]u8 {
        const ix = self(ctx);
        const row = (try ix.mapGet(ix.scratch(), .chains, origin)) orelse return null;
        return try a.dupe(u8, Value.cidOf(row.get("tip")).?);
    }

    fn chainUpdatesFn(ctx: *anyopaque, a: std.mem.Allocator, origin: []const u8) anyerror!?[][]u8 {
        const ix = self(ctx);
        if ((try ix.mapGet(ix.scratch(), .chains, origin)) == null) return null;
        const kvs = try ix.scanPrefix(ix.scratch(), .updates, origin);
        const out = try a.alloc([]u8, kvs.len);
        for (kvs, out) |kv, *o| o.* = try a.dupe(u8, kv.value.cid);
        return out;
    }

    /// The key an entry holds in the `unique` map: a SIGNED request's (its door names a `scheme`,
    /// kernel-written) `door.unique` — WP-K12, the CID of what its signature covers (door.zig
    /// replayKey) — and, for an entry logged before WP-K12 (no `door.unique`), its record as received:
    /// `door.received` when a check rewrote the package (KF3: that record is not stored), else the
    /// record the entry names. A content-proven arrival: none.
    fn uniqueOf(ix: *Index, a: std.mem.Allocator, entry: Value) !?[]const u8 {
        _ = ix;
        _ = a;
        const rc = Value.cidOf(entry.get("request")) orelse return null;
        const d = entry.get("door") orelse return null;
        if (d != .map or Value.str(d.get("scheme")) == null) return null;
        if (Value.cidOf(d.get("unique"))) |u| return u;
        return Value.cidOf(d.get("received")) orelse rc;
    }

    /// The next entry, into the write (not saved here: the write's commit saves it — a COMMIT's write 1).
    fn logAppendFn(ctx: *anyopaque, a: std.mem.Allocator, entry: Value) anyerror!storem.AppendResult {
        const ix = self(ctx);
        if (ix.behind() > 0) return error.LogBehind; // the log's own entries first (a rebuild under way)
        // A signed request is admitted once (its record's CID): refused here, nothing written.
        const uniq = try ix.uniqueOf(a, entry);
        if (uniq) |e| if (try logByUniqueFn(ctx, a, e) != null) {
            return .{ .rejected = .{ .reason = .duplicate_envelope, .message = try std.fmt.allocPrint(a, "log: the signed request {s} is admitted already", .{try cidm.format(a, e)}) } };
        };
        const n = Value.intOf(entry.get("n")) orelse -1;
        var ok_prev: bool = undefined;
        var ok_n: bool = undefined;
        var ok_time = true;
        const prev = entry.get("prev");
        if (ix.pos.tip.get()) |t| {
            ok_prev = prev != null and prev.? == .cid and std.mem.eql(u8, prev.?.cid, t);
            const tip = try ix.blockValue(a, t);
            ok_n = n == (Value.intOf(tip.get("n")) orelse -2) + 1;
            ok_time = stampNs(entry.get("time")) >= stampNs(tip.get("time"));
        } else {
            ok_prev = prev != null and prev.? == .null;
            ok_n = n == 0;
        }
        if (!ok_prev or !ok_n or !ok_time) {
            return .{ .rejected = .{ .reason = .out_of_order, .message = try std.fmt.allocPrint(a, "log: entry #{d} does not extend the tip{s}", .{ n, if (ok_time) "" else " (stamped before it)" }) } };
        }
        // The chain slice: a ping is logged only for a version newer than the one taken (COMMIT
        // tests it first); refused here, nothing written.
        const tk = takenOf(entry);
        if (tk) |t| if (try ix.takenRead(a, t.source, t.fact)) |held| if (std.mem.order(u8, t.version, held.version) != .gt) {
            return .{ .rejected = .{ .reason = .already_taken, .message = try std.fmt.allocPrint(a, "log: {s} {s}: the version is not newer than the one this instance took", .{ t.source, t.fact }) } };
        };
        const cid = try ix.putValue(a, entry);
        try ix.importEntry(@intCast(n), cid, uniq, tk);
        return .{ .ok = cid };
    }

    /// What a ping entry takes (its door.read): the source, the fact, the version.
    const TakenOf = struct {
        source: []const u8,
        fact: []const u8,
        version: []const u8,
        fn key(t: TakenOf, a: std.mem.Allocator) ![]u8 {
            return cat(a, .{ t.source, &[_]u8{0}, t.fact });
        }
    };

    fn takenOf(entry: Value) ?TakenOf {
        const r = (entry.get("door") orelse return null).get("read") orelse return null;
        if (r != .map) return null;
        return .{
            .source = Value.str(r.get("source")) orelse return null,
            .fact = Value.str(r.get("name")) orelse return null,
            .version = Value.bytesOf(r.get("version")) orelse return null,
        };
    }

    fn takenRead(ix: *Index, a: std.mem.Allocator, source: []const u8, fact: []const u8) !?storem.Taken {
        const v = (try ix.mapGet(a, .taken, try cat(a, .{ source, &[_]u8{0}, fact }))) orelse return null;
        return .{
            .version = @constCast(Value.bytesOf(v.get("version")) orelse return error.BadIndex),
            .entry = @constCast(Value.cidOf(v.get("entry")) orelse return error.BadIndex),
        };
    }

    fn takenFn(ctx: *anyopaque, a: std.mem.Allocator, source: []const u8, fact: []const u8) anyerror!?storem.Taken {
        const t = (try self(ctx).takenRead(self(ctx).scratch(), source, fact)) orelse return null;
        return .{ .version = try a.dupe(u8, t.version), .entry = try a.dupe(u8, t.entry) };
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

    fn logFromFn(ctx: *anyopaque, a: std.mem.Allocator, from: i64) anyerror![][]u8 {
        const ix = self(ctx);
        // Design 2b-2: up to this writer's tip — an entry another writer saved past it is that
        // writer's (or, once this writer takes in the new position, a leftover it then sees).
        const kvs = try ix.scan(ix.scratch(), .log, try cat(ix.scratch(), .{from}), try cat(ix.scratch(), .{ix.pos.tip_n + 1}));
        const out = try a.alloc([]u8, kvs.len);
        for (kvs, out) |kv, *o| o.* = try a.dupe(u8, kv.value.cid);
        return out;
    }

    /// WP-K9: one lookup; the value in the caller's allocator.
    fn logAtFn(ctx: *anyopaque, a: std.mem.Allocator, n: i64) anyerror!?[]u8 {
        const ix = self(ctx);
        const v = (try ix.mapGet(a, .log, try cat(a, .{n}))) orelse return null;
        return @constCast(Value.cidOf(v) orelse return error.BadIndex);
    }

    fn logByUniqueFn(ctx: *anyopaque, a: std.mem.Allocator, cid: []const u8) anyerror!?[]u8 {
        const ix = self(ctx);
        const v = (try ix.mapGet(ix.scratch(), .unique, cid)) orelse return null;
        return try a.dupe(u8, v.cid);
    }

    /// The origin at the end of an `… ‖ origin` key.
    fn tailCid(a: std.mem.Allocator, key: []const u8, skip: usize) ![]u8 {
        return a.dupe(u8, key[skip..]);
    }

    fn restingFn(ctx: *anyopaque, a: std.mem.Allocator) anyerror![][]u8 {
        const ix = self(ctx);
        const kvs = try ix.scan(ix.scratch(), .resting, null, null);
        const out = try a.alloc([]u8, kvs.len);
        for (kvs, out) |kv, *o| o.* = try tailCid(a, kv.key, 8);
        return out;
    }

    /// WP-K9: `resting` under step number 0 only (keys ord ‖ origin, ord 0: no update yet).
    fn unsteppedFn(ctx: *anyopaque, a: std.mem.Allocator) anyerror![][]u8 {
        const ix = self(ctx);
        const kvs = try ix.scan(ix.scratch(), .resting, null, try cat(ix.scratch(), .{@as(i64, 1)}));
        const out = try a.alloc([]u8, kvs.len);
        for (kvs, out) |kv, *o| o.* = try tailCid(a, kv.key, 8);
        return out;
    }

    fn awaitingFn(ctx: *anyopaque, a: std.mem.Allocator, envelope: []const u8) anyerror![][]u8 {
        const ix = self(ctx);
        const kvs = try ix.scanPrefix(ix.scratch(), .awaits, envelope);
        const out = try a.alloc([]u8, kvs.len);
        for (kvs, out) |kv, *o| o.* = try tailCid(a, kv.key, envelope.len + 8);
        return out;
    }

    fn threadsFn(ctx: *anyopaque, a: std.mem.Allocator) anyerror![][]u8 {
        const ix = self(ctx);
        const kvs = try ix.scan(ix.scratch(), .threads, null, null);
        const out = try a.alloc([]u8, kvs.len);
        for (kvs, 0..) |kv, i| out[kvs.len - 1 - i] = try tailCid(a, kv.key, 8); // at DESC, origin DESC
        return out;
    }

    fn headTreeFn(ctx: *anyopaque, a: std.mem.Allocator, name: []const u8) anyerror!?[]u8 {
        const ix = self(ctx);
        const s = ix.scratch();
        const v = (try ix.mapGet(s, .heads, try headKey(s, name))) orelse return null;
        return try a.dupe(u8, v.cid);
    }

    fn cursorGetFn(ctx: *anyopaque) anyerror!i64 {
        return self(ctx).pos.cursor;
    }

    /// The entries processed (not saved here: the write's commit saves it).
    fn cursorSetFn(ctx: *anyopaque, n: i64) anyerror!void {
        self(ctx).pos.cursor = n;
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

    fn adoptTailFn(ctx: *anyopaque) anyerror!bool {
        return self(ctx).adoptTail();
    }

    /// The signer's recorded answer for (thread, step, call): this write's, else the store's pointer.
    fn signerAnswerFn(ctx: *anyopaque, a: std.mem.Allocator, thread: []const u8, step: i64, i: usize) anyerror!?[]u8 {
        const ix = self(ctx);
        return ix.signerFind(a, try signerName(ix.scratch(), thread, step, i));
    }

    fn signerRecordFn(ctx: *anyopaque, thread: []const u8, step: i64, i: usize, rec: []const u8) anyerror!void {
        return self(ctx).signerRecord(thread, step, i, rec);
    }

    // ------------------------------------------------------------ reading it all (dump)

    pub fn all(ix: *Index, a: std.mem.Allocator, m: Map) ![]Row {
        return ix.scan(a, m, null, null);
    }
};

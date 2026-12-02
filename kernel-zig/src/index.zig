// The kernel's index as IPLD maps in the store (issue #30): what SQLite's
// chains/updates/edges/entries tables were, now Merkle search trees
// (mst.zig) whose nodes are blocks beside every other record, and one state
// record naming their roots:
//
//   {kind: "skein-state", format: 2, log: <log tip>|null, cursor: <entries processed>,
//    heads: <root>|null, index: {<map>: <root>|null, …}}
//
// `format` says what the records the maps reach look like: 1 = every step's
// update carries its `fuel` (issue #5); 2 = log entries are unsigned and
// identity keys, hashes and signatures are byte strings in every record,
// envelopes kept in the encoding they were made in (issue #33). A store with
// a log in an older format is refused for running (sqlite_store.zig).
//
// The state record's CID is the instance's one mutable pointer (the backend
// keeps it under the name "state"); everything else is an immutable block.
// Each query shape the scheduler asks is its own map, keyed so that the
// question is a lookup, a range or a prefix (numbers are 8-byte big-endian
// with the sign bit flipped, so they order as numbers; CIDs are prefix-free
// in binary, so concatenations of them split unambiguously; strings are
// uvarint-length-prefixed):
//
//   log       n                          → entry CID           (log.ts entries by n)
//   unique    request record CID         → entry CID           (skein next: a SIGNED request record's entry —
//                                                              an identical signed request is admitted once)
//   chains    origin                     → {tip, seq, kind?}   (every chain's tip)
//   updates   origin ‖ seq               → update CID          (a chain's history)
//   threads   at ‖ origin                → null                (thread chains, by origin.at)
//   resting   ord ‖ origin               → null                (threads not finished: what start resumes, 0.8.0: in
//                                                              the order of their tips' step numbers; 0: no update yet)
//   awaits    thread ‖ at ‖ origin       → null                (skein next: threads awaiting a thread, `awaits`;
//             name ‖ 0 ‖ s ‖ origin                            and threads awaiting a fact's name, `restsOn`,
//                                                              s the step number of the update that began the wait)
//   edges     to ‖ from ‖ seq ‖ ord      → [rel, locator?]     (pointers out of chains, by target;
//                                                              an update's own, then its kept records' `refs`;
//                                                              and a kept bitcoin transaction's inputs, from the
//                                                              block at seq 0 (#42, bitcoin.zig): `spends`
//                                                              (locator = vout); headers and merkle nodes: none)
//   heads     name                       → tree CID            (named heads)
//   events    name ‖ 0 ‖ s ‖ i ‖ thread  → record CID          (0.5.0: the event index — every fact a
//                                                              step emitted, {kind: "event", event:
//                                                              <name>, app, …} with its name under its
//                                                              app and no intention's (log.zig
//                                                              indexedName), keyed by its name (raw
//                                                              bytes, then a 0: a name has no NUL, so
//                                                              a prefix of names is a prefix of keys)
//                                                              and its place (0.8.0): the step number
//                                                              of the update listing it (its `ord`),
//                                                              the record's index in `emitted`, the
//                                                              thread's origin (no order: it finds
//                                                              the update))
//   on        name ‖ 0 ‖ seq             → update CID          (0.5.2: the subscriptions the steps made,
//                                                              on.zig — the {kind: "on"} chain's updates
//                                                              applied in order: an `on` puts its update
//                                                              at the name and its seq, an `off` deletes
//                                                              every key under the name whose update
//                                                              names its app; so in key order, the
//                                                              order they were made)
//   delivered name                       → {place, entry}      (WP-K4: per event name, the last service
//                                                              event this instance logged — its place at
//                                                              the service, {s, i, thread}, and its entry;
//                                                              a log map, written in the entry's own save
//                                                              (commitLog), from the entry's `door.place`;
//                                                              left out of the state record while empty)
//
// Every map is a function of the chains and the log (the derivation is
// sqlite.ts's, key for key), and the trees are canonical, so the state
// record is a function of the log: two runtimes that consumed the same log
// have the same state CID, and a store rebuilt from its blocks and log has
// the same roots as the one kept up to date entry by entry.
//
// Writes go to a working state in memory; nodes are written, and the state
// record with them, at commit points: after each log append (the log maps
// only — the entry is durable before the provider hears back) and after each
// entry is processed (everything, with the cursor). A crash in between loses
// only the unprocessed entry's derived changes, which reprocessing makes
// again.
const std = @import("std");
const cbor = @import("cbor");
const cidm = @import("cid");
const mst = @import("mst");
const storem = @import("store.zig");
const bitcoin = @import("bitcoin.zig");
const logm = @import("log.zig");
const onm = @import("on.zig");
const Value = cbor.Value;

/// What the index needs of a store: blocks by CID, and one named pointer.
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
        /// #130: the bytes the backend holds (a file's pages in use); absent: it cannot say (0).
        size: ?*const fn (ctx: *anyopaque) anyerror!u64 = null,
    };
};

pub const Map = enum(u8) { log, unique, chains, updates, threads, resting, awaits, edges, heads, events, on, delivered };
const map_count = @typeInfo(Map).@"enum".fields.len;

pub const STATE_KIND = "skein-state";
/// The store format this kernel writes (see the header): 2 = unsigned entries, keys as bytes (#33);
/// 3 = messages as `mail` records, no envelopes, emits or outcomes (#40);
/// 4 = recorded `http`/`libp2p` calls carry the host's attestation, the genesis its `attest` key (#62);
/// 5 = every package a transport carries in is a `request` entry, the middleware stepped on it; sessions
/// are records (head `sessions`); a message or event a middleware routes is unique by the `unique` map (#68);
/// 6 = one outbound primitive, `emit` (#70, #67): a step's update lists the signed messages it emitted
/// (`emitted`), no recorded `http`/`libp2p` calls and no attestations; the signer's answers are `oracle`
/// records; the address book (head `peers`) names each recipient's transport; the genesis names no `attest` key;
/// 7 = broadcast out is an event (#65): `emitted` may list a `broadcast` record ({kind, tx, beef?}) beside the
/// messages; no `wake` entries (#69: a step's deadline and a shell's sleep are wake-me messages to the waker,
/// a shell's waiting update listing its wake-me in `emitted`/`awaits` and the signer call in `calls`); the
/// genesis names no `jobs` (a schedule is a message to the cron provider);
/// 8 = the kernel's four tables (#77): one dispatch chain ({kind: "dispatch"}: rows {transport, address,
/// sender, program, fn?}) replaces the subscriptions chain, the genesis's `routes` and the head `routes`; the
/// genesis carries `dispatch` and `scopes`, no `subscriptions` or `routes`; a head update carries `owner`; the
/// admin operations (objects, head, dispatch, peers) are the kernel's, on a message at a kernel row — no
/// handler program, no `subscribe` import; a program advances only heads in its write scope;
/// 9 = routes, filters, roles (#143): a route has no `sender` (its key is (transport, address, prefix)), names
/// `filters` run before anything is recorded (a rejection or an answer writes no entry: no `refused` entries),
/// and may have no handler (a read route); events are their own transport; the head `grants` (roles → keys)
/// gates functions; the genesis names `root` (no `owner`, no `reads`) and `roles`; the claim grants root; the
/// steps' and calls' input has no `owner`. A store in format 8 is refused: no migration (re-genesis);
/// 10 = the BEEF envelope beside the pointer record (#146): the door puts {form, beef: <record>, subject?,
/// vout?} where a BEEF's bytes were, and the pointer record is the BEEF alone (no form, subject or vout);
/// Subject BEEF (BRC-233) is one more form. A store in format 9 is refused: no migration (re-genesis);
/// 11 = the instance's step number (0.8.0): every thread update the scheduler appends carries `ord`, the
/// next one (the state record's `steps` the greatest so far); an event's place is {s: that ord, i, thread},
/// the event index keyed name ‖ 0 ‖ s ‖ i ‖ thread; `resting` by the tip's ord, `restsOn` by the ord that
/// began the rest. A store in format 10 is refused: no migration (re-genesis);
/// 12 = skein next (2026-11-13): no `deadline` (no `sleepers` map, no `until` on an update), no
/// address book, no mail; a request entry {request, door: {principal?, scheme?, row, checks,
/// blocks?, request?}} written at COMMIT, an event entry {event, name, door}; rows {kind, path |
/// name, role, checks?, recheck?, handler}; the genesis's `routes` and `grants`. A store in format 11
/// is refused: no migration (re-genesis);
/// 13 = skein next K2 and the chain stage (2026-11-30): a kernel operation is checked before its entry
/// (a refused one has none); a request's door names `base` (the bytes of the signed path before the
/// route, the host's), the route being path[base..] — no `/@<handle>` stripped by the kernel; an
/// entry's door names `chain` (the chain app's envelopes for the arrival, the chain stage), and its
/// processing starts with the chain app's `record` step over them. A store in format 12 is refused:
/// no migration (re-genesis).
/// Still 13 after WP-K4 (2026-12-01): a service event's entry names its place at the service
/// (`door.place`) and the `delivered` map keeps the last per event name; a record without the map
/// reads as nothing delivered (no migration), and the map is left out of the record while empty.
pub const FORMAT: i64 = 13;

/// Whether a store's open logs its refusal (format_test.zig turns it off: the zig test runner fails
/// a test that logs an error, and that test asserts the refusal itself).
pub var log_refusals = true;

/// Why a store in format `loaded` (lower than FORMAT) is refused for running, one line: what changed
/// since, and what to do (every backend says the same, sqlite_store.zig and rocksdb_store.zig).
pub fn formatRefusal(loaded: i64) []const u8 {
    return switch (loaded) {
        12 => "a store written in format 12, before format 13 (skein next K2: kernel operations checked before their entry, the route named by the host's base; the chain stage, door.chain): refused, no migration — start a fresh home (re-genesis)",
        11 => "a store written in format 11, before format 12 (skein next: requests checked then committed, rows with roles, no mail, no address book, no deadline): refused, no migration — start a fresh home (re-genesis)",
        10 => "a store written in format 10, before format 11 (skein 0.8.0: events placed by the instance's step number — every thread update carries `ord`, an event's place is {s, i, thread}, its id <s>.<i>.<thread>): refused, no migration — start a fresh home (re-genesis)",
        9 => "a store written before format 10 (issue #146: the BEEF envelope beside the pointer record, not in it; Subject BEEF): refused (start a new store: re-genesis)",
        8 => "a store written before format 9 (issue #143: routes without senders, filters before anything is recorded, roles and the grants head, root instead of an owner): refused (start a new store: re-genesis)",
        7 => "a store written before format 8 (issue #77: the kernel's four tables — one dispatch table, admin operations in the kernel, write scope by app name): refused (start a new store: re-genesis)",
        6 => "a store written before format 7 (issues #65, #69: broadcast out an event, wakes and ticks messages from the waker and cron providers, no genesis jobs): refused (start a new store: re-genesis)",
        5 => "a store written before format 6 (issues #70, #67: one outbound primitive, emit; no recorded http/libp2p calls or attestations): refused (start a new store: re-genesis)",
        4 => "a store written before format 5 (issue #68: every request appended and the front door stepped on it, sessions as records): refused (start a new store: re-genesis)",
        3 => "a store written before format 4 (issue #62: recorded calls attested by the host, its key in the genesis): refused (start a new store: re-genesis)",
        2 => "a store written before format 3 (issue #40: messages as mail records, no envelopes or emits): refused (start a new store: re-genesis)",
        1 => "a store written before format 2 (issue #33: unsigned entries, keys as bytes): refused (start a new store: re-genesis)",
        else => if (loaded < 1) "a store written before fuel metering (issue #5): its updates carry no fuel; refused (start a new store: re-genesis)" else "a store in an older format: refused (start a new store: re-genesis)",
    };
}
pub const POINTER = "state";

/// A CID held by value (roots outlive the forest's arena).
pub const Root = struct {
    buf: [64]u8 = undefined,
    len: u8 = 0,

    fn of(c: ?[]const u8) Root {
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

pub const State = struct {
    roots: [map_count]Root = [_]Root{.{}} ** map_count,
    tip: Root = .{},
    cursor: i64 = 0,
    format: i64 = FORMAT,
    /// 0.8.0: the greatest `ord` of any thread update recorded (the instance's step number so far).
    steps: i64 = 0,
};

/// WP-S2: `nodes` and `node_bytes` are the forest's u64 counters (in wasm32 a usize overflowed past 4 GiB).
pub const Stats = struct { commits: usize, nodes: u64, node_bytes: u64, states: usize };

pub const Index = struct {
    gpa: std.mem.Allocator,
    backend: Backend,
    forest: mst.Forest,
    read_only: bool,
    work: State = .{},
    committed: State = .{},
    has_state: bool = false,
    /// The state record's CID as loaded (`load`, `loadAt`) or last written (`writeState`): what
    /// `stateFn` answers. A writer's is its pointer's value; a view's the record it was opened at.
    at: Root = .{},
    /// The format of the state record the store held when opened: 0 = before fuel,
    /// or no state record (an older file's tables, imported).
    loaded_format: i64 = 0,
    commits: usize = 0,
    states: usize = 0,

    pub fn init(gpa: std.mem.Allocator, backend: Backend, read_only: bool) !*Index {
        const ix = try gpa.create(Index);
        ix.* = .{
            .gpa = gpa,
            .backend = backend,
            .forest = mst.Forest.init(gpa, .{ .ctx = ix, .get = blockGet }),
            .read_only = read_only,
        };
        return ix;
    }

    pub fn deinit(ix: *Index) void {
        ix.forest.deinit();
        ix.gpa.destroy(ix);
    }

    fn blockGet(ctx: *anyopaque, a: std.mem.Allocator, cid: []const u8) anyerror!?[]u8 {
        const ix: *Index = @ptrCast(@alignCast(ctx));
        return ix.backend.vt.get(ix.backend.ctx, a, cid);
    }

    fn root(ix: *Index, m: Map) ?[]const u8 {
        return ix.work.roots[@intFromEnum(m)].get();
    }
    fn setRoot(ix: *Index, m: Map, r: ?[]const u8) void {
        ix.work.roots[@intFromEnum(m)] = Root.of(r);
    }

    pub fn stats(ix: *Index) Stats {
        return .{ .commits = ix.commits, .nodes = ix.forest.flushed_nodes, .node_bytes = ix.forest.flushed_bytes, .states = ix.states };
    }

    // ------------------------------------------------------------ the state record

    /// Load the state the pointer names; false if there is none.
    pub fn load(ix: *Index) !bool {
        var arena = std.heap.ArenaAllocator.init(ix.gpa);
        defer arena.deinit();
        const c = (try ix.backend.vt.pointer(ix.backend.ctx, arena.allocator(), POINTER)) orelse return false;
        try ix.loadAt(c);
        return true;
    }

    /// Load the state record `c` (no pointer read: a view's open, WP-K1). error.MissingState when the
    /// store does not hold it.
    pub fn loadAt(ix: *Index, c: []const u8) !void {
        if (c.len == 0 or c.len > @sizeOf(@FieldType(Root, "buf"))) return error.BadState;
        var arena = std.heap.ArenaAllocator.init(ix.gpa);
        defer arena.deinit();
        const a = arena.allocator();
        const bytes = (try ix.backend.vt.get(ix.backend.ctx, a, c)) orelse return error.MissingState;
        const v = try cbor.decode(a, bytes);
        if (!std.mem.eql(u8, Value.str(v.get("kind")) orelse "", STATE_KIND)) return error.BadState;
        var s = State{};
        s.tip = Root.of(Value.cidOf(v.get("log")));
        s.cursor = @intCast(Value.intOf(v.get("cursor")) orelse 0);
        s.steps = @intCast(Value.intOf(v.get("steps")) orelse 0);
        s.format = @intCast(Value.intOf(v.get("format")) orelse 0);
        const idx = v.get("index") orelse return error.BadState;
        inline for (@typeInfo(Map).@"enum".fields) |fld| {
            const m: Map = @enumFromInt(fld.value);
            const r = if (m == .heads) v.get("heads") else idx.get(fld.name);
            s.roots[fld.value] = Root.of(Value.cidOf(r));
        }
        ix.loaded_format = s.format;
        ix.committed = s;
        if (!ix.read_only) s.format = FORMAT; // written in this kernel's format from here on
        ix.work = s;
        ix.has_state = true;
        ix.at = Root.of(c);
    }

    fn stateValue(a: std.mem.Allocator, s: *const State) !Value {
        var idx = cbor.MapBuilder.init(a);
        inline for (@typeInfo(Map).@"enum".fields) |fld| {
            // WP-K4: `delivered` is written only once it holds something, so the state record of an
            // instance that never logs a service event is the one it was before the map existed.
            const omit = fld.value == @intFromEnum(Map.delivered) and s.roots[fld.value].get() == null;
            if (fld.value != @intFromEnum(Map.heads) and !omit) try idx.put(fld.name, link(s.roots[fld.value].get()));
        }
        var m = cbor.MapBuilder.init(a);
        try m.put("kind", cbor.string(STATE_KIND));
        try m.put("format", cbor.int(s.format));
        try m.put("log", link(s.tip.get()));
        try m.put("cursor", cbor.int(s.cursor));
        try m.put("steps", cbor.int(s.steps));
        try m.put("heads", link(s.roots[@intFromEnum(Map.heads)].get()));
        try m.put("index", idx.value());
        return m.value();
    }

    fn link(c: ?[]const u8) Value {
        return if (c) |x| .{ .cid = x } else .null;
    }

    /// The state record the working state would be, and its CID.
    pub fn stateCid(ix: *Index, a: std.mem.Allocator) ![]u8 {
        return cbor.cidOfValue(a, try stateValue(a, &ix.work));
    }

    fn sinkPut(ctx: *anyopaque, cid: []const u8, bytes: []const u8) anyerror!void {
        const ix: *Index = @ptrCast(@alignCast(ctx));
        return ix.backend.vt.put(ix.backend.ctx, cid, bytes);
    }

    fn writeState(ix: *Index, s: *const State, maps: []const Map) !void {
        var arena = std.heap.ArenaAllocator.init(ix.gpa);
        defer arena.deinit();
        const a = arena.allocator();
        const blk = try cbor.block(a, try stateValue(a, s));
        const b = ix.backend;
        try b.vt.begin(b.ctx);
        errdefer b.vt.rollback(b.ctx);
        const sink = mst.Forest.Sink{ .ctx = ix, .put = sinkPut };
        for (maps) |m| try ix.forest.flush(s.roots[@intFromEnum(m)].get(), sink);
        try b.vt.put(b.ctx, blk.cid, blk.bytes);
        // WP-K2: the pointer still names the state this index loaded or last wrote, or the save is refused.
        try b.vt.setPointer(b.ctx, POINTER, blk.cid, ix.at.get());
        try b.vt.commit(b.ctx);
        ix.at = Root.of(blk.cid);
        ix.commits += 1;
        ix.states += 1;
        ix.has_state = true;
    }

    fn same(x: *const State, y: *const State) bool {
        if (x.cursor != y.cursor or x.steps != y.steps or x.format != y.format or !optEq(x.tip.get(), y.tip.get())) return false;
        for (x.roots, y.roots) |p, q| if (!optEq(p.get(), q.get())) return false;
        return true;
    }

    /// Write every map's new nodes and the state record; the pointer moves to it.
    pub fn commitAll(ix: *Index) !void {
        if (ix.read_only) return;
        if (!(ix.has_state and same(&ix.work, &ix.committed))) {
            const every = comptime blk: {
                var ms: [map_count]Map = undefined;
                for (&ms, 0..) |*m, i| m.* = @enumFromInt(i);
                break :blk ms;
            };
            try ix.writeState(&ix.work, &every);
            ix.committed = ix.work;
        }
        ix.forest.reset(true);
    }

    /// After a log append: the log maps' nodes and a state record with them,
    /// the other maps as last committed (their changes belong to an entry
    /// still being processed).
    fn commitLog(ix: *Index) !void {
        if (ix.read_only) return;
        var s = ix.committed;
        s.tip = ix.work.tip;
        s.format = ix.work.format;
        s.roots[@intFromEnum(Map.log)] = ix.work.roots[@intFromEnum(Map.log)];
        s.roots[@intFromEnum(Map.unique)] = ix.work.roots[@intFromEnum(Map.unique)];
        // WP-K4: the marker moves in the entry's own save — the event logged and its place, or neither.
        s.roots[@intFromEnum(Map.delivered)] = ix.work.roots[@intFromEnum(Map.delivered)];
        try ix.writeState(&s, &.{ .log, .unique, .delivered });
        ix.committed = s;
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

    fn mapGet(ix: *Index, a: std.mem.Allocator, m: Map, key: []const u8) !?Value {
        return ix.forest.get(a, ix.root(m), key);
    }
    fn mapPut(ix: *Index, m: Map, key: []const u8, v: Value) !void {
        ix.setRoot(m, try ix.forest.put(ix.root(m), key, v));
    }
    fn mapDel(ix: *Index, m: Map, key: []const u8) !void {
        ix.setRoot(m, try ix.forest.delete(ix.root(m), key));
    }
    fn scan(ix: *Index, a: std.mem.Allocator, m: Map, lo: ?[]const u8, hi: ?[]const u8) ![]mst.KV {
        var out = std.array_list.Managed(mst.KV).init(a);
        try ix.forest.range(a, ix.root(m), lo, hi, &out);
        return out.items;
    }
    fn scanPrefix(ix: *Index, a: std.mem.Allocator, m: Map, prefix: []const u8) ![]mst.KV {
        var out = std.array_list.Managed(mst.KV).init(a);
        try ix.forest.prefixed(a, ix.root(m), prefix, &out);
        return out.items;
    }

    fn blockValue(ix: *Index, a: std.mem.Allocator, c: []const u8) !Value {
        const b = (try ix.backend.vt.get(ix.backend.ctx, a, c)) orelse return error.NotFound;
        return cbor.decode(a, b);
    }

    fn putValue(ix: *Index, a: std.mem.Allocator, v: Value) ![]u8 {
        const blk = try cbor.block(a, v);
        try ix.backend.vt.put(ix.backend.ctx, blk.cid, blk.bytes);
        return blk.cid;
    }

    // ------------------------------------------------------------ derivation (sqlite.ts)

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
        if (o > ix.work.steps) ix.work.steps = o;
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
        const kvs = if (!q.prefix and q.latest) blk: {
            // WP-K9: the last of one name: one backward step from the name's end (past `after`, if
            // given), not every event of the name.
            const hi_buf = try s.alloc(u8, prefix.len);
            const lo = if (after) |x| try cat(s, .{ prefix, x, &[_]u8{0} }) else prefix;
            var back = std.array_list.Managed(mst.KV).init(s);
            try ix.forest.rangeBack(s, ix.root(.events), lo, mst.successor(hi_buf, prefix), 1, &back);
            break :blk back.items;
        } else if (!q.prefix and q.limit != null) blk: {
            // WP-S2: the first `limit` of one name (past `after`, if given): one forward step from
            // there (mst.rangeFirst), not every event of the name — a page costs the page.
            const hi_buf = try s.alloc(u8, prefix.len);
            const lo = if (after) |x| try cat(s, .{ prefix, x, &[_]u8{0} }) else prefix;
            var first = std.array_list.Managed(mst.KV).init(s);
            try ix.forest.rangeFirst(s, ix.root(.events), lo, mst.successor(hi_buf, prefix), q.limit.?, &first);
            break :blk first.items;
        } else if (!q.prefix and after != null) blk: {
            const hi_buf = try s.alloc(u8, prefix.len);
            break :blk try ix.scan(s, .events, try cat(s, .{ prefix, after.?, &[_]u8{0} }), mst.successor(hi_buf, prefix));
        } else try ix.scanPrefix(s, .events, prefix);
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

    // ------------------------------------------------------------ rebuild

    /// A chain as a store without the state record holds it: its origin, its
    /// updates in seq order, its tip. The maps come out as the incremental path
    /// makes them (the trees are canonical).
    pub fn importChain(ix: *Index, origin: []const u8, updates: []const []const u8, tip: []const u8, seq: i64) !void {
        const a = ix.forest.arena.allocator();
        const o = try ix.blockValue(a, origin);
        _ = try ix.register(a, origin, o);
        for (updates, 1..) |u, i| try ix.recordUpdate(a, origin, @intCast(i), u, try ix.blockValue(a, u));
        try ix.move(a, origin, o, origin, tip, seq);
    }

    /// A log entry at n (and the record it is unique by, if any; WP-K4: and the service place it
    /// logged under its event name, if any).
    pub fn importEntry(ix: *Index, n: i64, cid: []const u8, uniq: ?[]const u8, delivered: ?DeliveredOf) !void {
        const a = ix.forest.arena.allocator();
        try ix.mapPut(.log, try cat(a, .{n}), .{ .cid = cid });
        if (uniq) |u| try ix.mapPut(.unique, u, .{ .cid = cid });
        if (delivered) |d| try ix.mapPut(.delivered, d.name, try deliveredValue(a, d.place, cid));
        ix.work.tip = Root.of(cid);
    }

    /// WP-K4: what an entry logs in the `delivered` map: an event entry whose door names `place`
    /// (a service event, scheduler.zig COMMIT) — its name and that place.
    pub const DeliveredOf = struct { name: []const u8, place: storem.Place };

    pub fn deliveredOf(entry: Value) ?DeliveredOf {
        if (Value.cidOf(entry.get("event")) == null) return null;
        const name = Value.str(entry.get("name")) orelse return null;
        const d = entry.get("door") orelse return null;
        if (d != .map) return null;
        const place = storem.placeOf(d.get("place")) orelse return null;
        return .{ .name = name, .place = place };
    }

    fn deliveredValue(a: std.mem.Allocator, p: storem.Place, entry: []const u8) !Value {
        var m = cbor.MapBuilder.init(a);
        try m.put("place", try storem.placeValue(a, p));
        try m.put("entry", .{ .cid = entry });
        return m.value();
    }

    fn deliveredRead(v: Value) ?storem.Delivered {
        const place = storem.placeOf(v.get("place")) orelse return null;
        const e = Value.cidOf(v.get("entry")) orelse return null;
        return .{ .place = place, .entry = @constCast(e) };
    }

    pub fn setCursor(ix: *Index, n: i64) void {
        ix.work.cursor = n;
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
        .state = stateFn,
        .edges = edgesFn,
        .processedState = processedStateFn,
        .size = sizeFn,
        .events = eventsFn,
        .subscribers = subscribersFn,
        .restingOn = restingOnFn,
        .lastStep = lastStepFn,
        .delivered = deliveredFn,
    };

    /// WP-K4: the last service event logged under `name` (its place and entry), or null.
    fn deliveredFn(ctx: *anyopaque, a: std.mem.Allocator, name: []const u8) anyerror!?storem.Delivered {
        const ix = self(ctx);
        const v = (try ix.mapGet(ix.scratch(), .delivered, name)) orelse return null;
        const d = deliveredRead(v) orelse return error.BadIndex;
        return .{ .place = .{ .s = d.place.s, .i = d.place.i, .thread = try a.dupe(u8, d.place.thread) }, .entry = try a.dupe(u8, d.entry) };
    }

    fn lastStepFn(ctx: *anyopaque) anyerror!i64 {
        return self(ctx).work.steps;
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

    fn sizeFn(ctx: *anyopaque) anyerror!u64 {
        const ix = self(ctx);
        const f = ix.backend.vt.size orelse return 0;
        return f(ix.backend.ctx);
    }

    /// #130: the state record as it stood when the last processed entry (the cursor's) had been
    /// processed. The maps but the log's are the committed ones — what the cursor's commit wrote,
    /// for an entry being processed now touches only the working state — and the log and unique
    /// maps are cut back to the entries before the cursor (a host admits ahead of processing: the
    /// committed log may hold entries not processed yet, and their unique keys). So it is a
    /// function of the log up to that entry: a replay, which appends the whole log first, comes to
    /// the same record. Its CID; nothing is written (the record is what a store that had admitted
    /// no further committed there, and anyone who replays the log to that entry computes it).
    fn processedStateFn(ctx: *anyopaque, a: std.mem.Allocator) anyerror!?[]u8 {
        const ix = self(ctx);
        if (!ix.has_state or ix.read_only) return null;
        var s = ix.committed;
        const n = s.cursor;
        if (n <= 0) return null;
        const scr = ix.scratch();
        var log_root = s.roots[@intFromEnum(Map.log)].get();
        var uniq_root = s.roots[@intFromEnum(Map.unique)].get();
        var deliv_root = s.roots[@intFromEnum(Map.delivered)].get();
        var ahead = std.array_list.Managed(mst.KV).init(scr);
        try ix.forest.range(scr, log_root, try cat(scr, .{n}), null, &ahead);
        // WP-K4: a name an entry ahead of the cursor logged a place under goes back to the last place
        // an entry before the cursor logged under it (or none): found walking the log back from there.
        var names = std.array_list.Managed([]const u8).init(scr);
        for (ahead.items) |kv| {
            const ec = Value.cidOf(kv.value) orelse continue;
            const e = ix.blockValue(scr, ec) catch continue;
            const d = deliveredOf(e) orelse continue;
            const seen = for (names.items) |x| {
                if (std.mem.eql(u8, x, d.name)) break true;
            } else false;
            if (!seen) try names.append(d.name);
        }
        for (names.items) |name| {
            var back: ?Value = null;
            var k = n - 1;
            while (k >= 0) : (k -= 1) {
                const lv = (try ix.forest.get(scr, log_root, try cat(scr, .{k}))) orelse break;
                const ec = Value.cidOf(lv) orelse continue;
                const e = ix.blockValue(scr, ec) catch continue;
                const d = deliveredOf(e) orelse continue;
                if (!std.mem.eql(u8, d.name, name)) continue;
                back = try deliveredValue(scr, d.place, ec);
                break;
            }
            deliv_root = if (back) |b| try ix.forest.put(deliv_root, name, b) else try ix.forest.delete(deliv_root, name);
        }
        for (ahead.items) |kv| {
            log_root = try ix.forest.delete(log_root, kv.key);
            const ec = Value.cidOf(kv.value) orelse continue;
            const e = ix.blockValue(scr, ec) catch continue;
            const u = (try ix.uniqueOf(scr, e)) orelse continue;
            const held = (try ix.forest.get(scr, uniq_root, u)) orelse continue;
            if (Value.cidOf(held)) |hc| if (std.mem.eql(u8, hc, ec)) {
                uniq_root = try ix.forest.delete(uniq_root, u);
            };
        }
        const tip = (try ix.forest.get(scr, log_root, try cat(scr, .{n - 1}))) orelse return null;
        s.roots[@intFromEnum(Map.log)] = Root.of(log_root);
        s.roots[@intFromEnum(Map.unique)] = Root.of(uniq_root);
        s.roots[@intFromEnum(Map.delivered)] = Root.of(deliv_root);
        s.tip = Root.of(Value.cidOf(tip) orelse return null);
        return try cbor.cidOfValue(a, try stateValue(a, &s));
    }

    fn edgesFn(ctx: *anyopaque, a: std.mem.Allocator, to: []const u8, rel: ?[]const u8) anyerror![]storem.Edge {
        return self(ctx).edgesTo(a, to, rel);
    }

    fn stateFn(ctx: *anyopaque, a: std.mem.Allocator) anyerror!?[]u8 {
        // WP-K1: the state this index was loaded at or last wrote, not the live pointer (a view's call
        // is told the state it reads).
        const ix = self(ctx);
        return if (ix.at.get()) |c| try a.dupe(u8, c) else null;
    }

    fn self(ctx: *anyopaque) *Index {
        return @ptrCast(@alignCast(ctx));
    }

    /// Scratch for one operation (reset with the forest at the next commitAll).
    fn scratch(ix: *Index) std.mem.Allocator {
        return ix.forest.arena.allocator();
    }

    fn bytesFn(ctx: *anyopaque, a: std.mem.Allocator, cid: []const u8) anyerror!?[]u8 {
        const ix = self(ctx);
        return ix.backend.vt.get(ix.backend.ctx, a, cid);
    }
    fn hasFn(ctx: *anyopaque, cid: []const u8) anyerror!bool {
        const ix = self(ctx);
        return ix.backend.vt.has(ix.backend.ctx, cid);
    }
    fn putBlockFn(ctx: *anyopaque, cid: []const u8, b: []const u8) anyerror!void {
        const ix = self(ctx);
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

    fn logAppendFn(ctx: *anyopaque, a: std.mem.Allocator, entry: Value) anyerror!storem.AppendResult {
        const ix = self(ctx);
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
        if (ix.work.tip.get()) |t| {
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
        // WP-K4: a service event is logged once per place, in the service's order: at or below the
        // last place logged under its name, refused here, nothing written (COMMIT tests it first).
        const deliv = deliveredOf(entry);
        if (deliv) |d| if (try ix.mapGet(ix.scratch(), .delivered, d.name)) |held| if (deliveredRead(held)) |h| if (d.place.order(h.place) != .gt) {
            return .{ .rejected = .{ .reason = .already_delivered, .message = try std.fmt.allocPrint(a, "log: {s}: the service's event at {d}.{d} is at or below the last this instance logged ({d}.{d})", .{ d.name, d.place.s, d.place.i, h.place.s, h.place.i }) } };
        };
        const cid = try ix.putValue(a, entry);
        try ix.importEntry(@intCast(n), cid, uniq, deliv);
        try ix.commitLog();
        return .{ .ok = cid };
    }

    fn stampNs(v: ?Value) i128 {
        const t = v orelse return -1;
        if (t != .array or t.array.len != 2) return -1;
        const sec = Value.intOf(t.array[0]) orelse return -1;
        const ns = Value.intOf(t.array[1]) orelse return -1;
        return sec * 1_000_000_000 + ns;
    }

    fn logTipFn(ctx: *anyopaque, a: std.mem.Allocator) anyerror!?[]u8 {
        const ix = self(ctx);
        return if (ix.work.tip.get()) |t| try a.dupe(u8, t) else null;
    }

    fn logFromFn(ctx: *anyopaque, a: std.mem.Allocator, from: i64) anyerror![][]u8 {
        const ix = self(ctx);
        const kvs = try ix.scan(ix.scratch(), .log, try cat(ix.scratch(), .{from}), null);
        const out = try a.alloc([]u8, kvs.len);
        for (kvs, out) |kv, *o| o.* = try a.dupe(u8, kv.value.cid);
        return out;
    }

    /// WP-K9: one lookup; the key and the value in the caller's allocator (the nodes read go to the
    /// forest's cache, as every read's).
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
        return self(ctx).work.cursor;
    }

    fn cursorSetFn(ctx: *anyopaque, n: i64) anyerror!void {
        const ix = self(ctx);
        ix.work.cursor = n;
        try ix.commitAll();
    }

    fn commitFn(ctx: *anyopaque) anyerror!void {
        return self(ctx).commitAll();
    }

    // ------------------------------------------------------------ reading it all (dump)

    pub const Scan = struct { map: Map, kvs: []mst.KV };

    pub fn all(ix: *Index, a: std.mem.Allocator, m: Map) ![]mst.KV {
        return ix.scan(a, m, null, null);
    }
};

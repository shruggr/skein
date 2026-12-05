// The `skein` import namespace for handler programs and running one step of a
// program (docs/VM.md; first ported from the TypeScript runtime, deleted in #55).
//
// ABI: pointers and lengths are i32, CIDs binary. An import returning bytes
// is f(…, out, cap) → n: n >= 0 is the full length, written only if n <= cap;
// the result is held for take(out, cap). n < 0 is an error; error(out, cap)
// returns its message.
//
//   emit(msg, len, out, cap) → n   the one outbound primitive: an event, dag-cbor {event:
//                                  "broadcast", tx: <cid>, beef?: bytes} | {event: <a name under
//                                  the app's>, …fields} | a membership declaration (subscribe,
//                                  beacon, liveness, …) → the record's CID (binary). Listed on the
//                                  step's update (`emitted`) and handed to the host when the step
//                                  ends without error. A message to a key: refused (skein next)
//   launch(prog, len, args, len, out, cap) → n   a thread of `prog` on the record `args`, kicked
//                                  off when the step ends (the launcher does not wait) → its origin
//   await(x, len) → 0              x a thread's identity (a binary CID) or a fact's name (text):
//                                  this thread resumes once — input `resolved` when the thread
//                                  comes to rest, `event` when the fact lands; the step ends waiting
//   call(prog, fn, arg, out, cap) → n   an in-VM call (#40): run a program as a function
//                                  (input kind "call"), its stdout the result
//   edges(to, len, rel, rel_len, out, cap) → n   (#42) the edges into `to` (a binary CID)
//                                  from the kernel's index, `rel` only if rel_len > 0:
//                                  dag-cbor [{from, seq, rel, locator}] in key order
//                                  (from, seq, ord) — who spent txid:vout is `spends`
//                                  into the tx's CID with locator = vout. A read: a pure
//                                  function of the log, plus the inputs of the bitcoin
//                                  transactions this step kept so far (exactly the edges
//                                  its update will add); other kept records' refs appear
//                                  from the next step on.
//   events(q, len, out, cap) → n   (0.5.0) the event index (index.zig `events`): dag-cbor
//                                  {name: <a name> | prefix: <a name prefix>, after?: {s,
//                                  i, thread: <cid>}, limit?, latest?: bool} → dag-cbor
//                                  [{name, place: {s, i, thread}, cid, record}] newest
//                                  last (0.8.0: by the instance's step number `s`, then `i`): the facts emitted under that name (or every name
//                                  the prefix starts), strictly after `after`, the last per
//                                  name with `latest`, the first `limit`. A read: a pure
//                                  function of the log up to this step, plus (0.8.0) the
//                                  facts this step emitted so far — its in-VM callees' too —
//                                  at the places its update will give them: exactly what the
//                                  index answers once the update is written
//   on(name, len, fn, fn_len) → 0  (0.5.2) subscribe: `fn` ("<role>.<fn>", or "<fn>" for an app
//                                  with one program) of the calling app is stepped on each fact
//                                  named `name` exactly that lands after this step; kept when
//                                  the step ends without error (on.zig)
//   off(name, len, fn, fn_len) → 0 (0.5.3) the calling app's one subscription of `fn` to
//                                  `name` ends (the same two arguments as `on`; its others to
//                                  `name` stay), when the step ends without error
//   chain(frame, len, out, cap) → n   (WP-K5; overlay-facts step 1) the node's facts: dag-cbor
//                                  {op: "events", name | prefix (under "chain/"), after?, limit?,
//                                  latest?} → the rows `events` answers ([{name, place, cid,
//                                  record}]) of the instance's own app `chain`, else of the
//                                  install's node (the host's chain service). For an unlogged call
//                                  only (a check at CHECK, a read, a kernel call): refused in a step
//                                  and a recheck (a step reads only what its instance holds); never
//                                  recorded. The calling app holds the `chain` service (grants.zig)
//   facts(query, len, out, cap) → n  the facts of ANOTHER instance of the host — the one the host
//                                  wires to this one (the kernel names none and sends none): the
//                                  dag-cbor `events` query {name | prefix, after?, limit?, latest?}
//                                  → the rows `events` answers ([{name, place, cid, record}]) of
//                                  that instance's index, as the host's facts service answers it.
//                                  Any names. For an unlogged call only (a check at CHECK, a read, a
//                                  kernel call): refused in a step and a recheck (a step reads only
//                                  what its instance holds); never recorded. The calling app holds
//                                  the `facts` service (grants.zig)
// putblock also takes bitcoin-tx / bitcoin-block (dbl-sha2-256) CIDs. The `deadline` and
// `authfetch` imports are gone (skein next): a module importing them still links (wasi.zig `bind`:
// an unknown name), and a call answers 52.
const std = @import("std");
const cbor = @import("cbor");
const cidm = @import("cid");
const wasi = @import("wasi.zig");
const runner = @import("runner.zig");
const vfsm = @import("vfs.zig");
const tree = @import("tree.zig");
const storem = @import("store.zig");
const bitcoin = @import("bitcoin.zig");
const Value = cbor.Value;

/// Host answers. Failed: the message is in `imp.last_error` (set with imp.failWith).
/// Fatal: ends the run (a diverged replay, a missing witness).
pub const Err = error{ Failed, Fatal, OutOfMemory };

pub const Host = struct {
    ctx: *anyopaque,
    input: *const fn (imp: *Imports) []const u8,
    get: *const fn (imp: *Imports, c: []const u8) Err![]const u8,
    put: *const fn (imp: *Imports, bytes: []const u8) Err![]const u8,
    putBlock: *const fn (imp: *Imports, c: []const u8, bytes: []const u8) Err!void,
    keep: *const fn (imp: *Imports, c: []const u8) Err!void,
    launch: *const fn (imp: *Imports, prog: []const u8, args: []const u8) Err![]const u8,
    /// `await(x)` (skein next): x a thread's identity (a binary CID) or a fact's name (text): this
    /// thread resumes once, when the thread comes to rest or the fact lands.
    awaitOn: *const fn (imp: *Imports, x: []const u8) Err!void,
    head: *const fn (imp: *Imports, name: []const u8) Err!?[]const u8,
    advance: *const fn (imp: *Imports, name: []const u8, tree: []const u8) Err!void,
    wallet: *const fn (imp: *Imports, frame: []const u8) Err![]const u8,
    /// Emit an event: dag-cbor {event: <name>, …} → its record's CID.
    emit: *const fn (imp: *Imports, message: []const u8) Err![]const u8,
    /// An in-VM call (#40): run `prog` (a program record) as a function — its
    /// entry with `input()` = {kind: "call", fn, arg, …} — and return what it
    /// wrote to stdout. From a step it is part of the step (its recorded calls,
    /// head moves and records are the step's); from a kernel `call` it reads
    /// only (no entry, no writes, nothing recorded).
    call: *const fn (imp: *Imports, prog: []const u8, func: []const u8, arg: []const u8) Err![]const u8,
    /// A NAMED in-VM call (call permissions): the same call, stating `name`. The kernel runs it only
    /// when the calling app is approved to call the callee's app under that exact name (the grants
    /// head's `calls`, grants.zig), and hands the callee the name as `as` in its input; otherwise the
    /// call fails (an error to the caller; the callee does not run).
    callAs: *const fn (imp: *Imports, prog: []const u8, func: []const u8, name: []const u8, arg: []const u8) Err![]const u8 = noCallAs,
    /// The edges into `to` (#42): dag-cbor [{from, seq, rel, locator}] (edgesRead).
    edges: *const fn (imp: *Imports, to: []const u8, rel: ?[]const u8) Err![]const u8 = noEdges,
    /// 0.5.0: the event index read: dag-cbor query → dag-cbor rows (eventsRead).
    events: *const fn (imp: *Imports, query: []const u8) Err![]const u8 = noEvents,
    /// 0.5.2: subscribe a function of the calling app to a fact's name (on.zig).
    on: *const fn (imp: *Imports, name: []const u8, func: []const u8) Err!void = noOn,
    /// 0.5.3: end the calling app's one subscription of a function to a name (on.zig).
    off: *const fn (imp: *Imports, name: []const u8, func: []const u8) Err!void = noOff,
    /// WP-K5 (overlay-facts step 1): the node's facts, dag-cbor {op: "events", …query} → the rows.
    chain: *const fn (imp: *Imports, frame: []const u8) Err![]const u8 = noChain,
    /// The wired instance's facts, a dag-cbor `events` query → the rows.
    facts: *const fn (imp: *Imports, query: []const u8) Err![]const u8 = noFacts,
};

fn noChain(imp: *Imports, _: []const u8) Err![]const u8 {
    return imp.failWith("chain: this host has no chain service");
}

fn noFacts(imp: *Imports, _: []const u8) Err![]const u8 {
    return imp.failWith("facts: this host has no facts service");
}

fn noCallAs(imp: *Imports, _: []const u8, _: []const u8, _: []const u8, _: []const u8) Err![]const u8 {
    return imp.failWith("callAs: this host makes no named calls");
}

fn noOn(imp: *Imports, _: []const u8, _: []const u8) Err!void {
    return imp.failWith("on: this host keeps no subscriptions");
}

fn noOff(imp: *Imports, _: []const u8, _: []const u8) Err!void {
    return imp.failWith("off: this host keeps no subscriptions");
}

fn noEvents(imp: *Imports, _: []const u8) Err![]const u8 {
    return imp.failWith("events: this host keeps no index");
}

pub const EVENTS_WANT = "events: want {name: <a name> | prefix: <a name prefix>, after?: {s, i, thread: <cid>}, limit?: <n > 0>, latest?: bool}";

/// The read's query (0.5.0) from its dag-cbor, or why it is not one.
pub fn eventsQueryOf(a: std.mem.Allocator, bytes: []const u8) !EventsQueryOf {
    const q = cbor.decode(a, bytes) catch return .{ .bad = "events: the query is not dag-cbor" };
    return eventsQueryOfValue(q);
}

pub const EventsQueryOf = union(enum) { ok: storem.EventsQuery, bad: []const u8 };

/// WP-K4: the same, from the query as a value (the host's `events` op).
pub fn eventsQueryOfValue(q: Value) EventsQueryOf {
    if (q != .map) return .{ .bad = EVENTS_WANT };
    const name = Value.str(q.get("name"));
    const prefix = Value.str(q.get("prefix"));
    if ((name == null) == (prefix == null)) return .{ .bad = EVENTS_WANT };
    var out = storem.EventsQuery{ .name = name orelse prefix.?, .prefix = prefix != null };
    if (q.get("after")) |x| if (x != .null) {
        if (x != .map) return .{ .bad = EVENTS_WANT };
        const sn = Value.intOf(x.get("s")) orelse return .{ .bad = EVENTS_WANT };
        const i = Value.intOf(x.get("i")) orelse return .{ .bad = EVENTS_WANT };
        const t = Value.cidOf(x.get("thread")) orelse return .{ .bad = EVENTS_WANT };
        out.after = .{ .s = @intCast(std.math.clamp(sn, std.math.minInt(i64), std.math.maxInt(i64))), .i = @intCast(std.math.clamp(i, std.math.minInt(i64), std.math.maxInt(i64))), .thread = t };
    };
    if (q.get("limit")) |x| if (x != .null) {
        const l = Value.intOf(x) orelse return .{ .bad = EVENTS_WANT };
        if (l <= 0) return .{ .bad = EVENTS_WANT };
        out.limit = @intCast(@min(l, std.math.maxInt(u32)));
    };
    if (q.get("latest")) |x| switch (x) {
        .bool => |b| out.latest = b,
        .null => {},
        else => return .{ .bad = EVENTS_WANT },
    };
    return .{ .ok = out };
}

/// 0.8.0: a fact the running step emitted, not yet in the index: its name (log.zig indexedName)
/// and its index in the step's `emitted` (`i`), the record's CID.
pub const PendingFact = struct { name: []const u8, i: i64, record: []const u8 };

/// 0.8.0: the facts the running step emitted so far, at the place its update will give them —
/// the step's number `s` (its update's `ord`), their `i`, the thread — each listed once (one per
/// CID, in `i` order); `by_name`: name → indices into `facts`, in `i` order.
pub const Pending = struct {
    s: i64,
    thread: []const u8,
    facts: []const PendingFact,
    by_name: ?*const std.StringHashMap(std.ArrayListUnmanaged(u32)) = null,
};

/// The order of the event index (index.zig placeKey: s ‖ i ‖ thread; the thread breaks no tie a
/// real place has — (s, i) is one fact's).
pub fn placeOrder(x: storem.Place, y: storem.Place) std.math.Order {
    return x.order(y);
}

/// 0.8.0: the event index read as it will stand once the running step's update is written: the
/// index's rows and the step's own pending facts, one ordering (the place), `after`, `latest`
/// (the last per name by place) and `limit` (the first, after the merge) applied to both alike.
/// No pending fact matching: exactly the index's answer.
pub fn eventsRows(a: std.mem.Allocator, s: storem.Store, q: storem.EventsQuery, pending: ?Pending) ![]storem.EventRow {
    const pd = pending orelse return s.events(a, q);
    // The step's own facts the query takes, in `i` order (so in place order: `s` is one).
    var mine = std.array_list.Managed(storem.EventRow).init(a);
    const take = struct {
        fn f(out: *std.array_list.Managed(storem.EventRow), p: Pending, qq: storem.EventsQuery, x: PendingFact) !void {
            const place = storem.Place{ .s = p.s, .i = x.i, .thread = p.thread };
            if (qq.after) |af| if (placeOrder(place, af) != .gt) return;
            try out.append(.{ .name = @constCast(x.name), .place = place, .record = @constCast(x.record) });
        }
    }.f;
    if (pd.by_name) |by| {
        // By name: one lookup (a name) or each name the prefix starts; with `latest` only a name's
        // last (the greatest place of the name's own: if it is not after `after`, none is).
        const one = struct {
            fn f(out: *std.array_list.Managed(storem.EventRow), p: Pending, qq: storem.EventsQuery, ixs: []const u32) !void {
                if (ixs.len == 0) return;
                if (qq.latest) return take(out, p, qq, p.facts[ixs[ixs.len - 1]]);
                for (ixs) |k| try take(out, p, qq, p.facts[k]);
            }
        }.f;
        if (!q.prefix) {
            if (by.get(q.name)) |ixs| try one(&mine, pd, q, ixs.items);
        } else {
            var it = by.iterator();
            while (it.next()) |e| if (std.mem.startsWith(u8, e.key_ptr.*, q.name)) try one(&mine, pd, q, e.value_ptr.items);
            // The map's order is not the place's: by `i`.
            std.mem.sort(storem.EventRow, mine.items, {}, struct {
                fn lt(_: void, x: storem.EventRow, y: storem.EventRow) bool {
                    return x.place.i < y.place.i;
                }
            }.lt);
        }
    } else for (pd.facts) |x| {
        const ok = if (q.prefix) std.mem.startsWith(u8, x.name, q.name) else std.mem.eql(u8, x.name, q.name);
        if (ok) try take(&mine, pd, q, x);
    }
    if (mine.items.len == 0) return s.events(a, q);
    // With `latest` and `limit`, each pending name may displace one of the index's rows: ask for that many more.
    var names: usize = 0;
    if (q.latest) {
        var seen = std.StringHashMap(void).init(a);
        for (mine.items) |r| if (!(try seen.getOrPut(r.name)).found_existing) {
            names += 1;
        };
    }
    var cq = q;
    if (q.limit) |l| cq.limit = l +| names;
    const committed = try s.events(a, cq);
    var all = std.array_list.Managed(storem.EventRow).init(a);
    try all.ensureTotalCapacity(committed.len + mine.items.len);
    // Both lists are in place order; merge them.
    var ci: usize = 0;
    var pi: usize = 0;
    while (ci < committed.len or pi < mine.items.len) {
        if (pi >= mine.items.len or (ci < committed.len and placeOrder(committed[ci].place, mine.items[pi].place) == .lt)) {
            all.appendAssumeCapacity(committed[ci]);
            ci += 1;
        } else {
            all.appendAssumeCapacity(mine.items[pi]);
            pi += 1;
        }
    }
    var rows = all.items;
    if (q.latest) {
        // The last per name: walk from the newest, keep each name's first, then back in place order.
        var seen = std.StringHashMap(void).init(a);
        var keep = std.array_list.Managed(storem.EventRow).init(a);
        var k = rows.len;
        while (k > 0) {
            k -= 1;
            if (!(try seen.getOrPut(rows[k].name)).found_existing) try keep.append(rows[k]);
        }
        std.mem.reverse(storem.EventRow, keep.items);
        rows = keep.items;
    }
    if (q.limit) |l| if (rows.len > l) {
        rows = rows[0..l];
    };
    return rows;
}

/// The answer of `events` (0.5.0): the index's rows for the query, each with its record, as
/// dag-cbor [{name, place: {s, i, thread}, cid, record}]; 0.8.0: in a step, with the step's
/// own facts so far (`pending`, eventsRows).
pub fn eventsRead(a: std.mem.Allocator, s: storem.Store, q: storem.EventsQuery) ![]u8 {
    return eventsReadWith(a, s, q, null);
}

pub fn eventsReadWith(a: std.mem.Allocator, s: storem.Store, q: storem.EventsQuery, pending: ?Pending) ![]u8 {
    return cbor.encode(a, try eventsValueWith(a, s, q, pending));
}

/// WP-K4: the answer as a value (the host's `events` op: no step, nothing pending).
pub fn eventsValue(a: std.mem.Allocator, s: storem.Store, q: storem.EventsQuery) !Value {
    return eventsValueWith(a, s, q, null);
}

fn eventsValueWith(a: std.mem.Allocator, s: storem.Store, q: storem.EventsQuery, pending: ?Pending) !Value {
    const rows = try eventsRows(a, s, q, pending);
    const out = try a.alloc(Value, rows.len);
    for (rows, out) |r, *o| {
        var p = cbor.MapBuilder.init(a);
        try p.put("s", cbor.int(r.place.s));
        try p.put("i", cbor.int(r.place.i));
        try p.put("thread", .{ .cid = r.place.thread });
        var m = cbor.MapBuilder.init(a);
        try m.put("name", cbor.string(r.name));
        try m.put("place", p.value());
        try m.put("cid", .{ .cid = r.record });
        const b = (try s.bytes(a, r.record)) orelse return error.NotFound;
        try m.put("record", try cbor.decode(a, b));
        o.* = m.value();
    }
    return .{ .array = out };
}

fn noEdges(imp: *Imports, _: []const u8, _: ?[]const u8) Err![]const u8 {
    return imp.failWith("edges: this host keeps no index");
}

/// The answer of `edges` (#42): the index's edges into `to` (with `rel`
/// only, if given), plus those of the bitcoin blocks in `kept` (the step's
/// keeps so far, not yet in the index: from the block at seq 0, as the
/// update will write them), without duplicates, in key order (from, seq,
/// ord), as dag-cbor [{from, seq, rel, locator}].
pub fn edgesRead(a: std.mem.Allocator, s: storem.Store, to: []const u8, rel: ?[]const u8, kept: []const []const u8) ![]u8 {
    var rows = std.array_list.Managed(storem.Edge).init(a);
    try rows.appendSlice(try s.edges(a, to, rel));
    for (kept, 0..) |k, i| {
        if (!bitcoin.isBitcoin(k)) continue;
        var dup = false;
        for (kept[0..i]) |x| dup = dup or std.mem.eql(u8, x, k);
        if (dup) continue;
        const b = (try s.bytes(a, k)) orelse continue;
        for (try bitcoin.edgesOf(a, k, b), 0..) |l, ord| {
            if (!std.mem.eql(u8, l.to, to)) continue;
            if (rel) |want| if (!std.mem.eql(u8, want, l.rel)) continue;
            var have = false;
            for (rows.items) |r| have = have or (r.seq == 0 and r.ord == @as(i64, @intCast(ord)) and std.mem.eql(u8, r.from, k));
            if (have) continue;
            try rows.append(.{ .from = try a.dupe(u8, k), .seq = 0, .ord = @intCast(ord), .rel = try a.dupe(u8, l.rel), .locator = if (l.locator) |n| cbor.int(n) else null });
        }
    }
    std.mem.sort(storem.Edge, rows.items, {}, struct {
        fn lt(_: void, x: storem.Edge, y: storem.Edge) bool {
            return switch (std.mem.order(u8, x.from, y.from)) {
                .lt => true,
                .gt => false,
                .eq => x.seq < y.seq or (x.seq == y.seq and x.ord < y.ord),
            };
        }
    }.lt);
    const out = try a.alloc(Value, rows.items.len);
    for (rows.items, out) |r, *o| {
        var m = cbor.MapBuilder.init(a);
        try m.put("from", .{ .cid = r.from });
        try m.put("seq", cbor.int(r.seq));
        try m.put("rel", cbor.string(r.rel));
        try m.put("locator", r.locator orelse .null);
        o.* = m.value();
    }
    return cbor.encode(a, .{ .array = out });
}

pub const Imports = struct {
    host: *const Host,
    alloc: std.mem.Allocator,
    held: []const u8 = "",
    last_error: []const u8 = "",
    fatal: ?wasi.Fatal = null,

    pub fn failWith(imp: *Imports, msg: []const u8) Err {
        imp.last_error = msg;
        return error.Failed;
    }
    pub fn failFmt(imp: *Imports, comptime f: []const u8, args: anytype) Err {
        imp.last_error = std.fmt.allocPrint(imp.alloc, f, args) catch "out of memory";
        return error.Failed;
    }
    pub fn fatalWith(imp: *Imports, kind: @TypeOf(@as(wasi.Fatal, undefined).kind), msg: []const u8) Err {
        imp.fatal = .{ .kind = kind, .message = msg };
        return error.Fatal;
    }

    fn cidAt(imp: *Imports, p: *wasi.Process, ptr: i64, n: i64) Err![]const u8 {
        const b = p.slice(ptr, n) catch return error.OutOfMemory;
        _ = cidm.parts(b) catch return imp.failWith(cidDecodeMessage(b));
        return b;
    }

    fn strAt(imp: *Imports, p: *wasi.Process, ptr: i64, n: i64) Err![]const u8 {
        const b = p.slice(ptr, n) catch return error.OutOfMemory;
        return cbor.utf8Fix(imp.alloc, b) catch error.OutOfMemory;
    }

    /// Write r to (out, cap) if it fits; hold it either way; its length.
    fn out(imp: *Imports, p: *wasi.Process, r: []const u8, ptr: i64, cap: i64) Err!i64 {
        imp.held = r;
        if (@as(i64, @intCast(r.len)) <= cap) {
            p.set(ptr, r) catch return imp.failWith("offset is out of bounds");
        }
        return @intCast(r.len);
    }

    /// The dispatch for the program half of the skein namespace.
    pub fn call(imp: *Imports, p: *wasi.Process, f: wasi.Fn, a: []const i64) wasi.Stop!i64 {
        const r = imp.dispatch(p, f, a) catch |err| switch (err) {
            error.Failed => return -1,
            error.Fatal => {
                p.svc.state.fatal = imp.fatal;
                return error.Fatal;
            },
            error.OutOfMemory => return error.OutOfMemory,
            error.RangeError => return p.fail("offset is out of bounds"),
        };
        return r;
    }

    fn dispatch(imp: *Imports, p: *wasi.Process, f: wasi.Fn, a: []const i64) (Err || error{RangeError})!i64 {
        const h = imp.host;
        switch (f) {
            .input => return imp.out(p, h.input(imp), a[0], a[1]),
            .get => return imp.out(p, try h.get(imp, try imp.cidAt(p, a[0], a[1])), a[2], a[3]),
            .put => return imp.out(p, try h.put(imp, p.slice(a[0], a[1]) catch return error.OutOfMemory), a[2], a[3]),
            .putblock => {
                try h.putBlock(imp, try imp.cidAt(p, a[0], a[1]), p.slice(a[2], a[3]) catch return error.OutOfMemory);
                return 0;
            },
            .keep => {
                try h.keep(imp, try imp.cidAt(p, a[0], a[1]));
                return 0;
            },
            .launch => return imp.out(p, try h.launch(imp, try imp.cidAt(p, a[0], a[1]), try imp.cidAt(p, a[2], a[3])), a[4], a[5]),
            .@"await" => {
                try h.awaitOn(imp, try imp.alloc.dupe(u8, p.slice(a[0], a[1]) catch return error.OutOfMemory));
                return 0;
            },
            .head => return imp.out(p, (try h.head(imp, try imp.strAt(p, a[0], a[1]))) orelse "", a[2], a[3]),
            .advance => {
                const name = try imp.strAt(p, a[0], a[1]);
                try h.advance(imp, name, try imp.cidAt(p, a[2], a[3]));
                return 0;
            },
            .wallet => return imp.out(p, try h.wallet(imp, p.slice(a[0], a[1]) catch return error.OutOfMemory), a[2], a[3]),
            .chain => return imp.out(p, try h.chain(imp, p.slice(a[0], a[1]) catch return error.OutOfMemory), a[2], a[3]),
            .facts => return imp.out(p, try h.facts(imp, p.slice(a[0], a[1]) catch return error.OutOfMemory), a[2], a[3]),
            .emit => return imp.out(p, try h.emit(imp, p.slice(a[0], a[1]) catch return error.OutOfMemory), a[2], a[3]),
            .call => {
                const prog = try imp.alloc.dupe(u8, try imp.cidAt(p, a[0], a[1]));
                const func = try imp.strAt(p, a[2], a[3]);
                const arg = try imp.alloc.dupe(u8, p.slice(a[4], a[5]) catch return error.OutOfMemory);
                return imp.out(p, try h.call(imp, prog, func, arg), a[6], a[7]);
            },
            .callAs => {
                const prog = try imp.alloc.dupe(u8, try imp.cidAt(p, a[0], a[1]));
                const func = try imp.strAt(p, a[2], a[3]);
                const name = try imp.alloc.dupe(u8, p.slice(a[4], a[5]) catch return error.OutOfMemory);
                const arg = try imp.alloc.dupe(u8, p.slice(a[6], a[7]) catch return error.OutOfMemory);
                return imp.out(p, try h.callAs(imp, prog, func, name, arg), a[8], a[9]);
            },
            .edges => {
                const to = try imp.alloc.dupe(u8, try imp.cidAt(p, a[0], a[1]));
                const rel: ?[]const u8 = if (a[3] > 0) try imp.strAt(p, a[2], a[3]) else null;
                return imp.out(p, try h.edges(imp, to, rel), a[4], a[5]);
            },
            .events => return imp.out(p, try h.events(imp, try imp.alloc.dupe(u8, p.slice(a[0], a[1]) catch return error.OutOfMemory)), a[2], a[3]),
            .on => {
                const name = try imp.strAt(p, a[0], a[1]);
                try h.on(imp, name, try imp.strAt(p, a[2], a[3]));
                return 0;
            },
            .off => {
                const name = try imp.strAt(p, a[0], a[1]);
                try h.off(imp, name, try imp.strAt(p, a[2], a[3]));
                return 0;
            },
            .take => {
                if (@as(i64, @intCast(imp.held.len)) > a[1]) return imp.failWith("take: buffer too small");
                p.set(a[0], imp.held) catch return imp.failWith("offset is out of bounds");
                return @intCast(imp.held.len);
            },
            .@"error" => {
                const b = imp.last_error;
                const cap: usize = @intCast(@max(0, a[1]));
                p.set(a[0], b[0..@min(cap, b.len)]) catch return error.RangeError;
                return @intCast(b.len);
            },
            else => return 52,
        }
    }
};

/// A CID argument as the preview1 imports check it (component.zig: the same
/// check and message for the WIT interface).
pub fn checkCid(imp: *Imports, b: []const u8) Err![]const u8 {
    _ = cidm.parts(b) catch return imp.failWith(cidDecodeMessage(b));
    return b;
}

/// multiformats' CID.decode messages, for the cases a program can reach.
fn cidDecodeMessage(b: []const u8) []const u8 {
    if (b.len == 0) return "Unexpected end of data";
    return "Invalid CID";
}

pub const StepOutput = struct { exit_code: i32, stdout: []u8, stderr: []u8 };

pub const RunError = error{ Fatal, OutOfMemory };

/// A step's stdout (and stderr) bound. A step's stdout is its answer, and the
/// front door's carries what it admits: a message's body, and its mail record
/// with the BRC-104 session proof, whose signed payload is the request again
/// (#72: an app's 1 MiB `objects` bundle is ~2 MiB of answer; #83: the shell app's install sends
/// a module whole — coreutils, python's stdlib, ~10 MB each — so ~21 MB of answer). 64 MiB.
pub const STEP_OUTPUT_LIMIT: usize = 64 << 20;

/// One step: a plain WASI command with the skein imports, over an empty tree,
/// stdin null, stdout/stderr captured (STEP_OUTPUT_LIMIT each), the thread's clock and random.
pub fn runProgram(alloc: std.mem.Allocator, r: *runner.Runner, mod: *runner.Compiled, name: []const u8, host: *const Host, svc: *wasi.Services) RunError!StepOutput {
    return runProgramLimit(alloc, r, mod, name, host, svc, STEP_OUTPUT_LIMIT);
}

/// runProgram with stdout/stderr captured up to `limit` bytes each (an in-VM call's result is its stdout, #40).
pub fn runProgramLimit(alloc: std.mem.Allocator, r: *runner.Runner, mod: *runner.Compiled, name: []const u8, host: *const Host, svc: *wasi.Services, limit: usize) RunError!StepOutput {
    const empty = (tree.hashTree(alloc, &.{}) catch return error.OutOfMemory).cid;
    const v = vfsm.Vfs.init(alloc, null, empty) catch return error.OutOfMemory;
    const stdout = try wasi.Pipe.init(alloc, limit, "");
    const stderr = try wasi.Pipe.init(alloc, limit, "");
    const stdio = [3]*wasi.Desc{ try wasi.nullDesc(alloc, v), try wasi.pipeDesc(alloc, v, stdout, true), try wasi.pipeDesc(alloc, v, stderr, true) };
    var imp = Imports{ .host = host, .alloc = alloc };
    const args = try alloc.alloc([]const u8, 1);
    args[0] = name;
    const code = r.runModule(alloc, mod, v, args, &.{}, stdio, svc, &imp) catch |err| switch (err) {
        error.Park => unreachable, // no sleep service for programs
        error.Fatal => return error.Fatal,
        error.OutOfMemory => return error.OutOfMemory,
    };
    return .{ .exit_code = code, .stdout = try stdout.drain(alloc), .stderr = try stderr.drain(alloc) };
}

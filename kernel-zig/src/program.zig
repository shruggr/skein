// The `skein` import namespace for handler programs and running one step of a
// program.
//
// ABI: pointers and lengths are i32, CIDs binary. An import returning bytes
// is f(…, out, cap) → n: n >= 0 is the full length, written only if n <= cap;
// the result is held for take(out, cap). n < 0 is an error; error(out, cap)
// returns its message.
//
//   state(rec, len, out, cap) → n  (runtime stage B; was `emit`) a fact: dag-cbor {event: <a name
//                                  under the app's>, …fields}. Its content — the map without
//                                  `event` — is stored under its own hash; listed in the step
//                                  record (`stated`, {name, value: <its link>}), it lands with the
//                                  step's write when the step ends without error. → the content's
//                                  ID (its CID). A message to a key: refused (skein next). A step
//                                  and its in-VM callees only
//   stateId(name, len, id, len) → 0   (runtime stage B, objects) the fact `name` (under the app's
//                                  name) whose content is the one `id` names: listed {name, value:
//                                  id}, nothing put. The ID must have been handed into this step —
//                                  its thread's opening arrival (`id` of a request or a firing), a
//                                  `facts` row's `id`, what the step stated, the ids a typed arrival's
//                                  type resolved — or be a ZERO HASH (its digest all zero: nothing is
//                                  there; isZeroId), else -1. A step and its in-VM callees only
//   stateTyped(name, len, type, len, bytes, len, out, cap) → n   (request types by hash) a TYPED
//                                  fact: `bytes` mapped by the type module `type` (its binary CID;
//                                  types.zig) — map, each block's hash, hydrate, else -1 (the
//                                  type's refusal or fault named) — its
//                                  blocks put, the stored form put and listed under `name` (as
//                                  `state`'s), the IDs the object resolved handed to the step, the
//                                  type recorded in the step's kernel part (`types: [{i, type}]`). A
//                                  read of the fact hands the type's object. → the stored form's ID.
//                                  A step and its in-VM callees only
//   srv(service, len, path, len, rec, len) → 0   a service request (plan-host-events.md section 9):
//                                  the kernel states `kernel/srv/<service>/<path>` under its own
//                                  name, its content {from: <the calling app>, request: <rec,
//                                  dag-cbor>}, listed on the step's update as
//                                  a stated fact is. No permission check, no answer, no thread.
//                                  The service is one name segment; the path is not empty. A step
//                                  and its in-VM callees only; a check, a read or a kernel call: -1
//   launch(class, len, value, len, out, cap) → n   a thread of `class` (a class of the launching
//                                  program's app: "<class>" or "<role>.<class>") on `value`
//                                  (dag-cbor), kicked off when the step ends (the launcher does not
//                                  wait; it names the thread in its step's wait) → its origin (a
//                                  thread id). There is no `await`: a step's wait is its output
//                                  (scheduler.zig)
//   call(ref, len, arg, len, out, cap) → n   an in-VM call (#40): the function `ref` ("<app>.<fn>"
//                                  or "<app>.<role>.<fn>", resolved as a route's handler is) run
//                                  with input kind "call", its stdout the result
//   callAs(ref, len, name, len, arg, len, out, cap) → n   the same call stating `name` (call
//                                  permissions: the grants' `calls`)
//   facts(q, len, out, cap) → n    (runtime stage B; was `events`) the fact index (index.zig
//                                  `events`): dag-cbor {name: <a name> | prefix: <a name prefix>,
//                                  after?: {tick, i}, limit?, latest?: bool} →
//                                  dag-cbor [{name, version: {tick, i}, record, id}] (`record`
//                                  the content, `id` its ID; `record` null when the content is no
//                                  dag-cbor record — a file tree: its ID only) newest last (by
//                                  the instance's step number `tick`, then `i`): the facts stated under
//                                  that name (or every name the prefix starts), strictly after
//                                  `after`, the last per name with `latest`, the first `limit`. A
//                                  read: a pure function of the instance's facts up to this step, plus the facts
//                                  this step stated so far — its in-VM callees' too — at the versions
//                                  its step record will give them: exactly what the index answers once
//                                  the step is written. With `source: "chain"` (a check's or a read's):
//                                  the chain area's rows [{name, version, cid, record}] (`record`
//                                  null alike)
//   read(path, len, out, cap) → n  (runtime stage B) a file's bytes by path: the first part names a
//                                  head (the longest head name that is the path's first two
//                                  segments, else its first), the rest a path in the head's tree (an
//                                  app's install `<app>/app` through its record's `tree`). A step sees
//                                  its own writes. No file: the error "not found: <path>"
//   list(path, len, out, cap) → n  a directory's entries the same way: dag-cbor [{name, kind: "file" |
//                                  "dir", size}] (size: a file's length; 0 for a directory)
//   write(path, len, data, len) → 0   a file at "<the calling app>/<head>/<file path…>": the head
//                                  `<app>/<head>` (never `<app>/app`; `grants` a reserved name)
//                                  moves to a tree with the file, the folders made: the kernel states
//                                  `kernel/head/<app>/<head>` → the tree (heads.zig); it lands with the
//                                  step's write, or not at all. A step and its in-VM callees only
//   remove(path, len) → 0          the file at such a path goes (none there: an error)
//   on(name, len, fn, fn_len) → 0  (0.5.2) subscribe: the class `fn` ("<role>.<class>", or
//                                  "<class>" for an app with one program) of the calling app is
//                                  started on each fact named `name` exactly that lands after this
//                                  step; kept when the step ends without error (on.zig)
//   off(name, len, fn, fn_len) → 0 (0.5.3) the calling app's one subscription of `fn` to
//                                  `name` ends (the same two arguments as `on`; its others to
//                                  `name` stay), when the step ends without error
//   submit(input, len, out, cap) → n (plan-ka-chain 8; X5) a SUBMISSION handed to the chain through
//                                  its one host function, dag-cbor {beef: <the BEEF object>} |
//                                  {proof: {txid, bump: <the BUMP type's object>}} | {header:
//                                  bytes(80)}: dag-cbor {pass: <a BEEF's {txid}, a proof's {txid,
//                                  height}, a header's {height}; txid internal order>} or {refused:
//                                  {status, code, reason}} (the chain's word). What the chain would
//                                  record rides the write of the step (a check's: the admitting
//                                  step's), all or nothing. A BEEF a check passes is followed by the
//                                  admitting step: `<app>/tx/<txid hex>` under the calling app, the
//                                  request's body typed with the row's type (a row naming no type:
//                                  500 ERR_CHECK); a step's submit states nothing. Any number per
//                                  step. The calling app holds the kernel service `chain`. A step, a
//                                  check and their in-VM callees; a read row or a kernel call: -1 (it
//                                  writes nothing)
//   context(out, cap) → n          (plan-ka-step-context) the running program's context, dag-cbor:
//                                  in a step {thread: <the thread's ID, a link>, class, method,
//                                  arrival, fields?, self: {handle, identity}} — the routing, the
//                                  input and the variables as handed, the thread and the instance;
//                                  in an in-VM call from a step {thread, self}; in a check or a read
//                                  (and their in-VM calls) {self}. No time: the clock gives it
//   request(rec, len, out, cap) → n   a request to a route of this instance, made by a step:
//                                  dag-cbor {method, path, query, headers: {name: text}, body} (the
//                                  path the route, no handle prefix; `body` the stored form on a
//                                  row that names a type, else bytes) → the ID of the request's own
//                                  thread, which the kernel opens when the step ends: its opening
//                                  {kind: "thread", program?, class?, arrival: {request: <the
//                                  stored record's hash>}, cause: {thread, step?, place}} (the
//                                  stored record {kind: "request", payload}, no signature part: no
//                                  sender). No check runs in the step: the thread's first step
//                                  admits it (`kernel.commit`: the row, its role with no sender,
//                                  the body read back by the row's type, the checks), its handler
//                                  runs next, and the step names it in its wait to have the
//                                  outcome — the handler's done value, or the answer that turned
//                                  it away. Every link in it must have been handed to this step (as
//                                  `stateId`'s), else -1. A step and its in-VM callees only
// No import opens a block by its hash (runtime stage B): `get`, `put`, `putblock`, `head`,
// `advance`, `emit` and `events` are gone. A module importing any of them still links (wasi.zig
// `bind`: an unknown name) and a call answers 52 — as for the earlier `chain`, `facts`-as-was,
// `edges`, `deadline` and `authfetch`.
const std = @import("std");
const cbor = @import("cbor");
const cidm = @import("cid");
const wasi = @import("wasi.zig");
const runner = @import("runner.zig");
const vfsm = @import("vfs.zig");
const tree = @import("tree.zig");
const storem = @import("store.zig");
const Value = cbor.Value;

/// Host answers. Failed: the message is in `imp.last_error` (set with imp.failWith).
/// Fatal: ends the run (out of fuel).
pub const Err = error{ Failed, Fatal, OutOfMemory };

pub const Host = struct {
    ctx: *anyopaque,
    input: *const fn (imp: *Imports) []const u8,
    /// `launch(class, value)`: a thread of a class of the launching program's app on `value`
    /// (dag-cbor) → its origin's CID (a thread id).
    launch: *const fn (imp: *Imports, class: []const u8, value: []const u8) Err![]const u8,
    /// `sign(frame)` (design 6: key work is a launched thread): a BRC-100 request frame → the
    /// identity of the signing thread the kernel opens for it when the step ends. No answer in the
    /// step: the launcher waits on the thread. Bound in a step and its in-VM callees only.
    sign: *const fn (imp: *Imports, frame: []const u8) Err![]const u8,
    /// State a fact: dag-cbor {event: <name>, …} → its content's ID (CID).
    state: *const fn (imp: *Imports, message: []const u8) Err![]const u8,
    /// Runtime stage B (objects): state the fact `name` whose content `id` names (an ID handed into
    /// the step): listed, nothing put.
    stateId: *const fn (imp: *Imports, name: []const u8, id: []const u8) Err!void,
    /// Request types by hash: state the typed fact `name` — `bytes` mapped by the type module
    /// `type` (its binary CID) → the stored form's ID.
    stateTyped: *const fn (imp: *Imports, name: []const u8, type: []const u8, bytes: []const u8) Err![]const u8,
    /// A service request (plan-host-events.md section 9): the kernel states `kernel/srv/<service>/<path>`
    /// {from: <the calling app>, request: <the record, dag-cbor>}. No answer. Bound in a step and its
    /// in-VM callees only.
    srv: *const fn (imp: *Imports, service: []const u8, path: []const u8, record: []const u8) Err!void,
    /// A BEEF object handed to the chain (plan-ka-chain 8): its dag-cbor → dag-cbor {pass} | {refused}.
    submit: *const fn (imp: *Imports, object: []const u8) Err![]const u8,
    /// An in-VM call (#40): run the function `ref` ("<app>.<fn>" or "<app>.<role>.<fn>") — its
    /// program's entry with `input()` = {kind: "call", fn, arg, …} — and return what it wrote to
    /// stdout. From a step it is part of the step (its facts and file writes are the step's); from a
    /// kernel call (a check, a read) it writes nothing.
    call: *const fn (imp: *Imports, ref: []const u8, arg: []const u8) Err![]const u8,
    /// A NAMED in-VM call (call permissions): the same call, stating `name`. The kernel runs it only
    /// when the calling app is approved to call the callee's app under that exact name (the grants
    /// head's `calls`, grants.zig), and hands the callee the name as `as` in its input; otherwise the
    /// call fails (an error to the caller; the callee does not run).
    callAs: *const fn (imp: *Imports, ref: []const u8, name: []const u8, arg: []const u8) Err![]const u8,
    /// The fact index read: dag-cbor query → dag-cbor rows (eventsReadWith).
    facts: *const fn (imp: *Imports, query: []const u8) Err![]const u8,
    /// Runtime stage B: a file's bytes by path (the first part a head's name).
    read: *const fn (imp: *Imports, path: []const u8) Err![]const u8,
    /// A directory's entries by path: dag-cbor [{name, kind, size}].
    list: *const fn (imp: *Imports, path: []const u8) Err![]const u8,
    /// A file written at "<app>/<head>/<path…>", landing with the step.
    write: *const fn (imp: *Imports, path: []const u8, bytes: []const u8) Err!void,
    /// The file at such a path removed, landing with the step.
    remove: *const fn (imp: *Imports, path: []const u8) Err!void,
    /// 0.5.2: subscribe a function of the calling app to a fact's name (on.zig).
    on: *const fn (imp: *Imports, name: []const u8, func: []const u8) Err!void,
    /// 0.5.3: end the calling app's one subscription of a function to a name (on.zig).
    off: *const fn (imp: *Imports, name: []const u8, func: []const u8) Err!void,
    /// `context()` (plan-ka-step-context): the running program's context, dag-cbor — in a step
    /// {thread, class, method, arrival, fields?, self: {handle, identity}}; in an in-VM call made
    /// from a step {thread, self}; in a check or a read (and their calls) {self}. No time: the clock
    /// gives it.
    context: *const fn (imp: *Imports) Err![]const u8,
    /// `request(rec)`: a request to a route of this instance, made by a step (dag-cbor {method,
    /// path, query, headers, body}) → its own thread's ID; the thread admits it as its first step.
    /// Bound in a step and its in-VM callees only.
    request: *const fn (imp: *Imports, rec: []const u8) Err![]const u8,
};

pub const EVENTS_WANT = "facts: want {name: <a name> | prefix: <a name prefix>, after?: {tick, i}, limit?: <n > 0>, latest?: bool, source?: \"chain\"} (with the source, after: <a version: bytes>)";

pub const EventsQueryOf = union(enum) { ok: storem.EventsQuery, bad: []const u8 };

/// The read's query (0.5.0) from its dag-cbor, or why it is not one.
pub fn eventsQueryOf(a: std.mem.Allocator, bytes: []const u8) !EventsQueryOf {
    const q = cbor.decode(a, bytes) catch return .{ .bad = "facts: the query is not dag-cbor" };
    if (q != .map) return .{ .bad = EVENTS_WANT };
    const name = Value.str(q.get("name"));
    const prefix = Value.str(q.get("prefix"));
    if ((name == null) == (prefix == null)) return .{ .bad = EVENTS_WANT };
    var out = storem.EventsQuery{ .name = name orelse prefix.?, .prefix = prefix != null };
    // The chain slice: `source` is the chain area, `chain`, and nothing else (no instance reads
    // another: a handle is no source); its `after` is a version.
    if (q.get("source")) |x| if (x != .null) {
        const src = Value.str(x) orelse return .{ .bad = EVENTS_WANT };
        if (!std.mem.eql(u8, src, storem.CHAIN_SOURCE)) return .{ .bad = EVENTS_WANT };
        out.source = src;
    };
    if (out.source != null) if (q.get("after")) |x| if (x != .null) {
        out.after_version = Value.bytesOf(x) orelse return .{ .bad = EVENTS_WANT };
        if (out.after_version.?.len == 0) return .{ .bad = EVENTS_WANT };
    };
    if (out.source == null) if (q.get("after")) |x| if (x != .null) {
        if (x != .map) return .{ .bad = EVENTS_WANT };
        const tick = Value.intOf(x.get("tick")) orelse return .{ .bad = EVENTS_WANT };
        const i = Value.intOf(x.get("i")) orelse return .{ .bad = EVENTS_WANT };
        out.after = .{ .tick = @intCast(std.math.clamp(tick, std.math.minInt(i64), std.math.maxInt(i64))), .i = @intCast(std.math.clamp(i, std.math.minInt(i64), std.math.maxInt(i64))) };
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

/// 0.8.0: a fact the running step stated, not yet in the index: its name, its position in the step
/// (`i`: its index in the step's `stated` + 1; 0 is the step's own statement), its content's CID.
pub const PendingFact = struct { name: []const u8, i: i64, record: []const u8 };

/// 0.8.0: the facts the running step stated so far, at the places its step will give them — no tick
/// yet (the store gives it when it settles the step: storem.Version.this_step, handed as {i}), their
/// `i` — each listed once (one per CID, in `i` order); `by_name`: name → indices into `facts`, in `i`
/// order.
pub const Pending = struct {
    facts: []const PendingFact,
    by_name: ?*const std.StringHashMap(std.ArrayListUnmanaged(u32)) = null,
};

/// Stage S4: what a running step stated so far — an app step's (`state`, `stateId`, `srv`, its
/// in-VM callees' included: one list) and a kernel step's (a grant, the claim, a signing thread's
/// request) alike, in order — each {name, its position in the step (index + 1), its content's CID}:
/// its record's `stated` when it ends without error, and what the step's own reads see beside the
/// index (`pending`, eventsRows). `by_name`: name → indices into `facts`, in order.
pub const Said = struct {
    a: std.mem.Allocator,
    facts: std.array_list.Managed(PendingFact),
    by_name: std.StringHashMap(std.ArrayListUnmanaged(u32)),

    pub fn init(a: std.mem.Allocator) Said {
        return .{ .a = a, .facts = .init(a), .by_name = .init(a) };
    }

    /// List the content `c` under `name`: again whenever the name's latest statement in this step is
    /// another content — "a later fact of the same name replaces the earlier one", so a step stating
    /// A, B, A under one name ends with A — and not again while it is the name's latest (A, A lists
    /// once). Each name its own: one content under two names is listed under both. `c`.
    pub fn list(s: *Said, name: []const u8, c: []const u8) error{OutOfMemory}![]const u8 {
        const g = try s.by_name.getOrPut(name);
        if (!g.found_existing) g.value_ptr.* = .empty;
        const ixs = g.value_ptr.items;
        if (ixs.len > 0 and std.mem.eql(u8, s.facts.items[ixs[ixs.len - 1]].record, c)) return c;
        const k: u32 = @intCast(s.facts.items.len);
        try s.facts.append(.{ .name = name, .i = k + 1, .record = c });
        try g.value_ptr.append(s.a, k);
        return c;
    }

    /// The statements so far as the step's reads see them: this step's, after every settled one.
    pub fn pending(s: *const Said) Pending {
        return .{ .facts = s.facts.items, .by_name = &s.by_name };
    }
};


/// 0.8.0: the event index read as it will stand once the running step's update is written: the
/// index's rows and the step's own pending facts, one ordering (the version), `after`, `latest`
/// (the last per name by version) and `limit` (the first, after the merge) applied to both alike.
/// No pending fact matching: exactly the index's answer.
/// The record the latest statement of `name` links (its content's CID; the step's own statements
/// first: `pending`), or null: none.
pub fn latestRecord(a: std.mem.Allocator, s: storem.Store, name: []const u8, pending: ?Pending) !?[]const u8 {
    const rows = try eventsRows(a, s, .{ .name = name, .latest = true }, pending);
    if (rows.len == 0) return null;
    return rows[rows.len - 1].record;
}

pub fn eventsRows(a: std.mem.Allocator, s: storem.Store, q: storem.EventsQuery, pending: ?Pending) ![]storem.EventRow {
    const pd = pending orelse return s.events(a, q);
    // The step's own facts the query takes, in `i` order (so in version order: this step's).
    var mine = std.array_list.Managed(storem.EventRow).init(a);
    const take = struct {
        fn f(out: *std.array_list.Managed(storem.EventRow), _: Pending, qq: storem.EventsQuery, x: PendingFact) !void {
            const version = storem.Version{ .tick = storem.Version.this_step, .i = x.i };
            if (qq.after) |af| if (version.order(af) != .gt) return;
            try out.append(.{ .name = @constCast(x.name), .version = version, .record = @constCast(x.record) });
        }
    }.f;
    if (pd.by_name) |by| {
        // By name: one lookup (a name) or each name the prefix starts; with `latest` only a name's
        // last (the greatest version of the name's own: if it is not after `after`, none is).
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
            // The map's order is not the version's: by `i`.
            std.mem.sort(storem.EventRow, mine.items, {}, struct {
                fn lt(_: void, x: storem.EventRow, y: storem.EventRow) bool {
                    return x.version.i < y.version.i;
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
    // Both lists are in version order; merge them.
    var ci: usize = 0;
    var pi: usize = 0;
    while (ci < committed.len or pi < mine.items.len) {
        if (pi >= mine.items.len or (ci < committed.len and committed[ci].version.order(mine.items[pi].version) == .lt)) {
            all.appendAssumeCapacity(committed[ci]);
            ci += 1;
        } else {
            all.appendAssumeCapacity(mine.items[pi]);
            pi += 1;
        }
    }
    var rows = all.items;
    if (q.latest) {
        // The last per name: walk from the newest, keep each name's first, then back in version order.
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

/// The answer of `facts` (and the host's `events` op): the index's rows for the query, each with
/// its content, as dag-cbor [{name, version: {tick, i}, record, id}] (runtime stage B: `record`
/// the content as stored, `id` its ID — the link the index holds; objects, R3); 0.8.0: in a step,
/// with the step's own facts so far (`pending`, eventsRows).
pub fn eventsReadWith(a: std.mem.Allocator, s: storem.Store, q: storem.EventsQuery, pending: ?Pending) ![]u8 {
    return cbor.encode(a, try eventsValueWith(a, s, q, pending));
}

/// WP-K4: the answer as a value (the host's `events` op: no step, nothing pending).
pub fn eventsValue(a: std.mem.Allocator, s: storem.Store, q: storem.EventsQuery) !Value {
    return eventsValueWith(a, s, q, null);
}

/// The chain slice (the one read): the chain area's rows as dag-cbor [{name, version: bytes, cid,
/// record}], in key order (name, then version); `record` null for a zero hash (X7) or a value that is
/// not a dag-cbor record. error.UnknownSource: the host serves no chain.
pub fn sourceValue(a: std.mem.Allocator, s: storem.Store, q: storem.EventsQuery) !Value {
    return sourceRowsValue(a, (try s.sourceEvents(a, q)) orelse return error.UnknownSource);
}

/// Whether a fact's content ID names one of our records (dag-cbor), by its codec. A content that is
/// not (a file tree, git's own format: a head the kernel states, `kernel/head/<name>`) is handed by
/// its ID with `record` null — as a firing of it is (scheduler.zig openingArrival).
pub fn isRecordId(id: []const u8) bool {
    return cidm.codecOf(id) == cidm.DAG_CBOR;
}

/// A ZERO HASH (plan-ka-chain-rework X7): an ID whose multihash digest is all zero — "nothing is
/// there". No block is behind it: a fact naming it reads with `record` null, and `stateId` takes it
/// without its having been handed.
pub fn isZeroId(id: []const u8) bool {
    const p = cidm.parts(id) catch return false;
    return p.digest.len > 0 and std.mem.allEqual(u8, p.digest, 0);
}

/// The chain area's rows as that answer's value.
pub fn sourceRowsValue(a: std.mem.Allocator, rows: []const storem.SourceRow) !Value {
    const out = try a.alloc(Value, rows.len);
    for (rows, out) |r, *o| {
        var m = cbor.MapBuilder.init(a);
        try m.put("name", cbor.string(r.name));
        try m.put("version", .{ .bytes = r.version });
        try m.put("cid", .{ .cid = r.cid });
        try m.put("record", if (isRecordId(r.cid) and !isZeroId(r.cid)) (cbor.decode(a, r.record) catch return error.BadSource) else .null);
        o.* = m.value();
    }
    return .{ .array = out };
}

pub fn eventsValueWith(a: std.mem.Allocator, s: storem.Store, q: storem.EventsQuery, pending: ?Pending) !Value {
    if (q.source != null) return sourceValue(a, s, q);
    const rows = try eventsRows(a, s, q, pending);
    const out = try a.alloc(Value, rows.len);
    for (rows, out) |r, *o| {
        var m = cbor.MapBuilder.init(a);
        try m.put("name", cbor.string(r.name));
        try m.put("version", try storem.versionValue(a, r.version));
        if (isZeroId(r.record)) {
            try m.put("record", .null);
        } else {
            const b = (try s.bytes(a, r.record)) orelse return error.NotFound;
            try m.put("record", if (isRecordId(r.record)) try cbor.decode(a, b) else .null);
        }
        try m.put("id", .{ .cid = r.record });
        o.* = m.value();
    }
    return .{ .array = out };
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
    pub fn call(imp: *Imports, p: *wasi.Process, f: wasi.Fn, a: []const i64) (wasi.Stop || error{Exit})!i64 {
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
            .context => return imp.out(p, try h.context(imp), a[0], a[1]),
            .launch => {
                const class = try imp.alloc.dupe(u8, try imp.strAt(p, a[0], a[1]));
                return imp.out(p, try h.launch(imp, class, try imp.alloc.dupe(u8, p.slice(a[2], a[3]) catch return error.OutOfMemory)), a[4], a[5]);
            },
            .sign => return imp.out(p, try h.sign(imp, p.slice(a[0], a[1]) catch return error.OutOfMemory), a[2], a[3]),
            .state => return imp.out(p, try h.state(imp, p.slice(a[0], a[1]) catch return error.OutOfMemory), a[2], a[3]),
            .stateId => {
                const name = try imp.alloc.dupe(u8, try imp.strAt(p, a[0], a[1]));
                try h.stateId(imp, name, try imp.alloc.dupe(u8, p.slice(a[2], a[3]) catch return error.OutOfMemory));
                return 0;
            },
            .stateTyped => {
                const name = try imp.alloc.dupe(u8, try imp.strAt(p, a[0], a[1]));
                const ty = try imp.alloc.dupe(u8, p.slice(a[2], a[3]) catch return error.OutOfMemory);
                const bytes = try imp.alloc.dupe(u8, p.slice(a[4], a[5]) catch return error.OutOfMemory);
                return imp.out(p, try h.stateTyped(imp, name, ty, bytes), a[6], a[7]);
            },
            .submit => return imp.out(p, try h.submit(imp, try imp.alloc.dupe(u8, p.slice(a[0], a[1]) catch return error.OutOfMemory)), a[2], a[3]),
            .request => return imp.out(p, try h.request(imp, try imp.alloc.dupe(u8, p.slice(a[0], a[1]) catch return error.OutOfMemory)), a[2], a[3]),
            .srv => {
                const service = try imp.alloc.dupe(u8, try imp.strAt(p, a[0], a[1]));
                const path = try imp.alloc.dupe(u8, try imp.strAt(p, a[2], a[3]));
                try h.srv(imp, service, path, try imp.alloc.dupe(u8, p.slice(a[4], a[5]) catch return error.OutOfMemory));
                return 0;
            },
            .call => {
                const ref = try imp.alloc.dupe(u8, try imp.strAt(p, a[0], a[1]));
                const arg = try imp.alloc.dupe(u8, p.slice(a[2], a[3]) catch return error.OutOfMemory);
                return imp.out(p, try h.call(imp, ref, arg), a[4], a[5]);
            },
            .callAs => {
                const ref = try imp.alloc.dupe(u8, try imp.strAt(p, a[0], a[1]));
                const name = try imp.alloc.dupe(u8, p.slice(a[2], a[3]) catch return error.OutOfMemory);
                const arg = try imp.alloc.dupe(u8, p.slice(a[4], a[5]) catch return error.OutOfMemory);
                return imp.out(p, try h.callAs(imp, ref, name, arg), a[6], a[7]);
            },
            .facts => return imp.out(p, try h.facts(imp, try imp.alloc.dupe(u8, p.slice(a[0], a[1]) catch return error.OutOfMemory)), a[2], a[3]),
            .read => return imp.out(p, try h.read(imp, try imp.alloc.dupe(u8, try imp.strAt(p, a[0], a[1]))), a[2], a[3]),
            .list => return imp.out(p, try h.list(imp, try imp.alloc.dupe(u8, try imp.strAt(p, a[0], a[1]))), a[2], a[3]),
            .write => {
                const path = try imp.alloc.dupe(u8, try imp.strAt(p, a[0], a[1]));
                try h.write(imp, path, try imp.alloc.dupe(u8, p.slice(a[2], a[3]) catch return error.OutOfMemory));
                return 0;
            },
            .remove => {
                try h.remove(imp, try imp.alloc.dupe(u8, try imp.strAt(p, a[0], a[1])));
                return 0;
            },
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

pub const StepOutput = struct { exit_code: i32, stdout: []u8, stderr: []u8 };

pub const RunError = error{ Fatal, OutOfMemory };

/// A step's stdout (and stderr) bound: 64 MiB.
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

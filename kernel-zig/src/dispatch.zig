// The route table (#77, #143): one of the kernel's tables, the one
// that routes. A row says what an arrival may be, who may send it, what checks it before anything
// is written, and which function handles it. One layer of matching, no transport:
//
//   row {kind: "request" | "event" | "read",
//        path: text,                 request and read rows: matched against a request's payload
//                                    path — the exact path first, then the longest prefix
//        name: text,                 event rows: matched against the event's name exactly
//        prefix?: true,              request and read rows: `path` is a prefix
//        role: text,                 request and read rows (required: nothing is open by omission):
//                                    "anyone" (no proven sender required; a request row naming it
//                                    names at least one check, or a kernel operation, which checks
//                                    the request itself), "user" (any proven sender), "root",
//                                    or "<app>.<role>". An event row names none (an event has no
//                                    principal)
//        door?: "kernel.brc104" | "kernel.signed" | "<app>.<fn>",
//                                    request and read rows: the DOOR the kernel runs on the request
//                                    after the row is found — it proves who signed it, if anyone, and
//                                    builds the request the row goes on with (scheduler.zig openDoor;
//                                    door.zig). None: `kernel.signed`, the default (the request whole;
//                                    a signature part, when there is one, verified). An app's door is
//                                    a function of its program, run as a check is. An event row names
//                                    none
//        type?: "<CID text>",        request rows: the type the request's body is mapped by
//        checks?: ["<app>.<fn>" …],  request and event rows: run in order before anything is written
//        handler: "<app>.<fn>" | "kernel.<op>",
//                                    the function the admitted thread's step runs (an app's: "<app>.<role>.<fn>"
//                                    or "<app>.<fn>" for an app with one program, as `on` names one),
//                                    or a kernel operation (request rows only: objects, head, route,
//                                    grant, fuel — role "root" — or claim — role "user" — or session
//                                    — BRC-103's handshake, role "anyone"). Every row names one
//        …}                          a handler's own settings, carried to it as `row`
//
// (The chain slice, 2026-12-05: `callback`, `answer` and `service` are no row fields any more — a
// submit is an ordinary row with a handler, and every event row is a ping route: scheduler.zig.)
//
// Design 2e: an admitted entry is the fact `kernel/request/<its row's key>` (log.zig requestFactName),
// stated by its commit step; the row's handler is its thread's next step (scheduler.zig commitStep).
//
// A row's key is (`path`, `prefix`) for request and read rows together — one path takes one row —
// and `name` for event rows. Stage S5: the table is facts a kernel step states, one name per key
// (log.zig routeFactName) — `kernel/route/path/<path, hex>`, `kernel/route/prefix/<path, hex>`,
// `kernel/route/event/<name, hex>` — its content the row itself (an entry's `door.row` links the
// same block), or `{removed: <the row removed>}`.
// A change is stated only when it changes the name's latest statement (`set`): an add of the row the
// name holds already, a remove of a name holding none, state nothing. The table is every statement under `kernel/route/`, in version order, folded by name
// (`current`): a row replaces its name's row in place, else comes last; a removal deletes it. The
// genesis's step states its `routes`; afterwards only the kernel's `route` operation states rows (and
// the claim removes its own row). No program import states under `kernel/`.
const std = @import("std");
const cbor = @import("cbor");
const json = @import("json.zig");
const heads = @import("heads.zig");
const grants = @import("grants.zig");
const logm = @import("log.zig");
const program = @import("program.zig");
const Store = @import("store.zig").Store;
const Value = cbor.Value;

pub const Kind = enum { request, event, read };

/// The kernel's operations a request row's handler may name (`kernel.<op>`).
/// `fuel` (kernel-app fuel stage): root declares the instance's fuel compiler (`kernel/fuel`).
/// `session`: BRC-103's handshake (role anyone): its step answers the client's initialRequest and
/// states the session (`kernel/session/<hex>`, log.zig).
pub const kernel_ops = [_][]const u8{ "objects", "head", "route", "grant", "claim", "fuel", "session" };

pub const Row = struct {
    kind: Kind,
    /// A request or read row's path, an event row's name.
    key: []const u8,
    prefix: bool,
    /// The role a request or read row names (null: an event row).
    role: ?[]const u8,
    /// The checks, in order, as stored (each a text value; an empty list when it names none).
    checks: []const Value,
    /// The handler as written: "<app>.<fn>" or "kernel.<op>" (every row names one).
    handler: []const u8,
    /// The kernel operation, when the handler is `kernel.<op>`.
    op: ?[]const u8,
    /// Request types by hash: the type a request row names, `type: "<CID text of its module>"`, as
    /// stored (null: none). Its body is mapped by that module at entry (scheduler.zig typedAdmit).
    type: ?Value = null,
    /// The door the row names, as written ("kernel.brc104", "kernel.signed", "<app>.<fn>"); null:
    /// none (the default, `kernel.signed`).
    door: ?[]const u8 = null,
    /// The row as stored (every field, the handler's settings included).
    value: Value,

    pub fn isRead(r: Row) bool {
        return r.kind == .read;
    }
};

/// The kernel app's doors a row may name (`kernel.<door>`, door.zig).
pub const kernel_doors = [_][]const u8{ "brc104", "signed" };

/// Whether `s` names a door: one of the kernel's (`kernel.brc104`, `kernel.signed`) or an app's
/// function ("<app>.<fn>").
pub fn isDoor(s: []const u8) bool {
    if (std.mem.startsWith(u8, s, "kernel.")) {
        for (kernel_doors) |x| if (std.mem.eql(u8, x, s["kernel.".len..])) return true;
        return false;
    }
    return fnRef(s) != null;
}

pub fn isKernelOp(op: []const u8) bool {
    for (kernel_ops) |x| if (std.mem.eql(u8, x, op)) return true;
    return false;
}

/// A function reference "<app>.<fn>": the app's name (no dot) and the rest (one more dot at most:
/// "<role>.<fn>"), or null.
pub const FnRef = struct { app: []const u8, func: []const u8 };

pub fn fnRef(s: []const u8) ?FnRef {
    const dot = std.mem.indexOfScalar(u8, s, '.') orelse return null;
    const app = s[0..dot];
    const rest = s[dot + 1 ..];
    if (!grants.isName(app) or rest.len == 0) return null;
    var it = std.mem.splitScalar(u8, rest, '.');
    var parts: usize = 0;
    while (it.next()) |p| {
        parts += 1;
        if (!isNamePart(p)) return null;
    }
    if (parts > 2) return null;
    return .{ .app = app, .func = rest };
}

fn isNamePart(s: []const u8) bool {
    if (s.len == 0) return false;
    for (s) |c| if (!(std.ascii.isAlphanumeric(c) or c == '_' or c == '-')) return false;
    return true;
}

/// Whether `s` names a role a row may name: anyone, user, root, or <app>.<role>.
pub fn isRowRole(s: []const u8) bool {
    return std.mem.eql(u8, s, grants.ANYONE) or std.mem.eql(u8, s, grants.USER) or grants.isGrantable(s);
}

/// A name or path: not empty, no space or NUL.
pub fn isBox(s: []const u8) bool {
    return s.len > 0 and !heads.hasSpaceOrNul(s);
}

/// Why `v` is not a row (JSON.stringify quoting), or null if it is one.
pub fn problem(a: std.mem.Allocator, v: Value) !?[]u8 {
    if (v != .map) return try a.dupe(u8, "a row is a map {kind, path | name, role, checks?, handler, …}");
    const ks = Value.str(v.get("kind")) orelse return try a.dupe(u8, "kind: want request, event or read");
    const kind = std.meta.stringToEnum(Kind, ks) orelse return try std.fmt.allocPrint(a, "kind {s}: want request, event or read", .{try json.quoted(a, ks)});
    for ([_][]const u8{ "transport", "address", "filters", "filter", "program", "fn", "sender", "app" }) |k| if (v.get(k) != null) return try std.fmt.allocPrint(a, "{s}: a row has none (skein next: rows by kind, a handler \"<app>.<fn>\", checks)", .{k});
    // The chain slice: no row hands its arrival on, and no row takes a service's arrivals.
    for ([_][]const u8{ "callback", "answer", "service" }) |k| if (v.get(k) != null) return try std.fmt.allocPrint(a, "{s}: a row has none (a submit is a row with a handler; every event row is a ping route)", .{k});
    // K-5 (design 2b): no recheck — a commit is one conditional write; what a recheck tested is a check.
    if (v.get("recheck") != null) return try a.dupe(u8, "recheck: a row has none (no recheck: the commit's conditions cover what the checks read; name the function among the checks)");
    if (kind == .event) {
        const name = Value.str(v.get("name")) orelse return try a.dupe(u8, "name: an event row names the event it takes");
        if (!isBox(name)) return try std.fmt.allocPrint(a, "name {s}: empty, or has a space or NUL", .{try json.quoted(a, name)});
        if (v.get("path") != null or v.get("prefix") != null) return try a.dupe(u8, "path, prefix: an event row is matched by its name");
        if (v.get("role") != null) return try a.dupe(u8, "role: an event row names none (an event has no principal)");
        if (v.get("door") != null) return try a.dupe(u8, "door: an event row names none (an event has no principal)");
    } else {
        const path = Value.str(v.get("path")) orelse return try a.dupe(u8, "path: a request or read row names the path it takes");
        if (!isBox(path)) return try std.fmt.allocPrint(a, "path {s}: empty, or has a space or NUL", .{try json.quoted(a, path)});
        if (v.get("name") != null) return try a.dupe(u8, "name: a request or read row is matched by its path");
        if (v.get("prefix")) |p| if (p != .bool and p != .null) return try a.dupe(u8, "prefix: true or absent");
        const role = Value.str(v.get("role")) orelse return try a.dupe(u8, "role: every request and read row names its role (anyone, user, root or <app>.<role>): nothing is open by omission");
        if (!isRowRole(role)) return try std.fmt.allocPrint(a, "role {s}: anyone, user, root or <app>.<role>", .{try json.quoted(a, role)});
        if (v.get("door")) |dv| if (dv != .null) {
            const d = Value.str(dv) orelse return try a.dupe(u8, "door: \"kernel.brc104\", \"kernel.signed\" or \"<app>.<fn>\"");
            if (!isDoor(d)) return try std.fmt.allocPrint(a, "door {s}: \"kernel.brc104\", \"kernel.signed\" or \"<app>.<fn>\"", .{try json.quoted(a, d)});
        };
    }
    var n_checks: usize = 0;
    if (v.get("checks")) |cs| if (cs != .null) {
        if (cs != .array) return try a.dupe(u8, "checks: a list of \"<app>.<fn>\"");
        for (cs.array) |c| {
            const name = Value.str(c) orelse return try a.dupe(u8, "checks: each is \"<app>.<fn>\"");
            if (fnRef(name) == null) return try std.fmt.allocPrint(a, "checks: {s} is not \"<app>.<fn>\"", .{try json.quoted(a, name)});
        }
        n_checks = cs.array.len;
    };
    if (kind == .read and n_checks > 0) return try a.dupe(u8, "checks: a read row has none (a read writes nothing: its handler answers)");
    const h = Value.str(v.get("handler")) orelse return try a.dupe(u8, "handler: \"<app>.<fn>\" or \"kernel.<op>\"");
    if (std.mem.startsWith(u8, h, "kernel.")) {
        const op = h["kernel.".len..];
        if (!isKernelOp(op)) return try std.fmt.allocPrint(a, "handler {s}: a kernel operation is objects, head, route, grant, claim, session or fuel", .{try json.quoted(a, h)});
        if (kind != .request) return try a.dupe(u8, "handler: a kernel operation is a request row's");
        if (n_checks > 0) return try a.dupe(u8, "checks: a kernel row has none (its operation checks the request itself)");
        const role = Value.str(v.get("role")).?;
        if (std.mem.eql(u8, op, "claim")) {
            if (!std.mem.eql(u8, role, grants.USER)) return try a.dupe(u8, "role: the claim's row names user (any proven sender)");
        } else if (std.mem.eql(u8, op, "session")) {
            if (!std.mem.eql(u8, role, grants.ANYONE)) return try a.dupe(u8, "role: the handshake's row names anyone (a client with no session yet)");
        } else if (!std.mem.eql(u8, role, grants.ROOT)) return try std.fmt.allocPrint(a, "role: kernel.{s} is gated by root", .{op});
    } else if (fnRef(h) == null) return try std.fmt.allocPrint(a, "handler {s}: \"<app>.<fn>\" or \"kernel.<op>\"", .{try json.quoted(a, h)});
    // A kernel row is exempt: its operation checks the request itself, in the admitting call.
    if (kind == .request and !std.mem.startsWith(u8, h, "kernel.")) {
        const role = Value.str(v.get("role")).?;
        if (std.mem.eql(u8, role, grants.ANYONE) and n_checks == 0) return try a.dupe(u8, "checks: a request row whose role is anyone names at least one check, or is a kernel operation's (no proven sender: its content is proven)");
    }
    return null;
}

/// The row `v` describes (null if it is not one: `problem`).
pub fn rowOf(v: Value) ?Row {
    if (v != .map) return null;
    const kind = std.meta.stringToEnum(Kind, Value.str(v.get("kind")) orelse return null) orelse return null;
    const key = (if (kind == .event) Value.str(v.get("name")) else Value.str(v.get("path"))) orelse return null;
    const h = Value.str(v.get("handler")) orelse return null;
    var op: ?[]const u8 = null;
    if (std.mem.startsWith(u8, h, "kernel.")) {
        op = h["kernel.".len..];
    } else {
        _ = fnRef(h) orelse return null;
    }
    const p = v.get("prefix");
    return .{
        .kind = kind,
        .key = key,
        .prefix = kind != .event and p != null and p.? == .bool and p.?.bool,
        .role = if (kind == .event) null else Value.str(v.get("role")),
        .checks = checksOf(v),
        .handler = h,
        .op = op,
        .type = if (v.get("type")) |t| (if (t == .null) null else t) else null,
        .door = if (kind == .event) null else Value.str(v.get("door")),
        .value = v,
    };
}

/// The row's checks, as stored (an empty list when it names none, or one that is not all text).
fn checksOf(v: Value) []const Value {
    const cs = v.get("checks") orelse return &.{};
    if (cs != .array) return &.{};
    for (cs.array) |c| if (c != .string) return &.{};
    return cs.array;
}

/// One statement of the route table as `fold` takes it: its name and its content.
pub const Statement = struct { name: []const u8, content: Value };

/// Whether `v` is a removal's content, {removed: <the row removed>}.
fn isRemoval(v: Value) bool {
    return v == .map and v.map.len == 1 and Value.cidOf(v.get("removed")) != null;
}

/// The rows after `statements` (every statement under `kernel/route/`, in version order), in table
/// order: a row replaces the row of its name in place, else comes last; a removal deletes it.
/// error.BadIndex: a content that is neither (only the kernel states there).
pub fn fold(a: std.mem.Allocator, statements: []const Statement) ![]Row {
    var names = std.array_list.Managed([]const u8).init(a);
    var out = std.array_list.Managed(Row).init(a);
    for (statements) |st| {
        const at: ?usize = for (names.items, 0..) |n, i| {
            if (std.mem.eql(u8, n, st.name)) break i;
        } else null;
        if (rowOf(st.content)) |r| {
            if (at) |i| out.items[i] = r else {
                try names.append(st.name);
                try out.append(r);
            }
        } else if (isRemoval(st.content)) {
            if (at) |i| {
                _ = names.orderedRemove(i);
                _ = out.orderedRemove(i);
            }
        } else return error.BadIndex;
    }
    return out.items;
}

/// The rows now: every statement under `kernel/route/` (in a step, its own first: `pending`), in
/// version order, folded (`fold`). What a check reads of the route table is that range: a statement
/// under it between a check and its commit fails the commit's condition (design 2b-2).
pub fn current(a: std.mem.Allocator, s: Store, pending: ?program.Pending) ![]Row {
    const rows = try program.eventsRows(a, s, .{ .name = logm.ROUTE_FACTS, .prefix = true }, pending);
    const sts = try a.alloc(Statement, rows.len);
    for (rows, sts) |r, *x| x.* = .{ .name = r.name, .content = (try s.get(a, r.record)) orelse return error.NotFound };
    return fold(a, sts);
}

/// The rows as a dag-cbor array (a program's input, the host's `routes` frame).
pub fn valueOf(a: std.mem.Allocator, rows: []const Row) !Value {
    const out = try a.alloc(Value, rows.len);
    for (rows, out) |r, *o| o.* = r.value;
    return .{ .array = out };
}

/// A name's latest statement (the step's own first: `pending`): its content's CID and whether it
/// states a row (else a removal); null: none.
const Latest = struct { cid: []const u8, row: bool };

fn latestOf(a: std.mem.Allocator, s: Store, pending: ?program.Pending, name: []const u8) !?Latest {
    const c = (try program.latestRecord(a, s, name, pending)) orelse return null;
    const v = (try s.get(a, c)) orelse return error.NotFound;
    if (rowOf(v) != null) return .{ .cid = c, .row = true };
    if (isRemoval(v)) return .{ .cid = c, .row = false };
    return error.BadIndex;
}

/// A change by a kernel step: `op` "add" (the row `v`, added or replacing the row of its key) or
/// "remove" (the row of `v`'s key — its kind, path | name, prefix name it), stated in the step's
/// `said` when it changes what the name's latest statement (the step's own first) says: an add of the
/// row the name holds already, and a remove of a name holding none, state nothing. A removal's content
/// links the row it removes. Whether it changed.
pub fn set(a: std.mem.Allocator, s: Store, said: *program.Said, op: []const u8, v: Value) !bool {
    const r = rowOf(v) orelse return error.BadRow;
    const add = std.mem.eql(u8, op, "add");
    if (!add and !std.mem.eql(u8, op, "remove")) return error.BadRow;
    const name = try logm.routeFactName(a, r);
    const now = try latestOf(a, s, said.pending(), name);
    if (add) {
        const c = try cbor.cidOfValue(a, v);
        if (now) |x| if (x.row and std.mem.eql(u8, x.cid, c)) return false;
        _ = try said.list(name, try s.put(a, v));
        return true;
    }
    const x = now orelse return false;
    if (!x.row) return false;
    var m = cbor.MapBuilder.init(a);
    try m.put("removed", cbor.cidv(x.cid));
    _ = try said.list(name, try s.put(a, m.value()));
    return true;
}

// ---------------------------------------------------------------- the match

/// A request's row (request or read): the exact path first, then the longest prefix the path starts with.
pub fn forPath(rows: []const Row, path: []const u8) ?Row {
    for (rows) |r| if (r.kind != .event and !r.prefix and std.mem.eql(u8, r.key, path)) return r;
    var best: ?Row = null;
    for (rows) |r| {
        if (r.kind == .event or !r.prefix or !std.mem.startsWith(u8, path, r.key)) continue;
        if (best == null or r.key.len > best.?.key.len) best = r;
    }
    return best;
}

/// An event's row: the event row at its name exactly.
pub fn forName(rows: []const Row, name: []const u8) ?Row {
    for (rows) |r| if (r.kind == .event and std.mem.eql(u8, r.key, name)) return r;
    return null;
}

// ---------------------------------------------------------------- tests

fn testRow(a: std.mem.Allocator, fields: []const struct { []const u8, Value }) !Value {
    var m = cbor.MapBuilder.init(a);
    for (fields) |f| try m.put(f[0], f[1]);
    return m.value();
}

fn strs(a: std.mem.Allocator, xs: []const []const u8) !Value {
    const out = try a.alloc(Value, xs.len);
    for (xs, out) |x, *o| o.* = cbor.string(x);
    return .{ .array = out };
}

test "rows: kinds, roles on every request and read row, anyone needs a check, kernel rows" {
    var arena = std.heap.ArenaAllocator.init(std.testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    const S = cbor.string;
    const ok = struct {
        fn f(al: std.mem.Allocator, v: Value) !bool {
            return (try problem(al, v)) == null;
        }
    }.f;
    // A signed request row; a content-proven one names its check; anyone with no check is refused.
    try std.testing.expect(try ok(a, try testRow(a, &.{ .{ "kind", S("request") }, .{ "path", S("/amm/admin") }, .{ "role", S("amm.admin") }, .{ "handler", S("amm.token.admin") } })));
    try std.testing.expect(try ok(a, try testRow(a, &.{ .{ "kind", S("request") }, .{ "path", S("/overlay/submit") }, .{ "role", S("anyone") }, .{ "checks", try strs(a, &.{ "chain.beef", "overlay.admits" }) }, .{ "handler", S("overlay.submit") } })));
    try std.testing.expect(!try ok(a, try testRow(a, &.{ .{ "kind", S("request") }, .{ "path", S("/open") }, .{ "role", S("anyone") }, .{ "handler", S("x.y") } })));
    // A row without a role is refused: nothing is open by omission.
    try std.testing.expect(!try ok(a, try testRow(a, &.{ .{ "kind", S("request") }, .{ "path", S("/x") }, .{ "handler", S("x.y") } })));
    try std.testing.expect(!try ok(a, try testRow(a, &.{ .{ "kind", S("read") }, .{ "path", S("/x") }, .{ "handler", S("x.y") } })));
    try std.testing.expect(!try ok(a, try testRow(a, &.{ .{ "kind", S("request") }, .{ "path", S("/x") }, .{ "role", S("admin") }, .{ "handler", S("x.y") } })));
    // An open read; a read has no checks.
    try std.testing.expect(try ok(a, try testRow(a, &.{ .{ "kind", S("read") }, .{ "path", S("/lookup") }, .{ "prefix", .{ .bool = true } }, .{ "role", S("anyone") }, .{ "handler", S("overlay.lookup") } })));
    try std.testing.expect(!try ok(a, try testRow(a, &.{ .{ "kind", S("read") }, .{ "path", S("/lookup") }, .{ "role", S("anyone") }, .{ "checks", try strs(a, &.{"a.b"}) }, .{ "handler", S("overlay.lookup") } })));
    // An event row names no role; its checks are allowed.
    try std.testing.expect(try ok(a, try testRow(a, &.{ .{ "kind", S("event") }, .{ "name", S("chain/proof") }, .{ "checks", try strs(a, &.{"chain.proof"}) }, .{ "handler", S("chain.proof") } })));
    try std.testing.expect(!try ok(a, try testRow(a, &.{ .{ "kind", S("event") }, .{ "name", S("chain") }, .{ "role", S("anyone") }, .{ "handler", S("chain.pointer") } })));
    // Kernel rows: request rows, root-gated; the claim user-gated; no checks.
    try std.testing.expect(try ok(a, try testRow(a, &.{ .{ "kind", S("request") }, .{ "path", S("/kernel/route") }, .{ "role", S("root") }, .{ "handler", S("kernel.route") } })));
    try std.testing.expect(!try ok(a, try testRow(a, &.{ .{ "kind", S("request") }, .{ "path", S("/kernel/route") }, .{ "role", S("user") }, .{ "handler", S("kernel.route") } })));
    try std.testing.expect(try ok(a, try testRow(a, &.{ .{ "kind", S("request") }, .{ "path", S("/claim") }, .{ "role", S("user") }, .{ "handler", S("kernel.claim") } })));
    try std.testing.expect(!try ok(a, try testRow(a, &.{ .{ "kind", S("request") }, .{ "path", S("/claim") }, .{ "role", S("root") }, .{ "handler", S("kernel.claim") } })));
    try std.testing.expect(!try ok(a, try testRow(a, &.{ .{ "kind", S("event") }, .{ "name", S("x") }, .{ "handler", S("kernel.objects") } })));
    try std.testing.expect(!try ok(a, try testRow(a, &.{ .{ "kind", S("request") }, .{ "path", S("/k") }, .{ "role", S("root") }, .{ "handler", S("kernel.peers") } })));
    // The old shape is no row.
    try std.testing.expect(!try ok(a, try testRow(a, &.{ .{ "transport", S("http") }, .{ "address", S("/x") }, .{ "role", S("user") }, .{ "handler", S("x.y") } })));
}

test "rows: fold by name — a path takes one row, request or read; events by name; a removal deletes; the match exact first, then the longest prefix; the names" {
    var arena = std.heap.ArenaAllocator.init(std.testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    const S = cbor.string;
    const up = struct {
        fn add(al: std.mem.Allocator, r: Value) !Statement {
            return .{ .name = try logm.routeFactName(al, rowOf(r).?), .content = r };
        }
        fn remove(al: std.mem.Allocator, r: Value) !Statement {
            var m = cbor.MapBuilder.init(al);
            try m.put("removed", cbor.cidv(try cbor.cidOfValue(al, r)));
            return .{ .name = try logm.routeFactName(al, rowOf(r).?), .content = m.value() };
        }
    };
    const req = try testRow(a, &.{ .{ "kind", S("request") }, .{ "path", S("/site/x") }, .{ "role", S("user") }, .{ "handler", S("site.x") }, .{ "id", S("exact") } });
    const read = try testRow(a, &.{ .{ "kind", S("read") }, .{ "path", S("/site/") }, .{ "prefix", .{ .bool = true } }, .{ "role", S("anyone") }, .{ "handler", S("site.get") }, .{ "id", S("read") } });
    const deeper = try testRow(a, &.{ .{ "kind", S("request") }, .{ "path", S("/site/deep/") }, .{ "prefix", .{ .bool = true } }, .{ "role", S("root") }, .{ "handler", S("site.put") }, .{ "id", S("deeper") } });
    const ev = try testRow(a, &.{ .{ "kind", S("event") }, .{ "name", S("/site/x") }, .{ "handler", S("site.ev") }, .{ "id", S("event") } });
    // A read row at the request row's path replaces it (one path, one row).
    const read_x = try testRow(a, &.{ .{ "kind", S("read") }, .{ "path", S("/site/x") }, .{ "role", S("anyone") }, .{ "handler", S("site.x") }, .{ "id", S("read-x") } });
    const rows = try fold(a, &.{ try up.add(a, req), try up.add(a, read), try up.add(a, deeper), try up.add(a, ev) });
    try std.testing.expectEqual(@as(usize, 4), rows.len);
    try std.testing.expectEqualStrings("exact", Value.str(forPath(rows, "/site/x").?.value.get("id")).?);
    try std.testing.expectEqualStrings("read", Value.str(forPath(rows, "/site/y").?.value.get("id")).?);
    try std.testing.expectEqualStrings("deeper", Value.str(forPath(rows, "/site/deep/z").?.value.get("id")).?);
    try std.testing.expect(forPath(rows, "/other") == null);
    // An event row is never a request's, a request row never an event's.
    try std.testing.expectEqualStrings("event", Value.str(forName(rows, "/site/x").?.value.get("id")).?);
    try std.testing.expect(forName(rows, "/site/y") == null);
    const rows2 = try fold(a, &.{ try up.add(a, req), try up.add(a, read_x), try up.add(a, ev), try up.remove(a, read) });
    try std.testing.expectEqual(@as(usize, 2), rows2.len);
    try std.testing.expect(forPath(rows2, "/site/x").?.isRead());
    // The read row replaced the request row in its place (first); the event row after it.
    try std.testing.expect(rows2[0].isRead() and rows2[1].kind == .event);
    // A content neither a row nor a removal: error.BadIndex.
    try std.testing.expectError(error.BadIndex, fold(a, &.{.{ .name = "kernel/route/path/2f", .content = .{ .map = &.{} } }}));
    // The names: the key hex, under its family.
    try std.testing.expectEqualStrings("kernel/route/path/2f736974652f78", try logm.routeFactName(a, rowOf(req).?));
    try std.testing.expectEqualStrings("kernel/route/prefix/2f736974652f", try logm.routeFactName(a, rowOf(read).?));
    try std.testing.expectEqualStrings("kernel/route/event/2f736974652f78", try logm.routeFactName(a, rowOf(ev).?));
    // The handler split: app and function; a kernel row's operation.
    const r = rowOf(deeper).?;
    try std.testing.expectEqualStrings("site", fnRef(r.handler).?.app);
    try std.testing.expectEqualStrings("put", fnRef(r.handler).?.func);
    try std.testing.expectEqualStrings("root", r.role.?);
    const k = rowOf(try testRow(a, &.{ .{ "kind", S("request") }, .{ "path", S("/g") }, .{ "role", S("root") }, .{ "handler", S("kernel.grant") } })).?;
    try std.testing.expectEqualStrings("grant", k.op.?);
    try std.testing.expectEqualStrings("kernel.grant", k.handler);
    try std.testing.expectEqualStrings("validator.check", fnRef("amm.validator.check").?.func);
    try std.testing.expect(fnRef("amm") == null);
    try std.testing.expect(fnRef("amm.a.b.c") == null);
}

test "rows (the chain slice): every row names a handler; callback, answer and service are no row fields" {
    var arena = std.heap.ArenaAllocator.init(std.testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    const S = cbor.string;
    const checks = try strs(a, &.{"x.c"});
    // The submit row: an ordinary row with checks (the chain's among them) and a handler.
    const submit = try testRow(a, &.{ .{ "kind", S("request") }, .{ "path", S("/x/submit") }, .{ "role", S("anyone") }, .{ "checks", try strs(a, &.{ "x.admits", "chain.beef" }) }, .{ "handler", S("x.submitted") } });
    try std.testing.expect((try problem(a, submit)) == null);
    try std.testing.expectEqualStrings("submitted", fnRef(rowOf(submit).?.handler).?.func);
    // No handler: no row, whatever else it names.
    const nohandler = try testRow(a, &.{ .{ "kind", S("request") }, .{ "path", S("/x/s") }, .{ "role", S("anyone") }, .{ "checks", checks } });
    try std.testing.expectEqualStrings("handler: \"<app>.<fn>\" or \"kernel.<op>\"", (try problem(a, nohandler)).?);
    try std.testing.expect(rowOf(nohandler) == null);
    // callback, answer, service: refused on every kind of row, with or without a handler.
    for ([_][]const u8{ "callback", "answer", "service", "recheck" }) |k| for ([_]Value{
        try testRow(a, &.{ .{ "kind", S("request") }, .{ "path", S("/x/s") }, .{ "role", S("anyone") }, .{ "checks", checks }, .{ k, S("x/heard") } }),
        try testRow(a, &.{ .{ "kind", S("request") }, .{ "path", S("/x/s") }, .{ "role", S("user") }, .{ k, S("x/heard") }, .{ "handler", S("x.h") } }),
        try testRow(a, &.{ .{ "kind", S("event") }, .{ "name", S("x/e") }, .{ k, S("chain") }, .{ "handler", S("x.h") } }),
        try testRow(a, &.{ .{ "kind", S("read") }, .{ "path", S("/x/r") }, .{ "role", S("anyone") }, .{ k, S("/x/done") }, .{ "handler", S("x.h") } }),
    }) |v| {
        const why = (try problem(a, v)).?;
        try std.testing.expect(std.mem.startsWith(u8, why, k));
        try std.testing.expect(std.mem.indexOf(u8, why, "a row has none") != null);
    };
}

// The checks of an image's files and of an app's manifest (WP-K6a; wp/K6a-plan.md section 1, the
// rules R12-R58 and R62; wp/K6a-build.md for the rules as built). Pure: values in, values or a
// refusal out. The TypeScript these rules were taken from (the specification of behaviour, not of
// bytes) is named on each rule: src/host/genesis.ts, boot.ts, manifest.ts, plan.ts,
// src/runtime/dispatch.ts and programs.ts. Where the kernel already has a rule in Zig it is used
// here, one copy: the row rule (dispatch.problem), names, roles, call names and kernel services
// (grants.zig), whitespace (heads.isJsSpace), keys (secp).
const std = @import("std");
const cbor = @import("cbor");
const secp = @import("secp");
const dispatch = @import("dispatch.zig");
const grants = @import("grants.zig");
const heads = @import("heads.zig");
const json = @import("json.zig");
const Value = cbor.Value;
const Allocator = std.mem.Allocator;

fn q(a: Allocator, s: []const u8) ![]u8 {
    return json.quoted(a, s);
}

fn eql(x: []const u8, y: []const u8) bool {
    return std.mem.eql(u8, x, y);
}

fn inList(list: []const []const u8, s: []const u8) bool {
    for (list) |x| if (eql(x, s)) return true;
    return false;
}

/// Whether `s` holds a character JavaScript's `\s` matches (heads.isJsSpace), over its UTF-8.
fn hasJsSpace(s: []const u8) bool {
    var it = (std.unicode.Utf8View.init(s) catch return true).iterator();
    while (it.nextCodepoint()) |c| if (heads.isJsSpace(c)) return true;
    return false;
}

// ---------------------------------------------------------------- rows (R12, R73)

// A row follows the kernel's own row rule (dispatch.problem) and nothing stricter: the fields that
// rule does not know are the handler's own settings, kept and carried to it unchanged
// (dispatch.zig; TS manifest.ts:24). (Ruling 2026-12-01, correcting Q8: the strict unknown-field
// rule is for etc/apps.json and a manifest's top level only.)

/// A row's key: (path, prefix) for request and read rows, the name for event rows (dispatch.zig
/// sameKey). Read from a row the kernel's rule passed.
pub const Key = struct {
    event: bool,
    text: []const u8,
    prefix: bool,
    pub fn of(v: Value) Key {
        const ev = eql(Value.str(v.get("kind")) orelse "", "event");
        const p = v.get("prefix");
        return .{
            .event = ev,
            .text = (if (ev) Value.str(v.get("name")) else Value.str(v.get("path"))) orelse "",
            .prefix = !ev and p != null and p.? == .bool and p.?.bool,
        };
    }
    pub fn same(x: Key, y: Key) bool {
        return x.event == y.event and x.prefix == y.prefix and eql(x.text, y.text);
    }
    /// As TypeScript's rowKey wrote it: "path <path>[ prefix]" or "event <name>".
    pub fn show(k: Key, a: Allocator) ![]u8 {
        if (k.event) return std.fmt.allocPrint(a, "event {s}", .{k.text});
        return std.fmt.allocPrint(a, "path {s}{s}", .{ k.text, if (k.prefix) " prefix" else "" });
    }
};

pub const Rows = union(enum) { ok: []const Value, bad: []const u8 };

/// A list of rows as the kernel takes them (etc/routes.json, etc/apps.json `routes`): a list; each
/// row passes the kernel's row rule (dispatch.problem); a key twice is refused (TS
/// genesis.ts:106-119). Its other fields are the handler's settings, kept.
pub fn checkRows(a: Allocator, v: Value, what: []const u8) !Rows {
    if (v != .array) return .{ .bad = try std.fmt.allocPrint(a, "{s}: not a list", .{what}) };
    for (v.array, 0..) |r, i| {
        if (try dispatch.problem(a, r)) |why| return .{ .bad = try std.fmt.allocPrint(a, "{s}[{d}]: {s}", .{ what, i, why }) };
        // WP-K4: a row with no handler hands its arrival to a service and is heard back on its app's
        // own event row: it is an app's, never root's own (a root row has no app to own its callback).
        if (r.get("handler") == null) return .{ .bad = try std.fmt.allocPrint(a, "{s}[{d}]: a row with no handler is an app's (its callback and answer are under the app's own name); a row at the image's root names a handler", .{ what, i }) };
        const key = Key.of(r);
        for (v.array[0..i]) |p| if (key.same(Key.of(p))) return .{ .bad = try std.fmt.allocPrint(a, "{s}[{d}]: {s} twice", .{ what, i, try key.show(a) }) };
    }
    return .{ .ok = v.array };
}

// ---------------------------------------------------------------- etc/config.json (R13-R19)

pub const RoleKeys = struct { role: []const u8, keys: []const []const u8 };
pub const Config = struct { defaults: []const cbor.Entry, grants: []const RoleKeys };
pub const ConfigOut = union(enum) { ok: Config, bad: []const u8 };

/// TS genesis.ts:80-90: the config fields gone, refused with why.
const config_gone = [_][2][]const u8{
    .{ "feeds", "gone (SPEC 8): an instance declares no header source; the host's one header intake sends every instance the chain pointer event" },
    .{ "jobs", "gone: no schedules" },
    .{ "peers", "gone (SPEC 3): no address book" },
    .{ "names", "gone (SPEC 3): no names" },
    .{ "collect", "gone" },
    .{ "owner", "gone: root is a grant (`grants: {root: [<key>]}`) or the claim's" },
    .{ "libp2p", "gone (SPEC 8): gossip is the host's; an app's subscribe and beacon events say what the instance serves" },
    .{ "scopes", "gone (SPEC 3): an app writes only under its own name" },
    .{ "roles", "gone (SPEC 3): roles live on the rows" },
};

/// etc/config.json checked (TS genesis.ts:93-103). `null`: the file is absent.
pub fn checkConfig(a: Allocator, config: ?Value) !ConfigOut {
    const c = config orelse return .{ .ok = .{ .defaults = &.{}, .grants = &.{} } }; // R13 (:94)
    if (c != .map) return .{ .bad = "etc/config.json: not a map" }; // R14 (:95)
    for (config_gone) |g| if (c.get(g[0]) != null) return .{ .bad = try std.fmt.allocPrint(a, "etc/config.json: `{s}` {s}", .{ g[0], g[1] }) }; // R15 (:97)
    for (c.map) |e| if (!eql(e.key, "defaults") and !eql(e.key, "grants")) // R16 (:98-99)
        return .{ .bad = try std.fmt.allocPrint(a, "etc/config.json: {s}: not a field (defaults, grants)", .{e.key}) };
    var defaults: []const cbor.Entry = &.{};
    if (c.get("defaults")) |d| { // R17 (:100); J6: a map, never an array
        if (d != .map) return .{ .bad = "etc/config.json: defaults is {<name>: <text>}" };
        for (d.map) |e| if (e.value != .string) return .{ .bad = "etc/config.json: defaults is {<name>: <text>}" };
        defaults = d.map;
    }
    var out = std.array_list.Managed(RoleKeys).init(a);
    if (c.get("grants")) |g| { // R18 (:101); J6, J7: a map; the role grantable; keys the kernel's
        const want = "etc/config.json: grants is {<role>: [<identity key, hex>]}";
        if (g != .map) return .{ .bad = want };
        for (g.map) |e| {
            if (!grants.isGrantable(e.key)) return .{ .bad = try std.fmt.allocPrint(a, "etc/config.json: grants: {s}: not a role that is granted (root or <app>.<role>)", .{try q(a, e.key)}) };
            if (e.value != .array) return .{ .bad = want };
            var keys = std.array_list.Managed([]const u8).init(a);
            for (e.value.array) |k| {
                const hex = Value.str(k) orelse return .{ .bad = want };
                if (!secp.isIdentity(hex)) return .{ .bad = want };
                const b = try a.alloc(u8, 33);
                _ = std.fmt.hexToBytes(b, hex) catch return .{ .bad = want };
                try keys.append(b);
            }
            try out.append(.{ .role = e.key, .keys = keys.items });
        }
    }
    return .{ .ok = .{ .defaults = defaults, .grants = out.items } };
}

// ---------------------------------------------------------------- etc/apps.json (R23-R28; Q8 strict)

pub const ImageApps = struct { install: []const Value, routes: []const Value };
pub const AppsOut = union(enum) { ok: ImageApps, bad: []const u8 };
/// The fields etc/apps.json may name (Q8 strict; `reads` refused with its own reason).
pub const apps_fields = [_][]const u8{ "install", "routes" };

const apps_want = "etc/apps.json: want {install: [<directory, relative to the image> | {url: <tarball>, hash: <its tree's git id, 40 hex>}], routes?: [<root's own route>]}";

/// etc/apps.json checked (TS boot.ts:114-115, :184-191). `null`: absent (R23).
pub fn checkImageApps(a: Allocator, apps: ?Value) !AppsOut {
    const v = apps orelse return .{ .ok = .{ .install = &.{}, .routes = &.{} } };
    if (v != .map) return .{ .bad = apps_want };
    if (v.get("reads") != null) return .{ .bad = "etc/apps.json: reads: gone — root's own read is a row in `routes` (kind read)" }; // R27 (:187)
    for (v.map) |e| if (!inList(&apps_fields, e.key)) return .{ .bad = try std.fmt.allocPrint(a, "etc/apps.json: {s}: not a field (install, routes)", .{e.key}) }; // R32 (Q8)
    const install = v.get("install") orelse return .{ .bad = apps_want }; // R24 (:186)
    if (install != .array) return .{ .bad = apps_want };
    for (install.array) |x| if (!isImageApp(x)) return .{ .bad = apps_want }; // R25 (:114-115)
    var routes: []const Value = &.{};
    if (v.get("routes")) |r| {
        if (r != .array) return .{ .bad = apps_want };
        routes = r.array;
    }
    return .{ .ok = .{ .install = install.array, .routes = routes } };
}

fn isImageApp(x: Value) bool {
    if (Value.str(x)) |s| return s.len > 0;
    if (x != .map or x.map.len != 2) return false;
    _ = Value.str(x.get("url")) orelse return false;
    const h = Value.str(x.get("hash")) orelse return false;
    if (h.len != 40) return false;
    for (h) |c| if (!((c >= '0' and c <= '9') or (c >= 'a' and c <= 'f'))) return false;
    return true;
}

/// An install entry's path, lexically normalised (TS boot.ts:113 `appKey`: Node's posix.normalize,
/// a trailing "/" dropped; J16): "." and empty segments dropped, "x/.." folded. "" → ".".
pub fn normalise(a: Allocator, p: []const u8) ![]const u8 {
    var segs = std.array_list.Managed([]const u8).init(a);
    const abs = p.len > 0 and p[0] == '/';
    var it = std.mem.splitScalar(u8, p, '/');
    while (it.next()) |s| {
        if (s.len == 0 or eql(s, ".")) continue;
        if (eql(s, "..")) {
            if (segs.items.len > 0 and !eql(segs.items[segs.items.len - 1], "..")) {
                _ = segs.pop();
                continue;
            }
            if (abs) continue;
        }
        try segs.append(s);
    }
    const body = try std.mem.join(a, "/", segs.items);
    if (abs) return std.fmt.allocPrint(a, "/{s}", .{body});
    return if (body.len == 0) "." else body;
}

// ---------------------------------------------------------------- the manifest (R33-R58)

pub const ProgramKind = enum { wasm, cid };
pub const Program = struct { role: []const u8, kind: ProgramKind, path: []const u8, name: []const u8 };

pub const Checked = struct {
    name: []const u8,
    version: []const u8,
    /// The programs, in the manifest's order.
    programs: []const Program,
    /// The declared role names.
    declared: []const []const u8,
    routes: []const Value,
    provides: []const Value,
    requires: []const []const u8,
    /// `calls` as written (a map), or null.
    calls: ?Value,
    /// `services` as written.
    services: []const []const u8,
    /// The manifest as kept (R58): every field as written but `programs`, with `routes`,
    /// `provides` and `requires` present (an empty list when absent).
    fields: []const cbor.Entry,

    pub fn hasProgram(c: Checked, role: []const u8) bool {
        for (c.programs) |p| if (eql(p.role, role)) return true;
        return false;
    }
    pub fn provided(c: Checked, interface: []const u8) bool {
        for (c.provides) |p| if (eql(Value.str(p.get("interface")) orelse "", interface)) return true;
        return false;
    }
    pub fn asks(c: Checked, service: []const u8) bool {
        return inList(c.services, service);
    }
};

pub const ManifestOut = union(enum) { ok: Checked, bad: []const u8 };

/// TS manifest.ts:76: names no app may take.
pub const reserved_names = [_][]const u8{ "kernel", "grants", "main", "root", "user", "anyone", "routes", "dispatch" };
/// The top-level fields an app manifest may name (Q8 strict; TS manifest.ts:44-59).
pub const manifest_fields = [_][]const u8{ "kind", "name", "version", "programs", "roles", "routes", "config", "provides", "requires", "calls", "services", "description" };
/// TS manifest.ts:78-87: the fields gone, refused with why.
const manifest_gone = [_][2][]const u8{
    .{ "handler", "the form before #77 is gone: name routes" },
    .{ "boxes", "the form before #77 is gone: name routes" },
    .{ "heads", "the form before #77 is gone: an app writes only heads under its own name" },
    .{ "dispatch", "gone: name `routes` (skein next rows: {kind, path | name, role, checks?, recheck?, handler})" },
    .{ "reads", "gone: a read is a row of kind read" },
    .{ "filters", "gone (skein next): a check is a function a row names in `checks` (\"<app>.<fn>\")" },
    .{ "start", "gone (skein next): nothing is sent into an app's box at install" },
    .{ "stop", "gone (skein next): nothing is sent into an app's box at uninstall" },
};
/// TS manifest.ts:154-163: the fields a manifest row may not have.
const row_gone = [_][2][]const u8{
    .{ "transport", "gone (skein next): a row has a kind (request, read, event), not a transport" },
    .{ "address", "gone (skein next): name `path` (request, read) or `name` (event)" },
    .{ "filters", "gone (skein next): name `checks` (\"<app>.<fn>\")" },
    .{ "filter", "gone: name `checks`" },
    .{ "program", "name the handler: \"<app>.<fn>\"" },
    .{ "fn", "name the handler: \"<app>.<fn>\"" },
    .{ "sender", "gone: a row names its `role`" },
    .{ "app", "the app is its handler's" },
};
/// TS manifest.ts:93: a shape's type names.
const shape_types = [_][]const u8{ "string", "int", "ms", "bytes", "cid", "bool", "map", "any" };

/// TS manifest.ts:91 SEMVER: ^\d+\.\d+\.\d+(-[0-9A-Za-z.-]+)?(\+[0-9A-Za-z.-]+)?$
pub fn isSemver(s: []const u8) bool {
    var i: usize = 0;
    for (0..3) |n| {
        const start = i;
        while (i < s.len and std.ascii.isDigit(s[i])) i += 1;
        if (i == start) return false;
        if (n < 2) {
            if (i >= s.len or s[i] != '.') return false;
            i += 1;
        }
    }
    const tag = struct {
        fn run(t: []const u8, j: *usize) bool {
            const st = j.*;
            while (j.* < t.len and (std.ascii.isAlphanumeric(t[j.*]) or t[j.*] == '.' or t[j.*] == '-')) j.* += 1;
            return j.* > st;
        }
    };
    if (i < s.len and s[i] == '-') {
        i += 1;
        if (!tag.run(s, &i)) return false;
    }
    if (i < s.len and s[i] == '+') {
        i += 1;
        if (!tag.run(s, &i)) return false;
    }
    return i == s.len;
}

/// TS manifest.ts:92 INTERFACE: ^[a-z0-9][a-z0-9._-]*/\d+$
pub fn isInterface(s: []const u8) bool {
    const slash = std.mem.indexOfScalar(u8, s, '/') orelse return false;
    if (!grants.isParty(s[0..slash])) return false;
    const major = s[slash + 1 ..];
    if (major.len == 0) return false;
    for (major) |c| if (!std.ascii.isDigit(c)) return false;
    return true;
}

/// A provides function name: ^[A-Za-z][A-Za-z0-9_]*$ (TS manifest.ts:258).
fn isFunctionName(s: []const u8) bool {
    if (s.len == 0 or !std.ascii.isAlphabetic(s[0])) return false;
    for (s) |c| if (!(std.ascii.isAlphanumeric(c) or c == '_')) return false;
    return true;
}

/// A program file `bin/<x>.wasm` | `bin/<x>.cid`, x of [A-Za-z0-9._-]+ (TS manifest.ts:221).
fn programFile(p: []const u8) ?struct { kind: ProgramKind, name: []const u8 } {
    if (!std.mem.startsWith(u8, p, "bin/")) return null;
    const rest = p["bin/".len..];
    const kind: ProgramKind, const name = if (std.mem.endsWith(u8, rest, ".wasm"))
        .{ .wasm, rest[0 .. rest.len - ".wasm".len] }
    else if (std.mem.endsWith(u8, rest, ".cid"))
        .{ .cid, rest[0 .. rest.len - ".cid".len] }
    else
        return null;
    if (name.len == 0) return null;
    for (name) |c| if (!(std.ascii.isAlphanumeric(c) or c == '.' or c == '_' or c == '-')) return null;
    return .{ .kind = kind, .name = name };
}

/// Why `shape` is not a shape (TS manifest.ts:103-111), or null.
pub fn shapeProblem(a: Allocator, shape: Value, at: []const u8) !?[]u8 {
    switch (shape) {
        .string => |s| return if (inList(&shape_types, s)) null else try std.fmt.allocPrint(a, "{s}: unknown type {s} (string, int, ms, bytes, cid, bool, map, any, [shape], {{key: shape}})", .{ at, try q(a, s) }),
        .array => |xs| {
            if (xs.len != 1) return try std.fmt.allocPrint(a, "{s}: an array shape names one element shape", .{at});
            return shapeProblem(a, xs[0], try std.fmt.allocPrint(a, "{s}[]", .{at}));
        },
        .map => |m| {
            for (m) |e| if (try shapeProblem(a, e.value, try std.fmt.allocPrint(a, "{s}.{s}", .{ at, e.key }))) |p| return p;
            return null;
        },
        else => return try std.fmt.allocPrint(a, "{s}: a shape is a type name, [shape] or {{key: shape}}", .{at}),
    }
}

/// An event row's name under the app (TS manifest.ts:123-130, :183-185): `<app>` or `<app>/<rest>`,
/// the rest's segments non-empty and not "." or ".." (J9: "<app>/" refused), no whitespace or
/// control character.
pub fn eventNameProblem(a: Allocator, app: []const u8, n: []const u8) !?[]u8 {
    if (eql(n, app)) return null;
    if (!std.mem.startsWith(u8, n, app) or n.len <= app.len or n[app.len] != '/')
        return try std.fmt.allocPrint(a, "name {s}: an app's event row takes a name under its own ({s} or {s}/…)", .{ try q(a, n), app, app });
    const rest = n[app.len + 1 ..];
    for (rest) |c| if (c < 0x20 or c == 0x7f) return try std.fmt.allocPrint(a, "name {s}: whitespace or a control character", .{try q(a, n)});
    if (hasJsSpace(rest)) return try std.fmt.allocPrint(a, "name {s}: whitespace or a control character", .{try q(a, n)});
    var it = std.mem.splitScalar(u8, rest, '/');
    while (it.next()) |s| if (s.len == 0 or eql(s, ".") or eql(s, ".."))
        return try std.fmt.allocPrint(a, "name {s}: an empty, \".\" or \"..\" segment (no name outside {s}/)", .{ try q(a, n), app });
    return null;
}

/// A request or read row's path under the app (TS manifest.ts:113-121, :186-188): `/<app>` or under
/// `/<app>/`; after `/<app>` no backslash, NUL, `?`, `#`, whitespace, no %2e %2f %5c %00 (any
/// case), no "." or ".." segment, no "//" (its plain form). (J10: TS's scheme test, unreachable
/// here, is not carried.)
pub fn appPathProblem(a: Allocator, app: []const u8, path: []const u8) !?[]u8 {
    const under = std.mem.startsWith(u8, path, "/") and std.mem.startsWith(u8, path[1..], app) and
        (path.len == app.len + 1 or path[app.len + 1] == '/');
    if (!under) return try std.fmt.allocPrint(a, "path {s}: an app's row takes a path under its own (/{s} or /{s}/…)", .{ try q(a, path), app, app });
    const p = path[app.len + 1 ..];
    var bad = hasJsSpace(p);
    for (p) |c| if (c == '\\' or c == 0 or c == '?' or c == '#') {
        bad = true;
    };
    var i: usize = 0;
    while (i + 3 <= p.len) : (i += 1) if (p[i] == '%') {
        const x = std.ascii.toLower(p[i + 1]);
        const y = std.ascii.toLower(p[i + 2]);
        if ((x == '2' and (y == 'e' or y == 'f')) or (x == '5' and y == 'c') or (x == '0' and y == '0')) bad = true;
    };
    if (bad) return try std.fmt.allocPrint(a, "{s}: a backslash, NUL, space, query, fragment or an encoded dot or slash", .{try q(a, p)});
    var it = std.mem.splitScalar(u8, p, '/');
    while (it.next()) |s| if (eql(s, ".") or eql(s, "..")) return try std.fmt.allocPrint(a, "{s}: a \".\" or \"..\" segment", .{try q(a, p)});
    if (std.mem.indexOf(u8, p, "//") != null) return try std.fmt.allocPrint(a, "path {s}: not in its plain form (no doubled /)", .{try q(a, path)});
    return null;
}

/// Whether `ref` ("<app>.<fn>" | "<app>.<role>.<fn>") names a program of this app when it is this
/// app's (TS manifest.ts:170-176).
fn ownRefProblem(a: Allocator, app: []const u8, ref: []const u8, roles: []const Program) !?[]u8 {
    var parts = std.mem.splitScalar(u8, ref, '.');
    const first = parts.next().?;
    if (!eql(first, app)) return null;
    const second = parts.next() orelse "";
    const third = parts.next();
    if (third != null) {
        for (roles) |p| if (eql(p.role, second)) return null;
        return try std.fmt.allocPrint(a, "{s}: not a function of this app's programs (no role {s})", .{ ref, second });
    }
    if (roles.len != 1) return try std.fmt.allocPrint(a, "{s}: not a function of this app's programs (an app with several programs names <app>.<role>.<fn>)", .{ref});
    return null;
}

/// The function references a row names: its handler (when it names one), its checks, its recheck.
pub fn refsOf(a: Allocator, r: Value) ![]const []const u8 {
    var out = std.array_list.Managed([]const u8).init(a);
    if (Value.str(r.get("handler"))) |h| try out.append(h);
    if (r.get("checks")) |cs| if (cs == .array) for (cs.array) |c| if (Value.str(c)) |s| try out.append(s);
    if (Value.str(r.get("recheck"))) |s| try out.append(s);
    return out.items;
}

/// Why a manifest row is not one (TS manifest.ts:179-199), or null.
fn routeProblem(a: Allocator, app: []const u8, r: Value, programs: []const Program, declared: []const []const u8) !?[]u8 {
    if (r != .map) return try a.dupe(u8, "not a map");
    for (row_gone) |g| if (r.get(g[0]) != null) return try std.fmt.allocPrint(a, "{s}: {s}", .{ g[0], g[1] });
    const kind = Value.str(r.get("kind")) orelse "";
    if (!eql(kind, "request") and !eql(kind, "read") and !eql(kind, "event"))
        return try std.fmt.allocPrint(a, "kind {s}: want request, read or event", .{if (r.get("kind")) |k| (if (k == .string) try q(a, k.string) else "(not text)") else "(none)"});
    if (eql(kind, "event")) {
        const name = Value.str(r.get("name")) orelse return try std.fmt.allocPrint(a, "name: an app's event row takes a name under its own ({s} or {s}/…)", .{ app, app });
        if (try eventNameProblem(a, app, name)) |p| return p;
    } else {
        const path = Value.str(r.get("path")) orelse return try std.fmt.allocPrint(a, "path: an app's row takes a path under its own (/{s} or /{s}/…)", .{ app, app });
        if (try appPathProblem(a, app, path)) |p| return p;
        if (Value.str(r.get("role"))) |role| if (role.len > app.len and std.mem.startsWith(u8, role, app) and role[app.len] == '.' and !inList(declared, role[app.len + 1 ..]))
            return try std.fmt.allocPrint(a, "role {s}: not one of this app's declared roles ({s})", .{ role, if (declared.len == 0) "none" else try std.mem.join(a, ", ", declared) });
    }
    // The handler, when the row names one, is this app's (TS :191). Whether a row may name none is
    // the kernel's row rule (A5, WP-K4), checked next.
    if (r.get("handler")) |hv| {
        const h = Value.str(hv) orelse "";
        const first = if (std.mem.indexOfScalar(u8, h, '.')) |d| h[0..d] else h;
        if (!eql(first, app) or std.mem.startsWith(u8, h, "kernel."))
            return try std.fmt.allocPrint(a, "handler {s}: one of this app's functions (\"{s}.<fn>\" or \"{s}.<role>.<fn>\")", .{ if (hv == .string) try q(a, h) else "(not text)", app, app });
    }
    if (try dispatch.problem(a, r)) |why| return why; // R50: the kernel's row rule
    // WP-K4: a row with no handler points its submissions only at its own app's rows: the callback an
    // event name under the app's own, the answer a path under its own — the rules its own name and
    // path follow.
    if (r.get("handler") == null) {
        if (Value.str(r.get("callback"))) |cb| if (try eventNameProblem(a, app, cb)) |p| return try std.fmt.allocPrint(a, "callback: {s}", .{p});
        if (Value.str(r.get("answer"))) |an| if (try appPathProblem(a, app, an)) |p| return try std.fmt.allocPrint(a, "answer: {s}", .{p});
    }
    for (try refsOf(a, r)) |ref| if (try ownRefProblem(a, app, ref, programs)) |p| return p; // R51
    return null;
}

/// Check an app's manifest (TS manifest.ts:202-287). `files`: the app's file paths (TS: whether the
/// tree has a file at a path).
pub fn checkManifest(a: Allocator, v: Value, files: []const []const u8) !ManifestOut {
    var bad = std.array_list.Managed([]const u8).init(a);
    if (v != .map) return .{ .bad = "etc/app.json: not a JSON object" }; // R36
    if (!eql(Value.str(v.get("kind")) orelse "", "app")) try bad.append("kind: want \"app\""); // R37
    const name_v = Value.str(v.get("name"));
    const name = name_v orelse "";
    if (!grants.isName(name)) { // R38
        try bad.append(try std.fmt.allocPrint(a, "name: {s} is not a name ([a-z0-9][a-z0-9_-]*)", .{if (name_v) |n| try q(a, n) else "(not text)"}));
    } else if (inList(&reserved_names, name)) try bad.append(try std.fmt.allocPrint(a, "name: {s} is the kernel's", .{name}));
    const app = if (name.len > 0) name else "app";
    const version = Value.str(v.get("version")) orelse "";
    if (Value.str(v.get("version")) == null or !isSemver(version)) try bad.append("version: not semver"); // R39
    if (v.get("description")) |d| if (d != .string) try bad.append("description: not text"); // R40
    if (v.get("config")) |c| if (c != .map) try bad.append("config: not a map");
    for (manifest_gone) |g| if (v.get(g[0]) != null) try bad.append(try std.fmt.allocPrint(a, "{s}: {s}", .{ g[0], g[1] })); // R41
    for (v.map) |e| { // Q8: unknown fields refused
        const gone = for (manifest_gone) |g| {
            if (eql(g[0], e.key)) break true;
        } else false;
        if (!gone and !inList(&manifest_fields, e.key)) try bad.append(try std.fmt.allocPrint(a, "{s}: not a field of an app manifest ({s})", .{ e.key, try std.mem.join(a, ", ", &manifest_fields) }));
    }

    // programs (R42; TS :217-226)
    var programs = std.array_list.Managed(Program).init(a);
    const pv = v.get("programs");
    if (pv == null or pv.? != .map) {
        try bad.append("programs: want {role: \"bin/<x>.wasm\" | \"bin/<x>.cid\"}");
    } else for (pv.?.map) |e| {
        if (!grants.isName(e.key)) {
            try bad.append(try std.fmt.allocPrint(a, "programs: {s} is not a role name ([a-z0-9][a-z0-9_-]*)", .{try q(a, e.key)}));
            continue;
        }
        const p = Value.str(e.value) orelse "";
        const f = (if (e.value == .string) programFile(p) else null) orelse {
            try bad.append(try std.fmt.allocPrint(a, "programs.{s}: {s} is not bin/<x>.wasm or bin/<x>.cid (skein next: no shell programs, no genesis programs)", .{ e.key, if (e.value == .string) try q(a, p) else "(not text)" }));
            continue;
        };
        if (!inList(files, p)) try bad.append(try std.fmt.allocPrint(a, "programs.{s}: {s} is not in the tree", .{ e.key, p }));
        try programs.append(.{ .role = e.key, .kind = f.kind, .path = p, .name = f.name });
    }

    // roles (R43; TS :228-235)
    var declared = std.array_list.Managed([]const u8).init(a);
    if (v.get("roles")) |rv| {
        if (rv != .map) {
            try bad.append("roles: want {<role>: \"<what it may do>\"} (skein next: the app declares its role names; its rows name who may send)");
        } else for (rv.map) |e| {
            if (!grants.isName(e.key) or eql(e.key, "root") or eql(e.key, "user") or eql(e.key, "anyone")) {
                try bad.append(try std.fmt.allocPrint(a, "roles: {s} is not a role name of the app's ([a-z0-9][a-z0-9_-]*; not root, user or anyone)", .{try q(a, e.key)}));
            } else if (e.value != .string) {
                try bad.append(try std.fmt.allocPrint(a, "roles.{s}: want text (what the role may do; skein next: the rows name who may send, not the functions a role gates)", .{e.key}));
            } else try declared.append(e.key);
        }
    }

    // routes (R44-R51; TS :237-248)
    var routes = std.array_list.Managed(Value).init(a);
    if (v.get("routes")) |rv| {
        if (rv != .array) {
            try bad.append("routes: not a list");
        } else for (rv.array, 0..) |r, i| {
            if (try routeProblem(a, app, r, programs.items, declared.items)) |why| {
                try bad.append(try std.fmt.allocPrint(a, "routes[{d}]: {s}", .{ i, why }));
                continue;
            }
            const k = Key.of(r);
            const twice = for (routes.items) |p| {
                if (k.same(Key.of(p))) break true;
            } else false;
            if (twice) {
                try bad.append(try std.fmt.allocPrint(a, "routes[{d}]: {s} twice", .{ i, try k.show(a) }));
                continue;
            }
            try routes.append(r);
        }
    }

    // provides, requires (R53, R54; TS :251-269)
    var provides = std.array_list.Managed(Value).init(a);
    if (v.get("provides")) |pl| {
        if (pl != .array) {
            try bad.append("provides: not a list");
        } else for (pl.array, 0..) |p, i| {
            const iface = Value.str(p.get("interface"));
            if (p != .map or iface == null or !isInterface(iface.?)) {
                try bad.append(try std.fmt.allocPrint(a, "provides[{d}]: interface is not <name>/<major>", .{i}));
                continue;
            }
            const fns = p.get("functions");
            if (fns == null or fns.? != .map or fns.?.map.len == 0) {
                try bad.append(try std.fmt.allocPrint(a, "provides[{d}] ({s}): functions is a non-empty map", .{ i, iface.? }));
                continue;
            }
            for (fns.?.map) |f| {
                const at = try std.fmt.allocPrint(a, "provides[{d}].{s}.{s}", .{ i, iface.?, f.key });
                if (!isFunctionName(f.key)) try bad.append(try std.fmt.allocPrint(a, "{s}: not a function name", .{at}));
                const w = f.value.get("writes");
                if (f.value != .map or w == null or w.? != .bool) {
                    try bad.append(try std.fmt.allocPrint(a, "{s}: writes (true | false) is required", .{at}));
                    continue;
                }
                for ([_][]const u8{ "args", "answer" }) |k| if (f.value.get(k)) |s| {
                    if (try shapeProblem(a, s, try std.fmt.allocPrint(a, "{s}.{s}", .{ at, k }))) |why| try bad.append(why);
                };
            }
            try provides.append(p);
        }
    }
    var requires = std.array_list.Managed([]const u8).init(a);
    if (v.get("requires")) |rl| {
        if (rl != .array) {
            try bad.append("requires: not a list");
        } else for (rl.array) |r| {
            const s = Value.str(r);
            if (s == null or !isInterface(s.?)) {
                try bad.append(try std.fmt.allocPrint(a, "requires: {s} is not <name>/<major>", .{if (s) |x| try q(a, x) else "(not text)"}));
            } else try requires.append(s.?);
        }
    }

    // calls, services (R55, R56; TS :272-280)
    const calls = v.get("calls");
    if (calls) |c| {
        if (c != .map) {
            try bad.append("calls: want {<callee>: [<name> …] | \"*\"}");
        } else for (c.map) |e| {
            if (!grants.isParty(e.key)) try bad.append(try std.fmt.allocPrint(a, "calls: {s} is not an app's name", .{try q(a, e.key)}));
            if (Value.str(e.value)) |s| if (eql(s, grants.ANY)) continue;
            const ok = e.value == .array and e.value.array.len > 0 and for (e.value.array) |n| {
                if (!grants.isCallName(Value.str(n) orelse "")) break false;
            } else true;
            if (!ok) try bad.append(try std.fmt.allocPrint(a, "calls.{s}: want \"*\" or a list of names (1 to {d} bytes, no NUL)", .{ e.key, grants.MAX_NAME }));
        }
    }
    var services = std.array_list.Managed([]const u8).init(a);
    if (v.get("services")) |sv| {
        const ok = sv == .array and for (sv.array) |s| {
            if (!grants.isService(Value.str(s) orelse "")) break false;
        } else true;
        if (!ok) {
            try bad.append(try std.fmt.allocPrint(a, "services: a list of kernel services ({s})", .{try std.mem.join(a, ", ", &grants.services_known)}));
        } else for (sv.array) |s| try services.append(s.string);
    }

    if (bad.items.len > 0) return .{ .bad = try std.fmt.allocPrint(a, "etc/app.json:\n  {s}", .{try std.mem.join(a, "\n  ", bad.items)}) }; // R57

    // R58: the manifest as kept.
    var fields = cbor.MapBuilder.init(a);
    for (v.map) |e| if (!eql(e.key, "programs")) try fields.put(e.key, e.value);
    try fields.put("routes", .{ .array = routes.items });
    try fields.put("provides", .{ .array = provides.items });
    if (v.get("requires") == null) try fields.put("requires", .{ .array = &.{} });
    return .{ .ok = .{
        .name = name,
        .version = version,
        .programs = programs.items,
        .declared = declared.items,
        .routes = routes.items,
        .provides = provides.items,
        .requires = requires.items,
        .calls = calls,
        .services = services.items,
        .fields = fields.list.items,
    } };
}

// ---------------------------------------------------------------- bin/<name>.json (R62)

pub const Meta = struct { inputs: Value, services: Value, description: Value };
pub const MetaOut = union(enum) { ok: Meta, bad: []const u8 };

/// TS programs.ts:27: a handler program's inputs when bin/<name>.json gives none.
fn handlerInputs(a: Allocator) !Value {
    var m = cbor.MapBuilder.init(a);
    try m.put("message", cbor.string("cid"));
    try m.put("body", cbor.string("cid"));
    try m.put("box", cbor.string("string"));
    try m.put("sender", cbor.string("identity"));
    return m.value();
}

/// A program's {inputs, services, description} from bin/<name>.json (`meta`, null when absent;
/// TS programs.ts:34-38, plan.ts:197-198). J8: null is absent; a meta that is not a map, a
/// `services` that is not a list of text, a `description` that is not text are refused (the
/// kernel's program rule, programs.zig isProgram).
pub fn programMeta(a: Allocator, meta: ?Value, name: []const u8, path: []const u8) !MetaOut {
    const m: Value = meta orelse .{ .map = &.{} };
    if (m != .map) return .{ .bad = try std.fmt.allocPrint(a, "{s}: not a map {{inputs?, services?, description?}}", .{path}) };
    const inputs = nonNull(m.get("inputs")) orelse try handlerInputs(a);
    const services = nonNull(m.get("services")) orelse Value{ .array = &.{} };
    if (services != .array) return .{ .bad = try std.fmt.allocPrint(a, "{s}: services is a list of text", .{path}) };
    for (services.array) |s| if (s != .string) return .{ .bad = try std.fmt.allocPrint(a, "{s}: services is a list of text", .{path}) };
    const description = nonNull(m.get("description")) orelse cbor.string(try std.fmt.allocPrint(a, "{s} (from the system tree)", .{name}));
    if (description != .string) return .{ .bad = try std.fmt.allocPrint(a, "{s}: description is text", .{path}) };
    return .{ .ok = .{ .inputs = inputs, .services = services, .description = description } };
}

fn nonNull(v: ?Value) ?Value {
    const x = v orelse return null;
    return if (x == .null) null else x;
}

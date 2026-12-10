// Roles, grants and the gate (#143; skein next, SPEC.md section 3). Routing is the route table's
// (dispatch.zig); who may send what a row takes is the row's `role`, checked here.
//
// A role is a name, held by keys. Every request and read row names one:
//
//   anyone          no proven sender required (a content-proven arrival, an open read)
//   user            any proven sender
//   root            the keys holding `root` — just a role: the name written on the rows that change
//                   routes and grants. No bypass: root passes only a row that names root.
//   <app>.<role>    the keys holding it (the app record's `roles` map only declares the names)
//
// An event row names none (an event has no principal). Stage S4: a grant is a fact a kernel step
// states (log.zig GRANT_FACTS), one name per grant, its content {held: bool}:
//
//   kernel/grant/<role>/<key, hex>    the key holds the role
//
// stated by the genesis's step (`grants`: whoever builds the image decides), the claim's (root to
// the claimant) and the kernel's `grant` operation {op: "add" | "remove", role, principal} on a root
// row — each only when it changes what is held (`set`). Who holds what is each name's latest
// statement (a step reads its own statements first: program.Said).
const std = @import("std");
const cbor = @import("cbor");
const logm = @import("log.zig");
const program = @import("program.zig");
const Store = @import("store.zig").Store;
const Value = cbor.Value;

pub const ROOT = "root";
pub const USER = "user";
/// No proven sender required (a row's role only; never granted).
pub const ANYONE = "anyone";
/// The kernel's admin operation.
pub const OP = "grant";

/// Whether `role` may be granted: `root`, or `<app>.<role>` (`user` and `anyone` are never granted).
pub fn isGrantable(role: []const u8) bool {
    if (std.mem.eql(u8, role, ROOT)) return true;
    const dot = std.mem.indexOfScalar(u8, role, '.') orelse return false;
    return isName(role[0..dot]) and isName(role[dot + 1 ..]);
}

/// An app's or a role's name: [a-z0-9][a-z0-9_-]* (the manifest's names; no dot).
pub fn isName(s: []const u8) bool {
    if (s.len == 0) return false;
    if (!std.ascii.isLower(s[0]) and !std.ascii.isDigit(s[0])) return false;
    for (s) |c| if (!(std.ascii.isLower(c) or std.ascii.isDigit(c) or c == '_' or c == '-')) return false;
    return true;
}

// ---------------------------------------------------------------- call permissions and kernel services
//
// Beside the roles, who may call whom under which name, and who holds which kernel service, each a
// fact of its own, its content {held: bool}:
//
//   kernel/call/<caller>/<callee>/<name, hex>   the caller may call the callee under the name ("*": any)
//   kernel/service/<caller>/<service>           the caller holds the service ("signer", "chain")
//
// A caller or callee is an installed app's name. Stated by root's `grant` operation
// ({op, calls: {caller, callee, name}} / {op, service: {caller, service}}) and by the genesis's
// `calls` / `services` when it is processed. The kernel compares names byte for byte and never
// reads them.

/// Any name: an approval to call the callee under whatever name the call states.
pub const ANY = "*";
/// How long a call's name may be (bytes).
pub const MAX_NAME = 256;
/// The `sign` import (design 6: key work as a signing thread), granted as a kernel service.
pub const SIGNER = "signer";
/// The chain: the built-in row check `chain.beef` (scheduler.zig chainCheck, the chain module). A read of another source's facts needs no grant (any facts can be read).
pub const CHAIN = "chain";
/// The kernel services that may be granted.
pub const services_known = [_][]const u8{ SIGNER, CHAIN };

/// Whether `s` names a caller or callee: an app's name — the manifest's name grammar:
/// [a-z0-9][a-z0-9._-]*. (Roles keep `isName`, with no dot: a role is
/// `<app>.<role>`.) A grant's name holds a party whole; nothing splits it.
pub fn isParty(s: []const u8) bool {
    return isAppName(s);
}

fn isAppName(s: []const u8) bool {
    if (s.len == 0) return false;
    if (!std.ascii.isLower(s[0]) and !std.ascii.isDigit(s[0])) return false;
    for (s) |c| if (!(std.ascii.isLower(c) or std.ascii.isDigit(c) or c == '.' or c == '_' or c == '-')) return false;
    return true;
}

/// Whether `s` may be a call's name: 1 to MAX_NAME bytes of UTF-8, no NUL.
pub fn isCallName(s: []const u8) bool {
    if (s.len == 0 or s.len > MAX_NAME) return false;
    if (std.mem.indexOfScalar(u8, s, 0) != null) return false;
    return std.unicode.utf8ValidateSlice(s);
}

/// Whether `s` is a kernel service that may be granted.
pub fn isService(s: []const u8) bool {
    for (services_known) |x| if (std.mem.eql(u8, x, s)) return true;
    return false;
}

/// What a grant's latest statement says (the step's own first: `pending`), or null: none stated.
fn heldAt(a: std.mem.Allocator, s: Store, pending: ?program.Pending, name: []const u8) !?bool {
    const rows = try program.eventsRows(a, s, .{ .name = name, .latest = true }, pending);
    if (rows.len == 0) return null;
    return try heldOf(a, s, rows[rows.len - 1].record);
}

fn heldOf(a: std.mem.Allocator, s: Store, c: []const u8) !bool {
    const v = (try s.get(a, c)) orelse return error.NotFound;
    return switch (v.get("held") orelse return error.BadGrant) {
        .bool => |b| b,
        else => error.BadGrant,
    };
}

/// Whether `key` holds `role`: LATEST(`kernel/grant/<role>/<key, hex>`).
pub fn holds(a: std.mem.Allocator, s: Store, pending: ?program.Pending, role: []const u8, key: []const u8) !bool {
    return (try heldAt(a, s, pending, try logm.grantFactName(a, role, key))) orelse false;
}

/// Whether anyone holds root (an unclaimed image: no one): the latest of each name under
/// `kernel/grant/root/`.
pub fn hasRoot(a: std.mem.Allocator, s: Store, pending: ?program.Pending) !bool {
    const rows = try program.eventsRows(a, s, .{ .name = try logm.grantFactsOf(a, ROOT), .prefix = true, .latest = true }, pending);
    for (rows) |r| if (try heldOf(a, s, r.record)) return true;
    return false;
}

/// Whether `caller` may call `callee` under `name`: the name's grant, else any name's ("*").
pub fn mayCall(a: std.mem.Allocator, s: Store, pending: ?program.Pending, caller: []const u8, callee: []const u8, name: []const u8) !bool {
    if ((try heldAt(a, s, pending, try logm.callFactName(a, caller, callee, name))) orelse false) return true;
    return (try heldAt(a, s, pending, try logm.callFactName(a, caller, callee, ANY))) orelse false;
}

/// Whether `caller` holds the kernel service `service`.
pub fn holdsService(a: std.mem.Allocator, s: Store, pending: ?program.Pending, caller: []const u8, service: []const u8) !bool {
    return (try heldAt(a, s, pending, try logm.serviceFactName(a, caller, service))) orelse false;
}

/// A grant changed by a kernel step: `name` (a grant's, a call's or a service's) stated {held} in
/// the step's `said`, when that changes what its latest statement says (none stated: not held).
/// Whether it changed.
pub fn set(a: std.mem.Allocator, s: Store, said: *program.Said, tick: i64, name: []const u8, held: bool) !bool {
    const now = (try heldAt(a, s, said.pending(tick), name)) orelse false;
    if (now == held) return false;
    var m = cbor.MapBuilder.init(a);
    try m.put("held", .{ .bool = held });
    _ = try said.list(name, try s.put(a, m.value()));
    return true;
}

// ---------------------------------------------------------------- the gate

pub const Verdict = enum {
    pass,
    /// the role needs a proven sender, and there is none (fail closed)
    no_principal,
    /// the principal does not hold the role
    not_granted,
};

/// The gate: `role` the row's (anyone, user, root, <app>.<role>); `principal` the proven sender,
/// if any. No bypass: a key passes a role only by holding that role.
pub fn gate(a: std.mem.Allocator, s: Store, role: []const u8, principal: ?[]const u8) !Verdict {
    if (std.mem.eql(u8, role, ANYONE)) return .pass;
    const p = principal orelse return .no_principal;
    if (std.mem.eql(u8, role, USER)) return .pass;
    return if (try holds(a, s, null, role, p)) .pass else .not_granted;
}

/// A key given as bytes or hex (a JSON-era client's), if it is an identity key.
pub fn keyOf(a: std.mem.Allocator, v: ?Value) ?[]const u8 {
    const x = v orelse return null;
    if (Value.bytesOf(x)) |b| return if (logm.isKey(b)) b else null;
    const s = Value.str(x) orelse return null;
    if (s.len != 66) return null;
    const out = a.alloc(u8, 33) catch return null;
    _ = std.fmt.hexToBytes(out, s) catch return null;
    return if (logm.isKey(out)) out else null;
}

test "the names a grant may take: roles, parties, call names, services" {
    try std.testing.expect(isGrantable("root") and isGrantable("amm.admin"));
    try std.testing.expect(!isGrantable("user") and !isGrantable("anyone") and !isGrantable("admin"));
    try std.testing.expect(isParty("amm") and !isParty("genesis:frontdoor") and !isParty("Amm"));
    try std.testing.expect(isParty("foo.bar") and isParty("wire-probe") and !isParty("foo bar") and !isParty(".foo"));
    try std.testing.expect(isCallName("1/amm pool") and !isCallName("") and !isCallName("a\x00b"));
    try std.testing.expect(isService("signer") and isService("chain") and !isService("http") and !isService("facts"));
}

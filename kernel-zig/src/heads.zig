// Named heads: what a head names — a file tree (an app's `<app>/<head>`, the system tree `main`), an
// app's install record (`<app>/app`), or whatever root's `head` operation sets — is a FACT the kernel
// states under its own name, `kernel/head/<head name>` (log.zig HEAD_FACTS) → a link to it, stated by
// the step that moves it (an app step's `write` / `remove`, the kernel's `head` and `objects`
// operations, the genesis's step), only when it changes (`set`). A head's value is its fact's latest
// statement; its history the fact's versions; who moved it and when, the step at that version's tick.
// The app a head belongs to is `ownerOf` its name. A program may move only the heads in its write
// scope (scheduler.zig writePath): an app's are `<app>/…`; the kernel's own operations move the rest.
const std = @import("std");
const logm = @import("log.zig");
const program = @import("program.zig");
const Store = @import("store.zig").Store;
const cbor = @import("cbor");
const programs = @import("programs.zig");

pub fn isHeadName(s: []const u8) bool {
    if (s.len == 0) return false;
    return !hasSpaceOrNul(s);
}

/// JavaScript's /[\s\0]/ over the UTF-8 string.
pub fn hasSpaceOrNul(s: []const u8) bool {
    var it = std.unicode.Utf8View.initUnchecked(s).iterator();
    while (it.nextCodepoint()) |c| if (c == 0 or isJsSpace(c)) return true;
    return false;
}

/// ECMAScript WhiteSpace + LineTerminator (what \s and trim() match).
pub fn isJsSpace(c: u21) bool {
    return switch (c) {
        0x09, 0x0a, 0x0b, 0x0c, 0x0d, 0x20, 0xa0, 0x1680, 0x2028, 0x2029, 0x202f, 0x205f, 0x3000, 0xfeff => true,
        0x2000...0x200a => true,
        else => false,
    };
}

/// The app a head's name belongs to (#77): `<app>/<rest>` → `<app>`; a bare name is its own.
pub fn ownerOf(name: []const u8) []const u8 {
    return name[0 .. std.mem.indexOfScalar(u8, name, '/') orelse name.len];
}

/// What the head `name` names now — LATEST(`kernel/head/<name>`), a step's own statements first
/// (`pending`) — or null: it never moved.
pub fn latest(a: std.mem.Allocator, s: Store, pending: ?program.Pending, name: []const u8) !?[]const u8 {
    const rows = try program.eventsRows(a, s, .{ .name = try logm.headFactName(a, name), .latest = true }, pending);
    if (rows.len == 0) return null;
    return rows[rows.len - 1].record;
}

/// A head moved by a step: `kernel/head/<name>` → `to` listed in the step's `said`, when that changes
/// what it names (its latest, the step's own first). Whether it changed.
pub fn set(a: std.mem.Allocator, s: Store, said: *program.Said, name: []const u8, to: []const u8) !bool {
    if (try latest(a, s, said.pending(), name)) |now| if (std.mem.eql(u8, now, to)) return false;
    _ = try said.list(try logm.headFactName(a, name), try a.dupe(u8, to));
    return true;
}

/// What `install` did: the head moved (`set`), and the kernel code it stated (`kernel/code`), if any.
pub const Installed = struct { changed: bool, code: ?[]const u8 = null };

/// THE ONE RULE THAT STATES `kernel/code` (plan-ka-kernelcode 2.2), for the first step's heads and
/// root's `head` alike: the head `name` set to `record` (`set`); when it moved and `name` is
/// `kernel/app`, the code that record names — `programs.kernel` → its program record → `code.wasm` —
/// is stated as `kernel/code` right after the head, when it differs from the newest `kernel/code`
/// (the step's own first). A record that names no such code (absent blocks on the way included):
/// nothing more is stated.
pub fn install(a: std.mem.Allocator, s: Store, said: *program.Said, name: []const u8, record: []const u8) !Installed {
    if (!try set(a, s, said, name, record)) return .{ .changed = false };
    if (!std.mem.eql(u8, name, logm.KERNEL_APP)) return .{ .changed = true };
    const code = (try kernelCode(a, s, record)) orelse return .{ .changed = true };
    const rows = try program.eventsRows(a, s, .{ .name = logm.CODE_FACT, .latest = true }, said.pending());
    if (rows.len > 0) if (try s.get(a, rows[rows.len - 1].record)) |v| if (logm.codeOf(v)) |now|
        if (std.mem.eql(u8, now, code)) return .{ .changed = true };
    _ = try said.list(logm.CODE_FACT, try s.put(a, try logm.codeFact(a, code)));
    return .{ .changed = true, .code = code };
}

/// The kernel code an app record names: its program `kernel`'s `code.wasm`; null when a block on the
/// way is absent or names none.
fn kernelCode(a: std.mem.Allocator, s: Store, record: []const u8) !?[]const u8 {
    const app = (try s.get(a, record)) orelse return null;
    if (app != .map) return null;
    const ps = app.get("programs") orelse return null;
    if (ps != .map) return null;
    const pc = cbor.Value.cidOf(ps.get("kernel")) orelse return null;
    const p = (try s.get(a, pc)) orelse return null;
    if (p != .map) return null;
    return programs.wasmOf(p);
}

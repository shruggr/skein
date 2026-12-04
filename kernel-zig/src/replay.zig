// `skein-kernel replay <source.db> <out.db>`: the log alone into a fresh store (either backend: a
// path, or rocksdb:<db dir>#<set>, any_store.zig), a runtime with no wallet, the signer's answers
// served from the source's records (review point 24: run by hand and by tests, not by the host).
// The fresh store first gets every module (raw block) the source holds, so the log runs the
// handlers it ran; each entry's `door` says what CHECK established, so nothing is verified again
// (copylog.zig): entry by entry, each processed in its own write. Prints {lines, log, index} as JSON:
// the runtime's log lines, the log tip, and the index's writes and keys written.
const std = @import("std");
const envm = @import("env.zig");
const cidm = @import("cid");
const copylog = @import("copylog.zig");
const runner = @import("runner.zig");
const scheduler = @import("scheduler.zig");
const AnyStore = @import("any_store.zig").AnyStore;
const session = @import("session.zig");
const index = @import("index.zig");

const Capture = struct {
    gpa: std.mem.Allocator,
    lines: std.array_list.Managed([]u8),
    echo: bool,

    fn say(ctx: *anyopaque, line: []const u8) void {
        const c: *Capture = @ptrCast(@alignCast(ctx));
        c.lines.append(c.gpa.dupe(u8, line) catch return) catch return;
        if (c.echo) std.debug.print("{s}\n", .{line});
    }
};

pub fn main(gpa: std.mem.Allocator, io: std.Io, source: []const u8, out: []const u8) !u8 {
    const src = try AnyStore.openReadOnly(gpa, io, source);
    defer src.close();
    const dst = try AnyStore.open(gpa, io, out);
    defer dst.close();
    var arena = std.heap.ArenaAllocator.init(gpa);
    defer arena.deinit();
    const a = arena.allocator();

    const r = try runner.Runner.init(gpa);
    // SKEIN_REPLAY_MODULE=<cid>=<file>: run <file> wherever the log runs module
    // <cid> (issue #34: a program's component build against its preview1 log).
    if (envm.get("SKEIN_REPLAY_MODULE")) |spec| {
        const eq = std.mem.indexOfScalar(u8, spec, '=') orelse return error.BadReplayModule;
        r.subst = .{ .cid = try cidm.parse(a, spec[0..eq]), .bytes = try std.Io.Dir.cwd().readFileAlloc(io, spec[eq + 1 ..], a, .limited(1 << 30)) };
    }
    var cap = Capture{ .gpa = gpa, .lines = .init(gpa), .echo = envm.get("SKEIN_REPLAY_ECHO") != null };
    const rt = try scheduler.Runtime.init(gpa, dst.store(), r, .{ .ctx = &cap, .say = Capture.say });
    rt.witness = try scheduler.Witness.from(gpa, src.store());
    defer rt.witness.?.deinit();
    try rt.start();
    // The modules first (in the first entry's write), then the log entry by entry, each processed.
    for (try src.blocksOfCodec(a, cidm.RAW)) |b| try dst.store().putBlock(b[0], b[1]);
    try copylog.copyLog(a, src.store(), dst.store(), .{ .ctx = rt, .f = copylog.kickEach });
    rt.stop();
    if (rt.failed) |err| return err; // WP-K2: a write of the replay failed

    const rep = try copylog.report(a, cap.lines.items, try dst.store().logTip(a), dst.ix().stats());
    try std.Io.File.stdout().writeStreamingAll(io, rep);
    return 0;
}

/// `skein-kernel rebuild <store>` (R-c4): the store's index rebuilt from its log, in place — one write
/// clears the keys, then one write per entry (session.zig rebuild); no wallet: the signer's recorded
/// answers. Run while no host holds the store. Prints {lines, log, index} as replay does.
pub fn rebuild(gpa: std.mem.Allocator, io: std.Io, path: []const u8) !u8 {
    const st = AnyStore.open(gpa, io, path) catch |err| {
        if (err == error.OldFormat) std.debug.print("{s}: {s}\n", .{ path, index.OLD_FORMAT_REFUSAL });
        return err;
    };
    defer st.close();
    var arena = std.heap.ArenaAllocator.init(gpa);
    defer arena.deinit();
    const a = arena.allocator();
    if (st.ix().logPointer() == null) {
        std.debug.print("{s}: no log: nothing to rebuild\n", .{path});
        return 1;
    }
    const r = try runner.Runner.init(gpa);
    var cap = Capture{ .gpa = gpa, .lines = .init(gpa), .echo = envm.get("SKEIN_REPLAY_ECHO") != null };
    const s = switch (try session.open(gpa, st.ix(), r, .{ .ctx = &cap, .say = Capture.say }, .writer)) {
        .ok => |x| x,
        .refused => |why| {
            std.debug.print("{s}: {s}\n", .{ path, why });
            return 1;
        },
    };
    defer s.close();
    try session.rebuild(s);
    const rep = try copylog.report(a, cap.lines.items, try st.store().logTip(a), st.ix().stats());
    try std.Io.File.stdout().writeStreamingAll(io, rep);
    return 0;
}

// WP-K1 (skein next, step 1): a kernel that can be opened, closed and opened again. The open, the view
// and the close of an instance over an index the caller made from a store backend — web.zig binds it to
// the shim's stores (skein_open, skein_open_view, skein_close); the kernel suite runs it natively over
// an in-memory backend (runtime_test.zig).
//
// A WRITER is opened at the store's `state` pointer: the genesis loaded, the cursor read, the runtime
// started — no resume of resting threads (skein_start, once per instance per host process) and no
// drain (a COMMIT processes entries appended and not yet processed before it appends; scheduler.zig
// commit). A VIEW is opened read-only at a given state record (no pointer read): it answers reads and
// CHECK at that state and refuses every op that writes. A close frees the runtime and writes nothing;
// the index is the caller's to drop (never committed). What a kernel keeps across a close is only its
// runner (compiled modules, by content: runner.zig).
const std = @import("std");
const index = @import("index.zig");
const runner = @import("runner.zig");
const scheduler = @import("scheduler.zig");

pub const Kind = enum { writer, view };

/// What a view answers an op that writes.
pub const VIEW_WRITES_NOTHING = "a view writes nothing";

/// The ops a view refuses (every other op is a read; skein-call ops and the exports that reach them).
const view_refuses = [_][]const u8{ "commit", "start", "drain", "append", "put", "putblock", "restore" };

pub const Session = struct {
    gpa: std.mem.Allocator,
    /// The caller's: dropped by it after close, never committed here.
    ix: *index.Index,
    rt: *scheduler.Runtime,
    kind: Kind,

    /// Null: the op is answered. On a view, an op that writes: VIEW_WRITES_NOTHING.
    pub fn refusal(s: *const Session, op: []const u8) ?[]const u8 {
        if (s.kind != .view) return null;
        for (view_refuses) |w| if (std.mem.eql(u8, w, op)) return VIEW_WRITES_NOTHING;
        return null;
    }

    /// Free the runtime (stopped: its outbox dropped, nothing emitted). Nothing is written.
    pub fn close(s: *Session) void {
        s.rt.deinit();
        s.gpa.destroy(s);
    }
};

pub const Opened = union(enum) { ok: *Session, refused: []const u8 };

/// A session over `ix` — loaded by the caller at the pointer (a writer) or at a given state record (a
/// view: `ix.read_only`). A store in an older format than this kernel's is refused (nothing done: the
/// caller drops the index unwritten). A writer: the genesis loaded, the cursor read, started.
pub fn open(gpa: std.mem.Allocator, ix: *index.Index, r: *runner.Runner, peers: scheduler.Peers, kind: Kind) !Opened {
    if (kind == .view and !ix.read_only) return error.ViewNotReadOnly;
    if (ix.loaded_format < index.FORMAT and ix.work.tip.get() != null) return .{ .refused = index.formatRefusal(ix.loaded_format) };
    const rt = try scheduler.Runtime.init(gpa, ix.store(), r, peers);
    errdefer rt.deinit();
    if (kind == .writer) {
        try rt.loadGenesis();
        rt.cursor = try rt.store.cursorGet();
        rt.started = true;
    }
    const s = try gpa.create(Session);
    s.* = .{ .gpa = gpa, .ix = ix, .rt = rt, .kind = kind };
    return .{ .ok = s };
}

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
const cbor = @import("cbor");
const cidm = @import("cid");
const boot_rules = @import("boot_rules.zig");
const Value = cbor.Value;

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

// ---------------------------------------------------------------- skein_boot (WP-K6b)

/// What `boot` made: the answer of skein_boot.
pub const Answer = struct {
    /// Entry 0 as appended (the log's tip).
    entry: []const u8,
    /// The genesis record.
    genesis: []const u8,
    /// The image's root git tree (the genesis `tree`).
    tree: []const u8,
    /// The installed apps' names, in install order.
    apps: []const []const u8,
    /// An installed app is named `chain`.
    own_chain: bool,
};

/// `ok`: the instance is made (entry 0 appended and processed). `refused`: nothing was written.
/// `need` (ruling Q1): the image installs entries outside it whose files were not given — those
/// entries as its etc/apps.json writes them; nothing was written.
pub const Booted = union(enum) { ok: Answer, refused: []const u8, need: []const []const u8 };

/// What `dst` answers when it already holds an instance.
pub const DST_NOT_EMPTY = "dst not empty: it has a state";

/// skein_boot's work (step1-plan A6; wp/K6a-build.md, wp/K6b-plan.md): an instance made from a tree of
/// files. `ix`: the caller's index over the new instance's store, loaded at its pointer (dropped by the
/// caller afterwards, never committed by it); `src`: where the files' blobs are, by CID. Every rule is
/// checked first (boot_rules.plan, pure): a refusal or a need writes nothing. Then a writer session on
/// `ix` (closed before this returns: nothing stays open), the blobs copied from `src`, the plan's other
/// blocks put, entry 0 appended as the `append` op does (appendGenesis) and processed as the `start` op
/// does (start, then kick) — a first start. A failure after writing began is an error (the store's, or
/// error.PointerMoved under WP-K2, error.SourceChanged, error.NotAppended, error.NotProcessed): `dst` may
/// then hold blocks and even its pointer (entry 0 unprocessed); the host deletes the set.
pub fn boot(gpa: std.mem.Allocator, a: std.mem.Allocator, ix: *index.Index, r: *runner.Runner, peers: scheduler.Peers, src: boot_rules.Source, args: Value) !Booted {
    const in = switch (try boot_rules.inputOf(a, args)) {
        .ok => |x| x,
        .bad => |why| return .{ .refused = why },
    };
    if (ix.at.get() != null) return .{ .refused = DST_NOT_EMPTY };
    const p = switch (try boot_rules.plan(a, in, src)) {
        .ok => |x| x,
        .refused => |why| return .{ .refused = why },
        .need => |n| return .{ .need = n },
    };

    const s = switch (try open(gpa, ix, r, peers, .writer)) {
        .ok => |x| x,
        .refused => |why| return .{ .refused = why }, // an empty store is never refused
    };
    defer s.close();
    const rt = s.rt;
    // The blobs, read again from the source and checked against their CIDs (as skein_put_block does).
    for (p.blobs) |c| {
        const b = (try src.get(a, c)) orelse return error.SourceChanged;
        if (!cidm.hashMatches(c, b)) return error.SourceChanged;
        try rt.store.putBlock(c, b);
    }
    // Trees, modules, program records, app records, the genesis record (K6a's order).
    for (p.blocks) |b| try rt.store.putBlock(b.cid, b.bytes);
    // Entry 0, as the `append` op appends it (scheduler.zig appendGenesis).
    const entry = switch (try rt.appendGenesis(a, p.entry)) {
        .ok => |c| c,
        .rejected, .invalid => return error.NotAppended,
    };
    // Processed, as the `start` op does it (WP-K1: resume, then the drain): a first start.
    try rt.start();
    rt.kick();
    if (rt.failed) |err| return err; // WP-K2: a save failed
    if (rt.cursor != 1) return error.NotProcessed; // kick swallows a step's error (it says it)
    return .{ .ok = .{ .entry = entry, .genesis = p.genesis_cid, .tree = p.tree, .apps = p.apps, .own_chain = p.own_chain } };
}

/// skein_boot's answer: {entry, genesis, tree, apps, own_chain} | {need: [<entry>]}.
pub fn bootValue(a: std.mem.Allocator, b: Booted) !?Value {
    var m = cbor.MapBuilder.init(a);
    switch (b) {
        .refused => return null,
        .need => |n| {
            const l = try a.alloc(Value, n.len);
            for (n, l) |x, *o| o.* = cbor.string(x);
            try m.put("need", .{ .array = l });
        },
        .ok => |x| {
            try m.put("entry", cbor.cidv(x.entry));
            try m.put("genesis", cbor.cidv(x.genesis));
            try m.put("tree", cbor.cidv(x.tree));
            const l = try a.alloc(Value, x.apps.len);
            for (x.apps, l) |n, *o| o.* = cbor.string(n);
            try m.put("apps", .{ .array = l });
            try m.put("own_chain", .{ .bool = x.own_chain });
        },
    }
    return m.value();
}

// The install rules (WP-K6a; step1-plan A6; wp/K6a-plan.md, wp/K6a-build.md): making an instance
// from an image and its apps' files is ONE kernel operation (design 2026-12-01, "Where logic
// lives"). This file is that operation's rules as pure functions: the files (paths, modes and git
// blob CIDs) and the instance's facts in; the blocks to store, the genesis record and its entry
// out, or a refusal. It does no I/O: every blob comes through the caller's `Source` (WP-K6b binds
// it to the `src` store), and nothing is written here. WP-K6b exposes it as `skein_boot`.
//
// The rules are the TypeScript loader's (src/host/boot.ts, genesis.ts, manifest.ts, plan.ts,
// install.ts, src/dev/scan.ts) taken as the specification of behaviour, never of bytes; each is
// named with the R-number of wp/K6a-plan.md and the TypeScript line it came from. The image's
// files and the manifest are checked in boot_manifest.zig; JSON is read by boot_json.zig.
const std = @import("std");
const cbor = @import("cbor");
const cidm = @import("cid");
const secp = @import("secp");
const tree = @import("tree.zig");
const dispatch = @import("dispatch.zig");
const grants = @import("grants.zig");
const logm = @import("log.zig");
const syscalls = @import("syscalls.zig");
const bj = @import("boot_json.zig");
const bm = @import("boot_manifest.zig");
const Value = cbor.Value;
const Allocator = std.mem.Allocator;

// ---------------------------------------------------------------- what comes in

/// A file: its path ("/"-separated, relative), its mode (`.file` 100644 or `.exec` 100755) and
/// its git blob's CID (git-raw, sha1 of `blob <n>\0<bytes>`).
pub const File = struct { path: []const u8, mode: tree.Mode, blob: []const u8 };
/// The files of one install entry that is not inside the image, by the entry as etc/apps.json writes it.
pub const AppFiles = struct { entry: []const u8, files: []const File };

pub const Input = struct {
    image: []const File,
    apps: []const AppFiles,
    identity: []const u8,
    handle: []const u8,
    domain: []const u8,
    /// Which chain this instance lives on (main | test | regtest), or null: written as the genesis
    /// default `walletNetwork`, over the image's own (ruling Q3, 2026-12-01).
    network: ?[]const u8 = null,
    time: syscalls.Stamp,
};

/// Where blocks come from: the bytes stored under a CID (a git blob object for a git-raw CID, a
/// module for a raw one), or null when the source has none. Called only for CIDs the input names.
/// Its only error is a failure to allocate (WP-K6b, ruling Q4: never taken for "not in the source").
pub const Source = struct {
    ctx: *anyopaque,
    getFn: *const fn (ctx: *anyopaque, a: Allocator, cid: []const u8) Allocator.Error!?[]const u8,
    pub fn get(s: Source, a: Allocator, cid: []const u8) Allocator.Error!?[]const u8 {
        return s.getFn(s.ctx, a, cid);
    }
};

// ---------------------------------------------------------------- what goes out

pub const Block = struct { cid: []const u8, bytes: []const u8 };

pub const Plan = struct {
    /// Every git blob the instance holds (each read and checked here): the caller copies them from
    /// its source. Once each, in the order first met.
    blobs: []const []const u8,
    /// Every block made here or read here that is not a blob, once each, in the order to store
    /// them: trees (a tree after the trees it names), modules, program records, app records, the
    /// genesis record.
    blocks: []const Block,
    genesis: Value,
    genesis_cid: []const u8,
    /// The log's entry 0, naming the genesis (for appendGenesis).
    entry: Value,
    /// The image's root tree (the genesis `tree`: `main`).
    tree: []const u8,
    /// The installed apps' names, in install order.
    apps: []const []const u8,
    /// An installed app is named `chain`: the instance has its own chain app.
    own_chain: bool,
};

/// `need` (WP-K6b, ruling Q1): the image installs entries outside it whose files were not given in
/// `apps` — those entries, exactly as its etc/apps.json writes them, in its order. Nothing was planned:
/// the caller gives their files and asks again.
pub const Outcome = union(enum) { ok: Plan, refused: []const u8, need: []const []const u8 };

// ---------------------------------------------------------------- the arguments (A6, as built)

pub const InputOut = union(enum) { ok: Input, bad: []const u8 };

const args_want = "args malformed: want {image: [{path, mode, blob}], apps: {<entry>: [{path, mode, blob}]}, identity: bytes(33), handle: text, domain: text, network?: text, time: [sec, nsec]}";

/// The operation's arguments as dag-cbor (R1, R2): their shape only; `plan` checks the values.
pub fn inputOf(a: Allocator, v: Value) !InputOut {
    if (v != .map) return .{ .bad = args_want };
    for (v.map) |e| {
        const known = for ([_][]const u8{ "image", "apps", "identity", "handle", "domain", "network", "time" }) |k| {
            if (std.mem.eql(u8, k, e.key)) break true;
        } else false;
        if (!known) return .{ .bad = try std.fmt.allocPrint(a, "args malformed: {s}: not an argument", .{e.key}) };
    }
    const image = (try filesOf(a, v.get("image"))) orelse return .{ .bad = try std.fmt.allocPrint(a, "{s} (image)", .{args_want}) };
    const av = v.get("apps") orelse return .{ .bad = args_want };
    if (av != .map) return .{ .bad = args_want };
    var apps = std.array_list.Managed(AppFiles).init(a);
    for (av.map) |e| try apps.append(.{ .entry = e.key, .files = (try filesOf(a, e.value)) orelse return .{ .bad = try std.fmt.allocPrint(a, "{s} (apps.{s})", .{ args_want, e.key }) } });
    const identity = Value.bytesOf(v.get("identity")) orelse return .{ .bad = args_want };
    const handle = Value.str(v.get("handle")) orelse return .{ .bad = args_want };
    const domain = Value.str(v.get("domain")) orelse return .{ .bad = args_want };
    var network: ?[]const u8 = null;
    if (v.get("network")) |n| network = Value.str(n) orelse return .{ .bad = args_want };
    const t = v.get("time") orelse return .{ .bad = args_want };
    if (t != .array or t.array.len != 2) return .{ .bad = args_want };
    const sec = Value.intOf(t.array[0]) orelse return .{ .bad = args_want };
    const nsec = Value.intOf(t.array[1]) orelse return .{ .bad = args_want };
    if (sec < 0 or sec > std.math.maxInt(i64) or nsec < 0 or nsec >= 1_000_000_000) return .{ .bad = "args malformed: time is [sec ≥ 0, 0 ≤ nsec < 10^9]" }; // R79
    return .{ .ok = .{
        .image = image,
        .apps = apps.items,
        .identity = identity,
        .handle = handle,
        .domain = domain,
        .network = network,
        .time = .{ .sec = @intCast(sec), .nsec = @intCast(nsec) },
    } };
}

fn filesOf(a: Allocator, v: ?Value) !?[]const File {
    const l = v orelse return null;
    if (l != .array) return null;
    const out = try a.alloc(File, l.array.len);
    for (l.array, out) |f, *o| {
        if (f != .map or f.map.len != 3) return null;
        const path = Value.str(f.get("path")) orelse return null;
        const mode_t = Value.str(f.get("mode")) orelse return null;
        const mode: tree.Mode = if (std.mem.eql(u8, mode_t, "100644")) .file else if (std.mem.eql(u8, mode_t, "100755")) .exec else return null;
        const blob = Value.cidOf(f.get("blob")) orelse return null;
        if (tree.gitDigest(blob) == null) return null;
        o.* = .{ .path = path, .mode = mode, .blob = blob };
    }
    return out;
}

// ---------------------------------------------------------------- the files (R3-R7)

pub const Ignore = enum { image, app };

/// The ignore rules (R5): a path is dropped when any of its segments is `.git` or `node_modules`
/// (TS src/dev/scan.ts:23-26, checked at every level, :70-71), and for an app also `zig-out`,
/// `.zig-cache` or `zig-pkg` (TS src/host/install.ts:43-46).
pub fn ignored(path: []const u8, rule: Ignore) bool {
    var it = std.mem.splitScalar(u8, path, '/');
    while (it.next()) |s| {
        if (std.mem.eql(u8, s, ".git") or std.mem.eql(u8, s, "node_modules")) return true;
        if (rule == .app and (std.mem.eql(u8, s, "zig-out") or std.mem.eql(u8, s, ".zig-cache") or std.mem.eql(u8, s, "zig-pkg"))) return true;
    }
    return false;
}

/// Why `path` is not a relative "/"-separated path (R3), or null.
pub fn pathProblem(path: []const u8) ?[]const u8 {
    if (path.len == 0) return "empty";
    if (path[0] == '/') return "absolute";
    if (std.mem.indexOfScalar(u8, path, 0) != null) return "a NUL";
    var it = std.mem.splitScalar(u8, path, '/');
    while (it.next()) |s| {
        if (s.len == 0) return "an empty segment";
        if (std.mem.eql(u8, s, ".") or std.mem.eql(u8, s, "..")) return "a \".\" or \"..\" segment";
    }
    return null;
}

pub const TreeOut = union(enum) { ok: struct { root: []const u8, trees: []const Block }, bad: []const u8 };

/// The git trees of `files` (R4, R7; TS src/dev/scan.ts:64-90, KZ tree.zig hashTree): one tree
/// per directory, none for an empty one; `trees` lists each tree after the trees it names.
pub fn buildTree(a: Allocator, files: []const File) !TreeOut {
    var out = std.array_list.Managed(Block).init(a);
    var why: []const u8 = "";
    const root = treeOf(a, files, "", &out, &why) catch |e| switch (e) {
        error.Refused => return .{ .bad = why },
        else => |x| return x,
    };
    return .{ .ok = .{ .root = root, .trees = out.items } };
}

fn treeOf(a: Allocator, items: []const File, at: []const u8, out: *std.array_list.Managed(Block), why: *[]const u8) (error{Refused} || Allocator.Error || tree.Error)![]const u8 {
    var entries = std.array_list.Managed(tree.Entry).init(a);
    var dirs: std.StringArrayHashMapUnmanaged(std.array_list.Managed(File)) = .empty;
    for (items) |f| {
        if (std.mem.indexOfScalar(u8, f.path, '/')) |slash| {
            const g = try dirs.getOrPut(a, f.path[0..slash]);
            if (!g.found_existing) g.value_ptr.* = std.array_list.Managed(File).init(a);
            try g.value_ptr.append(.{ .path = f.path[slash + 1 ..], .mode = f.mode, .blob = f.blob });
        } else try entries.append(.{ .mode = f.mode, .name = f.path, .cid = f.blob });
    }
    for (entries.items, 0..) |e, i| for (entries.items[0..i]) |p| if (std.mem.eql(u8, p.name, e.name)) {
        why.* = try std.fmt.allocPrint(a, "{s}{s}: twice", .{ at, e.name });
        return error.Refused;
    };
    for (dirs.keys(), dirs.values()) |name, sub| {
        for (entries.items) |e| if (std.mem.eql(u8, e.name, name)) {
            why.* = try std.fmt.allocPrint(a, "{s}{s}: a file and a directory", .{ at, name });
            return error.Refused;
        };
        const cid = try treeOf(a, sub.items, try std.fmt.allocPrint(a, "{s}{s}/", .{ at, name }), out, why);
        try entries.append(.{ .mode = .dir, .name = name, .cid = cid });
    }
    const h = try tree.hashTree(a, entries.items);
    try out.append(.{ .cid = h.cid, .bytes = h.object });
    return h.cid;
}

// ---------------------------------------------------------------- the operation

const Err = error{ Refused, Need } || Allocator.Error || tree.Error || error{ NotIpld, Overflow };

const Ctx = struct {
    a: Allocator,
    src: Source,
    why: []const u8 = "",
    /// error.Need: the entries still needed (WP-K6b).
    need: []const []const u8 = &.{},
    /// Blob bodies read, by CID.
    bodies: std.StringHashMap([]const u8),
    blobs: std.array_list.Managed([]const u8),
    blocks: std.array_list.Managed(Block),
    seen: std.StringHashMap(void),

    fn no(c: *Ctx, comptime fmt: []const u8, args: anytype) Err {
        c.why = try std.fmt.allocPrint(c.a, fmt, args);
        return error.Refused;
    }

    fn fmtCid(c: *Ctx, cid: []const u8) ![]const u8 {
        return cidm.format(c.a, cid);
    }

    /// A blob's bytes, read through the source and checked (R6; TS boot.ts:124-140): present, a git
    /// blob object, hashing to its CID. Listed once in `blobs`.
    fn body(c: *Ctx, f: File, where: []const u8) Err![]const u8 {
        if (c.bodies.get(f.blob)) |b| return b;
        const object = (try c.src.get(c.a, f.blob)) orelse return c.no("{s}{s}: blob {s} is not in the source", .{ where, f.path, try c.fmtCid(f.blob) });
        if (!cidm.hashMatches(f.blob, object)) return c.no("{s}{s}: the block does not hash to {s}", .{ where, f.path, try c.fmtCid(f.blob) });
        const b = tree.objectBody(object, "blob") orelse return c.no("{s}{s}: {s} is not a git blob", .{ where, f.path, try c.fmtCid(f.blob) });
        try c.bodies.put(f.blob, b);
        try c.blobs.append(f.blob);
        return b;
    }

    fn add(c: *Ctx, b: Block) !void {
        const g = try c.seen.getOrPut(b.cid);
        if (!g.found_existing) try c.blocks.append(b);
    }

    fn record(c: *Ctx, v: Value) ![]const u8 {
        const b = try cbor.block(c.a, v);
        try c.add(.{ .cid = b.cid, .bytes = b.bytes });
        return b.cid;
    }
};

/// The files at or under `path` in `files`: the file at it, or null; `dir`: whether any is under it.
fn find(files: []const File, path: []const u8) struct { file: ?File, dir: bool } {
    var file: ?File = null;
    var dir = false;
    for (files) |f| {
        if (std.mem.eql(u8, f.path, path)) file = f;
        if (f.path.len > path.len and std.mem.startsWith(u8, f.path, path) and f.path[path.len] == '/') dir = true;
    }
    return .{ .file = file, .dir = dir };
}

/// A JSON file of `files`, read (R10, R11; TS boot.ts:156-165), or null when absent.
fn jsonAt(c: *Ctx, files: []const File, path: []const u8, where: []const u8) Err!?Value {
    const at = find(files, path);
    const f = at.file orelse {
        if (at.dir) return c.no("{s}{s}: not a file", .{ where, path });
        return null;
    };
    switch (try bj.read(c.a, try c.body(f, where))) {
        .ok => |v| return v,
        .bad => |b| return c.no("{s}{s}: {s}", .{ where, path, b }),
    }
}

/// The checked file list (R3, R4) with the ignore rule applied (R5).
fn keptFiles(c: *Ctx, files: []const File, rule: Ignore, where: []const u8) Err![]const File {
    var names = std.StringHashMap(void).init(c.a);
    var out = std.array_list.Managed(File).init(c.a);
    for (files) |f| {
        if (pathProblem(f.path)) |why| return c.no("{s}{s}: {s}", .{ where, f.path, why });
        if (f.mode != .file and f.mode != .exec) return c.no("{s}{s}: mode {s} is not a file's (100644, 100755)", .{ where, f.path, f.mode.text() });
        const g = try names.getOrPut(f.path);
        if (g.found_existing) return c.no("{s}{s}: twice", .{ where, f.path });
        if (!ignored(f.path, rule)) try out.append(f);
    }
    return out.items;
}

const App = struct {
    entry: []const u8,
    files: []const File,
    checked: bm.Checked,
    /// role → program record CID, in the manifest's order.
    programs: []const cbor.Entry,
    tree: []const u8,
    record: []const u8,
};

/// Make an instance's starting blocks and genesis from an image and its apps (the whole of A6's
/// rules; R1-R82). A refusal is `.refused` with the reason; an error is only a failure to allocate.
pub fn plan(a: Allocator, in: Input, src: Source) !Outcome {
    var c = Ctx{
        .a = a,
        .src = src,
        .bodies = std.StringHashMap([]const u8).init(a),
        .blobs = std.array_list.Managed([]const u8).init(a),
        .blocks = std.array_list.Managed(Block).init(a),
        .seen = std.StringHashMap(void).init(a),
    };
    const p = run(&c, in) catch |e| switch (e) {
        error.Refused => return .{ .refused = c.why },
        error.Need => return .{ .need = c.need },
        error.OutOfMemory => return error.OutOfMemory,
        // tree.hashTree's entry checks, dag-cbor's range: every rule before them should have refused.
        else => |x| return .{ .refused = try std.fmt.allocPrint(a, "boot: {s} (a rule the install did not check first)", .{@errorName(x)}) },
    };
    return .{ .ok = p };
}

fn run(c: *Ctx, in: Input) Err!Plan {
    const a = c.a;
    // The instance's facts (R77-R79; rulings Q3, Q7).
    if (!secp.isKey(in.identity)) return c.no("identity: not a public key (33 bytes, 02 or 03 first)", .{});
    // WP-K11 (David, 2026-12-01): the handle rule (isHandle). It applies where an instance is made
    // (here, skein_boot); a genesis already written is not checked again, so an instance that exists
    // still opens and replays (log.isGenesis asks only that its handle be text).
    if (!isHandle(in.handle)) return c.no("handle {s}: one or more of ASCII letters, digits, -, _ and .", .{try q(a, in.handle)});
    if (std.mem.indexOfScalar(u8, in.domain, 0) != null) return c.no("domain: text with no NUL", .{});
    if (in.network) |n| if (!isNetwork(n)) return c.no("network {s}: main, test or regtest", .{try q(a, n)}); // TS src/host/cli.ts:232-235
    if (in.time.sec < 0 or in.time.nsec < 0 or in.time.nsec >= 1_000_000_000) return c.no("time: [sec ≥ 0, 0 ≤ nsec < 10^9]", .{});

    // The image (R3-R12).
    const image = try keptFiles(c, in.image, .image, "image: ");
    for (image) |f| _ = try c.body(f, ""); // R6: every blob the instance holds is read and checked
    if (find(image, "bin").file != null or find(image, "bin").dir) // R8 (TS boot.ts:167)
        return c.no("bin/: gone (skein next): an image's programs come in its apps (etc/apps.json)", .{});
    for ([_][]const u8{ "etc/dispatch.json", "etc/subscriptions.json", "etc/reads.json" }) |g| { // R9 (TS boot.ts:51, :168)
        const at = find(image, g);
        if (at.file != null or at.dir) return c.no("{s}: the old form is gone (skein next) — name the rows in etc/routes.json ({{kind, path | name, role, checks?, recheck?, handler}})", .{g});
    }
    const routes_v = (try jsonAt(c, image, "etc/routes.json", "")) orelse return c.no("etc/routes.json: missing (a system tree names its rows)", .{}); // R10
    var image_rows = switch (try bm.checkRows(a, routes_v, "etc/routes.json")) { // R12
        .ok => |r| r,
        .bad => |b| return c.no("{s}", .{b}),
    };
    const config = switch (try bm.checkConfig(a, try jsonAt(c, image, "etc/config.json", ""))) { // R13-R18
        .ok => |x| x,
        .bad => |b| return c.no("{s}", .{b}),
    };
    const apps_json = switch (try bm.checkImageApps(a, try jsonAt(c, image, "etc/apps.json", ""))) { // R23-R28, R32
        .ok => |x| x,
        .bad => |b| return c.no("{s}", .{b}),
    };

    // Grants and the claim (R19-R22; TS genesis.ts:125-129, :141, boot.ts:223-227).
    const roles = try resolveGrants(a, config.grants);
    const owned = for (roles) |r| {
        if (std.mem.eql(u8, r.role, grants.ROOT)) break r.keys.len > 0;
    } else false;
    const has_claim = for (image_rows) |r| {
        if (isClaimRow(r)) break true;
    } else false;
    if (!owned and !has_claim) return c.no("an image with no root at birth needs a claim row in etc/routes.json: {{\"kind\": \"request\", \"path\": \"/kernel/claim\", \"role\": \"user\", \"handler\": \"kernel.claim\"}}", .{});
    if (owned) {
        var kept = std.array_list.Managed(Value).init(a);
        for (image_rows) |r| if (!isClaimRow(r)) try kept.append(r);
        image_rows = kept.items;
    }
    const image_tree = switch (try buildTree(a, image)) { // R7
        .ok => |t| t,
        .bad => |b| return c.no("image: {s}", .{b}),
    };
    for (image_tree.trees) |t| try c.add(t);

    // The install entries (R25-R31; rulings Q6: an entry inside the image is read from the image).
    // First every entry's form, then (WP-K6b, ruling Q1) the outside entries whose files were not
    // given are answered as still needed — before any app is read — then each app is read.
    const Entry = struct { entry: []const u8, key: []const u8, given: ?AppFiles, inside: ?[]const File };
    var entries = std.array_list.Managed(Entry).init(a);
    var need = std.array_list.Managed([]const u8).init(a);
    for (apps_json.install) |ev| {
        const entry = Value.str(ev) orelse return c.no("etc/apps.json: {{url, hash}}: a release tarball is not in step 1 (give the app's directory)", .{}); // R26
        const key = try bm.normalise(a, entry);
        for (entries.items) |e| if (std.mem.eql(u8, e.key, key)) return c.no("etc/apps.json: {s} listed twice", .{key}); // R28
        const given = for (in.apps) |x| {
            if (std.mem.eql(u8, x.entry, entry)) break x;
        } else null;
        var inside: ?[]const File = null;
        if (insideImage(key)) {
            if (given != null) return c.no("apps: {s} is inside the image: its files are the image's (give only entries outside it)", .{entry});
            var sub = std.array_list.Managed(File).init(a);
            for (image) |f| {
                const rel = if (std.mem.eql(u8, key, ".")) f.path else if (f.path.len > key.len and std.mem.startsWith(u8, f.path, key) and f.path[key.len] == '/') f.path[key.len + 1 ..] else continue;
                if (!ignored(rel, .app)) try sub.append(.{ .path = rel, .mode = f.mode, .blob = f.blob });
            }
            if (sub.items.len == 0) return c.no("etc/apps.json: {s} is not a directory of the image", .{entry}); // R29 (TS boot.ts:274)
            inside = sub.items;
        } else if (given == null) try need.append(entry); // R29 (A6; WP-K6b Q1: answered, not refused)
        try entries.append(.{ .entry = entry, .key = key, .given = given, .inside = inside });
    }
    for (in.apps) |x| { // R30
        const listed = for (apps_json.install) |ev| {
            if (Value.str(ev)) |s| if (std.mem.eql(u8, s, x.entry)) break true;
        } else false;
        if (!listed) return c.no("args malformed: apps: {s} is not an entry of the image's etc/apps.json", .{x.entry});
    }
    if (need.items.len > 0) {
        c.need = need.items;
        return error.Need;
    }
    var apps = std.array_list.Managed(App).init(a);
    for (entries.items) |e| {
        const entry = e.entry;
        var files: []const File = undefined;
        const where = try std.fmt.allocPrint(a, "{s}: ", .{entry});
        if (e.inside) |sub| {
            files = sub;
        } else {
            files = try keptFiles(c, e.given.?.files, .app, where);
            for (files) |f| _ = try c.body(f, where); // R6
        }
        try apps.append(try readApp(c, entry, files, where));
    }

    // Installing each, against the instance as its genesis will stand (R64-R72).
    var rows = std.array_list.Managed(Value).init(a);
    try rows.appendSlice(image_rows);
    var chain_app: ?usize = null;
    for (apps.items, 0..) |x, i| {
        for (apps.items[0..i]) |p| if (std.mem.eql(u8, p.checked.name, x.checked.name)) return c.no("app {s} installed twice (by {s} and {s})", .{ x.checked.name, p.entry, x.entry }); // R65
        if (std.mem.eql(u8, x.checked.name, "chain")) chain_app = i;
    }
    for (apps.items, 0..) |x, i| {
        for (x.checked.requires) |r| { // R64 (TS plan.ts:211-218)
            const met = for (apps.items[0..i]) |p| {
                if (p.checked.provided(r)) break true;
            } else false;
            if (!met) return c.no("{s}: requires {s}: no installed app provides it", .{ x.checked.name, r });
        }
        for (x.checked.routes) |r| {
            for (try bm.refsOf(a, r)) |ref| try refCheck(c, apps.items, i, chain_app, ref, r, x.checked.asks("chain")); // R67
            try keyCheck(c, rows.items, r, "row"); // R68
            try rows.append(r); // R71
        }
    }
    // Root's own rows (R73-R76; TS boot.ts:292-297, plan.ts:344-356).
    const own = switch (try bm.checkRows(a, .{ .array = apps_json.routes }, "etc/apps.json: routes")) {
        .ok => |r| r,
        .bad => |b| return c.no("{s}", .{b}),
    };
    for (own) |r| {
        try keyCheck(c, rows.items, r, "etc/apps.json: routes:");
        const h = Value.str(r.get("handler")) orelse "";
        const owner: ?usize = if (dispatch.fnRef(h)) |f| appIndex(apps.items, f.app) else null;
        for (try bm.refsOf(a, r)) |ref| {
            if (std.mem.startsWith(u8, ref, "kernel.")) continue;
            try refCheck(c, apps.items, null, chain_app, ref, r, if (owner) |o| apps.items[o].checked.asks("chain") else false);
        }
        try rows.append(r);
    }

    // The genesis (R80-R82; TS genesis.ts:140-154).
    var g = cbor.MapBuilder.init(a);
    try g.put("kind", cbor.string("genesis"));
    try g.put("identity", .{ .bytes = in.identity });
    try g.put("handle", cbor.string(in.handle));
    try g.put("domain", cbor.string(in.domain));
    try g.put("routes", .{ .array = rows.items });
    var gr = cbor.MapBuilder.init(a);
    for (roles) |r| if (r.keys.len > 0) {
        const ks = try a.alloc(Value, r.keys.len);
        for (r.keys, ks) |k, *o| o.* = .{ .bytes = k };
        try gr.put(r.role, .{ .array = ks });
    };
    if (gr.list.items.len > 0) try g.put("grants", gr.value());
    var calls = cbor.MapBuilder.init(a);
    var services = cbor.MapBuilder.init(a);
    for (apps.items) |x| { // R70 (TS plan.ts:103-108, boot.ts:302-312)
        if (x.checked.calls) |cs| {
            var by = cbor.MapBuilder.init(a);
            for (cs.map) |e| {
                var names = std.array_list.Managed([]const u8).init(a);
                if (Value.str(e.value)) |s| try names.append(s) else for (e.value.array) |n| try names.append(n.string);
                try by.put(e.key, try sortedSet(a, names.items));
            }
            if (by.list.items.len > 0) try calls.put(x.checked.name, by.value());
        }
        if (x.checked.services.len > 0) try services.put(x.checked.name, try sortedSet(a, x.checked.services));
    }
    if (calls.list.items.len > 0) try g.put("calls", calls.value());
    if (services.list.items.len > 0) try g.put("services", services.value());
    // R81 (rulings Q3, Q4): the image's config defaults, the network over them; nothing else.
    var defaults = cbor.MapBuilder.init(a);
    for (config.defaults) |e| try defaults.put(e.key, e.value);
    if (in.network) |n| try defaults.put("walletNetwork", cbor.string(n));
    if (defaults.list.items.len > 0) try g.put("defaults", defaults.value());
    try g.put("tree", cbor.cidv(image_tree.root));
    var hs = cbor.MapBuilder.init(a);
    for (apps.items) |x| try hs.put(try std.fmt.allocPrint(a, "{s}/app", .{x.checked.name}), cbor.cidv(x.record)); // R69
    if (hs.list.items.len > 0) try g.put("heads", hs.value());
    const genesis = g.value();
    if (!logm.isGenesis(genesis)) return c.no("the genesis is not one the kernel takes (log.zig isGenesis): a rule the install did not check first", .{});
    const genesis_cid = try c.record(genesis);

    var e = cbor.MapBuilder.init(a);
    try e.put("kind", cbor.string("log"));
    try e.put("prev", .null);
    try e.put("n", cbor.int(0));
    const t = try a.alloc(Value, 2);
    t[0] = cbor.int(in.time.sec);
    t[1] = cbor.int(in.time.nsec);
    try e.put("time", .{ .array = t });
    try e.put("genesis", cbor.cidv(genesis_cid));

    const names = try a.alloc([]const u8, apps.items.len);
    for (apps.items, names) |x, *n| n.* = x.checked.name;
    return .{
        .blobs = c.blobs.items,
        .blocks = c.blocks.items,
        .genesis = genesis,
        .genesis_cid = genesis_cid,
        .entry = e.value(),
        .tree = image_tree.root,
        .apps = names,
        .own_chain = chain_app != null,
    };
}

fn q(a: Allocator, s: []const u8) ![]u8 {
    return @import("json.zig").quoted(a, s);
}

/// WP-K11: a handle (the name in `/@<handle>/…`) is one or more of ASCII letters, digits, `-`, `_` and
/// `.`: no URL character, no white space, no `/` (so it is also a watcher id the chain node takes,
/// `<handle>/<callback>`).
fn isHandle(h: []const u8) bool {
    if (h.len == 0) return false;
    for (h) |b| if (!(std.ascii.isAlphanumeric(b) or b == '-' or b == '_' or b == '.')) return false;
    return true;
}

fn isNetwork(n: []const u8) bool {
    for ([_][]const u8{ "main", "test", "regtest" }) |x| if (std.mem.eql(u8, x, n)) return true;
    return false;
}

/// TS genesis.ts:122: the kernel's claim row.
fn isClaimRow(r: Value) bool {
    return std.mem.eql(u8, Value.str(r.get("handler")) orelse "", "kernel.claim");
}

/// An entry's normalised path names a directory inside the image (ruling Q6): not absolute and not
/// above it.
fn insideImage(key: []const u8) bool {
    if (key.len > 0 and key[0] == '/') return false;
    return !(std.mem.eql(u8, key, "..") or std.mem.startsWith(u8, key, "../"));
}

fn appIndex(apps: []const App, name: []const u8) ?usize {
    for (apps, 0..) |x, i| if (std.mem.eql(u8, x.checked.name, name)) return i;
    return null;
}

/// R19 (TS genesis.ts:125-129): per role its keys once each, in byte order.
fn resolveGrants(a: Allocator, rk: []const bm.RoleKeys) ![]const bm.RoleKeys {
    var out = std.array_list.Managed(bm.RoleKeys).init(a);
    for (rk) |r| {
        var keys = std.array_list.Managed([]const u8).init(a);
        for (r.keys) |k| {
            const dup = for (keys.items) |x| {
                if (std.mem.eql(u8, x, k)) break true;
            } else false;
            if (!dup) try keys.append(k);
        }
        std.mem.sort([]const u8, keys.items, {}, lessBytes);
        try out.append(.{ .role = r.role, .keys = keys.items });
    }
    return out.items;
}

fn lessBytes(_: void, x: []const u8, y: []const u8) bool {
    return std.mem.order(u8, x, y) == .lt;
}

/// A list of names once each, in byte order (R70; J5: TS sorted in UTF-16 order).
fn sortedSet(a: Allocator, names: []const []const u8) !Value {
    var xs = std.array_list.Managed([]const u8).init(a);
    for (names) |n| {
        const dup = for (xs.items) |x| {
            if (std.mem.eql(u8, x, n)) break true;
        } else false;
        if (!dup) try xs.append(n);
    }
    std.mem.sort([]const u8, xs.items, {}, lessBytes);
    const out = try a.alloc(Value, xs.items.len);
    for (xs.items, out) |x, *o| o.* = cbor.string(x);
    return .{ .array = out };
}

/// R68, R74: a row's key not already held by an earlier row of the genesis (J12: every key once).
fn keyCheck(c: *Ctx, held: []const Value, r: Value, what: []const u8) Err!void {
    const k = bm.Key.of(r);
    for (held) |p| if (k.same(bm.Key.of(p))) {
        const h = Value.str(p.get("handler")) orelse "";
        const who = if (dispatch.fnRef(h)) |f| (if (std.mem.eql(u8, f.app, "kernel")) "the kernel or root's own" else try std.fmt.allocPrint(c.a, "app {s}", .{f.app})) else "the kernel or root's own";
        return c.no("{s} {s}: {s} has it", .{ what, try k.show(c.a), who });
    };
}

/// R67, R75 (TS plan.ts:150-157, :344-356; ruling Q1): a function reference names the row's own
/// app, an app installed by an earlier entry (`self` null: any app of the image: root's own rows),
/// or the app `chain` wherever the image installs it; with no app `chain`, `chain.<fn>` is the
/// chain service's, accepted only when the row's app asks `services: ["chain"]`. A role is an own
/// key of the app's programs (J1); "<app>.<fn>" needs exactly one program.
fn refCheck(c: *Ctx, apps: []const App, self: ?usize, chain_app: ?usize, ref: []const u8, row: Value, asks_chain: bool) Err!void {
    const f = dispatch.fnRef(ref) orelse return; // the row rule refused it already
    const key = try bm.Key.of(row).show(c.a);
    var target: ?usize = null;
    if (self) |s| {
        if (std.mem.eql(u8, apps[s].checked.name, f.app)) return; // its own: checked with the manifest (R51)
        for (apps[0..s], 0..) |x, i| if (std.mem.eql(u8, x.checked.name, f.app)) {
            target = i;
        };
    } else target = appIndex(apps, f.app);
    if (target == null and std.mem.eql(u8, f.app, "chain")) {
        if (chain_app) |ci| target = ci else if (asks_chain) return else return c.no("row {s}: {s}: no app chain is installed, and the row's app does not ask the chain service (services: [\"chain\"])", .{ key, ref });
    }
    const t = target orelse return c.no("row {s}: {s}: no app {s} is installed", .{ key, ref, f.app });
    const x = apps[t];
    if (std.mem.indexOfScalar(u8, f.func, '.')) |dot| {
        if (!x.checked.hasProgram(f.func[0..dot])) return c.no("row {s}: {s}: app {s} has no program {s}", .{ key, ref, f.app, f.func[0..dot] });
    } else if (x.checked.programs.len != 1) return c.no("row {s}: {s}: app {s} has several programs: name <app>.<role>.<fn>", .{ key, ref, f.app });
}

/// One app: its manifest checked, its programs' records and modules, its tree, its record
/// (R33-R63, R66; TS plan.ts:39-57, :176-205, :222-228).
fn readApp(c: *Ctx, entry: []const u8, files: []const File, where: []const u8) Err!App {
    const a = c.a;
    const mv = (try jsonAt(c, files, "etc/app.json", where)) orelse return c.no("{s}no etc/app.json (an app is a tree with a manifest: docs/APPS.md §2)", .{where}); // R34
    const paths = try a.alloc([]const u8, files.len);
    for (files, paths) |f, *p| p.* = f.path;
    const checked = switch (try bm.checkManifest(a, mv, paths)) {
        .ok => |x| x,
        .bad => |b| return c.no("{s}{s}", .{ where, b }),
    };
    const at = switch (try buildTree(a, files)) {
        .ok => |t| t,
        .bad => |b| return c.no("{s}{s}", .{ where, b }),
    };
    for (at.trees) |t| try c.add(t);

    var programs = std.array_list.Managed(cbor.Entry).init(a);
    for (checked.programs) |p| {
        const file = find(files, p.path).file.?;
        const bytes = try c.body(file, where);
        var module: []const u8 = undefined;
        var module_bytes: []const u8 = undefined;
        switch (p.kind) {
            .wasm => { // R59 (TS plan.ts:182-186; programs.ts:14-24)
                if (!isWasm(bytes)) return c.no("{s}{s}: not a wasm module or component", .{ where, p.path });
                module = try cidm.ofRaw(a, bytes);
                module_bytes = bytes;
            },
            .cid => { // R60 (TS plan.ts:187-195; ruling Q5)
                const text = trimJs(bytes);
                module = cidm.parse(a, text) catch return c.no("{s}{s}: not a CID: {s}", .{ where, p.path, try q(a, text) });
                if (cidm.codecOf(module) != cidm.RAW) return c.no("{s}{s}: {s} is not a raw module CID", .{ where, p.path, text });
                module_bytes = (try c.src.get(a, module)) orelse return c.no("{s}{s}: module {s} not supplied", .{ where, p.path, text });
                if (!cidm.hashMatches(module, module_bytes)) return c.no("{s}{s}: module {s}: the block does not hash to it", .{ where, p.path, text });
            },
        }
        try c.add(.{ .cid = module, .bytes = module_bytes });
        const meta_path = try std.fmt.allocPrint(a, "bin/{s}.json", .{p.name});
        const meta = (try jsonAt(c, files, meta_path, where));
        const m = switch (try bm.programMeta(a, meta, p.name, meta_path)) { // R62
            .ok => |x| x,
            .bad => |b| return c.no("{s}{s}", .{ where, b }),
        };
        var code = cbor.MapBuilder.init(a);
        try code.put("wasm", cbor.cidv(module));
        var r = cbor.MapBuilder.init(a); // R63 (TS plan.ts:200; programs.ts:34-38)
        try r.put("kind", cbor.string("program"));
        try r.put("name", cbor.string(p.name));
        try r.put("code", code.value());
        try r.put("inputs", m.inputs);
        try r.put("services", m.services);
        try r.put("description", m.description);
        try r.put("app", cbor.string(checked.name));
        try programs.append(.{ .key = p.role, .value = cbor.cidv(try c.record(r.value())) });
    }
    // R66: the app record — the manifest as kept, `programs` → program record CIDs, `tree`.
    var rec = cbor.MapBuilder.init(a);
    for (checked.fields) |e| try rec.put(e.key, e.value);
    try rec.put("programs", .{ .map = programs.items });
    try rec.put("tree", cbor.cidv(at.root));
    return .{ .entry = entry, .files = files, .checked = checked, .programs = programs.items, .tree = at.root, .record = try c.record(rec.value()) };
}

/// A wasm core module or component by its preamble (TS programs.ts:19-24).
fn isWasm(b: []const u8) bool {
    if (b.len < 8 or !std.mem.eql(u8, b[0..4], "\x00asm")) return false;
    return std.mem.eql(u8, b[4..8], "\x01\x00\x00\x00") or std.mem.eql(u8, b[4..8], "\x0d\x00\x01\x00");
}

/// TS's String.prototype.trim (J14): JavaScript whitespace at both ends (heads.isJsSpace).
fn trimJs(s: []const u8) []const u8 {
    const isSpace = @import("heads.zig").isJsSpace;
    var start: usize = 0;
    var view = std.unicode.Utf8View.init(s) catch return s;
    var it = view.iterator();
    while (it.nextCodepointSlice()) |cp| {
        const c = std.unicode.utf8Decode(cp) catch break;
        if (!isSpace(c)) break;
        start += cp.len;
    }
    var end = s.len;
    while (end > start) {
        var i = end - 1;
        while (i > start and (s[i] & 0xc0) == 0x80) i -= 1;
        const c = std.unicode.utf8Decode(s[i..end]) catch break;
        if (!isSpace(c)) break;
        end = i;
    }
    return s[start..end];
}

test {
    _ = bj;
    _ = bm;
    _ = @import("boot_rules_test.zig");
}

// Tests of the install rules (boot_rules.zig, WP-K6a). The cases on disk: the default image
// (images/default) and copies of today's app manifests with stand-in wasm files
// (kernel-zig/test/boot/: overlay, signer, wallet, swap; the chain slice: no app chain, the
// overlay and swap ask the host's chain service). The file lists are made as WP-H5's host will make them: walk a folder,
// skip `.git`, a git blob per file, the mode from the owner's execute bit.
//
// SKEIN_K6A_COMPARE=<dir>: the gated comparison run (wp/K6a-build.md): each sub-directory of <dir>
// is an image, booted with its apps read from disk beside it; what the kernel would hold is printed
// (rows, heads, app and program records, trees, grants, calls, services) to read. Not part of the
// committed assertions.
const std = @import("std");
const cbor = @import("cbor");
const cidm = @import("cid");
const br = @import("boot_rules.zig");
const tree = @import("tree.zig");
const logm = @import("log.zig");
const env = @import("env.zig");
const syscalls = @import("syscalls.zig");
const testing = std.testing;
const Value = cbor.Value;
const Allocator = std.mem.Allocator;

pub const Mem = struct {
    map: std.StringHashMap([]const u8),

    pub fn init(a: Allocator) Mem {
        return .{ .map = std.StringHashMap([]const u8).init(a) };
    }
    pub fn source(m: *Mem) br.Source {
        return .{ .ctx = m, .getFn = get };
    }
    fn get(ctx: *anyopaque, _: Allocator, cid: []const u8) Allocator.Error!?[]const u8 {
        const m: *Mem = @ptrCast(@alignCast(ctx));
        return m.map.get(cid);
    }
    pub fn blob(m: *Mem, a: Allocator, bytes: []const u8) ![]const u8 {
        const h = try tree.hashBlob(a, bytes);
        try m.map.put(h.cid, h.object);
        return h.cid;
    }
};

/// A file list under construction.
pub const Files = struct {
    a: Allocator,
    mem: *Mem,
    list: std.array_list.Managed(br.File),

    pub fn init(a: Allocator, mem: *Mem) Files {
        return .{ .a = a, .mem = mem, .list = std.array_list.Managed(br.File).init(a) };
    }
    pub fn add(f: *Files, path: []const u8, bytes: []const u8) !void {
        try f.list.append(.{ .path = path, .mode = .file, .blob = try f.mem.blob(f.a, bytes) });
    }
    pub fn addAll(f: *Files, files: []const br.File) !void {
        try f.list.appendSlice(files);
    }
    /// Replace (or add) the file at `path`.
    pub fn set(f: *Files, path: []const u8, bytes: []const u8) !void {
        for (f.list.items) |*x| if (std.mem.eql(u8, x.path, path)) {
            x.blob = try f.mem.blob(f.a, bytes);
            return;
        };
        try f.add(path, bytes);
    }
    pub fn items(f: *Files) []const br.File {
        return f.list.items;
    }
};

/// A folder's files as the host hands them (WP-H5): every regular file, `.git` skipped. The test
/// also does not descend into directories the rules drop anyway (node_modules, zig-out,
/// .zig-cache, zig-pkg), only to keep the walk of a real app folder short.
pub fn walkDir(a: Allocator, mem: *Mem, dir_path: []const u8, skip_build: bool) ![]const br.File {
    const io = testing.io;
    var dir = try std.Io.Dir.cwd().openDir(io, dir_path, .{ .iterate = true });
    defer dir.close(io);
    var w = try dir.walkSelectively(a);
    defer w.deinit();
    var out = std.array_list.Managed(br.File).init(a);
    while (try w.next(io)) |e| {
        switch (e.kind) {
            .directory => {
                const b = e.basename;
                if (std.mem.eql(u8, b, ".git")) continue;
                if (skip_build and (std.mem.eql(u8, b, "node_modules") or std.mem.eql(u8, b, "zig-out") or std.mem.eql(u8, b, ".zig-cache") or std.mem.eql(u8, b, "zig-pkg"))) continue;
                try w.enter(io, e);
            },
            .file => {
                const bytes = try e.dir.readFileAlloc(io, e.basename, a, .unlimited);
                const st = try e.dir.statFile(io, e.basename, .{});
                const exec = st.permissions.toMode() & 0o100 != 0;
                try out.append(.{ .path = try a.dupe(u8, e.path), .mode = if (exec) .exec else .file, .blob = try mem.blob(a, bytes) });
            },
            else => {},
        }
    }
    return out.items;
}

pub const identity = [_]u8{0x02} ++ [_]u8{0x11} ** 32;

fn boot(a: Allocator, mem: *Mem, img_files: []const br.File, apps: []const br.AppFiles) !br.Outcome {
    return br.plan(a, .{ .image = img_files, .apps = apps, .identity = &identity, .handle = "a", .time = .{ .sec = 1764547200, .nsec = 5 } }, mem.source());
}

fn ok(out: br.Outcome) !br.Plan {
    return switch (out) {
        .ok => |p| p,
        .refused => |r| {
            std.debug.print("unexpected refusal: {s}\n", .{r});
            return error.TestUnexpectedResult;
        },
        .need => |n| {
            std.debug.print("unexpected need: {d} entries\n", .{n.len});
            return error.TestUnexpectedResult;
        },
    };
}

fn refused(out: br.Outcome, want: []const u8) !void {
    switch (out) {
        .ok, .need => {
            std.debug.print("expected a refusal naming {s}\n", .{want});
            return error.TestUnexpectedResult;
        },
        .refused => |r| if (std.mem.indexOf(u8, r, want) == null) {
            std.debug.print("refusal:\n{s}\ndoes not name: {s}\n", .{ r, want });
            return error.TestUnexpectedResult;
        },
    }
}

fn keysOf(a: Allocator, p: br.Plan) ![]const []const u8 {
    const rows = p.genesis.get("routes").?.array;
    const out = try a.alloc([]const u8, rows.len);
    for (rows, out) |r, *o| {
        const k = @import("boot_manifest.zig").Key.of(r);
        o.* = try k.show(a);
    }
    return out;
}

fn expectKeys(a: Allocator, p: br.Plan, want: []const []const u8) !void {
    const got = try keysOf(a, p);
    if (got.len != want.len) {
        std.debug.print("rows: {s}\n", .{try std.mem.join(a, " | ", got)});
        return error.TestUnexpectedResult;
    }
    for (got, want) |g, w| try testing.expectEqualStrings(w, g);
}

fn expectNames(want: []const []const u8, got: []const []const u8) !void {
    try testing.expectEqual(want.len, got.len);
    for (want, got) |w, g| try testing.expectEqualStrings(w, g);
}

fn blockOf(p: br.Plan, cid: []const u8) ?[]const u8 {
    for (p.blocks) |b| if (std.mem.eql(u8, b.cid, cid)) return b.bytes;
    return null;
}

fn recordOf(a: Allocator, p: br.Plan, cid: []const u8) !Value {
    return cbor.decode(a, blockOf(p, cid) orelse return error.TestUnexpectedResult);
}

fn hexCid(a: Allocator, c: []const u8) ![]const u8 {
    return std.fmt.allocPrint(a, "{x}", .{tree.gitDigest(c).?});
}

const kernel_rows = [_][]const u8{ "path /kernel/objects", "path /kernel/head", "path /kernel/route", "path /kernel/grant", "path /kernel/claim", "path /.well-known/auth" };

/// The default image's files plus `etc/apps.json` = `apps_json` (if any).
pub fn image(a: Allocator, mem: *Mem, apps_json: ?[]const u8) !Files {
    var f = Files.init(a, mem);
    try f.addAll(try walkDir(a, mem, "../images/default", false));
    if (apps_json) |j| try f.set("etc/apps.json", j);
    return f;
}

pub fn fixture(a: Allocator, mem: *Mem, name: []const u8) ![]const br.File {
    return walkDir(a, mem, try std.fmt.allocPrint(a, "test/boot/{s}", .{name}), false);
}

pub fn entry(a: Allocator, mem: *Mem, name: []const u8) !br.AppFiles {
    return .{ .entry = try std.fmt.allocPrint(a, "../{s}", .{name}), .files = try fixture(a, mem, name) };
}

// ---------------------------------------------------------------- the cases on disk

test "boot: the default image alone — its git tree, the six kernel rows, no apps (R7, R12, R21, R80-R82)" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    var mem = Mem.init(a);
    var img = try image(a, &mem, null);
    const p = try ok(try boot(a, &mem, img.items(), &.{}));
    // The git tree id of images/default (git rev-parse HEAD:images/default while the image is unchanged).
    try testing.expectEqualStrings("bc25e6c54c1c21fe61ca1c50ae05eb9e4680b0db", try hexCid(a, p.tree));
    try expectKeys(a, p, &kernel_rows);
    for ([_][]const u8{ "grants", "calls", "services", "heads", "defaults" }) |k| try testing.expect(p.genesis.get(k) == null);
    try testing.expect(logm.isGenesis(p.genesis));
    // Kernel-app stage 4: no entry; the boot call's time is the first step's.
    try testing.expectEqual(syscalls.Stamp{ .sec = 1764547200, .nsec = 5 }, p.time);
    try testing.expectEqual(@as(usize, 0), p.apps.len);
    try testing.expectEqual(@as(usize, 3), p.blobs.len);
    // Deterministic: the same inputs, the same genesis.
    const p2 = try ok(try boot(a, &mem, img.items(), &.{}));
    try testing.expectEqualSlices(u8, p.genesis_cid, p2.genesis_cid);
    // The host's domain and network are no instance's facts (FORMAT 18).
    for ([_][]const u8{ "domain", "network" }) |k| try testing.expect(p.genesis.get(k) == null);
    var named = cbor.MapBuilder.init(a);
    for (p.genesis.map) |e| try named.put(e.key, e.value);
    try named.put("domain", cbor.string("localhost"));
    try testing.expect(!logm.isGenesis(named.value())); // a genesis naming a domain is refused
}

test "boot: the overlay as it is today — after the chain app, its submit row naming chain.beef and its own door; the chain app asks the chain service (R64, R67)" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    var mem = Mem.init(a);
    const chain = try entry(a, &mem, "chain");
    const overlay = try entry(a, &mem, "overlay");
    // Alone, its rows name an app not installed.
    var alone = try image(a, &mem, "{\"install\": [\"../overlay\"]}");
    try refused(try boot(a, &mem, alone.items(), &.{overlay}), "chain.beef: no app chain is installed");
    var img = try image(a, &mem, "{\"install\": [\"../chain\", \"../overlay\"]}");
    const p = try ok(try boot(a, &mem, img.items(), &.{ chain, overlay }));
    const keys = try keysOf(a, p);
    try testing.expectEqual(@as(usize, 6 + 4 + 10), keys.len);
    try testing.expectEqualStrings("path /chain/proof/ prefix", keys[6]);
    try testing.expectEqualStrings("path /overlay/submit", keys[6 + 4]);
    try testing.expectEqualStrings("path /overlay/getDocumentationForLookupServiceProvider", keys[keys.len - 1]);
    const rec = try recordOf(a, p, p.genesis.get("heads").?.get("overlay/app").?.cid);
    try testing.expectEqual(@as(usize, 4), rec.get("programs").?.map.len);
    try expectNames(&.{ "chain", "overlay" }, p.apps);
    const svc = p.genesis.get("services").?;
    try testing.expectEqual(@as(usize, 1), svc.map.len);
    try testing.expectEqualStrings("chain", svc.map[0].key);
    try testing.expectEqualStrings("chain", svc.map[0].value.array[0].string);
}

test "boot: calls and services — chain, signer, wallet and the swap app with a root row (R55, R56, R64, R70, R73-R76)" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    var mem = Mem.init(a);
    const apps = [_]br.AppFiles{ try entry(a, &mem, "chain"), try entry(a, &mem, "signer"), try entry(a, &mem, "wallet"), try entry(a, &mem, "swap") };
    var img = try image(a, &mem,
        \\{"install": ["../chain", "../signer", "../wallet", "../swap"],
        \\ "routes": [{"kind": "read", "path": "/", "prefix": true, "role": "anyone", "handler": "amm.config.serve"}]}
    );
    const p = try ok(try boot(a, &mem, img.items(), &apps));
    try expectNames(&.{ "chain", "signer", "wallet", "amm" }, p.apps);
    const calls = p.genesis.get("calls").?;
    try testing.expectEqualStrings("*", calls.get("amm").?.get("signer").?.array[0].string);
    try testing.expectEqualStrings("bsv", calls.get("amm").?.get("wallet").?.array[0].string);
    try testing.expectEqualStrings("signer", p.genesis.get("services").?.get("signer").?.array[0].string);
    try testing.expectEqualStrings("chain", p.genesis.get("services").?.get("chain").?.array[0].string);
    try testing.expect(p.genesis.get("services").?.get("amm") == null);
    const keys = try keysOf(a, p);
    try testing.expectEqualStrings("path / prefix", keys[keys.len - 1]);
    // The swap image's root row as it is (open-exchange image/swap etc/apps.json): its handler's
    // settings `root` and `index` install, and reach the genesis row unchanged.
    const swap_row =
        \\{"kind": "read", "path": "/", "prefix": true, "role": "anyone", "handler": "amm.config.serve", "root": "www", "index": "index.html"}
    ;
    var with = try image(a, &mem, "{\"install\": [\"../chain\", \"../signer\", \"../wallet\", \"../swap\"], \"routes\": [" ++ swap_row ++ "]}");
    const pw = try ok(try boot(a, &mem, with.items(), &apps));
    const rows = pw.genesis.get("routes").?.array;
    const last = rows[rows.len - 1];
    try testing.expectEqualStrings("www", Value.str(last.get("root")).?);
    try testing.expectEqualStrings("index.html", Value.str(last.get("index")).?);
    const written = (try @import("boot_json.zig").read(a, swap_row)).ok;
    try testing.expectEqualSlices(u8, try cbor.encode(a, written), try cbor.encode(a, last));
    // A root row naming an app not installed; the swap app without the wallet it requires.
    var none = try image(a, &mem,
        \\{"install": ["../signer"], "routes": [{"kind": "read", "path": "/x", "role": "anyone", "handler": "amm.config.serve"}]}
    );
    try refused(try boot(a, &mem, none.items(), apps[1..2]), "row path /x: amm.config.serve: no app amm is installed");
    var short = try image(a, &mem, "{\"install\": [\"../chain\", \"../signer\", \"../swap\"]}");
    try refused(try boot(a, &mem, short.items(), &.{ apps[0], apps[1], apps[3] }), "amm: requires wallet/1");
}

// ---------------------------------------------------------------- an app made in memory

/// An app's files: etc/app.json = `manifest`, and a stand-in wasm at each of `bins`.
pub fn app(a: Allocator, mem: *Mem, manifest: []const u8, bins: []const []const u8) ![]const br.File {
    var f = Files.init(a, mem);
    try f.add("etc/app.json", manifest);
    for (bins) |b| try f.add(b, "\x00asm\x01\x00\x00\x00");
    return f.list.items;
}

const one_app =
    \\{"kind": "app", "name": "x", "version": "1.0.0", "programs": {"main": "bin/main.wasm"},
    \\ "routes": [{"kind": "request", "path": "/x/do", "role": "user", "handler": "x.do"}]}
;

/// The default image installing one app `../x` with `manifest`.
fn bootOne(a: Allocator, mem: *Mem, manifest: []const u8, bins: []const []const u8) !br.Outcome {
    var img = try image(a, mem, "{\"install\": [\"../x\"]}");
    return boot(a, mem, img.items(), &.{.{ .entry = "../x", .files = try app(a, mem, manifest, bins) }});
}

fn manifestWith(a: Allocator, extra: []const u8) ![]const u8 {
    return std.fmt.allocPrint(a,
        \\{{"kind": "app", "name": "x", "version": "1.0.0", "programs": {{"main": "bin/main.wasm"}}{s}}}
    , .{extra});
}

test "boot: calls folded per callee, once each, in byte order; '*' a name (R70; J5)" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    var mem = Mem.init(a);
    const p = try ok(try bootOne(a, &mem, try manifestWith(a, ", \"calls\": {\"signer\": [\"b\", \"a\", \"b\", \"\xc3\xa9\", \"Z\"], \"wallet\": \"*\"}, \"services\": [\"signer\", \"signer\"]"), &.{"bin/main.wasm"}));
    const s = p.genesis.get("calls").?.get("x").?.get("signer").?.array;
    try testing.expectEqual(@as(usize, 4), s.len);
    for ([_][]const u8{ "Z", "a", "b", "\xc3\xa9" }, s) |w, g| try testing.expectEqualStrings(w, g.string);
    try testing.expectEqualStrings("*", p.genesis.get("calls").?.get("x").?.get("wallet").?.array[0].string);
    try testing.expectEqual(@as(usize, 1), p.genesis.get("services").?.get("x").?.array.len);
}

test "boot: the manifest's refusals (R36-R58)" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    var mem = Mem.init(a);
    const bins = [_][]const u8{"bin/main.wasm"};
    const cases = [_][2][]const u8{
        .{ "[]", "not a JSON object" },
        .{ "{\"kind\": \"lib\", \"name\": \"x\", \"version\": \"1.0.0\", \"programs\": {}}", "kind: want \"app\"" },
        .{ "{\"kind\": \"app\", \"name\": \"X\", \"version\": \"1.0.0\", \"programs\": {}}", "name: \"X\" is not a name" },
        .{ "{\"kind\": \"app\", \"name\": \"grants\", \"version\": \"1.0.0\", \"programs\": {}}", "name: grants is the kernel's" },
        .{ "{\"kind\": \"app\", \"name\": \"x\", \"version\": \"1.0\", \"programs\": {}}", "version: not semver" },
        .{ "{\"kind\": \"app\", \"name\": \"x\", \"version\": \"1.0.0-\", \"programs\": {}}", "version: not semver" },
        .{ "{\"kind\": \"app\", \"name\": \"x\", \"version\": \"1.0.0\"}", "programs: want" },
        .{ "{\"kind\": \"app\", \"name\": \"x\", \"version\": \"1.0.0\", \"programs\": {\"main\": \"bin/main.sh\"}}", "programs.main: \"bin/main.sh\" is not bin/<x>.wasm" },
        .{ "{\"kind\": \"app\", \"name\": \"x\", \"version\": \"1.0.0\", \"programs\": {\"main\": \"bin/other.wasm\"}}", "programs.main: bin/other.wasm is not in the tree" },
        .{ "{\"kind\": \"app\", \"name\": \"x\", \"version\": \"1.0.0\", \"programs\": {\"Main\": \"bin/main.wasm\"}}", "programs: \"Main\" is not a role name" },
        .{ try manifestWith(a, ", \"description\": 5"), "description: not text" },
        .{ try manifestWith(a, ", \"config\": []"), "config: not a map" },
        .{ try manifestWith(a, ", \"start\": {}"), "start: gone" },
        .{ try manifestWith(a, ", \"handler\": \"x\""), "handler: the form before #77 is gone" },
        .{ try manifestWith(a, ", \"color\": 1"), "color: not a field of an app manifest" },
        .{ try manifestWith(a, ", \"roles\": {\"root\": \"x\"}"), "roles: \"root\" is not a role name of the app's" },
        .{ try manifestWith(a, ", \"roles\": {\"op\": 1}"), "roles.op: want text" },
        .{ try manifestWith(a, ", \"routes\": {}"), "routes: not a list" },
        .{ try manifestWith(a, ", \"routes\": [{\"kind\": \"request\", \"path\": \"/x/a\", \"role\": \"user\", \"handler\": \"x.a\", \"transport\": \"http\"}]"), "routes[0]: transport: gone" },
        .{ try manifestWith(a, ", \"routes\": [{\"kind\": \"mail\", \"handler\": \"x.a\"}]"), "routes[0]: kind \"mail\": want request, read or event" },
        .{ try manifestWith(a, ", \"routes\": [{\"kind\": \"event\", \"name\": \"y/e\", \"handler\": \"x.a\"}]"), "an app's event row takes a name under its own" },
        .{ try manifestWith(a, ", \"routes\": [{\"kind\": \"event\", \"name\": \"x/\", \"handler\": \"x.a\"}]"), "an empty, \".\" or \"..\" segment" },
        .{ try manifestWith(a, ", \"routes\": [{\"kind\": \"event\", \"name\": \"x/a b\", \"handler\": \"x.a\"}]"), "whitespace or a control character" },
        .{ try manifestWith(a, ", \"routes\": [{\"kind\": \"event\", \"name\": \"x/a/../b\", \"handler\": \"x.a\"}]"), "an empty, \".\" or \"..\" segment" },
        .{ try manifestWith(a, ", \"routes\": [{\"kind\": \"request\", \"path\": \"/y/a\", \"role\": \"user\", \"handler\": \"x.a\"}]"), "an app's row takes a path under its own" },
        .{ try manifestWith(a, ", \"routes\": [{\"kind\": \"request\", \"path\": \"/xa\", \"role\": \"user\", \"handler\": \"x.a\"}]"), "an app's row takes a path under its own" },
        .{ try manifestWith(a, ", \"routes\": [{\"kind\": \"request\", \"path\": \"/x/a?b\", \"role\": \"user\", \"handler\": \"x.a\"}]"), "a backslash, NUL, space, query, fragment" },
        .{ try manifestWith(a, ", \"routes\": [{\"kind\": \"request\", \"path\": \"/x/%2E\", \"role\": \"user\", \"handler\": \"x.a\"}]"), "an encoded dot or slash" },
        .{ try manifestWith(a, ", \"routes\": [{\"kind\": \"request\", \"path\": \"/x/a/../b\", \"role\": \"user\", \"handler\": \"x.a\"}]"), "a \".\" or \"..\" segment" },
        .{ try manifestWith(a, ", \"routes\": [{\"kind\": \"request\", \"path\": \"/x//a\", \"role\": \"user\", \"handler\": \"x.a\"}]"), "not in its plain form" },
        .{ try manifestWith(a, ", \"routes\": [{\"kind\": \"request\", \"path\": \"/x/a\", \"role\": \"x.op\", \"handler\": \"x.a\"}]"), "role x.op: not one of this app's declared roles (none)" },
        .{ try manifestWith(a, ", \"routes\": [{\"kind\": \"request\", \"path\": \"/x/a\", \"role\": \"user\", \"handler\": \"y.a\"}]"), "handler \"y.a\": one of this app's functions" },
        .{ try manifestWith(a, ", \"routes\": [{\"kind\": \"request\", \"path\": \"/x/a\", \"role\": \"user\", \"handler\": \"kernel.route\"}]"), "one of this app's functions" },
        .{ try manifestWith(a, ", \"routes\": [{\"kind\": \"request\", \"path\": \"/x/a\", \"handler\": \"x.a\"}]"), "role: every request and read row names its role" },
        .{ try manifestWith(a, ", \"routes\": [{\"kind\": \"request\", \"path\": \"/x/a\", \"role\": \"anyone\", \"handler\": \"x.a\"}]"), "names at least one check" },
        .{ try manifestWith(a, ", \"routes\": [{\"kind\": \"read\", \"path\": \"/x/a\", \"role\": \"user\", \"checks\": [\"x.c\"], \"handler\": \"x.a\"}]"), "a read row has none" },
        .{ try manifestWith(a, ", \"routes\": [{\"kind\": \"request\", \"path\": \"/x/a\", \"role\": \"user\", \"handler\": \"x.other.a\"}]"), "x.other.a: not a function of this app's programs (no role other)" },
        .{ try manifestWith(a, ", \"routes\": [{\"kind\": \"request\", \"path\": \"/x/a\", \"role\": \"user\", \"handler\": \"x.a\"}, {\"kind\": \"read\", \"path\": \"/x/a\", \"role\": \"user\", \"handler\": \"x.b\"}]"), "routes[1]: path /x/a twice" },
        .{ try manifestWith(a, ", \"provides\": [{\"interface\": \"X/1\", \"functions\": {\"f\": {\"writes\": true}}}]"), "provides[0]: interface is not <name>/<major>" },
        .{ try manifestWith(a, ", \"provides\": [{\"interface\": \"x/1\", \"functions\": {}}]"), "functions is a non-empty map" },
        .{ try manifestWith(a, ", \"provides\": [{\"interface\": \"x/1\", \"functions\": {\"1f\": {\"writes\": true}}}]"), "provides[0].x/1.1f: not a function name" },
        .{ try manifestWith(a, ", \"provides\": [{\"interface\": \"x/1\", \"functions\": {\"f\": {}}}]"), "writes (true | false) is required" },
        .{ try manifestWith(a, ", \"provides\": [{\"interface\": \"x/1\", \"functions\": {\"f\": {\"writes\": false, \"args\": {\"a\": \"float\"}}}}]"), "provides[0].x/1.f.args.a: unknown type \"float\"" },
        .{ try manifestWith(a, ", \"provides\": [{\"interface\": \"x/1\", \"functions\": {\"f\": {\"writes\": false, \"answer\": [\"int\", \"int\"]}}}]"), "an array shape names one element shape" },
        .{ try manifestWith(a, ", \"requires\": [\"chain\"]"), "requires: \"chain\" is not <name>/<major>" },
        .{ try manifestWith(a, ", \"calls\": {\"Y\": \"*\"}"), "calls: \"Y\" is not an app's name" },
        .{ try manifestWith(a, ", \"calls\": {\"y\": []}"), "calls.y: want \"*\" or a list of names" },
        .{ try manifestWith(a, ", \"calls\": {\"y\": [\"a\\u0000b\"]}"), "calls.y: want \"*\" or a list of names" },
        .{ try manifestWith(a, ", \"services\": [\"oracle\"]"), "services: a list of kernel services" },
        .{ try manifestWith(a, ", \"services\": \"signer\""), "services: a list of kernel services" },
    };
    for (cases) |cs| refused(try bootOne(a, &mem, cs[0], &bins), cs[1]) catch |e| {
        std.debug.print("case: {s}\n", .{cs[0]});
        return e;
    };
    // plan-ka-kernelcode K-B1: `kernel` is no reserved name any more — an app named kernel is the
    // kernel's own install, its manifest taken as any app's.
    _ = try ok(try bootOne(a, &mem, "{\"kind\": \"app\", \"name\": \"kernel\", \"version\": \"1.0.0\", \"programs\": {\"main\": \"bin/main.wasm\"}}", &bins));
    // Every problem is named at once (R57).
    try refused(try bootOne(a, &mem, "{\"kind\": \"lib\", \"name\": \"x\", \"version\": \"x\", \"programs\": {}}", &bins), "kind: want \"app\"\n  version: not semver");
    // A good one with a declared role, an event row, a three-part handler, and a row carrying its
    // handler's settings (kept unchanged, in the genesis row and in the app record).
    const p = try ok(try bootOne(a, &mem, try manifestWith(a,
        \\, "roles": {"op": "may"}, "routes": [{"kind": "request", "path": "/x", "role": "x.op", "handler": "x.main.a"}, {"kind": "event", "name": "x/e/f", "handler": "x.e"}, {"kind": "read", "path": "/x/", "prefix": true, "role": "anyone", "handler": "x.r", "limit": 5, "opts": {"deep": [1.5, null]}}]
    ), &bins));
    const rows = p.genesis.get("routes").?.array;
    const last = rows[rows.len - 1];
    try testing.expectEqual(@as(i128, 5), last.get("limit").?.int);
    try testing.expectEqual(@as(f64, 1.5), last.get("opts").?.get("deep").?.array[0].float);
    const rec = try recordOf(a, p, p.genesis.get("heads").?.get("x/app").?.cid);
    try testing.expectEqualSlices(u8, try cbor.encode(a, last), try cbor.encode(a, rec.get("routes").?.array[2]));
}

test "boot: an image's own rows keep their handler settings (R12; ruling 2026-12-01 on rows)" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    var mem = Mem.init(a);
    var img = try image(a, &mem, null);
    try img.set("etc/routes.json",
        \\[{"kind": "request", "path": "/kernel/claim", "role": "user", "handler": "kernel.claim", "note": "kept"}]
    );
    const p = try ok(try boot(a, &mem, img.items(), &.{}));
    try testing.expectEqualStrings("kept", Value.str(p.genesis.get("routes").?.array[0].get("note")).?);
}

test "boot: program records — .wasm checked, .cid supplied through the source, bin/<name>.json meta (R59-R63; Q5)" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    var mem = Mem.init(a);
    var img = try image(a, &mem, "{\"install\": [\"../x\"]}");
    const m_cid = "{\"kind\": \"app\", \"name\": \"x\", \"version\": \"1.0.0\", \"programs\": {\"main\": \"bin/main.cid\"}}";
    const module = "\x00asm\x01\x00\x00\x00\x00";
    const raw = try cidm.ofRaw(a, module);
    var f = Files.init(a, &mem);
    try f.add("etc/app.json", m_cid);
    try f.add("bin/main.cid", try std.fmt.allocPrint(a, "  {s}\n", .{try cidm.format(a, raw)}));
    try f.add("bin/main.json", "{\"services\": [\"signer\"], \"description\": \"d\", \"inputs\": null, \"other\": 1}");
    const x = br.AppFiles{ .entry = "../x", .files = f.items() };
    try refused(try boot(a, &mem, img.items(), &.{x}), "module " ++ "b");
    try mem.map.put(raw, module);
    const p = try ok(try boot(a, &mem, img.items(), &.{x}));
    const rec = try recordOf(a, p, p.genesis.get("heads").?.get("x/app").?.cid);
    const prog = try recordOf(a, p, rec.get("programs").?.get("main").?.cid);
    try testing.expectEqualSlices(u8, raw, prog.get("code").?.get("wasm").?.cid);
    try testing.expectEqualStrings("signer", prog.get("services").?.array[0].string);
    try testing.expectEqualStrings("d", prog.get("description").?.string);
    try testing.expect(prog.get("inputs").?.get("message") != null);
    try testing.expectEqualStrings(module, blockOf(p, raw).?);
    // Not a raw CID; not a CID; a module that does not hash; a meta that is not a map; a bad wasm.
    const bad = [_][3][]const u8{
        .{ "bin/main.cid", try cidm.format(a, try cidm.ofDagCbor(a, "x")), "is not a raw module CID" },
        .{ "bin/main.cid", "hello", "not a CID: \"hello\"" },
        .{ "bin/main.json", "[1]", "bin/main.json: not a map" },
        .{ "bin/main.json", "{\"services\": \"signer\"}", "services is a list of text" },
        .{ "bin/main.json", "{\"description\": 5}", "description is text" },
    };
    for (bad) |b| {
        var g = Files.init(a, &mem);
        try g.addAll(f.items());
        try g.set(b[0], b[1]);
        try refused(try boot(a, &mem, img.items(), &.{.{ .entry = "../x", .files = g.items() }}), b[2]);
    }
    const wrong = try cidm.ofRaw(a, "other");
    try mem.map.put(wrong, module);
    var g = Files.init(a, &mem);
    try g.addAll(f.items());
    try g.set("bin/main.cid", try cidm.format(a, wrong));
    try refused(try boot(a, &mem, img.items(), &.{.{ .entry = "../x", .files = g.items() }}), "the block does not hash to it");
    var w = Files.init(a, &mem);
    try w.add("etc/app.json", one_app);
    try w.add("bin/main.wasm", "\x00asm\x02\x00\x00\x00");
    try refused(try boot(a, &mem, img.items(), &.{.{ .entry = "../x", .files = w.items() }}), "bin/main.wasm: not a wasm module or component");
}

test "boot: install across apps — another app's function, twice installed, a key taken, the chain service (R64-R68; Q1)" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    var mem = Mem.init(a);
    const y_m = "{\"kind\": \"app\", \"name\": \"y\", \"version\": \"1.0.0\", \"programs\": {\"p\": \"bin/p.wasm\", \"q\": \"bin/q.wasm\"}, \"provides\": [{\"interface\": \"y/1\", \"functions\": {\"f\": {\"writes\": true}}}]}";
    const y = br.AppFiles{ .entry = "../y", .files = try app(a, &mem, y_m, &.{ "bin/p.wasm", "bin/q.wasm" }) };
    const xm = struct {
        fn m(al: Allocator, row: []const u8) ![]const u8 {
            return std.fmt.allocPrint(al, "{{\"kind\": \"app\", \"name\": \"x\", \"version\": \"1.0.0\", \"programs\": {{\"main\": \"bin/main.wasm\"}}, \"routes\": [{s}]}}", .{row});
        }
    };
    const both = "{\"install\": [\"../y\", \"../x\"]}";
    const cases = [_][2][]const u8{
        .{ "{\"kind\": \"request\", \"path\": \"/x/a\", \"role\": \"user\", \"checks\": [\"y.p.ok\"], \"handler\": \"x.a\"}", "" },
        .{ "{\"kind\": \"request\", \"path\": \"/x/a\", \"role\": \"user\", \"checks\": [\"y.ok\"], \"handler\": \"x.a\"}", "y.ok: app y has several programs" },
        .{ "{\"kind\": \"request\", \"path\": \"/x/a\", \"role\": \"user\", \"checks\": [\"y.constructor.ok\"], \"handler\": \"x.a\"}", "app y has no program constructor" },
        .{ "{\"kind\": \"request\", \"path\": \"/x/a\", \"role\": \"user\", \"checks\": [\"z.ok\"], \"handler\": \"x.a\"}", "z.ok: no app z is installed" },
        .{ "{\"kind\": \"request\", \"path\": \"/x/a\", \"role\": \"user\", \"checks\": [\"x.ok\"], \"recheck\": \"x.ok\", \"handler\": \"x.a\"}", "recheck: a row has none" },
        .{ "{\"kind\": \"request\", \"path\": \"/x/a\", \"role\": \"user\", \"checks\": [\"kernel.beef\"], \"handler\": \"x.a\"}", "kernel.beef: no app kernel is installed" },
    };
    for (cases) |cs| {
        var img = try image(a, &mem, both);
        const x = br.AppFiles{ .entry = "../x", .files = try app(a, &mem, try xm.m(a, cs[0]), &.{"bin/main.wasm"}) };
        const out = try boot(a, &mem, img.items(), &.{ y, x });
        if (cs[1].len == 0) _ = try ok(out) else try refused(out, cs[1]);
    }
    // Only an earlier app's function: y after x.
    var after = try image(a, &mem, "{\"install\": [\"../x\", \"../y\"]}");
    const x1 = br.AppFiles{ .entry = "../x", .files = try app(a, &mem, try xm.m(a, cases[0][0]), &.{"bin/main.wasm"}) };
    try refused(try boot(a, &mem, after.items(), &.{ x1, y }), "y.p.ok: no app y is installed");
    // The chain app's BEEF check, `chain.beef`: an ordinary reference to an app installed earlier
    // (the chain app, which asks the chain service); without it, refused as any other.
    const xs = struct {
        fn m(al: Allocator, check: []const u8) ![]const u8 {
            return std.fmt.allocPrint(al, "{{\"kind\": \"app\", \"name\": \"x\", \"version\": \"1.0.0\", \"programs\": {{\"main\": \"bin/main.wasm\"}}, \"routes\": [{{\"kind\": \"request\", \"path\": \"/x/a\", \"role\": \"user\", \"checks\": [\"{s}\"], \"handler\": \"x.a\"}}]}}", .{check});
        }
    };
    const chain = try entry(a, &mem, "chain");
    const xc = br.AppFiles{ .entry = "../x", .files = try app(a, &mem, try xs.m(a, "chain.beef"), &.{"bin/main.wasm"}) };
    var cimg = try image(a, &mem, "{\"install\": [\"../x\"]}");
    try refused(try boot(a, &mem, cimg.items(), &.{xc}), "chain.beef: no app chain is installed");
    var cboth = try image(a, &mem, "{\"install\": [\"../chain\", \"../x\"]}");
    const pc = try ok(try boot(a, &mem, cboth.items(), &.{ chain, xc }));
    try testing.expectEqualStrings("chain", pc.genesis.get("services").?.get("chain").?.array[0].string);
    try testing.expect(pc.genesis.get("services").?.get("x") == null);
    // The same name twice (R65; J11).
    var twice = try image(a, &mem, "{\"install\": [\"../y\", \"../y2\"]}");
    try refused(try boot(a, &mem, twice.items(), &.{ y, .{ .entry = "../y2", .files = y.files } }), "app y installed twice (by ../y and ../y2)");
    // A key an earlier row holds: an image row at the app's key (R68; J12), identical or not.
    var held = try image(a, &mem, "{\"install\": [\"../x\"]}");
    try held.set("etc/routes.json",
        \\[{"kind": "request", "path": "/kernel/claim", "role": "user", "handler": "kernel.claim"},
        \\ {"kind": "request", "path": "/x/a", "role": "user", "handler": "x.a"}]
    );
    const xa = br.AppFiles{ .entry = "../x", .files = try app(a, &mem, try xm.m(a, "{\"kind\": \"request\", \"path\": \"/x/a\", \"role\": \"user\", \"handler\": \"x.a\"}"), &.{"bin/main.wasm"}) };
    try refused(try boot(a, &mem, held.items(), &.{xa}), "row path /x/a: app x has it");
    // Root's own row at an app's key; twice in its own list.
    var own = try image(a, &mem, "{\"install\": [\"../x\"], \"routes\": [{\"kind\": \"request\", \"path\": \"/x/a\", \"role\": \"user\", \"handler\": \"x.b\"}]}");
    try refused(try boot(a, &mem, own.items(), &.{xa}), "etc/apps.json: routes: path /x/a: app x has it");
    var own2 = try image(a, &mem, "{\"install\": [\"../x\"], \"routes\": [{\"kind\": \"read\", \"path\": \"/p\", \"role\": \"user\", \"handler\": \"x.b\"}, {\"kind\": \"read\", \"path\": \"/p\", \"role\": \"user\", \"handler\": \"x.c\"}]}");
    try refused(try boot(a, &mem, own2.items(), &.{xa}), "etc/apps.json: routes[1]: path /p twice");
}

test "boot: the image's refusals (R8-R30)" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    var mem = Mem.init(a);
    const x = br.AppFiles{ .entry = "../x", .files = try app(a, &mem, one_app, &.{"bin/main.wasm"}) };
    const Case = struct { path: []const u8, bytes: []const u8, want: []const u8 };
    const cases = [_]Case{
        .{ .path = "bin/x.wasm", .bytes = "x", .want = "bin/: gone" },
        .{ .path = "etc/dispatch.json", .bytes = "[]", .want = "etc/dispatch.json: the old form is gone" },
        .{ .path = "etc/reads.json/x", .bytes = "[]", .want = "etc/reads.json: the old form is gone" },
        .{ .path = "etc/routes.json", .bytes = "{}", .want = "etc/routes.json: not a list" },
        .{ .path = "etc/routes.json", .bytes = "[{\"kind\": \"request\", \"path\": \"/x\", \"handler\": \"a.f\"}]", .want = "etc/routes.json[0]: role: every request and read row names its role" },
        .{ .path = "etc/routes.json", .bytes = "[{\"kind\": \"request\", \"path\": \"/kernel/claim\", \"role\": \"user\", \"handler\": \"kernel.claim\"}, {\"kind\": \"request\", \"path\": \"/kernel/claim\", \"role\": \"user\", \"handler\": \"kernel.claim\"}]", .want = "etc/routes.json[1]: path /kernel/claim twice" },
        .{ .path = "etc/routes.json", .bytes = "[1,", .want = "etc/routes.json: not JSON" },
        .{ .path = "etc/config.json", .bytes = "[]", .want = "etc/config.json: not a map" },
        .{ .path = "etc/config.json", .bytes = "{\"feeds\": null}", .want = "etc/config.json: `feeds` gone" },
        .{ .path = "etc/config.json", .bytes = "{\"other\": 1}", .want = "etc/config.json: other: not a field (defaults, grants)" },
        .{ .path = "etc/config.json", .bytes = "{\"defaults\": [\"a\"]}", .want = "defaults is {<name>: <text>}" },
        .{ .path = "etc/config.json", .bytes = "{\"defaults\": {\"a\": 1}}", .want = "defaults is {<name>: <text>}" },
        .{ .path = "etc/config.json", .bytes = "{\"grants\": [[\"02\"]]}", .want = "grants is {<role>: [<identity key, hex>]}" },
        .{ .path = "etc/config.json", .bytes = "{\"grants\": {\"user\": []}}", .want = "grants: \"user\": not a role that is granted" },
        .{ .path = "etc/config.json", .bytes = "{\"grants\": {\"root\": [\"04aa\"]}}", .want = "grants is {<role>" },
        .{ .path = "etc/apps.json", .bytes = "[]", .want = "etc/apps.json: want {install" },
        .{ .path = "etc/apps.json", .bytes = "{\"routes\": []}", .want = "etc/apps.json: want {install" },
        .{ .path = "etc/apps.json", .bytes = "{\"install\": [\"\"]}", .want = "etc/apps.json: want {install" },
        .{ .path = "etc/apps.json", .bytes = "{\"install\": [], \"reads\": []}", .want = "etc/apps.json: reads: gone" },
        .{ .path = "etc/apps.json", .bytes = "{\"install\": [], \"extra\": 1}", .want = "etc/apps.json: extra: not a field (install, routes)" },
        .{ .path = "etc/apps.json", .bytes = "{\"install\": [{\"url\": \"https://x/y.tgz\", \"hash\": \"0000000000000000000000000000000000000000\"}]}", .want = "a release tarball is not in step 1" },
        .{ .path = "etc/apps.json", .bytes = "{\"install\": [{\"url\": \"https://x/y.tgz\", \"hash\": \"00\"}]}", .want = "etc/apps.json: want {install" },
        .{ .path = "etc/apps.json", .bytes = "{\"install\": [\"../x\", \"../x/\"]}", .want = "etc/apps.json: ../x listed twice" },
        .{ .path = "etc/apps.json", .bytes = "{\"install\": [\"../x\", \"../z/../x\"]}", .want = "../x listed twice" },
        .{ .path = "etc/apps.json", .bytes = "{\"install\": [\"apps/w\"]}", .want = "etc/apps.json: apps/w is not a directory of the image" },
        .{ .path = "etc/apps.json", .bytes = "{\"install\": []}", .want = "args malformed: apps: ../x is not an entry" },
        .{ .path = "etc/apps.json", .bytes = "{\"install\": [\"../x\"], \"routes\": {}}", .want = "etc/apps.json: want {install" },
    };
    for (cases) |cs| {
        var img = try image(a, &mem, "{\"install\": [\"../x\"]}");
        try img.set(cs.path, cs.bytes);
        refused(try boot(a, &mem, img.items(), &.{x}), cs.want) catch |e| {
            std.debug.print("case: {s} = {s}\n", .{ cs.path, cs.bytes });
            return e;
        };
    }
    // No etc/routes.json at all; one that is a directory.
    var none = Files.init(a, &mem);
    try none.add("SOUL.md", "x");
    try refused(try boot(a, &mem, none.items(), &.{}), "etc/routes.json: missing");
    try none.add("etc/routes.json/x", "[]");
    try refused(try boot(a, &mem, none.items(), &.{}), "etc/routes.json: not a file");
    // An app with no manifest; a manifest that is not JSON; a duplicate key.
    var img = try image(a, &mem, "{\"install\": [\"../x\"]}");
    try refused(try boot(a, &mem, img.items(), &.{.{ .entry = "../x", .files = try app(a, &mem, "", &.{}) }}), "../x: etc/app.json: not JSON");
    var nf = Files.init(a, &mem);
    try nf.add("README", "x");
    try refused(try boot(a, &mem, img.items(), &.{.{ .entry = "../x", .files = nf.items() }}), "../x: no etc/app.json");
    try refused(try boot(a, &mem, img.items(), &.{.{ .entry = "../x", .files = try app(a, &mem, "{\"kind\": \"app\", \"kind\": \"app\"}", &.{}) }}), "a key twice");
}

test "boot: the files — paths, modes, twice, a file and a directory, missing and bad blobs, the ignore rules (R2-R7)" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    var mem = Mem.init(a);
    const bad_paths = [_][2][]const u8{
        .{ "/etc/x", "absolute" },  .{ "a//b", "an empty segment" },     .{ "a/../b", "a \".\" or \"..\" segment" },
        .{ "./a", "a \".\" or" },   .{ "a/", "an empty segment" },       .{ "a\x00b", "a NUL" },
    };
    for (bad_paths) |bp| {
        var img = try image(a, &mem, null);
        try img.add(bp[0], "x");
        try refused(try boot(a, &mem, img.items(), &.{}), bp[1]);
    }
    var twice = try image(a, &mem, null);
    try twice.add("SOUL.md", "x");
    try twice.add("SOUL.md", "y");
    try refused(try boot(a, &mem, twice.items(), &.{}), "image: SOUL.md: twice");
    var clash = try image(a, &mem, null);
    try clash.add("docs", "x");
    try clash.add("docs/a", "y");
    try refused(try boot(a, &mem, clash.items(), &.{}), "image: docs: a file and a directory");
    var link = try image(a, &mem, null);
    try link.list.append(.{ .path = "l", .mode = .link, .blob = link.list.items[0].blob });
    try refused(try boot(a, &mem, link.items(), &.{}), "mode 120000 is not a file's");
    // A blob the source lacks; bytes that do not hash to the CID; a tree where a blob is named.
    var miss = try image(a, &mem, null);
    try miss.list.append(.{ .path = "gone", .mode = .file, .blob = (try tree.hashBlob(a, "never put")).cid });
    try refused(try boot(a, &mem, miss.items(), &.{}), "gone: blob b");
    var liar = try image(a, &mem, null);
    const lc = (try tree.hashBlob(a, "true")).cid;
    try mem.map.put(lc, "blob 5\x00false");
    try liar.list.append(.{ .path = "liar", .mode = .file, .blob = lc });
    try refused(try boot(a, &mem, liar.items(), &.{}), "liar: the block does not hash to");
    var notblob = try image(a, &mem, null);
    const t = try tree.hashTree(a, &.{});
    try mem.map.put(t.cid, t.object);
    try notblob.list.append(.{ .path = "t", .mode = .file, .blob = t.cid });
    try refused(try boot(a, &mem, notblob.items(), &.{}), "is not a git blob");
    // The ignore rules: the image drops .git and node_modules; an app also zig-out, .zig-cache, zig-pkg.
    var plain = try image(a, &mem, null);
    const p0 = try ok(try boot(a, &mem, plain.items(), &.{}));
    var noisy = try image(a, &mem, null);
    try noisy.add("node_modules/a/b.js", "x");
    try noisy.add("sub/.git/HEAD", "x");
    const p1 = try ok(try boot(a, &mem, noisy.items(), &.{}));
    try testing.expectEqualSlices(u8, p0.tree, p1.tree);
    try noisy.add("zig-out/x", "x");
    try testing.expect(!std.mem.eql(u8, p0.tree, (try ok(try boot(a, &mem, noisy.items(), &.{}))).tree));
    var xa = Files.init(a, &mem);
    try xa.addAll(try app(a, &mem, one_app, &.{"bin/main.wasm"}));
    var xb = Files.init(a, &mem);
    try xb.addAll(xa.items());
    try xb.add("zig-out/bin/x", "x");
    try xb.add("src/.zig-cache/o", "x");
    try xb.add("zig-pkg", "a file named zig-pkg");
    var img = try image(a, &mem, "{\"install\": [\"../x\"]}");
    const ra = try ok(try boot(a, &mem, img.items(), &.{.{ .entry = "../x", .files = xa.items() }}));
    const rb = try ok(try boot(a, &mem, img.items(), &.{.{ .entry = "../x", .files = xb.items() }}));
    try testing.expectEqualSlices(u8, ra.genesis_cid, rb.genesis_cid);
    try testing.expect(br.ignored("a/zig-out/b", .app) and !br.ignored("a/zig-out/b", .image) and br.ignored("node_modules", .image) and !br.ignored("git/x", .app));
}

test "boot: an entry inside the image is read from the image, the app rule on its subtree (R29; Q6)" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    var mem = Mem.init(a);
    var img = try image(a, &mem, "{\"install\": [\"./apps/x/\"]}");
    try img.add("apps/x/etc/app.json", one_app);
    try img.add("apps/x/bin/main.wasm", "\x00asm\x01\x00\x00\x00");
    try img.add("apps/x/zig-out/junk", "x");
    const p = try ok(try boot(a, &mem, img.items(), &.{}));
    try testing.expectEqualStrings("x", p.apps[0]);
    // The app's tree is the subtree without zig-out; the image's keeps it.
    const xa = try app(a, &mem, one_app, &.{"bin/main.wasm"});
    const want = switch (try br.buildTree(a, xa)) {
        .ok => |t| t.root,
        .bad => return error.TestUnexpectedResult,
    };
    const rec = try recordOf(a, p, p.genesis.get("heads").?.get("x/app").?.cid);
    try testing.expectEqualSlices(u8, want, rec.get("tree").?.cid);
    // Its files given in `apps` as well: refused.
    try refused(try boot(a, &mem, img.items(), &.{.{ .entry = "./apps/x/", .files = xa }}), "apps: ./apps/x/ is inside the image");
}

test "boot: outside entries with no files are answered as still needed, in the image's order, before any app is read (WP-K6b Q1)" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    var mem = Mem.init(a);
    const chain = try entry(a, &mem, "signer");
    const overlay = try entry(a, &mem, "overlay");
    var img = try image(a, &mem, "{\"install\": [\"../signer\", \"./apps/x\", \"../overlay\"]}");
    try img.add("apps/x/etc/app.json", "not JSON: never read while entries are needed");
    const want_need = struct {
        fn f(out: br.Outcome, want: []const []const u8) !void {
            switch (out) {
                .need => |n| try expectNames(want, n),
                else => return error.TestUnexpectedResult,
            }
        }
    }.f;
    // None given: both outside entries, exactly as written, in order; the inside one is not named.
    try want_need(try boot(a, &mem, img.items(), &.{}), &.{ "../signer", "../overlay" });
    // One given: the other.
    try want_need(try boot(a, &mem, img.items(), &.{chain}), &.{"../overlay"});
    // All given: the apps are read (the inside one's manifest refused now).
    try refused(try boot(a, &mem, img.items(), &.{ chain, overlay }), "apps/x: etc/app.json: not JSON");
    // An entry given that the image does not list is refused, needed or not.
    try refused(try boot(a, &mem, img.items(), &.{.{ .entry = "../w", .files = chain.files }}), "args malformed: apps: ../w is not an entry");
    // The image's own refusals come first (no etc/routes.json: refused, not a need).
    var bare = Files.init(a, &mem);
    try bare.add("etc/apps.json", "{\"install\": [\"../signer\"]}");
    try refused(try boot(a, &mem, bare.items(), &.{}), "etc/routes.json: missing");
}

test "boot: grants at birth and the claim row; the instance's facts (R18-R22, R77-R79; Q3, Q7)" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    var mem = Mem.init(a);
    const k1 = "03" ++ "bb" ** 32;
    const k2 = "02" ++ "aa" ** 32;
    var img = try image(a, &mem, null);
    try img.set("etc/config.json", "{\"defaults\": {\"fuelPerStep\": \"5\", \"greeting\": \"hi\"}, \"grants\": {\"root\": [\"" ++ k1 ++ "\", \"" ++ k2 ++ "\", \"" ++ k1 ++ "\"], \"x.y\": []}}");
    const p = try ok(try boot(a, &mem, img.items(), &.{}));
    const root = p.genesis.get("grants").?.get("root").?.array;
    try testing.expectEqual(@as(usize, 2), root.len);
    try testing.expectEqual(@as(u8, 0x02), root[0].bytes[0]);
    try testing.expect(p.genesis.get("grants").?.get("x.y") == null);
    try testing.expectEqual(@as(usize, 5), p.genesis.get("routes").?.array.len); // the claim row dropped
    // No root at birth and no claim row: booted as it is — its rows exactly, no root.
    var nc = try image(a, &mem, null);
    try nc.set("etc/routes.json", "[{\"kind\": \"request\", \"path\": \"/kernel/head\", \"role\": \"root\", \"handler\": \"kernel.head\"}]");
    const q = try ok(try boot(a, &mem, nc.items(), &.{}));
    const nrows = q.genesis.get("routes").?.array;
    try testing.expectEqual(@as(usize, 1), nrows.len);
    try testing.expectEqualStrings("kernel.head", Value.str(nrows[0].get("handler")).?);
    const ng = q.genesis.get("grants");
    try testing.expect(ng == null or ng.? == .null or ng.?.get("root") == null);
    try testing.expectEqualStrings("hi", Value.str(p.genesis.get("defaults").?.get("greeting")).?);
    try testing.expectEqualStrings("5", Value.str(p.genesis.get("defaults").?.get("fuelPerStep")).?);
    const plain = try image(a, &mem, null);
    const facts = [_]struct { id: []const u8, handle: []const u8, want: []const u8 }{
        .{ .id = &([_]u8{0x04} ++ [_]u8{1} ** 32), .handle = "a", .want = "identity: not a public key" },
        .{ .id = &identity, .handle = "", .want = "handle \"\": one or more of" },
        .{ .id = &identity, .handle = "a/b", .want = "one or more of ASCII letters, digits, -, _ and ." },
        .{ .id = &identity, .handle = "a\x00", .want = "one or more of ASCII letters, digits, -, _ and ." },
        // WP-K5 (ruling Q5): white space refused; WP-K11: every other character but [A-Za-z0-9._-] too.
        .{ .id = &identity, .handle = "a b", .want = "one or more of ASCII letters, digits, -, _ and ." },
        .{ .id = &identity, .handle = "a\tb", .want = "one or more of ASCII letters, digits, -, _ and ." },
        .{ .id = &identity, .handle = "a\n", .want = "one or more of ASCII letters, digits, -, _ and ." },
    };
    for (facts) |f| try refused(try br.plan(a, .{ .image = plain.list.items, .apps = &.{}, .identity = f.id, .handle = f.handle, .time = .{ .sec = 1, .nsec = 0 } }, mem.source()), f.want);
    // WP-K11: a handle is one or more of ASCII letters, digits, -, _ and . (the set, its edges included).
    for ([_][]const u8{ "a&b", "a+b", "a%b", "a=b", "a#b", "a?b", "a:b", "a@b", "a~b", "a!b", "\u{fc}", "a\x7f", "a\\b", "a\"b" }) |h|
        try refused(try br.plan(a, .{ .image = plain.list.items, .apps = &.{}, .identity = &identity, .handle = h, .time = .{ .sec = 1, .nsec = 0 } }, mem.source()), "one or more of ASCII letters, digits, -, _ and .");
    switch (try br.plan(a, .{ .image = plain.list.items, .apps = &.{}, .identity = &identity, .handle = "a&b", .time = .{ .sec = 1, .nsec = 0 } }, mem.source())) {
        .refused => |r| try testing.expectEqualStrings("handle \"a&b\": one or more of ASCII letters, digits, -, _ and .", r),
        else => return error.TestUnexpectedResult,
    }
    for ([_][]const u8{ "Az09-_.", ".", "..", "-a", "_", "A", "a" }) |h|
        _ = try ok(try br.plan(a, .{ .image = plain.list.items, .apps = &.{}, .identity = &identity, .handle = h, .time = .{ .sec = 1, .nsec = 0 } }, mem.source()));
    try refused(try br.plan(a, .{ .image = plain.list.items, .apps = &.{}, .identity = &identity, .handle = "a", .time = .{ .sec = 1, .nsec = 1_000_000_000 } }, mem.source()), "time:");
    _ = try ok(try br.plan(a, .{ .image = plain.list.items, .apps = &.{}, .identity = &identity, .handle = "a", .time = .{ .sec = 0, .nsec = 0 } }, mem.source()));
}

test "boot: the arguments as dag-cbor (R1, R2)" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    var mem = Mem.init(a);
    const blob = try mem.blob(a, "x");
    var f = cbor.MapBuilder.init(a);
    try f.put("path", cbor.string("a"));
    try f.put("mode", cbor.string("100755"));
    try f.put("blob", cbor.cidv(blob));
    const files = try a.dupe(Value, &.{f.value()});
    var apps = cbor.MapBuilder.init(a);
    try apps.put("../x", .{ .array = files });
    var m = cbor.MapBuilder.init(a);
    try m.put("image", .{ .array = files });
    try m.put("apps", apps.value());
    try m.put("identity", .{ .bytes = &identity });
    try m.put("handle", cbor.string("h"));
    // plan-ka-stage5: the time is the call's (`enter`'s {arrival, time}), handed beside the input.
    const in = switch (try br.inputOf(a, m.value(), .{ .sec = 10, .nsec = 20 })) {
        .ok => |x| x,
        .bad => |b| {
            std.debug.print("{s}\n", .{b});
            return error.TestUnexpectedResult;
        },
    };
    try testing.expectEqual(tree.Mode.exec, in.image[0].mode);
    try testing.expectEqualStrings("../x", in.apps[0].entry);
    try testing.expectEqual(@as(i64, 20), in.time.nsec);
    const Bad = struct { key: []const u8, value: Value, want: []const u8 };
    var bm2 = cbor.MapBuilder.init(a);
    try bm2.put("path", cbor.string("a"));
    try bm2.put("mode", cbor.string("120000"));
    try bm2.put("blob", cbor.cidv(blob));
    const raw_blob = try cidm.ofRaw(a, "x");
    var bm3 = cbor.MapBuilder.init(a);
    try bm3.put("path", cbor.string("a"));
    try bm3.put("mode", cbor.string("100644"));
    try bm3.put("blob", cbor.cidv(raw_blob));
    const bads = [_]Bad{
        .{ .key = "extra", .value = .null, .want = "extra: not an argument" },
        .{ .key = "image", .value = .{ .array = try a.dupe(Value, &.{bm2.value()}) }, .want = "(image)" },
        .{ .key = "image", .value = .{ .array = try a.dupe(Value, &.{bm3.value()}) }, .want = "(image)" },
        .{ .key = "identity", .value = cbor.string("02"), .want = "args malformed" },
        .{ .key = "domain", .value = cbor.string("d"), .want = "domain: not an argument" },
        .{ .key = "network", .value = cbor.string("regtest"), .want = "network: not an argument" },
        // The input object holds no time (the call's is handed beside it).
        .{ .key = "time", .value = .{ .array = try a.dupe(Value, &.{ cbor.int(1), cbor.int(0) }) }, .want = "time: not an argument" },
    };
    for (bads) |b| {
        var x = cbor.MapBuilder.init(a);
        for (m.list.items) |e| try x.put(e.key, e.value);
        try x.put(b.key, b.value);
        switch (try br.inputOf(a, x.value(), .{ .sec = 10, .nsec = 20 })) {
            .ok => return error.TestUnexpectedResult,
            .bad => |why| if (std.mem.indexOf(u8, why, b.want) == null) {
                std.debug.print("{s} lacks {s}\n", .{ why, b.want });
                return error.TestUnexpectedResult;
            },
        }
    }
}

// ---------------------------------------------------------------- the gated comparison run

test "boot: SKEIN_K6A_COMPARE — print what the kernel would hold for each image under the directory" {
    const root = env.get("SKEIN_K6A_COMPARE") orelse return;
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    const io = testing.io;
    var dir = try std.Io.Dir.cwd().openDir(io, root, .{ .iterate = true });
    defer dir.close(io);
    var names = std.array_list.Managed([]const u8).init(a);
    var it = dir.iterate();
    while (try it.next(io)) |e| if (e.kind == .directory) try names.append(try a.dupe(u8, e.name));
    std.mem.sort([]const u8, names.items, {}, struct {
        fn less(_: void, x: []const u8, y: []const u8) bool {
            return std.mem.order(u8, x, y) == .lt;
        }
    }.less);
    var out = std.array_list.Managed(u8).init(a);
    for (names.items) |name| {
        var mem = Mem.init(a);
        const img_path = try std.fs.path.join(a, &.{ root, name });
        const img = try walkDir(a, &mem, img_path, false);
        var apps = std.array_list.Managed(br.AppFiles).init(a);
        const aj = std.Io.Dir.cwd().readFileAlloc(io, try std.fs.path.join(a, &.{ img_path, "etc/apps.json" }), a, .unlimited) catch null;
        if (aj) |text| {
            const v = (try @import("boot_json.zig").read(a, text)).ok;
            for (v.get("install").?.array) |e| {
                const s = e.string;
                const norm = try @import("boot_manifest.zig").normalise(a, s);
                if (!(std.mem.startsWith(u8, norm, "..") or norm[0] == '/')) continue;
                try apps.append(.{ .entry = s, .files = try walkDir(a, &mem, try std.fs.path.join(a, &.{ img_path, s }), true) });
            }
        }
        const p = switch (try boot(a, &mem, img, apps.items)) {
            .ok => |p| p,
            .refused => |r| {
                try out.print("case {s}\nrefused {s}\n", .{ name, r });
                continue;
            },
            .need => |n| {
                try out.print("case {s}\nneed {d}\n", .{ name, n.len });
                continue;
            },
        };
        try out.print("case {s}\ntree {x}\n", .{ name, tree.gitDigest(p.tree).? });
        for (p.genesis.get("routes").?.array, 0..) |r, i| try out.print("row {d} {s}\n", .{ i, try cidm.format(a, try cbor.cidOfValue(a, r)) });
        if (p.genesis.get("heads")) |hs| for (hs.map) |h| {
            try out.print("head {s} {s}\n", .{ h.key, try cidm.format(a, h.value.cid) });
            const rec = try recordOf(a, p, h.value.cid);
            try out.print("apptree {s} {x}\n", .{ h.key, tree.gitDigest(rec.get("tree").?.cid).? });
            for (rec.get("programs").?.map) |pr| try out.print("program {s} {s} {s}\n", .{ h.key, pr.key, try cidm.format(a, pr.value.cid) });
        };
        for ([_][]const u8{ "grants", "calls", "services", "defaults" }) |k| if (p.genesis.get(k)) |x| try out.print("{s} {s}\n", .{ k, try cidm.format(a, try cbor.cidOfValue(a, x)) });
        try out.print("genesis {s}\n", .{try cidm.format(a, p.genesis_cid)});
    }
    std.debug.print("{s}", .{out.items});
}

test "plan-ka-kernelcode 10: etc/kernel.wasm is the app `kernel`, last of `heads` and in `apps`; none: no kernel app, nothing refused; not wasm: no kernel app; a `kernel` app folder as well: R65" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    var mem = Mem.init(a);
    const kbytes = "\x00asm\x01\x00\x00\x00the-kernel";
    // With etc/kernel.wasm: the app `kernel`, after the image's app x.
    var img = try image(a, &mem, "{\"install\": [\"../x\"]}");
    try img.set("etc/kernel.wasm", kbytes);
    const p = try ok(try boot(a, &mem, img.items(), &.{.{ .entry = "../x", .files = try app(a, &mem, one_app, &.{"bin/main.wasm"}) }}));
    try testing.expectEqual(@as(usize, 2), p.apps.len);
    try testing.expectEqualStrings("x", p.apps[0]);
    try testing.expectEqualStrings("kernel", p.apps[1]);
    const hs = p.genesis.get("heads").?.map;
    try testing.expectEqualStrings("kernel/app", hs[hs.len - 1].key);
    const rec = try recordOf(a, p, hs[hs.len - 1].value.cid);
    try testing.expectEqualStrings("app", Value.str(rec.get("kind")).?);
    try testing.expectEqualStrings("kernel", Value.str(rec.get("name")).?);
    try testing.expect(rec.get("version") == null);
    try testing.expectEqual(@as(usize, 1), rec.get("programs").?.map.len);
    const prog = try recordOf(a, p, rec.get("programs").?.get("kernel").?.cid);
    try testing.expectEqualStrings("program", Value.str(prog.get("kind")).?);
    try testing.expectEqualStrings("kernel", Value.str(prog.get("name")).?);
    try testing.expectEqualStrings("kernel", Value.str(prog.get("app")).?);
    const code = Value.cidOf(prog.get("code").?.get("wasm")).?;
    try testing.expectEqualSlices(u8, try cidm.ofRaw(a, kbytes), code);
    try testing.expectEqualSlices(u8, kbytes, blockOf(p, code).?);
    // Its tree holds bin/kernel.wasm, the image file's blob.
    try testing.expect(blockOf(p, Value.cidOf(rec.get("tree")).?) != null);
    // Without it: no kernel app, nothing refused.
    var plain = try image(a, &mem, "{\"install\": [\"../x\"]}");
    const q = try ok(try boot(a, &mem, plain.items(), &.{.{ .entry = "../x", .files = try app(a, &mem, one_app, &.{"bin/main.wasm"}) }}));
    try testing.expectEqual(@as(usize, 1), q.apps.len);
    try testing.expect(q.genesis.get("heads").?.get("kernel/app") == null);
    // Not wasm: no kernel app, nothing refused (K-N7).
    var junk = try image(a, &mem, "{\"install\": [\"../x\"]}");
    try junk.set("etc/kernel.wasm", "not a module");
    const r = try ok(try boot(a, &mem, junk.items(), &.{.{ .entry = "../x", .files = try app(a, &mem, one_app, &.{"bin/main.wasm"}) }}));
    try testing.expectEqual(@as(usize, 1), r.apps.len);
    // A `kernel` app folder as well (K-N3): installed twice, R65.
    var twice = try image(a, &mem, "{\"install\": [\"../kernel\"]}");
    try twice.set("etc/kernel.wasm", kbytes);
    try refused(try boot(a, &mem, twice.items(), &.{.{ .entry = "../kernel", .files = try app(a, &mem, "{\"kind\": \"app\", \"name\": \"kernel\", \"version\": \"1.0.0\", \"programs\": {\"main\": \"bin/main.wasm\"}}", &.{"bin/main.wasm"}) }}), "app kernel installed twice");
}

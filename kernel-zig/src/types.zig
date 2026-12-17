//! REQUEST TYPES BY HASH: running a type module. A type is a wasm module in the instance named by
//! its hash (the raw CID of its bytes): a request row names it (`type: "<CID text>"`), and a step
//! names it when it states a typed fact (`stateTyped`). The kernel holds no table of types: whatever
//! module the name holds is run, the way an app's check is run (runner.load, program.runProgramLimit)
//! — a WASI command whose only skein import is `input` (`take` and `error` read it); every other
//! import fails naming it, the clock reads 0 and its random is seeded by what it runs on. Two
//! operations, dag-cbor in and out (the SDK's lib/types.zig):
//!
//!   {op: "map", body: bytes, headers?: {name: text}} → {stored, blocks: [{cid, bytes}]}
//!                                                     | {refuse: {status, code, description}}
//!   {op: "hydrate", stored, blocks: [{cid, bytes}]}   → {bytes, object, ids: [<CID>]}
//!
//! Each run has its own meter (the instance's `callFuelLimit`, as a check's), never part of a step's
//! recorded fuel. `admit` maps a body and hydrates what it answered (the object and ids the checks
//! are handed); `hydrate` resolves a stored form for a hand-out — the blocks it links read from the
//! ones handed first, then the store. A stored form may link a hash that names no block the instance
//! holds (a BUMP's sibling hash, a txid-only entry's transaction): such a link is not handed, and is
//! no fault by itself. What the kernel checks is each block's hash against its CID. That a type gives
//! back the bytes it mapped (lossless) is the type module's own test, not the kernel's: the bundles
//! are packaged with the code they trust.
const std = @import("std");
const cbor = @import("cbor");
const cidm = @import("cid");
const program = @import("program.zig");
const runner = @import("runner.zig");
const wasi = @import("wasi.zig");
const engine = @import("engine.zig");
const syscalls = @import("syscalls.zig");
const Store = @import("store.zig").Store;
const Value = cbor.Value;

/// How a type module runs: the runner and the store it is loaded from, the fuel compiler the host
/// counts its code with, its fuel limit (callFuelLimit), its output's bound.
pub const Ctx = struct {
    runner: *runner.Runner,
    store: Store,
    compiler: []const u8,
    limit: u64,
    output_limit: usize = 64 << 20,
};

/// A module's answer, or its fault (the text, naming the type).
pub const Ran = union(enum) { ok: Value, fault: []const u8 };

/// Blocks by CID: the ones a map answered (not yet stored), read before the store.
pub const Blocks = std.StringArrayHashMapUnmanaged([]const u8);

/// What admission gives: the stored form, the blocks it links (each hash checked), and the hand-out
/// (object, ids); or the type's own refusal; or the module's fault.
pub const Admitted = union(enum) {
    ok: struct { stored: Value, blocks: Blocks, object: Value, ids: []const []const u8 },
    refuse: struct { status: i128, code: ?[]const u8, description: []const u8 },
    fault: []const u8,
};

/// What a hand-out is given: the object and its ids, or the module's fault.
pub const Hydrated = union(enum) {
    ok: struct { bytes: []const u8, object: Value, ids: []const []const u8 },
    fault: []const u8,
};

/// A hand-out whose hydrate failed while a block the stored form links was not held: the host's
/// fault (nothing is written; the call fails). With every linked block held, the failure is the
/// module's (Hydrated.fault).
pub const Error = error{BlockNotHeld};

/// The type's name as text, for a fault.
pub fn nameOf(a: std.mem.Allocator, type_cid: []const u8) []const u8 {
    return cidm.format(a, type_cid) catch "<a type>";
}

fn faultf(a: std.mem.Allocator, type_cid: []const u8, comptime f: []const u8, args: anytype) ![]const u8 {
    return std.fmt.allocPrint(a, "type {s}: {s}", .{ nameOf(a, type_cid), try std.fmt.allocPrint(a, f, args) });
}

/// MAP, then HYDRATE (`admit` of a request's body, a typed fact's bytes): the map's answer, each
/// block's bytes hashed against its CID, then hydrate over the blocks the stored form links that are
/// there (the map's, then the store's) for the object and its ids. `headers`: the request's (null: a
/// typed fact's, none).
pub fn admit(c: Ctx, a: std.mem.Allocator, type_cid: []const u8, body: []const u8, headers: ?Value) !Admitted {
    var in = cbor.MapBuilder.init(a);
    try in.put("op", cbor.string("map"));
    try in.put("body", .{ .bytes = body });
    if (headers) |h| try in.put("headers", h);
    const out = switch (try run(c, a, type_cid, try cbor.encode(a, in.value()))) {
        .fault => |f| return .{ .fault = f },
        .ok => |v| v,
    };
    if (out != .map) return .{ .fault = try faultf(a, type_cid, "map answered neither {{stored, blocks}} nor {{refuse}}", .{}) };
    if (out.get("refuse")) |r| {
        if (r != .map) return .{ .fault = try faultf(a, type_cid, "map: refuse is {{status, code, description}}", .{}) };
        return .{ .refuse = .{ .status = Value.intOf(r.get("status")) orelse 400, .code = Value.str(r.get("code")), .description = Value.str(r.get("description")) orelse "refused" } };
    }
    const stored = out.get("stored") orelse return .{ .fault = try faultf(a, type_cid, "map answered neither {{stored, blocks}} nor {{refuse}}", .{}) };
    var blocks: Blocks = .empty;
    if (out.get("blocks")) |bs| if (bs != .null) {
        if (bs != .array) return .{ .fault = try faultf(a, type_cid, "map: blocks is [{{cid, bytes}}]", .{}) };
        for (bs.array) |b| {
            const bc = Value.cidOf(b.get("cid")) orelse return .{ .fault = try faultf(a, type_cid, "map: a block is {{cid, bytes}}", .{}) };
            const bb = Value.bytesOf(b.get("bytes")) orelse return .{ .fault = try faultf(a, type_cid, "map: a block is {{cid, bytes}}", .{}) };
            if (!cidm.hashMatches(bc, bb)) return .{ .fault = try faultf(a, type_cid, "map: the block {s}'s bytes do not hash to its CID", .{nameOf(a, bc)}) };
            try blocks.put(a, bc, bb);
        }
    };
    var missing = false;
    const h = switch (try hydrateOver(c, a, type_cid, stored, &blocks, &missing)) {
        .fault => |f| return .{ .fault = f },
        .ok => |x| x,
    };
    return .{ .ok = .{ .stored = stored, .blocks = blocks, .object = h.object, .ids = h.ids } };
}

/// HYDRATE a stored form for a hand-out (hydrateOver). A failure (the module's fault) while a block
/// the stored form links was not held: error.BlockNotHeld, the host's fault.
pub fn hydrate(c: Ctx, a: std.mem.Allocator, type_cid: []const u8, stored: Value, local: ?*const Blocks) !Hydrated {
    var missing = false;
    const h = try hydrateOver(c, a, type_cid, stored, local, &missing);
    if (h == .fault and missing) return error.BlockNotHeld;
    return h;
}

/// The module's hydrate of a stored form: the blocks it links that are there — and theirs, through
/// every dag-cbor block — read from `local` first, then the store, handed with it in the order first
/// linked. `missing`: set when a link names no block held. A step's request's admitting step reads
/// its fault as the type's whatever `missing` says (scheduler.zig readBack).
pub fn hydrateOver(c: Ctx, a: std.mem.Allocator, type_cid: []const u8, stored: Value, local: ?*const Blocks, missing: *bool) !Hydrated {
    var got: Blocks = .empty;
    try gather(c.store, a, stored, local, &got, missing);
    const bs = try a.alloc(Value, got.count());
    var it = got.iterator();
    var k: usize = 0;
    while (it.next()) |e| : (k += 1) {
        var m = cbor.MapBuilder.init(a);
        try m.put("cid", cbor.cidv(e.key_ptr.*));
        try m.put("bytes", .{ .bytes = e.value_ptr.* });
        bs[k] = m.value();
    }
    var in = cbor.MapBuilder.init(a);
    try in.put("op", cbor.string("hydrate"));
    try in.put("stored", stored);
    try in.put("blocks", .{ .array = bs });
    const out = switch (try run(c, a, type_cid, try cbor.encode(a, in.value()))) {
        .fault => |f| return .{ .fault = f },
        .ok => |v| v,
    };
    const want = "hydrate answered no {{bytes, object, ids}}";
    if (out != .map) return .{ .fault = try faultf(a, type_cid, want, .{}) };
    const bytes = Value.bytesOf(out.get("bytes")) orelse return .{ .fault = try faultf(a, type_cid, want, .{}) };
    const object = out.get("object") orelse return .{ .fault = try faultf(a, type_cid, want, .{}) };
    var ids: []const []const u8 = &.{};
    if (out.get("ids")) |x| if (x != .null) {
        if (x != .array) return .{ .fault = try faultf(a, type_cid, want, .{}) };
        const l = try a.alloc([]const u8, x.array.len);
        for (x.array, l) |v, *o| o.* = Value.cidOf(v) orelse return .{ .fault = try faultf(a, type_cid, "hydrate: an id is not a link", .{}) };
        ids = l;
    };
    return .{ .ok = .{ .bytes = bytes, .object = object, .ids = ids } };
}

/// The blocks `v` links that are there, and theirs through every dag-cbor block, each once; a link
/// with no block is not handed (`missing` set).
fn gather(store: Store, a: std.mem.Allocator, v: Value, local: ?*const Blocks, got: *Blocks, missing: *bool) !void {
    switch (v) {
        .cid => |l| {
            if (got.contains(l)) return;
            const b: []const u8 = blk: {
                if (local) |x| if (x.get(l)) |bytes| break :blk bytes;
                break :blk (try store.bytes(a, l)) orelse {
                    missing.* = true;
                    return;
                };
            };
            try got.put(a, l, b);
            if (cidm.codecOf(l) == cidm.DAG_CBOR) try gather(store, a, cbor.decode(a, b) catch return, local, got, missing);
        },
        .array => |xs| for (xs) |x| try gather(store, a, x, local, got, missing),
        .map => |es| for (es) |e| try gather(store, a, e.value, local, got, missing),
        else => {},
    }
}

/// The module's state for one run: its input.
const Pure = struct { input: []const u8, random: syscalls.Entropy };

/// RUN the type module `type_cid` on `input` (dag-cbor): its stdout decoded. Not held, a bad hash,
/// not compiling, out of fuel, an exit that is not 0, an answer that is not dag-cbor: its fault.
pub fn run(c: Ctx, a: std.mem.Allocator, type_cid: []const u8, input: []const u8) !Ran {
    var msg: []const u8 = "";
    const mod = c.runner.load(c.store, a, type_cid, c.compiler, &msg) catch |err| switch (err) {
        error.NotInStore, error.BadHash, error.Compile => return .{ .fault = try faultf(a, type_cid, "{s}", .{msg}) },
        else => return err,
    };
    var meter = engine.Meter.init(c.limit);
    var st = Pure{ .input = input, .random = syscalls.Entropy.seeded(type_cid, input) };
    var host = pure_host;
    host.ctx = &st;
    var rs = wasi.RunState{ .meter = &meter };
    var svc = wasi.Services{ .ctx = &st, .state = &rs, .clock = pClock, .random = pRandom };
    const out = program.runProgramLimit(a, c.runner, mod, "type", &host, &svc, c.output_limit) catch |err| switch (err) {
        error.Fatal => {
            const f = rs.fatal orelse wasi.Fatal{ .message = "fatal" };
            return .{ .fault = try faultf(a, type_cid, "{s}", .{if (f.kind == .fuel) runner.FUEL_EXHAUSTED else f.message}) };
        },
        error.OutOfMemory => return error.OutOfMemory,
    };
    if (out.exit_code != 0) return .{ .fault = try faultf(a, type_cid, "{s}", .{lastLine(a, out.stderr, out.exit_code)}) };
    const v = cbor.decode(a, out.stdout) catch return .{ .fault = try faultf(a, type_cid, "answered no dag-cbor", .{}) };
    return .{ .ok = v };
}

fn lastLine(a: std.mem.Allocator, stderr: []const u8, code: i32) []const u8 {
    const t = std.mem.trim(u8, stderr, " \t\r\n");
    const l = if (std.mem.lastIndexOfScalar(u8, t, '\n')) |i| t[i + 1 ..] else t;
    return if (l.len > 0) l else std.fmt.allocPrint(a, "exit {d}", .{code}) catch "failed";
}

fn pOf(imp: *program.Imports) *Pure {
    return @ptrCast(@alignCast(imp.host.ctx));
}
fn pClock(_: *anyopaque, _: u32) u64 {
    return 0;
}
fn pRandom(ctx: *anyopaque, out: []u8) void {
    const p: *Pure = @ptrCast(@alignCast(ctx));
    p.random.fill(out);
}
fn pInput(imp: *program.Imports) []const u8 {
    return pOf(imp).input;
}
fn pure(imp: *program.Imports, what: []const u8) program.Err {
    return imp.failFmt("a type module is pure: {s}", .{what});
}
fn pLaunch(imp: *program.Imports, _: []const u8, _: []const u8) program.Err![]const u8 {
    return pure(imp, "launch");
}
fn pSign(imp: *program.Imports, _: []const u8) program.Err![]const u8 {
    return pure(imp, "sign");
}
fn pState(imp: *program.Imports, _: []const u8) program.Err![]const u8 {
    return pure(imp, "state");
}
fn pStateId(imp: *program.Imports, _: []const u8, _: []const u8) program.Err!void {
    return pure(imp, "stateId");
}
fn pStateTyped(imp: *program.Imports, _: []const u8, _: []const u8, _: []const u8) program.Err![]const u8 {
    return pure(imp, "stateTyped");
}
fn pSrv(imp: *program.Imports, _: []const u8, _: []const u8, _: []const u8) program.Err!void {
    return pure(imp, "srv");
}
fn pSubmit(imp: *program.Imports, _: []const u8) program.Err![]const u8 {
    return pure(imp, "submit");
}
fn pCall(imp: *program.Imports, _: []const u8, _: []const u8) program.Err![]const u8 {
    return pure(imp, "call");
}
fn pCallAs(imp: *program.Imports, _: []const u8, _: []const u8, _: []const u8) program.Err![]const u8 {
    return pure(imp, "callAs");
}
fn pFacts(imp: *program.Imports, _: []const u8) program.Err![]const u8 {
    return pure(imp, "facts");
}
fn pRead(imp: *program.Imports, _: []const u8) program.Err![]const u8 {
    return pure(imp, "read");
}
fn pList(imp: *program.Imports, _: []const u8) program.Err![]const u8 {
    return pure(imp, "list");
}
fn pWrite(imp: *program.Imports, _: []const u8, _: []const u8) program.Err!void {
    return pure(imp, "write");
}
fn pRemove(imp: *program.Imports, _: []const u8) program.Err!void {
    return pure(imp, "remove");
}
fn pOn(imp: *program.Imports, _: []const u8, _: []const u8) program.Err!void {
    return pure(imp, "on");
}
fn pOff(imp: *program.Imports, _: []const u8, _: []const u8) program.Err!void {
    return pure(imp, "off");
}
fn pContext(imp: *program.Imports) program.Err![]const u8 {
    return pure(imp, "context");
}
fn pRequest(imp: *program.Imports, _: []const u8) program.Err![]const u8 {
    return pure(imp, "request");
}

/// A type module's host: `input` only.
const pure_host = program.Host{
    .ctx = undefined,
    .input = pInput,
    .launch = pLaunch,
    .sign = pSign,
    .state = pState,
    .stateId = pStateId,
    .stateTyped = pStateTyped,
    .srv = pSrv,
    .submit = pSubmit,
    .call = pCall,
    .callAs = pCallAs,
    .facts = pFacts,
    .read = pRead,
    .list = pList,
    .write = pWrite,
    .remove = pRemove,
    .on = pOn,
    .off = pOff,
    .context = pContext,
    .request = pRequest,
};

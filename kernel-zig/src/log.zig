// The input log and the record shapes the scheduler checks, in format 13 (skein next, SPEC.md
// sections 2-4: no backward compatibility — a store in format 12 or older is refused, index.zig).
// An instance is a log, a store, a route table with roles, and programs. An arrival earns its log
// entry in one of two ways: its SENDER is proven (a signed request) or its CONTENT is proven (the
// route's checks). The kernel checks it (CHECK), then writes it (COMMIT) — scheduler.zig.
//
//   entry    {kind: "log", prev, time, genesis | request: <cid> + door | event: <cid> + name + door}
//            (the cid: the package as the checks handed it back, else as received — door, below)
//            The kernel appends every entry but the genesis (#163): the host hands over the arrival
//            and its stamp (`time`), COMMIT assigns `prev` from its tip and raises `time` to the tip's
//            when it is behind. The genesis (no prev) is the host's (`append`).
//   door     what CHECK established, so a replay never needs the signer or a re-verification:
//            {principal?: bytes(33), scheme?: text, base?: uint, row: <link to the matched row's
//            block, the block its `kernel/route/…` statement links>, checks:
//            [<names that ran>], blocks?: [<cids the checks stored>], tx?: {beef: <cid>, txid:
//            bytes(32)}, read?: {source, name, version: bytes, cid}, relied?: [{source, name,
//            version: bytes, cid}], received?: <cid>, unique?: <cid>}. `unique` (WP-K12): a signed request's
//            replay key, the CID of what its signature covers (door.zig replayKey). `blocks`: every
//            block written for the entry. `tx` (format 23): what `chain.beef` proved — the BEEF's
//            pointer record (dag-cbor, among `blocks` with the transactions and merkle nodes it was
//            taken apart into; no raw block) and its subject's txid; the entry's write carried the
//            chain's part and landed with it. `read`: a ping's — the version after the one taken.
//            `relied` (format 23): every fact the decision stood on — the chain recording's
//            reliances and the fact rows a check read of another source. `base`
//            (a request's; absent when 0): the bytes of the signed `path` before the route — the
//            host names it with the arrival, the route is path[base..]. When a check handed the
//            package back rewritten, the entry's `request` (or `event`) names the REWRITTEN record,
//            the only one stored, and `received` is the content hash of the record as received (as
//            the kernel takes it: a request's headers kept, keptRequest; not stored: a BEEF's raw
//            bytes are not kept beside its blocks); else the entry names the record as received.
//            An arrival CHECK refuses writes nothing.
//   request  {kind: "request", payload: {method, path, query, headers: {name: text}, body: bytes},
//             signature?: {scheme, …}}
//            `path` is the path as signed; the route table matches path[door.base..]. `signature` absent: a content-proven arrival
//            (the row's role is `anyone` and its checks prove it). `headers` (WP-K10, keptRequest):
//            only those a request signs — content-type, authorization, x-bsv-* but x-bsv-auth*
//            (authfetch.isSignedHeader) — names lower-cased, values as given; CHECK drops the rest
//            before anything reads the record. A `signed` record is taken as it is (its signature
//            covers the whole payload). Schemes (door.zig):
//              brc104  {scheme: "brc104", version: text, identityKey: bytes(33), nonce: text,
//                       yourNonce: text, requestId: text (base64 of 32 bytes), signature: bytes}
//                      — the x-bsv-auth-* headers as the host gathered them; the signed payload is
//                      BRC-104's request serialization of `payload`
//              signed  {scheme: "signed", sender: bytes(33), recipient: bytes(33), nonce: bytes,
//                       signature: bytes} — BRC-169's message signing ([2, "metanet handles
//                       envelope"], key "send", counterparty anyone) over dag-cbor {sender,
//                       recipient, nonce, payload}; `recipient` is this instance
//            A signed request is admitted once (WP-K12): its commit step states
//            `kernel/unique/<what its signature covers>` (door.zig replayKey; the entry's
//            door.unique), so any copy of it —
//            another content-type parameter, version text or signature encoding — is refused at
//            CHECK and at COMMIT. An entry logged before WP-K12 keeps its record's CID as its key
//            (index.zig uniqueOf: door.received, else the entry's record).
//   event    any map: the host's own fact (the chain pointer {kind: "chain", root, height}, a merkle
//            proof, a deploy BEEF), routed by its `name` to an event row.
//   genesis  {kind: "genesis", identity: bytes(33), handle, routes: [<row>],
//             grants?: {<role>: [bytes(33)]}, calls?, services?, defaults?: {<name>: text},
//             tree?: <git tree>, heads?: {<head name>: <record cid>}}
//            When the genesis is processed its step states `grants`, `calls` and `services`
//            (grants.zig: `kernel/grant/…`, `kernel/call/…`, `kernel/service/…`) and each of `routes`
//            (dispatch.zig: `kernel/route/…`, the starting route table); then `tree` as the head
//            `main` and each of `heads` (an image's installed apps, `<app>/app`), each the kernel's
//            fact `kernel/head/<head name>` (heads.zig). Who builds the image
//            decides what the starting table holds. Gone (refused): domain (format 18: the host's
//            domain and network are no instance's facts), owner, root, roles, programs, middleware,
//            scopes, peers, addressBook, names, collect, dispatch, feeds, resolveOrigin,
//            ownerMessagebox (and the older host, attest, jobs, subscriptions, reads).
const std = @import("std");
const cbor = @import("cbor");
const cidm = @import("cid");
const syscalls = @import("syscalls.zig");
const grants = @import("grants.zig");
const dispatch = @import("dispatch.zig");
const authfetch = @import("authfetch.zig");
const doorm = @import("door.zig");
const Store = @import("store.zig").Store;
const Value = cbor.Value;

/// Runtime stage B (objects): a fact's content — the map a step states, {event: <name>, …fields},
/// without `event`: the fields as they are, stored under their own hash. The name is not in it: it
/// is in the step record's `stated` item {name, value: <link>} and in the index key, so one content under
/// many names is one block. Nothing in it is the kernel's (no `kind`, no `app`): a field of any name
/// is the app's own.
pub fn contentOf(a: std.mem.Allocator, fact: Value) !Value {
    var rec = cbor.MapBuilder.init(a);
    if (fact == .map) for (fact.map) |e| {
        if (std.mem.eql(u8, e.key, "event")) continue;
        try rec.put(e.key, e.value);
    };
    return rec.value();
}

/// One fact of a step (its settled step's `facts`), {name, id: <the content's link>} — a list, in
/// step order: a name may repeat, a fact's version is the step's tick and its place (its index + 1:
/// 0 is the step itself). The index keys a fact by its name and links its content.
pub const Item = struct { name: []const u8, value: []const u8 };

pub fn itemValue(a: std.mem.Allocator, it: Item) !Value {
    var m = cbor.MapBuilder.init(a);
    try m.put("name", cbor.string(it.name));
    try m.put("id", cbor.cidv(it.value));
    return m.value();
}

/// A fact as the settled step holds it, or null when it is not one.
pub fn itemOf(v: Value) ?Item {
    if (v != .map) return null;
    return .{ .name = Value.str(v.get("name")) orelse return null, .value = Value.cidOf(v.get("id")) orelse return null };
}

/// Whether `name` is an event name (0.5.0): a slash path of segments — not empty, no empty segment
/// (no leading, trailing or doubled `/`), no space and no NUL.
pub fn isEventName(name: []const u8) bool {
    if (!dispatch.isBox(name)) return false;
    var it = std.mem.splitScalar(u8, name, '/');
    while (it.next()) |seg| if (seg.len == 0) return false;
    return true;
}

/// Whether `name` is under `app`: its first segment is the app's name (0.5.0's rule: an app emits
/// under its own name, as it writes heads under its own name).
pub fn underApp(name: []const u8, app: []const u8) bool {
    const end = std.mem.indexOfScalar(u8, name, '/') orelse name.len;
    return std.mem.eql(u8, name[0..end], app);
}

/// The kernel's own name (design 2d): its facts are stated under it, as `/kernel/claim` is its own
/// route. No app takes it (boot_manifest.zig reserved_names; the `head` operation, scheduler.zig).
pub const KERNEL = "kernel";
/// Every step is stated (stage S2; Part B: settled by the store at its commit): the settled step
/// {parent?, tick, thread, facts, ended, client?, kernel} under `kernel/step` and under
/// `kernel/thread/<the thread, base32>`, both at the step's version (its tick, position 0) — one
/// record, two keys. The tick is the version of the newest `kernel/step`; a thread's state is its
/// newest step (its newest place-0 row).
pub const STEP_FACT = "kernel/step";

/// A settled step and the kernel's own part it links ({in, at, vars_in?, request?, method, launched,
/// vars?, end, fuel, stderr?}): read by the settled step's CID.
pub const StepParts = struct { settled: Value, kernel: Value };

pub fn stepParts(a: std.mem.Allocator, s: Store, settled: []const u8) !StepParts {
    const st = (try s.get(a, settled)) orelse return error.NotFound;
    const kc = Value.cidOf(st.get("kernel")) orelse return error.BadStep;
    return .{ .settled = st, .kernel = (try s.get(a, kc)) orelse return error.NotFound };
}
pub const THREAD_FACTS = "kernel/thread/";

/// `kernel/thread/<thread, base32>`.
pub fn threadFactName(a: std.mem.Allocator, thread: []const u8) ![]u8 {
    return std.mem.concat(a, u8, &.{ THREAD_FACTS, try cidm.format(a, thread) });
}

/// A step that ends waiting on S states `kernel/await/<S, base32>` → a link to the waiting thread's
/// opening; the waiters of S are found there when S ends.
pub const AWAIT_FACTS = "kernel/await/";

pub fn awaitFactName(a: std.mem.Allocator, thread: []const u8) ![]u8 {
    return std.mem.concat(a, u8, &.{ AWAIT_FACTS, try cidm.format(a, thread) });
}

/// A signed request is admitted once: its commit step states `kernel/unique/<its replay key, hex>`
/// → a link to its entry.
pub const UNIQUE_FACTS = "kernel/unique/";

pub fn uniqueFactName(a: std.mem.Allocator, key: []const u8) ![]u8 {
    return std.mem.concat(a, u8, &.{ UNIQUE_FACTS, try hexOf(a, key) });
}

/// A ping's commit step states `kernel/taken/<source>/<fact, hex>/<route, hex>` → a link to what it
/// read (its door's `read` block): the version that route took of that source's fact.
pub const TAKEN_FACTS = "kernel/taken/";

pub fn takenFactName(a: std.mem.Allocator, source: []const u8, fact: []const u8, route: []const u8) ![]u8 {
    return std.mem.concat(a, u8, &.{ TAKEN_FACTS, source, "/", try hexOf(a, fact), "/", try hexOf(a, route) });
}

/// Stage S4: the grants are facts a kernel step states (grants.zig), each content {held: bool}:
/// `kernel/grant/<role>/<key, hex>` — the key holds the role; `kernel/call/<caller>/<callee>/<name,
/// hex>` — the caller may call the callee under the name ("*", hex `2a`: any name);
/// `kernel/service/<caller>/<service>` — the caller holds the kernel service. A role, a caller, a
/// callee and a service are restricted names (grants.isGrantable, isParty, isService): as they are.
pub const GRANT_FACTS = "kernel/grant/";
pub const CALL_FACTS = "kernel/call/";
pub const SERVICE_FACTS = "kernel/service/";

/// `kernel/grant/<role>/` (the names of every key's grant of `role`).
pub fn grantFactsOf(a: std.mem.Allocator, role: []const u8) ![]u8 {
    return std.mem.concat(a, u8, &.{ GRANT_FACTS, role, "/" });
}

/// `kernel/grant/<role>/<key, hex>`.
pub fn grantFactName(a: std.mem.Allocator, role: []const u8, key: []const u8) ![]u8 {
    return std.mem.concat(a, u8, &.{ GRANT_FACTS, role, "/", try hexOf(a, key) });
}

/// `kernel/call/<caller>/<callee>/<name, hex>`.
pub fn callFactName(a: std.mem.Allocator, caller: []const u8, callee: []const u8, name: []const u8) ![]u8 {
    return std.mem.concat(a, u8, &.{ CALL_FACTS, caller, "/", callee, "/", try hexOf(a, name) });
}

/// `kernel/service/<caller>/<service>`.
pub fn serviceFactName(a: std.mem.Allocator, caller: []const u8, service: []const u8) ![]u8 {
    return std.mem.concat(a, u8, &.{ SERVICE_FACTS, caller, "/", service });
}

/// Stage S4: the claim's kernel step states `kernel/claim` → a link to the claim's entry (its
/// sender, the claimant, is the entry's `door.principal`; its body, the request's).
pub const CLAIM_FACT = "kernel/claim";

/// Heads (heads.zig): what a head names (a file tree, an app's install record, …) is a fact the kernel
/// states under its own name, `kernel/head/<head name>` → a link to it — the head's name as it is
/// (heads.isHeadName: no space or NUL), stated by the step that moves it, only when it changes.
pub const HEAD_FACTS = "kernel/head/";

/// `kernel/head/<head name>`.
pub fn headFactName(a: std.mem.Allocator, name: []const u8) ![]u8 {
    return std.mem.concat(a, u8, &.{ HEAD_FACTS, name });
}

/// Kernel-app fuel stage: the instance's fuel compiler — `kernel/fuel` → {compiler: <bytes: the
/// compiler's raw CID>} (bytes, not a link: the compiler's code is not in the instance). The host
/// counts every app's code with that compiler before it runs it. Stated first by the instance's first
/// step (the kernel's own compiler, its build-time constant `fuel_compiler`); root re-declares it
/// (`kernel.fuel`).
pub const FUEL_FACT = "kernel/fuel";

/// `kernel/fuel`'s content naming `compiler`.
pub fn fuelFact(a: std.mem.Allocator, compiler: []const u8) !Value {
    var m = cbor.MapBuilder.init(a);
    try m.put("compiler", .{ .bytes = compiler });
    return m.value();
}

/// The compiler a `kernel/fuel` content names, or null.
pub fn compilerOf(v: Value) ?[]const u8 {
    return Value.bytesOf(v.get("compiler"));
}

/// Kernel-app stage 4: the instance's self, three facts the first step states last (after
/// `kernel/fuel`, in this order) from the image record, each read where the image record was:
///   `kernel/identity` → {key: bytes(33)}: the instance's identity key (the door's verify, a signing
///                       thread's answer, a step's and a call's `self.identity`);
///   `kernel/handle`   → {handle: text}: its handle (a step's and a call's `self.handle`; only the
///                       chain instance records a rejection);
///   `kernel/defaults` → the image's `defaults` map as it is, stated only when the image has one (a
///                       step's and a call's fuel limit; a call's `defaults`).
/// Separate facts, as all config is; nothing restates them.
pub const IDENTITY_FACT = "kernel/identity";
pub const HANDLE_FACT = "kernel/handle";
pub const DEFAULTS_FACT = "kernel/defaults";

/// `kernel/identity`'s content.
pub fn identityFact(a: std.mem.Allocator, key: []const u8) !Value {
    var m = cbor.MapBuilder.init(a);
    try m.put("key", .{ .bytes = key });
    return m.value();
}

/// `kernel/handle`'s content.
pub fn handleFact(a: std.mem.Allocator, handle: []const u8) !Value {
    var m = cbor.MapBuilder.init(a);
    try m.put("handle", cbor.string(handle));
    return m.value();
}

/// A subscription (on.zig) is a fact the step that called `on` / `off` stated:
/// `kernel/on/<fact name, hex>/<app, hex>/<role, hex>/<fn, hex>`, its content {on: bool}. Every
/// part hex: each may hold a `/` (a fact name is a slash path; an app is what a head name allows;
/// a role and a fn any bytes), and the name is read back into its parts.
pub const ON_FACTS = "kernel/on/";

/// `kernel/on/<fact name, hex>/` (the names of every subscription to the fact name).
pub fn onFactsOf(a: std.mem.Allocator, name: []const u8) ![]u8 {
    return std.mem.concat(a, u8, &.{ ON_FACTS, try hexOf(a, name), "/" });
}

/// `kernel/on/<fact name, hex>/<app, hex>/<role, hex>/<fn, hex>`.
pub fn onFactName(a: std.mem.Allocator, name: []const u8, app: []const u8, role: []const u8, func: []const u8) ![]u8 {
    return std.mem.concat(a, u8, &.{ try onFactsOf(a, name), try hexOf(a, app), "/", try hexOf(a, role), "/", try hexOf(a, func) });
}

/// Stage S5: the route table is facts a kernel step states (dispatch.zig), one name per row's key —
/// `kernel/route/path/<path, hex>` (a request or read row, not a prefix), `kernel/route/prefix/<path,
/// hex>` (a prefix row), `kernel/route/event/<name, hex>` (an event row) — its content the row itself,
/// or `{removed: <the row removed>}`. The path or name hex: it may hold a `/` and empty segments.
pub const ROUTE_FACTS = "kernel/route/";

/// The name of `r`'s key.
pub fn routeFactName(a: std.mem.Allocator, r: dispatch.Row) ![]u8 {
    const family: []const u8 = if (r.kind == .event) "event/" else if (r.prefix) "prefix/" else "path/";
    return std.mem.concat(a, u8, &.{ ROUTE_FACTS, family, try hexOf(a, r.key) });
}

fn hexOf(a: std.mem.Allocator, b: []const u8) ![]u8 {
    const out = try a.alloc(u8, b.len * 2);
    const digits = "0123456789abcdef";
    for (b, 0..) |x, i| {
        out[2 * i] = digits[x >> 4];
        out[2 * i + 1] = digits[x & 15];
    }
    return out;
}

/// Design 2e: the facts of admitted entries: `kernel/request/<the route's address>`.
pub const REQUEST_FACTS = "kernel/request/";

/// Design 2e: an admitted entry is a fact named by its route's address — a request or read row's
/// `path`, an event row's `name` (dispatch.zig Row.key) — after `kernel/request/`, one leading `/`
/// of the address dropped (a path begins with one): `/txstatus/say` → `kernel/request/txstatus/say`,
/// the event row `txstatus/status` → `kernel/request/txstatus/status`. A prefix row is named by its
/// key, as any row. Null when the result is no fact's name (an address `/`, one ending in `/`, or
/// holding `//`: isEventName).
pub fn requestFactName(a: std.mem.Allocator, address: []const u8) !?[]u8 {
    const rest = if (std.mem.startsWith(u8, address, "/")) address[1..] else address;
    const name = try std.mem.concat(a, u8, &.{ REQUEST_FACTS, rest });
    if (!isEventName(name)) return null;
    return name;
}

/// Design 2e: the content of an admitted entry's fact — {} (runtime stage B, E1: no hash of the
/// entry; never the request's body; objects: the name is the index key's, so the content is the one
/// empty map, one block shared by every such fact). Every admitted entry at a route states it under
/// the route's name: its commit step does (scheduler.zig commitStep).
pub fn requestFact() Value {
    return .{ .map = &.{} };
}

/// Design 6 (key work is a launched thread): the facts of signing threads: `kernel/sign/<the
/// signing thread's id>`.
pub const SIGN_FACTS = "kernel/sign/";

/// A signing thread's fact — the kernel's request for the host to answer one key operation: its
/// name `kernel/sign/<the thread, base32>`, its content {thread: <the thread's origin>} — a link to
/// the origin (its `sign` frame), never the frame. Stated by the signing thread's first step (`kernel.sign`).
pub fn signFact(a: std.mem.Allocator, thread: []const u8) !struct { name: []const u8, record: Value } {
    const name = try std.mem.concat(a, u8, &.{ SIGN_FACTS, try cidm.format(a, thread) });
    var rec = cbor.MapBuilder.init(a);
    try rec.put("thread", cbor.cidv(thread));
    return .{ .name = name, .record = rec.value() };
}

/// Service requests (plan-host-events.md section 9): `kernel/srv/<service>/<path>`, stated by the
/// kernel for a step's `srv` call (scheduler.zig hSrv). Signing is not one: its facts stay
/// `kernel/sign/`.
pub const SRV_FACTS = "kernel/srv/";

pub const SrvFact = union(enum) { ok: struct { name: []const u8, record: Value }, bad: []const u8 };

/// A service request's fact: its name `kernel/srv/<service>/<path>`, its content {from: <the calling
/// app>, request: <the record the app passed>} — `from` the kernel's to set, the app's own record nested under `request`. `bad`: why the shape is
/// refused — the service not one name segment (empty, or holding `/`), the path empty, either
/// holding a NUL, or the name no fact's name (isEventName: an empty segment, a space).
pub fn srvFact(a: std.mem.Allocator, service: []const u8, path: []const u8, from: []const u8, request: Value) !SrvFact {
    if (service.len == 0 or std.mem.indexOfScalar(u8, service, '/') != null) return .{ .bad = "srv: the service is one name segment: not empty, no `/`" };
    if (path.len == 0) return .{ .bad = "srv: the request path is not empty" };
    if (std.mem.indexOfScalar(u8, service, 0) != null or std.mem.indexOfScalar(u8, path, 0) != null) return .{ .bad = "srv: the service and the request path hold no NUL" };
    const name = try std.mem.concat(a, u8, &.{ SRV_FACTS, service, "/", path });
    if (!isEventName(name)) return .{ .bad = try std.fmt.allocPrint(a, "srv: {s} is not a fact's name (a slash path of segments: no empty segment, no space or NUL)", .{name}) };
    var rec = cbor.MapBuilder.init(a);
    try rec.put("from", cbor.string(from));
    try rec.put("request", request);
    return .{ .ok = .{ .name = name, .record = rec.value() } };
}

/// The subscription service (plan-host-events.md section 9): its statements are the service
/// requests `kernel/srv/sub/<source>/<fact>` — no app and no instance in the name. Each statement is
/// a subscription of its own, naming its route ({route}), or the end of one ({route, end: true});
/// the newest does not replace the older. Two apps following one fact are two statements under the
/// one name.
pub const SUB_SERVICE = "sub";

/// `kernel/srv/sub/<source>/<fact>`.
pub fn subFactName(a: std.mem.Allocator, source: []const u8, fact: []const u8) ![]u8 {
    return std.mem.concat(a, u8, &.{ SRV_FACTS, SUB_SERVICE, "/", source, "/", fact });
}

/// One subscription statement: the app that made it, the route it names, whether it ends it.
pub const Sub = struct { from: []const u8, route: []const u8, end: bool };

/// A subscription statement as its content holds it ({from, request: {route, end?}}), or null when
/// the content is not one (no `from`, no route text, `end` not true when present). Only the kernel
/// states a fact under `kernel/` (underApp), so a row under the subscription's name is the kernel's.
pub fn subOf(rec: Value) ?Sub {
    const from = Value.str(rec.get("from")) orelse return null;
    const req = rec.get("request") orelse return null;
    if (req != .map) return null;
    const route = Value.str(req.get("route")) orelse return null;
    const end = if (req.get("end")) |e| switch (e) {
        .bool => |b| b,
        .null => false,
        else => return null,
    } else false;
    return .{ .from = from, .route = route, .end = end };
}

test "plan-host-events 9: a service request's fact — kernel/srv/<service>/<path> under the kernel's name, the calling app in `from`, the app's record under `request`; the shape refused" {
    var arena = std.heap.ArenaAllocator.init(std.testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    var r = cbor.MapBuilder.init(a);
    try r.put("route", cbor.string("txstatus/status"));
    const f = (try srvFact(a, "sub", "chain/chain/tx/ab", "txstatus", r.value())).ok;
    try std.testing.expectEqualStrings("kernel/srv/sub/chain/chain/tx/ab", f.name);
    try std.testing.expectEqualStrings(f.name, try subFactName(a, "chain", "chain/tx/ab"));
    // Runtime stage B (objects): the content {from, request}; the name is not in it.
    try std.testing.expectEqual(@as(usize, 2), f.record.map.len);
    try std.testing.expect(f.record.get("event") == null and f.record.get("kind") == null and f.record.get("app") == null);
    const s = subOf(f.record).?;
    try std.testing.expectEqualStrings("txstatus", s.from);
    try std.testing.expectEqualStrings("txstatus/status", s.route);
    try std.testing.expect(!s.end);
    try r.put("end", .{ .bool = true });
    try std.testing.expect(subOf((try srvFact(a, "sub", "x/y", "txstatus", r.value())).ok.record).?.end);
    for ([_][2][]const u8{ .{ "", "x" }, .{ "a/b", "x" }, .{ "sub", "" }, .{ "s\x00", "x" }, .{ "sub", "x\x00y" }, .{ "sub", "x//y" }, .{ "sub", "x y" }, .{ "sub", "x/" } }) |c|
        try std.testing.expect(try srvFact(a, c[0], c[1], "app", .null) == .bad);
}

/// A signing thread's origin (design 6): {kind: "thread", sign: <a BRC-100 request frame>,
/// cause: {thread, step?, place}} — no program runs for it; the host's answer ends it.
pub fn isSignOrigin(o: Value) bool {
    if (o != .map) return false;
    if (!std.mem.eql(u8, Value.str(o.get("kind")) orelse "", "thread")) return false;
    return Value.bytesOf(o.get("sign")) != null and o.get("program") == null;
}

test "design 2e: a request fact's name is kernel/request/ and the route's address, one leading `/` dropped; no fact's name: null" {
    var arena = std.heap.ArenaAllocator.init(std.testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    try std.testing.expectEqualStrings("kernel/request/txstatus/say", (try requestFactName(a, "/txstatus/say")).?);
    try std.testing.expectEqualStrings("kernel/request/kernel/claim", (try requestFactName(a, "/kernel/claim")).?);
    try std.testing.expectEqualStrings("kernel/request/txstatus/status", (try requestFactName(a, "txstatus/status")).?);
    try std.testing.expectEqualStrings("kernel/request/.well-known/x", (try requestFactName(a, "/.well-known/x")).?);
    for ([_][]const u8{ "/", "/site/deep/", "/a//b", "//a" }) |x| try std.testing.expect((try requestFactName(a, x)) == null);
    // {}: no entry hash (runtime stage B, E1), no name (objects: the name is the index key's).
    const r = requestFact();
    try std.testing.expectEqual(@as(usize, 0), r.map.len);
}

test "event names (0.5.0): segments, the app's own first segment" {
    try std.testing.expect(isEventName("amm/pool/abc"));
    try std.testing.expect(isEventName("amm"));
    try std.testing.expect(!isEventName(""));
    try std.testing.expect(!isEventName("/amm"));
    try std.testing.expect(!isEventName("amm/"));
    try std.testing.expect(!isEventName("amm//x"));
    try std.testing.expect(!isEventName("amm/a b"));
    try std.testing.expect(underApp("amm/pool/x", "amm"));
    try std.testing.expect(underApp("amm", "amm"));
    try std.testing.expect(!underApp("ammx/pool", "amm"));
    try std.testing.expect(!underApp("pool", "amm"));
}

test "contentOf (runtime stage B, objects): the stated map without `event`, the fields as they are; nothing of the kernel's in it" {
    var arena = std.heap.ArenaAllocator.init(std.testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    var m = cbor.MapBuilder.init(a);
    try m.put("event", cbor.string("overlay/x"));
    try m.put("topic", cbor.string("tm_ab"));
    const rec = try contentOf(a, m.value());
    try std.testing.expectEqual(@as(usize, 1), rec.map.len);
    try std.testing.expectEqualStrings("tm_ab", Value.str(rec.get("topic")).?);
    // The same fields under another name: the same content (one block).
    var n = cbor.MapBuilder.init(a);
    try n.put("topic", cbor.string("tm_ab"));
    try n.put("event", cbor.string("overlay/y"));
    try std.testing.expectEqualSlices(u8, try cbor.cidOfValue(a, rec), try cbor.cidOfValue(a, try contentOf(a, n.value())));
    // `kind` and `app` are plain fields of the app's.
    try n.put("kind", cbor.string("mail"));
    try n.put("app", cbor.string("someone-else"));
    const k = try contentOf(a, n.value());
    try std.testing.expectEqual(@as(usize, 3), k.map.len);
    try std.testing.expectEqualStrings("mail", Value.str(k.get("kind")).?);
    // Only `event`: the empty map.
    var e = cbor.MapBuilder.init(a);
    try e.put("event", cbor.string("x"));
    try std.testing.expectEqual(@as(usize, 0), (try contentOf(a, e.value())).map.len);
}

pub fn stampOf(v: ?Value) ?syscalls.Stamp {
    const t = v orelse return null;
    if (t != .array or t.array.len != 2) return null;
    const s = Value.intOf(t.array[0]) orelse return null;
    const n = Value.intOf(t.array[1]) orelse return null;
    return .{ .sec = @intCast(s), .nsec = @intCast(n) };
}

/// The one entry encoding: {kind: "log", prev, time} and exactly one of genesis |
/// request (+ door) | event (+ name, door). No signature on any of them.
pub fn isLogEntry(e: Value) bool {
    if (e != .map) return false;
    if (!std.mem.eql(u8, Value.str(e.get("kind")) orelse "", "log")) return false;
    var count: usize = 0;
    for ([_][]const u8{ "genesis", "event", "request" }) |k| {
        if (e.get(k) != null) count += 1;
    }
    if (count != 1) return false;
    for (e.map) |x| {
        const known = for ([_][]const u8{ "kind", "prev", "time", "genesis", "event", "request", "name", "door" }) |k| {
            if (std.mem.eql(u8, x.key, k)) break true;
        } else false;
        if (!known) return false;
    }
    if (e.get("genesis")) |g| {
        if (g != .cid) return false;
        return e.get("name") == null and e.get("door") == null;
    }
    // Kernel-app stage 4: the door is a block of its own (the admitting step's kernel part links it).
    const d = e.get("door") orelse return false;
    if (d != .cid) return false;
    if (e.get("request")) |r| {
        if (r != .cid) return false;
        return e.get("name") == null;
    }
    if (e.get("event").? != .cid) return false;
    const name = Value.str(e.get("name")) orelse return false;
    return dispatch.isBox(name);
}

/// A request record (SPEC 2): {kind: "request", payload: {method, path, query, headers: {name:
/// text}, body: bytes}, signature?: {scheme: text, …}}. Its form only; who it is from is door.zig's.
pub fn isRequest(x: ?Value) bool {
    const r = x orelse return false;
    if (r != .map) return false;
    if (!std.mem.eql(u8, Value.str(r.get("kind")) orelse "", "request")) return false;
    for (r.map) |e| if (!std.mem.eql(u8, e.key, "kind") and !std.mem.eql(u8, e.key, "payload") and !std.mem.eql(u8, e.key, "signature")) return false;
    const p = r.get("payload") orelse return false;
    if (p != .map) return false;
    for ([_][]const u8{ "method", "path", "query" }) |k| if (Value.str(p.get(k)) == null) return false;
    if ((Value.str(p.get("method")).?).len == 0) return false;
    const h = p.get("headers") orelse return false;
    if (h != .map) return false;
    for (h.map) |e| if (e.value != .string) return false;
    if (Value.bytesOf(p.get("body")) == null) return false;
    if (r.get("signature")) |s| {
        if (s != .map) return false;
        if (Value.str(s.get("scheme")) == null) return false;
    }
    return true;
}

pub const Kept = union(enum) { ok: Value, bad: []const u8 };

/// WP-K10: a request record as the kernel takes it (CHECK, before anything reads it). The request
/// record keeps only the headers a request signs (authfetch.isSignedHeader, the one list), each
/// name lower-cased, each value as given; the rest — unsigned — is dropped. A record of the `signed`
/// scheme is taken as it is: its signature covers the whole payload, so every header in it is
/// signed. Nothing to change (every header kept, every name lower-case already): the record itself,
/// its CID unchanged. Two kept names alike once lower-cased: `bad` (the host's defect). The record
/// is isRequest's already.
pub fn keptRequest(a: std.mem.Allocator, rec: Value) !Kept {
    if (rec.get("signature")) |sig| if (std.mem.eql(u8, Value.str(sig.get("scheme")) orelse "", doorm.SIGNED)) return .{ .ok = rec };
    const p = rec.get("payload").?;
    const hs = p.get("headers").?.map;
    var kept = std.array_list.Managed(cbor.Entry).init(a);
    var same = true;
    for (hs) |e| {
        if (!authfetch.isSignedHeader(e.key)) {
            same = false;
            continue;
        }
        const k = try std.ascii.allocLowerString(a, e.key);
        if (!std.mem.eql(u8, k, e.key)) same = false;
        for (kept.items) |x| if (std.mem.eql(u8, x.key, k)) return .{ .bad = try std.fmt.allocPrint(a, "check: two request headers named {s} once lower-cased", .{k}) };
        try kept.append(.{ .key = k, .value = e.value });
    }
    if (same) return .{ .ok = rec };
    var pm = cbor.MapBuilder.init(a);
    for (p.map) |e| try pm.put(e.key, if (std.mem.eql(u8, e.key, "headers")) Value{ .map = kept.items } else e.value);
    var rm = cbor.MapBuilder.init(a);
    for (rec.map) |e| try rm.put(e.key, if (std.mem.eql(u8, e.key, "payload")) pm.value() else e.value);
    return .{ .ok = rm.value() };
}

/// Whether a request record carries a signature (an arrival of kind (a), SPEC 1).
pub fn isSigned(r: Value) bool {
    return r.get("signature") != null;
}

/// The BRC-43 protocol and key the `signed` scheme signs under (BRC-169 §7.2's message signing).
pub const MESSAGE_PROTOCOL = "metanet handles envelope";
pub const MESSAGE_KEY_ID = "send";

fn isCidMap(v: ?Value) bool {
    const m = v orelse return false;
    if (m != .map) return false;
    for (m.map) |e| if (e.value != .cid) return false;
    return true;
}

/// The genesis fields gone (`domain` in format 18, the rest in format 12 and before): a genesis
/// naming one is refused.
const gone_fields = [_][]const u8{ "domain", "owner", "root", "roles", "programs", "middleware", "scopes", "peers", "addressBook", "names", "collect", "dispatch", "feeds", "resolveOrigin", "ownerMessagebox", "host", "attest", "jobs", "subscriptions", "reads" };

/// The genesis record (format 18).
pub fn isGenesis(x: ?Value) bool {
    const g = x orelse return false;
    if (g != .map) return false;
    if (!std.mem.eql(u8, Value.str(g.get("kind")) orelse return false, "genesis")) return false;
    if (!isKey(Value.bytesOf(g.get("identity")) orelse return false)) return false;
    for (gone_fields) |k| if (g.get(k) != null) return false;
    if (Value.str(g.get("handle")) == null) return false;
    const rows = g.get("routes") orelse return false;
    if (rows != .array) return false;
    var scratch: [4096]u8 = undefined;
    var fba = std.heap.FixedBufferAllocator.init(&scratch);
    for (rows.array) |r| {
        fba.reset();
        const bad = dispatch.problem(fba.allocator(), r) catch return false;
        if (bad != null) return false;
    }
    // The starting grants: {<role>: [key …]}, each role grantable (root, <app>.<role>).
    if (g.get("grants")) |gs| {
        if (gs != .map) return false;
        for (gs.map) |e| {
            if (!grants.isGrantable(e.key) or e.value != .array) return false;
            for (e.value.array) |k| if (!isKey(Value.bytesOf(k) orelse return false)) return false;
        }
    }
    // Call permissions (grants.zig): {<caller>: {<callee>: [<name> …] | "*"}} and {<caller>: [<service> …]},
    // stated by the genesis's step when the genesis is processed.
    if (g.get("calls")) |cs| {
        if (cs != .map) return false;
        for (cs.map) |byc| {
            if (!grants.isParty(byc.key) or byc.value != .map) return false;
            for (byc.value.map) |byt| {
                if (!grants.isParty(byt.key)) return false;
                if (Value.str(byt.value)) |any| {
                    if (!std.mem.eql(u8, any, grants.ANY)) return false;
                } else if (byt.value == .array) {
                    for (byt.value.array) |nm| if (!grants.isCallName(Value.str(nm) orelse return false)) return false;
                } else return false;
            }
        }
    }
    if (g.get("services")) |sv| {
        if (sv != .map) return false;
        for (sv.map) |e| {
            if (!grants.isParty(e.key) or e.value != .array) return false;
            for (e.value.array) |svc| if (!grants.isService(Value.str(svc) orelse return false)) return false;
        }
    }
    if (g.get("defaults")) |d| {
        if (d != .map) return false;
        for (d.map) |e| if (e.value != .string) return false;
    }
    if (g.get("tree")) |t| if (Value.cidOf(t) == null or cidm.codecOf(Value.cidOf(t).?) != cidm.GIT_RAW) return false;
    // An image's installed apps (#141): {<head name>: <record CID>}, each head stated
    // (`kernel/head/<head name>`) when the genesis is processed. Not `main` (the tree's), `claim` or
    // `grants` (reserved names).
    if (g.get("heads")) |hs| {
        if (!isCidMap(hs)) return false;
        for (hs.map) |e| {
            if (e.key.len == 0 or std.mem.indexOfAny(u8, e.key, " \t\n\r\x0b\x0c\x00") != null) return false;
            for ([_][]const u8{ "main", "claim", "grants" }) |k| if (std.mem.eql(u8, e.key, k)) return false;
        }
    }
    return true;
}

fn k10Record(a: std.mem.Allocator, headers: []const [2][]const u8, sig: ?Value) !Value {
    var h = cbor.MapBuilder.init(a);
    for (headers) |x| try h.put(x[0], cbor.string(x[1]));
    var p = cbor.MapBuilder.init(a);
    try p.put("method", cbor.string("POST"));
    try p.put("path", cbor.string("/x"));
    try p.put("query", cbor.string("?q=1"));
    try p.put("headers", h.value());
    try p.put("body", .{ .bytes = "b" });
    var r = cbor.MapBuilder.init(a);
    try r.put("kind", cbor.string("request"));
    try r.put("payload", p.value());
    if (sig) |s| try r.put("signature", s);
    return r.value();
}

fn k10Sig(a: std.mem.Allocator, scheme: []const u8) !Value {
    var s = cbor.MapBuilder.init(a);
    try s.put("scheme", cbor.string(scheme));
    try s.put("nonce", cbor.string("n"));
    return s.value();
}

test "keptRequest (WP-K10): only the signed headers, names lower-cased, values as given; nothing to change: the record itself" {
    var arena = std.heap.ArenaAllocator.init(std.testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    // Every header kept, lower-case already: the same record (the same CID).
    const plain = try k10Record(a, &.{ .{ "content-type", "application/cbor; charset=x" }, .{ "x-bsv-topic", "t" } }, null);
    const same = (try keptRequest(a, plain)).ok;
    try std.testing.expectEqualSlices(u8, try cbor.encode(a, plain), try cbor.encode(a, same));
    // Extras, mixed case, an x-bsv-auth-* header: only the signed set, lower-cased; values verbatim.
    for ([_]?Value{ null, try k10Sig(a, "brc104") }) |sig| {
        const rec = try k10Record(a, &.{
            .{ "Cookie", "a=1" },              .{ "Content-Type", "application/cbor; charset=x" }, .{ "User-Agent", "Go-http-client/1.1" },
            .{ "X-Bsv-Topic", "T" },           .{ "x-bsv-auth-nonce", "n" },                       .{ "X-BSV-AUTH-SIGNATURE", "s" },
            .{ "AUTHORIZATION", "Bearer Z" }, .{ "x-aggregation", "yes" },                         .{ "if-none-match", "\"e\"" },
        }, sig);
        const kept = (try keptRequest(a, rec)).ok;
        const hs = kept.get("payload").?.get("headers").?;
        try std.testing.expectEqual(@as(usize, 3), hs.map.len);
        try std.testing.expectEqualStrings("application/cbor; charset=x", Value.str(hs.get("content-type")).?);
        try std.testing.expectEqualStrings("T", Value.str(hs.get("x-bsv-topic")).?);
        try std.testing.expectEqualStrings("Bearer Z", Value.str(hs.get("authorization")).?);
        // The rest of the record as it was: the record built with the kept headers alone.
        const want = try k10Record(a, &.{ .{ "content-type", "application/cbor; charset=x" }, .{ "x-bsv-topic", "T" }, .{ "authorization", "Bearer Z" } }, sig);
        try std.testing.expectEqualSlices(u8, try cbor.encode(a, want), try cbor.encode(a, kept));
        try std.testing.expect(isRequest(kept));
    }
    // A `signed` record: taken as it is, every header (its signature covers the whole payload).
    const signed = try k10Record(a, &.{ .{ "Cookie", "a=1" }, .{ "content-type", "x/y" } }, try k10Sig(a, "signed"));
    try std.testing.expectEqualSlices(u8, try cbor.encode(a, signed), try cbor.encode(a, (try keptRequest(a, signed)).ok));
    // Two kept names alike once lower-cased: the host's defect.
    const twice = try k10Record(a, &.{ .{ "Content-Type", "a/b" }, .{ "content-type", "a/b" } }, null);
    try std.testing.expect((try keptRequest(a, twice)) == .bad);
    // Two DROPPED names alike: no matter, both gone.
    const dropped = try k10Record(a, &.{ .{ "Cookie", "a" }, .{ "cookie", "b" } }, null);
    try std.testing.expectEqual(@as(usize, 0), (try keptRequest(a, dropped)).ok.get("payload").?.get("headers").?.map.len);
}

/// A compressed secp256k1 key as format-2 records hold it (#33): 33 bytes, 02 or 03 first.
pub fn isKey(b: []const u8) bool {
    return b.len == 33 and (b[0] == 2 or b[0] == 3);
}

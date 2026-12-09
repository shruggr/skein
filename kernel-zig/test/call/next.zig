//! The skein-next test program (wasm32-wasi; kernel-zig/test/call/build-next.sh builds it into
//! next.wasm, committed; src/runtime_test.zig drives it). One program of the app `next`
//! (role `main`), written against the raw `skein` imports and the SDK's dag-cbor codec.
//!
//! As a call (input kind "call"), by `fn`:
//!   pass        a check: {pass: {}}
//!   reject      a check: {reject: {status: 418, code: "ERR_NO", reason: "no"}}
//!   store       a check: puts {kind: "checked", n: 1}, hands the package on rewritten (payload.body
//!               replaced by that record's CID) with the block named: {pass: {request, blocks: [cid]}}
//!   principal   a check: passes a principal on (the 33-byte key in the payload body)
//!   unspent     a check: refuses ("already spent") when the head next/spent is set, else passes
//!   read        a read row's handler: {status: 200, body: dag-cbor {read: path}}
//!   fakepass    a check claiming a chain pass of its own: {pass: {txid: <32 bytes>}} (never kept)
//!   srcevents   the `events` import with the arg's `frame`, else the row's `frame` setting (default
//!               {name: "next/ping", latest: true}; a `source` in it reads that source's facts): as a check, a
//!               refusal saying what it saw — {reject: {status: 418, code: "ERR_SEEN", reason: "rows
//!               <n> <last row's name | ->" | "error <the import's error>"}}; as a read or a plain
//!               call, {status: 200, body: dag-cbor {rows} | {error}}
//!   srckeep     a check: srcevents' read; no row → the same refusal; else the last row's record put
//!               as this instance's own block and named: {pass: {blocks: [<its CID>]}}
//!   signin      design 6: sign(<arg's frame, else the request's body>) from an in-VM call — from a
//!               step, stdout the signing thread's identity; from a check, {reject: {status: 418,
//!               code: "ERR_SIGN", reason: <the import's error>}}; from a read, {status: 200, body:
//!               dag-cbor {error}}
//!   srvin       plan-host-events 9: srv(arg's service, path, record) from an in-VM call — from a
//!               step, stdout "stated"; from a check, {reject: {status: 418, code: "ERR_SRV",
//!               reason: <the import's error>}}; from a read, {status: 200, body: dag-cbor {error}}
//! As a step (input kind "step"), by `args.fn`:
//!   handle      {status: 200, type: "application/cbor", body: dag-cbor {path, caller?, body?}};
//!               path /spend advances next/spent; path /ping emits the fact next/ping; path /watch
//!               emits the fact next/watching/<the body as text> (plan-facts-index step 5); path
//!               /pings emits, for each byte of the body, the fact next/ping {v: <that byte as text>}
//!               (body "aba": A, B, A under one name in one step), then answers with the step's own
//!               `events` read of next/ping: {seen: [v of every row], latest: v of the latest row}
//!               path /follow (plan-host-events 9): body dag-cbor {source, fact, route, end?} → the
//!               service request srv("sub", "<source>/<fact>", {route, end?}) — the kernel's fact
//!               kernel/srv/sub/<source>/<fact> (end true: that route's subscription ended);
//!               path /submitfact (S2): body dag-cbor {name: <txid>/<rest…>, beef?: bytes} → the fact
//!               next/submitting/<name> {beef} (no beef in the body: none in the fact);
//!               answered as any other path, {path, body}
//!   launch      launches a thread of `args.row.prog` on {fn: "child"}; awaits it unless the row's
//!               `nowait`; answers with what it launched, or (resumed) what the child finished with
//!   child       stdout "child"
//!   awaitname   awaits the fact next/ping; resumed, answers with the event's name
//!   on          on("next/ping", "main.onping"); with the row's `nofn`, on("next/ping", "")
//!   onping      advances next/pinged to the event record
//!   deadline    calls the old `deadline` import: answers with what it returned (52: unknown)
//!   emitkey     emits a message to a key: answers with the error
//!   emitname    emits a fact named by the body (design 2d: one not under the app is refused; a
//!               body ending "+app" also asks for app "kernel"): answers {error} or {emitted}
//!   event       an event row's handler (a ping route's): advances next/event to the package
//!   srcstep     the `events` import from a step with the row's `frame` (default as srcevents):
//!               answers {rows} | {error}
//!   sign        design 6: sign(<the request's body: a BRC-100 request frame>) — with the row's
//!               `incall`, through an in-VM call of this program's `signin` — → the signing thread;
//!               refused: answers {error}; with the row's `nowait`, answers {thread}; else awaits it
//!               and, resumed, answers the `resolved` entry {thread, state, result, error}
//!   signvia     design 6 through the signer app (head signer/app, its program `signer`): the named
//!               in-VM call fn sign {frame: <the body>} under the row's `purpose` (none: unnamed) →
//!               the app's answer: {error} answered as is; {thread} answered (row `nowait`) or
//!               awaited and, resumed, the `resolved` entry answered; a kernel refusal of the call
//!               answers {error}
//!   oldwallet   calls the old `wallet` import: answers with what it returned (52: no such import)
//!   srvstep     plan-host-events 9: srv(<the body, dag-cbor {service, path, record}>) — with the
//!               row's `incall`, through an in-VM call of this program's `srvin` — answers {stated:
//!               true} or {error}
const std = @import("std");
const cbor = @import("cbor");
const Value = cbor.Value;

const sk = struct {
    extern "skein" fn input(out: [*]u8, cap: u32) i32;
    extern "skein" fn get(cid: [*]const u8, cid_len: u32, out: [*]u8, cap: u32) i32;
    extern "skein" fn put(data: [*]const u8, len: u32, out: [*]u8, cap: u32) i32;
    extern "skein" fn head(name: [*]const u8, name_len: u32, out: [*]u8, cap: u32) i32;
    extern "skein" fn advance(name: [*]const u8, name_len: u32, tree: [*]const u8, tree_len: u32) i32;
    extern "skein" fn launch(prog: [*]const u8, prog_len: u32, args: [*]const u8, args_len: u32, out: [*]u8, cap: u32) i32;
    extern "skein" fn await(x: [*]const u8, len: u32) i32;
    extern "skein" fn emit(msg: [*]const u8, len: u32, out: [*]u8, cap: u32) i32;
    extern "skein" fn on(name: [*]const u8, name_len: u32, func: [*]const u8, func_len: u32) i32;
    extern "skein" fn deadline(until: i64) i32;
    extern "skein" fn take(out: [*]u8, cap: u32) i32;
    extern "skein" fn @"error"(out: [*]u8, cap: u32) i32;
    extern "skein" fn events(q: [*]const u8, len: u32, out: [*]u8, cap: u32) i32;
    extern "skein" fn call(prog: [*]const u8, prog_len: u32, func: [*]const u8, func_len: u32, arg: [*]const u8, arg_len: u32, out: [*]u8, cap: u32) i32;
    extern "skein" fn callAs(prog: [*]const u8, prog_len: u32, func: [*]const u8, func_len: u32, name: [*]const u8, name_len: u32, arg: [*]const u8, arg_len: u32, out: [*]u8, cap: u32) i32;
    extern "skein" fn sign(frame: [*]const u8, len: u32, out: [*]u8, cap: u32) i32;
    extern "skein" fn srv(service: [*]const u8, service_len: u32, path: [*]const u8, path_len: u32, rec: [*]const u8, rec_len: u32) i32;
    extern "skein" fn wallet(frame: [*]const u8, len: u32, out: [*]u8, cap: u32) i32;
};

/// The step's own `events` read of next/ping (`latest` or every row): the rows' `v`, in order.
fn pingsSeen(a: std.mem.Allocator, latest: bool) []Value {
    var q = cbor.MapBuilder.init(a);
    q.put("name", cbor.string("next/ping")) catch fail("oom");
    if (latest) q.put("latest", .{ .bool = true }) catch fail("oom");
    const b = cbor.encode(a, q.value()) catch fail("encode");
    const rows = cbor.decode(a, result(a, sk.events(b.ptr, @intCast(b.len), &scratch, 0), "events")) catch fail("decode");
    if (rows != .array) fail("events: not a list");
    const out = a.alloc(Value, rows.array.len) catch fail("oom");
    for (rows.array, out) |r, *o| o.* = (r.get("record") orelse fail("events: no record")).get("v") orelse Value.null;
    return out;
}

/// srv(q.service, q.path, q.record as dag-cbor): what the import returned.
fn srvOf(a: std.mem.Allocator, q: Value) i32 {
    const service = Value.str(q.get("service")) orelse "";
    const path = Value.str(q.get("path")) orelse "";
    const r = cbor.encode(a, q.get("record") orelse Value.null) catch fail("encode");
    return sk.srv(service.ptr, @intCast(service.len), path.ptr, @intCast(path.len), r.ptr, @intCast(r.len));
}

fn io() std.Io {
    return std.Io.Threaded.global_single_threaded.io();
}

var errbuf: [1024]u8 = undefined;

fn lastError() []const u8 {
    const n = sk.@"error"(&errbuf, errbuf.len);
    return if (n > 0) errbuf[0..@min(@as(usize, @intCast(n)), errbuf.len)] else "";
}

fn fail(what: []const u8) noreturn {
    var out: [1200]u8 = undefined;
    const line = std.fmt.bufPrint(&out, "next: {s}: {s}\n", .{ what, lastError() }) catch "next: failed\n";
    std.Io.File.stderr().writeStreamingAll(io(), line) catch {};
    std.process.exit(1);
}

fn result(a: std.mem.Allocator, n0: i32, what: []const u8) []u8 {
    if (n0 < 0) fail(what);
    const n: usize = @intCast(n0);
    const big = a.alloc(u8, n) catch fail("oom");
    if (n > 0 and sk.take(big.ptr, @intCast(n)) != n0) fail("take");
    return big;
}

var scratch: [1]u8 = undefined;

fn putValue(a: std.mem.Allocator, v: Value) []u8 {
    const b = cbor.encode(a, v) catch fail("encode");
    return result(a, sk.put(b.ptr, @intCast(b.len), &scratch, 0), "put");
}

fn getValue(a: std.mem.Allocator, c: []const u8) Value {
    const b = result(a, sk.get(c.ptr, @intCast(c.len), &scratch, 0), "get");
    return cbor.decode(a, b) catch fail("decode");
}

fn advance(name: []const u8, c: []const u8) void {
    if (sk.advance(name.ptr, @intCast(name.len), c.ptr, @intCast(c.len)) < 0) fail("advance");
}

/// The tree CID a head names (the test fails when it names none).
fn headCid(a: std.mem.Allocator, name: []const u8) []u8 {
    const n = sk.head(name.ptr, @intCast(name.len), &scratch, 0);
    if (n <= 0) fail("head");
    return result(a, n, "head");
}

fn hasHead(a: std.mem.Allocator, name: []const u8) bool {
    const n = sk.head(name.ptr, @intCast(name.len), &scratch, 0);
    if (n < 0) fail("head");
    _ = a;
    return n > 0;
}

fn write(a: std.mem.Allocator, v: Value) void {
    const b = cbor.encode(a, v) catch fail("encode");
    std.Io.File.stdout().writeStreamingAll(io(), b) catch {};
}

fn answer(a: std.mem.Allocator, body: Value) void {
    var m = cbor.MapBuilder.init(a);
    m.put("status", cbor.int(200)) catch fail("oom");
    m.put("type", cbor.string("application/cbor")) catch fail("oom");
    m.put("body", .{ .bytes = cbor.encode(a, body) catch fail("encode") }) catch fail("oom");
    write(a, m.value());
}

fn wrap(a: std.mem.Allocator, key: []const u8, v: Value) Value {
    var m = cbor.MapBuilder.init(a);
    m.put(key, v) catch fail("oom");
    return m.value();
}

/// The `events` import with `query` (null: {name: "next/ping", latest: true}): the decoded rows, or
/// the error text.
const Seen = union(enum) { rows: Value, err: []const u8 };
fn eventsWith(a: std.mem.Allocator, query: ?Value) Seen {
    const q = query orelse blk: {
        var m = cbor.MapBuilder.init(a);
        m.put("name", cbor.string("next/ping")) catch fail("oom");
        m.put("latest", .{ .bool = true }) catch fail("oom");
        break :blk m.value();
    };
    const b = cbor.encode(a, q) catch fail("encode");
    const n = sk.events(b.ptr, @intCast(b.len), &scratch, 0);
    if (n < 0) return .{ .err = a.dupe(u8, lastError()) catch fail("oom") };
    return .{ .rows = cbor.decode(a, result(a, n, "events")) catch fail("decode") };
}

/// The query: the arg's `frame`, else its row's `frame` setting; null: the default.
fn frameOf(arg: Value) ?Value {
    if (arg != .map) return null;
    const f = arg.get("frame") orelse (if (arg.get("row")) |r| (if (r == .map) r.get("frame") else null) else null) orelse return null;
    return if (f == .map) f else null;
}

/// A check's refusal saying what it saw.
fn seenRefusal(a: std.mem.Allocator, seen: Seen) Value {
    var r = cbor.MapBuilder.init(a);
    r.put("status", cbor.int(418)) catch fail("oom");
    r.put("code", cbor.string("ERR_SEEN")) catch fail("oom");
    r.put("reason", cbor.string(seenText(a, seen))) catch fail("oom");
    return wrap(a, "reject", r.value());
}

fn seenText(a: std.mem.Allocator, x: Seen) []const u8 {
    return switch (x) {
        .err => |e| std.fmt.allocPrint(a, "error {s}", .{e}) catch fail("oom"),
        .rows => |r| blk: {
            const items = if (r == .array) r.array else &[_]Value{};
            const last = if (items.len > 0) Value.str(items[items.len - 1].get("name")) orelse "?" else "-";
            break :blk std.fmt.allocPrint(a, "rows {d} {s}", .{ items.len, last }) catch fail("oom");
        },
    };
}

fn seenValue(a: std.mem.Allocator, x: Seen) Value {
    return switch (x) {
        .err => |e| wrap(a, "error", cbor.string(e)),
        .rows => |r| wrap(a, "rows", r),
    };
}

pub fn main() u8 {
    var arena = std.heap.ArenaAllocator.init(std.heap.wasm_allocator);
    const a = arena.allocator();
    const in = cbor.decode(a, result(a, sk.input(&scratch, 0), "input")) catch fail("input");
    const kind = Value.str(in.get("kind")) orelse fail("no kind");
    if (std.mem.eql(u8, kind, "call")) return call(a, in);
    const args = in.get("args") orelse fail("no args");
    const func = Value.str(args.get("fn")) orelse fail("no fn");
    const row = args.get("row") orelse Value.null;
    if (std.mem.eql(u8, func, "handle")) {
        const path = Value.str(args.get("path")) orelse "";
        // Design 2c: a visible run count — a body "counted", or the path /submitcounted (its body a
        // BEEF chain.beef takes), says so on stderr (the step's line).
        const counted_body = if (Value.bytesOf(args.get("body"))) |bd| std.mem.eql(u8, bd, "counted") else false;
        if (counted_body or std.mem.eql(u8, path, "/submitcounted")) {
            std.Io.File.stderr().writeStreamingAll(io(), "counted-run") catch {};
        }
        // Design 2c: a handler that fails (exit 1) after moving a head — its error is its own saved
        // state; the head move is dropped with it.
        if (std.mem.eql(u8, path, "/boom") or std.mem.eql(u8, path, "/submitboom")) {
            advance("next/boomed", putValue(a, wrap(a, "boomed", cbor.string(path))));
            fail("boom");
        }
        if (std.mem.eql(u8, path, "/spend")) advance("next/spent", putValue(a, wrap(a, "spent", cbor.string(path))));
        if (std.mem.eql(u8, path, "/ping")) _ = result(a, sk.emit(blk: {
            const b = cbor.encode(a, wrap(a, "event", cbor.string("next/ping"))) catch fail("encode");
            break :blk b.ptr;
        }, @intCast((cbor.encode(a, wrap(a, "event", cbor.string("next/ping"))) catch fail("encode")).len), &scratch, 0), "emit");
        // plan-facts-index step 5: a watch from app code — the fact next/watching/<the body as text>
        // (body e.g. "tx/<txid>/svc": the host registers it with the node, callback next/svc).
        if (std.mem.eql(u8, path, "/watch")) {
            const tail = Value.bytesOf(args.get("body")) orelse fail("/watch: no body");
            const name = std.mem.concat(a, u8, &.{ "next/watching/", tail }) catch fail("oom");
            const b = cbor.encode(a, wrap(a, "event", cbor.string(name))) catch fail("encode");
            _ = result(a, sk.emit(b.ptr, @intCast(b.len), &scratch, 0), "emit");
        }
        // B1 (build-1color.md): a fact emitted again in one step — each byte of the body one next/ping.
        if (std.mem.eql(u8, path, "/pings")) {
            const vs = Value.bytesOf(args.get("body")) orelse fail("/pings: no body");
            for (vs) |ch| {
                var ev = cbor.MapBuilder.init(a);
                ev.put("event", cbor.string("next/ping")) catch fail("oom");
                ev.put("v", cbor.string(a.dupe(u8, &.{ch}) catch fail("oom"))) catch fail("oom");
                const b = cbor.encode(a, ev.value()) catch fail("encode");
                _ = result(a, sk.emit(b.ptr, @intCast(b.len), &scratch, 0), "emit");
            }
            var m = cbor.MapBuilder.init(a);
            m.put("seen", .{ .array = pingsSeen(a, false) }) catch fail("oom");
            const last = pingsSeen(a, true);
            m.put("latest", if (last.len > 0) last[last.len - 1] else Value.null) catch fail("oom");
            answer(a, m.value());
            return 0;
        }
        // plan-host-events 9: a subscription stated — body dag-cbor {source, fact, route, end?} → the
        // service request srv("sub", "<source>/<fact>", {route, end?}).
        if (std.mem.eql(u8, path, "/follow")) {
            const body = cbor.decode(a, Value.bytesOf(args.get("body")) orelse fail("/follow: no body")) catch fail("/follow: not dag-cbor");
            const src = Value.str(body.get("source")) orelse fail("/follow: no source");
            const fact = Value.str(body.get("fact")) orelse fail("/follow: no fact");
            var rq = cbor.MapBuilder.init(a);
            rq.put("route", body.get("route") orelse fail("/follow: no route")) catch fail("oom");
            if (body.get("end")) |e| rq.put("end", e) catch fail("oom");
            const r = cbor.encode(a, rq.value()) catch fail("encode");
            const sp = std.mem.concat(a, u8, &.{ src, "/", fact }) catch fail("oom");
            if (sk.srv("sub", 3, sp.ptr, @intCast(sp.len), r.ptr, @intCast(r.len)) < 0) fail("srv");
        }
        // S2 (BUILD-pool-services): a submit fact — body dag-cbor {name: <txid>/<rest…>, beef: bytes} →
        // the fact next/submitting/<name> {beef} (the host submits the beef to /next/<rest…> here).
        if (std.mem.eql(u8, path, "/submitfact")) {
            const body = cbor.decode(a, Value.bytesOf(args.get("body")) orelse fail("/submitfact: no body")) catch fail("/submitfact: not dag-cbor");
            const tail = Value.str(body.get("name")) orelse fail("/submitfact: no name");
            var ev = cbor.MapBuilder.init(a);
            ev.put("event", cbor.string(std.mem.concat(a, u8, &.{ "next/submitting/", tail }) catch fail("oom"))) catch fail("oom");
            if (body.get("beef")) |bf| ev.put("beef", bf) catch fail("oom");
            const b = cbor.encode(a, ev.value()) catch fail("encode");
            _ = result(a, sk.emit(b.ptr, @intCast(b.len), &scratch, 0), "emit");
        }
        var m = cbor.MapBuilder.init(a);
        m.put("path", cbor.string(path)) catch fail("oom");
        if (Value.bytesOf(args.get("caller"))) |c| m.put("caller", .{ .bytes = c }) catch fail("oom");
        if (args.get("body")) |b| m.put("body", b) catch fail("oom");
        answer(a, m.value());
        return 0;
    }
    if (std.mem.eql(u8, func, "launch")) {
        if (in.get("resolved")) |rs| {
            const first = rs.array[0];
            // T1: a child that exited 1 — `resolved` says errored, with the message.
            if (std.mem.eql(u8, Value.str(first.get("state")) orelse "", "errored")) {
                const em = first.get("error") orelse fail("no error");
                answer(a, wrap(a, "errored", em.get("message") orelse Value.null));
                return 0;
            }
            const res = first.get("result") orelse fail("no result");
            answer(a, wrap(a, "resolved", .{ .bytes = Value.bytesOf(res.get("stdout")) orelse "" }));
            return 0;
        }
        const prog = Value.cidOf(row.get("prog")) orelse fail("the row names no prog");
        const ac = putValue(a, wrap(a, "fn", cbor.string(if (row.get("failchild") != null) "failchild" else "child")));
        const child = result(a, sk.launch(prog.ptr, @intCast(prog.len), ac.ptr, @intCast(ac.len), &scratch, 0), "launch");
        if (row.get("nowait") != null) {
            answer(a, wrap(a, "launched", cbor.cidv(child)));
            return 0;
        }
        // Q-T5: a launcher that fails after launching — its launch is dropped.
        if (row.get("failafter") != null) fail("failafter");
        // T1: a fact emitted before the await — kept with the step.
        if (row.get("emitfirst") != null) {
            const b = cbor.encode(a, wrap(a, "event", cbor.string("next/ping"))) catch fail("encode");
            _ = result(a, sk.emit(b.ptr, @intCast(b.len), &scratch, 0), "emit");
        }
        // T1 (Q-T3): an accepted await ends the step here; nothing after it runs.
        if (sk.await(child.ptr, @intCast(child.len)) < 0) fail("await");
        advance("next/after-await", putValue(a, wrap(a, "after", cbor.cidv(child))));
        answer(a, wrap(a, "launched", cbor.cidv(child)));
        return 0;
    }
    // T1 (Q-T4): await a thread named by the body (its CID's bytes) — at rest already: resumed at once.
    if (std.mem.eql(u8, func, "awaitthread")) {
        if (in.get("resolved")) |rs| {
            const first = rs.array[0];
            const res = first.get("result") orelse fail("no result");
            answer(a, wrap(a, "resolved", .{ .bytes = Value.bytesOf(res.get("stdout")) orelse "" }));
            return 0;
        }
        const t = Value.bytesOf(args.get("body")) orelse fail("no body");
        if (sk.await(t.ptr, @intCast(t.len)) < 0) {
            answer(a, wrap(a, "error", cbor.string(lastError())));
            return 0;
        }
        fail("await returned");
    }
    // T1: launch two, await the first; resumed, await the second (at rest by then: at once); then
    // answer both results, in order.
    if (std.mem.eql(u8, func, "launch2")) {
        const step = Value.intOf(in.get("step")) orelse fail("no step");
        if (step == 1) {
            const prog = Value.cidOf(row.get("prog")) orelse fail("the row names no prog");
            const ac1 = putValue(a, wrap(a, "fn", cbor.string("child")));
            const c1 = result(a, sk.launch(prog.ptr, @intCast(prog.len), ac1.ptr, @intCast(ac1.len), &scratch, 0), "launch");
            const ac2 = putValue(a, wrap(a, "fn", cbor.string("child2")));
            _ = result(a, sk.launch(prog.ptr, @intCast(prog.len), ac2.ptr, @intCast(ac2.len), &scratch, 0), "launch");
            if (sk.await(c1.ptr, @intCast(c1.len)) < 0) fail("await");
            fail("await returned");
        }
        const tip = getValue(a, Value.cidOf(in.get("tip")) orelse fail("no tip"));
        const got = Value.bytesOf((in.get("resolved") orelse fail("no resolved")).array[0].get("result").?.get("stdout")) orelse "";
        if (step == 2) {
            const c2 = Value.cidOf(tip.get("launched").?.array[1]) orelse fail("no second");
            advance("next/first", putValue(a, wrap(a, "got", .{ .bytes = got })));
            if (sk.await(c2.ptr, @intCast(c2.len)) < 0) fail("await");
            fail("await returned");
        }
        const first = getValue(a, headCid(a, "next/first"));
        var m = cbor.MapBuilder.init(a);
        m.put("first", first.get("got").?) catch fail("oom");
        m.put("second", .{ .bytes = got }) catch fail("oom");
        answer(a, m.value());
        return 0;
    }
    // P-4: an await inside an in-VM call (the callee `awaitin`): refused; the caller answers what it got.
    if (std.mem.eql(u8, func, "awaitcall")) {
        const prog = Value.cidOf(row.get("prog")) orelse fail("the row names no prog");
        const f = "awaitin";
        const n = sk.call(prog.ptr, @intCast(prog.len), f.ptr, f.len, &scratch, 0, &scratch, 0);
        answer(a, wrap(a, "called", .{ .bytes = result(a, n, "call") }));
        return 0;
    }
    if (std.mem.eql(u8, func, "child2")) {
        std.Io.File.stdout().writeStreamingAll(io(), "child2") catch {};
        return 0;
    }
    if (std.mem.eql(u8, func, "failchild")) fail("failchild");
    if (std.mem.eql(u8, func, "child")) {
        std.Io.File.stdout().writeStreamingAll(io(), "child") catch {};
        return 0;
    }
    if (std.mem.eql(u8, func, "awaitname")) {
        if (in.get("event")) |ev| {
            answer(a, wrap(a, "woke", ev.get("box") orelse Value.null));
            return 0;
        }
        const name = "next/ping";
        if (sk.await(name.ptr, name.len) < 0) fail("await");
        return 0;
    }
    if (std.mem.eql(u8, func, "on")) {
        const name = "next/ping";
        const f: []const u8 = if (row.get("nofn") != null) "" else "main.onping";
        if (sk.on(name.ptr, name.len, f.ptr, @intCast(f.len)) < 0) {
            answer(a, wrap(a, "error", cbor.string(lastError())));
            return 0;
        }
        answer(a, wrap(a, "on", cbor.string(name)));
        return 0;
    }
    if (std.mem.eql(u8, func, "onping")) {
        advance("next/pinged", Value.cidOf(args.get("event")) orelse fail("no event"));
        return 0;
    }
    if (std.mem.eql(u8, func, "deadline")) {
        const r = sk.deadline(1);
        answer(a, wrap(a, "deadline", cbor.int(r)));
        return 0;
    }
    if (std.mem.eql(u8, func, "emitkey")) {
        var m = cbor.MapBuilder.init(a);
        m.put("to", .{ .bytes = &([_]u8{2} ++ [_]u8{7} ** 32) }) catch fail("oom");
        m.put("box", cbor.string("x")) catch fail("oom");
        m.put("body", .{ .bytes = cbor.encode(a, wrap(a, "x", cbor.int(1))) catch fail("encode") }) catch fail("oom");
        const b = cbor.encode(a, m.value()) catch fail("encode");
        const n = sk.emit(b.ptr, @intCast(b.len), &scratch, 0);
        answer(a, wrap(a, if (n < 0) "error" else "emitted", cbor.string(if (n < 0) lastError() else "")));
        return 0;
    }
    // Design 2d: emits a fact named by the body (text), with `app` and `kind` asked for when the body
    // says `+app`: answers with the error, or "emitted".
    if (std.mem.eql(u8, func, "emitname")) {
        const body = Value.bytesOf(args.get("body")) orelse fail("emitname: no body");
        const forged = std.mem.endsWith(u8, body, "+app");
        var m = cbor.MapBuilder.init(a);
        m.put("event", cbor.string(if (forged) body[0 .. body.len - 4] else body)) catch fail("oom");
        if (forged) {
            m.put("app", cbor.string("kernel")) catch fail("oom");
            m.put("kind", cbor.string("event")) catch fail("oom");
        }
        const b = cbor.encode(a, m.value()) catch fail("encode");
        const n = sk.emit(b.ptr, @intCast(b.len), &scratch, 0);
        answer(a, wrap(a, if (n < 0) "error" else "emitted", cbor.string(if (n < 0) lastError() else "")));
        return 0;
    }
    if (std.mem.eql(u8, func, "event")) {
        advance("next/event", Value.cidOf(args.get("event")) orelse fail("no event"));
        return 0;
    }
    if (std.mem.eql(u8, func, "srcstep")) {
        answer(a, seenValue(a, eventsWith(a, frameOf(args))));
        return 0;
    }
    if (std.mem.eql(u8, func, "sign")) {
        if (in.get("resolved")) |rs| {
            answer(a, rs.array[0]);
            return 0;
        }
        const frame = Value.bytesOf(args.get("body")) orelse fail("sign: no body");
        var t: []u8 = undefined;
        if (row.get("incall") != null) {
            const prog = Value.cidOf(row.get("prog")) orelse fail("the row names no prog");
            const f = "signin";
            const arg = cbor.encode(a, wrap(a, "frame", .{ .bytes = frame })) catch fail("encode");
            const n = sk.call(prog.ptr, @intCast(prog.len), f.ptr, f.len, arg.ptr, @intCast(arg.len), &scratch, 0);
            if (n < 0) {
                answer(a, wrap(a, "error", cbor.string(lastError())));
                return 0;
            }
            t = result(a, n, "call");
        } else {
            const n = sk.sign(frame.ptr, @intCast(frame.len), &scratch, 0);
            if (n < 0) {
                answer(a, wrap(a, "error", cbor.string(lastError())));
                return 0;
            }
            t = result(a, n, "sign");
        }
        if (row.get("nowait") != null) {
            answer(a, wrap(a, "thread", cbor.cidv(t)));
            return 0;
        }
        if (sk.await(t.ptr, @intCast(t.len)) < 0) fail("await");
        fail("await returned");
    }
    if (std.mem.eql(u8, func, "srvstep")) {
        const body = Value.bytesOf(args.get("body")) orelse fail("srvstep: no body");
        if (row.get("incall") != null) {
            const prog = Value.cidOf(row.get("prog")) orelse fail("the row names no prog");
            const f = "srvin";
            const n = sk.call(prog.ptr, @intCast(prog.len), f.ptr, f.len, body.ptr, @intCast(body.len), &scratch, 0);
            if (n < 0) {
                answer(a, wrap(a, "error", cbor.string(lastError())));
                return 0;
            }
        } else {
            const q = cbor.decode(a, body) catch fail("srvstep: not dag-cbor");
            if (srvOf(a, q) < 0) {
                answer(a, wrap(a, "error", cbor.string(lastError())));
                return 0;
            }
        }
        answer(a, wrap(a, "stated", .{ .bool = true }));
        return 0;
    }
    if (std.mem.eql(u8, func, "signvia")) {
        if (in.get("resolved")) |rs| {
            answer(a, rs.array[0]);
            return 0;
        }
        const frame = Value.bytesOf(args.get("body")) orelse fail("signvia: no body");
        const app = getValue(a, headCid(a, "signer/app"));
        const prog = Value.cidOf((app.get("programs") orelse fail("signvia: no programs")).get("signer")) orelse fail("signvia: no signer program");
        const f = "sign";
        const arg = cbor.encode(a, wrap(a, "frame", .{ .bytes = frame })) catch fail("encode");
        const n = if (Value.str(row.get("purpose"))) |nm|
            sk.callAs(prog.ptr, @intCast(prog.len), f.ptr, f.len, nm.ptr, @intCast(nm.len), arg.ptr, @intCast(arg.len), &scratch, 0)
        else
            sk.call(prog.ptr, @intCast(prog.len), f.ptr, f.len, arg.ptr, @intCast(arg.len), &scratch, 0);
        if (n < 0) {
            answer(a, wrap(a, "error", cbor.string(lastError())));
            return 0;
        }
        const out = cbor.decode(a, result(a, n, "signvia")) catch fail("signvia: the answer is not dag-cbor");
        const t = Value.cidOf(out.get("thread")) orelse {
            answer(a, out);
            return 0;
        };
        if (row.get("nowait") != null) {
            answer(a, out);
            return 0;
        }
        if (sk.await(t.ptr, @intCast(t.len)) < 0) fail("await");
        fail("await returned");
    }
    if (std.mem.eql(u8, func, "oldwallet")) {
        const f = [_]u8{ 8, 0, 1, 0, 0xff, 0 };
        answer(a, wrap(a, "wallet", cbor.int(sk.wallet(&f, f.len, &scratch, 0))));
        return 0;
    }
    fail("no such fn");
}

fn call(a: std.mem.Allocator, in: Value) u8 {
    const func = Value.str(in.get("fn")) orelse fail("no fn");
    const arg = cbor.decode(a, Value.bytesOf(in.get("arg")) orelse "") catch Value.null;
    if (std.mem.eql(u8, func, "pass")) {
        write(a, wrap(a, "pass", .{ .map = &.{} }));
    } else if (std.mem.eql(u8, func, "reject")) {
        var r = cbor.MapBuilder.init(a);
        r.put("status", cbor.int(418)) catch fail("oom");
        r.put("code", cbor.string("ERR_NO")) catch fail("oom");
        r.put("reason", cbor.string("no")) catch fail("oom");
        // A refusal writes nothing, even what the check put.
        _ = putValue(a, wrap(a, "rejected-check-put", cbor.int(1)));
        write(a, wrap(a, "reject", r.value()));
    } else if (std.mem.eql(u8, func, "store")) {
        var rec = cbor.MapBuilder.init(a);
        rec.put("kind", cbor.string("checked")) catch fail("oom");
        rec.put("n", cbor.int(1)) catch fail("oom");
        const c = putValue(a, rec.value());
        const req = arg.get("request") orelse fail("no request");
        var p = cbor.MapBuilder.init(a);
        for (req.get("payload").?.map) |e| p.put(e.key, if (std.mem.eql(u8, e.key, "body")) cbor.cidv(c) else e.value) catch fail("oom");
        var q = cbor.MapBuilder.init(a);
        for (req.map) |e| q.put(e.key, if (std.mem.eql(u8, e.key, "payload")) p.value() else e.value) catch fail("oom");
        var pass = cbor.MapBuilder.init(a);
        pass.put("request", q.value()) catch fail("oom");
        pass.put("blocks", .{ .array = a.dupe(Value, &.{cbor.cidv(c)}) catch fail("oom") }) catch fail("oom");
        write(a, wrap(a, "pass", pass.value()));
    } else if (std.mem.eql(u8, func, "principal")) {
        const key = Value.bytesOf(arg.get("body")) orelse fail("no body");
        write(a, wrap(a, "pass", wrap(a, "principal", .{ .bytes = key })));
    } else if (std.mem.eql(u8, func, "unspent")) {
        if (hasHead(a, "next/spent")) {
            var r = cbor.MapBuilder.init(a);
            r.put("status", cbor.int(409)) catch fail("oom");
            r.put("code", cbor.string("ERR_SPENT")) catch fail("oom");
            r.put("reason", cbor.string("already spent")) catch fail("oom");
            write(a, wrap(a, "reject", r.value()));
        } else write(a, wrap(a, "pass", .{ .map = &.{} }));
    } else if (std.mem.eql(u8, func, "srcevents")) {
        const seen = eventsWith(a, frameOf(arg));
        if (in.get("check") != null) {
            write(a, seenRefusal(a, seen));
        } else {
            var m = cbor.MapBuilder.init(a);
            m.put("status", cbor.int(200)) catch fail("oom");
            m.put("body", .{ .bytes = cbor.encode(a, seenValue(a, seen)) catch fail("encode") }) catch fail("oom");
            write(a, m.value());
        }
    } else if (std.mem.eql(u8, func, "srckeep")) {
        const seen = eventsWith(a, frameOf(arg));
        const items: []const Value = switch (seen) {
            .rows => |r| if (r == .array) r.array else &.{},
            .err => &.{},
        };
        if (items.len == 0) {
            write(a, seenRefusal(a, seen));
        } else {
            const c = putValue(a, items[items.len - 1].get("record") orelse Value.null);
            write(a, wrap(a, "pass", wrap(a, "blocks", .{ .array = a.dupe(Value, &.{cbor.cidv(c)}) catch fail("oom") })));
        }
    } else if (std.mem.eql(u8, func, "awaitin")) {
        const name = "next/ping";
        if (sk.await(name.ptr, name.len) < 0) write(a, wrap(a, "refused", cbor.string(lastError()))) else write(a, wrap(a, "accepted", Value.null));
    } else if (std.mem.eql(u8, func, "signin")) {
        const frame = Value.bytesOf(arg.get("frame")) orelse Value.bytesOf(arg.get("body")) orelse "";
        const n = sk.sign(frame.ptr, @intCast(frame.len), &scratch, 0);
        if (n >= 0) {
            std.Io.File.stdout().writeStreamingAll(io(), result(a, n, "sign")) catch {};
            return 0;
        }
        const why = a.dupe(u8, lastError()) catch fail("oom");
        if (in.get("check") != null) {
            var r = cbor.MapBuilder.init(a);
            r.put("status", cbor.int(418)) catch fail("oom");
            r.put("code", cbor.string("ERR_SIGN")) catch fail("oom");
            r.put("reason", cbor.string(why)) catch fail("oom");
            write(a, wrap(a, "reject", r.value()));
        } else {
            var m = cbor.MapBuilder.init(a);
            m.put("status", cbor.int(200)) catch fail("oom");
            m.put("body", .{ .bytes = cbor.encode(a, wrap(a, "error", cbor.string(why))) catch fail("encode") }) catch fail("oom");
            write(a, m.value());
        }
    } else if (std.mem.eql(u8, func, "srvin")) {
        if (srvOf(a, arg) >= 0) {
            std.Io.File.stdout().writeStreamingAll(io(), "stated") catch {};
            return 0;
        }
        const why = a.dupe(u8, lastError()) catch fail("oom");
        if (in.get("check") != null) {
            var r = cbor.MapBuilder.init(a);
            r.put("status", cbor.int(418)) catch fail("oom");
            r.put("code", cbor.string("ERR_SRV")) catch fail("oom");
            r.put("reason", cbor.string(why)) catch fail("oom");
            write(a, wrap(a, "reject", r.value()));
        } else {
            var m = cbor.MapBuilder.init(a);
            m.put("status", cbor.int(200)) catch fail("oom");
            m.put("body", .{ .bytes = cbor.encode(a, wrap(a, "error", cbor.string(why))) catch fail("encode") }) catch fail("oom");
            write(a, m.value());
        }
    } else if (std.mem.eql(u8, func, "fakepass")) {
        write(a, wrap(a, "pass", wrap(a, "txid", .{ .bytes = &([_]u8{7} ** 32) })));
    } else if (std.mem.eql(u8, func, "read")) {
        var m = cbor.MapBuilder.init(a);
        m.put("status", cbor.int(200)) catch fail("oom");
        m.put("body", .{ .bytes = cbor.encode(a, wrap(a, "read", arg.get("path") orelse Value.null)) catch fail("encode") }) catch fail("oom");
        write(a, m.value());
    } else fail("no such fn");
    return 0;
}

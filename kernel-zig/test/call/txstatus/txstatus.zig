//! The chain slice's fixture app `txstatus` (wasm32-wasi; build.sh builds it into bin/txstatus.wasm,
//! committed; README.md says how a host boots it). The smallest app that proves the slice: a submit
//! whose BEEF the host's chain service validates, a subscription to the transaction's chain fact, the
//! ping that records its status, and a read of what it recorded. Written against the raw `skein`
//! imports and the SDK's dag-cbor codec only, as test/call/next.zig.
//!
//! As a call (input kind "call"), by `fn`:
//!   admits     the submit row's own check (before `chain.beef`): {pass: {}} when the request's body
//!              is bytes and not empty; else {reject: {status: 400, code: "ERR_EMPTY", reason}}
//!   read       the read row /txstatus/tx/<txid hex>: {status: 200, body: dag-cbor {txid, submitted:
//!              bool, status: <text | null>, height: <int | null>}} from this instance's own facts
//!              txstatus/tx/<txid> and txstatus/status/<txid> (latest); 404 when it holds neither
//! As a step (input kind "step"), by `args.fn`:
//!   submitted  the submit row's handler: reads its entry's door.tx {beef, txid} (what the kernel kept
//!              of chain.beef), emits the fact txstatus/tx/<txid hex> {beef: <the BEEF block's CID>},
//!              states the subscription txstatus/subscription/chain/chain/tx/<txid hex> {route:
//!              "txstatus/status"}, answers {status: 200, body: dag-cbor {txid: <hex>}}
//!   status     the event row txstatus/status (a ping route): the package {source, name, version,
//!              cid, record} the kernel read from the chain; emits the fact txstatus/status/<txid
//!              hex> {status: record.status, height: record.height, version, fact: <the record's CID>}
const std = @import("std");
const cbor = @import("cbor");
const Value = cbor.Value;

const sk = struct {
    extern "skein" fn input(out: [*]u8, cap: u32) i32;
    extern "skein" fn get(cid: [*]const u8, cid_len: u32, out: [*]u8, cap: u32) i32;
    extern "skein" fn emit(msg: [*]const u8, len: u32, out: [*]u8, cap: u32) i32;
    extern "skein" fn events(q: [*]const u8, len: u32, out: [*]u8, cap: u32) i32;
    extern "skein" fn take(out: [*]u8, cap: u32) i32;
    extern "skein" fn @"error"(out: [*]u8, cap: u32) i32;
};

const ROUTE = "txstatus/status";

fn io() std.Io {
    return std.Io.Threaded.global_single_threaded.io();
}

var errbuf: [1024]u8 = undefined;

fn fail(what: []const u8) noreturn {
    const n = sk.@"error"(&errbuf, errbuf.len);
    const why = if (n > 0) errbuf[0..@min(@as(usize, @intCast(n)), errbuf.len)] else "";
    var out: [1200]u8 = undefined;
    const line = std.fmt.bufPrint(&out, "txstatus: {s}: {s}\n", .{ what, why }) catch "txstatus: failed\n";
    std.Io.File.stderr().writeStreamingAll(io(), line) catch {};
    std.process.exit(1);
}

var scratch: [1]u8 = undefined;

fn result(a: std.mem.Allocator, n0: i32, what: []const u8) []u8 {
    if (n0 < 0) fail(what);
    const n: usize = @intCast(n0);
    const big = a.alloc(u8, n) catch fail("oom");
    if (n > 0 and sk.take(big.ptr, @intCast(n)) != n0) fail("take");
    return big;
}

fn getValue(a: std.mem.Allocator, c: []const u8) Value {
    return cbor.decode(a, result(a, sk.get(c.ptr, @intCast(c.len), &scratch, 0), "get")) catch fail("decode");
}

fn emit(a: std.mem.Allocator, v: Value) void {
    const b = cbor.encode(a, v) catch fail("encode");
    _ = result(a, sk.emit(b.ptr, @intCast(b.len), &scratch, 0), "emit");
}

/// This instance's latest fact `name`, or null.
fn latest(a: std.mem.Allocator, name: []const u8) ?Value {
    var q = cbor.MapBuilder.init(a);
    q.put("name", cbor.string(name)) catch fail("oom");
    q.put("latest", .{ .bool = true }) catch fail("oom");
    const b = cbor.encode(a, q.value()) catch fail("encode");
    const rows = cbor.decode(a, result(a, sk.events(b.ptr, @intCast(b.len), &scratch, 0), "events")) catch fail("decode");
    if (rows != .array or rows.array.len == 0) return null;
    return rows.array[rows.array.len - 1].get("record");
}

fn write(a: std.mem.Allocator, v: Value) void {
    const b = cbor.encode(a, v) catch fail("encode");
    std.Io.File.stdout().writeStreamingAll(io(), b) catch {};
}

fn answer(a: std.mem.Allocator, status: i64, body: Value) void {
    var m = cbor.MapBuilder.init(a);
    m.put("status", cbor.int(status)) catch fail("oom");
    m.put("type", cbor.string("application/cbor")) catch fail("oom");
    m.put("body", .{ .bytes = cbor.encode(a, body) catch fail("encode") }) catch fail("oom");
    write(a, m.value());
}

fn hex(a: std.mem.Allocator, b: []const u8) []u8 {
    return std.fmt.allocPrint(a, "{x}", .{b}) catch fail("oom");
}

pub fn main() u8 {
    var arena = std.heap.ArenaAllocator.init(std.heap.wasm_allocator);
    const a = arena.allocator();
    const in = cbor.decode(a, result(a, sk.input(&scratch, 0), "input")) catch fail("input");
    const kind = Value.str(in.get("kind")) orelse fail("no kind");
    if (std.mem.eql(u8, kind, "call")) return call(a, in);
    const args = in.get("args") orelse fail("no args");
    const func = Value.str(args.get("fn")) orelse fail("no fn");
    if (std.mem.eql(u8, func, "submitted")) {
        // What the kernel kept of chain.beef: the entry's door.tx.
        const entry = getValue(a, Value.cidOf(in.get("entry")) orelse fail("no entry"));
        const tx = (entry.get("door") orelse fail("no door")).get("tx") orelse fail("no door.tx");
        const txid = hex(a, Value.bytesOf(tx.get("txid")) orelse fail("no txid"));
        var f = cbor.MapBuilder.init(a);
        f.put("event", cbor.string(std.mem.concat(a, u8, &.{ "txstatus/tx/", txid }) catch fail("oom"))) catch fail("oom");
        f.put("beef", tx.get("beef") orelse Value.null) catch fail("oom");
        emit(a, f.value());
        var s = cbor.MapBuilder.init(a);
        s.put("event", cbor.string(std.mem.concat(a, u8, &.{ "txstatus/subscription/chain/chain/tx/", txid }) catch fail("oom"))) catch fail("oom");
        s.put("route", cbor.string(ROUTE)) catch fail("oom");
        emit(a, s.value());
        var b = cbor.MapBuilder.init(a);
        b.put("txid", cbor.string(txid)) catch fail("oom");
        answer(a, 200, b.value());
        return 0;
    }
    if (std.mem.eql(u8, func, "status")) {
        const pkg = getValue(a, Value.cidOf(args.get("event")) orelse fail("no event"));
        const name = Value.str(pkg.get("name")) orelse fail("no name");
        const prefix = "chain/tx/";
        if (!std.mem.startsWith(u8, name, prefix)) fail("not a chain/tx fact");
        const rec = pkg.get("record") orelse Value.null;
        var f = cbor.MapBuilder.init(a);
        f.put("event", cbor.string(std.mem.concat(a, u8, &.{ "txstatus/status/", name[prefix.len..] }) catch fail("oom"))) catch fail("oom");
        f.put("status", rec.get("status") orelse Value.null) catch fail("oom");
        f.put("height", rec.get("height") orelse Value.null) catch fail("oom");
        f.put("version", pkg.get("version") orelse Value.null) catch fail("oom");
        f.put("fact", pkg.get("cid") orelse Value.null) catch fail("oom");
        emit(a, f.value());
        return 0;
    }
    fail("no such fn");
}

fn call(a: std.mem.Allocator, in: Value) u8 {
    const func = Value.str(in.get("fn")) orelse fail("no fn");
    const arg = cbor.decode(a, Value.bytesOf(in.get("arg")) orelse "") catch Value.null;
    if (std.mem.eql(u8, func, "admits")) {
        const body = Value.bytesOf(arg.get("body")) orelse "";
        if (body.len > 0) {
            var m = cbor.MapBuilder.init(a);
            m.put("pass", .{ .map = &.{} }) catch fail("oom");
            write(a, m.value());
        } else {
            var r = cbor.MapBuilder.init(a);
            r.put("status", cbor.int(400)) catch fail("oom");
            r.put("code", cbor.string("ERR_EMPTY")) catch fail("oom");
            r.put("reason", cbor.string("the body is the BEEF: it is empty")) catch fail("oom");
            var m = cbor.MapBuilder.init(a);
            m.put("reject", r.value()) catch fail("oom");
            write(a, m.value());
        }
        return 0;
    }
    if (std.mem.eql(u8, func, "read")) {
        const path = Value.str(arg.get("path")) orelse fail("no path");
        const prefix = "/txstatus/tx/";
        const txid = if (std.mem.startsWith(u8, path, prefix)) path[prefix.len..] else "";
        const tx = latest(a, std.mem.concat(a, u8, &.{ "txstatus/tx/", txid }) catch fail("oom"));
        const st = latest(a, std.mem.concat(a, u8, &.{ "txstatus/status/", txid }) catch fail("oom"));
        var b = cbor.MapBuilder.init(a);
        b.put("txid", cbor.string(txid)) catch fail("oom");
        if (tx == null and st == null) {
            b.put("error", cbor.string("no such transaction here")) catch fail("oom");
            answer(a, 404, b.value());
            return 0;
        }
        b.put("submitted", .{ .bool = tx != null }) catch fail("oom");
        b.put("status", if (st) |x| x.get("status") orelse Value.null else Value.null) catch fail("oom");
        b.put("height", if (st) |x| x.get("height") orelse Value.null else Value.null) catch fail("oom");
        answer(a, 200, b.value());
        return 0;
    }
    fail("no such fn");
}

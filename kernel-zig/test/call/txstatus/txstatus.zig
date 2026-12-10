//! The chain slice's fixture app `txstatus` (wasm32-wasi; build.sh builds it into bin/txstatus.wasm,
//! committed; README.md says how a host boots it). The smallest app that proves the slice: a submit
//! whose BEEF the host's chain service validates, a subscription to the transaction's chain fact, the
//! ping that records its status, and a read of what it recorded. And, for a read of ANOTHER instance
//! as a condition of the commit: a route that states a fact (say) and one whose check reads another
//! instance's latest fact through the one read with a source (peek), recorded and read back. Written against the raw `skein`
//! imports and the SDK's dag-cbor codec only, as test/call/next.zig.
//!
//! As a call (input kind "call"), by `fn`:
//!   admits     the submit row's own check (before `chain.beef`): {pass: null} when the request's body
//!              is bytes and not empty; else {refuse: {status: 400, code: "ERR_EMPTY", reason}}
//!   read       the read row /txstatus/tx/<txid hex>: {status: 200, body: dag-cbor {txid, submitted:
//!              bool, status: <text | null>, height: <int | null>}} from this instance's own facts
//!              txstatus/tx/<txid> and txstatus/status/<txid> (latest); 404 when it holds neither
//!   peeks      the peek row's check: the body dag-cbor {source, name}; `events` {source, name,
//!              latest: true} (the one read with a source); the newest row {name, version, cid,
//!              record}, with the source, handed on to the handler: {pass: {source, name, version,
//!              cid, record}}; no row: {refuse: {status: 404, code: "ERR_NO_FACT", reason}}; the read
//!              failed (no such source, …): {refuse: {status: 404, code: "ERR_NO_SOURCE", reason: <the
//!              import's error>}}; a body not {source, name}: {refuse: {status: 400, code:
//!              "ERR_PEEK_BODY", reason}}
//!   peekedRead the read row /txstatus/peeked/<source>/<name>: {status: 200, body: dag-cbor {source,
//!              name, version, cid, record}} from this instance's latest fact txstatus/peeked/<source>/
//!              <name>; 404 {error} when it holds none
//! As a step (input kind "step": {class, method, arrival, …}; output {fields, next: {done}}), by
//! `class` (each has one method, `start`):
//!   submitted  the submit row's handler: its request's body is the envelope chain.beef handed on
//!              ({form, beef: <the BEEF's pointer record>, subject?}); the txid is its subject, else
//!              the pointer record's last transaction (as the kernel's door.tx); emits the fact txstatus/tx/<txid hex> {beef: <the BEEF block's CID>},
//!              states the subscription — the service request srv("sub", "chain/chain/tx/<txid
//!              hex>", {route: "txstatus/status"}), the kernel's fact kernel/srv/sub/chain/chain/tx/
//!              <txid hex> — answers {status: 200, body: dag-cbor {txid: <hex>}}
//!   status     the event row txstatus/status (a ping route): its firing's record, the package
//!              {source, name, version, cid, record} the kernel read from the chain; emits the fact txstatus/status/<txid
//!              hex> {status: record.status, height: record.height, version, fact: <the record's CID>}
//!   say        the say row's handler: the body dag-cbor {name, value}; `name` under txstatus/ (else
//!              {status: 400, body: {error}}, nothing emitted); emits the fact <name> {value}, answers
//!              {status: 200, body: dag-cbor {fact: <name>}}
//!   peeked     the peek row's handler: what its check handed on (the request's passed[0]) {source,
//!              name, version, cid, record}; emits the fact txstatus/peeked/<source>/<name> {source, name,
//!              version, cid, record}, answers {status: 200, body: dag-cbor {fact, version}}
const std = @import("std");
const cbor = @import("cbor");
const Value = cbor.Value;

const sk = struct {
    extern "skein" fn input(out: [*]u8, cap: u32) i32;
    extern "skein" fn get(cid: [*]const u8, cid_len: u32, out: [*]u8, cap: u32) i32;
    extern "skein" fn emit(msg: [*]const u8, len: u32, out: [*]u8, cap: u32) i32;
    extern "skein" fn srv(service: [*]const u8, service_len: u32, path: [*]const u8, path_len: u32, rec: [*]const u8, rec_len: u32) i32;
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

fn lastError(a: std.mem.Allocator) []u8 {
    const n = sk.@"error"(&errbuf, errbuf.len);
    return a.dupe(u8, if (n > 0) errbuf[0..@min(@as(usize, @intCast(n)), errbuf.len)] else "") catch fail("oom");
}

fn reject(a: std.mem.Allocator, status: i64, code: []const u8, reason: []const u8) void {
    var r = cbor.MapBuilder.init(a);
    r.put("status", cbor.int(status)) catch fail("oom");
    r.put("code", cbor.string(code)) catch fail("oom");
    r.put("reason", cbor.string(reason)) catch fail("oom");
    var m = cbor.MapBuilder.init(a);
    m.put("refuse", r.value()) catch fail("oom");
    write(a, m.value());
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

fn answerValue(a: std.mem.Allocator, status: i64, body: Value) Value {
    var m = cbor.MapBuilder.init(a);
    m.put("status", cbor.int(status)) catch fail("oom");
    m.put("type", cbor.string("application/cbor")) catch fail("oom");
    m.put("body", .{ .bytes = cbor.encode(a, body) catch fail("encode") }) catch fail("oom");
    return m.value();
}

/// A read's answer {status, type, body: dag-cbor body}.
fn answer(a: std.mem.Allocator, status: i64, body: Value) void {
    write(a, answerValue(a, status, body));
}

/// A step done with the answer {status, type, body: dag-cbor body}: {fields: h'', next: {done}}.
fn done(a: std.mem.Allocator, status: i64, body: Value) void {
    var n = cbor.MapBuilder.init(a);
    n.put("done", answerValue(a, status, body)) catch fail("oom");
    var m = cbor.MapBuilder.init(a);
    m.put("fields", .{ .bytes = "" }) catch fail("oom");
    m.put("next", n.value()) catch fail("oom");
    write(a, m.value());
}

/// A step done with null.
fn doneNull(a: std.mem.Allocator) void {
    var n = cbor.MapBuilder.init(a);
    n.put("done", .null) catch fail("oom");
    var m = cbor.MapBuilder.init(a);
    m.put("fields", .{ .bytes = "" }) catch fail("oom");
    m.put("next", n.value()) catch fail("oom");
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
    const func = Value.str(in.get("class")) orelse fail("no class");
    const arr = in.get("arrival") orelse fail("no arrival");
    const req = arr.get("request") orelse Value.null;
    if (std.mem.eql(u8, func, "submitted")) {
        // What chain.beef handed on: the body is the envelope {form, beef: <pointer record>, subject?}.
        const env = req.get("body") orelse fail("no body");
        const pointer = Value.cidOf(env.get("beef")) orelse fail("the body is no envelope");
        const subject = Value.cidOf(env.get("subject")) orelse blk: {
            const txs = getValue(a, pointer).get("txs") orelse fail("the pointer record names no txs");
            if (txs != .array or txs.array.len == 0) fail("the pointer record names no txs");
            break :blk Value.cidOf(txs.array[txs.array.len - 1]) orelse fail("not a tx link");
        };
        if (subject.len != 37) fail("not a tx link");
        var id: [32]u8 = subject[5..37].*;
        std.mem.reverse(u8, &id);
        const txid = hex(a, &id);
        var f = cbor.MapBuilder.init(a);
        f.put("event", cbor.string(std.mem.concat(a, u8, &.{ "txstatus/tx/", txid }) catch fail("oom"))) catch fail("oom");
        f.put("beef", cbor.cidv(pointer)) catch fail("oom");
        emit(a, f.value());
        var s = cbor.MapBuilder.init(a);
        s.put("route", cbor.string(ROUTE)) catch fail("oom");
        const sb = cbor.encode(a, s.value()) catch fail("encode");
        const sp = std.mem.concat(a, u8, &.{ "chain/chain/tx/", txid }) catch fail("oom");
        if (sk.srv("sub", 3, sp.ptr, @intCast(sp.len), sb.ptr, @intCast(sb.len)) < 0) fail("srv");
        var b = cbor.MapBuilder.init(a);
        b.put("txid", cbor.string(txid)) catch fail("oom");
        done(a, 200, b.value());
        return 0;
    }
    if (std.mem.eql(u8, func, "status")) {
        const pkg = (arr.get("firing") orelse fail("no firing")).get("record") orelse fail("no record");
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
        doneNull(a);
        return 0;
    }
    if (std.mem.eql(u8, func, "say")) {
        const body = cbor.decode(a, Value.bytesOf(req.get("body")) orelse "") catch Value.null;
        const name = if (body == .map) Value.str(body.get("name")) orelse "" else "";
        if (!std.mem.startsWith(u8, name, "txstatus/")) {
            var e = cbor.MapBuilder.init(a);
            e.put("error", cbor.string("say: the body is dag-cbor {name: <a name under txstatus/>, value}")) catch fail("oom");
            done(a, 400, e.value());
            return 0;
        }
        var f = cbor.MapBuilder.init(a);
        f.put("event", cbor.string(name)) catch fail("oom");
        f.put("value", body.get("value") orelse Value.null) catch fail("oom");
        emit(a, f.value());
        var b = cbor.MapBuilder.init(a);
        b.put("fact", cbor.string(name)) catch fail("oom");
        done(a, 200, b.value());
        return 0;
    }
    if (std.mem.eql(u8, func, "peeked")) {
        // What the peek check handed on: the request's passed[0].
        const passed = req.get("passed") orelse fail("no passed");
        if (passed != .array or passed.array.len == 0) fail("nothing passed");
        const seen = passed.array[0];
        const src = Value.str(seen.get("source")) orelse fail("no source");
        const name = Value.str(seen.get("name")) orelse fail("no name");
        const fact = std.mem.concat(a, u8, &.{ "txstatus/peeked/", src, "/", name }) catch fail("oom");
        var f = cbor.MapBuilder.init(a);
        f.put("event", cbor.string(fact)) catch fail("oom");
        for ([_][]const u8{ "source", "name", "version", "cid", "record" }) |k| f.put(k, seen.get(k) orelse Value.null) catch fail("oom");
        emit(a, f.value());
        var b = cbor.MapBuilder.init(a);
        b.put("fact", cbor.string(fact)) catch fail("oom");
        b.put("version", seen.get("version") orelse Value.null) catch fail("oom");
        done(a, 200, b.value());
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
            m.put("pass", .null) catch fail("oom");
            write(a, m.value());
        } else {
            var r = cbor.MapBuilder.init(a);
            r.put("status", cbor.int(400)) catch fail("oom");
            r.put("code", cbor.string("ERR_EMPTY")) catch fail("oom");
            r.put("reason", cbor.string("the body is the BEEF: it is empty")) catch fail("oom");
            var m = cbor.MapBuilder.init(a);
            m.put("refuse", r.value()) catch fail("oom");
            write(a, m.value());
        }
        return 0;
    }
    if (std.mem.eql(u8, func, "peeks")) {
        const body = cbor.decode(a, Value.bytesOf(arg.get("body")) orelse "") catch Value.null;
        const src = if (body == .map) Value.str(body.get("source")) else null;
        const name = if (body == .map) Value.str(body.get("name")) else null;
        if (src == null or name == null) {
            reject(a, 400, "ERR_PEEK_BODY", "the body is dag-cbor {source: <an instance handle>, name: <a fact name>}");
            return 0;
        }
        var q = cbor.MapBuilder.init(a);
        q.put("source", cbor.string(src.?)) catch fail("oom");
        q.put("name", cbor.string(name.?)) catch fail("oom");
        q.put("latest", .{ .bool = true }) catch fail("oom");
        const qb = cbor.encode(a, q.value()) catch fail("encode");
        const n = sk.events(qb.ptr, @intCast(qb.len), &scratch, 0);
        if (n < 0) {
            reject(a, 404, "ERR_NO_SOURCE", lastError(a));
            return 0;
        }
        const rows = cbor.decode(a, result(a, n, "events")) catch fail("decode");
        if (rows != .array or rows.array.len == 0) {
            reject(a, 404, "ERR_NO_FACT", std.mem.concat(a, u8, &.{ src.?, " holds no fact ", name.? }) catch fail("oom"));
            return 0;
        }
        const row = rows.array[rows.array.len - 1];
        var seen = cbor.MapBuilder.init(a);
        seen.put("source", cbor.string(src.?)) catch fail("oom");
        for ([_][]const u8{ "name", "version", "cid", "record" }) |k| seen.put(k, row.get(k) orelse Value.null) catch fail("oom");
        var m = cbor.MapBuilder.init(a);
        m.put("pass", seen.value()) catch fail("oom");
        write(a, m.value());
        return 0;
    }
    if (std.mem.eql(u8, func, "peekedRead")) {
        const path = Value.str(arg.get("path")) orelse fail("no path");
        const prefix = "/txstatus/peeked/";
        const tail = if (std.mem.startsWith(u8, path, prefix)) path[prefix.len..] else "";
        const got = latest(a, std.mem.concat(a, u8, &.{ "txstatus/peeked/", tail }) catch fail("oom"));
        if (got) |g| {
            var b = cbor.MapBuilder.init(a);
            for ([_][]const u8{ "source", "name", "version", "cid", "record" }) |k| b.put(k, g.get(k) orelse Value.null) catch fail("oom");
            answer(a, 200, b.value());
        } else {
            var b = cbor.MapBuilder.init(a);
            b.put("error", cbor.string("nothing peeked here")) catch fail("oom");
            answer(a, 404, b.value());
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

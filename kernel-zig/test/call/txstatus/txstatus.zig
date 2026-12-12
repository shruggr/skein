//! The chain slice's fixture app `txstatus` (wasm32-wasi; build.sh builds it into bin/txstatus.wasm,
//! committed; README.md says how a host boots it). The smallest app that proves the chain stage: a
//! submit whose BEEF the host's chain validates (kernel.beef; the instance follows the transaction from
//! then on, `kernel/chain/tx/<txid hex>`), a subscription (`on`) to that follow fact, the step that
//! records each status the instance takes, and a read of what it recorded. And, for a read of the
//! chain area as a condition of the commit: a route whose check reads a chain fact's latest version
//! through the one read with a source (peek; no instance reads another: the source is `chain`),
//! recorded and read back; and a route that states a fact of the instance's own (say). Written against the raw `skein`
//! imports and the SDK's dag-cbor codec, as test/call/next.zig, and the SDK's chain package for the
//! BEEF's one shape (`chain.record.Object`).
//!
//! The submit row names the BEEF type (bin/beef.wasm, `type`): its check and handler are handed the
//! BEEF object. And the chain call `submit` (plan-ka-chain 8) takes a BEEF object: a handler makes
//! one from the BEEF's wire bytes its request carries (`chain.record.Object.fromWire`) and hands it
//! to the chain itself (make, make2, makefail), or the row's own check does (submits). Bytes the BEEF
//! type refuses are answered with its refusal, nothing submitted.
//!
//! As a call (input kind "call"), by `fn`:
//!   submits    the checkmake row's check: the request's body is the BEEF's bytes; `submit`s the
//!              object they make: a pass is handed on {pass: {txid: <hex>}} (the admitting step
//!              follows the transaction); the chain's refusal (or the type's) is the check's
//!              ({refuse: <it>}); the import's error fails the check
//!   admits     the rows' own check (the submit row's before `kernel.beef`): {pass: null} when the
//!              request's body is a type's object (the submit row's BEEF object) or bytes not empty;
//!              else {refuse: {status: 400, code: "ERR_EMPTY", reason}}
//!   read       the read row /txstatus/tx/<txid hex>: {status: 200, body: dag-cbor {txid, submitted:
//!              bool, status: <text | null>, heard: <text | null>}} from this instance's own facts
//!              (latest): txstatus/tx/<txid> (submitted), the follow fact kernel/chain/tx/<txid> (the
//!              status the instance follows) and txstatus/status/<txid> (the status its `on` class
//!              heard last); 404 when it holds none
//!   peeks      the peek row's check: the body dag-cbor {source, name}; `facts` {source, name,
//!              latest: true} (the one read with a source); the newest row {name, version, cid,
//!              record}, with the source, handed on to the handler: {pass: {source, name, version,
//!              cid, record}}; no row: {refuse: {status: 404, code: "ERR_NO_FACT", reason}}; the read
//!              failed (a source other than `chain`, …): {refuse: {status: 404, code: "ERR_NO_SOURCE", reason: <the
//!              import's error>}}; a body not {source, name}: {refuse: {status: 400, code:
//!              "ERR_PEEK_BODY", reason}}
//!   peekedRead the read row /txstatus/peeked/<source>/<name>: {status: 200, body: dag-cbor {source,
//!              name, version, cid, record}} from this instance's latest fact txstatus/peeked/<source>/
//!              <name>; 404 {error} when it holds none
//! As a step (input kind "step": {class, method, arrival, …}; output {fields, next: {done}}), by
//! `class` (each has one method, `start`):
//!   submitted  the submit row's handler: its request's body is the BEEF object (the BEEF type's
//!              hydrate), and kernel.beef's `passed` entry the chain's pass {txid: bytes(32), version,
//!              status} (the txid the check proved); states the fact txstatus/tx/<txid hex>
//!              {submitted: true}, subscribes its class `status` to the instance's follow fact —
//!              on("kernel/chain/tx/<txid hex>", "status") — and answers {status: 200, body: dag-cbor
//!              {txid: <hex>, sha256: <of the wire bytes the object gives back>}}
//!   status     each new version of the follow fact (a firing {name, record, passed, id}: the
//!              record {txid, version, status, outputs?, last?}, the status the instance took from
//!              the chain; `last` the link to the chain's record of it); states the fact txstatus/status/<txid hex> {status: record.status,
//!              version: record.version, fact: <the firing's id>}
//!   say        the say row's handler: the body dag-cbor {name, value}; `name` under txstatus/ (else
//!              {status: 400, body: {error}}, nothing stated); states the fact <name> {value}, answers
//!              {status: 200, body: dag-cbor {fact: <name>}}
//!   make       the make row's handler: the request's body is the BEEF's bytes; `submit`s the object
//!              they make. A pass: the step
//!              follows the transaction (the kernel states kernel/chain/tx/<txid hex>); states
//!              txstatus/tx/<txid hex> {made: true}, subscribes its class `status` to the follow fact
//!              and answers {status: 200, body: dag-cbor {txid: <hex>}}. The chain's refusal: answers
//!              {status: <its status>, body: dag-cbor {code, reason}}, nothing stated (the type's
//!              refusal of the bytes the same)
//!   make2      the make2 row's handler: the body dag-cbor {beefs: [bytes]}; `submit`s the object
//!              each makes, in order,
//!              a later one checked over the earlier ones' (one step, one write: all of them land or
//!              none does); answers {status: 200, body: dag-cbor {answers: [{txid: <hex>} |
//!              {refused: {status, code, reason}}]}}
//!   makefail   the makefail row's handler: `submit`s the object the body (the BEEF's bytes)
//!              makes, then fails (exit 1): the
//!              failed step lands nothing, in the chain neither
//!   checkmade  the checkmake row's handler: what its check handed on (passed[0] {txid}); states
//!              txstatus/tx/<txid hex> {made: true}, subscribes `status` to the follow fact and answers
//!              {status: 200, body: dag-cbor {txid: <hex>}}
//!   peeked     the peek row's handler: what its check handed on (the request's passed[0]) {source,
//!              name, version, cid, record}; states the fact txstatus/peeked/<source>/<name> {source, name,
//!              version, cid, record}, answers {status: 200, body: dag-cbor {fact, version}}
const std = @import("std");
const cbor = @import("cbor");
const chain = @import("chain");
const Value = cbor.Value;

const sk = struct {
    extern "skein" fn input(out: [*]u8, cap: u32) i32;
    extern "skein" fn state(msg: [*]const u8, len: u32, out: [*]u8, cap: u32) i32;
    extern "skein" fn on(name: [*]const u8, name_len: u32, func: [*]const u8, func_len: u32) i32;
    extern "skein" fn facts(q: [*]const u8, len: u32, out: [*]u8, cap: u32) i32;
    extern "skein" fn submit(object: [*]const u8, len: u32, out: [*]u8, cap: u32) i32;
    extern "skein" fn take(out: [*]u8, cap: u32) i32;
    extern "skein" fn @"error"(out: [*]u8, cap: u32) i32;
};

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

fn state(a: std.mem.Allocator, v: Value) void {
    const b = cbor.encode(a, v) catch fail("encode");
    if (sk.state(b.ptr, @intCast(b.len), &scratch, 0) < 0) fail("state");
}

/// This instance's latest fact `name`, or null.
fn latest(a: std.mem.Allocator, name: []const u8) ?Value {
    var q = cbor.MapBuilder.init(a);
    q.put("name", cbor.string(name)) catch fail("oom");
    q.put("latest", .{ .bool = true }) catch fail("oom");
    const b = cbor.encode(a, q.value()) catch fail("encode");
    const rows = cbor.decode(a, result(a, sk.facts(b.ptr, @intCast(b.len), &scratch, 0), "facts")) catch fail("decode");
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

/// `submit` of the BEEF object a BEEF's wire bytes make (chain.record.Object.fromWire): {pass:
/// {txid, version, status}} | {refused: {status, code, reason}} — the BEEF type's refusal of the
/// bytes as such, nothing submitted; the import's error fails the program.
fn submitted(a: std.mem.Allocator, beef: []const u8) Value {
    const o = switch (chain.record.Object.fromWire(a, beef) catch fail("fromWire")) {
        .ok => |o| o,
        .refused => |r| {
            var x = cbor.MapBuilder.init(a);
            x.put("status", cbor.int(r.status)) catch fail("oom");
            x.put("code", cbor.string(r.code)) catch fail("oom");
            x.put("reason", cbor.string(r.reason)) catch fail("oom");
            var m = cbor.MapBuilder.init(a);
            m.put("refused", x.value()) catch fail("oom");
            return m.value();
        },
    };
    const object = o.encode(a) catch fail("encode");
    return cbor.decode(a, result(a, sk.submit(object.ptr, @intCast(object.len), &scratch, 0), "submit")) catch fail("submit: not dag-cbor");
}

/// A pass's txid (display order) in hex.
fn passHex(a: std.mem.Allocator, pass: Value) []const u8 {
    const t = Value.bytesOf(pass.get("txid")) orelse fail("the pass names no txid");
    if (t.len != 32) fail("the pass's txid is not 32 bytes");
    return std.fmt.allocPrint(a, "{x}", .{t}) catch fail("oom");
}

/// The instance made a transaction its own: txstatus/tx/<txid hex> {made: true}, its class `status`
/// subscribed to the follow fact.
fn made(a: std.mem.Allocator, txid: []const u8) void {
    var f = cbor.MapBuilder.init(a);
    f.put("event", cbor.string(std.mem.concat(a, u8, &.{ "txstatus/tx/", txid }) catch fail("oom"))) catch fail("oom");
    f.put("made", .{ .bool = true }) catch fail("oom");
    state(a, f.value());
    const follow = std.mem.concat(a, u8, &.{ "kernel/chain/tx/", txid }) catch fail("oom");
    if (sk.on(follow.ptr, @intCast(follow.len), "status", 6) < 0) fail("on");
}

fn txidBody(a: std.mem.Allocator, txid: []const u8) Value {
    var b = cbor.MapBuilder.init(a);
    b.put("txid", cbor.string(txid)) catch fail("oom");
    return b.value();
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
        // What kernel.beef handed on: the body is the BEEF object (the BEEF type's hydrate; its wire
        // bytes as sent come back from it), and kernel.beef's `passed` entry (the row's second check)
        // the chain's pass {txid: bytes(32), version, status} — the txid the check proved.
        const obj = req.get("body") orelse fail("no body");
        const o = chain.record.Object.decode(a, cbor.encode(a, obj) catch fail("encode")) catch fail("the body is not a BEEF object");
        const beef = o.wire(a) catch fail("the object gives no wire bytes");
        const ps = req.get("passed") orelse fail("no passed");
        if (ps != .array or ps.array.len != 2) fail("passed is not the row's two checks'");
        const t = Value.bytesOf(ps.array[1].get("txid")) orelse fail("kernel.beef's pass names no txid");
        if (t.len != 32) fail("kernel.beef's pass's txid is not 32 bytes");
        const txid = std.fmt.allocPrint(a, "{x}", .{t}) catch fail("oom");
        var f = cbor.MapBuilder.init(a);
        f.put("event", cbor.string(std.mem.concat(a, u8, &.{ "txstatus/tx/", txid }) catch fail("oom"))) catch fail("oom");
        f.put("submitted", .{ .bool = true }) catch fail("oom");
        state(a, f.value());
        const follow = std.mem.concat(a, u8, &.{ "kernel/chain/tx/", txid }) catch fail("oom");
        if (sk.on(follow.ptr, @intCast(follow.len), "status", 6) < 0) fail("on");
        var h: [32]u8 = undefined;
        std.crypto.hash.sha2.Sha256.hash(beef, &h, .{});
        var b = cbor.MapBuilder.init(a);
        b.put("txid", cbor.string(txid)) catch fail("oom");
        b.put("sha256", .{ .bytes = &h }) catch fail("oom");
        done(a, 200, b.value());
        return 0;
    }
    if (std.mem.eql(u8, func, "make") or std.mem.eql(u8, func, "makefail")) {
        const beef = Value.bytesOf(req.get("body")) orelse fail("no body");
        const r = submitted(a, beef);
        if (std.mem.eql(u8, func, "makefail")) fail("a step that submits, then fails");
        if (r.get("refused")) |x| {
            var b = cbor.MapBuilder.init(a);
            b.put("code", x.get("code") orelse Value.null) catch fail("oom");
            b.put("reason", x.get("reason") orelse Value.null) catch fail("oom");
            done(a, @intCast(Value.intOf(x.get("status")) orelse 400), b.value());
            return 0;
        }
        const txid = passHex(a, r.get("pass") orelse fail("neither pass nor refused"));
        made(a, txid);
        done(a, 200, txidBody(a, txid));
        return 0;
    }
    if (std.mem.eql(u8, func, "make2")) {
        const body = cbor.decode(a, Value.bytesOf(req.get("body")) orelse "") catch fail("make2: the body is not dag-cbor");
        const bs = body.get("beefs") orelse fail("make2: no beefs");
        if (bs != .array) fail("make2: beefs is not a list");
        const out = a.alloc(Value, bs.array.len) catch fail("oom");
        for (bs.array, out) |b, *o| {
            const r = submitted(a, Value.bytesOf(b) orelse fail("make2: a beef is not bytes"));
            o.* = if (r.get("pass")) |p| txidBody(a, passHex(a, p)) else r;
        }
        var b = cbor.MapBuilder.init(a);
        b.put("answers", .{ .array = out }) catch fail("oom");
        done(a, 200, b.value());
        return 0;
    }
    if (std.mem.eql(u8, func, "checkmade")) {
        const passed = req.get("passed") orelse fail("no passed");
        if (passed != .array or passed.array.len == 0) fail("nothing passed");
        const txid = Value.str(passed.array[0].get("txid")) orelse fail("the check handed on no txid");
        made(a, txid);
        done(a, 200, txidBody(a, txid));
        return 0;
    }
    if (std.mem.eql(u8, func, "status")) {
        const firing = arr.get("firing") orelse fail("no firing");
        const name = Value.str(firing.get("name")) orelse fail("no name");
        const prefix = "kernel/chain/tx/";
        if (!std.mem.startsWith(u8, name, prefix)) fail("not a follow fact");
        const rec = firing.get("record") orelse Value.null;
        var f = cbor.MapBuilder.init(a);
        f.put("event", cbor.string(std.mem.concat(a, u8, &.{ "txstatus/status/", name[prefix.len..] }) catch fail("oom"))) catch fail("oom");
        f.put("status", rec.get("status") orelse Value.null) catch fail("oom");
        f.put("version", rec.get("version") orelse Value.null) catch fail("oom");
        f.put("fact", firing.get("id") orelse Value.null) catch fail("oom");
        state(a, f.value());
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
        state(a, f.value());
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
        state(a, f.value());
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
    if (std.mem.eql(u8, func, "submits")) {
        const r = submitted(a, Value.bytesOf(arg.get("body")) orelse "");
        var m = cbor.MapBuilder.init(a);
        if (r.get("refused")) |x| {
            m.put("refuse", x) catch fail("oom");
        } else {
            m.put("pass", txidBody(a, passHex(a, r.get("pass") orelse fail("neither pass nor refused")))) catch fail("oom");
        }
        write(a, m.value());
        return 0;
    }
    if (std.mem.eql(u8, func, "admits")) {
        // A typed row's body is its type's object (the submit row's: the BEEF object); another
        // row's, its bytes.
        const body = arg.get("body") orelse Value.null;
        if (body == .map or (Value.bytesOf(body) orelse @as([]const u8, "")).len > 0) {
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
        const n = sk.facts(qb.ptr, @intCast(qb.len), &scratch, 0);
        if (n < 0) {
            reject(a, 404, "ERR_NO_SOURCE", lastError(a));
            return 0;
        }
        const rows = cbor.decode(a, result(a, n, "facts")) catch fail("decode");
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
        const followed = latest(a, std.mem.concat(a, u8, &.{ "kernel/chain/tx/", txid }) catch fail("oom"));
        const st = latest(a, std.mem.concat(a, u8, &.{ "txstatus/status/", txid }) catch fail("oom"));
        var b = cbor.MapBuilder.init(a);
        b.put("txid", cbor.string(txid)) catch fail("oom");
        if (tx == null and followed == null and st == null) {
            b.put("error", cbor.string("no such transaction here")) catch fail("oom");
            answer(a, 404, b.value());
            return 0;
        }
        b.put("submitted", .{ .bool = tx != null }) catch fail("oom");
        b.put("status", if (followed) |x| x.get("status") orelse Value.null else Value.null) catch fail("oom");
        b.put("heard", if (st) |x| x.get("status") orelse Value.null else Value.null) catch fail("oom");
        answer(a, 200, b.value());
        return 0;
    }
    fail("no such fn");
}

//! The skein-next test program (wasm32-wasi; kernel-zig/test/call/build-next.sh builds it into
//! next.wasm, committed; src/runtime_test.zig drives it). One program of the app `next`
//! (role `main`), written against the raw `skein` imports and the SDK's dag-cbor codec — it tests
//! the kernel without the SDK's step model.
//!
//! As a call (input kind "call"), by `fn`:
//!   pass        a check: {pass: null}
//!   passa/passb a check: {pass: "a"} / {pass: "b"} (handed on to the handler's `passed`)
//!   rowpass     a check: {pass: <the row>} (a row's settings, for a handler: signvia's `purpose`)
//!   reject      a check turning the request away with the standard error (the SDK's .refuse, written
//!               here: `refused`): {response: {status: 418, type: "application/json", headers: {},
//!               body: {"status":"error","code":"ERR_NO","description":"no"}}} (after a `state` the
//!               kernel refuses in a check: nothing is stated). Every "{refuse: …}" below is answered
//!               so.
//!   answers     a check answering the request itself: {response: {status: 200, type:
//!               "application/json", headers: {x-check: "1"}, body: {"outputs":[]}}}
//!   answersno   a check answering its own error: {response: {status: 402, type: "text/plain", body:
//!               "pay first"}}
//!   untilspent  a check: {response: {status: 200, type: "text/plain", body: "not yet"}} until the file
//!               next/spent/v is there, then {pass: null}
//!   badanswer   a check answering {response: {body}} (no status: not an answer)
//!   oldrefuse   a check answering {refuse: {status: 418, reason}} (no answer on the wire)
//!   unspent     a check: refuses ("already spent") when the file next/spent/v is there, else passes
//!               (an early refusal that promises nothing: /spend's handler decides)
//!   read        a read row's handler: {status: 200, body: dag-cbor {read: path}}
//!   beef        a check on a row of the BEEF type (its body the BEEF object): `submit` {beef: <it>};
//!               passes the chain's pass, refuses with the chain's refusal as it is, or — the import
//!               failed — {refuse: {status: 500, code: "ERR_CHECK", reason: <its error>}}
//!   fakepass    a check passing data that names a principal: {pass: {principal: <a 33-byte key>}}
//!               (opaque data: it proves no sender)
//!   srcevents   the `facts` import with the arg's `frame`, else the row's `frame` setting (default
//!               {name: "next/ping", latest: true}; a `source` in it reads that source's facts): as a check, a
//!               refusal saying what it saw — {refuse: {status: 418, code: "ERR_SEEN", reason: "rows
//!               <n> <last row's name | ->" | "error <the import's error>"}}; as a read or a plain
//!               call, {status: 200, body: dag-cbor {rows} | {error}}
//!   signin      design 6: sign(<arg's frame, else the request's body>) from an in-VM call — from a
//!               step, stdout the signing thread's identity; from a check, {refuse: {status: 418,
//!               code: "ERR_SIGN", reason: <the import's error>}}; from a read, {status: 200, body:
//!               dag-cbor {error}}
//!   srvin       plan-host-events 9: srv(arg's service, path, record) from an in-VM call — from a
//!               step, stdout "stated"; from a check, {refuse: {status: 418, code: "ERR_SRV",
//!               reason: <the import's error>}}; from a read, {status: 200, body: dag-cbor {error}}
//!   readfile    runtime stage B: read(<arg's path>) from an in-VM call — stdout dag-cbor {data} | {error}
//!   writefile   write(<arg's path>, <arg's data>) from an in-VM call — stdout "wrote", or exits 1
//! As a step (input kind "step"), by `class` and `method` (the step model: input {class, method,
//! fields?, arrival, self}; output {fields, next: {done: <value>} | {wait: [<thread>], method}}). A
//! request row's variants are told by its path (a step sees no row):
//!   handle      {status: 200, type: "application/cbor", body: dag-cbor {path, caller?, body?}}
//!               (caller: the request's sender's key); path /spend reads the file next/spent/v: there,
//!               {status: 409, body: dag-cbor {code: "ERR_SPENT"}} and nothing written; else writes it; path
//!               /ping states the fact next/ping; path /watch states the fact next/watching/<the body
//!               as text>; path /pings states, for each byte of the body, the fact next/ping {v: <that
//!               byte as text>}, then answers with the step's own `facts` read of next/ping: {seen:
//!               [v of every row], latest: v of the latest row}; path /follow: body dag-cbor
//!               {source, fact, route, end?} → srv("sub", "<source>/<fact>", {route, end?}); path
//!               /submitfact: body dag-cbor {name, beef?} → the fact next/submitting/<name> {beef};
//!               path /passed answers {passed: <the request's passed>}; path /boom, /submitboom:
//!               writes the file next/boomed/v, then exits 1; path /stated: states next/ping {v: "s"},
//!               then answers the step's own `facts` read of next/ping, the rows as they came: {rows};
//!               runtime stage B (objects): path /arrival answers {request: <the request as handed,
//!               `id` included>}; path /same states {x: 1} as next/a and next/b, then stateId(next/c,
//!               next/a's latest row id) — answers {a, b: <the IDs `state` answered>, row: <the row's
//!               id>}; path /req3 states the request's id under next/r/1, next/r/2, next/r/3 —
//!               answers {id}; path /stateid: stateId(next/byid, <the body's bytes>) — answers
//!               {stated: true} or {error}
//!   launch      launches a thread of class `main.child` (path /launch-failchild: `main.failchild`;
//!               /launch-failmid: `main.failmid`) on the value "go"; path …-nowait answers {launched: <it>};
//!               /launch-fail exits 1 after launching; /launch-emit states next/ping first; else waits
//!               on it, method `resumed`, which writes next/after-await/v and answers {resolved: <the
//!               child's done value>} or {errored: <its failure's message>, kind: <its kind>}
//!   awaitthread waits on the thread named by the body (its CID's bytes), method `resumed`
//!   keepid      R3: keeps the request's id in its fields, launches `child`, waits on it (method
//!               `stateopen`); `stateopen` states next/opened by that id: answers {stated: true} or
//!               {error}
//!   launch2     launches `child2` then `child`, waits on [child, child2], method `both` — `both`
//!               answers {first, second: <their done values, in the wait's order>, step: <its
//!               fields' counter: 2>}
//!   child       done: bytes "child"; child2: bytes "child2"; failchild: exits 1
//!   failmid     states next/ping, writes next/failmid/v, launches `child`, then exits 1
//!   fieldsrun   start: fields {n: 1, note: <the body>}, launches `child` (path /fieldsrun-sign: signs
//!               the body, a BRC-100 frame), waits on it (method `next`);
//!               next: answers {n: <fields.n + 1>, note: <fields.note>} (fields {n: 2, note})
//!   four        signs the body (a BRC-100 frame) four times, waits on the four, method `all`: answers
//!               {outcomes: [<each outcome>, in the wait's order]}
//!   twopings    D15: launches two `pinger`s (each states next/ping, the same record) and is done
//!   rand        D3: draws 16 random bytes (fields), launches `child`, waits (method `rand2`); `rand2`
//!               draws 16 more: answers {first, second}
//!   twice       kernel-app stage 1: launches `child` on "go" twice in one step: answers {a, b} (the two)
//!   again       kernel-app stage 1: launches `child` on "go", waits (method `again2`); `again2`
//!               launches `child` on "go" again: answers {first, second} (the two)
//!   signthen    kernel-app stage 1: signs the body (a BRC-100 frame), waits (method `drawlaunch`);
//!               `drawlaunch` draws 16 random bytes and launches `child` on "go": answers {drawn,
//!               launched}
//!   selfwait    N9: signs the body (a BRC-100 frame), waits on it (method `self`); `self` waits on
//!               the thread the answer's frame names (its result bytes: the test hands in this
//!               thread's own id)
//!   bad         N9: path /bad-shape writes stdout that is no step output; /bad-empty waits on no
//!               thread; /bad-nonthread waits on the CID of a value that is no thread
//!   on          on("next/ping", "main.onping"); path /on-nofn: on("next/ping", "")
//!   onping      a firing: writes its record (dag-cbor) to the file next/pinged/v
//!   deadline    calls the old `deadline` import: answers with what it returned (52: unknown)
//!   emitkey     states a message to a key: answers with the error
//!   emitname    states a fact named by the body (design 2d: one not under the app is refused; a
//!               body ending "+app" also asks for app "kernel"): answers {error} or {emitted}
//!   event       an event row's handler (a ping route's): writes the firing's record to next/event/v
//!   srcstep     the `facts` import from a step with {source: "chain", name: "chain/tip", latest:
//!               true}: answers {rows} | {error}
//!   sign        design 6: sign(<the request's body: a BRC-100 request frame>) — path …-incall:
//!               through an in-VM call of this program's `signin` — → the signing thread; refused:
//!               answers {error}; path …-nowait answers {thread}; else waits on it, method `signed`:
//!               answers {thread, state: "finished", result: <its done value {frame, check}>} or
//!               {thread, state: "errored", error: <its failure {kind, message}>}
//!   signvia     design 6 through the signer app: the named in-VM call "signer.sign" {frame: <the
//!               body>} under the row's `purpose` (passed on by the
//!               check `rowpass`; none: unnamed) → the app's answer: {error} answered as is; {thread}
//!               answered (the row's `nowait`) or waited on, method `signed`; a kernel refusal of the
//!               call answers {error}
//!   oldwallet   calls the old `wallet` import: answers with what it returned (52: no such import)
//!   srvstep     plan-host-events 9: srv(<the body, dag-cbor {service, path, record}>) — path /srvcall:
//!               through an in-VM call of this program's `srvin` — answers {stated: true} or {error}
//!   files       runtime stage B, files by path; the body dag-cbor {path, data?}; by the request path's
//!               last part (so /<app>/files-read is /files-read):
//!               /files-write: write(path, data), then read it back in the step and through an in-VM
//!               call of `readfile` → {back: <bytes>, callee: {data} | {error}}; /files-callwrite: an
//!               in-VM call of `writefile` writes, the step reads it back → {back}; /files-read:
//!               read(path) → {data} | {error}; /files-list: list(path) → {entries} | {error};
//!               /files-remove: remove(path) → {removed: true} | {error}; /files-writefail:
//!               write(path, data), then exits 1. A refused write or remove answers {error}
//!   oldimports  runtime stage B: calls each gone import (get, put, putblock, head, advance, emit,
//!               events) and `state`: answers {<name>: <what it returned>} (52: unknown)
//!   callref     an in-VM call of the function the body names ("<app>.<fn>") with arg null: answers
//!               {out: <its stdout>} or {error}
//!   ask         a step's request: the body dag-cbor {requests: [<payload {method, path, query,
//!               headers, body}>, …]} — each handed to request() in order (path …-incall: through an
//!               in-VM call of `askin`); refused: answers {error}; path …-nowait answers {threads};
//!               else waits on them all, method `all`: answers {outcomes}; path /asktyped (a row of
//!               the BEEF type: its body the BEEF object, with `ids`): one request to /submit (path
//!               /asktyped-rejected: to /submitrejected) whose body is the stored form rebuilt from
//!               the object and ids[0] — {form, beef: ids[0], txid, subject?, vout?} — then waits;
//!               path /asktyped-subject: the Subject envelope {form: "subject", beef: ids[0], txid,
//!               subject: <the last id>} instead; path /ask-fail: the requests made, the step fails
//! As a call, also:
//!   askin       request(<arg's request, else {POST /proven "x"}>) from an in-VM call — from a step,
//!               stdout the request's thread; from a check or a door, {refuse: {status: 418, code:
//!               "ERR_ASK", reason: <the import's error>}}; from a read, {status: 200, body: dag-cbor
//!               {error}}
//! As a type module (input {op, …}): request({POST /proven "x"}), then fails with the import's
//! error (a type module is pure).
const std = @import("std");
const cbor = @import("cbor");
const Value = cbor.Value;

const sk = struct {
    extern "skein" fn input(out: [*]u8, cap: u32) i32;
    extern "skein" fn launch(class: [*]const u8, class_len: u32, value: [*]const u8, value_len: u32, out: [*]u8, cap: u32) i32;
    extern "skein" fn state(msg: [*]const u8, len: u32, out: [*]u8, cap: u32) i32;
    extern "skein" fn stateId(name: [*]const u8, name_len: u32, id: [*]const u8, id_len: u32) i32;
    extern "skein" fn on(name: [*]const u8, name_len: u32, func: [*]const u8, func_len: u32) i32;
    extern "skein" fn take(out: [*]u8, cap: u32) i32;
    extern "skein" fn @"error"(out: [*]u8, cap: u32) i32;
    extern "skein" fn facts(q: [*]const u8, len: u32, out: [*]u8, cap: u32) i32;
    extern "skein" fn call(ref: [*]const u8, ref_len: u32, arg: [*]const u8, arg_len: u32, out: [*]u8, cap: u32) i32;
    extern "skein" fn callAs(ref: [*]const u8, ref_len: u32, name: [*]const u8, name_len: u32, arg: [*]const u8, arg_len: u32, out: [*]u8, cap: u32) i32;
    extern "skein" fn sign(frame: [*]const u8, len: u32, out: [*]u8, cap: u32) i32;
    extern "skein" fn srv(service: [*]const u8, service_len: u32, path: [*]const u8, path_len: u32, rec: [*]const u8, rec_len: u32) i32;
    extern "skein" fn read(path: [*]const u8, path_len: u32, out: [*]u8, cap: u32) i32;
    extern "skein" fn list(path: [*]const u8, path_len: u32, out: [*]u8, cap: u32) i32;
    extern "skein" fn write(path: [*]const u8, path_len: u32, data: [*]const u8, data_len: u32) i32;
    extern "skein" fn remove(path: [*]const u8, path_len: u32) i32;
    // Gone imports (`deadline`, `wallet`, and runtime stage B's get, put, putblock, head, advance,
    // emit, events): they link, and a call answers 52.
    extern "skein" fn deadline(until: i64) i32;
    extern "skein" fn wallet(frame: [*]const u8, len: u32, out: [*]u8, cap: u32) i32;
    extern "skein" fn get(cid: [*]const u8, cid_len: u32, out: [*]u8, cap: u32) i32;
    extern "skein" fn put(data: [*]const u8, len: u32, out: [*]u8, cap: u32) i32;
    extern "skein" fn putblock(cid: [*]const u8, cid_len: u32, data: [*]const u8, len: u32) i32;
    extern "skein" fn head(name: [*]const u8, name_len: u32, out: [*]u8, cap: u32) i32;
    extern "skein" fn advance(name: [*]const u8, name_len: u32, tree: [*]const u8, tree_len: u32) i32;
    extern "skein" fn emit(msg: [*]const u8, len: u32, out: [*]u8, cap: u32) i32;
    extern "skein" fn events(q: [*]const u8, len: u32, out: [*]u8, cap: u32) i32;
    extern "skein" fn submit(input: [*]const u8, len: u32, out: [*]u8, cap: u32) i32;
    extern "skein" fn request(rec: [*]const u8, len: u32, out: [*]u8, cap: u32) i32;
};

const eql = std.mem.eql;

/// The step's own `facts` read of next/ping (`latest` or every row): the rows' `v`, in order.
fn pingsSeen(a: std.mem.Allocator, latest: bool) []Value {
    var q = cbor.MapBuilder.init(a);
    q.put("name", cbor.string("next/ping")) catch fail("oom");
    if (latest) q.put("latest", .{ .bool = true }) catch fail("oom");
    const b = cbor.encode(a, q.value()) catch fail("encode");
    const rows = cbor.decode(a, result(a, sk.facts(b.ptr, @intCast(b.len), &scratch, 0), "facts")) catch fail("decode");
    if (rows != .array) fail("facts: not a list");
    const out = a.alloc(Value, rows.array.len) catch fail("oom");
    for (rows.array, out) |r, *o| o.* = (r.get("record") orelse fail("facts: no record")).get("v") orelse .null;
    return out;
}

/// srv(q.service, q.path, q.record as dag-cbor): what the import returned.
fn srvOf(a: std.mem.Allocator, q: Value) i32 {
    const service = Value.str(q.get("service")) orelse "";
    const path = Value.str(q.get("path")) orelse "";
    const r = cbor.encode(a, q.get("record") orelse .null) catch fail("encode");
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

/// Write `v` (dag-cbor) to the file at `path` (the test fails on a refusal).
fn writeValue(a: std.mem.Allocator, path: []const u8, v: Value) void {
    const b = cbor.encode(a, v) catch fail("encode");
    if (sk.write(path.ptr, @intCast(path.len), b.ptr, @intCast(b.len)) < 0) fail("write");
}

/// The file at `path`, or null when there is none ("not found"); another error fails.
fn readFile(a: std.mem.Allocator, path: []const u8) ?[]u8 {
    const n = sk.read(path.ptr, @intCast(path.len), &scratch, 0);
    if (n < 0) {
        if (std.mem.startsWith(u8, lastError(), "not found")) return null;
        fail("read");
    }
    return result(a, n, "read");
}

fn write(a: std.mem.Allocator, v: Value) void {
    const b = cbor.encode(a, v) catch fail("encode");
    std.Io.File.stdout().writeStreamingAll(io(), b) catch {};
}

fn wrap(a: std.mem.Allocator, key: []const u8, v: Value) Value {
    var m = cbor.MapBuilder.init(a);
    m.put(key, v) catch fail("oom");
    return m.value();
}

/// A check's answer turning the request away with the standard error (the SDK's sk.Refuse.response,
/// written here over the raw imports): `r` {status, code?, reason} as {response: {status, type:
/// "application/json", headers: {}, body: {"status":"error","code"?,"description"}}}.
fn refused(a: std.mem.Allocator, r: Value) Value {
    var w: std.Io.Writer.Allocating = .init(a);
    w.writer.writeAll("{\"status\":\"error\",") catch fail("oom");
    if (Value.str(r.get("code"))) |c| {
        w.writer.writeAll("\"code\":") catch fail("oom");
        std.json.Stringify.encodeJsonString(c, .{}, &w.writer) catch fail("oom");
        w.writer.writeByte(',') catch fail("oom");
    }
    w.writer.writeAll("\"description\":") catch fail("oom");
    std.json.Stringify.encodeJsonString(Value.str(r.get("reason")) orelse "", .{}, &w.writer) catch fail("oom");
    w.writer.writeByte('}') catch fail("oom");
    var m = cbor.MapBuilder.init(a);
    m.put("status", r.get("status") orelse fail("refused: no status")) catch fail("oom");
    m.put("type", cbor.string("application/json")) catch fail("oom");
    m.put("headers", .{ .map = &.{} }) catch fail("oom");
    m.put("body", .{ .bytes = w.written() }) catch fail("oom");
    return wrap(a, "response", m.value());
}

/// A check's own answer: {response: {status, type, headers?, body}}.
fn ownAnswer(a: std.mem.Allocator, status: i64, ty: []const u8, header: ?[2][]const u8, body: []const u8) Value {
    var m = cbor.MapBuilder.init(a);
    m.put("status", cbor.int(status)) catch fail("oom");
    m.put("type", cbor.string(ty)) catch fail("oom");
    if (header) |h| m.put("headers", wrap(a, h[0], cbor.string(h[1]))) catch fail("oom");
    m.put("body", .{ .bytes = body }) catch fail("oom");
    return wrap(a, "response", m.value());
}

/// A handler's answer: {status: 200, type: "application/cbor", body: dag-cbor `body`}.
fn answerOf(a: std.mem.Allocator, body: Value) Value {
    var m = cbor.MapBuilder.init(a);
    m.put("status", cbor.int(200)) catch fail("oom");
    m.put("type", cbor.string("application/cbor")) catch fail("oom");
    m.put("body", .{ .bytes = cbor.encode(a, body) catch fail("encode") }) catch fail("oom");
    return m.value();
}

// ---------------------------------------------------------------- the step's output

/// {fields, next: {done: v}}.
fn done(a: std.mem.Allocator, fields: []const u8, v: Value) u8 {
    var n = cbor.MapBuilder.init(a);
    n.put("done", v) catch fail("oom");
    var m = cbor.MapBuilder.init(a);
    m.put("fields", .{ .bytes = fields }) catch fail("oom");
    m.put("next", n.value()) catch fail("oom");
    write(a, m.value());
    return 0;
}

/// The step done with the answer {status, type: "application/cbor", body: dag-cbor `body`}, no fields.
fn answerStatus(a: std.mem.Allocator, status: i64, body: Value) u8 {
    var m = cbor.MapBuilder.init(a);
    m.put("status", cbor.int(status)) catch fail("oom");
    m.put("type", cbor.string("application/cbor")) catch fail("oom");
    m.put("body", .{ .bytes = cbor.encode(a, body) catch fail("encode") }) catch fail("oom");
    return done(a, "", m.value());
}

/// The step done with the answer {status: 200, body: dag-cbor `body`}, no fields.
fn answer(a: std.mem.Allocator, body: Value) u8 {
    return done(a, "", answerOf(a, body));
}

/// {fields, next: {wait: [threads], method}}.
fn waitOn(a: std.mem.Allocator, fields: []const u8, threads: []const []const u8, method: []const u8) u8 {
    const ts = a.alloc(Value, threads.len) catch fail("oom");
    for (threads, ts) |t, *o| o.* = cbor.cidv(t);
    var n = cbor.MapBuilder.init(a);
    n.put("wait", .{ .array = ts }) catch fail("oom");
    n.put("method", cbor.string(method)) catch fail("oom");
    var m = cbor.MapBuilder.init(a);
    m.put("fields", .{ .bytes = fields }) catch fail("oom");
    m.put("next", n.value()) catch fail("oom");
    write(a, m.value());
    return 0;
}

/// Launch a thread of `class` on `v`: its identity.
fn launch(a: std.mem.Allocator, class: []const u8, v: Value) []u8 {
    const b = cbor.encode(a, v) catch fail("encode");
    return result(a, sk.launch(class.ptr, @intCast(class.len), b.ptr, @intCast(b.len), &scratch, 0), "launch");
}

/// State the fact `v` (the test fails on a refusal): its content's ID.
fn state(a: std.mem.Allocator, v: Value) []u8 {
    const b = cbor.encode(a, v) catch fail("encode");
    return result(a, sk.state(b.ptr, @intCast(b.len), &scratch, 0), "state");
}

/// stateId(name, id): null, or the import's error.
fn stateId(a: std.mem.Allocator, name: []const u8, id: []const u8) ?[]const u8 {
    if (sk.stateId(name.ptr, @intCast(name.len), id.ptr, @intCast(id.len)) >= 0) return null;
    return a.dupe(u8, lastError()) catch fail("oom");
}

/// The step's own `facts` read of `name`, latest: the row's `id`.
fn latestId(a: std.mem.Allocator, name: []const u8) []const u8 {
    var q = cbor.MapBuilder.init(a);
    q.put("name", cbor.string(name)) catch fail("oom");
    q.put("latest", .{ .bool = true }) catch fail("oom");
    const b = cbor.encode(a, q.value()) catch fail("encode");
    const rows = cbor.decode(a, result(a, sk.facts(b.ptr, @intCast(b.len), &scratch, 0), "facts")) catch fail("decode");
    if (rows != .array or rows.array.len == 0) fail("facts: no row");
    return Value.cidOf(rows.array[rows.array.len - 1].get("id")) orelse fail("facts: no id");
}

fn emitPing(a: std.mem.Allocator) void {
    _ = state(a, wrap(a, "event", cbor.string("next/ping")));
}

/// An in-VM call of `ref` with `arg` (dag-cbor): its stdout, or null (lastError says why).
fn callRef(a: std.mem.Allocator, ref: []const u8, arg: Value) ?[]u8 {
    const b = cbor.encode(a, arg) catch fail("encode");
    const n = sk.call(ref.ptr, @intCast(ref.len), b.ptr, @intCast(b.len), &scratch, 0);
    if (n < 0) return null;
    return result(a, n, "call");
}

/// The continuation's outcomes (a method after a wait).
fn outcomes(arr: Value) []const Value {
    const c = arr.get("continuation") orelse fail("no continuation");
    const os = c.get("outcomes") orelse fail("no outcomes");
    if (os != .array) fail("outcomes: not a list");
    return os.array;
}

// ---------------------------------------------------------------- the facts reads

/// The `facts` import with `query` (null: {name: "next/ping", latest: true}): the decoded rows, or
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
    const n = sk.facts(b.ptr, @intCast(b.len), &scratch, 0);
    if (n < 0) return .{ .err = a.dupe(u8, lastError()) catch fail("oom") };
    return .{ .rows = cbor.decode(a, result(a, n, "facts")) catch fail("decode") };
}

/// The query: the arg's `frame`, else its row's `frame` setting, else the request body read as a
/// dag-cbor map (a query a row's JSON cannot carry, e.g. `after`: a version's bytes); null: the default.
fn frameOf(arg: Value) ?Value {
    if (arg != .map) return null;
    const f = arg.get("frame") orelse (if (arg.get("row")) |r| (if (r == .map) r.get("frame") else null) else null) orelse {
        const b = Value.bytesOf(arg.get("body")) orelse return null;
        const v = cbor.decode(std.heap.wasm_allocator, b) catch return null;
        return if (v == .map) v else null;
    };
    return if (f == .map) f else null;
}

fn refuse(a: std.mem.Allocator, code: []const u8, reason: []const u8) Value {
    var r = cbor.MapBuilder.init(a);
    r.put("status", cbor.int(418)) catch fail("oom");
    r.put("code", cbor.string(code)) catch fail("oom");
    r.put("reason", cbor.string(reason)) catch fail("oom");
    return refused(a, r.value());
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

// ---------------------------------------------------------------- the entry

pub fn main() u8 {
    var arena = std.heap.ArenaAllocator.init(std.heap.wasm_allocator);
    const a = arena.allocator();
    const in = cbor.decode(a, result(a, sk.input(&scratch, 0), "input")) catch fail("input");
    const kind = Value.str(in.get("kind")) orelse {
        // As a type module (its input {op, …}): a request, refused (a type module is pure).
        if (in.get("op") == null) fail("no kind");
        _ = askOne(a, provenPayload(a));
        fail("type: request");
    };
    if (eql(u8, kind, "call")) return call(a, in);
    if (!eql(u8, kind, "step")) fail("no such kind");
    const class = Value.str(in.get("class")) orelse fail("no class");
    const method = Value.str(in.get("method")) orelse fail("no method");
    const fields = Value.bytesOf(in.get("fields")) orelse "";
    const arr = in.get("arrival") orelse fail("no arrival");
    const req = arr.get("request") orelse Value.null;
    const path = Value.str(req.get("path")) orelse "";
    const body = Value.bytesOf(req.get("body"));
    if (eql(u8, method, "start")) return start(a, class, arr, req, path, body);
    if (eql(u8, method, "resumed")) {
        // `launch` and `awaitthread`, after the wait: the child's outcome.
        const o = outcomes(arr)[0];
        if (eql(u8, class, "launch")) writeValue(a, "next/after-await/v", wrap(a, "after", cbor.string("resumed")));
        if (o.get("failed")) |f| {
            var m = cbor.MapBuilder.init(a);
            m.put("errored", f.get("message") orelse .null) catch fail("oom");
            m.put("kind", f.get("kind") orelse .null) catch fail("oom");
            return answer(a, m.value());
        }
        return answer(a, wrap(a, "resolved", o.get("value") orelse .null));
    }
    if (eql(u8, method, "both")) {
        const os = outcomes(arr);
        const f = cbor.decode(a, fields) catch fail("both: fields");
        var m = cbor.MapBuilder.init(a);
        m.put("first", os[0].get("value") orelse .null) catch fail("oom");
        m.put("second", os[1].get("value") orelse .null) catch fail("oom");
        m.put("step", cbor.int((Value.intOf(f.get("n")) orelse 0) + 1)) catch fail("oom");
        return answer(a, m.value());
    }
    if (eql(u8, method, "next")) {
        // fieldsrun: its fields as the start left them.
        const f = cbor.decode(a, fields) catch fail("next: fields");
        var nf = cbor.MapBuilder.init(a);
        nf.put("n", cbor.int((Value.intOf(f.get("n")) orelse fail("next: no n")) + 1)) catch fail("oom");
        nf.put("note", f.get("note") orelse fail("next: no note")) catch fail("oom");
        return done(a, cbor.encode(a, nf.value()) catch fail("encode"), answerOf(a, nf.value()));
    }
    if (eql(u8, method, "stateopen")) {
        if (stateId(a, "next/opened", fields)) |e| return answer(a, wrap(a, "error", cbor.string(e)));
        return answer(a, wrap(a, "stated", .{ .bool = true }));
    }
    if (eql(u8, method, "rand2")) {
        var r: [16]u8 = undefined;
        if (std.os.wasi.random_get(&r, r.len) != .SUCCESS) fail("random");
        var m = cbor.MapBuilder.init(a);
        m.put("first", .{ .bytes = fields }) catch fail("oom");
        m.put("second", .{ .bytes = a.dupe(u8, &r) catch fail("oom") }) catch fail("oom");
        return answer(a, m.value());
    }
    if (eql(u8, method, "again2")) {
        var m = cbor.MapBuilder.init(a);
        m.put("first", cbor.cidv(fields)) catch fail("oom");
        m.put("second", cbor.cidv(launch(a, "main.child", cbor.string("go")))) catch fail("oom");
        return answer(a, m.value());
    }
    if (eql(u8, method, "drawlaunch")) {
        var r: [16]u8 = undefined;
        if (std.os.wasi.random_get(&r, r.len) != .SUCCESS) fail("random");
        var m = cbor.MapBuilder.init(a);
        m.put("drawn", .{ .bytes = a.dupe(u8, &r) catch fail("oom") }) catch fail("oom");
        m.put("launched", cbor.cidv(launch(a, "main.child", cbor.string("go")))) catch fail("oom");
        return answer(a, m.value());
    }
    if (eql(u8, method, "self")) {
        const o = outcomes(arr)[0];
        const v = o.get("value") orelse fail("self: the signing thread failed");
        const frame = Value.bytesOf(v.get("frame")) orelse fail("self: no frame");
        if (frame.len < 2 or frame[0] != 0) fail("self: not an ok frame");
        return waitOn(a, "", &.{frame[1..]}, "never");
    }
    if (eql(u8, method, "all")) {
        return answer(a, wrap(a, "outcomes", .{ .array = outcomes(arr) }));
    }
    if (eql(u8, method, "signed")) {
        const o = outcomes(arr)[0];
        var m = cbor.MapBuilder.init(a);
        m.put("thread", cbor.cidv(fields)) catch fail("oom");
        if (o.get("failed")) |f| {
            m.put("state", cbor.string("errored")) catch fail("oom");
            m.put("error", f) catch fail("oom");
        } else {
            m.put("state", cbor.string("finished")) catch fail("oom");
            m.put("result", o.get("value") orelse .null) catch fail("oom");
        }
        return answer(a, m.value());
    }
    fail("no such method");
}

fn start(a: std.mem.Allocator, class: []const u8, arr: Value, req: Value, path: []const u8, body: ?[]const u8) u8 {
    if (eql(u8, class, "handle")) {
        // Design 2c: a visible run count — a body "counted", or the path /submitcounted (its body a
        // BEEF a BEEF check takes), says so on stderr (the step's line).
        const counted_body = if (body) |bd| eql(u8, bd, "counted") else false;
        if (counted_body or eql(u8, path, "/submitcounted")) {
            std.Io.File.stderr().writeStreamingAll(io(), "counted-run") catch {};
        }
        // Design 2c: a handler that fails (exit 1) after writing a file — its error is its own saved
        // state; the write is dropped with it.
        if (eql(u8, path, "/boom") or eql(u8, path, "/submitboom")) {
            writeValue(a, "next/boomed/v", wrap(a, "boomed", cbor.string(path)));
            fail("boom");
        }
        // The spend: the handler decides. It reads next/spent/v first — there: 409 ERR_SPENT, nothing
        // written; absent: it writes it (the write holds that read: a spend landing first refuses
        // this write, and the step runs again and sees it).
        if (eql(u8, path, "/spend")) {
            if (readFile(a, "next/spent/v") != null) return answerStatus(a, 409, wrap(a, "code", cbor.string("ERR_SPENT")));
            writeValue(a, "next/spent/v", wrap(a, "spent", cbor.string(path)));
        }
        if (eql(u8, path, "/ping")) emitPing(a);
        // plan-facts-index step 5: a watch from app code — the fact next/watching/<the body as text>.
        if (eql(u8, path, "/watch")) {
            const tail = body orelse fail("/watch: no body");
            const name = std.mem.concat(a, u8, &.{ "next/watching/", tail }) catch fail("oom");
            _ = state(a, wrap(a, "event", cbor.string(name)));
        }
        // B1 (build-1color.md): a fact emitted again in one step — each byte of the body one next/ping.
        if (eql(u8, path, "/pings")) {
            const vs = body orelse fail("/pings: no body");
            for (vs) |ch| {
                var ev = cbor.MapBuilder.init(a);
                ev.put("event", cbor.string("next/ping")) catch fail("oom");
                ev.put("v", cbor.string(a.dupe(u8, &.{ch}) catch fail("oom"))) catch fail("oom");
                _ = state(a, ev.value());
            }
            var m = cbor.MapBuilder.init(a);
            m.put("seen", .{ .array = pingsSeen(a, false) }) catch fail("oom");
            const last = pingsSeen(a, true);
            m.put("latest", if (last.len > 0) last[last.len - 1] else .null) catch fail("oom");
            return answer(a, m.value());
        }
        // plan-host-events 9: a subscription stated — body dag-cbor {source, fact, route, end?} → the
        // service request srv("sub", "<source>/<fact>", {route, end?}).
        if (eql(u8, path, "/follow")) {
            const q = cbor.decode(a, body orelse fail("/follow: no body")) catch fail("/follow: not dag-cbor");
            const src = Value.str(q.get("source")) orelse fail("/follow: no source");
            const fact = Value.str(q.get("fact")) orelse fail("/follow: no fact");
            var rq = cbor.MapBuilder.init(a);
            rq.put("route", q.get("route") orelse fail("/follow: no route")) catch fail("oom");
            if (q.get("end")) |e| rq.put("end", e) catch fail("oom");
            const r = cbor.encode(a, rq.value()) catch fail("encode");
            const sp = std.mem.concat(a, u8, &.{ src, "/", fact }) catch fail("oom");
            if (sk.srv("sub", 3, sp.ptr, @intCast(sp.len), r.ptr, @intCast(r.len)) < 0) fail("srv");
        }
        // S2 (BUILD-pool-services): a submit fact — body dag-cbor {name: <txid>/<rest…>, beef: bytes} →
        // the fact next/submitting/<name> {beef}.
        if (eql(u8, path, "/submitfact")) {
            const q = cbor.decode(a, body orelse fail("/submitfact: no body")) catch fail("/submitfact: not dag-cbor");
            const tail = Value.str(q.get("name")) orelse fail("/submitfact: no name");
            var ev = cbor.MapBuilder.init(a);
            ev.put("event", cbor.string(std.mem.concat(a, u8, &.{ "next/submitting/", tail }) catch fail("oom"))) catch fail("oom");
            if (q.get("beef")) |bf| ev.put("beef", bf) catch fail("oom");
            _ = state(a, ev.value());
        }
        // Runtime stage B: the step's own fact read back as `facts` gives it: {name, version, record, id}.
        if (eql(u8, path, "/stated")) {
            var ev = cbor.MapBuilder.init(a);
            ev.put("event", cbor.string("next/ping")) catch fail("oom");
            ev.put("v", cbor.string("s")) catch fail("oom");
            _ = state(a, ev.value());
            var q = cbor.MapBuilder.init(a);
            q.put("name", cbor.string("next/ping")) catch fail("oom");
            const qb = cbor.encode(a, q.value()) catch fail("encode");
            const n = sk.facts(qb.ptr, @intCast(qb.len), &scratch, 0);
            return answer(a, wrap(a, "rows", cbor.decode(a, result(a, n, "facts")) catch fail("decode")));
        }
        // N5: what the row's checks passed on, as the handler got it.
        if (eql(u8, path, "/passed")) return answer(a, wrap(a, "passed", req.get("passed") orelse .null));
        // Runtime stage B (objects): the request as handed, whole (P2).
        if (eql(u8, path, "/arrival")) return answer(a, wrap(a, "request", req));
        // P1: one content under three names — {x: 1} stated as next/a and next/b (each answering
        // its ID), then next/c by the ID of next/a's row as `facts` hands it.
        if (eql(u8, path, "/same")) {
            var f = cbor.MapBuilder.init(a);
            f.put("event", cbor.string("next/a")) catch fail("oom");
            f.put("x", cbor.int(1)) catch fail("oom");
            const ia = state(a, f.value());
            f.put("event", cbor.string("next/b")) catch fail("oom");
            const ib = state(a, f.value());
            const row = latestId(a, "next/a");
            if (stateId(a, "next/c", row)) |e| fail(e);
            var m = cbor.MapBuilder.init(a);
            m.put("a", cbor.cidv(ia)) catch fail("oom");
            m.put("b", cbor.cidv(ib)) catch fail("oom");
            m.put("row", cbor.cidv(row)) catch fail("oom");
            return answer(a, m.value());
        }
        // P3: the request's own ID stated under three names (nothing put).
        if (eql(u8, path, "/req3")) {
            const id = Value.cidOf(req.get("id")) orelse fail("/req3: no id");
            for ([_][]const u8{ "next/r/1", "next/r/2", "next/r/3" }) |n| if (stateId(a, n, id)) |e| fail(e);
            return answer(a, wrap(a, "id", cbor.cidv(id)));
        }
        // P5: stateId by the ID the body holds (its bytes): {stated: true} or {error}.
        if (eql(u8, path, "/stateid")) {
            const id = body orelse fail("/stateid: no body");
            if (stateId(a, "next/byid", id)) |e| return answer(a, wrap(a, "error", cbor.string(e)));
            return answer(a, wrap(a, "stated", .{ .bool = true }));
        }
        var m = cbor.MapBuilder.init(a);
        m.put("path", cbor.string(path)) catch fail("oom");
        if (req.get("sender")) |s| if (Value.bytesOf(s.get("key"))) |k| m.put("caller", .{ .bytes = k }) catch fail("oom");
        if (req.get("body")) |b| m.put("body", b) catch fail("oom");
        return answer(a, m.value());
    }
    if (eql(u8, class, "launch")) {
        const child_class: []const u8 = if (eql(u8, path, "/launch-failchild")) "main.failchild" else if (eql(u8, path, "/launch-failmid")) "main.failmid" else "main.child";
        const child = launch(a, child_class, cbor.string("go"));
        if (std.mem.endsWith(u8, path, "-nowait")) return answer(a, wrap(a, "launched", cbor.cidv(child)));
        // Q-T5: a launcher that fails after launching — its launch is dropped.
        if (eql(u8, path, "/launch-fail")) fail("failafter");
        // T1: a fact emitted before the wait — kept with the step.
        if (eql(u8, path, "/launch-emit")) emitPing(a);
        return waitOn(a, child, &.{child}, "resumed");
    }
    // T1 (Q-T4): wait on a thread named by the body (its CID's bytes) — at rest already: at once.
    if (eql(u8, class, "awaitthread")) {
        const t = body orelse fail("no body");
        return waitOn(a, "", &.{t}, "resumed");
    }
    // N1: two launched, waited on together; the method runs once, outcomes in the wait's order.
    if (eql(u8, class, "launch2")) {
        const c2 = launch(a, "main.child2", cbor.string("go"));
        const c1 = launch(a, "main.child", cbor.string("go"));
        return waitOn(a, cbor.encode(a, wrap(a, "n", cbor.int(1))) catch fail("encode"), &.{ c1, c2 }, "both");
    }
    if (eql(u8, class, "child")) return done(a, "", .{ .bytes = "child" });
    if (eql(u8, class, "child2")) return done(a, "", .{ .bytes = "child2" });
    if (eql(u8, class, "failchild")) fail("failchild");
    // N3: a step that fails after stating, moving and launching lands none of it.
    if (eql(u8, class, "failmid")) {
        emitPing(a);
        writeValue(a, "next/failmid/v", wrap(a, "failmid", cbor.int(1)));
        _ = launch(a, "main.child", cbor.string("go"));
        fail("failmid");
    }
    // R3: a later step states what the thread was started on — the request's ID kept in the
    // fields, a child launched and waited on (method `stateopen`).
    if (eql(u8, class, "keepid")) {
        const id = Value.cidOf(req.get("id")) orelse fail("keepid: no id");
        const t = launch(a, "main.child", cbor.string("go"));
        return waitOn(a, id, &.{t}, "stateopen");
    }
    // N4: fields carried from `start` to `next`.
    if (eql(u8, class, "fieldsrun")) {
        var f = cbor.MapBuilder.init(a);
        f.put("n", cbor.int(1)) catch fail("oom");
        f.put("note", .{ .bytes = body orelse "" }) catch fail("oom");
        const t = if (eql(u8, path, "/fieldsrun-sign"))
            signFrame(a, path, body orelse fail("fieldsrun: no body")) orelse fail("sign")
        else
            launch(a, "main.child", cbor.string("go"));
        return waitOn(a, cbor.encode(a, f.value()) catch fail("encode"), &.{t}, "next");
    }
    // N7: four signing threads in one step, waited on together.
    if (eql(u8, class, "four")) {
        const frame = body orelse fail("four: no body");
        var ts: [4][]const u8 = undefined;
        for (&ts) |*t| t.* = result(a, sk.sign(frame.ptr, @intCast(frame.len), &scratch, 0), "sign");
        return waitOn(a, "", &ts, "all");
    }
    if (eql(u8, class, "twopings")) {
        _ = launch(a, "main.pinger", .null);
        _ = launch(a, "main.pinger", .null);
        return answer(a, wrap(a, "launched", cbor.int(2)));
    }
    if (eql(u8, class, "pinger")) {
        emitPing(a);
        return done(a, "", .null);
    }
    if (eql(u8, class, "rand")) {
        var r: [16]u8 = undefined;
        if (std.os.wasi.random_get(&r, r.len) != .SUCCESS) fail("random");
        const t = launch(a, "main.child", cbor.string("go"));
        return waitOn(a, a.dupe(u8, &r) catch fail("oom"), &.{t}, "rand2");
    }
    if (eql(u8, class, "twice")) {
        var m = cbor.MapBuilder.init(a);
        m.put("a", cbor.cidv(launch(a, "main.child", cbor.string("go")))) catch fail("oom");
        m.put("b", cbor.cidv(launch(a, "main.child", cbor.string("go")))) catch fail("oom");
        return answer(a, m.value());
    }
    if (eql(u8, class, "again")) {
        const t = launch(a, "main.child", cbor.string("go"));
        return waitOn(a, t, &.{t}, "again2");
    }
    if (eql(u8, class, "signthen")) {
        const t = signFrame(a, path, body orelse fail("signthen: no body")) orelse fail("sign");
        return waitOn(a, "", &.{t}, "drawlaunch");
    }
    if (eql(u8, class, "selfwait")) {
        const t = signFrame(a, path, body orelse fail("selfwait: no body")) orelse fail("sign");
        return waitOn(a, "", &.{t}, "self");
    }
    if (eql(u8, class, "bad")) {
        if (eql(u8, path, "/bad-shape")) {
            write(a, wrap(a, "status", cbor.int(200)));
            return 0;
        }
        if (eql(u8, path, "/bad-empty")) return waitOn(a, "", &.{}, "never");
        if (eql(u8, path, "/bad-nonthread")) return waitOn(a, "", &.{cbor.cidOfValue(a, wrap(a, "not", cbor.string("a thread"))) catch fail("cid")}, "never");
        fail("bad: no such path");
    }
    if (eql(u8, class, "on")) {
        const name = "next/ping";
        const f: []const u8 = if (eql(u8, path, "/on-nofn")) "" else "main.onping";
        if (sk.on(name.ptr, name.len, f.ptr, @intCast(f.len)) < 0) return answer(a, wrap(a, "error", cbor.string(lastError())));
        return answer(a, wrap(a, "on", cbor.string(name)));
    }
    if (eql(u8, class, "onping") or eql(u8, class, "event")) {
        // The firing's record, written as dag-cbor (deterministic: the bytes it was stated as).
        const firing = arr.get("firing") orelse fail("no firing");
        writeValue(a, if (eql(u8, class, "event")) "next/event/v" else "next/pinged/v", firing.get("record") orelse fail("no record"));
        return done(a, "", .null);
    }
    if (eql(u8, class, "deadline")) return answer(a, wrap(a, "deadline", cbor.int(sk.deadline(1))));
    if (eql(u8, class, "emitkey")) {
        var m = cbor.MapBuilder.init(a);
        m.put("to", .{ .bytes = &([_]u8{2} ++ [_]u8{7} ** 32) }) catch fail("oom");
        m.put("box", cbor.string("x")) catch fail("oom");
        m.put("body", .{ .bytes = cbor.encode(a, wrap(a, "x", cbor.int(1))) catch fail("encode") }) catch fail("oom");
        const b = cbor.encode(a, m.value()) catch fail("encode");
        const n = sk.state(b.ptr, @intCast(b.len), &scratch, 0);
        return answer(a, wrap(a, if (n < 0) "error" else "emitted", cbor.string(if (n < 0) lastError() else "")));
    }
    // Design 2d: states a fact named by the body (text), with `app` and `kind` asked for when the body
    // says `+app`: answers with the error, or "emitted".
    if (eql(u8, class, "emitname")) {
        const bd = body orelse fail("emitname: no body");
        const forged = std.mem.endsWith(u8, bd, "+app");
        var m = cbor.MapBuilder.init(a);
        m.put("event", cbor.string(if (forged) bd[0 .. bd.len - 4] else bd)) catch fail("oom");
        if (forged) {
            m.put("app", cbor.string("kernel")) catch fail("oom");
            m.put("kind", cbor.string("event")) catch fail("oom");
        }
        const b = cbor.encode(a, m.value()) catch fail("encode");
        const n = sk.state(b.ptr, @intCast(b.len), &scratch, 0);
        return answer(a, wrap(a, if (n < 0) "error" else "emitted", cbor.string(if (n < 0) lastError() else "")));
    }
    if (eql(u8, class, "srcstep")) {
        var q = cbor.MapBuilder.init(a);
        q.put("source", cbor.string("chain")) catch fail("oom");
        q.put("name", cbor.string("chain/tip")) catch fail("oom");
        q.put("latest", .{ .bool = true }) catch fail("oom");
        return answer(a, seenValue(a, eventsWith(a, q.value())));
    }
    if (eql(u8, class, "sign")) {
        const frame = body orelse fail("sign: no body");
        const t = signFrame(a, path, frame) orelse return answer(a, wrap(a, "error", cbor.string(lastError())));
        if (std.mem.endsWith(u8, path, "-nowait")) return answer(a, wrap(a, "thread", cbor.cidv(t)));
        return waitOn(a, t, &.{t}, "signed");
    }
    if (eql(u8, class, "srvstep")) {
        const bd = body orelse fail("srvstep: no body");
        if (eql(u8, path, "/srvcall")) {
            const f = "next.srvin";
            if (sk.call(f.ptr, f.len, bd.ptr, @intCast(bd.len), &scratch, 0) < 0) return answer(a, wrap(a, "error", cbor.string(lastError())));
        } else {
            const q = cbor.decode(a, bd) catch fail("srvstep: not dag-cbor");
            if (srvOf(a, q) < 0) return answer(a, wrap(a, "error", cbor.string(lastError())));
        }
        return answer(a, wrap(a, "stated", .{ .bool = true }));
    }
    if (eql(u8, class, "signvia")) {
        const frame = body orelse fail("signvia: no body");
        const passed = req.get("passed") orelse Value.null;
        const rw: Value = if (passed == .array and passed.array.len > 0) passed.array[0] else .null;
        const f = "signer.sign";
        const arg = cbor.encode(a, wrap(a, "frame", .{ .bytes = frame })) catch fail("encode");
        const n = if (Value.str(rw.get("purpose"))) |nm|
            sk.callAs(f.ptr, f.len, nm.ptr, @intCast(nm.len), arg.ptr, @intCast(arg.len), &scratch, 0)
        else
            sk.call(f.ptr, f.len, arg.ptr, @intCast(arg.len), &scratch, 0);
        if (n < 0) return answer(a, wrap(a, "error", cbor.string(lastError())));
        const out = cbor.decode(a, result(a, n, "signvia")) catch fail("signvia: the answer is not dag-cbor");
        const t = Value.cidOf(out.get("thread")) orelse return answer(a, out);
        if (rw.get("nowait") != null) return answer(a, out);
        return waitOn(a, t, &.{t}, "signed");
    }
    if (eql(u8, class, "oldwallet")) {
        const f = [_]u8{ 8, 0, 1, 0, 0xff, 0 };
        return answer(a, wrap(a, "wallet", cbor.int(sk.wallet(&f, f.len, &scratch, 0))));
    }
    if (eql(u8, class, "files")) return files(a, path, body);
    // Runtime stage B: no import opens a block by its hash — each gone one answers 52.
    if (eql(u8, class, "oldimports")) {
        const x = "x";
        var m = cbor.MapBuilder.init(a);
        m.put("get", cbor.int(sk.get(x, 1, &scratch, 0))) catch fail("oom");
        m.put("put", cbor.int(sk.put(x, 1, &scratch, 0))) catch fail("oom");
        m.put("putblock", cbor.int(sk.putblock(x, 1, x, 1))) catch fail("oom");
        m.put("head", cbor.int(sk.head(x, 1, &scratch, 0))) catch fail("oom");
        m.put("advance", cbor.int(sk.advance(x, 1, x, 1))) catch fail("oom");
        m.put("emit", cbor.int(sk.emit(x, 1, &scratch, 0))) catch fail("oom");
        m.put("events", cbor.int(sk.events(x, 1, &scratch, 0))) catch fail("oom");
        const b = cbor.encode(a, wrap(a, "event", cbor.string("next/ping"))) catch fail("encode");
        m.put("state", cbor.int(sk.state(b.ptr, @intCast(b.len), &scratch, 0))) catch fail("oom");
        return answer(a, m.value());
    }
    if (eql(u8, class, "ask") and std.mem.startsWith(u8, path, "/asktyped")) {
        const o = req.get("body") orelse fail("asktyped: no body");
        const ids = req.get("ids") orelse fail("asktyped: no ids");
        var e = cbor.MapBuilder.init(a);
        const subject_form = std.mem.endsWith(u8, path, "-subject");
        e.put("form", if (subject_form) cbor.string("subject") else o.get("form") orelse fail("asktyped: no form")) catch fail("oom");
        e.put("beef", ids.array[0]) catch fail("oom");
        e.put("txid", o.get("txid") orelse fail("asktyped: no txid")) catch fail("oom");
        if (subject_form) {
            e.put("subject", ids.array[ids.array.len - 1]) catch fail("oom");
        } else if (o.get("subject")) |x| e.put("subject", x) catch fail("oom");
        if (o.get("vout")) |x| e.put("vout", x) catch fail("oom");
        var m = cbor.MapBuilder.init(a);
        m.put("method", cbor.string("POST")) catch fail("oom");
        m.put("path", cbor.string(if (std.mem.endsWith(u8, path, "-rejected")) "/submitrejected" else "/submit")) catch fail("oom");
        m.put("query", cbor.string("")) catch fail("oom");
        m.put("headers", .{ .map = &.{} }) catch fail("oom");
        m.put("body", e.value()) catch fail("oom");
        const t = askOne(a, m.value()) orelse return answer(a, wrap(a, "error", cbor.string(a.dupe(u8, lastError()) catch fail("oom"))));
        return waitOn(a, "", &.{t}, "all");
    }
    if (eql(u8, class, "ask")) {
        const q = cbor.decode(a, body orelse fail("ask: no body")) catch fail("ask: the body is not dag-cbor");
        const rs = q.get("requests") orelse fail("ask: no requests");
        if (rs != .array) fail("ask: requests is not a list");
        const ts = a.alloc([]const u8, rs.array.len) catch fail("oom");
        for (rs.array, ts) |r, *t| {
            t.* = (if (std.mem.endsWith(u8, path, "-incall")) callRef(a, "next.askin", wrap(a, "request", r)) else askOne(a, r)) orelse
                return answer(a, wrap(a, "error", cbor.string(a.dupe(u8, lastError()) catch fail("oom"))));
        }
        if (std.mem.endsWith(u8, path, "-fail")) fail("ask: failing after its requests");
        if (std.mem.endsWith(u8, path, "-nowait")) {
            const vs = a.alloc(Value, ts.len) catch fail("oom");
            for (ts, vs) |t, *v| v.* = cbor.cidv(t);
            return answer(a, wrap(a, "threads", .{ .array = vs }));
        }
        return waitOn(a, "", ts, "all");
    }
    if (eql(u8, class, "callref")) {
        const ref = body orelse fail("callref: no body");
        const out = callRef(a, ref, .null) orelse return answer(a, wrap(a, "error", cbor.string(lastError())));
        return answer(a, wrap(a, "out", .{ .bytes = out }));
    }
    fail("no such class");
}

/// Runtime stage B: files by path, the body dag-cbor {path, data?} (the class `files`).
fn files(a: std.mem.Allocator, path: []const u8, body: ?[]const u8) u8 {
    const q = cbor.decode(a, body orelse fail("files: no body")) catch fail("files: not dag-cbor");
    const p = Value.str(q.get("path")) orelse fail("files: no path");
    const data = Value.bytesOf(q.get("data")) orelse "";
    const err = struct {
        fn f(al: std.mem.Allocator) u8 {
            return answer(al, wrap(al, "error", cbor.string(al.dupe(u8, lastError()) catch fail("oom"))));
        }
    }.f;
    // By the request path's end, so another app's route (/<app>/files-read) runs the same.
    const op = path[(std.mem.lastIndexOfScalar(u8, path, '/') orelse 0)..];
    if (eql(u8, op, "/files-write") or eql(u8, op, "/files-writefail")) {
        if (sk.write(p.ptr, @intCast(p.len), data.ptr, @intCast(data.len)) < 0) return err(a);
        if (eql(u8, op, "/files-writefail")) fail("after the write");
        var m = cbor.MapBuilder.init(a);
        m.put("back", if (readFile(a, p)) |b| Value{ .bytes = b } else .null) catch fail("oom");
        const c = callRef(a, "next.readfile", wrap(a, "path", cbor.string(p))) orelse fail("call readfile");
        m.put("callee", cbor.decode(a, c) catch fail("readfile: not dag-cbor")) catch fail("oom");
        return answer(a, m.value());
    }
    if (eql(u8, op, "/files-callwrite")) {
        var arg = cbor.MapBuilder.init(a);
        arg.put("path", cbor.string(p)) catch fail("oom");
        arg.put("data", .{ .bytes = data }) catch fail("oom");
        _ = callRef(a, "next.writefile", arg.value()) orelse return err(a);
        return answer(a, wrap(a, "back", if (readFile(a, p)) |b| Value{ .bytes = b } else .null));
    }
    if (eql(u8, op, "/files-read")) {
        const n = sk.read(p.ptr, @intCast(p.len), &scratch, 0);
        if (n < 0) return err(a);
        return answer(a, wrap(a, "data", .{ .bytes = result(a, n, "read") }));
    }
    if (eql(u8, op, "/files-list")) {
        const n = sk.list(p.ptr, @intCast(p.len), &scratch, 0);
        if (n < 0) return err(a);
        return answer(a, wrap(a, "entries", cbor.decode(a, result(a, n, "list")) catch fail("list: not dag-cbor")));
    }
    if (eql(u8, op, "/files-remove")) {
        if (sk.remove(p.ptr, @intCast(p.len)) < 0) return err(a);
        return answer(a, wrap(a, "removed", .{ .bool = true }));
    }
    fail("files: no such path");
}

/// {POST /proven, body "x"}: a request's payload.
fn provenPayload(a: std.mem.Allocator) Value {
    var m = cbor.MapBuilder.init(a);
    m.put("method", cbor.string("POST")) catch fail("oom");
    m.put("path", cbor.string("/proven")) catch fail("oom");
    m.put("query", cbor.string("")) catch fail("oom");
    m.put("headers", .{ .map = &.{} }) catch fail("oom");
    m.put("body", .{ .bytes = "x" }) catch fail("oom");
    return m.value();
}

/// request(<the payload `p`>): the request's thread; null: refused (lastError says why).
fn askOne(a: std.mem.Allocator, p: Value) ?[]u8 {
    const b = cbor.encode(a, p) catch fail("encode");
    const n = sk.request(b.ptr, @intCast(b.len), &scratch, 0);
    if (n < 0) return null;
    return result(a, n, "request");
}

/// sign(<the request's body>) — path …-incall: through an in-VM call of `signin` — the signing
/// thread; null: refused (lastError says why).
fn signFrame(a: std.mem.Allocator, path: []const u8, frame: []const u8) ?[]u8 {
    if (std.mem.endsWith(u8, path, "-incall")) return callRef(a, "next.signin", wrap(a, "frame", .{ .bytes = frame }));
    const n = sk.sign(frame.ptr, @intCast(frame.len), &scratch, 0);
    if (n < 0) return null;
    return result(a, n, "sign");
}

fn call(a: std.mem.Allocator, in: Value) u8 {
    const func = Value.str(in.get("fn")) orelse fail("no fn");
    const arg = cbor.decode(a, Value.bytesOf(in.get("arg")) orelse "") catch Value.null;
    if (eql(u8, func, "pass")) {
        write(a, wrap(a, "pass", .null));
    } else if (eql(u8, func, "passa")) {
        write(a, wrap(a, "pass", cbor.string("a")));
    } else if (eql(u8, func, "passb")) {
        write(a, wrap(a, "pass", cbor.string("b")));
    } else if (eql(u8, func, "rowpass")) {
        write(a, wrap(a, "pass", arg.get("row") orelse .null));
    } else if (eql(u8, func, "reject")) {
        // A check states nothing (the kernel refuses `state` there); the refusal follows.
        const b = cbor.encode(a, wrap(a, "event", cbor.string("next/rejected-check"))) catch fail("encode");
        _ = sk.state(b.ptr, @intCast(b.len), &scratch, 0);
        var r = cbor.MapBuilder.init(a);
        r.put("status", cbor.int(418)) catch fail("oom");
        r.put("code", cbor.string("ERR_NO")) catch fail("oom");
        r.put("reason", cbor.string("no")) catch fail("oom");
        write(a, refused(a, r.value()));
    } else if (eql(u8, func, "beef")) {
        const b = cbor.encode(a, wrap(a, "beef", arg.get("body") orelse fail("beef: no body"))) catch fail("encode");
        const n = sk.submit(b.ptr, @intCast(b.len), &scratch, 0);
        if (n < 0) {
            var r = cbor.MapBuilder.init(a);
            r.put("status", cbor.int(500)) catch fail("oom");
            r.put("code", cbor.string("ERR_CHECK")) catch fail("oom");
            r.put("reason", cbor.string(a.dupe(u8, lastError()) catch fail("oom"))) catch fail("oom");
            write(a, refused(a, r.value()));
        } else {
            const v = cbor.decode(a, result(a, n, "submit")) catch fail("submit: not dag-cbor");
            if (v.get("refused")) |x| write(a, refused(a, x)) else write(a, wrap(a, "pass", v.get("pass") orelse fail("submit: no pass")));
        }
    } else if (eql(u8, func, "answers")) {
        write(a, ownAnswer(a, 200, "application/json", .{ "x-check", "1" }, "{\"outputs\":[]}"));
    } else if (eql(u8, func, "answersno")) {
        write(a, ownAnswer(a, 402, "text/plain", null, "pay first"));
    } else if (eql(u8, func, "untilspent")) {
        if (readFile(a, "next/spent/v") != null) write(a, wrap(a, "pass", .null)) else write(a, ownAnswer(a, 200, "text/plain", null, "not yet"));
    } else if (eql(u8, func, "badanswer")) {
        write(a, wrap(a, "response", wrap(a, "body", .{ .bytes = "no status" })));
    } else if (eql(u8, func, "oldrefuse")) {
        var r = cbor.MapBuilder.init(a);
        r.put("status", cbor.int(418)) catch fail("oom");
        r.put("reason", cbor.string("the old key")) catch fail("oom");
        write(a, wrap(a, "refuse", r.value()));
    } else if (eql(u8, func, "unspent")) {
        if (readFile(a, "next/spent/v") != null) {
            var r = cbor.MapBuilder.init(a);
            r.put("status", cbor.int(409)) catch fail("oom");
            r.put("code", cbor.string("ERR_SPENT")) catch fail("oom");
            r.put("reason", cbor.string("already spent")) catch fail("oom");
            write(a, refused(a, r.value()));
        } else write(a, wrap(a, "pass", .null));
    } else if (eql(u8, func, "srcevents")) {
        const seen = eventsWith(a, frameOf(arg));
        if (in.get("check") != null) {
            write(a, refuse(a, "ERR_SEEN", seenText(a, seen)));
        } else {
            var m = cbor.MapBuilder.init(a);
            m.put("status", cbor.int(200)) catch fail("oom");
            m.put("body", .{ .bytes = cbor.encode(a, seenValue(a, seen)) catch fail("encode") }) catch fail("oom");
            write(a, m.value());
        }
    } else if (eql(u8, func, "signin")) {
        const frame = Value.bytesOf(arg.get("frame")) orelse Value.bytesOf(arg.get("body")) orelse "";
        const n = sk.sign(frame.ptr, @intCast(frame.len), &scratch, 0);
        if (n >= 0) {
            std.Io.File.stdout().writeStreamingAll(io(), result(a, n, "sign")) catch {};
            return 0;
        }
        const why = a.dupe(u8, lastError()) catch fail("oom");
        if (in.get("check") != null) {
            write(a, refuse(a, "ERR_SIGN", why));
        } else {
            var m = cbor.MapBuilder.init(a);
            m.put("status", cbor.int(200)) catch fail("oom");
            m.put("body", .{ .bytes = cbor.encode(a, wrap(a, "error", cbor.string(why))) catch fail("encode") }) catch fail("oom");
            write(a, m.value());
        }
    } else if (eql(u8, func, "askin")) {
        const p = arg.get("request") orelse provenPayload(a);
        if (askOne(a, p)) |t| {
            std.Io.File.stdout().writeStreamingAll(io(), t) catch {};
            return 0;
        }
        const why = a.dupe(u8, lastError()) catch fail("oom");
        if (in.get("door") != null) {
            var r = cbor.MapBuilder.init(a);
            r.put("status", cbor.int(418)) catch fail("oom");
            r.put("code", cbor.string("ERR_ASK")) catch fail("oom");
            r.put("reason", cbor.string(why)) catch fail("oom");
            write(a, wrap(a, "refuse", r.value()));
        } else if (in.get("check") != null) {
            write(a, refuse(a, "ERR_ASK", why));
        } else {
            var m = cbor.MapBuilder.init(a);
            m.put("status", cbor.int(200)) catch fail("oom");
            m.put("body", .{ .bytes = cbor.encode(a, wrap(a, "error", cbor.string(why))) catch fail("encode") }) catch fail("oom");
            write(a, m.value());
        }
    } else if (eql(u8, func, "srvin")) {
        if (srvOf(a, arg) >= 0) {
            std.Io.File.stdout().writeStreamingAll(io(), "stated") catch {};
            return 0;
        }
        const why = a.dupe(u8, lastError()) catch fail("oom");
        if (in.get("check") != null) {
            write(a, refuse(a, "ERR_SRV", why));
        } else {
            var m = cbor.MapBuilder.init(a);
            m.put("status", cbor.int(200)) catch fail("oom");
            m.put("body", .{ .bytes = cbor.encode(a, wrap(a, "error", cbor.string(why))) catch fail("encode") }) catch fail("oom");
            write(a, m.value());
        }
    } else if (eql(u8, func, "readfile")) {
        const p = Value.str(arg.get("path")) orelse fail("readfile: no path");
        const n = sk.read(p.ptr, @intCast(p.len), &scratch, 0);
        write(a, if (n < 0) wrap(a, "error", cbor.string(lastError())) else wrap(a, "data", .{ .bytes = result(a, n, "read") }));
    } else if (eql(u8, func, "writefile")) {
        const p = Value.str(arg.get("path")) orelse fail("writefile: no path");
        const d = Value.bytesOf(arg.get("data")) orelse "";
        if (sk.write(p.ptr, @intCast(p.len), d.ptr, @intCast(d.len)) < 0) fail("writefile");
        std.Io.File.stdout().writeStreamingAll(io(), "wrote") catch {};
    } else if (eql(u8, func, "fakepass")) {
        write(a, wrap(a, "pass", wrap(a, "principal", .{ .bytes = &([_]u8{2} ++ [_]u8{7} ** 32) })));
    } else if (eql(u8, func, "read")) {
        var m = cbor.MapBuilder.init(a);
        m.put("status", cbor.int(200)) catch fail("oom");
        m.put("body", .{ .bytes = cbor.encode(a, wrap(a, "read", arg.get("path") orelse .null)) catch fail("encode") }) catch fail("oom");
        write(a, m.value());
    } else fail("no such fn");
    return 0;
}

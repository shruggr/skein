// The scheduler (docs/VM.md is the design record; skein next, SPEC.md sections 1-5). An instance is
// its settled steps, a store, a route table with roles, and programs. One call is one arrival and at
// most one step, in one write (kernel-app stage 4). An arrival is admitted in one of two ways — its
// SENDER is proven (a signed request) or its CONTENT is proven (the row's checks) — through two
// kernel calls:
//
//   CHECK(arrival)  reads only (any number at once, each over a committed view of the state): the
//                   request's signature verified if it has one (door.zig), its row matched
//                   (dispatch.zig: by path; an event by name), the row's role gated (grants.zig),
//                   the row's checks run in order (programs' functions as deterministic calls).
//                   A refusal is sent back and NOTHING is stored; a read row's handler answers as
//                   a read-only call; a request whose thread is there already (the same request:
//                   kernel-app stage 1) answers {thread}, before any check runs; otherwise a READY
//                   package {row, principal?, scheme?, request, blocks} — the blocks the checks
//                   named carried in it, not written.
//   COMMIT(ready)   on a writer of the instance: ONE WRITE — the blocks, the stored request record,
//                   its door (a block), the transaction it names, and the ADMITTING STEP (of the
//                   thread it opens — every admission opens one, but an answer to a waiting thread,
//                   which is that thread's next step), saved ALONE (design 2c: nothing of the
//                   handler runs before it). Its conditions (design 2b-2) are what the check read,
//                   the instance's own keys exactly as another source's or the chain's (the host
//                   notes them and the store's commit reads them again); one lost is `again`
//                   (kind `store`): nothing written, the host checks the arrival again and commits
//                   again. The admitting step leaves its thread due: its next step is the host's
//                   due call for it, at that call's time.
//
// The chain (kernel-app section 6): part of the host interface, never an app in an instance. The
// kernel hands a BEEF to the chain through ONE host function, `chain.check` (chainSubmit): the chain
// (the SDK's chain module, run by the host) validates it, works out its whole half — the records it
// would write and the versions it read — keeps the half with the call and answers pass or refuse at
// once, writing and reserving nothing. The half rides the write of the step that carries the call (a
// route's `kernel.beef` check: the admitting step), its reads that write's conditions. That step
// states the instance's follow fact, `kernel/chain/tx/<txid hex>`: submitting is following. A
// rejection is the kernel operation `reject`, honoured only in the chain instance (handle `chain`),
// through the same host function. Every event row is a ping route: the host's word only wakes it; the
// kernel's own check reads the fact from its source.
//
// Design 2e and stage S2: every step is a fact — one per write, handed to the store, which settles
// it at the commit (Part B: {parent?, tick, thread, facts, ended, client?, kernel: <this kernel's
// part>}, stated under `kernel/step` and `kernel/thread/<its thread>` at (the next tick, 0): the
// clock) — and what it states besides (its `facts`: an app's facts, `kernel/await/<S>` for each thread it waits on; a commit step's
// `kernel/request/<route>`, `kernel/unique/<key>`, `kernel/taken/…`) at positions 1, 2, …, then the MARKERS of the threads it sets going (kernel-app
// stage 3: `kernel/thread/<it>` naming its opening, withMarkers). Every statement, alike, starts its
// subscriptions through the one path (`fireMarks`); a thread runs only by its own due call. A
// request's handler is its thread's next step after the admitting step: a
// kernel command's `kernel.<op>` (objects, head, route, grant, claim, reject: its answer the done
// value) or an app's class, whose done value is the answer. The instance's first step (firstStep,
// `kernel.genesis`: the image's thread) states the starting grants and the starting route table.
//
// The step model (skein next, stage A): a thread is a kernel-held object, its FIELDS plus the METHODS
// of its class. A step is one run of one method over the fields and ONE arrival — the request, a
// fact (`firing`), its launch value, or a continuation — and its output is its end: {fields, next:
// {done: <value>} | {wait: [<threads>], method}}. A wait names threads waited on together: the
// method runs once ALL of them are at rest ("all in": the ending step marks it, `waiterMarks`), with their outcomes in the wait's
// order. A step that fails lands nothing. Later work is `launch(class, value)` (a thread of a class
// of the launching program's app; the launcher does not wait), the wait, and `on(name, class)` (a
// class of the app started on each fact of that name). A step states
// facts: `emit`, a fact under the emitting app's name, and `srv(service, path, record)`, a service
// request the kernel states under its own name, `kernel/srv/<service>/<path>` (srvFact: no permission
// check, no answer, no thread). Both are listed in the step's record and land with its write; the
// kernel hands nothing to the host — the host's store indexes what a write saves (plan-host-events.md
// section 9). An app's step asks nothing outside. A subscription is the service request `sub`:
// `kernel/srv/sub/<source>/<fact>` {route}, each statement one subscription of its own (pingCheck).
// Key work (design 6; kernel-app stage 8, the wallet as host calls) is a launched thread:
// `sign(frame)` opens a signing thread whose one step `kernel.sign` asks the instance's wallet (the
// host's `wallet` call, mid-step) and ends done with the answer and the kernel's verdict on it (a
// signature or key it can verify against the instance's key), or failed (the wallet's error, an
// answer that is no result of the call, or one that does not verify).
//
// The kernel's tables: objects (the store); the heads (heads.zig: `kernel/head/<name>`), the grants
// (grants.zig, stage S4) and the route table (dispatch.zig, stage S5) are facts kernel steps state. No
// program import reaches a table or states a head, a grant or a route: a step's file write moves a
// head only in its write scope (an app's `<app>/…`, the kernel stating it for the app), and
// everything else is a request at a kernel row, taken by the kernel itself.
const std = @import("std");
const chainlib = @import("chain");
const cbor = @import("cbor");
const cidm = @import("cid");
const json = @import("json.zig");
const logm = @import("log.zig");
const chain_status = @import("chain_status.zig");
const bsvz = @import("bsvz");
const heads = @import("heads.zig");
const dispatch = @import("dispatch.zig");
const programs = @import("programs.zig");
const syscalls = @import("syscalls.zig");
const program = @import("program.zig");
const runner = @import("runner.zig");
const wasi = @import("wasi.zig");
const engine = @import("engine.zig");
const doorm = @import("door.zig");
const grants = @import("grants.zig");
const onm = @import("on.zig");
const bm = @import("boot_manifest.zig");
const storem = @import("store.zig");
const vfsm = @import("vfs.zig");
const treem = @import("tree.zig");
const Store = @import("store.zig").Store;
const Rejected = @import("store.zig").Rejected;
const brc100 = @import("brc100");
const fuel_compiler = @import("fuel_compiler");
const Value = cbor.Value;

/// Fuel per step when the instance's defaults (`kernel/defaults`) do not set `fuelPerStep` (issue #5):
/// 10^12 wasm instructions, generous until something hits it.
pub const FUEL_PER_STEP: u64 = 1_000_000_000_000;

/// The one limit on a step's fuel: the defaults' `fuelPerStep` (a decimal string, as every default
/// is), else FUEL_PER_STEP. `defaults`: the instance's `kernel/defaults` (Self.defaults).
pub fn fuelPerStep(defaults: ?Value) u64 {
    const d = defaults orelse return FUEL_PER_STEP;
    const v = Value.str(d.get("fuelPerStep")) orelse return FUEL_PER_STEP;
    const n = std.fmt.parseInt(u64, v, 10) catch return FUEL_PER_STEP;
    return if (n == 0 or n > engine.UNMETERED) FUEL_PER_STEP else n;
}

/// Fuel for a kernel `call` (#40), a check and a read, when the instance's defaults do not set
/// `callFuelLimit`: 10^10 wasm instructions.
pub const CALL_FUEL: u64 = 10_000_000_000;

/// The one limit on a call's fuel (a check's, a read's): the defaults' `callFuelLimit`, else CALL_FUEL.
pub fn callFuelLimit(defaults: ?Value) u64 {
    const d = defaults orelse return CALL_FUEL;
    const v = Value.str(d.get("callFuelLimit")) orelse return CALL_FUEL;
    const n = std.fmt.parseInt(u64, v, 10) catch return CALL_FUEL;
    return if (n == 0 or n > engine.UNMETERED) CALL_FUEL else n;
}

/// How deep in-VM calls may nest.
const MAX_CALL_DEPTH = 8;

/// The kernel's BEEF check (kernel-app section 6): `kernel.beef`, a request whose whole body is a BEEF,
/// handed to the chain (chainSubmit). A rejection is the kernel operation `reject`
/// (plan-chain-instance.md section 11: rejectHere, rejectCheck).
pub const BEEF_CHECK = "kernel.beef";
/// What `kernel.beef` refuses before the chain is asked: a package that is not a request, a body
/// that is not a BEEF (the request's shape is the kernel's to check).
pub const NOT_A_REQUEST = "not a request: kernel.beef takes a request whose whole body is a BEEF";
pub const NOT_A_BEEF_BODY = "the body is not a BEEF (kernel.beef takes a request whose whole body is a BEEF)";
/// A call's result (its stdout) may be this big: a listing, a page of the log.
const CALL_OUTPUT_LIMIT = 64 << 20;

/// Design 6: the key operations a signing thread does (BRC-100 call codes): getPublicKey (a
/// derived key), encrypt, decrypt, createHmac, createSignature. verifyHmac (14) and verifySignature
/// (16) would ask the wallet for a verdict: not served (a program's verdicts are its own: bsvz's
/// ProtoWallet verifies, through the SDK's signer).
const sign_calls = [_]brc100.Op{ .get_public_key, .encrypt, .decrypt, .create_hmac, .create_signature };

/// The verdicts a signing step reaches on the wallet's answer (signVerdict): `verified` — the
/// kernel checked the answer against the instance's key (a signature or a key under counterparty
/// anyone); `failed` — it checked it and it is not the instance's; `host` — an answer it cannot
/// check (the derivation needs the private key), recorded as the host's wallet's answer.
const SignVerdict = enum { verified, failed, host };

pub const Version = @import("store.zig").Version;

/// The peers the runtime calls out to (all optional; a replay has none).
pub const Peers = struct {
    ctx: *anyopaque,
    /// A BRC-100 wire frame to the instance wallet → its result frame: at CHECK the brc104 scheme's
    /// one key lookup (the sender's derived key; the kernel verifies the signature itself), and a
    /// signing thread's one step (kernel.sign: a program's key work, design 6). During the signing
    /// step's call the wallet may ask the kernel for the next draw of that step's stream (`draw`,
    /// `drawing`; wasm.zig `skein_draw`): encrypt's number (plan-ka-signer 3). An error here is the
    /// host's (it has no wallet for the instance): the call fails, nothing is written.
    wallet: ?*const fn (ctx: *anyopaque, a: std.mem.Allocator, frame: []const u8) anyerror![]u8 = null,
    say: ?*const fn (ctx: *anyopaque, line: []const u8) void = null,
    /// 0.9.1: a monotonic clock (ns), read around a step only for the duration on its log line —
    /// never into a step record, a record, an event, the in-step clock or anything a replay reads.
    now_ns: ?*const fn (ctx: *anyopaque) u64 = null,
    /// The chain's one host function, `chain.check` (kernel-app section 6; chainSubmit): a dag-cbor
    /// request → the host's answer, or its failure text. Absent: this host has no chain.
    chain_check: ?*const fn (ctx: *anyopaque, a: std.mem.Allocator, req: []const u8) anyerror!PeerAnswer = null,
    /// plan-ka-chain 8 (M-15): the step running made chain calls (`submit`) and ends failed — the
    /// host drops what they would record (the frame's chain half): a failed step lands nothing,
    /// in the chain area too. Absent: this host has no chain.
    chain_drop: ?*const fn (ctx: *anyopaque) anyerror!void = null,
};

/// A peer's answer: the dag-cbor bytes, or the text it failed with.
pub const PeerAnswer = union(enum) { answer: []const u8, failed: []const u8 };

/// A log entry the processing of which drives a step.
/// What a thread carries step to step (kernel-app stage 4), each a link its steps' kernel parts hold
/// from the admitting step on: a request thread's stored request record (`request`) and the door
/// it was admitted by (`door`, its own block; `door_value` that block read). A launched or
/// subscriber thread carries neither.
const Carried = struct {
    request: ?[]const u8 = null,
    door: ?[]const u8 = null,
    door_value: Value = .null,
};

/// What a request's handler answered (SPEC 5: the handler contract's answer, a kernel operation's
/// data): {status, type?, headers?, body}.
pub const Answer = struct {
    status: i128,
    type: ?[]const u8 = null,
    headers: ?Value = null,
    body: []const u8 = "",

    pub fn value(x: Answer, a: std.mem.Allocator) !Value {
        var m = cbor.MapBuilder.init(a);
        try m.put("status", cbor.int(x.status));
        try m.put("type", cbor.optStr(x.type));
        try m.put("headers", x.headers);
        try m.put("body", .{ .bytes = x.body });
        return m.value();
    }

    /// A read's stdout: dag-cbor {status, type?, headers?, body: bytes | text}.
    pub fn of(a: std.mem.Allocator, stdout: []const u8) ?Answer {
        return ofValue(cbor.decode(a, stdout) catch return null);
    }

    /// A value as an answer (a request thread's done value): {status, type?, headers?, body: bytes |
    /// text}; null when it is not one.
    pub fn ofValue(v: Value) ?Answer {
        if (v != .map) return null;
        const status = Value.intOf(v.get("status")) orelse return null;
        const body: []const u8 = if (v.get("body")) |b| (Value.bytesOf(b) orelse Value.str(b) orelse "") else "";
        const hs = v.get("headers");
        return .{ .status = status, .type = Value.str(v.get("type")), .headers = if (hs != null and hs.? == .map) hs else null, .body = body };
    }
};

/// A refusal (CHECK's or COMMIT's): nothing was stored or logged. `principal`: who the signature
/// said it was from, if it got that far; `fuel`: what the checks spent (the host's ledger).
pub const Refusal = struct {
    status: i128,
    code: ?[]const u8 = null,
    reason: []const u8,
    principal: ?[]const u8 = null,
    fuel: u64 = 0,

    pub fn value(x: Refusal, a: std.mem.Allocator) !Value {
        var m = cbor.MapBuilder.init(a);
        try m.put("status", cbor.int(x.status));
        try m.put("code", cbor.optStr(x.code));
        try m.put("reason", cbor.string(x.reason));
        if (x.principal) |p| try m.put("principal", .{ .bytes = p });
        try m.put("fuel", cbor.int(x.fuel));
        return m.value();
    }
};

fn refusal(status: i128, code: ?[]const u8, reason: []const u8) Refusal {
    return .{ .status = status, .code = code, .reason = reason };
}

pub const Runtime = struct {
    gpa: std.mem.Allocator,
    store: Store,
    runner: *runner.Runner,
    peers: Peers,

    life: std.heap.ArenaAllocator,
    stopped: bool = false,
    /// WP-K2: a write that failed (the store failed, or a step's kernel failure): its error. The
    /// write is rolled back (nothing of it written); from then on this runtime writes nothing more —
    /// COMMIT, `due` and `append` answer it until the kernel is closed.
    failed: ?anyerror = null,
    /// The step running made a chain call (`submit`, its in-VM callees' included): its frame holds a
    /// chain half on the host (plan-ka-chain 8), dropped if the step ends failed (step).
    chain_called: bool = false,
    /// The random stream of the step whose wallet call is in progress (plan-ka-signer 3): set by the
    /// signing step around its one wallet call, null at any other time. During that call the host's
    /// wallet may ask the kernel for the next draw of it (`draw`; wasm.zig `skein_draw`) — the one
    /// question that goes from the host to the kernel (KA §4).
    drawing: ?*syscalls.Entropy = null,

    pub fn init(gpa: std.mem.Allocator, s: Store, r: *runner.Runner, peers: Peers) !*Runtime {
        const rt = try gpa.create(Runtime);
        rt.* = .{
            .gpa = gpa,
            .store = s,
            .runner = r,
            .peers = peers,
            .life = std.heap.ArenaAllocator.init(gpa),
        };
        return rt;
    }

    /// The next draw of the stream of the wallet call in progress (`drawing`), for the host's wallet
    /// (encrypt's number, KA §4): error.NotDrawing outside such a call.
    pub fn draw(rt: *Runtime, out: []u8) error{NotDrawing}!void {
        const e = rt.drawing orelse return error.NotDrawing;
        e.fill(out);
    }

    fn say(rt: *Runtime, comptime f: []const u8, args: anytype) void {
        const s = rt.peers.say orelse return;
        var buf = std.array_list.Managed(u8).init(rt.gpa);
        defer buf.deinit();
        buf.print(f, args) catch return;
        s(rt.peers.ctx, buf.items);
    }

    // ------------------------------------------------------------ small helpers

    fn short(a: std.mem.Allocator, c: []const u8) []const u8 {
        const s = cidm.format(a, c) catch return "?";
        return s[s.len -| 8..];
    }
    fn fmtCid(a: std.mem.Allocator, c: []const u8) []const u8 {
        return cidm.format(a, c) catch "?";
    }

    /// A thread's newest step (its newest place-0 row under `kernel/thread/<it>`): the settled
    /// step's CID (Part B: what "the step before" names), the kernel's part it links (`rec`: its
    /// in, vars, request, method, end, …) and the settled step itself; null: it has none.
    pub const Step = struct { cid: []const u8, rec: Value, settled: Value };

    pub fn lastStepIn(a: std.mem.Allocator, store: Store, thread: []const u8) !?Step {
        const r = (try newestStepRow(a, store, thread)) orelse return null;
        const p = try logm.stepParts(a, store, r.record);
        return .{ .cid = r.record, .rec = p.kernel, .settled = p.settled };
    }

    /// The thread's own newest step: its newest `kernel/thread/<it>` row at place 0. A row at a
    /// place > 0 is another step's statement naming the thread (it made the thread due), never the
    /// thread's own step. Null: the thread has no step.
    pub fn newestStepRow(a: std.mem.Allocator, store: Store, thread: []const u8) !?storem.EventRow {
        const name = try logm.threadFactName(a, thread);
        const latest = try store.events(a, .{ .name = name, .latest = true });
        if (latest.len == 0) return null;
        if (latest[latest.len - 1].version.i == 0) return latest[latest.len - 1];
        const rows = try store.events(a, .{ .name = name });
        var k = rows.len;
        while (k > 0) {
            k -= 1;
            if (rows[k].version.i == 0) return rows[k];
        }
        return null;
    }

    fn lastStepOf(rt: *Runtime, a: std.mem.Allocator, thread: []const u8) !?Step {
        return lastStepIn(a, rt.store, thread);
    }

    /// The record the latest statement of `name` links (its content's CID), or null: none.
    fn latestFact(a: std.mem.Allocator, store: Store, name: []const u8) !?[]const u8 {
        const rows = try store.events(a, .{ .name = name, .latest = true });
        if (rows.len == 0) return null;
        return rows[rows.len - 1].record;
    }

    /// How a step ended (its `end`, told apart by shape only): done, failed, waiting for threads
    /// (`continue` naming some), continue now (`continue` naming none).
    pub const EndKind = enum { done, failed, wait, now, bad };

    pub fn endKind(rec: Value) EndKind {
        const end = rec.get("end") orelse return .bad;
        if (end.get("done") != null) return .done;
        if (end.get("failed") != null) return .failed;
        const c = end.get("continue") orelse return .bad;
        const w = c.get("wait") orelse return .bad;
        if (w != .array) return .bad;
        return if (w.array.len > 0) .wait else .now;
    }

    /// The method a continuing end names (`continue.method`), or null.
    fn endMethod(rec: Value) ?[]const u8 {
        return Value.str(((rec.get("end") orelse return null).get("continue") orelse return null).get("method"));
    }

    /// The threads a waiting end names (`continue.wait`).
    fn waitOf(rec: Value) ?Value {
        return ((rec.get("end") orelse return null).get("continue") orelse return null).get("wait");
    }

    /// An end's `done` value or `failed` record, read by its link.
    fn endValue(rt: *Runtime, a: std.mem.Allocator, rec: Value, which: []const u8) !Value {
        const c = Value.cidOf((rec.get("end") orelse return .null).get(which)) orelse return .null;
        return rt.getOrNotFound(a, c);
    }

    /// store.get: the record, or NotFound ("not found: <cid>").
    fn getOrNotFound(rt: *Runtime, a: std.mem.Allocator, c: []const u8) !Value {
        const b = (try rt.store.bytes(a, c)) orelse return rt.failf(a, "not found: {s}", .{fmtCid(a, c)});
        return cbor.decode(a, b) catch rt.failf(a, "CBOR decode error", .{});
    }

    fn cidIn(list: ?Value, c: []const u8) bool {
        const l = list orelse return false;
        if (l != .array) return false;
        for (l.array) |x| if (x == .cid and std.mem.eql(u8, x.cid, c)) return true;
        return false;
    }

    // ------------------------------------------------------------ lifecycle

    /// The instance's self (kernel-app stage 4): the facts its first step states from the image
    /// record — `kernel/identity`, `kernel/handle`, `kernel/defaults` (log.zig) — read where the
    /// genesis record was. Nothing restates them: a read of them holds nothing another step moves.
    pub const Self = struct {
        /// The identity key (33 bytes).
        identity: []const u8,
        handle: []const u8,
        /// The image's `defaults` map; null: it had none.
        defaults: ?Value = null,
    };

    /// The instance's self from its facts (`pending`: a step's own statements first), or null: no
    /// first step yet (no `kernel/identity`).
    pub fn selfOf(a: std.mem.Allocator, store: Store, pending: ?program.Pending) !?Self {
        const id = (try newestContent(a, store, logm.IDENTITY_FACT, pending)) orelse return null;
        const h = (try newestContent(a, store, logm.HANDLE_FACT, pending)) orelse return error.BadSelf;
        return .{
            .identity = Value.bytesOf(id.get("key")) orelse return error.BadSelf,
            .handle = Value.str(h.get("handle")) orelse return error.BadSelf,
            .defaults = try newestContent(a, store, logm.DEFAULTS_FACT, pending),
        };
    }

    /// The newest content stated under `name` (`pending` first), or null: none.
    fn newestContent(a: std.mem.Allocator, store: Store, name: []const u8, pending: ?program.Pending) !?Value {
        const rows = try program.eventsRows(a, store, .{ .name = name, .latest = true }, pending);
        if (rows.len == 0) return null;
        return (try store.get(a, rows[rows.len - 1].record)) orelse error.NotFound;
    }

    /// The image's thread, the instance's first: its opening ({kind: "thread", arrival: {image:
    /// <the image record>}}; firstStep puts it).
    fn imageOpening(a: std.mem.Allocator, store: Store, gc: []const u8) !Value {
        var arr = cbor.MapBuilder.init(a);
        try arr.put("image", cbor.cidv(gc));
        return openingFor(a, store, null, arr.value());
    }

    pub fn stop(rt: *Runtime) void {
        rt.stopped = true;
    }

    /// Free the runtime (the host closes an instance). Stopped first.
    pub fn deinit(rt: *Runtime) void {
        rt.stop();
        rt.life.deinit();
        rt.gpa.destroy(rt);
        // WP-K1: no slice into this runtime's freed memory survives it (a kernel opened again).
        last_error = "";
    }

    // ------------------------------------------------------------ CHECK (SPEC 4)

    pub const CheckOut = union(enum) {
        /// Nothing stored or logged: the host sends this back.
        refused: Refusal,
        /// The READY package (dag-cbor), for COMMIT.
        ready: Value,
        /// A read row's answer (nothing written), and the fuel its call spent.
        read: struct { answer: Answer, fuel: u64, principal: ?[]const u8 = null },
        /// A malformed arrival (the host's bug).
        invalid: []const u8,
        /// Kernel-app stage 1: the request's thread exists already — the same request (the same
        /// record as received, to the same handler) is one thread, handled once. Nothing written,
        /// no check run; the host follows that thread for its answer.
        thread: []const u8,
    };

    /// CHECK over the runtime's own state.
    pub fn check(rt: *Runtime, a: std.mem.Allocator, arrival: Value) !CheckOut {
        return rt.checkIn(a, rt.store, try selfOf(a, rt.store, null), arrival);
    }

    /// The package as the checks hand it on: the record (kind "request"), who it is from, what they
    /// stored (CID → bytes; null bytes: a block the store held already), what ran, the fuel.
    const Pkg = struct {
        record: Value,
        principal: ?[]const u8 = null,
        /// The scheme the request's signature was verified under (with `principal`).
        scheme: ?[]const u8 = null,
        /// An event's name (the route): its firing's.
        name: ?[]const u8 = null,
        /// What each check of the row passed on, in row order (a kernel check's: null): the
        /// handler's `passed`.
        passed: std.ArrayListUnmanaged(Value) = .empty,
        /// A request's base (K2-3): the bytes of the signed path before the route.
        base: usize = 0,
        ran: std.array_list.Managed(Value),
        blocks: std.StringArrayHashMapUnmanaged(?[]const u8) = .empty,
        fuel: u64 = 0,
        /// What `kernel.beef` proved — the BEEF's pointer record (in `blocks`, with the transactions
        /// and nodes it was taken apart into), its subject's txid, and the subject's status after the
        /// chain's half (its version and word). Only the kernel's check sets it.
        tx: ?Tx = null,
        /// The chain slice: what a ping read (only the kernel's own ping check sets it).
        read: ?Read = null,
        /// Every fact row a check read from another source (plan-chain-module 5.3.5 `door.relied`,
        /// Q-D): what the decision stood on.
        relied: std.ArrayListUnmanaged(Read) = .empty,
        /// What an app check's `submit`s passed (plan-ka-chain 8, READY.follow): the admitting step
        /// follows each (followStatement), as it does what kernel.beef proved (`tx`).
        follow: std.ArrayListUnmanaged(Follow) = .empty,
    };

    /// What a chain pass names of its subject (passTx): its txid (32 bytes, display order), the
    /// version of its `chain/tx/<txid>` and its word — the follow fact's first content.
    const Follow = struct { txid: []const u8, version: u64, status: []const u8 };

    /// {txid: bytes(32), version, status}: a pass as a step's `submit` is handed it, as READY.follow
    /// carries it, and as followStatement takes it.
    fn followValue(a: std.mem.Allocator, f: Follow) !Value {
        var m = cbor.MapBuilder.init(a);
        try m.put("txid", .{ .bytes = f.txid });
        try m.put("version", cbor.int(f.version));
        try m.put("status", cbor.string(f.status));
        return m.value();
    }

    /// The subject a chain pass names (`{txid: bytes(32) internal order, version, status, …}`), or
    /// null when the pass is not one.
    fn passTx(a: std.mem.Allocator, p: Value) !?Follow {
        const internal = Value.bytesOf(p.get("txid")) orelse return null;
        const version = Value.intOf(p.get("version")) orelse return null;
        const status = Value.str(p.get("status")) orelse return null;
        if (internal.len != 32 or version < 0 or status.len == 0) return null;
        const txid = try a.dupe(u8, internal);
        std.mem.reverse(u8, txid);
        return .{ .txid = txid, .version = @intCast(version), .status = status };
    }

    /// The transaction a COMMIT names (READY.tx, door.tx): its BEEF's pointer record CID (dag-cbor),
    /// its txid (32 bytes, display order: their hex is the txid as the chain's facts name it), and its
    /// status as the chain's pass gave it — the version of its `chain/tx/<txid>` fact and the word —
    /// the follow fact's first content (followStatement).
    const Tx = struct { beef: []const u8, txid: []const u8, version: u64, status: []const u8 };

    /// What a ping read (READY.read, door.read): the source, the fact's name, its version (opaque
    /// bytes, newer sorts after) and its record's CID.
    const Read = struct { source: []const u8, name: []const u8, version: []const u8, cid: []const u8 };

    fn readValue(a: std.mem.Allocator, r: Read) !Value {
        var m = cbor.MapBuilder.init(a);
        try m.put("source", cbor.string(r.source));
        try m.put("name", cbor.string(r.name));
        try m.put("version", .{ .bytes = r.version });
        try m.put("cid", cbor.cidv(r.cid));
        return m.value();
    }

    fn reliedValue(a: std.mem.Allocator, rs: []const Read) !Value {
        const out = try a.alloc(Value, rs.len);
        for (rs, out) |r, *o| o.* = try readValue(a, r);
        return .{ .array = out };
    }

    fn readOf(v: Value) ?Read {
        if (v != .map) return null;
        return .{
            .source = Value.str(v.get("source")) orelse return null,
            .name = Value.str(v.get("name")) orelse return null,
            .version = Value.bytesOf(v.get("version")) orelse return null,
            .cid = Value.cidOf(v.get("cid")) orelse return null,
        };
    }

    /// The chain slice (I-10): every event arrival is a ping — {source, fact}, nothing else: the
    /// source one path segment (a handle, or `chain`), the fact a name. Null: malformed.
    const Ping = struct { source: []const u8, fact: []const u8 };
    fn pingOf(rec: Value) ?Ping {
        if (rec != .map or rec.map.len != 2) return null;
        const src = Value.str(rec.get("source")) orelse return null;
        const fact = Value.str(rec.get("fact")) orelse return null;
        if (src.len == 0 or std.mem.indexOfScalar(u8, src, '/') != null or !dispatch.isBox(src)) return null;
        if (fact.len == 0 or !dispatch.isBox(fact)) return null;
        return .{ .source = src, .fact = fact };
    }

    const PingOut = union(enum) { ok: Read, refused: Refusal };

    /// The chain slice: the kernel's own check of a ping (I-11: before the app's checks; it cannot be
    /// skipped). The host's word only wakes the route; the kernel reads the rest itself:
    /// - the subscription: every statement in this instance under `kernel/srv/sub/<source>/<fact>`
    ///   (log.zig subFactName; each statement a subscription of its own, never "the latest replaces
    ///   the older"). Of those made by the app of the route's handler (`from`), the latest that names
    ///   `route` = the arrival's name is a live one (log.zig subOf) — else 403 ERR_NOT_SUBSCRIBED
    ///   (none, or that one ends the route);
    /// - the version it delivers, read from its source (`events` with `source`): the version AFTER the
    ///   one this route took last (its latest `kernel/taken/<source>/<fact>/<route>`), so every version is
    ///   taken by each route, in order, each its own entry (plan-chain-module 5.1 D73); with none
    ///   taken, the fact's latest (Q-E) — none, or no such source: 404 ERR_NO_FACT; no version after
    ///   the one taken: 409 ERR_NOT_NEWER.
    /// The package the app's checks and the handler get: {source, name, version, cid, record} (the
    /// record inline); the record's block is kept with the entry (READY.blocks, door.blocks).
    fn pingCheck(rt: *Runtime, a: std.mem.Allocator, store: Store, row: dispatch.Row, route: []const u8, p: Ping, pkg: *Pkg) !PingOut {
        _ = rt;
        const app = (dispatch.fnRef(row.handler orelse "") orelse return .{ .refused = refusal(500, "ERR_CHECK", "the event row names no handler of an app") }).app;
        const sub = try logm.subFactName(a, p.source, p.fact);
        var live: ?bool = null;
        for (try store.events(a, .{ .name = sub })) |r| {
            const s = logm.subOf((try store.get(a, r.record)) orelse return error.NotFound) orelse continue;
            if (std.mem.eql(u8, s.from, app) and std.mem.eql(u8, s.route, route)) live = !s.end;
        }
        const not = struct {
            fn f(al: std.mem.Allocator, comptime fmt: []const u8, args: anytype) !PingOut {
                return .{ .refused = refusal(403, "ERR_NOT_SUBSCRIBED", try std.fmt.allocPrint(al, fmt, args)) };
            }
        }.f;
        if (live == null) return not(a, "{s}: no subscription {s} of {s} names it", .{ route, sub, app });
        if (!live.?) return not(a, "{s}: the subscription {s} of {s} is ended", .{ route, sub, app });
        const taken = try takenVersion(a, store, p.source, p.fact, route);
        const rows = if (taken) |t|
            try store.sourceEvents(a, .{ .source = p.source, .name = p.fact, .after_version = t, .limit = 1 })
        else
            try store.sourceEvents(a, .{ .source = p.source, .name = p.fact, .latest = true });
        const got = rows orelse return .{ .refused = refusal(404, "ERR_NO_FACT", try std.fmt.allocPrint(a, "{s}: no source {s}", .{ route, p.source })) };
        if (got.len == 0) {
            if (taken != null) return .{ .refused = refusal(409, "ERR_NOT_NEWER", try std.fmt.allocPrint(a, "{s}: {s} {s}: no version after the one taken", .{ route, p.source, p.fact })) };
            return .{ .refused = refusal(404, "ERR_NO_FACT", try std.fmt.allocPrint(a, "{s}: {s} holds no fact {s}", .{ route, p.source, p.fact })) };
        }
        const f = got[got.len - 1];
        var m = cbor.MapBuilder.init(a);
        try m.put("source", cbor.string(p.source));
        try m.put("name", cbor.string(f.name));
        try m.put("version", .{ .bytes = f.version });
        try m.put("cid", cbor.cidv(f.cid));
        try m.put("record", cbor.decode(a, f.record) catch return error.BadSource);
        pkg.record = m.value();
        if (!cidm.hashMatches(f.cid, f.record)) return error.BadSource;
        try pkg.blocks.put(a, f.cid, f.record);
        return .{ .ok = .{ .source = p.source, .name = f.name, .version = f.version, .cid = f.cid } };
    }

    /// The version of `source`'s `fact` the route took last (LATEST(`kernel/taken/…`): the `read`
    /// block a ping's commit step linked), or null: none taken.
    fn takenVersion(a: std.mem.Allocator, store: Store, source: []const u8, fact: []const u8, route: []const u8) !?[]const u8 {
        const c = (try latestFact(a, store, try logm.takenFactName(a, source, fact, route))) orelse return null;
        const r = (try store.get(a, c)) orelse return error.NotFound;
        return Value.bytesOf(r.get("version")) orelse error.BadIndex;
    }

    /// The chain slice: an arrival names no `service`, `place` or `blocks` (WP-K4's service events are
    /// gone); one that does is the host's defect. Null: none named.
    fn retiredField(arrival: Value) ?[]const u8 {
        for ([_][]const u8{ "service", "place", "blocks" }) |k| if (arrival.get(k)) |x| if (x != .null)
            return switch (k[0]) {
                's' => "check: service: an arrival names none (the chain is the host's service; every event row is a ping route)",
                'p' => "check: place: an arrival names none (the chain is the host's service; every event row is a ping route)",
                else => "check: blocks: an arrival carries none (the chain is the host's service; every event row is a ping route)",
            };
        return null;
    }

    /// CHECK (SPEC 4): an arrival {request: <record>, time} | {event: <record>, name, time} |
    /// {answer: {from: "chain", name, body}, time} (the chain's status of a followed transaction,
    /// statusCheck).
    pub fn checkIn(rt: *Runtime, a: std.mem.Allocator, store: Store, self: ?Self, arrival: Value) !CheckOut {
        const g = self orelse return .{ .invalid = "check: no first step" };
        if (arrival != .map) return .{ .invalid = "check: want {request, time} or {event, name, time}" };
        if (logm.stampOf(arrival.get("time")) == null) return .{ .invalid = "check: the arrival's stamp, `time: [sec, nsec]`, the host's clock at arrival" };
        const at = logm.stampOf(arrival.get("time")).?.ms();
        if (retiredField(arrival)) |why| return .{ .invalid = why };
        if (arrival.get("answer")) |ans| {
            if (arrival.get("request") != null or arrival.get("event") != null) return .{ .invalid = "check: a request, an event or an answer, one of them" };
            return statusCheck(a, store, ans, arrival.get("time").?);
        }
        const rows = try dispatch.current(a, store, null);
        const identity_key = g.identity;
        if (arrival.get("request")) |received| {
            if (arrival.get("event") != null) return .{ .invalid = "check: a request or an event, not both" };
            if (!logm.isRequest(received)) return .{ .invalid = "check: a request record {kind: \"request\", payload: {method, path, query, headers, body}, signature?} (log.zig)" };
            // WP-K10: only the headers a request signs are kept, names lower-cased (log.zig
            // keptRequest; a `signed` record as it is): the door, the unique key, the read, the
            // checks, READY and the entry see the kept record only.
            const rec = switch (try logm.keptRequest(a, received)) {
                .ok => |r| r,
                .bad => |why| return .{ .invalid = why },
            };
            // K2-3: the host names where the route starts in the signed path (`base`, bytes); a base
            // outside the path or not on a `/` boundary is the host's defect.
            const signed_path = Value.str(rec.get("payload").?.get("path")).?;
            const base = switch (baseOf(arrival.get("base"), signed_path)) {
                .ok => |b| b,
                .bad => |why| return .{ .invalid = why },
            };
            const rc = try cbor.cidOfValue(a, rec);
            var principal: ?[]const u8 = null;
            var scheme: ?[]const u8 = null;
            if (logm.isSigned(rec)) {
                // WP-K12: a signed request admitted already — keyed on what its signature covers
                // (door.zig replayKey), so a re-encoded copy is the same request: refused (its `kernel/unique/<key>`).
                const uk = (try doorm.replayKey(a, rec)) orelse rc;
                if (try latestFact(a, store, try logm.uniqueFactName(a, uk))) |_| return .{ .refused = refusal(409, "ERR_REPLAYED", "this signed request is admitted already (a request signed once is admitted once)") };
                const w: ?doorm.Signer = if (rt.peers.wallet) |f| .{ .ctx = rt.peers.ctx, .call = f } else null;
                switch (try doorm.verify(a, w, identity_key, rec)) {
                    .refused => |x| return .{ .refused = .{ .status = x.status, .code = x.code, .reason = x.reason } },
                    .ok => |x| {
                        principal = x.principal;
                        scheme = x.scheme;
                    },
                }
            }
            const path = routeOf(signed_path, base).?;
            const row = dispatch.forPath(rows, path) orelse return .{ .refused = .{ .status = 404, .code = "ERR_NOT_FOUND", .reason = "no row for this path", .principal = principal } };
            switch (try grants.gate(a, store, row.role.?, principal)) {
                .pass => {},
                .no_principal => return .{ .refused = .{ .status = 401, .code = "ERR_UNAUTHORIZED", .reason = try std.fmt.allocPrint(a, "{s} names role {s}: the request names no proven sender (sign it)", .{ row.key, row.role.? }) } },
                .not_granted => return .{ .refused = .{ .status = 403, .code = "ERR_FORBIDDEN", .reason = try std.fmt.allocPrint(a, "{s} names role {s}, which the sender does not hold", .{ row.key, row.role.? }), .principal = principal } },
            }
            if (row.isRead()) return rt.readRow(a, store, g, row, rec, rc, principal, scheme, base, at);
            // Kernel-app stage 1: the same request is the same thread (requestThread), found before
            // any check runs — a copy fulfils the same item and is never judged again.
            {
                const t = try requestThread(a, store, rc, row);
                if (try lastStepIn(a, store, t)) |_| return .{ .thread = t };
            }
            // A kernel operation is checked before its entry (its row has no checks): refused here,
            // nothing written.
            if (row.op) |op| {
                if (std.mem.eql(u8, op, "reject")) {
                    if (try rt.rejectCheck(a, g, rec)) |x| return .{ .refused = .{ .status = x.status, .code = x.code, .reason = x.reason, .principal = principal } };
                } else if (try kernelOpProblem(a, store, op, rec.get("payload").?, principal, row)) |why|
                    return .{ .refused = .{ .status = 400, .code = "ERR_KERNEL_OP", .reason = why, .principal = principal } };
            }
            var pkg = Pkg{ .record = rec, .principal = principal, .scheme = scheme, .base = base, .ran = .init(a) };
            for (row.checks) |c| {
                if (try rt.runCheck(a, store, g, rows, c.string, row, &pkg, rc, at)) |no| {
                    var x = no;
                    x.fuel = pkg.fuel;
                    if (x.principal == null) x.principal = pkg.principal;
                    return .{ .refused = x };
                }
            }
            return .{ .ready = try readyValue(a, "request", arrival.get("time").?, rec, null, row, pkg, scheme) };
        }
        const rec = arrival.get("event") orelse return .{ .invalid = "check: want {request, time} or {event, name, time}" };
        // The chain slice (I-10): every event arrival is a ping: {name: <the route>, event: {source, fact}, time}.
        const ping = pingOf(rec) orelse return .{ .invalid = "check: an event arrival is a ping: {name: <the route>, event: {source: <a handle | \"chain\">, fact: <a name>}, time}" };
        const name = Value.str(arrival.get("name")) orelse return .{ .invalid = "check: an event names itself: {event, name, time}" };
        if (!dispatch.isBox(name)) return .{ .invalid = "check: an event's name is not empty and has no space or NUL" };
        const ec = try cbor.cidOfValue(a, rec);
        const row = dispatch.forName(rows, name) orelse return .{ .refused = refusal(404, "ERR_NOT_FOUND", try std.fmt.allocPrint(a, "no event row for {s}", .{name})) };
        var pkg = Pkg{ .record = rec, .name = name, .ran = .init(a) };
        const read = switch (try rt.pingCheck(a, store, row, name, ping, &pkg)) {
            .ok => |r| r,
            .refused => |x| {
                rt.say("check: a ping {s} refused: {s}", .{ name, x.reason });
                return .{ .refused = x };
            },
        };
        pkg.read = read;
        for (row.checks) |c| {
            if (try rt.runCheck(a, store, g, rows, c.string, row, &pkg, ec, at)) |no| {
                var x = no;
                x.fuel = pkg.fuel;
                rt.say("check: an event {s} refused by {s}: {s}", .{ name, c.string, x.reason });
                return .{ .refused = x };
            }
        }
        return .{ .ready = try readyValue(a, "event", arrival.get("time").?, rec, name, row, pkg, null) };
    }

    /// The READY package (SPEC 4): {kind: "ready", arrival, time, record, name?, row, principal?,
    /// scheme?, base? (K2-3, absent when 0), checks, passed (what each check passed on, in row order;
    /// a kernel check's null), request? | event? (the package as the checks
    /// handed it back, when they rewrote it), blocks: [{cid, bytes?}], tx? ({beef: <the BEEF's pointer
    /// record CID>, txid: bytes(32), version, status}, what kernel.beef proved), read? (a ping's: {source, name,
    /// version, cid}), relied? (the fact rows the checks read of other sources), fuel}. What
    /// the check read of the instance is not in it: the
    /// host notes those reads and the store reads them again at write 1 (design 2b-2).
    fn readyValue(a: std.mem.Allocator, kind: []const u8, time: Value, rec: Value, name: ?[]const u8, row: dispatch.Row, pkg: Pkg, scheme: ?[]const u8) !Value {
        var m = cbor.MapBuilder.init(a);
        try m.put("kind", cbor.string("ready"));
        try m.put("arrival", cbor.string(kind));
        try m.put("time", time);
        try m.put("record", rec);
        if (name) |n| try m.put("name", cbor.string(n));
        try m.put("row", row.value);
        if (pkg.principal) |p| try m.put("principal", .{ .bytes = p });
        try m.put("scheme", cbor.optStr(scheme));
        if (pkg.base > 0) try m.put("base", cbor.int(pkg.base));
        try m.put("checks", .{ .array = pkg.ran.items });
        try m.put("passed", .{ .array = pkg.passed.items });
        const same = std.mem.eql(u8, try cbor.encode(a, pkg.record), try cbor.encode(a, rec));
        if (!same) try m.put(kind, pkg.record);
        const bs = try a.alloc(Value, pkg.blocks.count());
        var it = pkg.blocks.iterator();
        var i: usize = 0;
        while (it.next()) |e| : (i += 1) {
            var b = cbor.MapBuilder.init(a);
            try b.put("cid", cbor.cidv(e.key_ptr.*));
            if (e.value_ptr.*) |bytes| try b.put("bytes", .{ .bytes = bytes });
            bs[i] = b.value();
        }
        try m.put("blocks", .{ .array = bs });
        if (pkg.tx) |t| try m.put("tx", try txValue(a, t));
        if (pkg.read) |r| try m.put("read", try readValue(a, r));
        if (pkg.relied.items.len > 0) try m.put("relied", try reliedValue(a, pkg.relied.items));
        if (pkg.follow.items.len > 0) {
            const fs = try a.alloc(Value, pkg.follow.items.len);
            for (pkg.follow.items, fs) |f, *o| o.* = try followValue(a, f);
            try m.put("follow", .{ .array = fs });
        }
        try m.put("fuel", cbor.int(pkg.fuel));
        return m.value();
    }

    /// One check of the row over the package (SPEC 4):
    /// a function of an app's program, run as a call in the deterministic profile — its clock the
    /// arrival's time, its random seeded by the arrival record's CID, nothing written. It answers {refuse: {status, code?, reason}} or
    /// {pass: <value> | null}, the value handed on to the handler (`passed`, in row order) as
    /// opaque data. Null: passed on (`pkg` updated); else the refusal. The kernel's own kernel.beef
    /// passes null.
    fn runCheck(rt: *Runtime, a: std.mem.Allocator, store: Store, g: Self, rows: []const dispatch.Row, name: []const u8, row: dispatch.Row, pkg: *Pkg, seed: []const u8, at: i64) !?Refusal {
        try pkg.ran.append(cbor.string(name));
        if (std.mem.eql(u8, name, BEEF_CHECK)) {
            const no = try rt.chainCheck(a, store, row, pkg, name);
            if (no == null) try pkg.passed.append(a, .null);
            return no;
        }
        const what = "check";
        const f = (try resolveFn(a, store, name)) orelse return refusal(500, "ERR_CHECK", try std.fmt.allocPrint(a, "{s} {s}: no such function (the app's record at <app>/app names no program for it)", .{ what, name }));
        const arg = try checkArg(a, row, pkg);
        const res = try rt.callIn(a, store, g, f.program, f.func, try cbor.encode(a, arg), null, at, .{ .seed = seed, .routes = rows });
        pkg.fuel += res.result.fuel;
        try pkg.relied.appendSlice(a, res.relied);
        // A chain call that faulted (plan-ka-chain 8, M-17): the host's fault, the check's whatever
        // the app answered — kernel.beef's code and text.
        if (res.chain_fault) |t| return refusal(500, "ERR_CHECK", try std.fmt.allocPrint(a, "check {s}: the chain: {s}", .{ name, t }));
        if (!res.result.ok) return refusal(500, "ERR_CHECK", try std.fmt.allocPrint(a, "{s} {s} failed: {s}", .{ what, name, res.result.err }));
        const out = cbor.decode(a, res.result.result) catch return refusal(500, "ERR_CHECK", try std.fmt.allocPrint(a, "{s} {s} answered no dag-cbor", .{ what, name }));
        if (out.get("refuse")) |x| {
            if (x != .map) return refusal(500, "ERR_CHECK", try std.fmt.allocPrint(a, "{s} {s}: refuse is {{status, code?, reason}}", .{ what, name }));
            return .{ .status = Value.intOf(x.get("status")) orelse 400, .code = Value.str(x.get("code")), .reason = Value.str(x.get("reason")) orelse "refused" };
        }
        const pass = out.get("pass") orelse return refusal(500, "ERR_CHECK", try std.fmt.allocPrint(a, "{s} {s} answered neither refuse nor pass", .{ what, name }));
        try pkg.passed.append(a, pass);
        try pkg.follow.appendSlice(a, res.follows);
        return null;
    }

    /// {beef: <cid>, txid: bytes, version, status}.
    fn txValue(a: std.mem.Allocator, t: Tx) !Value {
        var m = cbor.MapBuilder.init(a);
        try m.put("beef", cbor.cidv(t.beef));
        try m.put("txid", .{ .bytes = t.txid });
        try m.put("version", cbor.int(t.version));
        try m.put("status", cbor.string(t.status));
        return m.value();
    }

    /// What the chain's one host function answered (chainSubmit): its pass (a map), its refusal (the
    /// chain's word, passed on as it is), or a fault (no chain, the host's failure text, an answer
    /// that is not one).
    const ChainAnswer = union(enum) { pass: Value, refused: Refusal, fault: []const u8 };

    /// THE CHAIN'S ONE HOST FUNCTION (kernel-app section 6): `chain.check` — `{beef: bytes}` (a BEEF,
    /// whoever hands it: a route's `kernel.beef` check now, a step's submit when it is built) or
    /// `{reject: {txid, reason, statement}}` (kernel.reject). The chain validates it and works out its
    /// WHOLE HALF — the records it would write and the versions it read — keeps the half with this
    /// call (the host's, never the kernel's), and answers at once: `{pass: {…}}` or `{refused:
    /// {status, code, reason}}`. Nothing is written or reserved: the half rides the write of the step
    /// this call belongs to (the host adds it there), and a version it read that changed refuses that
    /// write, so the check (or the handler) runs again; the scripts it passed are not run again (the
    /// host's validated set). The input names no route and no request: every caller hands the same.
    fn chainSubmit(rt: *Runtime, a: std.mem.Allocator, req: Value) !ChainAnswer {
        const ask = rt.peers.chain_check orelse return .{ .fault = "this host has no chain" };
        const bad: ChainAnswer = .{ .fault = "BadAnswer" };
        const ans = switch (try ask(rt.peers.ctx, a, try cbor.encode(a, req))) {
            .failed => |t| return .{ .fault = t },
            .answer => |b| cbor.decode(a, b) catch return bad,
        };
        if (ans != .map) return bad;
        if (ans.get("refused")) |x| {
            if (x != .map) return bad;
            const st = Value.intOf(x.get("status")) orelse return bad;
            return .{ .refused = refusal(st, Value.str(x.get("code")), Value.str(x.get("reason")) orelse return bad) };
        }
        const p = ans.get("pass") orelse return bad;
        if (p != .map) return bad;
        return .{ .pass = p };
    }

    /// The kernel's BEEF check (kernel-app section 6), `kernel.beef`: the request's WHOLE body is a
    /// BEEF (the kernel checks the request's shape: no field of a body is looked into; an event row
    /// does not take it), handed to the chain (chainSubmit), whose word is the check's. Passed: the body
    /// is replaced by the BEEF's envelope with the proved txid (KF3: the record as received is not
    /// stored, door.received keeps its hash), the BEEF's blocks (its transactions, the nodes its BUMPs
    /// reveal, its pointer record) go with the admitting step (READY.blocks), and READY.tx names the
    /// pointer record, the subject and its status after the chain's half (the follow fact's first
    /// content). The chain's refusal is passed on as it is. Every wiring fault — an event row, a second
    /// BEEF, the row's app not holding the chain service, no chain, a failed or malformed answer — is
    /// 500 ERR_CHECK, nothing kept.
    fn chainCheck(rt: *Runtime, a: std.mem.Allocator, store: Store, row: dispatch.Row, pkg: *Pkg, name: []const u8) !?Refusal {
        const no = struct {
            fn f(al: std.mem.Allocator, check_name: []const u8, comptime fmt: []const u8, args: anytype) !Refusal {
                return refusal(500, "ERR_CHECK", try std.fmt.allocPrint(al, "check {s}: " ++ fmt, .{check_name} ++ args));
            }
        }.f;
        if (row.kind != .request) return try no(a, name, "a request row's (no event row takes it)", .{});
        const app: ?[]const u8 = if (row.handler) |h| (if (dispatch.fnRef(h)) |f| f.app else null) else null;
        if (app == null or !try grants.holdsService(a, store, null, app.?, grants.CHAIN))
            return try no(a, name, "the row's app ({s}) does not hold the chain service", .{app orelse "none"});
        if (rt.peers.chain_check == null) return try no(a, name, "this host has no chain", .{});
        if (pkg.tx != null) return try no(a, name, "one BEEF per commit", .{});
        const shape = struct {
            fn f(x: []const u8) Refusal {
                return refusal(400, "ERR_BEEF", x);
            }
        }.f;
        const package = pkg.record;
        if (package != .map) return shape("the package is not a map");
        if (!std.mem.eql(u8, Value.str(package.get("kind")) orelse "", "request")) return shape(NOT_A_REQUEST);
        const payload = package.get("payload") orelse return shape("a request with no payload");
        const body = Value.bytesOf(payload.get("body")) orelse return shape(NOT_A_BEEF_BODY);
        if (chainlib.beef.recognize(body) == null) return shape(NOT_A_BEEF_BODY);
        var req = cbor.MapBuilder.init(a);
        try req.put("beef", .{ .bytes = body });
        const p = switch (try rt.chainSubmit(a, req.value())) {
            .fault => |t| return try no(a, name, "the chain: {s}", .{t}),
            .refused => |x| return x,
            .pass => |x| x,
        };
        const bad = struct {
            fn f(al: std.mem.Allocator, check_name: []const u8) !Refusal {
                return refusal(500, "ERR_CHECK", try std.fmt.allocPrint(al, "check {s}: the chain: BadAnswer", .{check_name}));
            }
        }.f;
        const subject = (try passTx(a, p)) orelse return try bad(a, name);
        const envelope = p.get("envelope") orelse return try bad(a, name);
        const pointer = Value.cidOf(p.get("pointer")) orelse return try bad(a, name);
        const bs = p.get("blocks") orelse return try bad(a, name);
        if (bs != .array) return try bad(a, name);
        var blocks = std.StringArrayHashMapUnmanaged(?[]const u8).empty;
        for (bs.array) |b| {
            const c = Value.cidOf(b.get("cid")) orelse return try bad(a, name);
            const bytes = Value.bytesOf(b.get("bytes")) orelse return try bad(a, name);
            if (!cidm.hashMatches(c, bytes)) return try bad(a, name);
            try blocks.put(a, c, bytes);
        }
        if (!blocks.contains(pointer)) return try bad(a, name);
        const txid: [32]u8 = subject.txid[0..32].*;
        // The envelope where the body was, naming the txid the check proved (the door's `tx.txid`).
        var pl = cbor.MapBuilder.init(a);
        for (payload.map) |e| try pl.put(e.key, if (std.mem.eql(u8, e.key, "body")) envelope else e.value);
        var m = cbor.MapBuilder.init(a);
        for (package.map) |e| try m.put(e.key, if (std.mem.eql(u8, e.key, "payload")) pl.value() else e.value);
        pkg.record = try withEnvelopeTxid(a, m.value(), txid);
        var it = blocks.iterator();
        while (it.next()) |e| try pkg.blocks.put(a, e.key_ptr.*, e.value_ptr.*);
        pkg.tx = .{ .beef = pointer, .txid = subject.txid, .version = subject.version, .status = subject.status };
        return null;
    }

    /// The checked package with `txid` (hex of the proved txid, display order) added to its body's
    /// envelope.
    fn withEnvelopeTxid(a: std.mem.Allocator, pkg: Value, txid: [32]u8) !Value {
        const payload = pkg.get("payload") orelse return error.BadValue;
        const env = payload.get("body") orelse return error.BadValue;
        if (env != .map or payload != .map or pkg != .map) return error.BadValue;
        var e = cbor.MapBuilder.init(a);
        for (env.map) |x| if (!std.mem.eql(u8, x.key, "txid")) try e.put(x.key, x.value);
        try e.put("txid", cbor.string(try a.dupe(u8, &std.fmt.bytesToHex(txid, .lower))));
        var p = cbor.MapBuilder.init(a);
        for (payload.map) |x| try p.put(x.key, if (std.mem.eql(u8, x.key, "body")) e.value() else x.value);
        var m = cbor.MapBuilder.init(a);
        for (pkg.map) |x| try m.put(x.key, if (std.mem.eql(u8, x.key, "payload")) p.value() else x.value);
        return m.value();
    }

    /// THE REJECTION (`kernel.reject`, plan-chain-instance.md section 11): a request at a kernel row,
    /// honoured only in the chain instance, the one whose handle (`kernel/handle`) is `chain`
    /// (dispatch.CHAIN_INSTANCE); in any other instance it is refused when called. rejectHere is that
    /// one rule, asked at CHECK (rejectCheck) and again at COMMIT where the recording is made, so the
    /// guarantee stands at the write whatever led to it. No refusal at boot or at `kernel.route`.
    fn rejectHere(g: Self) ?Refusal {
        if (std.mem.eql(u8, g.handle, dispatch.CHAIN_INSTANCE)) return null;
        return refusal(403, "ERR_FORBIDDEN", "kernel.reject: only the chain instance (handle chain) records a rejection");
    }

    /// CHECK of a rejection: rejectHere; the body (rejectBody); then the chain's one host function
    /// with `{reject: {txid (internal order), reason, statement: <the request record as received,
    /// its signature with it>}}` — the chain works out the rejection's whole half and keeps it with
    /// this call (it rides the admitting step's write), or refuses: not held (404 ERR_UNKNOWN), it or
    /// a descendant proven on our chain (409 ERR_PROVEN), passed on as it is. No chain, or a failed
    /// answer: 500 ERR_CHAIN. Nothing written.
    fn rejectCheck(rt: *Runtime, a: std.mem.Allocator, g: Self, rec: Value) !?Refusal {
        if (rejectHere(g)) |x| return x;
        const b = switch (try rejectBody(a, rec.get("payload").?)) {
            .bad => |why| return refusal(400, "ERR_BAD_REQUEST", why),
            .ok => |b| b,
        };
        var r = cbor.MapBuilder.init(a);
        try r.put("txid", .{ .bytes = try a.dupe(u8, &b.txid) });
        try r.put("reason", cbor.string(b.reason));
        try r.put("statement", .{ .bytes = try cbor.encode(a, rec) });
        var req = cbor.MapBuilder.init(a);
        try req.put("reject", r.value());
        return switch (try rt.chainSubmit(a, req.value())) {
            .fault => |t| refusal(500, "ERR_CHAIN", try std.fmt.allocPrint(a, "kernel.reject: the chain: {s}", .{t})),
            .refused => |x| x,
            .pass => null,
        };
    }

    /// The body of a rejection, dag-cbor as every kernel operation's: {txid: <64 hex, display
    /// order>, reason: <text>}.
    const RejectBody = union(enum) { ok: struct { txid: [32]u8, txid_hex: []const u8, reason: []const u8 }, bad: []const u8 };
    fn rejectBody(a: std.mem.Allocator, payload: Value) !RejectBody {
        const want = "kernel.reject: the body is dag-cbor {txid: <64 hex>, reason: <text>}";
        const body = (try kernelOpBodyOf(a, payload)) orelse return .{ .bad = want };
        const txid = Value.str(body.get("txid")) orelse return .{ .bad = want };
        const reason = Value.str(body.get("reason")) orelse return .{ .bad = want };
        if (txid.len != 64 or reason.len == 0) return .{ .bad = want };
        var t: [32]u8 = undefined;
        _ = std.fmt.hexToBytes(&t, txid) catch return .{ .bad = want };
        std.mem.reverse(u8, &t);
        return .{ .ok = .{ .txid = t, .txid_hex = txid, .reason = reason } };
    }

    /// What a check is called with (input kind "call", `check: true`; arg dag-cbor): a request's
    /// {row, method, path, query, headers, body, sender?: {key, scheme}} (the payload's fields as the
    /// package stands; the sender the signature proved); an event's {row, firing: {name, record}}
    /// (the record as it stands).
    fn checkArg(a: std.mem.Allocator, row: dispatch.Row, pkg: *const Pkg) !Value {
        var m = cbor.MapBuilder.init(a);
        try m.put("row", row.value);
        if (row.kind == .event) {
            var f = cbor.MapBuilder.init(a);
            try f.put("name", cbor.string(pkg.name orelse ""));
            try f.put("record", pkg.record);
            try m.put("firing", f.value());
            return m.value();
        }
        if (pkg.record.get("payload")) |p| if (p == .map) try putPayload(&m, p, pkg.base);
        try m.put("sender", try senderValue(a, pkg.principal, pkg.scheme));
        return m.value();
    }

    /// A request's proven sender as a check, a read and a handler get it: {key, scheme}; null for an
    /// unsigned request.
    fn senderValue(a: std.mem.Allocator, principal: ?[]const u8, scheme: ?[]const u8) !?Value {
        const p = principal orelse return null;
        var s = cbor.MapBuilder.init(a);
        try s.put("key", .{ .bytes = p });
        try s.put("scheme", cbor.string(scheme orelse ""));
        return s.value();
    }

    /// A read row (SPEC 4 [P]): the handler as a read-only call — input kind "call", `read: true`,
    /// fn the row's function, arg dag-cbor {method, path, query, headers, body, sender?, passed,
    /// row} (the request as a handler gets it; a read row runs no checks, so `passed` is empty) —
    /// its stdout the answer {status, type?, headers?, body}. Nothing is written.
    fn readRow(rt: *Runtime, a: std.mem.Allocator, store: Store, g: Self, row: dispatch.Row, rec: Value, rc: []const u8, principal: ?[]const u8, scheme: ?[]const u8, base: usize, at: i64) !CheckOut {
        const f = (try resolveFn(a, store, row.handler.?)) orelse return .{ .refused = refusal(500, "ERR_HANDLER", try std.fmt.allocPrint(a, "read {s}: no such function (the app's record names no program for it)", .{row.handler.?})) };
        var m = cbor.MapBuilder.init(a);
        try putPayload(&m, rec.get("payload").?, base);
        try m.put("sender", try senderValue(a, principal, scheme));
        try m.put("passed", .{ .array = &.{} });
        try m.put("row", row.value);
        const res = try rt.callIn(a, store, g, f.program, f.func, try cbor.encode(a, m.value()), principal, at, .{ .read = rc });
        if (!res.result.ok) return .{ .read = .{ .answer = try errAnswer(a, 500, res.result.err), .fuel = res.result.fuel, .principal = principal } };
        const ans = Answer.of(a, res.result.result) orelse return .{ .read = .{ .answer = try errAnswer(a, 500, "the read's handler answered no {status, body}"), .fuel = res.result.fuel, .principal = principal } };
        return .{ .read = .{ .answer = ans, .fuel = res.result.fuel, .principal = principal } };
    }

    fn errAnswer(a: std.mem.Allocator, status: i128, why: []const u8) !Answer {
        var m = cbor.MapBuilder.init(a);
        try m.put("error", cbor.string(why));
        return .{ .status = status, .type = "application/cbor", .body = try cbor.encode(a, m.value()) };
    }

    /// The route in a request's path (K2-3): `payload.path` is the path exactly as the client signed
    /// it; the host names where the route starts, `base` (bytes of the path before it). The route is
    /// `path[base..]`, "/" when nothing is left; null when `base` is outside the path (V1) or not on a
    /// `/` boundary (V2). The kernel knows nothing of what the prefix holds.
    pub fn routeOf(path: []const u8, base: usize) ?[]const u8 {
        if (base > path.len) return null;
        if (base == path.len) return "/";
        if (path[base] != '/') return null;
        return path[base..];
    }

    const BaseOf = union(enum) { ok: usize, bad: []const u8 };

    /// An arrival's `base` (K2-3): absent or null = 0; else a uint naming a route in `path` (routeOf).
    fn baseOf(v: ?Value, path: []const u8) BaseOf {
        const x = v orelse return .{ .ok = 0 };
        if (x == .null) return .{ .ok = 0 };
        const n = Value.intOf(x) orelse return .{ .bad = "base: a uint (the bytes of the signed path before the route)" };
        if (n < 0 or n > path.len) return .{ .bad = "base: outside the signed path" };
        const b: usize = @intCast(n);
        if (routeOf(path, b) == null) return .{ .bad = "base: the route does not begin on a `/` of the signed path" };
        return .{ .ok = b };
    }

    /// A payload's fields as a check, a read and a handler get them: method, path (the route:
    /// routeOf over the base; a path the base does not fit — a package a check rewrote — as it
    /// stands), query, headers, body.
    fn putPayload(m: *cbor.MapBuilder, p: Value, base: usize) !void {
        for ([_][]const u8{ "method", "query", "headers", "body" }) |k| try m.put(k, p.get(k));
        const sp = Value.str(p.get("path")) orelse "/";
        try m.put("path", cbor.string(routeOf(sp, base) orelse sp));
    }

    /// An app's function "<app>.<fn>" (dispatch.zig fnRef: "<app>.<role>.<fn>", or "<app>.<fn>" for an
    /// app with one program): its program record's CID and the function, through the app record at
    /// `<app>/app` (its `programs`), as the store stands; null when it names none.
    pub const Resolved = struct { program: []const u8, func: []const u8, app: []const u8 };
    pub fn resolveFn(a: std.mem.Allocator, store: Store, ref: []const u8) !?Resolved {
        const f = dispatch.fnRef(ref) orelse return null;
        const rec = (try appRecord(a, store, f.app)) orelse return null;
        const ps = rec.get("programs");
        switch (try onm.handlerOf(a, f.func, f.app, ps)) {
            .bad => return null,
            .ok => |h| return .{ .program = Value.cidOf(ps.?.get(h.role)).?, .func = h.func, .app = f.app },
        }
    }

    /// The app record at `<app>/app`, or null.
    fn appRecord(a: std.mem.Allocator, s: Store, app: []const u8) !?Value {
        const head = try std.fmt.allocPrint(a, "{s}/app", .{app});
        if (!heads.isHeadName(head)) return null;
        const root = (try heads.latest(a, s, null, head)) orelse return null;
        const v = s.getOpt(a, root) orelse return null;
        if (!std.mem.eql(u8, Value.str(v.get("kind")) orelse "", "app")) return null;
        return v;
    }

    // ------------------------------------------------------------ COMMIT (SPEC 4)

    pub const CommitOut = union(enum) {
        committed: struct {
            /// The thread the admitting step opened.
            thread: []const u8,
            /// That thread's state: finished | errored | waiting.
            state: []const u8,
        },
        refused: Refusal,
        invalid: []const u8,
        /// Design 2b-2: nothing of this COMMIT is written and the kernel goes on. `store`: the
        /// store's commit found a condition lost (-3: one of the keys the check read, of this
        /// instance, another source or the chain, or the chain's for the named transaction) —
        /// check this arrival again and commit again. (Kernel-app stage 4: two writes that read
        /// nothing of each other both land; there is no slot to take.)
        again: Again,
        /// WP-K2: a save failed (the store's error): nothing of this COMMIT is written, and this
        /// kernel writes nothing more.
        failed: Failed,
        /// Kernel-app stage 1: the request's thread exists already (another copy committed first):
        /// nothing written; the host follows that thread for its answer.
        thread: []const u8,
    };

    pub const Failed = struct { err: anyerror };
    pub const Again = enum { store };

    /// COMMIT (SPEC 4): the READY package CHECK made, on a writer of the instance. One write: the
    /// blocks, the stored request record, its door (a block), the transaction it names, the admitting
    /// step (commitStep) — its conditions what the check read and what COMMIT reads in its write
    /// (design 2b-2, the host's to note and the store's to read again); `again` (nothing written)
    /// when the store finds one changed. The admitting step leaves its thread due: the handler's step
    /// is the host's due call for it (kernel-app stage 3); the thread it opened returned. The host calls CHECK then COMMIT; the READY
    /// package is the host's to carry between them (the host is the kernel's one driver, as it is for
    /// the genesis).
    pub fn commit(rt: *Runtime, a: std.mem.Allocator, ready: Value) !CommitOut {
        if (rt.failed) |err| return .{ .failed = .{ .err = err } };
        // Write 1 is opened before COMMIT's first read: what it reads (its own checks: unique,
        // thread, door) is what the write depends on. A COMMIT that writes nothing drops it.
        try rt.store.begin();
        const out = rt.commitIn(a, ready) catch |err| {
            rt.store.rollback();
            return err;
        };
        if (out != .committed) rt.store.rollback();
        return out;
    }

    fn commitIn(rt: *Runtime, a: std.mem.Allocator, ready: Value) !CommitOut {
        const self = (try selfOf(a, rt.store, null)) orelse return .{ .invalid = "commit: no first step" };
        if (ready != .map or !std.mem.eql(u8, Value.str(ready.get("kind")) orelse "", "ready")) return .{ .invalid = "commit: want the READY package CHECK made ({kind: \"ready\", …})" };
        const kind = Value.str(ready.get("arrival")) orelse return .{ .invalid = "commit: no arrival kind" };
        if (std.mem.eql(u8, kind, "answer")) return rt.statusCommit(a, ready);
        const is_request = std.mem.eql(u8, kind, "request");
        if (!is_request and !std.mem.eql(u8, kind, "event")) return .{ .invalid = "commit: arrival is request, event or answer" };
        const time = ready.get("time") orelse return .{ .invalid = "commit: no time" };
        if (logm.stampOf(time) == null) return .{ .invalid = "commit: time is [sec, nsec]" };
        const rec = ready.get("record") orelse return .{ .invalid = "commit: no record" };
        const row_v = ready.get("row") orelse return .{ .invalid = "commit: no row" };
        if (try dispatch.problem(a, row_v)) |bad| return .{ .invalid = try std.fmt.allocPrint(a, "commit: row: {s}", .{bad}) };
        const row = dispatch.rowOf(row_v).?;
        for ([_][]const u8{ "service", "place", "chain" }) |k| if (ready.get(k)) |x| if (x != .null) return .{ .invalid = try std.fmt.allocPrint(a, "commit: {s}: a READY names none (the chain slice)", .{k}) };
        if (is_request and !logm.isRequest(rec)) return .{ .invalid = "commit: the record is not a request record" };
        if (!is_request and rec != .map) return .{ .invalid = "commit: an event record is a map" };
        const name: ?[]const u8 = if (is_request) null else Value.str(ready.get("name")) orelse return .{ .invalid = "commit: an event names itself" };
        const principal = Value.bytesOf(ready.get("principal"));
        const handed = ready.get(kind);
        // K2-3: the base CHECK took, again against the record (V1, V2).
        const base: usize = if (is_request) switch (baseOf(ready.get("base"), Value.str(rec.get("payload").?.get("path")).?)) {
            .ok => |b| b,
            .bad => |why| return .{ .invalid = why },
        } else 0;
        const rc = try cbor.cidOfValue(a, rec);
        // WP-K12: a signed request's replay key (keyed on what its signature covers, door.zig
        // replayKey), written as the entry's door.unique; CHECK refused it if admitted then (its read
        // of `kernel/unique/<hex>` is a condition of write 1), and so does COMMIT (duplicate-envelope).
        const unique: ?[]const u8 = if (is_request and logm.isSigned(rec)) (try doorm.replayKey(a, rec)) orelse rc else null;
        if (unique) |uk| if (try latestFact(a, rt.store, try logm.uniqueFactName(a, uk))) |_|
            return .{ .refused = refusal(409, Rejected.duplicate_envelope.text(), try std.fmt.allocPrint(a, "log: the signed request {s} is admitted already", .{fmtCid(a, uk)})) };
        // Kernel-app stage 1: another copy of the same request committed first — its thread is this
        // request's; nothing written (as CHECK would answer now).
        if (is_request) {
            const t = try requestThread(a, rt.store, rc, row);
            if (try lastStepIn(a, rt.store, t)) |_| return .{ .thread = t };
        }
        // The blocks the checks named, hash-checked (READY is the host's to carry).
        var blocks = std.array_list.Managed(Value).init(a);
        var pending = std.StringHashMap([]const u8).init(a);
        if (ready.get("blocks")) |bs| if (bs == .array) for (bs.array) |b| {
            const c = Value.cidOf(b.get("cid")) orelse return .{ .invalid = "commit: blocks: each {cid, bytes?}" };
            if (Value.bytesOf(b.get("bytes"))) |bytes| {
                if (!cidm.hashMatches(c, bytes)) return .{ .invalid = try std.fmt.allocPrint(a, "commit: block {s}: bytes do not hash to it", .{fmtCid(a, c)}) };
                try pending.put(c, bytes);
            } else if (!(try rt.store.has(c))) return .{ .invalid = try std.fmt.allocPrint(a, "commit: block {s} is named, not carried, and not in the store", .{fmtCid(a, c)}) };
            try blocks.append(cbor.cidv(c));
        };
        // The chain: the transaction kernel.beef proved (READY.tx) — on a request row whose checks
        // name kernel.beef, its pointer record a block READY carries; the chain's half for it (and for
        // a rejection at a `kernel.reject` row) is the host's, kept with the CHECK and added by the
        // host to this write (rejectHere asked again first).
        const names = struct {
            fn f(r: dispatch.Row, which: []const u8) bool {
                return for (r.checks) |c| {
                    if (std.mem.eql(u8, Value.str(c) orelse "", which)) break true;
                } else false;
            }
        }.f;
        const asks_beef = names(row, BEEF_CHECK);
        const asks_reject = if (row.op) |op| std.mem.eql(u8, op, "reject") else false;
        var tx: ?Tx = null;
        if (ready.get("tx")) |x| if (x != .null) {
            const want = "commit: tx: {beef: <the pointer record's cid (dag-cbor)>, txid: bytes(32), version, status}";
            if (!is_request or !asks_beef) return .{ .invalid = "commit: tx: only a request row whose checks name kernel.beef names a transaction" };
            const bc = Value.cidOf(x.get("beef")) orelse return .{ .invalid = want };
            const txid = Value.bytesOf(x.get("txid")) orelse return .{ .invalid = want };
            const version = Value.intOf(x.get("version")) orelse return .{ .invalid = want };
            const status = Value.str(x.get("status")) orelse return .{ .invalid = want };
            if (txid.len != 32 or cidm.codecOf(bc) != cidm.DAG_CBOR or version < 0 or status.len == 0) return .{ .invalid = want };
            if (!pending.contains(bc)) return .{ .invalid = "commit: tx: READY does not carry the BEEF's pointer record" };
            tx = .{ .beef = bc, .txid = txid, .version = @intCast(version), .status = status };
        };
        if (asks_beef and tx == null) return .{ .invalid = "commit: the row's kernel.beef passed, and READY names no tx" };
        // What the row's app checks' `submit`s passed (plan-ka-chain 8): the admitting step follows
        // each, as it does kernel.beef's transaction. Not in the door: the follow facts are the record.
        var follow = std.array_list.Managed(Value).init(a);
        if (ready.get("follow")) |x| if (x != .null) {
            const want = "commit: follow: [{txid: bytes(32), version, status}]";
            if (x != .array) return .{ .invalid = want };
            for (x.array) |f| {
                const txid = Value.bytesOf(f.get("txid")) orelse return .{ .invalid = want };
                const version = Value.intOf(f.get("version")) orelse return .{ .invalid = want };
                const status = Value.str(f.get("status")) orelse return .{ .invalid = want };
                if (txid.len != 32 or version < 0 or status.len == 0) return .{ .invalid = want };
                try follow.append(f);
            }
        };
        // door.relied (5.3.5): the fact rows the checks read of other sources (READY.relied).
        var relied = std.array_list.Managed(Value).init(a);
        if (ready.get("relied")) |x| if (x != .null) {
            if (x != .array) return .{ .invalid = "commit: relied: [{source, name, version: bytes, cid}]" };
            for (x.array) |r| {
                _ = readOf(r) orelse return .{ .invalid = "commit: relied: [{source, name, version: bytes, cid}]" };
                try relied.append(r);
            }
        };
        // The chain slice: a ping names what it read (READY.read), its record's block carried (the
        // version rule was CHECK's, at the head; COMMIT refuses a version taken already: kernel/taken).
        var read: ?Read = null;
        if (ready.get("read")) |x| if (x != .null) {
            if (is_request) return .{ .invalid = "commit: read: only a ping names one" };
            read = readOf(x) orelse return .{ .invalid = "commit: read: {source, name, version: bytes, cid}" };
        };
        // What the row's checks passed on, one per check in row order (a kernel check's null): the
        // handler's `passed`, recorded in the door.
        const passed = ready.get("passed") orelse return .{ .invalid = "commit: passed: [value | null], one per check of the row" };
        if (passed != .array or passed.array.len != row.checks.len) return .{ .invalid = "commit: passed: [value | null], one per check of the row" };
        if (!is_request) {
            const r = read orelse return .{ .invalid = "commit: an event is a ping: READY names what it read" };
            const p = pingOf(rec) orelse return .{ .invalid = "commit: an event record is a ping {source, fact}" };
            if (!std.mem.eql(u8, p.source, r.source) or !std.mem.eql(u8, p.fact, r.name)) return .{ .invalid = "commit: read: not the ping's source and fact" };
            if (!pending.contains(r.cid)) return .{ .invalid = "commit: read: READY does not carry the fact's record" };
        }
        // A rejection is honoured only in the chain instance, asked again where its write is made.
        if (asks_reject) if (rejectHere(self)) |x| return .{ .refused = x };
        // The chain slice: a ping takes a version newer than the one its route took (CHECK tests it
        // first; COMMIT again: already-taken).
        if (read) |r| if (try takenVersion(a, rt.store, r.source, r.name, name.?)) |held| if (std.mem.order(u8, r.version, held) != .gt)
            return .{ .refused = refusal(409, Rejected.already_taken.text(), try std.fmt.allocPrint(a, "log: {s} {s}: the version is not newer than the one the route {s} took", .{ r.source, r.name, name.? })) };
        // Write 1 (saved below, alone, or not at all): the blocks, the package as handed back, its
        // door, the transaction it names.
        errdefer rt.store.rollback();
        var pit = pending.iterator();
        while (pit.next()) |e| if (!(try rt.store.has(e.key_ptr.*))) try rt.store.putBlock(e.key_ptr.*, e.value_ptr.*);
        // KF3: the admitting step names the package as the checks handed it back, and only that record is
        // stored; the record as received (a BEEF's raw bytes in it) is not — `door.received` keeps
        // its content hash (the unique mark of a signed request keys on it; an auditor holding the
        // original bytes can match them). Not rewritten: the record as received, as it is.
        const named = if (handed) |h| try rt.store.put(a, h) else try rt.store.put(a, rec);
        var d = cbor.MapBuilder.init(a);
        if (principal) |p| try d.put("principal", .{ .bytes = p });
        try d.put("scheme", ready.get("scheme"));
        if (base > 0) try d.put("base", cbor.int(base));
        // The row as matched, a link to its block (the block its `kernel/route/…` statement links).
        try d.put("row", cbor.cidv(try rt.store.put(a, row_v)));
        try d.put("checks", ready.get("checks") orelse Value{ .array = &.{} });
        try d.put("passed", passed);
        if (blocks.items.len > 0) try d.put("blocks", .{ .array = blocks.items });
        if (tx) |t| try d.put("tx", try txValue(a, t));
        // The ping's read, a block of its own (linked by its commit step's `kernel/taken/…`).
        if (read) |r| try d.put("read", cbor.cidv(try rt.store.put(a, try readValue(a, r))));
        if (relied.items.len > 0) try d.put("relied", .{ .array = relied.items });
        if (handed != null) try d.put("received", cbor.cidv(rc));
        // WP-K12: a signed request's replay key (index.zig uniqueOf prefers it).
        if (unique) |uk| try d.put("unique", cbor.cidv(uk));
        // Kernel-app stage 4: the door is a block of its own, linked by the admitting step's kernel
        // part (`door`) and carried step to step as the request is.
        const door_link = try rt.store.put(a, d.value());
        // Write 1: the admitting step (A8: of the thread it opens), saved alone (design 2c: nothing of the handler has run). Design 2b-2: a
        // condition the store found lost (-3: what the check or this write read changed) is `again`
        // (store): the store taken in again and nothing was written. Any other failure: nothing of
        // this COMMIT is written, and this kernel writes nothing more.
        const opened = rt.commitStep(a, .{
            .time = logm.stampOf(time).?,
            .request = if (is_request) named else null,
            .event = if (is_request) null else named,
            .name = name,
            .door = door_link,
            .door_value = d.value(),
            .follow = follow.items,
        }) catch |err| blk: {
            rt.failed = err;
            break :blk null;
        };
        rt.save();
        if (rt.failed) |err| {
            if (rt.lostGuard()) return .{ .again = .store };
            return .{ .failed = .{ .err = err } };
        }
        // The COMMIT ends here: the admitting step is the thread's step, which leaves it due; its
        // next step is run by a call of its own (`due`), as every due thread's is. The sender waits
        // on the thread it opened (runtime point 4).
        const t = opened.?;
        const r = try rt.answerOf(a, t);
        return .{ .committed = .{ .thread = t, .state = r.state } };
    }

    /// What the first step made: its thread (the image's), and whether it ended failed (M14: a first
    /// step that fails is written failed; the boot answers an error).
    pub const FirstOut = union(enum) {
        made: struct { thread: []const u8, failed: bool },
        invalid: []const u8,
    };

    /// The instance's FIRST STEP (kernel-app stage 4): made by the kernel from the image record
    /// `image` (log.zig isGenesis), in a write of its own (boot's: with the image's blocks) — one
    /// step, no parent, the one step of the image's thread ({kind: "thread", arrival: {image:
    /// <the record>}}), method `kernel.genesis`, at `time` (the host's clock at boot). It states
    /// what genesisStates states and ends done; a record it finds wanting (a tree or a head's record
    /// not in the store) ends it failed, nothing stated. Refused, nothing written: the store has a
    /// step already, or the record is not in the store or is malformed.
    pub fn firstStep(rt: *Runtime, a: std.mem.Allocator, image: []const u8, time: syscalls.Stamp) !FirstOut {
        if (rt.failed) |err| return err; // WP-K2: this kernel writes nothing more
        try rt.store.begin();
        if ((try rt.store.latestStep(a)) != null) {
            rt.store.rollback();
            return .{ .invalid = "image: the instance has its first step already" };
        }
        if (!logm.isGenesis(rt.store.getOpt(a, image))) {
            rt.store.rollback();
            return .{ .invalid = "image: the image record is not in the store, or is malformed (put it first)" };
        }
        const made = rt.firstStepIn(a, image, time) catch |err| {
            rt.store.rollback();
            rt.failed = err;
            return err;
        };
        rt.save();
        if (rt.failed) |err| return err;
        return .{ .made = made };
    }

    fn firstStepIn(rt: *Runtime, a: std.mem.Allocator, image: []const u8, time: syscalls.Stamp) !@FieldType(FirstOut, "made") {
        const thread = try rt.store.put(a, try imageOpening(a, rt.store, image));
        var said = program.Said.init(a);
        last_error = "";
        var failed = false;
        const end = blk: {
            rt.genesisStates(a, image, &said) catch |err| switch (err) {
                error.Failed => {
                    failed = true;
                    rt.say("{s} kernel.genesis step failed: {s}", .{ short(a, thread), last_error });
                    break :blk try rt.failedEnd(a, "blew-up", last_error);
                },
                else => return err,
            };
            break :blk try rt.doneEnd(a, logm.requestFact());
        };
        var rec = cbor.MapBuilder.init(a);
        try rec.put("at", cbor.int(time.ms()));
        try rec.put("method", cbor.string("kernel.genesis"));
        try rec.put("launched", .{ .array = &.{} });
        try rec.put("end", end);
        try rec.put("fuel", cbor.int(0));
        const stated: []const Value = if (failed) &.{} else try saidItems(a, &said, &.{}, thread);
        try rt.putStep(a, thread, rec.value(), try rt.withMarkers(a, thread, null, stated, &.{}, end));
        return .{ .thread = thread, .failed = failed };
    }

    /// What COMMIT built for its write's step (kernel-app stage 4): the call's time and what the step
    /// admits — a request (its stored record) or a ping (its event record and route name) — with the
    /// door it was admitted by (its block's link and the value).
    const Admit = struct {
        time: syscalls.Stamp,
        request: ?[]const u8 = null,
        event: ?[]const u8 = null,
        name: ?[]const u8 = null,
        door: ?[]const u8 = null,
        door_value: Value = .null,
        /// What the row's app checks' `submit`s passed (READY.follow): {txid, version, status} each.
        follow: []const Value = &.{},
    };

    /// Write 1's step (A8, plan 3.2): the admitting step — the first step of the new thread that
    /// handles what COMMIT admitted (`adm`; its opening put: an app handler's {kind: "thread",
    /// program?, class?, arrival} (openingFor) — no program when the handler names none of its app
    /// now: that thread's handler step fails; a kernel command's, no program). Its kernel part links
    /// the stored request (`request`) and the door (`door`), carried by the thread's steps after it.
    /// It states `kernel/request/<route>`, `kernel/unique/<hex>` (a signed request: → this kernel
    /// part) and `kernel/taken/…` (a ping), and ends "continue, wait for nothing", naming the
    /// handler's method (`start`, `kernel.<op>`). The thread it opened.
    fn commitStep(rt: *Runtime, a: std.mem.Allocator, adm: Admit) ![]const u8 {
        const at = adm.time.ms();
        var said = program.Said.init(a);
        var method: []const u8 = "start";
        const door = adm.door_value;
        const row = try rt.doorRow(a, door);
        if (row) |r| if (r.op) |op| {
            method = try std.fmt.allocPrint(a, "kernel.{s}", .{op});
        };
        // The stored request record's link, carried by the thread's step records (the request a
        // request thread's steps are handed).
        const req: ?[]const u8 = adm.request;
        // Kernel-app stage 1: the opening names what runs and what caused it — no entry, no tick. A
        // request: its record as received (requestThread); a ping: the fact's record and the
        // version read (`read`).
        var arr = cbor.MapBuilder.init(a);
        if (adm.request) |pc| {
            try arr.put("request", .{ .bytes = Value.cidOf(door.get("received")) orelse pc });
        } else if (adm.event) |ev| {
            const name = adm.name orelse return error.BadEntry;
            try arr.put("firing", try firingLink(a, name, ev, Value.cidOf(door.get("read")) orelse return error.BadEntry));
        } else return error.BadEntry;
        const thread = try rt.store.put(a, try openingFor(a, rt.store, row, arr.value()));
        var c = cbor.MapBuilder.init(a);
        try c.put("wait", .{ .array = &.{} });
        try c.put("method", cbor.string(method));
        var end = cbor.MapBuilder.init(a);
        try end.put("continue", c.value());
        var rec = cbor.MapBuilder.init(a);
        try rec.put("at", cbor.int(at));
        if (req) |r| try rec.put("request", cbor.cidv(r));
        if (adm.door) |d| try rec.put("door", cbor.cidv(d));
        try rec.put("method", cbor.string("kernel.commit"));
        try rec.put("launched", .{ .array = &.{} });
        try rec.put("end", end.value());
        try rec.put("fuel", cbor.int(0));
        // The kernel part's link (it lists no facts: its own facts may link it, M5).
        const kpart = try rt.store.put(a, rec.value());
        if (row) |r| {
            if (try logm.requestFactName(a, r.key)) |n| {
                _ = try said.list(n, try rt.store.put(a, logm.requestFact()));
            } else rt.say("{s}: the route's address {s} makes no fact's name; no fact stated", .{ short(a, thread), r.key });
        }
        if (uniqueOf(adm.request, door)) |u| _ = try said.list(try logm.uniqueFactName(a, u), kpart);
        // Kernel-app section 6: the step that carries the chain's half states the follow fact.
        if (door.get("tx")) |t| if (t != .null) try rt.followStatement(a, &said, t);
        for (adm.follow) |f| try rt.followStatement(a, &said, f);
        if (Value.cidOf(door.get("read"))) |rc| {
            const r = readOf(try rt.getOrNotFound(a, rc)) orelse return error.BadEntry;
            const route = adm.name orelse return error.BadEntry;
            _ = try said.list(try logm.takenFactName(a, r.source, r.name, route), rc);
        }
        // Its statements, and the markers of what they set going (withMarkers: the subscriptions
        // they fire; the thread itself is due by this step's own place-0 row).
        try rt.putStep(a, thread, rec.value(), try rt.withMarkers(a, thread, null, try saidItems(a, &said, &.{}, thread), &.{}, end.value()));
        rt.say("committed → {s} {s}", .{ short(a, thread), method });
        return thread;
    }

    /// What the kernel reads of the chain's status answer (kernel-app section 6; chain_status.zig), at
    /// CHECK and again at COMMIT: the answer's shape; its thread (the CID of the opening {kind:
    /// "thread", arrival: {answer: <the answer's link>}}: the same answer is one thread, handled once);
    /// the follow fact it names, read (a noted read: the write's condition) — absent: 403
    /// ERR_NOT_SUBSCRIBED; the body's version of what it speaks of (the transaction, or one of its
    /// outputs) not above the one the fact holds: 409 ERR_NOT_NEWER.
    const StatusRead = union(enum) {
        invalid: []const u8,
        thread: []const u8,
        refused: Refusal,
        ok: struct { name: []const u8, body: chain_status.Body, answer: []const u8, thread: []const u8, content: Value },
    };

    fn statusRead(a: std.mem.Allocator, store: Store, ans: Value) !StatusRead {
        if (ans != .map or !std.mem.eql(u8, Value.str(ans.get("from")) orelse "", "chain"))
            return .{ .invalid = "check: an answer is {from: \"chain\", name: \"kernel/chain/tx/<txid hex>\", body}" };
        const name = Value.str(ans.get("name")) orelse return .{ .invalid = "check: an answer names the follow fact it is for" };
        const body = chain_status.bodyOf(ans.get("body") orelse .null) orelse
            return .{ .invalid = "check: an answer's body is a status {txid, version, record, tx, vout?, proof?, spender?} (chain_status.zig)" };
        const hex = chain_status.hexOf(body.txid);
        if (!std.mem.eql(u8, name, try logm.chainTxFactName(a, &hex))) return .{ .invalid = "check: an answer's name is not the follow fact of its body's transaction" };
        const answer = try cbor.cidOfValue(a, ans);
        const thread = try cbor.cidOfValue(a, try statusOpening(a, store, answer));
        if (try lastStepIn(a, store, thread)) |_| return .{ .thread = thread };
        const held = (try latestFact(a, store, name)) orelse
            return .{ .refused = refusal(403, "ERR_NOT_SUBSCRIBED", try std.fmt.allocPrint(a, "{s}: the instance does not follow the transaction", .{name})) };
        const content = (try store.get(a, held)) orelse return error.NotFound;
        const had = chain_status.heldVersion(content, body.vout);
        if (body.version <= had) return .{ .refused = refusal(409, "ERR_NOT_NEWER", try std.fmt.allocPrint(a, "{s}: version {d} is not after the one followed ({d})", .{ name, body.version, had })) };
        return .{ .ok = .{ .name = name, .body = body, .answer = answer, .thread = thread, .content = content } };
    }

    /// A status answer's thread opening: {kind: "thread", arrival: {answer: <its link>}}.
    fn statusOpening(a: std.mem.Allocator, store: Store, answer: []const u8) !Value {
        var arr = cbor.MapBuilder.init(a);
        try arr.put("answer", cbor.cidv(answer));
        return openingFor(a, store, null, arr.value());
    }

    /// CHECK of the chain's status answer (kernel-app section 6; plan-ka-chain 2.5): the kernel's own
    /// check, no row and no app check — statusRead, then the proof, verified by the kernel itself
    /// (chain_status.verify) → else 422 ERR_PROOF. READY: {kind: "ready", arrival: "answer", time,
    /// record: <the answer>, state: <the follow fact's new content>, fuel: 0}.
    fn statusCheck(a: std.mem.Allocator, store: Store, ans: Value, time: Value) !CheckOut {
        const s = switch (try statusRead(a, store, ans)) {
            .invalid => |why| return .{ .invalid = why },
            .thread => |t| return .{ .thread = t },
            .refused => |x| return .{ .refused = x },
            .ok => |x| x,
        };
        if (try chain_status.verify(a, s.body)) |why|
            return .{ .refused = refusal(422, "ERR_PROOF", try std.fmt.allocPrint(a, "{s}: {s}", .{ s.name, why })) };
        var m = cbor.MapBuilder.init(a);
        try m.put("kind", cbor.string("ready"));
        try m.put("arrival", cbor.string("answer"));
        try m.put("time", time);
        try m.put("record", ans);
        try m.put("state", try chain_status.next(a, s.content, s.body, s.answer));
        try m.put("fuel", cbor.int(0));
        return .{ .ready = m.value() };
    }

    /// COMMIT of a status answer's READY: ONE step, in one write (plan-ka-chain M-2) — the thread
    /// statusRead names, opened and ended by it: method `kernel.chain`, it states the follow fact's
    /// new content (made again here from the answer and the fact as read, chain_status.next; its `last`
    /// the answer, a block of the write) and ends done. Its conditions are what CHECK read (the
    /// follow fact's version among them): a status that committed between them refuses this write
    /// (`again`), and CHECK again answers ERR_NOT_NEWER or a fresh READY. The same answer committed
    /// already: its thread, nothing written.
    fn statusCommit(rt: *Runtime, a: std.mem.Allocator, ready: Value) !CommitOut {
        const time = ready.get("time") orelse return .{ .invalid = "commit: no time" };
        const at = logm.stampOf(time) orelse return .{ .invalid = "commit: time is [sec, nsec]" };
        const ans = ready.get("record") orelse return .{ .invalid = "commit: no record" };
        const s = switch (try statusRead(a, rt.store, ans)) {
            .invalid => |why| return .{ .invalid = why },
            .thread => |t| return .{ .thread = t },
            .refused => |x| return .{ .refused = x },
            .ok => |x| x,
        };
        const t = rt.statusStep(a, s, ans, at) catch |err| blk: {
            rt.failed = err;
            break :blk null;
        };
        rt.save();
        if (rt.failed) |err| {
            if (rt.lostGuard()) return .{ .again = .store };
            return .{ .failed = .{ .err = err } };
        }
        const r = try rt.answerOf(a, t.?);
        return .{ .committed = .{ .thread = t.?, .state = r.state } };
    }

    fn statusStep(rt: *Runtime, a: std.mem.Allocator, s: @FieldType(StatusRead, "ok"), ans: Value, at: syscalls.Stamp) !?[]const u8 {
        if (!std.mem.eql(u8, try rt.store.put(a, ans), s.answer)) return error.BadEntry;
        const thread = try rt.store.put(a, try statusOpening(a, rt.store, s.answer));
        if (!std.mem.eql(u8, thread, s.thread)) return error.BadEntry;
        var said = program.Said.init(a);
        _ = try said.list(s.name, try rt.store.put(a, try chain_status.next(a, s.content, s.body, s.answer)));
        const end = try rt.doneEnd(a, .{ .map = &.{} });
        var rec = cbor.MapBuilder.init(a);
        try rec.put("at", cbor.int(at.ms()));
        try rec.put("method", cbor.string("kernel.chain"));
        try rec.put("launched", .{ .array = &.{} });
        try rec.put("end", end);
        try rec.put("fuel", cbor.int(0));
        try rt.putStep(a, thread, rec.value(), try rt.withMarkers(a, thread, null, try saidItems(a, &said, &.{}, thread), &.{}, end));
        rt.say("committed → {s} kernel.chain {s}", .{ short(a, thread), s.name });
        return thread;
    }

    /// THE FOLLOW FACT (kernel-app section 6; the chain stage's ruling R1): `kernel/chain/tx/<txid
    /// hex>` — submitting is following. Not a service request: the chain is part of the host
    /// interface. Stated by the step that carries the chain's half (a route's admitting step, for
    /// kernel.beef and its app checks' `submit`s; a step, for its own `submit`s: plan-ka-chain 8),
    /// and only when the instance does not follow the transaction yet (that read is noted: a
    /// condition of the write), so a version the status handler wrote is never set back. Its first
    /// content is the chain's pass: {txid (hex), version (of the chain's `chain/tx/<txid>`),
    /// status}; the chain's status handler (kernel.chain) restates it. The same content twice in one
    /// step is listed once (program.Said). `tx`: {txid: bytes(32) display order, version, status}
    /// (door.tx, READY.follow, a step's pass).
    fn followStatement(rt: *Runtime, a: std.mem.Allocator, said: *program.Said, tx: Value) !void {
        const txid = Value.bytesOf(tx.get("txid")) orelse return error.BadEntry;
        if (txid.len != 32) return error.BadEntry;
        const hex = std.fmt.bytesToHex(txid[0..32].*, .lower);
        const name = try logm.chainTxFactName(a, &hex);
        if (try latestFact(a, rt.store, name)) |_| return;
        var m = cbor.MapBuilder.init(a);
        try m.put("txid", cbor.string(try a.dupe(u8, &hex)));
        try m.put("version", tx.get("version") orelse return error.BadEntry);
        try m.put("status", tx.get("status") orelse return error.BadEntry);
        _ = try said.list(name, try rt.store.put(a, m.value()));
    }

    /// A thread's opening (kernel-app stage 1): {kind: "thread", program?, class?, arrival} — the
    /// program and class of the row's handler when it names one of its app now (a kernel
    /// command's, or a handler naming none: neither), and what caused it (`arrival`).
    fn openingFor(a: std.mem.Allocator, store: Store, row: ?dispatch.Row, arrival: Value) !Value {
        var o = cbor.MapBuilder.init(a);
        try o.put("kind", cbor.string("thread"));
        if (row) |r| if (r.op == null) if (r.handler) |h| if (try resolveFn(a, store, h)) |f| {
            try o.put("program", cbor.cidv(f.program));
            try o.put("class", cbor.string(f.func));
        };
        try o.put("arrival", arrival);
        return o.value();
    }

    /// Kernel-app stage 1: a request's thread — the CID of its opening {kind, program?, class?,
    /// arrival: {request: <the content hash of the record as received, bytes>}}. What runs and what
    /// caused it, nothing else: the same request to the same handler is the same thread, known at
    /// CHECK before any check runs. Bytes, not a link: a record a check rewrote is not stored as
    /// received (KF3); the stored one is the entry's, carried by the thread's step records.
    fn requestThread(a: std.mem.Allocator, store: Store, rc: []const u8, row: dispatch.Row) ![]const u8 {
        var arr = cbor.MapBuilder.init(a);
        try arr.put("request", .{ .bytes = rc });
        return cbor.cidOfValue(a, try openingFor(a, store, row, arr.value()));
    }

    /// The replay key a signed request's entry is admitted once by (WP-K12: `door.unique`, the CID
    /// of what its signature covers; an entry logged before it: `door.received`, else the record the
    /// entry names). A content-proven arrival: none.
    fn uniqueOf(request: ?[]const u8, d: Value) ?[]const u8 {
        const rc = request orelse return null;
        if (d != .map or Value.str(d.get("scheme")) == null) return null;
        if (Value.cidOf(d.get("unique"))) |u| return u;
        return Value.cidOf(d.get("received")) orelse rc;
    }

    // ------------------------------------------------------------ the loop

    /// What a due call did: the thread stepped (one step, one write), or nothing was to do.
    pub const DueOut = enum { stepped, nothing };

    /// A DUE CALL (kernel-app stage 3): the thread `t` runs its one next step, in a write of its own,
    /// when it is due — its newest step ends "continue now", or waits on threads that have all
    /// ended, or it has no step yet and a step named it (a launch, a subscription's firing); else
    /// nothing is done and nothing written (it ended, waits on a thread that has not ended, or is
    /// no thread). The kernel decides; the host only names the
    /// thread, told of a new `kernel/thread/<t>` statement. The write is opened before the call's
    /// first read: what it reads is what its step depends on. A write refused (a read it depends on
    /// changed) is dropped, the position taken in, and the decision made again.
    pub fn due(rt: *Runtime, t: []const u8, time: syscalls.Stamp) !DueOut {
        if (rt.failed) |err| return err;
        while (true) {
            var arena = std.heap.ArenaAllocator.init(rt.gpa);
            defer arena.deinit();
            const a = arena.allocator();
            try rt.store.begin();
            const runs = rt.dueRuns(a, t) catch |err| {
                rt.store.rollback();
                return err;
            };
            const r = runs orelse {
                rt.store.rollback();
                return .nothing;
            };
            last_error = "";
            rt.step(a, t, time, r.cont) catch |err| {
                // A kernel failure, not a handler's error: the write is not made and this kernel
                // writes nothing more; the thread stays due.
                rt.say("runtime: {s}", .{rt.errText(err)});
                rt.failed = err;
            };
            rt.save();
            if (rt.failed) |err| {
                if (rt.lostGuard()) continue;
                return err;
            }
            return .stepped;
        }
    }

    /// What a due call of `t` runs on, read in its open write: the continuation (a waiting thread's,
    /// all in); null: `t` is not due.
    fn dueRuns(rt: *Runtime, a: std.mem.Allocator, t: []const u8) !?struct { cont: ?Value } {
        const newest = try rt.store.events(a, .{ .name = try logm.threadFactName(a, t), .latest = true });
        if (newest.len == 0) return null;
        const prev = try rt.lastStepOf(a, t);
        const cont: ?Value = if (prev) |p| (if (endKind(p.rec) == .wait) try rt.allIn(a, p.rec) else null) else null;
        if ((try rt.nextMethod(a, t, prev, cont)) == null) return null;
        return .{ .cont = cont };
    }

    /// The write's end: committed; or (a failure, kept in `failed`, a
    /// condition lost) rolled back, nothing of it stated or answered.
    fn save(rt: *Runtime) void {
        if (rt.failed == null) rt.store.commit() catch |err| {
            rt.failed = err;
        };
        if (rt.failed) |err| {
            rt.store.rollback();
            if (err == error.ConditionLost)
                rt.say("runtime: the store found a condition of the write lost (what the write or its check read changed); nothing of this write is written", .{})
            else
                rt.say("runtime: the write failed: {s}; nothing of it is written; this kernel writes nothing more", .{@errorName(err)});
        }
    }

    /// Design 2b-2: after `save`, a write the store refused — a condition lost (what the write or its
    /// check read changed): it wrote nothing; what it did is dropped, the store as it holds it taken
    /// in (index.zig reload), and the kernel goes on. true: it was that (`failed` cleared).
    fn lostGuard(rt: *Runtime) bool {
        const err = rt.failed orelse return false;
        if (err != error.ConditionLost) return false;
        rt.failed = null;
        rt.store.reload() catch |e| {
            rt.failed = e;
            return false;
        };
        return true;
    }

    // The message of the error the entry being processed failed with.
    var last_error: []const u8 = "";
    fn errText(rt: *Runtime, err: anyerror) []const u8 {
        _ = rt;
        return if (last_error.len > 0) last_error else @errorName(err);
    }

    pub const RequestAnswer = struct { state: []const u8, answer: ?Answer = null };

    /// A thread's state and, ended, its answer (read from its latest step's end): its done value (a
    /// handler's {status, type?, headers?, body}; a kernel command's answer) when done, a 500 with
    /// its failure when failed (or done with no such answer). "new": it has no step; "waiting":
    /// it has not ended.
    pub fn answerOf(rt: *Runtime, a: std.mem.Allocator, thread: []const u8) !RequestAnswer {
        const l = (try rt.lastStepOf(a, thread)) orelse return .{ .state = "new" };
        return rt.answerIn(a, l.rec);
    }

    /// The state and answer a step's kernel part (`rec`, its end) gives its thread.
    fn answerIn(rt: *Runtime, a: std.mem.Allocator, rec: Value) !RequestAnswer {
        switch (endKind(rec)) {
            .done => {
                const v = try rt.endValue(a, rec, "done");
                return .{ .state = "finished", .answer = Answer.ofValue(v) orelse try errAnswer(a, 500, "the handler finished with no {status, body} as its done value") };
            },
            .failed => {
                const f = try rt.endValue(a, rec, "failed");
                return .{ .state = "errored", .answer = try errAnswer(a, 500, Value.str(f.get("message")) orelse "errored") };
            },
            else => return .{ .state = "waiting" },
        }
    }

    /// Part B: the write's step handed to the store (stepPut), which settles it at the commit —
    /// {thread, facts: [{name, id}] (its statements and markers, place = index + 1), ended (its end
    /// is done or failed), client? (a request thread's ending step: the answer its client is given,
    /// {status, type?, headers?, body}), kernel: <its kernel part `rec`, put>}. No tick, no parent.
    fn putStep(rt: *Runtime, a: std.mem.Allocator, t: []const u8, rec: Value, facts: []const Value) !void {
        var m = cbor.MapBuilder.init(a);
        try m.put("thread", cbor.cidv(t));
        try m.put("facts", .{ .array = @constCast(facts) });
        const ended = switch (endKind(rec)) {
            .done, .failed => true,
            else => false,
        };
        try m.put("ended", .{ .bool = ended });
        if (ended and try rt.isRequestThread(a, t)) {
            const ans = (try rt.answerIn(a, rec)).answer.?;
            try m.put("client", cbor.cidv(try rt.store.put(a, try ans.value(a))));
        }
        try m.put("kernel", cbor.cidv(try rt.store.put(a, rec)));
        try rt.store.stepPut(m.value());
    }

    /// Whether `t` is a request thread (its opening's arrival is a request): its ending step names
    /// its client's answer. A signing thread is not one.
    fn isRequestThread(rt: *Runtime, a: std.mem.Allocator, t: []const u8) !bool {
        const o = try rt.getOrNotFound(a, t);
        const arr = o.get("arrival") orelse return false;
        return arr.get("request") != null;
    }

    /// The last 8 hex digits of a key's bytes, for log lines.
    fn shortKey(k: []const u8) []const u8 {
        const S = struct {
            threadlocal var bufs: [4][8]u8 = undefined;
            threadlocal var next: usize = 0;
        };
        if (k.len < 4) return "?";
        const hex = std.fmt.bytesToHex(k[k.len - 4 ..][0..4].*, .lower);
        const buf = &S.bufs[S.next % 4];
        S.next +%= 1;
        buf.* = hex;
        return buf;
    }

    // ------------------------------------------------------------ the kernel's operations (SPEC 3)

    /// A request at a kernel row: the kernel itself performs it and RETURNS DATA. It is checked
    /// before its entry exists — at CHECK (kernelOpProblem): a refusal is 400 ERR_KERNEL_OP with the
    /// reason, nothing written; an early refusal that promises nothing. The entry opens a thread; its
    /// step `kernel.<op>` decides: what the state decides (kernelOpState) read again over the state
    /// the step reads, before anything is stated (each read a condition of its write: a write that
    /// lost a read is refused and the step runs again) — refused, it states nothing and ends done
    /// with that same refusal as its client's answer (refusalAnswer); else it performs the operation
    /// under the entry and ends done with the answer. What can fail comes first — the reads,
    /// the step's statements (a head, a grant, the claim: `said`), the answer (kernelOp) and its
    /// end; nothing is written directly. The body is the
    /// payload's body, dag-cbor. The row's role gated the sender already (root; the claim: user).
    ///   objects   {records: [{cid, bytes}], root?} → {done: {stored, main?}}: each block stored
    ///             under its CID (hash-checked); `root` becomes `main` if the instance has none
    ///             (`root` one of the records, or in the store): `kernel/head/main` stated
    ///   head      {name, tree | root} → {done: {name, tree}}: the head moved to the record,
    ///             `kernel/head/<name>` stated when it changes (heads.zig)
    ///   route     {op: "add" | "remove", row} → {done: {op, changed}}: the row stated when it
    ///             changes (dispatch.zig: `kernel/route/…`); a claim row is refused while root is held
    ///   grant     {op, role, principal} | {op, calls: {caller, callee, name}} | {op, service:
    ///             {caller, service}} → {done: {changed}}: the grant stated when it changes
    ///             (grants.zig: `kernel/grant/…`, `kernel/call/…`, `kernel/service/…`)
    ///   claim     {handle?, domain?} → {done: {root: <the claimant>}}: in one step, root granted to
    ///             the sender (`kernel/grant/root/<key, hex>`), `kernel/claim` → the claim's entry,
    ///             the claim's own row's removal stated. Refused when root is held already.
    ///   reject    {txid, reason} → {done: {txid, reason}}: a rejection of a held transaction, only in
    ///             the chain instance (rejectHere, rejectCheck at CHECK); its recording, the chain's
    ///             part, went on the entry's own write at COMMIT: the step writes nothing more.
    ///   fuel      {compiler: <bytes: a raw CID>} → {done: {compiler, changed}}: the fuel compiler the
    ///             instance's code is counted with, `kernel/fuel` stated when it changes (the next
    ///             step's code is counted with it; the kernel does not know which compilers hosts have)
    fn kernelOp(rt: *Runtime, a: std.mem.Allocator, op: []const u8, payload: Value, principal: ?[]const u8, entry: []const u8, row: dispatch.Row, said: *program.Said) !Value {
        const body = (try kernelOpBodyOf(a, payload)) orelse return error.Cbor;
        if (std.mem.eql(u8, op, "claim")) return rt.claim(a, principal.?, entry, row, said);
        if (std.mem.eql(u8, op, "reject")) return rejectDone(a, payload);
        return rt.kernelOpDone(a, op, body, said);
    }

    /// An answer's done value as the request thread's: {status, type, body: {done: <value>}}.
    fn kernelAnswer(a: std.mem.Allocator, done: Value) !Answer {
        var m = cbor.MapBuilder.init(a);
        try m.put("done", done);
        return .{ .status = 200, .type = "application/cbor", .body = try cbor.encode(a, m.value()) };
    }

    /// A refusal as its client is answered (status, code, reason): the body the host answers a
    /// CHECK refusal with (gohost/front/reply.go writeRefusal: JSON {status: "error", code,
    /// description}), so a refusal made in the operation's step reads as the same refusal.
    fn refusalAnswer(a: std.mem.Allocator, status: i128, code: []const u8, reason: []const u8) !Answer {
        const body = try std.fmt.allocPrint(a, "{{\"status\":\"error\",\"code\":{s},\"description\":{s}}}", .{ try json.quoted(a, code), try json.quoted(a, reason) });
        return .{ .status = status, .type = "application/json", .body = body };
    }

    /// A rejection's answer, {txid, reason} (its body, checked at CHECK).
    fn rejectDone(a: std.mem.Allocator, payload: Value) !Value {
        const b = switch (try rejectBody(a, payload)) {
            .bad => return error.Cbor,
            .ok => |b| b,
        };
        var m = cbor.MapBuilder.init(a);
        try m.put("txid", cbor.string(b.txid_hex));
        try m.put("reason", cbor.string(b.reason));
        return m.value();
    }

    /// A kernel operation's body: the payload's body, dag-cbor (empty: {}); null when it is not.
    fn kernelOpBodyOf(a: std.mem.Allocator, payload: Value) !?Value {
        const raw = Value.bytesOf(payload.get("body")) orelse "";
        if (raw.len == 0) return .{ .map = &.{} };
        return cbor.decode(a, raw) catch |err| switch (err) {
            error.OutOfMemory => return error.OutOfMemory,
            else => return null,
        };
    }

    /// Why a kernel operation is refused over `store` as it stands, or null (read only): every
    /// refusal the operation has — its body's shape (kernelOpShape), then what the state decides
    /// (kernelOpState). CHECK runs it: an early refusal that promises nothing; the operation's step
    /// runs kernelOpState again over the state it reads, and decides.
    pub fn kernelOpProblem(a: std.mem.Allocator, store: Store, op: []const u8, payload: Value, principal: ?[]const u8, row: dispatch.Row) !?[]const u8 {
        _ = row;
        if (try kernelOpShape(a, op, payload, principal)) |why| return why;
        return kernelOpState(a, store, op, (try kernelOpBodyOf(a, payload)).?, null);
    }

    /// A kernel operation's refusals that no state changes (its body, its sender: the request as
    /// signed), or null. CHECK only.
    fn kernelOpShape(a: std.mem.Allocator, op: []const u8, payload: Value, principal: ?[]const u8) !?[]const u8 {
        const body = (try kernelOpBodyOf(a, payload)) orelse return "the body is not dag-cbor";
        if (std.mem.eql(u8, op, "claim")) {
            const sender = principal orelse return "no proven sender";
            if (body != .map) return "the body is not a map";
            if (!logm.isKey(sender)) return "the sender is not an identity key: the claimant is the claim's sender";
            return null;
        }
        if (body != .map) return "the body is not a map";
        if (std.mem.eql(u8, op, "objects")) {
            const records = body.get("records") orelse return try std.fmt.allocPrint(a, "want {{records: [{{cid, bytes}}], root?}}", .{});
            if (records != .array) return "records: not a list";
            for (records.array, 0..) |r, i| {
                const c = Value.cidOf(r.get("cid")) orelse return try std.fmt.allocPrint(a, "record {d}: cid is not a CID", .{i});
                const bytes = Value.bytesOf(r.get("bytes")) orelse return try std.fmt.allocPrint(a, "record {d}: bytes: not bytes", .{i});
                if (!cidm.hashMatches(c, bytes)) return try std.fmt.allocPrint(a, "record {d}: bytes do not hash to {s}", .{ i, fmtCid(a, c) });
            }
            if (body.get("root")) |x| if (x != .null) {
                if (Value.cidOf(x) == null) return "root: not a CID";
            };
            return null;
        }
        if (std.mem.eql(u8, op, "head")) {
            const name = Value.str(body.get("name")) orelse return try std.fmt.allocPrint(a, "want {{name, tree}}", .{});
            _ = Value.cidOf(body.get("tree")) orelse Value.cidOf(body.get("root")) orelse return try std.fmt.allocPrint(a, "want {{name, tree}}", .{});
            if (!heads.isHeadName(name)) return try std.fmt.allocPrint(a, "bad head name {s}", .{try json.quoted(a, name)});
            if (std.mem.eql(u8, name, "grants")) return try std.fmt.allocPrint(a, "the head {s} is the kernel's own (the grants; the `grant` operation changes them)", .{"grants"});
            // R38 where root installs an app at runtime, as the image build does: no app takes a
            // reserved name (`kernel`'s facts are the kernel's own, design 2d).
            if (std.mem.endsWith(u8, name, "/app")) for (bm.reserved_names) |r| if (std.mem.eql(u8, name[0 .. name.len - 4], r))
                return try std.fmt.allocPrint(a, "the head {s}: {s} is the kernel's (no app takes a reserved name)", .{ name, r });
            return null;
        }
        if (std.mem.eql(u8, op, "route")) {
            const what = Value.str(body.get("op")) orelse return try std.fmt.allocPrint(a, "want {{op: add|remove, row}}", .{});
            if (!std.mem.eql(u8, what, "add") and !std.mem.eql(u8, what, "remove")) return try std.fmt.allocPrint(a, "op {s}: add or remove", .{try json.quoted(a, what)});
            const r = body.get("row") orelse return try std.fmt.allocPrint(a, "want {{op: add|remove, row}}", .{});
            if (try dispatch.problem(a, r)) |bad| return try std.fmt.allocPrint(a, "row: {s}", .{bad});
            return null;
        }
        if (std.mem.eql(u8, op, "grant")) {
            const what = Value.str(body.get("op")) orelse return try std.fmt.allocPrint(a, "want {{op: add|remove, role, principal}}, {{op, calls: {{caller, callee, name}}}} or {{op, service: {{caller, service}}}}", .{});
            if (!std.mem.eql(u8, what, "add") and !std.mem.eql(u8, what, "remove")) return try std.fmt.allocPrint(a, "op {s}: add or remove", .{try json.quoted(a, what)});
            if (body.get("calls")) |c| {
                const caller = Value.str(c.get("caller")) orelse "";
                const callee = Value.str(c.get("callee")) orelse "";
                const name = Value.str(c.get("name")) orelse "";
                if (!grants.isParty(caller)) return try std.fmt.allocPrint(a, "calls.caller {s}: an app's name", .{try json.quoted(a, caller)});
                if (!grants.isParty(callee)) return try std.fmt.allocPrint(a, "calls.callee {s}: an app's name", .{try json.quoted(a, callee)});
                if (!grants.isCallName(name)) return try std.fmt.allocPrint(a, "calls.name: 1 to {d} bytes of UTF-8 with no NUL (\"*\": any name)", .{grants.MAX_NAME});
            } else if (body.get("service")) |c| {
                const caller = Value.str(c.get("caller")) orelse "";
                const service = Value.str(c.get("service")) orelse "";
                if (!grants.isParty(caller)) return try std.fmt.allocPrint(a, "service.caller {s}: an app's name", .{try json.quoted(a, caller)});
                if (!grants.isService(service)) return try std.fmt.allocPrint(a, "service {s}: not a kernel service ({s})", .{ try json.quoted(a, service), try std.mem.join(a, ", ", &grants.services_known) });
            } else {
                const role = Value.str(body.get("role")) orelse return try std.fmt.allocPrint(a, "want {{op: add|remove, role, principal}}", .{});
                if (!grants.isGrantable(role)) return try std.fmt.allocPrint(a, "role {s}: root, or <app>.<role> (user and anyone are never granted)", .{try json.quoted(a, role)});
                if (grants.keyOf(a, body.get("principal")) == null) return "`principal` is not an identity key";
            }
            return null;
        }
        if (std.mem.eql(u8, op, "fuel")) {
            if (Value.bytesOf(body.get("compiler")) == null) return "want {compiler: <the fuel compiler's CID, bytes>}";
            return null;
        }
        return "no such operation";
    }

    /// A kernel operation's refusals that the state decides, over `store` (and `pending`: a step's
    /// own statements first), on a body kernelOpShape passed, or null (read only; in a step, each
    /// read a condition of its write): the claim while root is held; objects whose root is in
    /// neither its records nor the store while there is no `main`; a head's tree not in the store;
    /// a claim row added while root is held. CHECK runs it after kernelOpShape; the operation's
    /// step runs it first, before it states anything (plan-ka-onestep section 9).
    pub fn kernelOpState(a: std.mem.Allocator, store: Store, op: []const u8, body: Value, pending: ?program.Pending) !?[]const u8 {
        if (std.mem.eql(u8, op, "claim")) {
            if (try grants.hasRoot(a, store, pending)) return "root is held already: this instance is claimed";
            return null;
        }
        if (std.mem.eql(u8, op, "objects")) {
            const records = body.get("records").?;
            if (body.get("root")) |x| if (x != .null) {
                const t = Value.cidOf(x).?;
                if ((try heads.latest(a, store, pending, "main")) == null) {
                    const among = for (records.array) |r| {
                        if (std.mem.eql(u8, Value.cidOf(r.get("cid")).?, t)) break true;
                    } else false;
                    if (!among and !(try store.has(t))) return try std.fmt.allocPrint(a, "root {s} is not in the store", .{fmtCid(a, t)});
                }
            };
            return null;
        }
        if (std.mem.eql(u8, op, "head")) {
            const tree = Value.cidOf(body.get("tree")) orelse Value.cidOf(body.get("root")).?;
            if (!(try store.has(tree))) return try std.fmt.allocPrint(a, "tree {s} is not in the store", .{fmtCid(a, tree)});
            return null;
        }
        if (std.mem.eql(u8, op, "route")) {
            const what = Value.str(body.get("op")).?;
            const rr = dispatch.rowOf(body.get("row").?).?;
            if (std.mem.eql(u8, what, "add") and rr.op != null and std.mem.eql(u8, rr.op.?, "claim") and try grants.hasRoot(a, store, pending)) return "a claim row: root is held already (the claim grants root to a claimant of an unclaimed instance)";
            return null;
        }
        return null;
    }

    /// A kernel operation's answer (kernelOpState passed it in this step, over this state): what it
    /// reads, the blocks it stores (`objects`: content no fact names until a head does) and what the
    /// step states (`objects`' `main`, `head`, `route`, `grant`); nothing else written.
    fn kernelOpDone(rt: *Runtime, a: std.mem.Allocator, op: []const u8, body: Value, said: *program.Said) !Value {
        var out = cbor.MapBuilder.init(a);
        if (std.mem.eql(u8, op, "fuel")) {
            const compiler = Value.bytesOf(body.get("compiler")).?;
            const now = try fuelCompiler(a, rt.store, said.pending());
            const changed = now == null or !std.mem.eql(u8, now.?, compiler);
            if (changed) _ = try said.list(logm.FUEL_FACT, try rt.store.put(a, try logm.fuelFact(a, compiler)));
            rt.say("kernel fuel: {s}{s}", .{ fmtCid(a, compiler), if (changed) "" else " (no change)" });
            try out.put("compiler", .{ .bytes = compiler });
            try out.put("changed", .{ .bool = changed });
            return out.value();
        }
        if (std.mem.eql(u8, op, "objects")) {
            const records = body.get("records").?;
            for (records.array) |r| try rt.store.putBlock(Value.cidOf(r.get("cid")).?, Value.bytesOf(r.get("bytes")).?);
            rt.say("kernel objects: {d} record{s} stored", .{ records.array.len, if (records.array.len == 1) "" else "s" });
            try out.put("stored", cbor.int(records.array.len));
            if (body.get("root")) |x| if (Value.cidOf(x)) |t| if ((try heads.latest(a, rt.store, said.pending(), "main")) == null) {
                _ = try heads.set(a, rt.store, said, "main", t);
                rt.say("kernel objects: main → {s}", .{short(a, t)});
                try out.put("main", cbor.cidv(t));
            };
            return out.value();
        }
        if (std.mem.eql(u8, op, "head")) {
            const name = Value.str(body.get("name")).?;
            const tree = Value.cidOf(body.get("tree")) orelse Value.cidOf(body.get("root")).?;
            _ = try heads.set(a, rt.store, said, name, tree);
            rt.say("kernel head: {s} → {s} (owner {s})", .{ name, short(a, tree), heads.ownerOf(name) });
            try out.put("name", cbor.string(name));
            try out.put("tree", cbor.cidv(tree));
            return out.value();
        }
        if (std.mem.eql(u8, op, "route")) {
            const what = Value.str(body.get("op")).?;
            const row = body.get("row").?;
            const r = dispatch.rowOf(row).?;
            const changed = try dispatch.set(a, rt.store, said, what, row);
            rt.say("kernel route: {s} {s} {s}{s} → {s}{s}", .{ what, @tagName(r.kind), r.key, if (r.prefix) "*" else "", r.handler orelse "(no handler)", if (changed) "" else " (no change)" });
            try out.put("op", cbor.string(what));
            try out.put("changed", .{ .bool = changed });
            return out.value();
        }
        if (std.mem.eql(u8, op, "grant")) {
            const what = Value.str(body.get("op")).?;
            const held = std.mem.eql(u8, what, "add");
            var changed = false;
            if (body.get("calls")) |c| {
                // Call permissions: who may call whom under which name.
                const caller = Value.str(c.get("caller")).?;
                const callee = Value.str(c.get("callee")).?;
                const name = Value.str(c.get("name")).?;
                changed = try grants.set(a, rt.store, said, try logm.callFactName(a, caller, callee, name), held);
                rt.say("kernel grant: {s} calls {s} → {s} as {s}{s}", .{ what, caller, callee, try json.quoted(a, name), if (changed) "" else " (no change)" });
            } else if (body.get("service")) |c| {
                // A kernel service (the raw signer: "signer").
                const caller = Value.str(c.get("caller")).?;
                const service = Value.str(c.get("service")).?;
                changed = try grants.set(a, rt.store, said, try logm.serviceFactName(a, caller, service), held);
                rt.say("kernel grant: {s} service {s} to {s}{s}", .{ what, service, caller, if (changed) "" else " (no change)" });
            } else {
                const role = Value.str(body.get("role")).?;
                const key = grants.keyOf(a, body.get("principal")).?;
                changed = try grants.set(a, rt.store, said, try logm.grantFactName(a, role, key), held);
                rt.say("kernel grant: {s} {s} {s}{s}", .{ what, role, shortKey(key), if (changed) "" else " (no change)" });
            }
            try out.put("changed", .{ .bool = changed });
            return out.value();
        }
        return error.NoSuchOperation;
    }

    /// The claim (#89, #127, #143): root to the sender, the claim's row removed, in one step
    /// (kernelOpState passed it in this step, over this state: root not held). Stated: `kernel/grant/root/<the
    /// sender, hex>` {held: true}, `kernel/claim` → the claim's entry (its sender the claimant, its
    /// request's body the handle and domain it names), then the claim's own row's removal
    /// (`kernel/route/…`, dispatch.set).
    fn claim(rt: *Runtime, a: std.mem.Allocator, sender: []const u8, entry: []const u8, row: dispatch.Row, said: *program.Said) !Value {
        _ = try grants.set(a, rt.store, said, try logm.grantFactName(a, grants.ROOT, sender), true);
        _ = try said.list(logm.CLAIM_FACT, entry);
        _ = try dispatch.set(a, rt.store, said, "remove", row.value);
        rt.say("kernel claim: root {s}; the claim row removed", .{shortKey(sender)});
        var out = cbor.MapBuilder.init(a);
        try out.put("root", .{ .bytes = sender });
        return out.value();
    }

    // ------------------------------------------------------------ signing threads (design 6)

    /// Design 6: the verdict on the wallet's answer `got` (a result body, its shape checked) to the
    /// signing thread's request `q`, against the instance's key `key` (`kernel/identity`) — what the
    /// kernel can establish with no private key: a signature or a key under counterparty anyone,
    /// checked against the instance's key (BRC-42 anyone) — `verified` or `failed`; any other answer
    /// (a derivation with self or another party, encrypt, decrypt, an HMAC) — `host`, recorded as the
    /// host's wallet's answer.
    fn signVerdict(a: std.mem.Allocator, key: []const u8, q: brc100.Request, got: []const u8) !SignVerdict {
        if (q.op != .create_signature and q.op != .get_public_key) return .host;
        if (key.len != 33) return .host;
        if (brc100.party(q.op, q.counterparty, key[0..33].*) != .anyone) return .host;
        const anyone = bsvz.wallet.proto_wallet.ProtoWallet.anyone();
        const instance: bsvz.primitives.key_deriver.Counterparty = .{ .type_ = .other, .public_key = bsvz.primitives.ec.PublicKey.fromSec1(key) catch return .failed };
        const protocol: bsvz.primitives.key_deriver.Protocol = .{ .security_level = q.level, .name = q.protocol };
        if (q.op == .get_public_key) {
            const want = anyone.getPublicKey(a, .{ .protocol = protocol, .key_id = q.key_id, .counterparty = instance, .for_self = !(q.for_self orelse false) }) catch |e| return if (e == error.OutOfMemory) e else .failed;
            return if (std.mem.eql(u8, &want.toCompressedSec1(), got)) .verified else .failed;
        }
        anyone.verifySignature(a, .{ .protocol = protocol, .key_id = q.key_id, .counterparty = instance, .data = if (q.hash == null) (q.data orelse "") else null, .hash_to_directly_verify = q.hash, .signature = got }) catch |e| return if (e == error.OutOfMemory) e else .failed;
        return .verified;
    }

    /// Design 6 (kernel-app stage 8): a signing thread's one step, `kernel.sign` — its request (the
    /// origin's `sign` frame) asked of the instance's wallet mid-step (Peers.wallet; none, or its
    /// failure, is the host's: error.NoWallet — the call fails, nothing is written, the thread stays
    /// due). It ends done with {frame: <the
    /// wallet's result frame>, check: <the verdict>}, or failed (cant-do) with the wallet's error,
    /// when the answer is no result of the call, or when the kernel found it is not the instance's.
    /// It states nothing.
    fn signStep(rt: *Runtime, a: std.mem.Allocator, thread: []const u8) !Ran {
        const o = try rt.getOrNotFound(a, thread);
        const frame = Value.bytesOf(o.get("sign")) orelse return error.BadEntry;
        const q = brc100.decode(frame) catch return error.BadEntry;
        const self = (try selfOf(a, rt.store, null)) orelse return error.NoFirstStep;
        const ask = rt.peers.wallet orelse return error.NoWallet;
        // The step's random stream (KA §4, the one rule): the thread and its step before it — none,
        // the signing thread's one step being its first. During the wallet call the host's wallet
        // may draw from it (encrypt's number, plan-ka-signer 3): a rerun draws the same bytes.
        var stream = syscalls.Entropy.seeded(thread, "");
        rt.drawing = &stream;
        defer rt.drawing = null;
        const answer = ask(rt.peers.ctx, a, frame) catch |err| {
            if (err == error.OutOfMemory) return err;
            rt.say("{s} signing: the host's wallet failed: {s}", .{ short(a, thread), @errorName(err) });
            return error.NoWallet;
        };
        const got = switch (brc100.result(answer)) {
            .failed => |m| {
                rt.say("{s} signing → failed (the wallet's error)", .{short(a, thread)});
                return .{ .end = try rt.failedEnd(a, "cant-do", m) };
            },
            .ok => |b| b,
        };
        if (!brc100.resultShape(q.op, got)) {
            rt.say("{s} signing → failed (no result of call {d})", .{ short(a, thread), @intFromEnum(q.op) });
            return .{ .end = try rt.failedEnd(a, "cant-do", try std.fmt.allocPrint(a, "the wallet's answer is not a result of call {d}", .{@intFromEnum(q.op)})) };
        }
        const verdict = try signVerdict(a, self.identity, q, got);
        if (verdict == .failed) {
            rt.say("{s} signing → failed (failed)", .{short(a, thread)});
            return .{ .end = try rt.failedEnd(a, "cant-do", "the answer does not verify against the instance's key") };
        }
        var res = cbor.MapBuilder.init(a);
        try res.put("frame", .{ .bytes = answer });
        try res.put("check", cbor.string(@tagName(verdict)));
        rt.say("{s} signing → done ({s})", .{ short(a, thread), @tagName(verdict) });
        return .{ .end = try rt.doneEnd(a, res.value()) };
    }

    // ------------------------------------------------------------ kernel steps

    /// What a step's body leaves (an app's or the kernel's): its statements (items {name, value:
    /// <link>}), the openings of the threads it launched, the vars block it leaves, its end, the fuel
    /// it used, its stderr block.
    const Ran = struct {
        stated: []const Value = &.{},
        launched: []const []const u8 = &.{},
        vars: ?[]const u8 = null,
        end: Value,
        fuel: u64 = 0,
        stderr: ?[]const u8 = null,
    };

    /// An end `{done: <link to v>}`.
    fn doneEnd(rt: *Runtime, a: std.mem.Allocator, v: Value) !Value {
        var end = cbor.MapBuilder.init(a);
        try end.put("done", cbor.cidv(try rt.store.put(a, v)));
        return end.value();
    }

    /// An end `{failed: <link to {kind, message}>}`.
    fn failedEnd(rt: *Runtime, a: std.mem.Allocator, kind: []const u8, message: []const u8) !Value {
        var em = cbor.MapBuilder.init(a);
        try em.put("kind", cbor.string(kind));
        try em.put("message", cbor.string(message));
        var end = cbor.MapBuilder.init(a);
        try end.put("failed", cbor.cidv(try rt.store.put(a, em.value())));
        return end.value();
    }

    /// An end `{continue: {wait: [<threads>], method}}`.
    fn continueEnd(a: std.mem.Allocator, wait: []const []const u8, method: []const u8) !Value {
        const ws = try a.alloc(Value, wait.len);
        for (wait, ws) |w, *x| x.* = cbor.cidv(w);
        var c = cbor.MapBuilder.init(a);
        try c.put("wait", .{ .array = ws });
        try c.put("method", cbor.string(method));
        var end = cbor.MapBuilder.init(a);
        try end.put("continue", c.value());
        return end.value();
    }

    /// A kernel step (method `kernel.<act>`: no program, fuel 0) of a thread, on what it carries (its
    /// request and door) — (the first step, `kernel.genesis`, is firstStep's). It lists what it states
    /// in its `said` (program.Said, as an app step does) and reads it first; it writes nothing
    /// directly (blocks only):
    ///   kernel.<op>      a kernel command's (objects, head, route, grant, claim, reject, fuel):
    ///                    kernelOpState, then kernelOp — ends done with its answer, {status, type,
    ///                    body}, or with the refusal the state decided (nothing stated);
    ///   kernel.sign      a signing thread's one step (signStep): the wallet asked — ends done with
    ///                    {frame, check: <the verdict>}, or failed (cant-do).
    fn kernelStep(rt: *Runtime, a: std.mem.Allocator, thread: []const u8, method: []const u8, prev: ?Step, carried: Carried) !Ran {
        if (std.mem.eql(u8, method, "kernel.sign")) return rt.signStep(a, thread);
        var said = program.Said.init(a);
        const door = carried.door_value;
        if (door == .null) return error.BadEntry;
        const pkg = try rt.getOrNotFound(a, carried.request orelse return error.BadEntry);
        const payload = pkg.get("payload") orelse .null;
        if (!std.mem.startsWith(u8, method, "kernel.")) return error.NoSuchOperation;
        const op = method["kernel.".len..];
        const row = (try rt.doorRow(a, door)) orelse return error.BadEntry;
        // M5: what the operation names as its admission (`kernel/claim`) is the admitting step's
        // kernel part — the thread's step before this one.
        const admitting = Value.cidOf((prev orelse return error.BadEntry).settled.get("kernel")) orelse return error.BadStep;
        // The step decides (plan-ka-onestep section 9): what the state decides, read here before
        // anything is stated (each read a condition of this step's write). Refused: nothing stated,
        // the thread done with CHECK's own refusal as its client's answer.
        const body = (try kernelOpBodyOf(a, payload)) orelse return error.Cbor;
        if (try kernelOpState(a, rt.store, op, body, said.pending())) |why| {
            rt.say("{s} kernel {s} → refused: {s}", .{ short(a, thread), op, why });
            return .{ .end = try rt.doneEnd(a, try (try refusalAnswer(a, 400, "ERR_KERNEL_OP", why)).value(a)) };
        }
        const done = try rt.kernelOp(a, op, payload, Value.bytesOf(door.get("principal")), admitting, row, &said);
        const end = try rt.doneEnd(a, try (try kernelAnswer(a, done)).value(a));
        return .{ .stated = try saidItems(a, &said, &.{}, thread), .end = end };
    }

    /// A step's `stated` (its record's): what it stated (`said`), in order, then one
    /// `kernel/await/<S>` for each thread its wait names, in the wait's order (the value: the
    /// waiting thread's opening, `origin`).
    fn saidItems(a: std.mem.Allocator, said: *const program.Said, waits: []const []const u8, origin: []const u8) ![]Value {
        const fs = said.facts.items;
        const items = try a.alloc(Value, fs.len + waits.len);
        for (fs, 0..) |f, i| items[i] = try logm.itemValue(a, .{ .name = f.name, .value = f.record });
        for (waits, 0..) |s, i| items[fs.len + i] = try logm.itemValue(a, .{ .name = try logm.awaitFactName(a, s), .value = origin });
        return items;
    }

    /// What a step or call records when the instance declares no fuel compiler.
    pub const NO_FUEL_COMPILER = "no fuel compiler is declared (kernel/fuel)";

    /// Kernel-app fuel stage: the fuel compiler the instance declares — its newest `kernel/fuel`
    /// (`pending`: a step's own statements first) — or null: none declared.
    pub fn fuelCompiler(a: std.mem.Allocator, store: Store, pending: ?program.Pending) !?[]const u8 {
        const rows = try program.eventsRows(a, store, .{ .name = logm.FUEL_FACT, .latest = true }, pending);
        if (rows.len == 0) return null;
        const v = (try store.get(a, rows[rows.len - 1].record)) orelse return error.NotFound;
        return logm.compilerOf(v) orelse error.BadFuelFact;
    }

    /// The genesis's step (kernel.genesis): the record read and checked, the system tree and an
    /// image's installed apps (`<app>/app`, the app records) found in the store, then stated
    /// (`said`): the starting grants, call permissions, kernel services and route table, then the
    /// system tree as `main` and each of `heads` (`kernel/head/<name>`, heads.zig), then the fuel
    /// compiler the kernel declares (`kernel/fuel`), then the instance's self (kernel-app stage 4:
    /// `kernel/identity`, `kernel/handle`, `kernel/defaults` when the image has defaults — read
    /// from these facts from then on, never from the record). Nothing written.
    fn genesisStates(rt: *Runtime, a: std.mem.Allocator, gc: []const u8, said: *program.Said) !void {
        const bytes = (try rt.store.bytes(rt.life.allocator(), gc)) orelse return error.NotFound;
        const g = cbor.decode(a, bytes) catch return error.Cbor;
        if (!logm.isGenesis(g)) return rt.failf(a, "the genesis record is malformed", .{});
        // A system tree (issue #4): the loader pre-filled its objects; `main` starts there.
        if (Value.cidOf(g.get("tree"))) |tree| if (!(try rt.store.has(tree)))
            return rt.failf(a, "the genesis tree {s} is not in the store", .{fmtCid(a, tree)});
        // #141: an image's installed apps — `<app>/app` (the app record) — their records pre-filled by the loader.
        if (g.get("heads")) |hs| for (hs.map) |h| {
            const root = Value.cidOf(h.value).?;
            if (!(try rt.store.has(root))) return rt.failf(a, "the genesis head {s}'s record {s} is not in the store", .{ h.key, fmtCid(a, root) });
        };
        // The starting grants (who builds the image decides what they hold).
        var granted: usize = 0;
        if (g.get("grants")) |gs| for (gs.map) |e2| for (e2.value.array) |k| {
            if (try grants.set(a, rt.store, said, try logm.grantFactName(a, e2.key, Value.bytesOf(k).?), true)) granted += 1;
        };
        // Call permissions (grants.zig): the genesis's approvals and kernel services, stated at birth like any grant.
        if (g.get("calls")) |cs| if (cs == .map) for (cs.map) |byc| if (byc.value == .map) for (byc.value.map) |byt| {
            if (Value.str(byt.value)) |nm| {
                _ = try grants.set(a, rt.store, said, try logm.callFactName(a, byc.key, byt.key, nm), true);
            } else if (byt.value == .array) for (byt.value.array) |x| if (Value.str(x)) |nm| {
                _ = try grants.set(a, rt.store, said, try logm.callFactName(a, byc.key, byt.key, nm), true);
            };
        };
        if (g.get("services")) |sv| if (sv == .map) for (sv.map) |se| if (se.value == .array) for (se.value.array) |x| if (Value.str(x)) |svc| {
            _ = try grants.set(a, rt.store, said, try logm.serviceFactName(a, se.key, svc), true);
        };
        // The starting route table (dispatch.zig: `kernel/route/…`), each row in order.
        const rows = g.get("routes").?.array;
        for (rows) |r| _ = try dispatch.set(a, rt.store, said, "add", r);
        rt.say("genesis: {s}, {d} routes, {d} grant{s}{s}", .{ Value.str(g.get("handle")).?, rows.len, granted, if (granted == 1) "" else "s", if (try grants.hasRoot(a, rt.store, said.pending())) "" else " (no root)" });
        // The system tree as `main`, then each of `heads` (an image's installed apps).
        if (Value.cidOf(g.get("tree"))) |tree| {
            _ = try heads.set(a, rt.store, said, "main", tree);
            rt.say("genesis: main → {s} (system tree)", .{short(a, tree)});
        }
        if (g.get("heads")) |hs| for (hs.map) |h| {
            const root = Value.cidOf(h.value).?;
            _ = try heads.set(a, rt.store, said, h.key, root);
            rt.say("genesis: {s} → {s}", .{ h.key, short(a, root) });
        };
        // Kernel-app fuel stage: the fuel compiler this kernel declares (its build-time constant).
        _ = try said.list(logm.FUEL_FACT, try rt.store.put(a, try logm.fuelFact(a, fuel_compiler.cid)));
        // Kernel-app stage 4: the instance's self, last (every fact above keeps its place).
        _ = try said.list(logm.IDENTITY_FACT, try rt.store.put(a, try logm.identityFact(a, Value.bytesOf(g.get("identity")).?)));
        _ = try said.list(logm.HANDLE_FACT, try rt.store.put(a, try logm.handleFact(a, Value.str(g.get("handle")).?)));
        if (g.get("defaults")) |d| _ = try said.list(logm.DEFAULTS_FACT, try rt.store.put(a, d));
    }

    // ------------------------------------------------------------ facts heard (0.5.2: on)

    /// Kernel-app stage 3: a step's statements, then the MARKERS it states after them — for each
    /// thread the step creates or makes due, that thread's own name `kernel/thread/<it>` naming its
    /// opening (a statement at a place > 0; the thread's own steps are its place-0 rows). Nothing
    /// runs here: the host, told of the statement, calls `due` for the thread, and the kernel decides
    /// there. A thread is created by a launch (`launched`) and by a subscription's firing — each
    /// subscription to `kernel/step` and `kernel/thread/<t>` (the step itself, place 0) and to each
    /// statement's name (its place), in the order they were made, caused by the step (its thread and
    /// `before`, the thread's step before it; null: its first) at that place; one with a step already
    /// is met again (no marker). A thread is made due when this step ends it (done or failed): each
    /// thread waiting on it (`kernel/await/<t>`) whose newest end still waits on it and whose wait is
    /// now all in. A function of the step and the state: the same step states the same markers.
    fn withMarkers(rt: *Runtime, a: std.mem.Allocator, t: []const u8, before: ?[]const u8, stated: []const Value, launched: []const []const u8, end: Value) ![]Value {
        var said = program.Said.init(a);
        for (stated) |x| {
            const it = logm.itemOf(x) orelse return error.BadStep;
            _ = try said.list(it.name, it.value);
        }
        const c0 = try causeValue(a, t, before, 0);
        try rt.fireMarks(a, &said, logm.STEP_FACT, null, c0);
        try rt.fireMarks(a, &said, try logm.threadFactName(a, t), null, c0);
        for (stated, 0..) |x, k| {
            const it = logm.itemOf(x).?;
            try rt.fireMarks(a, &said, it.name, it.value, try causeValue(a, t, before, k + 1));
        }
        for (launched) |c| if ((try rt.lastStepOf(a, c)) == null) {
            _ = try said.list(try logm.threadFactName(a, c), c);
        };
        var own = cbor.MapBuilder.init(a);
        try own.put("end", end);
        switch (endKind(own.value())) {
            .done, .failed => try rt.waiterMarks(a, &said, t, own.value()),
            else => {},
        }
        // A marker is a statement as any: each is heard at its place (the subscriptions to its name),
        // and what that sets going is stated after it, till no statement is left unheard.
        var heard = stated.len;
        while (heard < said.facts.items.len) : (heard += 1) {
            const f = said.facts.items[heard];
            try rt.fireMarks(a, &said, f.name, f.record, try causeValue(a, t, before, heard + 1));
        }
        const out = try a.alloc(Value, said.facts.items.len);
        for (said.facts.items, out) |f, *o| o.* = try logm.itemValue(a, .{ .name = f.name, .value = f.record });
        return out;
    }

    /// Design 2e: every subscription to `name` (an `on` a step made, on.zig, the step's own
    /// statements so far included): a thread of the subscription's class on {firing: {name, value?:
    /// <the content's link>}} — no value for the step's own place 0, which the thread reads when it
    /// runs (openingArrival) — caused by `cause` (D15: two listings of one content are two
    /// threads), its opening put and its marker stated.
    fn fireMarks(rt: *Runtime, a: std.mem.Allocator, said: *program.Said, name: []const u8, value: ?[]const u8, cause: Value) !void {
        for (try onm.subscribersWith(a, rt.store, name, said.pending())) |sub| {
            const ps = try onm.programsOf(a, rt.store, sub.app);
            const prog = (if (ps) |x| if (x == .map) Value.cidOf(x.get(sub.role)) else null else null) orelse {
                rt.say("event {s}: app {s} names no program {s} now; nothing runs", .{ name, sub.app, sub.role });
                continue;
            };
            var f = cbor.MapBuilder.init(a);
            try f.put("name", cbor.string(name));
            if (value) |v| try f.put("value", cbor.cidv(v));
            var arrival = cbor.MapBuilder.init(a);
            try arrival.put("firing", f.value());
            var o = cbor.MapBuilder.init(a);
            try o.put("kind", cbor.string("thread"));
            try o.put("program", cbor.cidv(prog));
            try o.put("class", cbor.string(sub.func));
            try o.put("arrival", arrival.value());
            try o.put("cause", cause);
            const th = try rt.store.put(a, o.value());
            if ((try rt.lastStepOf(a, th)) != null) continue; // a thread already: met again
            _ = try said.list(try logm.threadFactName(a, th), th);
            rt.say("event {s} → {s}.{s} {s}", .{ name, sub.app, sub.func, short(a, th) });
        }
    }

    /// Kernel-app stage 1: what caused a thread a step starts — {thread: <the step's thread>,
    /// step?: <that thread's step before it; absent for its first>, place: <the launch's index in
    /// the step, or the statement's position>}. No tick, no entry: the same step started again
    /// starts the same threads, wherever it lands.
    fn causeValue(a: std.mem.Allocator, thread: []const u8, before: ?[]const u8, place: usize) !Value {
        var m = cbor.MapBuilder.init(a);
        try m.put("thread", cbor.cidv(thread));
        if (before) |b| try m.put("step", cbor.cidv(b));
        try m.put("place", cbor.int(@as(i64, @intCast(place))));
        return m.value();
    }

    /// Runtime stage B (objects): a firing as a thread's opening record holds it, {name, value:
    /// <a link to the fired content (an app's fact) or record (an event entry's)>, read?: <a ping's:
    /// the link to the version of the fact it read — kernel-app stage 1: what caused the thread is
    /// this fact at this version>}.
    fn firingLink(a: std.mem.Allocator, name: []const u8, value: []const u8, read: ?[]const u8) !Value {
        var f = cbor.MapBuilder.init(a);
        try f.put("name", cbor.string(name));
        try f.put("value", cbor.cidv(value));
        if (read) |r| try f.put("read", cbor.cidv(r));
        return f.value();
    }

    /// Runtime stage B (objects): the arrival a thread's first step runs on, put together from what
    /// its opening holds (no copy) and the entry it runs under (`ctx`: the one it answers):
    ///   {request: <the record's hash as received>} → {request: {method, path, query, headers, body,
    ///     sender?, passed, id}} — the stored record (`req`: the link the thread's step records carry,
    ///     the entry's), its payload's fields with the path rebased by the entry's door.base, the
    ///     sender from that door's principal and scheme, `passed` from its door.passed, `id` the
    ///     stored record's link;
    ///   {firing: {name, value, read?}} → {firing: {name, record, passed, id}} — the record read by
    ///     the link, `passed` the entry's door.passed when the thread answers it (a ping's: an event
    ///     row's handler, `read` named) else [], `id` the link.
    /// Any other (a launched value) as it is.
    fn openingArrival(rt: *Runtime, a: std.mem.Allocator, o: Value, carried_door: Value, req: ?[]const u8) !Value {
        const arr = o.get("arrival") orelse return .null;
        if (arr != .map or arr.map.len != 1) return arr;
        const k = arr.map[0];
        const is_request = std.mem.eql(u8, k.key, "request");
        if (!is_request and !std.mem.eql(u8, k.key, "firing")) return arr;
        // The door only of a thread that answers its entry (a request's; a ping's).
        const answers = is_request or k.value.get("read") != null;
        const door: Value = if (answers) carried_door else .null;
        const no_passed = Value{ .array = &.{} };
        var m = cbor.MapBuilder.init(a);
        if (is_request) {
            const pc = req orelse return rt.failf(a, "the thread's steps carry no request record", .{});
            const pkg = try rt.getOrNotFound(a, pc);
            try putPayload(&m, pkg.get("payload") orelse .null, @intCast(std.math.clamp(Value.intOf(door.get("base")) orelse 0, 0, std.math.maxInt(u32))));
            try m.put("sender", try senderValue(a, Value.bytesOf(door.get("principal")), Value.str(door.get("scheme"))));
            try m.put("passed", door.get("passed") orelse no_passed);
            try m.put("id", cbor.cidv(pc));
        } else {
            const fv = k.value;
            const name = Value.str(fv.get("name")) orelse return rt.failf(a, "the thread's firing names no name", .{});
            // A firing of a step's own place 0 (`kernel/step`, `kernel/thread/<T>`) names no value:
            // the thread reads the step it hears, its cause's thread's step after its `step`.
            const vc = Value.cidOf(fv.get("value")) orelse try rt.heardStep(a, o.get("cause") orelse return rt.failf(a, "the thread's firing names no value", .{}));
            try m.put("name", cbor.string(name));
            try m.put("record", rt.store.getOpt(a, vc) orelse .null);
            try m.put("passed", if (answers) door.get("passed") orelse no_passed else no_passed);
            try m.put("id", cbor.cidv(vc));
        }
        var out = cbor.MapBuilder.init(a);
        try out.put(k.key, m.value());
        return out.value();
    }

    /// The step a place-0 firing heard (kernel-app stage 3): of the cause's thread, its step after
    /// the cause's `step` (the step before the one heard), or its first when the cause names none.
    fn heardStep(rt: *Runtime, a: std.mem.Allocator, cause: Value) ![]const u8 {
        const t = Value.cidOf(cause.get("thread")) orelse return error.BadStep;
        const b = Value.cidOf(cause.get("step"));
        var next = b == null;
        for (try rt.store.events(a, .{ .name = try logm.threadFactName(a, t) })) |r| {
            if (r.version.i != 0) continue;
            if (next) return r.record;
            if (std.mem.eql(u8, r.record, b.?)) next = true;
        }
        return error.BadStep;
    }

    /// Runtime stage B (objects, R3): the link the thread's opening record holds to what it was
    /// started on (a firing's value), or null (a request's — its stored record is carried by its
    /// step records, StepState.handed — a launched or signing thread's, the genesis's).
    fn openingLink(o: Value) ?[]const u8 {
        const arr = o.get("arrival") orelse return null;
        const f = arr.get("firing") orelse return null;
        return Value.cidOf(f.get("value"));
    }

    // ------------------------------------------------------------ threads

    /// The row an entry's `door` links (`door.row`, a link to the row's block), or null: none.
    fn doorRow(rt: *Runtime, a: std.mem.Allocator, door: Value) !?dispatch.Row {
        const c = Value.cidOf(door.get("row")) orelse return null;
        return dispatch.rowOf(try rt.getOrNotFound(a, c));
    }

    /// The program an opening names; an opening that names none (a row whose handler named no
    /// program of its app when its entry was committed) fails its handler step with today's words.
    /// `ctx`: the entry the step runs under (a request's or a ping's: the one it answers).
    fn programOf(rt: *Runtime, a: std.mem.Allocator, o: Value, door: Value) !Value {
        const pc = Value.cidOf(o.get("program")) orelse {
            const arr = o.get("arrival") orelse @as(Value, .null);
            const answers = arr.get("request") != null or (if (arr.get("firing")) |f| f.get("read") != null else false);
            if (!answers) return rt.failf(a, "the thread's opening names no program", .{});
            const row = try rt.doorRow(a, door);
            const h = (if (row) |r| r.handler else null) orelse return rt.failf(a, "the row has no handler", .{});
            return rt.failf(a, "{s}: no such function", .{h});
        };
        const p = rt.store.getOpt(a, pc);
        if (!programs.isProgram(p)) return rt.failf(a, "program {s} is not a program record in this store", .{short(a, pc)});
        return p.?;
    }

    fn failf(rt: *Runtime, a: std.mem.Allocator, comptime f: []const u8, args: anytype) error{ Failed, OutOfMemory } {
        _ = rt;
        last_error = try std.fmt.allocPrint(a, f, args);
        return error.Failed;
    }

    fn hasWasm(p: Value) bool {
        const code = p.get("code") orelse return false;
        return code.get("wasm") != null;
    }

    /// A thread ending in this step (done or failed; `own` holds the step's end): every thread
    /// that stated it waits on it (`kernel/await/<it>`), whose newest end still waits on it and whose
    /// wait is now ALL IN — every thread it names ended, this one by this step — is made due: its
    /// marker stated. It runs, by its own call, with {continuation: {outcomes}} (allIn).
    fn waiterMarks(rt: *Runtime, a: std.mem.Allocator, said: *program.Said, child: []const u8, own: Value) !void {
        for (try rt.store.events(a, .{ .name = try logm.awaitFactName(a, child) })) |r| {
            const w = r.record;
            const wl = (try rt.lastStepOf(a, w)) orelse continue;
            if (endKind(wl.rec) != .wait or !cidIn(waitOf(wl.rec), child)) continue;
            if ((try rt.allInWith(a, wl.rec, child, own)) == null) continue;
            rt.say("{s} → {s} (all it waits on are in)", .{ short(a, child), short(a, w) });
            _ = try said.list(try logm.threadFactName(a, w), w);
        }
    }

    /// When every thread the waiting step's end names has ended: the continuation, {continuation:
    /// {outcomes}}, each thread's {value: <its done value>} or {failed: {kind, message}}, in the
    /// wait's order (read by the ends' links). Null: not all in.
    fn allIn(rt: *Runtime, a: std.mem.Allocator, rec: Value) !?Value {
        return rt.allInWith(a, rec, null, .null);
    }

    /// allIn, with the thread `ending` taken as ending as `own` says (a step not yet written).
    fn allInWith(rt: *Runtime, a: std.mem.Allocator, rec: Value, ending: ?[]const u8, own: Value) !?Value {
        const w = waitOf(rec) orelse return null;
        if (w != .array or w.array.len == 0) return null;
        const outs = try a.alloc(Value, w.array.len);
        for (w.array, outs) |x, *o| {
            const c = Value.cidOf(x) orelse return null;
            const crec: Value = if (ending != null and std.mem.eql(u8, ending.?, c)) own else ((try rt.lastStepOf(a, c)) orelse return null).rec;
            var m = cbor.MapBuilder.init(a);
            switch (endKind(crec)) {
                .done => try m.put("value", try rt.endValue(a, crec, "done")),
                .failed => try m.put("failed", try rt.endValue(a, crec, "failed")),
                else => return null,
            }
            o.* = m.value();
        }
        var c = cbor.MapBuilder.init(a);
        try c.put("outcomes", .{ .array = outs });
        var m = cbor.MapBuilder.init(a);
        try m.put("continuation", c.value());
        return m.value();
    }

    // ------------------------------------------------------------ steps

    const StepState = struct {
        rt: *Runtime,
        a: std.mem.Allocator,
        origin: []const u8,
        /// The thread's step before this one (null: its first): with `origin`, what this step is —
        /// its random's seed and the cause of what it launches.
        before: ?[]const u8,
        /// The instance's self (its first step's facts): the step's `self`, a call's.
        self: Self,
        at: i64,
        input: []const u8,
        /// The fuel compiler the host counts the step's code with (the instance's `kernel/fuel`).
        compiler: []const u8 = "",
        clock: syscalls.ThreadClock = .{},
        random: syscalls.Entropy,
        /// The threads this step launched (a class's, `launch`; a signing thread, `sign`), in order.
        launched: std.array_list.Managed([]const u8),
        children: std.array_list.Managed(Value),
        /// The program running now (the thread's, and under it each in-VM callee): its write scope.
        progs: std.array_list.Managed(Running),
        /// A chain call (`submit`) that faulted: the host's fault (plan-ka-chain 8, M-17) — the step
        /// does not end, the due call fails (error.ChainFault), whatever the program did with it.
        chain_fault: ?[]const u8 = null,
        /// The facts the step stated (`state`, `stateId`, `srv`), in order (program.Said): its
        /// record's `stated` when it ends without error, and what the step's `facts` reads see
        /// beside the index (program.zig eventsRows).
        said: program.Said,
        /// Runtime stage B (objects, R3): the IDs handed into this step — what the thread was started
        /// on (a request thread's stored record, carried by its step records from the step before; a
        /// firing's value, its opening's link), every `facts` row's id (in-VM callees included: one
        /// StepState), and every content this step itself stated. `stateId` takes these only. Built
        /// from what the step was handed: no index, no store lookup.
        handed: std.StringHashMap(void),
        /// For in-VM calls (#40): the step's host and services, and how deep the calls nest.
        host: ?*const program.Host = null,
        svc: ?*wasi.Services = null,
        depth: u8 = 0,
    };

    fn stepOf(imp: *program.Imports) *StepState {
        return @ptrCast(@alignCast(imp.host.ctx));
    }

    /// What a thread's step before (`prev`) carries on to the next: its request and door links, the
    /// door read; a first step carries nothing.
    fn carriedOf(rt: *Runtime, a: std.mem.Allocator, prev: ?Step) !Carried {
        const p = prev orelse return .{};
        const d = Value.cidOf(p.rec.get("door"));
        return .{
            .request = Value.cidOf(p.rec.get("request")),
            .door = d,
            .door_value = if (d) |x| try rt.getOrNotFound(a, x) else .null,
        };
    }

    /// The method a thread's next step runs: its first — `start` (a program's), `kernel.sign` (a
    /// signing thread's) — or the one its latest end names: continue now, or, waiting for threads,
    /// on the continuation `cont`. Null: it does not step now (ended, waiting without its
    /// continuation).
    fn nextMethod(rt: *Runtime, a: std.mem.Allocator, t: []const u8, prev: ?Step, cont: ?Value) !?[]const u8 {
        const p = prev orelse return if (logm.isSignOrigin(try rt.getOrNotFound(a, t))) "kernel.sign" else "start";
        return switch (endKind(p.rec)) {
            .now => endMethod(p.rec),
            .wait => if (cont != null) endMethod(p.rec) else null,
            else => null,
        };
    }

    /// One step of the thread `t` under the entry `ctx` (on the continuation `cont`, when its wait is
    /// all in): the method its latest end names, an app's or the kernel's (`kernel.<act>`), run; its
    /// record stated (`kernel/step`, `kernel/thread/<t>`, at the next tick) with its statements and
    /// the markers of what it sets going (withMarkers) — nothing else runs in its write
    /// (kernel-app stage 3: each thread it makes due runs by its own due call). A step that fails —
    /// the program's error, the kernel's — ends `failed`, alike.
    fn step(rt: *Runtime, a: std.mem.Allocator, t: []const u8, time: syscalls.Stamp, cont: ?Value) anyerror!void {
        if (rt.stopped) return;
        const prev = try rt.lastStepOf(a, t);
        const method = (try rt.nextMethod(a, t, prev, cont)) orelse return;
        // The instance's self (its first step's facts); none only for the first step itself.
        const self = try selfOf(a, rt.store, null);
        var meter = engine.Meter.init(fuelPerStep(if (self) |x| x.defaults else null));
        const vars_in: ?[]const u8 = if (prev) |p| Value.cidOf(p.rec.get("vars")) else null;
        const before: ?[]const u8 = if (prev) |p| p.cid else null;
        // A request thread's stored request record and its door, copied forward step to step
        // (kernel-app stage 1; the door, stage 4).
        const carried = try rt.carriedOf(a, prev);
        var ran: Ran = undefined;
        rt.chain_called = false;
        {
            const t0: ?u64 = if (rt.peers.now_ns) |f| f(rt.peers.ctx) else null;
            last_error = "";
            const body = if (std.mem.startsWith(u8, method, "kernel."))
                rt.kernelStep(a, t, method, prev, carried)
            else
                rt.stepBody(a, t, method, vars_in, before, carried, time, cont, self orelse return error.NoFirstStep, &meter, t0);
            ran = body catch |err| blk: {
                // The host has no wallet for the instance (signStep), or a chain call faulted
                // (hSubmit: no chain, the module failed, an answer that is not one): the host's
                // fault, not the step's — nothing is written, the thread stays due.
                if (err == error.NoWallet or err == error.ChainFault) return err;
                const exhausted = err == error.FuelExhausted;
                const msg = if (exhausted) runner.FUEL_EXHAUSTED else if (err == error.Failed or err == error.Fatal) last_error else @errorName(err);
                rt.say("{s} {s} step failed{s}: {s}", .{ short(a, t), method, try rt.timing(a, t0, &meter), msg });
                // Out of fuel is stable (the same step burns the same fuel again): can't-do, never retried.
                break :blk .{ .end = try rt.failedEnd(a, if (exhausted) "cant-do" else "blew-up", msg), .fuel = meter.used() };
            };
        }
        if (rt.stopped) return;
        // plan-ka-chain 8 (M-15): a failed step lands nothing — its statements are dropped, and so is
        // what its chain calls would record (the frame's chain half, the host's): the kernel says so
        // before the step is written.
        if (rt.chain_called and ran.end.get("failed") != null) {
            const drop = rt.peers.chain_drop orelse return error.ChainFault;
            try drop(rt.peers.ctx);
        }
        var rec = cbor.MapBuilder.init(a);
        try rec.put("at", cbor.int(time.ms()));
        if (vars_in) |v| try rec.put("vars_in", cbor.cidv(v));
        if (carried.request) |r| try rec.put("request", cbor.cidv(r));
        if (carried.door) |d| try rec.put("door", cbor.cidv(d));
        try rec.put("method", cbor.string(method));
        const ls = try a.alloc(Value, ran.launched.len);
        for (ran.launched, ls) |c, *x| x.* = cbor.cidv(c);
        try rec.put("launched", .{ .array = ls });
        if (ran.vars) |v| try rec.put("vars", cbor.cidv(v));
        try rec.put("end", ran.end);
        try rec.put("fuel", cbor.int(@as(i64, @intCast(ran.fuel))));
        if (ran.stderr) |s| try rec.put("stderr", cbor.cidv(s));
        // Kernel-app stage 3: what the step sets going is stated, not run here — each thread it
        // creates or makes due is named among its facts (markers), and runs by its own call.
        try rt.putStep(a, t, rec.value(), try rt.withMarkers(a, t, before, ran.stated, ran.launched, ran.end));
    }

    /// 0.8.0: a step's log line is a summary, bounded by construction: each list (stated, launched,
    /// awaits) shows its first LINE_LIST_MAX and its count, the program's stderr its first
    /// LINE_TEXT_MAX bytes — the step's record holds them all.
    const LINE_LIST_MAX = 8;
    const LINE_TEXT_MAX = 2048;

    fn shortList(w: *std.array_list.Managed(u8), a: std.mem.Allocator, items: []const []const u8) !void {
        for (items[0..@min(items.len, LINE_LIST_MAX)], 0..) |c, i| try w.print("{s}{s}", .{ if (i > 0) "," else "", short(a, c) });
        if (items.len > LINE_LIST_MAX) try w.print(",… ({d} in all)", .{items.len});
    }

    /// The longest prefix of `s` at most `max` bytes that does not cut a UTF-8 sequence.
    fn utf8Floor(s: []const u8, max: usize) usize {
        var k = @min(s.len, max);
        while (k > 0 and k < s.len and (s[k] & 0xC0) == 0x80) k -= 1;
        return k;
    }

    /// 0.9.1: a step line's ` · 12.3 ms · fuel 1234567` — the wall-clock time since `t0` (when the
    /// host gave a clock) and the fuel the step used. Text for the line only.
    fn timing(rt: *Runtime, a: std.mem.Allocator, t0: ?u64, meter: *engine.Meter) ![]const u8 {
        if (t0) |s| if (rt.peers.now_ns) |f| {
            const t1 = f(rt.peers.ctx);
            const us = (if (t1 > s) t1 - s else 0) / 1000;
            return std.fmt.allocPrint(a, " · {d}.{d} ms · fuel {d}", .{ us / 1000, (us % 1000) / 100, meter.used() });
        };
        return std.fmt.allocPrint(a, " · fuel {d}", .{meter.used()});
    }

    /// A step's output (2.2): {fields: bytes, next: {done: value} | {wait: [CID], method: text}}, or
    /// why it is not one.
    const StepOut = union(enum) {
        done: struct { fields: []const u8, value: Value },
        wait: struct { fields: []const u8, threads: []const []const u8, method: []const u8 },
        bad: []const u8,
    };

    fn stepOutput(a: std.mem.Allocator, stdout: []const u8) !StepOut {
        const want = "the step's output is not {fields: bytes, next: {done: <value>} | {wait: [<thread>], method}}";
        const v = cbor.decode(a, stdout) catch |err| return if (err == error.OutOfMemory) err else .{ .bad = want };
        if (v != .map) return .{ .bad = want };
        const fields = Value.bytesOf(v.get("fields")) orelse return .{ .bad = want };
        const next = v.get("next") orelse return .{ .bad = want };
        if (next != .map) return .{ .bad = want };
        if (next.get("done")) |d| {
            if (next.get("wait") != null) return .{ .bad = want };
            return .{ .done = .{ .fields = fields, .value = d } };
        }
        const w = next.get("wait") orelse return .{ .bad = want };
        const method = Value.str(next.get("method")) orelse return .{ .bad = want };
        if (w != .array or method.len == 0) return .{ .bad = want };
        const ts = try a.alloc([]const u8, w.array.len);
        for (w.array, ts) |x, *t| t.* = Value.cidOf(x) orelse return .{ .bad = want };
        return .{ .wait = .{ .fields = fields, .threads = ts, .method = method } };
    }

    /// An app's step: the thread's program run, `method` on its arrival — `start` on the opening's
    /// (put together from the links it holds: openingArrival), else on the continuation — over the
    /// vars the previous step left. `before`: the thread's step before this one (null: its first);
    /// `req`: the stored request record a request thread's step records carry (from `before`).
    fn stepBody(rt: *Runtime, a: std.mem.Allocator, origin: []const u8, method: []const u8, vars_in: ?[]const u8, before: ?[]const u8, carried: Carried, time: syscalls.Stamp, cont: ?Value, self: Self, meter: *engine.Meter, t0: ?u64) anyerror!Ran {
        const req = carried.request;
        const o = try rt.getOrNotFound(a, origin);
        const prog = try rt.programOf(a, o, carried.door_value);
        if (!hasWasm(prog)) return rt.failf(a, "not a wasm program", .{});
        const class = Value.str(o.get("class")) orelse return rt.failf(a, "the thread's origin names no class", .{});
        const at = time.ms();

        var arrival = cbor.MapBuilder.init(a);
        try arrival.put("at", cbor.int(at));
        const kind = cont orelse try rt.openingArrival(a, o, carried.door_value, req);
        if (kind != .map or kind.map.len != 1) return rt.failf(a, "the thread's arrival is not one of request, firing, launched, continuation", .{});
        try arrival.put(kind.map[0].key, kind.map[0].value);
        const fields: ?[]const u8 = if (vars_in) |v| Value.bytesOf(try rt.getOrNotFound(a, v)) else null;

        var input = cbor.MapBuilder.init(a);
        try input.put("kind", cbor.string("step"));
        try input.put("class", cbor.string(class));
        try input.put("method", cbor.string(method));
        if (fields) |f| try input.put("fields", .{ .bytes = f });
        try input.put("arrival", arrival.value());
        try input.put("self", try selfValue(a, self));

        // The step's random (M3/D3, kernel-app stage 1): the thread and its step before this one
        // (none for its first) — what the step is, wherever it lands: a rerun draws the same bytes,
        // and two steps of one thread draw different ones.
        var st = StepState{
            .rt = rt,
            .a = a,
            .origin = origin,
            .before = before,
            .self = self,
            .at = at,
            .input = try cbor.encode(a, input.value()),
            .random = syscalls.Entropy.seeded(origin, before orelse ""),
            .launched = .init(a),
            .children = .init(a),
            .progs = .init(a),
            .said = .init(a),
            .handed = .init(a),
        };
        // R3: what the thread was started on is taken on every step of it — a request thread's
        // stored record, carried by its step records (from the step before); any other thread's
        // opening link.
        if (req) |r| try st.handed.put(r, {});
        if (openingLink(o)) |c| try st.handed.put(c, {});
        try st.progs.append(.{ .record = prog, .cid = Value.cidOf(o.get("program")).? });
        st.clock.drive(time.ns());
        st.clock.meter = meter; // the in-step clock runs on the step's fuel (issue #38)

        // Kernel-app fuel stage: the host counts the code with the compiler the instance declares;
        // none declared, the step fails (recorded: the instance's state, the same on every host).
        st.compiler = (try fuelCompiler(a, rt.store, st.said.pending())) orelse {
            last_error = NO_FUEL_COMPILER;
            return error.Failed;
        };
        var msg: []const u8 = "";
        const mod = rt.runner.load(rt.store, a, programs.wasmOf(prog) orelse return rt.failf(a, "not a wasm program", .{}), st.compiler, &msg) catch |err| switch (err) {
            error.NotInStore, error.BadHash, error.Compile => {
                last_error = msg;
                return error.Failed;
            },
            else => return err,
        };
        const host = program.Host{
            .ctx = &st,
            .input = hInput,
            .launch = hLaunch,
            .sign = hSign,
            .state = hState,
            .stateId = hStateId,
            .srv = hSrv,
            .submit = hSubmit,
            .call = hCall,
            .callAs = hCallAs,
            .facts = hFacts,
            .read = hRead,
            .list = hList,
            .write = hWrite,
            .remove = hRemove,
            .on = hOn,
            .off = hOff,
        };
        var rs = wasi.RunState{ .meter = meter };
        var svc = wasi.Services{ .ctx = &st, .state = &rs, .clock = stClock, .random = stRandom };
        st.host = &host;
        st.svc = &svc;
        const name = Value.str(prog.get("name")).?;
        const out = program.runProgram(a, rt.runner, mod, name, &host, &svc) catch |err| switch (err) {
            error.Fatal => {
                if (st.chain_fault != null) return error.ChainFault;
                const f = rs.fatal orelse wasi.Fatal{ .message = "fatal" };
                last_error = f.message;
                return switch (f.kind) {
                    .fuel => error.FuelExhausted,
                    .plain => error.Failed,
                };
            },
            else => return err,
        };
        if (st.chain_fault) |t| {
            rt.say("{s} {s}: the chain: {s} (the host's fault: nothing is written)", .{ short(a, origin), method, t });
            return error.ChainFault;
        }

        if (rt.stopped) return .{ .end = .null };
        // The step's end (2.2): its output, or its failure — an exit that is not 0 (`failed`, the
        // last line of its stderr; a trap: `blew-up`), an output not of the shape, a wait that names
        // no thread, the thread itself, or what is no thread of this instance (`failed`).
        const stderr_text = try jsTrim(a, out.stderr);
        var last = stderr_text;
        if (std.mem.lastIndexOfScalar(u8, last, '\n')) |i| last = last[i + 1 ..];
        const Failure = struct { kind: []const u8, message: []const u8 };
        var failure: ?Failure = null;
        var end_out: StepOut = .{ .bad = "" };
        if (out.exit_code != 0) {
            const trapped = std.mem.indexOf(u8, last, ": trapped: ") != null;
            failure = .{ .kind = if (trapped) "blew-up" else "failed", .message = if (last.len > 0) last else try std.fmt.allocPrint(a, "exit {d}", .{out.exit_code}) };
        } else {
            end_out = try stepOutput(a, out.stdout);
            switch (end_out) {
                .bad => |why| failure = .{ .kind = "failed", .message = why },
                .done => {},
                .wait => |w| for (w.threads) |t| {
                    if (std.mem.eql(u8, t, origin)) {
                        failure = .{ .kind = "failed", .message = "the step's wait names the thread itself" };
                        break;
                    }
                    if (!isThreadIn(&st, t)) {
                        failure = .{ .kind = "failed", .message = try std.fmt.allocPrint(a, "the step's wait names {s}, no thread of this instance", .{fmtCid(a, t)}) };
                        break;
                    }
                } else if (w.threads.len == 0) {
                    failure = .{ .kind = "failed", .message = "the step's wait names no thread" };
                },
            }
        }
        const errored = failure != null;
        const waiting = !errored and end_out == .wait;
        // Q-T5: a failed step lands nothing — its launches and statements (its subscriptions and
        // head moves among them) dropped.
        if (!errored) for (st.children.items) |c| {
            _ = try rt.store.put(a, c);
        };

        var ran = Ran{ .end = .null, .fuel = meter.used() };
        if (out.stderr.len > 0) ran.stderr = try rt.store.put(a, .{ .bytes = out.stderr });
        if (failure) |f| {
            ran.end = try rt.failedEnd(a, f.kind, f.message);
        } else {
            // Its statements: the facts it stated, in order, then one `kernel/await/<S>` for each
            // thread its wait names, in the wait's order (the value: this thread's opening).
            const waits: []const []const u8 = if (waiting) end_out.wait.threads else &.{};
            ran.stated = try saidItems(a, &st.said, waits, origin);
            ran.launched = st.launched.items;
            switch (end_out) {
                .done => |d| {
                    ran.end = try rt.doneEnd(a, d.value);
                    ran.vars = try rt.store.put(a, .{ .bytes = d.fields });
                },
                .wait => |w| {
                    ran.end = try continueEnd(a, w.threads, w.method);
                    ran.vars = try rt.store.put(a, .{ .bytes = w.fields });
                },
                .bad => unreachable,
            }
        }

        // The log line.
        const state: []const u8 = if (errored) "failed" else if (waiting) "waiting" else "done";
        var line = std.array_list.Managed(u8).init(a);
        const w = &line;
        try w.print("{s} {s} {s}.{s} → {s}", .{ short(a, origin), name, class, method, state });
        if (!errored and st.said.facts.items.len > 0) {
            try w.appendSlice(" · stated ");
            const cs = try a.alloc([]const u8, st.said.facts.items.len);
            for (st.said.facts.items, cs) |f, *c| c.* = f.record;
            try shortList(w, a, cs);
        }
        if (!errored and st.launched.items.len > 0) {
            try w.appendSlice(" · launched ");
            try shortList(w, a, st.launched.items);
        }
        if (waiting) {
            try w.appendSlice(" · waits ");
            try shortList(w, a, end_out.wait.threads);
            try w.print(" → {s}", .{end_out.wait.method});
        }
        // 0.9.1: the step's duration and fuel, before any program text, so always on the first line.
        try w.appendSlice(try rt.timing(a, t0, meter));
        // 0.8.0: bounded (the line is a summary; the program's whole stderr is in the record).
        const err_text = if (stderr_text.len > LINE_TEXT_MAX) try std.fmt.allocPrint(a, "{s}… ({d} bytes in all)", .{ stderr_text[0..utf8Floor(stderr_text, LINE_TEXT_MAX)], stderr_text.len }) else stderr_text;
        if (failure) |f| {
            try w.print(" · {s}", .{if (out.exit_code != 0) err_text else f.message});
        } else if (err_text.len > 0) try w.print(" · stderr: {s}", .{err_text});
        rt.say("{s}", .{line.items});
        return ran;
    }

    // -------------------------------------------------- the program host (skein imports)

    fn stClock(ctx: *anyopaque, _: u32) u64 {
        const st: *StepState = @ptrCast(@alignCast(ctx));
        return @intCast(st.clock.read());
    }
    fn stRandom(ctx: *anyopaque, out: []u8) void {
        const st: *StepState = @ptrCast(@alignCast(ctx));
        st.random.fill(out);
    }

    fn hInput(imp: *program.Imports) []const u8 {
        return stepOf(imp).input;
    }
    /// `launch(class, value)` (the step model): a thread of `class` — a class of the launching
    /// program's app, "<class>" or "<role>.<class>" (on.zig handlerOf) — on `value` (dag-cbor), its
    /// origin {kind: "thread", program, class, arrival: {launched: {value}}, cause: {thread, step?,
    /// place}} (causeValue: this step and the launch's index in it). It runs once this step is written; the launcher is not put into waiting (it names the
    /// thread in its wait if it wants the outcome).
    fn hLaunch(imp: *program.Imports, class: []const u8, value: []const u8) program.Err![]const u8 {
        const st = stepOf(imp);
        const a = st.a;
        const v = cbor.decode(a, value) catch return imp.failWith("launch: the value is not dag-cbor");
        const app = (try callingApp(st, imp)) orelse return imp.failWith("launch: the calling program is not installed (an app's program), so it has no classes");
        const ps = onm.programsOf(a, st.rt.store, app) catch return imp.failWith("store error");
        const h = switch (onm.handlerOf(a, class, app, ps) catch return error.OutOfMemory) {
            .bad => |why| return imp.failFmt("launch: class {s}: {s}", .{ class, why }),
            .ok => |x| x,
        };
        var lv = cbor.MapBuilder.init(a);
        try lv.put("value", v);
        var arrival = cbor.MapBuilder.init(a);
        try arrival.put("launched", lv.value());
        var child = cbor.MapBuilder.init(a);
        try child.put("kind", cbor.string("thread"));
        try child.put("program", cbor.cidv(Value.cidOf(ps.?.get(h.role)).?));
        try child.put("class", cbor.string(try a.dupe(u8, h.func)));
        try child.put("arrival", arrival.value());
        try child.put("cause", try causeValue(a, st.origin, st.before, st.launched.items.len));
        const c = cbor.cidOfValue(a, child.value()) catch return imp.failWith("launch: the value is not IPLD");
        try st.children.append(child.value());
        try st.launched.append(c);
        return c;
    }
    // -------------------------------------------------- files by path (runtime stage B)

    /// A head's value as the step sees it: its own statements first (a callee's write is read by its
    /// caller in the same step), then the store's (heads.latest).
    fn stepHead(st: *StepState, name: []const u8) !?[]const u8 {
        return heads.latest(st.a, st.rt.store, st.said.pending(), name);
    }

    /// Where heads are read from for a path: a step (its own statements seen) or a store as it stands (a
    /// check's, a read's, a kernel call's).
    const HeadsAt = union(enum) {
        step: *StepState,
        store: Store,

        fn value(h: HeadsAt, a: std.mem.Allocator, name: []const u8) !?[]const u8 {
            if (!heads.isHeadName(name)) return null;
            return switch (h) {
                .step => |st| stepHead(st, name),
                .store => |s| heads.latest(a, s, null, name),
            };
        }
        fn storeOf(h: HeadsAt) Store {
            return switch (h) {
                .step => |st| st.rt.store,
                .store => |s| s,
            };
        }
    };

    /// A path's parts: split on `/`, empty parts dropped.
    fn pathParts(a: std.mem.Allocator, path: []const u8) ![]const []const u8 {
        var out = std.array_list.Managed([]const u8).init(a);
        var it = std.mem.splitScalar(u8, path, '/');
        while (it.next()) |x| if (x.len > 0) try out.append(x);
        return out.items;
    }

    /// The tree a head's value is the root of: a git tree itself, or an app's install record (kind
    /// "app") its `tree`; null: neither (a head set to another record).
    fn treeOfHead(a: std.mem.Allocator, store: Store, v: []const u8) ?[]const u8 {
        if (treem.gitDigest(v) != null) return v;
        const r = store.getOpt(a, v) orelse return null;
        if (!std.mem.eql(u8, Value.str(r.get("kind")) orelse "", "app")) return null;
        const t = Value.cidOf(r.get("tree")) orelse return null;
        return if (treem.gitDigest(t) != null) t else null;
    }

    /// A path's node: the head (the longest head name that is the path's first two parts, else its
    /// first), its tree, the rest resolved in it (vfs.zig, the last part not followed as a link).
    /// Fails "not found: <path>" when there is no head or no entry, or the error's own text.
    fn pathNode(imp: *program.Imports, a: std.mem.Allocator, at: HeadsAt, what: []const u8, path: []const u8) program.Err!struct { v: *vfsm.Vfs, node: *vfsm.Node } {
        const parts = pathParts(a, path) catch return error.OutOfMemory;
        if (parts.len == 0) return imp.failFmt("{s}: the path names no head (<head>/<path…>)", .{what});
        var head: []const u8 = "";
        var value: ?[]const u8 = null;
        var rest: []const []const u8 = &.{};
        if (parts.len >= 2) {
            const two = std.mem.concat(a, u8, &.{ parts[0], "/", parts[1] }) catch return error.OutOfMemory;
            if (at.value(a, two) catch return imp.failWith("store error")) |v| {
                head = two;
                value = v;
                rest = parts[2..];
            }
        }
        if (value == null) if (at.value(a, parts[0]) catch return imp.failWith("store error")) |v| {
            head = parts[0];
            value = v;
            rest = parts[1..];
        };
        const hv = value orelse return imp.failFmt("not found: {s}", .{path});
        const root = treeOfHead(a, at.storeOf(), hv) orelse return imp.failFmt("{s}: {s} is not a file tree", .{ what, head });
        const v = vfsm.Vfs.init(a, at.storeOf(), root) catch return error.OutOfMemory;
        const rel = std.mem.join(a, "/", rest) catch return error.OutOfMemory;
        const node = v.resolve(v.root, rel, false) catch |err| switch (err) {
            error.Errno => return if (v.errno == vfsm.E.NOENT or v.errno == vfsm.E.NOTDIR) imp.failFmt("not found: {s}", .{path}) else imp.failFmt("{s}: {s}: errno {d}", .{ what, path, v.errno }),
            error.Fatal => return imp.failFmt("{s}: {s}: {s}", .{ what, path, v.fatal_msg }),
            error.OutOfMemory => return error.OutOfMemory,
        };
        return .{ .v = v, .node = node };
    }

    /// `read(path)`: a regular file's bytes; anything else (no head, no entry, a directory, a link):
    /// "not found: <path>".
    fn readPath(imp: *program.Imports, a: std.mem.Allocator, at: HeadsAt, path: []const u8) program.Err![]const u8 {
        const r = try pathNode(imp, a, at, "read", path);
        if (r.node.kind != .file) return imp.failFmt("not found: {s} (not a file)", .{path});
        return r.v.content(r.node) catch |err| switch (err) {
            error.Errno => imp.failFmt("read: {s}: errno {d}", .{ path, r.v.errno }),
            error.Fatal => imp.failFmt("read: {s}: {s}", .{ path, r.v.fatal_msg }),
            error.OutOfMemory => error.OutOfMemory,
        };
    }

    /// `list(dir)`: a directory's files and directories, by name, as dag-cbor [{name, kind: "file" |
    /// "dir", size}] (a file's length; 0 for a directory). Not a directory: "not found: <path>".
    fn listPath(imp: *program.Imports, a: std.mem.Allocator, at: HeadsAt, path: []const u8) program.Err![]const u8 {
        const r = try pathNode(imp, a, at, "list", path);
        if (r.node.kind != .dir) return imp.failFmt("not found: {s} (not a directory)", .{path});
        const fail = struct {
            fn f(i: *program.Imports, v: *vfsm.Vfs, p: []const u8, err: vfsm.FsError) program.Err {
                return switch (err) {
                    error.Errno => i.failFmt("list: {s}: errno {d}", .{ p, v.errno }),
                    error.Fatal => i.failFmt("list: {s}: {s}", .{ p, v.fatal_msg }),
                    error.OutOfMemory => error.OutOfMemory,
                };
            }
        }.f;
        const m = r.v.entries(r.node) catch |err| return fail(imp, r.v, path, err);
        var names = std.array_list.Managed([]const u8).init(a);
        var it = m.iterator();
        while (it.next()) |e| switch (e.value_ptr.*.kind) {
            .file, .dir => try names.append(e.key_ptr.*),
            else => {},
        };
        std.mem.sort([]const u8, names.items, {}, struct {
            fn lt(_: void, x: []const u8, y: []const u8) bool {
                return std.mem.lessThan(u8, x, y);
            }
        }.lt);
        const out = try a.alloc(Value, names.items.len);
        for (names.items, out) |n, *o| {
            const node = m.get(n).?;
            var e = cbor.MapBuilder.init(a);
            try e.put("name", cbor.string(n));
            try e.put("kind", cbor.string(if (node.kind == .dir) "dir" else "file"));
            const size: usize = if (node.kind == .dir) 0 else (r.v.content(node) catch |err| return fail(imp, r.v, path, err)).len;
            try e.put("size", cbor.int(size));
            o.* = e.value();
        }
        return cbor.encode(a, .{ .array = out }) catch error.OutOfMemory;
    }

    fn hRead(imp: *program.Imports, path: []const u8) program.Err![]const u8 {
        const st = stepOf(imp);
        return readPath(imp, st.a, .{ .step = st }, path);
    }
    fn hList(imp: *program.Imports, path: []const u8) program.Err![]const u8 {
        const st = stepOf(imp);
        return listPath(imp, st.a, .{ .step = st }, path);
    }

    /// `write(path, bytes)` (runtime stage B, E4): a file at "<app>/<head>/<file path…>" — `<app>` the
    /// calling app (the program running now: the thread's, or an in-VM callee's; a program record no
    /// app lists writes nothing, K1), the head `<app>/<head>` (never the install `<app>/app`, E7), at
    /// least one part of file path, each part a name (vfs.zig checkName). The head's tree as the step
    /// sees it (stepHead), or the empty tree for a new head; the folders made; the new tree committed
    /// (only blocks not held are put) and the head's move stated for the app by the kernel,
    /// `kernel/head/<app>/<head>` → the new tree, in the step's `said` (heads.set: only when it
    /// changes): it lands with the step's write, or not at all (a failed step moves no head).
    fn hWrite(imp: *program.Imports, path: []const u8, bytes: []const u8) program.Err!void {
        return writePath(imp, "write", path, bytes);
    }
    /// `remove(path)`: the file at such a path goes, the same way (no file there: an error).
    fn hRemove(imp: *program.Imports, path: []const u8) program.Err!void {
        return writePath(imp, "remove", path, null);
    }

    fn writePath(imp: *program.Imports, what: []const u8, path: []const u8, bytes: ?[]const u8) program.Err!void {
        const st = stepOf(imp);
        const a = st.a;
        const app = (try callingApp(st, imp)) orelse return imp.failFmt("{s}: the calling program is not installed (an app's program), so it writes no file", .{what});
        var parts = std.array_list.Managed([]const u8).init(a);
        var it = std.mem.splitScalar(u8, path, '/');
        while (it.next()) |x| try parts.append(x);
        const ps = parts.items;
        for (ps) |x| if (x.len == 0 or x.len > 255 or std.mem.eql(u8, x, ".") or std.mem.eql(u8, x, "..") or std.mem.indexOfScalar(u8, x, 0) != null)
            return imp.failFmt("{s}: {s}: each part of a path is a name (not empty, `.` or `..`; no NUL; at most 255 bytes)", .{ what, try json.quoted(a, path) });
        if (ps.len < 3) return imp.failFmt("{s}: {s}: a path is <app>/<head>/<file path…>", .{ what, try json.quoted(a, path) });
        if (!std.mem.eql(u8, ps[0], app)) return imp.failFmt("{s}: {s} is outside {s}'s own name (an app writes only under {s}/…)", .{ what, try json.quoted(a, path), app, app });
        if (std.mem.eql(u8, ps[1], "app")) return imp.failFmt("{s}: {s}/app is the app's install (its record): no program writes it", .{ what, app });
        const head = try std.mem.concat(a, u8, &.{ ps[0], "/", ps[1] });
        if (!heads.isHeadName(head)) return imp.failFmt("{s}: {s} is not a head's name (no space or NUL)", .{ what, try json.quoted(a, head) });
        const store = st.rt.store;
        const root = (stepHead(st, head) catch return imp.failWith("store error")) orelse blk: {
            // A new head: the empty tree, its block held (the vfs reads the root from the store).
            const e = treem.hashTree(a, &.{}) catch return error.OutOfMemory;
            if (!(store.has(e.cid) catch return imp.failWith("store error"))) store.putBlock(e.cid, e.object) catch return imp.failWith("store error");
            break :blk e.cid;
        };
        if (treem.gitDigest(root) == null) return imp.failFmt("{s}: {s} is not a file tree", .{ what, head });
        const v = vfsm.Vfs.init(a, store, root) catch return error.OutOfMemory;
        const fail = struct {
            fn f(i: *program.Imports, vv: *vfsm.Vfs, w: []const u8, p: []const u8, err: anyerror) program.Err {
                return switch (err) {
                    error.Errno => i.failFmt("{s}: {s}: errno {d}", .{ w, p, vv.errno }),
                    error.Fatal => i.failFmt("{s}: {s}: {s}", .{ w, p, vv.fatal_msg }),
                    error.OutOfMemory => error.OutOfMemory,
                    else => i.failWith("store error"),
                };
            }
        }.f;
        var dir = v.root;
        for (ps[2 .. ps.len - 1]) |seg| {
            const m = v.entries(dir) catch |err| return fail(imp, v, what, path, err);
            if (m.get(seg)) |n| {
                if (n.kind != .dir) return if (bytes == null) imp.failFmt("not found: {s}", .{path}) else imp.failFmt("{s}: {s}: {s} is not a directory", .{ what, path, seg });
                dir = n;
            } else {
                if (bytes == null) return imp.failFmt("not found: {s}", .{path});
                const d = v.newDir(dir) catch return error.OutOfMemory;
                v.link(dir, seg, d) catch |err| return fail(imp, v, what, path, err);
                dir = d;
            }
        }
        const last = ps[ps.len - 1];
        const m = v.entries(dir) catch |err| return fail(imp, v, what, path, err);
        if (bytes) |b| {
            if (m.get(last)) |n| if (n.kind == .dir) return imp.failFmt("write: {s} is a directory", .{path});
            const f = v.newFile(dir, b, false) catch return error.OutOfMemory;
            v.link(dir, last, f) catch |err| return fail(imp, v, what, path, err);
        } else {
            const n = m.get(last) orelse return imp.failFmt("not found: {s}", .{path});
            if (n.kind == .dir) return imp.failFmt("remove: {s} is a directory (remove takes a file)", .{path});
            v.unlink(dir, last) catch |err| return fail(imp, v, what, path, err);
        }
        const new_root = v.commit() catch |err| return fail(imp, v, what, path, err);
        _ = heads.set(a, store, &st.said, head, new_root) catch |err| return if (err == error.OutOfMemory) error.OutOfMemory else imp.failWith("store error");
    }

    /// A program running in a step (the thread's, or an in-VM callee): its record, the record's
    /// CID, and how it is installed (looked up at its first write, call or statement, then kept for
    /// the step).
    const Running = struct { record: Value, cid: []const u8, install: ?Install = null };

    /// How a program record is installed (K1): `app` — listed under `programs` in the app record at
    /// `<app>/app` for the `app` its record names, so it writes `<app>/…` and nothing else; `none` —
    /// any other record, which runs but writes no file, states no fact and holds no grant.
    pub const Install = enum { app, none };

    fn mapHasCid(m: ?Value, c: []const u8) bool {
        const v = m orelse return false;
        if (v != .map) return false;
        for (v.map) |e| if (Value.cidOf(e.value)) |x| if (std.mem.eql(u8, x, c)) return true;
        return false;
    }

    /// The lookup over the tables as they stand (the store's state at this point in the log — the
    /// same on replay).
    pub fn installedIn(a: std.mem.Allocator, store: Store, c: []const u8, record: Value) !Install {
        const app = Value.str(record.get("app")) orelse return .none;
        const ar = (try appRecord(a, store, app)) orelse return .none;
        return if (mapHasCid(ar.get("programs"), c)) .app else .none;
    }

    /// A running program's party name for call permissions and kernel services (grants.zig): an
    /// installed app's program is its app's name; a record a step put has none.
    pub fn partyOf(record: Value, install: Install) ?[]const u8 {
        if (install == .none) return null;
        return Value.str(record.get("app"));
    }

    /// Why the program running now (`me`) may not launch key work (`sign`) — the `signer` kernel
    /// service (grants.zig) — or null when it may.
    fn signerProblem(a: std.mem.Allocator, store: Store, me: *Running) !?[]const u8 {
        if (me.install == null) me.install = try installedIn(a, store, me.cid, me.record);
        const party = partyOf(me.record, me.install.?) orelse return try std.fmt.allocPrint(a, "sign: {s} (a program record no app lists) does not hold the signer service", .{fmtCid(a, me.cid)});
        if (try grants.holdsService(a, store, null, party, grants.SIGNER)) return null;
        return try std.fmt.allocPrint(a, "sign: {s} does not hold the signer service", .{party});
    }

    /// Why `caller` (the program running now) may not call `prog` (`callee`, its record) under
    /// `name`, or null when it may: both installed, and the grants' `calls` approve (caller app,
    /// callee app, name) exactly, or "*".
    fn namedCallProblem(a: std.mem.Allocator, store: Store, caller: *Running, prog: []const u8, callee: Value, name: []const u8) !?[]const u8 {
        if (!grants.isCallName(name)) return try std.fmt.allocPrint(a, "callAs: the name is not 1 to {d} bytes of UTF-8 with no NUL", .{grants.MAX_NAME});
        if (caller.install == null) caller.install = try installedIn(a, store, caller.cid, caller.record);
        const from = partyOf(caller.record, caller.install.?) orelse return try a.dupe(u8, "callAs: a named call needs an installed caller (this program record was put by a step)");
        const to = partyOf(callee, try installedIn(a, store, prog, callee)) orelse return try std.fmt.allocPrint(a, "callAs: {s} is no installed app's program", .{fmtCid(a, prog)});
        if (try grants.mayCall(a, store, null, from, to, name)) return null;
        return try std.fmt.allocPrint(a, "callAs: {s} is not approved to call {s} as {s}", .{ from, to, try json.quoted(a, name) });
    }

    /// Why `frame` is not a request a signing thread does, or null (design 6): a BRC-100 request
    /// frame that decodes, of a served call (sign_calls), not the identity key (the input's
    /// `self.identity`: no key work).
    fn signFrameProblem(a: std.mem.Allocator, frame: []const u8) !?[]const u8 {
        const q = brc100.decode(frame) catch |err| return switch (err) {
            error.UnknownCall => try std.fmt.allocPrint(a, "sign: call {s} is not a key operation (8, 11, 12, 13, 15)", .{if (frame.len > 0) try std.fmt.allocPrint(a, "{d}", .{frame[0]}) else "undefined"}),
            error.BadFrame => "sign: the frame is not a BRC-100 request frame",
        };
        for (sign_calls) |op| {
            if (op == q.op) break;
        } else return try std.fmt.allocPrint(a, "sign: call {d} is not served (a verdict is the program's own: verifyHmac, verifySignature)", .{@intFromEnum(q.op)});
        if (q.op == .get_public_key and q.identity) return "sign: the identity key is the input's self.identity (no key work)";
        return null;
    }

    /// `sign(frame)` (design 6): key work is a launched thread. A BRC-100 request frame (8, 11, 12,
    /// 13, 15), from a program holding the `signer` service (the signer app) → the identity of the
    /// signing thread opened for it when this step ends: an origin {kind: "thread", sign: <the
    /// frame>, cause: {thread, step?, place}} — `sign` in place of a program, so no program runs. No
    /// answer in the step; the launcher waits on the thread. In an in-VM callee as in the thread's own
    /// program (one step, one list of launches).
    fn hSign(imp: *program.Imports, frame: []const u8) program.Err![]const u8 {
        const st = stepOf(imp);
        const a = st.a;
        if (try signFrameProblem(a, frame)) |why| return imp.failWith(why);
        if (signerProblem(a, st.rt.store, &st.progs.items[st.progs.items.len - 1]) catch return imp.failWith("store error")) |why| return imp.failWith(why);
        var child = cbor.MapBuilder.init(a);
        try child.put("kind", cbor.string("thread"));
        try child.put("sign", .{ .bytes = try a.dupe(u8, frame) });
        try child.put("cause", try causeValue(a, st.origin, st.before, st.launched.items.len));
        const c = cbor.cidOfValue(a, child.value()) catch return imp.failWith("the frame is not IPLD");
        try st.children.append(child.value());
        try st.launched.append(c);
        return c;
    }

    /// The `state` import (runtime stage B; was `emit`, #65, #119; SPEC 5): a fact {event: <a name
    /// under the stating app's>, …fields}. Its content — the map without `event` (log.zig contentOf)
    /// — is stored under its own hash; listed in the step record's `stated` as {name, value: <its link>}, it lands
    /// with the step's write; no signature, no signer call. It answers the content's ID (R3: "ID in,
    /// ID back"). A message to a key is out of this cut (SPEC 5): refused.
    fn hState(imp: *program.Imports, msg: []const u8) program.Err![]const u8 {
        const st = stepOf(imp);
        const a = st.a;
        const m = cbor.decode(a, msg) catch return imp.failWith("state: the fact is not dag-cbor");
        if (m != .map) return imp.failWith("state: want {event: <name>, …fields}");
        const ev = m.get("event") orelse {
            if (m.get("to") != null) return imp.failWith("state: a message to a key is out of this cut (skein next: state a fact under the app's name, or call in-VM)");
            return imp.failWith("state: want {event: <name>, …fields}");
        };
        const name = Value.str(ev) orelse return imp.failWith("state: `event` is a name");
        try factName(st, imp, "state", name);
        return listContent(st, imp, name, try logm.contentOf(a, m));
    }

    /// The `stateId` import (runtime stage B, objects, R3): the fact `name` (under the stating app's
    /// name, as `state`'s) whose content is the one `id` names — listed as {name, value: id}: nothing
    /// put, nothing hashed again. The ID is taken only when it was handed into this step (what its
    /// thread was started on, a `facts` row's id, what the step itself stated:
    /// StepState.handed); any other is refused, naming it.
    fn hStateId(imp: *program.Imports, name: []const u8, id: []const u8) program.Err!void {
        const st = stepOf(imp);
        const a = st.a;
        try factName(st, imp, "stateId", name);
        if (!st.handed.contains(id)) return imp.failFmt("stateId: the ID {s} was not handed to this step (an ID is taken when this step was handed it: its thread's opening arrival, a `facts` row's id, what it stated)", .{fmtCid(a, id)});
        _ = try st.said.list(try a.dupe(u8, name), try a.dupe(u8, id));
    }

    /// Why `name` is no fact the program running now may state (`what`: the import), as an import
    /// error: a name not empty with no space or NUL, a slash path of segments (0.5.0), under the
    /// stating app's own name — the event index's key (index.zig `events`), as a head is under its
    /// app's name.
    fn factName(st: *StepState, imp: *program.Imports, comptime what: []const u8, name: []const u8) program.Err!void {
        const a = st.a;
        if (!dispatch.isBox(name)) return imp.failFmt(what ++ ": event {s}: a name is not empty and has no space or NUL", .{try json.quoted(a, name)});
        const app = try callingApp(st, imp);
        if (!logm.isEventName(name)) return imp.failFmt(what ++ ": event {s}: a name is a slash path of segments: no empty segment, no space or NUL", .{try json.quoted(a, name)});
        if (app == null or !logm.underApp(name, app.?)) return imp.failFmt(what ++ ": event {s}: an app states facts under its own name", .{try json.quoted(a, name)});
    }

    /// The `srv` import (plan-host-events.md section 9): a service request. The kernel states the fact
    /// `kernel/srv/<service>/<path>` under its own name (log.zig srvFact): its content {from: <the
    /// calling app>, request: <the record passed>} — `from` the app of
    /// the program running now (the thread's, or an in-VM callee's), never set by the caller. Listed
    /// in the step record's `stated` like a stated fact, so a replay and a rebuild derive it from the log as they
    /// derive stated facts; its version is the step's tick and its position. No permission check: any
    /// installed app may ask any service, and the kernel knows no list of services. No answer, no
    /// thread. Only the shape is refused: the service one name segment, not empty; the path not
    /// empty; neither with a NUL; the name a fact's name (log.zig isEventName); the record dag-cbor.
    fn hSrv(imp: *program.Imports, service: []const u8, path: []const u8, record: []const u8) program.Err!void {
        const st = stepOf(imp);
        const a = st.a;
        const app = (try callingApp(st, imp)) orelse return imp.failWith("srv: the calling program is not installed (an app's program), so it makes no service request");
        const req = cbor.decode(a, record) catch return imp.failWith("srv: the record is not dag-cbor");
        const f = switch (try logm.srvFact(a, service, path, app, req)) {
            .ok => |x| x,
            .bad => |why| return imp.failWith(why),
        };
        _ = try listContent(st, imp, f.name, f.record);
    }

    /// What one BEEF handed to the chain came to (chainOne): passed (its subject), refused (the
    /// chain's word), or the host's fault.
    const Submitted = union(enum) { pass: Follow, refused: Refusal, fault: []const u8 };

    /// One BEEF to the chain's one host function, exactly as kernel.beef hands its body (chainSubmit):
    /// the pass read as kernel.beef reads it (passTx); a pass that is not one is the host's fault.
    fn chainOne(rt: *Runtime, a: std.mem.Allocator, beef: []const u8) !Submitted {
        var req = cbor.MapBuilder.init(a);
        try req.put("beef", .{ .bytes = beef });
        return switch (try rt.chainSubmit(a, req.value())) {
            .fault => |t| .{ .fault = t },
            .refused => |x| .{ .refused = x },
            .pass => |p| if (try passTx(a, p)) |f| .{ .pass = f } else .{ .fault = "BadAnswer" },
        };
    }

    /// What `submit` hands the program: {pass: {txid, version, status}} | {refused: {status, code?,
    /// reason}}.
    fn submittedBytes(a: std.mem.Allocator, r: Submitted) ![]const u8 {
        var m = cbor.MapBuilder.init(a);
        switch (r) {
            .pass => |f| try m.put("pass", try followValue(a, f)),
            .refused => |x| {
                var e = cbor.MapBuilder.init(a);
                try e.put("status", cbor.int(x.status));
                if (x.code) |c| try e.put("code", cbor.string(c));
                try e.put("reason", cbor.string(x.reason));
                try m.put("refused", e.value());
            },
            .fault => unreachable,
        }
        return cbor.encode(a, m.value());
    }

    /// THE `submit` IMPORT in a step (plan-ka-chain 8): a BEEF handed to the chain through its one
    /// host function, the same tool and the same input as a route's kernel.beef. The calling app
    /// (the program running now: an in-VM callee's own) holds the kernel service `chain` (the rule
    /// kernel.beef asks of its row's app). Passed: the step follows the transaction
    /// (followStatement), and what the chain would record — its half, worked out over the step's
    /// earlier calls' (the host's pending read) — rides the step's write, or is dropped with the step
    /// when it fails (step). Refused: the chain's word, handed as it is; nothing kept. A fault is the
    /// host's: the step does not end, nothing is written (error.ChainFault, M-17). Any number per step.
    fn hSubmit(imp: *program.Imports, beef: []const u8) program.Err![]const u8 {
        const st = stepOf(imp);
        const a = st.a;
        const app = (try callingApp(st, imp)) orelse return imp.failWith("submit: the calling program is not installed (an app's program), so it submits nothing");
        const holds = grants.holdsService(a, st.rt.store, st.said.pending(), app, grants.CHAIN) catch |err| switch (err) {
            error.OutOfMemory => return error.OutOfMemory,
            else => return imp.failWith("store error"),
        };
        if (!holds) return imp.failFmt("submit: the calling app ({s}) does not hold the chain service", .{app});
        st.rt.chain_called = true;
        const r = st.rt.chainOne(a, beef) catch |err| switch (err) {
            error.OutOfMemory => return error.OutOfMemory,
            else => return imp.failWith("store error"),
        };
        switch (r) {
            .fault => |t| {
                st.chain_fault = t;
                return imp.failFmt("submit: the chain: {s}", .{t});
            },
            .refused => {},
            .pass => |f| st.rt.followStatement(a, &st.said, try followValue(a, f)) catch |err| switch (err) {
                error.OutOfMemory => return error.OutOfMemory,
                else => return imp.failWith("store error"),
            },
        }
        return submittedBytes(a, r) catch |err| switch (err) {
            error.OutOfMemory => return error.OutOfMemory,
            else => return imp.failWith("submit: the answer"),
        };
    }

    /// Put a fact's content (its block, under its own hash) and list it under `name`: its CID,
    /// handed to the step from then on (R3: what it stated).
    fn listContent(st: *StepState, imp: *program.Imports, name: []const u8, content: Value) program.Err![]const u8 {
        const c = st.rt.store.put(st.a, content) catch return imp.failWith("state: the fact is not IPLD, or a store error");
        try st.handed.put(c, {});
        return st.said.list(name, c);
    }

    /// 0.5.2: the app of the program running now (the thread's, or an in-VM callee's) when its
    /// record is installed, else null.
    fn callingApp(st: *StepState, imp: *program.Imports) program.Err!?[]const u8 {
        const run_ = &st.progs.items[st.progs.items.len - 1];
        if (run_.install == null) run_.install = installedIn(st.a, st.rt.store, run_.cid, run_.record) catch return imp.failWith("store error");
        return if (run_.install.? == .none) null else Value.str(run_.record.get("app"));
    }

    /// 0.5.2: a fact's name a subscription may take: an event name (a slash path, no empty
    /// segment, no space or NUL).
    fn onName(imp: *program.Imports, what: []const u8, name: []const u8) program.Err!void {
        if (!logm.isEventName(name)) return imp.failFmt("{s}: {s} is not a fact's name (a slash path of segments: no empty segment, no space or NUL)", .{ what, try json.quoted(stepOf(imp).a, name) });
    }

    /// `on(name, class)` (SPEC 5; the step model): the calling app registers a class of one of its
    /// programs on the facts named `name` — its `start` runs on each with {firing: {name, record,
    /// passed: []}}; kept when the step ends without error (on.zig). Always a class: an empty one is
    /// refused.
    fn hOn(imp: *program.Imports, name: []const u8, func: []const u8) program.Err!void {
        const st = stepOf(imp);
        const a = st.a;
        try onName(imp, "on", name);
        if (func.len == 0) return imp.failWith("on: name the class to start on each fact (`on(name, class)`)");
        const app = (try callingApp(st, imp)) orelse return imp.failWith("on: the calling program is not installed (an app's program), so it has no subscriptions");
        const ps = onm.programsOf(a, st.rt.store, app) catch return imp.failWith("store error");
        switch (onm.handlerOf(a, func, app, ps) catch return error.OutOfMemory) {
            .bad => |why| return imp.failFmt("on: {s}", .{why}),
            .ok => |h| _ = onm.set(a, st.rt.store, &st.said, name, app, h.role, h.func, true) catch |err| return if (err == error.OutOfMemory) error.OutOfMemory else imp.failWith("store error"),
        }
    }

    /// 0.5.3: `off(name, fn)` — the calling app's one subscription of `fn` to `name` ends (the
    /// same two arguments as `on`), when the step ends without error (on.zig).
    fn hOff(imp: *program.Imports, name: []const u8, func: []const u8) program.Err!void {
        const st = stepOf(imp);
        const a = st.a;
        try onName(imp, "off", name);
        const app = (try callingApp(st, imp)) orelse return imp.failWith("off: the calling program is not installed (an app's program), so it has no subscriptions");
        const ps = onm.programsOf(a, st.rt.store, app) catch return imp.failWith("store error");
        switch (onm.handlerOf(a, func, app, ps) catch return error.OutOfMemory) {
            .bad => |why| return imp.failFmt("off: {s}", .{why}),
            .ok => |h| _ = onm.set(a, st.rt.store, &st.said, name, app, h.role, h.func, false) catch |err| return if (err == error.OutOfMemory) error.OutOfMemory else imp.failWith("store error"),
        }
    }

    /// The `facts` import (runtime stage B; was `events`): the fact index read (program.zig
    /// eventsRead); 0.8.0: with the facts this step (and its in-VM callees, one list) stated so
    /// far, at the versions its step record will give them. Each row's `id` is handed to the step (R3).
    fn hFacts(imp: *program.Imports, query: []const u8) program.Err![]const u8 {
        const st = stepOf(imp);
        const a = st.a;
        const q = switch (program.eventsQueryOf(a, query) catch return error.OutOfMemory) {
            .ok => |x| x,
            .bad => |why| return imp.failWith(why),
        };
        if (q.source != null) return imp.failWith("facts: source: a step reads only what its instance holds");
        const pending = st.said.pending();
        const rows = program.eventsValueWith(a, st.rt.store, q, pending) catch |err| return if (err == error.OutOfMemory) error.OutOfMemory else imp.failFmt("facts: {s}", .{@errorName(err)});
        for (rows.array) |r| if (Value.cidOf(r.get("id"))) |c| try st.handed.put(c, {});
        return cbor.encode(a, rows) catch |err| if (err == error.OutOfMemory) error.OutOfMemory else imp.failFmt("facts: {s}", .{@errorName(err)});
    }

    fn eventsAnswer(imp: *program.Imports, a: std.mem.Allocator, store: Store, query: []const u8, pending: ?program.Pending) program.Err![]const u8 {
        const q = switch (program.eventsQueryOf(a, query) catch return error.OutOfMemory) {
            .ok => |x| x,
            .bad => |why| return imp.failWith(why),
        };
        return program.eventsReadWith(a, store, q, pending) catch |err| switch (err) {
            error.OutOfMemory => error.OutOfMemory,
            error.UnknownSource => imp.failFmt("facts: source {s}: no such source", .{q.source.?}),
            else => imp.failFmt("facts: {s}", .{@errorName(err)}),
        };
    }

    // ------------------------------------------------------------ calls (#40)

    /// An in-VM call from a step: the function `ref` ("<app>.<fn>", "<app>.<role>.<fn>"; resolveFn,
    /// as a route's handler) runs as part of the step — its facts, file writes and launches (signing
    /// threads included) are the step's, on the step's fuel and clock — with its own input.
    fn hCall(imp: *program.Imports, ref: []const u8, arg: []const u8) program.Err![]const u8 {
        return stepCall(imp, ref, null, arg);
    }

    /// A named in-VM call from a step (call permissions): checked against the grants' `calls`
    /// before the callee runs; the callee's input carries the name as `as`.
    fn hCallAs(imp: *program.Imports, ref: []const u8, name: []const u8, arg: []const u8) program.Err![]const u8 {
        return stepCall(imp, ref, name, arg);
    }

    fn stepCall(imp: *program.Imports, ref: []const u8, name: ?[]const u8, arg: []const u8) program.Err![]const u8 {
        const st = stepOf(imp);
        const a = st.a;
        if (st.depth >= MAX_CALL_DEPTH) return imp.failWith("call: nested too deep");
        const f = try resolveCallee(imp, a, st.rt.store, ref);
        const loaded = try loadCallee(st.rt, st.rt.store, imp, a, f.program, st.compiler, ref);
        if (name) |n| if (namedCallProblem(a, st.rt.store, &st.progs.items[st.progs.items.len - 1], f.program, loaded.record, n) catch return imp.failWith("store error")) |why| return imp.failWith(why);
        // #77: the callee's writes are the step's, in the callee's own write scope.
        try st.progs.append(.{ .record = loaded.record, .cid = f.program });
        defer _ = st.progs.pop();
        var ctx = callContext(a, st.rt.store, st.self, f.func, arg, st.origin, st.at, null, st.said.pending()) catch |err| return imp.failFmt("call: {s}", .{@errorName(err)});
        // Call permissions: the checked name, written by the kernel only (a nameless call has none).
        if (name) |n| try ctx.put("as", cbor.string(n));
        const saved = st.input;
        st.input = cbor.encode(a, ctx.value()) catch return error.OutOfMemory;
        st.depth += 1;
        defer {
            st.input = saved;
            st.depth -= 1;
        }
        return runCallee(imp, a, st.rt, loaded, ref, st.host.?, st.svc.?);
    }

    /// A call's `ref` as resolveFn finds it in `store`, or the call's error.
    fn resolveCallee(imp: *program.Imports, a: std.mem.Allocator, store: Store, ref: []const u8) program.Err!Resolved {
        return (resolveFn(a, store, ref) catch |err| return if (err == error.OutOfMemory) error.OutOfMemory else imp.failWith("store error")) orelse
            imp.failFmt("call {s}: no such function (\"<app>.<fn>\" or \"<app>.<role>.<fn>\" of an installed app)", .{try json.quoted(a, ref)});
    }

    const Callee = struct { mod: *runner.Compiled, name: []const u8, record: Value };

    /// `compiler`: the fuel compiler the step or call runs under (its `kernel/fuel`).
    fn loadCallee(rt: *Runtime, store: Store, imp: *program.Imports, a: std.mem.Allocator, prog: []const u8, compiler: []const u8, ref: []const u8) program.Err!Callee {
        const p = store.getOpt(a, prog);
        if (!programs.isProgram(p) or !hasWasm(p.?)) return imp.failFmt("call {s}: its program is not a wasm program record in the store", .{ref});
        var msg: []const u8 = "";
        const mod = rt.runner.load(store, a, programs.wasmOf(p.?).?, compiler, &msg) catch |err| return switch (err) {
            error.NotInStore, error.BadHash, error.Compile => imp.failFmt("call {s}: {s}", .{ ref, msg }),
            error.OutOfMemory => error.OutOfMemory,
            else => imp.failFmt("call {s}: {s}", .{ ref, @errorName(err) }),
        };
        return .{ .mod = mod, .name = Value.str(p.?.get("name")).?, .record = p.? };
    }

    fn runCallee(imp: *program.Imports, a: std.mem.Allocator, rt: *Runtime, c: Callee, ref: []const u8, host: *const program.Host, svc: *wasi.Services) program.Err![]const u8 {
        const out = program.runProgramLimit(a, rt.runner, c.mod, c.name, host, svc, CALL_OUTPUT_LIMIT) catch |err| switch (err) {
            // Out of fuel: the callee's fatal is its caller's.
            error.Fatal => {
                imp.fatal = svc.state.fatal;
                return error.Fatal;
            },
            error.OutOfMemory => return error.OutOfMemory,
        };
        if (out.exit_code != 0) return imp.failFmt("call {s}: {s}", .{ ref, lastLine(a, out.stderr, out.exit_code) });
        return out.stdout;
    }

    /// What a step and a call are handed as `self`: {handle, identity} (the instance's facts).
    fn selfValue(a: std.mem.Allocator, g: Self) !Value {
        var m = cbor.MapBuilder.init(a);
        try m.put("handle", cbor.string(g.handle));
        try m.put("identity", .{ .bytes = g.identity });
        return m.value();
    }

    /// The input a called program reads (`kind: "call"`): what it is asked, by whom, and the
    /// instance it runs in — its self (identity, handle, defaults) and the route table as it stands (`routes`, the one a
    /// check read; else read here, in a step with its own statements first: `pending`).
    fn callContext(a: std.mem.Allocator, store: Store, g: Self, func: []const u8, arg: []const u8, caller: ?[]const u8, now: i64, routes: ?[]const dispatch.Row, pending: ?program.Pending) !cbor.MapBuilder {
        var m = cbor.MapBuilder.init(a);
        try m.put("kind", cbor.string("call"));
        try m.put("fn", cbor.string(func));
        try m.put("arg", .{ .bytes = arg });
        if (caller) |c| try m.put("caller", .{ .bytes = c });
        try m.put("now", cbor.int(now));
        try m.put("self", try selfValue(a, g));
        try m.put("defaults", g.defaults);
        const rows = routes orelse try dispatch.current(a, store, pending);
        try m.put("routes", try dispatch.valueOf(a, rows));
        return m;
    }

    pub const CallResult = struct { ok: bool, result: []const u8 = "", err: []const u8 = "", fuel: u64 };

    /// The kernel's `call` (#40): run `prog`'s entry as a function over the current state and return
    /// what it wrote to stdout. No entry, no writes: files, facts and the log are read as they stand.
    /// It launches nothing: no key work (`sign` is refused). Fuel is limited by `callFuelLimit` and
    /// reported.
    pub fn call(rt: *Runtime, a: std.mem.Allocator, prog: []const u8, func: []const u8, arg: []const u8, caller: ?[]const u8, now: i64) !CallResult {
        return (try rt.callIn(a, rt.store, try selfOf(a, rt.store, null), prog, func, arg, caller, now, .{})).result;
    }

    /// How a call runs: a plain call; a check's (`seed`: the arrival record's CID — the
    /// deterministic profile; `routes`: the route table the CHECK read, read once per check); a
    /// read row's (`read`: the request record's CID).
    const CallMode = struct {
        seed: ?[]const u8 = null,
        routes: ?[]const dispatch.Row = null,
        read: ?[]const u8 = null,
    };

    const CallOut = struct {
        result: CallResult,
        /// Every fact row the call read from another source (a check's: door.relied, Q-D).
        relied: []const Read = &.{},
        /// A check's `submit`s that passed (READY.follow), in order.
        follows: []const Follow = &.{},
        /// A check's `submit` that faulted (the host's fault, M-17): its text.
        chain_fault: ?[]const u8 = null,
    };

    /// A call (#40), a check's in the deterministic profile (CHECK), or a read
    /// row's. Its random is the one rule (syscalls.Entropy.seeded), seeded by what it runs on and
    /// never by a head: a check's and a read row's by the request record's CID and what runs,
    /// (program, fn); a plain call's by its input (program, fn, arg, caller) alone.
    fn callIn(rt: *Runtime, a: std.mem.Allocator, store: Store, self: ?Self, prog: []const u8, func: []const u8, arg: []const u8, caller: ?[]const u8, now: i64, mode: CallMode) !CallOut {
        const g = self orelse return .{ .result = .{ .ok = false, .err = "call: no first step", .fuel = 0 } };
        var cs = CallState{ .rt = rt, .store = store, .a = a, .meter = undefined, .random = undefined, .self = g, .progs = .init(a), .check = mode.seed != null };
        var meter = engine.Meter.init(callFuelLimit(g.defaults));
        cs.meter = &meter;
        if (mode.seed orelse mode.read) |rc| {
            // Design 2b-2: a check's (and a read row's) random is seeded by its request (the arrival
            // record's CID) and what runs, never by the newest step — the admitting step may land
            // after steps the check did not see, and the check does not run again for that.
            cs.random = syscalls.Entropy.seeded(rc, try std.mem.concat(a, u8, &.{ prog, func }));
        } else {
            var in = cbor.MapBuilder.init(a);
            try in.put("program", cbor.cidv(prog));
            try in.put("fn", cbor.string(func));
            try in.put("arg", .{ .bytes = arg });
            try in.put("caller", if (caller) |c| Value{ .bytes = c } else .null);
            cs.random = syscalls.Entropy.seeded(try cbor.encode(a, in.value()), "");
        }
        cs.clock.drive(@as(i128, now) * 1_000_000);
        cs.clock.meter = &meter;
        var ctx = try callContext(a, store, g, func, arg, caller, now, mode.routes, null);
        if (mode.seed != null) {
            try ctx.put("check", .{ .bool = true });
        } else if (mode.read != null) {
            try ctx.put("read", .{ .bool = true });
        }
        cs.input = try cbor.encode(a, ctx.value());
        var host = callHost;
        host.ctx = &cs;
        var rs = wasi.RunState{ .meter = &meter };
        var svc = wasi.Services{ .ctx = &cs, .state = &rs, .clock = csClock, .random = csRandom };
        cs.svc = &svc;
        cs.host = &host;
        var imp = program.Imports{ .host = &host, .alloc = a };
        cs.compiler = (try fuelCompiler(a, store, null)) orelse return .{ .result = .{ .ok = false, .err = NO_FUEL_COMPILER, .fuel = 0 } };
        const loaded = loadCallee(rt, store, &imp, a, prog, cs.compiler, func) catch |err| switch (err) {
            error.Failed => return .{ .result = .{ .ok = false, .err = imp.last_error, .fuel = 0 } },
            else => return err,
        };
        try cs.progs.append(.{ .record = loaded.record, .cid = prog });
        const out = program.runProgramLimit(a, rt.runner, loaded.mod, loaded.name, &host, &svc, CALL_OUTPUT_LIMIT) catch |err| switch (err) {
            error.Fatal => {
                const f = rs.fatal orelse wasi.Fatal{ .message = "fatal" };
                return .{ .result = .{ .ok = false, .err = if (f.kind == .fuel) runner.FUEL_EXHAUSTED else f.message, .fuel = meter.used() }, .chain_fault = cs.chain_fault };
            },
            error.OutOfMemory => return error.OutOfMemory,
        };
        if (out.exit_code != 0) return .{ .result = .{ .ok = false, .err = lastLine(a, out.stderr, out.exit_code), .fuel = meter.used() }, .chain_fault = cs.chain_fault };
        return .{ .result = .{ .ok = true, .result = out.stdout, .fuel = meter.used() }, .relied = cs.relied.items, .follows = cs.follows.items, .chain_fault = cs.chain_fault };
    }

    /// A call's world: the store it reads (it writes nothing), its clock, its random, its fuel.
    const CallState = struct {
        rt: *Runtime,
        /// What the call reads: the runtime's store, or a view of it as committed.
        store: Store,
        a: std.mem.Allocator,
        meter: *engine.Meter,
        /// The fuel compiler the host counts the call's code with (the instance's `kernel/fuel`).
        compiler: []const u8 = "",
        clock: syscalls.ThreadClock = .{},
        random: syscalls.Entropy,
        input: []const u8 = "",
        svc: ?*wasi.Services = null,
        host: ?*const program.Host = null,
        depth: u8 = 0,
        /// The instance's self as the call reads it (the runtime's store, or the view's).
        self: Self,
        /// The program running now (the call's, and under it each nested callee): who makes a named
        /// call (call permissions).
        progs: std.array_list.Managed(Running),
        /// Every fact row it read from another source (`facts` with a source), in order.
        relied: std.ArrayListUnmanaged(Read) = .empty,
        /// A check's call (CallMode.seed): `submit` is bound (its half rides the admitting step); in
        /// a read row or a plain call it is not (they write nothing).
        check: bool = false,
        /// A check's `submit`s that passed, in order.
        follows: std.ArrayListUnmanaged(Follow) = .empty,
        /// A check's `submit` that faulted (the host's fault): its text.
        chain_fault: ?[]const u8 = null,
    };

    const callHost = program.Host{
        .ctx = undefined,
        .input = cInput,
        .launch = cLaunch,
        .sign = cSign,
        .state = cState,
        .stateId = cStateId,
        .srv = cSrv,
        .submit = cSubmit,
        .call = cCall,
        .callAs = cCallAs,
        .facts = cFacts,
        .read = cRead,
        .list = cList,
        .write = cWrite,
        .remove = cRemove,
        .on = cOn,
        .off = cOff,
    };

    fn callOf(imp: *program.Imports) *CallState {
        return @ptrCast(@alignCast(imp.host.ctx));
    }
    fn csClock(ctx: *anyopaque, _: u32) u64 {
        const cs: *CallState = @ptrCast(@alignCast(ctx));
        return @intCast(cs.clock.read());
    }
    fn csRandom(ctx: *anyopaque, out: []u8) void {
        const cs: *CallState = @ptrCast(@alignCast(ctx));
        cs.random.fill(out);
    }
    fn readOnly(imp: *program.Imports, what: []const u8) program.Err {
        return imp.failFmt("{s}: a call reads only (no entry, no writes)", .{what});
    }
    fn cInput(imp: *program.Imports) []const u8 {
        return callOf(imp).input;
    }
    fn cLaunch(imp: *program.Imports, _: []const u8, _: []const u8) program.Err![]const u8 {
        return readOnly(imp, "launch");
    }
    /// A kernel call writes no file: a step (or its in-VM callee) does.
    fn cWrite(imp: *program.Imports, _: []const u8, _: []const u8) program.Err!void {
        return readOnly(imp, "write");
    }
    fn cRemove(imp: *program.Imports, _: []const u8) program.Err!void {
        return readOnly(imp, "remove");
    }
    /// A kernel call states nothing: only a step states facts.
    fn cState(imp: *program.Imports, _: []const u8) program.Err![]const u8 {
        return imp.failWith("state: a kernel call states nothing (state from a step)");
    }
    fn cStateId(imp: *program.Imports, _: []const u8, _: []const u8) program.Err!void {
        return imp.failWith("stateId: a kernel call states nothing (state from a step)");
    }
    /// A kernel call states nothing: a service request is made by a step.
    fn cSrv(imp: *program.Imports, _: []const u8, _: []const u8, _: []const u8) program.Err!void {
        return imp.failWith("srv: not in a check or a read (a service request is made by a step)");
    }
    /// The `submit` import in a call (plan-ka-chain 8). In a check (and its in-VM callees): as a
    /// step's (hSubmit), its half riding the admitting step's write (the CHECK's half), its pass
    /// followed by that step (READY.follow); a fault is the CHECK's 500 ERR_CHECK whatever the check
    /// answers (runCheck). In a read row or a plain call: the rule of every writing import in a call
    /// (M-16) — it writes nothing, so a submit has no write to ride.
    fn cSubmit(imp: *program.Imports, beef: []const u8) program.Err![]const u8 {
        const cs = callOf(imp);
        if (!cs.check) return readOnly(imp, "submit");
        const a = cs.a;
        const run_ = &cs.progs.items[cs.progs.items.len - 1];
        if (run_.install == null) run_.install = installedIn(a, cs.store, run_.cid, run_.record) catch return imp.failWith("store error");
        const app = if (run_.install.? == .none) return imp.failWith("submit: the calling program is not installed (an app's program), so it submits nothing") else Value.str(run_.record.get("app")) orelse return imp.failWith("submit: the calling program names no app");
        const holds = grants.holdsService(a, cs.store, null, app, grants.CHAIN) catch |err| switch (err) {
            error.OutOfMemory => return error.OutOfMemory,
            else => return imp.failWith("store error"),
        };
        if (!holds) return imp.failFmt("submit: the calling app ({s}) does not hold the chain service", .{app});
        const r = cs.rt.chainOne(a, beef) catch |err| switch (err) {
            error.OutOfMemory => return error.OutOfMemory,
            else => return imp.failWith("store error"),
        };
        switch (r) {
            .fault => |t| {
                cs.chain_fault = t;
                return imp.failFmt("submit: the chain: {s}", .{t});
            },
            .refused => {},
            .pass => |f| try cs.follows.append(a, f),
        }
        return submittedBytes(a, r) catch |err| switch (err) {
            error.OutOfMemory => return error.OutOfMemory,
            else => return imp.failWith("submit: the answer"),
        };
    }
    fn cOn(imp: *program.Imports, _: []const u8, _: []const u8) program.Err!void {
        return readOnly(imp, "on");
    }
    fn cOff(imp: *program.Imports, _: []const u8, _: []const u8) program.Err!void {
        return readOnly(imp, "off");
    }
    fn cFacts(imp: *program.Imports, query: []const u8) program.Err![]const u8 {
        const cs = callOf(imp);
        const q = switch (program.eventsQueryOf(cs.a, query) catch return error.OutOfMemory) {
            .ok => |x| x,
            .bad => |why| return imp.failWith(why),
        };
        const src = q.source orelse return eventsAnswer(imp, cs.a, cs.store, query, null);
        // Another source's facts: each row read is one the call stood on (door.relied, Q-D).
        const rows = (cs.store.sourceEvents(cs.a, q) catch |err| switch (err) {
            error.OutOfMemory => return error.OutOfMemory,
            else => return imp.failFmt("facts: {s}", .{@errorName(err)}),
        }) orelse return imp.failFmt("facts: source {s}: no such source", .{src});
        for (rows) |r| try cs.relied.append(cs.a, .{ .source = src, .name = r.name, .version = r.version, .cid = r.cid });
        const v = program.sourceRowsValue(cs.a, rows) catch |err| switch (err) {
            error.OutOfMemory => return error.OutOfMemory,
            else => return imp.failFmt("facts: {s}", .{@errorName(err)}),
        };
        return cbor.encode(cs.a, v) catch |err| switch (err) {
            error.OutOfMemory => return error.OutOfMemory,
            else => return imp.failFmt("facts: {s}", .{@errorName(err)}),
        };
    }
    /// Files by path over the store the call reads (a check's, a read's: as committed).
    fn cRead(imp: *program.Imports, path: []const u8) program.Err![]const u8 {
        const cs = callOf(imp);
        return readPath(imp, cs.a, .{ .store = cs.store }, path);
    }
    fn cList(imp: *program.Imports, path: []const u8) program.Err![]const u8 {
        const cs = callOf(imp);
        return listPath(imp, cs.a, .{ .store = cs.store }, path);
    }
    /// Design 6: a kernel call (a check, a read) does no key work — a signing thread is launched by
    /// a step, and a call launches nothing. A check verifies with bsvz's ProtoWallet in its app.
    fn cSign(imp: *program.Imports, _: []const u8) program.Err![]const u8 {
        return imp.failWith("sign: not in a check or a read (key work is a signing thread, launched by a step)");
    }
    /// A call within a call: the same world (fuel, clock), its own fn and arg; `ref` resolved as
    /// from a step.
    fn cCall(imp: *program.Imports, ref: []const u8, arg: []const u8) program.Err![]const u8 {
        return callCall(imp, ref, null, arg);
    }
    /// A named call within a call: checked as from a step (call permissions).
    fn cCallAs(imp: *program.Imports, ref: []const u8, name: []const u8, arg: []const u8) program.Err![]const u8 {
        return callCall(imp, ref, name, arg);
    }
    fn callCall(imp: *program.Imports, ref: []const u8, name: ?[]const u8, arg: []const u8) program.Err![]const u8 {
        const cs = callOf(imp);
        const a = cs.a;
        if (cs.depth >= MAX_CALL_DEPTH) return imp.failWith("call: nested too deep");
        const f = try resolveCallee(imp, a, cs.store, ref);
        const prog = f.program;
        const func = f.func;
        const loaded = try loadCallee(cs.rt, cs.store, imp, a, prog, cs.compiler, ref);
        if (name) |n| if (namedCallProblem(a, cs.store, &cs.progs.items[cs.progs.items.len - 1], prog, loaded.record, n) catch return imp.failWith("store error")) |why| return imp.failWith(why);
        const outer = cbor.decode(a, cs.input) catch return imp.failWith("call: bad input");
        var m = cbor.MapBuilder.init(a);
        for (outer.map) |e| {
            // `as` is the kernel's for this call alone: never inherited by a nested one.
            if (std.mem.eql(u8, e.key, "fn") or std.mem.eql(u8, e.key, "arg") or std.mem.eql(u8, e.key, "as")) continue;
            try m.put(e.key, e.value);
        }
        try m.put("fn", cbor.string(func));
        try m.put("arg", .{ .bytes = arg });
        if (name) |n| try m.put("as", cbor.string(n));
        try cs.progs.append(.{ .record = loaded.record, .cid = prog });
        defer _ = cs.progs.pop();
        const saved = cs.input;
        cs.input = cbor.encode(a, m.value()) catch return error.OutOfMemory;
        cs.depth += 1;
        defer {
            cs.input = saved;
            cs.depth -= 1;
        }
        return runCallee(imp, a, cs.rt, loaded, ref, cs.host.?, cs.svc.?);
    }
};

/// The step's view of whether `c` is a thread: a record of kind "thread" in the store, or one this
/// step launched (its origin is written when the step ends).
fn isThreadIn(st: anytype, c: []const u8) bool {
    for (st.launched.items) |x| if (std.mem.eql(u8, x, c)) return true;
    const o = st.rt.store.getOpt(st.a, c) orelse return false;
    return std.mem.eql(u8, Value.str(o.get("kind")) orelse "", "thread");
}

fn hasJsSpace(s: []const u8) bool {
    var it = std.unicode.Utf8View.initUnchecked(s).iterator();
    while (it.nextCodepoint()) |c| if (heads.isJsSpace(c)) return true;
    return false;
}

/// Buffer.toString("utf8").trim().
fn jsTrim(a: std.mem.Allocator, b: []const u8) ![]const u8 {
    const s = try cbor.utf8Fix(a, b);
    var start: usize = 0;
    var end: usize = s.len;
    while (start < end) {
        const l = std.unicode.utf8ByteSequenceLength(s[start]) catch 1;
        const c = std.unicode.utf8Decode(s[start .. start + l]) catch break;
        if (!heads.isJsSpace(c)) break;
        start += l;
    }
    while (end > start) {
        var k = end - 1;
        while (k > start and (s[k] & 0xC0) == 0x80) k -= 1;
        const c = std.unicode.utf8Decode(s[k..end]) catch break;
        if (!heads.isJsSpace(c)) break;
        end = k;
    }
    return s[start..end];
}

/// The last line of a program's stderr, or "exit N": what a failed call reports.
fn lastLine(a: std.mem.Allocator, stderr: []const u8, code: i32) []const u8 {
    var t = jsTrim(a, stderr) catch "";
    if (std.mem.lastIndexOfScalar(u8, t, '\n')) |i| t = t[i + 1 ..];
    return if (t.len > 0) t else std.fmt.allocPrint(a, "exit {d}", .{code}) catch "failed";
}

/// A CHECK's outcome as the host frame's value: {refused: {status, code?, reason, principal?,
/// fuel}} | {ready: <the READY package>} | {read: {answer: {status, type?, headers?, body}, fuel,
/// principal?}} | {thread: <the request's thread, there already: follow it>}. An invalid arrival is
/// the frame's error (null here).
pub fn checkOutValue(a: std.mem.Allocator, out: Runtime.CheckOut) !?Value {
    var m = cbor.MapBuilder.init(a);
    switch (out) {
        .invalid => return null,
        .refused => |r| try m.put("refused", try r.value(a)),
        .ready => |v| try m.put("ready", v),
        .thread => |t| try m.put("thread", cbor.cidv(t)),
        .read => |r| {
            var x = cbor.MapBuilder.init(a);
            try x.put("answer", try r.answer.value(a));
            try x.put("fuel", cbor.int(r.fuel));
            if (r.principal) |p| try x.put("principal", .{ .bytes = p });
            try m.put("read", x.value());
        },
    }
    return m.value();
}

/// A COMMIT's outcome as the host frame's value: {committed: {state, thread?}} (the thread the
/// admitting step opened and its state; an answer to a waiting thread opened none: no thread) |
/// {refused: {status, code?, reason, principal?, fuel}} | {again: {kind: "store"}} (design 2b-2,
/// nothing written: a condition lost, check the arrival again, then commit) | {thread: <the
/// request's thread, there already: nothing written, follow it>}. An invalid READY is the frame's error.
pub fn commitOutValue(a: std.mem.Allocator, out: Runtime.CommitOut) !?Value {
    var m = cbor.MapBuilder.init(a);
    switch (out) {
        .invalid, .failed => return null,
        .refused => |r| try m.put("refused", try r.value(a)),
        .thread => |t| try m.put("thread", cbor.cidv(t)),
        .again => |k| {
            var x = cbor.MapBuilder.init(a);
            try x.put("kind", cbor.string(@tagName(k)));
            try m.put("again", x.value());
        },
        .committed => |c| {
            var x = cbor.MapBuilder.init(a);
            try x.put("state", cbor.string(c.state));
            try x.put("thread", cbor.cidv(c.thread));
            try m.put("committed", x.value());
        },
    }
    return m.value();
}

/// WP-K2: a failed write as the host frame's `failed` field. {code: "ERR_NOT_APPENDED"}: nothing of
/// the write is in the store — a COMMIT's READY may be committed again on a fresh writer. The
/// frame's `error` is the error's name.
pub const FAILED_NOT_APPENDED = "ERR_NOT_APPENDED";
pub fn failedValue(a: std.mem.Allocator) !Value {
    var m = cbor.MapBuilder.init(a);
    try m.put("code", cbor.string(FAILED_NOT_APPENDED));
    return m.value();
}

/// Design 2d: the response of a thread (the host's `answer` op, on a view): {answer?} — `answer` its
/// done value, the handler's {status, type?, headers?, body}, once it ended done, a 500 with its
/// error once it ended failed (answerOf); none while it has not ended.
pub fn answerValue(rt: *Runtime, a: std.mem.Allocator, thread: []const u8) !Value {
    const r = try rt.answerOf(a, thread);
    var m = cbor.MapBuilder.init(a);
    if (r.answer) |ans| try m.put("answer", try ans.value(a));
    return m.value();
}

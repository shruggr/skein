// The scheduler (skein next). An instance is
// its settled steps, a store, a route table with roles, and programs. ONE ENTRY POINT (plan-ka-stage5,
// `enter`): one call is one arrival — a request, a due thread, an answer (the chain's status, or a
// subscription's delivery: `sub`), an image — and builds at most ONE step, handed out with its answer; the kernel writes
// nothing. An arrival is admitted in one of two ways — its SENDER is proven (a signed request: the
// kernel verifies the signature itself) or its CONTENT is proven (the row's checks):
//
//   the pass        reads (the store the host bound for the call: a view, or the instance's
//                   writer): the request's signature verified if it has one (door.zig), its row
//                   matched (dispatch.zig: by path; a delivery by its route), the row's role gated
//                   (grants.zig), the row's checks run in order (programs' functions as
//                   deterministic calls). A refusal is answered (`response`, its body the kernel's)
//                   and NOTHING is built; a read row's handler answers as a read-only call; a
//                   request whose thread is there already (the same request: kernel-app stage 1)
//                   answers that thread, before any check runs; otherwise the ADMITTING STEP is
//                   built in the same pass (admit): the blocks the checks named, the stored request
//                   record, its door (a block), the transaction it names — its blocks put to the
//                   host's buffer of the call, the step handed out (`commit`, with the step).
//   the host's write the call's buffer and its one step, in ONE WRITE, held to every read the pass
//                   made — the instance's own keys exactly as the chain's (the
//                   host notes them; the store reads them again at the commit). One changed: nothing
//                   written; the host calls again with the same arrival and time, and that call's
//                   answer is the truth. The admitting step leaves its thread due: the handler's step
//                   is its own call (`{due}`), at that call's time.
//
// NO GUARANTEE RESTS ON THE ORDER A HOST RUNS CALLS IN. Two calls whose writes would contradict each
// other cannot both land: each write is held to what its call read. A host may run passes beside
// each other and write them in any order (skein's stock host writes one step per instance at a time,
// which is that host's own choice); a request never waits for its own handler.
//
// The chain (kernel-app section 6): part of the host interface. The kernel hands it a SUBMISSION — a
// BEEF, a proof or a header — through ONE host function, `chain.check` (chainSubmit), from the
// `submit` import of the one app holding the kernel service `chain` (the chain app): the chain (the
// SDK's chain module, run by the host) validates it, works out its whole half — the records it would
// write and the versions it read — keeps the half with the call and answers pass or refuse at once,
// writing and reserving nothing. The half rides the write of the step that carries the call (a
// check's: the admitting step), its reads that write's conditions. A BEEF a check passes is followed:
// the admitting step states `<the app>/tx/<txid hex>`, the request's body typed with the row's type.
// Every event row is a subscription's route. A fact of another instance arrives WHOLE (the host
// delivers its name, version and content; no instance reads another); the chain area's facts are
// read by the kernel itself (the host's word only wakes the route).
//
// Design 2e and stage S2: every step is a fact — one per write, handed to the store, which settles
// it at the commit (Part B: {parent?, tick, thread, facts, ended, client?, kernel: <this kernel's
// part>}, stated under `kernel/step` and `kernel/thread/<its thread>` at (the next tick, 0): the
// clock) — and what it states besides (its `facts`: an app's facts, `kernel/await/<S>` for each thread it waits on; a commit step's
// `kernel/request/<route>`, `kernel/unique/<key>`, `kernel/taken/…`) at positions 1, 2, …, then the MARKERS of the threads it sets going (kernel-app
// stage 3: `kernel/thread/<it>` naming its opening, withMarkers). Every statement, alike, starts its
// subscriptions through the one path (`fireMarks`); a thread runs only by its own due call. A
// request's handler is its thread's next step after the admitting step: a
// kernel command's `kernel.<op>` (objects, head, route, grant, claim, fuel, session: its answer the done
// value) or an app's class, whose done value is the answer. The instance's first step (enterImage,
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
// `kernel/srv/sub/<source>/<fact>` {route}, each statement one subscription of its own (enterSub).
// Key work (design 6; kernel-app stage 8, the wallet as host calls) is a launched thread:
// `sign(frame)` opens a signing thread whose one step `kernel.sign` asks the instance's wallet (the
// host's `wallet` call, mid-step) and ends done with the answer and the kernel's verdict on it (a
// signature or key it can verify against the instance's key), or failed (the wallet's error, an
// answer that is no result of the call, or one that does not verify).
//
// A step's request (`request(rec)`, hRequest): a step hands a request to a route of its own instance,
// built as stored (no door runs, no type maps; no sender). Its thread is its own, opened as a launch
// is — {kind: "thread", program?, class?, arrival: {request: <the stored record's hash>}, cause: {thread,
// step?, place}} — so no request from outside and no other step's shares it. Its first step, by its own
// due call, is its ADMITTING STEP (`kernel.commit`, admitThread): the row, its role with no sender, the
// body read back by the row's type, the checks, then admitted as from outside; turned away (or a read
// row's answer), the step is written and the thread ends done with the answer. Its handler runs next.
// The step that made it names it in its wait: the outcome comes back through the state.
//
// The kernel's tables: objects (the store); the heads (heads.zig: `kernel/head/<name>`), the grants
// (grants.zig, stage S4) and the route table (dispatch.zig, stage S5) are facts kernel steps state. No
// program import reaches a table or states a head, a grant or a route: a step's file write moves a
// head only in its write scope (an app's `<app>/…`, the kernel stating it for the app), a step's
// `request` reads the route table only to name the handler its thread will run, and everything else
// is a request at a kernel row, taken by the kernel itself.
const std = @import("std");
const chainlib = @import("chain");
const cbor = @import("cbor");
const cidm = @import("cid");
const json = @import("json.zig");
const logm = @import("log.zig");
const bsvz = @import("bsvz");
const heads = @import("heads.zig");
const dispatch = @import("dispatch.zig");
const programs = @import("programs.zig");
const syscalls = @import("syscalls.zig");
const boot_rules = @import("boot_rules.zig");
const program = @import("program.zig");
const runner = @import("runner.zig");
const wasi = @import("wasi.zig");
const engine = @import("engine.zig");
const doorm = @import("door.zig");
const authm = @import("auth.zig");
const grants = @import("grants.zig");
const onm = @import("on.zig");
const bm = @import("boot_manifest.zig");
const storem = @import("store.zig");
const vfsm = @import("vfs.zig");
const treem = @import("tree.zig");
const Store = @import("store.zig").Store;
const brc100 = @import("brc100");
const fuel_compiler = @import("fuel_compiler");
const typesm = @import("types.zig");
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

/// Fuel for a check and a read row, when the instance's defaults do not set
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

/// A call's result (its stdout) may be this big: 64 MiB.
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
    /// A BRC-100 wire frame to the instance wallet → its result frame: in the admitting call the brc104 scheme's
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
    chain_check: ?*const fn (ctx: *anyopaque, a: std.mem.Allocator, req: []const u8) anyerror!doorm.PeerAnswer = null,
    /// plan-ka-chain 8 (M-15): the step running made chain calls (`submit`) and ends failed — the
    /// host drops what they would record (the frame's chain half): a failed step lands nothing,
    /// in the chain area too. Absent: this host has no chain.
    chain_drop: ?*const fn (ctx: *anyopaque) anyerror!void = null,
    /// plan-ka-brc104: the brc104 answer's signer, `brc104.sign` (door.zig answerSignature): asked
    /// once per ENDING STEP of a brc104 request's thread, while the step is built, with the answer as
    /// stated and the client's initialNonce from the session fact; its part, or the host's failure
    /// text (the answer then stands unsigned). No other answer is signed: a read's answer, every
    /// refusal and a check's response are plain. Absent: this host answers no brc104.sign.
    brc104: ?*const fn (ctx: *anyopaque, a: std.mem.Allocator, req: []const u8) anyerror!doorm.PeerAnswer = null,
};

/// What a thread's later steps read from its first step (carriedOf): a request thread's stored
/// request record (`request`, its admitting step's `arrival`) and the door it was admitted by
/// (`door_value`, the block that step's kernel part links as `door`). A launched, subscriber or
/// signing thread has neither.
const Carried = struct {
    request: ?[]const u8 = null,
    door_value: Value = .null,
};

/// What a request's handler answered (the handler contract's answer, a kernel operation's
/// data): {status, type?, headers?, body}.
pub const Answer = struct {
    status: i128,
    type: ?[]const u8 = null,
    headers: ?Value = null,
    body: []const u8 = "",
    /// plan-ka-brc104: the answer's signature part (door.zig answerSignature), added by the kernel
    /// only, to the ending step's answer to a brc104 request; a handler's value never carries it
    /// (ofValue).
    signature: ?Value = null,

    pub fn value(x: Answer, a: std.mem.Allocator) !Value {
        var m = cbor.MapBuilder.init(a);
        try m.put("status", cbor.int(x.status));
        try m.put("type", cbor.optStr(x.type));
        try m.put("headers", x.headers);
        try m.put("body", .{ .bytes = x.body });
        try m.put("signature", x.signature);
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

/// A refusal: the call's answer, with nothing built and nothing written.
pub const Refusal = struct {
    status: i128,
    code: ?[]const u8 = null,
    reason: []const u8,

    /// The refusal as its client is answered (the kernel renders the body of each refusal of its own;
    /// a check's response is the check's): status, type application/json, no headers, body the JSON bytes
    /// {"status":"error","code":<code>,"description":<reason>} (`code` left out when there is none).
    pub fn response(x: Refusal, a: std.mem.Allocator) !Answer {
        const code = if (x.code) |c| try std.fmt.allocPrint(a, "\"code\":{s},", .{try json.quoted(a, c)}) else "";
        const body = try std.fmt.allocPrint(a, "{{\"status\":\"error\",{s}\"description\":{s}}}", .{ code, try json.quoted(a, x.reason) });
        return .{ .status = x.status, .type = "application/json", .headers = .{ .map = &.{} }, .body = body };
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
    /// The one step this call built (putStep): handed out with its answer (enter), null at its start.
    step_out: ?Value = null,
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
        const c = (try program.latestRecord(a, store, name, pending)) orelse return null;
        return (try store.get(a, c)) orelse error.NotFound;
    }

    /// The image's thread, the instance's first: its opening ({kind: "thread", arrival: {image:
    /// <the image record>}}; firstStep puts it).
    fn imageOpening(a: std.mem.Allocator, store: Store, gc: []const u8) !Value {
        var arr = cbor.MapBuilder.init(a);
        try arr.put("image", cbor.cidv(gc));
        return openingFor(a, store, null, arr.value(), null);
    }

    /// Free the runtime (the host closes an instance).
    pub fn deinit(rt: *Runtime) void {
        rt.life.deinit();
        rt.gpa.destroy(rt);
        // WP-K1: no slice into this runtime's freed memory survives it (a kernel opened again).
        last_error = "";
    }

    // ------------------------------------------------------------ the checks

    /// The package as the checks hand it on: the record (kind "request"), who it is from, what they
    /// stored (CID → bytes; null bytes: a block the store held already), what ran.
    const Pkg = struct {
        record: Value,
        principal: ?[]const u8 = null,
        /// The door that proved `principal` (its name: kernel.brc104, kernel.full, <app>.<fn>).
        scheme: ?[]const u8 = null,
        /// The replay key a proven request record is admitted once by (the door's: openDoor), written as
        /// the admitting step's `door.unique` and `kernel/unique/<key>`; null: no signature.
        unique: ?[]const u8 = null,
        /// An event's name (the route): its firing's.
        name: ?[]const u8 = null,
        /// What each check of the row passed on, in row order: the handler's `passed`.
        passed: std.ArrayListUnmanaged(Value) = .empty,
        /// A request's base (K2-3): the bytes of the signed path before the route.
        base: usize = 0,
        ran: std.array_list.Managed(Value),
        blocks: std.StringArrayHashMapUnmanaged(?[]const u8) = .empty,
        /// What a subscription's arrival took (only the kernel's own check of it sets it).
        read: ?Read = null,
        /// Every fact row a check read from the chain area (plan-chain-module 5.3.5 `door.relied`,
        /// Q-D): what the decision stood on.
        relied: std.ArrayListUnmanaged(Read) = .empty,
        /// The BEEFs an app check's `submit`s passed (plan-ka-chain 8): the admitting step follows
        /// each (followStatement), under the submitting app.
        follow: std.ArrayListUnmanaged(Follow) = .empty,
        /// Request types by hash: the type the row names (its module's CID; the door's `type`), and
        /// what its hydrate gave at admission — the object and its ids — which the checks are handed.
        /// Null: the row names none.
        type: ?[]const u8 = null,
        object: Value = .null,
        ids: []const []const u8 = &.{},
    };

    /// A BEEF a check passed (cSubmit): the app that submitted it and its subject's txid (32 bytes,
    /// display order: its hex names `<app>/tx/<txid hex>`).
    const Follow = struct { app: []const u8, txid: []const u8 };

    /// The subject a chain's pass of a BEEF names ({txid: bytes(32) internal order}), display order;
    /// null when the pass is not one.
    fn passTxid(a: std.mem.Allocator, p: Value) !?[]const u8 {
        const internal = Value.bytesOf(p.get("txid")) orelse return null;
        if (internal.len != 32) return null;
        const txid = try a.dupe(u8, internal);
        std.mem.reverse(u8, txid);
        return txid;
    }

    /// What a subscription's arrival took (door.read): the source, the fact's name, its version
    /// (opaque bytes, newer sorts after) and its record's CID.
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

    /// A subscription's arrival (`sub`), as `enterSub` reads it: the source (one path segment) and the
    /// fact (a name) its name `kernel/srv/sub/<source>/<fact>` names; from an instance source, the
    /// fact itself as the host delivered it — its version (opaque bytes, newer sorts after) and its
    /// record (the content, inline). From the chain area (source `chain`) nothing else: the kernel
    /// reads the chain's fact itself (pingCheck).
    const Delivery = struct { source: []const u8, fact: []const u8, version: ?[]const u8 = null, record: ?Value = null };

    /// The source and the fact a subscription's name names, or null: malformed.
    fn deliveryOf(name: []const u8) ?Delivery {
        const prefix = logm.SRV_FACTS ++ logm.SUB_SERVICE ++ "/";
        if (!std.mem.startsWith(u8, name, prefix)) return null;
        const tail = name[prefix.len..];
        const slash = std.mem.indexOfScalar(u8, tail, '/') orelse return null;
        const src = tail[0..slash];
        const fact = tail[slash + 1 ..];
        if (src.len == 0 or !dispatch.isBox(src)) return null;
        if (fact.len == 0 or !dispatch.isBox(fact)) return null;
        return .{ .source = src, .fact = fact };
    }

    const PingOut = union(enum) { ok: Read, refused: Refusal };

    /// The kernel's own check of a subscription's arrival (I-11: before the app's checks; it cannot
    /// be skipped), part one: the subscription — every statement in this instance under
    /// `kernel/srv/sub/<source>/<fact>` (log.zig subFactName; each statement a subscription of its
    /// own, never "the latest replaces the older"). Of those made by the app of the route's handler
    /// (`from`), the latest that names `route` = the arrival's name is a live one (log.zig subOf) —
    /// else 403 ERR_NOT_SUBSCRIBED (none, or that one ends the route). Null: live.
    fn subscribed(a: std.mem.Allocator, store: Store, row: dispatch.Row, route: []const u8, d: Delivery) !?Refusal {
        const app = (dispatch.fnRef(row.handler) orelse return refusal(500, "ERR_CHECK", "the route's row names no handler of an app")).app;
        const sub = try logm.subFactName(a, d.source, d.fact);
        var live: ?bool = null;
        for (try store.events(a, .{ .name = sub })) |r| {
            const s = logm.subOf((try store.get(a, r.record)) orelse return error.NotFound) orelse continue;
            if (std.mem.eql(u8, s.from, app) and std.mem.eql(u8, s.route, route)) live = !s.end;
        }
        if (live == null) return refusal(403, "ERR_NOT_SUBSCRIBED", try std.fmt.allocPrint(a, "{s}: no subscription {s} of {s} names it", .{ route, sub, app }));
        if (!live.?) return refusal(403, "ERR_NOT_SUBSCRIBED", try std.fmt.allocPrint(a, "{s}: the subscription {s} of {s} is ended", .{ route, sub, app }));
        return null;
    }

    /// Part two for a fact an instance delivered: its version newer than the one this route took last
    /// (its latest `kernel/taken/<source>/<fact>/<route>`; none taken: any) — else 409
    /// ERR_NOT_NEWER. Nothing of the source is read: what was delivered is the host's word, its
    /// content judged by the route's own checks. What it takes (door.read).
    fn deliveredCheck(a: std.mem.Allocator, store: Store, route: []const u8, d: Delivery, cid: []const u8) !PingOut {
        const version = d.version.?;
        if (try takenVersion(a, store, d.source, d.fact, route)) |t| if (std.mem.order(u8, version, t) != .gt)
            return .{ .refused = refusal(409, "ERR_NOT_NEWER", try std.fmt.allocPrint(a, "{s}: {s} {s}: not newer than the version taken", .{ route, d.source, d.fact })) };
        return .{ .ok = .{ .source = d.source, .name = d.fact, .version = version, .cid = cid } };
    }

    /// Part two for the chain area (source `chain`; the chain slice): the host's word only wakes the
    /// route and the kernel reads the chain's fact itself (`events` with source `chain`): the version
    /// AFTER the one this route took last, so every version is taken by each route, in order, each its
    /// own arrival (plan-chain-module 5.1 D73); with none taken, the fact's latest (Q-E) — none, or no
    /// chain: 404 ERR_NO_FACT; no version after the one taken: 409 ERR_NOT_NEWER. The package the
    /// app's checks and the handler get: {source, name, version, cid, record} (the record inline); the
    /// record's block is kept with the admitting step (door.blocks).
    fn pingCheck(a: std.mem.Allocator, store: Store, route: []const u8, p: Delivery, pkg: *Pkg) !PingOut {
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
        if (program.isZeroId(f.cid)) {
            // A ZERO HASH (X7): nothing is there — the record null, no block.
            try m.put("record", .null);
            pkg.record = m.value();
        } else {
            try m.put("record", cbor.decode(a, f.record) catch return error.BadSource);
            pkg.record = m.value();
            if (!cidm.hashMatches(f.cid, f.record)) return error.BadSource;
            try pkg.blocks.put(a, f.cid, f.record);
        }
        return .{ .ok = .{ .source = p.source, .name = f.name, .version = f.version, .cid = f.cid } };
    }

    /// The version of `source`'s `fact` the route took last (LATEST(`kernel/taken/…`): the `read`
    /// block a delivery's commit step linked), or null: none taken.
    fn takenVersion(a: std.mem.Allocator, store: Store, source: []const u8, fact: []const u8, route: []const u8) !?[]const u8 {
        const c = (try program.latestRecord(a, store, try logm.takenFactName(a, source, fact, route), null)) orelse return null;
        const r = (try store.get(a, c)) orelse return error.NotFound;
        return Value.bytesOf(r.get("version")) orelse error.BadIndex;
    }

    // ------------------------------------------------------------ ENTER (plan-ka-stage5)

    /// What one call (`enter`) answers: the step it built, with the thread (`commit`, `step` set:
    /// the host writes the call's buffer and this step in one write, held to what the call read);
    /// the thread the arrival belongs to, nothing built (`commit`, no `step`: the host follows it);
    /// or an answer for the client, nothing built (`response`: a read route's, a refusal's, a due
    /// call's 204). `invalid`: an arrival the host made wrong (its defect): the call fails.
    pub const EnterOut = union(enum) {
        commit: struct { thread: []const u8, step: ?Value = null },
        response: Answer,
        invalid: []const u8,
    };

    /// THE ONE ENTRY POINT (plan-ka-stage5): {arrival, time} — time the host's clock for the call,
    /// ns — and the arrival one of {request: {record, base}}, {due: <thread>}, {answer: {from:
    /// "sub", name, body}}, {image: <the boot input's ID>}. One pass: what the arrival
    /// needs is read, checked and (when it is admitted or due) built into ONE step, handed out with
    /// the out; nothing is written here. The host writes it, held to what this call read; when a
    /// read changed it calls again with the same bytes and time.
    pub fn enter(rt: *Runtime, a: std.mem.Allocator, in: Value) !EnterOut {
        rt.step_out = null;
        rt.chain_called = false;
        if (in != .map) return .{ .invalid = "enter: want {arrival, time}" };
        const ns = Value.intOf(in.get("time")) orelse return .{ .invalid = "enter: time is the host's clock for the call, an integer (ns)" };
        if (ns < 0 or ns > std.math.maxInt(i64)) return .{ .invalid = "enter: time is ≥ 0 (ns)" };
        const n: i64 = @intCast(ns);
        const time = syscalls.Stamp{ .sec = @divFloor(n, 1_000_000_000), .nsec = @mod(n, 1_000_000_000) };
        const arrival = in.get("arrival") orelse return .{ .invalid = "enter: no arrival" };
        if (arrival != .map or arrival.map.len != 1) return .{ .invalid = "enter: an arrival is one of {request}, {due}, {answer}, {image}" };
        const kind = arrival.map[0].key;
        const v = arrival.map[0].value;
        var out: EnterOut = undefined;
        if (std.mem.eql(u8, kind, "image")) {
            out = try rt.enterImage(a, Value.cidOf(v) orelse return .{ .invalid = "enter: image: the boot input's ID" }, time);
        } else {
            const g = (try selfOf(a, rt.store, null)) orelse return .{ .invalid = "enter: the instance has no first step" };
            if (std.mem.eql(u8, kind, "request")) {
                out = try rt.enterRequest(a, g, v, time);
            } else if (std.mem.eql(u8, kind, "due")) {
                out = try rt.enterDue(a, Value.cidOf(v) orelse return .{ .invalid = "enter: due: a thread's ID" }, time);
            } else if (std.mem.eql(u8, kind, "answer")) {
                const from = Value.str(v.get("from")) orelse "";
                if (std.mem.eql(u8, from, logm.SUB_SERVICE)) {
                    out = try rt.enterSub(a, g, v, time);
                } else return .{ .invalid = "enter: an answer is from \"sub\"" };
            } else return .{ .invalid = "enter: an arrival is one of {request}, {due}, {answer}, {image}" };
        }
        if (out == .commit) {
            out.commit.step = rt.step_out;
        } else if (rt.step_out != null) return error.StepNotAnswered;
        return out;
    }

    /// A refusal as the call's answer (Refusal.response).
    fn refused(a: std.mem.Allocator, x: Refusal) !EnterOut {
        return .{ .response = try x.response(a) };
    }

    /// A request ({record, base?}: the record as received — the host hands it whole, every header —
    /// `base` the bytes of the signed path before the route, K2-3): its ROW first (404); then the
    /// row's DOOR (openDoor: who signed it, if anyone, and the request built — the record that is
    /// stored; a proven request admitted once); the row's role gated with the sender the door proved,
    /// or none; a read row answered; the row's type maps the body; the same request's thread
    /// followed (the hash of the stored record: the same request = the same thread); a kernel op's
    /// own problem; the row's checks; then admitted — its admitting step built (admit).
    fn enterRequest(rt: *Runtime, a: std.mem.Allocator, g: Self, req: Value, time: syscalls.Stamp) !EnterOut {
        const at = time.ms();
        const store = rt.store;
        if (req != .map) return .{ .invalid = "enter: request: {record, base?}" };
        const received = req.get("record") orelse return .{ .invalid = "enter: request: {record, base?}" };
        if (!logm.isRequest(received)) return .{ .invalid = "enter: a request record {kind: \"request\", payload: {method, path, query, headers, body}, signature?} (log.zig)" };
        // K2-3: the host names where the route starts in the signed path (`base`, bytes); a base
        // outside the path or not on a `/` boundary is the host's defect.
        const signed_path = Value.str(received.get("payload").?.get("path")).?;
        const base = switch (baseOf(req.get("base"), signed_path)) {
            .ok => |b| b,
            .bad => |why| return .{ .invalid = why },
        };
        const rows = try dispatch.current(a, store, null);
        const row = dispatch.forPath(rows, routeOf(signed_path, base).?) orelse return refused(a, refusal(404, "ERR_NOT_FOUND", "no row for this path"));
        const d = switch (try rt.openDoor(a, g, rows, row, received, at)) {
            .refused => |x| return refused(a, x),
            .ok => |o| o,
        };
        if (try gateRow(a, store, row, d.principal)) |x| return refused(a, x);
        const rec = d.record;
        const principal = d.principal;
        const scheme = d.scheme;
        if (row.isRead()) return .{ .response = try rt.readRow(a, store, g, row, rec, try cbor.cidOfValue(a, rec), principal, scheme, base, at) };
        var pkg = Pkg{ .record = rec, .principal = principal, .scheme = scheme, .unique = d.unique, .base = base, .ran = .init(a) };
        try pkg.relied.appendSlice(a, d.relied);
        // Request types by hash: a row that names a type has its body mapped before its checks.
        if (row.type) |tv| if (try rt.typedAdmit(a, tv, &pkg)) |no| return refused(a, no);
        // The stored record: the request its door built, its body as the type mapped it.
        const rc = try cbor.cidOfValue(a, pkg.record);
        // Kernel-app stage 1: the same request is the same thread (requestThread: the stored
        // record's hash), found before any check runs — a copy fulfils the same item and is never
        // judged again. The read is the write's condition: a copy admitted between this call and its
        // write refuses the write, and the call again follows that thread.
        {
            const t = try requestThread(a, store, rc, row);
            if (try lastStepIn(a, store, t)) |_| return .{ .commit = .{ .thread = t } };
        }
        // A kernel operation is checked before its step (its row has no checks).
        if (row.op) |op| {
            if (std.mem.eql(u8, op, "session")) {
                if (try sessionProblem(a, pkg.record.get("payload").?)) |x| return refused(a, x);
            } else if (try kernelOpProblem(a, store, op, pkg.record.get("payload").?, principal)) |why|
                return refused(a, refusal(400, "ERR_KERNEL_OP", why));
        }
        for (row.checks) |c| {
            if (try rt.runCheck(a, store, g, rows, c.string, row, &pkg, rc, at, false)) |t| return .{ .response = try t.answer(a) };
        }
        return rt.admit(a, null, row, &pkg, time, null);
    }

    /// REQUEST TYPES BY HASH, at entry: the row names a type (`type: "<CID text>"`, its module's
    /// raw CID), and the request's body is MAPPED by that module (types.zig admit) — the type's own
    /// refusal answered as given; then what it answered is hydrated for the object and ids. The
    /// package's body becomes the stored form, its blocks go with the admitting step (door.blocks),
    /// and the object and ids are kept for the checks. A type that is not a CID, not held, does not
    /// compile, or answers no form: the module's fault, 500 ERR_CHECK naming the type. Null: mapped.
    fn typedAdmit(rt: *Runtime, a: std.mem.Allocator, tv: Value, pkg: *Pkg) !?Refusal {
        const text = Value.str(tv) orelse return refusal(500, "ERR_CHECK", "the row's type is not a CID's text");
        const ty = cidm.parse(a, text) catch return refusal(500, "ERR_CHECK", try std.fmt.allocPrint(a, "type {s}: not a CID", .{text}));
        const c = (try typeCtxIn(a, rt.store, rt.runner, null)) orelse return refusal(500, "ERR_CHECK", try std.fmt.allocPrint(a, "type {s}: {s}", .{ text, NO_FUEL_COMPILER }));
        const package = pkg.record;
        const payload = package.get("payload").?;
        const body = Value.bytesOf(payload.get("body")) orelse "";
        switch (try typesm.admit(c, a, ty, body, payload.get("headers"))) {
            .refuse => |r| return .{ .status = r.status, .code = r.code, .reason = r.description },
            .fault => |f| return refusal(500, "ERR_CHECK", f),
            .ok => |x| {
                var pl = cbor.MapBuilder.init(a);
                for (payload.map) |e| try pl.put(e.key, if (std.mem.eql(u8, e.key, "body")) x.stored else e.value);
                var m = cbor.MapBuilder.init(a);
                for (package.map) |e| try m.put(e.key, if (std.mem.eql(u8, e.key, "payload")) pl.value() else e.value);
                pkg.record = m.value();
                var it = x.blocks.iterator();
                while (it.next()) |e| try pkg.blocks.put(a, e.key_ptr.*, e.value_ptr.*);
                pkg.type = ty;
                pkg.object = x.object;
                pkg.ids = x.ids;
                return null;
            },
        }
    }

    /// How the instance runs a type module (types.zig): `rn` over `store`, the fuel compiler the
    /// instance declares (`pending`: a step's own statements first), a check's fuel limit (the
    /// defaults' callFuelLimit). Null: no fuel compiler is declared.
    fn typeCtxIn(a: std.mem.Allocator, store: Store, rn: *runner.Runner, pending: ?program.Pending) !?typesm.Ctx {
        const compiler = (try fuelCompiler(a, store, pending)) orelse return null;
        const self = try selfOf(a, store, pending);
        return .{ .runner = rn, .store = store, .compiler = compiler, .limit = callFuelLimit(if (self) |x| x.defaults else null), .output_limit = CALL_OUTPUT_LIMIT };
    }

    /// What a hand-out reads a typed body with (request types by hash): the runner, and in a running
    /// step its own statements (`pending`: the fuel compiler and self as the step sees them) and its
    /// own typed facts (`own`, read before they land).
    pub const Hyd = struct {
        runner: *runner.Runner,
        pending: ?program.Pending = null,
        own: []const TypedFact = &.{},
    };

    /// A typed fact a step stated: its position in the step and its type (the module's CID).
    pub const TypedFact = struct { i: i64, type: []const u8 };

    /// A typed body handed out: the bytes it was mapped from, the type's object and the IDs it
    /// resolved.
    const Handed = struct { bytes: []const u8, object: Value, ids: []const []const u8 };

    /// HYDRATE a stored form for a hand-out with the type `ty`: its object and ids. The module's fault
    /// is error.TypeFault (`last_error` its text); a failure while a block it links was not held,
    /// error.BlockNotHeld (the host's fault). No runner (a read with none): error.TypeFault.
    fn handOut(a: std.mem.Allocator, store: Store, hyd: ?Hyd, ty: []const u8, stored: Value) !Handed {
        const h = hyd orelse {
            last_error = try std.fmt.allocPrint(a, "type {s}: no runner to hydrate with", .{typesm.nameOf(a, ty)});
            return error.TypeFault;
        };
        const c = (try typeCtxIn(a, store, h.runner, h.pending)) orelse {
            last_error = try std.fmt.allocPrint(a, "type {s}: {s}", .{ typesm.nameOf(a, ty), NO_FUEL_COMPILER });
            return error.TypeFault;
        };
        switch (try typesm.hydrate(c, a, ty, stored, null)) {
            .fault => |f| {
                last_error = f;
                return error.TypeFault;
            },
            .ok => |x| return .{ .bytes = x.bytes, .object = x.object, .ids = x.ids },
        }
    }

    /// IDs as links.
    fn idsValue(a: std.mem.Allocator, ids: []const []const u8) !Value {
        const out = try a.alloc(Value, ids.len);
        for (ids, out) |c, *o| o.* = cbor.cidv(c);
        return .{ .array = out };
    }

    /// What a row's door let in: the request it built (the record to store), the sender it proved
    /// (none: no one) and the door's name with it, the replay key a proven request is admitted once by
    /// (the kernel's doors), and the chain-area facts an app's door read.
    const Opened = union(enum) {
        ok: struct { record: Value, principal: ?[]const u8 = null, scheme: ?[]const u8 = null, unique: ?[]const u8 = null, relied: []const Read = &.{} },
        refused: Refusal,
    };

    /// THE DOOR the row names (`door`; none: `kernel.full`, the default), run on the request
    /// record `rec` as it arrived — a request's, or a subscription's delivered fact that is a request
    /// record. It proves who signed it, if anyone, and builds the request the row goes on with:
    /// - `kernel.brc104` (brc104Door): only the headers BRC-104 signs; the `x-bsv-auth-*` headers,
    ///   when there are any, read into the brc104 signature part and verified (the session, the
    ///   wallet's derived key);
    /// - `kernel.full` (fullDoor): the record whole; its signature part, when it has one,
    ///   verified;
    /// - `<app>.<fn>` (appDoor): the app's function, run as a check is.
    /// A signature the row's door does not prove (a brc104 request at a default-door row, a signature
    /// part at a brc104 row, none at all) proves no one: the role decides.
    fn openDoor(rt: *Runtime, a: std.mem.Allocator, g: Self, rows: []const dispatch.Row, row: dispatch.Row, rec: Value, at: i64) !Opened {
        const name = row.door orelse doorm.FULL;
        if (std.mem.eql(u8, name, doorm.BRC104)) return rt.brc104Door(a, rec);
        if (std.mem.eql(u8, name, doorm.FULL)) return rt.fullDoor(a, g, rec);
        return rt.appDoor(a, g, rows, name, row, rec, at);
    }

    /// A proven request admitted once: its `kernel/unique/<key>` stated already, 409 (the read is
    /// the write's condition: a copy admitted between this call and its write refuses the write, and
    /// the call again answers this).
    fn admittedOnce(a: std.mem.Allocator, store: Store, uk: []const u8) !?Refusal {
        if (try program.latestRecord(a, store, try logm.uniqueFactName(a, uk), null)) |_| return refusal(409, "ERR_REPLAYED", "this signed request is admitted already (a request signed once is admitted once)");
        return null;
    }

    fn doorRefusal(x: doorm.Reject) Opened {
        return .{ .refused = .{ .status = x.status, .code = x.code, .reason = x.reason } };
    }

    /// `kernel.brc104`: the stored record built (door.zig brc104Build: the headers BRC-104 signs; the
    /// `x-bsv-auth-*` headers, malformed: 400). With no auth headers: no sender. With them: admitted
    /// once (keyed on what the signature covers, door.zig brc104ReplayKey: 409), only on this
    /// instance's own sessions (the fact `kernel/session/<hex>` its `yourNonce` names, made for its
    /// `identityKey` — none: 401 ERR_SESSION, before the wallet is asked; the read is the write's
    /// condition), its signature verified here (door.zig brc104: the wallet asked for the sender's
    /// derived key only).
    fn brc104Door(rt: *Runtime, a: std.mem.Allocator, rec: Value) !Opened {
        const store = rt.store;
        const built = switch (try doorm.brc104Build(a, rec)) {
            .refused => |x| return doorRefusal(x),
            .ok => |b| b,
        };
        const r = built.record;
        if (!built.signed) return .{ .ok = .{ .record = r } };
        const uk = (try doorm.brc104ReplayKey(a, r)) orelse try cbor.cidOfValue(a, r);
        if (try admittedOnce(a, store, uk)) |x| return .{ .refused = x };
        const sig = r.get("signature").?;
        const your = Value.str(sig.get("yourNonce")).?;
        const s = (try sessionOf(a, store, your)) orelse return .{ .refused = refusal(401, "ERR_SESSION", "no session of this instance has this x-bsv-auth-your-nonce (shake hands at /.well-known/auth)") };
        if (!std.mem.eql(u8, Value.bytesOf(s.get("peer")) orelse "", Value.bytesOf(sig.get("identityKey")) orelse "")) return .{ .refused = refusal(401, "ERR_SESSION", "the session this x-bsv-auth-your-nonce names is another key's") };
        const w = rt.doorSigner();
        return switch (try doorm.brc104(a, w, r)) {
            .refused => |x| doorRefusal(x),
            .ok => |k| .{ .ok = .{ .record = r, .principal = k, .scheme = doorm.BRC104, .unique = uk } },
        };
    }

    /// The kernel doors' way to the wallet (a key derivation by the instance: the brc104 door's
    /// session key, the default door's sender key toward this instance); null: the host has none.
    fn doorSigner(rt: *Runtime) ?doorm.Signer {
        const w: ?doorm.Signer = if (rt.peers.wallet) |f| .{ .ctx = rt.peers.ctx, .call = f } else null;
        return w;
    }

    /// `kernel.full`, the default door: the record whole, nothing stripped. No signature part: no
    /// sender. A signature part (door.zig signedPart: every field there and of its shape, else 400):
    /// admitted once (door.zig fullReplayKey: 409), then verified (door.zig full: counterparty
    /// anyone with public keys alone; this instance's key through the wallet's derived key; any
    /// other: 401).
    fn fullDoor(rt: *Runtime, a: std.mem.Allocator, g: Self, rec: Value) !Opened {
        const sig = rec.get("signature") orelse return .{ .ok = .{ .record = rec } };
        const part = switch (doorm.signedPart(sig)) {
            .refused => |x| return doorRefusal(x),
            .ok => |p| p,
        };
        const payload = rec.get("payload").?;
        const uk = try doorm.fullReplayKey(a, part, payload);
        if (try admittedOnce(a, rt.store, uk)) |x| return .{ .refused = x };
        const w = rt.doorSigner();
        return switch (try doorm.full(a, w, g.identity, part, payload)) {
            .refused => |x| doorRefusal(x),
            .ok => |k| .{ .ok = .{ .record = rec, .principal = k, .scheme = doorm.FULL, .unique = uk } },
        };
    }

    /// An app's door `<app>.<fn>`: a function of its program (resolved as a check's), run as a check
    /// is run — a call in the deterministic profile (its clock the arrival's time, its random seeded by
    /// the record's CID), flagged `door`, nothing written, no `submit`, no way to the wallet — handed
    /// {request: <the payload as it arrived>, signature?: <the record's part>, row}. It answers
    /// {request: {method, path, query, headers, body}, identity?: bytes(33)} — the request built (the
    /// record stored is {kind: "request", payload: that request}, no signature part) and the sender
    /// it names — or {refuse: {status, code?, reason}}, answered as given. A function the app's
    /// record names no program for, a failed run, or an answer of another shape: the app's fault, 500
    /// ERR_DOOR. No once-only key.
    fn appDoor(rt: *Runtime, a: std.mem.Allocator, g: Self, rows: []const dispatch.Row, name: []const u8, row: dispatch.Row, rec: Value, at: i64) !Opened {
        const store = rt.store;
        const fault = struct {
            fn of(al: std.mem.Allocator, n: []const u8, why: []const u8) !Opened {
                return .{ .refused = refusal(500, "ERR_DOOR", try std.fmt.allocPrint(al, "door {s}: {s}", .{ n, why })) };
            }
        };
        const f = (try resolveFn(a, store, name)) orelse return fault.of(a, name, "no such function (the app's record at <app>/app names no program for it)");
        var arg = cbor.MapBuilder.init(a);
        try arg.put("request", rec.get("payload").?);
        if (rec.get("signature")) |sg| try arg.put("signature", sg);
        try arg.put("row", row.value);
        const res = try rt.callIn(a, store, g, f.program, f.func, try cbor.encode(a, arg.value()), null, at, .{ .seed = try cbor.cidOfValue(a, rec), .routes = rows, .door = true });
        if (!res.result.ok) return fault.of(a, name, try std.fmt.allocPrint(a, "failed: {s}", .{res.result.err}));
        const out = cbor.decode(a, res.result.result) catch return fault.of(a, name, "answered no dag-cbor");
        if (out.get("refuse")) |x| {
            if (x != .map) return fault.of(a, name, "refuse is {status, code?, reason}");
            return .{ .refused = .{ .status = Value.intOf(x.get("status")) orelse 400, .code = Value.str(x.get("code")), .reason = Value.str(x.get("reason")) orelse "refused" } };
        }
        const built = out.get("request") orelse return fault.of(a, name, "answered neither refuse nor request");
        var m = cbor.MapBuilder.init(a);
        try m.put("kind", cbor.string("request"));
        try m.put("payload", built);
        const r = m.value();
        if (!logm.isRequest(r)) return fault.of(a, name, "its request is not {method, path, query, headers: {name: text}, body: bytes}");
        var principal: ?[]const u8 = null;
        if (out.get("identity")) |iv| if (iv != .null) {
            const k = Value.bytesOf(iv) orelse return fault.of(a, name, "identity: want a key (33 bytes)");
            if (!logm.isKey(k)) return fault.of(a, name, "identity: want a key (33 bytes)");
            principal = k;
        };
        return .{ .ok = .{ .record = r, .principal = principal, .scheme = if (principal != null) name else null, .relied = res.relied } };
    }

    /// The row's role gated with the sender its door proved, or none (grants.gate: no sender passes
    /// only `anyone`): 401 with none, 403 with one that does not hold it; null: let in.
    fn gateRow(a: std.mem.Allocator, store: Store, row: dispatch.Row, principal: ?[]const u8) !?Refusal {
        return switch (try grants.gate(a, store, row.role.?, principal)) {
            .pass => null,
            .no_principal => refusal(401, "ERR_UNAUTHORIZED", try std.fmt.allocPrint(a, "{s} names role {s}: the request names no proven sender (sign it)", .{ row.key, row.role.? })),
            .not_granted => refusal(403, "ERR_FORBIDDEN", try std.fmt.allocPrint(a, "{s} names role {s}, which the sender does not hold", .{ row.key, row.role.? })),
        };
    }

    /// A subscription's arrival, the `sub` answer {from: "sub", name: "kernel/srv/sub/<source>/<fact>",
    /// body}:
    /// - from an instance (any source but `chain`): body {route, version, record} — the fact itself
    ///   as the host delivered it, its version and its content — passed in AS A REQUEST TO THE ROUTE:
    ///   the request row `route` (dispatch.forPath; a read row or a kernel operation's is no delivery's:
    ///   404); then BOOKKEEPING that proves nothing about the fact — the subscription live (403: what
    ///   made the host deliver it) and the version newer than the route took last (409, the taken
    ///   mark) — then THE ROUTE'S DOOR (openDoor): a record that is a request record (log.zig
    ///   isRequest) is handed to the door the route's row names, which proves its sender, if anyone (a
    ///   proven one admitted once, its replay key); the package stays the fact as delivered (its
    ///   `cid` the fact's); anything else has no proven sender; the row's role gated with the sender or
    ///   none; then the row's checks over the package
    ///   {source, name, version, cid, record} (the cid the kernel's own of the record) and the sender;
    ///   then admitted. The signed path does not choose the row: the subscription's route does. Nothing
    ///   of the source instance is read;
    /// - from the chain area (source `chain`): body {route} — the host's word only wakes the event row
    ///   `route`; the kernel reads the chain's fact itself (pingCheck), as the chain slice built it.
    fn enterSub(rt: *Runtime, a: std.mem.Allocator, g: Self, ans: Value, time: syscalls.Stamp) !EnterOut {
        const want = "enter: a subscription's arrival is {from: \"sub\", name: \"kernel/srv/sub/<source>/<fact>\", body: {route, version, record}} (from an instance) or body {route} (source chain)";
        const at = time.ms();
        const store = rt.store;
        var d = deliveryOf(Value.str(ans.get("name")) orelse return .{ .invalid = want }) orelse return .{ .invalid = want };
        const body = ans.get("body") orelse return .{ .invalid = want };
        if (body != .map) return .{ .invalid = want };
        const name = Value.str(body.get("route")) orelse return .{ .invalid = want };
        if (!dispatch.isBox(name)) return .{ .invalid = "enter: a subscription's route is not empty and has no space or NUL" };
        const rows = try dispatch.current(a, store, null);
        if (std.mem.eql(u8, d.source, storem.CHAIN_SOURCE)) {
            if (body.map.len != 1) return .{ .invalid = want };
            var e = cbor.MapBuilder.init(a);
            try e.put("source", cbor.string(d.source));
            try e.put("fact", cbor.string(d.fact));
            const rec = e.value();
            const ec = try cbor.cidOfValue(a, rec);
            const row = dispatch.forName(rows, name) orelse return refused(a, refusal(404, "ERR_NOT_FOUND", try std.fmt.allocPrint(a, "no event row for {s}", .{name})));
            var pkg = Pkg{ .record = rec, .name = name, .ran = .init(a) };
            if (try subscribed(a, store, row, name, d)) |x| {
                rt.say("enter: a delivery {s} refused: {s}", .{ name, x.reason });
                return refused(a, x);
            }
            pkg.read = switch (try pingCheck(a, store, name, d, &pkg)) {
                .ok => |r| r,
                .refused => |x| {
                    rt.say("enter: a delivery {s} refused: {s}", .{ name, x.reason });
                    return refused(a, x);
                },
            };
            return rt.subChecked(a, store, g, rows, row, &pkg, ec, name, time, at);
        }
        if (body.map.len != 3) return .{ .invalid = want };
        const version = Value.bytesOf(body.get("version")) orelse return .{ .invalid = want };
        if (version.len == 0) return .{ .invalid = want };
        const record = body.get("record") orelse return .{ .invalid = want };
        d.version = version;
        d.record = record;
        const b = try cbor.block(a, record);
        var m = cbor.MapBuilder.init(a);
        try m.put("source", cbor.string(d.source));
        try m.put("name", cbor.string(d.fact));
        try m.put("version", .{ .bytes = version });
        try m.put("cid", cbor.cidv(b.cid));
        try m.put("record", record);
        const rec = m.value();
        const ec = try cbor.cidOfValue(a, rec);
        const no_row = refusal(404, "ERR_NOT_FOUND", "no row for this path");
        const row = dispatch.forPath(rows, name) orelse return refused(a, no_row);
        if (row.isRead() or row.op != null) return refused(a, no_row);
        var pkg = Pkg{ .record = rec, .name = name, .ran = .init(a) };
        // Bookkeeping, not trust: whether this instance asked for the fact, and whether the route took
        // this version already. The door and the checks below decide whether it is let in.
        if (try subscribed(a, store, row, name, d)) |x| {
            rt.say("enter: a delivery {s} refused: {s}", .{ name, x.reason });
            return refused(a, x);
        }
        pkg.read = switch (try deliveredCheck(a, store, name, d, b.cid)) {
            .ok => |r| r,
            .refused => |x| {
                rt.say("enter: a delivery {s} refused: {s}", .{ name, x.reason });
                return refused(a, x);
            },
        };
        // The route's door, met by a fact that is a request record: who it proves; anything else
        // proves no one.
        if (logm.isRequest(record)) {
            const dr = switch (try rt.openDoor(a, g, rows, row, record, at)) {
                .refused => |x| {
                    rt.say("enter: a delivery {s} refused at the door: {s}", .{ name, x.reason });
                    return refused(a, x);
                },
                .ok => |o| o,
            };
            pkg.principal = dr.principal;
            pkg.scheme = dr.scheme;
            pkg.unique = dr.unique;
            try pkg.relied.appendSlice(a, dr.relied);
        }
        if (try gateRow(a, store, row, pkg.principal)) |x| {
            rt.say("enter: a delivery {s} refused at the door: {s}", .{ name, x.reason });
            return refused(a, x);
        }
        try pkg.blocks.put(a, b.cid, b.bytes);
        return rt.subChecked(a, store, g, rows, row, &pkg, ec, name, time, at);
    }

    /// A subscription's arrival (its package `pkg`) past its own checks: the row's checks over the
    /// package, then admitted.
    fn subChecked(rt: *Runtime, a: std.mem.Allocator, store: Store, g: Self, rows: []const dispatch.Row, row: dispatch.Row, pkg: *Pkg, ec: []const u8, name: []const u8, time: syscalls.Stamp, at: i64) !EnterOut {
        for (row.checks) |c| {
            if (try rt.runCheck(a, store, g, rows, c.string, row, pkg, ec, at, false)) |t| {
                switch (t) {
                    .refused => |no| rt.say("enter: a delivery {s} refused by {s}: {s}", .{ name, c.string, no.reason }),
                    .response => |r| rt.say("enter: a delivery {s} answered by {s}: {d}", .{ name, c.string, r.status }),
                }
                return .{ .response = try t.answer(a) };
            }
        }
        return rt.admit(a, name, row, pkg, time, null);
    }

    /// What turned an arrival away at its checks: the kernel's own refusal (a check's fault), or the
    /// check's response as it gave it.
    const Turned = union(enum) {
        refused: Refusal,
        response: Answer,

        /// The call's answer: the refusal as the kernel renders it (Refusal.response), the check's
        /// response as it is.
        fn answer(t: Turned, a: std.mem.Allocator) !Answer {
            return switch (t) {
                .refused => |x| x.response(a),
                .response => |r| r,
            };
        }
    };

    /// One check of the row over the package:
    /// a function of an app's program, run as a call in the deterministic profile — its clock the
    /// arrival's time, its random seeded by the arrival record's CID, nothing written. It answers
    /// {pass: <value> | null}, the value handed on to the handler (`passed`, in row order) as opaque
    /// data, or {response: {status, type?, headers?, body}}: the request's answer, written by the
    /// check itself (the shape a handler's done value has, read as one is: Answer.ofValue), answered
    /// as it is, nothing added and nothing committed. Null: passed on (`pkg` updated); else what
    /// turned it away. A BEEF its `submit`s passed is followed by the admitting step, typed with the
    /// row's type: on a row that names none, 500 ERR_CHECK. A chain call that faulted is the host's
    /// fault: the admitting call's 500 ERR_CHECK (nothing is written either way), or, with
    /// `host_faults` (a step's request admitted in its own thread's step, admitThread),
    /// error.ChainFault, as in any step: nothing written, the thread stays due.
    fn runCheck(rt: *Runtime, a: std.mem.Allocator, store: Store, g: Self, rows: []const dispatch.Row, name: []const u8, row: dispatch.Row, pkg: *Pkg, seed: []const u8, at: i64, host_faults: bool) !?Turned {
        try pkg.ran.append(cbor.string(name));
        const what = "check";
        const f = (try resolveFn(a, store, name)) orelse return .{ .refused = refusal(500, "ERR_CHECK", try std.fmt.allocPrint(a, "{s} {s}: no such function (the app's record at <app>/app names no program for it)", .{ what, name })) };
        const arg = try checkArg(a, row, pkg);
        const res = try rt.callIn(a, store, g, f.program, f.func, try cbor.encode(a, arg), null, at, .{ .seed = seed, .routes = rows });
        try pkg.relied.appendSlice(a, res.relied);
        // A chain call that faulted (plan-ka-chain 8, M-17): the host's fault, the check's whatever
        // the app answered.
        if (res.chain_fault) |t| {
            if (host_faults) {
                rt.say("check {s}: the chain: {s} (the host's fault: nothing is written)", .{ name, t });
                return error.ChainFault;
            }
            return .{ .refused = refusal(500, "ERR_CHECK", try std.fmt.allocPrint(a, "check {s}: the chain: {s}", .{ name, t })) };
        }
        if (!res.result.ok) return .{ .refused = refusal(500, "ERR_CHECK", try std.fmt.allocPrint(a, "{s} {s} failed: {s}", .{ what, name, res.result.err })) };
        const out = cbor.decode(a, res.result.result) catch return .{ .refused = refusal(500, "ERR_CHECK", try std.fmt.allocPrint(a, "{s} {s} answered no dag-cbor", .{ what, name })) };
        if (out.get("response")) |x| {
            const r = Answer.ofValue(x) orelse return .{ .refused = refusal(500, "ERR_CHECK", try std.fmt.allocPrint(a, "{s} {s}: response is not {{status, type?, headers?, body}}", .{ what, name })) };
            return .{ .response = r };
        }
        const pass = out.get("pass") orelse return .{ .refused = refusal(500, "ERR_CHECK", try std.fmt.allocPrint(a, "{s} {s} answered neither response nor pass", .{ what, name })) };
        if (res.follows.len > 0 and pkg.type == null) return .{ .refused = refusal(500, "ERR_CHECK", try std.fmt.allocPrint(a, "check {s}: the row names no type", .{name})) };
        try pkg.passed.append(a, pass);
        try pkg.follow.appendSlice(a, res.follows);
        return null;
    }

    /// What the chain's one host function answered (chainSubmit): its pass (a map), its refusal (the
    /// chain's word, passed on as it is), or a fault (no chain, the host's failure text, an answer
    /// that is not one).
    const ChainAnswer = union(enum) { pass: Value, refused: Refusal, fault: []const u8 };

    /// THE CHAIN'S ONE HOST FUNCTION (kernel-app section 6): `chain.check` — a submission, `{beef:
    /// <the BEEF object>}`, `{proof: {txid, bump: <the BUMP type's object>}}` or `{header: bytes(80)}`
    /// (the `submit` import's, chainOne). The chain validates it and works out its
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

    /// What a check is called with (input kind "call", `check: true`; arg dag-cbor): a request's
    /// {row, method, path, query, headers, body, sender?: {key, scheme}} (the payload's fields as the
    /// package stands; the sender the signature proved); an event's {row, firing: {name, record}}
    /// (the record as it stands); a delivery at a request row's {row, firing: {name, record: the
    /// package, sender: {key, scheme} | null}} (who its door proved). On a row that names a type the
    /// body is the type's object, with `ids` (typedAdmit): a BEEF row's, the BEEF object.
    fn checkArg(a: std.mem.Allocator, row: dispatch.Row, pkg: *const Pkg) !Value {
        var m = cbor.MapBuilder.init(a);
        try m.put("row", row.value);
        if (row.kind == .event or pkg.name != null) {
            var f = cbor.MapBuilder.init(a);
            try f.put("name", cbor.string(pkg.name orelse ""));
            try f.put("record", pkg.record);
            // A delivery at a request row: who its door proved (null: no one).
            if (row.kind != .event) try f.put("sender", try senderValue(a, pkg.principal, pkg.scheme));
            try m.put("firing", f.value());
            return m.value();
        }
        if (pkg.record.get("payload")) |p| if (p == .map) try putPayload(&m, p, pkg.base);
        // A typed row's checks are handed the type's object and its ids (typedAdmit).
        if (pkg.type != null) {
            try m.put("body", pkg.object);
            try m.put("ids", try idsValue(a, pkg.ids));
        }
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

    /// A read row: the handler as a read-only call — input kind "call", `read: true`,
    /// fn the row's function, arg dag-cbor {method, path, query, headers, body, sender?, passed,
    /// row} (the request as a handler gets it; a read row runs no checks, so `passed` is empty) —
    /// its stdout the answer {status, type?, headers?, body}. Nothing is written.
    fn readRow(rt: *Runtime, a: std.mem.Allocator, store: Store, g: Self, row: dispatch.Row, rec: Value, rc: []const u8, principal: ?[]const u8, scheme: ?[]const u8, base: usize, at: i64) !Answer {
        const f = (try resolveFn(a, store, row.handler)) orelse return refusal(500, "ERR_HANDLER", try std.fmt.allocPrint(a, "read {s}: no such function (the app's record names no program for it)", .{row.handler})).response(a);
        var m = cbor.MapBuilder.init(a);
        try putPayload(&m, rec.get("payload").?, base);
        try m.put("sender", try senderValue(a, principal, scheme));
        try m.put("passed", .{ .array = &.{} });
        try m.put("row", row.value);
        const res = try rt.callIn(a, store, g, f.program, f.func, try cbor.encode(a, m.value()), principal, at, .{ .read = rc });
        if (!res.result.ok) return errAnswer(a, 500, res.result.err);
        return Answer.of(a, res.result.result) orelse errAnswer(a, 500, "the read's handler answered no {status, body}");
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
        const rec = (try onm.appRecord(a, store, f.app)) orelse return null;
        const ps = rec.get("programs");
        switch (try onm.handlerOf(a, f.func, f.app, ps)) {
            .bad => return null,
            .ok => |h| return .{ .program = Value.cidOf(ps.?.get(h.role)).?, .func = h.func, .app = f.app },
        }
    }

    // ------------------------------------------------------------ ADMIT

    /// THE ADMITTING STEP of what the call admitted (a request, or a delivery with `name` its route),
    /// built from the package (`pkg`): the blocks they named, the stored record (a request's: the
    /// request its door built, its body as the type mapped it; a delivery's: its package), its door
    /// (a block), the transaction it names, the admitting step (commitStep). Nothing is written here:
    /// the host writes the call's buffer and its step, held to what the call read (a changed read
    /// refuses the write; the host calls again). The admitting step leaves its thread due: the
    /// handler's step is its own call (`{due}`). `thread`: the thread a step's request opened
    /// (admitThread), its opening held already; null: the admitting step opens its thread.
    fn admit(rt: *Runtime, a: std.mem.Allocator, name: ?[]const u8, row: dispatch.Row, pkg: *Pkg, time: syscalls.Stamp, thread: ?[]const u8) !EnterOut {
        const is_request = name == null;
        const store = rt.store;
        const rec = pkg.record;
        // The stored record. A delivery's package links the fact's record (`cid`: a block of its
        // own, door.blocks), so the record is not kept inline as well (deliveredRecord reads it back).
        const named = try store.put(a, if (is_request) rec else try packageKept(a, rec));
        const d = try rt.doorOf(a, row, pkg);
        const stored_body: Value = if (rec.get("payload")) |pl| pl.get("body") orelse .null else .null;
        const t = try rt.commitStep(a, .{
            .time = time,
            .thread = thread,
            .request = if (is_request) named else null,
            .event = if (is_request) null else named,
            .name = name,
            .door = d.link,
            .door_value = d.value,
            .follow = pkg.follow.items,
            .body = stored_body,
            .type = pkg.type,
        });
        return .{ .commit = .{ .thread = t } };
    }

    /// THE ADMITTING STEP OF A STEP'S REQUEST (`kernel.commit` of a thread a step's `request` opened,
    /// hRequest; its first step, run by its own due call): the request the step built (its stored
    /// record, the opening's `arrival.request`) admitted as a request from outside is, except that no
    /// door runs and no type maps — the row (404), its role with no sender (gateRow: `anyone` only,
    /// else 401), a read row's answer (readRow), the row's type reading the stored body back
    /// (readBack), a kernel operation's own problem, the checks (runCheck; a chain fault the host's,
    /// as in any step) — then admitted on this thread (admit: the door block, the admitting step,
    /// its end "continue now"; the handler runs next). Turned away, the step is written all the same
    /// and ends the thread done with the answer (requestEnded), which its waiter is woken with.
    fn admitThread(rt: *Runtime, a: std.mem.Allocator, t: []const u8, time: syscalls.Stamp) !void {
        const at = time.ms();
        const store = rt.store;
        rt.chain_called = false;
        const g = (try selfOf(a, store, null)) orelse return error.NoFirstStep;
        const o = try rt.getOrNotFound(a, t);
        const rc = Value.bytesOf((o.get("arrival") orelse return error.BadEntry).get("request")) orelse return error.BadEntry;
        const rec = try rt.getOrNotFound(a, rc);
        const payload = rec.get("payload") orelse return error.BadEntry;
        const path = Value.str(payload.get("path")) orelse return error.BadEntry;
        var pkg = Pkg{ .record = rec, .ran = .init(a) };
        const rows = try dispatch.current(a, store, null);
        const row = dispatch.forPath(rows, path) orelse
            return rt.requestEnded(a, t, rc, null, &pkg, time, try refusal(404, "ERR_NOT_FOUND", "no row for this path").response(a));
        if (try gateRow(a, store, row, null)) |x| return rt.requestEnded(a, t, rc, row, &pkg, time, try x.response(a));
        if (row.isRead()) return rt.requestEnded(a, t, rc, row, &pkg, time, try rt.readRow(a, store, g, row, rec, rc, null, null, 0, at));
        if (row.type) |tv| if (try rt.readBack(a, tv, &pkg)) |x| return rt.requestEnded(a, t, rc, row, &pkg, time, try x.response(a));
        if (row.op) |op| {
            if (std.mem.eql(u8, op, "session")) {
                if (try sessionProblem(a, payload)) |x| return rt.requestEnded(a, t, rc, row, &pkg, time, try x.response(a));
            } else if (try kernelOpProblem(a, store, op, payload, null)) |why|
                return rt.requestEnded(a, t, rc, row, &pkg, time, try refusal(400, "ERR_KERNEL_OP", why).response(a));
        }
        for (row.checks) |c| {
            if (try rt.runCheck(a, store, g, rows, c.string, row, &pkg, rc, at, true)) |turned|
                return rt.requestEnded(a, t, rc, row, &pkg, time, try turned.answer(a));
        }
        _ = try rt.admit(a, null, row, &pkg, time, t);
    }

    /// A step's request read back by its row's type (`tv`, the module's CID text): the stored body
    /// it was built with hydrated (typesm.hydrateOver) — `pkg.type`, `pkg.object`, `pkg.ids` as typedAdmit sets
    /// them after its map; nothing mapped, no block carried (each the request names was handed to the
    /// step that made it, so held). The module's fault: 500 ERR_CHECK, as typedAdmit's.
    fn readBack(rt: *Runtime, a: std.mem.Allocator, tv: Value, pkg: *Pkg) !?Refusal {
        const text = Value.str(tv) orelse return refusal(500, "ERR_CHECK", "the row's type is not a CID's text");
        const ty = cidm.parse(a, text) catch return refusal(500, "ERR_CHECK", try std.fmt.allocPrint(a, "type {s}: not a CID", .{text}));
        const body = (pkg.record.get("payload") orelse @as(Value, .null)).get("body") orelse @as(Value, .null);
        // The module's fault is the type's about this form even when a deeper link is not held (a
        // BUMP's sibling hash never is): every link the request names was handed to the step that
        // built it, so held; the fault and `missing` are not turned into BlockNotHeld here
        // (typesm.hydrate's rule, kept for every other hand-out).
        const c = (try typeCtxIn(a, rt.store, rt.runner, null)) orelse
            return refusal(500, "ERR_CHECK", try std.fmt.allocPrint(a, "type {s}: {s}", .{ typesm.nameOf(a, ty), NO_FUEL_COMPILER }));
        var missing = false;
        const h = switch (try typesm.hydrateOver(c, a, ty, body, null, &missing)) {
            .fault => |f| return refusal(500, "ERR_CHECK", f),
            .ok => |x| x,
        };
        pkg.type = ty;
        pkg.object = h.object;
        pkg.ids = h.ids;
        return null;
    }

    /// A step's request turned away (or a read row's answer): its admitting step written all the
    /// same — arrival the stored record, method `kernel.commit`, its door block when a row was found
    /// (the checks run, what passed), nothing stated, the thread ended done with `ans`; what the
    /// checks' `submit`s would have recorded is dropped (the chain's half rides no admission).
    fn requestEnded(rt: *Runtime, a: std.mem.Allocator, t: []const u8, rc: []const u8, row: ?dispatch.Row, pkg: *Pkg, time: syscalls.Stamp, ans: Answer) !void {
        if (rt.chain_called) {
            const drop = rt.peers.chain_drop orelse return error.ChainFault;
            try drop(rt.peers.ctx);
        }
        const door: ?[]const u8 = if (row) |r| (try rt.doorOf(a, r, pkg)).link else null;
        const end = try rt.doneEnd(a, try ans.value(a));
        const rec = try kernelPart(a, .{ .door = door, .method = "kernel.commit", .end = end });
        try rt.putStep(a, t, rec, try rt.withMarkers(a, t, null, &.{}, &.{}, end), .{ .at = time.ms(), .arrival = try arrivalLink(a, "request", rc) }, null);
        rt.say("{s} kernel.commit → {d} (not admitted)", .{ short(a, t), ans.status });
    }

    /// THE DOOR BLOCK of an admitting step (kernel-app stage 4), from the package (`pkg`) and the row
    /// as matched: {principal?, scheme, base?, row, checks, passed, blocks?, type?, read?, relied?,
    /// unique?} — put, a block of its own, linked by the admitting step's kernel part (`door`); the
    /// thread's later steps read it there (carriedOf). The blocks the checks named are put with it
    /// (carried ones; the others the store held already).
    fn doorOf(rt: *Runtime, a: std.mem.Allocator, row: dispatch.Row, pkg: *Pkg) !struct { link: []const u8, value: Value } {
        const store = rt.store;
        // WP-K12: a proven request record's replay key (its door's: keyed on what its signature
        // covers), written as the door's `unique`.
        const unique: ?[]const u8 = pkg.unique;
        // The blocks the checks named: carried ones put; the others the store held already.
        var blocks = std.array_list.Managed(Value).init(a);
        var it = pkg.blocks.iterator();
        while (it.next()) |e| {
            if (e.value_ptr.*) |bytes| if (!(try store.has(e.key_ptr.*))) try store.putBlock(e.key_ptr.*, bytes);
            try blocks.append(cbor.cidv(e.key_ptr.*));
        }
        var d = cbor.MapBuilder.init(a);
        if (pkg.principal) |p| try d.put("principal", .{ .bytes = p });
        try d.put("scheme", cbor.optStr(pkg.scheme));
        if (pkg.base > 0) try d.put("base", cbor.int(pkg.base));
        // The row as matched, a link to its block (the block its `kernel/route/…` statement links).
        try d.put("row", cbor.cidv(try store.put(a, row.value)));
        try d.put("checks", .{ .array = pkg.ran.items });
        try d.put("passed", .{ .array = pkg.passed.items });
        if (blocks.items.len > 0) try d.put("blocks", .{ .array = blocks.items });
        // Request types by hash: the type the request's body was mapped by (its stored form).
        if (pkg.type) |ty| try d.put("type", cbor.cidv(ty));
        // The delivery's read (the version taken), a block of its own (linked by its commit step's
        // `kernel/taken/…`).
        if (pkg.read) |r| try d.put("read", cbor.cidv(try store.put(a, try readValue(a, r))));
        if (pkg.relied.items.len > 0) try d.put("relied", try reliedValue(a, pkg.relied.items));
        if (unique) |uk| try d.put("unique", cbor.cidv(uk));
        return .{ .link = try store.put(a, d.value()), .value = d.value() };
    }

    /// What the store answers when it already holds an instance (`{image}` on a made one).
    pub const DST_NOT_EMPTY = "dst not empty: it has a step";

    /// AN IMAGE (plan-ka-stage5 C-2): the instance made from a tree of files, `input` the boot
    /// input object {image: [{path, mode, blob}], apps: {<entry>: [{path, mode, blob}]}, identity,
    /// handle} (boot_rules.zig), read like any block — the host hands it and the files' git blobs
    /// with this call (its given side), written only if put here. Every rule checked first
    /// (boot_rules.plan, pure): a refusal or a need builds nothing. Then the blobs the plan names, read
    /// and checked against their CIDs, the plan's other blocks, and the instance's FIRST STEP made from
    /// the image record (firstStepIn) — one step, no parent — at the call's time. Answers: the store
    /// holds a step already: 409; the input malformed or a rule refused: 400 ERR_IMAGE; entries the
    /// image installs whose files were not handed: 200 {need: [<entry>]} (dag-cbor), nothing built.
    /// A first step that ends failed fails the call (error.FirstStepFailed): nothing is made.
    fn enterImage(rt: *Runtime, a: std.mem.Allocator, input: []const u8, time: syscalls.Stamp) !EnterOut {
        const store = rt.store;
        if ((try store.latestStep(a)) != null) return refused(a, refusal(409, "ERR_MADE", DST_NOT_EMPTY));
        const v = (try store.get(a, input)) orelse return .{ .invalid = "enter: image: the boot input is not handed" };
        const in = switch (try boot_rules.inputOf(a, v, time)) {
            .ok => |x| x,
            .bad => |why| return refused(a, refusal(400, "ERR_IMAGE", why)),
        };
        const src = boot_rules.Source{ .ctx = @ptrCast(rt), .getFn = givenBlock };
        const p = switch (try boot_rules.plan(a, in, src)) {
            .ok => |x| x,
            .refused => |why| return refused(a, refusal(400, "ERR_IMAGE", why)),
            .need => |n| {
                const l = try a.alloc(Value, n.len);
                for (n, l) |x, *o| o.* = cbor.string(x);
                var m = cbor.MapBuilder.init(a);
                try m.put("need", .{ .array = l });
                return .{ .response = .{ .status = 200, .type = "application/cbor", .headers = .{ .map = &.{} }, .body = try cbor.encode(a, m.value()) } };
            },
        };
        // The blobs, read again and checked against their CIDs; the trees, modules, program and app
        // records and the image record (K6a's order); then the first step.
        for (p.blobs) |c| {
            const b = (try store.bytes(a, c)) orelse return error.SourceChanged;
            if (!cidm.hashMatches(c, b)) return error.SourceChanged;
            try store.putBlock(c, b);
        }
        for (p.blocks) |b| try store.putBlock(b.cid, b.bytes);
        const made = try rt.firstStepIn(a, p.genesis_cid, p.time);
        if (made.failed) return error.FirstStepFailed;
        return .{ .commit = .{ .thread = made.thread } };
    }

    /// boot_rules' source: a block the call reads (the host's given side, then its store).
    fn givenBlock(ctx: *anyopaque, a: std.mem.Allocator, cid: []const u8) std.mem.Allocator.Error!?[]const u8 {
        const rt: *Runtime = @ptrCast(@alignCast(ctx));
        return rt.store.bytes(a, cid) catch |err| switch (err) {
            error.OutOfMemory => return error.OutOfMemory,
            else => return null,
        };
    }

    /// What the first step made: its thread (the image's), and whether it ended failed (M14: a first
    /// step that fails is written failed).
    pub const Made = struct { thread: []const u8, failed: bool };

    pub fn firstStepIn(rt: *Runtime, a: std.mem.Allocator, image: []const u8, time: syscalls.Stamp) !Made {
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
        const rec = try kernelPart(a, .{ .method = "kernel.genesis", .end = end });
        const stated: []const Value = if (failed) &.{} else try saidItems(a, &said, &.{}, thread);
        try rt.putStep(a, thread, rec, try rt.withMarkers(a, thread, null, stated, &.{}, end), .{ .at = time.ms(), .arrival = try arrivalLink(a, "image", image) }, null);
        return .{ .thread = thread, .failed = failed };
    }

    /// A step's kernel part, as kernelPart writes it.
    const KernelPart = struct {
        vars_in: ?[]const u8 = null,
        door: ?[]const u8 = null,
        method: []const u8,
        launched: []const []const u8 = &.{},
        vars: ?[]const u8 = null,
        end: Value,
        stderr: ?[]const u8 = null,
        types: []const TypedFact = &.{},
    };

    /// The kernel's own part of a step: {vars_in?, door?, method, launched, vars?, end, stderr?,
    /// types?} — the optional ones only when set (`door` on a thread's admitting step only; `types`
    /// on a step that stated a typed fact: [{i: its position, type: <the module's CID>}]). Never a
    /// fact's content and never handed: an app reads a step's contract (stepView).
    fn kernelPart(a: std.mem.Allocator, k: KernelPart) !Value {
        var rec = cbor.MapBuilder.init(a);
        if (k.vars_in) |v| try rec.put("vars_in", cbor.cidv(v));
        if (k.door) |d| try rec.put("door", cbor.cidv(d));
        try rec.put("method", cbor.string(k.method));
        const ls = try a.alloc(Value, k.launched.len);
        for (k.launched, ls) |c, *x| x.* = cbor.cidv(c);
        try rec.put("launched", .{ .array = ls });
        if (k.vars) |v| try rec.put("vars", cbor.cidv(v));
        try rec.put("end", k.end);
        if (k.stderr) |s| try rec.put("stderr", cbor.cidv(s));
        if (k.types.len > 0) {
            const ts = try a.alloc(Value, k.types.len);
            for (k.types, ts) |t, *x| {
                var m = cbor.MapBuilder.init(a);
                try m.put("i", cbor.int(t.i));
                try m.put("type", cbor.cidv(t.type));
                x.* = m.value();
            }
            try rec.put("types", .{ .array = ts });
        }
        return rec.value();
    }

    /// What the admitting call built for its step (kernel-app stage 4): the call's time and what the step
    /// admits — a request (its stored record) or a delivery (its event record and route name) — with the
    /// door it was admitted by (its block's link and the value).
    const Admit = struct {
        time: syscalls.Stamp,
        /// The thread a step's request opened (admitThread): its opening is held already, nothing
        /// put. Null: the admitting step opens the thread (openingFor).
        thread: ?[]const u8 = null,
        request: ?[]const u8 = null,
        event: ?[]const u8 = null,
        name: ?[]const u8 = null,
        door: ?[]const u8 = null,
        door_value: Value = .null,
        /// The BEEFs the row's app checks' `submit`s passed, each followed (followStatement) with
        /// the request's stored body (`body`) typed by the row's type (`type`).
        follow: []const Follow = &.{},
        body: Value = .null,
        type: ?[]const u8 = null,
    };

    /// The admitting step (A8, plan 3.2): the first step of the new thread that handles what the
    /// admitting call admitted (`adm`; its opening put: an app handler's {kind: "thread",
    /// program?, class?, arrival} (openingFor) — no program when the handler names none of its app
    /// now: that thread's handler step fails; a kernel command's, no program). Its arrival links the
    /// stored request (or the delivery's package) and its kernel part the door (`door`): the
    /// thread's later steps read both here (carriedOf). It states `kernel/request/<route>`,
    /// `kernel/unique/<hex>` (a signed request: `{}`) and `kernel/taken/…` (a delivery), and ends "continue, wait for nothing", naming the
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
        // Kernel-app stage 1: the opening names what runs and what caused it — no entry, no tick. A
        // request: its stored record's hash (requestThread); a delivery: the fact's record and the
        // version taken (`read`).
        var arr = cbor.MapBuilder.init(a);
        if (adm.request) |pc| {
            try arr.put("request", .{ .bytes = pc });
        } else if (adm.event) |ev| {
            const name = adm.name orelse return error.BadEntry;
            try arr.put("firing", try firingLink(a, name, ev, Value.cidOf(door.get("read")) orelse return error.BadEntry));
        } else return error.BadEntry;
        const thread = adm.thread orelse try rt.store.put(a, try openingFor(a, rt.store, row, arr.value(), null));
        var c = cbor.MapBuilder.init(a);
        try c.put("wait", .{ .array = &.{} });
        try c.put("method", cbor.string(method));
        var end = cbor.MapBuilder.init(a);
        try end.put("continue", c.value());
        if (row) |r| {
            if (try logm.requestFactName(a, r.key)) |n| {
                _ = try said.list(n, try rt.store.put(a, logm.requestFact()));
            } else rt.say("{s}: the route's address {s} makes no fact's name; no fact stated", .{ short(a, thread), r.key });
        }
        if (uniqueOf(door)) |u| _ = try said.list(try logm.uniqueFactName(a, u), try rt.store.put(a, logm.requestFact()));
        // Kernel-app section 6: the step that carries the chain's half states the follow facts.
        var types: std.ArrayListUnmanaged(TypedFact) = .empty;
        for (adm.follow) |f| try rt.followStatement(a, &said, &types, f, adm.body, adm.type orelse return error.BadEntry);
        if (Value.cidOf(door.get("read"))) |rc| {
            const r = readOf(try rt.getOrNotFound(a, rc)) orelse return error.BadEntry;
            const route = adm.name orelse return error.BadEntry;
            _ = try said.list(try logm.takenFactName(a, r.source, r.name, route), rc);
        }
        const rec = try kernelPart(a, .{ .door = adm.door, .method = "kernel.commit", .end = end.value(), .types = types.items });
        // Its statements, and the markers of what they set going (withMarkers: the subscriptions
        // they fire; the thread itself is due by this step's own place-0 row).
        // Its own arrival: the stored request record, or the delivery's stored package.
        const arrival = if (adm.request) |pc| try arrivalLink(a, "request", pc) else try arrivalLink(a, "firing", adm.event.?);
        try rt.putStep(a, thread, rec, try rt.withMarkers(a, thread, null, try saidItems(a, &said, &.{}, thread), &.{}, end.value()), .{ .at = at, .arrival = arrival }, null);
        rt.say("committed → {s} {s}", .{ short(a, thread), method });
        return thread;
    }

    /// THE FOLLOW FACT (kernel-app section 6; plan-ka-chain-rework X6): `<app>/tx/<txid hex>`, under the
    /// app whose check's `submit` passed the BEEF (`f.app`: the chain app) — submitting is following.
    /// Stated by the admitting step that carries the chain's half, and only when the instance does not
    /// follow the transaction yet (that read is noted: a condition of the write), so a statement the
    /// app made since is never set back. Its content is the request's stored body (`body`: what the
    /// row's type mapped it to), typed with the row's type (`ty`): the step's kernel part records it at
    /// its position (`types`), as a step's `stateTyped` does. The same content twice in one step is
    /// listed once (program.Said).
    fn followStatement(rt: *Runtime, a: std.mem.Allocator, said: *program.Said, types: *std.ArrayListUnmanaged(TypedFact), f: Follow, body: Value, ty: []const u8) !void {
        if (f.txid.len != 32) return error.BadEntry;
        const hex = std.fmt.bytesToHex(f.txid[0..32].*, .lower);
        const name = try std.fmt.allocPrint(a, "{s}/tx/{s}", .{ f.app, &hex });
        if (try program.latestRecord(a, rt.store, name, null)) |_| return;
        const n = said.facts.items.len;
        _ = try said.list(name, try rt.store.put(a, body));
        if (said.facts.items.len > n) try types.append(a, .{ .i = @intCast(said.facts.items.len), .type = ty });
    }

    /// A thread's opening (kernel-app stage 1): {kind: "thread", program?, class?, arrival, cause?}
    /// — the program and class of the row's handler when it names one of its app now (a kernel
    /// command's, or a handler naming none: neither), and what caused it (`arrival`); a step's
    /// request (hRequest) also names the step that made it (`cause`, as a launch's).
    fn openingFor(a: std.mem.Allocator, store: Store, row: ?dispatch.Row, arrival: Value, cause: ?Value) !Value {
        var o = cbor.MapBuilder.init(a);
        try o.put("kind", cbor.string("thread"));
        if (row) |r| if (r.op == null) if (try resolveFn(a, store, r.handler)) |f| {
            try o.put("program", cbor.cidv(f.program));
            try o.put("class", cbor.string(f.func));
        };
        try o.put("arrival", arrival);
        if (cause) |c| try o.put("cause", c);
        return o.value();
    }

    /// Kernel-app stage 1: a request's thread — the CID of its opening {kind, program?, class?,
    /// arrival: {request: <the content hash of the stored record, bytes>}} (the request its door built,
    /// its body as the type mapped it). What runs and what caused it, nothing else: the same request
    /// to the same handler is the same thread, known in the admitting call before any check runs.
    /// Bytes, not a link: the admitting step's arrival links the record.
    fn requestThread(a: std.mem.Allocator, store: Store, rc: []const u8, row: dispatch.Row) ![]const u8 {
        var arr = cbor.MapBuilder.init(a);
        try arr.put("request", .{ .bytes = rc });
        return cbor.cidOfValue(a, try openingFor(a, store, row, arr.value(), null));
    }

    /// The replay key a proven request record is admitted once by (`door.unique`, the CID of what its
    /// signature covers: a request's, or a delivered fact's that is a request record, as the kernel's
    /// doors give it). An arrival with no proven sender: none.
    fn uniqueOf(d: Value) ?[]const u8 {
        if (d != .map or Value.str(d.get("scheme")) == null) return null;
        return Value.cidOf(d.get("unique"));
    }

    // ------------------------------------------------------------ the loop

    /// A DUE CALL (kernel-app stage 3): the thread `t` runs its one next step when it is due — its
    /// newest step ends "continue now", or waits on threads that have all ended, or it has no step
    /// yet and a step named it (a launch, a subscription's firing); else 204, nothing built (it ended,
    /// waits on a thread that has not ended, or is no thread). The kernel decides; the host only
    /// names the thread, told of a new `kernel/thread/<t>` statement. What the call reads is what the
    /// step depends on: a read that changed before the host writes it refuses the write, and the host
    /// calls again (the same thread, the same time).
    fn enterDue(rt: *Runtime, a: std.mem.Allocator, t: []const u8, time: syscalls.Stamp) !EnterOut {
        const r = (try rt.dueRuns(a, t)) orelse return .{ .response = .{ .status = 204, .headers = .{ .map = &.{} } } };
        last_error = "";
        rt.step(a, t, time, r.cont) catch |err| {
            // A kernel failure, not a handler's error: nothing is built; the thread stays due.
            rt.say("runtime: {s}", .{rt.errText(err)});
            return err;
        };
        return .{ .commit = .{ .thread = t } };
    }

    /// What a due call of `t` runs on: the continuation (a waiting thread's,
    /// all in); null: `t` is not due.
    fn dueRuns(rt: *Runtime, a: std.mem.Allocator, t: []const u8) !?struct { cont: ?Value } {
        const newest = try rt.store.events(a, .{ .name = try logm.threadFactName(a, t), .latest = true });
        if (newest.len == 0) return null;
        const prev = try rt.lastStepOf(a, t);
        const cont: ?Value = if (prev) |p| (if (endKind(p.rec) == .wait) try rt.allIn(a, p.rec) else null) else null;
        if ((try rt.nextMethod(a, t, prev, cont)) == null) return null;
        return .{ .cont = cont };
    }

    // The message of the error the call being processed failed with.
    var last_error: []const u8 = "";
    fn errText(rt: *Runtime, err: anyerror) []const u8 {
        _ = rt;
        return if (last_error.len > 0) last_error else @errorName(err);
    }

    pub const RequestAnswer = struct { state: []const u8, answer: ?Answer = null };

    /// The state and answer a step's kernel part (`rec`, its end) gives its thread.
    pub fn answerIn(rt: *Runtime, a: std.mem.Allocator, rec: Value) !RequestAnswer {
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

    /// What a step holds beside its kernel part (the contract with the host): the time of the call
    /// that made it (ms), the fuel the host counted for its programs (0: a kernel step), and its
    /// own arrival — {request | firing | answer | image: <a link to the block it arrived as, stored
    /// once>}, {due: null} (the due call's "continue now"), or {continuation: [<the ending step of
    /// each thread it waited for, in the wait's order>]}.
    const Contract = struct { at: i64, fuel: u64 = 0, arrival: Value };

    /// An arrival that links the block it arrived as: {<kind>: <link>}.
    fn arrivalLink(a: std.mem.Allocator, kind: []const u8, link: []const u8) !Value {
        var m = cbor.MapBuilder.init(a);
        try m.put(kind, cbor.cidv(link));
        return m.value();
    }

    /// A due call's arrival: {due: null}.
    fn dueArrival(a: std.mem.Allocator) !Value {
        var m = cbor.MapBuilder.init(a);
        try m.put("due", .null);
        return m.value();
    }

    /// A woken step's arrival (its wait all in, `rec` the waiting step's kernel part): {continuation:
    /// [<each waited thread's ending step, a link>]}, in the wait's order — the steps allIn read.
    fn waitedEnds(rt: *Runtime, a: std.mem.Allocator, rec: Value) !Value {
        const w = waitOf(rec) orelse return error.BadStep;
        if (w != .array) return error.BadStep;
        const ls = try a.alloc(Value, w.array.len);
        for (w.array, ls) |x, *o| o.* = cbor.cidv(((try rt.lastStepOf(a, Value.cidOf(x) orelse return error.BadStep)) orelse return error.BadStep).cid);
        var m = cbor.MapBuilder.init(a);
        try m.put("continuation", .{ .array = ls });
        return m.value();
    }

    /// Part B: the call's step (`step_out`, handed out with the call's answer; the host's store
    /// settles it at the write) —
    /// {thread, at, fuel, arrival, facts: [{name, id}] (its statements and markers, place = index +
    /// 1), ended (its end is done or failed), client? (a request thread's ending step: a link to the
    /// answer its client is given, {status, type?, headers?, body, signature?}), kernel: <its kernel
    /// part `rec`, put>}. No tick, no parent. `carried`: the thread's stored request record (its
    /// first step's arrival) and its door (carriedOf), for a request thread's ending step; null for
    /// the steps that end no request thread (the genesis, the admitting step, a status step).
    fn putStep(rt: *Runtime, a: std.mem.Allocator, t: []const u8, rec: Value, facts: []const Value, c: Contract, carried: ?Carried) !void {
        var m = cbor.MapBuilder.init(a);
        try m.put("thread", cbor.cidv(t));
        try m.put("at", cbor.int(c.at));
        try m.put("fuel", cbor.int(c.fuel));
        try m.put("arrival", c.arrival);
        try m.put("facts", .{ .array = @constCast(facts) });
        const ended = switch (endKind(rec)) {
            .done, .failed => true,
            else => false,
        };
        try m.put("ended", .{ .bool = ended });
        if (ended and try rt.isRequestThread(a, t)) {
            var ans = (try rt.answerIn(a, rec)).answer.?;
            // plan-ka-brc104 3.1: an answer to a request the brc104 door proved (its door's `scheme`)
            // carries its signature part, made by the host's signer while the step is built (the
            // request record read by its ID, the session by the record's yourNonce).
            if (carried) |cr| if (cr.request) |rq| if (std.mem.eql(u8, Value.str(cr.door_value.get("scheme")) orelse "", doorm.BRC104)) if (try rt.store.get(a, rq)) |r| {
                ans.signature = try rt.signAnswer(a, r, ans);
            };
            try m.put("client", cbor.cidv(try rt.store.put(a, try ans.value(a))));
        }
        try m.put("kernel", cbor.cidv(try rt.store.put(a, rec)));
        if (rt.step_out != null) return error.OneStepPerWrite;
        rt.step_out = m.value();
    }

    /// plan-ka-brc104: the signature part of `ans`, the answer to the brc104 request `r`, from the
    /// host's signer, the reply's key ID naming the client's initialNonce from the session fact `r`'s
    /// yourNonce names; null when it signs nothing (no session — a damaged store: the door admitted
    /// `r` on it — or the signer's failure: the answer stands unsigned, said).
    fn signAnswer(rt: *Runtime, a: std.mem.Allocator, r: Value, ans: Answer) !?Value {
        const s: ?doorm.AnswerSigner = if (rt.peers.brc104) |f| .{ .ctx = rt.peers.ctx, .call = f } else null;
        var why: []const u8 = "";
        const session = try sessionOf(a, rt.store, Value.str(r.get("signature").?.get("yourNonce")) orelse "");
        const peer_nonce = if (session) |x| Value.str(x.get("peer_nonce")) else null;
        const part = if (peer_nonce) |pn| try doorm.answerSignature(a, s, r, pn, ans.status, ans.headers, ans.body, &why) else blk: {
            why = "no session of this instance has the request's yourNonce";
            break :blk null;
        };
        if (part == null) rt.say("brc104: the answer is not signed: {s}", .{why});
        return part;
    }

    /// The session `your` names (a brc104 request's yourNonce: our session nonce, base64): the content
    /// of `kernel/session/<hex>` (log.zig), or null — none stated, or text that is not canonical base64
    /// of SESSION_NONCE bytes (it names none). A store read: the call's write is held to it.
    fn sessionOf(a: std.mem.Allocator, store: Store, your: []const u8) !?Value {
        const d = std.base64.standard.Decoder;
        const n = d.calcSizeForSlice(your) catch return null;
        if (n != authm.SESSION_NONCE) return null;
        var b: [authm.SESSION_NONCE]u8 = undefined;
        d.decode(&b, your) catch return null;
        const c = (try program.latestRecord(a, store, try logm.sessionFactName(a, &b), null)) orelse return null;
        return try store.get(a, c);
    }

    /// The handshake's refusal in the admitting call (`kernel.session`: its operation checks the
    /// request itself): a body that is not BRC-103's initialRequest — 400 ERR_AUTH_MALFORMED or
    /// ERR_AUTH_UNSUPPORTED, plain, nothing written; or null.
    fn sessionProblem(a: std.mem.Allocator, payload: Value) !?Refusal {
        return switch (try authm.initialRequestOf(a, Value.bytesOf(payload.get("body")) orelse "")) {
            .ok => null,
            .refused => |r| refusal(r.status, r.code, r.reason),
        };
    }

    /// Whether `t` is a request thread (its opening's arrival is a request): its ending step names
    /// its client's answer. A signing thread is not one.
    fn isRequestThread(rt: *Runtime, a: std.mem.Allocator, t: []const u8) !bool {
        return isRequestOpening(try rt.getOrNotFound(a, t));
    }

    /// Whether an opening's arrival is a request (from outside, or a step's: hRequest).
    fn isRequestOpening(o: Value) bool {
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

    // ------------------------------------------------------------ the kernel's operations

    /// A request at a kernel row: the kernel itself performs it and RETURNS DATA. It is checked
    /// before anything is built — in the admitting call (kernelOpProblem): a refusal is 400
    /// ERR_KERNEL_OP with the reason, nothing written; an early refusal that promises nothing. The
    /// admitting step opens a thread; its
    /// step `kernel.<op>` decides: what the state decides (kernelOpState) read again over the state
    /// the step reads, before anything is stated (each read a condition of its write: a write that
    /// lost a read is refused and the step runs again) — refused, it states nothing and ends done
    /// with that same refusal as its client's answer (Refusal.response); else it performs the operation
    /// and ends done with the answer. What can fail comes first — the reads,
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
    ///             the sender (`kernel/grant/root/<key, hex>`), `kernel/claim` {}, the claim's own
    ///             row's removal stated. Refused when root is held already.
    ///   fuel      {compiler: <bytes: a raw CID>} → {done: {compiler, changed}}: the fuel compiler the
    ///             instance's code is counted with, `kernel/fuel` stated when it changes (the next
    ///             step's code is counted with it; the kernel does not know which compilers hosts have)
    ///   session   BRC-103's initialRequest (JSON, not dag-cbor; its refusals in the admitting call:
    ///             sessionProblem, 400 ERR_AUTH_MALFORMED / ERR_AUTH_UNSUPPORTED) → the initialResponse
    ///             JSON as the answer itself (sessionStep): the session `kernel/session/<hex>` stated
    fn kernelOp(rt: *Runtime, a: std.mem.Allocator, op: []const u8, payload: Value, principal: ?[]const u8, row: dispatch.Row, said: *program.Said) !Value {
        const body = (try kernelOpBodyOf(a, payload)) orelse return error.Cbor;
        if (std.mem.eql(u8, op, "claim")) return rt.claim(a, principal.?, row, said);
        return rt.kernelOpDone(a, op, body, said);
    }

    /// An answer's done value as the request thread's: {status, type, body: {done: <value>}}.
    fn kernelAnswer(a: std.mem.Allocator, done: Value) !Answer {
        var m = cbor.MapBuilder.init(a);
        try m.put("done", done);
        return .{ .status = 200, .type = "application/cbor", .body = try cbor.encode(a, m.value()) };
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
    /// (kernelOpState). The admitting call runs it: an early refusal that promises nothing; the operation's step
    /// runs kernelOpState again over the state it reads, and decides.
    pub fn kernelOpProblem(a: std.mem.Allocator, store: Store, op: []const u8, payload: Value, principal: ?[]const u8) !?[]const u8 {
        if (try kernelOpShape(a, op, payload, principal)) |why| return why;
        return kernelOpState(a, store, op, (try kernelOpBodyOf(a, payload)).?, null);
    }

    /// A kernel operation's refusals that no state changes (its body, its sender: the request as
    /// signed), or null. The admitting call only.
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
            // R38 where root installs an app at runtime, as the image build does: no app takes a
            // reserved name. `kernel/app` is the kernel's own install (plan-ka-kernelcode).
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
                if (!grants.isAppName(caller)) return try std.fmt.allocPrint(a, "calls.caller {s}: an app's name", .{try json.quoted(a, caller)});
                if (!grants.isAppName(callee)) return try std.fmt.allocPrint(a, "calls.callee {s}: an app's name", .{try json.quoted(a, callee)});
                if (!grants.isCallName(name)) return try std.fmt.allocPrint(a, "calls.name: 1 to {d} bytes of UTF-8 with no NUL (\"*\": any name)", .{grants.MAX_NAME});
            } else if (body.get("service")) |c| {
                const caller = Value.str(c.get("caller")) orelse "";
                const service = Value.str(c.get("service")) orelse "";
                if (!grants.isAppName(caller)) return try std.fmt.allocPrint(a, "service.caller {s}: an app's name", .{try json.quoted(a, caller)});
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
    /// a claim row added while root is held. The admitting call runs it after kernelOpShape; the operation's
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
            const inst = try heads.install(a, rt.store, said, name, tree);
            rt.say("kernel head: {s} → {s} (owner {s})", .{ name, short(a, tree), heads.ownerOf(name) });
            try out.put("name", cbor.string(name));
            try out.put("tree", cbor.cidv(tree));
            if (inst.code) |c| try out.put("code", cbor.cidv(c));
            return out.value();
        }
        if (std.mem.eql(u8, op, "route")) {
            const what = Value.str(body.get("op")).?;
            const row = body.get("row").?;
            const r = dispatch.rowOf(row).?;
            const changed = try dispatch.set(a, rt.store, said, what, row);
            rt.say("kernel route: {s} {s} {s}{s} → {s}{s}", .{ what, @tagName(r.kind), r.key, if (r.prefix) "*" else "", r.handler, if (changed) "" else " (no change)" });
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
    /// (kernelOpState passed it in this step, over this state: root not held). Stated:
    /// `kernel/grant/root/<the sender, hex>` {held: true}, `kernel/claim` {} (its step's thread's
    /// first step is the claim's admitting step: its request, the claimant its sender), then the
    /// claim's own row's removal (`kernel/route/…`, dispatch.set).
    fn claim(rt: *Runtime, a: std.mem.Allocator, sender: []const u8, row: dispatch.Row, said: *program.Said) !Value {
        _ = try grants.set(a, rt.store, said, try logm.grantFactName(a, grants.ROOT, sender), true);
        _ = try said.list(logm.CLAIM_FACT, try rt.store.put(a, logm.requestFact()));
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

    /// The wallet as the handshake's step asks it: the instance's wallet (Peers.wallet), noting a
    /// failure of the host's own (no wallet for the instance) apart from the wallet's error frame.
    const StepWallet = struct {
        ask: *const fn (ctx: *anyopaque, a: std.mem.Allocator, frame: []const u8) anyerror![]u8,
        ctx: *anyopaque,
        host_failed: bool = false,
        fn call(ctx: *anyopaque, a: std.mem.Allocator, frame: []const u8) anyerror![]u8 {
            const w: *StepWallet = @ptrCast(@alignCast(ctx));
            return w.ask(w.ctx, a, frame) catch |err| {
                if (err != error.OutOfMemory) w.host_failed = true;
                return err;
            };
        }
    };

    /// BRC-103's handshake, the `kernel.session` row's one step (its request checked in the admitting
    /// call: sessionProblem). Our session nonce is SHA-384 of the stored request record's dag-cbor
    /// bytes (the bytes whose sha-256 is the thread's arrival: one request, one thread, one session),
    /// 48 bytes. The instance's wallet is asked mid-step (Peers.wallet; none, or the host's failure:
    /// error.NoWallet — the call fails, nothing is written, the thread stays due) for one
    /// createSignature over theirs ‖ ours (auth.zig initialResponse), the identity key the instance's
    /// own (`kernel/identity`). It states `kernel/session/<ours, hex>` {nonce, peer, peer_nonce} and
    /// ends done with its answer {status: 200, type: application/json, body: <the initialResponse>},
    /// its client's answer as it is (plain: the answer carries its signature in its body); or failed
    /// (cant-do) with the wallet's error.
    fn sessionStep(rt: *Runtime, a: std.mem.Allocator, thread: []const u8, carried: Carried) !Ran {
        const rq = carried.request orelse return error.BadEntry;
        const bytes = (try rt.store.bytes(a, rq)) orelse return error.NotFound;
        const rec = try cbor.decode(a, bytes);
        const payload = try rt.receivedPayload(a, rec.get("payload") orelse return error.BadEntry, carried.door_value);
        const ir = switch (try authm.initialRequestOf(a, Value.bytesOf(payload.get("body")) orelse "")) {
            .ok => |x| x,
            .refused => return error.BadEntry,
        };
        const self = (try selfOf(a, rt.store, null)) orelse return error.NoFirstStep;
        const ask = rt.peers.wallet orelse return error.NoWallet;
        var ours: [authm.SESSION_NONCE]u8 = undefined;
        std.crypto.hash.sha2.Sha384.hash(bytes, &ours, .{});
        var sw = StepWallet{ .ask = ask, .ctx = rt.peers.ctx };
        const made = switch (try authm.initialResponse(a, .{ .ctx = &sw, .call = StepWallet.call }, self.identity, ir, &ours)) {
            .ok => |x| x,
            .err => |m| {
                if (sw.host_failed) {
                    rt.say("{s} session: the host's wallet failed: {s}", .{ short(a, thread), m });
                    return error.NoWallet;
                }
                rt.say("{s} session → failed (the wallet's error)", .{short(a, thread)});
                return .{ .end = try rt.failedEnd(a, "cant-do", m) };
            },
        };
        var said = program.Said.init(a);
        _ = try said.list(try logm.sessionFactName(a, &ours), try rt.store.put(a, made.session));
        rt.say("{s} session: {s} for {s}", .{ short(a, thread), shortKey(&ours), shortKey(&ir.client) });
        const ans = Answer{ .status = 200, .type = "application/json", .body = made.body };
        return .{ .stated = try saidItems(a, &said, &.{}, thread), .end = try rt.doneEnd(a, try ans.value(a)) };
    }

    // ------------------------------------------------------------ kernel steps

    /// What a step's body leaves (an app's or the kernel's): its statements (items {name, value:
    /// <link>}), the openings of the threads it launched, the vars block it leaves, its end, the fuel
    /// it used, its stderr block.
    const Ran = struct {
        stated: []const Value = &.{},
        /// Its typed facts (`stateTyped`): its kernel part's `types`.
        types: []const TypedFact = &.{},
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
    ///   kernel.<op>      a kernel command's (objects, head, route, grant, claim, fuel):
    ///                    kernelOpState, then kernelOp — ends done with its answer, {status, type,
    ///                    body}, or with the refusal the state decided (nothing stated);
    ///   kernel.sign      a signing thread's one step (signStep): the wallet asked — ends done with
    ///                    {frame, check: <the verdict>}, or failed (cant-do);
    ///   kernel.session   the handshake's one step (sessionStep): the wallet asked to sign — states
    ///                    the session, ends done with the initialResponse, or failed (cant-do).
    fn kernelStep(rt: *Runtime, a: std.mem.Allocator, thread: []const u8, method: []const u8, carried: Carried) !Ran {
        if (std.mem.eql(u8, method, "kernel.sign")) return rt.signStep(a, thread);
        if (std.mem.eql(u8, method, "kernel.session")) return rt.sessionStep(a, thread, carried);
        var said = program.Said.init(a);
        const door = carried.door_value;
        if (door == .null) return error.BadEntry;
        const pkg = try rt.getOrNotFound(a, carried.request orelse return error.BadEntry);
        const payload = try rt.receivedPayload(a, pkg.get("payload") orelse .null, door);
        if (!std.mem.startsWith(u8, method, "kernel.")) return error.NoSuchOperation;
        const op = method["kernel.".len..];
        const row = (try rt.doorRow(a, door)) orelse return error.BadEntry;
        // The step decides (plan-ka-onestep section 9): what the state decides, read here before
        // anything is stated (each read a condition of this step's write). Refused: nothing stated,
        // the thread done with the admitting call's own refusal as its client's answer.
        const body = (try kernelOpBodyOf(a, payload)) orelse return error.Cbor;
        if (try kernelOpState(a, rt.store, op, body, said.pending())) |why| {
            rt.say("{s} kernel {s} → refused: {s}", .{ short(a, thread), op, why });
            return .{ .end = try rt.doneEnd(a, try (try refusal(400, "ERR_KERNEL_OP", why).response(a)).value(a)) };
        }
        const done = try rt.kernelOp(a, op, payload, Value.bytesOf(door.get("principal")), row, &said);
        const end = try rt.doneEnd(a, try (try kernelAnswer(a, done)).value(a));
        return .{ .stated = try saidItems(a, &said, &.{}, thread), .end = end };
    }

    /// A kernel operation's payload as the operation reads it: on a row that names a type (the door's
    /// `type`), the body the bytes received — its stored form hydrated (handOut); else as stored.
    fn receivedPayload(rt: *Runtime, a: std.mem.Allocator, payload: Value, door: Value) !Value {
        const ty = Value.cidOf(door.get("type")) orelse return payload;
        if (payload != .map) return payload;
        const h = handOut(a, rt.store, .{ .runner = rt.runner }, ty, payload.get("body") orelse .null) catch |err| switch (err) {
            error.TypeFault => return rt.failf(a, "{s}", .{last_error}),
            else => return err,
        };
        var m = cbor.MapBuilder.init(a);
        for (payload.map) |e| try m.put(e.key, if (std.mem.eql(u8, e.key, "body")) .{ .bytes = h.bytes } else e.value);
        return m.value();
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
        const c = (try program.latestRecord(a, store, logm.FUEL_FACT, pending)) orelse return null;
        const v = (try store.get(a, c)) orelse return error.NotFound;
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
            _ = try heads.install(a, rt.store, said, h.key, root);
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
    /// <a link to the fired content (an app's fact) or record (an event's)>, read?: <a ping's:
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
    /// its opening holds (no copy) and the door the thread carries (`carried_door`: of the request or
    /// ping it answers):
    ///   {request: <the stored record's hash>} → {request: {method, path, query, headers, body,
    ///     sender?, passed, id}} — the stored record (`req`: the admitting step's arrival link, read from
    ///     the thread's first step), its payload's fields with the path rebased by the door's base, the
    ///     sender from that door's principal and scheme, `passed` from its door.passed, `id` the
    ///     stored record's link; where the door names a type, the body is the type's object (its
    ///     hydrate over the stored form), with `ids`;
    ///   {firing: {name, value, read?}} → {firing: {name, record, passed, id}} — the record read by
    ///     the link, `passed` the door's `passed` when the thread answers it (a ping's: an event
    ///     row's handler, `read` named) else [], `id` the link.
    /// Any other (a launched value) as it is.
    fn openingArrival(rt: *Runtime, a: std.mem.Allocator, o: Value, carried_door: Value, req: ?[]const u8) !Value {
        const arr = o.get("arrival") orelse return .null;
        if (arr != .map or arr.map.len != 1) return arr;
        const k = arr.map[0];
        const is_request = std.mem.eql(u8, k.key, "request");
        if (!is_request and !std.mem.eql(u8, k.key, "firing")) return arr;
        // The door only of a thread that answers its arrival (a request's; a ping's).
        const answers = is_request or k.value.get("read") != null;
        const door: Value = if (answers) carried_door else .null;
        const no_passed = Value{ .array = &.{} };
        var m = cbor.MapBuilder.init(a);
        if (is_request) {
            const pc = req orelse return rt.failf(a, "the thread's steps carry no request record", .{});
            const pkg = try rt.getOrNotFound(a, pc);
            try putPayload(&m, pkg.get("payload") orelse .null, @intCast(std.math.clamp(Value.intOf(door.get("base")) orelse 0, 0, std.math.maxInt(u32))));
            // A typed row's request: the body hydrated by the door's type, and its ids.
            if (Value.cidOf(door.get("type"))) |ty| {
                const h = handOut(a, rt.store, .{ .runner = rt.runner }, ty, (pkg.get("payload") orelse @as(Value, .null)).get("body") orelse @as(Value, .null)) catch |err| switch (err) {
                    error.TypeFault => return rt.failf(a, "{s}", .{last_error}),
                    else => return err,
                };
                try m.put("body", h.object);
                try m.put("ids", try idsValue(a, h.ids));
            }
            try m.put("sender", try senderValue(a, Value.bytesOf(door.get("principal")), Value.str(door.get("scheme"))));
            try m.put("passed", door.get("passed") orelse no_passed);
            try m.put("id", cbor.cidv(pc));
        } else {
            const fv = k.value;
            const name = Value.str(fv.get("name")) orelse return rt.failf(a, "the thread's firing names no name", .{});
            // A firing of a step's own place 0 (`kernel/step`, `kernel/thread/<T>`) names no value:
            // the thread reads the step it hears, its cause's thread's step after its `step`.
            const value = Value.cidOf(fv.get("value"));
            const vc = value orelse try rt.heardStep(a, o.get("cause") orelse return rt.failf(a, "the thread's firing names no value", .{}));
            try m.put("name", cbor.string(name));
            // A step's own facts are handed as an app reads them (factView); a TYPED fact by its type
            // (firedType): the object, with `ids`.
            const ty = if (fv.get("read") != null or logm.isStepName(name)) null else try firedType(a, rt.store, o.get("cause"));
            if (ty) |t| {
                const h = handOut(a, rt.store, .{ .runner = rt.runner }, t, rt.store.getOpt(a, vc) orelse .null) catch |err| switch (err) {
                    error.TypeFault => return rt.failf(a, "{s}", .{last_error}),
                    else => return err,
                };
                try m.put("record", h.object);
                try m.put("ids", try idsValue(a, h.ids));
            } else try m.put("record", if (fv.get("read") != null) try deliveredRecord(a, rt.store, vc) else if (logm.isStepName(name)) try rt.viewOrFail(a, if (value == null) 0 else 1, vc) else rt.store.getOpt(a, vc) orelse .null);
            // A delivery whose door proved a sender: who (a request row's delivery, openDoor).
            if (answers) if (Value.bytesOf(door.get("principal"))) |p| try m.put("sender", try senderValue(a, p, Value.str(door.get("scheme"))));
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
        return heardStepIn(a, rt.store, cause);
    }

    /// The type of the fact a firing heard (request types by hash): the cause's step — of its thread,
    /// the step after its `step` — names the type of the statement at its `place` in its kernel part's
    /// `types` ({i, type}). Null: untyped (no cause, place 0, no such statement typed).
    fn firedType(a: std.mem.Allocator, store: Store, cause: ?Value) !?[]const u8 {
        const c = cause orelse return null;
        const place = Value.intOf(c.get("place")) orelse return null;
        if (place <= 0) return null;
        const settled = heardStepIn(a, store, c) catch |err| return if (err == error.BadStep) null else err;
        const parts = try logm.stepParts(a, store, settled);
        const ts = parts.kernel.get("types") orelse return null;
        if (ts != .array) return null;
        for (ts.array) |x| if (Value.intOf(x.get("i")) == place) return Value.cidOf(x.get("type"));
        return null;
    }

    fn heardStepIn(a: std.mem.Allocator, store: Store, cause: Value) ![]const u8 {
        const t = Value.cidOf(cause.get("thread")) orelse return error.BadStep;
        const b = Value.cidOf(cause.get("step"));
        var next = b == null;
        for (try store.events(a, .{ .name = try logm.threadFactName(a, t) })) |r| {
            if (r.version.i != 0) continue;
            if (next) return r.record;
            if (std.mem.eql(u8, r.record, b.?)) next = true;
        }
        return error.BadStep;
    }

    // ------------------------------------------------------------ the step as an app reads it

    /// THE STEP AS AN APP READS IT (plan-ka-step-contract): the record of a `kernel/step` or
    /// `kernel/thread/<T>` row (`i` its place, `id` its content). A settled step is one fact whose
    /// record links the blocks it is made of — each stored once — and reading it hands its whole
    /// contract in one answer (stepView). A row at a place > 0 of `kernel/thread/<T>` (a marker:
    /// another step opened T, or woke it) is T's opening (openingView).
    /// `hyd`: what a typed request's body is hydrated with (null: none; a typed one then fails).
    pub fn factView(a: std.mem.Allocator, store: Store, hyd: ?Hyd, i: i64, id: []const u8) !Value {
        return if (i == 0) stepView(a, store, hyd, id) else openingView(a, store, hyd, id);
    }

    /// factView in a step's opening: a type's fault fails the step.
    fn viewOrFail(rt: *Runtime, a: std.mem.Allocator, i: i64, id: []const u8) !Value {
        return factView(a, rt.store, .{ .runner = rt.runner }, i, id) catch |err| switch (err) {
            error.TypeFault => rt.failf(a, "{s}", .{last_error}),
            else => err,
        };
    }

    /// A settled step as an app reads it: {tick, parent?, thread, at, fuel, arrival, facts, ended,
    /// client?} — its arrival as its handler is handed it (stepArrival), `client` the answer its
    /// client was given (read by its link), and not the kernel's own part.
    fn stepView(a: std.mem.Allocator, store: Store, hyd: ?Hyd, settled: []const u8) !Value {
        const st = (try store.get(a, settled)) orelse return error.NotFound;
        if (st != .map) return error.BadStep;
        const kp = (try store.get(a, Value.cidOf(st.get("kernel")) orelse return error.BadStep)) orelse return error.NotFound;
        var m = cbor.MapBuilder.init(a);
        for (st.map) |e| {
            if (std.mem.eql(u8, e.key, "kernel")) continue;
            if (std.mem.eql(u8, e.key, "arrival")) {
                try m.put("arrival", try stepArrival(a, store, hyd, st, kp));
            } else if (std.mem.eql(u8, e.key, "client")) {
                try m.put("client", (try store.get(a, Value.cidOf(e.value) orelse return error.BadStep)) orelse return error.NotFound);
            } else try m.put(e.key, e.value);
        }
        return m.value();
    }

    /// A step's arrival as an app reads it (`st` the settled step, `kp` its kernel part):
    ///   {request: <link>} → {request: {method, path, query, headers, body, sender?, id}} — the
    ///     stored record as its handler is handed it (putPayload: the path rebased by the door's
    ///     base; a typed row's body the type's object with `ids`), the sender its door proved;
    ///   {firing: <link>} → {firing: {name, record, sender?, id}} — a delivery as its handler is
    ///     handed it (name the route, its thread's opening's; the record the stored package);
    ///   {answer | image: <link>} → the record read by the link;
    ///   {continuation: [<ending steps>]} → {continuation: {outcomes}} — each {value} or {failed},
    ///     as its handler is handed it;
    ///   {due: null} as it is.
    /// What the door's checks passed is the kernel's own (the door), not handed.
    fn stepArrival(a: std.mem.Allocator, store: Store, hyd: ?Hyd, st: Value, kp: Value) !Value {
        const arr = st.get("arrival") orelse return error.BadStep;
        if (arr != .map or arr.map.len != 1) return error.BadStep;
        const k = arr.map[0];
        const door: Value = if (Value.cidOf(kp.get("door"))) |d| (try store.get(a, d)) orelse return error.NotFound else .null;
        var m = cbor.MapBuilder.init(a);
        if (std.mem.eql(u8, k.key, "request")) {
            const pc = Value.cidOf(k.value) orelse return error.BadStep;
            const pkg = (try store.get(a, pc)) orelse return error.NotFound;
            try putPayload(&m, pkg.get("payload") orelse .null, @intCast(std.math.clamp(Value.intOf(door.get("base")) orelse 0, 0, std.math.maxInt(u32))));
            // A typed row's request: the body hydrated by the door's type, and its ids.
            if (Value.cidOf(door.get("type"))) |ty| {
                const h = try handOut(a, store, hyd, ty, (pkg.get("payload") orelse @as(Value, .null)).get("body") orelse @as(Value, .null));
                try m.put("body", h.object);
                try m.put("ids", try idsValue(a, h.ids));
            }
            try m.put("sender", try senderValue(a, Value.bytesOf(door.get("principal")), Value.str(door.get("scheme"))));
            try m.put("id", cbor.cidv(pc));
        } else if (std.mem.eql(u8, k.key, "firing")) {
            const pc = Value.cidOf(k.value) orelse return error.BadStep;
            const o = (try store.get(a, Value.cidOf(st.get("thread")) orelse return error.BadStep)) orelse return error.NotFound;
            const f = (o.get("arrival") orelse return error.BadStep).get("firing") orelse return error.BadStep;
            try m.put("name", f.get("name") orelse return error.BadStep);
            try m.put("record", try deliveredRecord(a, store, pc));
            if (Value.bytesOf(door.get("principal"))) |p| try m.put("sender", try senderValue(a, p, Value.str(door.get("scheme"))));
            try m.put("id", cbor.cidv(pc));
        } else if (std.mem.eql(u8, k.key, "answer") or std.mem.eql(u8, k.key, "image")) {
            const c = Value.cidOf(k.value) orelse return error.BadStep;
            var out = cbor.MapBuilder.init(a);
            try out.put(k.key, (try store.get(a, c)) orelse return error.NotFound);
            return out.value();
        } else if (std.mem.eql(u8, k.key, "continuation")) {
            if (k.value != .array) return error.BadStep;
            const outs = try a.alloc(Value, k.value.array.len);
            for (k.value.array, outs) |x, *o| {
                const ended = (try store.get(a, Value.cidOf(x) orelse return error.BadStep)) orelse return error.NotFound;
                const crec = (try store.get(a, Value.cidOf(ended.get("kernel")) orelse return error.BadStep)) orelse return error.NotFound;
                var e = cbor.MapBuilder.init(a);
                switch (endKind(crec)) {
                    .done => try e.put("value", try endValueIn(a, store, crec, "done")),
                    .failed => try e.put("failed", try endValueIn(a, store, crec, "failed")),
                    else => return error.BadStep,
                }
                o.* = e.value();
            }
            try m.put("outcomes", .{ .array = outs });
        } else return arr;
        var out = cbor.MapBuilder.init(a);
        try out.put(k.key, m.value());
        return out.value();
    }

    /// A delivery's package as it is stored: {source, name, version, cid} — `cid` links the fact's
    /// record, a block of its own; nothing of it twice.
    fn packageKept(a: std.mem.Allocator, pkg: Value) !Value {
        if (pkg != .map) return error.BadEntry;
        var m = cbor.MapBuilder.init(a);
        for (pkg.map) |e| if (!std.mem.eql(u8, e.key, "record")) try m.put(e.key, e.value);
        return m.value();
    }

    /// A delivery's stored package as its checks and handler are handed it (`pc` its link):
    /// {source, name, version, cid, record} — the record read by `cid`.
    fn deliveredRecord(a: std.mem.Allocator, store: Store, pc: []const u8) !Value {
        const p = (try store.get(a, pc)) orelse return error.NotFound;
        const rc = Value.cidOf(p.get("cid")) orelse return error.BadEntry;
        var m = cbor.MapBuilder.init(a);
        for (p.map) |e| try m.put(e.key, e.value);
        try m.put("record", (try store.get(a, rc)) orelse return error.NotFound);
        return m.value();
    }

    /// A step's end's done value or failed record (`which`), read by its link.
    fn endValueIn(a: std.mem.Allocator, store: Store, rec: Value, which: []const u8) !Value {
        const c = Value.cidOf((rec.get("end") orelse return .null).get(which)) orelse return .null;
        return (try store.get(a, c)) orelse error.NotFound;
    }

    /// A thread's opening as an app reads it (a marker's content): the opening, its firing — the
    /// fact that set the thread going — as the thread's first step is handed it ({name, record,
    /// id}: the record read by its link, a step's own fact as factView hands it); any other arrival
    /// as it is.
    fn openingView(a: std.mem.Allocator, store: Store, hyd: ?Hyd, opening: []const u8) !Value {
        const o = (try store.get(a, opening)) orelse return error.NotFound;
        const arr = o.get("arrival") orelse return o;
        const f = arr.get("firing") orelse return o;
        const name = Value.str(f.get("name")) orelse return error.BadStep;
        const value = Value.cidOf(f.get("value"));
        const vc = value orelse try heardStepIn(a, store, o.get("cause") orelse return error.BadStep);
        var fm = cbor.MapBuilder.init(a);
        try fm.put("name", cbor.string(name));
        const ty = if (logm.isStepName(name) or f.get("read") != null) null else try firedType(a, store, o.get("cause"));
        if (ty) |t| {
            const h = try handOut(a, store, hyd, t, store.getOpt(a, vc) orelse .null);
            try fm.put("record", h.object);
            try fm.put("ids", try idsValue(a, h.ids));
        } else try fm.put("record", if (logm.isStepName(name)) try factView(a, store, hyd, if (value == null) 0 else 1, vc) else store.getOpt(a, vc) orelse .null);
        try fm.put("id", cbor.cidv(vc));
        var am = cbor.MapBuilder.init(a);
        try am.put("firing", fm.value());
        var m = cbor.MapBuilder.init(a);
        for (o.map) |e| try m.put(e.key, if (std.mem.eql(u8, e.key, "arrival")) am.value() else e.value);
        return m.value();
    }

    /// `facts` rows as an app reads them: a step's own facts' records by factView; a TYPED fact's
    /// (a `stateTyped` statement: its step's kernel part names its type at its position, `types`;
    /// a running step's own, `hyd.own`) by its type — `record` the object, with `ids`.
    pub fn viewRows(a: std.mem.Allocator, store: Store, hyd: ?Hyd, rows: Value) !Value {
        if (rows != .array) return rows;
        var steps = std.AutoHashMap(i64, []const Value).init(a);
        const out = try a.alloc(Value, rows.array.len);
        for (rows.array, out) |r, *o| {
            o.* = r;
            const name = Value.str(r.get("name")) orelse continue;
            const ver = r.get("version") orelse continue;
            const i = Value.intOf(ver.get("i")) orelse continue;
            const id = Value.cidOf(r.get("id")) orelse continue;
            const v = if (logm.isStepName(name))
                try factView(a, store, hyd, @intCast(i), id)
            else {
                const ty = (try typeAt(a, store, hyd, &steps, Value.intOf(ver.get("tick")), @intCast(i))) orelse continue;
                const h = try handOut(a, store, hyd, ty, (try store.get(a, id)) orelse return error.NotFound);
                var m = cbor.MapBuilder.init(a);
                for (r.map) |e| try m.put(e.key, if (std.mem.eql(u8, e.key, "record")) h.object else e.value);
                try m.put("ids", try idsValue(a, h.ids));
                o.* = m.value();
                continue;
            };
            var m = cbor.MapBuilder.init(a);
            for (r.map) |e| try m.put(e.key, if (std.mem.eql(u8, e.key, "record")) v else e.value);
            o.* = m.value();
        }
        return .{ .array = out };
    }

    /// The type of the fact at {tick, i} — its step's kernel part's `types` ({i, type}; `steps`
    /// caches each step's by tick) — or, at no tick (a running step's own), `hyd.own`; null: untyped.
    fn typeAt(a: std.mem.Allocator, store: Store, hyd: ?Hyd, steps: *std.AutoHashMap(i64, []const Value), tick: ?i128, i: i64) !?[]const u8 {
        const t = tick orelse {
            const h = hyd orelse return null;
            for (h.own) |x| if (x.i == i) return x.type;
            return null;
        };
        const tk: i64 = @intCast(std.math.clamp(t, std.math.minInt(i64), std.math.maxInt(i64)));
        const ts = steps.get(tk) orelse blk: {
            var got: []const Value = &.{};
            const rows = try store.events(a, .{ .name = logm.STEP_FACT, .after = .{ .tick = tk, .i = -1 }, .limit = 1 });
            if (rows.len == 1 and rows[0].version.tick == tk) {
                const parts = try logm.stepParts(a, store, rows[0].record);
                if (parts.kernel.get("types")) |x| if (x == .array) {
                    got = x.array;
                };
            }
            try steps.put(tk, got);
            break :blk got;
        };
        for (ts) |x| if (Value.intOf(x.get("i")) == i) return Value.cidOf(x.get("type"));
        return null;
    }

    /// Runtime stage B (objects, R3): the link the thread's opening record holds to what it was
    /// started on (a firing's value), or null (a request's — its stored record is its first step's
    /// arrival, StepState.handed — a launched or signing thread's, the genesis's).
    fn openingLink(o: Value) ?[]const u8 {
        const arr = o.get("arrival") orelse return null;
        const f = arr.get("firing") orelse return null;
        return Value.cidOf(f.get("value"));
    }

    // ------------------------------------------------------------ threads

    /// The row a `door` links (`door.row`, a link to the row's block), or null: none.
    fn doorRow(rt: *Runtime, a: std.mem.Allocator, door: Value) !?dispatch.Row {
        const c = Value.cidOf(door.get("row")) orelse return null;
        return dispatch.rowOf(try rt.getOrNotFound(a, c));
    }

    /// The program an opening names; an opening that names none (a row whose handler named no
    /// program of its app when it was admitted) fails its handler step with today's words. `door`:
    /// the door the thread carries (a request's or a ping's: the one it answers).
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
        /// The instance's self (its first step's facts): what `context()` answers as `self`.
        self: Self,
        input: []const u8,
        /// What `context()` answers the step's own program (plan-ka-step-context): {thread, class,
        /// method, arrival, fields?, self}, dag-cbor — built with the input; an in-VM callee is
        /// answered {thread, self} (hContext).
        context: []const u8 = "",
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
        /// on (a request thread's stored record, read from its first step; a
        /// firing's value, its opening's link), every `facts` row's id (in-VM callees included: one
        /// StepState), and every content this step itself stated. `stateId` takes these only. Built
        /// from what the step was handed: no index, no store lookup.
        handed: std.StringHashMap(void),
        /// For in-VM calls (#40): the step's host and services, and how deep the calls nest.
        host: ?*const program.Host = null,
        svc: ?*wasi.Services = null,
        depth: u8 = 0,
        /// Request types by hash: the typed facts it stated (`stateTyped`), each its position and
        /// type — its kernel part's `types`.
        types: std.ArrayListUnmanaged(TypedFact) = .empty,
        /// A read's hydrate of a typed fact failed while a block its stored form links was not held:
        /// the host's fault (error.BlockNotHeld) — the step does not end, nothing is written.
        block_fault: bool = false,
    };

    fn stepOf(imp: *program.Imports) *StepState {
        return @ptrCast(@alignCast(imp.host.ctx));
    }

    /// What the thread `t`'s later steps read from its first step: the first row of
    /// `kernel/thread/<t>`. At place 0 it is the thread's admitting step — its arrival's `request`
    /// (the stored request record; a delivery's is a `firing`: none) and its kernel part's `door`; at
    /// a place > 0 it is the marker of a launch, a subscription's firing, a signing request — such a
    /// thread has neither — or a step's request, whose admitting step is the row after it. Nothing for the thread's first step itself (`prev` null). The read is a
    /// name's first row: rows only come after it, and no fact of an instance is deleted.
    fn carriedOf(rt: *Runtime, a: std.mem.Allocator, t: []const u8, prev: ?Step) !Carried {
        if (prev == null) return .{};
        const name = try logm.threadFactName(a, t);
        var rows = try rt.store.events(a, .{ .name = name, .limit = 1 });
        if (rows.len == 0) return .{};
        // A step's request (hRequest): the first row is the marker of the step that made it, and its
        // admitting step the next (nothing else names the thread before its first step).
        if (rows[0].version.i != 0) {
            if (!isRequestOpening(try rt.getOrNotFound(a, t))) return .{};
            rows = try rt.store.events(a, .{ .name = name, .after = rows[0].version, .limit = 1 });
            if (rows.len == 0 or rows[0].version.i != 0) return .{};
        }
        const first = try logm.stepParts(a, rt.store, rows[0].record);
        const d = Value.cidOf(first.kernel.get("door"));
        return .{
            .request = if (first.settled.get("arrival")) |arr| Value.cidOf(arr.get("request")) else null,
            .door_value = if (d) |x| try rt.getOrNotFound(a, x) else .null,
        };
    }

    /// The method a thread's next step runs: its first — `start` (a program's), `kernel.sign` (a
    /// signing thread's), `kernel.commit` (a step's request's: its admitting step, admitThread; a
    /// request from outside has its admitting step written with its opening) — or the one its
    /// latest end names: continue now, or, waiting for threads, on the continuation `cont`. Null: it
    /// does not step now (ended, waiting without its continuation).
    fn nextMethod(rt: *Runtime, a: std.mem.Allocator, t: []const u8, prev: ?Step, cont: ?Value) !?[]const u8 {
        const p = prev orelse {
            const o = try rt.getOrNotFound(a, t);
            if (logm.isSignOrigin(o)) return "kernel.sign";
            if (isRequestOpening(o)) return "kernel.commit";
            return "start";
        };
        return switch (endKind(p.rec)) {
            .now => endMethod(p.rec),
            .wait => if (cont != null) endMethod(p.rec) else null,
            else => null,
        };
    }

    /// One step of the thread `t` (on the continuation `cont`, when its wait is
    /// all in): the method its latest end names, an app's or the kernel's (`kernel.<act>`), run; its
    /// record stated (`kernel/step`, `kernel/thread/<t>`, at the next tick) with its statements and
    /// the markers of what it sets going (withMarkers) — nothing else runs in its write
    /// (kernel-app stage 3: each thread it makes due runs by its own due call). A step that fails —
    /// the program's error, the kernel's — ends `failed`, alike.
    fn step(rt: *Runtime, a: std.mem.Allocator, t: []const u8, time: syscalls.Stamp, cont: ?Value) anyerror!void {
        const prev = try rt.lastStepOf(a, t);
        const method = (try rt.nextMethod(a, t, prev, cont)) orelse return;
        // A step's request: its thread's first step admits it (it builds its one step itself).
        if (prev == null and std.mem.eql(u8, method, "kernel.commit")) return rt.admitThread(a, t, time);
        // The instance's self (its first step's facts); none only for the first step itself.
        const self = try selfOf(a, rt.store, null);
        var meter = engine.Meter.init(fuelPerStep(if (self) |x| x.defaults else null));
        const vars_in: ?[]const u8 = if (prev) |p| Value.cidOf(p.rec.get("vars")) else null;
        const before: ?[]const u8 = if (prev) |p| p.cid else null;
        // A request thread's stored request record and its door, read from its first step.
        const carried = try rt.carriedOf(a, t, prev);
        var ran: Ran = undefined;
        rt.chain_called = false;
        {
            const t0: ?u64 = if (rt.peers.now_ns) |f| f(rt.peers.ctx) else null;
            last_error = "";
            const body = if (std.mem.startsWith(u8, method, "kernel."))
                rt.kernelStep(a, t, method, carried)
            else
                rt.stepBody(a, t, method, vars_in, before, carried, time, cont, self orelse return error.NoFirstStep, &meter, t0);
            ran = body catch |err| blk: {
                // The host has no wallet for the instance (signStep), or a chain call faulted
                // (hSubmit: no chain, the module failed, an answer that is not one): the host's
                // fault, not the step's — nothing is written, the thread stays due.
                // A block a typed body's stored form links not held is the host's too (types.zig,
                // error.BlockNotHeld).
                if (err == error.NoWallet or err == error.ChainFault or err == error.BlockNotHeld) return err;
                const exhausted = err == error.FuelExhausted;
                const msg = if (exhausted) runner.FUEL_EXHAUSTED else if (err == error.Failed or err == error.Fatal) last_error else @errorName(err);
                rt.say("{s} {s} step failed{s}: {s}", .{ short(a, t), method, try rt.timing(a, t0, &meter), msg });
                // Out of fuel is stable (the same step burns the same fuel again): can't-do, never retried.
                break :blk .{ .end = try rt.failedEnd(a, if (exhausted) "cant-do" else "blew-up", msg), .fuel = meter.used() };
            };
        }
        // plan-ka-chain 8 (M-15): a failed step lands nothing — its statements are dropped, and so is
        // what its chain calls would record (the frame's chain half, the host's): the kernel says so
        // before the step is written.
        if (rt.chain_called and ran.end.get("failed") != null) {
            const drop = rt.peers.chain_drop orelse return error.ChainFault;
            try drop(rt.peers.ctx);
        }
        const rec = try kernelPart(a, .{
            .vars_in = vars_in,
            .method = method,
            .launched = ran.launched,
            .vars = ran.vars,
            .end = ran.end,
            .stderr = ran.stderr,
            .types = ran.types,
        });
        // Its own arrival: the due call's "continue now", or, woken with its wait all in, the
        // ending steps of the threads it waited for (each a link: what allIn read).
        const arrival: Value = if (cont != null) try rt.waitedEnds(a, prev.?.rec) else try dueArrival(a);
        // Kernel-app stage 3: what the step sets going is stated, not run here — each thread it
        // creates or makes due is named among its facts (markers), and runs by its own call.
        try rt.putStep(a, t, rec, try rt.withMarkers(a, t, before, ran.stated, ran.launched, ran.end), .{ .at = time.ms(), .fuel = ran.fuel, .arrival = arrival }, carried);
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
    /// `carried`: what its first step holds (carriedOf). The program is handed its routing, its
    /// input and its variables — {kind: "step", class, method, fields?, arrival: {<kind>}}; what
    /// else it runs in it asks for (`context()`), and the time the clock gives (`time`).
    fn stepBody(rt: *Runtime, a: std.mem.Allocator, origin: []const u8, method: []const u8, vars_in: ?[]const u8, before: ?[]const u8, carried: Carried, time: syscalls.Stamp, cont: ?Value, self: Self, meter: *engine.Meter, t0: ?u64) anyerror!Ran {
        const req = carried.request;
        const o = try rt.getOrNotFound(a, origin);
        const prog = try rt.programOf(a, o, carried.door_value);
        if (!hasWasm(prog)) return rt.failf(a, "not a wasm program", .{});
        const class = Value.str(o.get("class")) orelse return rt.failf(a, "the thread's origin names no class", .{});

        var arrival = cbor.MapBuilder.init(a);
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

        // kernel.context(): the thread, the routing, the input and the variables as handed, the
        // instance's self; no time (the clock gives it).
        var ctx = cbor.MapBuilder.init(a);
        try ctx.put("thread", cbor.cidv(origin));
        try ctx.put("class", cbor.string(class));
        try ctx.put("method", cbor.string(method));
        try ctx.put("arrival", kind);
        if (fields) |f| try ctx.put("fields", .{ .bytes = f });
        try ctx.put("self", try selfValue(a, self));

        // The step's random (M3/D3, kernel-app stage 1): the thread and its step before this one
        // (none for its first) — what the step is, wherever it lands: a rerun draws the same bytes,
        // and two steps of one thread draw different ones.
        var st = StepState{
            .rt = rt,
            .a = a,
            .origin = origin,
            .before = before,
            .self = self,
            .input = try cbor.encode(a, input.value()),
            .context = try cbor.encode(a, ctx.value()),
            .random = syscalls.Entropy.seeded(origin, before orelse ""),
            .launched = .init(a),
            .children = .init(a),
            .progs = .init(a),
            .said = .init(a),
            .handed = .init(a),
        };
        // R3: what the thread was started on is taken on every step of it — a request thread's
        // stored record (its first step's arrival); any other thread's
        // opening link.
        if (req) |r| try st.handed.put(r, {});
        if (openingLink(o)) |c| try st.handed.put(c, {});
        // A typed request's ids: handed with its object (openingArrival).
        if (cont == null) if (kind.map[0].value.get("ids")) |ids| if (ids == .array) for (ids.array) |x| if (Value.cidOf(x)) |c| try st.handed.put(c, {});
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
            .stateTyped = hStateTyped,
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
            .context = hContext,
            .request = hRequest,
        };
        var rs = wasi.RunState{ .meter = meter };
        var svc = wasi.Services{ .ctx = &st, .state = &rs, .clock = stClock, .random = stRandom };
        st.host = &host;
        st.svc = &svc;
        const name = Value.str(prog.get("name")).?;
        const out = program.runProgram(a, rt.runner, mod, name, &host, &svc) catch |err| switch (err) {
            error.Fatal => {
                if (st.chain_fault != null) return error.ChainFault;
                if (st.block_fault) return error.BlockNotHeld;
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
        if (st.block_fault) return error.BlockNotHeld;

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
            ran.types = st.types.items;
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

    /// `context()` in a step: its own program's context (StepState.context); an in-VM callee's — it
    /// runs as part of the step, not on the step's input — {thread, self}.
    fn hContext(imp: *program.Imports) program.Err![]const u8 {
        const st = stepOf(imp);
        if (st.depth == 0) return st.context;
        var m = cbor.MapBuilder.init(st.a);
        try m.put("thread", cbor.cidv(st.origin));
        try m.put("self", try selfValue(st.a, st.self));
        return cbor.encode(st.a, m.value()) catch error.OutOfMemory;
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
    /// The `request` import: a request to a route of this instance, made by a step — dag-cbor
    /// {method, path, query, headers: {name: text}, body} (the path the route; `body` the stored form
    /// on a row that names a type, else bytes). Only its shape is checked (logm.isRequest's, the body
    /// any value), and that every link in it was handed to this step (StepState.handed, as
    /// `stateId`'s: no call opens an ID). The stored record {kind: "request", payload} and the
    /// thread's opening — openingFor over the row now matched, its arrival {request: <the record's
    /// hash>}, its `cause` this step and the place among what it launches (causeValue, as `launch`'s:
    /// two alike in one step are two threads, and no request from outside is one of them) — are put
    /// when the step ends without error, the thread's marker stated (withMarkers). → the thread's
    /// ID. No check runs here: the thread's first step admits it (admitThread); the step names it in
    /// its wait to have the outcome. In an in-VM callee as in the thread's own program.
    fn hRequest(imp: *program.Imports, arg: []const u8) program.Err![]const u8 {
        const st = stepOf(imp);
        const a = st.a;
        const p = cbor.decode(a, arg) catch return imp.failWith("request: the request is not dag-cbor");
        if (outgoingProblem(p)) |why| return imp.failFmt("request: {s}", .{why});
        if (unhanded(&st.handed, p)) |c| return imp.failFmt("request: the ID {s} was not handed to this step (an ID is taken when this step was handed it: its thread's opening arrival, a `facts` row's id, what it stated)", .{fmtCid(a, c)});
        var r = cbor.MapBuilder.init(a);
        try r.put("kind", cbor.string("request"));
        try r.put("payload", p);
        const rc = cbor.cidOfValue(a, r.value()) catch return imp.failWith("request: the request is not IPLD");
        const rows = dispatch.current(a, st.rt.store, st.said.pending()) catch return imp.failWith("store error");
        const row = dispatch.forPath(rows, Value.str(p.get("path")).?);
        var arr = cbor.MapBuilder.init(a);
        try arr.put("request", .{ .bytes = rc });
        const opening = openingFor(a, st.rt.store, row, arr.value(), try causeValue(a, st.origin, st.before, st.launched.items.len)) catch |err| return if (err == error.OutOfMemory) error.OutOfMemory else imp.failWith("store error");
        const c = cbor.cidOfValue(a, opening) catch return imp.failWith("request: the request is not IPLD");
        try st.children.append(r.value());
        try st.children.append(opening);
        try st.launched.append(c);
        return c;
    }

    /// A step's request's shape (logm.isRequest's payload, its body any value): null when it fits.
    fn outgoingProblem(p: Value) ?[]const u8 {
        const want = "want {method, path, query, headers: {name: text}, body}";
        if (p != .map) return want;
        for ([_][]const u8{ "method", "path", "query" }) |k| if (Value.str(p.get(k)) == null) return want;
        if ((Value.str(p.get("method")).?).len == 0) return "the method is empty";
        if (!std.mem.startsWith(u8, Value.str(p.get("path")).?, "/")) return "the path does not begin with /";
        const h = p.get("headers") orelse return want;
        if (h != .map) return want;
        for (h.map) |e| if (e.value != .string) return "a header's value is not text";
        if (p.get("body") == null) return want;
        return null;
    }

    /// The first link in `v` that is not in `handed`, or null: none.
    fn unhanded(handed: *const std.StringHashMap(void), v: Value) ?[]const u8 {
        switch (v) {
            .cid => |c| return if (handed.contains(c) or program.isZeroId(c)) null else c,
            .array => |xs| for (xs) |x| if (unhanded(handed, x)) |c| return c,
            .map => |es| for (es) |e| if (unhanded(handed, e.value)) |c| return c,
            else => {},
        }
        return null;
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

    /// The lookup over the tables as they stand (the store's state as the call reads it).
    pub fn installedIn(a: std.mem.Allocator, store: Store, c: []const u8, record: Value) !Install {
        const app = Value.str(record.get("app")) orelse return .none;
        const ar = (try onm.appRecord(a, store, app)) orelse return .none;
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
    /// frame that decodes, of a served call (sign_calls), not the identity key (the context's
    /// `self.identity`: no key work).
    fn signFrameProblem(a: std.mem.Allocator, frame: []const u8) !?[]const u8 {
        const q = brc100.decode(frame) catch |err| return switch (err) {
            error.UnknownCall => try std.fmt.allocPrint(a, "sign: call {s} is not a key operation (8, 11, 12, 13, 15)", .{if (frame.len > 0) try std.fmt.allocPrint(a, "{d}", .{frame[0]}) else "undefined"}),
            error.BadFrame => "sign: the frame is not a BRC-100 request frame",
        };
        for (sign_calls) |op| {
            if (op == q.op) break;
        } else return try std.fmt.allocPrint(a, "sign: call {d} is not served (a verdict is the program's own: verifyHmac, verifySignature)", .{@intFromEnum(q.op)});
        if (q.op == .get_public_key and q.identity) return "sign: the identity key is the context's self.identity (no key work)";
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

    /// The `state` import (runtime stage B; was `emit`, #65, #119): a fact {event: <a name
    /// under the stating app's>, …fields}. Its content — the map without `event` (log.zig contentOf)
    /// — is stored under its own hash; listed in the step record's `stated` as {name, value: <its link>}, it lands
    /// with the step's write; no signature, no signer call. It answers the content's ID (R3: "ID in,
    /// ID back"). A message to a key is refused.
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
    /// thread was started on, a `facts` row's id, what the step itself stated, the ids a typed
    /// arrival's type resolved: StepState.handed) or when it is a ZERO HASH (program.isZeroId:
    /// nothing is there; X7); any other is refused, naming it.
    fn hStateId(imp: *program.Imports, name: []const u8, id: []const u8) program.Err!void {
        const st = stepOf(imp);
        const a = st.a;
        try factName(st, imp, "stateId", name);
        if (!st.handed.contains(id) and !program.isZeroId(id)) return imp.failFmt("stateId: the ID {s} was not handed to this step (an ID is taken when this step was handed it: its thread's opening arrival, a `facts` row's id, what it stated)", .{fmtCid(a, id)});
        _ = try st.said.list(try a.dupe(u8, name), try a.dupe(u8, id));
    }

    /// The `stateTyped` import (request types by hash): the TYPED fact `name` (under the stating
    /// app's name, as `state`'s) — `bytes` mapped by the type module `ty` (its CID; types.zig
    /// admit): each block's hash checked, then hydrated for the IDs its object resolved. The
    /// blocks are put, the stored form put and listed under `name`, the IDs its object resolved
    /// handed to the step, and the step's kernel part records the type at the fact's position
    /// (`types`). A type's refusal or fault fails the import, naming it. → the stored form's ID.
    fn hStateTyped(imp: *program.Imports, name: []const u8, ty: []const u8, bytes: []const u8) program.Err![]const u8 {
        const st = stepOf(imp);
        const a = st.a;
        try factName(st, imp, "stateTyped", name);
        const store = st.rt.store;
        const c = (typeCtxIn(a, store, st.rt.runner, st.said.pending()) catch return imp.failWith("stateTyped: store error")) orelse return imp.failFmt("stateTyped: {s}", .{NO_FUEL_COMPILER});
        const r = typesm.admit(c, a, ty, bytes, null) catch |err| return if (err == error.OutOfMemory) error.OutOfMemory else imp.failFmt("stateTyped: {s}", .{@errorName(err)});
        const x = switch (r) {
            .refuse => |no| return imp.failFmt("stateTyped: type {s} refused it: {d} {s}: {s}", .{ typesm.nameOf(a, ty), no.status, no.code orelse "", no.description }),
            .fault => |f| return imp.failFmt("stateTyped: {s}", .{f}),
            .ok => |x| x,
        };
        var it = x.blocks.iterator();
        while (it.next()) |e| if (!(store.has(e.key_ptr.*) catch return imp.failWith("stateTyped: store error")))
            store.putBlock(e.key_ptr.*, e.value_ptr.*) catch return imp.failWith("stateTyped: store error");
        for (x.ids) |id| try st.handed.put(id, {});
        const n = st.said.facts.items.len;
        const id = try listContent(st, imp, try a.dupe(u8, name), x.stored);
        if (st.said.facts.items.len > n) try st.types.append(a, .{ .i = @intCast(st.said.facts.items.len), .type = try a.dupe(u8, ty) });
        return id;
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
    /// in the step's facts like a stated fact; its version is the step's tick and its position. No permission check: any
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

    /// What one submission handed to the chain came to (chainOne): passed (the chain's pass as it is,
    /// and for a BEEF its subject's txid, display order), refused (the chain's word), or the host's
    /// fault.
    const Submitted = union(enum) { pass: struct { pass: Value, beef: ?[]const u8 }, refused: Refusal, fault: []const u8 };

    /// One submission to the chain's one host function (chainSubmit), as the program handed it: its
    /// dag-cbor `{beef: <the BEEF object>}`, `{proof: {txid, bump}}` or `{header: bytes(80)}` handed
    /// as it is. Anything else — bytes that are not dag-cbor, a value that is not one of the three —
    /// is handed as `{beef: <it>}`, which is no BEEF object: the chain's own refusal (400 ERR_BEEF). A
    /// BEEF's pass that names no subject is the host's fault.
    fn chainOne(rt: *Runtime, a: std.mem.Allocator, input: []const u8) !Submitted {
        const v = cbor.decode(a, input) catch Value{ .bytes = input };
        const tagged = v == .map and v.map.len == 1 and (std.mem.eql(u8, v.map[0].key, "beef") or
            std.mem.eql(u8, v.map[0].key, "proof") or std.mem.eql(u8, v.map[0].key, "header"));
        const req: Value = if (tagged) v else blk: {
            var m = cbor.MapBuilder.init(a);
            try m.put("beef", v);
            break :blk m.value();
        };
        const is_beef = std.mem.eql(u8, req.map[0].key, "beef");
        return switch (try rt.chainSubmit(a, req)) {
            .fault => |t| .{ .fault = t },
            .refused => |x| .{ .refused = x },
            .pass => |p| if (!is_beef)
                .{ .pass = .{ .pass = p, .beef = null } }
            else if (try passTxid(a, p)) |t|
                .{ .pass = .{ .pass = p, .beef = t } }
            else
                .{ .fault = "BadAnswer" },
        };
    }

    /// What `submit` hands the program: {pass: <the chain's pass: a BEEF's {txid}, a proof's {txid,
    /// height}, a header's {height}>} | {refused: {status, code?, reason}}.
    fn submittedBytes(a: std.mem.Allocator, r: Submitted) ![]const u8 {
        var m = cbor.MapBuilder.init(a);
        switch (r) {
            .pass => |x| try m.put("pass", x.pass),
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

    /// THE `submit` IMPORT in a step (plan-ka-chain 8; X5): a submission — a BEEF object, a proof or a
    /// header (chainOne) — handed to the chain through its one host function. The calling app (the
    /// program running now: an in-VM callee's own) holds the kernel service `chain` (the chain app).
    /// Passed: what the chain would record — its half, worked out over the step's earlier calls' (the
    /// host's pending read) — rides the step's write, or is dropped with the step when it fails
    /// (step); the step states nothing for it (what the app follows it states itself). Refused: the
    /// chain's word, handed as it is; nothing kept. A fault is the host's: the step does not end,
    /// nothing is written (error.ChainFault, M-17). Any number per step.
    fn hSubmit(imp: *program.Imports, input: []const u8) program.Err![]const u8 {
        const st = stepOf(imp);
        const a = st.a;
        const app = (try callingApp(st, imp)) orelse return imp.failWith("submit: the calling program is not installed (an app's program), so it submits nothing");
        const holds = grants.holdsService(a, st.rt.store, st.said.pending(), app, grants.CHAIN) catch |err| switch (err) {
            error.OutOfMemory => return error.OutOfMemory,
            else => return imp.failWith("store error"),
        };
        if (!holds) return imp.failFmt("submit: the calling app ({s}) does not hold the chain service", .{app});
        st.rt.chain_called = true;
        const r = st.rt.chainOne(a, input) catch |err| switch (err) {
            error.OutOfMemory => return error.OutOfMemory,
            else => return imp.failWith("store error"),
        };
        if (r == .fault) {
            st.chain_fault = r.fault;
            return imp.failFmt("submit: the chain: {s}", .{r.fault});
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

    /// `on(name, class)` (the step model): the calling app registers a class of one of its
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
    /// eventsReadWith); 0.8.0: with the facts this step (and its in-VM callees, one list) stated so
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
        const hyd = Hyd{ .runner = st.rt.runner, .pending = pending, .own = st.types.items };
        const rows = viewRows(a, st.rt.store, hyd, program.eventsValueWith(a, st.rt.store, q, pending) catch |err| return if (err == error.OutOfMemory) error.OutOfMemory else imp.failFmt("facts: {s}", .{@errorName(err)})) catch |err| return switch (err) {
            error.OutOfMemory => error.OutOfMemory,
            error.TypeFault => imp.failFmt("facts: {s}", .{last_error}),
            error.BlockNotHeld => blk: {
                st.block_fault = true;
                break :blk imp.failFmt("facts: {s}", .{@errorName(err)});
            },
            else => imp.failFmt("facts: {s}", .{@errorName(err)}),
        };
        for (rows.array) |r| {
            if (Value.cidOf(r.get("id"))) |c| try st.handed.put(c, {});
            // A typed fact's ids are handed with it.
            if (r.get("ids")) |ids| if (ids == .array) for (ids.array) |x| if (Value.cidOf(x)) |c| try st.handed.put(c, {});
        }
        return cbor.encode(a, rows) catch |err| if (err == error.OutOfMemory) error.OutOfMemory else imp.failFmt("facts: {s}", .{@errorName(err)});
    }

    fn eventsAnswer(imp: *program.Imports, a: std.mem.Allocator, store: Store, hyd: ?Hyd, query: []const u8, pending: ?program.Pending) program.Err![]const u8 {
        const q = switch (program.eventsQueryOf(a, query) catch return error.OutOfMemory) {
            .ok => |x| x,
            .bad => |why| return imp.failWith(why),
        };
        const rows = program.eventsValueWith(a, store, q, pending) catch |err| return switch (err) {
            error.OutOfMemory => error.OutOfMemory,
            error.UnknownSource => imp.failFmt("facts: source {s}: no such source", .{q.source.?}),
            else => imp.failFmt("facts: {s}", .{@errorName(err)}),
        };
        // The chain area's rows (a source) are its own; the instance's own step facts by factView.
        const out = if (q.source != null) rows else viewRows(a, store, hyd, rows) catch |err| return switch (err) {
            error.OutOfMemory => error.OutOfMemory,
            error.TypeFault => imp.failFmt("facts: {s}", .{last_error}),
            else => imp.failFmt("facts: {s}", .{@errorName(err)}),
        };
        return cbor.encode(a, out) catch |err| if (err == error.OutOfMemory) error.OutOfMemory else imp.failFmt("facts: {s}", .{@errorName(err)});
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
        var ctx = callContext(a, st.rt.store, st.self, f.func, arg, st.origin, null, st.said.pending()) catch |err| return imp.failFmt("call: {s}", .{@errorName(err)});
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

    /// What `context()` answers as `self`: {handle, identity} (the instance's facts).
    fn selfValue(a: std.mem.Allocator, g: Self) !Value {
        var m = cbor.MapBuilder.init(a);
        try m.put("handle", cbor.string(g.handle));
        try m.put("identity", .{ .bytes = g.identity });
        return m.value();
    }

    /// The input a called program reads (`kind: "call"`): what it is asked, by whom, and the
    /// instance it runs in — its defaults and the route table as it stands (`routes`, the one a
    /// check read; else read here, in a step with its own statements first: `pending`). Its self
    /// `context()` answers; the time the clock gives.
    fn callContext(a: std.mem.Allocator, store: Store, g: Self, func: []const u8, arg: []const u8, caller: ?[]const u8, routes: ?[]const dispatch.Row, pending: ?program.Pending) !cbor.MapBuilder {
        var m = cbor.MapBuilder.init(a);
        try m.put("kind", cbor.string("call"));
        try m.put("fn", cbor.string(func));
        try m.put("arg", .{ .bytes = arg });
        if (caller) |c| try m.put("caller", .{ .bytes = c });
        try m.put("defaults", g.defaults);
        const rows = routes orelse try dispatch.current(a, store, pending);
        try m.put("routes", try dispatch.valueOf(a, rows));
        return m;
    }

    pub const CallResult = struct { ok: bool, result: []const u8 = "", err: []const u8 = "", fuel: u64 };

    /// How a call runs: a check's or an app's door's (`seed`: the arrival record's CID — the
    /// deterministic profile; `routes`: the route table the admitting call read, read once per
    /// check), or a read row's (`read`: the request record's CID). Every call is one of these.
    const CallMode = struct {
        seed: ?[]const u8 = null,
        /// An app's door (openDoor): run as a check (`seed`, `routes`), flagged `door`, with no
        /// `submit` (a door writes nothing).
        door: bool = false,
        routes: ?[]const dispatch.Row = null,
        read: ?[]const u8 = null,
    };

    const CallOut = struct {
        result: CallResult,
        /// Every fact row the call read from the chain area (a check's: door.relied, Q-D).
        relied: []const Read = &.{},
        /// A check's `submit`s that passed (the admitting step's `follow`), in order.
        follows: []const Follow = &.{},
        /// A check's `submit` that faulted (the host's fault, M-17): its text.
        chain_fault: ?[]const u8 = null,
    };

    /// A check's call, in the deterministic profile, or a read row's. Its random is the one rule
    /// (syscalls.Entropy.seeded), seeded by what it runs on and never by a head: the request
    /// record's CID and what runs (program, fn).
    fn callIn(rt: *Runtime, a: std.mem.Allocator, store: Store, self: ?Self, prog: []const u8, func: []const u8, arg: []const u8, caller: ?[]const u8, now: i64, mode: CallMode) !CallOut {
        const g = self orelse return .{ .result = .{ .ok = false, .err = "call: no first step", .fuel = 0 } };
        var cs = CallState{ .rt = rt, .store = store, .a = a, .meter = undefined, .random = undefined, .self = g, .progs = .init(a), .check = mode.seed != null and !mode.door };
        var meter = engine.Meter.init(callFuelLimit(g.defaults));
        cs.meter = &meter;
        // Design 2b-2: a check's (and a read row's) random is seeded by its request (the arrival
        // record's CID) and what runs, never by the newest step — the admitting step may land after
        // steps the check did not see, and the check does not run again for that.
        const rc = mode.seed orelse mode.read.?;
        cs.random = syscalls.Entropy.seeded(rc, try std.mem.concat(a, u8, &.{ prog, func }));
        cs.clock.drive(@as(i128, now) * 1_000_000);
        cs.clock.meter = &meter;
        var ctx = try callContext(a, store, g, func, arg, caller, mode.routes, null);
        if (mode.door) {
            try ctx.put("door", .{ .bool = true });
        } else if (mode.seed != null) {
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
        /// Every fact row it read from the chain area (`facts` with source `chain`), in order.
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
        .stateTyped = cStateTyped,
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
        .context = cContext,
        .request = cRequest,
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
    /// `context()` in a check or a read (and their in-VM calls): no step, no thread — {self}.
    fn cContext(imp: *program.Imports) program.Err![]const u8 {
        const cs = callOf(imp);
        var m = cbor.MapBuilder.init(cs.a);
        try m.put("self", try selfValue(cs.a, cs.self));
        return cbor.encode(cs.a, m.value()) catch error.OutOfMemory;
    }
    fn cLaunch(imp: *program.Imports, _: []const u8, _: []const u8) program.Err![]const u8 {
        return readOnly(imp, "launch");
    }
    /// A request to a route is made by a step: its thread is opened when the step ends.
    fn cRequest(imp: *program.Imports, _: []const u8) program.Err![]const u8 {
        return readOnly(imp, "request");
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
    fn cStateTyped(imp: *program.Imports, _: []const u8, _: []const u8, _: []const u8) program.Err![]const u8 {
        return imp.failWith("stateTyped: a kernel call states nothing (state from a step)");
    }
    /// A kernel call states nothing: a service request is made by a step.
    fn cSrv(imp: *program.Imports, _: []const u8, _: []const u8, _: []const u8) program.Err!void {
        return imp.failWith("srv: not in a check or a read (a service request is made by a step)");
    }
    /// The `submit` import in a call (plan-ka-chain 8). In a check (and its in-VM callees): as a
    /// step's (hSubmit), its half riding the admitting step's write; a BEEF's pass is followed by that
    /// step under the submitting app (its `follow`: followStatement, the request's body typed with the
    /// row's type — a row naming no type: runCheck's 500 ERR_CHECK); a fault is the admitting call's
    /// 500 ERR_CHECK whatever the check answers (runCheck). In a read row or a plain call: the rule of
    /// every writing import in a call (M-16) — it writes nothing, so a submit has no write to ride.
    fn cSubmit(imp: *program.Imports, input: []const u8) program.Err![]const u8 {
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
        const r = cs.rt.chainOne(a, input) catch |err| switch (err) {
            error.OutOfMemory => return error.OutOfMemory,
            else => return imp.failWith("store error"),
        };
        // What the chain would record rides the admitting step's write: a step's request that its
        // checks then turn away is written, so admitThread drops this half (chain_called).
        cs.rt.chain_called = true;
        switch (r) {
            .fault => |t| {
                cs.chain_fault = t;
                return imp.failFmt("submit: the chain: {s}", .{t});
            },
            .refused => {},
            .pass => |x| if (x.beef) |t| try cs.follows.append(a, .{ .app = app, .txid = t }),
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
        const src = q.source orelse return eventsAnswer(imp, cs.a, cs.store, .{ .runner = cs.rt.runner }, query, null);
        // The chain area's facts (the only source): each row read is one the call stood on
        // (door.relied, Q-D).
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

/// A call's answer as the host reads it (wasm.zig skein_enter): {commit: {thread, batch?}} (batch:
/// the one step built, {thread, facts, ended, client?, kernel}; none: the thread followed, nothing
/// built) | {response: {status, type, headers, body}}. An invalid arrival: null (the call fails).
pub fn enterOutValue(a: std.mem.Allocator, out: Runtime.EnterOut) !?Value {
    var m = cbor.MapBuilder.init(a);
    switch (out) {
        .invalid => return null,
        .commit => |c| {
            var x = cbor.MapBuilder.init(a);
            try x.put("thread", cbor.cidv(c.thread));
            if (c.step) |st| try x.put("batch", st);
            try m.put("commit", x.value());
        },
        .response => |r| try m.put("response", try r.value(a)),
    }
    return m.value();
}

//! The fixture app `inside` (a step's request): a row of the BEEF type (`type`: the SDK's
//! bin/beef.wasm) naming the chain app's check `chain.beef`, whose handler hands the BEEF on to a
//! route of the same instance, one transaction per step, with the SDK's `s.request`. Built by `zig
//! build bin` into bin/inside.wasm, the BEEF type module into bin/beef.wasm (committed); gohost's
//! TestOverlaySubmitFromAStep installs it beside the chain and overlay apps.
//!
//!   take  the handler (class; methods start, next). `start`: its request's body the BEEF object,
//!         `ids[0]` its pointer record. The route: `?to=<path>` (default /overlay/submit); its own
//!         `x-topics` header passed on; the transactions: `?txids=<hex,…>` (display order), else
//!         every one the BEEF carries with its bytes, in wire order. For each, one step: the request
//!         POST <route> whose body is the Subject envelope over ids[0] about it
//!         (chain.record.Object.subjectEnvelope), then a wait on its thread. A step after the first
//!         is handed no ids: it reads them again from `chain/tx/<the BEEF's subject>` (stated by
//!         chain.beef when this row admitted it). Answers 200 dag-cbor {outcomes: [<each outcome as
//!         it came: {value: <the done value>} | {failed: {kind, message}}>]}.
const std = @import("std");
const cbor = @import("cbor");
const sk = @import("sk");
const chain = @import("chain");
const Value = cbor.Value;

pub fn main() u8 {
    return sk.program(.{
        .classes = .{ .take = sk.Class(Taking, .{ .start = start, .next = next }) },
        .functions = .{},
    });
}

const Taking = struct {
    to: []const u8 = "",
    topics: ?[]const u8 = null,
    /// The BEEF's own subject (display hex): `chain/tx/<it>` holds the BEEF for the later steps.
    subject: []const u8 = "",
    /// The transactions to hand on, internal order.
    txids: []const [32]u8 = &.{},
    done: u32 = 0,
    outcomes: []const Value = &.{},
};

/// `name`'s value in the query `q` (`?a=b&c=d`, as the request holds it), or null.
fn param(q: []const u8, name: []const u8) ?[]const u8 {
    var it = std.mem.splitScalar(u8, if (std.mem.startsWith(u8, q, "?")) q[1..] else q, '&');
    while (it.next()) |kv| {
        const eq = std.mem.indexOfScalar(u8, kv, '=') orelse continue;
        if (std.mem.eql(u8, kv[0..eq], name)) return kv[eq + 1 ..];
    }
    return null;
}

fn hexId(a: std.mem.Allocator, t: [32]u8) ![]const u8 {
    var d = t;
    std.mem.reverse(u8, &d);
    return a.dupe(u8, &std.fmt.bytesToHex(d, .lower));
}

fn objectOf(a: std.mem.Allocator, v: Value) !chain.record.Object {
    return chain.record.Object.decode(a, try cbor.encode(a, v));
}

fn start(f: *Taking, arr: sk.ArrivalOf(Value), s: *sk.Step) anyerror!sk.Next {
    const req = arr.kind.request;
    const a = s.a;
    const o = try objectOf(a, req.body);
    const b = try o.parse(a);
    f.to = try a.dupe(u8, param(req.query, "to") orelse "/overlay/submit");
    for (req.headers) |h| if (std.ascii.eqlIgnoreCase(h.name, "x-topics")) {
        f.topics = try a.dupe(u8, h.value);
    };
    f.subject = try hexId(a, try o.txid(a));
    var ts = std.array_list.Managed([32]u8).init(a);
    if (param(req.query, "txids")) |list| {
        var it = std.mem.splitScalar(u8, list, ',');
        while (it.next()) |hex| {
            var t: [32]u8 = undefined;
            _ = try std.fmt.hexToBytes(&t, hex);
            std.mem.reverse(u8, &t);
            try ts.append(t);
        }
    } else for (b.entries) |e| if (e.raw != null) try ts.append(e.txid);
    f.txids = ts.items;
    return hand(f, s, o, req.ids[0].cid());
}

fn next(f: *Taking, arr: sk.Arrival, s: *sk.Step) anyerror!sk.Next {
    const a = s.a;
    const got = arr.kind.continuation.outcomes[0];
    const kept = try a.alloc(Value, f.outcomes.len + 1);
    @memcpy(kept[0..f.outcomes.len], f.outcomes);
    var m = cbor.MapBuilder.init(a);
    switch (got) {
        .value => |v| try m.put("value", v),
        .failed => |x| {
            var fm = cbor.MapBuilder.init(a);
            try fm.put("kind", cbor.string(x.kind));
            try fm.put("message", cbor.string(x.message));
            try m.put("failed", fm.value());
        },
    }
    kept[kept.len - 1] = m.value();
    f.outcomes = kept;
    f.done += 1;
    if (f.done == f.txids.len) {
        var body = cbor.MapBuilder.init(a);
        try body.put("outcomes", .{ .array = f.outcomes });
        var ans = cbor.MapBuilder.init(a);
        try ans.put("status", cbor.int(200));
        try ans.put("type", cbor.string("application/cbor"));
        try ans.put("body", .{ .bytes = try cbor.encode(a, body.value()) });
        return s.done(ans.value());
    }
    // The BEEF again, and its ids, from the fact chain.beef stated over it.
    var q = cbor.MapBuilder.init(a);
    try q.put("name", cbor.string(try std.mem.concat(a, u8, &.{ "chain/tx/", f.subject })));
    try q.put("latest", .{ .bool = true });
    const rows = (try s.facts(q.value())).array;
    if (rows.len == 0) return sk.report("inside.take: chain/tx of the BEEF's subject is not stated");
    const row = rows[rows.len - 1];
    const ids = (row.get("ids") orelse return sk.report("inside.take: the fact is not typed")).array;
    return hand(f, s, try objectOf(a, row.get("record").?), Value.cidOf(ids[0]).?);
}

/// The request about transaction `f.done`, over the pointer record `pointer`, and the wait on it.
fn hand(f: *Taking, s: *sk.Step, o: chain.record.Object, pointer: []const u8) !sk.Next {
    const a = s.a;
    if (f.txids.len == 0) return sk.report("inside.take: no transaction to hand on");
    const env = try chain.record.Object.subjectEnvelope(o, a, pointer, f.txids[f.done]);
    const body = try cbor.decode(a, try chain.cbor.encode(a, env));
    const hs: []const sk.Header = if (f.topics) |t| try a.dupe(sk.Header, &.{.{ .name = "x-topics", .value = t }}) else &.{};
    const t = try s.request(.{ .path = f.to, .headers = hs, .body = body });
    return s.wait(&.{t}, "next");
}

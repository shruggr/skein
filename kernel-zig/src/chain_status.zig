// The chain's status arrivals (kernel-app section 6; the chain stage, plan-ka-chain.md 2.4-2.6): what
// the kernel checks of a status the host delivers to an instance following a transaction, and the
// follow fact's content.
//
// THE FOLLOW FACT `kernel/chain/tx/<txid hex>` (log.zig chainTxFactName; stated by the step that
// carries the chain's half, scheduler.zig followStatement; restated by the one-step `kernel.chain`
// write of each status taken): {txid: <hex, display order>, version: <of the chain's
// `chain/tx/<txid>`>, status: <its word>, outputs?: {"<vout>": {state, version, by?: <hex>}},
// last?: <link to the status answer that made this version>}. The versions are the chain's own facts'
// versions (each fact's counter): a status is taken only when it is newer than what the fact holds.
//
// THE BODY the host delivers (the chain module's `status`, the SDK's module.statusOf):
// {txid: bytes(32) (internal order), version, record: <the chain's record>, tx: bytes, vout?,
// proof?: {bump: bytes (BRC-74), header: bytes(80)}, spender?: bytes}. The kernel checks every proof
// itself (verify): nothing in it is taken on the host's word but what no proof can say (rejected,
// pending, a reorg, the cascade, an output's spend rolled back: the chain's word, as `rejected` is).
const std = @import("std");
const cbor = @import("cbor");
const chainlib = @import("chain");
const bsvz = @import("bsvz");
const Value = cbor.Value;

/// A status body, read (`bodyOf`).
pub const Body = struct {
    /// Internal order.
    txid: [32]u8,
    version: u64,
    record: Value,
    tx: []const u8,
    vout: ?u32 = null,
    proof: ?Proof = null,
    spender: ?[]const u8 = null,
};

pub const Proof = struct { bump: []const u8, header: []const u8 };

/// The body's fields, or null: not a status body.
pub fn bodyOf(v: Value) ?Body {
    if (v != .map) return null;
    const t = Value.bytesOf(v.get("txid")) orelse return null;
    if (t.len != 32) return null;
    const ver = Value.intOf(v.get("version")) orelse return null;
    const rec = v.get("record") orelse return null;
    if (ver < 1 or rec != .map) return null;
    var b: Body = .{ .txid = t[0..32].*, .version = @intCast(ver), .record = rec, .tx = Value.bytesOf(v.get("tx")) orelse return null };
    if (v.get("vout")) |o| if (o != .null) {
        const n = Value.intOf(o) orelse return null;
        b.vout = std.math.cast(u32, n) orelse return null;
    };
    if (v.get("proof")) |p| if (p != .null) {
        b.proof = .{ .bump = Value.bytesOf(p.get("bump")) orelse return null, .header = Value.bytesOf(p.get("header")) orelse return null };
    };
    if (v.get("spender")) |s| if (s != .null) {
        b.spender = Value.bytesOf(s) orelse return null;
    };
    return b;
}

/// The txid hex (display order) of an internal-order txid.
pub fn hexOf(txid: [32]u8) [64]u8 {
    return chainlib.header.toHex(txid);
}

/// Why the body's proof does not hold, or null: it holds (2.6). `a`: scratch.
///   - the transaction's bytes are the followed transaction's;
///   - an output spent: the spender spends `<txid>.<vout>` and is the record's `spentBy`;
///   - mined: the BUMP covers the txid, its root is the header's merkle root, the header meets its own
///     target, and the BUMP's height is the record's;
///   - lost: the spender is the record's `by`, spends an outpoint the transaction spends, and its
///     proof holds as for mined (the record names no height);
///   - any other word: no proof (the chain's word).
pub fn verify(a: std.mem.Allocator, b: Body) !?[]const u8 {
    if (!std.mem.eql(u8, &chainlib.beef.txidOf(b.tx), &b.txid)) return "the transaction's bytes are not the followed transaction";
    if (b.vout) |o| {
        if (!std.mem.eql(u8, Value.str(b.record.get("state")) orelse "", "spent")) return null;
        const sp = b.spender orelse return "a spent output with no spender";
        const by = linkTxid(b.record.get("spentBy")) orelse return "a spent output's record names no spender";
        if (!std.mem.eql(u8, &chainlib.beef.txidOf(sp), &by)) return "the spender is not the one the record names";
        if (!try spends(a, sp, b.txid, o)) return "the spender does not spend the output";
        return null;
    }
    const word = Value.str(b.record.get("status")) orelse return "a status record with no word";
    if (std.mem.eql(u8, word, "mined")) {
        const p = b.proof orelse return "mined with no proof";
        const h = Value.intOf(b.record.get("height")) orelse return "mined with no height";
        return proofProblem(a, p, b.txid, h);
    }
    if (std.mem.eql(u8, word, "lost")) {
        const sp = b.spender orelse return "lost with no spender";
        const by = linkTxid(b.record.get("by")) orelse return "lost: the record names no spender";
        if (!std.mem.eql(u8, &chainlib.beef.txidOf(sp), &by)) return "the spender is not the one the record names";
        const tx = bsvz.transaction.Transaction.parse(a, b.tx) catch return "the transaction does not parse";
        const st = bsvz.transaction.Transaction.parse(a, sp) catch return "the spender does not parse";
        const shared = for (st.inputs) |si| {
            if (for (tx.inputs) |ti| {
                if (std.mem.eql(u8, &si.previous_outpoint.txid.bytes, &ti.previous_outpoint.txid.bytes) and si.previous_outpoint.index == ti.previous_outpoint.index) break true;
            } else false) break true;
        } else false;
        if (!shared) return "the spender spends no outpoint the transaction spends";
        const p = b.proof orelse return "lost with no proof of the spender";
        return proofProblem(a, p, by, null);
    }
    return null;
}

/// Why a BUMP and its header do not prove `txid`, or null.
fn proofProblem(a: std.mem.Allocator, p: Proof, txid: [32]u8, height: ?i128) !?[]const u8 {
    const mp = bsvz.spv.MerklePath.parse(a, p.bump) catch |err| switch (err) {
        error.OutOfMemory => return error.OutOfMemory,
        else => return "the BUMP does not parse",
    };
    const root = chainlib.beef.rootFor(a, mp, txid) orelse return "the BUMP does not cover the transaction";
    if (p.header.len != chainlib.header.size) return "the header is not 80 bytes";
    const raw: *const [chainlib.header.size]u8 = p.header[0..chainlib.header.size];
    const h = chainlib.header.Header.parse(raw) catch return "the header does not parse";
    if (!std.mem.eql(u8, &root, &h.merkle_root)) return "the BUMP's root is not the header's merkle root";
    if (!chainlib.header.powOk(raw)) return "the header does not meet its own target";
    if (height) |x| if (x != mp.block_height) return "the BUMP's height is not the record's";
    return null;
}

/// Whether the transaction `raw` spends `txid`.`vout`.
fn spends(a: std.mem.Allocator, raw: []const u8, txid: [32]u8, vout: u32) !bool {
    const t = bsvz.transaction.Transaction.parse(a, raw) catch return false;
    for (t.inputs) |i| if (std.mem.eql(u8, &i.previous_outpoint.txid.bytes, &txid) and i.previous_outpoint.index == vout) return true;
    return false;
}

/// The txid a `bitcoin-tx` link names (internal order), or null.
fn linkTxid(v: ?Value) ?[32]u8 {
    const c = Value.cidOf(v) orelse return null;
    return chainlib.store.bitcoinHash(c);
}

/// What the follow fact holds of the part a body speaks of: the version it took (0: none).
pub fn heldVersion(content: Value, vout: ?u32) u64 {
    if (vout) |o| {
        const os = content.get("outputs") orelse return 0;
        var buf: [10]u8 = undefined;
        const k = std.fmt.bufPrint(&buf, "{d}", .{o}) catch return 0;
        const x = os.get(k) orelse return 0;
        return @intCast(@max(Value.intOf(x.get("version")) orelse 0, 0));
    }
    return @intCast(@max(Value.intOf(content.get("version")) orelse 0, 0));
}

/// The follow fact's next content: `content` with the body's part restated, `last` the answer's link.
pub fn next(a: std.mem.Allocator, content: Value, b: Body, last: []const u8) !Value {
    var m = cbor.MapBuilder.init(a);
    const hex = hexOf(b.txid);
    try m.put("txid", cbor.string(try a.dupe(u8, &hex)));
    if (b.vout == null) {
        try m.put("version", cbor.int(b.version));
        try m.put("status", b.record.get("status") orelse .null);
    } else {
        try m.put("version", content.get("version") orelse .null);
        try m.put("status", content.get("status") orelse .null);
    }
    var outs = cbor.MapBuilder.init(a);
    if (content.get("outputs")) |os| if (os == .map) for (os.map) |e| {
        if (b.vout) |o| {
            var buf: [10]u8 = undefined;
            if (std.mem.eql(u8, e.key, try std.fmt.bufPrint(&buf, "{d}", .{o}))) continue;
        }
        try outs.put(e.key, e.value);
    };
    if (b.vout) |o| {
        var x = cbor.MapBuilder.init(a);
        try x.put("state", b.record.get("state") orelse .null);
        try x.put("version", cbor.int(b.version));
        if (linkTxid(b.record.get("spentBy"))) |by| {
            const h = hexOf(by);
            try x.put("by", cbor.string(try a.dupe(u8, &h)));
        }
        try outs.put(try std.fmt.allocPrint(a, "{d}", .{o}), x.value());
    }
    if (outs.list.items.len > 0) try m.put("outputs", outs.value());
    try m.put("last", cbor.cidv(last));
    return m.value();
}

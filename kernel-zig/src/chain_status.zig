// The chain's status arrivals (kernel-app section 6; the chain stage, plan-ka-chain.md 2.4-2.6): what
// the kernel checks of a status the host delivers to an instance following a transaction, and the
// follow fact's content.
//
// THE FOLLOW FACT `kernel/chain/tx/<txid hex>` (log.zig chainTxFactName; stated by the step that
// carries the chain's half, scheduler.zig followStatement; restated by the one-step `kernel.chain`
// write of each status taken): {txid: <hex, display order>, version: <of the chain's
// `chain/tx/<txid>`>, status: <its word>, outputs?: {"<vout>": {state, version, by?: <hex>}},
// last?: <link to the chain's status record that made this version>}. The versions are the chain's
// own facts' versions (each fact's counter): a status is taken only when it is newer than what the
// fact holds.
//
// WHAT IS KEPT of a status taken (plan-ka-beef-boundary S3; `blocksOf`): never the answer. Each block
// once by its CID, the chain area's own CIDs: the transaction (`bitcoin-tx`, its txid), the chain's
// status record (what `last` links: for mined `{status, height, header: <the header record>, proof:
// <the proof record>}`), and what that record links — the proof record `chain/proof/<root>/<txid>`
// {offset, depth, root: <the root node>}, the nodes the BUMP reveals, the header record
// `chain/header/<height>` {height, hash, header: <the header's bitcoin-block>, root} and the header's
// 80 bytes — and the spender a record names (`by`, `spentBy`) with, for lost, its proof record and
// nodes. Nothing that nothing links is kept (a lost record names no header: the spender's header is
// verified, not kept).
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
///     target, and the BUMP's height is the record's; the record's `proof` is the proof record of
///     that BUMP and its `header` the header record of that header (M3: no link is kept to anything
///     not verified in this arrival);
///   - lost: the spender is the record's `by`, spends an outpoint the transaction spends, and its
///     proof holds as for mined (the record names no height), the record's `proof` that proof's
///     record;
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
        if (try proofProblem(a, p, b.txid, h)) |why| return why;
        const pr = (try proofRecord(a, p.bump, b.txid)) orelse return "the BUMP does not reveal its tree";
        if (!linkIs(b.record.get("proof"), pr.record.cid)) return "the record's proof is not the proof verified";
        if (!linkIs(b.record.get("header"), (try headerRecord(a, @intCast(h), p.header)).cid)) return "the record's header is not the header verified";
        return null;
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
        if (try proofProblem(a, p, by, null)) |why| return why;
        const pr = (try proofRecord(a, p.bump, by)) orelse return "the BUMP does not reveal its tree";
        if (!linkIs(b.record.get("proof"), pr.record.cid)) return "the record's proof is not the proof verified";
        return null;
    }
    return null;
}

/// Whether `v` is a link to `cid`.
fn linkIs(v: ?Value, cid: []const u8) bool {
    return std.mem.eql(u8, Value.cidOf(v) orelse return false, cid);
}

/// A block the kernel keeps of a status (blocksOf): its CID and its bytes.
pub const Block = struct { cid: []const u8, bytes: []const u8 };

/// A BUMP taken apart for `txid`: the proof record the chain keeps for it — `chain/proof/<root>/<txid>`
/// {offset, depth, root}, `facts.record` over the chain's own fields (module.proofFields), so byte for
/// byte the chain area's — and the nodes the BUMP reveals (each a `bitcoin-tx` block of 64 bytes, its
/// CID its hash). Null: the BUMP does not parse, reveal, or give `txid` a leaf.
const Taken = struct { record: Block, nodes: []const chainlib.merkle.Node };

fn proofRecord(a: std.mem.Allocator, bump: []const u8, txid: [32]u8) !?Taken {
    const mp = bsvz.spv.MerklePath.parse(a, bump) catch |err| switch (err) {
        error.OutOfMemory => return error.OutOfMemory,
        else => return null,
    };
    const rev = chainlib.merkle.reveal(a, mp) catch |err| switch (err) {
        error.OutOfMemory => return error.OutOfMemory,
        else => return null,
    };
    const pos = chainlib.merkle.positionIn(mp, txid) orelse return null;
    const fields = try chainlib.module.proofFields(a, pos.offset, pos.depth, rev.root);
    return .{ .record = try factBlock(a, try chainlib.facts.proofName(a, rev.root, txid), fields), .nodes = rev.nodes };
}

/// The header record the chain keeps for the 80-byte `raw` at `height`: `chain/header/<height>`
/// {height, hash, header, root} (module.headerFields).
fn headerRecord(a: std.mem.Allocator, height: u32, raw: []const u8) !Block {
    const r: *const [chainlib.header.size]u8 = raw[0..chainlib.header.size];
    const h = try chainlib.header.Header.parse(r);
    return factBlock(a, try chainlib.facts.headerName(a, height), try chainlib.module.headerFields(a, height, chainlib.header.hash(r), h.merkle_root));
}

/// A chain fact's record as the chain encodes it (facts.record, canonical dag-cbor): CID and bytes.
fn factBlock(a: std.mem.Allocator, name: []const u8, fields: []const chainlib.cbor.Entry) !Block {
    const bytes = try chainlib.cbor.encode(a, try chainlib.facts.record(a, name, fields));
    return .{ .cid = try a.dupe(u8, &chainlib.cbor.cidOf(bytes)), .bytes = bytes };
}

fn txBlock(a: std.mem.Allocator, raw: []const u8) !Block {
    return .{ .cid = try a.dupe(u8, &chainlib.store.hashCid(.tx, chainlib.beef.txidOf(raw))), .bytes = raw };
}

/// What the kernel keeps of a status it verified (the header comment), but the chain's status record
/// itself (the step puts it: `last`): the transaction; the spender; for mined, the proof record, the
/// nodes, the header record and the header; for lost, the spender's proof record and nodes. Each a
/// block by its CID; the step puts the ones the store does not hold.
pub fn blocksOf(a: std.mem.Allocator, b: Body) ![]const Block {
    var out: std.ArrayList(Block) = .empty;
    try out.append(a, try txBlock(a, b.tx));
    if (b.spender) |sp| try out.append(a, try txBlock(a, sp));
    if (b.vout != null) return out.items;
    const word = Value.str(b.record.get("status")) orelse return out.items;
    const mined = std.mem.eql(u8, word, "mined");
    if (!mined and !std.mem.eql(u8, word, "lost")) return out.items;
    const p = b.proof orelse return error.BadEntry;
    const proved = if (mined) b.txid else chainlib.beef.txidOf(b.spender orelse return error.BadEntry);
    const pr = (try proofRecord(a, p.bump, proved)) orelse return error.BadEntry;
    try out.append(a, pr.record);
    for (pr.nodes) |n| try out.append(a, .{ .cid = try a.dupe(u8, &chainlib.merkle.nodeCid(n.hash)), .bytes = try a.dupe(u8, &n.bytes) });
    if (mined) {
        const h = std.math.cast(u32, Value.intOf(b.record.get("height")) orelse return error.BadEntry) orelse return error.BadEntry;
        try out.append(a, try headerRecord(a, h, p.header));
        const r: *const [chainlib.header.size]u8 = p.header[0..chainlib.header.size];
        try out.append(a, .{ .cid = try a.dupe(u8, &chainlib.store.hashCid(.block, chainlib.header.hash(r))), .bytes = p.header });
    }
    return out.items;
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

/// The follow fact's next content: `content` with the body's part restated, `last` the link to the
/// chain's status record (the block the step keeps; not the answer).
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

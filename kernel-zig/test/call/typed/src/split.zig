//! The type `split` (fixture app `typed`): a body of comma-separated parts. Map: each part its own
//! dag-cbor block (the part as text), the stored form {parts: [<link>]}; an empty body is refused 400
//! ERR_EMPTY. Hydrate: the parts joined with commas; the object {parts: [<text>]}; ids the parts' links.
const std = @import("std");
const cbor = @import("cbor");
const sk = @import("sk");
const types = @import("types");
const Value = cbor.Value;

pub fn main() u8 {
    return types.module(.{ .map = map, .hydrate = hydrate });
}

pub fn map(a: std.mem.Allocator, body: []const u8, _: []const sk.Header) !types.Mapped {
    if (body.len == 0) return .{ .refuse = .{ .status = 400, .code = "ERR_EMPTY", .description = "split: an empty body has no parts" } };
    var links: std.ArrayList(Value) = .empty;
    var blocks: std.ArrayList(types.Block) = .empty;
    var it = std.mem.splitScalar(u8, body, ',');
    while (it.next()) |p| {
        const blk = try cbor.block(a, cbor.string(p));
        try links.append(a, cbor.cidv(blk.cid));
        try blocks.append(a, .{ .cid = blk.cid, .bytes = blk.bytes });
    }
    var s = cbor.MapBuilder.init(a);
    try s.put("parts", .{ .array = links.items });
    return .{ .stored = .{ .stored = s.value(), .blocks = blocks.items } };
}

pub fn hydrate(a: std.mem.Allocator, stored: Value, blocks: []const types.Block) !types.Hydrated {
    return hydrateParts(a, stored, blocks, false);
}

/// The parts back (`drop_last`: the lossy type's, which gives back one part less).
pub fn hydrateParts(a: std.mem.Allocator, stored: Value, blocks: []const types.Block, drop_last: bool) !types.Hydrated {
    const parts = (stored.get("parts") orelse return sk.report("split: no parts")).array;
    const n = if (drop_last and parts.len > 1) parts.len - 1 else parts.len;
    var texts: std.ArrayList(Value) = .empty;
    var ids: std.ArrayList([]const u8) = .empty;
    var out: std.ArrayList(u8) = .empty;
    for (parts[0..n], 0..) |l, i| {
        const c = Value.cidOf(l) orelse return sk.report("split: a part is not a link");
        const t = (try cbor.decode(a, types.blockIn(blocks, c) orelse return sk.report("split: a part's block is not handed"))).string;
        if (i > 0) try out.append(a, ',');
        try out.appendSlice(a, t);
        try texts.append(a, cbor.string(t));
        try ids.append(a, c);
    }
    var o = cbor.MapBuilder.init(a);
    try o.put("parts", .{ .array = texts.items });
    return .{ .bytes = out.items, .object = o.value(), .ids = ids.items };
}

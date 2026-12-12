//! The type `lossy` (fixture app `typed`): split's map, and a hydrate that gives back one part less —
//! a stored form that does not give the body back (the kernel's round trip faults it).
const std = @import("std");
const cbor = @import("cbor");
const types = @import("types");
const split = @import("split.zig");

pub fn main() u8 {
    return types.module(.{ .map = split.map, .hydrate = hydrate });
}

fn hydrate(a: std.mem.Allocator, stored: cbor.Value, blocks: []const types.Block) !types.Hydrated {
    return split.hydrateParts(a, stored, blocks, true);
}

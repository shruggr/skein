// The kernel's own BRC-100 request frames (kernel-zig/src/signer.zig: bsvz's ProtoWallet over the
// host, each key operation one skein-sdk `brc100` frame), printed as hex for keys_test.go's
// TestKernelFrames. Regenerate, from the repo root (zig 0.16.0, mise.toml; SDK = the skein-sdk tree
// kernel-zig/build.zig.zon names, BSVZ = the bsvz package its build.zig.zon pins, as fetched into
// that tree's zig-pkg/):
//
//   zig build-exe --dep brc100 --dep bsvz -Mroot=gohost/keys/testdata/kernelframes.zig \
//     --dep bsvz -Mbrc100=$SDK/lib/brc100.zig -Mbsvz=$BSVZ/src/lib.zig \
//     -femit-bin=/tmp/kernelframes && /tmp/kernelframes <inst> <client>
//
// The test's values: inst 031b8e29200689205b534f6199b73b2dc35d45d9623f8b8b188ff17ab37196e630 (master 11…11,
// handle "ov"), client 02466d7fcae563e5cb09a0d1870bb580344804617879a14949cf22285f1bae3f27 (key 22…22).
//
// <inst>, <client>: the instance's and the client's identity keys (33 bytes, hex). It prints the
// createSignature frame bsvz's createSignature asks for (the client's request signature, to the
// instance: the sha256 digest of the data, flag 2) and the kernel's one frame for a brc104 request:
// getPublicKey for the client's key as derived for the instance (counterparty the client, forSelf
// false; door.zig brc104 verifies the signature itself with it, through bsvz's verifySignature).
// (WP-K7: no verifyHmac frame; item 98: no verifySignature frame.)
const std = @import("std");
const brc100 = @import("brc100");
const bsvz = @import("bsvz");

const DATA = "the request payload";

fn unhex(a: std.mem.Allocator, s: []const u8) ![]u8 {
    const out = try a.alloc(u8, s.len / 2);
    _ = try std.fmt.hexToBytes(out, s);
    return out;
}

fn line(name: []const u8, f: []const u8) void {
    std.debug.print("{s} {x}\n", .{ name, f });
}

pub fn main(init: std.process.Init) !void {
    const a = init.arena.allocator();
    const args = try init.minimal.args.toSlice(a);
    const inst = try unhex(a, args[1]);
    const client = try unhex(a, args[2]);
    const protocol: bsvz.primitives.key_deriver.Protocol = .{ .security_level = 2, .name = "auth message signature" };
    const ec = bsvz.primitives.ec;
    // the client's request signature over the request, to the instance (door.zig brc104)
    line("createSignature", try brc100.encode(a, brc100.signDigest(protocol, "n1 n2", .{ .type_ = .other, .public_key = try ec.PublicKey.fromSec1(inst) }, bsvz.crypto.hash.sha256(DATA).bytes)));
    // the kernel's question to the instance's wallet: the client's derived key (door.zig brc104)
    line("publicKey", try brc100.encode(a, brc100.derivePublicKey(protocol, "n1 n2", .{ .type_ = .other, .public_key = try ec.PublicKey.fromSec1(client) }, false)));
}

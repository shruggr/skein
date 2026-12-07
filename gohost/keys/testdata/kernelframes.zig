// The kernel's own BRC-100 request frames (kernel-zig/src/signer.zig), printed as hex for
// keys_test.go's TestKernelFrames. Regenerate, from the repo root (zig 0.16.0, mise.toml):
//
//   zig build-exe --dep signer -Mroot=gohost/keys/testdata/kernelframes.zig \
//     -Msigner=kernel-zig/src/signer.zig -femit-bin=/tmp/kernelframes && /tmp/kernelframes <inst> <client>
//
// The test's values: inst 031b8e29200689205b534f6199b73b2dc35d45d9623f8b8b188ff17ab37196e630 (master 11…11,
// handle "ov"), client 02466d7fcae563e5cb09a0d1870bb580344804617879a14949cf22285f1bae3f27 (key 22…22).
//
// <inst>, <client>: the instance's and the client's identity keys (33 bytes, hex). It prints the
// client's createSignature frame (the request's signature, to the instance) and the kernel's one
// frame for a brc104 request: getPublicKey for the client's key as derived for the instance
// (counterparty the client, forSelf false; door.zig brc104 checks the signature itself with it).
// (WP-K7: no verifyHmac frame; item 98: no verifySignature frame.)
const std = @import("std");
const signer = @import("signer");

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
    // the client's request signature over the request, to the instance (door.zig brc104)
    line("createSignature", try signer.createSignatureFrame(a, "auth message signature", "n1 n2", .{ .other = inst }, DATA));
    // the kernel's question to the instance's wallet: the client's derived key (door.zig brc104)
    line("publicKey", try signer.publicKeyFrame(a, "auth message signature", "n1 n2", .{ .other = client }, false));
}

// The kernel's own key questions to the instance's signer, answered at once (door.zig brc104, the
// BRC-103/104 module auth.zig): bsvz's ProtoWallet over the signer — its methods as bsvz writes
// them; each key operation one BRC-100 frame (skein-sdk brc100) asked of the host.
const std = @import("std");
const bsvz = @import("bsvz");
const brc100 = @import("brc100");
const ec = bsvz.primitives.ec;
const kd = bsvz.primitives.key_deriver;

/// The instance's signer: a BRC-100 request frame in, its result frame out.
pub const Signer = struct {
    ctx: *anyopaque,
    call: *const fn (ctx: *anyopaque, a: std.mem.Allocator, frame: []const u8) anyerror![]u8,
};

pub const HostKeyOps = struct {
    a: std.mem.Allocator,
    signer: Signer,
    /// The wallet's message when it answered an error.
    failure: *?[]const u8,

    fn ask(self: HostKeyOps, q: brc100.Request) ![]const u8 {
        const ans = try self.signer.call(self.signer.ctx, self.a, try brc100.encode(self.a, q));
        return switch (brc100.result(ans)) {
            .ok => |b| b,
            .failed => |m| {
                self.failure.* = m;
                return error.WalletError;
            },
        };
    }
    pub fn identityKey(self: HostKeyOps) !ec.PublicKey {
        return brc100.publicKeyOf(try self.ask(brc100.identity_key));
    }
    pub fn derivePublicKey(self: HostKeyOps, a: std.mem.Allocator, protocol: kd.Protocol, key_id: []const u8, cp: kd.Counterparty, for_self: bool) !ec.PublicKey {
        _ = a;
        return brc100.publicKeyOf(try self.ask(brc100.derivePublicKey(protocol, key_id, cp, for_self)));
    }
    pub fn signDigest(self: HostKeyOps, a: std.mem.Allocator, protocol: kd.Protocol, key_id: []const u8, cp: kd.Counterparty, digest: [32]u8) !brc100.DerSignature {
        _ = a;
        return brc100.signatureOf(try self.ask(brc100.signDigest(protocol, key_id, cp, digest)));
    }
};

pub const Wallet = brc100.ProtoWalletWith(HostKeyOps);


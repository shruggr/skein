// skein's signer (plan-ka-signer.md): the instance's wallet as the host answers it — one BRC-100
// request frame in, its result frame out — run by the host in a module of its own
// (signer_module.zig; gohost/signer, gohost/signerwasm). The key never enters the kernel: the host
// hands it to this module for one call.
//
// The wallet is bsvz's ProtoWallet over skein's own key operations (`KeyOps`): bsvz's methods and
// argument rules as they are (`ProtoWalletWith`), five key operations bsvz's `LocalKeyOps` itself,
// and ONE of skein's own: `encrypt` takes its number from the kernel that made the call (`Draw`: the
// signing step's random stream, KA §4) instead of drawing one. "The random source is kernel concern.
// The mixing is signer concern."
//
// THE RULE that makes encrypt's IV (fixed here, the same on every host):
//     IV = HMAC-SHA256(key = the derived symmetric key, its 32 bytes; data = draw(32) ‖ plaintext)
// so one number never covers two texts under one key (the text is in the IV), a rerun of the step
// (the same draw, the same text) gives the same bytes, and nobody without the key can test a guessed
// text against the IV. The output is the layout every reader takes — IV(32) ‖ ciphertext ‖ tag(16)
// (bsvz symmetric.zig, go-sdk and ts-sdk SymmetricKey) — so they decrypt it unchanged.
//
// A shared-name host (one key for all its instances) hands the public half of its node key as
// `peer`: an instance's peer-key lookup by handle answers it (gohost/keys peerLookup's rule).
const std = @import("std");
const bsvz = @import("bsvz");
const brc100 = @import("brc100");

const ec = bsvz.primitives.ec;
const kd = bsvz.primitives.key_deriver;
const aesgcm = bsvz.primitives.aesgcm;
const pw = bsvz.wallet.proto_wallet;
const HmacSha256 = std.crypto.auth.hmac.sha2.HmacSha256;

/// The number for encrypt: the next 32 bytes of the calling step's random stream (the host asks the
/// kernel that made the call). An error is the host's failure, not an answer.
pub const Draw = struct {
    ctx: *anyopaque,
    next: *const fn (ctx: *anyopaque, out: *[32]u8) anyerror!void,
};

/// skein's key operations under bsvz's ProtoWallet (proto_wallet.zig `ProtoWalletWith`).
pub const KeyOps = struct {
    local: pw.LocalKeyOps,
    /// Null: a caller with no kernel to draw from — encrypt cannot be done (error.NoDraw).
    draw: ?Draw = null,

    pub fn identityKey(self: KeyOps) !ec.PublicKey {
        return self.local.identityKey();
    }
    pub fn derivePublicKey(self: KeyOps, a: std.mem.Allocator, protocol: kd.Protocol, key_id: []const u8, cp: kd.Counterparty, for_self: bool) !ec.PublicKey {
        return self.local.derivePublicKey(a, protocol, key_id, cp, for_self);
    }
    pub fn signDigest(self: KeyOps, a: std.mem.Allocator, protocol: kd.Protocol, key_id: []const u8, cp: kd.Counterparty, digest: [32]u8) !brc100.DerSignature {
        return self.local.signDigest(a, protocol, key_id, cp, digest);
    }
    pub fn decrypt(self: KeyOps, a: std.mem.Allocator, protocol: kd.Protocol, key_id: []const u8, cp: kd.Counterparty, ciphertext: []const u8) ![]u8 {
        return self.local.decrypt(a, protocol, key_id, cp, ciphertext);
    }
    pub fn hmac(self: KeyOps, a: std.mem.Allocator, protocol: kd.Protocol, key_id: []const u8, cp: kd.Counterparty, data: []const u8) ![32]u8 {
        return self.local.hmac(a, protocol, key_id, cp, data);
    }

    /// AES-256-GCM under the derived symmetric key, its IV made by the rule from the kernel's draw:
    /// IV(32) ‖ ciphertext ‖ tag(16).
    pub fn encrypt(self: KeyOps, a: std.mem.Allocator, protocol: kd.Protocol, key_id: []const u8, cp: kd.Counterparty, plaintext: []const u8) ![]u8 {
        const d = self.draw orelse return error.NoDraw;
        const key = (try self.local.key_deriver.deriveSymmetricKey(a, protocol, key_id, cp)).toBytes();
        var number: [32]u8 = undefined;
        try d.next(d.ctx, &number);
        const iv = ivOf(key, number, plaintext);
        const enc = try aesgcm.aesGcmEncrypt(a, plaintext, &key, &iv, "");
        defer a.free(enc.ciphertext);
        const out = try a.alloc(u8, iv.len + enc.ciphertext.len + aesgcm.TagLen);
        @memcpy(out[0..iv.len], &iv);
        @memcpy(out[iv.len .. iv.len + enc.ciphertext.len], enc.ciphertext);
        @memcpy(out[iv.len + enc.ciphertext.len ..], &enc.tag);
        return out;
    }
};

/// THE RULE: IV = HMAC-SHA256(key, draw ‖ plaintext).
pub fn ivOf(key: [32]u8, draw: [32]u8, plaintext: []const u8) [32]u8 {
    var h = HmacSha256.init(&key);
    h.update(&draw);
    h.update(plaintext);
    var iv: [32]u8 = undefined;
    h.final(&iv);
    return iv;
}

pub const Wallet = pw.ProtoWalletWith(KeyOps);

/// The wallet over `root` (32 bytes), its draw `draw`.
pub fn walletOf(root: [32]u8, draw: ?Draw) !Wallet {
    return .{ .key_ops = .{ .local = .{ .key_deriver = kd.KeyDeriver.init(try ec.PrivateKey.fromBytes(root)) }, .draw = draw } };
}

/// The BRC-100 name of a call (the error text's).
fn nameOf(op: brc100.Op) []const u8 {
    return switch (op) {
        .get_public_key => "getPublicKey",
        .encrypt => "encrypt",
        .decrypt => "decrypt",
        .create_hmac => "createHmac",
        .verify_hmac => "verifyHmac",
        .create_signature => "createSignature",
        .verify_signature => "verifySignature",
    };
}

/// The frame's counterparty as the wallet takes it: absent → the method's default (null).
fn counterpartyOf(c: brc100.Counterparty) !?kd.Counterparty {
    return switch (c) {
        .none => null,
        .self => .{ .type_ = .self },
        .anyone => .{ .type_ = .anyone },
        .key => |k| .{ .type_ = .other, .public_key = try ec.PublicKey.fromSec1(&k) },
    };
}

/// gohost/keys peerLookup's rule: a getPublicKey for an instance's peer key by handle — not the
/// identity key, protocol [2, "skein instance"] (its name trimmed and lower case), key ID
/// `libp2p:…`, counterparty self or none.
fn peerLookup(q: brc100.Request) bool {
    if (q.identity or !std.mem.startsWith(u8, q.key_id, "libp2p:")) return false;
    if (q.level != 2) return false;
    if (!std.ascii.eqlIgnoreCase(std.mem.trim(u8, q.protocol, &std.ascii.whitespace), "skein instance")) return false;
    return q.counterparty == .none or q.counterparty == .self;
}

/// One call: the BRC-100 request `frame` answered by the wallet over `root` — its result frame:
/// 0 ‖ the result (verifyHmac and verifySignature: nothing after the 0, as both references answer a
/// valid one; an invalid one is an error frame), or an error frame (code 1, "<method>: <error name>"). `peer`: a shared-name
/// host's node key (public). Only running out of memory is an error.
pub fn answer(a: std.mem.Allocator, root: [32]u8, frame: []const u8, draw: ?Draw, peer: ?[33]u8) error{OutOfMemory}![]u8 {
    const q = brc100.decode(frame) catch |e| return failed(a, "frame", e);
    if (peer) |p| if (q.op == .get_public_key and peerLookup(q)) return brc100.okFrame(a, &p);
    const body = run(a, root, q, draw) catch |e| return failed(a, nameOf(q.op), e);
    return brc100.okFrame(a, body);
}

fn failed(a: std.mem.Allocator, what: []const u8, e: anyerror) error{OutOfMemory}![]u8 {
    if (e == error.OutOfMemory) return error.OutOfMemory;
    return brc100.errorFrame(a, 1, try std.fmt.allocPrint(a, "{s}: {s}", .{ what, @errorName(e) }));
}

/// The call's result bytes (a result frame's after the 0).
fn run(a: std.mem.Allocator, root: [32]u8, q: brc100.Request, draw: ?Draw) ![]const u8 {
    const w = try walletOf(root, draw);
    const protocol: kd.Protocol = .{ .security_level = q.level, .name = q.protocol };
    const cp = try counterpartyOf(q.counterparty);
    switch (q.op) {
        .get_public_key => {
            const k = if (q.identity)
                try w.getPublicKey(a, .{ .identity_key = true })
            else
                try w.getPublicKey(a, .{ .protocol = protocol, .key_id = q.key_id, .counterparty = cp, .for_self = q.for_self orelse false });
            return a.dupe(u8, &k.toCompressedSec1());
        },
        .encrypt => return w.encrypt(a, .{ .protocol = protocol, .key_id = q.key_id, .counterparty = cp, .plaintext = q.data orelse return error.InvalidArguments }),
        .decrypt => return w.decrypt(a, .{ .protocol = protocol, .key_id = q.key_id, .counterparty = cp, .ciphertext = q.data orelse return error.InvalidArguments }),
        .create_hmac => {
            const h = try w.createHmac(a, .{ .protocol = protocol, .key_id = q.key_id, .counterparty = cp, .data = q.data orelse return error.InvalidArguments });
            return a.dupe(u8, &h);
        },
        .verify_hmac => {
            const h = q.hmac orelse return error.InvalidArguments;
            try w.verifyHmac(a, .{ .protocol = protocol, .key_id = q.key_id, .counterparty = cp, .data = q.data orelse return error.InvalidArguments, .hmac = &h });
            return &.{}; // valid: no data (go-sdk SerializeVerifyHMACResult, ts-sdk WalletWireProcessor)
        },
        .create_signature => {
            const s = try w.createSignature(a, .{ .protocol = protocol, .key_id = q.key_id, .counterparty = cp, .data = q.data, .hash_to_directly_sign = q.hash });
            return a.dupe(u8, s.asSlice());
        },
        .verify_signature => {
            try w.verifySignature(a, .{ .protocol = protocol, .key_id = q.key_id, .counterparty = cp, .for_self = q.for_self orelse false, .data = q.data, .hash_to_directly_verify = q.hash, .signature = q.signature orelse return error.InvalidArguments });
            return &.{}; // valid: no data (go-sdk SerializeVerifySignatureResult, ts-sdk WalletWireProcessor)
        },
    }
}

// ---------------------------------------------------------------- tests

const testing = std.testing;
const PW = pw.ProtoWallet;

/// A draw that hands out a fixed number, counting the asks.
const FixedDraw = struct {
    n: [32]u8,
    asked: usize = 0,
    fn next(ctx: *anyopaque, out: *[32]u8) anyerror!void {
        const self: *FixedDraw = @ptrCast(@alignCast(ctx));
        self.asked += 1;
        out.* = self.n;
    }
    fn draw(self: *FixedDraw) Draw {
        return .{ .ctx = self, .next = next };
    }
};

fn hexArray(comptime n: usize, text: []const u8) ![n]u8 {
    var out: [n]u8 = undefined;
    if (text.len != 2 * n) return error.TestBadFixture;
    _ = try std.fmt.hexToBytes(&out, text);
    return out;
}

fn hexBytes(a: std.mem.Allocator, text: []const u8) ![]u8 {
    const out = try a.alloc(u8, text.len / 2);
    _ = try std.fmt.hexToBytes(out, text);
    return out;
}

/// A fixture's root key: "anyone" is 1 (BRC-43), else 32 bytes in hex.
fn rootOf(text: []const u8) ![32]u8 {
    if (std.mem.eql(u8, text, "anyone")) {
        var one: [32]u8 = @splat(0);
        one[31] = 1;
        return one;
    }
    return hexArray(32, text);
}

fn bytesOf(a: std.mem.Allocator, v: std.json.Value) ![]u8 {
    return switch (v) {
        .string => |s| a.dupe(u8, s),
        .array => |arr| blk: {
            const out = try a.alloc(u8, arr.items.len);
            for (arr.items, out) |x, *o| o.* = @intCast(x.integer);
            break :blk out;
        },
        else => error.TestBadFixture,
    };
}

/// The fixture's derivation as a frame's key parameters (counterparty "self", "anyone" or a key in
/// hex; absent: none).
fn requestOf(op: brc100.Op, args: std.json.ObjectMap) !brc100.Request {
    const p = args.get("protocolID").?.array.items;
    var q: brc100.Request = .{ .op = op, .level = @intCast(p[0].integer), .protocol = p[1].string, .key_id = args.get("keyID").?.string, .privileged = false, .seek_permission = false };
    if (args.get("counterparty")) |c| {
        const s = c.string;
        q.counterparty = if (std.mem.eql(u8, s, "self")) .self else if (std.mem.eql(u8, s, "anyone")) .anyone else .{ .key = try hexArray(33, s) };
    }
    return q;
}

const Corpus = struct {
    arena: std.heap.ArenaAllocator,
    vectors: []std.json.Value,

    fn load(comptime file: []const u8) !Corpus {
        var arena = std.heap.ArenaAllocator.init(testing.allocator);
        errdefer arena.deinit();
        const doc = try std.json.parseFromSliceLeaky(std.json.Value, arena.allocator(), @embedFile("bsvz_fixture_" ++ file), .{});
        return .{ .arena = arena, .vectors = doc.object.get("vectors").?.array.items };
    }
    fn deinit(c: *Corpus) void {
        c.arena.deinit();
    }
};

/// The answer to q over root, as a frame through `answer`: ok's bytes, or the error frame's text.
fn ask(a: std.mem.Allocator, root: [32]u8, q: brc100.Request, draw: ?Draw) !brc100.Result {
    return brc100.result(try answer(a, root, try brc100.encode(a, q), draw, null));
}

fn expectErrorAnswer(r: brc100.Result) !void {
    switch (r) {
        .ok => return error.TestExpectedAnError,
        .failed => {},
    }
}

test "signer: BRC-100 getPublicKey conformance vectors, through the frame" {
    var c = try Corpus.load("getpublickey.json");
    defer c.deinit();
    const a = c.arena.allocator();
    var n: usize = 0;
    for (c.vectors) |v| {
        const input = v.object.get("input").?.object;
        const args = input.get("args").?.object;
        const expected = v.object.get("expected").?.object;
        var q: brc100.Request = .{ .op = .get_public_key, .privileged = false, .seek_permission = false };
        if (args.get("identityKey")) |ik| if (ik == .bool and ik.bool) {
            q.identity = true;
        };
        if (!q.identity) {
            q = try requestOf(.get_public_key, args);
            q.for_self = if (args.get("forSelf")) |f| f.bool else false;
        }
        const r = try ask(a, try rootOf(input.get("root_key").?.string), q, null);
        if (expected.get("publicKey")) |want| {
            try testing.expectEqualSlices(u8, &try hexArray(33, want.string), r.ok);
            n += 1;
        } else try expectErrorAnswer(r);
    }
    try testing.expect(n > 0);
}

test "signer: BRC-100 createSignature conformance vectors: byte-equal signatures, through the frame" {
    var c = try Corpus.load("createsignature.json");
    defer c.deinit();
    const a = c.arena.allocator();
    var n: usize = 0;
    for (c.vectors) |v| {
        const input = v.object.get("input").?.object;
        const args = input.get("args").?.object;
        const expected = v.object.get("expected").?.object;
        var q = try requestOf(.create_signature, args);
        if (args.get("data")) |d| q.data = try bytesOf(a, d);
        if (args.get("hashToDirectlySign")) |h| q.hash = (try bytesOf(a, h))[0..32].*;
        const r = try ask(a, try rootOf(input.get("root_key").?.string), q, null);
        if (expected.get("signature")) |want| {
            try testing.expectEqualSlices(u8, try bytesOf(a, want), r.ok);
            n += 1;
        } else try expectErrorAnswer(r);
    }
    try testing.expect(n > 0);
}

test "signer: BRC-100 createHmac conformance vectors: byte-equal HMACs, through the frame" {
    var c = try Corpus.load("createhmac.json");
    defer c.deinit();
    const a = c.arena.allocator();
    var n: usize = 0;
    for (c.vectors) |v| {
        const input = v.object.get("input").?.object;
        const args = input.get("args").?.object;
        const expected = v.object.get("expected").?.object;
        var q = try requestOf(.create_hmac, args);
        q.data = try bytesOf(a, args.get("data").?);
        const r = try ask(a, try rootOf(input.get("root_key").?.string), q, null);
        if (expected.get("hmac")) |want| {
            try testing.expectEqualSlices(u8, try bytesOf(a, want), r.ok);
            n += 1;
        } else try expectErrorAnswer(r);
    }
    try testing.expect(n > 0);
}

test "signer: BRC-100 decrypt conformance vectors: byte-equal plaintexts, through the frame" {
    var c = try Corpus.load("decrypt.json");
    defer c.deinit();
    const a = c.arena.allocator();
    var n: usize = 0;
    for (c.vectors) |v| {
        const input = v.object.get("input").?.object;
        const args = input.get("args").?.object;
        const expected = v.object.get("expected").?.object;
        var q = try requestOf(.decrypt, args);
        q.data = try bytesOf(a, args.get("ciphertext").?);
        const r = try ask(a, try rootOf(input.get("root_key").?.string), q, null);
        if (expected.get("plaintext")) |want| {
            try testing.expectEqualSlices(u8, try bytesOf(a, want), r.ok);
            n += 1;
        } else try expectErrorAnswer(r);
    }
    try testing.expect(n > 0);
}

test "signer: BRC-100 verifyHmac and verifySignature conformance vectors, through the frame" {
    {
        var c = try Corpus.load("verifyhmac.json");
        defer c.deinit();
        const a = c.arena.allocator();
        for (c.vectors) |v| {
            const input = v.object.get("input").?.object;
            const args = input.get("args").?.object;
            const expected = v.object.get("expected").?.object;
            var q = try requestOf(.verify_hmac, args);
            q.data = try bytesOf(a, args.get("data").?);
            const h = try bytesOf(a, args.get("hmac").?);
            if (h.len != 32) continue; // a frame carries exactly 32 bytes
            q.hmac = h[0..32].*;
            const r = try ask(a, try rootOf(input.get("root_key").?.string), q, null);
            if (expected.get("valid")) |ok| if (ok == .bool and ok.bool) {
                try testing.expectEqualSlices(u8, &.{}, r.ok);
                continue;
            };
            try expectErrorAnswer(r);
        }
    }
    {
        var c = try Corpus.load("verifysignature.json");
        defer c.deinit();
        const a = c.arena.allocator();
        for (c.vectors) |v| {
            const input = v.object.get("input").?.object;
            const args = input.get("args").?.object;
            const expected = v.object.get("expected").?.object;
            var q = try requestOf(.verify_signature, args);
            if (args.get("data")) |d| q.data = try bytesOf(a, d);
            if (args.get("hashToDirectlyVerify")) |hh| {
                const hb = try bytesOf(a, hh);
                if (hb.len != 32) continue;
                q.hash = hb[0..32].*;
            }
            if (q.data != null and q.hash != null) continue; // a frame carries one of them
            if (q.data == null and q.hash == null) continue;
            q.for_self = if (args.get("forSelf")) |f| f.bool else false;
            q.signature = try bytesOf(a, args.get("signature").?);
            const r = try ask(a, try rootOf(input.get("root_key").?.string), q, null);
            if (expected.get("valid")) |ok| if (ok == .bool and ok.bool) {
                try testing.expectEqualSlices(u8, &.{}, r.ok);
                continue;
            };
            try expectErrorAnswer(r);
        }
    }
}

test "signer: BRC-100 encrypt conformance vectors: what the signer encrypts, bsvz's ProtoWallet decrypts" {
    var c = try Corpus.load("encrypt.json");
    defer c.deinit();
    const a = c.arena.allocator();
    var fd = FixedDraw{ .n = @splat(0x5a) };
    var n: usize = 0;
    for (c.vectors) |v| {
        const input = v.object.get("input").?.object;
        const args = input.get("args").?.object;
        const expected = v.object.get("expected").?.object;
        var q = try requestOf(.encrypt, args);
        q.data = try bytesOf(a, args.get("data").?);
        const root = try rootOf(input.get("root_key").?.string);
        const r = try ask(a, root, q, fd.draw());
        if (expected.get("ciphertext") == null) {
            try expectErrorAnswer(r);
            continue;
        }
        const ct = r.ok;
        const ref = if (std.mem.eql(u8, input.get("root_key").?.string, "anyone")) PW.anyone() else PW.init(try ec.PrivateKey.fromBytes(root));
        const back = try ref.decrypt(a, .{ .protocol = .{ .security_level = q.level, .name = q.protocol }, .key_id = q.key_id, .counterparty = try counterpartyOf(q.counterparty), .ciphertext = ct });
        try testing.expectEqualSlices(u8, q.data.?, back);
        n += 1;
    }
    try testing.expect(n > 0);
    try testing.expectEqual(n, fd.asked);
}

test "signer: encrypt's IV is the rule's; the same draw and text give the same bytes; two texts two IVs" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    const root: [32]u8 = @splat(0x11);
    const other = (try (try ec.PrivateKey.fromBytes(@splat(0x22))).publicKey()).toCompressedSec1();
    var fd = FixedDraw{ .n = @splat(0x07) };
    const q1: brc100.Request = .{ .op = .encrypt, .level = 2, .protocol = "certificate field encryption", .key_id = "name", .counterparty = .{ .key = other }, .privileged = false, .data = "one field key", .seek_permission = false };
    var q2 = q1;
    q2.data = "two field key";
    const c1 = (try ask(a, root, q1, fd.draw())).ok;
    const again = (try ask(a, root, q1, fd.draw())).ok;
    const c2 = (try ask(a, root, q2, fd.draw())).ok;
    try testing.expectEqualSlices(u8, c1, again);
    try testing.expect(!std.mem.eql(u8, c1[0..32], c2[0..32]));
    // The IV is HMAC-SHA256(the derived symmetric key, draw ‖ plaintext).
    const w = PW.init(try ec.PrivateKey.fromBytes(root));
    const key = (try w.key_ops.key_deriver.deriveSymmetricKey(a, .{ .security_level = 2, .name = "certificate field encryption" }, "name", .{ .type_ = .other, .public_key = try ec.PublicKey.fromSec1(&other) })).toBytes();
    try testing.expectEqualSlices(u8, &ivOf(key, fd.n, "one field key"), c1[0..32]);
    try testing.expectEqual(@as(usize, 32 + "one field key".len + 16), c1.len);
    // Another draw, the same text: another IV.
    var fe = FixedDraw{ .n = @splat(0x08) };
    const c3 = (try ask(a, root, q1, fe.draw())).ok;
    try testing.expect(!std.mem.eql(u8, c1[0..32], c3[0..32]));
    // The counterparty's wallet decrypts it (BRC-2): the same layout every reader takes.
    const them = PW.init(try ec.PrivateKey.fromBytes(@splat(0x22)));
    const me = (try w.getPublicKey(a, .{ .identity_key = true })).toCompressedSec1();
    try testing.expectEqualSlices(u8, "one field key", try them.decrypt(a, .{ .protocol = .{ .security_level = 2, .name = "certificate field encryption" }, .key_id = "name", .counterparty = .{ .type_ = .other, .public_key = try ec.PublicKey.fromSec1(&me) }, .ciphertext = c1 }));
}

test "signer: the committed encrypt vector (test/signer/encrypt.json) is what the signer answers" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    const text = try std.Io.Dir.cwd().readFileAlloc(std.testing.io, "test/signer/encrypt.json", a, .limited(1 << 20));
    const doc = try std.json.parseFromSliceLeaky(std.json.Value, a, text, .{});
    var n: usize = 0;
    for (doc.object.get("vectors").?.array.items) |v| {
        const o = v.object;
        var fd = FixedDraw{ .n = try hexArray(32, o.get("draw").?.string) };
        var q: brc100.Request = .{ .op = .encrypt, .level = @intCast(o.get("level").?.integer), .protocol = o.get("protocol").?.string, .key_id = o.get("keyID").?.string, .privileged = false, .seek_permission = false };
        const cp = o.get("counterparty").?.string;
        q.counterparty = if (std.mem.eql(u8, cp, "self")) .self else if (std.mem.eql(u8, cp, "anyone")) .anyone else .{ .key = try hexArray(33, cp) };
        q.data = try hexBytes(a, o.get("plaintext").?.string);
        const r = try ask(a, try hexArray(32, o.get("root").?.string), q, fd.draw());
        try testing.expectEqualSlices(u8, try hexBytes(a, o.get("ciphertext").?.string), r.ok);
        n += 1;
    }
    try testing.expect(n >= 3);
}

test "signer: encrypt with no draw is an error frame (C-3); every other call needs none" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    const root: [32]u8 = @splat(0x11);
    const p = "amm pool";
    try testing.expectEqualStrings("encrypt: NoDraw", (try ask(a, root, .{ .op = .encrypt, .level = 1, .protocol = p, .key_id = "k", .counterparty = .self, .data = "x" }, null)).failed);
    _ = (try ask(a, root, .{ .op = .decrypt, .level = 1, .protocol = p, .key_id = "k", .counterparty = .self, .data = &([_]u8{0} ** 48) }, null));
    try testing.expectEqual(@as(usize, 32), (try ask(a, root, .{ .op = .create_hmac, .level = 1, .protocol = p, .key_id = "k", .counterparty = .self, .data = "x" }, null)).ok.len);
    try testing.expectEqual(@as(usize, 33), (try ask(a, root, .{ .op = .get_public_key, .identity = true }, null)).ok.len);
    try testing.expect((try ask(a, root, .{ .op = .create_signature, .level = 1, .protocol = p, .key_id = "k", .counterparty = .anyone, .hash = @splat(9) }, null)).ok[0] == 0x30);
    // A frame that does not decode, a call that is no ProtoWallet call: error frames naming it.
    try testing.expectEqualStrings("frame: UnknownCall", brc100.result(try answer(a, root, &.{ 9, 0 }, null, null)).failed);
    try testing.expectEqualStrings("frame: BadFrame", brc100.result(try answer(a, root, &.{}, null, null)).failed);
    // A refusal of bsvz's argument rules is the method's.
    try testing.expectEqualStrings("createSignature: ProtocolIdTooShort", (try ask(a, root, .{ .op = .create_signature, .level = 1, .protocol = "abc", .key_id = "k", .counterparty = .anyone, .hash = @splat(9) }, null)).failed);
}

test "signer: a shared-name host's peer-key lookup answers the node key; anything else derives" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    const root: [32]u8 = @splat(0x11);
    const node = (try (try ec.PrivateKey.fromBytes(@splat(0x33))).publicKey()).toCompressedSec1();
    const lookup: brc100.Request = .{ .op = .get_public_key, .level = 2, .protocol = " Skein Instance ", .key_id = "libp2p:alice", .counterparty = .none, .for_self = false, .privileged = false, .seek_permission = false };
    const ans = struct {
        fn of(al: std.mem.Allocator, r: [32]u8, q: brc100.Request, peer: ?[33]u8) ![]const u8 {
            return brc100.result(try answer(al, r, try brc100.encode(al, q), null, peer)).ok;
        }
    };
    try testing.expectEqualSlices(u8, &node, try ans.of(a, root, lookup, node));
    var self_cp = lookup;
    self_cp.counterparty = .self;
    try testing.expectEqualSlices(u8, &node, try ans.of(a, root, self_cp, node));
    // No peer handed (a host with no key name): the derivation.
    const derived = try ans.of(a, root, lookup, null);
    try testing.expect(!std.mem.eql(u8, &node, derived));
    // Not the lookup: another key ID, protocol, level or counterparty → the derivation.
    var q = lookup;
    q.key_id = "libp2q:alice";
    try testing.expect(!std.mem.eql(u8, &node, try ans.of(a, root, q, node)));
    q = lookup;
    q.protocol = "skein instances";
    try testing.expect(!std.mem.eql(u8, &node, try ans.of(a, root, q, node)));
    q = lookup;
    q.level = 1;
    try testing.expect(!std.mem.eql(u8, &node, try ans.of(a, root, q, node)));
    q = lookup;
    q.counterparty = .anyone;
    try testing.expect(!std.mem.eql(u8, &node, try ans.of(a, root, q, node)));
    q = .{ .op = .get_public_key, .identity = true };
    try testing.expect(!std.mem.eql(u8, &node, try ans.of(a, root, q, node)));
}

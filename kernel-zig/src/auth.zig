// WP-Z1: BRC-103's handshake answer and BRC-104's request gathering and reply signing — the logic of
// skein's first library module (auth_module.zig is its wasm root: `zig build auth --release` →
// zig-out/auth/skein-auth.wasm). The framing is the kernel's own (authfetch.zig), the wallet frames
// the kernel's own (signer.zig): one source for both builds.
//
// One call: a dag-cbor frame {op, v} → {ok: <value>} | {error: <text>}. Three ops:
//   handshake  {body: bytes, random: bytes(48)}
//              → {answer: {status: 200, type: "application/json", body: bytes}, session: {nonce: text,
//                 peer: bytes(33), peer_nonce: text}} | {refused: {status, code, reason}}
//   request    {headers: {name: text}}
//              → {signature: <the record's brc104 map>, session: text, peer: bytes(33), nonce: text}
//                | {refused: {status, code, reason}}
//   reply      {request_id: text, status: int, headers: {name: text}, body: bytes, peer: bytes(33),
//               peer_nonce: text, random: bytes(32)}
//              → {headers: {x-bsv-auth-version, -identity-key, -nonce, -your-nonce, -request-id,
//                 -signature: text}}
// `refused` is the CLIENT's fault (its request is malformed); `error` is the host's (a frame it made
// wrong, or its wallet failed). Key work goes through the wallet frames (getPublicKey for the
// identity, createSignature); nothing is kept between calls: the host keeps the sessions and gives
// every random value. Nothing here verifies a client's signature: that is the kernel's (door.zig).
//
// The two nonce lengths are the clients' rules (both SDKs make and check them so):
//   SESSION_NONCE = 48 bytes: our session nonce, the handshake answer's initialNonce, which a request
//     names in x-bsv-auth-your-nonce. @bsv/sdk 2.8.6 refuses any other length
//     (dist/esm/src/auth/AuthMessageValidation.js:291 initialResponse.initialNonce, :313
//     general.yourNonce; ts-stack-main src/auth/AuthMessageValidation.ts:359, :389). Both SDKs make
//     theirs as 16 random bytes ‖ a 32-byte HMAC (go-sdk auth/utils/create_nonce.go:17, :44); ours is
//     48 random bytes from the host: no HMAC, the host's session table is the check.
//   MESSAGE_NONCE = 32 bytes: a reply's x-bsv-auth-nonce (AuthMessageValidation.js:312 general.nonce;
//     ts-stack-main AuthMessageValidation.ts:388; go-sdk auth/peer.go:275 RandomBase64(32)).
const std = @import("std");
const cbor = @import("cbor");
const authfetch = @import("authfetch.zig");
const signer = @import("signer.zig");
const door = @import("door.zig");
const bsvz = @import("bsvz");
const json = @import("json.zig");
const Value = cbor.Value;

/// The instance's wallet: a BRC-100 request frame in, its result frame out (door.zig's Signer).
pub const Wallet = door.Signer;

/// What a call answers: the `ok` value, or the host's error text.
pub const Out = union(enum) { ok: Value, err: []const u8 };

const MALFORMED = "ERR_AUTH_MALFORMED";
const UNSUPPORTED = "ERR_AUTH_UNSUPPORTED";
/// The longest client initialNonce taken (text): the key ID it enters stays short.
const MAX_CLIENT_NONCE = 512;
/// The session nonce's and a message nonce's lengths in bytes (see the head of this file).
pub const SESSION_NONCE = 48;
pub const MESSAGE_NONCE = 32;

fn fail(text: []const u8) Out {
    return .{ .err = text };
}

fn refused(a: std.mem.Allocator, status: i64, code: []const u8, reason: []const u8) !Out {
    var r = cbor.MapBuilder.init(a);
    try r.put("status", cbor.int(status));
    try r.put("code", cbor.string(code));
    try r.put("reason", cbor.string(reason));
    var m = cbor.MapBuilder.init(a);
    try m.put("refused", r.value());
    return .{ .ok = m.value() };
}

/// One call: the frame {op, v}.
pub fn call(a: std.mem.Allocator, w: Wallet, frame: []const u8) !Out {
    const f = cbor.decode(a, frame) catch return fail("frame: not dag-cbor");
    const op = Value.str(f.get("op")) orelse return fail("frame: no op");
    const v = f.get("v") orelse .null;
    if (v != .map) return fail(try std.fmt.allocPrint(a, "{s}: v is a map", .{op}));
    if (std.mem.eql(u8, op, "handshake")) return handshake(a, w, v);
    if (std.mem.eql(u8, op, "request")) return request(a, v);
    if (std.mem.eql(u8, op, "reply")) return reply(a, w, v);
    return fail(try std.fmt.allocPrint(a, "frame: no op {s} (handshake, request, reply)", .{op}));
}

// ---------------------------------------------------------------- the wallet

fn walletOf(a: std.mem.Allocator, w: Wallet, failure: *?[]const u8) signer.Wallet {
    return .{ .key_ops = .{ .a = a, .signer = w, .failure = failure } };
}

fn failureText(e: anyerror, failure: ?[]const u8) []const u8 {
    return failure orelse @errorName(e);
}

/// The instance's identity key (getPublicKey, identityKey true).
fn identity(a: std.mem.Allocator, w: Wallet, op: []const u8) !union(enum) { ok: []const u8, err: []const u8 } {
    var failure: ?[]const u8 = null;
    const k = walletOf(a, w, &failure).getPublicKey(a, .{ .identity_key = true }) catch |e| {
        if (e == error.OutOfMemory) return e;
        return .{ .err = try std.fmt.allocPrint(a, "{s}: the wallet's identity key: {s}", .{ op, failureText(e, failure) }) };
    };
    return .{ .ok = try a.dupe(u8, &k.toCompressedSec1()) };
}

/// createSignature under [2, "auth message signature"], counterparty the client.
fn sign(a: std.mem.Allocator, w: Wallet, op: []const u8, key_id: []const u8, client: []const u8, data: []const u8) !union(enum) { ok: []const u8, err: []const u8 } {
    var failure: ?[]const u8 = null;
    const ck = bsvz.primitives.ec.PublicKey.fromSec1(client) catch return .{ .err = try std.fmt.allocPrint(a, "{s}: the client's key is not a key", .{op}) };
    const s = walletOf(a, w, &failure).createSignature(a, .{ .protocol = .{ .security_level = 2, .name = authfetch.AUTH_PROTOCOL }, .key_id = key_id, .counterparty = .{ .type_ = .other, .public_key = ck }, .data = data }) catch |e| {
        if (e == error.OutOfMemory) return e;
        return .{ .err = try std.fmt.allocPrint(a, "{s}: the wallet's signature: {s}", .{ op, failureText(e, failure) }) };
    };
    return .{ .ok = try a.dupe(u8, s.asSlice()) };
}

fn b64(a: std.mem.Allocator, bytes: []const u8) ![]u8 {
    const e = std.base64.standard.Encoder;
    const out = try a.alloc(u8, e.calcSize(bytes.len));
    _ = e.encode(out, bytes);
    return out;
}

/// Canonical standard base64 (padded) → bytes, or null.
fn unb64(a: std.mem.Allocator, text: []const u8) ?[]u8 {
    const d = std.base64.standard.Decoder;
    const n = d.calcSizeForSlice(text) catch return null;
    const out = a.alloc(u8, n) catch return null;
    d.decode(out, text) catch return null;
    return out;
}

fn hexLower(a: std.mem.Allocator, bytes: []const u8) ![]u8 {
    return std.fmt.allocPrint(a, "{x}", .{bytes});
}

// ---------------------------------------------------------------- handshake (BRC-103 §6.1, BRC-104 §6.5)

fn handshake(a: std.mem.Allocator, w: Wallet, v: Value) !Out {
    const body = Value.bytesOf(v.get("body")) orelse return fail("handshake: v.body: want bytes (the POST body as received)");
    // Our session nonce: SESSION_NONCE (48) random bytes from the host (BRC-103 §6.2; @bsv/sdk
    // AuthMessageValidation.js:291 refuses any other length).
    const random = Value.bytesOf(v.get("random")) orelse return fail("handshake: v.random: want 48 bytes");
    if (random.len != SESSION_NONCE) return fail("handshake: v.random: want 48 bytes");
    const j = std.json.parseFromSliceLeaky(std.json.Value, a, body, .{}) catch return refused(a, 400, MALFORMED, "the handshake is a JSON AuthMessage (BRC-104 §6.5)");
    if (j != .object) return refused(a, 400, MALFORMED, "the handshake is a JSON AuthMessage (BRC-104 §6.5)");
    const o = j.object;
    const mtype = textOf(o, "messageType") orelse return refused(a, 400, MALFORMED, "the AuthMessage names no messageType");
    if (!std.mem.eql(u8, mtype, "initialRequest")) return refused(a, 400, UNSUPPORTED, "this host takes only an initialRequest here: no certificates are requested or sent");
    const version = textOf(o, "version") orelse "";
    if (!std.mem.eql(u8, version, authfetch.VERSION)) return refused(a, 400, MALFORMED, "version: this host speaks 0.1");
    const key_hex = textOf(o, "identityKey") orelse "";
    var client: [33]u8 = undefined;
    if (key_hex.len != 66) return refused(a, 400, MALFORMED, "identityKey: not an identity key (33 bytes, hex)");
    _ = std.fmt.hexToBytes(&client, key_hex) catch return refused(a, 400, MALFORMED, "identityKey: not an identity key (33 bytes, hex)");
    if (client[0] != 2 and client[0] != 3) return refused(a, 400, MALFORMED, "identityKey: not an identity key (33 bytes, hex)");
    const their = textOf(o, "initialNonce") orelse "";
    if (their.len == 0 or their.len > MAX_CLIENT_NONCE) return refused(a, 400, MALFORMED, "initialNonce: base64, at most 512 characters");
    const their_bytes = unb64(a, their) orelse return refused(a, 400, MALFORMED, "initialNonce: base64, at most 512 characters");
    if (their_bytes.len == 0) return refused(a, 400, MALFORMED, "initialNonce: base64, at most 512 characters");

    const ours = try b64(a, random);
    const id = switch (try identity(a, w, "handshake")) {
        .ok => |k| k,
        .err => |m| return fail(m),
    };
    // The response is signed over theirs ‖ ours, key ID "<theirs> <ours>" (@bsv/sdk Peer
    // processInitialRequest; go-sdk peer.go handleInitialRequest).
    const data = try std.mem.concat(a, u8, &.{ their_bytes, random });
    const key_id = try std.fmt.allocPrint(a, "{s} {s}", .{ their, ours });
    const sig = switch (try sign(a, w, "handshake", key_id, &client, data)) {
        .ok => |s| s,
        .err => |m| return fail(m),
    };

    var out = std.array_list.Managed(u8).init(a);
    try out.appendSlice("{\"version\":");
    try json.quote(&out, authfetch.VERSION);
    try out.appendSlice(",\"messageType\":\"initialResponse\",\"identityKey\":");
    try json.quote(&out, try hexLower(a, id));
    try out.appendSlice(",\"initialNonce\":");
    try json.quote(&out, ours);
    try out.appendSlice(",\"yourNonce\":");
    try json.quote(&out, their);
    try out.appendSlice(",\"requestedCertificates\":{\"certifiers\":[],\"types\":{}},\"signature\":[");
    for (sig, 0..) |b, i| {
        if (i > 0) try out.append(',');
        try out.print("{d}", .{b});
    }
    try out.appendSlice("]}");

    var ans = cbor.MapBuilder.init(a);
    try ans.put("status", cbor.int(200));
    try ans.put("type", cbor.string("application/json"));
    try ans.put("body", .{ .bytes = out.items });
    var sess = cbor.MapBuilder.init(a);
    try sess.put("nonce", cbor.string(ours));
    try sess.put("peer", .{ .bytes = try a.dupe(u8, &client) });
    try sess.put("peer_nonce", cbor.string(their));
    var m = cbor.MapBuilder.init(a);
    try m.put("answer", ans.value());
    try m.put("session", sess.value());
    return .{ .ok = m.value() };
}

fn textOf(o: std.json.ObjectMap, key: []const u8) ?[]const u8 {
    const x = o.get(key) orelse return null;
    return if (x == .string) x.string else null;
}

// ---------------------------------------------------------------- request (BRC-104 §6.2)

fn request(a: std.mem.Allocator, v: Value) !Out {
    const hv = v.get("headers") orelse return fail("request: v.headers: want a map of text");
    if (hv != .map) return fail("request: v.headers: want a map of text");
    switch (try authfetch.brc104Signature(a, try authfetch.headerList(a, hv))) {
        .bad => |why| return refused(a, 400, MALFORMED, why),
        .ok => |g| {
            var m = cbor.MapBuilder.init(a);
            try m.put("signature", g.signature);
            try m.put("session", cbor.string(g.your_nonce));
            try m.put("peer", .{ .bytes = g.identity });
            try m.put("nonce", cbor.string(g.nonce));
            return .{ .ok = m.value() };
        },
    }
}

// ---------------------------------------------------------------- reply (BRC-104 §6.9)

fn reply(a: std.mem.Allocator, w: Wallet, v: Value) !Out {
    const rid_text = Value.str(v.get("request_id")) orelse return fail("reply: v.request_id: want the request's x-bsv-auth-request-id (base64 of 32 bytes)");
    const rid = unb64(a, rid_text) orelse return fail("reply: v.request_id: want the request's x-bsv-auth-request-id (base64 of 32 bytes)");
    if (rid.len != 32) return fail("reply: v.request_id: want the request's x-bsv-auth-request-id (base64 of 32 bytes)");
    const status = Value.intOf(v.get("status")) orelse return fail("reply: v.status: want 100-599");
    if (status < 100 or status > 599) return fail("reply: v.status: want 100-599");
    const hv = v.get("headers") orelse return fail("reply: v.headers: want a map of text");
    if (hv != .map) return fail("reply: v.headers: want a map of text");
    const body = Value.bytesOf(v.get("body")) orelse return fail("reply: v.body: want bytes");
    const peer = Value.bytesOf(v.get("peer")) orelse return fail("reply: v.peer: want the client's key (33 bytes)");
    if (peer.len != 33 or (peer[0] != 2 and peer[0] != 3)) return fail("reply: v.peer: want the client's key (33 bytes)");
    const peer_nonce = Value.str(v.get("peer_nonce")) orelse return fail("reply: v.peer_nonce: want the client's initialNonce");
    if (peer_nonce.len == 0) return fail("reply: v.peer_nonce: want the client's initialNonce");
    // The reply's nonce: MESSAGE_NONCE (32) random bytes from the host (@bsv/sdk
    // AuthMessageValidation.js:312 general.nonce; go-sdk auth/peer.go:275).
    const random = Value.bytesOf(v.get("random")) orelse return fail("reply: v.random: want 32 bytes");
    if (random.len != MESSAGE_NONCE) return fail("reply: v.random: want 32 bytes");

    const payload = authfetch.responsePayload(a, rid, @intCast(status), try authfetch.headerList(a, hv), body) catch |e| switch (e) {
        error.DuplicateHeader => return fail("reply: two signed headers named alike once lower-cased"),
        else => return e,
    };
    const nonce = try b64(a, random);
    const id = switch (try identity(a, w, "reply")) {
        .ok => |k| k,
        .err => |m| return fail(m),
    };
    // Key ID "<our reply nonce> <the client's initialNonce>" (@bsv/sdk Peer toPeer; go-sdk
    // peer.go sendGeneralMessage); the client checks it with its own session nonce.
    const key_id = try std.fmt.allocPrint(a, "{s} {s}", .{ nonce, peer_nonce });
    const sig = switch (try sign(a, w, "reply", key_id, peer, payload)) {
        .ok => |s| s,
        .err => |m| return fail(m),
    };
    var hs = cbor.MapBuilder.init(a);
    try hs.put("x-bsv-auth-version", cbor.string(authfetch.VERSION));
    try hs.put("x-bsv-auth-identity-key", cbor.string(try hexLower(a, id)));
    try hs.put("x-bsv-auth-nonce", cbor.string(nonce));
    try hs.put("x-bsv-auth-your-nonce", cbor.string(peer_nonce));
    try hs.put("x-bsv-auth-request-id", cbor.string(rid_text));
    try hs.put("x-bsv-auth-signature", cbor.string(try hexLower(a, sig)));
    var m = cbor.MapBuilder.init(a);
    try m.put("headers", hs.value());
    return .{ .ok = m.value() };
}

// ---------------------------------------------------------------- tests

const testing = std.testing;

/// A test wallet: getPublicKey answers KEY for the identity and `derived` for a derived key,
/// createSignature answers SIG; every frame kept. verifySignature is no call anyone here makes.
const TestWallet = struct {
    frames: std.array_list.Managed([]const u8),
    fail_sig: bool = false,
    derived: ?[33]u8 = null,
    const KEY = hexT("0279be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f81798");
    const SIG = [_]u8{ 0x30, 0x06, 0x02, 0x01, 0x01, 0x02, 0x01, 0x02 };

    fn wallet(t: *TestWallet) Wallet {
        return .{ .ctx = t, .call = callFn };
    }
    fn callFn(ctx: *anyopaque, a: std.mem.Allocator, frame: []const u8) anyerror![]u8 {
        const t: *TestWallet = @ptrCast(@alignCast(ctx));
        try t.frames.append(try a.dupe(u8, frame));
        if (frame[0] == 8 and frame.len > 2 and frame[2] == 0) return a.dupe(u8, &([_]u8{0} ++ (t.derived orelse return error.NoKey)));
        if (frame[0] == 8) return a.dupe(u8, &([_]u8{0} ++ KEY));
        if (frame[0] == 15) {
            if (t.fail_sig) return a.dupe(u8, &([_]u8{ 1, 7 } ++ "no key!".* ++ [_]u8{0}));
            return a.dupe(u8, &([_]u8{0} ++ SIG));
        }
        return error.Unexpected;
    }
};

fn frameOf(a: std.mem.Allocator, op: []const u8, v: Value) ![]u8 {
    var m = cbor.MapBuilder.init(a);
    try m.put("op", cbor.string(op));
    try m.put("v", v);
    return cbor.encode(a, m.value());
}

fn map(a: std.mem.Allocator, kvs: anytype) !Value {
    var m = cbor.MapBuilder.init(a);
    inline for (kvs) |kv| try m.put(kv[0], kv[1]);
    return m.value();
}

const CLIENT_HEX = "02c6047f9441ed7d6d3045406e95c07cd85c778e4b8cef3ca7abac09b95c709ee5";
const CLIENT = hexT(CLIENT_HEX);
const brc100 = @import("brc100");
const AUTH: bsvz.primitives.key_deriver.Protocol = .{ .security_level = 2, .name = authfetch.AUTH_PROTOCOL };
/// The frames the module asks the wallet for, built as the SDK's brc100 builds them.
fn signFrame(a: std.mem.Allocator, key_id: []const u8, data: []const u8) ![]u8 {
    return brc100.encode(a, brc100.signDigest(AUTH, key_id, .{ .type_ = .other, .public_key = try bsvz.primitives.ec.PublicKey.fromSec1(&CLIENT) }, bsvz.crypto.hash.sha256(data).bytes));
}
fn keyFrame(a: std.mem.Allocator, key_id: []const u8) ![]u8 {
    return brc100.encode(a, brc100.derivePublicKey(AUTH, key_id, .{ .type_ = .other, .public_key = try bsvz.primitives.ec.PublicKey.fromSec1(&CLIENT) }, false));
}
fn hexT(comptime h: []const u8) [h.len / 2]u8 {
    var o: [h.len / 2]u8 = undefined;
    _ = std.fmt.hexToBytes(&o, h) catch unreachable;
    return o;
}
const THEIRS = "q83vEjRWeJA="; // 8 bytes: ab cd ef 12 34 56 78 90
const RANDOM = [_]u8{0x5a} ** 48; // a handshake's
const RANDOM32 = [_]u8{0x5a} ** 32; // a reply's

fn initialRequest(a: std.mem.Allocator, mtype: []const u8, version: []const u8, key: []const u8, nonce: []const u8) ![]u8 {
    return std.fmt.allocPrint(a, "{{\"version\":\"{s}\",\"messageType\":\"{s}\",\"identityKey\":\"{s}\",\"initialNonce\":\"{s}\",\"requestedCertificates\":{{\"certifiers\":[],\"types\":{{}}}}}}", .{ version, mtype, key, nonce });
}

test "auth (WP-Z1): handshake — the initialResponse, signed over theirs ‖ ours under key ID \"<theirs> <ours>\", counterparty the client; the session" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    var tw = TestWallet{ .frames = .init(a) };
    const body = try initialRequest(a, "initialRequest", "0.1", CLIENT_HEX, THEIRS);
    const out = try call(a, tw.wallet(), try frameOf(a, "handshake", try map(a, .{ .{ "body", Value{ .bytes = body } }, .{ "random", Value{ .bytes = &RANDOM } } })));
    const ok = out.ok;
    const ours = "WlpaWlpaWlpaWlpaWlpaWlpaWlpaWlpaWlpaWlpaWlpaWlpaWlpaWlpaWlpaWlpa";
    // The wallet was asked exactly: the identity key, then the signature.
    try testing.expectEqual(@as(usize, 2), tw.frames.items.len);
    try testing.expectEqualSlices(u8, &.{ 8, 0, 1, 0, 0xff, 0 }, tw.frames.items[0]);
    const want_data = [_]u8{ 0xab, 0xcd, 0xef, 0x12, 0x34, 0x56, 0x78, 0x90 } ++ RANDOM;
    try testing.expectEqualSlices(u8, try signFrame(a, THEIRS ++ " " ++ ours, &want_data), tw.frames.items[1]);
    // The answer.
    const ans = ok.get("answer").?;
    try testing.expectEqual(@as(i128, 200), Value.intOf(ans.get("status")).?);
    try testing.expectEqualStrings("application/json", Value.str(ans.get("type")).?);
    const want_json = "{\"version\":\"0.1\",\"messageType\":\"initialResponse\",\"identityKey\":\"0279be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f81798" ++ "\",\"initialNonce\":\"" ++ ours ++ "\",\"yourNonce\":\"" ++ THEIRS ++ "\",\"requestedCertificates\":{\"certifiers\":[],\"types\":{}},\"signature\":[48,6,2,1,1,2,1,2]}";
    try testing.expectEqualStrings(want_json, Value.bytesOf(ans.get("body")).?);
    // The session the host keeps.
    const s = ok.get("session").?;
    try testing.expectEqualStrings(ours, Value.str(s.get("nonce")).?);
    try testing.expectEqualSlices(u8, &CLIENT, Value.bytesOf(s.get("peer")).?);
    try testing.expectEqualStrings(THEIRS, Value.str(s.get("peer_nonce")).?);
}

test "auth (WP-Z1): handshake refusals — the client's: 400, no wallet call; the host's: an error" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    var tw = TestWallet{ .frames = .init(a) };
    const cases = [_]struct { body: []const u8, code: []const u8 }{
        .{ .body = "{", .code = MALFORMED },
        .{ .body = "[1]", .code = MALFORMED },
        .{ .body = "{\"version\":\"0.1\"}", .code = MALFORMED },
        .{ .body = try initialRequest(a, "certificateRequest", "0.1", CLIENT_HEX, THEIRS), .code = UNSUPPORTED },
        .{ .body = try initialRequest(a, "general", "0.1", CLIENT_HEX, THEIRS), .code = UNSUPPORTED },
        .{ .body = try initialRequest(a, "initialRequest", "0.2", CLIENT_HEX, THEIRS), .code = MALFORMED },
        .{ .body = try initialRequest(a, "initialRequest", "0.1", CLIENT_HEX[0..64], THEIRS), .code = MALFORMED },
        .{ .body = try initialRequest(a, "initialRequest", "0.1", "04" ++ "22" ** 32, THEIRS), .code = MALFORMED },
        .{ .body = try initialRequest(a, "initialRequest", "0.1", "02" ++ "zz" ** 32, THEIRS), .code = MALFORMED },
        .{ .body = try initialRequest(a, "initialRequest", "0.1", CLIENT_HEX, ""), .code = MALFORMED },
        .{ .body = try initialRequest(a, "initialRequest", "0.1", CLIENT_HEX, "not base64!"), .code = MALFORMED },
        .{ .body = try initialRequest(a, "initialRequest", "0.1", CLIENT_HEX, "q83vEjRWeJB="), .code = MALFORMED }, // non-canonical
        .{ .body = try initialRequest(a, "initialRequest", "0.1", CLIENT_HEX, "QUFB" ** 129), .code = MALFORMED }, // 516 characters
    };
    for (cases) |c| {
        const out = try call(a, tw.wallet(), try frameOf(a, "handshake", try map(a, .{ .{ "body", Value{ .bytes = c.body } }, .{ "random", Value{ .bytes = &RANDOM } } })));
        const r = out.ok.get("refused").?;
        try testing.expectEqual(@as(i128, 400), Value.intOf(r.get("status")).?);
        try testing.expectEqualStrings(c.code, Value.str(r.get("code")).?);
    }
    try testing.expectEqual(@as(usize, 0), tw.frames.items.len);
    // The host's own defects and its wallet's failure: errors, not refusals.
    const good = try initialRequest(a, "initialRequest", "0.1", CLIENT_HEX, THEIRS);
    try testing.expectEqualStrings("handshake: v.random: want 48 bytes", (try call(a, tw.wallet(), try frameOf(a, "handshake", try map(a, .{ .{ "body", Value{ .bytes = good } }, .{ "random", Value{ .bytes = &RANDOM32 } } })))).err);
    tw.fail_sig = true;
    try testing.expectEqualStrings("handshake: the wallet's signature: no key!", (try call(a, tw.wallet(), try frameOf(a, "handshake", try map(a, .{ .{ "body", Value{ .bytes = good } }, .{ "random", Value{ .bytes = &RANDOM } } })))).err);
}

/// A request's six x-bsv-auth-* headers (mixed case) and others.
fn authHeaders(a: std.mem.Allocator, your: []const u8) !Value {
    return map(a, .{
        .{ "X-Bsv-Auth-Version", cbor.string("0.1") },
        .{ "x-bsv-auth-identity-key", cbor.string(CLIENT_HEX) },
        .{ "x-bsv-auth-nonce", cbor.string("client-nonce") },
        .{ "x-bsv-auth-your-nonce", cbor.string(your) },
        .{ "x-bsv-auth-request-id", cbor.string("BwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwc=") },
        .{ "x-bsv-auth-signature", cbor.string("3006020101020102") },
        .{ "content-type", cbor.string("application/cbor") },
    });
}

test "auth (WP-Z1): request — the record's brc104 signature from the headers, accepted by the kernel's own door" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    var tw = TestWallet{ .frames = .init(a) };
    // Any yourNonce text (WP-K7: the session is the host's; the door checks the signature only).
    const your = "server-nonce";
    const out = try call(a, tw.wallet(), try frameOf(a, "request", try map(a, .{.{ "headers", try authHeaders(a, your) }})));
    const ok = out.ok;
    try testing.expectEqualStrings(your, Value.str(ok.get("session")).?);
    try testing.expectEqualSlices(u8, &CLIENT, Value.bytesOf(ok.get("peer")).?);
    try testing.expectEqualStrings("client-nonce", Value.str(ok.get("nonce")).?);
    const sig = ok.get("signature").?;
    try testing.expectEqualStrings("brc104", Value.str(sig.get("scheme")).?);
    try testing.expectEqualStrings("0.1", Value.str(sig.get("version")).?);
    try testing.expectEqualSlices(u8, &CLIENT, Value.bytesOf(sig.get("identityKey")).?);
    try testing.expectEqualStrings("client-nonce", Value.str(sig.get("nonce")).?);
    try testing.expectEqualStrings(your, Value.str(sig.get("yourNonce")).?);
    try testing.expectEqualStrings("BwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwc=", Value.str(sig.get("requestId")).?);
    try testing.expectEqualSlices(u8, &.{ 0x30, 6, 2, 1, 1, 2, 1, 2 }, Value.bytesOf(sig.get("signature")).?);
    try testing.expectEqual(@as(usize, 7), sig.map.len);
    try testing.expectEqual(@as(usize, 0), tw.frames.items.len); // no key work
    // The kernel's door takes the record as it is: the principal is the client. The signature is a
    // real one over the kernel's own payload, by a key the wallet answers as the client's child key
    // (item 98: the door asks the wallet for that key and checks the signature itself).
    var rid: [32]u8 = undefined;
    @memset(&rid, 7);
    const pl = try authfetch.requestPayload(a, &rid, "POST", "/x", "", &.{.{ .name = "content-type", .value = "application/cbor" }}, "b");
    // The client: bsvz's ProtoWallet over its key; its child key toward the instance is what the
    // wallet answers.
    const client = bsvz.wallet.proto_wallet.ProtoWallet.init(try bsvz.primitives.ec.PrivateKey.fromBytes([_]u8{0x33} ** 32));
    const to_instance: bsvz.primitives.key_deriver.Counterparty = .{ .type_ = .other, .public_key = try bsvz.primitives.ec.PublicKey.fromSec1(&TestWallet.KEY) };
    const key_id = "client-nonce " ++ your;
    tw.derived = (try client.getPublicKey(a, .{ .protocol = AUTH, .key_id = key_id, .counterparty = to_instance, .for_self = true })).toCompressedSec1();
    const der = (try client.createSignature(a, .{ .protocol = AUTH, .key_id = key_id, .counterparty = to_instance, .data = pl })).asSlice();
    var sm = cbor.MapBuilder.init(a);
    for (sig.map) |e| try sm.put(e.key, if (std.mem.eql(u8, e.key, "signature")) Value{ .bytes = der } else e.value);
    var hm = cbor.MapBuilder.init(a);
    try hm.put("content-type", cbor.string("application/cbor"));
    const rec = try map(a, .{
        .{ "kind", cbor.string("request") },
        .{ "payload", try map(a, .{ .{ "method", cbor.string("POST") }, .{ "path", cbor.string("/x") }, .{ "query", cbor.string("") }, .{ "headers", hm.value() }, .{ "body", Value{ .bytes = "b" } } }) },
        .{ "signature", sm.value() },
    });
    switch (try door.verify(a, tw.wallet(), &TestWallet.KEY, rec)) {
        .ok => |x| {
            try testing.expectEqualSlices(u8, &CLIENT, x.principal);
            try testing.expectEqualStrings("brc104", x.scheme);
        },
        .refused => |r| {
            std.debug.print("refused: {s}\n", .{r.reason});
            return error.Refused;
        },
    }
    // The one frame the door sent: getPublicKey for the client's child key, key ID "<nonce>
    // <yourNonce>", forSelf false — no verdict asked.
    try testing.expectEqual(@as(usize, 1), tw.frames.items.len);
    try testing.expectEqualSlices(u8, try keyFrame(a, "client-nonce " ++ your), tw.frames.items[0]);
    // The same record with the signature over other bytes: refused, whatever the wallet answers.
    const other = (try client.createSignature(a, .{ .protocol = AUTH, .key_id = key_id, .counterparty = to_instance, .data = "other bytes" })).asSlice();
    var sm2 = cbor.MapBuilder.init(a);
    for (sig.map) |e| try sm2.put(e.key, if (std.mem.eql(u8, e.key, "signature")) Value{ .bytes = other } else e.value);
    const bad = try map(a, .{ .{ "kind", cbor.string("request") }, .{ "payload", rec.get("payload").? }, .{ "signature", sm2.value() } });
    try testing.expect((try door.verify(a, tw.wallet(), &TestWallet.KEY, bad)) == .refused);
    // An identityKey of a key's shape that is no curve point (02 11…11): no key derives for it, 401,
    // and the wallet is not asked.
    const off: [33]u8 = .{0x02} ++ .{0x11} ** 32;
    var sm3 = cbor.MapBuilder.init(a);
    for (sig.map) |e| try sm3.put(e.key, if (std.mem.eql(u8, e.key, "signature")) Value{ .bytes = der } else if (std.mem.eql(u8, e.key, "identityKey")) Value{ .bytes = &off } else e.value);
    const asked = tw.frames.items.len;
    switch (try door.verify(a, tw.wallet(), &TestWallet.KEY, try map(a, .{ .{ "kind", cbor.string("request") }, .{ "payload", rec.get("payload").? }, .{ "signature", sm3.value() } }))) {
        .refused => |r| try testing.expectEqual(@as(i64, 401), r.status),
        .ok => return error.Admitted,
    }
    try testing.expectEqual(asked, tw.frames.items.len);
}

test "auth (WP-Z1): request refusals — 400 ERR_AUTH_MALFORMED, nothing gathered" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    var tw = TestWallet{ .frames = .init(a) };
    const base = try authHeaders(a, "your-nonce");
    const swaps = [_]struct { k: []const u8, v: ?[]const u8 }{
        .{ .k = "x-bsv-auth-signature", .v = null },
        .{ .k = "X-Bsv-Auth-Version", .v = "0.2" },
        .{ .k = "x-bsv-auth-identity-key", .v = CLIENT_HEX[0..65] },
        .{ .k = "x-bsv-auth-identity-key", .v = "04" ++ "22" ** 32 },
        .{ .k = "x-bsv-auth-signature", .v = "300" },
        .{ .k = "x-bsv-auth-signature", .v = "zz" },
        .{ .k = "x-bsv-auth-request-id", .v = "BwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBw==" }, // 31 bytes
        .{ .k = "x-bsv-auth-request-id", .v = "BwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwd=" }, // non-canonical
        .{ .k = "x-bsv-auth-nonce", .v = "" },
        .{ .k = "x-bsv-auth-your-nonce", .v = "" },
    };
    for (swaps) |sw| {
        var m = cbor.MapBuilder.init(a);
        for (base.map) |e| if (!std.mem.eql(u8, e.key, sw.k)) try m.put(e.key, e.value);
        if (sw.v) |x| try m.put(sw.k, cbor.string(x));
        const out = try call(a, tw.wallet(), try frameOf(a, "request", try map(a, .{.{ "headers", m.value() }})));
        const r = out.ok.get("refused") orelse return error.NotRefused;
        try testing.expectEqual(@as(i128, 400), Value.intOf(r.get("status")).?);
        try testing.expectEqualStrings(MALFORMED, Value.str(r.get("code")).?);
    }
}

test "auth (WP-Z1): reply — signed over the kernel's reply framing, key ID \"<reply nonce> <their initialNonce>\"; the six headers" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    var tw = TestWallet{ .frames = .init(a) };
    const rid_text = "BwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwc=";
    const hs = try map(a, .{ .{ "X-Bsv-B", cbor.string("2") }, .{ "x-bsv-a", cbor.string("1") }, .{ "content-type", cbor.string("application/cbor") }, .{ "x-bsv-auth-x", cbor.string("no") }, .{ "date", cbor.string("no") } });
    const v = try map(a, .{
        .{ "request_id", cbor.string(rid_text) },               .{ "status", cbor.int(200) },
        .{ "headers", hs },                                     .{ "body", Value{ .bytes = "hi" } },
        .{ "peer", Value{ .bytes = &CLIENT } },                 .{ "peer_nonce", cbor.string(THEIRS) },
        .{ "random", Value{ .bytes = &RANDOM32 } },
    });
    const out = try call(a, tw.wallet(), try frameOf(a, "reply", v));
    const nonce = "WlpaWlpaWlpaWlpaWlpaWlpaWlpaWlpaWlpaWlpaWlo=";
    try testing.expectEqualStrings("reply: v.random: want 32 bytes", (try call(a, tw.wallet(), try frameOf(a, "reply", try map(a, .{ .{ "request_id", cbor.string("BwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwc=") }, .{ "status", cbor.int(200) }, .{ "headers", try map(a, .{}) }, .{ "body", Value{ .bytes = "" } }, .{ "peer", Value{ .bytes = &CLIENT } }, .{ "peer_nonce", cbor.string(THEIRS) }, .{ "random", Value{ .bytes = &RANDOM } } })))).err);
    var rid: [32]u8 = undefined;
    @memset(&rid, 7);
    const want_payload = &rid ++ [_]u8{ 200, 2, 7 } ++ "x-bsv-a".* ++ [_]u8{1} ++ "1".* ++ [_]u8{7} ++ "x-bsv-b".* ++ [_]u8{1} ++ "2".* ++ [_]u8{2} ++ "hi".*;
    try testing.expectEqual(@as(usize, 2), tw.frames.items.len);
    try testing.expectEqualSlices(u8, try signFrame(a, nonce ++ " " ++ THEIRS, want_payload), tw.frames.items[1]);
    const h = out.ok.get("headers").?;
    try testing.expectEqual(@as(usize, 6), h.map.len);
    try testing.expectEqualStrings("0.1", Value.str(h.get("x-bsv-auth-version")).?);
    try testing.expectEqualStrings("0279be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f81798", Value.str(h.get("x-bsv-auth-identity-key")).?);
    try testing.expectEqualStrings(nonce, Value.str(h.get("x-bsv-auth-nonce")).?);
    try testing.expectEqualStrings(THEIRS, Value.str(h.get("x-bsv-auth-your-nonce")).?);
    try testing.expectEqualStrings(rid_text, Value.str(h.get("x-bsv-auth-request-id")).?);
    try testing.expectEqualStrings("3006020101020102", Value.str(h.get("x-bsv-auth-signature")).?);
    // Two signed names alike once lower-cased: the host's defect.
    const dup = try map(a, .{ .{ "request_id", cbor.string(rid_text) }, .{ "status", cbor.int(200) }, .{ "headers", try map(a, .{ .{ "X-Bsv-A", cbor.string("1") }, .{ "x-bsv-a", cbor.string("2") } }) }, .{ "body", Value{ .bytes = "" } }, .{ "peer", Value{ .bytes = &CLIENT } }, .{ "peer_nonce", cbor.string(THEIRS) }, .{ "random", Value{ .bytes = &RANDOM32 } } });
    try testing.expectEqualStrings("reply: two signed headers named alike once lower-cased", (try call(a, tw.wallet(), try frameOf(a, "reply", dup))).err);
    try testing.expectEqualStrings("reply: v.status: want 100-599", (try call(a, tw.wallet(), try frameOf(a, "reply", try map(a, .{ .{ "request_id", cbor.string(rid_text) }, .{ "status", cbor.int(42) } })))).err);
}

test "auth (WP-Z1): frame errors" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    var tw = TestWallet{ .frames = .init(a) };
    try testing.expectEqualStrings("frame: not dag-cbor", (try call(a, tw.wallet(), &.{0xff})).err);
    try testing.expectEqualStrings("frame: no op", (try call(a, tw.wallet(), try cbor.encode(a, try map(a, .{.{ "v", cbor.int(1) }})))).err);
    try testing.expectEqualStrings("frame: no op verify (handshake, request, reply)", (try call(a, tw.wallet(), try frameOf(a, "verify", try map(a, .{.{ "x", cbor.int(1) }})))).err);
    try testing.expectEqualStrings("request: v is a map", (try call(a, tw.wallet(), try frameOf(a, "request", .null))).err);
}

test "auth (WP-Z1): the nonce lengths the clients require — the handshake answer's initialNonce 48 bytes, a reply's x-bsv-auth-nonce 32" {
    var arena = std.heap.ArenaAllocator.init(testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    var tw = TestWallet{ .frames = .init(a) };
    const body = try initialRequest(a, "initialRequest", "0.1", CLIENT_HEX, THEIRS);
    const hs = (try call(a, tw.wallet(), try frameOf(a, "handshake", try map(a, .{ .{ "body", Value{ .bytes = body } }, .{ "random", Value{ .bytes = &RANDOM } } })))).ok;
    const j = try std.json.parseFromSliceLeaky(std.json.Value, a, Value.bytesOf(hs.get("answer").?.get("body")).?, .{});
    const initial = j.object.get("initialNonce").?.string;
    try testing.expectEqual(@as(usize, 48), unb64(a, initial).?.len);
    try testing.expectEqual(@as(usize, 48), unb64(a, Value.str(hs.get("session").?.get("nonce")).?).?.len);
    const rp = (try call(a, tw.wallet(), try frameOf(a, "reply", try map(a, .{ .{ "request_id", cbor.string("BwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwc=") }, .{ "status", cbor.int(200) }, .{ "headers", try map(a, .{}) }, .{ "body", Value{ .bytes = "" } }, .{ "peer", Value{ .bytes = &CLIENT } }, .{ "peer_nonce", cbor.string(initial) }, .{ "random", Value{ .bytes = &RANDOM32 } } })))).ok;
    try testing.expectEqual(@as(usize, 32), unb64(a, Value.str(rp.get("headers").?.get("x-bsv-auth-nonce")).?).?.len);
}

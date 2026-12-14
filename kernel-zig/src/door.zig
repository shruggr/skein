// What the kernel checks in the admitting call, before anything is built: a request's signature, by
// scheme (`verify`: brc104, signed); and the brc104 answer's signature part (`answerSignature`,
// plan-ka-brc104: made by the host's signer, the kernel's call `brc104.sign`, while a handled
// thread's ending step is built; no other answer is signed). The admitting call
// verifies it, then matches the row, gates it and runs the row's checks (scheduler.zig). The BEEF check
// (`kernel.beef`) and the rejection (`kernel.reject`) go to the chain's one host function
// (scheduler.zig chainSubmit: the SDK's chain module, run by the host); none of them is here.
const std = @import("std");
const cbor = @import("cbor");
const authfetch = @import("authfetch.zig");
const signer = @import("signer.zig");
const bsvz = @import("bsvz");
const logm = @import("log.zig");
const Value = cbor.Value;

// ---------------------------------------------------------------- the signature schemes

/// A refusal at the check: the status the host answers with, a code, why. Nothing is written.
pub const Reject = struct { status: i64, code: ?[]const u8 = null, reason: []const u8 };

/// The signer, as the check asks it — for a key only, never a verdict (not recorded: the admitting
/// step's `door` is what is kept).
pub const Signer = signer.Signer;

/// What a request's signature came to: its sender (the principal) under a scheme, or a refusal.
pub const Verified = union(enum) {
    ok: struct { principal: []const u8, scheme: []const u8 },
    refused: Reject,
};

pub const BRC104 = "brc104";
pub const SIGNED = "signed";

fn refused(status: i64, code: []const u8, reason: []const u8) Verified {
    return .{ .refused = .{ .status = status, .code = code, .reason = reason } };
}

/// A request record's signature checked (log.zig isRequest; the record has one): `brc104` — a wallet
/// over HTTP, on a session of this instance's handshake — or `signed` — a host service, or the host's root key,
/// handing a request in. `identity` is this instance's key; `w` the instance's signer (brc104 needs
/// it for one thing: the sender's key as derived for this instance; the signature is checked here).
pub fn verify(a: std.mem.Allocator, w: ?Signer, identity: []const u8, rec: Value) !Verified {
    const sig = rec.get("signature").?;
    const payload = rec.get("payload").?;
    const scheme = Value.str(sig.get("scheme")) orelse return refused(400, "ERR_AUTH_MALFORMED", "signature: no scheme");
    if (std.mem.eql(u8, scheme, BRC104)) return brc104(a, w, sig, payload);
    if (std.mem.eql(u8, scheme, SIGNED)) return signed(a, identity, sig, payload);
    return refused(401, "ERR_AUTH_SCHEME", try std.fmt.allocPrint(a, "signature scheme {s}: want brc104 or signed", .{scheme}));
}

/// `brc104` (review points 3, 33): the BRC-103 handshake is this instance's own step
/// (`kernel.session`), and the session it made is its fact `kernel/session/<hex>`: the admitting call
/// (scheduler.zig doorOf) reads the fact `yourNonce` names and refuses a request with none, or one made
/// for another key (401 ERR_SESSION), before this check. The host gathered the request's x-bsv-auth-*
/// headers into the signature:
/// {identityKey: bytes(33), nonce, yourNonce, requestId (base64 of 32 bytes), signature: bytes,
/// version}. Checked HERE, nothing stored: the wallet is asked only for `identityKey`'s child key
/// under [2, "auth message signature"], key "<nonce> <yourNonce>", counterparty `identityKey`,
/// forSelf false (getPublicKey: the derivation needs this instance's private key) — never whether
/// the signature is good. The kernel verifies the signature with that key over BRC-104's request
/// serialization of the payload: bsvz's ProtoWallet over the signer (signer.zig), its
/// verifySignature (ECDSA over sha256, as the `signed` scheme's; the protocol and key ID by BRC-43,
/// refused before the wallet is asked when BRC-43 refuses them). The DER is read by Zig std's reader
/// (through bsvz), the `signed` scheme's rule: bytes after the sequence and a 33-byte integer's pad
/// are refused, though a BER reader (go-sdk's) would take them; high S is taken. An `identityKey`
/// that is no curve point derives no key (401).
fn brc104(a: std.mem.Allocator, w: ?Signer, sig: Value, payload: Value) !Verified {
    const MALFORMED = "ERR_AUTH_MALFORMED";
    const peer = Value.bytesOf(sig.get("identityKey")) orelse return refused(400, MALFORMED, "brc104: identityKey: want 33 bytes");
    if (!logm.isKey(peer)) return refused(400, MALFORMED, "brc104: identityKey is not a key");
    const nonce = Value.str(sig.get("nonce")) orelse return refused(400, MALFORMED, "brc104: no nonce");
    const your = Value.str(sig.get("yourNonce")) orelse return refused(400, MALFORMED, "brc104: no yourNonce");
    const rid_text = Value.str(sig.get("requestId")) orelse return refused(400, MALFORMED, "brc104: no requestId");
    const der = Value.bytesOf(sig.get("signature")) orelse return refused(400, MALFORMED, "brc104: no signature");
    if (nonce.len == 0 or your.len == 0) return refused(400, MALFORMED, "brc104: an empty nonce");
    const b64 = std.base64.standard.Decoder;
    const rid = try a.alloc(u8, b64.calcSizeForSlice(rid_text) catch return refused(400, MALFORMED, "brc104: requestId is not base64"));
    b64.decode(rid, rid_text) catch return refused(400, MALFORMED, "brc104: requestId is not base64");
    const sg = w orelse return refused(401, "ERR_AUTH_FAILED", "brc104: this host has no signer to check the request with");
    // The request's signature, the client's.
    const body = Value.bytesOf(payload.get("body")) orelse "";
    const bytes = try authfetch.requestPayload(a, rid, Value.str(payload.get("method")).?, Value.str(payload.get("path")).?, Value.str(payload.get("query")).?, try authfetch.headerList(a, payload.get("headers")), body);
    const sk = try std.fmt.allocPrint(a, "{s} {s}", .{ nonce, your });
    const FAILED = "ERR_AUTH_FAILED";
    var failure: ?[]const u8 = null;
    const pw = signer.Wallet{ .key_ops = .{ .a = a, .signer = sg, .failure = &failure } };
    // A key of the record's shape that is no curve point: no key derives for it (401, as the host's
    // wallet answers it).
    const peer_key = bsvz.primitives.ec.PublicKey.fromSec1(peer) catch return refused(401, FAILED, "brc104: the wallet derived no key for the sender");
    pw.verifySignature(a, .{ .protocol = .{ .security_level = 2, .name = authfetch.AUTH_PROTOCOL }, .key_id = sk, .counterparty = .{ .type_ = .other, .public_key = peer_key }, .for_self = false, .data = bytes, .signature = der }) catch |e| return switch (e) {
        error.OutOfMemory => e,
        error.InvalidSignature, error.InvalidEncoding => refused(401, FAILED, "brc104: the request's signature does not verify"),
        else => refused(401, FAILED, "brc104: the wallet derived no key for the sender"),
    };
    return .{ .ok = .{ .principal = peer, .scheme = BRC104 } };
}

/// WP-K12: a signed request's replay key — the CID of what its signature covers, not of the record.
/// The record holds parts no signature covers (a `content-type`'s parameters, the brc104 `version`
/// text, the signature's own bytes, which a high-S re-encoding changes and still verifies), so
/// keying on the record's CID admits a copy of one signed request once per variant. Keyed on what is
/// signed, a request signed once is admitted once:
///   brc104  dag-cbor {scheme: "brc104", identityKey: bytes(33), keyID: "<nonce> <yourNonce>",
///           data: the request payload (authfetch.requestPayload, the bytes the signature covers)}
///   signed  dag-cbor {scheme: "signed", sender: bytes(33), data: signedPreimage}
/// (the recipient — this instance — is in the brc104 key's derivation; in the signed preimage when
/// the request names one). A `signed` statement that names no recipient is keyed the same way: each
/// instance keeps its own `kernel/unique/<key>`, so it is admitted once at each instance it reaches.
/// Null when the record's signature is not of either shape: verify refuses it. Pure: no wallet.
pub fn replayKey(a: std.mem.Allocator, rec: Value) !?[]u8 {
    const sig = rec.get("signature") orelse return null;
    const payload = rec.get("payload") orelse return null;
    const scheme = Value.str(sig.get("scheme")) orelse return null;
    var m = cbor.MapBuilder.init(a);
    if (std.mem.eql(u8, scheme, BRC104)) {
        const peer = Value.bytesOf(sig.get("identityKey")) orelse return null;
        const nonce = Value.str(sig.get("nonce")) orelse return null;
        const your = Value.str(sig.get("yourNonce")) orelse return null;
        const rid_text = Value.str(sig.get("requestId")) orelse return null;
        const b64 = std.base64.standard.Decoder;
        const rid = try a.alloc(u8, b64.calcSizeForSlice(rid_text) catch return null);
        b64.decode(rid, rid_text) catch return null;
        const body = Value.bytesOf(payload.get("body")) orelse "";
        const bytes = try authfetch.requestPayload(a, rid, Value.str(payload.get("method")) orelse return null, Value.str(payload.get("path")) orelse return null, Value.str(payload.get("query")) orelse return null, try authfetch.headerList(a, payload.get("headers")), body);
        try m.put("scheme", cbor.string(BRC104));
        try m.put("identityKey", .{ .bytes = peer });
        try m.put("keyID", cbor.string(try std.fmt.allocPrint(a, "{s} {s}", .{ nonce, your })));
        try m.put("data", .{ .bytes = bytes });
    } else if (std.mem.eql(u8, scheme, SIGNED)) {
        const sender = Value.bytesOf(sig.get("sender")) orelse return null;
        const recipient: ?[]const u8 = if (sig.get("recipient")) |r| Value.bytesOf(r) orelse return null else null;
        const nonce = Value.bytesOf(sig.get("nonce")) orelse return null;
        try m.put("scheme", cbor.string(SIGNED));
        try m.put("sender", .{ .bytes = sender });
        try m.put("data", .{ .bytes = try signedPreimage(a, sender, recipient, nonce, payload) });
    } else return null;
    return try cbor.cidOfValue(a, m.value());
}

/// What the `signed` scheme signs: dag-cbor {sender, recipient?, nonce, payload} — the request
/// without its signature, the signature's own fields beside the payload (`recipient` only when the
/// request names one: the two preimages differ in their keys, so a signature over one never
/// verifies as the other).
pub fn signedPreimage(a: std.mem.Allocator, sender: []const u8, recipient: ?[]const u8, nonce: []const u8, payload: Value) ![]u8 {
    var m = cbor.MapBuilder.init(a);
    try m.put("sender", .{ .bytes = sender });
    if (recipient) |r| try m.put("recipient", .{ .bytes = r });
    try m.put("nonce", .{ .bytes = nonce });
    try m.put("payload", payload);
    return cbor.encode(a, m.value());
}

/// `signed`: BRC-169's message signing — [2, "metanet handles envelope"], key "send",
/// counterparty anyone — by `sender` over signedPreimage. A request that names a `recipient` must
/// name this instance; one that names none is verified the same way (a statement any instance it
/// reaches checks alike). Anyone can check it; no signer needed.
fn signed(a: std.mem.Allocator, identity: []const u8, sig: Value, payload: Value) !Verified {
    const MALFORMED = "ERR_AUTH_MALFORMED";
    const sender = Value.bytesOf(sig.get("sender")) orelse return refused(400, MALFORMED, "signed: sender: want 33 bytes");
    if (!logm.isKey(sender)) return refused(400, MALFORMED, "signed: sender is not a key");
    const recipient: ?[]const u8 = if (sig.get("recipient")) |r| Value.bytesOf(r) orelse return refused(400, MALFORMED, "signed: recipient: want 33 bytes") else null;
    const nonce = Value.bytesOf(sig.get("nonce")) orelse return refused(400, MALFORMED, "signed: nonce: want bytes");
    const der = Value.bytesOf(sig.get("signature")) orelse return refused(400, MALFORMED, "signed: no signature");
    if (recipient) |r| if (!std.mem.eql(u8, r, identity)) return refused(401, "ERR_AUTH_FAILED", "signed: the request is addressed to another key");
    const pre = try signedPreimage(a, sender, recipient, nonce, payload);
    const sender_key = bsvz.primitives.ec.PublicKey.fromSec1(sender) catch return refused(401, "ERR_AUTH_FAILED", "signed: the signature does not verify");
    bsvz.wallet.proto_wallet.ProtoWallet.anyone().verifySignature(a, .{ .protocol = .{ .security_level = 2, .name = MESSAGE_PROTOCOL }, .key_id = MESSAGE_KEY_ID, .counterparty = .{ .type_ = .other, .public_key = sender_key }, .data = pre, .signature = der }) catch |e| return if (e == error.OutOfMemory) e else refused(401, "ERR_AUTH_FAILED", "signed: the signature does not verify");
    return .{ .ok = .{ .principal = sender, .scheme = SIGNED } };
}

pub const MESSAGE_PROTOCOL = "metanet handles envelope";
pub const MESSAGE_KEY_ID = "send";

// ---------------------------------------------------------------- the brc104 answer (plan-ka-brc104)

/// The host's signer of a brc104 request's answer (`brc104.sign`, wasm.zig): the call's dag-cbor in,
/// its answer or the host's failure text.
pub const AnswerSigner = struct {
    ctx: *anyopaque,
    call: *const fn (ctx: *anyopaque, a: std.mem.Allocator, req: []const u8) anyerror!PeerAnswer,
};
/// A peer's answer (`brc104.sign`, `chain.check`): the dag-cbor bytes, or the text it failed with.
pub const PeerAnswer = union(enum) { answer: []const u8, failed: []const u8 };

/// Whether a request record's signature is brc104's (its answer is signed: answerSignature).
pub fn isBrc104(rec: Value) bool {
    const sig = rec.get("signature") orelse return false;
    return std.mem.eql(u8, Value.str(sig.get("scheme")) orelse "", BRC104);
}

/// The signature part of the answer {status, headers, body} to the brc104 request `rec`, made by the
/// host's signer while the thread's ending step is built (plan-ka-brc104 2.1, 3.1): the kernel hands
/// {peer: the request's identityKey, peer_nonce: the client's initialNonce (its session's fact,
/// `kernel/session/<hex>`: the reply's key ID names it), request_id: its requestId, status, headers
/// (the text ones), body} and the signer frames, draws the reply's nonce and signs. The part:
/// {scheme: "brc104", version, identityKey, nonce, yourNonce: <peer_nonce>, requestId, signature} —
/// everything the reply's six headers carry. Null when the host signs nothing (no signer, its failure:
/// the answer stands unsigned) — `why` then names it.
pub fn answerSignature(a: std.mem.Allocator, s: ?AnswerSigner, rec: Value, peer_nonce: []const u8, status: i128, headers: ?Value, body: []const u8, why: *[]const u8) !?Value {
    const sig = rec.get("signature").?;
    const sg = s orelse {
        why.* = "this host answers no brc104.sign";
        return null;
    };
    var hs = cbor.MapBuilder.init(a);
    if (headers) |h| if (h == .map) for (h.map) |e| if (e.value == .string) try hs.put(e.key, e.value);
    var in = cbor.MapBuilder.init(a);
    try in.put("peer", sig.get("identityKey").?);
    try in.put("peer_nonce", cbor.string(peer_nonce));
    try in.put("request_id", sig.get("requestId").?);
    try in.put("status", cbor.int(status));
    try in.put("headers", hs.value());
    try in.put("body", .{ .bytes = body });
    const out = switch (try sg.call(sg.ctx, a, try cbor.encode(a, in.value()))) {
        .answer => |b| b,
        .failed => |t| {
            why.* = t;
            return null;
        },
    };
    const v = cbor.decode(a, out) catch {
        why.* = "brc104.sign: an answer that is not dag-cbor";
        return null;
    };
    const version = Value.str(v.get("version"));
    const id = Value.bytesOf(v.get("identityKey"));
    const nonce = Value.str(v.get("nonce"));
    const signature = Value.bytesOf(v.get("signature"));
    if (version == null or id == null or id.?.len != 33 or nonce == null or signature == null) {
        why.* = "brc104.sign: want {version, identityKey: bytes(33), nonce, signature: bytes}";
        return null;
    }
    var p = cbor.MapBuilder.init(a);
    try p.put("scheme", cbor.string(BRC104));
    try p.put("version", cbor.string(version.?));
    try p.put("identityKey", .{ .bytes = id.? });
    try p.put("nonce", cbor.string(nonce.?));
    try p.put("yourNonce", cbor.string(peer_nonce));
    try p.put("requestId", sig.get("requestId").?);
    try p.put("signature", .{ .bytes = signature.? });
    return p.value();
}

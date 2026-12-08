// What the kernel checks before an entry is written (skein next, SPEC.md sections 2 and 4): a
// request's signature, by scheme (`verify`: brc104, signed). The scheduler's CHECK calls it, then
// matches the row, gates it and runs the row's checks (scheduler.zig). The BEEF check is not the
// kernel's: it is the host's chain service's (`chain.beef`, the chain slice): the kernel asks it to
// validate and keeps the BEEF's bytes and the txid it answered; it keeps no BEEF code.
const std = @import("std");
const cbor = @import("cbor");
const authfetch = @import("authfetch.zig");
const signer = @import("signer.zig");
const bsvz = @import("bsvz");
const logm = @import("log.zig");
const Value = cbor.Value;

// ---------------------------------------------------------------- the signature schemes (SPEC 2)

/// A refusal at the check: the status the host answers with, a code, why. Nothing is written.
pub const Reject = struct { status: i64, code: ?[]const u8 = null, reason: []const u8 };

/// The signer, as the check asks it — for a key only, never a verdict (not recorded: the entry's
/// `door` is what the log keeps).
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
/// over HTTP, the host's one handshake — or `signed` — a host service, or the host's root key,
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

/// `brc104` (SPEC 2, review points 3, 33): the host answered the BRC-103 handshake and keeps the
/// sessions (WP-H9, gohost/front and gohost/auth): it passes a request in only when its `yourNonce`
/// names a live session of this instance for this `identityKey` and its `nonce` was not used on that
/// session before. It gathered the request's x-bsv-auth-* headers into the signature:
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
/// that is no curve point derives no key (401). Any non-empty
/// `yourNonce` text is taken (WP-K7): the session is the host's, who sent it and what was signed is
/// the kernel's.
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
/// (the recipient — this instance — is in the brc104 key's derivation and in the signed preimage).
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
        const recipient = Value.bytesOf(sig.get("recipient")) orelse return null;
        const nonce = Value.bytesOf(sig.get("nonce")) orelse return null;
        try m.put("scheme", cbor.string(SIGNED));
        try m.put("sender", .{ .bytes = sender });
        try m.put("data", .{ .bytes = try signedPreimage(a, sender, recipient, nonce, payload) });
    } else return null;
    return try cbor.cidOfValue(a, m.value());
}

/// What the `signed` scheme signs: dag-cbor {sender, recipient, nonce, payload} — the request
/// without its signature, the signature's own fields beside the payload.
pub fn signedPreimage(a: std.mem.Allocator, sender: []const u8, recipient: []const u8, nonce: []const u8, payload: Value) ![]u8 {
    var m = cbor.MapBuilder.init(a);
    try m.put("sender", .{ .bytes = sender });
    try m.put("recipient", .{ .bytes = recipient });
    try m.put("nonce", .{ .bytes = nonce });
    try m.put("payload", payload);
    return cbor.encode(a, m.value());
}

/// `signed` (SPEC 2 [P]): BRC-169's message signing — [2, "metanet handles envelope"], key "send",
/// counterparty anyone — by `sender` over signedPreimage; `recipient` is this instance. Anyone can
/// check it; no signer needed.
fn signed(a: std.mem.Allocator, identity: []const u8, sig: Value, payload: Value) !Verified {
    const MALFORMED = "ERR_AUTH_MALFORMED";
    const sender = Value.bytesOf(sig.get("sender")) orelse return refused(400, MALFORMED, "signed: sender: want 33 bytes");
    if (!logm.isKey(sender)) return refused(400, MALFORMED, "signed: sender is not a key");
    const recipient = Value.bytesOf(sig.get("recipient")) orelse return refused(400, MALFORMED, "signed: recipient: want 33 bytes");
    const nonce = Value.bytesOf(sig.get("nonce")) orelse return refused(400, MALFORMED, "signed: nonce: want bytes");
    const der = Value.bytesOf(sig.get("signature")) orelse return refused(400, MALFORMED, "signed: no signature");
    if (!std.mem.eql(u8, recipient, identity)) return refused(401, "ERR_AUTH_FAILED", "signed: the request is addressed to another key");
    const pre = try signedPreimage(a, sender, recipient, nonce, payload);
    const sender_key = bsvz.primitives.ec.PublicKey.fromSec1(sender) catch return refused(401, "ERR_AUTH_FAILED", "signed: the signature does not verify");
    bsvz.wallet.proto_wallet.ProtoWallet.anyone().verifySignature(a, .{ .protocol = .{ .security_level = 2, .name = MESSAGE_PROTOCOL }, .key_id = MESSAGE_KEY_ID, .counterparty = .{ .type_ = .other, .public_key = sender_key }, .data = pre, .signature = der }) catch |e| return if (e == error.OutOfMemory) e else refused(401, "ERR_AUTH_FAILED", "signed: the signature does not verify");
    return .{ .ok = .{ .principal = sender, .scheme = SIGNED } };
}

pub const MESSAGE_PROTOCOL = "metanet handles envelope";
pub const MESSAGE_KEY_ID = "send";

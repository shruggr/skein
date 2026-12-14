// THE KERNEL APP'S DOORS, as a row names them (`door`, dispatch.zig): `kernel.brc104` and
// `kernel.signed` (the default: a row that names no door gets it). A door is the filter the kernel runs
// on a request after its row is found: it proves who signed it, if anyone (the identity), and builds
// the request the row goes on with (the stored record: what the type maps, what the checks and the
// handler see) — one step. The kernel's doors also give the once-only key a proven request is admitted
// once by (`kernel/unique/<key>`). An app's door (`<app>.<fn>`) is the scheduler's to run (a call, as a
// check); it does no key work. Here too: the brc104 answer's signature part (`answerSignature`,
// plan-ka-brc104: made by the host's signer, the kernel's call `brc104.sign`, while a handled thread's
// ending step is built; only an answer to a request the brc104 door proved is signed).
const std = @import("std");
const cbor = @import("cbor");
const authfetch = @import("authfetch.zig");
const signer = @import("signer.zig");
const bsvz = @import("bsvz");
const logm = @import("log.zig");
const Value = cbor.Value;

// ---------------------------------------------------------------- the doors

/// A refusal at the door: the status the host answers with, a code, why. Nothing is written.
pub const Reject = struct { status: i64, code: ?[]const u8 = null, reason: []const u8 };

/// The signer, as a door asks it — for a key only, never a verdict (not recorded: the admitting
/// step's `door` is what is kept).
pub const Signer = signer.Signer;

/// The kernel's two doors' names (a row's `door`).
pub const BRC104 = "kernel.brc104";
pub const SIGNED = "kernel.signed";

const MALFORMED = "ERR_AUTH_MALFORMED";
const FAILED = "ERR_AUTH_FAILED";

/// What the brc104 door built from a request as it arrived: the request record to store — the
/// payload with only the headers a BRC-104 request signs (authfetch.isSignedHeader, names as given),
/// and, when the request carried `x-bsv-auth-*` headers, the brc104 signature part gathered from them
/// (authfetch.brc104Signature) — or a refusal (malformed auth headers: 400). A record's own signature
/// part is not this door's: it is dropped (its sender is not proven here).
pub const Built = union(enum) { ok: struct { record: Value, signed: bool }, refused: Reject };

/// Whether a request's headers carry BRC-104's auth headers (`x-bsv-auth*`, any case).
pub fn hasAuthHeaders(headers: Value) bool {
    if (headers != .map) return false;
    for (headers.map) |e| if (std.ascii.startsWithIgnoreCase(e.key, "x-bsv-auth")) return true;
    return false;
}

pub fn brc104Build(a: std.mem.Allocator, rec: Value) !Built {
    const p = rec.get("payload").?;
    const hs = p.get("headers").?;
    var sig: ?Value = null;
    if (hasAuthHeaders(hs)) switch (try authfetch.brc104Signature(a, try authfetch.headerList(a, hs))) {
        .bad => |why| return .{ .refused = .{ .status = 400, .code = MALFORMED, .reason = why } },
        .ok => |g| sig = g.signature,
    };
    var kept = std.array_list.Managed(cbor.Entry).init(a);
    for (hs.map) |e| if (authfetch.isSignedHeader(e.key)) try kept.append(e);
    var pm = cbor.MapBuilder.init(a);
    for (p.map) |e| try pm.put(e.key, if (std.mem.eql(u8, e.key, "headers")) Value{ .map = kept.items } else e.value);
    var rm = cbor.MapBuilder.init(a);
    try rm.put("kind", cbor.string("request"));
    try rm.put("payload", pm.value());
    if (sig) |s| try rm.put("signature", s);
    return .{ .ok = .{ .record = rm.value(), .signed = sig != null } };
}

/// A door's proof: the sender's key, or a refusal.
pub const Verified = union(enum) {
    ok: []const u8,
    refused: Reject,
};

fn refused(status: i64, code: []const u8, reason: []const u8) Verified {
    return .{ .refused = .{ .status = status, .code = code, .reason = reason } };
}

/// The brc104 door's proof (review points 3, 33), over the record it built (brc104Build, signed):
/// the BRC-103 handshake is this instance's own step (`kernel.session`), and the session it made is
/// its fact `kernel/session/<hex>`: the scheduler reads the fact `yourNonce` names and refuses a
/// request with none, or one made for another key (401 ERR_SESSION), before this. The signature part:
/// {scheme: "brc104", identityKey: bytes(33), nonce, yourNonce, requestId (base64 of 32 bytes),
/// signature: bytes, version}. The wallet is asked only for `identityKey`'s child key under [2, "auth
/// message signature"], key "<nonce> <yourNonce>", counterparty `identityKey`, forSelf false
/// (getPublicKey: the derivation needs this instance's private key) — never whether the signature is
/// good. The kernel verifies the signature with that key over BRC-104's request serialization of the
/// payload: bsvz's ProtoWallet over the signer (signer.zig), its verifySignature (ECDSA over sha256;
/// the protocol and key ID by BRC-43, refused before the wallet is asked when BRC-43 refuses them).
/// The DER is read by Zig std's reader (through bsvz): bytes after the sequence and a 33-byte
/// integer's pad are refused, though a BER reader (go-sdk's) would take them; high S is taken. An
/// `identityKey` that is no curve point derives no key (401). No signer: 401.
pub fn brc104(a: std.mem.Allocator, w: ?Signer, rec: Value) !Verified {
    const sig = rec.get("signature").?;
    const payload = rec.get("payload").?;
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
    const sg = w orelse return refused(401, FAILED, "brc104: this host has no signer to check the request with");
    // The request's signature, the client's.
    const body = Value.bytesOf(payload.get("body")) orelse "";
    const bytes = try authfetch.requestPayload(a, rid, Value.str(payload.get("method")).?, Value.str(payload.get("path")).?, Value.str(payload.get("query")).?, try authfetch.headerList(a, payload.get("headers")), body);
    const sk = try std.fmt.allocPrint(a, "{s} {s}", .{ nonce, your });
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
    return .{ .ok = peer };
}

/// WP-K12: a brc104 request's replay key — the CID of what its signature covers, not of the record.
/// The record holds parts no signature covers (a `content-type`'s parameters, the `version` text, the
/// signature's own bytes, which a high-S re-encoding changes and still verifies), so keying on the
/// record's CID admits a copy of one signed request once per variant. Keyed on what is signed:
///   dag-cbor {scheme: "brc104", identityKey: bytes(33), keyID: "<nonce> <yourNonce>", data: the
///   request payload (authfetch.requestPayload, the bytes the signature covers)}
/// (the recipient — this instance — is in the key's derivation). Null when the part is not of that
/// shape: the door refuses it. Pure: no wallet.
pub fn brc104ReplayKey(a: std.mem.Allocator, rec: Value) !?[]u8 {
    const sig = rec.get("signature") orelse return null;
    const payload = rec.get("payload") orelse return null;
    const peer = Value.bytesOf(sig.get("identityKey")) orelse return null;
    const nonce = Value.str(sig.get("nonce")) orelse return null;
    const your = Value.str(sig.get("yourNonce")) orelse return null;
    const rid_text = Value.str(sig.get("requestId")) orelse return null;
    const b64 = std.base64.standard.Decoder;
    const rid = try a.alloc(u8, b64.calcSizeForSlice(rid_text) catch return null);
    b64.decode(rid, rid_text) catch return null;
    const body = Value.bytesOf(payload.get("body")) orelse "";
    const bytes = try authfetch.requestPayload(a, rid, Value.str(payload.get("method")) orelse return null, Value.str(payload.get("path")) orelse return null, Value.str(payload.get("query")) orelse return null, try authfetch.headerList(a, payload.get("headers")), body);
    var m = cbor.MapBuilder.init(a);
    try m.put("scheme", cbor.string("brc104"));
    try m.put("identityKey", .{ .bytes = peer });
    try m.put("keyID", cbor.string(try std.fmt.allocPrint(a, "{s} {s}", .{ nonce, your })));
    try m.put("data", .{ .bytes = bytes });
    return try cbor.cidOfValue(a, m.value());
}

/// The default door's signature part (664-665), read: {sender: bytes(33), protocol: [level, name],
/// keyID: text, counterparty: "anyone" | bytes(33), signature: DER bytes}. What is signed: the dag-cbor
/// of the request's payload {method, path, query, headers, body} (signedData).
pub const SignedPart = struct {
    sender: []const u8,
    level: u8,
    protocol: []const u8,
    key_id: []const u8,
    /// Null: anyone.
    counterparty: ?[]const u8,
    signature: []const u8,
};

pub const Part = union(enum) { ok: SignedPart, refused: Reject };

fn partRefused(reason: []const u8) Part {
    return .{ .refused = .{ .status = 400, .code = MALFORMED, .reason = reason } };
}

/// The part as the record carries it, every field there and of its shape, or 400.
pub fn signedPart(sig: Value) Part {
    if (sig != .map) return partRefused("signed: the signature part is a map {sender, protocol, keyID, counterparty, signature}");
    const sender = Value.bytesOf(sig.get("sender")) orelse return partRefused("signed: sender: want 33 bytes");
    if (!logm.isKey(sender)) return partRefused("signed: sender is not a key");
    const pv = sig.get("protocol") orelse return partRefused("signed: protocol: want [level, name]");
    if (pv != .array or pv.array.len != 2) return partRefused("signed: protocol: want [level, name]");
    const level = Value.intOf(pv.array[0]) orelse return partRefused("signed: protocol: want [level, name]");
    if (level < 0 or level > 2) return partRefused("signed: protocol: the level is 0, 1 or 2");
    const name = Value.str(pv.array[1]) orelse return partRefused("signed: protocol: want [level, name]");
    const key_id = Value.str(sig.get("keyID")) orelse return partRefused("signed: keyID: want text");
    const cv = sig.get("counterparty") orelse return partRefused("signed: counterparty: want \"anyone\" or 33 bytes");
    var counterparty: ?[]const u8 = null;
    if (Value.str(cv)) |t| {
        if (!std.mem.eql(u8, t, "anyone")) return partRefused("signed: counterparty: want \"anyone\" or 33 bytes");
    } else {
        const k = Value.bytesOf(cv) orelse return partRefused("signed: counterparty: want \"anyone\" or 33 bytes");
        if (!logm.isKey(k)) return partRefused("signed: counterparty is not a key");
        counterparty = k;
    }
    const der = Value.bytesOf(sig.get("signature")) orelse return partRefused("signed: signature: want bytes");
    return .{ .ok = .{ .sender = sender, .level = @intCast(level), .protocol = name, .key_id = key_id, .counterparty = counterparty, .signature = der } };
}

/// What the default door's signature signs: the dag-cbor of the payload.
pub fn signedData(a: std.mem.Allocator, payload: Value) ![]u8 {
    return cbor.encode(a, payload);
}

/// The default door's proof of a signature part (signedPart): counterparty anyone — verified with
/// public keys alone (bsvz ProtoWallet.anyone()); counterparty this instance's key (`identity`) — the
/// wallet derives the sender's key for this instance (getPublicKey, as the brc104 door asks it: `w`;
/// no signer: 401); any other counterparty: refused (it cannot be verified here). The protocol and key
/// ID by BRC-43, as bsvz checks them.
pub fn signed(a: std.mem.Allocator, w: ?Signer, identity: []const u8, part: SignedPart, payload: Value) !Verified {
    const data = try signedData(a, payload);
    const sender_key = bsvz.primitives.ec.PublicKey.fromSec1(part.sender) catch return refused(401, FAILED, "signed: the signature does not verify");
    const args: bsvz.wallet.proto_wallet.VerifySignatureArgs = .{ .protocol = .{ .security_level = part.level, .name = part.protocol }, .key_id = part.key_id, .counterparty = .{ .type_ = .other, .public_key = sender_key }, .for_self = false, .data = data, .signature = part.signature };
    if (part.counterparty) |cp| {
        if (!std.mem.eql(u8, cp, identity)) return refused(401, FAILED, "signed: the counterparty is another key (only anyone or this instance's key can be verified here)");
        const sg = w orelse return refused(401, FAILED, "signed: this host has no signer to derive the sender's key with");
        var failure: ?[]const u8 = null;
        const pw = signer.Wallet{ .key_ops = .{ .a = a, .signer = sg, .failure = &failure } };
        pw.verifySignature(a, args) catch |e| return switch (e) {
            error.OutOfMemory => e,
            error.InvalidSignature, error.InvalidEncoding => refused(401, FAILED, "signed: the signature does not verify"),
            else => refused(401, FAILED, "signed: the wallet derived no key for the sender"),
        };
        return .{ .ok = part.sender };
    }
    bsvz.wallet.proto_wallet.ProtoWallet.anyone().verifySignature(a, args) catch |e| return if (e == error.OutOfMemory) e else refused(401, FAILED, "signed: the signature does not verify");
    return .{ .ok = part.sender };
}

/// The default door's replay key: the CID of dag-cbor {scheme: "signed", sender, protocol: [level,
/// name], keyID, counterparty, data: signedData} — sender, protocol, key ID, counterparty and the
/// signed data; a re-encoded signature (another DER of the same) is the same request.
pub fn signedReplayKey(a: std.mem.Allocator, part: SignedPart, payload: Value) ![]u8 {
    var m = cbor.MapBuilder.init(a);
    try m.put("scheme", cbor.string("signed"));
    try m.put("sender", .{ .bytes = part.sender });
    const pv = try a.alloc(Value, 2);
    pv[0] = cbor.int(part.level);
    pv[1] = cbor.string(part.protocol);
    try m.put("protocol", .{ .array = pv });
    try m.put("keyID", cbor.string(part.key_id));
    try m.put("counterparty", if (part.counterparty) |k| Value{ .bytes = k } else cbor.string("anyone"));
    try m.put("data", .{ .bytes = try signedData(a, payload) });
    return cbor.cidOfValue(a, m.value());
}

// ---------------------------------------------------------------- the brc104 answer (plan-ka-brc104)

/// The host's signer of a brc104 request's answer (`brc104.sign`, wasm.zig): the call's dag-cbor in,
/// its answer or the host's failure text.
pub const AnswerSigner = struct {
    ctx: *anyopaque,
    call: *const fn (ctx: *anyopaque, a: std.mem.Allocator, req: []const u8) anyerror!PeerAnswer,
};
/// A peer's answer (`brc104.sign`, `chain.check`): the dag-cbor bytes, or the text it failed with.
pub const PeerAnswer = union(enum) { answer: []const u8, failed: []const u8 };

/// The signature part of the answer {status, headers, body} to the brc104 request `rec` (the record the
/// brc104 door built and proved: its signature part the gathered headers), made by the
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
    try p.put("scheme", cbor.string("brc104"));
    try p.put("version", cbor.string(version.?));
    try p.put("identityKey", .{ .bytes = id.? });
    try p.put("nonce", cbor.string(nonce.?));
    try p.put("yourNonce", cbor.string(peer_nonce));
    try p.put("requestId", sig.get("requestId").?);
    try p.put("signature", .{ .bytes = signature.? });
    return p.value();
}

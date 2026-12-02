// BRC-104's HTTP framing: the payload a request signs — @bsv/sdk's SimplifiedFetchTransport's —
// which the brc104 scheme checks (door.zig). The name is historical (the in-step authfetch is gone).
const std = @import("std");
const cbor = @import("cbor");
const Value = cbor.Value;

pub const AUTH_PROTOCOL = "auth message signature";
pub const NONCE_PROTOCOL = "server hmac";
pub const WELL_KNOWN = "/.well-known/auth";
pub const VERSION = "0.1";

pub const Header = struct { name: []const u8, value: []const u8 };

// ---------------------------------------------------------------- the HTTP framing (SimplifiedFetchTransport)

fn varint(w: *std.array_list.Managed(u8), v: u64) !void {
    if (v < 0xfd) {
        try w.append(@intCast(v));
    } else if (v <= 0xffff) {
        try w.append(0xfd);
        var b: [2]u8 = undefined;
        std.mem.writeInt(u16, &b, @intCast(v), .little);
        try w.appendSlice(&b);
    } else if (v <= 0xffff_ffff) {
        try w.append(0xfe);
        var b: [4]u8 = undefined;
        std.mem.writeInt(u32, &b, @intCast(v), .little);
        try w.appendSlice(&b);
    } else {
        try w.append(0xff);
        var b: [8]u8 = undefined;
        std.mem.writeInt(u64, &b, v, .little);
        try w.appendSlice(&b);
    }
}

fn writeField(w: *std.array_list.Managed(u8), s: []const u8) !void {
    if (s.len == 0) return varint(w, std.math.maxInt(u64)); // -1: absent
    try varint(w, s.len);
    try w.appendSlice(s);
}

pub fn lessHeader(_: void, x: Header, y: Header) bool {
    return std.mem.order(u8, x.name, y.name) == .lt;
}

/// Whether a request signs this header (BRC-104, SimplifiedFetchTransport): x-bsv-* but x-bsv-auth*
/// (the prefix without its dash, as @bsv/sdk and the Node host have it), content-type and
/// authorization; the name compared lower-cased. The one list: the signature's payload
/// (signedRequestHeaders) and the headers a request record keeps (log.zig keptRequest, WP-K10).
pub fn isSignedHeader(name: []const u8) bool {
    if (std.ascii.startsWithIgnoreCase(name, "x-bsv-auth")) return false;
    return std.ascii.startsWithIgnoreCase(name, "x-bsv-") or std.ascii.eqlIgnoreCase(name, "content-type") or std.ascii.eqlIgnoreCase(name, "authorization");
}

/// The headers a request signs (isSignedHeader): lower-cased, content-type its media type only, sorted.
fn signedRequestHeaders(a: std.mem.Allocator, headers: []const Header) ![]Header {
    var out = std.array_list.Managed(Header).init(a);
    for (headers) |h| {
        if (!isSignedHeader(h.name)) continue;
        const k = try std.ascii.allocLowerString(a, h.name);
        var v = h.value;
        if (std.mem.eql(u8, k, "content-type")) v = std.mem.trim(u8, v[0 .. std.mem.indexOfScalar(u8, v, ';') orelse v.len], " ");
        try out.append(.{ .name = k, .value = v });
    }
    std.mem.sort(Header, out.items, {}, lessHeader);
    return out.items;
}

/// The payload a request signs: requestId (32 bytes), method, path, query, the signed headers, the body.
pub fn requestPayload(a: std.mem.Allocator, request_id: []const u8, method: []const u8, path: []const u8, query: []const u8, headers: []const Header, body: []const u8) ![]u8 {
    var w = std.array_list.Managed(u8).init(a);
    try w.appendSlice(request_id);
    try varint(&w, method.len);
    try w.appendSlice(method);
    try writeField(&w, path);
    try writeField(&w, query);
    const signed = try signedRequestHeaders(a, headers);
    try varint(&w, signed.len);
    for (signed) |h| {
        try varint(&w, h.name.len);
        try w.appendSlice(h.name);
        try varint(&w, h.value.len);
        try w.appendSlice(h.value);
    }
    try writeField(&w, body);
    return w.toOwnedSlice();
}

pub fn headerOf(hs: []const Header, name: []const u8) ?[]const u8 {
    for (hs) |h| if (std.ascii.eqlIgnoreCase(h.name, name)) return h.value;
    return null;
}





/// A header map ({name: text}) as a list.
pub fn headerList(a: std.mem.Allocator, v: ?Value) ![]Header {
    const m = v orelse return &.{};
    if (m != .map) return &.{};
    var out = std.array_list.Managed(Header).init(a);
    for (m.map) |e| if (Value.str(e.value)) |s| try out.append(.{ .name = e.key, .value = s });
    return out.items;
}

test "authfetch: the request payload is SimplifiedFetchTransport's (lower-cased signed headers, sorted; an absent field is -1)" {
    var arena = std.heap.ArenaAllocator.init(std.testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    const rid = [_]u8{7} ** 32;
    const p = try requestPayload(a, &rid, "POST", "/a/sendMessage", "", &.{
        .{ .name = "Content-Type", .value = "application/cbor; charset=x" },
        .{ .name = "x-bsv-topic", .value = "t" },
        .{ .name = "x-bsv-auth-nonce", .value = "skipped" },
        .{ .name = "accept", .value = "skipped" },
    }, "hi");
    var want_ = std.array_list.Managed(u8).init(a);
    try want_.appendSlice(&rid);
    try want_.appendSlice(&.{4});
    try want_.appendSlice("POST");
    try want_.appendSlice(&.{14});
    try want_.appendSlice("/a/sendMessage");
    try want_.appendSlice(&.{ 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff }); // no query: -1
    try want_.appendSlice(&.{2});
    try want_.appendSlice(&.{12});
    try want_.appendSlice("content-type");
    try want_.appendSlice(&.{16});
    try want_.appendSlice("application/cbor");
    try want_.appendSlice(&.{11});
    try want_.appendSlice("x-bsv-topic");
    try want_.appendSlice(&.{1});
    try want_.appendSlice("t");
    try want_.appendSlice(&.{2});
    try want_.appendSlice("hi");
    try std.testing.expectEqualSlices(u8, want_.items, p);
}

test "authfetch (WP-K10): the one list — x-bsv-* but x-bsv-auth*, content-type, authorization; names compared lower-cased" {
    for ([_][]const u8{ "content-type", "Content-Type", "AUTHORIZATION", "authorization", "x-bsv-topic", "X-BSV-Foo", "x-bsv-payment" }) |n| try std.testing.expect(isSignedHeader(n));
    for ([_][]const u8{ "x-bsv-auth-nonce", "X-Bsv-Auth-Signature", "x-bsv-authz", "cookie", "user-agent", "accept", "accept-encoding", "x-topics", "x-aggregation", "if-none-match", "content-length", "x-bsv", "host" }) |n| try std.testing.expect(!isSignedHeader(n));
}

test "authfetch (WP-K10): the payload a request signs is the same over its headers and over the kept ones alone" {
    var arena = std.heap.ArenaAllocator.init(std.testing.allocator);
    defer arena.deinit();
    const a = arena.allocator();
    const rid = [_]u8{9} ** 32;
    const all = [_]Header{
        .{ .name = "Cookie", .value = "a=1" },
        .{ .name = "Content-Type", .value = "application/cbor; charset=x" },
        .{ .name = "x-bsv-auth-nonce", .value = "n" },
        .{ .name = "X-Bsv-Topic", .value = "t" },
        .{ .name = "accept", .value = "*/*" },
        .{ .name = "authorization", .value = "Bearer x" },
    };
    var kept = std.array_list.Managed(Header).init(a);
    for (all) |h| if (isSignedHeader(h.name)) try kept.append(.{ .name = try std.ascii.allocLowerString(a, h.name), .value = h.value });
    try std.testing.expectEqual(@as(usize, 3), kept.items.len);
    try std.testing.expectEqualSlices(u8, try requestPayload(a, &rid, "POST", "/x", "?q", &all, "b"), try requestPayload(a, &rid, "POST", "/x", "?q", kept.items, "b"));
}

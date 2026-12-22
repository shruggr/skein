//! The fixture app `updated`: one app in two versions, for an app updated in a running instance
//! (the update's `<app>/app` head moving to the next version's record). Built by `zig build bin`
//! into old/bin/updated.wasm and new/bin/updated.wasm (the two versions' app folders) and
//! broken/<name>.wasm (versions a thread the old one left cannot go on in); all committed. What
//! differs is told by the build option `version`:
//!
//!   old       the version a thread is left by
//!   new       the version after it: the class `rest` has a field more, with a default (`added`);
//!             the function `added` (a read row's)
//!   noclass   new, without the class `rest`
//!   nomethod  new, the class `rest` without the method `woken`
//!   nodefault new, the field `added` with no default
//!
//! Classes:
//!   rest    a request's: launches `gate`, waits on it (method `woken`); `woken` states the fact
//!           updated/woken {version, note: <the request's body, kept in the fields>, added} and
//!           answers the version
//!   gate    ends once the fact updated/open is there: looks, else launches `tick` and waits on it
//!   tick    done
//!   open    a request's: states updated/open
//!   listen  a request's: subscribes `heard` to updated/open
//!   heard   a firing: states updated/heard {version}
//!   version a request's: answers the version
//!   named   a request's: the named call updated.whoami under the name the body holds: answers what
//!           it answered, or 403 with the kernel's words
//! Functions: `pass` (a check), `whoami` (a call: the version), `added` (new; a read row's: the version).
const std = @import("std");
const cbor = @import("cbor");
const sk = @import("sk");
const Value = cbor.Value;

const Version = enum { old, new, noclass, nomethod, nodefault };
const version: Version = std.meta.stringToEnum(Version, @import("options").version).?;
const VERSION = @tagName(version);

const gate = sk.Class(None, .{ .start = look, .look = look });
const once = struct { // one step each
    const tick = sk.Class(None, .{ .start = tick_ });
    const open = sk.Class(None, .{ .start = open_ });
    const listen = sk.Class(None, .{ .start = listen_ });
    const heard = sk.Class(None, .{ .start = heard_ });
    const version_ = sk.Class(None, .{ .start = tell });
    const named = sk.Class(None, .{ .start = named_ });
};

const classes = if (version == .noclass)
    .{ .gate = gate, .tick = once.tick, .open = once.open, .listen = once.listen, .heard = once.heard, .version = once.version_, .named = once.named }
else
    .{ .rest = rest, .gate = gate, .tick = once.tick, .open = once.open, .listen = once.listen, .heard = once.heard, .version = once.version_, .named = once.named };

const rest = if (version == .nomethod)
    sk.Class(Rest, .{ .start = restStart, .other = woken })
else
    sk.Class(Rest, .{ .start = restStart, .woken = woken });

const functions = if (version == .old)
    .{ .pass = pass, .whoami = whoami }
else
    .{ .pass = pass, .whoami = whoami, .added = added };

pub fn main() u8 {
    return sk.program(.{ .classes = classes, .functions = functions });
}

const None = struct {};
const Rest = switch (version) {
    .old => struct { note: []const u8 },
    .nodefault => struct { note: []const u8, added: []const u8 },
    else => struct { note: []const u8, added: []const u8 = "default" },
};

fn restStart(f: *Rest, arr: sk.Arrival, s: *sk.Step) anyerror!sk.Next {
    f.note = arr.kind.request.body;
    return s.wait(&.{try s.launch("gate", Value.null)}, "woken");
}

fn woken(f: *Rest, _: sk.Arrival, s: *sk.Step) anyerror!sk.Next {
    var m = cbor.MapBuilder.init(s.a);
    try m.put("event", cbor.string("updated/woken"));
    try m.put("version", cbor.string(VERSION));
    try m.put("note", .{ .bytes = f.note });
    if (@hasField(Rest, "added")) try m.put("added", .{ .bytes = @field(f, "added") });
    _ = try s.state(m.value());
    return s.done(try text(s.a, 200, VERSION));
}

fn look(_: *None, _: sk.Arrival, s: *sk.Step) anyerror!sk.Next {
    var q = cbor.MapBuilder.init(s.a);
    try q.put("name", cbor.string("updated/open"));
    try q.put("latest", .{ .bool = true });
    if ((try s.facts(q.value())).array.len > 0) return s.done(Value.null);
    return s.wait(&.{try s.launch("tick", Value.null)}, "look");
}

fn tick_(_: *None, _: sk.Arrival, s: *sk.Step) anyerror!sk.Next {
    return s.done(Value.null);
}

fn open_(_: *None, _: sk.Arrival, s: *sk.Step) anyerror!sk.Next {
    var m = cbor.MapBuilder.init(s.a);
    try m.put("event", cbor.string("updated/open"));
    _ = try s.state(m.value());
    return s.done(try text(s.a, 200, "open"));
}

fn listen_(_: *None, _: sk.Arrival, s: *sk.Step) anyerror!sk.Next {
    try sk.on("updated/open", "heard");
    return s.done(try text(s.a, 200, "listening"));
}

fn heard_(_: *None, _: sk.Arrival, s: *sk.Step) anyerror!sk.Next {
    var m = cbor.MapBuilder.init(s.a);
    try m.put("event", cbor.string("updated/heard"));
    try m.put("version", cbor.string(VERSION));
    _ = try s.state(m.value());
    return s.done(Value.null);
}

fn tell(_: *None, _: sk.Arrival, s: *sk.Step) anyerror!sk.Next {
    return s.done(try text(s.a, 200, VERSION));
}

fn named_(_: *None, arr: sk.Arrival, s: *sk.Step) anyerror!sk.Next {
    const got = s.callAs("updated.whoami", arr.kind.request.body, Value.null) catch |e|
        return s.done(try text(s.a, 403, sk.errorText(e)));
    return s.done(try text(s.a, 200, Value.str(got) orelse return error.NoText));
}

fn pass(_: *sk.Check, _: sk.CheckInput) anyerror!sk.Verdict {
    return .{ .pass = null };
}

fn whoami(_: *sk.Call, _: Value) anyerror!Value {
    return cbor.string(VERSION);
}

fn added(r: *sk.Read, _: sk.Request) anyerror!Value {
    return text(r.a, 200, VERSION);
}

fn text(a: std.mem.Allocator, status: i64, body: []const u8) !Value {
    var m = cbor.MapBuilder.init(a);
    try m.put("status", cbor.int(status));
    try m.put("type", cbor.string("text/plain"));
    try m.put("body", .{ .bytes = body });
    return m.value();
}

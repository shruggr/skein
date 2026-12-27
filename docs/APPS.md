# Writing an app

This is the guide for writing a skein app: what an app is, its tree and manifest, its program, and how
to build, run and test it. It assumes the model in [MODEL.md](MODEL.md) (instances, facts, steps,
threads, checks). The kernel's exact records and imports are in
[`kernel-zig/README.md`](../kernel-zig/README.md). The SDK the examples use is
[skein-sdk](https://github.com/shruggr/skein-sdk), branch `rt-b`; its README lists its modules.

## 1. What an app is

An app is a folder: a manifest, `etc/app.json`, and one or more WebAssembly programs under `bin/`. An
instance installs apps from its image when it is made. Once installed, the app's files live in the
instance under the head `<app>/app`, and its routes are rows of the instance's route table.

A program is a plain `wasm32-wasi` module. It talks to the kernel only through the 21 imports of the
module `skein` (listed in the SDK's README) and the WASI clock and random functions. The kernel runs
the program for each thing the app is asked to do:

- a **check** on a request or a delivered fact: pass, or answer the request itself; writes nothing;
- a **step** of one of the app's threads: a method of one of its classes;
- a **read**: answer a read row's request, writes nothing;
- a **call**: a function another app calls in the same step.

Everything an app keeps is facts under its own name (`<app>/…`) and files under its own heads
(`<app>/<head>/…`).

## 2. The app tree and its manifest

```
names/
  etc/app.json        the manifest
  bin/names.wasm      a program
  (anything else)     files the app reads at run time, e.g. www/index.html
```

The install takes every regular file of the folder (a `.git` folder is skipped; a symbolic link inside
the folder refuses it). <!-- gohost/boot/source.go:93-145 -->

The worked app's manifest:

```json
{
  "kind": "app",
  "name": "names",
  "version": "0.1.0",
  "programs": { "names": "bin/names.wasm" },
  "routes": [
    { "kind": "request", "path": "/names/claim", "role": "anyone",
      "checks": ["names.free"], "handler": "names.claim" },
    { "kind": "read", "path": "/names/name/", "prefix": true, "role": "anyone",
      "handler": "names.lookup" }
  ]
}
```
<!-- built and run: the scratch app names (see §3), under skein a2d2cae -->

The fields. Any other field refuses the install. <!-- kernel-zig/src/boot_manifest.zig:233-255, 435-583 -->

- `kind`: `"app"`.
- `name`: the app's name, `[a-z0-9][a-z0-9_-]*`. Not `grants`, `main`, `root`, `user`, `anyone`,
  `routes` or `dispatch`. The name `kernel` is the kernel's own install.
- `version`: semver.
- `description`: optional text.
- `programs`: `{<program>: "bin/<x>.wasm"}`. The key is the program's name; a function of the app is
  named `<app>.<fn>` when the app has one program, and `<app>.<program>.<fn>` when it has several. The
  file must be in the tree.
- `types`: optional `["<x>", …]`: the type modules the app carries, each the file `bin/<x>.wasm` in the
  tree. The install puts each as a block; a row or a step names it by its hash (§4, "Request types").
- `roles`: optional `{<role>: "<what it may do>"}`. The roles the app declares. A row names one as
  `<app>.<role>`; root grants it to keys. Not `root`, `user` or `anyone`.
- `routes`: the app's rows (below).
- `config`: optional, any map. The app reads it at run time (§6).
- `provides`: optional interfaces the app serves to other apps:
  `[{interface: "<name>/<major>", functions: {<fn>: {writes: bool, args?, answer?}}}]`.
- `requires`: optional `["<name>/<major>"]`. The install is refused unless an installed app provides
  each one.
- `calls`: optional `{<app>: [<name>, …] | "*"}`: the names under which this app asks to call another
  app's functions (§8). The image's install grants them.
- `services`: optional, a list of kernel services the app needs: `"chain"` for the one app that hands
  the chain transactions, proofs and headers (the chain app, §10), `"signer"` for the one app that
  signs (§9). The image's install grants them.

### Rows

A row says which requests reach which function. Every row has a `kind` and a `handler`.

- `request`: `{kind, path, prefix?, role, door?, type?, checks?, handler}`. A request that may change
  state. The handler is a **class** of the app: the request starts a thread of it. `type` is the CID
  text of a type module (§4, "Request types").
- `read`: `{kind, path, prefix?, role, door?, handler}`. A request that changes nothing. The handler
  is a **read** function and answers at once. A read row has no checks.
- `event`: `{kind, name, checks?, handler}`. A chain fact the app subscribed to (§5, CHAIN.md). No
  role, no path, no door.

`door` names what reads the request and proves its sender (§4, "Doors"): `kernel.brc104` (a wallet's
BRC-104 request), `kernel.full` (the default, when the row names none), or `<app>.<fn>`, a door
function of an app's program.

`path` is the request's path (the `/@<handle>` mount, when there is one, is cut off first). An app's
own rows have paths under `/<app>` and event names under `<app>`; an image's own rows (§14) may take
any path. `prefix: true` makes the row match every path that starts with it. The row that matches is
the exact path if there is one, else the longest prefix.
<!-- kernel-zig/src/dispatch.zig:125-200, :301; boot_manifest.zig routeProblem -->

`role` is who may send:

- `anyone`: any request, whether its door proved a sender or not;
- `user`: a request whose door proved a sender;
- `root`: the instance's root;
- `<app>.<role>`: a key root granted that role.

A `request` row whose role is `anyone` must name at least one check: with no proven sender, something
must look at the content before it is admitted.

`checks` is a list of `<app>.<fn>`, run in order before the request is admitted (§4). A row may carry
other fields as settings of its own; the handler is handed the row. These keys refuse a row: `transport`,
`address`, `filters`, `filter`, `program`, `fn`, `sender`, `app`, `callback`, `answer`, `service`,
`recheck`.

## 3. The program, with the SDK

The SDK's `sk.program` reads what the kernel hands the program, finds the function, runs it and writes
the answer. The program lists its classes, and its functions in ONE table:

```zig
pub fn main() u8 {
    return sk.program(.{
        .classes = .{ .claim = sk.Class(None, .{ .start = claim }) },
        .functions = .{ .free = free, .lookup = lookup },
        // a function other apps call (§8) goes in the same table: .resolve = resolve
    });
}
```

The signatures:

```
class method:  fn (*F, sk.Arrival, *sk.Step) anyerror!sk.Next      F: the class's fields
check:         fn (*sk.Check, sk.CheckInput) anyerror!sk.Verdict
read:          fn (*sk.Read, sk.Request) anyerror!sk.Value
door:          fn (*sk.Door, sk.DoorInput) anyerror!sk.DoorAnswer
call:          fn (*sk.Call, sk.Value) anyerror!sk.Value
```

A function is found by its name however it is called: as a row's check, door or read handler, or by
another app (§8). It is handed the context and the input its own signature asks for. What it may write
is decided by how it was called, not by its kind: in a check, a door, a read and the calls made from
them the kernel refuses every write (§8).
<!-- skein-sdk lib/thread.zig:17-29 -->

Each function gets a **context** whose methods are the kernel calls it may make. A `Step` and a `Call`
may state facts, write files, launch threads and call other apps. A `Check` and a `Read` may only look:
they have no method that writes. Every context has `a` (an allocator for this run), `context()` and
`now()`.

A method is handed exactly three things: its routing (the class and method `sk.program` calls by name),
its input (the `sk.Arrival`) and its thread's fields. Whatever else it runs in, it asks for:

- `context()` answers an `sk.Context`. In a class method: `thread` (the thread's ID), `class`,
  `method`, `arrival` and `fields` as the method was handed them, and `self` (the instance's `handle`
  and `identity` key). In a call made from a step: `thread` and `self`. In a check, a read and their
  calls: `self` only (no step runs, so there is no thread).
- `now()` answers the time in milliseconds, read from the clock (§11).

A function that returns an error ends the run. For a step, the step fails: it is recorded as failed,
nothing it did lands, and the thread is over. `sk.report("why")` returns an error with your message.

### The worked app: a name register

`names` lets anyone claim a free name, first come first served, and read who holds it.

- `POST /names/claim` with `{"name": "alice"}`: the check `free` refuses a bad or taken name; the
  handler `claim` reads again, decides, and states the fact `names/name/alice`.
- `GET /names/name/alice`: the read `lookup` answers the fact, or 404.

The handler reads the name again because a check's pass holds only at the admitting step (MODEL.md,
"What a check's pass guarantees"). Two different requests for `alice` can both pass the check before
either handler runs. The first handler states the fact; the second reads it and answers 409. The
commit makes this safe: if the second handler's read and the first handler's write overlap, the second
write is refused and its step runs again on the new state.

`src/main.zig`:

```zig
const std = @import("std");
const cbor = @import("cbor");
const sk = @import("sk");
const dagjson = @import("dagjson");
const Value = cbor.Value;
const Allocator = std.mem.Allocator;

/// The class `claim` keeps no fields: it is done in its one step.
const None = struct {};

pub fn main() u8 {
    return sk.program(.{
        .classes = .{ .claim = sk.Class(None, .{ .start = claim }) },
        .functions = .{ .free = free, .lookup = lookup },
    });
}

/// A name: 1 to 32 of a-z, 0-9 and '-'.
pub fn valid(name: []const u8) bool {
    if (name.len == 0 or name.len > 32) return false;
    for (name) |ch| switch (ch) {
        'a'...'z', '0'...'9', '-' => {},
        else => return false,
    };
    return true;
}

/// The name a body {"name": "..."} asks for, or null.
fn nameOf(a: Allocator, body: []const u8) ?[]const u8 {
    const v = dagjson.decode(a, body) catch return null;
    const n = Value.str(v.get("name")) orelse return null;
    return if (valid(n)) n else null;
}

/// The fact's name for `name`.
fn factName(a: Allocator, name: []const u8) ![]const u8 {
    return std.mem.concat(a, u8, &.{ "names/name/", name });
}

/// The latest content stated under the fact's name, or null. `c` is any context with `facts`.
fn holder(c: anytype, name: []const u8) !?Value {
    var q = cbor.MapBuilder.init(c.a);
    try q.put("name", cbor.string(try factName(c.a, name)));
    try q.put("latest", .{ .bool = true });
    const rows = try c.facts(q.value());
    if (rows != .array or rows.array.len == 0) return null;
    return rows.array[0].get("record");
}

/// An HTTP answer: {status, type, body}.
fn answer(a: Allocator, status: i128, body: Value) !Value {
    var m = cbor.MapBuilder.init(a);
    try m.put("status", cbor.int(status));
    try m.put("type", cbor.string("application/json"));
    try m.put("body", .{ .bytes = try dagjson.encode(a, body) });
    return m.value();
}

/// The row's check: a valid name nobody holds. Its reads hold only at the admitting step.
fn free(c: *sk.Check, in: sk.CheckInput) anyerror!sk.Verdict {
    const name = nameOf(c.a, in.body) orelse
        return .{ .refuse = .{ .status = 400, .code = "ERR_NAME", .reason = "want a JSON body {\"name\": \"<1-32 of a-z, 0-9, ->\"}" } };
    if (try holder(c, name) != null)
        return .{ .refuse = .{ .status = 409, .code = "ERR_TAKEN", .reason = "the name is taken" } };
    return .{ .pass = cbor.string(name) };
}

/// The handler: a later step than the check. It reads the name again and decides here.
fn claim(_: *None, arr: sk.Arrival, s: *sk.Step) anyerror!sk.Next {
    const req = arr.kind.request;
    const name = Value.str(req.passed[0]).?; // what the check saw: a valid name
    var out = cbor.MapBuilder.init(s.a);
    try out.put("name", cbor.string(name));
    if (try holder(s, name) != null) {
        try out.put("error", cbor.string("the name is taken"));
        return s.done(try answer(s.a, 409, out.value()));
    }
    var f = cbor.MapBuilder.init(s.a);
    try f.put("event", cbor.string(try factName(s.a, name)));
    try f.put("name", cbor.string(name));
    const at = s.now();
    try f.put("at", cbor.int(at));
    _ = try s.state(f.value());
    try out.put("at", cbor.int(at));
    return s.done(try answer(s.a, 200, out.value()));
}

/// The read row (prefix /names/name/): the name's fact, or 404. It writes nothing.
fn lookup(r: *sk.Read, req: sk.Request) anyerror!Value {
    const name = req.path["/names/name/".len..];
    var out = cbor.MapBuilder.init(r.a);
    try out.put("name", cbor.string(name));
    if (!valid(name)) return answer(r.a, 404, out.value());
    const rec = try holder(r, name) orelse return answer(r.a, 404, out.value());
    return answer(r.a, 200, rec);
}

test "a name is 1 to 32 of a-z, 0-9 and -" {
    try std.testing.expect(valid("alice-2"));
    try std.testing.expect(!valid(""));
    try std.testing.expect(!valid("Alice"));
    try std.testing.expect(!valid("a" ** 33));
}
```
<!-- built (zig 0.16.0, wasm32-wasi, ReleaseSafe) and its test run against skein-sdk rt-b feb012c; run
under skein a2d2cae with the quick start of README.md: claim 200, the same name again 409 ERR_TAKEN,
a bad name 400 ERR_NAME, lookup 200 and 404 -->

Its build files are in §13.

## 4. Checks and handlers

### Checks

A check is handed `sk.CheckInput`: the request's `method`, `path`, `query`, `headers`, `body` and
`sender` (null when unsigned), and the `row`. For a delivered fact (§5) it gets `firing` and `sender`
instead of the request's fields. It answers:

- `.{ .pass = value }`: the value (or null) is handed to the handler in `passed`, one entry per check in
  row order; or
- `.{ .response = value }`: the check answers the request itself. `value` is `{status, type?,
  headers?, body}`, the shape a handler's answer has; the client gets it as it is, the kernel adds
  nothing. Nothing is written; the same request sent again meets the checks again; or
- `.{ .refuse = .{ .status, .code, .reason } }`: the SDK's standard error, for a check with no shape of
  its own (`sk.Refuse.response`): the client gets that status and
  `{"status":"error","code":"…","description":"…"}` (`application/json`), the shape of the kernel's own
  refusals. Nothing is written.

A check runs before the request is admitted and may run more than once: if a fact it read changes before
the admitting step is written, the checks run again. Keep checks free of anything but looking.

### Handlers

A request row's handler is a class. Its `start` runs as the thread's first step, after the admitting
step, with `arr.kind.request`: the same fields as the check's input plus `passed` (what the checks
handed on) and `id` (the stored request's ID). For a delivered fact it gets `arr.kind.firing` instead
(§5). The time is `s.now()` (§11).

The thread's `done` value is the HTTP answer: `{status, type?, headers?, body}` with `body` as bytes or
text. A thread that fails answers 500 with its error message. A done value that is not an answer
answers 500.
<!-- kernel-zig/src/scheduler.zig:200-237, 1674-1686 -->

A request is unsigned or signed. An unsigned request is identified by its content (the record its
door stored, its body mapped by the row's type): the same request sent again is the same thread and
gets the same answer, and is handled once. A request whose door proved a sender (`kernel.brc104` or
`kernel.full`) is admitted once; sending the same signed request again is refused `409
ERR_REPLAYED`. `sender` names the proven key and, as `scheme`, the door that proved it.

### Doors

A row names its door (`door`); a row that names none has the kernel's default door. The host hands
every request whole (method, path, query, every header lower-cased, `host` among them, the body); the
door decides what is stored and who sent it, before the role, the type and the checks.

- `kernel.full` (default): the request whole. A signature part `{sender: bytes(33), protocol:
  [level, name], keyID: text, counterparty: "anyone" | bytes(33), signature: DER}` over the dag-cbor
  of `{method, path, query, headers, body}` proves the sender: counterparty `anyone` with public keys
  alone, counterparty this instance's identity key through the instance's wallet; another
  counterparty `401`, a malformed part `400`. No part: no sender.
- `kernel.brc104`: the request's `x-bsv-auth-*` headers read by the kernel; the request stored with
  its signed headers only; the session and signature checked (HOST.md); the answer signed.
- `<app>.<fn>`: a door function of the app's program (in `sk.program`'s `.functions`, signature
  `fn (d: *sk.Door, in: sk.DoorInput) anyerror!sk.DoorAnswer`). It runs as a check runs
  (deterministic, writes nothing, no wallet), is handed `{request, signature?, row}` (the request as it
  arrived) and answers `.{ .admit = .{ .request, .identity } }` (the request to store, and the sender
  it proves, if any) or `.{ .refuse = … }`. `sk.doors.noHeaders` is one the SDK provides: the request
  with no headers and no sender, for requests the host produces (the chain app's `chain.noHeaders`).

A signature the row's door does not prove gives no sender, and the role decides.

### Request types

A request row may name a **type**: `"type": "<CID text>"`, the hash (raw CID) of a type module the
instance holds, usually one the app carries in `types`. A type module is a wasm module with two
operations: `map` takes a body apart into a stored form and blocks, and `hydrate` gives the body back
from them, with the body resolved (an **object**) and the IDs it resolved. On such a row:

1. Before the checks, the kernel maps the request's body with the type. A body the type cannot map is
   refused with the type's own status, code and description. Then it hydrates what `map` answered,
   for the object and its IDs. The kernel does not compare the bytes `hydrate` gives with the body:
   that a type gives back what it mapped is the type module's own test (a bundle trusts the code it
   is packaged with). A stored form may link a hash that names no block (a BUMP's sibling hash): such
   a link is not handed to `hydrate`, and is no fault by itself.
2. The stored request holds the stored form as its body; its blocks are stored with the admitting
   step, and the door names the type.
3. The checks and the handler are handed the object as `body`, and `ids`. A step can state any of
   those IDs with `s.stateId`. Reading the admitting step later (§5) hands the object again.

A function declares the body it takes by its parameter: `sk.CheckInputOf(sk.Value)`,
`sk.ArrivalOf(sk.Value)` (or a struct the fields codec decodes the object into). `sk.CheckInput` and
`sk.Arrival` take bytes, for a row with no type. A type is opt-in: a row with no type is handed the
body's bytes as sent.

The kernel holds no list of types. Any app can write one with the SDK's `types` module and ship it in
its tree. The SDK carries the BRC-33 type (a messagebox send), built as `brc33.wasm` and named by
`brc33_name`, and the BEEF type (§10), built as `beef.wasm` and named by `beef_name`. A type module runs like a check, on its own fuel (`callFuelLimit`), with `input` as its
only import: it reads nothing else and writes nothing.
<!-- kernel-zig/src/types.zig; scheduler.zig typedAdmit, handOut; skein-sdk lib/types.zig, lib/brc33.zig -->

### Read rows

A read function gets `sk.Request` (no `passed`, no `id`) and `r.row`, and answers `{status, type?,
headers?, body}` directly. It writes nothing. To serve static files from the app's tree, the SDK module
`files` answers a read row from a folder: `files.serve(r, r.row, req, "<app>/app", files.rowOptions(r.row))`,
with the row's own settings `root` (the folder under the tree, e.g. `"www"`) and `index`.
<!-- skein-sdk lib/files.zig:1-30, :108 -->

A read row's answer goes back plain: a read is not a thread, so no step signs it. A BRC-104 client
library takes a plain answer as an error. A route such clients call is therefore a request row with a
handler: its answer is the thread's, signed for the client in the thread's ending step
([HOST.md](HOST.md), "Requests and answers").

## 5. Facts, `on` and subscriptions

### Stating facts

`s.state(fact)` states a fact. `fact` is a map `{event: "<name>", …fields}`; the name is under the
app's own name (`names/name/alice`), a slash path with no empty segment, no space and no NUL. The
content stored is the map without `event`. It returns the content's ID.

`s.stateId(name, id)` states, under a name of the app's, an ID the step was handed (the request's or
firing's `id`, the `ids` a typed request or a typed fact handed, a `facts` row's `id`, what the step
stated). Nothing is copied.

`s.stateTyped(name, type, bytes)` states a **typed fact**: the bytes mapped by the type module `type`
(its binary CID). The kernel maps them, checks that hydrating gives the bytes back, stores the blocks
and states the stored form under `name`. It returns the stored form's ID. A `facts` read of the fact
hands the type's object as `record`, with `ids`; so does the firing of an `on` subscriber of the
fact's name in the instance. A type's refusal or fault fails the call.

Facts land with the step or not at all.
<!-- kernel-zig/src/scheduler.zig:3256-3295 -->

### Looking facts up

`c.facts(query)` works in every context. The query is a map:

- `name`: exactly this name; or `prefix`: every name starting with it;
- `after`: only versions after this `{tick, i}`;
- `limit`: at most this many rows;
- `latest`: `true` for only each name's latest statement.

It answers rows `[{name, version: {tick, i}, record, id}]`, newest last. In a step, the facts the step
stated so far are included. Every fact a step or check looks up is part of what its write is held to.
<!-- skein-sdk lib/thread.zig:199-206 -->

Today an app may look up any fact of its own instance, including `kernel/…` names and other apps'
facts. Whether that stays is open (README, "State of things").

### Reading a step: from a fact to its cause

The kernel states every step under `kernel/step` and `kernel/thread/<its thread>`. A row of either
hands the whole step in its `record` (`sk.stepRecordOf` decodes it into an `sk.StepRecord`):

- `tick`, `parent` (null for the first step), `thread`;
- `at`: the time of the call that made it (ms); `fuel`: what its code used;
- `arrival`: what it ran on, as its handler was handed it: `request` (an admitting step's: method,
  path, query, headers, body, its proven `sender`), `firing` (a delivery's), `answer` (the chain's
  status record), `image` (the first step's), `due` (a due call's "continue now") or `continuation`
  (the outcomes of the threads it waited for);
- `facts`: what it stated, `[{name, id}]`; `ended`; `client`: the answer a request thread's ending
  step gave its client.

What the door's checks passed and the kernel's own bookkeeping are not in it. A `kernel/thread/<T>` row
at a place above 0 is the step that opened T (or woke it); its record is T's opening (`sk.openingOf`:
its `firing` or `launched` value, or, for a step's request (§7), the opening alone: its `arrival` names
the request's stored record and its `cause` the step that made it).

The walk from any fact to the request that caused it, in a step, a check or a read:

```zig
const row = (try s.facts(q)).array[0];                         // any fact: its version {tick, i}
const tick: i64 = @intCast(Value.intOf(row.get("version").?.get("tick")).?);
const step = try sk.stepRecordOf(a, (try s.facts(try sk.stepQuery(a, tick))).array[0].get("record").?);
const first = (try s.facts(try sk.threadQuery(a, step.thread))).array[0];
const made = try sk.stepRecordOf(a, first.get("record").?);   // a request thread's admitting step
const req = made.arrival.request;                             // req.sender, req.body; step.at
```

`sk.stepQuery(a, tick)` is `{name: "kernel/step", after: {tick, i: -1}, limit: 1}`: the step at that
tick. `sk.threadQuery(a, t)` is `{name: "kernel/thread/<t>", limit: 1}`: the thread's first row.
A step's request thread (§7) starts with the marker its maker stated (a row at a place above 0, the
opening); its admitting step is the row after it: `sk.threadQueryAfter(a, t, first.get("version").?)`
is `{name: "kernel/thread/<t>", after: <that version>, limit: 1}`, and that step's `arrival.request`
is the request as its handler was handed it, with no `sender`.
`sender` is the key the row's door proved (a BRC-104 request's identity key, a signature part's
sender, an app door's identity); an unsigned request has none. A step exists only because the kernel admitted what arrived,
so what the walk finds is what the kernel checked.
<!-- skein-sdk lib/thread.zig StepRecord, stepRecordOf, stepQuery, threadQuery; kernel-zig/src/scheduler.zig factView -->

### `on`: a fact starts a thread

`sk.on(name, class)` in a step: from then on, each statement of exactly `name` starts a thread of
`class` (one of this app's classes) with `arr.kind.firing = {name, record, id}`. `sk.off(name, class)`
ends it. The subscription lands with the step. Any fact of the instance may be named, `kernel/…` ones
included: this is how an app hears a transaction's status (§10).
<!-- skein-sdk lib/sk.zig:151-165 -->

### Subscribing to another instance's fact

An app follows a fact of another instance with `sk.subscribe(a, source, fact, route)` in a step:
`source` the other instance's handle, `fact` the fact's full name, `route` the path of one of the app's
`request` rows. It is a request to the host's service `sub` (§12); `sk.unsubscribe` with the same
arguments ends it.

When the fact changes, the host hands the subscriber the fact itself: its name, version and content.
The kernel passes it in as a request to the row at `route`, and it is accepted or refused as a request
is:

1. the row: the `request` row that path matches (§2), else `404`;
2. bookkeeping that proves nothing about the fact: the subscription is live, else `403
   ERR_NOT_SUBSCRIBED`; the version is newer than the last one this row took, else `409
   ERR_NOT_NEWER`;
3. the door the row names: if the fact is a request record, the door proves its sender as it proves a
   request's (the default door: its signature part, counterparty `anyone` or this instance's key,
   else `401`); a proven record is admitted once in this instance, and `409 ERR_REPLAYED` after that.
   The record is kept as delivered. Any other fact has no sender;
4. the row's role: `anyone` takes a fact with no sender, and such a row names at least one check, as
   every `anyone` request row does; any other role needs a sender who holds it (`401` with no sender,
   `403` when the sender does not hold it);
5. the row's checks, each handed `in.firing = {name: <route>, record: {source, name, version, cid,
   record}, sender}` and `in.sender`;
6. admitted: the handler's thread starts with `arr.kind.firing`, the same `name`, `record` and `sender`,
   plus `passed` and `id`.

A new subscription is handed the fact's latest version; after that, each change is delivered once,
when it happens. Every answered refusal, and a check's own answer, ends that delivery; the next change is delivered when it
happens. No order is promised: an older version arriving after a newer one was taken is refused `409`.
A typed fact delivered to another instance is handed as its stored form, not hydrated.

After a crash, skein's host may offer a version it already offered once more (MODEL.md,
"Subscriptions"): a taken one is refused `409`, a refused one meets the door and the row's checks again.

A subscription to a chain fact (`source` `"chain"`) is to an `event` row instead, named by `route`; its
checks get `in.firing = {name, record}` and no door applies (CHAIN.md, "Subject to change").

`facts` cannot read another instance: its only `source` is `"chain"` (CHAIN.md), and any other source
is refused as a malformed query.
<!-- kernel-zig/src/scheduler.zig (openDoor, enterSub, checkArg, the firing); program.zig:150-165; skein-sdk lib/thread.zig Firing, checkInputOf; lib/sk.zig subscribe
(skein 7b884db, skein-sdk a14d9db) -->

## 6. Files

A path's first part names a head: `<app>/<head>/<file path>`. The app's installed tree is the head
`<app>/app`: `names/app/etc/app.json` is its manifest.

- `c.read(path)` → the file's bytes, or null. Every context.
- `c.list(dir)` → `[{name, kind: file | dir, size}]`, or null. Every context.
- `s.write(path, bytes)` and `s.remove(path)`: in a step or a call, only under the app's own name and
  never under `<app>/app`. The folders are made as needed. The files land with the step.

Each part of a path is at most 255 bytes, not empty, `.` or `..`, and has no NUL.
<!-- kernel-zig/src/scheduler.zig:3109; skein-sdk lib/thread.zig:207-229 -->

An app reads its own `config` from its installed manifest: `app.manifestOf(c, "<app>")` (SDK module
`app`) answers the manifest, and `.get("config")` its config.
<!-- skein-sdk lib/app.zig:18-26; skein-onboard src/main.zig:134-138 -->

## 7. Launching threads and waiting

A step can start other threads of the app and wait for them:

```zig
const t = try s.launch("worker", .{ .job = 7 });  // a thread of class `worker`, its start gets {launched: {value}}
return s.wait(&.{t}, "collect");                   // when every named thread has ended, `collect` runs
```

```zig
fn collect(f: *Fields, arr: sk.Arrival, s: *sk.Step) anyerror!sk.Next {
    for (arr.kind.continuation.outcomes) |o| switch (o) {
        .value => |v| ..., // the thread's done value
        .failed => |x| ..., // x.kind, x.message
    };
    return s.done(...);
}
```

The launched thread's `start` runs as its own step after this step's write lands. The class's fields
`F` are a Zig struct carried from method to method; the SDK encodes them as dag-cbor (booleans,
integers, byte slices, arrays, optionals, structs, enums, tagged unions, `sk.ThreadId`, `cbor.Value`).
They start zeroed.
<!-- skein-sdk lib/thread.zig:157-177, 259-291; lib/fields.zig:1-17 -->

**A step's request.** A step may also make a request to a route of its own instance, and wait for it
as for a launched thread:

```zig
const t = try s.request(.{ .path = "/overlay/submit", .headers = &.{.{ .name = "x-topics", .value = "[\"tm_demo\"]" }}, .body = body });
return s.wait(&.{t}, "submitted");
```

`sk.Outgoing` is the request as it is stored: `method` (`POST`), `path`, `query`, `headers` and
`body`. On a row that names a type, `body` is the type's stored form (for a BEEF, §10's
`subjectEnvelope`); else `.{ .bytes = … }`. No door runs, so the request has no sender: only a row of
role `anyone` (or a role it does not need a sender for) admits it; `user` and `root` rows answer `401`.
Every link in it must be an ID the step was handed (as for `stateId`); else `request` fails.

The request is its own thread, the step's own (two alike are two threads). Its first step admits it
as a request from outside is admitted: the row, the role, the body read back by the row's type, the
checks; the row's handler runs next. The outcome the waiting step gets is the handler's done value
(its answer), or the answer that turned the request away (`{status, type, headers, body}`: the
kernel's refusal, or a check's response as it is), recorded as the thread's end. A check, a read and
a door cannot make a request.

A request thread may wait too: its client gets the answer when the thread is done. Skein's host holds
the client until then by default; a host started with `-answer-wait` set answers `504 ERR_TIMEOUT` past
it, and the thread goes on (HOST.md).

**When the app is updated.** A thread holds its program's name, and each step runs the program the
installed app lists under that name at that step. So a thread the old version left at rest goes on in
the new one, with the fields the old one wrote. That is the new version's to take:

- A field it adds needs a default (`added: []const u8 = ""`) or must be optional: a thread that has
  none gets that. A field it drops is ignored. A field with no default, or of another type, fails the
  step: `the thread's fields do not decode as the class's`.
- Keep the names of its programs and classes, and of the methods threads wait on, while threads may
  rest on them. A name that is gone fails the step (`no such function`, `no class … in this program`,
  `the class has no method …`).
- Facts the old version stated stay as they are; the new one reads them too.

A failed step ends the thread as any failure does: nothing lands, and what waits on it gets `failed`.
<!-- kernel-zig/src/scheduler.zig programOf; skein-sdk lib/fields.zig fromValue, lib/thread.zig Class.run -->

## 8. Calling other apps

`c.call("<app>.<fn>", arg)` runs another app's function inside this step and answers its value. Any
function of its table may be called, a check, a door or a read included: it is handed `arg` as its
own type takes it (a check's input, a door's, a read's request, or the value) and answers what its
type answers (a verdict, a door's answer, a value). What the callee states and writes lands with the
caller's step, under the callee's own name. A call made from a check, a door or a read cannot write
either. A call made from a step may make a request (`c.request`, §7) as the step does.

`c.callAs("<app>.<fn>", name, arg)` makes the call under a **name**: the kernel runs it only if root
granted this app the right to call that app under that name (or under `*`). The callee sees the checked
name as `c.as`. An app asks for its names in its manifest's `calls`, and the image's install grants
them. A call with no name needs no grant.
<!-- kernel-zig/src/grants.zig:122-126; scheduler.zig:3475-3505 -->

Calls nest at most 8 deep. A call name is 1 to 256 bytes. A program's output (its answer, and what it
prints) is at most 64 MiB.
<!-- kernel-zig/src/scheduler.zig:135 MAX_CALL_DEPTH, :146 CALL_OUTPUT_LIMIT; program.zig:511
STEP_OUTPUT_LIMIT; grants.zig:64 MAX_NAME -->

## 9. Keys: the signing thread

An app never holds a key. The instance has one identity key (`(try s.context()).self.identity` is its public key).
Every operation with a private key is a **signing thread** that asks the instance's wallet.

Only one app may start signing threads: the signer app ([skein-signer](https://github.com/shruggr/skein-signer)),
which holds the kernel service `signer`. Every other app asks it, through the SDK module `signer`:

```zig
// in a step: launch the key operation, then wait for it
const t = try signer.launch(s, try signer.encode(a, request));   // request: a signer.Request
return s.wait(&.{t}, "signed");

// the method the wait names
fn signed(f: *F, arr: sk.Arrival, s: *sk.Step) anyerror!sk.Next {
    switch (signer.outcome(arr.kind.continuation.outcomes[0])) {
        .ok => |x| ..., // x.body: the DER signature, the key, the ciphertext, …; x.check
        .failed => |why| ...,
    }
}
```
<!-- skein-sdk lib/signer.zig:1-30, :115-170; skein-onboard src/main.zig:426-492 -->

`signer.Request` is a BRC-100 request: `op` one of `get_public_key` (8), `encrypt` (11), `decrypt` (12),
`create_hmac` (13), `create_signature` (15), with `level`, `protocol`, `key_id`, `counterparty`, and
`data` or `hash`. Verifying (signatures, HMACs) needs no key: do it in the app.

The signer app serves a request by its **purpose**, its level and protocol: level 0 and the identity key
need no name; level 1 is the name `1/<protocol>`, level 2 `2/<protocol>`. An app asks for its names in
`calls`, for example `"calls": {"signer": ["2/certificate signature"]}`, and the image installs the
signer app beside it.

The signing thread's answer is checked by the kernel where it can be (a signature against the
instance's key: `check` is `"verified"`); what cannot be checked is recorded as the wallet's answer
(`"host"`). Encryption is deterministic for a given step.

## 10. The chain

The chain is reached through the CHAIN APP (app name `chain`, repo skein-chain), installed before the
apps that use it. It alone holds the kernel service `chain`.

The chain service has submit. That is the one and only call. When an app submits a BEEF and the chain
passes it, the instance announces each transaction of the BEEF on its chain, with the raw transaction
as the body: `chain/tx/<txid hex>` (display order) = the transaction. Every later update to that
transaction flows back into the instance. From an instance's standpoint, that is all there is: there
is no separate follow. An app submits a BEEF one of two ways, and the result is the same:

- name the chain app's check `chain.beef` in a request row's `checks`. The row names the BEEF type
  (`"type"`: the CID of the SDK's `beef.wasm`, which the app carries in `types`): the body is mapped
  by it at entry, and the checks after it and the handler get `body` as the BEEF object
  (`sk.CheckInputOf(sk.Value)`, `sk.ArrivalOf(sk.Value)`; read it with `chain.record.Object.decode`).
  Its entry in `passed` is the chain's pass: `sk.Passed.of(req.passed[i])` gives `{txid}` (32 bytes,
  internal order). A refusal from the chain is the request's refusal. The admitting step states the
  transactions.
- or, from a step, call the chain app's function `chain.beef` (the app's manifest `calls`:
  `{"chain": ["beef"]}`) with `{body: <the BEEF object>}`: `{pass: {txid}}` or `{response}` (the
  standard error). That step states the transactions; what the chain would record lands with it, or
  not at all.
<!-- kernel-zig/test/call/beefsdk (an SDK app on such a row); kernel-zig/test/call/txstatus;
skein-sdk lib/thread.zig Passed.of, chain/src/record.zig Object -->

The updates, each stated by the chain app only when it changes: `chain/tx/<txid hex>` zeros when the
transaction is rejected, the transaction again when a later proof shows that wrong;
`chain/proof/<txid hex>` the BUMP when it is proven, zeros when its block is no longer on the active
chain (the transaction stays); `chain/spend/<txid hex>.<vout>` when a spend of an output is proven.
`sk.on("chain/tx/<txid hex>", "<class>")` (or `chain/proof/…`, `chain/spend/…`) starts a thread on
each version. A BEEF of a held transaction is built when needed with the SDK's `chain.held.beefOf`
(the transaction with its BUMP, or unproven with its parents back to proven ones); none is stored.

To hand a BEEF a row of the BEEF type took on to a route of the same instance (§7), the request's body
is a stored form, not the BEEF's bytes: `obj.subjectEnvelope(a, ids[0], txid)` (`chain.record`), the
envelope `{form: "subject", beef: <the pointer record>, txid, subject}` over the same pointer record
(`ids[0]`, handed with the object) about one transaction the BEEF carries. The route's type reads it
back to that transaction's BEEF, so its checks (`chain.beef` among them) see one transaction. Over a BEEF
the type stored as V1, there is no Subject BEEF: the route's read back fails (`500 ERR_CHECK`).

[CHAIN.md](CHAIN.md) has the details.

## 11. Time, randomness and fuel

- `s.now()` (every context has it): the time in milliseconds, read from the WASI clock. The clock
  reads the time of the call that runs the step (or the check, or the read) plus the fuel spent so far
  in nanoseconds, and never the same value twice. Nothing handed to a method holds a time.
- `s.random(buf)` (or the WASI random function): bytes seeded by the thread and its step before. A rerun
  draws the same; anyone holding the instance can compute them. Do not use them as secrets.
- Fuel: a step may run 10^12 wasm instructions, a check or a read 10^10, unless the image's `defaults`
  set `fuelPerStep` or `callFuelLimit`. A step that runs out fails (`cant-do`).
<!-- kernel-zig/src/scheduler.zig:109-132; kernel-zig/README.md:215-237 -->

## 12. Host services

`sk.srv(a, service, path, record)` in a step states the fact `kernel/srv/<service>/<path>`
`{from: <this app>, request: record}`. A host that has a service of that name acts on it; one that does
not ignores it. There is no answer. Skein's host runs one service, `sub` (subscriptions, §5).
<!-- skein-sdk lib/sk.zig:95-105; kernel-zig/src/scheduler.zig:3295-3310 -->

## 13. Building

Zig 0.16.0. `build.zig.zon` (the SDK by a relative path to a local skein-sdk clone on branch `rt-b`;
`zig build` prints the `fingerprint` to put in on its first run):

```zig
.{
    .name = .names,
    .version = "0.1.0",
    .minimum_zig_version = "0.16.0",
    .fingerprint = 0xf2334940e0db1507,
    .dependencies = .{
        .skein_sdk = .{ .path = "../skein-sdk" },
    },
    .paths = .{ "build.zig", "build.zig.zon", "src", "bin", "etc" },
}
```

`build.zig`:

```zig
const std = @import("std");

pub fn build(b: *std.Build) void {
    const wasi = b.resolveTargetQuery(.{ .cpu_arch = .wasm32, .os_tag = .wasi });
    const exe = b.addExecutable(.{ .name = "names", .root_module = module(b, wasi, .ReleaseSafe, true) });
    b.installArtifact(exe);

    // `zig build bin`: the module written into the app tree, bin/names.wasm.
    const bin = b.addUpdateSourceFiles();
    bin.addCopyFileToSource(exe.getEmittedBin(), "bin/names.wasm");
    b.step("bin", "write bin/names.wasm").dependOn(&bin.step);

    // `zig build dist`: zig-out/dist/names, the clean app folder an image installs.
    const dist = b.step("dist", "zig-out/dist/names: etc/app.json and bin/names.wasm");
    dist.dependOn(&b.addInstallFile(b.path("etc/app.json"), "dist/names/etc/app.json").step);
    dist.dependOn(&b.addInstallFile(b.path("bin/names.wasm"), "dist/names/bin/names.wasm").step);

    // `zig build test`: the pure parts, natively.
    const tests = b.addTest(.{ .root_module = module(b, b.standardTargetOptions(.{}), .Debug, false) });
    b.step("test", "native tests").dependOn(&b.addRunArtifact(tests).step);
}

fn module(b: *std.Build, t: std.Build.ResolvedTarget, o: std.builtin.OptimizeMode, strip: bool) *std.Build.Module {
    const sdk = b.dependency("skein_sdk", .{ .target = t, .optimize = o, .wallet = false, .chain = false });
    return b.createModule(.{
        .root_source_file = b.path("src/main.zig"),
        .target = t,
        .optimize = o,
        .strip = strip,
        .imports = &.{
            .{ .name = "cbor", .module = sdk.module("cbor") },
            .{ .name = "sk", .module = sdk.module("sk") },
            .{ .name = "dagjson", .module = sdk.module("dagjson") },
        },
    });
}
```
<!-- the scratch app's build files, built as shown -->

```
zig build bin     # bin/names.wasm
zig build dist    # zig-out/dist/names/{etc/app.json, bin/names.wasm}
zig build test    # the native tests
```

`.wallet = false, .chain = false` leaves the SDK's wallet and chain modules out of the build. An app that
signs adds the SDK module `signer` to its imports (and `brc100` comes with it); one that serves files
adds `files`; one that reads its config adds `app`; one that parses a BEEF drops `.chain = false` and
adds `chain`.

## 14. The image, and running the app

An app runs in an instance, and an instance is made from an **image**: a folder with

```
etc/routes.json   required: the instance's first rows (root's kernel operations, the claim row and
                  the BRC-104 handshake row)
etc/config.json   optional: {defaults?: {<name>: "<text>"}, grants?: {<role>: [<key hex>]}}
etc/apps.json     optional: {install: [<app folder>, …], routes?: [<rows>]}
etc/kernel.wasm   optional: the kernel the instance starts with
```

For an app's own image, copy `etc/routes.json` from skein's `images/default`, write `etc/config.json`
as `{}`, and list the app in `etc/apps.json`:

```json
{
  "install": ["../zig-out/dist/names"]
}
```

`install` entries are folders, relative to the image (`..` and `../<dir>` reach beside it), installed in
order. `routes` are rows of the image's own, added after the apps; they may take any path and name any
installed app's functions. An image holds no `bin/`. See [`images/README.md`](../images/README.md).
<!-- kernel-zig/src/boot_rules.zig:320-372; skein-onboard image/etc/apps.json -->

Then run skein's host with the image and ask its host instance to make an instance from it. The
[README](../README.md#quick-start) walks through it: `skein run -image names=./image …`, then a signed
`POST /host/create {"handle": "demo", "image": "names"}`, then `curl …/@demo/names/claim`.

**Updating an instance.** An update is no different from an install: the blocks are put in, then root
states the heads, the rows and the grants by path, at the kernel's own rows (`/kernel/objects`,
`/kernel/head`, `/kernel/route`, `/kernel/grant`). `skein update` writes those requests from the
image to update to:

```
skein update -new ./image [-old ./image-before] -out ./requests
```

It plans the image as a creation does, so an image the kernel would refuse is refused here, in the
same words. It writes each request's body to a numbered file and prints the command that sends it:

```
1sat authfetch POST <origin>/kernel/objects --body-file requests/01-objects.cbor
```

Run them in order with root's wallet, `<origin>` the instance's address. The command itself holds no
key and contacts nothing. Everything the image has is sent; what the instance has already changes
nothing, so a list broken off is finished by sending it again. An app the instance did not have is
installed the same way.

- `-old` is the image the instance runs now. It is only for removals: the rows and grants it has and
  the new one does not. Without it nothing is removed.
- Each request is a step of its own. An app's programs and files change together, with its head; its
  rows follow in the next requests.
- The image's `defaults` are not sent: nothing changes an instance's defaults after it is made. The
  command says so when they differ.
- With `-old`, an app the new image no longer has loses its rows and grants; its head stays.
- The kernel the host ships is not sent. An image that carries its own `etc/kernel.wasm` installs it.
  Use the `skein` the instance's host runs.
<!-- gohost/update/update.go; gohost/cmd/skein/main.go updateTo -->

## 15. Testing

- **Pure parts, natively.** Put decisions in plain functions over plain values and test them with
  `zig build test`. The worked app tests `valid`. skein-onboard keeps each decision pure (its
  `registration`, `profileDecision`) and tests them natively.
- **A fake context.** A function written over `anytype` context (`holder` above) can be handed a test
  struct with `a` and `facts`. The signer app tests its `serve` against a mock `Ctx` this way, and
  keeps its verdict in a pure `decide` (skein-signer `src/main.zig`).
- **Across an update.** Leave a thread at rest on the version before, update to the new one (§14), and
  let it go on (§7).
- **End to end.** Build `bin/`, run skein on a scratch home with your image (README, quick start), and
  send real requests. Inside skein's repository, the Go tests boot real app folders the same way
  (`gohost/testsupport/apptest`, `gohost/testsupport/imagetest`, and the tests that set
  `SKEIN_ONBOARD_DIR` and `SKEIN_SIGNER_DIR`).

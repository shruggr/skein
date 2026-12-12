# kernel-zig

The skein kernel in Zig: the block store, the input log, the index (ordered keys beside the
blocks), the scheduler, the kernel's table (objects) and its facts (the heads,
grants, the claim and the route table among them), the WASI preview1 imports and the `skein` imports. It builds for `wasm32-freestanding`: the wasm
kernel skein ships (gohost/kernelwasm), its engine and store the host's imports. An instance runs the
kernel it names, `kernel/code` (below), not the host's: the host's own is only added to an image that
carries none. Its unit
tests run natively, programs on wasmtime's C API, stores in memory. The same log gives the same
entries, records, CIDs, derived state and fuel on every replay.

**skein next (store format 30, the step model, 2026-12-10; kernel-app stage 4 and the chain stage, 2026-12-11; plans/skein-next/SPEC.md).** An instance is its steps, a
store, a route table with roles, and programs. An arrival earns its admitting step in one of two ways: its
SENDER is proven (a signed request: `brc104` or `signed`, door.zig) or its CONTENT is proven (its
row's checks: the kernel's `kernel.beef`, which asks the host's chain; a proof check). ONE KERNEL
CALL (plan-ka-stage5): `skein_enter(store, {arrival, time})` — the arrival a request `{request:
{record, base}}`, a due call `{due: <thread>}`, an answer `{answer: {from: "chain" | "sub", name,
body}}` (the chain's status for a followed transaction; a ping of a subscribed fact), or an image
`{image: <the boot input>}` — answers `{commit: {thread, batch?}}` (`batch`: the ONE step the call
built; none: the thread followed, e.g. the same request's thread there already) or `{response:
{status, type, headers, body}}` (a read row's answer, a refusal — its JSON body
`{"status":"error","code","description"}` rendered by the kernel — a due call's 204). The kernel
WRITES NOTHING: what it puts goes to the host's buffer of the call, and every key it reads, on a
view or the instance's writer, is noted. The HOST writes the buffer and the step in ONE write held
to every read the call made (and the chain's half), or drops them; a write refused because a read
changed is followed by the host calling `enter` again with the same arrival and the same time — the
kernel reruns nothing itself. NO GUARANTEE RESTS ON THE ORDER A HOST RUNS CALLS IN: two calls that
would contradict each other cannot both be written, whatever their order, because each write is held
to what its call read; one step per instance at a time is skein's stock host's own choice, and a
request never waits for its own handler (the handler is its thread's next step, a due call of its
own). Every step is a
fact, one per write, SETTLED by the store at the commit (format 29, kernel-app stages 3 Part B and 4): the
settled step `{parent?, tick, thread, facts: [{name, id}], ended, client?, kernel}` is stated under
`kernel/step` and `kernel/thread/<its thread>` at its version (tick, 0), its facts at (tick, 1),
(tick, 2), …; the tick is the newest `kernel/step`'s + 1 and the parent that step, given by the
store; `client` the answer a request thread's ending step gives its client; `kernel` links the
kernel's own part `{at, vars_in?, request?, door?, method, launched, vars?, end, fuel, stderr?}`
(`at`: the time of the call that ran the step — the request's or answer's arrival, a due call's own — never
raised; `request` and `door`: a request thread's stored record and its door, a block of its own,
both carried forward from the admitting step). There is no log and no entry (kernel-app stage 4):
an instance is its steps, made by its FIRST STEP — the kernel's, built by the `{image}` call from
the image record it makes of the files the host hands with the call (its given read side; only what
the install plan names is put): one write, tick 1, no parent, method `kernel.genesis`, its thread's
arrival `{image: <the image record>}`; it states the genesis facts and the instance's self
(`kernel/identity`, `kernel/handle`, `kernel/defaults`), and ends done (a first step that fails makes
nothing: the call fails). An end is `{done: <link>}`, `{failed: <link to {kind,
message}>}`, or `{continue: {wait: [threads], method}}` — `wait: []` is "continue now", and `from:
"door"` waits for an answer from outside. An admitted request or ping is ONE step, its ADMITTING STEP (method
`kernel.commit`: its blocks and transaction with it; it states `kernel/request/<route>`, a signed
request's `kernel/unique/<key>`, a ping's `kernel/taken/<source>/<fact>/<route>`, and ends
"continue now" naming the handler's method — or, an answer to a waiting thread, that thread's next
step); its conditions are what its call read — the instance's own keys exactly as another source's
or the chain's, noted by the host and read again by the store's commit — one lost refuses the write
and the host calls again. Another writer's step alone refuses nothing: two writes that read nothing of
each other both land, each after the newest step when it commits (there is no slot). THE CHAIN is
part of the host interface (the chain stage, format 30): the kernel asks it through one host
function, `chain.check` — `{beef}` for a route's `kernel.beef`, `{reject}` for `kernel.reject` — and
gets `{pass}` or `{refused}`; the chain module runs in the host, as its own wasm, and the host keeps
the chain's HALF (the records it would write, the versions it read) with the call and adds it to
that call's write, only that one (a version it read that changed refuses the write). That step
states the FOLLOW FACT `kernel/chain/tx/<txid hex>` `{txid, version, status}` when the instance does
not follow the transaction yet. The host's chain status service hands each follower the chain's
status as the arrival `{answer: {from: "chain", name, body}}`: the kernel verifies
its proof itself (`chain_status.zig`: mined, lost, an output spent; else the chain's word), takes it
only when newer than what the fact holds, and builds ONE step, `kernel.chain`, stating the
fact's next version `{txid, version, status, outputs?, last}`; an app hears it with `on`. A PROGRAM
hands the chain a BEEF itself with the import `submit` (plan-ka-chain 8) — the same one host function,
the same input as `kernel.beef`; its app holds the `chain` service — from a step, a check and their
in-VM callees, any number per step: it gets `{pass: {txid, version, status}}` or the chain's
`{refused}`. A later submit is checked over the call's earlier halves (the host's pending read) and
the host joins them into one: in a step the half rides the step's write and the step states the
follow fact; in a check it rides the admitting write, which states the follow facts of what the
checks submitted. A step that made chain calls and ends failed has the host drop the half (`chain.drop`): a
failed step lands nothing, in the chain neither. A read row or a kernel call gets the import's
read-only error. A chain fault (no chain, the module failed) is the host's: the due call fails,
nothing written, or the request is 500 ERR_CHECK. The admitting call ends there (kernel-app stage 3: ONE STEP PER WRITE): the admitting
step leaves its thread due, and the handler's step is a DUE CALL of its own — `{due: <thread>}`: the
kernel builds its one next step for a write of its own, or answers 204 (nothing to do). A step that creates a thread or makes one due (a launch, a subscription's firing, the end of a
thread another waits on) states that thread's own name `kernel/thread/<it>` among its facts, after
its own (a MARKER, at a place > 0; a thread's own steps are its place-0 rows); the host's due
service, told of each `kernel/thread/` fact, makes one due call per fact. A due call's write holds
what it read of its thread (its newest step): a write refused by it wrote nothing, and the host
makes the call again, with the same time, until written. A due call that fails writes nothing; the
thread stays due and the call is made again.
The row's handler runs directly — an app's
class (the request's thread) or a kernel operation (objects, head, route, grant, claim, fuel; reject only in the chain instance) that
returns data. A kernel step (`kernel.<op>`, `kernel.genesis`, `kernel.commit`, `kernel.sign`) lists
what it states as an app step does (`program.Said`) and reads it first — its reads, its statements
(a head moved among them: `kernel/head/<name>`), its answer and its end; it writes nothing directly.
A SIGNING THREAD (kernel-app stage 8) is a launched thread of ONE step, `kernel.sign`: it asks the
instance's wallet mid-step (the `skein_peer.request("wallet")` import, the BRC-100 frame its opening
holds as `sign`), checks the answer against the instance's key where it can (`verified`, `failed`;
else `host`) and ends done with `{frame, check}` or failed; a host with no wallet is the host's fault
(nothing written). A rerun of the step asks the wallet again (encrypt draws a fresh IV; the other
calls answer the same). THE STEP MODEL (format 26): a thread is a kernel-held object of a CLASS, fields and
methods; a STEP is one method run over ONE arrival — input `{kind: "step", class, method, fields?,
arrival: {at, request | firing | launched | continuation}, self: {handle, identity}}`, output
`{fields: bytes, next: {done: value} | {wait: [thread CIDs], method}}`. A wait's method runs once
every thread it names is at rest, with their outcomes in the wait's order (`continuation: {outcomes:
[{value} | {failed: {kind, message}}]}`); `launch(class, value)` starts a thread whose `start` runs
on `{launched: {value}}` once the launching step lands; `on(name, class)` starts the class on each
later fact of that name (`{firing: {name, record, passed: [], id}}`; the thread's origin carries its
cause `{thread, step?, place}` — the stating step's thread, that thread's step before it, and the
statement's place in the step; a launched or signing thread's the launching step's and the launch's
index — no tick, no entry). A subscription is a fact the step that called `on` / `off`
stated: `kernel/on/<fact name, hex>/<app, hex>/<role, hex>/<fn, hex>`, content `{on: true}` or
`{on: false}`, stated only when it changes the subscription (an `on` already on, an `off` not on,
states nothing); the subscriptions to a name are the names under `kernel/on/<fact name, hex>/` whose
latest statement is `{on: true}`, firing in the order of those statements' versions. The opening record names what runs and what caused it, no copies, no entry, no tick
(kernel-app stage 1): a request thread's `arrival: {request: <the content hash of the request
record as received, bytes>}` — the same request to the same handler is one thread, found by its call
before any check runs (`{commit: {thread}}` with no step; a copy whose write was refused because
another copy's landed first answers the same on its rerun); the
stored record (the checks' rewrite, when they rewrote it) is the admitting step's, its link carried
by the thread's step records (`request`, copied forward step to step); a ping's `{firing: {name,
value: <link to the fact's content>, read: <link to the version read>}}`; a subscriber's `{firing:
{name, value}}`; the image's `{image: <link>}`; no `passed`, no `launchedBy`. The kernel builds the
arrival a step is handed when the step runs, from its call and its thread (the stored record's
payload; `sender` and `passed` from the door its thread carries; `id` the stored record's link; `at`
the call's time) — the same as the copy it replaces, plus `id`. A request is held only by a thread answered from outside: a signing
thread (`sign`). A step that exits non-zero is `failed` (the last stderr line), a trap `blew-up`,
fuel run out `cant-do`; a failed step lands nothing. Gone: `await`, `keep`, `resolved`, the
`serve` mode, mail and the address book, the front door / mail / resolve programs, middleware,
`kernel.brc104` sessions, `kernel.beef` (now the chain app's, skein-sdk chain/door), `deadline`,
`authfetch`, the shell and component runners (extras/ at the repo root). The interface as built —
records, rows, the `skein_enter` arrivals and answers, what a check / handler receives and returns,
the import table, the genesis — is "The host surface" below; the sections after it describe the
kernel up to v0.9.1 and are history until they are rewritten.

## The host surface (skein next)

See plans/skein-next/build-K.md, "THE INTERFACE AS BUILT" (the planner's copy), and the source:
src/log.zig (records, steps, the image record), src/dispatch.zig (rows), src/grants.zig (roles),
src/door.zig (signature schemes), src/scheduler.zig (`Runtime.enter` and its arrivals, the handler
contract, `enterOutValue`, `firstStepIn`), src/wasm.zig (`skein_enter`, `skein_draw`; the ops and the
other exports are gone),
src/program.zig
(the import table).

## Build

Zig 0.16.0 is pinned by the repo's `mise.toml` (`mise install`, then prefix
commands with `mise exec --` or activate mise).

- **wasmtime** (the tests' engine only): the C API release, not vendored.
  `scripts/wasmtime-c-api.sh` (from the repo root) downloads this machine's
  release (v49.0.1, x86_64 or aarch64, Linux or macOS) into
  `~/.local/wasmtime-c-api/`, where `build.zig` looks by default
  (`wasmtime-v49.0.1-<arch>-<os>-c-api`); `-Dwasmtime=<dir>` or
  `$WASMTIME_C_API` name another directory. The static `libwasmtime.a` is
  linked into the test binary.
- **skein-sdk** (by tag URL and hash in `build.zig.zon`): the codecs (`cid`,
  `cbor`, `mst`), the BRC-100 frames (`brc100`) and bsvz (the SDK's pin: keys,
  signatures and the BRC-100 ProtoWallet the door, the auth module and the
  signing check verify with); no `chain` module (plan-facts-index step 3: the
  host chain's tracker is gone and the BEEF check is the chain app's).
  `-Dwallet=false`: the wallet module is never built. Zig fetches it on the first build into
  `kernel-zig/zig-pkg/` (git-ignored; nothing to set up or link: a clean clone
  builds with the toolchain, and its tests with wasmtime).

```
cd kernel-zig
zig build --release          # zig-out/wasm/skein-kernel.wasm and zig-out/auth/skein-auth.wasm (ReleaseSafe)
zig build wasm --release      # the kernel alone; `zig build auth --release` the auth module alone
zig build test               # unit tests, incl. the frozen vectors in test/fixtures.json
```

A build without `--release` is a DEBUG build (about 2.2× the size and slower); everything that runs
the wasm kernel — the Go host's copy (`gohost/kernelwasm/update.sh`), the tests — runs the release
build.

wasmtime's compilation cache (`~/.cache/wasmtime`) is on: a cache of machine
code for module bytes, not state. `SKEIN_WASMTIME_CACHE=0` turns it off.

## Fuel (issue #5)

One fuel rule on every host (kernel-app fuel stage): the code a step runs is
counted by a **fuel compiler**, a wasm module the HOST runs
(`src/fuel_module.zig` over `wasm_fuel.zig`, `zig build fuel` →
`zig-out/fuel/skein-fuel.wasm`, always ReleaseSafe: its bytes are its name).
The instance declares which compiler its code is counted with: the fact
`kernel/fuel` → `{compiler: <the compiler's raw CID>}`, stated by its first step
(the kernel carries that CID as a build-time constant, `fuel_compiler.cid`,
made by `src/fuel_name.zig`) and re-declared by root with the kernel operation
`fuel` (`{compiler: <bytes>}`; stated only when it changes). The kernel hands
the host each program's code and the declared compiler
(`skein_engine.compile`); the host counts and compiles it (Go:
`gohost/fuel`, `gohost/fuelwasm`, cached per {code, compiler}; the tests' host:
`engine_wasmtime.zig` over `fuel_host.zig`) and lists the counted code's
imports for the kernel (`imports`). A refusal is the program's compile error,
the compiler's text on every host. A host without the declared compiler
does not run the instance (its kernel call fails; nothing is written); an
instance with no `kernel/fuel` records the step failed ("no fuel compiler is
declared (kernel/fuel)"). wasmtime's own counting (`consume_fuel`) is off.
Fuel is an instruction count, not a clock: the same module and input burn the
same fuel on every machine, so it is recorded and replayed like any other
field.

**The kernel's own code (plan-ka-kernelcode).** The kernel is installed in the instance as the app
named `kernel`: its app record `{kind: "app", name: "kernel", programs: {kernel: <program record>},
tree}`, the program's `code.wasm` the kernel's wasm module (a raw block in the instance). The fact
`kernel/code` → `{code: <link to that module>}` names the code the instance runs. ONE rule states it
(`heads.zig` `install`): a step that moves `kernel/head/kernel/app` to a record whose `programs.kernel`
names other code states `kernel/code` right after the head (a record naming no such code: the head
alone). The image builder makes the app `kernel` from the image's `etc/kernel.wasm` (the last of the
genesis `heads`), so the first step states it; root installs another with `kernel.objects` then
`kernel.head {name: "kernel/app", tree}`, run by the old kernel. The host reads the newest `kernel/code`
on the call's own store for every call, runs that code, and holds the read at the call's write: a call
that ran a kernel an install replaced is refused and runs again on the new one, and a thread in flight
continues on the code named when its next step runs.

- **Per step, one budget** (`engine.Meter`): a handler program and every
  program it calls in-VM draw on one budget, metered by the host: each run is
  handed the limit (what the step has left, `Meter.give`), the host answers
  what a running instance has left (`fuel_left`), and a run started inside
  another's host call leaves the enclosing run with what it left. A step's
  fuel is the limit less what is left: the sum over everything that ran in it.
  Re-executing a thread burns the same fuel again.
- **The field**: every update that ends a step (`finished`, `errored`,
  `waiting`) has `fuel` (an integer); `running` updates have none. A step that failed before running wasm
  records `fuel: 0`.
- **The limit**: `fuelPerStep` in the genesis's `defaults` (a decimal
  string, as every default is; `src/runtime/log.ts` `DEFAULTS` gives
  `"1000000000000"`, 10^12), read at the start of each step; a genesis
  without it gets the same 10^12 (`scheduler.FUEL_PER_STEP`). Out of fuel
  (the counter running out, in whichever instance) the step ends
  `errored` with `error: {kind: "cant-do", message: "fuel exhausted"}` and
  `fuel` = the limit — stable, never retried. An errored step's update
  lists the recorded calls it made before failing, so a replay has their
  answers. (wasmtime checks fuel at function entries and loop headers; a run
  may overshoot its budget by the few instructions after its last check,
  in which case its `fuel` is the limit without a trap.)
- **Fuel accounting is a query over the log**: `skein-kernel fuel <db> [--since n]`
  sums the updates' fuel per thread (in thread order, with the program's
  name) and in total, over the steps whose input entry is n or later;
  `skein-kernel dump` lists each update's fuel and the per-thread sums.
  Anyone holding the log can replay it and get the same numbers.
- **Cost**: replaying the generated corpus takes 0–9% longer with fuel on
  (best of 5 per store, e.g. `gen-run` 1110 → 1210 ms, `gen-kurt` 594 →
  593 ms; wasmtime's fuel instrumentation, plus a settle per nested
  instance).
- **Existing state**: update CIDs changed. The state record carries
  `format: 1`; a store with a log whose state record has no `format` (the
  kernel before #5), or in the older tables (sqlite.ts's, host-signed entries), is refused for running
  (`serve`, `shell`: "a store written before fuel metering (issue #5) …
  refused (start a new store: re-genesis)"). Read-only uses still open it:
  `dump`, `fuel`, and `replay` as a source (a log is a log — the replay
  recomputes every update, with fuel, into a fresh store).
- Not metered: host time outside the VM (the peers, the signer), memory
  (a module's own max), per-tree depth and step counts (countable from the
  chain; enforced from config later).

## The in-step clock runs on fuel (issue #38)

`clock_time_get` inside a step (realtime and monotonic alike) returns
`max(last + 1, stamp + fuel × 1 ns)` (`syscalls.ThreadClock`): `stamp` is the
time of the call that runs the step (its `at`), `fuel` the step's `engine.Meter.used()`
so far — one meter for a step, its program and every program it calls, so
they read one clock — and `last` the previous read (the +1 ns
tie-break: no two reads equal). **1 fuel unit = 1 ns** (`NS_PER_FUEL`), fixed.
Deterministic because fuel is; nothing is recorded. A busy-wait on the clock
ends on its own: `equiv/serve.ts`'s clock scenario waits 50 ms on qjs
`Date.now()` and on python `time.monotonic()` and the shell's step burns
~3.6·10^8 fuel, under a 10^9 limit. A shell sleep's deadline is this clock
plus the sleep. Outside a thread (`skein-kernel
shell`, no meter) the clock is `shell.Fixed`, as before.

Changed by it: an update's `until` (a sleep's deadline) moves by the fuel
burnt before the sleep; the Go programs of the time (run-handler, loop; Zig
since #54) burnt ~1.2k more fuel per step (their runtime read the clock);
any printed mid-step time.

## Runtime stage B (format 27): no hashes in an app's view

An app reaches state by name and by path, never by a block's hash (plan-runtime-stage-b.md; the
imports in `program.zig`):

- **Files by path**: `read(path)`, `list(path)` (rows `{name, kind: "file" | "dir", size}`, by name),
  `write(path, data)`, `remove(path)`. A path is `<head>/<file path…>`; a read takes the head
  `<first>/<second>` when it exists, else `<first>`, whose value is a git tree or an app record's
  `tree` (so `<app>/app/etc/app.json` is the install's manifest); another value fails "<head> is not a
  file tree". A write goes to the head `<app>/<second part>` of the writing app only (at least three
  parts; never `<app>/app`), folders made as needed; the kernel states the head's move for the app,
  `kernel/head/<app>/<head>` → the new tree, in the step's statements (only when the tree changes;
  `heads.zig`), so it lands with the step, and the step and its in-VM callees read it at once
  (`scheduler.zig` "files").
  A failing step's writes are dropped with it. A kernel call (a check, a read) writes nothing.
- **Facts** (runtime stage B, objects): a fact is a name and a content. `state(msg, len, out, cap)`
  (was `emit`) takes the map `{event: <name>, …}`; its content is the map without `event` (no `kind`,
  no `app`: those are plain fields of the content when stated), stored under its own hash, and the
  call answers that content's ID (its CID). `stateId(name, len, id, len)` lists an ID under a name
  with nothing put and nothing hashed; the ID is taken only if it was handed into this step — its
  thread's opening arrival link, the `id` of the step's request or firing, the `id` of every row a
  `facts` lookup of this step answered (its in-VM callees' included), or what this step stated —
  else the call fails and says why. One content under many names is one block. `facts(query)` (was
  `events`) answers rows `{name, version: {tick, i}, record, id}` (the running step's own facts:
`version: {i}`, "this step, place i": they have no tick until the store settles the step), no `cid` (`id` the content's; a `source`
  lookup's rows are unchanged, with no `id`). The index entry `v ‖ name ‖ 0 ‖ tick ‖ i` links
  the content: a fact's version is the tick of the step that stated it and its position in that
  step — 0 the step's own record (under `kernel/step` and `kernel/thread/<id>`); 1, 2, … what the
  step stated, in order; `after` takes a version; the step's random is seeded by its thread
  and the thread's step before it. A settled step lists what it
  stated in `facts` as items `{name, id: <content link>}` in order (a name may repeat; the
  version's `i` is the position + 1; a name is listed again only when its latest in the step
  differs). The kernel's facts: `kernel/step` and `kernel/thread/<id>` (the step record),
  `kernel/request/<address>` `{}`, `kernel/unique/<key, hex>` (a link to the admitting step's kernel part),
  `kernel/taken/<source>/<fact, hex>/<route, hex>` (a link to the ping's read), `kernel/await/<S>`
  (a link to the opening of a thread that waits on S),
  `kernel/srv/<service>/<path>` `{from, request}`, and (stage S4) the grants, `{held: bool}` each —
  `kernel/grant/<role>/<key, hex>` (the key holds the role), `kernel/call/<caller>/<callee>/<name,
  hex>` (the caller may call the callee under the name; `*`, hex `2a`: any name) and
  `kernel/service/<caller>/<service>` — stated by the genesis's step, the claim's and `grant`'s, each
  only when it changes what is held (`grant` answers `changed`); who holds what is each name's latest
  statement. The claim's step states `kernel/grant/root/<the sender, hex>`, then `kernel/claim` (a
  link to the claim's admitting step's kernel part: its request's sender is the claimant, its body
  the handle and domain),
  then its own row's removal; there is no grants record and no head `grants` or `claim` (the names
  stay refused as heads). (Stage S5) the route table, one name per row's key —
  `kernel/route/path/<path, hex>` (a request or read row, not a prefix), `kernel/route/prefix/<path,
  hex>`, `kernel/route/event/<name, hex>` — its content the row's own block or `{removed: <link to the row removed>}`; stated by the genesis's step (its
  `routes`, in order), `route`'s and the claim's, each only when it changes the name's latest
  statement (`route` answers `changed`). The table is every statement under `kernel/route/` in
  version order, folded by name: a row replaces its name's row in place, else comes last; a removal
  deletes it. Checks and read handlers are handed no `id`.
- **Gone**: `get`, `put`, `putblock`, `head`, `advance`, `emit`, `events`. A program importing one
  still links (as any unknown `skein` import) and the call answers 52. The callee input has no `step`;
  the plain call has no `pending` (no write cache: nothing is put).
- A store of format 26 or older is refused; no migration.

## For the chain state (issue #29)

What this kernel adds for the chain app (shruggr/skein-chain), which since #79 holds the chain state every other app reads (docs/CHAIN.md).

- **Bitcoin codecs** (`cid.zig`, #42): `putblock` accepts
  `bitcoin-tx` (0xb1) and `bitcoin-block` (0xb0, 80 bytes) with
  `dbl-sha2-256` (0x56), raw bytes, hash-checked, so a transaction's CID is
  its txid, a header's its block hash and a merkle node's its merkle hash
  (the digest in internal byte order); `get` returns the bytes as stored.
  The kernel decodes none of them: the IPLD decode (`bitcoin.zig`), the
  `edges` map it filled from kept transactions' inputs and the `edges`
  import are gone (FORMAT 19); who spends an output is the chain service's
  fact. (The unregistered 0xb3 `bitcoin-merkle` of #29 is gone.)
- **Plain entries** (`log.zig`, `scheduler.zig` `processEvent`):
  `{kind: "log", prev, time, box, event}`, the `event` kind of the
  entry encoding (genesis | mail | event+box | request+transport; none
  signed). The host admits one per event from its wiring (a header from a
  feed, a proof from the broadcaster; `admitEvent` in src/host/router.ts), with the record
  `event` names already put. Statuses are not events: they are signed
  messages from the status provider.
  Processing: the first `mailbox` dispatch row from anyone on the
  entry's box launches its program with `args = {event, box}`.
- **No wait on a record** (format 26): a step waits only on threads (`{wait:
  [thread CIDs], method}`); a record to come reaches a class as a firing of its fact.
- **`emit(msg, len, out, cap)`** (#70, #67): a dag-cbor `{to: bytes(33),
  box, body: bytes, subject?: <cid>}` → the CID of the message record
  `{kind: "mail", op: "put", sender, recipient, box, body: <cid>, subject?,
  nonce: bytes(16)}` (`scheduler.zig` hEmit/emitMessage). `to`
  must be in the address book (`addressbook.zig`, the head `peers`); no
  signature (#126 step 4: the recipient's front door verifies the sender's
  BRC-104 session, or libp2p's peer; the recipient keeps the same record).
  A log written before signed every emit through the signer (BRC-169's `[2,
  "metanet handles envelope"]`, key `send`, counterparty anyone, over the
  record without `signature`; a recorded call, `signer.zig`): replay serves
  that call when the log holds it for that very record (`oldEnvelope`) —
  read, never written. `nonce` is sha256(thread ‖ step ‖ index)[0..16]. The step
  record (`{thread, in, at, method, stated, launched, end, fuel, …}`)
  lists it in `stated` only if the step did not error, and it goes out only then: a `mailbox`
  recipient's by a delivery thread the kernel launches (the messagebox program, args `{message,
  transport: "mailbox"}`), a `local` or `libp2p` recipient's handed to the host after
  commit (the serve notice `emit {message, body, transport, address}`). No thread waits on a
  message (format 26: a step waits only on threads). Refused in a kernel `call`. docs/VM.md ("emit") and
  docs/MESSAGES.md ("Outbound") have the contract.
  **An event** instead (#65, #119; `emitEvent`): `{event: "broadcast", tx,
  beef?}` → `{kind: "broadcast", tx, beef?}` (re-offered at a start while
  awaited), or `{event: <any other name>, …fields}` → `{kind: "event",
  event, app?, …fields}` (`log.zig` `eventRecord`), `app` the emitting
  program record's when that record is installed (`installedAs`, K1) and
  absent otherwise; an emit naming `kind` or `app` is refused. `subscribe
  {topic, program, fn, filter?}` / `unsubscribe {topic}` are checked as they
  are emitted (`subscriptions.zig` `problem`) and are the subscriptions
  (#119): their fold in log order (`subscriptions.zig` `fold`, kept in
  memory as `Runtime.subs` and folded again after a step that emits one —
  derived, never written) delivers a libp2p topic no row is at (`matchOf`). Listed in
  `emitted`, unsigned, handed to the host after commit as transport
  `event`, address the name (`handOverEvent`), once; the host wires a name
  or ignores it. The kernel keeps nothing else for it: a host that needs it
  after a restart reads the log.
- **`deadline(until_ms)`** (#126): the update carries `until`; when the
  step ends waiting the kernel records the event `{kind: "event", event:
  "deadline", at, thread, step, app?}` (log.zig `deadlineRecord`), lists it
  in `emitted` and awaits it — no signer call, no lookup. A shell's sleep is
  the same event on its waiting update. The answer is the waker's signed
  message naming the event and carrying the instance's signed request for
  it (the host signs it; the scheduler's `intentionAnswer` checks both); it
  steps the thread with `input.woke`. A `fetch` event (`sk.fetch`) is the
  same kind of intention (the kernel adds `thread` and `step`), answered by
  the host's HTTP proxy with `input.reply`. `beacon`/`unbeacon` events are
  checked as they are emitted (`subscriptions.zig` `beaconProblem`).
- **`authfetch(req)`** (#126, `authfetch.zig`): the BRC-103/104 client in
  the kernel — the session per server base URL (in memory), the request
  signed and the answer checked through the signer, the bytes moved by the
  host (`Peers.http`: the serve frame `http`). One recorded call, `{kind:
  "authfetch", thread, step, i, request, answer | error, calls}`, served
  from the witness on replay.

There is no plain `http` or `libp2p` import (format 6 removed them, and the
host's attestations with them): plain HTTP is an intention the host's proxy
answers, libp2p a service a step emits to (`src/host/providers.ts`).

## For the bootstrap loader (issue #4)

The loader itself is host code (`src/host/boot.ts`, `packet.ts`;
docs/BOOTSTRAP.md). The kernel adds only this:

- **genesis `tree?`** (`log.zig`): a git-raw CID, the system tree the loader
  pre-filled. Processing the genesis (`scheduler.zig`) states the head `main`
  (`kernel/head/main` → it) in the genesis's step, after its routes; the
  genesis is refused if the tree is not in the store.
- **genesis `heads?`** (#141, `log.zig`): `{<head name>: <record CID>}`, the
  heads of an image's installed apps (`<app>/app`, `reads`), their records
  pre-filled by the loader. Processing the genesis states each
  (`kernel/head/<name>`), after `main`, in the genesis's step; refused if a record is not in
  the store, and a genesis naming `main`, `claim` or `grants` there is
  malformed. No format bump: a genesis without it reads as before.
- **genesis `owner?`** (#89, `log.zig`): an image names no owner. Its
  `claim` row is the kernel's `claim` operation (`scheduler.zig` claim):
  the owner is the message's sender (#127; a body's `owner` is not read),
  the sender's admin rows added, the claim row removed, root granted to the
  sender (`kernel/grant/root/<the sender, hex>`) and `kernel/claim` stated (a
  link to the claim's admitting step's kernel part; there is no head `claim`); the step input
  `owner` is then that key (`ownerOf`). A claim is the one message that may
  name no recipient (`log.zig` isMail: signed before the instance existed,
  forwarded into it by the host). No format
  bump: a store that names its owner reads as before. Since #121 the claim
  also writes the explorer row with the owner's key (every sender is a key:
  the image carries no explorer row) — unless the table holds a row for
  #115's `owner` symbol (an image written before #121), which is read as
  before: the matcher's `owner` sender is the step's owner.
- **`serve` frames**:
  - `has` answers whether any block is present, whatever its codec.
  - `putblock {cid, bytes}` stores a block minted elsewhere, hash-checked like
    the `putblock` import.
  - `restore <state>` (`SqliteStore.restore`) is for a checkpoint whose blocks
    are already put. The state pointer moves onto that record and the index is
    read from it. It works only on a store with no log, and only for this
    kernel's format.
- **replay** (`replay.zig` copyLog): copies the genesis tree's objects, and
  (#141) the records its `heads` name with every record they link, so a
  booted store replays to itself.

## The index (issue #30)

The store is a key→bytes map of blocks and ordered index keys, one map per query shape, a one-byte
tag before each key (`index.zig`, its header is the authority; format 30). There is no pointer and
no log (kernel-app stage 4): an instance is its steps, and a set holds one when it has a
`kernel/step` key:

| map | key → value | answers |
|---|---|---|
| `events` (`v`) | name ‖ 0 ‖ tick ‖ i → content | the facts, by name and version: every step (`kernel/step`, `kernel/thread/<T>`), and every statement — `kernel/request`, `kernel/unique`, `kernel/taken`, `kernel/await`, `kernel/srv`, `kernel/on`, `kernel/head/<name>` (a head: what it names now is its latest, `head`), an app's |
| `meta` (`m`) | "format" → the format | the index's format |

A thread's state is its newest step (its newest place-0 `kernel/thread/<T>`); the instance's clock
is the newest `kernel/step`'s tick; nothing takes a tick without a step. The store, not the kernel,
writes every `v` key: a write hands it ONE step — {thread, facts, ended, client?, kernel: <the
kernel's own part>}, no tick, no parent — and the store SETTLES it at the commit: the next tick, the
newest step its parent, the settled step {parent?, tick, thread, facts, ended, client?, kernel}
stated under `kernel/step` and `kernel/thread/<T>` at (tick, 0), each fact at (tick, its place).

Keys: numbers 8-byte big-endian with the sign bit flipped; binary CIDs (prefix-free, so
concatenations split); strings uvarint-length-prefixed. The keys are a function of the steps.

**Writes.** Each write is the host's, one batch per call that built a step: what the call put (its
blocks, keys), its ONE step, what it read (the host notes every read and the store reads it again at
the commit: a read the write depends on that changed refuses it, and the host calls again with the
same arrival and time; another writer's step alone refuses nothing), and the chain's half the host
kept with the call, all or nothing; the format key goes with the instance's first step. An admitting
call saves its admitting step; each due call saves one step. A crash between them leaves the thread due: its `kernel/thread/<it>`
fact stays told-not-done in the host's due service, which makes the call again at the next start,
in an ordinary write.

**Older stores.** A store in any other format than this kernel's is refused; nothing is imported
or migrated. There is no rebuild of the index and no replay write.

### Headers (plan-facts-index step 3)

The kernel keeps no header chain: there is no host chain, no `host/chain`
set, no `headers`, `chain-import` or `chain` frame and no `skein_open_chain`.
Headers are arrivals at the chain node: the host commits each run as the
event `chain/headers` {kind: "headers", from?, raws} on the node's queue, and
the chain app (shruggr/skein-chain 0.13.0) checks it, takes it and states each
height as the fact `chain/header/<height>` and its tip as `chain/tip`.

### The door (issue #121)

`admit` of a request runs the door before the entry is written
(`scheduler.zig` `door`), read-only: the kernel matches the row (`matchOf`,
#115); the transport's middleware verifies the sender — a kernel `call` of
its fn `verify` with `{request: <the record>, transport, match?, refused?}`
(the front door: BRC-104 for http on a row that is not open, GossipSub's
signature for a topic message, the message signature for `local`; it
answers `{ok, verified?}` or `{refused: {status, code?, reason}}`; a
middleware with no fn `verify`, a front door pinned before #121, gets the
package as received and no filter runs); then the row's `filter`
(`door.zig`; for a `local` package, the row of the message it carries —
`mailFilter`). The entry written is the admission, `door: {verified?,
filter?, beefs?, bodies?}` and the package as the door hands it back, or a
refusal, `refused: {stage: "middleware" | "filter", reason, status,
code?}`, which runs nothing (`processRequest`). The front door's step trusts
`door.verified` and verifies only an entry written before the door.

The `beef` filter (`door.zig`, `beef.zig`): every byte string in the
package that starts with a BEEF pattern (`beef.patterns`: V1 `0100beef`,
V2 `0200beef`, Atomic `01010101`+txid, Outpoint `16a7beef`+txid+vout,
Subject `5709beef`+txid+BEEF V2) is
decoded and proven by skein-sdk's verifier (`chain/src/spv.zig`
`verify`, over the BEEF alone: every BUMP's root the header's in
`chain/state`, read only — none: refused, "no chain state"; every
transaction no BUMP proves spending only transactions before it in the
BEEF, its scripts verified; no txid-only entry; any error refused 400
`ERR_BEEF`, the error's name first); each transaction stored once as its
`bitcoin-tx` block, each BUMP as the raw block of its bytes and its merkle
nodes; the bytes replaced by the envelope `{form, beef: <pointer record>,
subject?, vout?}` (#146), the pointer record the BEEF alone
`{kind: "beef", version, txs, marks, bumps: [{height, path, block,
proves}]}`. `beef.wire` (and skein-sdk's `chain.record.wireOf`, and
`src/runtime/beef.ts` `wireOf`) give the exact bytes back;
`door.restore` puts them back in a package. `replay` copies what the door
put beside each entry (`replay.zig` `copyDoor`).

### Requests and `answer` (issues #68, #66)

A request entry (`{request: <record>, transport}`, `log.zig`) launches the
transport's middleware as the request's thread (`scheduler.zig`
`processRequest`, `middlewareOf`: the genesis's `middleware[transport]`,
else its front door for `http`, `libp2p` and `local`), origin `{kind: "thread",
program?, class?, arrival: {request: <hash as received, bytes>} | {firing: {name, value: <link>, read?}} | {launched: {value}} | {genesis: <link>},
cause? (a launched, signing or `on` thread's: {thread, step?, place})}` (a kernel command's and the genesis's: no
program; a signing thread's: `sign` in its place). Its steps run on
`callFuelLimit`, read `match` — the dispatch row the kernel matched for the request (#115, `putMatch`:
http by `route` and the claimed `x-bsv-auth-identity-key`, exact then longest prefix; libp2p by topic or
protocol (exact) and the peer's key, else, for a topic no row is at, the app's subscription, #119), or for http `refused` (`path` | `session` | `sender`) — (and, first,
`seen`; a genesis before #115, which carries `reads`, also `dispatch` and `reads`), and what their
stdout lists in `admit` is routed after the step (`routeAdmits`). A step waits on threads by its output
(`{wait: [thread CIDs], method}`); when every one is at rest the method runs on a `continuation`
arrival with their outcomes, in the wait's order.

`answer <thread>` → `{answer?}`: once the thread's latest step ended, its answer — done: the
handler's `{status, type?, headers?, body}` (a kernel command's answer); failed: a 500 with its
error — none while it has not. The host's front holds a waiting request: each step of the thread is
stated under `kernel/thread/<thread>` in the write that holds it, and the host's store reports it
once the write is saved (plan-host-events.md section 9; never for a write rolled back, nor for a
replay); the front reads the answer again at each, until its wait ends (then 202).

Design 2e: every admitted entry is also a fact, `kernel/request/<its route's address>`, stated
by its commit step (its content is `{}`: no hash); the thread that answers is its route's handler's (origin `answers: <the entry>`),
and an app's `on` of the name runs as a reaction with no claim on the answer (docs/VM.md).

### Calls (issue #40)

`call {program: <CID or a genesis program's name>, fn, arg: bytes, caller?,
now?}` → `{ok, result | error, fuel}` runs a program as a function over the
current state (`scheduler.zig` `call`): its normal entry, with `input()` =
`{kind: "call", fn, arg, caller?, now, self: {handle, identity}, …}` (a check's: `check: true`, its
arg `{row, method, path, query, headers, body, sender?}` or `{row, firing}`, answering `{pass: v |
null}` or `{refuse: {status, code?, reason}}`; a read's: `read: true`, its arg `{method, path, query,
headers, body, sender?, passed: [], row}`); the result is its stdout, a non-zero exit the error (the
last stderr line). Since #68 no request is a call: calls are host-side
reads (the front door's fn `read`, the answer of a route that reads live
state, after its request's thread; the broadcaster's questions later, #65).
No entry and no writes: `put`/`putblock` go to the call's write cache,
dropped with it, `launch`/`sign`/`advance`/`emit`/`srv`/`on`/`off` are refused, and so is `submit` in a
read row or a kernel call (a check's `submit` rides its admitting write) (a call sends nothing;
`deadline` and `authfetch` are gone), `wallet`
is answered by the host and not recorded, random is the one rule's (seeded by the call's input). Fuel is limited by
`defaults.callFuelLimit` (default 10^10) and reported. The `call` import
(preview1 `call(prog, prog_len, fn, fn_len, arg, arg_len, out, cap)`, WIT
`call: func(program, fn, arg)`) is the same from inside a program, where (format 27) the callee is
named by reference, `call(ref, arg)` / `callAs(ref, name, arg)` with `ref` = `"<app>.<fn>"` or
`"<app>.<role>.<fn>"` (`scheduler.zig` `resolveFn`, through the app record's `programs`): from a
call it reads only; from a step the callee is part of the step (its host and
meter: its recorded calls, facts and file writes are the step's, and replay
re-runs it), and a step reads its own files and facts. Depth at most 8,
output at most 64 MiB. `test/call/probe.wasm`
(`test/call/probe.zig`) is the probe `src/host/call.test.ts` drives. The
docs: `docs/VM.md`, "Calls".

### Format 10 (issue #146)

The BEEF envelope beside the pointer record, not in it. The door puts
`{form, beef: <pointer record CID>, subject?, vout?}` where a BEEF's bytes
were; the pointer record is the BEEF alone (`version`, `txs`, `marks`,
`bumps`), so two envelopes over the same BEEF share one record. Subject
BEEF (BRC-233: `57 09 be ef`, the subject txid, a BEEF V2; the subject in
it, the rest any transactions) is one more form. A store in format 9 is
refused (re-genesis; no migration).

### Format 9 (issue #143)

Routes, filters, roles. A route has no `sender`: its key is (transport,
address, prefix), it names `filters` (`kernel.brc104`, `kernel.beef`,
`<app>.<filter>`) run by the door before anything is recorded, and an http
route with no `program` is a read route (its filters answer). Events are
their own transport (`event`). A filter's rejection or answer, and the
gate's refusal, write no entry (`admit` answers `{answered: {…}}`; there are
no `refused` entries). The grants are facts the kernel states,
`kernel/grant/<role>/<key, hex>` {held: bool}: the genesis's step, the claim's
(root to the claimant) and the admin operation `grant`'s state them; the gate (grants.zig)
checks the principal the filters yielded against the roles that gate the
handler's function — `root` passes anything, `user` any principal, an app
role (`<app>.<role>`, declared in its app record's `roles`) its holders; no
principal fails closed. The genesis names `root` (no `owner`, no `reads`)
and `roles` (the genesis programs' gating, `{root: ["frontdoor.explore"]}`);
the steps' and calls' input has no `owner`. A store in format 8 is refused
(re-genesis; no migration). docs/VM.md "The route table".

### Format 8 (issue #77)

The state record's `format` is 8 (`index.FORMAT`); a store in an older
format is refused for running ("before format 8": start a new store:
re-genesis); read-only uses still open it. Format 8: the kernel is the
machine, four tables and the signer.

- **The dispatch table** (`dispatch.zig`): one chain, origin `{kind:
  "dispatch"}`, updates `{op: "add" | "remove", row, thread?, input, at}`,
  rows `{transport: mailbox | http | libp2p | local, address, prefix? (http only),
  sender: "*" | "event" | "session" | bytes(33), program: <cid> | "kernel", fn?, …}`
  folded in order by key (transport, address, prefix, sender). It replaces
  the subscriptions chain, the genesis's `routes` and the head `routes`:
  `processMail` routes by `forMail` (a kernel row → `kernelOp`, else the
  row's program launched), `processEvent` by `forEvent` (a row from `event`
  or `*`; `forMail` never takes an `event` row, #79); a request thread's
  input and a call's context carry the rows as `dispatch`. The genesis
  carries `dispatch` (its seed) and `scopes`; one naming `subscriptions` or
  `routes` is refused (`log.isGenesis`).
- **The admin operations** (`scheduler.zig` `kernelOp`): a message at a row
  whose program is `kernel` is one of `objects` (`{records, root?}`),
  `head` (`{name, tree}`), `dispatch` (`{op, row}`), `peers` (`{op, key,
  …}`) — validated whole, then written under the entry (chain updates with
  `thread: null`); a refusal is a log line and nothing written. No program
  runs: `objects-handler`, `head-handler`, `subscribe-handler` and the
  front door's `routes` box are gone, as is the `subscribe` import
  (preview1 and WIT; skein-sdk 0.3.0). No reply. No default row admits the
  instance's own key to an admin box (#87: #79's delegate row `{peers,
  $self, kernel}` and its `adminDone` answer are gone), so a program's
  admin message finds no row: recorded, nothing runs.
- **The loopback** (#79, `routeTo`): `emit` to the instance's own identity
  needs no address book entry; the message goes to the host as transport
  `local`, address `self`, and the host appends it back as a `local`
  request (src/host/providers.ts), unsigned: the front door admits it as
  the instance's own emit, its record in the store (#126 step 4). A key the address book does not name
  routes to the `mailbox` middleware when the genesis has one (#87): the
  messagebox's delivery thread reads the resolve program's record of it
  (`resolve/peers`) or fails "no route".
- **Write scope** (`hAdvance`, `inScope`): `advance(name)` only when the
  running program (the thread's, or the in-VM callee's: `StepState.progs`)
  may write it — its record's `app` makes `<app>/…` its scope; a program
  with no `app` has the genesis's `scopes[<its name>]` (exact names, or
  prefixes ending in `/`); nothing else (#79: the `heads` grants on
  program records are gone).
  A head update carries `owner` (`heads.ownerOf`: the name's text before
  the first `/`), and `dump` lists `[name, tree, owner]`.
- **The address book's `peers` operation** is `addressbook.write` (the
  resolve program's writePeer, moved into the kernel), source `admin`, on
  the owner's messages only. Since #87 the resolve program keeps what it
  finds under its own head `resolve/peers` (genesis scope `resolve/`).
  Sessions are the head `frontdoor/sessions`.

### Earlier formats

Each format change refuses older stores for running ("before format N":
start a new store); read-only uses (`dump`, `fuel`, `replay` as a source)
still open them.

| format | issue | what changed |
|---|---|---|
| 7 | #65, #69 | `emitted` may list a broadcast event `{kind: "broadcast", tx, beef?}`; no `wake` entry (a deadline and a shell's sleep are wake-me messages to the waker); a genesis naming `jobs` refused; the kernel keeps no sleepers |
| 6 | #70, #67 | `emit` is the one way out; no `http` or `libp2p` imports and no attestations; the only recorded call is the signer's (`{kind: "oracle", thread, step, i, request, result}`); the genesis seeds the address book (`addressBook`); mail records may carry `subject`, `nonce`, `signature`; updates list `emitted`; delivery threads |
| 5 | #68 | a `request` entry per package a transport carries in; sessions as records; the `unique` map holds what request threads routed |
| 4 | #62 | recorded `http`/`libp2p` calls attested by a host key (removed by format 6) |
| 3 | #40 | messages as mail records (`{kind: "mail", op: "put", …}`), their CID the message id; no envelope or outcome entries |
| 2 | #33 | unsigned entries; identity keys and signatures as byte strings |

## Layout

| file | what (the TypeScript it was ported from; the machine's parts were deleted in #55) |
|---|---|
| `cbor.zig`, `cid.zig` | dag-cbor as @ipld/dag-cbor + cborg do it; CIDs (`cid.ts`) |
| `json.zig` | JSON.stringify quoting, Number::toString, RFC 8785 (`envelope.ts jcs`) |
| `store.zig`, `sqlite.zig`, `sqlite_store.zig` | the store interface; the SQLite file as blocks and the index keys (an older format refused, nothing of it read) |
| `any_store.zig`, `migrate.zig` | either backend for serve and the tools (a SQLite file or a RocksDB set; an `lmdb:` spec refused); `skein-kernel migrate` (a file into a RocksDB set) |
| `rocksdb_store.zig`, `host.zig` | the one-process kernel (#158): the RocksDB backend (a set of one database, its gate, a call's committed `View`); `skein-kernel host` (the I/O thread, the worker pool and run queue, the host-read socket) |
| `index.zig` | the index as ordered keys (format 30: the maps `v`, `m`; every head a fact `kernel/head/<name>`; every step a fact under `kernel/step` and `kernel/thread/<T>`, settled by the store; no pointer, no log) |
| `log.zig`, `heads.zig`, `dispatch.zig`, `programs.zig`, `syscalls.zig` | `log.ts`, `records.ts`, `heads.ts`, the dispatch table (#77; `src/runtime/dispatch.ts` reads it), `programs.ts`, `syscalls.ts` |
| `engine.zig`, `engine_wasmtime.zig`, `fuel_host.zig` | the engine interface and the one fuel meter (#5; the host meters each run); the tests' host: wasmtime behind compile/run/one host callback, running the fuel compiler module; traps in classes every engine can report (`Trap`) |
| `engine_host.zig`, `wasm_store.zig`, `wasm.zig` | the wasm kernel the Go host embeds: the host's engine (code and the declared fuel compiler handed to the host), the host's stores, preview1 only, the exported ABI |
| `fuel_module.zig`, `wasm_fuel.zig`, `fuel_name.zig`, `fuel_module_test.zig` | the fuel compiler (kernel-app fuel stage): the module a host runs, its source (wasmtime's rules), the build tool that names it for the kernel (`fuel_compiler.cid`), the test that its output is the source's byte for byte |
| `wasi.zig`, `vfs.zig`, `tree.zig` | the WASI host and vfs (deleted); `tree.ts` |
| `objects.zig` | none: the synthetic `.git/objects` (issue #2, docs/VM.md), loose-object framing over git-raw records |
| `runner.zig`, `shell.zig`, `program.zig` | module cache and `runModule`; the shell; one program step and the `skein` imports (deleted) |
| `scheduler.zig` | the scheduler (deleted) |
| `serve.zig`, `ipc.zig` | the kernel as the host drives it (`src/host/kernel.ts`, issue #33) |
| `replay.zig`, `cmd_shell.zig` | `skein-kernel replay` (was `skein-dev replay`); the shell test driver |
| `fuel.zig`, `fuel_test.zig` | `skein-kernel fuel` (fuel accounting as a query over the log); the fuel unit tests (issue #5) |
| `component.zig`, `component_test.zig`, `test/components/` | WASI 0.2 components (issue #34): the standard worlds and `skein:kernel/skein` over the preview1 implementation; the unit tests' C program in three builds and the `fetch` component (`build.sh`) |
| `addressbook.zig` | the address book (#70, #77): the head `peers`, lookup by key, the genesis's seed, the kernel's `peers` operation (`write`) |
| `authfetch.zig` | BRC-104's SimplifiedFetchTransport framing (the payloads a request and a response sign), which the door checks; the in-step client it was (#126) is gone (#157) |
| `beef.zig`, `door.zig`, `door_test.zig` | the door (#121): BEEF's pattern table, decoder and encoder, the BUMP's nodes and root; the row filters (`beef`) over a package, against `chain/state`'s headers; `restore` |
| `chain_methods.zig`, `chain_module.zig`, `chain_status.zig` | the chain stage: the SDK chain module's methods as the host runs them (`chain.check`'s `beef` and `reject`, `status`, headers, follow, proof) and their reads; its wasm root (`zig build chain`, gohost/chainwasm); the kernel's check of a status answer and the follow fact's content |
| `signer.zig` | the kernel's own key questions (#70, #126): bsvz's ProtoWallet over the instance's signer (`HostKeyOps`: the identity key, a derived key, a signature over a digest, each one SDK `brc100` frame answered at once). The door's BRC-104 check asks only the sender's derived key and verifies the signature itself (`verifySignature`); the auth module's handshake and reply sign with `createSignature` |
| `signer_ops.zig`, `signer_module.zig` | skein's signer (plan-ka-signer): the instance's wallet as the host runs it (`zig build signer`, gohost/signerwasm, gohost/signer), bsvz's ProtoWallet over skein's key operations, one BRC-100 frame in, its result frame out, the key handed in for one call. Its encrypt takes its number from the kernel: the next 32 bytes of the signing step's own stream (`skein_draw`, asked re-entrantly while the kernel is inside its `wallet` request; `Runtime.drawing`), the IV HMAC-SHA256(the derived symmetric key, draw ‖ plaintext), so a rerun encrypts to the same bytes (`test/signer/encrypt.json`). With no kernel to draw from (the auth module's frames) an encrypt answers an error frame |

## What is not the same, or not here

- **The synthetic object directory** (issue #2) is only here. In a tree,
  `.git/objects/xx/yyyy…` is a gitlink naming the git-raw record; to
  programs it is a read-only file of zlib bytes; a loose object that git
  writes is hash-checked and kept as the record; `.git/objects/pack` takes
  nothing new (docs/VM.md). The TypeScript runtime treated those paths as
  plain files and gitlinks as empty directories.

- **Sleeping shells** are not parked mid-instance (no JSPI): the run is
  abandoned at the sleep after writing `waiting`, and the wake re-executes the
  thread from its origin, verifying every update against its chain — the
  restart path — and carries on under the waker's answer (#69, #126: the
  sleep is a `deadline` event). Same records; a re-execution per wake.
- **Traps** are recorded by class, never by an engine's message: unreachable,
  memory out of bounds, a table access or indirect call (out of range, a null
  entry, a signature mismatch), divide by zero (a remainder too), an integer
  result unrepresentable (a divide overflow, a float truncation out of range
  or of NaN), stack overflow (as V8's RangeError text), anything else `wasm
  trap`; each class has one text, the same natively and in the browser.
- **Messages that only exist as JavaScript text**:
  wasm compile errors, cborg decode errors ("CBOR decode error") and
  multiformats CID decode errors are approximated. They reach records only
  when a program prints what an import told it or a step fails that way.
- **Engine limits**: wasmtime's default wasm stack (512 KiB) and V8's differ,
  so a deep enough recursion overflows at a different depth.
- **A due call's own crash lines** (`runtime: <stack>`) are not stack traces.
- **The store file** (#30): blocks and the state pointer, not sqlite.ts's
  tables; the explorer, `skein-dev` and `skein-host` read it
  (`src/runtime/index-store.ts`, which ignores the state record's `format`).
- **Not ported**: the index rebuild of a stale older store (`edges.rebuild`;
  such a store is refused), `putMessage` and
  the `messages` table (the runtime does not write them), `handles`, the
  `waitersOn`/`waitingFrom`/`due` queries (the kernel does not ask them; the
  maps would be `launched ‖ origin` and `identity ‖ origin`, and `due` is a
  range of `sleepers`).
- **Components in the browser build**: the browser build runs preview1
  modules only ("The browser build" above). The
  seams are `engine.zig` and `component.zig` (the wasm engine) and `index.Backend` (a key→bytes
  map with one pointer: blocks by CID, a transaction, the state pointer);
  the scheduler, the index, the WASI and skein imports, the vfs and the
  codecs touch no OS. `serve.zig` and `replay.zig` are the native front ends.

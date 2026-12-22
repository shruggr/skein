# kernel-zig

The skein kernel in Zig: the scheduler, the index (ordered keys beside the blocks), the kernel's
facts (the steps, the heads, grants, the claim and the route table among them), the WASI preview1
imports and the `skein` imports. It builds for `wasm32-freestanding`: the wasm kernel skein ships
(gohost/kernelwasm), its engine and store the host's imports. ONE ENTRY, `skein_enter` (plus
`skein_draw` for the wallet's draws); the kernel WRITES NOTHING: the host writes what a call built.
An instance runs the kernel it names, `kernel/code` (below), not the host's: the host's own is only
added to an image that carries none. Its unit tests run natively, programs on wasmtime's C API,
stores in memory.

**skein next (store format 38).** An
instance is its steps, a store, a route table with roles, and programs. An arrival earns its
admitting step in one of two ways: its SENDER is proven (by the door its row names, door.zig and
scheduler.zig openDoor: `kernel.brc104` reads the request's x-bsv-auth-* headers, `kernel.full`,
the default, a signature part {sender, protocol, keyID, counterparty, signature}, an app's door
`<app>.<fn>` run as a check is; the host hands every request whole and gathers nothing) or its CONTENT is proven (its row's checks: the chain app's `chain.beef`, which asks the
host's chain; a proof check). ONE KERNEL CALL (plan-ka-stage5): `skein_enter(store, {arrival,
time})` — the arrival a request `{request: {record, base}}`, a due call `{due: <thread>}`, an answer
`{answer: {from: "sub", name, body}}` (a
delivery of a subscribed fact: from an instance the fact itself, body `{route, version, record}`,
passed in AS A REQUEST TO `route` (a request row): after bookkeeping that proves nothing (the route
subscribed, 403; the version newer than the one it took, 409) it meets the door its row names — a
fact that is a request record is handed to it for its sender (the default door: its signature part,
admitted once), kept as delivered; anything else has no proven sender; the row's role; its checks), or an image `{image: <the boot input>}` — answers `{commit: {thread,
batch?}}` (`batch`: the ONE step the call built; none: the thread followed, e.g. the same request's
thread there already) or `{response: {status, type, headers, body}}` (a read row's answer, a
refusal — its JSON body `{"status":"error","code","description"}` rendered by the kernel — a due
call's 204). The kernel WRITES NOTHING: what it puts goes to the host's buffer of the call, and
every key it reads, on a view or the instance's writer, is noted. The HOST writes the buffer and the
step in ONE write held to every read the call made (and the chain's half), or drops them; a write
refused because a read changed is followed by the host calling `enter` again with the same arrival
and the same time — the kernel reruns nothing itself. NO GUARANTEE RESTS ON THE ORDER A HOST RUNS
CALLS IN: two calls that would contradict each other cannot both be written, whatever their order,
because each write is held to what its call read; one step per instance at a time is skein's stock
host's own choice, and a request never waits for its own handler (the handler is its thread's next
step, a due call of its own).

Every step is a fact, one per write, SETTLED by the store at the commit: the settled step `{parent?,
tick, thread, at, fuel, arrival, facts: [{name, id}], ended, client?, kernel}` is stated under
`kernel/step` and `kernel/thread/<its thread>` at its version (tick, 0), its facts at (tick, 1),
(tick, 2), …. THE STEP IS THE CONTRACT WITH THE HOST: what the host handed in — `at`, the time of the
call that ran the step (ms: the request's or answer's arrival, a due call's own; never raised), and
`arrival`, the step's own arrival, a one-key map linking the block it arrived as (`{request: <the
stored request record>}`, `{firing: <a delivery's stored package>}` — the package `{source, name,
version, cid}`, its `cid` linking the fact's record, a block of its own, not kept inline as well —
`{answer: <the chain's status record>}`, `{image: <the image record>}`), or `{due: null}` (a due call's "continue now"), or
`{continuation: [<the ending step of each thread a woken step waited for, in the wait's order>]}` —
what it counted, `fuel` (the step's programs', by the instance's `kernel/fuel` method; 0 for a kernel
step), and what it settles: `thread`, `facts`, `ended`, `client` (a link to the answer a request
thread's ending step gives its client), the `tick` (the newest `kernel/step`'s + 1) and the `parent`
(that step), given by the store. `kernel` links the kernel's OWN PART, a block of its shaping, never a
fact's content and never handed to an app: `{vars_in?, door?, method, launched, vars?, end,
stderr?}` (`door`: on a thread's admitting step only, the door it was admitted by, a block of its
own; the thread's later steps read it, and the stored request its arrival links, from the thread's
first step, `kernel/thread/<T>` at place 0 — scheduler.zig carriedOf).

**An app reads a step whole** (`scheduler.zig` factView): a `kernel/step` row's record, or a
`kernel/thread/<T>` row's at place 0, is the step's contract `{tick, parent?, thread, at, fuel,
arrival, facts, ended, client?}` — its arrival as its handler was handed it (a request `{method, path,
query, headers, body, sender?, id}`: the path rebased by the door's base, a typed row's body the
type's object (a chain.beef row's the BEEF object), the sender the door proved; a delivery `{name, record, sender?, id}`; the
image record; a continuation's `{outcomes}`), `client` the answer read by its link; the door's
`passed` and the kernel part are not handed. A `kernel/thread/<T>` row at a place > 0 (a marker) is T's
opening, its firing's record read by its link. The same view is a firing's record when an `on` hears a
step. So a fact leads to its cause: its version's tick → `kernel/step` after `{tick, i: -1}`, limit 1
→ its thread → `kernel/thread/<thread>`, limit 1 → the admitting step's request and sender. There is no log: an instance is its steps, made by its FIRST STEP — the
kernel's, built by the `{image}` call from the image record it makes of the files the host hands
with the call (its given read side; only what the install plan names is put): one write, tick 1, no
parent, method `kernel.genesis`, its thread's arrival `{image: <the image record>}`; it states the
genesis facts and the instance's self (`kernel/identity`, `kernel/handle`, `kernel/defaults`), and
ends done (a first step that fails makes nothing: the call fails). An end is `{done: <link>}`,
`{failed: <link to {kind, message}>}`, or `{continue: {wait: [threads], method}}` — `wait: []` is
"continue now", and `from: "door"` waits for an answer from outside.

An admitted request or delivery is ONE step, its ADMITTING STEP (method `kernel.commit`: its blocks and
transaction with it; it states `kernel/request/<route>`, a signed request's `kernel/unique/<key>`, a
delivery's `kernel/taken/<source>/<fact>/<route>`, and ends "continue now" naming the handler's method —
or, an answer to a waiting thread, that thread's next step); its conditions are what its call read —
the instance's own keys exactly as the chain's, noted by the host (no instance reads another: an
instance's facts reach a subscriber only in the delivery's arrival) and read again
by the store's commit — one lost refuses the write and the host calls again. Another writer's step
alone refuses nothing: two writes that read nothing of each other both land, each after the newest
step when it commits (there is no slot). The admitting call ends there (ONE STEP PER WRITE): the
admitting step leaves its thread due, and the handler's step is a DUE CALL of its own — `{due:
<thread>}`: the kernel builds its one next step for a write of its own, or answers 204 (nothing to
do). A step that creates a thread or makes one due (a launch, a subscription's firing, the end of a
thread another waits on) states that thread's own name `kernel/thread/<it>` among its facts, after
its own (a MARKER, at a place > 0; a thread's own steps are its place-0 rows); the host's due
service, told of each `kernel/thread/` fact, makes one due call per fact. A due call's write holds
what it read of its thread (its newest step): a write refused by it wrote nothing, and the host
makes the call again, with the same time, until written. A due call that fails writes nothing; the
thread stays due and the call is made again.

THE CHAIN is part of the host interface: the kernel asks it through one host function,
`chain.check`, for the one app holding the `chain` service (the chain app, skein-chain): `{beef: <the
BEEF object>}` → pass `{txid}`; `{proof: {txid, bump}}` → pass `{txid, height}` only for a proof on our
best chain; `{header}` → pass `{height}` only for our best chain's header — or the chain's `{refused}`.
The chain module runs in the host, as its own wasm, and the host keeps the chain's HALF (the records
it would write, the versions it read) with the call and adds it to that call's write, only that one
(a version it read that changed refuses the write). A PROGRAM asks with the import `submit`, from a
step, a check and their in-VM callees, any number per step; a later submit is checked over the call's
earlier halves. A passing `{beef}` submit RECORDS: for every raw transaction of the BEEF the kernel
states `<app>/tx/<txid hex>` (display order) = the transaction's `bitcoin-tx` block, `<app>` the
calling app, in the same write as the chain's half, only when it changes — from a check (the
admitting step states it) and from a step (the step states it; the block taken from the BEEF object
handed in, put when not held) alike: the chain app's `chain.beef` records `chain/tx/<txid>`. The
host brings every later update (a proof, a header at a height the instance holds a proof at, a
proven spend, a rejection) as requests to the chain app's rows (`/chain/proof/`, `/chain/header/`,
`/chain/spend/`, `/chain/rejected/`); the kernel holds no chain status of its own. A step that made chain calls and
ends failed has the host drop the half (`chain.drop`): a failed step lands nothing, in the chain
neither. A read row gets the import's read-only error. A chain fault (no chain, the module failed) is
the host's: the due call fails, nothing written, or the request is 500 ERR_CHECK.

A STEP'S REQUEST (scheduler.zig hRequest, admitThread): the import `request(rec)`, in a
step or its in-VM callees (a check, a read and a door get the read-only error), takes a request
`{method, path, query, headers, body}` as stored — every link in it an ID handed to the step (as
`stateId`'s) — finds its row (a request row of the route table) and starts its thread as `launch`
does: the opening is the request opening (`{request: <the stored record's hash>}`) plus `cause`
`{thread, step?, place}`, the record and the opening carried, the thread in `launched`, its marker
stated. Its due call is its admitting step, `kernel.commit` (`nextMethod`): the row (404), the role
with no principal (401 unless `anyone`), a read row answered, the body read back by the row's type
(the type's fault 500 ERR_CHECK), the checks (a chain or store fault the host's: nothing written,
the thread stays due); admitted, `admit` with that thread (no opening put); turned away, the
answer is the thread's done end, written with its door block if a row was found, the chain's half
dropped if a check's `submit` passed. Its handler's step reads the request from the row after the
marker (`carriedOf`).

The row's handler runs directly — an app's class (the request's thread) or a kernel operation
(objects, head, route, grant, claim, session, fuel) that returns
data. `kernel.session` is the BRC-104 handshake (`POST /.well-known/auth`, role anyone; auth.zig
initialRequestOf, initialResponse): checked in the admitting call, answered by one step that asks the
wallet for the signature, states `kernel/session/<hex>` `{nonce, peer, peer_nonce}` (nonce: SHA-384 of
the stored request record) and ends done with the initialResponse. The door admits a brc104 request
only on such a fact of this instance naming the request's key (401 ERR_SESSION); a brc104 thread's
ending step asks the host's `brc104.sign` with `{peer, peer_nonce, request_id, status, headers, body}`
and keeps the part on its `client`. A refusal and a read's answer are never signed. A
kernel step (`kernel.<op>`, `kernel.genesis`, `kernel.commit`, `kernel.sign`) lists what it states
as an app step does (`program.Said`) and reads it first — its reads, its statements (a head moved
among them: `kernel/head/<name>`), its answer and its end; it writes nothing directly. A SIGNING
THREAD (kernel-app stage 8) is a launched thread of ONE step, `kernel.sign`: it asks the instance's
wallet mid-step (the `skein_peer.request("wallet")` import, the BRC-100 frame its opening holds as
`sign`), checks the answer against the instance's key where it can (`verified`, `failed`; else
`host`) and ends done with `{frame, check}` or failed; a host with no wallet is the host's fault
(nothing written). A rerun of the step asks the wallet again (encrypt draws from the step's own
stream, `skein_draw`, so it answers the same).

THE STEP MODEL: a thread is a kernel-held object of a CLASS, fields and methods; a STEP is one
method run over ONE arrival — input `{kind: "step", class, method, fields?, arrival: {request |
firing | launched | continuation}}` (its routing, its input and its variables; no time, no self),
output `{fields: bytes, next: {done:
value} | {wait: [thread CIDs], method}}`. What else the step runs in, the program asks for: the
import `context` answers its own program `{thread: <the thread's ID, a link>, class, method,
arrival: {<kind>}, fields?, self: {handle, identity}}` (the routing, the input and the fields as
handed, the instance's self), an in-VM callee of the step `{thread, self}`, a check or a read and
their callees `{self}` (scheduler.zig hContext, cContext); no time, which the clock gives. A wait's method runs once every thread it names is at
rest, with their outcomes in the wait's order (`continuation: {outcomes: [{value} | {failed: {kind,
message}}]}`); `launch(class, value)` starts a thread whose `start` runs on `{launched: {value}}`
once the launching step lands; `on(name, class)` starts the class on each later fact of that name
(`{firing: {name, record, passed: [], id}}`; the thread's origin carries its cause `{thread, step?,
place}` — the stating step's thread, that thread's step before it, and the statement's place in the
step; a launched or signing thread's the launching step's and the launch's index — no tick). A
subscription is a fact the step that called `on` / `off` stated: `kernel/on/<fact name, hex>/<app,
hex>/<role, hex>/<fn, hex>`, content `{on: true}` or `{on: false}`, stated only when it changes the
subscription (an `on` already on, an `off` not on, states nothing); the subscriptions to a name are
the names under `kernel/on/<fact name, hex>/` whose latest statement is `{on: true}`, firing in the
order of those statements' versions. The opening record names what runs and what caused it, no
copies, no tick (kernel-app stage 1). What runs is `program` (the program record's hash as the app's
record listed it when the thread opened: part of the thread's identity, looked up by nothing),
`programName` (`"<app>.<program>"`) and `class`; each step runs the program the app's record lists
under `programName` at that step (scheduler.zig programOf), and a name it lists no more fails the step
(`<app>.<program>.<class>: no such function`). What caused it is a request thread's `arrival:
{request: <the content hash of the request record as received, bytes>}` — the same request to the
same handler is one thread, found by its call before any check runs (`{commit: {thread}}` with no step; a copy whose write was refused
because another copy's landed first answers the same on its rerun); the stored record (the checks'
rewrite, when they rewrote it) is the admitting step's arrival, which every later step of the
thread reads from that first step; a delivery's `{firing: {name, value: <link to the
fact's content>, read: <link to the version taken>}}`; a subscriber's `{firing: {name, value}}`; the
image's `{image: <link>}`. The kernel builds the arrival a step is handed when the step runs, from
its call and its thread (the stored record's payload; `sender` and `passed` from the door its first step
links; `id` the stored record's link). A step that exits non-zero is
`failed` (the last stderr line), a trap `blew-up`, fuel run out `cant-do`; a failed step lands
nothing.

## The host surface

The source is the reference: src/log.zig (records, fact names, the image record), src/dispatch.zig
(rows), src/grants.zig (roles), src/door.zig (signature schemes), src/scheduler.zig (`Runtime.enter`
and its arrivals, the handler contract, `enterOutValue`, `firstStepIn`), src/wasm.zig (the exports:
`skein_enter`, `skein_draw`, and the buffer and host-call exports `skein_alloc`, `skein_free`,
`skein_result`, `skein_args`, `skein_host_call`; the imports `skein_engine`, `skein_store`,
`skein_peer`), src/program.zig (the `skein` import table a program sees).

## The modules and their copies

`build.zig` builds five wasm modules; the Go host carries a committed copy of each:

| step | module | what | the host's copy |
|---|---|---|---|
| `zig build wasm --release` | `zig-out/wasm/skein-kernel.wasm` | the kernel (src/wasm.zig) | `gohost/kernelwasm` |
| `zig build auth --release` | `zig-out/auth/skein-auth.wasm` | BRC-103/104 (src/auth_module.zig) | `gohost/authwasm` |
| `zig build chain --release` | `zig-out/chain/skein-chain.wasm` | the chain module (src/chain_module.zig) | `gohost/chainwasm` |
| `zig build signer --release` | `zig-out/signer/skein-signer.wasm` | the instance's wallet (src/signer_module.zig) | `gohost/signerwasm` |
| `zig build fuel` | `zig-out/fuel/skein-fuel.wasm` | the fuel compiler (src/fuel_module.zig), always ReleaseSafe | `gohost/fuelwasm` |

A commit that changes a module refreshes its copy in the same commit: each copy's `update.sh`
rebuilds it and copies it (`gohost/kernelwasm/README.md`); each copy's test fails when a fresh build
newer than the sources differs from it.

## Build

Zig 0.16.0 is pinned by the repo's `mise.toml` (`mise install`, then prefix commands with `mise
exec --` or activate mise).

- **wasmtime** (the tests' engine only): the C API release, not vendored. `scripts/wasmtime-c-api.sh`
  (from the repo root) downloads this machine's release (v49.0.1, x86_64 or aarch64, Linux or macOS)
  into `~/.local/wasmtime-c-api/`, where `build.zig` looks by default
  (`wasmtime-v49.0.1-<arch>-<os>-c-api`); `-Dwasmtime=<dir>` or `$WASMTIME_C_API` name another
  directory. The static `libwasmtime.a` is linked into the test binary.
- **skein-sdk**: a path dependency in `build.zig.zon`, `../../wt-skein-sdk-next`: a skein-sdk clone on
  branch `rt-b` beside this repository's clone, under that name (or `scripts/sdk-local.sh` with
  `SKEIN_SDK_DIR`). The kernel imports its `cid`, `cbor`, `brc100`,
  `bsvz` and `chain` modules (`build.zig` sdkImports, `-Dwallet=false`).

```
cd kernel-zig
zig build --release          # all five modules (ReleaseSafe)
zig build wasm --release     # the kernel alone
zig build test               # unit tests, incl. the frozen vectors in test/fixtures.json
```

A build without `--release` is a DEBUG build (about 2.2× the size and slower); everything that runs
the wasm kernel — the Go host's copy, the tests — runs the release build.

wasmtime's compilation cache (`~/.cache/wasmtime`) is on: a cache of machine code for module bytes,
not state. `SKEIN_WASMTIME_CACHE=0` turns it off.

## Fuel (issue #5)

One fuel rule on every host (kernel-app fuel stage): the code a step runs is counted by a **fuel
compiler**, a wasm module the HOST runs (`src/fuel_module.zig` over `wasm_fuel.zig`, `zig build fuel`
→ `zig-out/fuel/skein-fuel.wasm`, always ReleaseSafe: its bytes are its name). The instance declares
which compiler its code is counted with: the fact `kernel/fuel` → `{compiler: <the compiler's raw
CID>}`, stated by its first step (the kernel carries that CID as a build-time constant,
`fuel_compiler.cid`, made by `src/fuel_name.zig`) and re-declared by root with the kernel operation
`fuel` (`{compiler: <bytes>}`; stated only when it changes). The kernel hands the host each program's
code and the declared compiler (`skein_engine.compile`); the host counts and compiles it (Go:
`gohost/fuel`, `gohost/fuelwasm`, cached per {code, compiler}; the tests' host: `engine_wasmtime.zig`
over `fuel_host.zig`) and lists the counted code's imports for the kernel (`imports`). A refusal is
the program's compile error, the compiler's text on every host. A host without the declared compiler
does not run the instance (its kernel call fails; nothing is written); an instance with no
`kernel/fuel` records the step failed ("no fuel compiler is declared (kernel/fuel)"). wasmtime's own
counting (`consume_fuel`) is off. Fuel is an instruction count, not a clock: the same module and
input burn the same fuel on every machine.

**The kernel's own code (plan-ka-kernelcode).** The kernel is installed in the instance as the app
named `kernel`: its app record `{kind: "app", name: "kernel", programs: {kernel: <program record>},
tree}`, the program's `code.wasm` the kernel's wasm module (a raw block in the instance). The fact
`kernel/code` → `{code: <link to that module>}` names the code the instance runs. ONE rule states it
(`heads.zig` `install`): a step that moves `kernel/head/kernel/app` to a record whose `programs.kernel`
names other code states `kernel/code` right after the head (a record naming no such code: the head
alone). The image builder makes the app `kernel` from the image's `etc/kernel.wasm` (the last of the
genesis `heads`), so the first step states it; root installs another with `kernel.objects` then
`kernel.head {name: "kernel/app", tree}`, run by the old kernel. The host reads the newest
`kernel/code` on the call's own store for every call, runs that code, and holds the read at the
call's write: a call that ran a kernel an install replaced is refused and runs again on the new one,
and a thread in flight continues on the code named when its next step runs.

- **Per step, one budget** (`engine.Meter`): a handler program and every program it calls in-VM draw
  on one budget, metered by the host: each run is handed the limit (what the step has left,
  `Meter.give`), the host answers what a running instance has left (`fuel_left`), and a run started
  inside another's host call leaves the enclosing run with what it left. A step's fuel is the limit
  less what is left: the sum over everything that ran in it. Re-running a step burns the same fuel
  again.
- **The field**: the step records `fuel` (an integer); a step that failed before running wasm, and a
  kernel step, records `fuel: 0`. The method it was counted by is the instance's `kernel/fuel` at the
  step's version.
- **The limit**: `fuelPerStep` in the instance's defaults (`kernel/defaults`, a decimal string, as
  every default is), read at the start of each step; without it 10^12 (`scheduler.FUEL_PER_STEP`).
  Out of fuel (the counter running out, in whichever instance) the step ends failed, `{kind:
  "cant-do"}`, with `fuel` the limit. A check and a read row draw on `callFuelLimit` (default 10^10,
  `scheduler.CALL_FUEL`).
- Not metered: host time outside the VM (the peers, the signer), memory (a module's own max).

## The in-step clock runs on fuel (issue #38)

`clock_time_get` inside a step (realtime and monotonic alike) returns `max(last + 1, stamp + fuel ×
1 ns)` (`syscalls.ThreadClock`): `stamp` is the time of the call that runs the step (its `at`),
`fuel` the step's `engine.Meter.used()` so far — one meter for a step, its program and every program
it calls, so they read one clock — and `last` the previous read (the +1 ns tie-break: no two reads
equal). **1 fuel unit = 1 ns** (`NS_PER_FUEL`), fixed. Deterministic because fuel is; nothing is
recorded. A busy-wait on the clock ends on its own.

## Files and facts: no hashes in an app's view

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
  (`scheduler.zig` "files"). A failing step's writes are dropped with it. A check or a read row
  writes nothing.
- **Facts**: a fact is a name and a content. `state(msg, len, out, cap)` takes the map `{event:
  <name>, …}`; its content is the map without `event` (no `kind`, no `app`: those are plain fields of
  the content when stated), stored under its own hash, and the call answers that content's ID (its
  CID). `stateId(name, len, id, len)` lists an ID under a name with nothing put and nothing hashed;
  the ID is taken only if it was handed into this step — its thread's opening arrival link, the `id`
  of the step's request or firing, the `id` of every row a `facts` lookup of this step answered (its
  in-VM callees' included, and the `ids` a typed request or a typed fact handed), or what this step
  stated — else the call fails and says why. `stateTyped(name, len, type, len, bytes, len, out, cap)`
  states a typed fact: the bytes mapped by the type module `type` (its binary CID; `types.zig`), each
  block's hash checked, the blocks put, the stored form listed under the name and its type recorded in
  the step's own part (`types: [{i, type}]`); it answers the stored form's ID, and a `facts` row of
  it hands the type's object as `record`, with `ids`. One content under many names is one block. `facts(query)` answers rows `{name, version: {tick, i}, record, id}`
  (the running step's own facts: `version: {i}`, "this step, place i": they have no tick until the
  store settles the step), no `cid` (`id` the content's; a `source` lookup's rows have no `id`). The
  index key `v ‖ name ‖ 0 ‖ tick ‖ i` links the content: a fact's version is the tick of the step
  that stated it and its position in that step — 0 the step's own record (under `kernel/step` and
  `kernel/thread/<id>`); 1, 2, … what the step stated, in order; `after` takes a version; the step's
  random is seeded by its thread and the thread's step before it. A settled step lists what it stated
  in `facts` as items `{name, id: <content link>}` in order (a name may repeat; the version's `i` is
  the position + 1; a name is listed again only when its latest in the step differs). The kernel's
  facts: `kernel/step` and `kernel/thread/<id>` (the step record), `kernel/request/<address>` `{}`,
  `kernel/unique/<key, hex>` `{}`,
  `kernel/taken/<source>/<fact, hex>/<route, hex>` (a link to the delivery's read: the version taken), `kernel/await/<S>` (a
  link to the opening of a thread that waits on S), `kernel/srv/<service>/<path>` `{from, request}`,
  and the grants, `{held: bool}` each — `kernel/grant/<role>/<key, hex>` (the key holds the role),
  `kernel/call/<caller>/<callee>/<name, hex>` (the caller may call the callee under the name; `*`, hex
  `2a`: any name) and `kernel/service/<caller>/<service>` — stated by the genesis's step, the claim's
  and `grant`'s, each only when it changes what is held (`grant` answers `changed`); who holds what is
  each name's latest statement. The claim's step states `kernel/grant/root/<the sender, hex>`, then
  `kernel/claim` `{}` (its step's thread's first step is the claim's admitting step: its request's
  sender is the claimant; its body is a dag-cbor map the kernel does not read), then its own row's
  removal; there is no grants record
  and no head `grants` or `claim` (the names stay refused as heads). The route table, one name per
  row's key — `kernel/route/path/<path, hex>` (a request or read row, not a prefix),
  `kernel/route/prefix/<path, hex>`, `kernel/route/event/<name, hex>` — its content the row's own
  block or `{removed: <link to the row removed>}`; stated by the genesis's step (its `routes`, in
  order), `route`'s and the claim's, each only when it changes the name's latest statement (`route`
  answers `changed`). The table is every statement under `kernel/route/` in version order, folded by
  name: a row replaces its name's row in place, else comes last; a removal deletes it. Checks and
  read handlers are handed no `id`.
- An unknown `skein` import links, and the call answers 52.

## The index (issue #30)

The store is a key→bytes map of blocks and ordered index keys, one map per query shape, a one-byte
tag before each key (`index.zig`, its header is the authority; format 34). There is no pointer and
no log: an instance is its steps, and a set holds one when it has a `kernel/step` key:

| map | key → value | answers |
|---|---|---|
| `events` (`v`) | name ‖ 0 ‖ tick ‖ i → content | the facts, by name and version: every step (`kernel/step`, `kernel/thread/<T>`), and every statement — `kernel/request`, `kernel/unique`, `kernel/taken`, `kernel/await`, `kernel/srv`, `kernel/on`, `kernel/head/<name>` (a head: what it names now is its latest, `head`), an app's |
| `meta` (`m`) | "format" → the format | the index's format |

A thread's state is its newest step (its newest place-0 `kernel/thread/<T>`); the instance's clock
is the newest `kernel/step`'s tick; nothing takes a tick without a step. The store, not the kernel,
writes every `v` key: a write hands it ONE step — {thread, at, fuel, arrival, facts, ended, client?,
kernel: <the kernel's own part>}, no tick, no parent — and the store SETTLES it at the commit: the
next tick, the newest step its parent, the settled step {parent?, tick, thread, at, fuel, arrival,
facts, ended, client?, kernel}
stated under `kernel/step` and `kernel/thread/<T>` at (tick, 0), each fact at (tick, its place).

Keys: numbers 8-byte big-endian with the sign bit flipped; binary CIDs (prefix-free, so
concatenations split); strings uvarint-length-prefixed. The keys are a function of the steps.

**Writes.** Each write is the host's, one batch per call that built a step: what the call put (its
blocks, keys), its ONE step, what it read (the host notes every read and the store reads it again at
the commit: a read the write depends on that changed refuses it, and the host calls again with the
same arrival and time; another writer's step alone refuses nothing), and the chain's half the host
kept with the call, all or nothing; the format key goes with the instance's first step. An admitting
call saves its admitting step; each due call saves one step. A crash between them leaves the thread
due: its `kernel/thread/<it>` fact stays told-not-done in the host's due service, which makes the
call again at the next start, in an ordinary write.

**Older stores.** A store in any other format than this kernel's is refused; nothing is imported or
migrated.

## Traps

Traps are recorded by class, never by an engine's message (`engine.zig` `Trap`): unreachable, memory
out of bounds, a table access or indirect call (out of range, a null entry, a signature mismatch),
divide by zero (a remainder too), an integer result unrepresentable (a divide overflow, a float
truncation out of range or of NaN), stack overflow, anything else `wasm trap`; each class has one
text on every host.

## Layout

| file | what |
|---|---|
| `wasm.zig` | the wasm kernel's root (`zig build wasm`): the exports, `skein_enter`, `skein_draw`, the `skein_peer` requests |
| `engine_host.zig`, `wasm_store.zig` | the wasm kernel's engine and store: the `skein_engine` and `skein_store` imports |
| `scheduler.zig` | the runtime: `enter` and its arrivals, the checks and the door, the admitting step, threads and steps, the kernel operations, the in-VM calls and the `skein` imports' handlers |
| `program.zig` | the `skein` import table and running one step of a program |
| `log.zig` | the record shapes (request, door, genesis) and the kernel's fact names |
| `index.zig`, `store.zig` | the index as ordered keys beside the blocks, and the store interface the kernel sees |
| `dispatch.zig` | the route table: rows, their checks and the fold of `kernel/route/…` |
| `grants.zig` | roles, grants and the gate |
| `door.zig`, `authfetch.zig`, `signer.zig` | the kernel's two doors (`kernel.brc104`: the record built from the x-bsv-auth-* headers, its check; `kernel.full`: the signature part's check), the replay keys, BRC-104's request framing, the kernel's own key questions |
| `heads.zig`, `on.zig`, `programs.zig` | heads as facts and the install rule (`kernel/code`); subscriptions; program records |
| `boot_rules.zig`, `boot_manifest.zig`, `boot_json.zig` | the install rules the `{image}` call runs: an image's files and its apps' manifests checked, the image record built |
| `chain_module.zig`, `chain_methods.zig` | the chain module the host runs (`zig build chain`) and its methods |
| `auth_module.zig`, `auth.zig` | the BRC-103/104 module (`zig build auth`) and its logic |
| `signer_module.zig`, `signer_ops.zig` | skein's signer, the instance's wallet the host runs (`zig build signer`) |
| `fuel_module.zig`, `wasm_fuel.zig`, `fuel_name.zig` | the fuel compiler (`zig build fuel`), its source, the build tool that names it (`fuel_compiler.cid`) |
| `engine.zig`, `runner.zig` | the engine interface, the fuel meter and trap classes; compiled modules and `runModule` |
| `wasi.zig`, `vfs.zig`, `tree.zig`, `objects.zig` | WASI preview1 over a copy-on-write git tree; trees as records; the synthetic `.git/objects` |
| `syscalls.zig` | a step's clock and random |
| `json.zig` | JSON as the kernel writes it (JSON.stringify quoting, Number::toString, RFC 8785) |
| `engine_wasmtime.zig`, `fuel_host.zig`, `env.zig`, `test_keys.zig` | the tests' engine (wasmtime), its fuel compiler host, the tests' switches, the tests' in-memory keys |
| `tests.zig` | `zig build test`: every module's tests and the frozen vectors |
| `runtime_test.zig`, `index_test.zig`, `boot_rules_test.zig`, `fuel_test.zig`, `fuel_module_test.zig`, `wasm_fuel_test.zig` | the tests |

The test programs are in `test/`: `test/call` (`next`, `probe`, `clock`, `sub`, `listen`, the
fixture app `txstatus`; each `build-*.sh` rebuilds its committed wasm; the fixture app `updated`, one
app in two versions, rebuilt by `zig build bin` in its folder), `test/fuel`, `test/signer`,
`test/boot`.

# kernel-zig

The skein kernel in Zig: the block store, the input log, the index (IPLD maps in the store and one
state record), the scheduler, the kernel's tables (objects, heads, the route table, the grants),
the WASI preview1 imports and the `skein` imports. It runs wasm programs through wasmtime's C API
natively (`skein-kernel host`, one process for every instance of a host, RocksDB) and builds for
`wasm32-freestanding` (the wasm kernel the Node host loads on a worker per instance). The same log
gives the same entries, records, CIDs, derived state and fuel on every replay.

**skein next (store format 12, 2026-11-13; plans/skein-next/SPEC.md).** An instance is a log, a
store, a route table with roles, and programs. An arrival earns its entry in one of two ways: its
SENDER is proven (a signed request: `brc104` or `signed`, door.zig) or its CONTENT is proven (its
row's checks: the chain app's `chain.beef`, a proof check). Two kernel calls: CHECK (reads only;
signature, row, role gate, checks; a refusal writes nothing; a read row answers) and COMMIT (the
recheck at the tip, the gate again if the grants moved, the blocks and the entry written, the step
run to completion, the handler's answer returned). The row's handler runs directly — an app's
function (the request's thread) or a kernel operation (objects, head, route, grant, claim) that
returns data. Later work: `launch` (no wait), `await(name | thread)`, `on(name, fn)`. Gone: the
`serve` mode, mail and the address book, the front door / mail / resolve programs, middleware,
`kernel.brc104` sessions, `kernel.beef` (now the chain app's, skein-sdk chain/door), `deadline`,
`authfetch`, the shell and component runners (extras/ at the repo root). The interface as built —
records, rows, the CHECK and COMMIT frames, what a check / recheck / handler receives and returns,
the import table, the genesis — is "The host surface" below; the sections after it describe the
kernel up to v0.9.1 and are history until they are rewritten.

## The host surface (skein next)

See plans/skein-next/build-K.md, "THE INTERFACE AS BUILT" (the planner's copy), and the source:
src/log.zig (records, entries, genesis), src/dispatch.zig (rows), src/grants.zig (roles),
src/door.zig (signature schemes), src/scheduler.zig (CHECK, COMMIT, the handler contract,
`checkOutValue` / `commitOutValue`), src/host.zig and src/web.zig (the frames), src/program.zig
(the import table).

## Build

Zig 0.16.0 is pinned by the repo's `mise.toml` (`mise install`, then prefix
commands with `mise exec --` or activate mise).

- **wasmtime**: the C API release, not vendored. `scripts/wasmtime-c-api.sh`
  (from the repo root) downloads this machine's release (v49.0.1, x86_64 or
  aarch64, Linux or macOS) into `~/.local/wasmtime-c-api/`, where `build.zig`
  looks by default (`wasmtime-v49.0.1-<arch>-<os>-c-api`); `-Dwasmtime=<dir>`
  or `$WASMTIME_C_API` name another directory. The static `libwasmtime.a` is
  linked: the binary needs nothing of it at run time.
- **SQLite**: the system `libsqlite3` (3.38 or later, for JSON1).
- **RocksDB** (#158, the one-process kernel's store, `rocksdb_store.zig`): the
  system `librocksdb` through its C API (`rocksdb/c.h`), linked as sqlite3 is
  (`linkSystemLibrary("rocksdb")`). Built and tested here against 11.1.1
  (Arch's `rocksdb`: `/usr/include/rocksdb/c.h`, `/usr/lib/librocksdb.so`). The
  binary links the shared library, so it runs only where that same major
  version is installed: **a host's binary is built on that host** (below).
  The C functions used were chosen from those long in the C API (column
  families, write batches, pinned gets, iterators with an upper bound, LRU
  cache, bloom filter, `flush_wal`); not checked against 10.1.3's header. Not
  in the browser build.
- **skein-sdk** (by tag URL and hash in `build.zig.zon`): the codecs (`cid`,
  `cbor`, `mst`, `secp`) and the `chain` module (as `chainlib`: the door's
  BEEF parser and SPV verifier, #121, in both builds; natively also the host
  chain's tracker, #156), which brings bsvz (the
  SDK's lazy dependency, fetched by URL and hash). `-Dwallet=false`: the
  wallet module is never built. Zig fetches both on the first build into
  `kernel-zig/zig-pkg/` (git-ignored; nothing to set up or link: a clean clone
  builds with the toolchain, the two system libraries and wasmtime).

```
cd kernel-zig
zig build --release          # zig-out/bin/skein-kernel (ReleaseSafe)
zig build test               # unit tests, incl. test/fixtures.json made by src/runtime's formats
```

wasmtime's compilation cache (`~/.cache/wasmtime`) is on: a cache of machine
code for module bytes, not state. `SKEIN_WASMTIME_CACHE=0` turns it off.

### Building on the rack (RocksDB 10.1.3) — UNVERIFIED

The rack has its own RocksDB (10.1.3, `/usr/include/rocksdb/c.h`), mise's zig
0.16.0, sqlite3.h and the wasmtime C API under
`~/.local/wasmtime-c-api/wasmtime-v49.0.1-x86_64-linux-c-api`, and no zig of
the system's. The binary built on jr links jr's `librocksdb.so.11` and will not
load there: build it on the rack. The recipe, **not yet run on the rack**
(#158's builder had no access; nothing below is a reported result):

```
ssh rack
cd ~/Code/skein && git pull                       # the commit with #158
cd kernel-zig
export WASMTIME_C_API=$HOME/.local/wasmtime-c-api/wasmtime-v49.0.1-x86_64-linux-c-api
mise exec -- zig build --release -Dcpu=baseline   # baseline: a host-tuned build SIGILLs there
ldd zig-out/bin/skein-kernel | grep -E 'rocksdb|sqlite'   # expect the rack's librocksdb.so.10, libsqlite3
mise exec -- zig build test --summary all         # the unit tests (rocksdb_store.zig, host.zig among them)
```

Then a host that should run one kernel process sets `SKEIN_STORE_ROCKSDB` in
its host.env (see "One process for the host" below). If the C API of 10.1.3
lacks a function used here, the build fails at link time naming it; nothing
in `rocksdb_store.zig` needs a newer one as far as its headers go, but that is
unchecked.

## Run

```
skein-kernel host                          every instance of the host, one process (SKEIN_STORE_ROCKSDB, SKEIN_WORKERS)
skein-kernel replay <source.db> <out.db>   the log alone into a fresh store, no wallet
skein-kernel dump <store.db>               the derived state read through the index, as JSON (read only)
skein-kernel fuel <store.db> [--since n]   fuel per thread and in total
skein-kernel migrate --from <store> --into rocksdb:<db dir> --set <handle>
```

(skein next: `serve` and `shell` are gone.) `zig build web --release` builds zig-out/web/skein-kernel.wasm,
which src/host/wasm-kernel.ts loads. A plain `zig build web` (no `--release`) is a DEBUG build (about
2.2× the size and slower); everything that runs the wasm kernel — the package, the Go host's copy
(`gohost/kernelwasm/update.sh`), CI, the tests — runs the release build.

## Fuel (issue #5)

One fuel rule on every engine: each module the kernel runs is rewritten by
`wasm_fuel.zig` to count its own fuel (below, "Fuel by instrumentation"), on
wasmtime natively as under V8 in the browser; wasmtime's own counting
(`consume_fuel`) is off. Fuel is an instruction count, not a clock: the same
module and input burn the same fuel on every machine, so it is recorded and
replayed like any other field.

- **Per step, one budget** (`engine.Meter`): a handler program's step, or a
  shell step — the shell and every child it spawns (`skein.spawn`, pipes),
  nested instances drawing on one pool. The meter settles the running
  instance before a child starts and after it ends, so a step's fuel is the
  sum over everything that ran in it. A shell thread's steps are its
  segments: from a `running` update to the `waiting`/`finished`/`errored`
  that ends it (a sleep ends one; the wake starts the next with a full
  budget). Re-executing a thread from its origin on wake burns the same fuel
  again, and every recomputed update — its fuel included — is verified
  against the chain.
- **The field**: every update that ends a step (`finished`, `errored`,
  `waiting`) has `fuel` (an integer); `running` updates have none, nor do
  heads and dispatch chains. A step that failed before running wasm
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
time of the entry driving the step, `fuel` the step's `engine.Meter.used()`
so far — one meter for a handler step, one for a shell and every child it
spawns, so they read one clock — and `last` the previous read (the +1 ns
tie-break: no two reads equal). **1 fuel unit = 1 ns** (`NS_PER_FUEL`), fixed.
Deterministic because fuel is; nothing is recorded. A busy-wait on the clock
ends on its own: `equiv/serve.ts`'s clock scenario waits 50 ms on qjs
`Date.now()` and on python `time.monotonic()` and the shell's step burns
~3.6·10^8 fuel, under a 10^9 limit. A shell sleep's deadline is this clock
plus the sleep; the waker's answer drives the next segment's stamp and the
meter's new segment counts from zero. Outside a thread (`skein-kernel
shell`, no meter) the clock is `shell.Fixed`, as before.

Changed by it: an update's `until` (a sleep's deadline) moves by the fuel
burnt before the sleep; the Go programs of the time (run-handler, loop; Zig
since #54) burnt ~1.2k more fuel per step (their runtime read the clock);
any printed mid-step time.

## For the chain state (issue #29)

What this kernel adds for the chain app (shruggr/skein-chain), which since #79 holds the chain state every other app reads (docs/CHAIN.md).

- **Bitcoin codecs** (`cid.zig`, `bitcoin.zig`, #42): `putblock` accepts
  `bitcoin-tx` (0xb1) and `bitcoin-block` (0xb0, 80 bytes) with
  `dbl-sha2-256` (0x56), raw bytes, hash-checked, so a transaction's CID is
  its txid, a header's its block hash and a merkle node's its merkle hash
  (the digest in internal byte order); `get` returns the bytes as stored.
  The kernel **decodes them the IPLD way** (after IPLD's bitcoin codecs,
  bitcoind's field names): a header → `{version, previousblockhash → link,
  merkleroot → link, time, bits, nonce}`; a transaction → `{version, vin:
  [{txid → link, vout, script, sequence} | {coinbase, sequence}], vout:
  [{value, script}], locktime}`; **exactly 64 bytes under `bitcoin-tx` is a
  merkle node** `[left → link, right → link]` (IPLD's convention; a 64-byte
  transaction is malformed by convention, so the length decides). The
  header's merkle root names the root node, each node its two children
  (nodes, or at the bottom transactions), so a block's transaction tree is a
  DAG in the store — sparse, holding only the paths of the transactions held
  (docs/CHAIN.md "Proofs"). (The unregistered 0xb3 `bitcoin-merkle` of
  #29 is gone.)
- **Edges from kept bitcoin transactions** (`index.zig`, `bitcoin.zig`
  `edgesOf`, #42): a transaction a step keeps adds its inputs to the `edges`
  map, from the block itself at seq 0 — each input `spends` (locator = its
  vout, an integer). Kept headers and merkle nodes add **no edges** (decided
  2026-09-30: nothing asks the reverse questions; a proof reads down from
  the root); their forward links (`bitcoin.zig` `links`) stay what the
  explorer and packets follow. Keep is the trigger, not `putblock`: the map
  stays a function of the chains, and a block kept again (by any thread)
  adds nothing.
- **`edges(to, to_len, rel, rel_len, out, cap)`** (WIT `edges: func(to:
  cid, rel: option<string>) -> result<list<u8>, string>`): the edges into
  `to`, `rel` only if given, as dag-cbor `[{from, seq, rel, locator}]` in key
  order (from, seq, ord) — who spent txid:vout is the `spends` edges into
  the transaction's CID with that locator. A read: the index (a function of
  the log) plus the inputs of the bitcoin transactions the step kept so far
  (the edges its update will add); a kernel `call` reads the index only. The
  wallet's `spenders` map folded into it.
- **Plain entries** (`log.zig`, `scheduler.zig` `processEvent`):
  `{kind: "log", n, prev, time, box, event}`, the `event` kind of the
  entry encoding (genesis | mail | event+box | request+transport; none
  signed). The host admits one per event from its wiring (a header from a
  feed, a proof from the broadcaster; `admitEvent` in src/host/router.ts), with the record
  `event` names already put. Statuses are not events: they are signed
  messages from the status provider.
  Processing: the thread whose tip awaits the record's `subject` (a CID; a
  transaction's is its txid) steps with `input.event = {event, box,
  subject}`; else the first `mailbox` dispatch row from anyone on the
  entry's box launches its program with `args = {event, box}`.
- **`await` on a record**: besides a message the step emitted, a step may
  await any record in the store — the subject of a plain entry to come.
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
  read, never written. `nonce` is sha256(thread ‖ step ‖ index)[0..16]. The update lists it in `emitted`; it goes out only
  if the step did not error: a `mailbox` recipient's by a delivery thread
  the kernel launches (the messagebox program, args `{message, transport:
  "mailbox"}`), a `local` or `libp2p` recipient's handed to the host after
  commit (the serve notice `emit {message, body, transport, address}`). At
  start the kernel offers again what a waiting thread still awaits. A
  delivery thread that errors steps the awaiting thread with `undelivered:
  {message, error}`. Refused in a kernel `call`. docs/VM.md ("emit") and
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
  pre-filled. Processing the genesis (`scheduler.zig`) sets the head `main` to
  it. The head update has no `thread` (`heads.By.thread` is optional), and the
  genesis is refused if the tree is not in the store.
- **genesis `heads?`** (#141, `log.zig`): `{<head name>: <record CID>}`, the
  heads of an image's installed apps (`<app>/app`, `reads`), their records
  pre-filled by the loader. Processing the genesis advances each, after the
  dispatch rows and `main`, with no `thread`; refused if a record is not in
  the store, and a genesis naming `main`, `claim` or `grants` there is
  malformed. No format bump: a genesis without it reads as before.
- **genesis `owner?`** (#89, `log.zig`): an image names no owner. Its
  `claim` row is the kernel's `claim` operation (`scheduler.zig` claim):
  the owner is the message's sender (#127; a body's `owner` is not read),
  the sender's admin rows added, the claim row removed, the head `claim` at
  `{owner: <the sender>, messagebox?, handle?, domain?}`; the step input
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

## Components (issue #34)

The kernel runs **WASI 0.2 components** as well as preview1 core modules,
wherever it runs a module: a handler program's step, or a program the shell
spawns. `runner.zig` tells them apart by the binary's preamble.

A component targets `skein:kernel/handler` in the SDK's `wit/skein.wit`
(shruggr/skein-sdk, a Zig package dependency by URL+hash, #75; see its
`wit/README.md`):

- WASI 0.2.12: `cli`, `clocks`, `filesystem`, `io` and `random`;
- the interface `skein:kernel/skein`: the preview1 `skein` calls, including
  `emit`, `deadline` and `authfetch` (there is no `wasi:http`: #70, below);
- the export `wasi:cli/run`.

Imports the kernel does not answer, such as sockets, link as traps.

### Toolchain (pinned)

| what | version | where |
|---|---|---|
| wasmtime C API | v49.0.1 (its component API: `wasmtime/component/*.h`) | `~/.local/wasmtime-c-api/…` (unchanged) |
| WASI | 0.2.12 (the WIT is vendored in the SDK's `wit/deps`, from wasmtime v49.0.1's `crates/wasi/src/p2/wit/deps`) | |
| preview1 adapter | wasmtime v49.0.1's `wasi_snapshot_preview1.command.wasm` (sha256 `86c88319…9f76`) | `~/.local/wasi-adapter-v49.0.1/` (`$SKEIN_WASI_ADAPTER`) |
| wasm-tools | 1.259.0 | `~/.local/wasm-tools-1.259.0-aarch64-linux/`, linked from `~/.local/bin` |
| wit-bindgen | 0.62.0 (`wit-bindgen c`) | `~/.local/wit-bindgen-0.62.0-aarch64-linux/`, linked from `~/.local/bin` |
| wasi-sdk | 34 (for the unit test's C program) | `~/.local/wasi-sdk-34.0` |

To install them: `gh release download` the tools from
bytecodealliance/wasm-tools and bytecodealliance/wit-bindgen, and the adapter
from wasmtime's v49.0.1 release. The kernel build needs none of these. The
component fixtures the unit tests use are committed.

### The host side

`component.zig` is written by hand against `wasmtime_component_*`.
wit-bindgen has no C host bindings, so the host uses dynamic values: wasmtime
lifts and lowers through the canonical ABI, and the host reads
`wasmtime_component_val_t`. Every descriptor, stream, pollable and error is a
host resource.

To give **one behaviour**, the 0.2 filesystem, io and cli calls are answered
by the preview1 implementation itself (`wasi.Process.dispatch`), run against
a scratch memory:

- a `descriptor` is a process fd;
- a file stream has its own description at its offset;
- reads, writes, stats, readdir, opens, renames and links are the preview1
  calls.

So the tree, the errors and the inode numbers are the preview1 ones. The
other imports:

- **Clocks**: the run's clock, which is the entry's stamp.
- **Random**: the run's entry-derived stream. `insecure` and
  `insecure-seed` draw on it too.
- **cli**: the process's args and env. There is no terminal, and
  `initial-cwd` is none.
- **poll**: follows `poll_oneoff`'s rule. Clocks alone are a sleep, and every
  subscription fires.
- **skein**: calls `program.Host` exactly as the preview1 imports do. Its
  errors are the `result`'s string.

### Components and emit (issues #70, #67)

A component has no network import: there is no `wasi:http` and no
`skein:kernel/libp2p` (format 6 removed them, as it removed the preview1
`http` and `libp2p` imports). It reaches the world as a preview1 program
does: `skein:kernel/skein.emit(message) -> result<cid, string>` (the
component host's `sk_emit`, over `program.Host.emit`, the scheduler's
`hEmit`) — a message to a provider or a peer — and awaits the
answer, which steps it again. `test/components/fetch.wasm`
(`../programs/test/fetch`) is the fixture: it emits `{method: "GET", url}` in box
`fetch` to the address book's `fetch` provider, ends awaiting, and writes
the answer's body on its next step (`equiv/fetch.ts`).
`test/components/p2p.wasm` (`../programs/test/p2p-component`) publishes the
same way, by an emit to the `libp2p` provider.

Fuel is per store, so a component draws on the step's `engine.Meter` like a
module. If fuel is 0 when the call fails, the step ran out of fuel. Other
traps are read from wasmtime's message and reported in V8's wording, as for
modules.

`SKEIN_COMPONENT_TRACE=1` prints every component call and the preview1 call
behind it.

Three variables exist for the equivalence suite only; live instances do not
use them:

- `SKEIN_EXTRA_MODULES=<file>:…` makes `serve` and `replay` install modules
  that are not pinned, under their raw CIDs.
- `SKEIN_REPLAY_MODULE=<cid>=<file>` makes `replay` run `<file>` wherever the
  log runs module `<cid>`.
- `SKEIN_SHELL_COMPONENTS=<dir>` makes `shell` run the tools found there as
  `<name>.wasm`.

### Building a component handler

`../programs/test/fetch` is the example (an emit to the `fetch` provider, its
URL from argv or the step's input).

1. **Generate the C bindings.**
   `wit-bindgen c wit --world program --out-dir wit/bindings/c` gives
   `program.h`, `program.c` and `program_component_type.o`. The last one
   carries the world.
2. **Compile the program.** Build it for `wasm32-wasi` with `program.c` and
   the `.o`. In Zig, `@cImport(@cInclude("program.h"))`
   (the SDK's `skein_wit` module, `wit/zig/skein_wit.zig`).
3. **Keep wasi-libc out** if the program must draw the same random bytes as
   its preview1 build. Linking wasi-libc switches Zig's random (`std.Io`'s
   `randomSecure`) to `arc4random`. The SDK's `cabi` module (`wit/zig/cabi.zig`) provides the few libc
   functions `program.c` needs.
4. **Make the component.**
   `wasm-tools component new core.wasm --adapt wasi_snapshot_preview1=<adapter> -o out.wasm`.
   The adapter turns the program's preview1 WASI into 0.2.

A program that uses 0.2 directly needs no adapter: for example, C built with
wasi-sdk's `wasm32-wasip2`, as in the unit test.


### What is not the same

- **Fuel.** The adapter and the canonical-ABI glue execute instructions, so a
  component's fuel is not the module's. Each ABI replays itself exactly.
  Across the two ABIs, every update matches except `fuel` and `prev`
  (`equiv/abi.ts`).
- **Exit statuses.** `wasi:cli/exit` is ok/err. The v49 preview1 adapter and
  wasi-libc's 0.2 `exit` both report any non-zero status as 1. The kernel
  implements the unstable `exit-with-code`, but neither of them calls it.
- **Writes through the adapter** arrive in 4096-byte chunks. A pipe that
  reaches its limit (stdout's 1 MiB for a handler) keeps the chunks that fit.
  Under preview1, the whole write is refused.
- **Stdin of a handler step.** Through the adapter it has type `unknown`;
  preview1 calls it a character device.
- **Costs.** Values cross as dynamic values, so a `list<u8>` is one value per
  byte on the host side. A component is linked per compile, with its own
  linker.

## The index (issue #30)

The store is a key→bytes map: SQLite's `blocks` table and a `pointers` table
with one row, `state` → the CID of the **state record**
`{kind: "skein-state", log: <log tip>|null, cursor, heads: <root>|null, index: {<map>: <root>|null}}`.
What SQLite's `chains`/`updates`/`edges`/`entries`/`meta` held is now
**Merkle search trees** (`mst.zig`) whose nodes are blocks beside every
other record, one per query shape (`index.zig`):

| map | key → value | answers |
|---|---|---|
| `log` | n → entry | `logFrom(n)` (a range), genesis |
| `unique` | message (its mail record's CID), or a libp2p `p2p` event record's CID (#42/#51: a redelivery is refused) → entry | `byEnvelope` (the name kept), duplicate admission |
| `chains` | origin → {tip, seq, kind} | `chainTip`, `chainAppend` |
| `updates` | origin ‖ seq → update | `chainUpdates` (a prefix) |
| `threads` | at ‖ origin | every thread (the witness) |
| `resting` | ord ‖ origin (0.8.0: the tip's step number) | threads not finished, in resume order |
| `sleepers` | until ‖ origin | waiting threads by deadline |
| `awaits` | record ‖ at ‖ origin | the threads awaiting a reply to a message they sent, or a subject (a prefix) |
| `edges` | to ‖ from ‖ seq ‖ ord → [rel, locator] | what points at a record (a prefix) |
| `heads` | name → tree | `head` |

Keys: numbers 8-byte big-endian with the sign bit flipped; binary CIDs
(prefix-free, so concatenations split); strings uvarint-length-prefixed. A
node is the dag-cbor array `[left, [[key, value, right]…]]` (CIDv1,
dag-cbor, sha2-256, as every record). A key's level is the leading zero
5-bit groups of sha2-256(key), so nodes hold ~32 keys. The tree is
**canonical** — one tree per set of pairs, whatever the insertion or
deletion order (unit-tested with shuffled puts and interleaved deletes) —
so a map's root is a function of its contents and the state record is a
function of the log. The derivation is `sqlite.ts`'s, key for key.

**Commits.** Changes go to a working state; new nodes wait in memory. At each
log append the log maps' nodes and a state record are written (the entry is
durable before the provider hears back; the other maps as last committed);
after each processed entry, and at the end of `start` and of a drain,
every map's new nodes, the cursor and the state record are written in one
transaction and the pointer moves. Only the nodes the new roots reach are
written (intermediate versions within an entry are dropped). A crash loses
at most the unprocessed entry's derived changes, which reprocessing
recomputes (same CIDs).

**Per-entry cost** (measured over every replay in the suite): 2.5–7.5 new
index nodes per log entry (0.6–4.2 KiB), plus two state records (~0.5 KiB
each: one at admission, one after processing). A put writes at most the
nodes on one root-to-leaf path: log₃₂(n)+1 levels, ~5 at 2M keys. Replay
time is unchanged within noise (e.g. the generated `run` store: 1.36 s
before, 1.21–1.35 s after; `kurt/runtime.db.pre-replies` 0.57 s → 0.59–0.62
s): the wasm runs dominate.

**Older stores.** A file in the format before #30 (this kernel's before #30,
or the deleted TS runtime's) has no state record: it is imported from its tables —
the log from `entries`, each chain from its origin and `updates`, the cursor
from `meta` — through the same derivation, so the import and the
incremental path reach the same state CID (the suite checks it on every
replay). Opened for writing, the state record is written and the old tables
are renamed `legacy_*`; opened read only (a replay's source, `dump`), the
import stays in memory. A store whose old index is stale is refused (nothing
rebuilds it any more: `skein-dev rebuild` went with the TS runtime, #55).

**From TypeScript** (`src/runtime/index-store.ts`): a read-only `Store` over
the maps (the pointer re-read on every call, so it follows a live kernel),
used by the explorer and `skein-dev` (`rebuild` is refused on such a store:
the kernel keeps its index); and `buildIndex`, the same maps built
canonically in TypeScript — equiv checks it reaches the kernel's state CID,
and that every explorer page renders the same over the TS and the Zig
replays' files. The wallet (the SDK's `wallet`, #29) uses `mst.zig` as the SDK module `mst`
of its own for its index maps (inside the VM). **Not yet:** pruning old
spine nodes and state records; a cache bound (decoded nodes are dropped at
every commit).

### One process for the host (issue #158)

```
skein-host run (router.ts) ── one KernelHost ──▶ skein-kernel host   (every instance of the host)
   HostedKernel per instance                     I/O thread · workers (SKEIN_WORKERS) · run queue
   (the Kernel surface, frames tagged h)          one RocksDB database ($SKEIN_STORE_ROCKSDB) · one wasmtime engine
                  ▲              │                host-read socket <db dir>/kernel.sock (stores.ts)
                  └── frames ────┘
```

`skein-kernel host` (`host.zig`) holds every instance of a host whose stores
are sets of one RocksDB database (`rocksdb_store.zig`). The router starts it
once (`KernelHost`, `src/host/kernel.ts`) when `SKEIN_STORE_ROCKSDB` is set and
speaks `serve`'s frames to it, each instance-scoped frame tagged `h` (the
handle), through a per-instance `HostedKernel` with the `Kernel` surface (the
router's calls are unchanged). Host-level frames: `open {h, v: {domain, db}}`
(hydrate: the set opened, the pinned modules installed, the runtime built;
idempotent), `close {h}` (dehydrate, after its inbox drains; the router's idle
policy sends it), `instances`, `stop`, and the host's reads `get`/`has` (a
CID; through a set's gate if the frame names `set`, else any block),
`members {set}` and `state {h}` (the set's committed state pointer).

- **Threads.** The I/O thread reads stdin and routes: a frame with `h` into
  that instance's inbox (the instance becomes runnable), a `call` into the
  read queue, an answer (`re`) to the worker waiting on it. It never runs a
  step or a call. Workers (default the CPU count) take a runnable instance,
  run its inbox to empty (each frame as `serve` handles it: `admit` steps
  there and then), and put it down; an instance is on one worker at a time,
  so each instance stays single-threaded and its steps are what `serve`'s
  are. An idle instance holds no thread.
- **Calls beside steps.** A `call` (#40) runs on any worker over a *view* of
  the set: a read-only index at the state pointer as committed when the view
  is made (`rocksdb_store.zig` `View`), never the instance's working state —
  so a read runs while its instance steps, and sees the state before that
  step (the log appends committed so far, their entries `pending`).
  `Runtime.callOver` is the call over such a view; the scheduler is
  otherwise unchanged.
- **The kernel's requests.** A step's `wallet` or `http` request is a frame
  tagged `h`; its worker waits for the answer (no nesting: the I/O thread
  serves everything else meanwhile, and a frame for that instance waits in
  its inbox behind the step). `answer` waits (#66) are kept per instance;
  their bounds are the I/O thread's poll timeout.
- **The store.** One database per host: column families `blocks`, `members`
  (`<set>‖0x00‖cid`), `pointers` (`<set>‖0x00‖name`). A **set** is an
  instance's handle; its members are its **read gate**: `has`/`bytes` answer
  through the set, then through the reserved set `host/chain` (the one shared
  set, #133) — a block only another set holds is absent. A new membership
  adds the block's length to the set's size (#130). A commit
  is one write batch written with `sync = false` (the WAL written, not
  fsynced: an OS crash may lose the last commits, never corrupt); the WAL is
  synced and the memtables flushed at a clean stop. Bloom filters on `blocks`
  and `members`, one 64 MiB block cache, `IncreaseParallelism(cores)`,
  `max_background_jobs` ≥ 4.
- **One process per database.** RocksDB's lock lets one process open it. The
  tools (`replay`, `dump`, `fuel`, `shell`, `migrate`) open
  `rocksdb:<db dir>#<set>` themselves, so they run while the host is down;
  so do the one-shot commands that boot (`skein-host add --image`, `init`).
  The host's own reads of such a set (the router's folds, the CLI's
  `peers`, `roster`, `pack`, a client's `--instance`) go to the running
  process over its host-read socket, `<db dir>/kernel.sock` (the index reader
  is synchronous: `src/host/stores.ts` speaks the socket from a worker thread
  it waits on); with no process there they are refused, saying so.
- **Crash.** If the process dies, every instance's kernel is gone (their
  `exited`), and the next hydration starts it again and opens the instance
  (replay at hydrate, as for `serve`).
- `skein-host migrate-store <handle>` with `SKEIN_STORE_ROCKSDB` set copies a
  file into the database (`skein-kernel migrate --from <runtime.db> --into
  rocksdb:<db dir> --set <handle>`: every block, then the state pointer, in
  batches, the pointer last; a set with a state already, or a source in an
  older format, refused), host stopped; the file is renamed
  `runtime.db.migrated-<date>` (kept) and the row's `store` set to
  `rocksdb:<dir>`. LMDB (`lmdb:` specs, `SKEIN_STORE`) is no longer
  supported: refused with that message.

### The host chain (issue #156)

The header chain is the host's, held once and kept by the kernel process
(`host_chain.zig`, over skein-sdk's `chain.host`: `Chain.add` with its checks
and the heavier-branch rule, `image.loadMaps`). `skein-kernel host` writes it
into the set `host/chain` of its database (every instance reads it through
the chain exception, #133); `serve` writes it into its one instance's own
store (SQLite). Its record, under the
pointer `host/chain`:

```
{kind: "host-chain", network, maps: {headers, heights}, tip: {height, hash}}
```

Three host-level frames (no `h`; on `serve`'s stdin too), run in order on the
host process's own chain thread (an import of a whole chain takes seconds):

| op | v | answers |
|---|---|---|
| `headers` | `{raws: [bytes]}`, parents first | `{root, height, hash, added, replaced}`; nothing new: nothing written, the record as it stands; a run that does not connect: refused |
| `chain-import` | `{set, root}`: an image tree the instance `set` holds | the same; refused `NotEmpty` when the host chain has a tip, `NoChain` when the tree has no `chain/headers` |
| `chain` | — | `{root, height, hash}` or null; also on the host-read socket (`skein-host chain`) |

The network is `SKEIN_NETWORK` (default main; the router passes the host's).
Writes serialize on one mutex; reads are by CID. The router (`feeds.ts`,
`router.ts`) sends a `headers` frame per feed event (the backfill in runs of
2016) and, on a changed record, the event `{kind: "chain", root, height}` in
box `chain` to each subscribed running instance; once at each start and when
an app taking box `chain` is installed; and `chain-import` from the
instance's tree (its head `main`) when the host chain is empty, before its
first event. The chain app (shruggr/skein-chain 0.7.0) points its state's
`headers` and `heights` at the record (`State.pointAt`). `skein-kernel
replay` copies, beside a `chain` event, the record and the blocks it reaches
into the fresh store.

### How serve is put together (issue #33)

```
skein-host run (the host, src/host/router.ts) ──spawn on demand──▶ skein-kernel serve   (one per instance)
   transports · providers · signer · feeds · fuel ledger     store · log · scheduler · programs (wasmtime)
                  ▲                     │
                  └──────── frames ─────┘  length-prefixed dag-cbor on the kernel's stdin/stdout; its log lines on stderr
```

The host speaks to the kernel through `src/host/kernel.ts`: it asks `tip`,
`get`, `put`, `has`, `putblock`, `restore`, `append` (K24: the genesis
entry only, as the log's first; every other entry is admitted), `genesis`, `programs`
(the pinned program records, for a new genesis), `head`, `boxes`,
`dispatch` (#77: `{tip, rows}`, the dispatch table as it stands — the
host's libp2p node follows it), `byEnvelope`, `admit` (`{entry, request? | event?}`: the one call in that writes — a
request as received, #68, its record beside the entry (#121: the kernel's
door puts it, as it hands it back; a host may still put it first), a
feed's or a proof's event; never a `mail` entry, K2; it answers the CID
of the entry written, the admission or the refusal. #163: `entry` is the
arrival's body and its stamp, `{time, request+transport | event+box}` —
`time` the host's clock at admission; the kernel appends it, `prev` and `n`
its own tip's and `time` raised to the tip's stamp when the host's clock is
behind; a frame naming `kind`, `prev` or `n` is refused, so no admit is
ever refused as out of order and the host reads no tip. The genesis is the
host's, through `append`), `answer` (#66, below),
`call` (#40: host-side reads, below), `idle`, `start`, `running`; the kernel
asks `wallet` (a BRC-100 wire frame: the host answers from the instance's
ProtoWallet, the signer) and `http` (#126: one exchange for authfetch,
`{method, url, headers, body, timeoutMs?}` → `{status, headers, body}` |
`{error}`), and tells `emit` (#70: `{message, body, transport, address}`, a
committed message for a `local` or `libp2p` recipient, which the host's
providers carry out — or, transport `event`, an event: a broadcast for the
host's broadcaster, #65; a `deadline` or `fetch` intention for its waker or
HTTP proxy, #126; a subscription or a beacon for its libp2p node; an event
also carries `place: {s, i, thread}` beside the record, #148 (0.8.0): the
instance's step number of its update, its index in `emitted`, the thread —
the record itself is unchanged) and
`stop`. There is no `send` and no
`resolve` (#40): an instance delivers its mailbox messages itself, by its
delivery threads. The host starts the process when a message or a
read needs the instance and closes its stdin when it has been idle; the
kernel stops at EOF. A wallet call cut off because the host went away
aborts the step unrecorded (it runs again at the next hydration), unlike a
deterministic error, which is recorded.

**`serve` is re-entrant.** While a step waits for the host's answer to a
`wallet` request, `serve` keeps reading frames: `call`, `admit` and `answer`
are handled mid-step (an admit is processed when the running drain loops
again; an admit served while another admit's door waits on the host is
written first, and the waiting one extends it, #163: the tip is read right
before the append), and answers to other requests are kept until asked for. A request
appended mid-step is processed after that step. Since #67 a step never waits
on the network: sending is an `emit`, and the answer an entry.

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
code?}`, which runs nothing (`processRequest`); `answer` answers a refusal
at once (`{state: "refused", refused}`). The front door's step trusts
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
program, args: {request, transport}, launchedBy: <record>, input: <entry>,
at}` — so `requestThread(entry)` finds it again. Its steps run on
`callFuelLimit`, read `match` — the dispatch row the kernel matched for the request (#115, `putMatch`:
http by `route` and the claimed `x-bsv-auth-identity-key`, exact then longest prefix; libp2p by topic or
protocol (exact) and the peer's key, else, for a topic no row is at, the app's subscription, #119), or for http `refused` (`path` | `session` | `sender`) — (and, first,
`seen`; a genesis before #115, which carries `reads`, also `dispatch` and `reads`), and what their
stdout lists in `admit` is routed after the step (`routeAdmits`; a message
or `p2p` event once: `markUnique`, the `unique` map). A step may `await` a
thread's origin; `rested()` steps its awaiters with `resolved`.

`answer {entry, wait: ms}` → `{thread, state: "finished", answer: bytes}` |
`{thread, state: "errored", error}` when the request's thread comes to rest
for good — at once if it has; else the frame is parked, and the scheduler's
`on_answer` (called the moment the thread's last update is written, before
what its step routed runs) replies — or, `wait` ms on, `{thread?, state}` as
it stands (`waiting`, or `pending`: not processed yet). `serve`'s poll sleeps
until the earliest parked bound. The host holds a synchronous client on it
(`src/host/frontdoor.ts`).

### Calls (issue #40)

`call {program: <CID or a genesis program's name>, fn, arg: bytes, caller?,
now?}` → `{ok, result | error, fuel}` runs a program as a function over the
current state (`scheduler.zig` `call`): its normal entry, with `input()` =
`{kind: "call", fn, arg, caller?, now, self: {handle, domain, identity},
owner, programs, peers, defaults, names, reads (a genesis before #115), dispatch,
pending, state}`; the result is its stdout, a non-zero exit the error (the
last stderr line). Since #68 no request is a call: calls are host-side
reads (the front door's fn `read`, the answer of a route that reads live
state, after its request's thread; the broadcaster's questions later, #65).
No entry and no writes: `put`/`putblock` go to the call's write cache,
dropped with it, `keep`/`launch`/`await`/`advance`/
`emit`/`deadline`/`authfetch` are refused (a call sends nothing), `wallet`
is answered by the host and not recorded, random is real. Fuel is limited by
`defaults.callFuelLimit` (default 10^10) and reported. The `call` import
(preview1 `call(prog, prog_len, fn, fn_len, arg, arg_len, out, cap)`, WIT
`call: func(program, fn, arg)`) is the same from inside a program: from a
call it reads only; from a step the callee is part of the step (its host and
meter: its recorded calls, records and head moves are the step's, and replay
re-runs it), and a step reads its own pending head moves. Depth at most 8,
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
no `refused` entries). The head `grants` ({kind: "grants", roles: {<role>:
[<key>…]}}) is the kernel's: the genesis's `root`, the claim (root to the
claimant) and the admin operation `grant` write it; the gate (grants.zig)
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

## The browser build (issue #35)

The same kernel compiled to `wasm32-freestanding`, with its engine and its
store behind a small JS shim. Nothing else changes: log, scheduler, index/MST,
cbor/cid, vfs, syscalls, wasi and the programs compile as they are.

```
cd kernel-zig && mise exec -- zig build web --release  # → zig-out/web/skein-kernel.wasm (1.4 MB, stripped; without --release: a debug build)
mise exec -- zig build web-poison --release      # → zig-out/web-poison/: the test build (npm run build:kernel:test), never shipped
mise exec -- zig build -Dtarget=wasm32-freestanding   # the same (any wasm target builds only the web kernel)
node --experimental-strip-types web/kernel/serve.ts   # the proof page on :4401 (builds web/kernel/dist)
```

**The two seams.** `engine.zig` is now the interface; it picks
`engine_wasmtime.zig` natively and `engine_v8.zig` when the kernel is itself
wasm. `store.zig`'s key→bytes backend is `sqlite_store.zig` natively and
`web_store.zig` in the browser. `component_web.zig` stands in for the
component host: the browser runs **preview1 modules only** for now (a
component is refused at compile with a clear message). Two lines outside the
backends: `wasi.zig`'s memory accessors call `engine.touch` (a no-op
natively), and `runner.zig` picks the component backend by target.

**The shim** (`kernel-zig/web/`, dependency-free ES modules):

| file | what |
|---|---|
| `kernel.js` | the kernel's imports and exports as a class: `skein_engine` (V8 as the engine), `skein_store` (stores by id: `MemoryStore`), `skein_peer` (the host) |
| `store.js` | `IdbStore`: IndexedDB (`blocks`: CID → bytes, `pointers`: name → CID), loaded whole at open (the kernel reads synchronously), each committed batch written behind in its own readwrite transaction (IndexedDB runs them in order, so what is durable is a prefix of what was committed); `flushed()` before an admission is acknowledged |
| `worker.js` | the kernel in a module Worker: programs are compiled and run synchronously, and the kernel's requests (wallet) block on a SharedArrayBuffer (`Atomics.wait`) while the page answers — so the page must be cross-origin isolated (COOP/COEP) |
| `client.js` | the page's side: calls as promises, notifications, requests answered into the shared buffer |

**The ABI** (`src/web.zig`). Results are left in a result buffer
(`skein_result()`), the call returning its length; a failure returns
−(length + 1) with its message there. Values are dag-cbor.

| export | what (serve's op) |
|---|---|
| `skein_alloc(n)`, `skein_free(p, n)`, `skein_result()`, `skein_args()` | buffers; `skein_args` is 16 × i64 for a host call's arguments and result |
| `skein_open(store)` | a writer over the shim's store `store` at its state pointer: the genesis and the cursor read, started; no resume and no drain (`skein_start` and every COMMIT do those); an older-format store is refused and left as it was; refused "already open" while anything is open |
| `skein_open_view(store, cid)` | a view: read only, at the state record `cid` (the pointer is not read); reads, `check` and `call` answer at that state; an op that writes (`commit`, `start`, `drain`, `append`, `put`, `putblock`, `restore`, `skein_put_block`) is refused "a view writes nothing" |
| a failed save (WP-K2) | a save refused (the pointer moved) or failed answers `commit` with `{error: <name>, failed: {code: "ERR_NOT_APPENDED"}}` (nothing of it in the log: the same READY may be committed again on a fresh writer) or `{error: <name>, failed: {code: "ERR_APPENDED", entry}}` (the entry is appended, its step not saved: not committed again; the next writer processes it); from then on `commit`, `start`, `drain` and `append` answer the failure until `skein_close`, and nothing is emitted |
| `skein_close()` | drop what is open (the writer, the view or the chain holder) without writing; the compiled programs are kept; the module can be opened again |
| `skein_boot(src, dst, args)` | WP-K6b: an instance made from a tree of files (the install rules, `boot_rules.zig`): store `src` holds the files as git blob objects, `dst` is the new instance's store (no state pointer); `args` dag-cbor `{image: [{path, mode, blob}], apps: {<entry outside the image>: [{path, mode, blob}]}, identity, handle, domain, network?, time}`. Answers `{entry, genesis, tree, apps, own_chain}` (entry 0 appended and processed as a first start), or `{need: [<entry>]}` (install entries outside the image whose files were not given; nothing written). A refusal writes nothing; `"boot: <error>"` is a failure after writing began (the host deletes `dst`). Refused "already open" while anything is open; nothing is open after it |
| `skein_modules()` | `[{name, file, cid}]`: the pinned modules and files to install |
| `skein_put_block(cid, bytes)`, `skein_get_block(cid)` | a block, checked against its CID on put |
| `skein_admit({entry, request?})` | `admit`: the one call in that writes (a request through the door, #121; `entry` the body and its stamp, the kernel appends it, #163); admitted, not yet processed |
| `skein_start()`, `skein_drain()` | `start`: once per instance per host process, resume the threads whose first step never ended, then the step loop (`kick`); `drain`: the step loop over everything admitted |
| `skein_state()` | `{state, log, cursor}` |
| `skein_call({op, v})` | the other serve ops: `tip get put append programs head genesis boxes byEnvelope state`, and `call` (#40; the browser requires `now`) |
| `check` arrivals (WP-K4) | `{request, time, base?, service?}` \| `{event, name, time, service?, place?, blocks?}`. `service: "chain"` is set only by the host's service paths (the node's register arrival; a node event delivered to its watcher). A row naming `service` takes only arrivals flagged with it, and a flagged arrival enters only such a row: else `403 ERR_SERVICE`, nothing written. A service event names `place: {s, i, thread}` (its place in the service's event index, as the `emit` notice gave it) and may carry `blocks: [{cid, bytes}]` (each hash-checked; written at COMMIT and listed in the entry's `door.blocks`); the entry's door names `place`. A place at or below the last this instance logged under the event's name is `409 ERR_DELIVERED`, nothing written (at CHECK, at COMMIT, and by the log append itself) |
| handler-less rows (WP-K4) | a request row may omit `handler` when it names `callback` (an event row taking the chain service; `/`-separated segments, none empty) and at least one check; `answer` (a read row's path) is optional. Its CHECK runs the checks; when the chain service passed (WP-K5, below) it answers `{handoff: {chain: [{ticket}…], checks, principal?, fuel, row}}` and writes nothing; with no pass `500 ERR_CHECK` ("its checks made none"). COMMIT never takes one (invalid) |
| the chain service (WP-K5) | the kernel service `chain` (granted as `signer` is: genesis `services`, root's `grant`). In an instance with NO app `chain`, a row check `chain.beef` of a handler-less request row is a request to the host: `skein_peer.request("chain", {op: "register", body: <the request body's bytes>, callback: <the row's callback>})` → `{pass: {ticket: bytes(16)}}` (kept for the arrival exactly as given; dropped when a later check refuses) \| `{reject: {status, code?, reason}}` (that check's refusal, as given). The app that must hold `chain`: the app of the callback event row's handler. Every wiring fault is `500 ERR_CHECK`, the host not asked: no grant, a recheck, an event row, a row with a handler, a function but `beef`, a body not bytes, no service; a failed request or a malformed answer `500 ERR_CHECK` naming it. With an app `chain` installed, `chain.<fn>` is that app (the chain stage, unchanged); a handler-less row there is refused `500 ERR_CHECK` (not built in step 1) |
| the `chain` program import (WP-K5) | `skein.chain(frame, len, out, cap)`: `{op: "state"}` → `{root: <the chain state record's CID> \| null}` — the own app's head `chain/state`, else `request("chain", {op: "state"})`; in a check at CHECK, a read and a kernel `call` only (refused in a step and a recheck: "a step reads only what its instance holds"); never recorded; the program's app holds `chain` |
| `skein_call({op: "events", v})` (WP-K4) | the event index read programs make: `v` = `{name \| prefix, after?: {s, i, thread}, limit?, latest?}` → `[{name, place, cid, record}]`, oldest first; on a view or a writer. One `name` with `after` starts at `after` (cost follows what comes after it) |
| `skein_call({op: "delivered", v: {name}})` (WP-K4) | the place `{s, i, thread}` of the last service event this instance logged under event name `name`, or null; on a view or a writer. Saved with that event's entry in one save; what the host passes as `after` to the node's `events` to resume |
| `skein_replay(src, dst)` | `skein-kernel replay` between two shim stores, the same JSON report |
| `skein_host_call(instance, index, nargs, memlen)` | a program's import (the shim's import functions call it) |

Imports: `skein_engine` (`compile`, `instantiate`, `run`, `release`,
`fuel_get`/`fuel_set`, `mem_read`/`mem_write`, `error_len`/`error_take`),
`skein_store` (`get`/`take`, `has`, `put`, `begin`/`commit`/`rollback`,
`pointer_get`/`pointer_set`; WP-K2: `pointer_set(store, name, cid, expected)` records the move with the
CID the pointer must still hold — empty: it must not exist — and `commit` answers 0 written, −1 a store
error, −2 a pointer moved with nothing of the batch written), `skein_peer` (`request(op, v)` → the answer,
blocking, for `wallet`, `chain` (WP-K5: the chain service; a failure's text reaches the refusal) and `http` (#126: authfetch's bytes, the page's fetch); `notify(op, v)` for `emit` (an intention among them),
`say`, `panic`; `take`; 0.9.1: `now_ms()` → `performance.now()`, a monotonic clock read only for a step
line's duration, never into anything recorded).

**Programs on V8.** The kernel hands the shim a program's bytes; the shim
compiles and instantiates them with an import object whose every function
writes its arguments into `skein_args` and calls `skein_host_call` — the same
host callback, by import index, as wasmtime's. An abort (exit, a park, a fatal
host error) is a JS exception thrown through the program's frames; a trap
comes back as its number (16 + its class's index in `engine.zig` `Trap`; kernel.js
maps V8's message to it) and the kernel writes its class's own text. A sleeping shell re-executes on
wake, as natively: same records. The program's memory is not the kernel's:
during a host call the callback's `mem` is a mirror in the kernel's memory,
whose 4 KiB pages are fetched on first touch and written back when the call
returns (nothing else runs in the program meanwhile, and nested instances each
have their own mirror). The mirror's buffer is never cleared, so a byte of it is
read only after its page was fetched in that call; the test build
`zig build web-poison` overwrites it on every host call to prove that.

**Fuel by instrumentation** (`src/wasm_fuel.zig`). The kernel rewrites each
module before handing it to the engine (wasmtime or V8) to count its own fuel
in an exported i64 global; the rule was taken from wasmtime v49's `consume_fuel`
(read from `crates/cranelift/src/func_environ.rs` and wasmtime-environ's
`tunables.rs`): 1 per operator except `nop drop block loop unreachable return
else end`; 1 per function entry; the bulk operators 1 per unit
(memory.copy/fill/init per byte, memory.grow per page, table.* per element),
charged on success, or up front for a small constant count (≤ 128); costs
buffered and added to a local at loop/if/br/br_if/br_table/end/else and the
calls, returns and traps; the local saved to the global before every call,
return, unreachable and at the exit, reloaded after calls; checked (≥ 0 → out
of fuel) at function entries, loop headers and after a bulk operator with a
runtime or large count. A start function runs through a wrapper that costs
what wasmtime's start trampoline costs (2). The kernel's `Meter` then works
over that counter, so `fuel`, the in-step clock (#38) and exhaustion are the
same numbers on every engine. The rule is skein's own, independent of
wasmtime's version: `wasm_fuel_test.zig` holds a probe module's numbers fixed
(the fuel read at every host call, at the end, and the exhaustion point for
every limit), recorded from the run that matched wasmtime v49 exactly. Not
modelled, and absent from every pinned program: a statically out-of-bounds load/store (wasmtime makes
what follows unreachable), and a bulk count that is a constant carried in a
local across a control-flow merge (wasmtime may see a constant there; the
total on success is the same, only a failed small grow or the exhaustion
point could differ). Exceptions, GC, typed function references and memory64
are refused.

**The host in the browser** (`web/kernel/host.ts`, #16): one instance whose
identity is the connected wallet's; the page is its host. `wallet` → the
page's BRC-100 wallet over the wire (Yours via @1sat/connect; in tests a
wallet in the tab over a test key, @1sat/wallet-browser's `createWebWallet`,
as the 1sat-sdk test-app boots one); `emit` → the page's own providers (#70: `fetch`, `waker`, keys from
a page-local master), by which the instance's own programs deliver its
messages (the messagebox's delivery threads, a BRC-104 client through the
`fetch` provider) and resolve handles (the resolve program). The call in: the page's own messages (a chat, an install: the user's, on
the page wallet's BRC-104 session with its instance — `http` requests to its
front door, `frontFetch`, #126 step 4; K2: `admit` takes no mail entry), the
providers' signed answers (`local` requests), and a timer for wakes. The
page polls this identity's mailbox on the host (its handle registered by the
page: the host skein's messagebox app; `listMessages` on a BRC-104 session) and shows every message there —
what the instance sends its owner, a peer's mail to the user — and admits
none into the instance: the mailbox is the user's (#126 step 4). An intermittent host: nothing runs while the tab is closed; inbound
waits in the mailbox, wakes fire late at the next open.

**Proof** (`equiv/run.sh`; `SKEIN_EQUIV_BROWSER=0` skips the Chrome parts): the
wasm kernel against the native one is `equiv/wasm-host.ts` (the host loading it, its stores
replayed natively to the same state CID). `equiv/browser-live.ts` runs the page against a
host on a scratch port with a scripted inference peer (its handle at the host
skein, its mailbox the messagebox app): the page registers its identity's handle; the chat app
is installed and the page chats, both on the page wallet's session with its
instance; its instance asks inference through its delivery thread (the
kernel's authfetch, the page moving the bytes); the peer's answer lands in
the page identity's mailbox and the page shows it, admitting nothing into
the instance (#126 step 4: the mailbox is the user's; the agent half of
this equiv, a reply admitted from the mailbox, went with it); the store the
browser wrote then replays natively to the same state with no DIVERGED.

**Not yet:** components in the browser (the shim would need jco-style glue);
the JSPI path (not needed: re-execution on wake); a store too big to hold in
memory (IdbStore loads everything).

## Equivalence

Since #5 the Zig kernel is its own reference (the TS runtime did not
meter; it is deleted, #55). `equiv/run.sh` runs all of it (it builds first):

| check | what | expected result |
|---|---|---|
| `zig build test` | format 3's records (mail, genesis routes/reads) and, kept from format 2, genesis keys as bytes and unsigned entries, against vectors the host's TypeScript made: `test/format2.ts`); dag-cbor encodings and CIDs, canonical re-encoding, strict decoding, program-record CIDs, "anyone" signatures, JCS, the entropy stream — against fixtures src/runtime's formats make (`test/fixtures.ts`); traps in the kernel's classes (one text each, the same on every engine); the Merkle search tree; the index; **fuel** (`fuel_test.zig`): the same module burns the same fuel, in proportion to the work; a spinning module traps out of fuel at the limit every time, with `used` = the limit; nested instances share one budget (a step's fuel is their sum; a child or the parent runs out); a segment starts a full budget; **components** (`component_test.zig`, #34): one C program as a preview1 module, through the adapter and as a native `wasm32-wasip2` component gives the same stdout, stderr and tree, exit statuses as the ABIs carry them, and a component's fuel is repeatable, metered per step and runs out at the limit, and the in-step clock (#38) advances by the same fuel on every ABI ; the dispatch table's fold and match against `test/dispatch-cases.json` (libp2p rows exact, #119); the event record (`log.zig`, #119); the subscriptions' fold, delivery row and checks (`subscriptions.zig`, #119) | 45/45 tests pass |
| `equiv/git.ts` | git (the shell app's `bin/git.wasm`, #83) in the shell on this kernel, 15 verbs over one tree; a second run gives identical trees and output | all ok |
| `equiv/replays.ts` over `equiv/corpus.ts` | 15 logs: 9 agents (#83: each with the shell app and/or the chat app installed by the owner's messages first (#124) — the installs are in the logs; the kernel's objects/head/dispatch operations (#77), the run handler, the shell with writes, cwd, failures, sleeps and wakes, the script runtimes, the loop with bash and message tools, a `bash` call with no shell app, replies, resolutions, a failed delivery, a refused infer, a stranger's chat on a row the owner added, two agents, and `gen-fuel`: `fuelPerStep` 10^9, which the installs fit and a spinning shell does not) and the 6 owner's mailbox instances they delivered into (`<name>-david`), each replayed by the Zig kernel into z1, and z1's log replayed into z2. Since #40 the corpus is written by the Zig kernel as the host drives it (format 6 since #70/#67: every message out an `emit`, signed through the recorded signer; on a script clock, the owner over raw BRC-33 on BRC-104 sessions, the inference peer on its own mailbox instance, the instances delivering by their own delivery threads through the host's `fetch` provider, whose signed answers are `local` requests in the log), so each source is also reproduced exactly by its replay | 15/15 identical, sources reproduced |
| `equiv/boot.ts` (#4) | `skein-host system` → a system tree (one handler as .wasm bytes, a SOUL.md, a config default); `add --boot <dir>` and `add --packet` of a mined ordfs-form packet of it (`--proofs`); a wrong `--scope` refused; both genesis name the tree, `main` is it, programs from bin/ (no shell, #83); the apps installed on top by the owner's messages (alpha the chat app, beta the chat app and the shell app); each chatted with (the loop reads SOUL.md from main), beta run over main; the wallet's component build (#34) as `bin/wallet.wasm` answering a `list`; `pack --checkpoint` restored on a second host (same master key): `dump` identical, still answering; both booted stores replayed Zig against Zig | all ok; both reproduced exactly |
| `equiv/fetch.ts` (#15, #70) | the `fetch` component as a box's handler through the host: it emits a GET to the `fetch` provider (the host's http handler standing in for the network) and writes the answer's body on its next step; then `replays.ts` with no host | the body on stdout; the update lists the emitted message; the provider's signed answer is a `local` request in the log; a 404 comes back to the program; the store replays exactly with no host to ask |
| `wasm_fuel_test.zig` (#35) | fuel by instrumentation against wasmtime's on a probe module (bulk operators, grows that fail, branches to the function's label, call_indirect, a trap, a start function): the same reading at every host call and at the end, and the same exhaustion for every limit; every pinned program instruments to a valid module | ok |
| `equiv/browser-live.ts` (#35, #126 step 4) | an instance in Chrome, the chat app installed into it by the install client's plan sent by the page as its owner on its session with its instance (#83), chatted the same way; its inference request delivered by its own delivery thread; the answer shown from the page identity's mailbox, nothing admitted; its store replayed natively | all ok |
| `equiv/overlay.ts` (#36, #40, #79) | overlay nodes booted from system trees carrying skein-overlay's and skein-chain's modules and their #77 rows: @bsv/sdk's `TopicBroadcaster` and `LookupResolver` at the host-name origin; a submission ingested at the chain app and admitted on its first `accepted`/`proven` answer; GossipSub the same state; lookups, dupes, refusals, listings; a spend rejected at the chain app unwound by the overlay's watch; proofs as IPLD nodes; the busy gate; no Arcade (admitted at the proof); the three-host gossip (#74); all replayed | all ok; reproduced exactly |
| `equiv/emit-events.ts` (#119) | two apps (app-demo's module as `evt-a`, no libp2p row, and `evt-b`, an exact row `demo_mine`) installed on a router with libp2p; refused as emitted: a subscribe with no program, a program not the app's, no fn, a `/protocol`, an unsubscribe of nothing the app has; evt-a emits `subscribe {topic: demo_abc, program: "demo", fn: "topic"}`: the update lists it with `app: "evt-a"`, the node subscribes it, a message published from a second router is delivered by the subscription to evt-a's fn (its head `evt-a/seen` moves); evt-b's subscribe of the same topic is its own (the next message is still evt-a's); evt-a unsubscribes: the next is evt-b's; evt-b unsubscribes: the node leaves it, a second unsubscribe refused; a row wins (evt-a's subscription to demo_mine: the message is evt-b's, by its row); an event nobody wires is a record and a log line; the fold read from the log; a new router on the same host subscribes the same topics and its kernel delivers by the subscription; replayed | all ok; reproduced exactly |
| `equiv/host.ts` (#90) | a host as `skein-host run` runs it (the signer over a master secret): `skein-host init` makes the host skein from the default image, the instance manager in its address book, and the operator claims it from the operator's wallet (#127); the onboarding app (shruggr/skein-onboard at a pinned commit, or `$SKEIN_ONBOARD_DIR`) installed in it; a client's BRC-104 session POSTs `onboard.create` and is answered `{handle, identity, url}` on the same connection; the child claimed by the client's own signed claim, forwarded (its first entry after its genesis; none or another key's refused), serving at its url, its book without the manager; the client installs app-demo in it and calls it; the host skein's `onboard/instances/alice` → the manager's answer; a taken handle and a bad one refused (409), no session refused; both stores replayed | all ok; both reproduced exactly |
| `equiv/git-clone.ts` (#91) | deploy by hash: the git app (shruggr/skein-git at a pinned commit, or `$SKEIN_GIT_DIR`) installed; a local repository (app-demo, and a commit without its manifest) served by `git http-backend` under node:http, the fetch provider's network real (`fetchHttp`); the owner's `git.clone {url, hash}` → the advertisement and one shallow pack (protocol v2, `maxBytes` on both), the commit and its tree kept, no head moved, `{tree, app}` answered in the owner's mailbox; the manifest read out of the stored tree by CID; `readStoredApp` + `planInstall` rebuild the same record CID (and an install of the checkout would write it too), nothing to send by `objects`; `head` + `dispatch` + `start`, the app's tick and a call answered; a hash not held (`not-found`), a server sending another commit's pack (`mismatch`), a non-http URL and a short hash (`bad-args`), no repository (`not-git`), no manifest (`no-manifest`); the clone again carries the installed app's state; a stranger refused; replayed | all ok; reproduced exactly |
| `equiv/site.ts` (#92) | the management site (shruggr/skein-site, an app since #125: installed in the host skein with the owner's root row, its page at `/site/`) in headless Chrome, served by the host skein of a host as `skein-host run` runs it, with a wallet in the tab over a test key (`?key=`) funded through a stand-in for the 1sat services (one block's header, a broadcast that accepts — the only stand-in): create alice from the page (the onboarding app's route), nothing written into the wallet, the page opens alice's view (she serves no page: #125); the git app installed from the tree her image carries, then app-demo by hash (a local repository over `git http-backend`) — the clone's answer read from its thread, the record rebuilt in the page, the prompt approved, head + dispatch + start — and app-demo answers; the explorer renders her log (0 the genesis, 1 the claim) and dispatch table, another key's read refused; Your skeins is the host's answer (`GET /skeins?key=`, from the skeins' grants): the host skein and alice; the host skein's page lists alice; (#103) a handle registered from the page — the host's certificate kept in the wallet (`acquireCertificate`, direct), listed by `listCertificates`, "Your handles" resolving it, the Inbox prefilled with its messagebox; (#104) its profile set from the page (signed by the wallet, written to the mailbox instance), served by resolve, shown as signed by your key, found by "Find a handle"; (#99) a BRC-169 delivery listed and synced into the wallet; the stores replayed | all ok; every store reproduced exactly |
| `equiv/chain.ts` (#78) | the chain module, shruggr/skein-chain at a pinned commit (or `$SKEIN_CHAIN_DIR`), installed by the owner's messages on a host with a fake Arcade (its broadcaster and `$status` provider) and called by its owner (#79: its rows take `event`, `$self` and `$owner`; a stranger is refused): the feed's headers; `ingest` proven → answered at once; `ingest` unproven → broadcast (the Arcade gets it) → `accepted` (the status provider's RECEIVED) → `proven` (Arcade's MINED proof, its header first), each an answer to the same request, a second watcher told too; refused by Arcade → `rejected`; `status`/`proof` reads by message and as a kernel call; then the same app at boot from a system tree (the default files, `bin/chain.wasm`, its rows, the default scope `chain/`); both stores replayed | all ok; both reproduced exactly |
| `equiv/image-chain.ts` (#132, #156) | the image carries the header chain: a fake chaintracks (history by height and a tip stream) with N regtest headers before the host starts and M more on its stream; the host builds the default image's chain part from genesis and grows it per header; a skein created from the image holds `chain/headers` and `chain/tip`; the empty host chain imports them at her first start (`chain-import`; `skein-host chain` shows the image's tip); the chain app (shruggr/skein-chain 0.7.0) installed by the owner: the install's `chain` event gives her chain state every header from genesis, no header fed, its maps the host chain's; the next header moves it on; `skein-host add --image default` from the same image; replayed; on SQLite and on RocksDB | all ok; reproduced exactly |
| `equiv/hostchain.ts` (#156, #133) | two instances on one RocksDB host take three header runs: their `chain/state` `headers`/`heights` roots are the host chain record's, the tip read off them the host's; a proof on A verifies; a heavier branch replacing two headers reverts it (unproven, broadcast again) and leaves B on the new record; the gate (a host chain block through every set, A's record not through B's); every store replayed after the process stopped; timings: one block's `headers` frame and its event stepped on 8 instances, `chain-import` of an image of `HOSTCHAIN_IMPORT` headers (default 20 160) | all ok; reproduced exactly |
| `store_iface_test.zig`, `src/host/store-iface.test.ts` | the storage interface, the only comparison of stores: the same script (put, get, has, a batch rolled back and one committed, pointers, a reopen) on SQLite and a RocksDB set (native), and on the shim's MemoryStore and the wasm host's SqliteSetStore: the same answers, the same bytes; every scenario runs once, on one backend (`equiv/run.sh`) | ok |
| `equiv/pool.ts` (#158) | 8 instances × 500 entries submitted interleaved: each final state CID equals a serial run's; the same with `SKEIN_WORKERS=1`; a `call` on an instance whose step waits on a `wallet` request answered late comes back before the step ends, with the state as committed (the entry pending); a block only bob put is absent for alice (her kernel, her call, the host's reader), a block in `host/chain` readable by both; each set replayed after the process stopped, the same state CID; timings (1 vs N workers, commit cost on RocksDB and SQLite) | all ok; timings printed |
| `equiv/serve.ts` | `serve` as the host drives it, the owner (raw BRC-33, and a signed `/account/register`) and the inference peer on BRC-104 sessions with the instances' front doors and their hosted mailboxes (the inboxes' host, equiv/inboxes.ts): genesis, the shell app and the chat app installed (#83), a run, a chat through the inference peer, an idle stop mid-sleep and the waker's hydration that finishes it, a host restart mid-sleep, mail surviving it; (#38) 50 ms busy-waits on the in-step clock (qjs, python) ending on their own under a 10^9 fuel limit; a second instance with `SKEIN_FUEL_PER_STEP=10^9` where `while :; do :; done` runs out (run-handler replies `fuel exhausted`; `skein-kernel fuel` shows the shell's step at exactly the limit); then both stores replayed Zig against Zig | all ok; both stores reproduced exactly by their replays |

A replay comparison (`equiv/replays.ts`) requires z1 and z2 to be the
same in: the replay reports (the runtime's log lines, the log tip, the final state record — which covers every index
node); everything `skein-kernel dump` derives (entries, chains and tips,
every update with its fuel, threads, resting threads in resume order,
sleepers, awaits, edges, heads, the cursor, fuel per thread and in total,
every record's CID); `skein-kernel fuel`'s output; and every explorer page
rendered over the two files (through `src/runtime/index-store.ts`). It also
requires every update that ends a step to carry fuel (only `running` ones
lack it), every `fuel exhausted` update to be `errored`/`cant-do` with fuel
= the genesis's limit (and at least one in a `*fuel*` store), no `DIVERGED`
or `cannot run` line, and — for a source the Zig kernel wrote itself (every
store now: the corpus and `serve.ts`) — the source's dump to equal z1's: the
running kernel and the replay agree exactly. Sources are copied
(with their `-wal`) before anything opens them.

Dropped with #5: the comparisons with the TS runtime's replay (row-by-row
tables, TS-built state CIDs, "vs the source" tips) and the replays of copies
of the stores under `~/.skein` (they predate fuel; the live instances
re-genesis when they move to this build).

## The machine and the native host (the settled split, 2026-10-31)

The **machine** is the step machine for ONE instance — the log, the door,
dispatch, the scheduler, program execution, the signer import, content
addressing: everything below but the native host's files. It builds two
ways from the same source:

- **`zig build web --release`** → `zig-out/web/skein-kernel.wasm` (`web.zig` the
  exported ABI, `engine_v8.zig` the engine through the host's wasm runtime,
  `web_store.zig` the host's store by id): **the node host loads it**, one
  per active instance on a worker thread, its storage the host's own (one
  SQLite database for the host, `src/host/store-sqlite.ts`; the host chain
  held by one more machine over the `host/chain` set,
  `skein_open_chain`) — what the npm package ships (`src/host/wasm-kernel.ts`);
  the browser host loads the same file.
- **`zig build`** → `zig-out/bin/skein-kernel`: the **native host**, the
  hosted version, a peer of the node host kept here beside the machine:
  `serve.zig` + `ipc.zig` (one instance per process over pipes), `host.zig`
  + `rocksdb_store.zig` (#158: one process, a worker pool over a RocksDB
  database), the store backends `sqlite_store.zig`, `any_store.zig`,
  `migrate.zig`, the engine
  `engine_wasmtime.zig`, and the tools (`replay.zig`, `dump.zig`,
  `fuel.zig`, `cmd_shell.zig`, `main.zig`). The node host still runs it for
  a store spec that is a file or a RocksDB set (the rack's
  hosted shape); `skein-kernel replay` is the native reference a wasm
  host's store is checked against.

## Layout

| file | what (the TypeScript it was ported from; the machine's parts were deleted in #55) |
|---|---|
| `cbor.zig`, `cid.zig` | dag-cbor as @ipld/dag-cbor + cborg do it; CIDs (`cid.ts`) |
| `json.zig` | JSON.stringify quoting, Number::toString, RFC 8785 (`envelope.ts jcs`) |
| `secp.zig` | BRC-42 "anyone" keys, ECDSA verify as @bsv/sdk (`identity.ts`) |
| `store.zig`, `sqlite.zig`, `sqlite_store.zig` | the store interface; the SQLite file as blocks + the state pointer, and the import of the old format (`store.ts`, `sqlite.ts`; `index-store.ts` reads this format) |
| `any_store.zig`, `migrate.zig` | either backend for serve and the tools (a SQLite file or a RocksDB set; an `lmdb:` spec refused); `skein-kernel migrate` (a file into a RocksDB set) |
| `host_chain.zig` | the host chain's tracker (#156): the SDK's `chain.host` over a kernel backend (`get`, `put`, `putBlock`), the frames `headers`, `chain-import`, `chain` |
| `rocksdb_store.zig`, `host.zig` | the one-process kernel (#158): the RocksDB backend (a set of one database, its gate, a call's committed `View`); `skein-kernel host` (the I/O thread, the worker pool and run queue, the host-read socket) |
| `index.zig`, `mst.zig`, `dump.zig` | the index as maps in the store and the state record (#30); the Merkle search tree; `skein-kernel dump` |
| `log.zig`, `heads.zig`, `dispatch.zig`, `programs.zig`, `syscalls.zig` | `log.ts`, `records.ts`, `heads.ts`, the dispatch table (#77; `src/runtime/dispatch.ts` reads it), `programs.ts`, `syscalls.ts` |
| `engine.zig`, `engine_wasmtime.zig` | the engine interface; wasmtime behind compile/run/one host callback; traps in classes every engine can report (`Trap`); the fuel meter (#5) |
| `engine_v8.zig`, `web_store.zig`, `component_web.zig`, `web.zig`, `wasm_fuel.zig`, `web/` | the browser build (#35): V8 through the shim, the shim's stores, preview1 only, the exported ABI, fuel by instrumentation, the JS shim |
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
| `signer.zig` | the kernel's own BRC-100 frames (#70, #126): `createSignature` (an emitted message), `createHmac` and `verifySignature` (the door's BRC-104 checks), the answer |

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
- **The drain's own crash lines** (`runtime: <stack>`) are not stack traces.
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

## Script runtimes (issue #25)

The shell's `qjs`/`node` and `python`/`python3` run here as in `shell.ts`.
The shell program record names them (#83: the shell app's install writes it
from its manifest, docs/APPS.md §6b): `modules` maps every command to a raw
module CID (`node` and `qjs` one module, `python3` and `python` another),
and `support.python`/`support.python3` name the stdlib (`python314.zip`, a
raw block of the app's tree) and the env defaults; `shell.zig loadModules`
reads both from the record, cached by its CID. `shell.zig` dispatches a `#!` script to its interpreter when
that is an extra program, adds a program's env defaults (`PYTHONHOME`,
`PYTHONDONTWRITEBYTECODE`) unless the caller set them, and mounts its support
files read-only for that process only (`wasi.zig` `Services.mounts`, a
preopen at fd 4 over in-memory nodes outside the tree; a write open there is
EROFS). Outside a thread, a sleep moves the run's clock to its deadline
(`shell.Fixed.sleep`), as `runShell` does without `clock`/`sleep`.

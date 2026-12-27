# Changes

## Unreleased: skein next (branch rt-b)

A new design in place of the released line; it does not read the released stores. See the README's
"State of things" and docs/MODEL.md.

- An instance's state is facts; it changes only by steps, and the step count is its clock.
- The kernel is a wasm module with one call per arrival; it writes nothing, and the host writes each
  step held to every read its call made.
- Apps are plain wasm32-wasi modules over 21 `skein` imports, written with skein-sdk's step model:
  classes, checks, reads and calls.
- A request's handler runs as its thread's next step; a check's pass holds at the admitting step only.
- One table of functions: a program's spec lists its classes and its functions (`.functions`:
  checks, doors, reads and called functions together, each told by its own signature); a function is
  found by its name however it is called (a row's check, door or read, or another app's call) and may
  write only as its caller may (the kernel refuses a write in a check, a door, a read and their calls).
  `.checks`, `.doors`, `.reads`, `.calls` are gone.
- A check answers pass or the request itself: `{response: {status, type?, headers?, body}}`, given to
  the client as it is, nothing committed (`{refuse}` is gone). The SDK's `.refuse` renders the
  standard error `{"status":"error","code","description"}`, the kernel's own refusals' shape.
- Key work is a signing thread through the signer app; the chain is part of the host interface.
- Subscriptions between instances deliver the fact itself; no instance reads another. The kernel
  passes a delivered fact in as a request to the subscriber's request row and it meets that row's
  door: a signed request record addressed to this instance proves its sender and is admitted once;
  anything else has no sender and gets in only at a row whose role is `anyone`. The SDK's `Firing`
  carries `sender`.
- The boundary translates a BEEF. A `kernel.beef` row's later checks and its handler get the BEEF's
  exact bytes, rebuilt from the pieces the instance keeps; its `passed` entry is the chain's pass
  (`sk.Passed.of`). A status taken is kept as links (the transaction, the chain's status record and
  what it links, each once by the chain area's CIDs), never as the answer; the follow fact's `last`
  links the chain's status record.
- Request types by hash. A request row may name a type (`type`: the CID text of a wasm type module the
  instance holds; an app carries its types in its manifest's `types`). The kernel maps the body with
  it before the checks, checks that the stored form gives the body back, stores the stored form as
  the request's body and names the type in the door; the checks, the handler and an app reading the
  step are handed the type's object and its `ids`. `stateTyped` states a typed fact the same way. A
  type's refusal is answered as given. The SDK has the `types` module and the BRC-33 type.
- Store format 40. A home made at an earlier format is not read; it is made again.
- A thread names its program. An opening holds the program's hash as it was when the thread opened
  (`program`, as before) and its name (`programName`, `<app>.<program>`), and each step runs the
  program the app's record lists under that name now: a thread at rest across an update of its app
  goes on in the new version. A version without the thread's program, class or method, or with a
  field it cannot read, fails the step.
- `skein update -new IMAGE [-old IMAGE] -out DIR` writes the requests that update a running instance to
  an image (blocks, heads, rows, grants; with `-old`, removals) and prints the command that sends
  each: root's wallet signs them.
- The chain facts. The chain service has submit, the one and only call: a passing submit of a BEEF
  states `<app>/tx/<txid>` = the transaction's `bitcoin-tx` block for every raw transaction of the
  BEEF, from a check (by the admitting step) and from a step (by the step itself) alike, in the same
  write as the chain's part, only when it changes. The chain app owns `chain/tx/<txid>`,
  `chain/proof/<txid>` (the BUMP), `chain/root/<root>`, `chain/height/<n>` and
  `chain/spend/<txid>.<vout>`; its call function `chain.follow` is gone (a step calls `chain.beef`,
  the same function a row's check names). The host hands a header to `/chain/header/<n>` (in place
  of `/chain/stale/`). The BUMP type hands its root's ID, the header type stores the header as a
  `bitcoin-block` block and hands its root's ID, the BEEF type hands each BUMP's root after the
  transactions. A fact read hands its content by format: a transaction's or a header's bytes, a
  dag-cbor value, null for a zero hash or a block not held. Gone: `event` rows, `facts` with a
  `source` (the chain area is read by no instance), the chain-area subscription (`sk.subscribe` to
  the chain, the host's ping).
- A step's request. A step, or an in-VM call it makes, may make a request to a route of
  its own instance (the import `request`, the SDK's `s.request` with `sk.Outgoing`): the request as
  stored, every link in it an ID handed to the step. It is its own thread, opened as a launch is (a
  request opening with the step as its `cause`); that thread's first step, `kernel.commit`, admits it
  as a request from outside, with no door and no sender (a typed row reads the body back with its
  type), and the handler runs next. An answer that turns it away is the thread's done end. The step
  waits on the thread and gets its outcome. The SDK adds `sk.threadQueryAfter` for the walk and
  `chain.record.subjectEnvelope` for a BEEF handed on about one of its transactions.
- The doors (format 38). A row names its door (`door`): `kernel.brc104` (the kernel reads a wallet's
  x-bsv-auth-* headers, its session and signature; the stored request keeps the signed headers only),
  `kernel.full`, the default (the request whole; an optional signature part `{sender, protocol,
  keyID, counterparty, signature}` over the payload's dag-cbor, counterparty `anyone` or this
  instance's key; it replaces the `signed` scheme's `{scheme, sender, recipient?, nonce}`), or an
  app's `<app>.<fn>` (a door function of its program, run as a check is; the SDK's
  `sk.doors.noHeaders` for requests the host produces). The host only routes: it hands every request
  whole and no longer gathers or refuses auth headers (`ERR_SIGNED` and the auth module's `request`
  op are gone); it renders a signed answer when the kernel's answer carries one. The fixed header
  strip and `door.received` are gone; an unsigned request's identity is the hash of the record its
  door stored. The kernel rows, the host app's rows and the onboard, messagebox and accounts user rows
  name `kernel.brc104`.
- The step is the contract between the kernel and the host (format 34). The settled step holds its
  time (`at`), its `fuel` and its own `arrival` — a link to the block it arrived as (the request
  record, a delivery's package, the chain's status record, the image record), `{due: null}`, or the
  ending steps of the threads a woken step waited for — beside `thread`, `facts`, `ended`, `client`,
  `tick` and `parent`; `at` and `fuel` left the kernel's own part. Reading `kernel/step` or
  `kernel/thread/<T>` hands an app the whole step (its arrival as its handler was handed it, its
  client's answer), never the kernel's own part; the SDK reads it with `sk.stepRecordOf` and walks
  from a fact to its cause with `sk.stepQuery` and `sk.threadQuery`. `kernel/unique/<hex>` and
  `kernel/claim` state `{}`: no fact's content is the kernel's own part. A delivery's stored package
  is `{source, name, version, cid}`: it links the fact's record (a block of its own) instead of
  keeping it inline as well; its checks and handler are still handed `{…, record}`.
- BRC-104 sessions are the instance's facts. The handshake is the image's row `POST
  /.well-known/auth` → `kernel.session` (one step; its nonce the SHA-384 of the stored request record;
  it states `kernel/session/<hex>` `{nonce, peer, peer_nonce}`); the door admits a brc104 request only
  on such a fact (`401 ERR_SESSION`). The host keeps no sessions: its session table, the front's
  handshake intercept, its session gate and signing writer, and the flags `-max-sessions`,
  `-max-sessions-per-instance` and `-session-idle` are gone. Every refusal and a read's answer are
  plain; only a handled thread's answer is signed, by its ending step. The host instance's
  `/host/instances` and `/host/roots/` are request rows (a signed client gets a signed answer).
- No 202: a request that starts a thread is answered when its thread ends. `-request-timeout` covers
  the request up to the commit; `-answer-wait` alone governs the wait after it, 0 (no limit) by
  default; a set wait run out is `504 ERR_TIMEOUT`, the host stopping `503 ERR_STOPPING`, both plain.
  The overlay importer no longer resends on 202.
- The kernel's own part holds no leftovers (format 35): no step's part holds `request` (the admitting
  step's arrival links the stored request), and only a thread's admitting step's holds `door`. A
  thread's later steps read both from its first step (`kernel/thread/<T>` at place 0). Two admitting
  steps by one door that end alike now share one kernel part.
- A program asks for what it runs in: the import `context` answers, in a step, `{thread, class,
  method, arrival, fields?, self}` (the thread's ID, the routing, the input and fields as handed, the
  instance's handle and identity); in a call made from a step `{thread, self}`; in a check or a read
  `{self}`. No time: the clock gives it.
- A method is handed its routing, its input and its fields only. A step's input is `{kind: "step",
  class, method, fields?, arrival: {<kind>}}`: the arrival holds no `at` and the input no `self`. A
  call's input holds no `now` and no `self`. The SDK's `sk.Arrival` has no `at` and the contexts no
  `self`; every context has `context()` and `now()` (the clock, in ms).
- The request record's headers hold `host`, the name the client asked for, as sent (no signature covers it):
  a read or a door that keeps every header is handed it.
- One native Go host, `skein` (`gohost/`), with a host instance that makes, stops, starts and removes
  instances. The broadcaster's rejection of a transaction, signed once with its own key, goes straight
  to every instance holding the transaction; each is born granting `chain.status` to that key.
- Docs rewritten: MODEL.md, APPS.md, HOST.md (new), CHAIN.md, the README and the image READMEs.

## 0.9.1

Logging only: no record, update, event, program or pin changes (the kernel's wasm and native
builds change for the step line; every module CID, the default image and the genesis are 0.9.0's).

- **A step's line carries its wall-clock time and its fuel.** The kernel's line for a step that
  ended (finished, waiting, errored) and for one that failed (`step failed|DIVERGED|cannot run`)
  gains ` · 12.3 ms · fuel 1234567`, before any program stderr text (so always on the line's first
  line). The time spans the whole step (module load, the run, its in-VM calls, waits on the
  signer, the update's append), read from a new optional peer `Peers.now_ns` (a monotonic clock):
  native `host`/`serve` `Io.Clock.awake`, the wasm kernel a new import `skein_peer.now_ms()`
  (`performance.now()` in web/kernel.js; the new wasm needs the new kernel.js, both shipped
  here). The clock reaches only the line: never an update, a record, an event, the in-step clock
  or anything a replay reads. A replay has no clock: its lines carry the fuel alone
  (equiv/replays.ts checks it), and a store the clocked wasm kernel wrote replays byte-exact.
- **Every line `skein-host run` writes starts with an ISO UTC stamp**
  (`2026-11-11T10:22:33.123Z [router] …`), put on at the process writer (src/host/cli.ts,
  bin/skein-host.js) by `stampLines` (src/host/stamp.ts, exported for Open Exchange); each line of
  a multi-line chunk is stamped. The other commands' output is unstamped.
- **The broadcast line carries the post's round trip and the queue wait**
  (arc.ts): `broadcast <txid8> → Arcade: HTTP 202 RECEIVED · 340 ms · queued 12 ms` — the
  `queued` part when the row waited (from its first queueing, so a retry's is the whole wait). In
  memory only.


The host only (src/host); the kernel, the programs and the pins are 0.8.1's. David's settled rules
8-10 of the one-step swap (2026-11-11).

- **An instance hears of a transaction it broadcast only when it is rejected or mined.** The
  broadcaster (arc.ts) sends into the instances holding a transaction a proof (MINED / IMMUTABLE
  with its merkle path, a reorg's re-proof: the proof event, as before) and a REJECTED for an
  invalid transaction (Arcade's 400 with an invalid-class ARC code, a REJECTED it gives, a stream
  or webhook REJECTED that is not of our payload or 476: the status message, as before). Every
  other status — Arcade's 2xx answer to a post (RECEIVED, a duplicate's current status), the
  stream's and webhooks' RECEIVED, SENT_TO_NETWORK, ACCEPTED_BY_NETWORK, SEEN_ON_NETWORK,
  SEEN_MULTIPLE_NODES, MINED / IMMUTABLE with no path — is the host's: logged, recorded in
  host.db `status_seen`, sent to no instance (and no instance is read or hydrated for it).
  `DOUBLE_SPEND_ATTEMPTED` (the broadcaster never produces it; a double spend arrives as a
  REJECTED) is no longer named: it is one of the host's. The queue, its retries and its one-day
  give-up are unchanged.
- **The requester is answered off this host's broadcast.** `Broadcaster.taken(txid, signal?)`
  resolves when this host's broadcast of the transaction is taken by Arcade (its 2xx, or any
  status of it but a rejection; one already in `status_seen` at once) or refused as invalid
  (`{taken: false, reason}`); held in memory by txid, gone on a restart, ended otherwise only by
  `signal`. `Router.p2pInbound` holds a stream frame's answer that carries a signed transaction
  (dag-cbor `{…, tx, …}`: `signedTxOf`) on it (`heldAnswer`): taken, the answer is written as the
  instance gave it; refused, it is `{ok: false, reason: "rejected", detail: <Arcade's reason>}`.
  An answer with no transaction (a refusal: nothing broadcast) is written at once.
  `Router.broadcastTaken` is the same hold for an application host (open-exchange's swap relay).
  A host with no Arcade never releases such a hold (David to review).

## 0.8.1

The host and the log are 0.8.0's; the kernel's door verifier (skein-sdk v0.21.3) and the stock mail
program change (a new module CID in the kernel's pins and the default image: fresh homes pick it up).

- **A message is no longer lost when the kernel dies mid-entry.** The mail program
  (programs/mail, `/sendMessage`) took "the message's record is in the store" for "already
  admitted" and admitted nothing. A record's block is kept the moment it is put, also by an
  attempt whose entry was never committed: a kill after the sender's 200 and before the entry
  committed left the block, the entry ran again at restart, and the message was never routed
  (silently; the sender had its success). The program always answers the entry to admit now; the
  kernel admits a message once, by its `unique` map, committed with the entry that admits it. The
  same message delivered again (the same record: an instance's emit, delivered again after its
  restart) is two request entries, as before, and one admission: the kernel refuses the second
  ("already admitted; nothing runs"), its handler runs once, both answers carry the same id
  (event-order.ts: the kill case through the front door, and the double delivery; replayed
  exactly).

- **A held transaction is not script-checked again at the door.** The kernel pins skein-sdk
  v0.21.3: `kernel.beef`'s verifier treats a transaction the instance holds (chain/state `txs`, not
  rejected: `Headers.held`) that a BEEF carries raw as its txid-only entry; its scripts are not run
  again. Not held, it is checked as before.
- **The kernel builds from a clean clone.** It pins skein-sdk v0.21.2
  (placeholder modules in the first configure pass), so kernel-zig/build.zig
  needs no guard for the SDK's `chain` module; checked from a fresh clone with
  empty Zig caches. scripts/wasmtime-c-api.sh fetches the wasmtime C API where
  build.zig looks (per host arch); the workflow installs librocksdb-dev and
  builds the wasm kernel.
- **The suite, to one rule: a backend is checked by the interface it
  implements.** One storage-interface test per interface
  (src/store_iface_test.zig: SQLite, RocksDB; src/host/store-iface.test.ts:
  the shim's MemoryStore, the wasm host's SqliteSetStore); every scenario runs
  once (SQLite serve; pool, hostchain and teranode on the one-process RocksDB
  host, where those features are); one comparison per pair of real double
  implementations (index-store.ts `derive` vs index.zig, every map, in
  event-order.ts; the wasm kernel vs native in wasm-host.ts; instrumented vs
  wasmtime fuel; the dag-cbor / dispatch fixtures); a check about one
  backend's own code stays per backend (format_test.zig: the old-format
  refusal on SQLite and on RocksDB). replays.ts no longer replays into
  RocksDB or migrates.

## 0.8.0

**Existing instances do not replay on this kernel, and their stores do not
open (index format 11). Fresh instances only.** Event ids change shape;
stored cursors from before are void.

- **Events are placed by the instance's step number.** Every thread update
  the scheduler appends — a step's, an errored step's, each shell update —
  carries `ord`, the instance's next step number (the state record's `steps`
  is the greatest so far). An event's place is `{s, i, thread}`: `s` the
  `ord` of the update that lists it, `i` its index in that update's
  `emitted`, `thread` the thread's origin, which orders nothing (it finds the
  update). Facts are ordered by `s`, then `i` — the order the steps ran in,
  whichever thread and whichever entry drove them. Before, they were ordered
  by the entry's `n` and the thread's own step count (`seq`): within one
  entry a fresh thread's later fact sorted before an older thread's earlier
  one, and `latest` returned the earlier. `latest`, `after`, `limit`, the
  result order and prefix reads all follow `s`; a step run at a restart
  takes the next number, so it sorts where it committed. The ids the host
  serves (`GET /events/…`, the SSE `id`, Last-Event-ID) are `<s>.<i>.<thread>`
  (was `<n>.<seq>.<i>.<thread>`; a four-part id is now a 400). The `events`
  import's `after` and every row's `place` are `{s, i, thread}`; a
  subscription's delivery and a woken thread's `event` carry the same place.
  Threads resting on a name wake in the order they began resting (the `s`
  that began it; `restsOn` entries are `{name, s}`), and `start` resumes
  resting threads in the order of their tips' `s`. The subscriptions,
  beacons and liveness folds (the kernel's and the host's) read the emits in
  `s` order. Index format 11.
- **A step sees its own events.** The `events` import includes the facts the
  step has emitted so far — its in-VM callees' too — at the places its update
  will give them (`s` is known before the step runs): the answer is exactly
  what the index gives once the step is committed. A kernel call still reads
  the committed index; an errored step leaves nothing. A step's duplicate-emit
  check is O(1).
- **A log line of any length.** The RocksDB host aborted on a log line of
  8 KiB or more (a step with ~1,000 emits): host.zig `sayRaw` narrowed its
  length to 13 bits. It now writes any line whole, and a step's log line is a
  bounded summary (each list's first 8 and its count; stderr's first 2 KiB).
- **Long fact names.** skein-sdk 0.21.1: a prefix scan of 256 bytes or more
  went out of bounds (`Forest.prefixed`), so a fact name that long aborted any
  host at delivery. The kernel pins skein-sdk v0.21.1 (was v0.12.0).

## 0.7.1

Host only: the kernel and the log are 0.7.0's.

- **The broadcaster posts Extended Format or nothing.** The raw-transaction
  fallbacks are gone (src/host/arc.ts). A broadcast event with no BEEF, a
  BEEF of another transaction, one whose subject lacks an input's source, or
  one that proves its subject (it is mined: a chain-app defect, which
  broadcasts only an unlinked transaction) is a host error, named with the
  txid on the instance's log. Nothing is queued and the instance is told
  nothing.
- **Arcade's answers by one table** (`ARC_CODES`, David to review). An
  invalid transaction (ARC 461-466, 471-474, and 467 on the stream) is
  REJECTED. Our payload or request at fault (a 400 with no ARC code, 460,
  467 at intake, 468, 469, 475, 401, 403, 404, any other 4xx) is not a
  rejection: an error on the instance's log, the row off the queue, no
  status. 476 (not final) keeps the row, tried again. 408, 425, 429, a 5xx
  or no answer are tried again as before. A REJECTED on the stream or a
  webhook with one of our codes or 476 is logged and not routed.
- The equivs pin skein-chain v0.11.0 (`chain.ts` on its status words), with
  `chain-proof-events.ts`, `chain-bundle.ts` and the test caller
  programs/test/ingester.

## 0.7.0

**Existing instances do not replay on this kernel. Fresh instances only.**
A log written by an earlier kernel diverges at its first signer call by a
program (the raw signer is now a granted kernel service) and wherever it
used the genesis wallet program (gone).

- **Call permissions.** A program may make a named in-VM call,
  `callAs(prog, fn, name, arg)`. The kernel checks that the calling app is
  approved to call the callee's app under that exact name (the grants head's
  `calls`, granted by root or written at birth), and hands the callee the
  name as `as` in its input. A call with no name is unchanged.
  docs/VM.md "Call permissions".
- **Granted kernel services.** The raw signer import (`wallet`) answers
  only a program whose app holds the service `signer`. The stock genesis
  grants it to the front door (`genesis:frontdoor`). An app asks for it in its
  manifest (`services: ["signer"]`); root approves it at install.
- **The genesis wallet program is gone.** No `programs.wallet` in any
  genesis, no pinned wallet module, no `wallet/` genesis scope. The name
  `wallet` is free: a wallet is an app (shruggr/skein-wallet).
- **Billing is out of the kernel** (#130: the host row, tick, meter, pay
  step, asleep gate) and **`kernel.pay` is gone** (#149), with their host
  halves (`skein-host billing`, `reclaim`, `skein host`). Per-step fuel stays.
- **An event's place identifies one event.** A step's facts are handed over,
  delivered to subscriptions and wake resting threads at their place in the
  step's own update (`n.seq.i.thread`), not in the thread's tip at the
  moment: delivering a fact the step's own thread rests on steps it again,
  and its later facts went out with no place (lost to live streams, their
  subscriptions and resting threads not stepped) or another update's place
  (de-duplicated away by the host). A log where that happened replays
  differently on this kernel.
- **`skein-dev install` is gone** (it installed the pinned wallet module; the
  kernel installs its own pinned modules).
- docs/WALLET.md is gone; its proofs and settlement sections are
  docs/CHAIN.md.

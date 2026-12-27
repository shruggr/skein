# The skein model

This is the model every other document builds on. It says what an instance is, how it changes, and
what each part guarantees. The kernel's records, fact names and store keys are in
[`kernel-zig/README.md`](../kernel-zig/README.md); this file links there rather than repeat them.

## The instance

An **instance** is one skein: a named machine with its own state. A host can run many instances; each
has a **handle** (its name on the host, such as `demo`) and an **identity key** (a public key that is
the instance's own).

An instance's whole state is **facts**. A fact is a name and an ordered run of statements under it.
Each statement points at a content (a dag-cbor value, stored once under its own hash). The latest
statement under a name is what the fact says now; the earlier ones stay.

An instance changes only by **steps**. A step is one act: something arrived, some code ran, and the
step stated facts. Steps are counted. The count is the instance's clock, the **tick**: the first step is
tick 1, the next tick 2, and so on. Nothing takes a tick without being a step.

A statement's **version** is the tick of the step that made it and its place in that step:
`{tick, i}`. Place 0 is the step's own record; places 1, 2, … are the facts it stated, in order.
Versions order every statement of the instance.

Every step is itself a fact: its record is stated under `kernel/step` and under `kernel/thread/<its
thread>`. So the instance's history is readable by name like everything else.

**The step is the contract between the kernel and the host.** Its record holds what the host handed
in, what it counted and what it settled:

- `at`: the time of the call that made the step (ms);
- `arrival`: the step's own arrival — a link to the block it arrived as (the request record, a
  delivery's package, the image record), the due call's "continue now", or
  the ending steps of the threads it waited for;
- `fuel`: the fuel its code used, counted by the method the instance states (`kernel/fuel`);
- `thread`, the `facts` it stated, whether it `ended` its thread, the answer it gave a request's
  `client`, and the `tick` and `parent` the store gave it.

Beside them the record links the **kernel's own part**, a block of the kernel's shaping (the method it
ran, the thread's variables, on a thread's admitting step the door's verdicts, the types of the typed
facts it stated, its end): the kernel's business, never handed to an app. A thread's later steps read the door and the request from its first
step.

Like a BEEF, a step is a tree of blocks: nothing is stored twice, and reading the fact hands the whole
of it in one answer. An app reading `kernel/step` or `kernel/thread/<T>` gets each step's record with
its arrival as its handler was handed it (a request: method, path, headers, body and its proven
sender) and its client's answer. So a fact leads to its cause: the fact's version gives its step, the
step its thread, and the thread's first step the request that started it.
<!-- kernel-zig/README.md:38-60; scheduler.zig putStep, factView; gohost/store/step.go -->

## Threads, classes and steps

A **thread** is an object the kernel holds: its **fields** (the thread's variables) and the
**methods** of its **class**. Every step is a step of exactly one thread.

A step runs one method of the thread's class over two inputs: the thread's fields as they stand, and
the **one thing that arrived**. The method returns:

- the fields as they now stand,
- the facts it stated (and threads it launched, files it wrote), and
- exactly one end:
  - **done** with a value: the thread is over and the value is its result; or
  - **wait** for named threads, then run a named method: the thread rests until every thread it named
    has ended, then that method runs once, handed their outcomes in the order named.

A method is handed its routing (the class and the method), its input (the one thing that arrived) and
the thread's fields, nothing else. What else it runs in, it asks the kernel for (`context()`: the
thread's ID and the instance's handle and identity; in a check or a read, the instance only), and the
time it reads from the clock.

This is the promise model: a step is a pure function of its inputs, and it either resolves or says
what to continue with. A method that fails (returns an error, traps, runs out of fuel) **lands
nothing**: no facts, no change to the fields. The step is recorded as failed, the thread is over, and
the threads waiting on it see it as failed.

Everything a thread waits for is a thread: a thread the app launched, a signing thread (key work), a
transaction's submit. A thread at rest is only data: the name of its program (`<app>.<program>`), its
fields, the method that continues, and what it waits for. Each step runs the program the app's record
lists under that name at that step, so an app that is updated continues the threads its old version
left, and takes their fields ([APPS.md](APPS.md), section 7). Which code a step ran is the app's
record as it stood at that step.

The first method of every class is `start`. A request's thread starts on the request; a launched
thread starts on the value it was launched with; a thread started by a fact starts on that fact.

## Arrivals and the one kernel call

The host drives an instance by calling the kernel's one entry point, `skein_enter`, once for each
thing that arrives. One call is one **arrival** and builds **at most one step**. The arrivals are:

- **a request**: an HTTP request (or a request record handed in by a host service);
- **a due thread**: a thread that has something to do next (its handler step, a launched thread's
  first step, a step's request to be admitted, a waiter whose threads have ended);
- **an answer**: a delivered fact of another instance the instance subscribed to (the chain's news
  arrives as requests to the chain app's rows, CHAIN.md);
- **an image**: the files an instance is made from (its first step).

The call returns one of two things:

- a **commit**: the one step the call built, for the host to write; or
- a **response** `{status, headers, body}` with nothing to write: a read row's answer, a check's own
  answer, or a refusal.

The kernel keeps nothing between calls. During a call it asks the host questions that change nothing:
read a fact, ask the wallet, ask the chain, run an app's code.
<!-- kernel-app-agreed section 2; kernel-zig/src/scheduler.zig enter -->

## The commit

While a call runs, the host notes every fact version the call read. When the host writes the call's
step, the write lands **only if nothing the call read has changed**. If something changed, the write
is refused and the host calls the kernel again with the same arrival and the same time. That call
reads the new state and may decide differently.

Another step landing in between refuses nothing by itself: the step count moving is not a change to
what the call read. The step simply takes the next tick when it lands.

This is why **no guarantee in skein rests on the order a host runs things in.** Two calls that would
contradict each other cannot both land, whatever their order, because each write is held to what its
call read. A host may line calls up however it likes; skein's own host runs one step per instance at a
time, which is its choice, not something any answer relies on.

A request does **not** wait for its own handler. A request's first step only admits it; the route's
handler runs as that thread's next step, a separate call. Other requests can be handled in between.

**A step's request.** A step may make a request to a route of its own instance (`request`, the
request as stored: `{method, path, query, headers, body}`). It starts a thread as a launch does: the
thread's opening is the request (its stored record's hash) and the step that made it (its `cause`),
and the step states the thread's marker. That thread's first step is its own call, by the marker: the
**admitting step** (method `kernel.commit`). It runs the route as for a request from outside, with no
door and no sender, and its handler is the next step. If the route turns the request away, the
admitting step records that answer as the thread's end. The step that made the request waits on the
thread like any other and is woken with its outcome: the handler's answer, or the answer that turned
the request away.

## Routes, the door and checks

An instance's **route table** says, for each kind of request, who may send it, which checks apply and
which handler starts. Routes come from the apps' manifests and root's own rows (see
[APPS.md](APPS.md) §2). A route (a **row**) is one of:

- `request`: a request that may change state; its handler is a class whose thread the request starts;
- `read`: a request that changes nothing; its handler answers at once and writes nothing;
- `event`: a chain fact the app subscribed to (CHAIN.md), not an HTTP path.

When a request arrives, the kernel:

1. finds the row by path (an exact path first, then the longest prefix row; none: `404`);
2. opens the **door the row names** (below): the door is handed the request as it arrived and
   answers the request as stored and, when it proves one, the sender; then the row's **role** says
   who may send (`anyone`, `user` = any proven sender, `root`, or `<app>.<role>`, a role an app
   declares and root grants);
3. if the row names a **type** (below), maps the request's body with it;
4. runs the row's **checks**, in order. A check is a function of an app: it reads the instance and
   answers **pass** (optionally handing a value on to the handler) or answers the request itself: a
   **response** `{status, type?, headers?, body}`, the shape a handler's answer has, given to the
   client as it is, the kernel adding nothing (the SDK's standard error, for a check with no shape of
   its own, is `{"status":"error","code","description"}`). A check writes nothing, and a response
   commits nothing.
5. If every check passes, the call's step is the request's **admitting step**. The handler is the next
   step.

**A step's request** (above) runs the same steps in its own thread's admitting step, with no door: the
request is the one the step built, and it has no sender, so a row of role `user` or `root` answers
`401`. A typed row reads the stored body back with its type, so the checks and the handler get the
object and its `ids` as from outside; a body the type cannot read back is `500 ERR_CHECK`. A read row
is answered by that step. Every answer that turns the request away (no row, the role, a check's
refusal or its own response, a check that faults) is not dropped: it is the thread's end, done, which
the step that made the request reads. A fault of the chain or the store in a check is the host's: no
step is written and the thread stays due.

**Doors.** The host only routes: it hands the request whole (method, path, query, every header,
`host` among them, the body) and gathers nothing. A row names its door with `door`; a row that names none has the
default door. There are three kinds:

- `kernel.full`, **the default door**: the request is kept whole, nothing stripped. It may carry a
  signature part `{sender, protocol: [level, name], keyID, counterparty, signature}` over the
  dag-cbor of its `{method, path, query, headers, body}`. Counterparty `anyone`: the kernel verifies
  it with public keys alone; counterparty this instance's identity key: the instance's wallet
  derives the sender's key and the kernel verifies; any other counterparty (or a field missing,
  `400`) is refused (`401`). A request with no signature part has no sender: the role decides. A
  signed request is admitted once (its key: sender, protocol, key ID, counterparty and the signed
  bytes; `409 ERR_REPLAYED` after that).
- `kernel.brc104`, **the BRC-104 door**, for rows a wallet reaches: it reads the request's
  `x-bsv-auth-*` headers itself, stores the request with the signed headers only (BRC-104 signs
  `content-type`, `authorization` and `x-bsv-*`) and the signature part it read, checks the session
  (below) and the signature, and admits each signed request once. With no auth headers: no sender.
- `<app>.<fn>`, **an app's door**: a function of the app's program, run as a check is (deterministic,
  writes nothing, no wallet). It is handed the request as it arrived (and its signature part, if
  any) and the row, and answers the request to store and, if it proves one, the sender's key, or a
  refusal. The SDK's `sk.doors.noHeaders` is one: a request the host produced (the chain app's
  messages), its headers dropped, no sender.

A signature the row's door does not prove (a BRC-104 request at a default-door row, a signature part
at a BRC-104 row) gives no sender: the role decides, and nothing more is refused.

**Request types.** A row may name a type: the hash of a **type module**, a wasm module in the instance
that maps a body into the store (`map`: a stored form and the blocks it links) and back (`hydrate`: the
body's bytes, the body resolved as an **object**, and the IDs it resolved). The kernel maps the body
before the checks, and hydrates what `map` gave: the bytes must be the body exactly, or the request is
refused as the module's fault. The type's own refusal of a body is answered as the type gives it. The
stored request then holds the stored form as its body, the door names the type, and the type's blocks
go with the admitting step. Wherever the request is handed out (the checks, the handler, a step read
by an app) the kernel hydrates it with the door's type: the body handed is the object, with `ids`
beside it. A step states a **typed fact** the same way (`stateTyped`): the stored form is the fact's
content, the step's own part names its type, and a read of the fact, or a firing of it in the
instance, hands the object. A BEEF is one such type: a row naming the chain app's check `chain.beef` names the BEEF
type, and the chain takes the BEEF object ([CHAIN.md](CHAIN.md)). The signature
of a signed request covers the body as sent: re-checking it means hydrating first. A type module runs
like a check, on its own fuel, with no import but its input; none of it counts in a step's `fuel`.
The kernel holds no list of types; a row with no type, and a fact stated with `state` or `stateId`,
are as they were.

**What a check's pass guarantees.** A check's reads are held at the admitting step only: if a fact a
check read changes before the admitting step lands, the write is refused and the checks run again.
The handler runs at a later step. By then the state may have changed again. So `passed` is what the
check saw, not a promise that it still holds. **A handler decides over the state it reads itself.** A
check is an early refusal that saves work; the handler's own reads are what the commit protects.

A **refusal** is a response the kernel renders for its own reasons (no row, the door, the role, a
body its type does not fit, a check that faults): `{"status":"error","code":"…","description":"…"}`
with its HTTP status. A check's response is the check's own. Either writes nothing, and it ends that
arrival, just as a web request that gets an answer is finished. Neither is signed, nor is a read
row's answer. A host fault (no answer at
all: a crash, a store error) is not a refusal; the host tries again.

**BRC-104 sessions are the instance's facts.** The handshake is a request row of the instance's own,
`POST /.well-known/auth`, role `anyone`, handler `kernel.session` (every image carries it). It is
checked in the admitting call (an `initialRequest`, else `400`) and answered by one kernel step: the
instance's nonce is the SHA-384 of the stored request record, 48 bytes; the step asks the instance's
wallet for the signature over the client's nonce and its own, states `kernel/session/<hex of the
nonce>` `{nonce, peer, peer_nonce}` and ends done with the `initialResponse`. The door admits a
BRC-104 request only when its `x-bsv-auth-your-nonce` names such a fact of this instance and the
fact's `peer` is the request's key (else `401 ERR_SESSION`). A BRC-104 request's answer is signed
when its thread ends: the ending step asks the host's signer and keeps the signature part on the
step's `client`, `{scheme, version, identityKey, nonce, yourNonce, requestId, signature}`, which the
host writes as the six `x-bsv-auth-*` headers. So every signature made with an instance's key is
made in a step and kept in it.
<!-- kernel-zig/src/scheduler.zig enterRequest, openDoor, brc104Door, fullDoor, appDoor, gateRow; door.zig; dispatch.zig (match, isDoor) -->

## The same request is the same thread

A thread's ID is the hash of what it is: what it runs, what caused it, and its place among what that
cause created. Nothing is added to make two IDs differ. A request's identity is the hash of the record
stored: the one its door built, its body mapped by the row's type. So the same unsigned request (the
same stored method, path, query, headers and body) to the same route is **one thread**, however often
it arrives: it is handled once, and every copy gets that thread's answer. What it runs is the row's
handler: its program's name, and its program's hash as it stood when the thread opened (kept as the
thread's own record; no step looks it up). So once an update has changed that program, the same
unsigned request is a new thread and runs again. A signed request carries
its signature, so each signed request is its own thread; a signed request is admitted at most once.
A step's request is caused by its step: its thread is the step's own (the step and its place among
what the step started), so two alike are two threads, and neither is the thread of the same request
from outside.

## Time, randomness and fuel

- **Time.** The host gives the time with each arrival; the step records it (`at`). Nothing handed to a
  method holds a time: inside a step (or a check, or a read), reading the clock gives that time plus
  one nanosecond per unit of fuel used so far, and never the same value twice. Time orders
  nothing; it is there for apps that want to read it.
- **Randomness.** A step's random bytes are drawn from a stream seeded by its thread and the thread's
  step before it. A rerun draws the same bytes. It is deterministic, not secret: anyone holding the
  instance can compute it.
- **Fuel.** Every step's code is counted in fuel (an instruction count, the same on every machine). A
  step that runs out ends failed and lands nothing.

Skein keeps no secrets. Its point is determinism and audit: from its steps, anyone can follow
everything an instance did.
<!-- kernel-zig/README.md:184-237; kernel-zig/src/syscalls.zig -->

## Namespaces

Each thing lives under its own name, and the kernel is what crosses between names:

- an app states facts only under its own name (`<app>/…`);
- names under `kernel/` are stated only by the kernel;
- an app writes files only under its own heads (`<app>/<head>/…`); the app's installed tree,
  `<app>/app`, is never writable by a program;
- what reaches an instance from outside comes through a door: a request (the chain's news among them),
  a delivered fact. A step's request comes from inside: it has no door and no sender, and every link
  in it must be an ID the step was handed.

Reading is wider today: an app may look up any fact of its own instance, the kernel's and other apps'
included, and read any head's files. What an app should be able to see is an open question (see the
[README](../README.md#state-of-things)).

## Subscriptions

Two kinds, one idea: a fact being stated starts a thread.

- **Inside an instance**, an app calls `on(name, class)`: each later statement of exactly that name
  starts a new thread of that class with the fact. `off` ends it. The subscription is itself a fact the
  step states.
- **Between instances**, an app subscribes one of its `request` rows, by its path, to another
  instance's fact. No instance ever reads another instance. When the fact changes, the host hands the
  fact itself (its name, version and content) to the subscriber, and the kernel passes it in as a
  request to that row. First comes bookkeeping that proves nothing: the subscription is live (else
  `403`) and the version is newer than the last one this row took (else `409`). Then the fact meets the
  door the subscribed row names. If the fact is a request record, the row's door proves its sender as
  it would a request's (the default door: its signature part; once in this instance, `409
  ERR_REPLAYED` after that), and the record is kept as delivered. Anything else has no sender. The row's role decides who
  gets in: with no sender, only a row whose role is `anyone`, which names at least one check. Then the
  row's checks run, and the request is admitted. A new subscription is handed the fact's latest
  version; after that, each change is delivered once, when it happens. Any answer from the kernel ends
  a delivery: a refusal is final, as a web request's is. No order is promised: a version that arrives
  after a newer one was taken is refused as not newer. A typed fact delivered to another instance is
  handed as its stored form, not hydrated.

  One caveat of skein's host: if it crashes after the kernel answered a delivery but before it recorded
  that, it offers the same version again. A version already taken is then refused as not newer; a
  version that was refused meets the door and the row's checks again. Write checks and handlers so that
  seeing a delivery twice is harmless.
<!-- kernel-zig/src/scheduler.zig (openDoor, enterSub); gohost/follow/follow.go:1-55 -->

## The kernel is the instance's own app

The kernel's code is installed in the instance like an app, under the name `kernel`. The fact
`kernel/code` names the code the instance runs. The host reads it at the start of every call and runs
that code; the read is held like any other, so a call that ran a kernel an install has replaced is
refused and runs again on the new one. The first step of an instance is the kernel's own, made from
its image. A host's shipped kernel is only added to an image that carries none.
<!-- kernel-zig/README.md:202-213 -->

## The host interface

The boundary between an instance and its host is fixed and small. The kernel decides; the host does
what it is told.

Fixed, asked mid-call and answered before the call goes on:

- **storage**: read facts and blocks; one write at the end;
- **the wallet**: the seven ProtoWallet methods (BRC-100) for the instance's key, through a signing
  thread; the key never enters the kernel;
- **the chain**: check a BEEF object, a proof or a header and work out what it would record (asked by
  the chain app only); the chain's news comes back as requests to the chain app's rows;
- **run code**: compile and run an app's module, counting its fuel.

By name, **host services**: the kernel states a fact `kernel/srv/<service>/<path>`; a host that has that
service acts on it, and a host that does not ignores it. Adding a service changes no contract.

The logic of the fixed part ships as wasm modules (the kernel, the chain module, the signer, the fuel
compiler, the BRC-103/104 module), so a different host is mostly wiring. See [HOST.md](HOST.md).

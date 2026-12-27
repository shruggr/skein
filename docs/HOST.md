# The host

A host runs instances: it keeps their store, calls the kernel for each arrival, writes what the kernel
built, and serves HTTP. Part 1 runs skein's own host, the binary `skein` built from `gohost/`. Part 2
is for building another host from the same parts. The model is in [MODEL.md](MODEL.md); the kernel's
call and records are in [`kernel-zig/README.md`](../kernel-zig/README.md).

# Part 1: running skein's host

## Build

Go 1.27.2 and Zig 0.16.0 (the repository's `mise.toml` names both).

```
cd gohost
go build -o skein ./cmd/skein
./skein version
```

The binary carries the kernel and the other wasm modules it needs. `skein version` prints the commit,
the kernel's sha256, the wasm engine and the Go version. The binary has two commands, `run` and
`version`.
<!-- gohost/cmd/skein/main.go; run: skein a2d2cae, "kernel sha256 f2e122e6…", "engine wazero v1.12.0" -->

## The home

A host keeps everything in one folder, its **home** (`-home`, or `SKEIN_HOME`; `~/.skein` by default):

- `store/`: the database (Pebble) with every instance's steps, facts and blocks, and the chain's data.
- `master.key`: the key every instance's key is derived from. The host makes it on first start, readable
  by its owner only. Each instance's key is a BRC-42 child of it (protocol `[2, "skein instance"]`, key
  ID the instance's handle). With `-key-name <name>`, every instance gets the one key that name derives
  instead: a shared host with one identity. Host services derive their own keys from it under
  `[2, "skein provider"]`.

Anyone who has `master.key` has every instance's key. Back it up the way you back up a wallet; never
copy it anywhere else.
<!-- gohost/keys/keys.go:1-30; gohost/host/host.go -->

A new home needs a network: `-network main`, `test` or `regtest`. The chain writes that network's
block 0 as its first header, and from then on the home is that network's. A later start may leave the
flag out or give the same network.

## First start

```
skein run -home ./home -network regtest -listen 127.0.0.1:8080
```

On a new home the host makes one instance, **`host`, the host instance**: its app (`gohost/hostimage`)
is how instances are made, stopped, started and removed.

It is born **unclaimed**: nobody is root. The first BRC-104 `POST /kernel/claim` to it makes its sender
root, and removes the claim row in the same step. Claim it before you expose the host: until then,
anyone may.
<!-- gohost/host/hosting.go:1-25 -->

### The broadcaster's key

Every instance the host makes is born granting the role `chain.status` to the broadcaster's key, so it
takes the broadcaster's rejections of its transactions (CHAIN.md, "From the host"). That key is derived
from the home's `master.key` (and `-key-name`), so it stays the same for a home. Each start logs its
public half: `host: the broadcaster's key, granted chain.status in every instance the host makes`.

An instance made before the host granted this keeps the grants it has. Its root adds this one with a
BRC-104 `POST /kernel/grant`, dag-cbor `{op: "add", role: "chain.status", principal: <the key, 33
bytes>}`. Until then the instance refuses the broadcaster's rejections (403), and one refused is not sent
again: start the host without `-arc` and `-arc-events`, send the grant, then start it with them.
<!-- gohost/host/reject.go -->

## Making instances

Instances come from images (see [`images/README.md`](../images/README.md)). The host knows images by
name: `-image <name>=<folder>`, as many as you like. Root of the host instance asks for an instance with
signed requests to it:

| request | body | does |
|---|---|---|
| `POST /host/create` | `{"handle", "image"}` | make an instance from the named image; its root is the key that signed the create |
| `POST /host/stop` | `{"handle"}` | stop serving it; its data stays |
| `POST /host/start` | `{"handle"}` | serve it again |
| `POST /host/remove` | `{"handle"}` | delete it; the handle is free again |
| `GET /host/instances` | | every instance and its state |
| `GET /host/roots/<key hex>` | | the instances that key is root of |

Each is role `root` of the host instance. The host instance states one fact per handle,
`host/instance/<handle>` `{handle, state, image, root, at}`, and the host makes what runs match those
facts. A create naming an image the host was not started with is recorded, logged and not made. The
handle `host` is taken.
<!-- gohost/hostimage/app/etc/app.json; hostimage/app/src/main.zig:1-30; host/hosting.go:57-58, :175 -->

The [README's quick start](../README.md#quick-start) does all of this with a short Go client.

## How a request finds its instance

In order:

1. a path starting `/@<handle>/`: that instance, and the rest of the path is the request's path;
2. a host name given with `-host-name <name>=<handle>`;
3. the host name's first label: `demo.localhost:8080` is `demo`;
4. `-default-instance <handle>`, when set, for a request none of the above names.

A request that names no running instance is answered `404 ERR_NO_INSTANCE`.
<!-- gohost/front/signed.go:19-42 InstanceOf -->

`GET /.well-known/skein` at an instance answers its **card**, `{handle, identity, origin}`, without
calling the kernel. An instance's origin is `-instance-origin` (default `http://{handle}.localhost:{port}`);
`-origin` is the host's own (default `http://127.0.0.1:{port}`).
<!-- gohost/front/card.go; hostflags -->

## Reading an instance's facts

Off by default. A host started with `-facts` answers `GET /.well-known/skein/facts` at an instance with
that instance's facts, without calling the kernel; nothing is recorded. There is no check of who asks:
**anyone who can reach the host can read every fact of every running instance**, the stored requests
with their headers and bodies included, and so can a web page open in a browser that can reach it (the
answers carry the CORS headers), or a libp2p peer on a host started with `-p2p-listen`. Without the flag
the path goes to the instance like any other.

| parameter | meaning |
|---|---|
| `name=` or `prefix=` | the facts of exactly this name, or of every name that starts with this (`prefix=` alone: every fact) |
| `after=<tick>.<i>` | only versions after this one |
| `limit=<n>` | the first n rows; without it, all of them |
| `latest=true` | only each name's newest version |
| `id=<content ID>` | one block the instance holds, in place of `name` or `prefix` |

```
curl 'http://127.0.0.1:8080/@demo/.well-known/skein/facts?prefix=kernel/route&latest=true'
```

The answer is `[{name, version: {tick, i}, record, id}]`, newest last, the same rows an app's `facts`
gives; for `id`, `[{id, record}]`; `[]` when there is nothing. It is DAG-JSON: bytes are
`{"/": {"bytes": "<base64>"}}`, a link to a block is `{"/": "<ID>"}`. A bad query is `400
ERR_BAD_REQUEST`; a stopped instance is `404 ERR_NO_INSTANCE`.

A record is shown as it is stored. A step (`kernel/step`, `kernel/thread/<thread>`) holds links to its
request and its answer: read those with `id`. A typed fact is its type's stored form. A file tree is
`null`, with its ID; `id` gives such a block's bytes.

- Two facts can have the same version: a step is stated under both `kernel/step` and
  `kernel/thread/<thread>`. When a page of a prefix ends between them, `after` skips the second.
- An integer that does not fit in 64 signed bits cannot be written: a read whose rows include one is
  `500 ERR_HOST`, and the host's log names the fact.
<!-- gohost/front/facts.go; store/step.go Facts -->

## Requests and answers

The host only routes: it hands every request to the kernel whole (method, path, query, every header
with its name lower-cased, `host` among them, the body) and gathers or refuses nothing for its auth
headers. `host` is the name the client asked for, as sent; no signature covers it. The route's
row names the door that reads it (MODEL.md, "Doors"):

- **Unsigned**: plain HTTP. The same unsigned request is the same thread (MODEL.md).
- **BRC-104**, at a row naming `kernel.brc104` (the kernel rows, the host app's, the onboard,
  messagebox and accounts rows a wallet reaches): the client shakes hands at the instance's `POST
  /.well-known/auth` and signs each request with BRC-104 headers (go-sdk's `authhttp.AuthFetch`,
  ts-sdk's `AuthFetch`). The handshake is the instance's own row (`kernel.session`): a recorded thread
  whose one step states the session as a fact of the instance (MODEL.md). The kernel's door reads the
  six `x-bsv-auth-*` headers (`400 ERR_AUTH_MALFORMED` when they are not all there), checks the session
  (`401 ERR_SESSION`), the nonce (`409 ERR_REPLAYED`) and the signature. The answer of a thread that
  handled the request is signed for the client: when a kernel answer carries a signature part, the
  host renders it as the `x-bsv-auth-*` headers. Every refusal, a check's own answer and a read row's
  answer are plain; a BRC-104 client library takes a plain answer as an error, even a `200` (go-sdk:
  `server failed to authenticate`), and on a plain `401` it shakes hands again and sends the request
  once more. A BRC-104 request at a
  row with another door has no sender (its headers are only headers): the row's role decides.
- **Signed for the default door** (a row naming no door): a request record a host service hands in
  (not over HTTP, `Front.ServeRecord`) with a signature part `{sender, protocol, keyID, counterparty,
  signature}` made by `gohost/signed`: `[2, "metanet handles envelope"]`, a fresh key ID,
  counterparty `anyone` or the instance's identity key, over the dag-cbor of the record's payload. The
  kernel checks it.

The kernel's refusals, the SDK's standard error a check answers, and the host's own errors are JSON
`{"status":"error","code","description"}`; a check may answer any response of its own. The
host's codes: `ERR_NO_INSTANCE` 404, `ERR_BAD_REQUEST` 400, `ERR_TOO_LARGE` 413,
`ERR_BODY_TIMEOUT` 408 (the body did not arrive within `-request-timeout`), `ERR_BUSY` 503,
`ERR_STOPPING` 503, `ERR_TIMEOUT` 504 (a set `-answer-wait` run out), `ERR_HOST` 500.
A body cut short or framed wrong is `400 ERR_BAD_REQUEST`. The host never ends a request with nothing
written: one whose client's side ended before its answer is `500 ERR_HOST` (a client that closed only
its sending half reads it), and so is one the host would have left unanswered, which it also logs.
<!-- gohost/front/front.go; record.go; signed.go rendered; reply.go writeAnswer -->

A request that starts a thread waits for the thread's answer. `-request-timeout` covers the request
up to the commit; the wait after it is `-answer-wait`'s alone: 0 (the default) is no limit, the
answer is written when the thread ends. With a wait set and run out, the client gets `504
ERR_TIMEOUT`; when the host stops, `503 ERR_STOPPING`; both plain, and the request is recorded and its
thread goes on. An unsigned client gets the answer later by sending the identical request again: it
is the same thread.
<!-- gohost/front/wait.go await -->

Every answer carries `Access-Control-Allow-*: *` headers; a browser's preflight `OPTIONS` is answered
`204` by the host.

Each HTTP request the host's front serves is one `msg=request` line in the host's log, at `info`,
written when the request ends (one waiting for its thread's answer has none yet): `method`, `host`,
`path` (as sent, without the query), `handle` (the instance it named; empty when it named none, and
for a preflight), `status` (`500` when the client left before its answer), `bytes` (of the answer's
body) and `duration`. The query, the headers, the bodies and the sender are never in it. Routes a
product serves beside the front, the live socket among them, are not logged by it.
<!-- gohost/front/front.go logged -->

## Subscriptions between instances

The host's `sub` service (`gohost/follow`) delivers subscribed facts. Told that an instance saved a
fact some other instance subscribes to, it reads that version and its content from the source and hands
them to each live subscription as `{answer: {from: "sub", name: "kernel/srv/sub/<handle>/<fact>", body:
{route, version, record}}}`; the kernel passes the fact in as a request to the subscriber's row at
`route` and accepts or refuses it as it would a request (APPS.md §5). A new subscription gets the latest
version. Any answer from the kernel ends
a delivery; a host fault (no answer) is retried after a back-off. Each instance's deliveries are handed
in one at a time, in the order queued; nothing depends on that order. After a crash between the
kernel's answer and the service's record of it, the same version is offered again: a taken version is
refused `409 ERR_NOT_NEWER`, a refused one meets the door and its row's checks again. The source is
always another instance; the chain's news comes by the chain-status service (CHAIN.md).
<!-- gohost/follow/follow.go:1-55; kernel-zig/src/scheduler.zig:800-884 enterSub (skein 7b884db) -->

## Flags

Home and network:

- `-home` (`SKEIN_HOME`), `-network`, `-key-name` (`SKEIN_KEY_NAME`), `-listen` (default `127.0.0.1:8080`).

Images and naming:

- `-image name=folder` (repeatable), `-host-instance` (default `host`), `-host-image <folder>` (an image
  for the host instance in place of the built-in one), `-host-name name=handle` (repeatable),
  `-default-instance`, `-origin`, `-instance-origin`.

Reading:

- `-facts` (off): let anyone who can reach the host read every fact of every running instance ("Reading
  an instance's facts").

The chain and peers:

- `-headers <url>`: a chaintracks service to follow headers from.
- `-arc <url>` with `-arc-events <url>`: an ARC / Arcade broadcaster and its status stream.
  `-arc-token`: the token the broadcaster scopes its stream by; without it, one is derived from the
  home's keys.
- `-p2p-listen <multiaddr>` (repeatable), `-p2p-bootstrap <multiaddr>` (repeatable), `-p2p-dht
  off|client|server|auto`: a libp2p node that serves the same front to other hosts at the protocol
  `/skein/front/1` (`/@<handle>/…` paths only).

Limits:

- `-max-body` (4 MiB), `-request-timeout` (60 s: the request up to the commit), `-answer-wait` (0: no
  limit);
- `-kernels` (16): kernel calls running at once; `-kernel-memory` (256 MiB): a kernel copy whose memory
  grew past this is not reused; `-cache` (128 MiB): the store's block cache;
- `-log-level` (`info`; the request lines are at `info`).
<!-- gohost/hostflags/hostflags.go:81-115; `skein run -h` at a2d2cae -->

Stop the host with SIGINT or SIGTERM; a second signal exits at once.

# Part 2: building another host

Everything an instance's answers depend on is in the kernel and the wasm modules beside it. A host is
wiring: a store, the one kernel call, the wallet, the chain, and whatever it serves on. The Go packages
under `gohost/` are importable (`github.com/shruggr/skein/gohost/...`).

## The contract

For each arrival, the host:

1. reads `kernel/code` of the instance and gets a kernel of that code;
2. calls `skein_enter` with dag-cbor `{arrival, time}` over a view of the instance's store, answering
   the kernel's questions as they come (store reads, the wallet, the chain, running app code), and
   noting every read;
3. gets back `{commit: {thread, batch?}}` or `{response}`;
4. for a commit with a step, writes what the call put and the step **in one write, held to every read
   the call made** (and the chain's half). If a read changed, it calls again with the same arrival and
   the same time.

**The step is the contract.** The batch's step is `{thread, at, fuel, arrival, facts: [{name, id}],
ended, client?, kernel}`:

- `at` is the time the host handed the call (ms), `arrival` the step's own arrival (a one-key map:
  `{request | firing | answer | image: <a link to the block it arrived as>}`, `{due: null}`, or
  `{continuation: [<links to the ending steps of the threads it waited for>]}`), `fuel` what the host
  counted for the step's code, by the method the instance states (`kernel/fuel`; a host without that
  method fails the call: no step);
- `thread`, `facts`, `ended` and `client` (a link to the answer a request thread's ending step gives
  its client) are what the host settles and serves;
- `kernel` links the kernel's own part, a block of the kernel's shaping that the host stores and never
  reads.

Request types (a row's `type`, a typed fact, [MODEL.md](MODEL.md)) ask nothing new of the host: the
kernel runs a type module through the same engine calls as an app's code, and the stored form, its
blocks and the kernel's part are blocks the host stores like any other.
<!-- kernel-zig/src/types.zig -->

The store SETTLES the step at the write: the next tick and the newest step as its parent, the settled
step `{parent?, tick, thread, at, fuel, arrival, facts, ended, client?, kernel}` stated under
`kernel/step` and `kernel/thread/<thread>` at (tick, 0), each fact at (tick, its place). In Go,
`store.ParseStep` reads the batch's step, `store.Settle` settles it and `store.ReadStep` reads a
settled one.
<!-- gohost/store/step.go; kernel-zig/src/scheduler.zig putStep -->

In Go, that is `kernel.Kernel.Enter(st, in, given, peers)`, which answers `Entered` with the output, the
reads, the chain's half and the writes. `kernel.Peers` is what the host answers mid-call:

- `Wallet`: a BRC-100 request frame → a result frame, for the instance's key (skein's signer module
  answers it: `gohost/signer` over `gohost/signerwasm`);
- `ChainCheck`: `chain.check` (`gohost/chain` over `gohost/chainwasm`): `{beef: <the BEEF object>}`,
  `{proof: {txid, bump}}` or `{header}`; the host hands the input to the chain module as it is and never
  reads it;
- `BRC104`: signs the kernel's answers to BRC-104 requests (`gohost/auth` over `gohost/authwasm`);
- `Source`: a read-only view of the chain's records (`store.ChainSource`); the kernel asks for no other;
- `Notify`: the kernel's log lines.

A nil peer answers "this host has none": a call that needs it fails or is refused.
<!-- gohost/kernel/kernel.go:11-50, :270-300 -->

Then the host must also:

- make a **due call** `{due: <thread>}` for every thread a written step made due: each write states
  `kernel/thread/<T>` for each such thread;
- bring the chain's news to followers as requests to the chain app's rows (`{request: {record, base:
  0}}`, CHAIN.md) and, if it offers subscriptions, facts to subscribers (`{answer: {from: "sub", …}}`);
- make an instance with one `{image}` call (`gohost/boot` reads an image folder and makes it).

Order is the host's to choose. Nothing the kernel answers depends on it, because every write is held
to its reads.

## What to reuse

General wiring, useful to any host:

- `kernel`, `engine` (wazero): the kernel call;
- `store`, `store/pebble`: the store with held writes;
- `boot`: making an instance from an image folder;
- `chain`, `signer`, `fuel`, `auth`, `keys`, `dagcbor`;
- the wasm modules: `kernelwasm`, `chainwasm`, `signerwasm`, `fuelwasm`, `authwasm`.

Skein's host's own choices, which another host may do differently:

- `pool` (ready kernel copies, a view pass then one writer job per step, one step per instance at a
  time), `due`, `follow` (subscriptions), `chain/status`, `front` (HTTP), `tell` (the save stream its
  services read), `host`, `hostflags`, `hostimage`, `broadcast`, `headers`, `p2p`, and
  `importer` (used by the overlay).

Two settings a host built from these parts must give: `boot.Config.Kernel` (the kernel added to an image
that carries none; without it such an image has no kernel), and `pool.Config.BRC104` (without it,
answers to BRC-104 requests stand unsigned and are written plain, which a BRC-104 client refuses).
<!-- gohost/boot/boot.go:66-77, :318-337; gohost/pool/pool.go:68-100 -->

Today the services in `due`, `follow` and `chain/status` take a `*pool.Pool`, so they come with skein's
host's own queue (README, "State of things").

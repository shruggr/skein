# txstatus: the chain slice's fixture app

The smallest app that proves the chain slice end to end: a submit whose BEEF the host's chain service
validates, a subscription to the transaction's chain fact, the ping that records its status, and a read
of what it recorded. And a read of ANOTHER instance as a condition of the commit: `/txstatus/say`
states a fact on one instance, `/txstatus/peek` on another reads it through the one read with a
source, records it, and `/txstatus/peeked/…` reads it back. `/txstatus/await` waits for a fact of its own instance. Source `txstatus.zig`, manifest `etc/app.json`, module `bin/txstatus.wasm`
(committed; `./build.sh` rebuilds it, as `../build-next.sh` builds `next.wasm`). The kernel's own test
is `src/runtime_test.zig`, "the fixture app txstatus".

## Booting it (Go)

The folder is an app tree. Boot an instance from the default image with this folder installed:
`skein_boot(src, dst, args)` with `args.image` = the files of `images/default` plus
`etc/apps.json` = `{"install": ["../txstatus"]}`, and `args.apps` = `{"../txstatus": <every file of
this folder as {path, mode, blob}>}` (the files' git blobs put in store `src` first). The manifest asks
`services: ["chain"]`, so the genesis grants `txstatus` the chain service; nothing else is needed.

Or, as `gohost/host/helpers_test.go` boots a test app, by blocks: put `bin/txstatus.wasm` as a raw
block; the program `{kind: "program", name: "txstatus", app: "txstatus", code: {wasm: <cid>}, inputs:
{}, services: [], description}`; the app `{kind: "app", name: "txstatus", programs: {txstatus:
<program>}}`; the genesis `{kind: "genesis", identity, handle, routes: <the seven rows of
etc/app.json>, heads: {"txstatus/app": <app>}, services: {"txstatus": ["chain"]}}`; append entry 0
`{kind: "log", prev: null, n: 0, time, genesis}`; then open and start the writer.

The host must serve, for this instance: `skein_peer.request("chain", {op: "validate", beef})` →
`{pass: {txid}}`; `skein_store.source("chain")` (the chain's facts, `v ‖ name ‖ 0 ‖ version`);
`skein_store.chain_tx` and `commit` −3 (COMMIT's `again`); and the follower that pings `txstatus/status` when the fact a
subscription names gets a new version. For the peek: `skein_store.source("<handle>")` → the other
instance's store, read only (its own index: `events` rows `{name, version, cid, record}`, the version
its place key, bytes).

## The rows and what each answers

| row | what it does | answers |
|---|---|---|
| request `POST /txstatus/submit`, role anyone, checks `txstatus.admits`, `chain.beef`; handler `txstatus.submitted` | the body is the BEEF. `admits` refuses an empty body; `chain.beef` asks the chain service to validate it (the kernel keeps the BEEF block and `door.tx = {beef, txid}`; COMMIT names it to the chain). The handler emits the fact `txstatus/tx/<txid hex>` `{beef: <CID>}` and states the subscription through the service call: `srv("sub", "chain/chain/tx/<txid hex>", {route: "txstatus/status"})`, the kernel's fact `kernel/srv/sub/chain/chain/tx/<txid hex>` `{from: "txstatus", request: {route: "txstatus/status"}}` | `200` dag-cbor `{txid: <hex>}`; `400 ERR_EMPTY` (empty body); the chain service's reject as given; COMMIT answers `{again: {kind: "store"}}` when the chain refuses the commit (−3): the host checks the arrival again |
| event `txstatus/status`, handler `txstatus.status` (a ping route) | the host pings `{name: "txstatus/status", event: {source: "chain", fact: "chain/tx/<txid hex>"}}`; the kernel checks the subscription (the latest statement of txstatus naming this route is live), reads the fact's newest version from the chain and hands the package `{source, name, version, cid, record}`; the handler emits `txstatus/status/<txid hex>` `{status, height, version, fact}` from the chain's record | no answer (an event); refused `403 ERR_NOT_SUBSCRIBED`, `404 ERR_NO_FACT`, `409 ERR_NOT_NEWER` by the kernel's own check |
| read `GET /txstatus/tx/<txid hex>`, role anyone, handler `txstatus.read` | reads this instance's own latest `txstatus/tx/<txid>` and `txstatus/status/<txid>` | `200` dag-cbor `{txid, submitted: bool, status: text \| null, height: int \| null}`; `404` `{txid, error}` when it holds neither |
| request `POST /txstatus/say`, role anyone, checks `txstatus.admits`; handler `txstatus.say` | the body dag-cbor `{name, value}`, `name` under `txstatus/`. The handler emits the fact `<name>` `{value}` | `200` dag-cbor `{fact: <name>}`; `400` `{error}` (a name not under `txstatus/`; nothing emitted); `400 ERR_EMPTY` (empty body) |
| request `POST /txstatus/peek`, role anyone, checks `txstatus.peeks`; handler `txstatus.peeked` | the body dag-cbor `{source: <an instance handle>, name: <a fact name>}`. The check reads `events {source, name, latest: true}` (the one read with a source: the host notes it as a condition of the commit) and puts `{source, name, version, cid, record}` as this instance's block, named (`door.blocks`). The handler emits the fact `txstatus/peeked/<source>/<name>` with those five fields | `200` dag-cbor `{fact: "txstatus/peeked/<source>/<name>", version: <bytes>}`; refused at CHECK `404 ERR_NO_FACT` (the source holds no such fact), `404 ERR_NO_SOURCE` (the read failed: no such source; reason the import's error), `400 ERR_PEEK_BODY` |
| request `POST /txstatus/await`, role anyone, checks `txstatus.admits`; handler `txstatus.awaited` | the body dag-cbor `{name}`, `name` under `txstatus/`. The handler awaits the fact `<name>` of this instance: the request waits (COMMIT answers `waiting`) and is answered once a later entry's step emits that fact and its write is saved: the request's thread finishes, and its fact `kernel/thread/<thread>` (design 2d) tells the host | `200` dag-cbor `{fact: <name>, record: <the fact's record>}`; `400` `{error}` (a name not under `txstatus/`); `400 ERR_EMPTY` (empty body) |
| read `GET /txstatus/peeked/<source>/<name>`, role anyone, handler `txstatus.peekedRead` | reads this instance's own latest `txstatus/peeked/<source>/<name>` | `200` dag-cbor `{source, name, version, cid, record}`; `404` `{error}` when it holds none |

## Driving the peek (Go)

Boot two instances A and B from this folder; serve B's `skein_store.source("a")` as A's store. POST
`/txstatus/say` on A with `{name: "txstatus/said/x", value: 1}`; POST `/txstatus/peek` on B with
`{source: "a", name: "txstatus/said/x"}`; GET `/txstatus/peeked/a/txstatus/said/x` on B answers
`record.value` 1 and A's version. To prove the read is a condition of the commit: CHECK the peek on B,
then commit a say on A (`value: 2`) before B's COMMIT; B's store commit finds the condition lost (−3),
COMMIT answers `{again: {kind: "store"}}`, nothing written; CHECK again and COMMIT records value 2 and
the newer version. The kernel test (`src/runtime_test.zig`, "say on instance A; peek on instance B")
runs the plain path in the kernel alone (the in-memory stores note no conditions).

# txstatus: the chain slice's fixture app

The smallest app that proves the chain stage end to end: a submit whose BEEF the host's chain checks
(the instance follows the transaction from then on), a subscription to the follow fact, the step that
records each status the instance takes, and a read of what it recorded. And a read of ANOTHER instance as a condition of the commit: `/txstatus/say`
states a fact on one instance, `/txstatus/peek` on another reads it through the one read with a
source, records it, and `/txstatus/peeked/…` reads it back. And the chain call `submit` (plan-ka-chain 8):
`/txstatus/make`, `make2` and `makefail` hand the BEEF to the chain from the handler, `/txstatus/checkmake`
from its own check. Source `txstatus.zig`, manifest `etc/app.json`, module `bin/txstatus.wasm`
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
<program>}}`; the genesis `{kind: "genesis", identity, handle, routes: <the nine rows of
etc/app.json>, heads: {"txstatus/app": <app>}, services: {"txstatus": ["chain"]}}`; append entry 0
`{kind: "log", prev: null, n: 0, time, genesis}`; then open and start the writer.

The host must serve, for this instance: `skein_peer.request("chain.check", {beef})` → the chain's `{pass}` or `{refused}` (gohost/chain: the chain module run by the host), keeping the chain's half with the call and adding it to the COMMIT's write; `commit` −3 (COMMIT's `again`); and the chain status service (gohost/chain/status) that hands the instance `{answer: {from: "chain", name: "kernel/chain/tx/<txid hex>", body}, time}` when the transaction's status changes. For the peek: `skein_store.source("<handle>")` → the other instance's store, read only (its own index: `events` rows `{name, version, cid, record}`, the version its place key, bytes).

## The rows and what each answers

| row | what it does | answers |
|---|---|---|
| request `POST /txstatus/submit`, role anyone, checks `txstatus.admits`, `kernel.beef`; handler `txstatus.submitted` | the body is the BEEF. `admits` refuses an empty body; `kernel.beef` asks the host's chain to check it (`chain.check`; the kernel keeps the BEEF's blocks and `door.tx = {beef, txid, version, status}`; the chain's half rides the admitting write, whose step states the follow fact `kernel/chain/tx/<txid hex>` `{txid, version, status}`). The handler states the fact `txstatus/tx/<txid hex>` `{beef: <CID>}` and subscribes its class `status` to the follow fact: `on("kernel/chain/tx/<txid hex>", "status")`; each status the instance takes from the chain (a new version of the follow fact, `{txid, version, status, outputs?, last}`) starts it, and it states `txstatus/status/<txid hex>` `{status, version, fact}` | `200` dag-cbor `{txid: <hex>}`; `400 ERR_EMPTY` (empty body); the chain's refusal as given; COMMIT answers `{again: {kind: "store"}}` when a version the chain's half read changed: the host checks the arrival again |
| request `POST /txstatus/make`, role anyone, checks `txstatus.admits`; handler `txstatus.make` | the body is the BEEF. The handler `submit`s it: on a pass the step states the follow fact `kernel/chain/tx/<txid hex>` (the kernel's), the fact `txstatus/tx/<txid hex>` `{made: true}`, and subscribes `status` to the follow fact; the chain's half rides the step's write | `200` dag-cbor `{txid: <hex>}`; the chain's refusal: its status, dag-cbor `{code, reason}` |
| request `POST /txstatus/make2`, role anyone, checks `txstatus.admits`; handler `txstatus.make2` | the body dag-cbor `{beefs: [bytes]}`; the handler `submit`s each in order, a later one checked over the earlier ones' halves; all of them land with the step's one write or none does | `200` dag-cbor `{answers: [{txid: <hex>} \| {refused: {status, code, reason}}]}` |
| request `POST /txstatus/makefail`, role anyone, checks `txstatus.admits`; handler `txstatus.makefail` | the handler `submit`s the body (the BEEF), then fails: the failed step lands nothing, in the chain neither (`chain.drop`) | the failed step's answer |
| request `POST /txstatus/checkmake`, role anyone, checks `txstatus.submits`; handler `txstatus.checkmade` | the body is the BEEF; the CHECK `submit`s it and hands `{txid}` on; the ADMITTING step states the follow fact (READY.follow) and carries the chain's half; the handler states `txstatus/tx/<txid hex>` `{made: true}` and subscribes `status` | `200` dag-cbor `{txid: <hex>}`; the chain's refusal as the check's |
| read `GET /txstatus/tx/<txid hex>`, role anyone, handler `txstatus.read` | reads this instance's own latest `txstatus/tx/<txid>`, `kernel/chain/tx/<txid>` and `txstatus/status/<txid>` | `200` dag-cbor `{txid, submitted: bool, status: text \| null, heard: text \| null}`: `status` the follow fact's, `heard` what the `status` class recorded last; `404` `{txid, error}` when it holds neither |
| request `POST /txstatus/say`, role anyone, checks `txstatus.admits`; handler `txstatus.say` | the body dag-cbor `{name, value}`, `name` under `txstatus/`. The handler emits the fact `<name>` `{value}` | `200` dag-cbor `{fact: <name>}`; `400` `{error}` (a name not under `txstatus/`; nothing emitted); `400 ERR_EMPTY` (empty body) |
| request `POST /txstatus/peek`, role anyone, checks `txstatus.peeks`; handler `txstatus.peeked` | the body dag-cbor `{source: <an instance handle>, name: <a fact name>}`. The check reads `events {source, name, latest: true}` (the one read with a source: the host notes it as a condition of the commit) and passes `{source, name, version, cid, record}` on (the handler's `passed[0]`; the door's `passed`). The handler emits the fact `txstatus/peeked/<source>/<name>` with those five fields | `200` dag-cbor `{fact: "txstatus/peeked/<source>/<name>", version: <bytes>}`; refused at CHECK `404 ERR_NO_FACT` (the source holds no such fact), `404 ERR_NO_SOURCE` (the read failed: no such source; reason the import's error), `400 ERR_PEEK_BODY` |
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

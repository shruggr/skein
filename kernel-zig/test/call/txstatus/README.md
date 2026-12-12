# txstatus: the chain slice's fixture app

The smallest app that proves the chain stage end to end: a submit whose BEEF the host's chain checks
(the instance follows the transaction from then on), a subscription to the follow fact, the step that
records each status the instance takes, and a read of what it recorded. And a read of the CHAIN AREA as a condition of the commit:
`/txstatus/peek` reads a chain fact through the one read with a source (`chain`; no instance reads
another, so a handle is no source), records it, and `/txstatus/peeked/…` reads it back; `/txstatus/say`
states a fact of the instance's own. And the chain call `submit` (plan-ka-chain 8):
`/txstatus/make`, `make2` and `makefail` hand the BEEF object their bytes make (the SDK's
`chain.record.Object.fromWire`) to the chain from the handler, `/txstatus/checkmake` from its own check.
Source `txstatus.zig`, manifest `etc/app.json`, module `bin/txstatus.wasm` and the BEEF type module
`bin/beef.wasm` (the SDK's; the submit row names it in `type`) (committed; `./build.sh` rebuilds both,
as `../build-next.sh` builds `next.wasm`). The kernel's own test
is `src/runtime_test.zig`, "the fixture app txstatus".

## Booting it (Go)

The folder is an app tree. Boot an instance from the default image with this folder installed:
the `{image}` call with `image` = the files of `images/default` plus
`etc/apps.json` = `{"install": ["../txstatus"]}`, and `apps` = `{"../txstatus": <every file of
this folder as {path, mode, blob}>}` (the files' git blobs put in store `src` first). The manifest asks
`services: ["chain"]`, so the genesis grants `txstatus` the chain service; nothing else is needed.

Or, as `gohost/host/helpers_test.go` boots a test app, by blocks: put `bin/txstatus.wasm` and `bin/beef.wasm` as raw
blocks; the program `{kind: "program", name: "txstatus", app: "txstatus", code: {wasm: <cid>}, inputs:
{}, services: [], description}`; the app `{kind: "app", name: "txstatus", programs: {txstatus:
<program>}, types: [<beef.wasm's CID>]}`; the genesis `{kind: "genesis", identity, handle, routes: <the nine rows of
etc/app.json>, heads: {"txstatus/app": <app>}, services: {"txstatus": ["chain"]}}`; then open and start the writer.

The host must serve, for this instance: `skein_peer.request("chain.check", {beef: <the BEEF object>})` → the chain's `{pass}` or `{refused}` (gohost/chain: the chain module run by the host), keeping the chain's half with the call and adding it to the admitting step's write; a write whose read changed is refused and the call made again; and the chain status service (gohost/chain/status) that hands the instance `{answer: {from: "chain", name: "kernel/chain/tx/<txid hex>", body}, time}` when the transaction's status changes. For the peek: `skein_store.source("chain")` → the chain area, read only (`facts` rows `{name, version, cid, record}`, the version its key tail, bytes); the kernel refuses any other source as a malformed query.

## The rows and what each answers

| row | what it does | answers |
|---|---|---|
| request `POST /txstatus/submit`, role anyone, type the BEEF type (`bin/beef.wasm`), checks `txstatus.admits`, `kernel.beef`; handler `txstatus.submitted` | the body is the BEEF. The BEEF type takes it apart at entry (its envelope where the body was, its blocks with the admitting step; not a BEEF, or one not in its canonical encoding: `400 ERR_BEEF`); `admits` passes the BEEF object; `kernel.beef` hands the object to the host's chain (`chain.check`; `door.tx = {beef, txid, version, status}`; the chain's half rides the admitting write, whose step states the follow fact `kernel/chain/tx/<txid hex>` `{txid, version, status}`). The handler is handed the BEEF object (its wire bytes as sent come back from it) and, in `passed`, kernel.beef's pass `{txid, version, status}`; it states the fact `txstatus/tx/<txid hex>` `{submitted: true}` and subscribes its class `status` to the follow fact: `on("kernel/chain/tx/<txid hex>", "status")`; each status the instance takes from the chain (a new version of the follow fact, `{txid, version, status, outputs?, last}`, `last` the link to the chain's status record) starts it, and it states `txstatus/status/<txid hex>` `{status, version, fact}` | `200` dag-cbor `{txid: <hex>, sha256: <of the wire bytes the handed object gives back>}`; `400 ERR_BEEF` (the type's refusal: not a BEEF, an empty body included); the chain's refusal as given; when a version the chain's half read changed, the write is refused and the call made again |
| request `POST /txstatus/make`, role anyone, checks `txstatus.admits`; handler `txstatus.make` | the body is the BEEF's bytes. The handler `submit`s the object they make (the BEEF type's refusal of them answered as the chain's would be, nothing submitted): on a pass the step states the follow fact `kernel/chain/tx/<txid hex>` (the kernel's), the fact `txstatus/tx/<txid hex>` `{made: true}`, and subscribes `status` to the follow fact; the chain's half rides the step's write | `200` dag-cbor `{txid: <hex>}`; the chain's refusal: its status, dag-cbor `{code, reason}` |
| request `POST /txstatus/make2`, role anyone, checks `txstatus.admits`; handler `txstatus.make2` | the body dag-cbor `{beefs: [bytes]}`; the handler `submit`s the object each makes, in order, a later one checked over the earlier ones' halves; all of them land with the step's one write or none does | `200` dag-cbor `{answers: [{txid: <hex>} \| {refused: {status, code, reason}}]}` |
| request `POST /txstatus/makefail`, role anyone, checks `txstatus.admits`; handler `txstatus.makefail` | the handler `submit`s the object the body (the BEEF's bytes) makes, then fails: the failed step lands nothing, in the chain neither (`chain.drop`) | the failed step's answer |
| request `POST /txstatus/checkmake`, role anyone, checks `txstatus.submits`; handler `txstatus.checkmade` | the body is the BEEF's bytes; the check `submit`s the object they make and hands `{txid}` on; the ADMITTING step states the follow fact (its `follow`) and carries the chain's half; the handler states `txstatus/tx/<txid hex>` `{made: true}` and subscribes `status` | `200` dag-cbor `{txid: <hex>}`; the chain's refusal as the check's |
| read `GET /txstatus/tx/<txid hex>`, role anyone, handler `txstatus.read` | reads this instance's own latest `txstatus/tx/<txid>`, `kernel/chain/tx/<txid>` and `txstatus/status/<txid>` | `200` dag-cbor `{txid, submitted: bool, status: text \| null, heard: text \| null}`: `status` the follow fact's, `heard` what the `status` class recorded last; `404` `{txid, error}` when it holds neither |
| request `POST /txstatus/say`, role anyone, checks `txstatus.admits`; handler `txstatus.say` | the body dag-cbor `{name, value}`, `name` under `txstatus/`. The handler emits the fact `<name>` `{value}` | `200` dag-cbor `{fact: <name>}`; `400` `{error}` (a name not under `txstatus/`; nothing emitted); `400 ERR_EMPTY` (empty body) |
| request `POST /txstatus/peek`, role anyone, checks `txstatus.peeks`; handler `txstatus.peeked` | the body dag-cbor `{source: "chain", name: <a chain fact name>}`. The check reads `events {source, name, latest: true}` (the one read with a source: the host notes it as a condition of the commit) and passes `{source, name, version, cid, record}` on (the handler's `passed[0]`; the door's `passed`). The handler emits the fact `txstatus/peeked/<source>/<name>` with those five fields | `200` dag-cbor `{fact: "txstatus/peeked/<source>/<name>", version: <bytes>}`; refused in the admitting call `404 ERR_NO_FACT` (the source holds no such fact), `404 ERR_NO_SOURCE` (the read failed: a source other than `chain`, or the host serves no chain; reason the import's error), `400 ERR_PEEK_BODY` |
| read `GET /txstatus/peeked/<source>/<name>`, role anyone, handler `txstatus.peekedRead` | reads this instance's own latest `txstatus/peeked/<source>/<name>` | `200` dag-cbor `{source, name, version, cid, record}`; `404` `{error}` when it holds none |

## Driving the peek (Go)

Boot an instance from this folder on a host with a chain; POST `/txstatus/peek` with `{source:
"chain", name: "chain/header/0000000000"}`; GET `/txstatus/peeked/chain/chain/header/0000000000`
answers the header's record and its version (gohost/host TestBlock0BySource). The read is a condition
of the commit: a newer version of the fact written between the peek's admitting call and its write
refuses the write, and the call made again records the newer version.

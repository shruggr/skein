# txstatus: the chain slice's fixture app

The smallest app that proves the chain slice end to end: a submit whose BEEF the host's chain service
validates, a subscription to the transaction's chain fact, the ping that records its status, and a read
of what it recorded. Source `txstatus.zig`, manifest `etc/app.json`, module `bin/txstatus.wasm`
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
<program>}}`; the genesis `{kind: "genesis", identity, handle, domain, routes: <the three rows of
etc/app.json>, heads: {"txstatus/app": <app>}, services: {"txstatus": ["chain"]}}`; append entry 0
`{kind: "log", prev: null, n: 0, time, genesis}`; then open and start the writer.

The host must serve, for this instance: `skein_peer.request("chain", {op: "validate", beef})` →
`{pass: {txid}}`; `skein_store.source("chain")` (the chain's facts, `v ‖ name ‖ 0 ‖ version`);
`skein_store.chain_tx` and `commit` −3 (COMMIT's `again`); and the follower that pings `txstatus/status` when the fact a
subscription names gets a new version.

## The rows and what each answers

| row | what it does | answers |
|---|---|---|
| request `POST /txstatus/submit`, role anyone, checks `txstatus.admits`, `chain.beef`; handler `txstatus.submitted` | the body is the BEEF. `admits` refuses an empty body; `chain.beef` asks the chain service to validate it (the kernel keeps the BEEF block and `door.tx = {beef, txid}`; COMMIT names it to the chain). The handler emits the fact `txstatus/tx/<txid hex>` `{beef: <CID>}` and the subscription `txstatus/subscription/chain/chain/tx/<txid hex>` `{route: "txstatus/status"}` | `200` dag-cbor `{txid: <hex>}`; `400 ERR_EMPTY` (empty body); the chain service's reject as given; COMMIT answers `{again: {kind: "store"}}` when the chain refuses the commit (−3): the host checks the arrival again |
| event `txstatus/status`, handler `txstatus.status` (a ping route) | the host pings `{name: "txstatus/status", event: {source: "chain", fact: "chain/tx/<txid hex>"}}`; the kernel checks the subscription, reads the fact's newest version from the chain and hands the package `{source, name, version, cid, record}`; the handler emits `txstatus/status/<txid hex>` `{status, height, version, fact}` from the chain's record | no answer (an event); refused `403 ERR_NOT_SUBSCRIBED`, `404 ERR_NO_FACT`, `409 ERR_NOT_NEWER` by the kernel's own check |
| read `GET /txstatus/tx/<txid hex>`, role anyone, handler `txstatus.read` | reads this instance's own latest `txstatus/tx/<txid>` and `txstatus/status/<txid>` | `200` dag-cbor `{txid, submitted: bool, status: text \| null, height: int \| null}`; `404` `{txid, error}` when it holds neither |

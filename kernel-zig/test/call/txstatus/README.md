# txstatus: the chain slice's fixture app

The smallest app that proves the chain stage end to end over the chain app (app `chain`,
`kernel-zig/test/boot/chain`, installed first): a submit whose row names the chain app's check
`chain.beef` (the host's chain checks the BEEF; the instance follows the transaction from then on, the
chain app's fact `chain/tx/<txid hex>`, a typed BEEF), a subscription to the follow fact, the step that
records each restatement of it, and a read of what it recorded. And a read of the CHAIN AREA as a
condition of the commit: `/txstatus/peek` reads a chain fact through the one read with a source
(`chain`; no instance reads another, so a handle is no source), records it, and `/txstatus/peeked/…`
reads it back; `/txstatus/say` states a fact of the instance's own. And the chain app's call function
`chain.follow`: `/txstatus/make`, `make2` and `makefail` hand it the BEEF object their bytes make (the
SDK's `chain.record.Object.fromWire`) from the handler. Source `txstatus.zig`, manifest `etc/app.json`,
module `bin/txstatus.wasm` and the BEEF type module `bin/beef.wasm` (the SDK's; the submit row names it
in `type`) (committed; `./build.sh` rebuilds both, as `../build-next.sh` builds `next.wasm`). The
kernel's own test is `src/runtime_test.zig`, "the fixture app txstatus".

## Booting it (Go)

The folder is an app tree. Boot an instance from the default image with the chain app and this folder
installed: the `{image}` call with `image` = the files of `images/default` plus `etc/apps.json` =
`{"install": ["../chain", "../txstatus"]}`, and `apps` = `{"../chain": <every file of the chain app's
folder>, "../txstatus": <every file of this folder>}` (each as {path, mode, blob}, the files' git blobs
put in store `src` first). The chain app's manifest asks `services: ["chain"]`, so the genesis grants
the chain app the chain service; this app asks none.

The host must serve, for this instance: `skein_peer.request("chain.check", {beef: <the BEEF object>})`
→ the chain's `{pass: {txid}}` or `{refused}` (gohost/chain: the chain module run by the host), keeping
the chain's half with the call and adding it to the admitting step's write; a write whose read changed
is refused and the call made again; and the chain-status service (gohost/chain/status) that brings the
chain's messages to the chain app's rows (`/chain/proof/<txid>`, `/chain/stale/<txid>`,
`/chain/spend/<txid>.<vout>`, `/chain/rejected/<txid>`), whose handlers restate `chain/tx/<txid>`. For
the peek: `skein_store.source("chain")` → the chain area, read only (`facts` rows `{name, version, cid,
record}`, the version its key tail, bytes); the kernel refuses any other source as a malformed query.

## The rows and what each answers

| row | what it does | answers |
|---|---|---|
| request `POST /txstatus/submit`, role anyone, type the BEEF type (`bin/beef.wasm`), checks `txstatus.admits`, `chain.beef`; handler `txstatus.submitted` | the body is the BEEF. The BEEF type takes it apart at entry (its envelope where the body was, its blocks with the admitting step; not a BEEF, or one not in its canonical encoding: `400 ERR_BEEF`); `admits` passes the BEEF object; `chain.beef` hands the object to the host's chain (`submit {beef}`; the chain's half rides the admitting write, whose step states the follow fact `chain/tx/<txid hex>`, the request's body typed BEEF). The handler is handed the BEEF object (its wire bytes as sent come back from it) and, in `passed`, chain.beef's pass `{txid}`; it states the fact `txstatus/tx/<txid hex>` `{submitted: true}` and subscribes its class `status` to the follow fact: `on("chain/tx/<txid hex>", "status")`; each restatement of it (the chain app's: a BEEF with the proof, or zeros) starts it, and it states `txstatus/status/<txid hex>` `{status: "beef" \| "zero" \| "other", fact}` | `200` dag-cbor `{txid: <hex>, sha256: <of the wire bytes the handed object gives back>}`; `400 ERR_BEEF` (the type's refusal: not a BEEF, an empty body included); the chain's refusal as given; when a version the chain's half read changed, the write is refused and the call made again |
| request `POST /txstatus/make`, role anyone, checks `txstatus.admits`; handler `txstatus.make` | the body is the BEEF's bytes. The handler calls `chain.follow` with the object they make (the BEEF type's refusal of them answered as the chain's would be, nothing called): on a pass the call stated the follow fact `chain/tx/<txid hex>`; the step states `txstatus/tx/<txid hex>` `{made: true}` and subscribes `status` to the follow fact; the chain's half rides the step's write | `200` dag-cbor `{txid: <hex>}`; the chain's refusal: its status, dag-cbor `{code, reason}` |
| request `POST /txstatus/make2`, role anyone, checks `txstatus.admits`; handler `txstatus.make2` | the body dag-cbor `{beefs: [bytes]}`; the handler calls `chain.follow` with the object each makes, in order, a later one checked over the earlier ones' halves; all of them land with the step's one write or none does | `200` dag-cbor `{answers: [{txid: <hex>} \| {refused: {status, code, reason}}]}` |
| request `POST /txstatus/makefail`, role anyone, checks `txstatus.admits`; handler `txstatus.makefail` | the handler calls `chain.follow` with the object the body (the BEEF's bytes) makes, then fails: the failed step lands nothing, in the chain neither (`chain.drop`) | the failed step's answer |
| read `GET /txstatus/tx/<txid hex>`, role anyone, handler `txstatus.read` | reads this instance's own latest `txstatus/tx/<txid>`, `chain/tx/<txid>` and `txstatus/status/<txid>` | `200` dag-cbor `{txid, submitted: bool, followed: "beef" \| "zero" \| "other" \| null, heard: text \| null}`: `followed` what the follow fact's latest record is as `facts` hands it (the BEEF object of a typed statement: "beef"; the zero hash: "zero"), `heard` what the `status` class recorded last; `404` `{txid, error}` when it holds none |
| request `POST /txstatus/say`, role anyone, checks `txstatus.admits`; handler `txstatus.say` | the body dag-cbor `{name, value}`, `name` under `txstatus/`. The handler emits the fact `<name>` `{value}` | `200` dag-cbor `{fact: <name>}`; `400` `{error}` (a name not under `txstatus/`; nothing emitted); `400 ERR_EMPTY` (empty body) |
| request `POST /txstatus/peek`, role anyone, checks `txstatus.peeks`; handler `txstatus.peeked` | the body dag-cbor `{source: "chain", name: <a chain fact name>}`. The check reads `events {source, name, latest: true}` (the one read with a source: the host notes it as a condition of the commit) and passes `{source, name, version, cid, record}` on (the handler's `passed[0]`; the door's `passed`). The handler emits the fact `txstatus/peeked/<source>/<name>` with those five fields | `200` dag-cbor `{fact: "txstatus/peeked/<source>/<name>", version: <bytes>}`; refused in the admitting call `404 ERR_NO_FACT` (the source holds no such fact), `404 ERR_NO_SOURCE` (the read failed: a source other than `chain`, or the host serves no chain; reason the import's error), `400 ERR_PEEK_BODY` |
| read `GET /txstatus/peeked/<source>/<name>`, role anyone, handler `txstatus.peekedRead` | reads this instance's own latest `txstatus/peeked/<source>/<name>` | `200` dag-cbor `{source, name, version, cid, record}`; `404` `{error}` when it holds none |

## Driving the peek (Go)

Boot an instance from this folder on a host with a chain; POST `/txstatus/peek` with `{source:
"chain", name: "chain/header/0000000000"}`; GET `/txstatus/peeked/chain/chain/header/0000000000`
answers the header's record and its version (gohost/host TestBlock0BySource). The read is a condition
of the commit: a newer version of the fact written between the peek's admitting call and its write
refuses the write, and the call made again records the newer version.

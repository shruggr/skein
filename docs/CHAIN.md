# The chain

The chain is part of the host interface. The host holds the chain's data (headers, transactions,
proofs) and runs the chain's rules as a wasm module, the chain module. An instance never reads the chain
area's records: it hands the chain a transaction (a BEEF), a proof or a header and gets an answer.
What an instance holds of the chain is the CHAIN APP's: an ordinary app (app name `chain`, repo
skein-chain) installed in every instance that submits transactions. This file describes
the interface from an app's side and from the host's.

Terms used here: a **BEEF** is a transaction with its ancestry and merkle proofs (BRC-62, BRC-95,
BRC-96, BRC-233 forms); a **BUMP** is a merkle path (BRC-74).

## The one host function

The kernel asks the chain through one host function, `chain.check`, with one of three submissions:

- `{beef: <BEEF object>}`: check this transaction (SPV against our headers, and its scripts) and work
  out what the chain would record for it. Pass `{txid}`.
- `{proof: {txid, bump: <BUMP object>}}`: check this proof of a transaction the chain holds. Pass
  `{txid, height}` only for a proof whose root is the root of our header at its height.
- `{header: <80 bytes>}`: check this header. Pass `{height}` only when it is our best chain's header at
  that height.

The answer is `{pass}` or `{refused}`. With a pass, the host also keeps the chain's **half** with the
call: the chain records it would write and the chain versions it read. The chain writes nothing and
reserves nothing when it answers. The half is written **with the step of the call that asked**, in the
same write, or not at all. If another write changed a version the half read, the write is refused and
the call runs again, and this time the chain answers with what it now holds.
<!-- kernel-zig/src/scheduler.zig chainOne, cSubmit, hSubmit; gohost/chain/service.go Check -->

The chain refuses a BEEF with two spends of one output (`ERR_CONFLICT`), and a BEEF any unproven
transaction of which (held already or new) spends an output whose proven spender it holds
(`ERR_SPENT`). Two BEEFs spending one output that neither proves both land: the chain records
both and the one that is mined decides.

## The chain's facts

The chain module states these facts in the chain area (never an instance's); each value is a CID, and
every version is kept:

| fact | value |
|---|---|
| `chain/header/hash/<hash>`, `chain/header/root/<root>` | the header's block (`bitcoin-block`) |
| `chain/header/height/<n>` | each version the header our best chain had there when stated; the `bitcoin-block` zero hash above a shorter branch's tip |
| `chain/tip` | the record `{height, hash}` |
| `chain/proof/root/<root>/<txid>` | the BUMP record of a well-formed path covering a held transaction, under its own root |
| `chain/proof/tx/<txid>` | each version a proof given for the transaction: its BUMP record, which carries its root and height |
| `chain/spend/<txid>.<vout>` | each version a transaction spending that output (`bitcoin-tx` CID), stated when a proof of it is stored |

The chain area holds four things: the headers (the one our best chain has at each height), the
transactions (`bitcoin-tx` blocks, never facts), the proofs (each with its merkle root) and the spends.
A proof is stored when it is given, whatever our headers say: under its root, as a new version of
`chain/proof/tx/<txid>`, and with a new version of `chain/spend/<txid>.<vout>` for each output the
transaction spends. Nothing is stored about which proofs count. A transaction is PROVEN while some
stored proof of it has the root of our header at that proof's height: a comparison every reader makes
(the module's reads, `bump`, `spendBeef`). A spend counts while its spender is proven by that same
comparison. A header write states headers and the tip only: a reorg changes which proofs count by
changing the header, and writes nothing about proofs or spends. Proof facts and spend facts are never
zeroed; a ZERO HASH (a codec's CID with an all-zero digest: "nothing is there now") is used only above
a shorter branch's tip.
<!-- skein-sdk chain/src/facts.zig, chain/src/module.zig; gohost/chain/facts.go -->

## The chain app

The chain app is the only holder of the kernel service `chain` in an image (its manifest asks
`"services": ["chain"]`; the image's install grants it). Every other app reaches the chain through it.

The chain service has submit. That is the one and only call. When an instance submits a BEEF and the
chain passes it, the instance announces each transaction of the BEEF on its chain, with the raw
transaction as the body. Every later update to that transaction flows back into the instance, into
the routes built to handle those updates. From an instance's standpoint, that is all there is: there
is no separate follow.

The chain app's facts in an instance, each stated only when it changes:

| fact | content |
|---|---|
| `chain/tx/<txid hex>` | the transaction (its `bitcoin-tx` block); the `bitcoin-tx` zero hash when it was rejected; the transaction again when a later proof shows the rejection wrong |
| `chain/proof/<txid hex>` | the BUMP (its record's ID, as the BUMP type stores it); the `dag-cbor` zero hash when its block is no longer on our best chain (the transaction stays) |
| `chain/root/<root hex>` | the transactions proven under that merkle root, their `bitcoin-tx` IDs (never cleaned up) |
| `chain/height/<n>` | the merkle roots our best chain has had at height `n` (ten digits), as this instance learnt them |
| `chain/spend/<txid hex>.<vout>` | the proven transaction spending that output, its `bitcoin-tx` ID; its zero hash when that spender's block is no longer on our best chain |

### A passing submit

The chain app's function `chain.beef` hands a BEEF to the chain:

- as a route CHECK: another app's request row names the BEEF type (`"type": "<beef.wasm's CID>"`) and
  `chain.beef` among its checks. The checks after it and the handler get the BEEF object as `body`,
  and `passed` holds the chain's pass `{txid}`.
- from a STEP: another app's step calls the same function, `call("chain.beef", {body: <BEEF
  object>})`, and gets `{pass: {txid}}` or `{response}` (the standard error).

On the chain's pass, in the same write as the chain's part, the kernel states `<calling app>/tx/<txid>`
= the transaction's `bitcoin-tx` block for EVERY raw transaction of the BEEF, when that changes — the
chain app's `chain/tx/<txid>`. From a check the admitting step states it; from a step that step states
it (the kernel takes the bytes from the BEEF object, puts the block if not held, and states the fact).
A step that fails lands nothing, in the chain neither.

A txid-only entry of a BEEF names a transaction this instance holds (its own `chain/tx/<txid>`, not
zeros); any other is refused before the chain is asked, with the chain's own refusal: `409 ERR_HELD`,
`UnknownTxidOnly: …`.

An app hears the chain app's facts like any fact: `on("chain/tx/<txid hex>", "<class>")` (or
`chain/proof/…`, `chain/spend/…`) starts a thread of that class on each later version. A BEEF is built
from what the instance holds where one is needed (the SDK's `held.beefOf`: the transaction with its
BUMP, or unproven with its parents back to proven ones); none is stored.

### The chain's messages

The host brings the chain's news to each instance holding the transaction as requests to the chain
app's four prefix rows. Each path may carry an optional version part, `/<v>`, which the chain app does
not read:

| row | role, type, check → handler | what the handler states |
|---|---|---|
| `POST /chain/proof/<txid>[/<v>]` | anyone, BUMP type, `chain.proof` → `chain.proven` | `chain/proof/<txid>` = the BUMP; `chain/tx/<txid>` again over zeros; `chain/root/<root>` and `chain/height/<n>` |
| `POST /chain/header/<n>[/<v>]` | anyone, header type, `chain.header` → `chain.headed` | the check passes only our best chain's header, `{height}`. At that height: `chain/height/<n>` = its root; the proofs under the height's other roots zeroed, with the spends naming those transactions; the proofs under its root stated again. The tip's header (our best chain has no header at `n` now): each proof under the height asked of the chain again, a refused one zeroed with its spends |
| `POST /chain/spend/<txid>.<vout>[/<v>]` | anyone, BEEF type, `chain.spend` → `chain.spent` | `chain/spend/<txid>.<vout>` = the spender's ID, and the spender's `chain/root/<root>` and `chain/height/<n>` (the check refuses `422` a subject that does not spend that output) |
| `POST /chain/rejected/<txid>` | `chain.status`, `chain.rejection` → `chain.rejected` | `chain/tx/<txid>` = zeros, unless it is zeros already or the instance holds its proof |

Each check submits to the chain itself (the proof, the header, the spender's proof), so nothing the
host says is trusted. A message that changes nothing for the instance (a transaction it does not
hold, a proof, spend, header or rejection it has already stated, under any `/<v>`) commits nothing:
its check answers 200 with no body, from the same code its handler states by. A later proof restores
a zeroed `chain/tx`.

A header message is the only reorg news: the chain-status service sends one when a
`chain/header/height/<n>` of the chain is replaced, to every instance holding a root at that height
(`chain/height/<n>`). Whether a proof is still on our best chain is decided by the chain (the header's
root, or the chain asked again about the proof the instance holds), never by comparing heights alone.
For a spend whose spender's proof the instance does not hold, the spend message's BEEF is reached by
the walk (fact → step → its thread's admitting step → the request) and its BUMP asked of the chain
again.
<!-- skein-chain src/main.zig, etc/app.json -->

### `submit`

`submit(input)` is the SDK call (`s.submit`, `c.submit` on a `Step`, `Check` or `Call`); `input` is
`.{ .beef = <object> }`, `.{ .proof = .{ .txid, .bump } }` or `.{ .header = <80 bytes> }`. It answers
`.pass` (`sk.Passed` `{txid?, height?}`) or `.refused`, the chain's refusal as it is (`{status, code?,
reason}`: `ERR_BEEF`, `ERR_PROOF`, `ERR_HEADER`, `ERR_CONFLICT`, …). Only an app holding the `chain`
service may submit — the chain app. A `{beef}` pass, from a check or a step, records the BEEF's
transactions (above); a `{proof}` or `{header}` pass states nothing by itself. A later submission in the same call is checked over the call's earlier halves. A read row
cannot submit.
<!-- skein-sdk lib/thread.zig Submission, Passed -->

## The types

The BEEF, the BUMP and the header are request types by hash (MODEL.md), built by the SDK (`zig build
beef`, `bump`, `header`) and carried in the chain app's `bin/`:

- the **BEEF type** maps a body's bytes into the envelope `{form, beef, txid, subject?}` (the request's
  stored body) and blocks: the pointer record, each transaction once, the merkle nodes of every BUMP. It
  refuses bytes that are no BEEF, or not its canonical writing (`400 ERR_BEEF`). Its `hydrate` gives the
  **BEEF object** `{form, txid, version, txs, marks, bumps, subject?, vout?}` and as `ids` the pointer
  record, each raw transaction's ID, then each BUMP's root (its `bitcoin-tx` CID), in BUMP order. A
  transaction and a root share the format; they are told apart by position (the transactions are the
  object's `txs`, the roots its `bumps`), and by the block (a 64-byte `bitcoin-tx` block is a merkle
  node). The object is defined once, in the SDK's `chain` package
  (`chain.record.Object`: `fromWire`, `wire`, `parse`, `txid`).
- the **BUMP type** maps a BRC-74 path into its BUMP record and nodes (`400 ERR_PROOF` for a path that
  is none); its `ids` are the BUMP record and its root;
- the **header type** maps the 80 bytes into one `bitcoin-block` block (`400 ERR_HEADER` for anything
  else); its `ids` are the header and its merkle root.
<!-- skein-sdk types/beef, types/bump, types/header; chain/src/record.zig -->

## Proofs as blocks

The chain keeps merkle proofs as content-addressed blocks: a node is 64 bytes, left ‖ right, stored as a
`bitcoin-tx` block whose CID is its merkle hash. A block's tree is sparse: only the nodes some proof
needs. A BUMP is taken apart into nodes (refused if it disagrees with a node already held); two proofs in
one block share their nodes; a transaction's proof is rebuilt by walking down from the root by its
position (the module's read `bump`).
<!-- skein-sdk chain/src/merkle.zig, chain/src/read.zig -->

## From the host

- **The network.** A new home names its network once (`skein run -network main | test | regtest`): the
  chain writes that network's block 0 as its first header, and from then on the chain's block 0 says
  the home's network.
- **Headers.** `-headers <url>` follows a chaintracks service for new headers, taken by the chain
  directly (`chain.Service.TakeHeaders`). Without it, the chain knows only what it was given.
- **Broadcasting.** `-arc <url>` with `-arc-events <url>`: the broadcaster (`gohost/broadcast`) is told
  every instance's `chain/tx/<txid>` and, when it goes to zeros, `chain/proof/<txid>`; a transaction
  the chain holds unproven, and each unproven ancestor it holds, is posted to an ARC / Arcade
  broadcaster, whose status stream it reads. A merkle path is offered to the chain directly
  (`OfferProof`); the chain save that makes the transaction proven (the proof stored, or the header its
  root is) settles the row.
- **The chain module.** `gohost/chainwasm` is the committed build of the chain module
  (`kernel-zig/src/chain_module.zig` over skein-sdk `chain`); `gohost/chain` runs it, keeps the header
  memory and writes the chain's records with the step that carries them.
- **The chain-status service.** `gohost/chain/status` is told the chain's saves and brings each message
  to the instances concerned (`store.Engine.Holders`). A header (a `chain/header/height/<n>` stated)
  goes to the instances holding a root at that height (`chain/height/<n>`), its body the header now
  best at that height, or the tip's when a heavier branch shorter than ours left none there. For each
  transaction a save makes proven (a proof stored, or the header its root is; asked of the chain after
  the save landed: `chain.Service.ProvenBy`), a proof goes to the instances holding the transaction
  (`chain/tx/<txid>`), its body the BUMP, and a spend to the instances holding each transaction whose
  output it spends, its body the spender's BEEF. A rejection (below) goes as it is. `<v>` is
  the causing chain fact's version. An instance that records a transaction gets at once what the chain
  already holds of it.
- **Rejections.** A rejection is the broadcaster's word; the chain cannot check it. The broadcaster
  signs it once, with its own service key: the request `POST /chain/rejected/<txid>`, dag-cbor `{txid,
  reason}`, counterparty anyone (the kernel's default door's signature part). The chain-status service
  keeps that request in its own records and hands the same bytes to every instance holding the
  transaction. Each instance decides whom it trusts to say so: its row asks the role `chain.status`,
  which the host grants to the broadcaster's key when it makes the instance (root grants it to any
  other; for an instance made before, see HOST.md). An instance takes a rejection once: a copy again is
  `409 ERR_REPLAYED`.
  Any answer of the instance ends its delivery, a refusal too. An instance that is stopped gets it at
  its start; what a crash of the host left is delivered at the host's next start; an instance that
  records the transaction later is handed the latest one kept.
<!-- gohost/host/host.go; gohost/hostflags/hostflags.go; gohost/chain/status/status.go;
gohost/chain/status/rejection.go; gohost/host/reject.go -->

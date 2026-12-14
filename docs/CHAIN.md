# The chain

The chain is part of the host interface. The host holds the chain's data (headers, transactions,
proofs) and runs the chain's rules as a wasm module, the chain module. An instance never reads the chain
area's records directly for its own state: it hands the chain a transaction (a BEEF), a proof or a
header and gets an answer. What an instance follows is the CHAIN APP's: an ordinary app (app name
`chain`, repo skein-chain) installed in every instance that follows transactions. This file describes
the interface from an app's side and from the host's.

Terms used here: a **BEEF** is a transaction with its ancestry and merkle proofs (BRC-62, BRC-95,
BRC-96, BRC-233 forms); a **BUMP** is a merkle path (BRC-74).

## The one host function

The kernel asks the chain through one host function, `chain.check`, with one of three submissions:

- `{beef: <BEEF object>}`: check this transaction (SPV against our headers, and its scripts) and work
  out what the chain would record for it. Pass `{txid}`.
- `{proof: {txid, bump: <BUMP object>}}`: check this proof of a transaction the chain holds. Pass
  `{txid, height}` only for a proof the chain holds proven on our best chain.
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
| `chain/header/height/<n>` | our best chain's header there; the `bitcoin-block` zero hash above a shorter branch's tip |
| `chain/tip` | the record `{height, hash}` |
| `chain/proof/root/<root>/<txid>` | the BUMP record of a well-formed path covering a held transaction, under its own root |
| `chain/proof/tx/<txid>` | the BUMP record proving it on our best chain; the `dag-cbor` zero hash when that proof is no longer on it |
| `chain/spend/<txid>.<vout>` | the proven spender (`bitcoin-tx` CID); the `bitcoin-tx` zero hash when its proof is no longer on our best chain |

A ZERO HASH is a codec's CID with an all-zero digest: "nothing is there now". A transaction is a
`bitcoin-tx` block, never a fact. A proof is recorded under its own root whatever our headers say;
`chain/proof/tx` and the spends it proves are stated when that root is our best chain's, at once or by
the headers that make it so. A reorg restates the replaced heights and zeroes the proofs and spends
proven only under a replaced root. A proof recorded while a header write is being made (between its
reads and its write) is stated by that write's FOLLOW-ON: the host keeps a note with the header write
(the roots it replaced and took) and, once it has landed, reads the proofs under those roots again and
states what the header write states for them, deleting the note in the same write; a follow-on that
fails stays owed and is written before the next header write, or at the next start.
<!-- skein-sdk chain/src/facts.zig, chain/src/module.zig; gohost/chain/facts.go -->

## The chain app

The chain app is the only holder of the kernel service `chain` in an image (its manifest asks
`"services": ["chain"]`; the image's install grants it). Every other app reaches the chain through it.
Its facts in a following instance:

- `chain/tx/<txid hex>` (display order): the instance follows the transaction. Its value is a BEEF of
  the transaction, typed with the BEEF type, or the `dag-cbor` zero hash (rejected, or the proof its
  first statement carried is not on the active chain).
- `chain/spend/<txid hex>.<vout>`: the proven transaction spending that output, its `bitcoin-tx` ID;
  its zero hash when that spender's proof is not on the active chain.

### Following a transaction

ONE piece of the chain app hands a BEEF to the chain, two ways:

- as a route CHECK, `chain.beef`: another app's request row names it among its checks. The row names
  the BEEF type (`"type": "<beef.wasm's CID>"`); a row that names no type is a wiring fault (`500
  ERR_CHECK`, "the row names no type"). On a pass, the ADMITTING step states `chain/tx/<txid>` — the
  request's stored body, typed BEEF — when the instance does not follow it yet. The checks after it and
  the handler get the BEEF object as `body`, and `passed` holds the chain's pass `{txid}`.
- as a CALL FUNCTION, `chain.follow` (interface `chain/1`), from another app's step: `call("chain.follow",
  {beef: <BEEF object>})` answers `{pass: {txid}}` or `{refused}`, and on a pass the call states
  `chain/tx/<txid>`, the object typed BEEF, when not followed yet. The chain's half rides the step's
  write; a step that fails lands nothing, in the chain neither.

Either way the fact is the same: same name, same typed content. An app hears it like any fact:
`on("chain/tx/<txid hex>", "<class>")` starts a thread of that class on each later version; `facts`
hands a typed statement as the BEEF object and a zero hash as no record.

### The chain's messages

The host brings the chain's news to each follower as requests to the chain app's four prefix rows. Each
path may carry an optional version part, `/<v>`, which the chain app does not read:

| row | role, type, check → handler | what the handler states |
|---|---|---|
| `POST /chain/proof/<txid>[/<v>]` | anyone, BUMP type, `chain.proof` → `chain.proven` | `chain/tx/<txid>` = the transaction's BEEF with this BUMP (its bytes from the first statement) |
| `POST /chain/stale/<txid>[/<v>]` | anyone, header type, `chain.stale` → `chain.unproven` | the proofs the instance holds asked of the chain again (below): `chain/tx/<txid>` restated when its proof is refused — ZEROS when its first statement already carried a proof, else the first statement again; each `chain/spend/…` whose spender's proof is refused, zeros; a proof still on the active chain, nothing |
| `POST /chain/spend/<txid>.<vout>[/<v>]` | anyone, BEEF type, `chain.spend` → `chain.spent` | `chain/spend/<txid>.<vout>` = the spender's ID (the check refuses `422` a subject that does not spend that output) |
| `POST /chain/rejected/<txid>` | `chain.status`, no check → `chain.rejected` | `chain/tx/<txid>` = zeros, unless it holds a BEEF carrying the transaction's BUMP, or zeros already |

Each check submits to the chain itself (the proof, the header, the spender's proof), so nothing the
host says is trusted. A message for a transaction the instance does not follow states nothing; the
request still lands as a step. A later proof restores a zeroed fact.

A STALE PROOF is decided by asking the chain about the proof the instance holds, never by comparing
heights or roots. The stale message's header, which `chain.stale` checks is on our best chain, only
triggers the re-check. `chain.unproven` hands the chain (`submit`, `{proof}`, as `chain.proof` does)
the BUMP of the latest `chain/tx/<txid>` BEEF, and the spender's BUMP of each `chain/spend/…` this
transaction made (the spend message's BEEF, by the walk: fact → step → its thread's admitting step →
the request). The chain passes a proof only on our best chain: a pass means it is still on the active
chain and nothing is stated; a refusal is the chain's answer, writes nothing and fails nothing, and
the handler restates.
<!-- skein-chain src/main.zig, etc/app.json -->

### `submit`

`submit(input)` is the SDK call (`s.submit`, `c.submit` on a `Step`, `Check` or `Call`); `input` is
`.{ .beef = <object> }`, `.{ .proof = .{ .txid, .bump } }` or `.{ .header = <80 bytes> }`. It answers
`.pass` (`sk.Passed` `{txid?, height?}`) or `.refused`, the chain's refusal as it is (`{status, code?,
reason}`: `ERR_BEEF`, `ERR_PROOF`, `ERR_HEADER`, `ERR_CONFLICT`, …). Only an app holding the `chain`
service may submit — the chain app. A step's submit states nothing; a check's `{beef}` pass is the
follow above. A later submission in the same call is checked over the call's earlier halves. A read row
cannot submit.
<!-- skein-sdk lib/thread.zig Submission, Passed -->

## The types

The BEEF, the BUMP and the header are request types by hash (MODEL.md), built by the SDK (`zig build
beef`, `bump`, `header`) and carried in the chain app's `bin/`:

- the **BEEF type** maps a body's bytes into the envelope `{form, beef, txid, subject?}` (the request's
  stored body) and blocks: the pointer record, each transaction once, the merkle nodes of every BUMP. It
  refuses bytes that are no BEEF, or not its canonical writing (`400 ERR_BEEF`). Its `hydrate` gives the
  **BEEF object** `{form, txid, version, txs, marks, bumps, subject?, vout?}` and as `ids` the pointer
  record and each transaction's ID. The object is defined once, in the SDK's `chain` package
  (`chain.record.Object`: `fromWire`, `wire`, `parse`, `txid`).
- the **BUMP type** maps a BRC-74 path into its BUMP record and nodes (`400 ERR_PROOF` for a path that
  is none);
- the **header type** maps the 80 bytes (`400 ERR_HEADER` for anything else).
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
  every instance's follow fact; a transaction the chain holds unproven, and each unproven ancestor it
  holds, is posted to an ARC / Arcade broadcaster, whose status stream it reads. A merkle path is
  offered to the chain directly (`OfferProof`); the chain's `chain/proof/tx/<txid>` settles the row.
- **The chain module.** `gohost/chainwasm` is the committed build of the chain module
  (`kernel-zig/src/chain_module.zig` over skein-sdk `chain`); `gohost/chain` runs it, keeps the header
  memory and writes the chain's records with the step that carries them.
- **The chain-status service.** `gohost/chain/status` is told the chain's saves and brings each message
  to the instances concerned (`store.Engine.Holders`): a proof (`chain/proof/tx/<txid>` stated) to the
  transaction's followers, its body the BUMP; a stale proof (a `chain/header/height/<n>` replaced: each
  transaction proven under the old root) to its followers and the holders of a spend of one of its
  inputs, its body a header on the active chain — the one now best at that height, or the tip's when a
  heavier branch shorter than ours left none there; a spend (`chain/spend/<txid>.<vout>` stated) to the
  followers of txid, its body the spender's BEEF; a rejection statement (below) as it is. `<v>` is the
  causing chain fact's version. An instance that begins following a transaction gets at once what the
  chain already holds of it.
- **The `chain` instance and rejections.** A new home also makes an instance with the handle `chain`,
  born unclaimed like the host instance, from an image installing the chain app and the signer app with
  one row of its own: `POST /chain/reject` (role `chain.status`, granted at its make to the
  broadcaster's own service key; handler `chain.reject`). The broadcaster's rejection `{txid, reason}`
  comes there signed; the chain app makes it ONE statement — the request `POST /chain/rejected/<txid>`,
  signed through the signer app with the instance's key, counterparty anyone (the kernel's default
  door's signature part) — and states it as `chain/rejected/<txid>`. The service hands that record to
  every follower; each make grants `chain.status` to the `chain` instance's key, so the followers'
  row takes it, once per follower (a copy again is `409 ERR_REPLAYED`).
<!-- gohost/host/host.go; gohost/hostflags/hostflags.go; gohost/chain/status/status.go;
gohost/host/chaininst.go; gohost/chainimage -->

## Subject to change

These are built and work as described, and are not settled:

- **`chain` as a source.** A check or a read may look up the chain's own facts with
  `facts({..., source: "chain"})`, and an app may subscribe an event row to a chain fact. A step may
  not. Rows from the chain carry `version`
  as the chain's opaque bytes and no `id`; a version that is a zero hash has `record` null.
  <!-- kernel-zig/src/program.zig; skein-sdk lib/sk.zig sourceQuery -->


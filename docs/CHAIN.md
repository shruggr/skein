# The chain

The chain is part of the host interface. The host holds the chain's data (headers, transactions,
proofs) and runs the chain's rules as a wasm module. An instance never reads the chain: it hands a BEEF
to the chain and gets an answer, and later statuses arrive with their proof. This file describes the
interface from an app's side and from the host's.

Terms used here: a **BEEF** is a transaction with its ancestry and merkle proofs (BRC-62, BRC-95,
BRC-96, BRC-233 forms); a **BUMP** is a merkle path (BRC-74).

## The one host function

The kernel asks the chain through one host function, `chain.check`:

- `{beef}`: check this BEEF object and work out what the chain would record for it;
- `{reject}`: the chain instance's rejection (below).

The answer is `{pass}` or `{refused}`. With a pass, the host also keeps the chain's **half** with the
call: the chain records it would write and the chain versions it read. The chain writes nothing and
reserves nothing when it answers. The half is written **with the step of the call that asked**, in the
same write, or not at all. If another instance spent one of the inputs first, a version the half read
has changed: the write is refused and the call runs again, and this time the chain answers with what
it now holds.
<!-- kernel-zig/README.md:68-88; gohost/kernel/kernel.go Peers.ChainCheck -->

Submitting is following. The step that carries a passed BEEF states the **follow fact**
`kernel/chain/tx/<txid hex>` (display order) when the instance does not follow that transaction yet.
Several instances may follow one transaction.

## From an app

An app that hands BEEFs to the chain holds the kernel service `chain`: its manifest says
`"services": ["chain"]` and root approves it at install (the image's install does this).
<!-- kernel-zig/src/grants.zig services_known; kernel-zig/test/call/txstatus/etc/app.json -->

### The BEEF object

The chain takes a BEEF as an object, never as bytes. The **BEEF object** is the BEEF with its pieces
resolved: `{form, txid, version, txs, marks, bumps: [{height, levels}], subject?, vout?}`, `txs` each
transaction's bytes (a txid-only entry stays a link). It is defined once, in the SDK's `chain`
package (`chain.record.Object`): `Object.fromWire(a, bytes)` makes it from a BEEF's bytes (or gives the
BEEF type's refusal), `o.wire(a)` gives the bytes back, `o.parse(a)` the parsed BEEF, `o.txid(a)`.
<!-- skein-sdk chain/src/record.zig Object, objectOf, wireOfObject, parseObject -->

### The BEEF type

The BEEF is one of the request types by hash (MODEL.md): the SDK builds the type module `beef.wasm`
(`zig build beef`; its name, the CID, as the module `beef_name`). Its `map` takes a body's bytes apart:
the envelope `{beef, txid, …}` as the request's stored body, and as blocks the pointer record, each
transaction once and the merkle nodes of every BUMP. It refuses bytes that are no BEEF
(`400 ERR_BEEF`, "not a BEEF: …") and bytes that are not the BEEF's canonical writing. Its `hydrate`
gives back the bytes as sent, the BEEF object, and the pointer record's ID. An app that takes BEEFs
carries `bin/beef.wasm` and names it in its manifest's `types`.

The pointer record states what the bytes state: the BEEF's version and form, its entries, and each
BUMP's height, root and levels. It states nothing the chain decides; which transactions a BUMP proves
is worked out by the chain under its own root check and stated as the chain's proof facts.
<!-- skein-sdk types/beef/beef.zig; chain/src/record.zig take, storedOf, pointerRecord -->

### `submit`

`submit(object)` is the SDK call (`s.submit`, `c.submit` on a `Step`, `Check` or `Call`); `object` is
a BEEF object (`chain.record.Object`, or its value). It answers:

- `.pass`: `{txid, version, status}`, the transaction's txid (32 bytes), the version of the chain's
  record for it and its status word after the BEEF (`pending`, `mined`, …); or
- `.refused`: the chain's refusal as it is, `{status, code?, reason}` (for example `ERR_SPENT`,
  `ERR_HELD`, `ERR_BEEF`).

A step, a check and the functions they call in-VM may submit any number of times. A later BEEF in the
same call is checked over the call's earlier halves, so it may spend what an earlier one carried. From
a step, the half rides that step's write; from a check, it rides the admitting step's write. A step that
submits and then fails lands nothing, in the chain neither. A read row cannot submit.
<!-- skein-sdk lib/thread.zig Step.submit, objectBytes; kernel-zig/test/call/txstatus /txstatus/make -->

### `kernel.beef` as a row's check

A request row may name the kernel's own check `kernel.beef` among its checks. The row names the BEEF
type (`"type": "<beef.wasm's CID>"`): the type maps the body at entry, so a body that is no BEEF is
refused there, before any check. `kernel.beef` hands the chain the request's BEEF object, exactly as
`submit` does. One BEEF per request. A refusal from the chain is the request's refusal. Wiring faults
(the row names no type, the row's app does not hold `chain`, the host has no chain) are
`500 ERR_CHECK`.

When it passes, the checks after it and the handler get `body` = the BEEF object (the type's
hydrate), its `ids` the pointer record's. Read it with `chain.record.Object`: `o.wire(a)` is the BEEF
exactly as sent. Its entry in `passed` is the chain's pass: `sk.Passed.of(req.passed[i])` gives
`{txid, version, status}`, as `submit` answers.

The instance keeps the BEEF taken apart, never whole: each transaction once, by its txid; the merkle
nodes its BUMPs reveal, each once; and the pointer record that links them. The object the checks and
the handler get is rebuilt from those pieces each time; nothing is stored again for it. The chain,
given the object, arrives at the same pieces as the type's map.
<!-- kernel-zig/src/scheduler.zig chainCheck, checkArg; kernel-zig/test/call/beefsdk (a check and a
handler written with the SDK) -->

### Hearing statuses

Every change of a followed transaction's status arrives at the instance with its proof. The kernel
checks it itself: a `mined` status against its BUMP and header, a `lost` status against the winning
transaction's proof, an output spent against the spender. What no proof can say (`rejected`, a reorg
sending it back to `pending`, an output's spend rolled back) is the chain's word. A status is taken only
when it is newer than what the follow fact holds; it becomes one step, `kernel.chain`, that states the
follow fact's next version:

```
kernel/chain/tx/<txid hex>  {txid, version, status, outputs?: {"<vout>": {state, version, by?}}, last?}
```

An app hears it like any fact: `on("kernel/chain/tx/<txid hex>", "<class>")` starts a thread of that
class on each later version. Or it looks the fact up with `facts`.

The instance keeps a status as links, not as the answer it arrived in. Each piece is kept once, under
the chain area's own CIDs: the transaction, the chain's status record and what that record links (for
`mined`: the proof record, the merkle nodes, the header record and the header; a spender when the
record names one). The follow fact's `last` links the chain's status record: an ID the app may pass
back, not open. An app cannot today get a status's transaction or proof as bytes.
<!-- kernel-zig/src/chain_status.zig:1-26, :272; gohost/chain/status/status.go:1-30 -->

The statuses the chain gives a transaction are `pending`, `mined`, `lost` and `rejected`; an output is
`spent` or `rolledBack`. These are the chain's own facts (`chain/tx/<txid>`, `chain/output/<txid>.<vout>`,
names in skein-sdk `chain/src/facts.zig:1-30`), held by the host, not by the instance.

## Proofs as blocks

The chain keeps merkle proofs as content-addressed blocks: a node is 64 bytes, left ‖ right, stored as a
`bitcoin-tx` block whose CID is its merkle hash. A block's tree is sparse: only the nodes some proof
needs. A BUMP is taken apart into nodes (refused if it disagrees with a node already held); two proofs in
one block share their nodes; a transaction's proof is rebuilt by walking down from the root by its
position. The fact `chain/proof/<root>/<txid>` `{offset, depth, root}` says where a transaction sits
under a root. A BUMP whose root is not our header's at that height is refused.
<!-- skein-sdk chain/src/merkle.zig, chain/src/read.zig:187-205, chain/src/facts.zig:27, chain/src/module.zig:940 -->

## From the host

- **The network.** A new home names its network once (`skein run -network main | test | regtest`): the
  chain writes that network's block 0 as its first header, and from then on the chain's block 0 says
  the home's network.
- **Headers.** `-headers <url>` follows a chaintracks service for new headers. Without it, the chain
  knows only what it was given.
- **Broadcasting.** `-arc <url>` with `-arc-events <url>` sends every transaction the chain holds
  unproven to an ARC / Arcade broadcaster and reads its status stream. Without them, nothing is sent.
- **The chain module.** `gohost/chainwasm` is the committed build of the chain module
  (`kernel-zig/src/chain_module.zig` over skein-sdk `chain`); `gohost/chain` runs it, keeps the header
  memory and writes the chain's records with the step that carries them.
- **The status service.** `gohost/chain/status` delivers each followed transaction's status to each
  follower as the arrival `{answer: {from: "chain", name: "kernel/chain/tx/<txid hex>", body}}`. It
  hands the chain's latest version; the kernel refuses one that is not newer (`409 ERR_NOT_NEWER`), so a
  delivery too many costs one refused call.
<!-- gohost/host/host.go:52-62; gohost/hostflags/hostflags.go:81-115; gohost/chain/status/status.go:1-30 -->

## Subject to change

These are built and work as described, and are not settled:

- **The chain instance and `kernel.reject`.** A new home also makes an instance with the handle
  `chain`, born unclaimed like the host instance. Its row `POST /kernel/reject` (role `chain.status`,
  granted at the make to the broadcaster's own service key) is the only place the kernel honours
  `kernel.reject`: a signed rejection of a transaction, recorded as the chain's word.
  <!-- gohost/host/chaininst.go:1-20; kernel-zig/src/dispatch.zig:161-171 -->
- **`chain` as a source.** A check or a read may look up the chain's own facts with
  `facts({..., source: "chain"})`, and an app may subscribe an event row to a chain fact. A step may
  not. Rows from the chain carry `version` as the chain's opaque bytes and no `id`.
  <!-- kernel-zig/src/program.zig:150-186; skein-sdk lib/sk.zig sourceQuery -->

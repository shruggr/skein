# Skein as a virtual machine

The machine as built at log format 8. `ARCH.md` is the one-page picture,
`MESSAGES.md` the wire. (The v1 model this replaced is
historical.)

## One sentence

A skein instance is a deterministic virtual machine: its storage is a
content-addressed graph, its programs execute inside it over an immutable
filesystem, its only inputs are an ordered log of entries (packages as received), and
its only outputs are messages and events (a broadcast, or any name a host wires, #119). A host feeds it inputs and carries out its
outputs; nothing the host does is part of the machine's state.

## The correction this version makes

The first draft of this model recorded every effect's *output* (a shell's
stdout, every resulting tree) and called that deterministic because replay
could read the recordings. That was event sourcing, not determinism: it made
wasm pointless (the host did the work) and grew the store with every
command. The model now is that **programs execute inside the machine,
deterministically, so their outputs are recomputable and are not stored.**
Only what is truly non-deterministic is recorded as input.

## Records

Everything durable is a **record**: one IPLD object identified by its CID.
(IPLD calls these blocks; that word is avoided here because of Bitcoin
blocks.) Two families:

- **Skein records**: dag-cbor maps under CIDv1 (dag-cbor, sha2-256). Origins
  and updates, chains and tips: a pointer to an origin
  means "as it is now", a pointer to an update means "exactly this version",
  and the tip index is a rebuildable local convenience.
- **Filesystem records**: git-shaped objects — a blob is a git blob object, a
  tree is a git tree object — under CIDv1 with the `git-raw` codec and a sha1
  multihash, so a tree's CID *is* its git object id. A directory scanned into
  skein hashes identically to `git write-tree`; gib and real repositories
  need no translation. (UnixFS would have given IPFS-tooling interop instead;
  git interop was chosen.)

A record is stored once however many instances or trees reference it.

## The filesystem

The filesystem is part of the store. A working directory is a tree CID. A
program sees it through a Unix interface (below) but can never mutate a
record: writes build new blobs and new trees in memory, and a command's
result is a new root CID. Before/after trees are what the graph records; the
patch between them is derivable, exactly as a git commit is.

Anything outside the tree — the host's real filesystem, the network — is not
machine state and is unreachable from inside.

### The synthetic object directory

A repository in the tree is an ordinary git repository: `git` (real git,
compiled to WASI; the shell app's `toolset/README.md`, shruggr/skein-shell) runs in the shell over a project
directory, and its `.git/` — `HEAD`, refs, `index`, `config` — is a set of
ordinary files in the tree. The exception is `.git/objects`. Each loose
object git keeps there is a git object the store already holds natively:
same bytes, same sha1, a git-raw record. Storing git's zlib file of it as a
blob would store everything twice. So the kernel's VFS makes that
directory synthetic (issue #2; Zig kernel only, `kernel-zig/src/objects.zig`
and `vfs.zig`):

- **In the tree**, `<repo>/.git/objects/xx/yyyy…` (any directory `xx` of
  two hex digits directly inside a `.git/objects`, any entry of 38 hex
  digits in it) is a **gitlink**: a tree entry of mode `160000` whose hash
  is the object's own id. The tree names the object and holds none of its
  bytes. This keeps the objects enumerable, so git's abbreviated ids and
  `fsck` work, and reachable from the tree like any other record.
- **A read** (open, stat, read) sees a read-only file: the git-raw record,
  fetched from the store and zlib-framed on the fly as git's loose-object
  format, header `<type> <size>\0` and content. The kernel writes stored
  (uncompressed) deflate blocks: a valid zlib stream, no compression cost,
  the same bytes on every host, and never stored. Opening one for writing
  is EACCES, as with git's own 0444 objects.
- **A write**: git writes `objects/xx/tmp_obj_…` as an ordinary file, then
  links or renames it to its name. At that moment the kernel inflates it,
  checks the header and the sha1 against the name (EIO if they differ, and
  nothing moves), and the file becomes the object. The record goes to the
  store when the run's tree is committed, once (a record the store already
  has is not written again). A file written straight to an object's name
  is checked the same way at commit, and stays an ordinary file if it is
  not that object. An object moved out of the directory becomes an
  ordinary file of its zlib bytes.
- **No packs.** Nothing new may be linked into `.git/objects/pack` (EPERM),
  so `git gc`/`git repack` fail there instead of writing every object again
  as a pack. The git build does no automatic maintenance.

So a repository's commits, trees and blobs are first-class records shared
with everything else. The tree a commit names is the same record as the
project directory's tree in the VFS, minus `.git` (and every subdirectory
is shared outright), so a deployed agent tree *is* its repository's tree.
`kernel-zig/equiv/git.ts` checks this on the Zig kernel: the verbs, the
commit tree against the VFS tree, one record per object and no zlib copy
anywhere, and replay giving the same trees.

### Heads

A **head** is a named pointer to a tree, kept as a chain like any other
instance state: origin `{kind: "head", name}` (so a head is found by encoding
its name), one update per move `{tree, thread, input, at}` naming the tree,
the thread whose step moved it, and the log entry that step processed. Replay
writes the same chain. A name never moved has no chain.

- A head moves only by an explicit act: a program's step calls the `advance`
  import (the tree must be in the store), and the move is written when that
  step ends without error; the step's update lists it (`heads`). Nothing moves
  a head at turn end, and a thread's tree stays private to the thread.
- **Write scope by name** (#77, format 8). A head's name is `<app>/<rest>`
  and its owner is `<app>` (a bare name is its own owner; every head update
  carries `owner`). `advance` succeeds only when the name is in the stepping
  program's write scope: an app's program (its record's `app`, written by the
  install) writes `<app>/…` and nothing else; a program the genesis wired
  (no app record) writes only what the genesis's `scopes` list under its
  name (`{frontdoor: ["frontdoor/"], messagebox: ["mailbox"],
  resolve: ["resolve/"], wallet: ["wallet/"]}` by default; skein 0.6.0 (D8):
  no `chain` — the chain app is an app, never wired at boot; `wallet/` since #79;
  `resolve/` since #87, its records of what it found) — a bare head name, or a
  prefix ending in `/`. An in-VM callee writes in its own scope, not its
  caller's. There are no other grants (#79: the transitional `heads` on
  program records, the alias head `<app>` and the resolve program's
  `peers` scope are gone). Anything else is `advance: <name> is outside the
  write scope of <program>`.
- **Only an installed record has a scope** (K1, enforced). A record's `app`
  and `name` are its own claims, and any step can `put` a program record,
  so the kernel reads a scope from a record only when the owner installed
  that record: a **genesis program** (the genesis's `programs` or
  `middleware`), the **program of a dispatch row** (only the owner's admin
  messages change the table), or one **listed under `programs` in the app
  record at `<app>/app`** for the `app` it names — which writes `<app>/…`
  only (that head is the install's, or the app's own: an app can grant only
  its own scope). Any other record runs — `launch` and `call` take any
  program record (reads are global, holding a CID is the permission) — and
  writes no head: its `advance` is `advance: <name> is outside the write
  scope of <program>: its program record <cid> is not installed …`. The
  kernel looks this up at the record's first `advance` in a step, over the
  tables as they stand at that point in the log (the same on replay), and
  keeps the answer for the rest of the step
  (`kernel-zig/src/scheduler.zig` `installedAs`).
- The owner moves one by sending `{name, tree}` to the admin box `head`
  (`skein head <name> <tree>`): the kernel's own `head` operation (below,
  "The dispatch table") advances it — no program runs. The app's root head
  `<app>/app` is created this way at install.
- `main` is the default: `run` with no tree, and a new `chat` with no tree
  (the shell app's and the chat app's, #83), start from `main`'s tree (the empty tree if there is no `main`). The loop
  records that tree in the opening turn it keeps.
- An import sets `main` when the instance has none: the client names the root
  on the last `objects` bundle, and the kernel's `objects` operation advances
  `main` to it.

### The route table, the grants, and the kernel's tables (#77, #143, format 9)

The kernel is the machine, its tables and the `wallet` (signer) import.
The tables are **objects** (the store: blocks by CID, global, unowned),
**heads** (name → root, above), the **route table** (the dispatch chain),
the **address book** (`peers`, docs/MESSAGES.md) and the **grants** (the
head `grants`, #143). No program import reaches a table: a step's writes are
its `put`/`keep` records and the heads in its scope; everything else is an
**admin operation the kernel itself performs** on a message at an admin box,
gated by root — no program is stepped, no elevated scope exists. The host
(transports + providers + store + signer) routes nothing: the route table
does.

David Case (2026-10-08): "permissions and routing might be two entirely
different things." A route says where a package goes and which filters it
passes; who may run a function is the gate's (grants.zig). The kernel's one
invariant: what a skein decides from is logged and replayable — everything
else (signing requirements, host boundaries) is policy layered on top.

**The route table** is one chain per instance: origin `{kind: "dispatch"}`,
one update per change `{op: "add" | "remove", row, thread?, input, at}`,
the routes the updates folded in order (`kernel-zig/src/dispatch.zig`;
`src/runtime/dispatch.ts` reads it and matches with the same rules, both
checked against `kernel-zig/test/dispatch-cases.json`). A route:

```
{transport: "mailbox" | "event" | "http" | "libp2p" | "local", address, prefix?: true,
 filters?: ["kernel.brc104" | "kernel.beef" | "<app>.<filter>"],
 program?: <program record CID> | "kernel", fn?, app?, …settings}
```

A route's key is (transport, address, prefix): `add` replaces the route
with that key in place, else appends; `remove` deletes it. The match is by
address alone: a `mailbox` route's address is a box (`*`: any box), and it
takes messages; an `event` route's a box, and it takes events (the host's
wiring: a feed's header, the broadcaster's proof, what a libp2p route
admits) — never a message; an `http` route's a path (the exact path first,
then the longest prefix); a `libp2p` route's a pubsub topic or
`/<protocol>`, exactly (a topic no route is at goes to the app that
subscribed it, #119). `program` is the handler, or `kernel`: an admin route,
`fn` its operation (or the claim). **No
program: a read route** (http, and a libp2p `/<protocol>`: a transport that
carries an answer back, #154; a topic does not): its filters answer, nothing
is logged — on a stream, the filter's answer body is the answer frame.
`app` is the app that installed it: its roles gate the route's `fn`. The
rest is the handler's own (a file handler's `root`), carried as `match`.
There is no `sender` (#143): a route that names one is refused.

**The door** (`scheduler.zig` `door`, below "The door"): a request is
matched to its route; the transport's own check runs where it has one (a
libp2p topic message's GossipSub signature — the publisher's key the
principal; a carried message's signature — its sender the principal); the
route's **filters** run in order, before anything is recorded, over the
request and the state as it stands — each passes the package on (rewritten,
with a **principal**, with blocks it stored), rejects it, or answers it;
then the **gate**. A rejection, an answer (a read route's) and the gate's
refusal write no entry: the transport answers at once (`admit` answers
`{answered: {kind, status, …}}`). What passes is the entry, `door:
{principal?, verified?, filters?, beefs?, blocks?, bodies?}`, and the
handler runs as the request's logged step. An app's filter is the function
its app record lists under `filters`, run as a kernel call in the
**deterministic profile**: the clock is the entry's time (and fuel), the
randomness is the one rule's ("Randomness", below: the request record's
CID ‖ (program, fn)), nothing pending in its input,
no network, no writes (a call's imports); the blocks it put are kept only
if its `pass` names them.

**The gate** (`grants.zig`): the roles that gate the handler's function —
an admin operation's is `root` (the claim checks its message itself); an app's route's, the roles its app record declares for `fn`
(`roles: {<role>: [<fn>…]}`, an app role named `<app>.<role>`); a genesis
route's, the genesis's `roles` for `<program>.<fn>` (the explorer:
`{root: ["frontdoor.explore"]}`). `root` passes anything; `user` passes any
principal; an app role passes its holders; no principal fails closed. A
message's principal is its sender (a carried message's: what the door
established); an event has none. A function no role gates is open to what
the route's filters let through.

**The grants** are the head `grants`, the kernel's own (no `head` message
and no program's `advance` reaches it): `{kind: "grants", roles: {<role>:
[<key> …]}}`, keys in byte order. The genesis's `root` writes the first
root holders; the claim grants root to its claimant; the admin operation
`grant` adds or removes one (root only, v1). Replay performs them again.

- **The genesis carries the seed.** Every genesis gets the admin routes
  first — `{mailbox, objects | head | dispatch | peers | grant, kernel}` —
  then its own `dispatch` (src/host/genesis.ts; the default seed: the
  handshake route `/.well-known/auth` → the front door's `handshake`, the
  skein's own `/sendMessage` → the mail program behind `kernel.brc104`, and
  the explorer `/explore` behind `kernel.brc104`, gated by root), written as the chain's first updates when the genesis entry
  is processed (no `thread`), and its `root` into the grants. An **image**
  (#89: the default image, BOOTSTRAP.md) names no root: its routes carry
  the claim route, `{mailbox, claim, kernel, claim}`.
- **The admin operations**, one per table, taken by the kernel on a message
  at a route whose program is `kernel`, root's (validated whole, then
  written under the entry; a refusal is a log line and nothing written;
  replay performs them again from the message):
  - `objects` — `{records: [{cid, bytes}], root?}`: each block stored under
    its CID (hash-checked); `root` becomes `main` if there is none.
  - `head` — `{name, tree}`: the head advanced to a record in the store
    (not `grants`: the kernel's own).
  - `dispatch` — `{op: "add" | "remove", row}`: the table changed (a
    program route's record and module must be in the store).
  - `peers` — `{op: "add", key, transport?, address? | url?, handle?,
    domain?}` | `{op: "remove", key}`: the address book (`source` "admin").
  - `grant` (#143) — `{op: "add" | "remove", role, principal}`: `root` or
    `<app>.<role>` to (or from) a key (`user` is any principal: never
    granted).
  - `claim` (#89, #127, #143) — `{messagebox?, handle?, domain?}`, at an
    image's claim route (open: from anyone). The claimant is the message's
    sender — the verified signer — never a key in the body. In one step:
    root granted to the sender, the claim route removed, the head `claim` →
    `{claimant: <the sender>, messagebox?, handle?, domain?}`, and with a
    `messagebox` the claimant's address-book entry (`source` "claim").
    Refused when root is held already (a second claim finds no route
    anyway). Two ways it arrives: the claimant's own message to the
    instance (`skein claim`), or a claim signed **before the instance
    existed**, naming no recipient (BRC-169's `[2, "metanet handles
    envelope"]`, key `send`, counterparty anyone), which the host's
    instance manager forwards into a new instance as its first entry, a
    `local` request (`create`, #90, MESSAGES.md). The host signs nothing
    for the claimant.
  No reply. **No program reaches a kernel table** (#87): every program
  emits as the instance, and the instance's key holds no role unless root
  grants it one, so a program's admin message is gated away — recorded,
  nothing runs.
- **Registering a program** is a route to its CID. Its record (and module)
  must be in the store first: `objects` delivers them.
- A store whose log predates format 10 is refused at start ("before format
  10", #146): it needs a new genesis (no migration).

## Programs and execution

A **program** is an immutable record: its code (a WASI module), its input
schema, and the host services it may message. Threads reference programs by
CID. A **tool** is a program with a declared calling shape; the definition an
LLM sees is derived from the record.

Programs run **inside** the machine as WASI modules or WASI 0.2 components
(below, "The ABI"). The host satisfies only
these imports:

- `wasi:filesystem`, backed by the current tree (reads resolve blobs, writes
  build new trees; the new root CID is part of the result);
- stdio (stdin from the pipeline, stdout and stderr captured);
- the record store, read-only, by CID (`get`): global, holding a CID is the permission;
- the connected wallet's BRC-100 operations (sign, verify, encrypt, decrypt,
  derive): the signer, answered synchronously and recorded;
- **`emit`** (#70): a message to a recipient the address book names (unsigned:
  its transport proves its sender, #126 step 4),
  or an event — an intention the runtime answers (#126: a `deadline`, a
  `fetch`) or one it acts on (a broadcast, a subscription, a beacon) — the
  way out (below, "emit");
- **`events`** (0.5.0): the instance's event index read — the facts its
  steps emitted, by name or name prefix, after a place, the last per name
  (below, "emit" and "The index");
- **`on`** / **`off`** (0.5.2): the calling app's subscriptions — a function
  of one of its programs stepped on each fact of a name (below,
  "Subscriptions"); `on(name)` with no fn (0.5.4): the thread rests on the
  name (below, "A thread resting on an event name");
- `authfetch` (#126) is **gone** (#157): a step never waits on the outside
  world. The import stays for the modules built against it, and a log that
  made one replays it from its witness (below, "authfetch");
- the entry's time stamp, advanced by fuel (below, "The clock inside a step runs on fuel").

Not provided: wall clock, random, threads, plain network, host filesystem.
A WASI program with only these imports is deterministic by construction, so
replay re-executes it and gets the same tree and the same output (the
signer's answers — and, in a log written before #157, authfetch's
exchanges — are served from the recorded calls).

**Randomness** (David, 2026-10-31; kernel-app stage 1): one rule, no
branches, no host or OS entropy anywhere in the kernel. seed = sha256(what
runs ‖ what it runs in), then the counter stream (block i = sha256(seed ‖ i
as 8 bytes big-endian)); no head, no tick, no log entry feeds it, so a rerun
draws the same bytes wherever it lands. A step: its thread ‖ the thread's
step before it (nothing for its first). A door filter (a check) and a read
row: the request record's CID ‖ (program, fn). A kernel call: its input
(dag-cbor {program, fn, arg, caller}) ‖ nothing. A nonce made from it
travels in the clear: it needs to be unique, not secret (syscalls.zig
`Entropy.seeded`).

The LLM-facing `bash` tool is a **wasm shell**: a bash-compatible shell
compiled to WASI (brush) running programs that are themselves WASI modules
(uutils coreutils and whatever else is registered), all over the tree-backed
filesystem. Agents keep writing ordinary shell commands; what runs them is
inside the machine and limited to the tools the instance has registered.
That is the "deterministic container with a limited toolset". The kernel
runs it (kernel-zig/src/shell.zig) from a **shell program record** —
`code: {ts: "shell"}`, its `modules` and `support` by raw CID — which the
shell app's install writes (#83; docs/APPS.md §6b): the modules are that
app's, and an instance without the shell app has no shell.

Script runtimes are two of those programs (issue #25; the shell app's `toolset/README.md`,
"Script runtimes"; the skills audit in `docs/SKILLS.md`): `qjs` (QuickJS-ng,
also `node` with a small file + stdio shim) and `python`/`python3` (CPython
3.14). A `#!` script in the tree runs under its interpreter when that is a
registered program. Python's stdlib is a support file of the shell program
(a raw block, like the modules; the record's `support.python`), mounted read-only for python processes only
at `/opt/skein/python`; it is not part of the tree and never committed.

A step function is the same idea one level up: the turn loop is a program
whose input is the thread tip and the message that woke it, and whose output
is records to append. A message out is part of the step's update: the step
`emit`s it (#70), the update lists it, and it goes out when the step ends
without error; its answer is an entry that steps the thread again (#67:
external communication is a thread).

### The ABI: preview1 modules and WASI 0.2 components

(Issue #34; built in the Zig kernel, `kernel-zig/src/component.zig`, README
"Components".) A program's `code.wasm` may be either of two binaries, and
the kernel runs both:

- a **preview1 core module**, which imports `wasi_snapshot_preview1` and the
  `skein` namespace (pointers into its memory, `f(…, out, cap) → n`, with
  `take`/`error`; `kernel-zig/src/program.zig`);
- a **WASI 0.2 component**, which targets the world `skein:kernel/handler`
  (the SDK's `wit/skein.wit`, shruggr/skein-sdk, #75). That is WASI 0.2.12's `cli`, `clocks`, `filesystem`,
  `io` and `random`, plus the interface `skein:kernel/skein`, and the export
  `wasi:cli/run`. The interface has the same calls as the `skein` namespace.
  Results come back through the canonical ABI, errors as
  `result<_, string>`, and `head` returns an `option`.

The kernel tells them apart by the binary's preamble. Both get **one
behaviour**, because the 0.2 imports are answered by the preview1
implementation itself:

- a `descriptor` is a process fd, and a stream reads and writes through
  `fd_read` and `fd_write`;
- the tree, errors and inode numbers are the same;
- the clock is the entry's stamp, and random is the step's stream (its thread and its step before);
- the skein calls reach the same host functions.

Fuel is per wasmtime store, so a component draws on the step's budget the
same way.

A component's fuel is its own, not the module's: the preview1 adapter and
the canonical-ABI glue are instructions too. So the same program built for
both ABIs gives the same updates in every field but `fuel`, and its log
replays exactly on the ABI it ran on (`kernel-zig/equiv/abi.ts`).

The preview1 adapter and wasi-libc's 0.2 exit report any non-zero exit
status as 1, because `wasi:cli/exit` is ok/err.

### emit: the one way out (#70, #67)

A step never asks the world anything mid-step but the signer (a recorded
call; #157: the in-step `authfetch` is gone).
**External communication is a thread**: the step emits a message or
records an intention, ends `waiting` on what it expects, and the answer
arrives as an entry that steps the thread again. There is no plain `http`
import, no `libp2p` import and no `wasi:http` (format 6 removed them, and
with them the recorded http/libp2p calls and the host's attestation of
them, #62). **The signature boundary is absolute** (#126): every request out
is signed by the instance's key and recorded, every answer in is signed and
admitted by a row or by the instance's own signed request it answers. A
program reaches the network by an intention the runtime answers (`fetch`:
the host signs the request with the instance's key to its HTTP proxy, whose
signed answer comes back), by a message to a service (the libp2p node, the
cron provider), or by the `deliver` intention (#157: a message to a
messagebox, carried by the host over BRC-103/104, answered by an entry the
server signed).

```
emit(message) → <cid>     preview1: skein.emit(msg, len, out, cap) → n (the CID, binary; n < 0: the error)
                          WIT:      emit: func(message: list<u8>) -> result<cid, string>
message   dag-cbor {to: bytes(33), box: text, body: bytes, subject?: <cid>}
          or an event (#65, #119, #126): {event: "broadcast", tx: <cid>, beef?: bytes}
                                   {event: "fetch", method, url, headers?, body?, timeoutMs?, maxBytes?}
                                   {event: "beacon", topic, every, body} | {event: "unbeacon", topic}
                                   {event: <any other name>, …fields}
```

- `to` is the recipient's identity key — never a handle (resolve it first:
  the resolve program, docs/MESSAGES.md "BRC-169 is discovery"). It goes
  out by its entry in the **address book** (the head `peers`, as this step
  leaves it); a key the address book does not name goes to the `mailbox`
  transport's middleware, the messagebox's delivery thread, which reads the
  resolve program's record of the key (`resolve/peers`, #87: a step whose
  resolve has finished may emit to the key at once) and fails "no route"
  when there is none; with no messagebox program in the genesis the emit
  fails. The instance's own identity (`self.identity` in the step's input)
  needs no entry (#79): **one app of an instance asks another** this way
  (the wallet or an overlay app sending the chain app an `ingest`; never a
  kernel admin box, which no row opens to the instance's key). It goes out by
  the host's loopback (transport `local`, address `self`), comes back as a
  `local` request as it is (unsigned, #126 step 4: the front door admits it
  as the instance's own emit, its record in the store), and routes like any message: a
  dispatch row from the instance's own key (a manifest's `$self`) admits
  it; the answer, from the instance to the instance, steps the thread
  awaiting it by `replyTo`. (An answer — a body naming `replyTo` — to the
  instance's own key goes where the address book says that key is reached
  when it says so: an instance that is its own owner, the browser page, #16,
  names its own mailbox there, and its answers to its owner are for the
  person. To review.)
  `box` is not empty and does not start with `:`. `body` is the canonical
  dag-cbor of the body record. `subject` names what the message is about
  (a transaction's CID); a provider's answer carries it back.
- The kernel builds the **message record**, puts it and the body, lists
  its CID on the step's update (`emitted`) and returns the CID — the
  message's id, what a reply's `replyTo` names:

  ```
  {kind: "mail", op: "put", sender: bytes(33), recipient: bytes(33), box, body: <cid>,
   subject?: <cid>, nonce: bytes(16)}
  ```

  `nonce` is sha256(thread ‖ step ‖ the emit's place in it)'s first 16
  bytes: two threads asking the same thing send two messages. **No
  signature** (#126 step 4): a skein receives mail only where it verifies
  the sender itself — the recipient's front door on the sender's BRC-104
  session (the host's, carrying the delivery thread's `deliver`), or libp2p — and keeps the
  same record, so both know the message by one CID. A log written before
  #126 step 4 signed every emit through the signer (a recorded `oracle`
  call: BRC-169's `[2, "metanet handles envelope"]`, key `send`,
  counterparty anyone, over the record without `signature`); replay serves
  that call when the log holds it at that place in the step for that very
  record, and puts the signed record it was (scheduler.zig `oldEnvelope`) —
  read, never written.
- It goes out **when the step ends without error** (an errored step's
  emits are dropped), by the recipient's transport (docs/MESSAGES.md, "The
  address book"): a `mailbox` recipient's by the instance's own delivery
  thread (the messagebox program, launched by the kernel, emits the
  `deliver` intention, #157: the host holds the BRC-103/104 session), a `local` provider's, a `libp2p`
  recipient's or the instance's own (the loopback, `local` to `self`)
  handed to the host once the step is committed (the serve frame `emit`). At a start the kernel hands over again what a waiting
  thread still awaits (a host restart loses nothing a provider had); a host
  acts on a message once. Replay sends nothing.
- **Events are open (#119).** `{event: <name>, …}` is addressed to no one
  and signed by no one: the kernel puts a record, lists it on the update
  (`emitted`, beside the messages) and hands it to the host after the
  commit (transport `event`, address the name). The host acts on it by its
  wiring for that name, or ignores it (a log line; the step is not told):
  an event nobody wires costs a record in the log, nothing else.
  - `broadcast` (#65): `{event: "broadcast", tx: <a held transaction's
    CID>, beef?}` → the record `{kind: "broadcast", tx, beef?}` (unchanged
    from #65: the transaction proves itself). The host's broadcaster posts
    it to Arcade; the step awaits the transaction's CID, and at a start a
    broadcast still awaited is handed over again.
  - Any other name — a **fact** (0.5.0): `{event: <name>, …fields}` → the
    record `{kind: "event", event: <name>, app: <app>, …fields}` — the emit's
    other fields as they are, and `app` set by the kernel: the `app` of the
    emitting program's record (the thread's, or an in-VM callee's) **when
    that record is installed** (#114's rule: a genesis program, a dispatch
    row's program, or one listed in its app's record at `<app>/app`). The
    NAME is a slash path of segments (no empty segment, no space or NUL)
    whose first segment is that app's name, else the emit fails (``emit:
    event "<name>": an app emits under its own name``; an uninstalled
    record — one a step put and launched or called — has no app, so it emits
    no fact). An emit naming `kind` or `app` itself is refused. Handed over
    once (a host recovers by reading the event index, not by a re-offer).
    At commit the kernel puts it in the instance's **event index** (index.zig
    `events`: name ‖ place → the record; "The index", below). Replay puts
    the same records and the same index. The intentions
    below (`subscribe`, `beacon`, `liveness`, `fetch`, `deliver`, `payment`,
    the `deadline` the kernel records, and `want`, the un-s) are not under
    the name rule and not in the index.
  - `subscribe` / `unsubscribe` (#119) are **subscriptions**, and the kernel
    reads them too. `{event: "subscribe", topic, program: <role>, fn,
    filter?}` says: deliver a libp2p message on `topic` to this app's
    `program` (a role in its record at `<app>/app`) at `fn`; `{event:
    "unsubscribe", topic}` ends it. The kernel checks each as it is emitted
    (an installed app's program; a topic, not a `/<protocol>`; the role is
    the app's and `fn` not empty; an unsubscribe of the app's own
    subscription) and refuses the emit otherwise. The subscriptions are the
    fold of these records in log order — derived, never written; a
    subscription is keyed by (app, topic), and the first standing one for a
    topic delivers. An inbound message on a topic no dispatch row is at goes
    to that subscription's program and fn through the door, as a row's
    handler would; a row at the topic wins. The host's libp2p node
    subscribes the topics they take (docs/MESSAGES.md "libp2p (#51)").
  - `fetch` (#126) is an **intention**: `{event: "fetch", method, url,
    headers?: {name: text}, body?: bytes, timeoutMs?, maxBytes?}` → the
    record `{kind: "event", event: "fetch", …, thread, step, app?}` (the
    kernel adds `thread` and `step`: the request is this step's own; its shape
    is checked as it is emitted). The step awaits its CID (sk.fetch does). The
    runtime answers it as the host is wired (below, "Intentions").
  - `beacon` / `unbeacon` (#126): `{event: "beacon", topic, every: <ms ≥
    1000, ≤ a day>, body: bytes (≤ 64 KiB)}` declares once that the
    instance's libp2p node publishes `body` on `topic` every `every` ms;
    `{event: "unbeacon", topic}` stops it. Like a subscription: an
    installed app's (refused otherwise), keyed by (app, topic), folded by the
    host from the log; no answer comes. The node beats on its own clock
    (GossipSub signs each publish with its key), logs nothing per beat and
    does not subscribe the topic; a beacon stands until its app's unbeacon
    or its app's uninstall (no row of the app left). "If the server goes
    down, it will not be pinging that beacon": a true heartbeat.
  - The events the reference host wires today: `broadcast` (Arcade),
    `subscribe` / `unsubscribe` and `beacon` / `unbeacon` (its libp2p
    node), `deadline` and `fetch` (intentions: its waker, its HTTP proxy).
- **Errors** (the call's): `emit: want {to: <33-byte key>, box, body:
  <dag-cbor bytes>, subject?: <cid>}, {event: "broadcast", tx: <cid>, beef?:
  bytes} or {event: <name>, …fields}` · ``emit: event <name>: a name is not
  empty and has no space or NUL`` · ``emit: event <name>: a name is a slash
  path of segments: no empty segment, no space or NUL`` · ``emit: event
  <name>: an app emits under its own name`` (0.5.0, a fact) · ``emit: an event's `kind` and `app` are
  the kernel's to set`` · a refused subscription (`emit: subscribe names
  its program: …`, `emit: subscribe: "<role>" is not a program of app
  <app> …`, `emit: subscribe names the function delivered to …`, `emit:
  <subscribe|unsubscribe>: topic "<t>" is not a topic …`, `emit:
  unsubscribe: app <app> has no subscription to <t> …`, `emit: <…>: the
  emitting program is not installed …`) · `emit: the message is not dag-cbor`
  · ``emit: `to` is not an identity key (33 bytes): emit to a key, not a
  handle (resolve the handle first)`` · `emit: the box is empty or starts
  with ':' (reserved)` · `emit: the body is not dag-cbor` | `… not IPLD` |
  `… not canonical dag-cbor` · ``emit: `subject` is not a CID`` · ``emit:
  no route to <hex>: not in the address book, and the genesis has no
  messagebox program to deliver it`` · `emit: <hex> is reached by mailbox, and the
  genesis has no messagebox program to deliver it` · `emit: the signer did
  not sign the message` (replaying a log before #126 step 4) · `emit: fetch: <why>` (a fetch that is
  not one) · a refused beacon (`emit: beacon: every <n> ms: from 1000 ms to
  a day`, `emit: beacon: \`body\` is the bytes published at each beat`, `emit:
  <beacon|unbeacon>: the emitting program is not installed …`) · in a kernel
  call, `emit: a kernel call sends nothing (emit from a step)`.

**Awaiting the answer.** `await` the message's CID and end the step: it
ends `waiting` with the CID in `awaits`. The answer is a message from the
recipient whose body names `replyTo: <the CID>`; it steps the thread with
input `reply: {message, body, box, sender, replyTo}` (`get` the body).
Several messages, a subject (the events about it) and a deadline may be
awaited at once; whichever comes first steps the thread, which awaits again
what it still needs (a later answer to a message no longer awaited is
recorded and runs nothing). A message to a `mailbox` recipient whose
delivery gives up (its delivery thread errors) steps the thread awaiting it
with `undelivered: {message, error}`: no answer can come.

**Intentions** (#126): a program says what it wants; how it is done is the
runtime's wiring. A program has no reason to know who the waker or the HTTP
proxy is.

- **deadline**: `deadline(until_ms)` records `until` on the update and,
  when the step ends waiting, the event `{kind: "event", event: "deadline",
  at: until_ms, thread, step, app?}` — listed in `emitted` and awaited (no
  signer call, no message). **A shell's `sleep`** is the same event on the
  shell's waiting update (#69). Errors: `deadline: not after the step's time`.
- **fetch**: the `fetch` event above, awaited.
- **The answer.** The host's wrapper signs a request for the intention with
  the instance's key — the mail record `{kind: "mail", op: "put", sender:
  <the instance>, recipient: <the service>, box, body: <the event's CID>,
  nonce, signature}` — and sends it where the host is wired (the reference
  host: its own waker, box `wake`; its HTTP proxy, box `fetch`; another
  host could send it to a remote service by mailbox or BRC-104). The
  service answers with a signed message from its key whose body names the
  event (`replyTo`) and carries that request (`request`), admitted as a
  `local` request: the front door checks its signature, and the kernel
  checks that `request` is this instance's own, signed, to the answering
  key, for that event (the instance asked that key). Both are in the log.
  The thread awaiting the event steps: at a deadline with `woke: true` (one
  stamped before `at` runs nothing; a shell is re-executed from its origin
  and carries on past its sleep under that entry), at a fetch with `reply:
  {message, body, box, sender, replyTo}`, the body `{replyTo, request,
  status, headers, body}` or `{replyTo, request, error}`. Anything else
  naming the event is recorded and runs nothing.
- At a start the kernel hands over again every event a waiting thread still
  awaits (a host restart loses no timer); a host acts on one once. There is
  no `wake` entry (format 7) and the kernel keeps no sleepers of its own.
  (The index's `sleepers` map — until ‖ origin of every thread resting with
  a deadline — stays as a derived read for `skein-kernel dump`; nothing
  wakes from it.) A log written before #126 (a deadline was a signed
  wake-me to the waker, answered by `replyTo`) replays as it was written.

### Delivery to a messagebox: the `deliver` intention (#157)

A message to a `mailbox` recipient is carried by the host, not the step.
The kernel launches the messagebox program as its delivery thread
(docs/MESSAGES.md, "Delivery to a messagebox"); its step emits

```
{event: "deliver", transport: "mailbox", url: <the messagebox URL>, message: <the mail record's CID>}
  → {kind: "event", event: "deliver", app?, transport, url, message,
     nonce: bytes(32)}     sha256(thread ‖ step ‖ the emit's place in it): unique, replayable
```

and awaits it; the step ends. The kernel checks the shape (`emit: deliver:
…`: the transport is `mailbox`, the url http(s), the message a mail record
this instance holds and sent, `nonce` the kernel's). The host carries it
after the commit, as every intention: BRC-103's handshake at
`<url>/.well-known/auth` (its session, per base URL, the host's), then the
BRC-104 request — `POST <url>/sendMessage`, BRC-231 CBOR {message:
{recipient, messageBox, body, subject?, nonce}}, request id = the event's
`nonce`, signed with the instance's key by the host's key holder (outside
any step). The answer is admitted as an event entry (box `deliver`) whose
record stands on its own at the door:

```
{kind: "delivery", replyTo: <the deliver event's CID>, peer: <the server's identity key, 33 bytes>,
 nonce: <our session nonce>, yourNonce: <the answer's nonce>, signature: bytes, status,
 headers?: {name: text} (the answer's signed headers), body: bytes}
```

The door (door.zig `deliveryAnswer`, wherever such a record arrives)
verifies the server's BRC-104 signature: SimplifiedFetchTransport's
response payload (the request id = the deliver event's `nonce`, the status,
the signed headers, the body) under `[2, "auth message signature"]`, key
`"<yourNonce> <nonce>"`, counterparty `peer`, through the signer — and
refuses anything else (400 `ERR_DELIVERY`), writing nothing: a `replyTo`
that is not this instance's `deliver` event, a missing field, a signature
that does not verify. Admitted, it steps the thread awaiting the event
(input `event: {event: <the answer>, box, subject: <the deliver event>}`).
No answer at all (the server unreachable): nothing is admitted and the
thread rests; the kernel offers the intention again at every start, as
every awaited intention. A host-signed failure report is not built.

### authfetch: gone (#157)

`authfetch(request) → answer` (preview1 `skein.authfetch`, WIT `authfetch`)
was the kernel's in-step BRC-104 client (#126). It is gone: the import
answers `authfetch: gone (#157): a step reaches the outside world only by
its emits …`, recording nothing. It stays in the import table so a module
built against it still loads, and a log written before #157 replays: its
recorded call at (thread, step, i) — `{kind: "authfetch", thread, step, i,
request: bytes, answer?: bytes | error?: text, calls}` — is served from the
witness (read, never written; a differing request is a divergence).

**Broadcast out is an event** (#65): `emit({event: "broadcast", tx:
<cid>, beef?: bytes})` lists `{kind: "broadcast", tx, beef?}` in the
step's `emitted` — unsigned, addressed to no one — and the host carries it
(serve frame `emit`, transport `event`); the step awaits the transaction's
CID. Its proof comes back as an event (box `chain`), its statuses as a
subscribed status provider's messages (input `message`). Since #79 the one
program that does this is the chain app's (shruggr/skein-chain); the
wallet and the overlay apps send it an `ingest` instead and await its
answers. docs/MESSAGES.md, "Broadcast out, proofs and statuses in".

**Components** (WASI 0.2) import `emit` (and, for old modules, `authfetch`) from
`skein:kernel/skein` like every other call; the world has no `wasi:http`.
`kernel-zig/test/components/fetch.wasm` (programs/test/fetch) is the
fixture: it records a `fetch` intention for a GET and writes the answer's
body on its next step.

The program-facing contract — the address book's shape, each provider's
boxes and answers, intentions, delivery to a messagebox (`deliver`) — is docs/MESSAGES.md,
"Outbound: emit, the address book and the providers".

### Calls: reading the state without an entry (#40)

The host has ONE call into the kernel, `skein_enter` (plan-ka-stage5): an
arrival in, `{commit: {thread, batch?}}` or `{response}` out; the kernel
writes nothing and the host writes the one step a call built, held to what
the call read. Inside that call a program may also run as a **call** — a
function over the current state returning a value: a row's check, a read
row's handler, an in-VM callee. A call writes nothing. (There is no host
`call` op any more: a program the host wants run is a row's handler.)

- **The ABI** is the program's ordinary entry (`_start`, or `wasi:cli/run`
  for a component), so it is the same for preview1 modules and components.
  `input()` returns `{kind: "call", fn, arg: bytes, as?: <a named call's name>, caller?, now, self:
  {handle, identity}, programs, peers, defaults, names,
  dispatch: [<route>], pending: [entry CIDs
  admitted and not yet processed], state: <the committed state record>}`
  (#143: no `owner`, no `reads`; a filter's call has `filter: true` and no
  `pending`)
  (an in-VM call from a step adds `step: {thread, step, entry, at}`);
  the program dispatches on `fn` and writes its result to stdout. A non-zero
  exit is the error, with the last line of stderr as its message. A read
  row answers the result as the response `{status, type?, headers?, body}`;
  a check's result is its verdict.
- **No entry, no writes.** `get`, `head` and the store read as they stand;
  `put` and `putblock` keep their records in the call's write cache only (so
  a program can build a record and read it back), and `keep`, `launch`, `await`, `advance`,
  `emit`, `deadline` and `authfetch` are refused (a call sends nothing). The signer
  (`wallet`) is answered by the host and **not recorded**.
- **Not replayed.** Nothing replays a call: its clock is the host's `now`
  (plus fuel, as in a step), and the host's answers are whatever they are
  at the time. Its random is the one rule's ("Randomness", above): its
  input (program, fn, arg, caller) — no head, no host entropy.
- **Fuel** is limited by `callFuelLimit` in the genesis's `defaults`
  (default 10^10) and reported with every answer, success or not, for the
  host's ledger; it is never in the log.
- **In-VM calls.** A program calls another with the `call` import
  (`call(program, fn, arg) → bytes`, preview1 and WIT alike). From a kernel
  `call` the callee reads only, in the same world (the records put, the
  fuel). From a **step** the callee is part of the step: its recorded calls,
  kept records, launches and head moves are the step's, on the step's fuel,
  and replay re-runs it with the step. The callee writes in its own scope
  ("Heads"): a callee record the owner did not install has none, so a call
  runs any program but lends no scope — not the caller's, and not one its
  record claims. A step sees its own head moves: a
  head a callee advanced reads back as moved in the rest of the step. Calls
  nest to depth 8; an answer is at most 64 MiB.
- **What calls are for** (#68, #135, #143). Not messages: every message is
  an entry and the front door is stepped on it ("Requests", below). A
  kernel call is a **read**: an app's filter runs as one at the door (#143,
  in the deterministic profile) — a read route's last filter answers the
  request, nothing logged, the fuel on the host's meter; the front door's fn
  `respond` signs what the door answered without an entry (a rejection, an
  answer, the gate's refusal) on the request's session; and a route that is
  a read of live state is answered after its request's thread (the
  explorer: fn `read` with the entry's request), and later the
  broadcaster's questions of an instance (#65). From a step, an in-VM call
  is how the front door calls a route handler.
- **The write cache.** The blocks a step puts before its update commits —
  the records a handler builds and reads back through `get` (a submission
  framed with off-chain values, which the door does not take as a BEEF,
  is decoded by the overlay into `bitcoin-tx` blocks and merkle nodes
  there, #50, docs/OVERLAY.md) — are a cache in front of the
  store, not a different kind of execution; a kernel call's puts are the
  same cache, dropped with the call. When a cache flushes, and what it may
  forget that nothing reaches, is the store's policy (retention).

### Call permissions: named calls and kernel services

(kernel-zig/src/grants.zig, scheduler.zig `stepCall` / `callCall` / `signerProblem`.) One
mechanism, two uses.

**A named call.** Beside `call(prog, fn, arg)` (unchanged, no name) a program may make
`callAs(prog, fn, name, arg)` — the import `skein.callAs(prog, prog_len, fn, fn_len, name,
name_len, arg, arg_len, out, cap) → i32`, from a step and from a kernel call alike. Before the
callee runs the kernel checks that the calling program's party is approved to call the
callee's party under that exact `name` (1 to 256 bytes of UTF-8, no NUL), and otherwise
fails the call (an error to the caller, which goes on; the callee does not run):
`callAs: <caller> is not approved to call <callee> as "<name>"`, `callAs: a named call needs an
installed caller …` (a program record a step put), `callAs: <cid> is no installed app's
program`. The callee finds the name at the top of its call input as `as` (text), written by the
kernel only: absent from a call that stated none, from a nested call (never inherited), and
from every step (a launched thread, a message, an event, an `on` delivery) and filter. The
kernel compares names byte for byte and never interprets one; what a name means is the
callee's. A call between two programs of one app is checked like any other.

**A party** is an installed app's name for its programs (the record's `app`, the program
listed in `<app>/app`), and `genesis:<program name>` for a genesis-wired program (or a program
a dispatch row names with no app). A record a step put has none.

**Kernel services.** An import may be a service a party must hold. One is defined: `signer`,
the raw signer (the `wallet` import). The kernel answers it only for the program running now
(the step's, or the callee's inside a call) whose party holds `signer`; any other gets
`wallet: <party> does not hold the signer service`. No other import is restricted. The
kernel's own signing (the door's BRC-104 checks, delivery answers) is no import and is
unchanged.

**The record** is the grants head's (`grants`, the kernel's alone): beside `roles`,
`calls: {<caller>: {<callee>: [<name> …]}}` ("*" among the names: any name) and `services:
{<caller>: [<service> …]}`, lists sorted. Written by root's `grant` operation —
`{op: "add" | "remove", calls: {caller, callee, name}}`, `{op, service: {caller, service}}` —
and at birth by the genesis's `calls` / `services` (the same shapes; `"*"` alone for any
name), as `root` is. The stock genesis (src/host/genesis.ts `STOCK_SERVICES`) gives the
front door and the wallet the signer service at birth, like any grant; an image's apps
add their manifests' `calls` and `services` to the genesis (src/host/boot.ts
`installAtBirth`). An app installed by message asks for them in its manifest and root's
install sends a `grant` each (docs/APPS.md §2).

### The door: filters, before anything is logged (#121, #143)

A request's entry is written only after the **door** has run, in the
kernel's admission path (`scheduler.zig` `door`, `door.zig`), reading the
state and writing nothing but blocks:

1. **The route.** The kernel matches the package's route (by its address
   alone: dispatch.zig). An http request no route is at: 404, no entry.
2. **The transport's own check**, where the transport has one (#143:
   inherent to it): a libp2p topic message's GossipSub signature (the
   middleware's fn `verify`; the publisher's key the principal), a `local`
   package's message signature or the loopback's record in the store (its
   sender the principal). http has none: its route names what it needs.
3. **The filters**, in the route's order (below; docs/APPS.md §2): each
   passes the package on — rewritten, with a principal, with blocks it
   stored — or rejects it, or answers it. For a `local` package the filters
   are its box's route's, over the message's body.
4. **The gate** (grants.zig): the handler's function's roles against the
   principal. A read route has no handler: its filters answered it.
5. **The outcome.** A rejection, an answer, the gate's refusal: **no entry**
   — the transport answers at once (an http request signed on its session
   when it is signed, the front door's fn `respond`; a libp2p message
   `reject`, `ignore` when the instance cannot judge it). Else the
   admission: the entry names the package as the filters handed it back and
   carries `door: {principal?, verified?, filters?, beefs?, blocks?,
   bodies?: [{of, is}]}`, and the route's program runs as the request's
   thread, trusting what the door recorded.

**An event through the door** (#121, #164). An event has no sender and no
signature; its standing is that the record validates itself. An `event`
route may name one filter, `kernel.beef` (no other: not `kernel.brc104`,
which needs a session, nor an app's), and then the door runs on the event
record as on a request's package: its BEEFs decoded and proven (below),
the blocks stored, the bytes replaced by the envelope. The host sends the record beside the entry (the `admit` frame's
`event`), so the bytes are never stored as received; the entry — the same
shape as any event's, `{kind: "log", prev, n, time, event, box}`, no `door`
— names the record as the door handed it back. A BEEF that does not prove,
or no BEEF in the record (no principal: "nothing to validate"): no entry,
and the host's `admitEvent` throws the door's answer. An event route that
names no filter (headers, proofs, `chain`): no door, as before.

**The door is lossless for anything a signature covers.** What a filter
rewrites must be reconstructible to the exact bytes, so a reader of the log
(replay, an auditor) can put them back and re-check the signature: the
`beef` filter's encoder sits beside its decoder. A carried message's mail
record is never rewritten (its CID is the message's id, and a signature, if
it has one, covers its body's CID): the door puts the rewritten body beside it
(`door.bodies`, `{of: <the body the record names>, is: <the body put>}`)
and the kernel routes the message with that one; restored, it is the body
the record names. Decryption of a body encrypted to the instance is **not**
a door job: it stays a recorded signer call inside the step, so the
ciphertext and its signature stay in the log.

**`kernel.brc104`** (#143) — the BRC-104 request check: the request's
session in the front door's table (`frontdoor/sessions`, by its
`yourNonce`; not past `defaults.sessionTtlMs` from its handshake, at the
entry's time), its identity the session's, its signature over
SimplifiedFetchTransport's request payload under `[2, "auth message
signature"]`, key `"<nonce> <ours>"`, counterparty the client, through the
signer. It passes with the principal the client's key (and `door.verified =
{caller, theirs, requestId}`: the session the answer is signed on); a
request with no x-bsv-auth-* headers, an unknown or expired session, a bad
signature is rejected 401 (the stock client shakes hands again), a
malformed one 400.

**`kernel.beef`** — the one way a BEEF enters a skein, whatever the
route (an overlay's `/submit`, a payment in a mailbox, a Metanet delivery,
gossip, the chain app's own `ingest`). It walks the package's byte-string
values (an http body, a libp2p message's body, a carried message's body
fields: through maps and arrays) and takes those that start with a BEEF
pattern (`beef.zig` `patterns`, a table: BEEF V1 `01 00 be ef`, V2 `02 00
be ef`, Atomic BEEF `01 01 01 01` + txid, Outpoint BEEF `16 a7 be ef` +
txid + vout, Subject BEEF `57 09 be ef` + txid + a BEEF V2 —
BRC-62/96/95/158/233). For each:

- it decodes the BEEF; one that does not decode is a refusal;
- it **proves** it (#121: "BEEF MUST be proven ALWAYS"): skein-sdk's
  verifier (`chain/src/spv.zig` `verify`, what the chain app's ingest and
  the wallet call) over the BEEF alone — every BUMP's merkle root the
  header's at its height in the chain app's state (`chain/state`, read
  only), every transaction no BUMP proves spending only outputs of
  transactions before it in the BEEF (or held) with every unlocking script
  verified, and a txid-only entry only for a transaction the instance HOLDS
  (0.3.3, 2026-11-07: the verifier's `knownRaw` is the held set — in
  `chain/state`'s `txs`, not in its `rejected`; the instance proved it when it
  entered; any other txid-only entry is `UnknownTxidOnly`). Any error is a refusal, 400 `ERR_BEEF`, its reason the
  error's name first (`UnknownHeader`, `RootMismatch`, `NotInBump`,
  `MissingInput`, `UnknownTxidOnly`, `ScriptFailed`, `NotParentsFirst`); no
  `chain/state` (no chain app, or one that has seen no header) — a refusal,
  saying so;
- it stores each transaction **once** as its `bitcoin-tx` block (CID =
  txid) and the merkle nodes each BUMP reveals (a block the store holds is
  not written again); no BEEF and no BUMP is stored whole;
- it puts the **envelope** where the bytes were (#146: the envelope is not
  BEEF), beside a link to the **pointer record**, the BEEF alone — two
  envelopes over the same BEEF share one record:

```
envelope  {form: "beef" | "atomic" | "outpoint" | "subject",
           beef: <pointer record CID>,
           subject?: <bitcoin-tx CID>,  an enveloped form's txid (a bare BEEF's subject is its last transaction)
           vout?: int}                  an Outpoint BEEF's output
record    {kind: "beef", version: 1 | 2,
 txs: [<bitcoin-tx CID>, …],            every transaction in wire order (a V2 txid-only one too)
 marks: [<bump index> | null | "txid"], per transaction: what the wire says beside it
 bumps: [{height, block: <bitcoin-block CID: the header whose root it gives> | null,
          proves: [<tx index>: proven by it, the verifier's],
          root: <bitcoin-tx CID: the root node of the tree it reveals>,
          levels: [[{offset, flags, hash: <bitcoin-tx CID> | null}, …], …]}]}
                                        the BUMP's own entries, level by level in wire order
```

**The boundary translates** (plan-ka-beef-boundary S2): the stored request record keeps the envelope,
and a check after `kernel.beef` and the handler are handed the BEEF's **exact wire bytes** where the body
is, rebuilt from the envelope, the pointer record and the blocks they name (`chain.record.wireOf`):
nothing is stored for them, and every rebuild (a rerun, a later step, a replay) gives the same bytes. A
block they need that is not held is the host's fault: the call fails, nothing is written.
`kernel.beef`'s entry in the handler's `passed` is the chain's pass `{txid, version, status}`.

A rejection stores nothing (#143: no entry names it). With no
BEEF in the package and no principal from a filter before it, `kernel.beef`
rejects: "nothing to validate" (#135: signed or validated). The encoder — the
exact wire bytes from the envelope, the record and its blocks — is `beef.zig`
`wire` in the kernel, skein-sdk's `chain.record.wireOf` for programs (the chain
app's `ingest`, the overlay's gossip), `src/runtime/beef.ts` on the
host's side.

### Requests: the front door stepped on the package (#68, #66)

Every package a transport carries in that the door admits is an entry
(#143: what its route's filters reject or answer, or the gate refuses, is
none) — as the door hands it back: `{kind: "log", …, request: <record>,
transport, door?}` (docs/MESSAGES.md, "The log"). The entry's stamp is
the host's clock at admission; the kernel assigns the sequence (#163: the
host hands over the package and its stamp, the kernel appends the entry —
`prev` and `n` its own tip's — so arrivals by HTTP, libp2p, events and the
host's own messages never race for a place). Processing it launches the transport's middleware — the genesis's
`middleware[transport]`, else its front door for `http`, `libp2p` and
`local` (#70: a provider's signed answer or a forwarded claim, its
signature checked; the loopback, this instance's own emit, its record in the store;
`scheduler.zig` `middlewareOf`) — as
the **request's thread**: origin `{kind: "thread", program: <middleware>,
args: {request, transport}, launchedBy: <the request record>, input: <the
entry>, at}`, a function of the entry, so the host can ask after it.

- **Its steps' input** adds the dispatch row the kernel matched for the
  request (`match`, #115; for http with no row, `refused`: `path`,
  `session` or `sender`; "The dispatch table" above), and on the first step `seen` (the entry that first admitted this very record, if the
  `unique` map holds it: a redelivered GossipSub message). They run on
  `callFuelLimit` (the budget the front door had as a call), not
  `fuelPerStep`.
- **Its answer** is its stdout. What it lists in `admit` — `{mail: <mail
  record>, body}` or `{event: <record>, box}` — the kernel routes after the
  step, under the entry that drove it, exactly as it would route an entry of
  that kind; a message, and a libp2p `p2p` event, once (the `unique` map:
  `markUnique`). A function of the step's update, so replay routes the same.
- **At rest** (`finished` or `errored`) its last update is the request's
  answer. The kernel tells the host at once (the serve frame `answer`,
  kernel-zig/README.md), mid-drain, before what the step routed runs.
- **Waiting on a thread.** Beside the threads it launched, a step may
  `await` any thread's origin CID: when that thread comes to rest (finished
  or errored) every thread awaiting it steps, under the entry that brought it
  to rest, with `resolved: [{thread, state, result, error}]` (as for
  launched threads). Awaiting a thread already at rest is refused (its
  state is there to read). This is how a request waits on work another
  request started (#66: a resubmission, a poll on the same flow).

### Fuel: every step is metered

(Issue #5; built in the Zig kernel, `kernel-zig/src/engine.zig`, README
"Fuel".) Every step runs with wasmtime's fuel on — an instruction count, not
a clock, so the same program and input burn the same fuel on every machine.
A step's fuel is the sum over every instance that ran in it (a handler
program; a shell and each program it spawns), and it is one more field on
the update that ends the step: `{state: "finished" | "errored" | "waiting",
…, fuel: <integer>}` (a `running` update, which starts a shell step, has
none). Replay verifies it like every other field: a different burn on
re-execution is a divergence.

One constant limits it: `fuelPerStep` in the genesis's `defaults` (default
10^12). A step that runs out ends `errored` with `error: {kind: "cant-do",
message: "fuel exhausted"}` and `fuel` equal to the limit — deterministic,
never retried. Per-tree limits (depth, steps) need no field: both are
countable from the chains.

The same count on every host (issue #35; kernel-app fuel stage): every module
is rewritten to count its own fuel — the same costs, accounting points and
checks as wasmtime's — by a **fuel compiler**, a wasm module the host runs
(`kernel-zig/src/fuel_module.zig` over `wasm_fuel.zig`; the Go host's copy is
`gohost/fuelwasm`). The instance declares the compiler its code is counted
with, by its raw CID: the fact `kernel/fuel` → `{compiler}`, stated by its
first step and re-declared by root (`kernel.fuel`). The kernel hands the host
the code and the declared compiler; the host counts, compiles and meters each
run (it is handed the limit — what the step has left — and a run inside
another's host call leaves that run with what it left). A refusal of the
compiler is the program's compile error, the same text on every host; a host
that does not have the declared compiler does not run the instance. The fuel
on an update does not depend on where the step ran.

Fuel accounting is a query over the log: the sum of `fuel` per thread, instance or
period (`skein-kernel fuel <db> [--since n]`), verifiable by anyone who
replays the log. Fuel does not cover host time outside the VM (signer,
peers, providers); storage and messages are visible in the log already.

### The clock inside a step runs on fuel

(Issue #38; Zig kernel, `kernel-zig/src/syscalls.zig` `ThreadClock`.) A
program's clock (`clock_time_get`, realtime and monotonic alike) reads

    t = max(last + 1, stamp + fuel × 1 ns)

where `stamp` is the time of the call that runs the step (its `at`:
an admitting call's arrival time, a due call's own time; kernel-app stage 4), `fuel` is
what the step has burnt so far (its shared meter: a shell and every program
it spawns read one clock), and `last` is the previous read, so no two reads
are equal and time never goes back. **1 fuel unit = 1 ns**, a fixed
constant, not a calibration. Nothing is recorded: fuel is deterministic, so
replay and a fresh run read the same times. Time moves with work — a program
that waits on the clock inside a step (a busy-wait, a timeout loop) sees it
pass and ends on its own instead of spinning until fuel runs out, and
mid-step timestamps spread with real work. A shell's sleep takes its
deadline from this clock and rests the thread on a `deadline` event (#69,
#126). (Before #38: the stamp, then
+1 ns per read.)

## Messages

(Issue #40, #68, #70, #65, #69, #77; `kernel-zig/src/log.zig`, log format 8.) Skein is a
state process: the log is every package that arrived, as received, and an
entry is one of

```
(kernel-app stage 4: no log entry — an arrival is its admitting step, whose kernel part is
 {at, request?, door?, method: "kernel.commit", …}; the instance's first is the kernel's own
 step from the image, {kind: "thread", arrival: {image}}; the rest of this section is history)
entry  {kind: "log", prev, n, time, genesis | request+transport (+ door | refused, #121) | mail | event+box}
mail   {kind: "mail", op: "put", sender, recipient, box, body: <cid>, subject?, json?,
        session?: {payload, signature, nonce, yourNonce} | nonce?, signature?}
        (#127: a claim, box `claim`, may name no recipient: signed before the instance existed, forwarded into it)
```

`time` is the call's stamp, the host's clock at the call (a step's `at`,
never raised); the STORE assigns the order — each step's tick and parent,
settled at its commit after the newest step (kernel-app stage 4: no `prev`,
no `n`, no slot). The host never names a place, and builds no step: the
first is the kernel's, made at boot from the image record it builds.

- **`request`**: a package as a transport carried it in (an HTTP request, a
  GossipSub message, a stream frame), which the front door is stepped on
  ("Requests", above; the record shapes in docs/MESSAGES.md).
- **`mail`** is a message that arrived at the front door: its sender is
  proven by the transport it came on (#126 step 4) — the BRC-104 session
  (`session` keeps a client's signed request, so the log verifies with keys
  alone; another instance's emit is kept as it emitted it, its proof the
  request entry it came in), libp2p (the peer) — or, for a host provider's
  answer and a forwarded claim, by its own `signature` (#70, #127); its body
  is a record of its own. Every host's messages arrive in requests, and the
  front door's step routes them: `admit` refuses a `mail` entry (K2) — a
  message is never the host's word. A provider's answer comes in as a
  `local` request `{kind: "message", message, body}`, its signature checked
  by the front door; the browser page's own messages come as `http`
  requests on its session with its instance (#126 step 4: it admits nothing
  from its mailbox, which is the user's). A `mail` entry
  in a log written before that still processes on replay. The mail
  record's CID is the message's id — what the sender computes too, and what
  a reply's `replyTo` names; the same record is admitted once (the `unique`
  map). It is routed to
  the thread awaiting the message its body's `replyTo` names (a reply is from
  the identity that message was sent to), else by its dispatch row on
  (sender, box) — a kernel row is an admin operation, any other launches
  the row's program.
- **`event`** in a box: a self-validating record from the host's specific
  wiring (#29: a header from a feed; #65: a transaction's proof from the
  broadcaster), or one a front door's step routes (an accepted
  libp2p message, a gossiped `submit`), or a record the door validates on
  the way in (#121, #164: its box's `event` route names `kernel.beef` — the
  entry names the record as the door rewrote it; "The door", above), routed
  by its `subject` or by its box's `event` route.
  (No `wake` entry since format 7: wakes and ticks are providers' signed messages, #69, #126.)
- **`genesis`**: who the instance is, its programs, the dispatch table's
  seed, the write scopes of its genesis-wired programs, its reads.

Every request is an entry, a read's too; what a read moves is nothing. A
message leaves an instance by `emit` (above): the address book (the head
`peers`, one of the kernel's tables: seeded by the genesis with the host's
providers and the owner's mailbox, written by the kernel's `peers`
operation on the owner's messages only) names how each key is reached; for
a key it does not name, the delivery thread reads the resolve program's
record (`resolve/peers`, #87). A store in an older
format is refused (start a new store).

## Time

Time cannot be computed inside, so it is an input: the host stamps each
arrival when it hands it over (#163: the kernel appends it, and raises a
stamp behind its tip's to the tip's), and inside a step the clock is that stamp plus
the fuel burnt so far ("The clock inside a step runs on fuel", above).
Sleep and deadlines are intentions the runtime keeps (#126: the `deadline`
event), and their answer is an entry: the waker's signed message. A gib checkpoint can bind a state hash to a block time, which anyone
can verify.

## Threads and steps

A thread is the unit the scheduler acts on (origin = which program with
which args and who launched it; updates = where each step stopped). A step
is one run of the program on one input.

- **Every thread is launched by a record**: a step (a tool call, a subagent,
  a model call) or an inbound message (a person's opening line, a message,
  a cron event). "Top-level" means launched by a message.
- **A person is an identity.** A thread that needs a person waits on *a
  message from that identity* (the `await` import on the message it sent).
  A `replyTo` is what makes their messages resume waiting threads while a stranger's are routed to a
  handler program or refused. **Scheduling is a message to a provider**
  (#69): a program
  that wants ticks emits `{fn: "tick", every: <ms> | at: <ms>, box, body?,
  name}` to the cron provider (the address book's `cron`) and each tick comes
  back as a signed message from the provider's identity into `box`, routed
  by the instance's row for it; `{fn: "stop", name}` ends it. The
  message's entry stamp is its time, `due` which tick it is. The
  contract (shapes, answers, errors, local or remote) is docs/MESSAGES.md,
  "Scheduling". `skein-host event <handle> <box> [json]` sends a tick due
  now from the host's cron provider by hand.

A transaction's chain state (accepted, proven, rejected) is the chain
app's, under `chain/state`; every reader computes settlement from it at
read time, and a rejection is what a read sees once the chain state holds
it. Nothing is deleted: history stays, and a thread that depended on a
transaction reads its state again when the chain app answers (docs/CHAIN.md,
"Settlement").

## Routing

Routing is a **row in the dispatch table**, not a permission check made at
delivery time: `(transport, address, sender) → program` ("The dispatch
table" under "The filesystem" above, beside "Heads"). Delivery is a pure
function of the message and the rows as of that point in the log. No match →
recorded, nothing runs. A read (#135) is not routed by the table: the host
matches an HTTP path against the reads head and the table's http rows
together (exact, then the longest prefix; a read and a row never share a
path) and serves a read by a call, before anything is logged.

## Host

Everything that is not the machine is the host: transports + providers +
store + signer (`ARCH.md`, "The host"). Its surfaces into the machine are
the kernel's frames: admit, answer and call in; `wallet` (the signer) and
`emit` out. There is no execution service: commands run inside. The
boundary is a wire protocol (dag-cbor frames, WASI imports), not a language
interface, so a host can be reimplemented (the browser host is one)
without the machine noticing.

## Identity

- **One root identity key per instance.** Services derive keys under it
  (BRC-42); every record traces to the instance. The first record is its
  genesis, carried in a message from a derived identity that names the root
  (a BRC-100 wallet signs only with derived keys).
- **Every inbound record is signed by its source**, including host services.
  A service on another machine is just another identity exchanging signed
  messages; location is not part of the model.
- People, other instances and outside agents are known by their identity
  key and reached at their messagebox URL (#40): BRC-169 is only discovery
  (a handle → key and URL, the `resolve` program), not part of delivery.

## The shared store

Each instance has its own store (on the node host, one SQLite file per
instance). A program reads a record by naming its CID and can never
enumerate the store; holding a CID is the permission. Instances talk to
each other only by messages.

## What is stored

Inputs (the message log), the records programs append (threads, nodes,
emissions), and trees at the points something references them. Blocks are
not only dag-cbor: git objects (`git-raw`), wasm modules (`raw`), and bitcoin
data under their own hashes (dbl-sha2-256), read the IPLD way (#42, after
IPLD's bitcoin codecs, with bitcoind's field names) — typed nodes with links:

| codec | bytes | node |
|---|---|---|
| `bitcoin-block` (0xb0), CID = block hash | an 80-byte header | `{version, previousblockhash → link(bitcoin-block) \| null (genesis), merkleroot → link(bitcoin-tx), time, bits, nonce}` |
| `bitcoin-tx` (0xb1), CID = txid | a transaction | `{version, vin: [{txid → link(bitcoin-tx), vout, script, sequence} \| {coinbase, sequence}], vout: [{value, script}], locktime}` |
| `bitcoin-tx` (0xb1), CID = merkle hash | exactly 64 bytes, left ‖ right | a merkle node `[left → link, right → link]` |

`putblock` takes the raw bytes and checks their hash; the kernel decodes
none of them (FORMAT 19: no relationship table, nothing it derives from a
block's bytes). The 64-byte case is IPLD's convention: a merkle node
lives under `bitcoin-tx` (the tree's leaves are transactions), told apart by
its length. A 64-byte transaction would be ambiguous; it is malformed by
consensus-adjacent convention (Core refuses them, CVE-2017-12842), so 64
bytes always reads as a node. The header's merkle root names the root node
and each node its children, so a block's transaction tree is a DAG in the
store, held sparsely (the paths to the transactions held), and a
merkle proof is a walk down it (docs/CHAIN.md "Proofs"); a transaction's
inputs link what they spend, so the ancestry is a DAG too. Links to blocks
not held point at absent CIDs (sparse, and fine). Intermediate
trees and command output are recomputable and may be kept as cache or
dropped; nothing depends on them. Pruning is a capacity decision, never a
correctness one.

## The index: maps in the store and one state record

(Issue #30; built in the Zig kernel, `kernel-zig/src/index.zig`, `mst.zig`.)
The questions the scheduler asks — which entry is number n, which entry
admitted this message, where is this chain's tip, which threads are not
finished, which sleep until when, which await a reply to this message, what
points at this record, what tree does this head name — are answered by
**persistent maps kept as records in the store**, not by database tables.
Each query shape is its own map, keyed so that the question is a lookup, a
range or a prefix: `log` (n → entry), `unique` (message CID, or a libp2p `p2p` event record's CID → entry),
`chains` (origin → tip, seq), `updates` (origin ‖ seq → update), `threads`
(at ‖ origin), `resting` (0.8.0: the tip's step number ‖ origin), `sleepers`
(until ‖ origin), `awaits` (record ‖ at ‖ origin; and, 0.5.4, name ‖ 0 ‖ s ‖
origin for a thread resting on an event name, `s` the step number that began
the rest), `heads` (name → tree),
`events` (0.5.0, below: name ‖ 0 ‖ s ‖ i ‖ thread → a fact's record), `on` (0.5.2, below "Subscriptions": name ‖ 0 ‖ seq → the
subscription's update).

A map is a **Merkle search tree** of dag-cbor nodes (fan-out ~32; a key's
level is the leading zero 5-bit groups of its sha2-256). It is canonical —
the same pairs give the same root CID in whatever order they arrived — and
updated copy-on-write like a git tree: a change writes new nodes along one
path and shares every other node with the previous version, which stays
readable.

One **state record** names it all:
`{kind: "skein-state", format, log: <log tip>, cursor, steps, heads: <root>, index: {<map>: <root>…}}`
(0.8.0: `steps` the instance's step number so far — the greatest `ord` of any
thread update; format 11)
(`format` 1: every step's update carries its fuel; a store without it predates
fuel and is not run on).
Its CID is the instance's single mutable pointer; the store is otherwise a
pure key→bytes map of immutable records (SQLite today; IndexedDB in a
browser, RocksDB on a server, a chain for checkpoints). The maps are a
function of the log and the trees are canonical, so the state record is a
function of the log: two machines that consumed the same log have the same
state CID, and a bootstrap packet can ship the index for a reader to verify
rather than rebuild. Old spine nodes and old state records are prunable like
intermediate trees; the log and what live chains reach are not.

### The event index (0.5.0)

The `events` map is every fact the steps emitted (a `{kind: "event"}`
record whose name is under its app's own and no intention's, above
"emit"): `name ‖ 0 ‖ s ‖ i ‖ thread` → the record's CID, written from
each update's `emitted` when the update is recorded (the live path and a
rebuild alike). The place (0.8.0) is the event's step: `s` the instance's
step number of the update that lists it (its `ord`: every thread update the
scheduler appends takes the next one), `i` the record's index in `emitted`,
and the thread's origin, which orders nothing (it finds the update) —
numbers as every map's, so the key order is name, then (s, i): the order the
steps ran in, whichever thread and whichever entry drove them. Programs read it with the
**`events`** call:

```
events(q, len, out, cap) → n   preview1: skein.events(q, len, out, cap)
                               WIT:      events: func(query: list<u8>) -> result<list<u8>, string>
q        dag-cbor {name: <a name> | prefix: <a prefix of names>, after?: {s, i, thread: <cid>},
                   limit?: <n ≥ 1>, latest?: bool}
answer   dag-cbor [{name, place: {s, i, thread: <cid>}, cid: <the record's CID>, record: <the record>}]
```

A fact's place (0.8.0) is `{s, i, thread}`: `s` the instance's step number
of the update that lists it — every thread update the scheduler appends (a
step's, an errored step's, a shell's) carries the next one as `ord`, so `s`
is the order the steps ran in, whichever thread and whichever entry drove
them — `i` its index in that update's `emitted`, and `thread` the thread's
origin, which orders nothing (it finds the update). Newest last: the facts
under that name (or every name the prefix starts), by `s` then `i`, strictly
after `after`, with `latest` the last per name, the first `limit`.
A read, a pure function of the log as it stands before this step's update,
plus (0.8.0) the facts this step emitted so far — its in-VM callees' too, one
step — at the places its update will give them (`s` the step's own number,
known before it runs): the answer is exactly what the index gives once the
update is written, merged by place, `after`, `latest` and `limit` applied
alike. In a kernel `call` the committed index. Errors: `events: want {name: <a name> | prefix:
<a name prefix>, after?: {s, i, thread: <cid>}, limit?: <n > 0>,
latest?: bool}` · `events: the query is not dag-cbor`. The host reads the same
map from the store, no step (docs/MESSAGES.md "The event index (0.5.0)":
`GET /events/<name path>`).

**A thread finishing is a fact (design 2d, format 20).** When a thread's
update says `finished` or `errored`, the index states beside it the
kernel's own fact `kernel/thread/<the thread's origin, base32>`: the record
`{kind: "event", event: <that name>, app: "kernel", state, update: <the
update's CID>}` — the outcome and a pointer to the update, never the body
(the response is in the update, read by CID). Its place is the update's:
`s` its step number, `i` the length of its `emitted` (after the step's own
facts), `thread` the origin. It is not listed in the update's `emitted` (the
record names the update), so the index derives it from the update, the live
path and a rebuild alike. No app emits under `kernel/` (an app emits under
its own name; `kernel` is a reserved name, and root's `head` operation
refuses `<reserved>/app`). The host is handed it after the save as every
fact is (the front door's wait for a paused request); like any fact it steps
the instance's own `on` subscriptions and `await(<name>)` (design 2e).
Another instance reads it by source like any fact.

**An admitted request is a fact (design 2e, format 21).** Every admitted
entry that came through the route table — a client's request to an app's
route, a request to a kernel operation, and a subscription delivery (an event
entry) — states the kernel's fact `kernel/request/<the route's address>` (the
row's key: a request or read row's path, its one leading `/` dropped, or an
event row's name) when the entry is processed, before anything of it runs:
the record `{kind: "event", event: <that name>, app: "kernel", entry: <the
entry's CID>}`, a pointer, never the body. Its place is a step of its own
(the next step number), `i` 0, `thread` the entry's CID. A refused request is
no entry and states nothing; an address that makes no fact's name (`/`, a
trailing or doubled `/`) states nothing (a line is said). The route's handler
is the fact's one answerer: launched first through the one launching path,
its thread's origin marked `answers: <the entry>`, its args as before; then
every `on` subscription to the fact's name runs as a reaction (args `{event,
box, fn, place}`, launched by the fact's record, no claim on the answer), then
every thread awaiting the name. An event row and a request row of the same
address (`x/y` and `/x/y`, both held by the table) state the same name; the
entry the record points to tells them apart (a request entry carries
`request`, an event entry `name` and `event`).

### Subscriptions (0.5.2, 0.5.3)

A program subscribes its app to a fact's name, and ends that, with two calls
in its step:

```
on(name, len, fn, fn_len) → 0   preview1: skein.on(name, len, fn, fn_len)
                                WIT:      on: func(name: string, fn: string) -> result<_, string>
off(name, len, fn, fn_len) → 0  preview1: skein.off(name, len, fn, fn_len)
                                WIT:      off: func(name: string, fn: string) -> result<_, string>
```

`name` is a fact's name exactly — a slash path of segments, no empty
segment, no space or NUL, no intention's; no prefix, no wildcard — of any
app (reads are global). `fn` is a function of the calling app's own
programs: `"<role>.<fn>"`, or `"<fn>"` when the app's record (`<app>/app`)
names one program. The calling app is the app of the program running (the
thread's, or an in-VM callee's) when its record is installed. No manifest
entry, no permission, no filters. Kept when the step ends without error, in
the order made; an `on` the app already has (the same name, role and fn) and
an `off` of a subscription the app does not have change nothing; `off` takes
the same two arguments as `on` and ends that one subscription (0.5.3): the
app's others to the name stay. Refused in a kernel `call`.
Errors: ``on: "<name>" is not a fact's name (…)`` · ``on: "<role>" is not
a program of app <app> (…)`` · ``on: fn "<fn>": name its program,
"<role>.<fn>" (…)`` · ``on: the calling program is not installed (…)`` ·
the same for `off` · ``on: a call reads only (no entry, no writes)``.

Kernel state, replayed: one chain, origin `{kind: "on"}`, its updates the
calls as made — `{op: "on", name, app, role, fn, thread, input, at}`, `{op:
"off", name, app, role, fn, thread, input, at}` — and the `on` map, that chain applied
in order: name ‖ 0 ‖ the update's seq → the update (an `off` deletes the
name's key whose update names the same app, role and fn). So the subscriptions to a name, in
key order, are in the order they were made.

**Delivery.** A fact a step emits (the event index's, above), after the
emitting step's update, under the entry that drove it, steps every
subscription to its name, in that order, as the subscriptions stand after the
emitting step: each a thread launched by the fact's record, its program the
app's role as `<app>/app` names it now (none: nothing runs, a log line), its
args `{event: <the record's CID>, box: <the name>, fn, place: {s, i,
thread}}` — a fresh step at the emitting entry, no new log entry; the
handler reads its context from state. A subscription hears only the facts
that land after it exists (no history); one that never fires costs its key.
What a delivery derives is committed with the emitting entry, as everything
the entry's processing derives, and the cursor (the entries processed) with
it: so the cursor is the delivery mark — a kernel stopped in the middle of a
delivery commits nothing of the entry, and at its start it processes the
entry again from the cursor, each subscription stepped once. Replay launches
the same threads.

### A thread resting on an event name (0.5.4)

`on(name)` with no fn — preview1 `fn_len` 0, WIT an empty `fn` — rests the
calling THREAD on the name (the same name rule as above; refused in a kernel
`call`): its step ends with the thread `waiting`, its update listing
`restsOn: [{name, s}]` (0.8.0: `s` the step number of the update that began
the rest). It waits forever
by design: a resting thread is a stored record found by key, nothing scans
it. Every fact emitted under the name after that — after the emitting step's
update, under the entry that drove it, after the name's subscriptions —
wakes it: a step of the same thread at the emitting entry, its input carrying
`event: {event: <the record's CID>, box: <the name>, place: {s, i,
thread}}` beside its own context (its args, its tip). It rests on the name
again: each step's update carries its tip's `restsOn` forward, so the
woken step calls nothing to keep resting. Threads resting on one name wake
in the order they began resting (0.8.0: by the step number that began it).
The entries live in the waits index, `awaits`: name ‖ 0 ‖ s ‖ origin, beside the reply-keyed ones. A step that errors carries no
`restsOn` (it is not woken again). Committed with the emitting entry, as a
delivery is: a kernel stopped mid-wake commits nothing of the entry and wakes
each once from the cursor. Replay steps the same threads.

### No relationship table

There is no `edges` map and no `edges` call (FORMAT 19): the kernel keeps no
index of what points at what. Who spends an output is the chain service's
fact `chain/output/<txid>.<vout>` (`gohost/chain/facts.go`), read with
`events` and a `source`. A record's own fields that name other records
(an origin's `cause`, a kept record's `refs`) stay what they are,
fields of that record; `keep` lists a block on the step's update and
derives nothing from it.

## Checkpoints

A checkpoint is a commit of the log and the records it reaches, pushed as a
gib head. The head's outpoint timestamps the whole instance on chain;
rebuilding at any checkpoint is replay to there. gib's git↔chain mapping is
reused between the host's store and real repositories. Checkpointing is the
irreversible-sharing line.

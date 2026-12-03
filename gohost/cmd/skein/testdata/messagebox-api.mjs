// The messagebox app's standard API beyond send / list / acknowledge (skein-messagebox L3; agent-env
// plans/accounts-next/wp/L3-plan.md) against a host, through the clients as they are: the stock
// @bsv/message-box-client (BRC-33 JSON over AuthFetch) and 1sat-sdk's relay (BRC-231 dag-cbor). Used by
// cmd/skein TestBinaryMessageboxAPI.
//
// Usage: node messagebox-api.mjs <instance origin> <node_modules with @bsv/sdk, @bsv/message-box-client,
//        @ipld/dag-cbor, multiformats> [<a 1sat-sdk checkout>]
//
// 1. Root claims the instance and seeds the head onboard/index with the hosted keys (as
//    testdata/messagebox.mjs does).
// 2. Per stock-client install (the node_modules given; with a 1sat-sdk checkout also its
//    packages/actions install), with the client's own calls:
//    paging — A sends 7 to B's `paged`; B lists them in pages of 2; one page with maxPages 1 throws
//    (the server said hasMore; listMessagesLite, which throws it as it is); a limit of 3; B acknowledges the 2nd and 4th; pages of 2 again list the
//    other 5; an offset of 4 lists the last; listMessagesLite in pages of 2.
// 3. With a 1sat-sdk checkout, its relay.ts in place: D sends 3 to E, E lists them in one page (the
//    paging keys of the answer ignored), acknowledges them, lists none.
// Prints one JSON line for the Go test to check the instance's event index against. Any expectation
// not met: the error on stderr, exit 1. No network call but to the origin given.
import { createRequire } from 'node:module'
import { createHash } from 'node:crypto'
import { readFileSync, existsSync, realpathSync } from 'node:fs'
import { dirname, join } from 'node:path'
import { pathToFileURL } from 'node:url'

const [origin, modules, oneSat] = process.argv.slice(2)
const base = `${origin}/messagebox`

function fail (what) { throw new Error(what) }
function expect (cond, what) { if (!cond) fail(what) }
const same = (x, y) => JSON.stringify(x) === JSON.stringify(y)
/** The error text of a call that must fail. */
const refused = (p, what) => p.then((x) => fail(`${what} did not fail: ${JSON.stringify(x)}`), (err) => String(err.message))

/** The version of the package `name` whose entry is `entry` (its nearest package.json naming it). */
function versionOf (entry, name) {
  let d = dirname(realpathSync(entry))
  for (;;) {
    const p = join(d, 'package.json')
    if (existsSync(p)) {
      const j = JSON.parse(readFileSync(p, 'utf8'))
      if (j.name === name) return j.version
    }
    const up = dirname(d)
    if (up === d) return 'unknown'
    d = up
  }
}

const req = createRequire(join(modules, '_.js'))
const sdkPath = req.resolve('@bsv/sdk')
const { AuthFetch, ProtoWallet, PrivateKey } = await import(sdkPath)
const dagCbor = await import(req.resolve('@ipld/dag-cbor'))
const { CID } = await import(req.resolve('multiformats/cid'))
const { sha256 } = await import(req.resolve('multiformats/hashes/sha2'))

const keyHex = (k) => k.toPublicKey().toString()

// The stock-client installs to run: the node_modules given, then 1sat-sdk's.
const installs = [{ label: 'node_modules', root: modules }]
if (oneSat) installs.push({ label: '1sat-sdk', root: join(oneSat, 'packages', 'actions', 'node_modules') })
// Per install: A and G send; B and F are hosted recipients.
const people = installs.map(() => ({ a: PrivateKey.fromRandom(), g: PrivateKey.fromRandom(), b: PrivateKey.fromRandom(), f: PrivateKey.fromRandom() }))
const c = PrivateKey.fromRandom() // never hosted
const d = PrivateKey.fromRandom()
const e = PrivateKey.fromRandom()

// 1. Seed.
{
  const hosted = people.flatMap((p) => [keyHex(p.b), keyHex(p.f)])
  if (oneSat) hosted.push(keyHex(e))
  const keys = Object.fromEntries(hosted.map((h, i) => [h, `h${i}`]))
  const bytes = dagCbor.encode({ kind: 'onboard-index', handles: {}, keys })
  const cid = CID.createV1(dagCbor.code, await sha256.digest(bytes))
  const af = new AuthFetch(new ProtoWallet(PrivateKey.fromRandom()))
  const post = async (path, body) => {
    const r = await af.fetch(`${origin}${path}`, { method: 'POST', headers: { 'content-type': 'application/cbor' }, body: dagCbor.encode(body) })
    const b = Buffer.from(await r.arrayBuffer())
    expect(r.status === 200, `${path}: ${r.status} ${b.toString()}`)
  }
  await post('/kernel/claim', {})
  await post('/kernel/objects', { records: [{ cid, bytes }] })
  await post('/kernel/head', { name: 'onboard/index', tree: cid })
}

const out = { c: keyHex(c), runs: [], relay: null }

// 2. The stock client.
for (const [n, inst] of installs.entries()) {
  const r = createRequire(join(inst.root, '_.js'))
  const clientPath = r.resolve('@bsv/message-box-client')
  const { MessageBoxClient } = await import(clientPath)
  // The wallet from the @bsv/sdk this client itself loads.
  const csdkPath = createRequire(clientPath).resolve('@bsv/sdk')
  const csdk = await import(csdkPath)
  const p = people[n]
  const client = (k) => new MessageBoxClient({ walletClient: new csdk.ProtoWallet(csdk.PrivateKey.fromHex(k.toHex())), host: base, networkPreset: 'local' })
  const A = client(p.a)
  const B = client(p.b)
  const run = {
    install: inst.label,
    client: versionOf(clientPath, '@bsv/message-box-client'),
    sdk: versionOf(csdkPath, '@bsv/sdk'),
    a: keyHex(p.a),
    g: keyHex(p.g),
    b: keyHex(p.b),
    f: keyHex(p.f)
  }

  // Paging.
  {
    const box = 'paged'
    for (let i = 1; i <= 7; i++) {
      const s = await A.sendMessage({ recipient: run.b, messageBox: box, body: `p${i}` }, base)
      expect(s.status === 'success', `send p${i}: ${JSON.stringify(s)}`)
    }
    const list = async (opts) => (await B.listMessages({ messageBox: box, host: base, ...opts })).map((m) => ({ id: m.messageId, body: m.body }))
    const all = await list({ pageSize: 2 })
    expect(same(all.map((m) => m.body), ['p1', 'p2', 'p3', 'p4', 'p5', 'p6', 'p7']), `pages of 2: ${JSON.stringify(all)}`)
    run.pagedIds = all.map((m) => m.id)
    // listMessagesLite throws the paging error itself (listMessages folds every host's error into one).
    run.onePage = await refused(B.listMessagesLite({ messageBox: box, host: base, pageSize: 2, maxPages: 1 }), 'one page of 2 with maxPages 1')
    expect(run.onePage.includes('pagination exceeded'), `one page: ${run.onePage}`)
    const three = await list({ limit: 3 })
    expect(same(three.map((m) => m.body), ['p1', 'p2', 'p3']), `limit 3: ${JSON.stringify(three)}`)
    const ack = await B.acknowledgeMessage({ messageIds: [all[1].id, all[3].id], host: base })
    expect(ack === 'success', `acknowledge p2, p4: ${ack}`)
    const after = await list({ pageSize: 2 })
    expect(same(after.map((m) => m.body), ['p1', 'p3', 'p5', 'p6', 'p7']), `pages of 2 after the acknowledgment: ${JSON.stringify(after)}`)
    const last = await list({ offset: 4 })
    expect(same(last.map((m) => m.body), ['p7']), `offset 4: ${JSON.stringify(last)}`)
    const lite = await B.listMessagesLite({ messageBox: box, host: base, pageSize: 2 })
    expect(same(lite.map((m) => m.body), ['p1', 'p3', 'p5', 'p6', 'p7']), `listMessagesLite in pages of 2: ${JSON.stringify(lite.map((m) => m.body))}`)
    run.pagedAcked = [all[1].id, all[3].id]
  }

  out.runs.push(run)
}

// 3. 1sat-sdk's relay, as it is in the checkout.
if (oneSat) {
  const relayPath = join(oneSat, 'packages', 'actions', 'src', 'metanet', 'relay.ts')
  const relay = await import(pathToFileURL(relayPath).href)
  const rr = createRequire(relayPath)
  const rsdkPath = rr.resolve('@bsv/sdk')
  const rsdk = await import(rsdkPath)
  const rcbor = await import(rr.resolve('@ipld/dag-cbor'))
  const wallet = (k) => new rsdk.ProtoWallet(rsdk.PrivateKey.fromHex(k.toHex()))
  const D = wallet(d)
  const E = wallet(e)
  const box = 'paged-cbor'
  const r = { file: relayPath, sha256: createHash('sha256').update(readFileSync(relayPath)).digest('hex'), sdk: versionOf(rsdkPath, '@bsv/sdk'), d: keyHex(d), e: keyHex(e), ids: [] }
  for (let i = 1; i <= 3; i++) {
    const sent = await relay.sendCborMessage(D, base, r.e, box, rcbor.encode({ n: i }))
    expect(sent.status === 'success' && typeof sent.messageId === 'string', `relay send ${i}: ${JSON.stringify(sent)}`)
    r.ids.push(sent.messageId)
  }
  const listed = await relay.listCborMessages(E, base, box)
  expect(same(listed.map((m) => m.messageId), r.ids), `relay list: ${JSON.stringify(listed.map((m) => m.messageId))}`)
  expect(listed.every((m, i) => Buffer.from(m.body).equals(Buffer.from(rcbor.encode({ n: i + 1 })))), 'relay list: the bodies differ')
  const acked = await relay.acknowledgeCborMessages(E, base, r.ids)
  expect(acked.status === 'success', `relay acknowledge: ${JSON.stringify(acked)}`)
  expect((await relay.listCborMessages(E, base, box)).length === 0, 'relay list after the acknowledgment')
  out.relay = r
}

console.log(JSON.stringify(out))
process.exit(0)

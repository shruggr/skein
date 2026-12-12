// The messagebox app (skein-messagebox, event-first) against a host, through the clients as they are:
// the stock @bsv/message-box-client (BRC-33 JSON over AuthFetch) and 1sat-sdk's relay (BRC-231 dag-cbor
// over AuthFetch). Used by gohost/slice TestMessagebox and cmd/skein TestBinaryMessagebox.
//
// Usage: node messagebox.mjs <instance origin> <node_modules with @bsv/sdk, @bsv/message-box-client,
//        @ipld/dag-cbor, multiformats> [<a 1sat-sdk checkout>]
//
// 1. The recipients the clients use are HOSTED: each registers a handle through the skein-onboard app
//    installed in the same instance (a signed POST /onboard/register, the key's own signature under
//    [2, "skein register"]; all at once): each answers 200 with its handle certificate, which the
//    instance issues in the registration (onboard 0.8.0). The onboard app's fact onboard/key/<hex> is
//    what the messagebox's `hosted` reads.
// 2. The stock client, once from the node_modules given and, with a 1sat-sdk checkout, once more from
//    its packages/actions install: A sends 2 to B's `inbox` and 1 to B's `box two` (the stock client's
//    own messageId echoed); B lists both (each id `<tick>.<place>`; the times read with a plain signed
//    list); B acknowledges the older inbox message and the box-two one in ONE request; B lists both
//    again (the acknowledged ones gone); acknowledging an acknowledged id fails; a send to C (not hosted)
//    fails: the check's refusal is plain (403 ERR_ACCOUNT_REQUIRED, which the stock client reports as
//    "Failed to send message."); K is refused so until K registers through onboard, then A's send to K
//    succeeds; B acknowledging K's message (an id that is not B's) fails and K still lists it. Signed
//    sends made by hand (AuthFetch): to B's `raw` box with a messageId (echoed in its result) and without
//    (its result names the recipient only; no id in the answer); bodies the BRC-33 type cannot map are
//    refused plain with the messagebox's codes (400 ERR_BAD_BODY, ERR_INVALID_MESSAGE_BODY).
// 3. With a 1sat-sdk checkout: its relay.ts run in place (read only): D sends to E's
//    `transaction-delivery` (the answer {status} alone), E lists (the bytes, the sender, the id), acknowledges by
//    the listed id, lists again (gone); a send to C fails (AuthFetch throws the plain 403
//    ERR_ACCOUNT_REQUIRED, its body in the message); a BRC-231 body that is not canonical dag-cbor is
//    refused plain (400 ERR_INVALID_MESSAGE_BODY).
// Prints one JSON line (keys, ids, versions, the relay file's sha256) for the Go test to check the
// instance's event index against. Any expectation not met: the error on stderr, exit 1. No network
// call but to the origin given.
import { createRequire } from 'node:module'
import { createHash } from 'node:crypto'
import { readFileSync, existsSync, realpathSync } from 'node:fs'
import { dirname, join } from 'node:path'
import { pathToFileURL } from 'node:url'

const [origin, modules, oneSat] = process.argv.slice(2)
const base = `${origin}/messagebox`

function fail (what) { throw new Error(what) }
function expect (cond, what) { if (!cond) fail(what) }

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
const { AuthFetch, ProtoWallet, PrivateKey, Utils } = await import(sdkPath)

const keyHex = (k) => k.toPublicKey().toString()

/**
 * A sendMessage of `message` signed by `k`, as AuthFetch hands its answer back: `signed <status>
 * <body>` for a thread's answer, or `plain <status> <body>` for a refusal before the handler ran (a
 * row's check, the kernel's 401): a plain answer is what AuthFetch throws, its status and body's preview
 * in the error's `details`. The stock client folds a thrown send into "Failed to send message.".
 */
async function sendAnswer (k, message) {
  return rawSend(k, 'application/json', JSON.stringify({ message }))
}

/** A sendMessage of the bytes `body` (content type `ctype`) signed by `k`, answered as sendAnswer. */
async function rawSend (k, ctype, body) {
  return rawPost(k, '/sendMessage', ctype, body)
}

/** A POST of `route` (the bytes `body`, content type `ctype`) signed by `k`, answered as sendAnswer. */
async function rawPost (k, route, ctype, body) {
  try {
    const r = await new AuthFetch(new ProtoWallet(k)).fetch(`${base}${route}`, {
      method: 'POST', headers: { 'content-type': ctype }, body
    })
    return `signed ${r.status} ${await r.text()}`
  } catch (err) {
    if (err.details?.status == null) throw err
    return `plain ${err.details.status} ${err.details.bodyPreview ?? ''}`
  }
}

/** A JSON listMessages of `box` signed by `k` (AuthFetch): the messages as the server answered them. */
async function rawList (k, box) {
  const r = await new AuthFetch(new ProtoWallet(k)).fetch(`${base}/listMessages`, {
    method: 'POST', headers: { 'content-type': 'application/json' }, body: JSON.stringify({ messageBox: box })
  })
  const v = JSON.parse(await r.text())
  expect(r.status === 200 && v.status === 'success', `raw list ${box}: ${r.status} ${JSON.stringify(v)}`)
  return v.messages
}

/** A delivery id: the `in` fact's version, `<tick>.<place>`, decimal. */
const idForm = /^(0|[1-9][0-9]*)\.[1-9][0-9]*$/

// The stock-client installs to run: the node_modules given, then 1sat-sdk's.
const installs = [{ label: 'node_modules', root: modules }]
if (oneSat) installs.push({ label: '1sat-sdk', root: join(oneSat, 'packages', 'actions', 'node_modules') })
const people = installs.map(() => ({ a: PrivateKey.fromRandom(), b: PrivateKey.fromRandom() }))
const c = PrivateKey.fromRandom()
const d = PrivateKey.fromRandom()
const e = PrivateKey.fromRandom()

/** Each key registers its handle through the onboard app (all at once): 200 each, its certificate. */
function registered (status, text, key, handle) {
  if (status !== 200) return false
  const v = JSON.parse(text)
  return v.handle === handle && v.identityKey === keyHex(key) && v.certificate?.subject === keyHex(key) && typeof v.keyringForSubject === 'object'
}

async function register (list) {
  await Promise.all(list.map(async ({ key, handle }) => {
    const w = new ProtoWallet(key)
    const { signature } = await w.createSignature({
      protocolID: [2, 'skein register'], keyID: handle, counterparty: 'anyone',
      data: Utils.toArray(`register ${handle}@localhost`, 'utf8')
    })
    const r = await new AuthFetch(w).fetch(`${origin}/onboard/register`, {
      method: 'POST', headers: { 'content-type': 'application/json' },
      body: JSON.stringify({ username: handle, identityKey: keyHex(key), signature: Utils.toHex(signature) })
    })
    const text = await r.text()
    expect(registered(r.status, text, key, handle), `register ${handle}: ${r.status} ${text}`)
  }))
}

// 1. The recipients are hosted.
{
  const list = people.map((p, i) => ({ key: p.b, handle: `h${i}` }))
  if (oneSat) list.push({ key: e, handle: 'e0' })
  await register(list)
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
  const { a, b } = people[n]
  const client = (k) => new MessageBoxClient({ walletClient: new csdk.ProtoWallet(csdk.PrivateKey.fromHex(k.toHex())), host: base, networkPreset: 'local' })
  const A = client(a)
  const B = client(b)
  const bHex = keyHex(b)
  const run = { install: inst.label, client: versionOf(clientPath, '@bsv/message-box-client'), sdk: versionOf(csdkPath, '@bsv/sdk'), a: keyHex(a), b: bHex }

  for (const [box, body] of [['inbox', 'inbox 1'], ['inbox', 'inbox 2'], ['box two', { note: 'box two 1' }]]) {
    const s = await A.sendMessage({ recipient: bHex, messageBox: box, body }, base)
    expect(s.status === 'success' && typeof s.messageId === 'string', `send ${body}: ${JSON.stringify(s)}`)
  }
  const list = async (box) => (await B.listMessages({ messageBox: box, host: base })).map((m) => ({ id: m.messageId, body: m.body, sender: m.sender }))
  const inbox = await list('inbox')
  const two = await list('box two')
  expect(inbox.length === 2 && two.length === 1, `first lists: ${JSON.stringify({ inbox, two })}`)
  for (const m of [...inbox, ...two]) expect(m.sender === run.a && idForm.test(m.id), `sender ${m.sender}, id ${m.id}`)
  // The times, as the server lists them: {id: createdAt}.
  run.times = {}
  for (const box of ['inbox', 'box two']) {
    for (const m of await rawList(b, box)) {
      expect(m.createdAt === m.updatedAt && m.sender === run.a, `raw list ${box}: ${JSON.stringify(m)}`)
      run.times[m.messageId] = m.createdAt
    }
  }
  const older = inbox.find((m) => m.body === 'inbox 1') ?? fail(`no "inbox 1": ${JSON.stringify(inbox)}`)
  const newer = inbox.find((m) => m.body === 'inbox 2') ?? fail(`no "inbox 2": ${JSON.stringify(inbox)}`)
  expect(two[0].body?.note === 'box two 1', `box two body: ${JSON.stringify(two[0].body)}`)
  run.inbox = [older.id, newer.id]
  run.boxTwo = [two[0].id]

  const ack = await B.acknowledgeMessage({ messageIds: [older.id, two[0].id], host: base })
  expect(ack === 'success', `acknowledge: ${ack}`)
  const inbox2 = await list('inbox')
  const two2 = await list('box two')
  expect(inbox2.length === 1 && inbox2[0].id === newer.id && two2.length === 0, `lists after the acknowledgment: ${JSON.stringify({ inbox2, two2 })}`)
  run.reack = await B.acknowledgeMessage({ messageIds: [older.id], host: base }).then((x) => fail(`acknowledged twice: ${x}`), (err) => String(err.message))
  run.unhosted = await A.sendMessage({ recipient: out.c, messageBox: 'inbox', body: 'nobody' }, base).then((x) => fail(`sent to C: ${JSON.stringify(x)}`), (err) => String(err.message))
  run.unhosted += ' | ' + await sendAnswer(a, { recipient: out.c, messageBox: 'inbox', body: 'nobody' })
  // K: refused until it registers through onboard, then hosted.
  const k = PrivateKey.fromRandom()
  run.k = keyHex(k)
  run.late = await A.sendMessage({ recipient: run.k, messageBox: 'inbox', body: 'too early' }, base).then((x) => fail(`sent to K before it registered: ${JSON.stringify(x)}`), (err) => String(err.message))
  run.late += ' | ' + await sendAnswer(a, { recipient: run.k, messageBox: 'inbox', body: 'too early' })
  expect(run.late.includes('Failed to send message.') && run.late.includes('plain 403') && run.late.includes('ERR_ACCOUNT_REQUIRED'), `K before it registered: ${run.late}`)
  await register([{ key: k, handle: `k${n}` }])
  const sentK = await A.sendMessage({ recipient: run.k, messageBox: 'inbox', body: 'in time' }, base)
  expect(sentK.status === 'success', `A to K after it registered: ${JSON.stringify(sentK)}`)
  // An id that is not B's: K's message, acknowledged by B, fails; K still lists it.
  const K = client(k)
  const toK = (await K.listMessages({ messageBox: 'inbox', host: base })).map((m) => m.messageId)
  expect(toK.length === 1 && idForm.test(toK[0]), `K's list: ${JSON.stringify(toK)}`)
  run.kId = toK[0]
  run.notMine = await B.acknowledgeMessage({ messageIds: [run.kId], host: base }).then((x) => fail(`B acknowledged K's message: ${x}`), (err) => String(err.message))
  run.notMine += ' | ' + await rawPost(b, '/acknowledgeMessage', 'application/json', JSON.stringify({ messageIds: [run.kId] }))
  run.reack += ' | ' + await rawPost(b, '/acknowledgeMessage', 'application/json', JSON.stringify({ messageIds: [older.id] }))
  const toK2 = (await K.listMessages({ messageBox: 'inbox', host: base })).map((m) => m.messageId)
  expect(toK2.length === 1 && toK2[0] === run.kId, `K's list after B's acknowledgment: ${JSON.stringify(toK2)}`)

  // Sends by hand: the answer carries no id made by the server; the client's own messageId echoed.
  const withId = await sendAnswer(a, { recipient: bHex, messageBox: 'raw', body: 'with an id', messageId: 'client-id-1' })
  const withIdBody = JSON.parse(withId.slice('signed 200 '.length))
  expect(withId.startsWith('signed 200 ') && withIdBody.status === 'success' && Object.keys(withIdBody).sort().join() === 'message,results,status' &&
    withIdBody.results.length === 1 && withIdBody.results[0].recipient === bHex && withIdBody.results[0].messageId === 'client-id-1' && Object.keys(withIdBody.results[0]).length === 2,
  `a send with a messageId: ${withId}`)
  const noId = await sendAnswer(a, { recipient: bHex, messageBox: 'raw', body: 'without an id' })
  const noIdBody = JSON.parse(noId.slice('signed 200 '.length))
  expect(noId.startsWith('signed 200 ') && noIdBody.status === 'success' && Object.keys(noIdBody).sort().join() === 'message,results,status' &&
    noIdBody.results.length === 1 && noIdBody.results[0].recipient === bHex && Object.keys(noIdBody.results[0]).length === 1,
  `a send without a messageId: ${noId}`)
  const raw = await B.listMessages({ messageBox: 'raw', host: base })
  expect(raw.length === 2 && raw.every((m) => idForm.test(m.messageId) && m.sender === run.a) && raw.map((m) => m.body).sort().join() === 'with an id,without an id', `B's raw box: ${JSON.stringify(raw)}`)
  run.raw = raw.map((m) => m.messageId)
  // Bodies the type cannot map: refused plain, the messagebox's codes.
  run.badJson = await rawSend(a, 'application/json', '{"message":')
  run.noBody = await sendAnswer(a, { recipient: bHex, messageBox: 'inbox' })
  expect(run.badJson.startsWith('plain 400') && run.badJson.includes('ERR_BAD_BODY'), `not JSON: ${run.badJson}`)
  expect(run.noBody.startsWith('plain 400') && run.noBody.includes('ERR_INVALID_MESSAGE_BODY'), `no body: ${run.noBody}`)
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
  const box = 'transaction-delivery'
  const body = rcbor.encode({ amount: 1, note: 'm1' })
  const r = { file: relayPath, sha256: createHash('sha256').update(readFileSync(relayPath)).digest('hex'), sdk: versionOf(rsdkPath, '@bsv/sdk'), d: keyHex(d), e: keyHex(e) }
  const sent = await relay.sendCborMessage(D, base, r.e, box, body)
  expect(sent.status === 'success' && Object.keys(sent).length === 1, `relay send: ${JSON.stringify(sent)}`)
  const listed = await relay.listCborMessages(E, base, box)
  expect(listed.length === 1, `relay list: ${listed.length}`)
  expect(idForm.test(listed[0].messageId), `relay list id ${listed[0].messageId}`)
  r.messageId = listed[0].messageId
  expect(Buffer.from(listed[0].body).equals(Buffer.from(body)), 'relay list: the body bytes differ')
  expect(Buffer.from(listed[0].sender).toString('hex') === r.d, 'relay list: the sender differs')
  const acked = await relay.acknowledgeCborMessages(E, base, [r.messageId])
  expect(acked.status === 'success', `relay acknowledge: ${JSON.stringify(acked)}`)
  const after = await relay.listCborMessages(E, base, box)
  expect(after.length === 0, `relay list after the acknowledgment: ${after.length}`)
  r.unhosted = await relay.sendCborMessage(D, base, out.c, box, body).then((x) => fail(`relay sent to C: ${JSON.stringify(x)}`), (err) => String(err.message))
  // A BRC-231 body that is not canonical dag-cbor (a map's keys out of order): the type's refusal.
  r.nonCanonical = await relay.sendCborMessage(D, base, r.e, box, Uint8Array.from([0xa2, 0x61, 0x7a, 0x01, 0x61, 0x61, 0x02])).then((x) => fail(`relay sent a non-canonical body: ${JSON.stringify(x)}`), (err) => String(err.message))
  expect(r.nonCanonical.includes('HTTP 400') && r.nonCanonical.includes('ERR_INVALID_MESSAGE_BODY'), `non-canonical: ${r.nonCanonical}`)
  out.relay = r
}

console.log(JSON.stringify(out))
process.exit(0)

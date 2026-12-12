// The messagebox app's standard API beyond send / list / acknowledge (skein-messagebox L3; agent-env
// plans/accounts-next/wp/L3-plan.md) against a host, through the clients as they are: the stock
// @bsv/message-box-client (BRC-33 JSON over AuthFetch) and 1sat-sdk's relay (BRC-231 dag-cbor). Used by
// cmd/skein TestBinaryMessageboxAPI.
//
// Usage: node messagebox-api.mjs <instance origin> <node_modules with @bsv/sdk, @bsv/message-box-client,
//        @ipld/dag-cbor, multiformats> [<a 1sat-sdk checkout>]
//
// 1. The hosted keys register their handles through the skein-onboard app installed in the same
//    instance (as testdata/messagebox.mjs does: all at once, 200 each with its certificate).
// 2. Per stock-client install (the node_modules given; with a 1sat-sdk checkout also its
//    packages/actions install), with the client's own calls:
//    paging — A sends 7 to B's `paged`; B lists them in pages of 2; one page with maxPages 1 throws
//    (the server said hasMore; listMessagesLite, which throws it as it is); a limit of 3; B acknowledges the 2nd and 4th; pages of 2 again list the
//    other 5; an offset of 4 lists the last; listMessagesLite in pages of 2.
//    permissions — B blocks A in `inbox`; the get, the blocked send (the check's plain 403
//    ERR_DELIVERY_BLOCKED, and the client's own refusal after its quote), the quote; B blocks the box and allows A: A sends, G is
//    blocked; the list and a page of it; a positive fee refused (no payments yet); notifications: B
//    denies A, the status, the peers; G's quote is 0 and its notification arrives (no 10-satoshi
//    default); A's is refused; C (not hosted) may not set a permission but may ask for a quote.
//    batch — A sends one message to B and F (both get it); F blocks the box; the multi-quote names F
//    blocked; A's batch to B and F reaches B only (F listed blocked by the client); to F alone none is
//    sent; a batch naming C (not hosted) is refused whole.
//    devices — B registers t1 (twice: the same id) and t2; the list, newest first, masked; a page;
//    t1 unregistered (a signed AuthFetch request: no stock client has the call), twice; F registers t2
//    too (its own id); C (not hosted) may neither register nor unregister, but may list (none).
// 3. With a 1sat-sdk checkout, its relay.ts in place: D sends 3 to E (each answered {status} alone), E
//    lists them in one page (the paging keys of the answer ignored; the ids `<tick>.<place>`),
//    acknowledges them by those ids, lists none.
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
const { AuthFetch, ProtoWallet, PrivateKey, Utils } = await import(sdkPath)

const keyHex = (k) => k.toPublicKey().toString()

/**
 * A sendMessage of `message` signed by `k`, as AuthFetch hands its answer back: `signed <status>
 * <body>` for a thread's answer, or `plain <status> <body>` for a refusal before the handler ran (a
 * row's check, the kernel's 401): a plain answer is what AuthFetch throws, its status and body's preview
 * in the error's `details`. The stock client folds a thrown send into "Failed to send message.".
 */
async function sendAnswer (k, message) {
  try {
    const r = await new AuthFetch(new ProtoWallet(k)).fetch(`${base}/sendMessage`, {
      method: 'POST', headers: { 'content-type': 'application/json' }, body: JSON.stringify({ message })
    })
    return `signed ${r.status} ${await r.text()}`
  } catch (err) {
    if (err.details?.status == null) throw err
    return `plain ${err.details.status} ${err.details.bodyPreview ?? ''}`
  }
}

// The stock-client installs to run: the node_modules given, then 1sat-sdk's.
const installs = [{ label: 'node_modules', root: modules }]
if (oneSat) installs.push({ label: '1sat-sdk', root: join(oneSat, 'packages', 'actions', 'node_modules') })
// Per install: A and G send; B and F are hosted recipients.
const people = installs.map(() => ({ a: PrivateKey.fromRandom(), g: PrivateKey.fromRandom(), b: PrivateKey.fromRandom(), f: PrivateKey.fromRandom() }))
const c = PrivateKey.fromRandom() // never hosted
const d = PrivateKey.fromRandom()
const e = PrivateKey.fromRandom()

// 1. The hosted keys register through onboard (all at once): 200 each, its certificate issued by the
//    instance in the registration (onboard 0.8.0).
{
  const list = people.flatMap((p, i) => [{ key: p.b, handle: `b${i}` }, { key: p.f, handle: `f${i}` }])
  if (oneSat) list.push({ key: e, handle: 'e0' })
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
    const v = r.status === 200 ? JSON.parse(text) : {}
    expect(v.handle === handle && v.identityKey === keyHex(key) && v.certificate?.subject === keyHex(key) && typeof v.keyringForSubject === 'object', `register ${handle}: ${r.status} ${text}`)
  }))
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

  // Permissions (no payments: -1 blocked, 0 allowed; no permission is 0 for every box).
  {
    const G = client(p.g)
    const C = client(c)
    const box = 'inbox'
    await B.setMessageBoxPermission({ messageBox: box, sender: run.a, recipientFee: -1 }, base)
    const got = await B.getMessageBoxPermission({ recipient: run.b, messageBox: box, sender: run.a }, base)
    expect(got != null && got.recipientFee === -1 && got.status === 'blocked' && got.sender === run.a && got.messageBox === box, `get A's: ${JSON.stringify(got)}`)
    expect(Number.isFinite(Date.parse(got.createdAt)) && Number.isFinite(Date.parse(got.updatedAt)), `get times: ${JSON.stringify(got)}`)
    const none = await B.getMessageBoxPermission({ recipient: run.b, messageBox: box }, base)
    expect(none === null, `get box-wide before any: ${JSON.stringify(none)}`)
    run.blocked = await refused(A.sendMessage({ recipient: run.b, messageBox: box, body: 'blocked 1' }, base), 'a send A is blocked from')
    run.blocked += ' | ' + await sendAnswer(p.a, { recipient: run.b, messageBox: box, body: 'blocked 1' })
    expect(run.blocked.includes('Failed to send message.') && run.blocked.includes('plain 403') && run.blocked.includes('ERR_DELIVERY_BLOCKED'), `blocked send: ${run.blocked}`)
    run.blockedChecked = await refused(A.sendMessage({ recipient: run.b, messageBox: box, body: 'blocked 2', checkPermissions: true }, base), 'a checked send A is blocked from')
    expect(run.blockedChecked.includes('You have been blocked'), `blocked checked send: ${run.blockedChecked}`)
    const q = await A.getMessageBoxQuote({ recipient: run.b, messageBox: box }, base)
    expect(q.recipientFee === -1 && q.deliveryFee === 0 && typeof q.deliveryAgentIdentityKey === 'string', `quote: ${JSON.stringify(q)}`)
    run.agent = q.deliveryAgentIdentityKey
    // Box-wide blocked, A allowed: A's own permission wins.
    await B.setMessageBoxPermission({ messageBox: box, recipientFee: -1 }, base)
    await B.setMessageBoxPermission({ messageBox: box, sender: run.a, recipientFee: 0 }, base)
    const sent = await A.sendMessage({ recipient: run.b, messageBox: box, body: 'allowed 1', checkPermissions: true }, base)
    expect(sent.status === 'success', `A's send after it is allowed: ${JSON.stringify(sent)}`)
    run.gBlocked = await refused(G.sendMessage({ recipient: run.b, messageBox: box, body: 'blocked 3' }, base), 'a send G is blocked from (box-wide)')
    run.gBlocked += ' | ' + await sendAnswer(p.g, { recipient: run.b, messageBox: box, body: 'blocked 3' })
    expect(run.gBlocked.includes('Failed to send message.') && run.gBlocked.includes('plain 403') && run.gBlocked.includes('ERR_DELIVERY_BLOCKED'), `G's send: ${run.gBlocked}`)
    const inbox = await B.listMessages({ messageBox: box, host: base })
    expect(same(inbox.map((m) => m.body), ['allowed 1']) && inbox[0].sender === run.a, `B's inbox: ${JSON.stringify(inbox)}`)
    const perms = await B.listMessageBoxPermissions(undefined, base)
    expect(perms.length === 2 && perms[0].sender === null && perms[0].recipientFee === -1 && perms[1].sender === run.a && perms[1].recipientFee === 0 && perms[1].status === 'always_allow', `list: ${JSON.stringify(perms)}`)
    const page = await B.listMessageBoxPermissions({ messageBox: box, limit: 1, offset: 1 }, base)
    expect(page.length === 1 && page[0].sender === run.a, `list page: ${JSON.stringify(page)}`)
    // No payments yet: a positive fee is refused when it is set.
    run.paid = await refused(B.setMessageBoxPermission({ messageBox: box, recipientFee: 5 }, base), 'a positive fee')
    expect(run.paid.includes('HTTP 400') && run.paid.includes('does not take payments'), `a positive fee: ${run.paid}`)
    // notifications: no 10-satoshi default here; a peer denied is blocked.
    await B.denyNotificationsFromPeer(run.a, base)
    const st = await B.checkPeerNotificationStatus(run.a, base)
    expect(st != null && st.status === 'blocked', `notification status of A: ${JSON.stringify(st)}`)
    const peers = await B.listPeerNotifications(base)
    expect(peers.length === 1 && peers[0].sender === run.a && peers[0].messageBox === 'notifications', `notification peers: ${JSON.stringify(peers)}`)
    const nq = await G.getMessageBoxQuote({ recipient: run.b, messageBox: 'notifications' }, base)
    expect(nq.recipientFee === 0, `notifications quote for G: ${JSON.stringify(nq)}`)
    const note = await G.sendNotification(run.b, 'n1', base)
    expect(note.status === 'success', `G's notification: ${JSON.stringify(note)}`)
    const notes = await B.listMessages({ messageBox: 'notifications', host: base })
    expect(same(notes.map((m) => m.body), ['n1']), `B's notifications: ${JSON.stringify(notes)}`)
    run.aNotify = await refused(A.sendNotification(run.b, 'n2', base), "A's notification (denied)")
    // A box whose name the query string must escape (a space, a slash, a non-ASCII letter).
    const odd = 'box two/\u00e9'
    await B.setMessageBoxPermission({ messageBox: odd, sender: run.g, recipientFee: -1 }, base)
    const oddGot = await B.getMessageBoxPermission({ recipient: run.b, messageBox: odd, sender: run.g }, base)
    expect(oddGot != null && oddGot.messageBox === odd && oddGot.recipientFee === -1, `get of an escaped box: ${JSON.stringify(oddGot)}`)
    const oddList = await B.listMessageBoxPermissions({ messageBox: odd }, base)
    expect(oddList.length === 1 && oddList[0].sender === run.g, `list of an escaped box: ${JSON.stringify(oddList)}`)
    // A key with no mailbox here manages nothing; it may still ask for a quote.
    run.cSet = await refused(C.setMessageBoxPermission({ messageBox: box, recipientFee: -1 }, base), "C's set")
    expect(run.cSet.includes('HTTP 403'), `C's set: ${run.cSet}`)
    const cq = await C.getMessageBoxQuote({ recipient: run.b, messageBox: box }, base)
    expect(cq.recipientFee === -1, `C's quote (box-wide blocked): ${JSON.stringify(cq)}`)
  }

  // Batch send (sendMessageToRecipients: it always quotes first, and drops the blocked).
  {
    const F = client(p.f)
    const box = 'news'
    const first = await A.sendMessageToRecipients({ recipients: [run.b, run.f], messageBox: box, body: 'hello all', skipEncryption: true }, base)
    expect(first.status === 'success' && first.sent.length === 2 && first.blocked.length === 0 && first.failed.length === 0, `batch to B and F: ${JSON.stringify(first)}`)
    expect(same(first.sent.map((x) => x.recipient), [run.b, run.f]), `batch results: ${JSON.stringify(first.sent)}`)
    for (const [who, k] of [[B, run.b], [F, run.f]]) {
      const got = await who.listMessages({ messageBox: box, host: base })
      expect(same(got.map((m) => m.body), ['hello all']) && got[0].sender === run.a, `${k}'s news: ${JSON.stringify(got)}`)
    }
    await F.setMessageBoxPermission({ messageBox: box, recipientFee: -1 }, base)
    const mq = await A.getMessageBoxQuote({ recipient: [run.b, run.f], messageBox: box }, base)
    expect(mq.quotesByRecipient.length === 2 && same(mq.blockedRecipients, [run.f]) && mq.totals.totalForPayableRecipients === 0, `multi-quote: ${JSON.stringify(mq)}`)
    const second = await A.sendMessageToRecipients({ recipients: [run.b, run.f], messageBox: box, body: 'hello again', skipEncryption: true }, base)
    expect(second.status === 'success' && same(second.sent.map((x) => x.recipient), [run.b]) && same(second.blocked, [run.f]), `batch with F blocking: ${JSON.stringify(second)}`)
    const onlyF = await A.sendMessageToRecipients({ recipients: [run.f], messageBox: box, body: 'to F only', skipEncryption: true }, base)
    expect(onlyF.status === 'error' && onlyF.description === 'All 1 recipients are blocked.', `batch to F alone: ${JSON.stringify(onlyF)}`)
    const withC = await A.sendMessageToRecipients({ recipients: [run.b, out.c], messageBox: box, body: 'with C', skipEncryption: true }, base)
    expect(withC.status === 'error' && withC.description === 'Batch send failed.' && withC.sent.length === 0, `batch naming C: ${JSON.stringify(withC)}`)
    run.batchIds = first.sent.map((x) => x.messageId)
    const bNews = await B.listMessages({ messageBox: box, host: base })
    expect(same(bNews.map((m) => m.body), ['hello all', 'hello again']), `B's news at the end: ${JSON.stringify(bNews)}`)
  }

  // Device registrations (stored and listed; no push): one per identity and token.
  {
    const F = client(p.f)
    const C = client(c)
    run.t1 = `fcm-${n}-one:${'a'.repeat(40)}`
    run.t2 = `fcm-${n}-two:${'b'.repeat(40)}`
    const r1 = await B.registerDevice({ fcmToken: run.t1, deviceId: 'phone', platform: 'ios' }, base)
    expect(r1.status === 'success' && Number.isSafeInteger(r1.deviceId) && r1.deviceId > 0, `register t1: ${JSON.stringify(r1)}`)
    const again = await B.registerDevice({ fcmToken: run.t1, deviceId: 'phone', platform: 'ios' }, base)
    expect(again.deviceId === r1.deviceId, `register t1 again: ${JSON.stringify(again)} (first ${r1.deviceId})`)
    const r2 = await B.registerDevice({ fcmToken: run.t2, platform: 'android' }, base)
    expect(r2.deviceId !== r1.deviceId, `register t2: ${JSON.stringify(r2)}`)
    const ds = await B.listRegisteredDevices(base)
    expect(ds.length === 2 && ds[0].id === r2.deviceId && ds[1].id === r1.deviceId, `B's devices: ${JSON.stringify(ds)}`)
    expect(ds[0].fcmToken === `...${run.t2.slice(-10)}` && ds[0].deviceId === null && ds[0].platform === 'android' && ds[0].active === true, `B's newest device: ${JSON.stringify(ds[0])}`)
    expect(ds[1].deviceId === 'phone' && ds[1].platform === 'ios', `B's first device: ${JSON.stringify(ds[1])}`)
    const one = await B.listRegisteredDevices(base, { limit: 1, offset: 1 })
    expect(one.length === 1 && one[0].id === r1.deviceId, `B's devices, limit 1 offset 1: ${JSON.stringify(one)}`)
    // unregisterDevice: no stock client has a call for it; a signed request as the client signs its own.
    // A refusal before the handler (the row's check) is plain: AuthFetch throws it, its status and body's
    // preview in the error's details.
    const unregister = async (k, token) => {
      const af = new csdk.AuthFetch(new csdk.ProtoWallet(csdk.PrivateKey.fromHex(k.toHex())))
      try {
        const res = await af.fetch(`${base}/unregisterDevice`, { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ fcmToken: token }) })
        return { status: res.status, body: await res.json() }
      } catch (err) {
        if (err.details?.status == null) throw err
        return { status: err.details.status, body: JSON.parse(err.details.bodyPreview ?? '{}'), plain: true }
      }
    }
    const u1 = await unregister(p.b, run.t1)
    expect(u1.status === 200 && u1.body.status === 'success' && u1.body.message === 'Device unregistered from push notifications', `unregister t1: ${JSON.stringify(u1)}`)
    const u2 = await unregister(p.b, run.t1)
    expect(u2.status === 200 && u2.body.status === 'success', `unregister t1 again: ${JSON.stringify(u2)}`)
    const ds2 = await B.listRegisteredDevices(base)
    expect(ds2.length === 1 && ds2[0].id === r2.deviceId, `B's devices after unregistering t1: ${JSON.stringify(ds2)}`)
    // Another identity on the same token: its own registration (B's untouched).
    const rf = await F.registerDevice({ fcmToken: run.t2, platform: 'android' }, base)
    expect(rf.deviceId !== r2.deviceId, `F on t2: ${JSON.stringify(rf)}`)
    expect((await F.listRegisteredDevices(base)).length === 1 && (await B.listRegisteredDevices(base)).length === 1, 'F and B each one device')
    // A key with no mailbox here has nothing to register.
    run.cRegister = await refused(C.registerDevice({ fcmToken: 'c-token' }, base), "C's register")
    expect(run.cRegister.includes('HTTP 403'), `C's register: ${run.cRegister}`)
    const uc = await unregister(c, 'c-token')
    expect(uc.status === 403 && uc.plain === true && uc.body.code === 'ERR_ACCOUNT_REQUIRED', `C's unregister: ${JSON.stringify(uc)}`)
    const cl = await C.listRegisteredDevices(base)
    expect(cl.length === 0, `C's devices (a read, open): ${JSON.stringify(cl)}`)
    run.devices = { b1: r1.deviceId, b2: r2.deviceId, f2: rf.deviceId }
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
    expect(sent.status === 'success' && Object.keys(sent).length === 1, `relay send ${i}: ${JSON.stringify(sent)}`)
  }
  const listed = await relay.listCborMessages(E, base, box)
  r.ids = listed.map((m) => m.messageId)
  expect(r.ids.length === 3 && r.ids.every((id) => /^(0|[1-9][0-9]*)\.[1-9][0-9]*$/.test(id)), `relay list: ${JSON.stringify(r.ids)}`)
  expect(listed.every((m, i) => Buffer.from(m.body).equals(Buffer.from(rcbor.encode({ n: i + 1 })))), 'relay list: the bodies differ')
  const acked = await relay.acknowledgeCborMessages(E, base, r.ids)
  expect(acked.status === 'success', `relay acknowledge: ${JSON.stringify(acked)}`)
  expect((await relay.listCborMessages(E, base, box)).length === 0, 'relay list after the acknowledgment')
  out.relay = r
}

console.log(JSON.stringify(out))
process.exit(0)

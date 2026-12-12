// The onboard app (skein-onboard `next`, event-first; onboard 0.8.0: the instance is the certifier)
// against a host, through @bsv/sdk as it is: the page's own calls (AC src/host.ts: the manifest, search,
// resolve; register and profile over AuthFetch) and the page's checks of a registration's certificate
// (AC src/wallet.ts: its type, subject and certifier; the signature verifies; the holder's fields decrypt
// with the keyring). Used by gohost/slice TestOnboard and cmd/skein TestBinaryOnboard. The certifier is
// the instance's own identity key, which the manifest names; the Go test gives it (its card's identity).
//
// Usage: node onboard.mjs <instance origin> <node_modules with @bsv/sdk and @ipld/dag-cbor> <JSON:
//        {mode: "full" | "binary-1" | "binary-2", identity: <the instance's identity key, hex>,
//         a: <A's private key hex>}>
//
//   full      1 manifest · 2 search (availability) · 3 A registers alice → 200, the page's checks ·
//             4 refusals (taken, a second handle, reserved, a bad signature, another key, unsigned) ·
//             5 A registers alice again → 200, a new serial; twice at once → two 200s, two serials ·
//             6 C registers carol → 200, then D → 409 · 7 E registers eve (the Go test
//             holds the instance's commit turn a while once eve's binding is stated): resolve 503, then
//             200 · 8 A's profile, served by resolve; refusals · 9 resolve and search
//   binary-1  1, 2, a resolve 404, 4's refusals that need no handle, then A registers alice → 200 and
//             the page's checks
//   binary-2  (the binary started again on the same home) 1, then resolve alice → 200 and the page's
//             checks on its copy; A's profile; search; B registers alice → 409
// Prints one JSON line for the Go test. Any expectation not met: the error on stderr, exit 1. No
// network call but to the origin given.
import { createRequire } from 'node:module'
import { join } from 'node:path'

const [origin, modules, cfgText] = process.argv.slice(2)
const cfg = JSON.parse(cfgText)
const domain = 'localhost'
const HANDLE_TYPE = 'XgCFdUfxEcI+3xtDjsIuSAjMl5EwzCUjsQc45ds1lC8='

function fail (what) { throw new Error(what) }
function expect (cond, what) { if (!cond) fail(what) }

const req = createRequire(join(modules, '_.js'))
const { AuthFetch, ProtoWallet, PrivateKey, Certificate, MasterCertificate, Utils } = await import(req.resolve('@bsv/sdk'))
const dagCbor = await import(req.resolve('@ipld/dag-cbor'))

const who = (k) => ({ key: k, hex: k.toPublicKey().toString(), wallet: new ProtoWallet(k), af: new AuthFetch(new ProtoWallet(k)) })
const A = who(PrivateKey.fromHex(cfg.a))
const B = who(PrivateKey.fromRandom())
const C = who(PrivateKey.fromRandom())
const D = who(PrivateKey.fromRandom())
const E = who(PrivateKey.fromRandom())

async function getJson (path) {
  const r = await fetch(`${origin}${path}`, { headers: { accept: 'application/json' } })
  let body
  try { body = await r.json() } catch { body = undefined }
  return { status: r.status, body }
}

// post: a signed POST through AuthFetch. A refusal (a check's, the kernel's) is a plain answer, which
// AuthFetch throws as "without valid BSV authentication" with its status and a preview of its body in
// error.details: that is read as the answer, marked plain.
async function post (p, path, body) {
  let r
  try {
    r = await p.af.fetch(`${origin}${path}`, { method: 'POST', headers: { 'content-type': 'application/json' }, body: JSON.stringify(body) })
  } catch (e) {
    const d = e?.details
    if (typeof d?.status !== 'number' || !String(e.message).includes('without valid BSV authentication')) throw e
    let v
    try { v = JSON.parse(d.bodyPreview) } catch { v = undefined }
    return { status: d.status, body: v, plain: true }
  }
  let v
  try { v = await r.json() } catch { v = undefined }
  return { status: r.status, body: v }
}

async function registration (p, name, opt = {}) {
  const signer = opt.signer ?? p
  const { signature } = await signer.wallet.createSignature({
    protocolID: [2, 'skein register'], keyID: name, counterparty: 'anyone',
    data: Utils.toArray(`register ${name}@${opt.domain ?? domain}`, 'utf8')
  })
  return { username: name, identityKey: opt.identityKey ?? p.hex, signature: Utils.toHex(signature) }
}

async function register (p, name, opt) {
  return post(p, '/account/register', await registration(p, name, opt))
}

let manifestKey = ''

/** The page's checks of a registration answer (AC src/wallet.ts:133-135, 72-90). */
async function pageChecks (p, name, v) {
  const c = v.certificate
  expect(c?.type === HANDLE_TYPE && c.subject === p.hex && c.certifier === manifestKey, `${name}: the answer carries no handle certificate for the key from the certifier: ${JSON.stringify(v)}`)
  expect(v.handle === name && v.domain === domain && v.identityKey === p.hex, `${name}: answer ${JSON.stringify(v)}`)
  expect(typeof v.messagebox === 'string' && v.messagebox.endsWith('/messagebox'), `${name}: messagebox ${v.messagebox}`)
  const cert = new Certificate(c.type, c.serialNumber, c.subject, c.certifier, c.revocationOutpoint, c.fields, c.signature)
  expect(await cert.verify(), `${name}: the holder's copy's signature does not verify`)
  const f = await MasterCertificate.decryptFields(p.wallet, v.keyringForSubject, c.fields, c.certifier)
  expect(f.handle === name && f.domain === domain, `${name}: decrypted fields ${JSON.stringify(f)}`)
  return c.serialNumber
}

/** A resolution's certificate (the resolver's copy) as a resolver checks it (BRC-169 §4.1). */
async function resolverChecks (p, name, r) {
  expect(r.status === 200, `resolve ${name}: ${r.status} ${JSON.stringify(r.body)}`)
  const v = r.body
  const c = v.certificate
  expect(v.metanetHandles === '1.0' && v.handle === name && v.domain === domain && v.identityKey === p.hex && v.revoked === false && v.ttl === 300, `resolve ${name}: ${JSON.stringify(v)}`)
  expect(c.subject === v.identityKey && c.certifier === manifestKey && c.type === HANDLE_TYPE, `resolve ${name}: certificate ${JSON.stringify(c)}`)
  expect(Utils.toUTF8(Utils.toArray(c.fields.handle, 'base64')) === name && Utils.toUTF8(Utils.toArray(c.fields.domain, 'base64')) === domain, `resolve ${name}: plaintext fields ${JSON.stringify(c.fields)}`)
  const cert = new Certificate(c.type, c.serialNumber, c.subject, c.certifier, c.revocationOutpoint, c.fields, c.signature)
  expect(await cert.verify(), `resolve ${name}: the resolver's copy does not verify`)
  return c.serialNumber
}

function refused (r, status, code, what) {
  expect(r.status === status && r.body?.status === 'error' && r.body?.code === code, `${what}: want ${status} ${code}, got ${r.status} ${JSON.stringify(r.body)}`)
  expect(r.plain === true, `${what}: a refusal is a plain answer`)
}

async function profile (p, name, record) {
  const bytes = dagCbor.encode(record)
  const { signature } = await p.wallet.createSignature({ protocolID: [1, 'metanet handles profile'], keyID: '1', counterparty: 'anyone', data: Array.from(bytes) })
  return { handle: name, record: Buffer.from(bytes).toString('base64'), signature: Utils.toHex(signature) }
}

const out = { mode: cfg.mode, a: A.hex, b: B.hex, c: C.hex, d: D.hex, e: E.hex }

// 1. The manifest.
{
  const r = await getJson('/manifest.json')
  expect(r.status === 200, `manifest: ${r.status} ${JSON.stringify(r.body)}`)
  const m = r.body.metanet
  manifestKey = m.trust.publicKey
  expect(manifestKey === cfg.identity, `manifest: publicKey ${manifestKey}, want the instance's identity key ${cfg.identity}`)
  expect(m.handles.version === '1.0' && m.handles.resolve.endsWith('/.well-known/metanet-handles/resolve') && m.handles.search.endsWith('/.well-known/metanet-handles/search'), `manifest: ${JSON.stringify(m)}`)
}

if (cfg.mode === 'full' || cfg.mode === 'binary-1') {
  // 2. Availability: search for the name, as the page does (AC src/app.ts:233-238).
  {
    const r = await getJson('/.well-known/metanet-handles/search?q=alice&limit=100')
    expect(r.status === 200 && Array.isArray(r.body.results) && !r.body.results.some((x) => x.handle === 'alice') && r.body.truncated === false, `search alice: ${r.status} ${JSON.stringify(r.body)}`)
  }
  {
    const r = await getJson('/.well-known/metanet-handles/resolve?handle=alice')
    expect(r.status === 404 && r.body?.error?.code === 'handle-not-found', `resolve alice before: ${r.status} ${JSON.stringify(r.body)}`)
  }
  // 4's refusals that need no handle.
  refused(await register(A, 'id'), 409, 'ERR_HANDLE_RESERVED', 'reserved')
  refused(await register(A, 'alice', { domain: 'other.example' }), 401, 'ERR_REGISTRATION_SIGNATURE', 'a bad signature')
  refused(await register(A, 'alice', { identityKey: B.hex, signer: B }), 403, 'ERR_IDENTITY_MISMATCH', 'another key')
  {
    const r = await fetch(`${origin}/account/register`, { method: 'POST', headers: { 'content-type': 'application/json' }, body: JSON.stringify(await registration(A, 'alice')) })
    out.unsigned = r.status
    expect(r.status === 401 || r.status === 403, `unsigned: ${r.status}`)
  }
}

if (cfg.mode === 'binary-1') {
  const r = await register(A, 'alice')
  expect(r.status === 200, `A registers alice: ${r.status} ${JSON.stringify(r.body)}`)
  out.alice = [await pageChecks(A, 'alice', r.body)]
}

if (cfg.mode === 'full') {
  // 3. A registers alice.
  const r = await register(A, 'alice')
  expect(r.status === 200, `A registers alice: ${r.status} ${JSON.stringify(r.body)}`)
  out.alice = [await pageChecks(A, 'alice', r.body)]
  // 4. Refusals.
  refused(await register(B, 'alice'), 409, 'ERR_HANDLE_TAKEN', 'B takes alice')
  refused(await register(A, 'bob'), 409, 'ERR_KEY_HAS_HANDLE', 'A takes a second handle')
  // 5. A again: a re-issue; then twice at once.
  const again = await register(A, 'alice')
  expect(again.status === 200, `A registers alice again: ${again.status} ${JSON.stringify(again.body)}`)
  out.alice.push(await pageChecks(A, 'alice', again.body))
  const both = await Promise.all([register(A, 'alice'), register(A, 'alice')])
  for (const x of both) {
    expect(x.status === 200, `A registers alice twice at once: ${x.status} ${JSON.stringify(x.body)}`)
    out.alice.push(await pageChecks(A, 'alice', x.body))
  }
  expect(new Set(out.alice).size === 4, `four issues of alice, four serials: ${out.alice}`)
  // 6. C registers carol → 200; then D registers carol → 409 (a handle bound is refused at the check).
  //    (Two registrations of one handle at once are the onboard app's own matter: not tested here.)
  {
    const r = await register(C, 'carol')
    expect(r.status === 200, `C registers carol: ${r.status} ${JSON.stringify(r.body)}`)
    await pageChecks(C, 'carol', r.body)
    refused(await register(D, 'carol'), 409, 'ERR_HANDLE_TAKEN', 'D takes carol')
    out.carol = r.body.identityKey
  }
  // 7. eve: the Go test holds the instance's commit turn a while once eve's binding is stated, so the
  //    certificate is not stated yet: resolve answers 503 until it is.
  {
    const pending = register(E, 'eve')
    let seen = 404
    const until = Date.now() + 20000
    while (Date.now() < until) {
      const x = await getJson('/.well-known/metanet-handles/resolve?handle=eve')
      if (x.status !== 404) {
        seen = x.status
        expect(x.status === 503 && x.body?.error?.code === 'unavailable', `resolve eve while held: ${x.status} ${JSON.stringify(x.body)}`)
        break
      }
      await new Promise((resolve) => setTimeout(resolve, 50))
    }
    expect(seen === 503, `resolve eve never answered 503 while held (last ${seen})`)
    const r = await pending
    expect(r.status === 200, `E registers eve: ${r.status} ${JSON.stringify(r.body)}`)
    out.eve = await pageChecks(E, 'eve', r.body)
    await resolverChecks(E, 'eve', await getJson('/.well-known/metanet-handles/resolve?handle=eve'))
  }
}

if (cfg.mode === 'full' || cfg.mode === 'binary-2') {
  // 8. A's profile.
  const ok = await post(A, '/account/profile', await profile(A, 'alice', { domain, name: 'Alice' }))
  expect(ok.status === 200 && ok.body.handle === 'alice' && ok.body.displayName === 'Alice' && typeof ok.body.profile?.record === 'string', `profile: ${ok.status} ${JSON.stringify(ok.body)}`)
  refused(await post(A, '/account/profile', await profile(A, 'nobody', { domain })), 404, 'ERR_NO_HANDLE', 'a profile for no handle')
  refused(await post(B, '/account/profile', await profile(B, 'alice', { domain })), 401, 'ERR_PROFILE_SIGNATURE', 'a profile signed by another key')
  // 9. Resolve and search.
  const res = await getJson('/.well-known/metanet-handles/resolve?handle=Alice')
  out.resolved = await resolverChecks(A, 'alice', res)
  expect(res.body.displayName === 'Alice' && res.body.profile?.keyID === '1', `resolve alice: profile ${JSON.stringify(res.body)}`)
  {
    const { valid } = await new ProtoWallet('anyone').verifySignature({ protocolID: [1, 'metanet handles profile'], keyID: '1', counterparty: res.body.identityKey, data: Utils.toArray(res.body.profile.record, 'base64'), signature: Utils.toArray(res.body.profile.signature, 'hex') })
    expect(valid, 'resolve alice: the served profile does not verify (YW handleProfile.ts:51-70)')
  }
  const nobody = await getJson('/.well-known/metanet-handles/resolve?handle=nobody')
  expect(nobody.status === 404 && nobody.body?.error?.code === 'handle-not-found', `resolve nobody: ${nobody.status}`)
  const elsewhere = await getJson('/.well-known/metanet-handles/resolve?handle=alice@other.example')
  expect(elsewhere.status === 404, `resolve alice@other.example: ${elsewhere.status}`)
  const s = await getJson('/.well-known/metanet-handles/search?q=a&limit=100')
  expect(s.status === 200 && s.body.results[0]?.handle === 'alice' && s.body.results[0].displayName === 'Alice' && s.body.results[0].identityKey === A.hex, `search a: ${JSON.stringify(s.body)}`)
  const sorted = s.body.results.map((x) => x.handle)
  expect(JSON.stringify(sorted) === JSON.stringify([...sorted].sort()), `search a: not in handle order ${sorted}`)
  const plus = await getJson('/.well-known/metanet-handles/search?q=al%2B')
  expect(plus.status === 200 && plus.body.results.length === 0, `search al+: ${JSON.stringify(plus.body)}`)
  const one = await getJson('/.well-known/metanet-handles/search?limit=1')
  expect(one.status === 200 && one.body.results.length === 1 && one.body.truncated === (cfg.mode === 'full'), `search limit 1: ${JSON.stringify(one.body)}`)
  refused(await register(B, 'alice'), 409, 'ERR_HANDLE_TAKEN', 'B takes alice')
}

process.stdout.write(JSON.stringify(out) + '\n')

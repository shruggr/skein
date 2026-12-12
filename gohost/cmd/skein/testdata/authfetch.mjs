// The stock TypeScript client (@bsv/sdk AuthFetch) against the built binary (signed_test.go
// TestBinaryTSClient), at the host instance's own host name. Phase 1: a signed claim of the instance
// and a signed list of its instances; prints one JSON line. Then it waits for a line on stdin (the
// test restarts the binary meanwhile) and lists again on its old session (phase 2); then it waits for
// another (the test makes the home again) and claims the new instance on its old session (phase 3).
// Each line: the statuses, how many handshakes the client made, and whether it saw a 401 (its
// stale-session path).
// Usage: node authfetch.mjs <instance base url> <a node_modules directory holding @bsv/sdk>
import { createRequire } from 'node:module'
import { join } from 'node:path'
import { createInterface } from 'node:readline'

const [base, modules] = process.argv.slice(2)
const require = createRequire(join(modules, '_.js'))
const { AuthFetch, ProtoWallet, PrivateKey } = await import(require.resolve('@bsv/sdk'))
let handshakes = 0
let saw401 = false
const counting = async (input, init) => {
  const url = String(input instanceof Request ? input.url : input)
  if (url.endsWith('/.well-known/auth')) handshakes++
  const r = await fetch(input, init)
  if (r.status === 401) saw401 = true
  return r
}
const lines = createInterface({ input: process.stdin })[Symbol.asyncIterator]()
try {
  const af = new AuthFetch(new ProtoWallet(PrivateKey.fromRandom()), undefined, undefined, undefined, {}, counting)
  const claim = async () => {
    const r = await af.fetch(`${base}/kernel/claim`, { method: 'POST', headers: { 'content-type': 'application/octet-stream' }, body: new Uint8Array([0xa0]) })
    await r.arrayBuffer()
    return r.status
  }
  const list = async () => {
    const r = await af.fetch(`${base}/host/instances`, { method: 'POST', headers: { 'content-type': 'application/json' }, body: JSON.stringify({ list: true }) })
    await r.text()
    return r.status
  }
  console.log(JSON.stringify({ phase: 1, claim: await claim(), list: await list(), handshakes }))
  await lines.next()
  console.log(JSON.stringify({ phase: 2, list: await list(), handshakes, saw401 }))
  await lines.next()
  console.log(JSON.stringify({ phase: 3, claim: await claim(), handshakes, saw401 }))
  process.exit(0)
} catch (e) {
  console.error(e)
  process.exit(1)
}

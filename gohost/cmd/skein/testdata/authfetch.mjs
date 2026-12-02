// The stock TypeScript client (@bsv/sdk AuthFetch) against the built binary (signed_test.go
// TestBinaryTSClient), at an instance's own host name. Phase 1: a signed GET and a signed JSON POST;
// prints one JSON line. Then it waits for a line on stdin (the test restarts the binary meanwhile),
// sends the GET again on its old session and prints a second JSON line: the status, how many
// handshakes the client made, and whether it saw the host's 401 (its stale-session path).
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
try {
  const af = new AuthFetch(new ProtoWallet(PrivateKey.fromRandom()), undefined, undefined, undefined, {}, counting)
  const a = await af.fetch(`${base}/overlay/listTopicManagers`, { method: 'GET' })
  const at = await a.text()
  const b = await af.fetch(`${base}/overlay/lookup`, { method: 'POST', headers: { 'content-type': 'application/json' }, body: JSON.stringify({ service: 'ls_demo', query: {} }) })
  await b.text()
  console.log(JSON.stringify({ phase: 1, get: a.status, demo: at.includes('tm_demo'), post: b.status, handshakes }))
  const rl = createInterface({ input: process.stdin })
  for await (const _ of rl) break
  const c = await af.fetch(`${base}/overlay/listTopicManagers`, { method: 'GET' })
  await c.text()
  console.log(JSON.stringify({ phase: 2, get: c.status, handshakes, saw401 }))
  process.exit(0)
} catch (e) {
  console.error(e)
  process.exit(1)
}

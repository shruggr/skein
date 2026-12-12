// The 1sat-accounts page app (skein next, P1) against the built binary (accounts_test.go
// TestBinaryAccountsPage): the fixed /account/status fetched as released Yours wallets fetch it —
// @bsv/sdk's AuthFetch, a signed GET over a BRC-104 session (yours-wallet
// src/hooks/useRemoteStatus.ts:55-69) — and the page's index the same way. /account/status is a
// handled request row: its answer is signed. / is a read row: its answer is plain, and AuthFetch refuses
// an answer the host did not sign. Prints one JSON line: for
// each, whether AuthFetch threw and its message, or the status, the content type, the body (base64)
// and the identity key the answer was signed by.
// Usage: node accounts.mjs <instance origin> <a node_modules directory holding @bsv/sdk>
import { createRequire } from 'node:module'
import { join } from 'node:path'

const [origin, modules] = process.argv.slice(2)
const require = createRequire(join(modules, '_.js'))
const { AuthFetch, ProtoWallet, PrivateKey } = await import(require.resolve('@bsv/sdk'))

async function get (af, path) {
  let r
  try {
    r = await af.fetch(`${origin}${path}`, { method: 'GET' })
  } catch (e) {
    return { threw: true, error: String(e && e.message) }
  }
  const body = Buffer.from(await r.arrayBuffer()).toString('base64')
  return { status: r.status, type: r.headers.get('content-type'), body, signer: r.headers.get('x-bsv-auth-identity-key') }
}

try {
  const af = new AuthFetch(new ProtoWallet(PrivateKey.fromRandom()))
  const status = await get(af, '/account/status')
  const index = await get(af, '/')
  console.log(JSON.stringify({ status, index }))
  process.exit(0)
} catch (e) {
  console.error(e)
  process.exit(1)
}

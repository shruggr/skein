// The stock TypeScript client (@bsv/sdk AuthFetch) against a server around the auth module
// (auth_test.go TestTSClient): it shakes hands at <base>/.well-known/auth, sends two signed GETs and
// verifies each reply. Prints one line per reply: "<status> <body> <x-bsv-topic>". Any failure: exit 1.
// Usage: node authfetch.mjs <base url> <a node_modules directory holding @bsv/sdk>
import { createRequire } from 'node:module'
import { join } from 'node:path'

const [base, modules] = process.argv.slice(2)
const require = createRequire(join(modules, '_.js'))
const { AuthFetch, ProtoWallet, PrivateKey } = await import(require.resolve('@bsv/sdk'))
try {
  const af = new AuthFetch(new ProtoWallet(PrivateKey.fromRandom()))
  for (let i = 0; i < 2; i++) {
    const r = await af.fetch(`${base}/read`, { method: 'GET', headers: { 'x-bsv-topic': 'q' } })
    console.log(`${r.status} ${await r.text()} ${r.headers.get('x-bsv-topic')}`)
  }
} catch (e) {
  console.error(e)
  process.exit(1)
}

// A plain Node app. Only the test harness knows which run uses the provider.
const { createServer } = require('node:http')
const { randomUUID } = require('node:crypto')
const { once } = require('node:events')
const assert = require('node:assert/strict')
const [issuer, useRelay, phase] = process.argv.slice(2)
const relay = useRelay === 'relay'
const replay = phase === 'use'
const states = new Set()
const codes = new Set()
let origin

async function handle(req, res) {
  const { pathname, searchParams: q } = new URL(req.url, origin)
  const callback = origin + '/done'
  const redirect_uri = relay ? origin + '/forward' : callback
  if (pathname === '/register') {
    let json = ''
    for await (const chunk of req) json += chunk
    return res.end(JSON.stringify({ state: 'relay-' + JSON.parse(json).state, redirect_uri }))
  }
  if (pathname === '/start') {
    let state = 'private-' + randomUUID()
    states.add(state)
    if (relay) {
      const result = await fetch(origin + '/register', {
        method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ state }),
      })
      state = (await result.json()).state
    }
    const params = new URLSearchParams({ response_type: 'code', state, redirect_uri, client_id: 'private-client' })
    res.setHeader('Set-Cookie', 'state=private-cookie; HttpOnly')
    const location = issuer + '/authorize?' + params
    if (relay) return res.writeHead(302, { Location: location }).end()
    res.setHeader('Location', location)
    return res.writeHead(307).end()
  }
  if (pathname === '/forward') {
    q.set('state', q.get('state').slice(6))
    return res.writeHead(302, { location: callback + '?' + q }).end()
  }
  assert.equal(pathname, '/done')
  assert(states.delete(q.get('state')))
  const code = q.get('code')
  assert(!codes.has(code))
  codes.add(code)
  const form = new URLSearchParams({
    grant_type: 'authorization_code', code, redirect_uri, client_secret: 'private-secret', client_id: 'private-client',
  })
  const token = () => fetch(issuer + '/exchange', { method: 'POST', body: form })
  const { access_token } = await (await token()).json()
  const profile = await fetch(issuer + '/me', { headers: { authorization: 'Bearer ' + access_token } })
  const user = await profile.json()
  assert.equal(user.email, replay ? 'user@example.test' : 'private-email')
  if (replay) {
    assert.equal((await token()).status, 404)
    await assert.rejects(fetch(issuer + '/unexpected'), /unmatched fetch/)
  }
  res.end('signed in')
}

async function run() {
  const app = createServer((req, res) => handle(req, res).catch(err => { console.error(err); res.writeHead(500).end() }))
  await once(app.listen(0, '127.0.0.1'), 'listening')
  origin = 'http://127.0.0.1:' + app.address().port
  try {
    for (let i = 0; i < (replay ? 2 : 1); i++) {
      const response = await fetch(origin + '/start', { redirect: 'manual' })
      assert(response.headers.get('set-cookie').includes('private-cookie'))
      const location = new URL(response.headers.get('location'), origin)
      assert.equal(location.origin, replay ? origin : issuer)
      assert.equal(await (await fetch(location)).text(), 'signed in')
      if (replay) assert.equal((await fetch(location)).status, 404)
    }
  } finally { app.close() }
}
run().catch(err => { console.error(err); process.exitCode = 1 })

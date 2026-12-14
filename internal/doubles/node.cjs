// Loaded only by "test record/use ... -- COMMAND". Scope recording to a
// correlated OAuth code flow, never a general dump of requests or responses.
'use strict'
const http = require('node:http')
const { AsyncLocalStorage } = require('node:async_hooks')
const { createHash, randomUUID } = require('node:crypto')
const routes = require('./routes.json')
const record = routes === null
const context = new AsyncLocalStorage()
const pending = new Map()
const hop = '/.well-known/doomer-test/'
const localOrigin = 'http://127.0.0.1'
const digest = value => createHash('sha256').update(value).digest('hex')
const address = url => ({ upstream: url.origin, path: url.pathname })
const validPath = path => /^\/[A-Za-z0-9_.~-]+(?:\/[A-Za-z0-9_.~-]+)*\/?$/.test(path)
const originalFetch = globalThis.fetch
if (typeof originalFetch !== 'function' || typeof URL.canParse !== 'function') {
  throw Error('Doomer Test requires Node 20+ with global fetch enabled')
}
if (!record && process.env.NODE_ENV === 'production') {
  throw Error('Doomer Test login replay is restricted to development and test processes')
}
let finished = false

function remember(key, value) {
  if (pending.size >= 64) pending.delete(pending.keys().next().value)
  pending.set(key, { ...value, expires: Date.now() + 600000 })
}
function take(key) {
  const value = pending.get(key)
  pending.delete(key)
  if (value && value.expires > Date.now()) return value
}

function ipc(method, path, headers, body) {
  return new Promise((resolve, reject) => {
    const req = http.request({
      socketPath: __dirname + '/ipc', method, path, headers,
      agent: false, signal: AbortSignal.timeout(10000),
    }, res => {
      const chunks = []
      res.on('data', chunk => chunks.push(chunk))
      res.on('error', reject)
      res.on('end', () => resolve(new Response(chunks.length ? Buffer.concat(chunks) : null,
        { status: res.statusCode, headers: res.headers })))
    })
    req.on('error', reject)
    req.end(body)
  })
}

// The browser visits a single-use, same-origin URL. No second browser port,
// TLS changes, cross-origin navigation or signed-in provider session needed.
async function redirect(req, res, path) {
  const flow = take(path)
  if (!flow || req.method !== 'GET' || req.headers.host !== flow.host) {
    res.writeHead(404).end()
    return
  }
  const state = randomUUID()
  const query = new URLSearchParams({ response_type: 'code', state })
  const reply = await ipc('GET', flow.auth.path + '?' + query, { 'X-Doomer-Origin': flow.auth.upstream })
  const target = new URL(reply.headers.get('location'))
  const code = target.searchParams.get('code')
  if (reply.status !== 302 || target.origin !== localOrigin || !validPath(target.pathname) ||
      !code?.startsWith('test_') || target.searchParams.get('state') !== state) {
    throw Error('Invalid local callback')
  }
  remember(digest(code), { client: flow.client, redirect: flow.redirect })
  const params = new URLSearchParams({ code, state: flow.state })
  res.writeHead(302, { Location: target.pathname + '?' + params, 'Cache-Control': 'no-store' }).end()
}

function location(raw, req, ctx) {
  if (finished || !URL.canParse(raw)) return raw
  const url = new URL(raw)
  const q = url.searchParams
  const route = routes?.find(item => item.origin === url.origin)
  if (!record && !route) return raw
  const state = q.get('state')
  if (!state || q.get('response_type') !== 'code' || !q.get('redirect_uri') || !validPath(url.pathname)) {
    if (route) throw Error('Unmatched redirect')
    return raw
  }
  const auth = address(url)
  // Bind the callback exchange to the client that initiated the redirect.
  const client = digest(q.get('client_id') || '')
  const redirect = digest(q.get('redirect_uri'))
  // A relay may exchange the original state for a routing state before
  // authorization. Keep that association within this one server request.
  const original = ctx.relay?.external === digest(state) && ctx.relay.redirect === redirect
    ? ctx.relay.original : state
  if (record) {
    remember(digest(original), { auth, client, redirect })
    console.error('[doomer test] Authorization redirect observed. Waiting for callback.')
    return raw
  }
  const host = req.headers.host
  if (!routes.some(r => r.role === 'authorize' && r.origin === url.origin && r.path === url.pathname) ||
      !/^(localhost|127\.0\.0\.1|\[::1\])(:\d+)?$/i.test(host) ||
      !['127.0.0.1', '::1', '::ffff:127.0.0.1'].includes(req.socket.remoteAddress) ||
      (req.headers['x-forwarded-host'] && req.headers['x-forwarded-host'] !== host)) {
    throw Error('Unmatched or non-local authorization redirect')
  }
  const path = hop + randomUUID()
  remember(path, { auth, state: original, host, client, redirect })
  return path
}

function interceptRedirect(req, res, ctx) {
  const write = res.writeHead
  res.writeHead = function(status, ...args) {
    if (status >= 300 && status < 400) {
      const headers = args.at(-1)
      const list = Array.isArray(headers)
      const key = list ? headers.findIndex((k, i) => !(i % 2) && /^location$/i.test(k)) :
        Object.keys(headers || {}).find(k => /^location$/i.test(k))
      const index = list ? (key === -1 ? undefined : key + 1) : key
      const raw = index === undefined ? this.getHeader('location') : headers[index]
      if (raw) {
        let next
        try { next = location(raw, req, ctx) }
        catch {
          console.error('[doomer test] Redirect refused. Check recording and use a loopback app URL.')
          next = hop + 'unmatched'
        }
        if (next !== raw) {
          this.setHeader('Cache-Control', 'no-store')
          if (index === undefined) this.setHeader('Location', next)
          else {
            const copy = list ? [...headers] : { ...headers }
            copy[index] = next
            args[args.length - 1] = copy
          }
        }
      }
    }
    return write.call(this, status, ...args)
  }
}

const emit = http.Server.prototype.emit
http.Server.prototype.emit = function(event, ...args) {
  if (event !== 'request' || finished) return emit.call(this, event, ...args)
  const [req, res] = args
  const ctx = {}
  if (!record && req.url.startsWith(hop)) {
    redirect(req, res, req.url).catch(() => res.writeHead(502).end('Doomer Test: callback did not match'))
    return true
  }
  if (record && pending.size && req.method === 'GET' && URL.canParse(req.url, localOrigin)) {
    const url = new URL(req.url, localOrigin)
    const state = url.searchParams.get('state')
    const code = url.searchParams.get('code')
    if (state && code && validPath(url.pathname)) {
      const flow = take(digest(state))
      if (flow) ctx.flow = { ...flow, callback: url.pathname, code: digest(code) }
    }
  }
  interceptRedirect(req, res, ctx)
  return context.run(ctx, () => emit.call(this, event, ...args))
}

// Only protocol metadata and synthetic aliases leave this process. Use the
// ordinary v1 learner for captures, single-use codes and generated bearers.
function exchanges(flow, profile, status, user) {
  const callback = localOrigin + flow.callback
  const state = 'synthetic-state'
  const code = 'synthetic-code'
  const token = 'synthetic-bearer'
  const form = tokenForm(code)
  return [
    {
      upstream: flow.auth.upstream,
      request: { method: 'GET', path: flow.auth.path, query: 'response_type=code&state=' + state },
      response: { status: 302, redirect: callback + '?code=' + code + '&state=' + state },
    },
    {
      upstream: flow.token.upstream,
      request: { method: 'POST', path: flow.token.path, form: Object.fromEntries([...form].map(([k,v]) => [k,[v]])) },
      response: { status: flow.token.status, body: { ...flow.token.metadata, access_token: token } },
    },
    {
      upstream: profile.upstream,
      request: { method: 'GET', path: profile.path, bearer: token },
      response: { status, body: {
        sub: 'doomer-test-user',
        email: typeof user.email === 'string' ? 'user@example.test' : undefined,
        email_verified: typeof user.email_verified === 'boolean' ? user.email_verified : undefined,
        name: user.name ? 'Test User' : undefined,
        picture: user.picture ? 'https://example.test/profile.png' : undefined,
      } },
    },
  ]
}

function tokenForm(code) {
  return new URLSearchParams({ code, grant_type: 'authorization_code', client_secret: 'synthetic-secret' })
}

function matchesClient(flow, form) {
  return flow && form.get('client_secret') && digest(form.get('client_id') || '') === flow.client &&
    digest(form.get('redirect_uri') || '') === flow.redirect
}

async function observe(ctx, url, method, headers, body, response) {
  if (!response.ok || response.redirected || url.search || !validPath(url.pathname)) return
  const flow = ctx.flow
  if (!flow) {
    if (method !== 'POST' || typeof body !== 'string' || body.length > 16384 ||
        !body.includes('"state"') || !headers.get('content-type')?.includes('application/json')) return
    const original = JSON.parse(body).state
    if (typeof original !== 'string') return
    const data = await response.clone().json()
    if (typeof data.state === 'string' && typeof data.redirect_uri === 'string') {
      ctx.relay = { original, external: digest(data.state), redirect: digest(data.redirect_uri) }
    }
    return
  }
  if (method === 'POST' && body instanceof URLSearchParams &&
      body.get('grant_type') === 'authorization_code' && digest(body.get('code') || '') === flow.code &&
      matchesClient(flow, body)) {
    const data = await response.clone().json()
    if (!data.access_token || typeof data.access_token !== 'string') return
    const scopes = new Set(['openid', 'email', 'profile'])
    flow.token = { ...address(url), status: response.status, bearer: digest('Bearer ' + data.access_token),
      metadata: {
        token_type: data.token_type === 'Bearer' ? 'Bearer' : undefined,
        expires_in: Number.isSafeInteger(data.expires_in) ? data.expires_in : undefined,
        scope: typeof data.scope === 'string' ? data.scope.split(' ').filter(s => scopes.has(s)).join(' ') : undefined,
      } }
    return
  }
  if (method !== 'GET' || !flow.token || flow.token.bearer !== digest(headers.get('authorization') || '')) return
  const user = await response.clone().json()
  if (!user.sub || finished) return
  const batch = exchanges(flow, address(url), response.status, user)
  const saved = await ipc('POST', '/observations', { 'Content-Type': 'application/json' }, JSON.stringify(batch))
  if (!saved.ok) throw Error('Recording failed')
  pending.clear()
  finished = true
}

globalThis.fetch = async function(input, init) {
  const ctx = context.getStore()
  if (finished || (record && !ctx)) return originalFetch(input, init)
  const url = new URL(input instanceof Request ? input.url : input)
  const doubled = routes?.some(r => r.origin === url.origin)
  const method = (init?.method || input.method || 'GET').toUpperCase()
  if (!doubled && (!ctx || (!ctx.flow && method !== 'POST'))) return originalFetch(input, init)
  const headers = new Headers(init?.headers || input.headers)
  let body = init?.body
  if ((doubled || ctx.flow) && method === 'POST' && headers.get('content-type')?.startsWith('application/x-www-form-urlencoded')) {
    if (body === undefined && input instanceof Request) body = await input.clone().text()
    if (typeof body === 'string') body = new URLSearchParams(body)
  }
  if (doubled) {
    const rule = routes.find(r => r.origin === url.origin && r.path === url.pathname &&
      r.role === (method === 'POST' ? 'token' : 'profile'))
    const meta = { 'X-Doomer-Origin': url.origin }
    if (rule && !url.search && method === 'POST' && body instanceof URLSearchParams &&
        body.get('grant_type') === 'authorization_code' && body.get('code')?.startsWith('test_')) {
      const code = body.get('code')
      if (!matchesClient(take(digest(code)), body)) {
        return new Response('Doomer Test: unmatched client, callback or code', { status: 404 })
      }
      meta['Content-Type'] = 'application/x-www-form-urlencoded'
      return ipc(method, url.pathname, meta, tokenForm(code).toString())
    }
    if (rule && !url.search && method === 'GET' && headers.get('authorization')?.startsWith('Bearer test_')) {
      meta.Authorization = headers.get('authorization')
      return ipc(method, url.pathname, meta)
    }
    throw Error('Doomer Test: unmatched fetch on a doubled origin')
  }
  const response = await originalFetch(input, init)
  try { await observe(ctx, url, method, headers, body, response) }
  catch { console.error('[doomer test] Could not learn this exchange. No request data logged.') }
  return response
}

// signOut() reports a revoke the server didn't confirm.
//   1. 200 → { error: null }.
//   2. 5xx or a network error → the error is returned; the local session
//      is cleared anyway (SIGNED_OUT fires, getSession() is null).
//   3. A retry with the session kept before signing out sends its token.
//   4. Server mode (persistSession: false) with an explicit token: same.
//
// Run via: npm run build && node test/signout-result.mjs

import { createClient } from '../dist/index.js'
import assert from 'node:assert/strict'

const store = new Map()
globalThis.localStorage = {
  getItem: (k) => store.get(k) ?? null,
  setItem: (k, v) => store.set(k, String(v)),
  removeItem: (k) => store.delete(k),
}

const b64url = (o) => Buffer.from(JSON.stringify(o)).toString('base64url')
const jwt = (claims) => `${b64url({ alg: 'HS256', typ: 'JWT' })}.${b64url(claims)}.sig`
const nowS = () => Math.floor(Date.now() / 1000)
const session = (rt) => ({
  access_token: jwt({ sub: 'u1', iat: nowS(), exp: nowS() + 3600 }),
  token_type: 'bearer', expires_in: 3600, refresh_token: rt,
  user: { id: 'u1', email: 'u1@example.com', created_at: '', updated_at: '' },
})
const json = (status, body) => ({
  ok: status >= 200 && status < 300, status, statusText: String(status),
  headers: { get: (k) => (k.toLowerCase() === 'content-type' ? 'application/json' : null) },
  async json() { return body },
})

let route = null
const calls = []
globalThis.fetch = async (url, init) => {
  const path = new URL(String(url)).pathname
  const body = init?.body ? JSON.parse(init.body) : undefined
  calls.push({ path, body })
  return route(path, body)
}

async function signedInClient(rt) {
  route = (path) => (path === '/v1/auth/signin' ? json(200, session(rt)) : json(404, { error: 'unexpected' }))
  const eb = createClient({ url: 'https://example.eurobase.app', apiKey: 'eb_pk_test', auth: { persistSession: true, autoRefreshToken: false } })
  const { error } = await eb.auth.signIn({ email: 'u1@example.com', password: 'pw' })
  assert.equal(error, null)
  assert.ok(eb.auth.getSession())
  return eb
}

// 1. Confirmed revoke.
{
  const eb = await signedInClient('rt-ok')
  route = (path) => (path === '/v1/auth/signout' ? json(200, { status: 'ok' }) : json(404, {}))
  const { error } = await eb.auth.signOut()
  assert.equal(error, null)
  assert.equal(eb.auth.getSession(), null)
  assert.deepEqual(calls.at(-1), { path: '/v1/auth/signout', body: { refresh_token: 'rt-ok' } })
}

// 2a. Server error: reported, local session still cleared.
{
  const eb = await signedInClient('rt-500')
  const events = []
  eb.auth.onAuthStateChange((e) => events.push(e))
  route = (path) => (path === '/v1/auth/signout' ? json(500, { error: 'sign-out failed, try again' }) : json(404, {}))
  const { error } = await eb.auth.signOut()
  assert.equal(error, 'sign-out failed, try again')
  assert.equal(eb.auth.getSession(), null)
  assert.ok(events.includes('SIGNED_OUT'))
}

// 2b. Network error: reported, local session still cleared.
{
  const eb = await signedInClient('rt-net')
  route = () => { throw new Error('network down') }
  const { error } = await eb.auth.signOut()
  assert.equal(error, 'network down')
  assert.equal(eb.auth.getSession(), null)
}

// 3. Retry after a failed revoke: keep the session, sign out with it.
{
  const eb = await signedInClient('rt-retry')
  const s = eb.auth.getSession()
  route = () => json(500, { error: 'sign-out failed, try again' })
  assert.equal((await eb.auth.signOut()).error, 'sign-out failed, try again')
  assert.equal(eb.auth.getSession(), null)
  route = (path) => (path === '/v1/auth/signout' ? json(200, { status: 'ok' }) : json(404, {}))
  assert.deepEqual(await eb.auth.signOut(s), { error: null })
  assert.deepEqual(calls.at(-1), { path: '/v1/auth/signout', body: { refresh_token: 'rt-retry' } })
}

// 4. Server mode with an explicit token.
{
  const eb = createClient({ url: 'https://example.eurobase.app', apiKey: 'eb_pk_test', auth: { persistSession: false } })
  route = () => json(200, { status: 'ok' })
  assert.deepEqual(await eb.auth.signOut('rt-a'), { error: null })
  route = () => json(500, { error: 'sign-out failed, try again' })
  assert.deepEqual(await eb.auth.signOut('rt-b'), { error: 'sign-out failed, try again' })
}

console.log('signout-result: all checks passed')

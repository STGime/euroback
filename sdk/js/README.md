# @eurobase/sdk

The official TypeScript SDK for [Eurobase](https://eurobase.app) — the EU-sovereign Backend-as-a-Service platform.

Zero external dependencies. Works in browsers, React Native, Node.js 18+, Deno, Bun and edge runtimes — on a server, see [On a server](#on-a-server-node-deno-bun-edge-runtimes).

## Install

```bash
npm install @eurobase/sdk
```

Works with `import` (ES modules) and, from 0.13.1, `require()` (CommonJS). Use one style per app: mixing both loads the SDK twice.

## Quick Start

```ts
import { createClient } from '@eurobase/sdk'

const eb = createClient({
  url: 'https://my-app.eurobase.app',
  apiKey: 'eb_pk_...',
})
```

Or use a connection string:

```ts
const eb = createClient('eurobase://eb_pk_xxx@my-app.eurobase.app')
```

### Keys and tokens

The SDK takes a project **API key**. Which one depends on where the code runs:

| You're writing… | Use |
|---|---|
| Browser or mobile app code | the public key (`eb_pk_…`) |
| Your own server | the secret key (`eb_sk_…`) — never ship it in client code |
| CLI, MCP server, CI or scripts that manage the project | a personal access token (`eb_ptk_…`, or a legacy `eb_pat_…`) — **not** with this SDK |

Personal access tokens act as you, the developer, on the platform API (schema, settings, deploys). The SDK talks only to your project's app API (`/v1/*`), which doesn't accept them. Create them in the console under Account → Personal Access Tokens and use them with the [Eurobase CLI](https://github.com/STGime/homebrew-tap) or the MCP server.

## Authentication

```ts
// Sign up
const { data, error } = await eb.auth.signUp({
  email: 'user@example.com',
  password: 'securepassword',
})

// Sign in
const { data, error } = await eb.auth.signIn({
  email: 'user@example.com',
  password: 'securepassword',
})

// OAuth (redirects the browser)
eb.auth.signInWithOAuth('google', {
  redirectTo: 'https://myapp.com/callback',
})

// Handle OAuth callback (on your callback page)
const { data: session, error } = eb.auth.handleOAuthCallback()

// Magic link — only sent to users that already exist (sign them up first).
// Unknown addresses get no email and no error, so the call can't reveal who
// has an account; the console's Auth → Email log shows what happened.
await eb.auth.requestMagicLink('user@example.com')
await eb.auth.signInWithMagicLink(token)

// Email confirmation & password reset (requires per-project redirect
// URLs configured on auth_config — see docs). The `emailRedirectTo`
// option is optional; when omitted, the project default is used.
const signUp = await eb.auth.signUp({
  email: 'user@example.com',
  password: 'securepassword',
  emailRedirectTo: 'https://myapp.com/verify',
})
if (signUp.confirmationRequired) {
  // No session yet — show "check your inbox" (and "also check your spam folder").
}
// On your /verify page — after reading the token from ?token=...:
await eb.auth.verifyEmail(token)

// Signing in before confirming (correct password):
import { EMAIL_NOT_CONFIRMED } from '@eurobase/sdk'
const { error } = await eb.auth.signIn({ email, password })
if (error === EMAIL_NOT_CONFIRMED) {
  await eb.auth.resendVerification(email) // offer to resend
}
// user.email_confirmed_at is null until confirmed.

// Forgot / reset password:
await eb.auth.forgotPassword('user@example.com', {
  emailRedirectTo: 'https://myapp.com/reset',
})
// On your /reset page:
await eb.auth.resetPassword(token, newPassword)

// Change the password while signed in (needs the current one; other
// sessions end when their access token expires). Next SDK release —
// until then: POST /v1/auth/user/password {current_password, new_password}.
await eb.auth.updatePassword({ currentPassword, newPassword })

// Resend the verification email:
await eb.auth.resendVerification('user@example.com')

// Passkeys — passwordless sign-in with WebAuthn (Face ID / Touch ID /
// security key). Enable them in the console (Auth → Passkeys) with a
// Relying Party ID that matches your app's domain. Browser-only.
if (eb.auth.passkeysSupported()) {
  // Passwordless sign-in: the browser lists the user's passkeys for this
  // site and they pick one. On success, a session is set (like signIn()).
  const { data, error } = await eb.auth.signInWithPasskey()

  // Enrol a passkey on the signed-in user's account:
  await eb.auth.registerPasskey('My laptop')

  // Manage enrolled passkeys:
  const { data: passkeys } = await eb.auth.listPasskeys()
  await eb.auth.deletePasskey(passkeys![0].id)
}

// Get current user (from server)
const { data: user } = await eb.auth.getUser()

// Get current session (from memory)
const session = eb.auth.getSession()

// Refresh session
await eb.auth.refreshSession()

// Listen for auth state changes
const unsubscribe = eb.auth.onAuthStateChange((event, session) => {
  console.log(event) // SIGNED_IN | SIGNED_OUT | TOKEN_REFRESHED
})

// Sign out
await eb.auth.signOut()
```

Sessions are automatically persisted to `localStorage` (in browsers) and refreshed before expiry.

A session ends only when the server rejects the refresh token (revoked, expired, or `email_not_confirmed`). If a refresh fails because the network is down or the server has a temporary problem, the session is kept and the SDK retries with backoff. Browser tabs of the same app share the session: one tab refreshes, the others use the session it stores, and signing out in one tab signs out all of them.

### Self-Serve Data Export (GDPR Article 15 / 20)

Let signed-in end-users export their own data as a zip — rows from every table that references them, plus their auth record. Useful for "Download my data" buttons in privacy / settings pages.

```ts
// Request the export (async — small projects complete in seconds,
// larger tenants take minutes). Rate-limited per user (default:
// 1 export per 24 hours).
const { data, error } = await eb.auth.exportMyData('json')   // or 'csv'
if (data) {
  // Poll until ready. Each call returns a fresh 1h presigned download_url
  // when status === 'completed'.
  const { data: ready } = await eb.auth.getMyExport(data.id)
  if (ready?.status === 'completed') {
    window.location.href = ready.download_url!
  }
}
```

The polling loop is left to the caller — apps know whether they want a tight poll, a push notification, or email-on-ready.

### On a server (Node, Deno, Bun, edge runtimes)

By default a client keeps the signed-in user's session and sends that user's token on every later call — right for an app, wrong for a server that handles many users with one client. On a server, keep no session and act as a user per request:

```ts
// Once, at startup: server mode — sign-in/refresh return the session but the client keeps none.
const eb = createClient({ url, apiKey: 'eb_pk_...', projectId, auth: { persistSession: false } })
const admin = createClient({ url, apiKey: process.env.EUROBASE_SECRET_KEY, auth: { persistSession: false } })

// Per request: check the caller's access token (ES256, verified locally against the
// project's JWKS, cached; HS256 tokens are refused unless { allowHS256: true })…
const { data: caller, error } = await eb.auth.verifyAccessToken(req.headers.authorization ?? '')
if (error) return res.status(401).end()

// …and act as that user, under RLS (db, storage, functions, realtime).
const asUser = eb.withAccessToken(req.headers.authorization!)
const { data: todos } = await asUser.db.from('todos').select('*')

// Privileged work with the secret key (service role, RLS skipped) — after your own checks.
await admin.db.from('credits').insert({ user_id: caller.userId, amount: 10 })
```

- `refreshSession(refreshToken)` and `signOut(refreshToken)` take the token explicitly in server mode; refresh tokens rotate, so store the new one.
- `verifyAccessToken` checks the token only. `getUser(accessToken)` asks the gateway for the token's user (supabase-js `getUser(jwt)`) and also refuses deleted and suspended (`account_suspended`) users.
- `withAccessToken()` needs the public-key client: with the secret key every call is the service role, so it throws.
- A server runtime that signs in on a default client prints a one-time warning; set `auth.persistSession` explicitly to silence it.

Full guide with Express, Next.js, cron and mobile-backend examples: [Server-side use](https://console.eurobase.app/docs/server-side).

## Database

```ts
// Select with filters
const { data, error } = await eb.db
  .from('todos')
  .select('id', 'title', 'completed')
  .eq('completed', 'false')
  .order('created_at', { ascending: false })
  .limit(20)

// Get a single row
const { data, error } = await eb.db
  .from('todos')
  .eq('id', 'some-uuid')
  .single()

// Insert
const { data, error } = await eb.db
  .from('todos')
  .insert({ title: 'Ship it', completed: false })

// Update by ID
const { data, error } = await eb.db
  .from('todos')
  .update('some-uuid', { completed: true })

// Delete by ID
const { error } = await eb.db
  .from('todos')
  .delete('some-uuid')
```

### Available filters

| Method | SQL equivalent |
|--------|---------------|
| `.eq(col, val)` | `col = val` |
| `.neq(col, val)` | `col != val` |
| `.gt(col, val)` | `col > val` |
| `.gte(col, val)` | `col >= val` |
| `.lt(col, val)` | `col < val` |
| `.lte(col, val)` | `col <= val` |
| `.like(col, pattern)` | `col LIKE pattern` |
| `.ilike(col, pattern)` | `col ILIKE pattern` (case-insensitive) |
| `.in(col, [a, b])` | `col IN (a, b)` |

Filters are combined with `AND`, and you can put several on the same column, for example a date range (SDK ≥ 0.7.1):

```ts
const { data } = await eurobase.db.from('events')
  .gte('created_at', '2026-01-01')
  .lt('created_at', '2026-02-01')
```

Pagination: `.limit(n)` and `.offset(n)`.

### Database functions (RPC)

Call a Postgres function by name, with its arguments by parameter name. It runs as the signed-in user under RLS (anonymous without a session; a `SECURITY DEFINER` function runs as its owner).

The result is the function's return value. A function that returns a set (`SETOF` / `RETURNS TABLE`) gives only its first row, so return a list as one `jsonb` value instead (e.g. `SELECT jsonb_agg(a) FROM answers a WHERE …`).

```typescript
const { data, error, code } = await eurobase.db.rpc('mission_summary', { mission_id: id })
if (error) {
  // code is the Postgres error code: 'P0001' = the function's own
  // RAISE EXCEPTION (error is its message), '42501' = permission / RLS denial
}
```

## Schema (DDL)

Create and drop tables in your tenant schema from code. Requires a **secret API key** (`eb_sk_*`) — the gateway rejects public keys with 403 because DDL is destructive. Your secret key should live in server-side code only (never embed it in a browser bundle).

```ts
// Create a table. RLS is ON by default and the gateway auto-applies the
// owner_access preset when it detects an owner column (user_id, owner_id,
// created_by). end-users can only read/write their own rows.
const { data, error } = await eb.db.schema.createTable('posts', {
  columns: [
    { name: 'id', type: 'uuid', primary_key: true, default_value: 'gen_random_uuid()' },
    { name: 'slug', type: 'text', unique: true },
    { name: 'title', type: 'text' },
    { name: 'body', type: 'text', nullable: true },
    { name: 'user_id', type: 'uuid' },
    { name: 'created_at', type: 'timestamptz', default_value: 'now()' },
  ],
})
// data.rls_enabled === true
// data.rls_preset === 'owner_access'

// Add a column later
await eb.db.schema.addColumn('posts', {
  name: 'published',
  type: 'boolean',
  default_value: 'false',
})

// Drop a column
await eb.db.schema.dropColumn('posts', 'body')

// Drop the table (irreversible)
await eb.db.schema.dropTable('posts')
```

**Opting out of RLS.** Pass `disableRLS: true` only for genuinely public data. The response will include a `warning` field so you see what you did:

```ts
const { data } = await eb.db.schema.createTable('public_feed', {
  columns: [
    { name: 'id', type: 'uuid', primary_key: true, default_value: 'gen_random_uuid()' },
    { name: 'body', type: 'text' },
  ],
  disableRLS: true,
})
console.warn(data.warning) // "RLS is DISABLED on this table — …"
```

You can also pass an explicit preset:

```ts
await eb.db.schema.createTable('announcements', {
  columns: [/* ... */],
  rlsPreset: 'public_read_owner_write',
  rlsUserIdColumn: 'author_id',
})
```

### RLS presets

Under every preset except `full_access`, the **secret key (`eb_sk_`) bypasses the row filter** via `public.is_service_role()` — your server-side backend can read/write the table regardless of the end-user check. The **public key (`eb_pk_`)** gets whatever the preset name implies.

| Preset | Public-key SELECT | Public-key INSERT/UPDATE/DELETE | Secret-key access |
|---|---|---|---|
| `owner_access` | end-user must own row | end-user must own row | full |
| `public_read_owner_write` | anyone | end-user must own row | full |
| `authenticated_read_owner_write` | any signed-in end-user | end-user must own row | full |
| `service_only` | denied | denied | full |
| `read_only` | anyone | denied | full (read + write) |
| `full_access` | anyone | anyone | full (no distinction from public — opt-in only for genuinely public data) |
| `none` | skips preset entirely; RLS stays enabled with **no policies** → deny-all for everyone including the secret key. Use only if you'll `CREATE POLICY` yourself. |

**`service_only`** is the right choice when a table is server-side-only — e.g. lookup tables migrated from another provider, PII the browser SDK must never reach, or webhooks tables written by your Next.js/Express backend. The public key structurally cannot touch these rows regardless of end-user auth state:

```ts
await eb.db.schema.createTable('internal_admin_lookups', {
  columns: [/* ... */],
  rlsPreset: 'service_only',
})
```

## Storage

```ts
// Upload a file
const { key, size, error } = await eb.storage.upload(
  'avatars/profile.png',
  file,
  { contentType: 'image/png' },
)

// Download a file
const blob = await eb.storage.download('avatars/profile.png')

// List files
const { objects, has_more, error } = await eb.storage.list({
  prefix: 'avatars/',
  limit: 50,
})

// Generate a signed download URL (temporary, no auth needed)
const { url, expires_at } = await eb.storage.createSignedUrl(
  'avatars/profile.png',
  'download',
  { expiresIn: 3600 },
)

// Generate a signed upload URL
const { url } = await eb.storage.createSignedUrl(
  'uploads/doc.pdf',
  'upload',
  { expiresIn: 600 },
)

// Delete a file
const { error } = await eb.storage.remove('avatars/profile.png')
```

Supports `File`, `Blob`, `ArrayBuffer`, `Uint8Array`, and Node.js `Buffer` for uploads.

### Who sees which files

- Each signed-in user **owns** the files they upload: only they can list, download, replace or delete them. Use keys that include the user's id (e.g. `avatars/<user-id>.png`) — the first user to upload a key owns it (until you upload to the same key from the console, which makes it yours).
- Files **you** upload (console, your server with the secret key, edge functions) are private by default. To let your app's users read them, share their folder in the console (**Storage → folder → Sharing**):
  - **Signed-in users** — every signed-in user can download and list them; display them with `createSignedUrl(key, 'download')`.
  - **Public** — anyone with your public key can read them; use `getPublicUrl()` for `<img src>`, audio, CSS…
- Only your files are shared. Your users can't add or replace files in a shared folder (they can still delete their own earlier files there) — so don't share a folder your users upload into. The `exports/` folder can't be shared.
- Signed URLs expire after at most 1 hour (upload and download) when requested with the public key.

```ts
// A file in a folder shared as "Public" — no sign-in, no request needed
img.src = eb.storage.getPublicUrl('themes/nordic/hero.jpg')
```

`getPublicUrl()` puts your **public** key in the URL and throws if the client was created with the secret key.

## Realtime

```ts
// Subscribe to all changes on a table
const sub = eb.realtime.on('orders', '*', (event) => {
  console.log(event.type, event.record) // INSERT, UPDATE, or DELETE
})

// Subscribe to specific events
const sub = eb.realtime.on('orders', 'INSERT', (event) => {
  console.log('New order:', event.record)
})

// Unsubscribe
eb.realtime.off(sub)

// Disconnect (closes WebSocket, clears all subscriptions)
eb.realtime.disconnect()
```

Reconnects automatically with exponential backoff (1s, 2s, 4s, ... up to 30s).

### Server-side clients

The SDK always passes its key or user token as `?token=`, in the browser and in Node (browsers can't set headers on a WebSocket). Use it with the public key or a user's token. To connect with the secret key from a server, use a WebSocket client that can set headers (e.g. [`ws`](https://www.npmjs.com/package/ws)) and send the key in a header, which keeps it out of URLs and logs:

```ts
import WebSocket from 'ws';

const socket = new WebSocket('wss://<slug>.eurobase.app/v1/realtime', {
  headers: { Authorization: `Bearer ${process.env.EUROBASE_SECRET_KEY}` }, // or apikey: …
});
socket.on('open', () => socket.send(JSON.stringify({ action: 'subscribe', channel: 'db:jobs' })));
socket.on('message', (data) => {
  const event = JSON.parse(data.toString()); // { channel, type: 'INSERT' | 'UPDATE' | 'DELETE', record, old_record, timestamp }
});
```

With an API key the project comes from the key; with a user's access token, add `?project_id=<project id>`. Clients that don't send an `Origin` header, such as servers, are accepted. When an `Origin` is sent, it must be allowed in the project's CORS settings (checked on the project's own `<slug>.eurobase.app` address).

### Server-side row filtering

Realtime events are filtered on the server before they reach a subscriber, based on the row's owner column (`user_id`, `owner_id`, `created_by`, or `uploaded_by`):

| Subscriber identity | Table has an owner column | Table has no owner column |
|---|---|---|
| End-user JWT (`accessToken` set after sign-in) | Receives only rows where the owner column equals their `user_id` | **Receives nothing** |
| Server / admin (`eb_sk_*` secret API key, or a console user; system tables need developer or above) | Receives every event | Receives every event |
| Anonymous (`eb_pk_*` public API key, no end-user JWT) | **Receives nothing** | **Receives nothing** |

INSERT and UPDATE events carry the row in `record`. DELETE events carry only `{ id }` in `record`; `old_record` holds the id and the row's owner column(s), which is how the event reaches the row's owner. No other data from a deleted row is sent.

Events come from writes through the data API (`eb.db` insert / update / delete, `/v1/db/{table}`). Writes made inside the database — RPC functions, edge-function SQL, cron jobs, triggers, the SQL editor — don't produce events.

This matches the `owner_access` RLS preset applied by `eb.db.schema.createTable()` when an owner column is detected, so for tables using that preset, realtime and the API agree on whose rows a user gets. Realtime doesn't check your own policies: a custom policy that hides some of a user's own rows doesn't stop realtime from sending them.

**Limitations.** The filter is column-based; realtime doesn't evaluate your RLS policies:

- A row is delivered to an end user only if its owner column is their id. Rows your policies share with other users (team members, an `org_id` or `workspace_id` column, public tables) are not delivered to those users, and tables without an owner column send end users nothing.
- For shared data, re-read through the API when you need it (or poll), until realtime evaluates policies ([#108](https://github.com/STGime/euroback/issues/108)).
- Your server can subscribe with the secret key to receive every event.

## Edge Functions

```ts
// Invoke a function (POST by default)
const { data, error } = await eb.functions.invoke('send-welcome-email', {
  body: { userId: '123' },
})

// Use a different HTTP method
const { data } = await eb.functions.invoke('get-stats', {
  method: 'GET',
})

// Custom headers
const { data } = await eb.functions.invoke('webhook-proxy', {
  body: payload,
  headers: { 'X-Custom': 'value' },
})
```

### Scheduled Functions (cron)

Declare a function's schedule from the same repo that ships the function. Requires a secret API key (`eb_sk_*`) — schedules are control-plane state.

```ts
await eb.functions.schedules.create('purge-expired-images', {
  functionName: 'purge-expired-images',  // must already be deployed
  cron: '0 4 * * *',                     // 5 fields: *, */N, numbers, comma lists
  timezone: 'UTC',                        // optional IANA tz
  description: 'Daily purge of session_images past 24h TTL',
})

// Idempotent provisioning — create-or-update
await eb.functions.schedules.createOrUpdate('purge-expired-images', { ... })

// List / get / update / delete
const { data } = await eb.functions.schedules.list()
const { data } = await eb.functions.schedules.get('purge-expired-images')
await eb.functions.schedules.update('purge-expired-images', { enabled: false })
await eb.functions.schedules.delete('purge-expired-images')
```

`create()` returns `{ error: { code: 'already_exists' } }` (HTTP 409) if a schedule with the same name exists; use `update()` or `createOrUpdate()` to change one. Missed ticks during downtime are dropped (no backfill). Each tick is independent — no overlap protection in v1.

## Vault

```ts
// Store a secret (requires secret API key — eb_sk_*)
await eb.vault.set('stripe_key', 'sk_live_...', 'Stripe production key')

// Retrieve a secret
const { data } = await eb.vault.get('stripe_key')

// List secrets (metadata only, no values)
const { data } = await eb.vault.list()

// Delete a secret
await eb.vault.delete('stripe_key')
```

The vault uses AES-256-GCM encryption at rest. Only accessible with the secret API key (`eb_sk_*`), never the public key.

## Connectivity Check

```ts
const { ok, latency_ms } = await eb.status()
```

## TypeScript

All types are exported:

```ts
import type {
  EurobaseClient,
  EurobaseConfig,
  QueryResult,
  AuthUser,
  AuthSession,
  ExportRequest,
  ExportStatus,
  RealtimeEvent,
  ObjectInfo,
  VaultSecret,
  FunctionInvokeOptions,
  ScheduleSpec,
  ScheduleRow,
  ScheduleError,
} from '@eurobase/sdk'
```

## EU Sovereignty

All data processed through the Eurobase SDK stays in EU jurisdiction (Scaleway, France). GDPR-compliant by design.

## Changelog

See [CHANGELOG.md](./CHANGELOG.md).

## License

MIT

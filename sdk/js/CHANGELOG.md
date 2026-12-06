# @eurobase/sdk — CHANGELOG

The format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/) and the project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## 0.15.0 — 2026-12-06

### Fixed — `primary_key` now actually takes effect; new `unique`

- **`createTable` column flags were silently dropped.** The SDK sent `primary_key` under a field name older gateways didn't read, so tables created through the SDK came out with **no PRIMARY KEY** — a duplicate-key insert then succeeded (HTTP 201) and created a second row instead of being rejected. The gateway now accepts the SDK's field names, so `primary_key: true` creates a real PRIMARY KEY. If you created tables via the SDK before this, they have no primary key yet — add one (e.g. a migration, or the console table editor) to get duplicate protection.
- **New `unique?: boolean` on `ColumnDefinition`.** Adds a single-column `UNIQUE` constraint:

  ```ts
  await eb.db.schema.createTable('posts', {
    columns: [
      { name: 'id', type: 'uuid', primary_key: true, default_value: 'gen_random_uuid()' },
      { name: 'slug', type: 'text', unique: true },
    ],
  })
  ```

  (A column spec that passed `unique: true` to an older SDK/gateway was silently ignored; it now creates the constraint.)

Requires the gateway change that accepts the `primary_key` / `unique` column field names. Older gateways still ignore these flags.

## 0.14.1 — 2026-12-02

### Fixed

- **`auth.signOut()` reports a revoke the server didn't confirm.** Before, once it sent the request it always returned `{ error: null }`, even when the request failed. Now any answer other than 2xx, an unreadable answer or a network error (for example offline) is returned as `error`. The user is signed out locally either way (`SIGNED_OUT` still fires); `error` means the refresh token may still be valid. To retry in a browser or app, keep the session before signing out (`const s = eb.auth.getSession()`) and call `signOut(s)` again; on a server, pass the same token. An unknown or already revoked token is not an error.
- **If your app throws on every `error`:** a sign-out while offline now returns one. Treat it as "revoke unconfirmed", not as "still signed in".

Gateway: `POST /v1/auth/signout` answers `500` when the revoke fails; before, it answered `{"status":"ok"}`. Works with older gateways (they keep answering `ok`).

## 0.14.0 — 2026-11-26

### Added — auth emails in the user's language

- **`createClient({ …, locale })`:** the language of the auth emails this client asks for, as a tag (`"de"`, `"nb-NO"`) or `"auto"` for the device's language (`navigator.language`, else the `Intl` locale) in a browser or React Native app. On a server, `"auto"` sends nothing, because the server's language isn't the user's and would be stored as theirs; pass the user's language per call there. It is sent as `locale` with `signUp`, `resendVerification`, `forgotPassword` and `requestMagicLink`. At sign-up, the gateway stores it as the user's language, and their later emails use it.
- **Per call:** `signUp({ …, locale })`, and `{ locale }` in the options of the other three. These win over the client's `locale`.
- **Without either, nothing changes:** no `locale` is sent and the project's default language applies. The SDK never picks a language on its own, so updating it doesn't change any project's emails. When a `locale` is sent, the email link also carries `&locale=<lang>` after the token.
- **`auth.admin`:** `createUser({ …, locale })` and `updateUserById(id, { locale })`. `""` clears the stored language. `AdminUser.locale` is the stored language, or `null`.

Supported: en, de, fr, nl, sv, es, nb. Other values fall back to the project default; the admin API refuses them (400).

Requires the gateway change that adds email languages (#1007) and the admin `locale` field.

## 0.13.1 — 2026-11-20

### Fixed

- **CommonJS:** `require('@eurobase/sdk')` works. The package now ships a CommonJS build (`dist/cjs`) next to the ES module build, with `require` / `import` entries in `exports`. Before, a CommonJS backend (`"type": "commonjs"`, or TypeScript compiling to CommonJS) type-checked and then failed at runtime with `ERR_PACKAGE_PATH_NOT_EXPORTED`.
- **TypeScript with `moduleResolution: node16` / `nodenext`:** the type declarations of the ES module build use `.js` extensions on relative imports, so ESM projects in those modes type-check (they reported TS2835 before).

Gateway: `select('*')` and `select('*', 'id')` return every column; before, the gateway looked for a column named `*` and the request failed (with an embed, `select('*', 'other(*)')`, it already worked). `select()` or no `select` did the same already.

Types for `@eurobase/sdk/functions` (`EdgeHandler`) resolve from CommonJS projects too, including `moduleResolution: node10`.

## 0.13.0 — 2026-11-20

### Added — `auth.admin`: manage users from your server

`eb.auth.admin` manages the project's end users through the new gateway routes `/v1/auth/admin/users`, like Supabase's `auth.admin`: `listUsers({ page, perPage, search })`, `createUser({ email, password?, emailConfirmed?, displayName?, metadata? })`, `getUserById(id)`, `updateUserById(id, { email?, displayName?, metadata?, emailConfirmed? })`, `deleteUser(id)`, `suspendUser(id)`, `unsuspendUser(id)`, `setPassword(id, password)` and `signOutUser(id)`. Each resolves to `{ data, error, status?, code?, retryAfter? }` (e.g. `code: 'email_exists'` with status 409; `retryAfter` in seconds on a 429) and never throws. Creating a user with a password and setting a password are limited per project (10 per 5 seconds), because password hashing is expensive. New types: `AdminUser`, `AdminUserList`, `AdminListUsersOptions`, `AdminCreateUserParams`, `AdminUpdateUserParams`, `AdminResult`.

It needs the project's **secret** key (`eb_sk_…`), sent in the `apikey` header (the SDK does), and belongs on a server only. With a public key every method returns an error (`ADMIN_NEEDS_SECRET_KEY`, `code: 'secret_key_required'`) without sending a request; the gateway refuses other keys with 403 as well. Admin requests carry only the API key, never a signed-in user's access token. Suspending, signing out, setting a password and deleting revoke the user's refresh tokens; access tokens already issued stay valid until they expire.

Requires the gateway change that adds `/v1/auth/admin/users`.

### Added — server-side use (Node, Deno, Bun, edge runtimes)

- **Server mode:** `createClient({ …, auth: { persistSession: false } })` keeps no session at all — not in storage, not in memory. `signIn` / `signUp` / `signInWithMagicLink` / `refreshSession(token)` / `updatePassword` still return the session, but the client never sends it and emits no auth events, so one client can serve the requests of many users. (Unlike supabase-js, where `persistSession: false` still keeps the session in memory.) `auth.autoRefreshToken: false` turns off the refresh timer of a kept session.
- **`withAccessToken(token)`** returns a lightweight client (`auth`, `db`, `storage`, `functions`, `realtime`) that sends that end user's access token on every call, so RLS applies as that user. One per request; it shares nothing mutable with other clients. A `Bearer ` prefix is accepted. It throws on a secret-key client, because the gateway runs every secret-key call as the service role (RLS skipped).
- **`auth.verifyAccessToken(token, { serverFallback? })`** → `{ data: { userId, email, role, expiresAt, claims, verifiedBy }, error }`. ES256 tokens are verified locally with WebCrypto against the project's JWKS (`/v1/auth/.well-known/jwks.json` on the client's `url`; cached for an hour, re-read at most once a minute for an unknown key id, kept when a re-read fails): signature, `exp`, `nbf`, issuer `eurobase`, audience (the client's `projectId` when set; always present and equal to `project_id`), `type: enduser`. It checks the token only, not whether the user still exists or is suspended. Runtimes without WebCrypto (Node 18) and an unreachable JWKS fall back to `GET /v1/auth/user` with the token, unless `serverFallback: false`; a token the gateway refused is refused again for 60 s without a request. HS256 tokens are refused (`'HS256 tokens are not accepted'`) unless `allowHS256: true`, so a forged token never costs a request. No new dependencies.
- `auth.getUser(accessToken?)` asks for the given token's user without touching the client's session (supabase-js `getUser(jwt)`). With the matching gateway change it returns `error: 'account_suspended'` (exported as `ACCOUNT_SUSPENDED`; HTTP 403) for a suspended user. Like a 401 there, that doesn't clear a kept session by itself; the next refresh is refused and ends it.
- Query results (`select`, `insert`, `update`) carry `status` (the HTTP status) and `code` on an error, e.g. `status: 409` for a unique violation.
- `auth.refreshSession(refreshToken | session)` and `auth.signOut(refreshToken | session)` take the token explicitly (required in server mode).
- Realtime: with an end-user token and no `projectId` configured, the WebSocket URL takes `project_id` from the token. A `withAccessToken()` client's realtime stops reconnecting once its token has expired and reports it through the new `realtime.onError(cb)` (a `console.warn` without a listener).

Gateway: `GET /v1/auth/user` answers 403 `account_suspended` for a suspended user (it returned the user before).

### Changed

- A client in a server runtime (no `document`; not React Native, a browser Web Worker or an extension service worker) that keeps a signed-in session without `auth.persistSession` set prints a one-time `console.warn` pointing to server mode. Behaviour is unchanged; set `persistSession` explicitly (`true` or `false`) to silence it.

## 0.12.0 — 2026-10-20

### Added — `db.rpc()`

`db.rpc(fn, args?)` calls a database function (`POST /v1/db/rpc/{fn}`) with its arguments by name and returns `{ data, error, code, status? }` (the new `RpcResult` type). `code` is the Postgres error code when the database refused the call (`P0001` for the function's own `RAISE EXCEPTION`, `42501` for a permission or RLS denial). The readable error messages and `code` come from the gateway change in #829 (deployed).

Error results from the HTTP client now also carry `code` when the gateway sends one.

## 0.11.0 — 2026-10-18

### Fixed — session robustness (#814)

- **Temporary errors no longer sign the user out.** A refresh that fails with no response (offline, network error), a rate limit (429) or a server error (5xx, maintenance) keeps the session and retries with backoff (5 s, doubling up to 60 s; while the access token is valid, the next try comes before it expires; immediately when the browser comes back online). A refresh request is aborted after 20 s and retried. Only a rejected refresh token (400 / 401 / 403 — revoked, expired, `email_not_confirmed`) ends the session. A reload while offline keeps the user signed in. `refreshSession()` still returns the error.
- **Sign-out during a refresh stays signed out.** `signOut()` now clears the session (and emits `SIGNED_OUT`) before it calls the server, and sends the revoke with `keepalive`, so a `SIGNED_OUT` listener that navigates away doesn't cancel it. A refresh response that arrives after the session changed (sign-out, new sign-in) is dropped, and the token it carried is revoked.
- **Unreadable responses are errors, not crashes.** A response body that fails to parse is now an `error` result instead of a rejected promise (from the refresh timer that was an unhandled rejection, which ends a Node process by default). A response without `access_token` / `refresh_token` is never stored as the session: sign-in methods return an error, a refresh is retried.
- **Browser tabs share the session.** Tabs listen for `storage` events: a session another tab stored (refreshed, or a new sign-in) is taken over (`TOKEN_REFRESHED` / `SIGNED_IN`), and a sign-out in one tab signs out the others. Before refreshing, a tab takes a newer stored session instead of using a rotated refresh token; refreshes run under a Web Locks lock so only one tab refreshes at a time (a tab waits up to 30 s for it; without Web Locks, refresh times get up to 10 s of jitter). A refresh rejected because another tab rotated the token takes that tab's session instead of signing out, and a tab that is refreshing doesn't follow another tab's rejected refresh. A tab never goes back to an older session of the same user (compared by the access token's `iat`), and `getUser()` doesn't write its session over a newer one another tab stored.
- Concurrent `refreshSession()` calls share one request.
- Error results from the HTTP client now carry `status` (the HTTP status) when a response arrived.

Gateway: `/v1/auth/refresh` now answers 500 (not 401) when the gateway itself fails, and an API-key lookup that fails because of the database answers 503 (not 401) on every SDK endpoint, so a database problem no longer looks like a revoked token or a bad key. A deleted user's token still gets 401. Older SDKs sign out on any refresh error either way.

### Added — change the password while signed in (#808)

`auth.updatePassword({ currentPassword, newPassword })` replaces the signed-in user's password. The current password is required (a wrong one counts towards the account's sign-in attempt limit). Every refresh token of the user is revoked, so their other sessions end once their current access token expires; this client gets a fresh session (`TOKEN_REFRESHED`). Users without a password (magic link, OAuth) set one with `forgotPassword()` / `resetPassword()`. Requires the gateway change from #808 (`POST /v1/auth/user/password`).

## 0.10.0 — 2026-10-17

### Changed — email confirmation: no session before the user confirms (#806)

With **Require email confirmation** on, the gateway no longer issues a session at sign-up, and refuses sign-in and refresh until the user has confirmed their email:

- `signUp()` returns `data: null`, `confirmationRequired: true` and `user` (the new `SignUpResult` type) instead of signing the user in. Nothing is stored and no refresh is scheduled. Show a "check your inbox" screen. Without the setting, `signUp()` signs in as before (`confirmationRequired: false`).
- `signIn()` with the correct password returns `error: 'email_not_confirmed'` (exported as `EMAIL_NOT_CONFIRMED`) instead of "invalid email or password", so you can offer `resendVerification(email)`. A wrong password still returns "invalid email or password". `signInWithPasskey()` and `refreshSession()` return the same error for an unconfirmed user.
- `AuthUser.email_confirmed_at` — when the user confirmed their email, or `null`.

Requires the gateway change from #806. With an older gateway, `signUp()` behaves as in 0.9.x. **Upgrade before relying on the new gateway behaviour:** SDK 0.9.x and older treat the token-less sign-up response as a session (calls then fail with 401), so apps on projects with email confirmation on should move to 0.10.0.

## 0.9.1 — 2026-10-16

### Fixed — refresh loop with long sessions (#804)

With a session duration above ~24.8 days (e.g. 30 days, `expires_in` = 2,592,000), the refresh timer's delay exceeded `setTimeout`'s 32-bit maximum (2,147,483,647 ms). Browsers and Node then fire it almost at once, so the SDK refreshed the token in an endless loop. The timer is now capped at the maximum and re-armed until the refresh is due (60 s before expiry).

### Fixed — refresh timing after a reload

A session restored from storage scheduled its refresh `expires_in` seconds after the reload, as if the token were new — so after a reload late in a token's life, the refresh came after the token had expired. Sessions now carry `expires_at` (Unix seconds, set by the SDK when it receives the session), and a restored session refreshes on time. Sessions stored by older SDKs use the access token's `exp`.

`signIn`, `signUp`, `refreshSession`, `signInWithMagicLink` and `signInWithPasskey` now return (and emit with `SIGNED_IN` / `TOKEN_REFRESHED`) the session as the SDK stores it — the same object as `getSession()`, including `expires_at`.

No gateway change needed.

## 0.9.0 — 2026-10-06

### Added — end-user passkeys (passwordless sign-in, #630)

`auth` gains WebAuthn passkey support — the same credential type as the console's login, now for your app's end users:

- `auth.signInWithPasskey()` — passwordless sign-in. No email needed: the browser lists the passkeys registered for your site and the user picks one (discoverable credential). On success it establishes a session exactly like `signIn()` (sets the session, emits `SIGNED_IN`).
- `auth.registerPasskey(nickname?)` — enrol a passkey on the **currently signed-in** user (requires a session, so a stolen session can't silently add an attacker credential).
- `auth.listPasskeys()` / `auth.deletePasskey(id)` — manage enrolled passkeys. Returns `Passkey` rows (`id`, `nickname`, `created_at`, `last_used_at`, `backed_up`).
- `auth.passkeysSupported()` — gate your UI; always `false` in Node / SSR.
- Named exports `passkeysSupported` and `passkeyErrorMessage` for building a custom flow against the raw ceremony.

Each method runs the full two-step ceremony (fetch options → `navigator.credentials.*` → post the result); browser cancellation / timeout surfaces as a friendly `error` string, never a throw. Passkeys must be enabled for the project (console → Auth → Passkeys) with a Relying Party ID matching your app's domain. Requires gateway #630 (endpoints under `/v1/auth/passkey/*`).

### Added — `ExportRequest.complete`

The type of `auth.exportMyData()` / `getMyExport()` results declares `complete` (the gateway already returns it): `false` when the archive is missing something. Gateway change (#665): for end users, `error` is now a generic message and the response no longer carries `warnings` or `s3_key` (never declared in this type) — the app's developer sees the details in the console.

## 0.8.1 — 2026-09-28

### Fixed — the session's user after an OAuth sign-in (#720)

`auth.handleOAuthCallback()` stored the session with an empty user (`id: ''`, `email: ''`) until the next token refresh, so `getSession().user.id` right after an OAuth sign-in broke inserts (`user_id` not a uuid) and storage keys. The session's `user.id` and `user.email` now come from the access token's claims (`sub`, `email`) straight away, and in the returned session, the persisted session and the `SIGNED_IN` event. A session stored by 0.8.0 after an OAuth sign-in is repaired when it's restored.

Like the rest of the client-side session, these values are unverified until the first server call (the gateway verifies every request) — don't base client-side authorization on them.

`auth.getUser()` now also replaces the stored session's user with the returned profile (display name, avatar, timestamps, …) when it's the same user.

No gateway change needed.

## 0.8.0 — 2026-09-27

### Added — `storage.getPublicUrl(key)`

A plain URL for a file in a folder the developer shared as **Public** (console → Storage → Sharing, gateway #697): `${url}/v1/storage/<key>?apikey=<public key>`, usable directly in `<img src>`. Throws if the client uses the secret key — a secret key must never end up in a URL.

### Changed — storage visibility (gateway, all plans)

These come from the gateway (#693, #697) and apply to every SDK version:

- `storage.list()` returns only files the caller may read — their own, plus developer files in folders shared with them — listed from the file index: `etag` is no longer included, `size` of files uploaded through a signed URL may be `0`, `last_modified` is the upload time.
- Developer files in shared folders can be downloaded and listed without signing in (public folders) or by any signed-in user; end users can't add or replace files in a shared folder, and their own files there stay private.
- Signed URLs requested with the public key expire after at most 1 hour.
- With the public key, `storage_objects` can't be written through `eb.db`, and its `uploaded_by` / `metadata` columns can't be read.

## 0.7.1 — 2026-09-24

### Fixed — multiple filters on the same column

`QueryBuilder` keyed its query parameters by column name, so a second filter on the same column silently replaced the first. A date range like

```ts
await eurobase.db.from('events')
  .gte('created_at', '2026-01-01')
  .lte('created_at', '2026-01-31')
```

sent only `created_at=lte.2026-01-31` and returned every row up to the end date. Filters are now collected as `[column, value]` pairs and sent as repeated query parameters (`created_at=gte.…&created_at=lte.…`), which the gateway ANDs together.

**Requires the matching gateway fix** (same release): the gateway previously read only the first value of a repeated parameter. Against an older gateway, 0.7.1 would apply only the *first* bound. `eurobase.app` is updated, so hosted projects are unaffected. The earlier workaround (a single filter plus client-side filtering, or raw SQL through an edge function) is no longer needed.

Gateway notes for direct REST callers: a repeated column parameter is now ANDed (`?status=eq.a&status=eq.b` used to apply only the first filter; PostgREST semantics). A read may carry at most 64 filters; more returns `400 too many filters (max 64)`.

### Fixed — Node processes no longer hang after sign-in

The automatic token-refresh timer kept the Node event loop alive, so a script that signed in (seed scripts, cron jobs, tests) didn't exit until the token was close to expiry — about an hour. The timer is now `unref()`'d in Node and Bun. Deno still keeps the process alive until the timer fires. Browsers and Workers are unaffected, and refresh still happens while the process is running for other reasons.

## 0.7.0 — 2026-08-27

### Added — TypeScript types for the Edge Function runtime

Customer-requested (MoltenCoffeeBean, Discord support 2026-08-27):

> The documentation provides some description of the API available for Edge functions. However, I think it would be good DX to have typescript types available for edge functions, too. Perhaps exported from the SDK?

Ships an authoritative type surface for `req`, `ctx`, and the handler shape as a **types-only subpath** at `@eurobase/sdk/functions`. Zero runtime code is emitted; consumers use a type-only import in their function source:

```ts
import type { EdgeHandler } from '@eurobase/sdk/functions'

const handler: EdgeHandler = async (req, ctx) => {
  const { orderId } = (await req.json()) as { orderId: string }
  const rows = await ctx.db.sql<{ id: string; total: number }>(
    'SELECT id, total FROM orders WHERE id = $1',
    [orderId],
  )
  return Response.json(rows[0])
}
export default handler
```

Types cover the full `ctx` surface — `ctx.db.sql`, `ctx.vault.get`, `ctx.storage.upload / createSignedUrl / delete`, `ctx.env`, `ctx.user`, `ctx.requestId`, `ctx.log.{info,warn,error}` — tracked 1:1 with the runner's `makeCtx()` in `functions-runner/worker_bootstrap.js`. Consumers get editor autocomplete + type-checking on every helper.

The subpath has **no `import` field** in `package.json` `exports`, only `types` — a consumer that tries to value-import from `@eurobase/sdk/functions` gets a clean bundler error instead of silently pulling in bytes, which reinforces that the module is for types only.

No breaking changes; the base `@eurobase/sdk` import surface is unchanged. Existing consumers can upgrade without touching any code.

## 0.6.0 — 2026-08-26

### Added — `service_only` RLS preset (#469)

- **New `rlsPreset: 'service_only'`** on `eb.db.schema.createTable()`. Locks a table down to the **secret (`ebsk_`) key only** — the public (`ebpk_`) key is denied every operation regardless of end-user auth state. Intended for tables your own backend touches via the service key exclusively (admin lookups migrated from another provider, PII the browser SDK must never reach, webhook-backing tables written by your Next.js/Express backend). Verified end-to-end against Postgres 16 on the standard non-owner runtime shape.
- Comprehensive doc comment on the `RLSPreset` union type mapping every preset's anon/end-user/secret contract in one place, and a new preset behaviour table in the README.

### Fixed — `read_only` preset now allows secret-key writes

- The `rlsPreset: 'read_only'` preset previously emitted only a `FOR SELECT USING (true)` policy, and Postgres RLS deny-by-default meant INSERT/UPDATE/DELETE were blocked for **everyone including the secret key**. The name implied "public reads, service writes" but the effect was "no one writes ever." Fixed to emit a companion `FOR ALL USING (public.is_service_role())` policy so the secret key can now INSERT/UPDATE/DELETE while anon-key reads still work.
- **Forward-only fix.** The preset applies at table-**creation** time, so any table you already created with the old `read_only` preset keeps the frozen-writes behaviour until it's recreated (or its policies are dropped and re-applied via the console DDL surface).

### Fixed — silent-failure at table creation now surfaces as HTTP 400

- Previously, if a requested `rlsPreset` failed to apply at CREATE TABLE time (e.g. the auto-detected user-id column didn't exist on your table), the response was a silent 200 with `rls_enabled: true` but no actual policies attached — indistinguishable from a working table until the first query came back with `"row-level security policy denied this operation"`. Now the request fails loudly (HTTP 400) with the underlying Postgres error, and the just-created table is dropped so retrying with a corrected preset is idempotent. This closes a class of "the preset silently broke the table" bug reports.

## 0.5.0 — 2026-07-03

### Added — end-user email flows (part of umbrella #257)

- **`eb.auth.verifyEmail(token)`** — confirms a user's email address using a token from the verification email. Call this from the page you configure as `email_verification_url`.
- **`eb.auth.forgotPassword(email, options?)`** — triggers a password-reset email. Always returns `error: null` (no enumeration).
- **`eb.auth.resetPassword(token, newPassword)`** — completes the reset using a token from the reset email.
- **`eb.auth.resendVerification(email, options?)`** — resends the verification email to an unconfirmed user.
- **`emailRedirectTo` option** on `signUp`, `requestMagicLink`, `forgotPassword`, `resendVerification`. Overrides the per-project `auth_config.{email_verification_url, password_reset_url, magic_link_url}` for a single call. Must be in `redirect_urls` allowlist — same defence Supabase runs on `additional_redirect_urls`.

### Fixed

- Backend (see PR #262) — verification / reset / magic-link emails now link to a **tenant-owned URL** instead of the broken `console.eurobase.app/verify-email` route that 404'd. Any tenant that had `require_email_confirmation` enabled had a broken signup; this release + the accompanying backend fix closes that. See tenant docs chapter 6 → "Email confirmation — end-to-end" (#261) for the setup guide.

## 0.4.0 — 2026-05-17

### Added

- **`eb.auth.exportMyData(format)`** and **`eb.auth.getMyExport(exportId)`** — self-serve DSAR exports for end-users (GDPR Article 15 / 20). The signed-in user queues an export of their own data and polls until ready. Rate-limited per user (default: 1 export / 24 hours).
- New types `ExportRequest` and `ExportStatus` re-exported from the package root.

### Notes

- Backend routes (`POST /v1/auth/me/export`, `GET /v1/auth/me/export/{id}`) have been live since the DSAR feature shipped — this release just adds the typed SDK helpers so apps don't need to hand-roll `fetch` + access-token plumbing for a "Download my data" button.

## 0.3.0 — 2026-05-12

### Added

- **`eb.functions.schedules`** — control-plane API for cron schedules attached to deployed edge functions. Closes the gap that forced developers to declare schedules through the dashboard separately from the function code (which lived in their repo).
  - `create(name, spec)` / `update(name, partialSpec)` / `get(name)` / `list()` / `delete(name)`
  - `createOrUpdate(name, spec)` for idempotent provisioning scripts
  - Discriminated `ScheduleError` with `code: 'already_exists' | 'not_found' | 'forbidden' | 'invalid'` so callers can branch on collisions cleanly.
- Schedules require a secret API key (`eb_sk_*`) — control-plane writes are gated server-side.
- Locked-in semantics: POSIX 5-field cron only, evaluated in the schedule's `timezone` (defaults to UTC); missed ticks during downtime dropped (no backfill); no overlap protection between ticks.

### Notes

- Function action_type extended to `function` on the backend so schedules can fire deployed edge functions directly (in addition to SQL and RPC actions).

## 0.2.3 — 2026-05-11

### Fixed

- **Realtime WebSocket URL** now passes `project_id` as a query parameter, fixing #62 where the gateway couldn't route events to the right project for end-user JWT realtime subscriptions.
- New `buildWebSocketURL()` helper on `RealtimeClient` so unit tests can assert the URL shape without spinning up a real socket.

## 0.2.2 — earlier

- Token propagation, realtime, edge function invocation, vault, DDL surface — see git history.

---

If you upgraded across multiple versions: the SDK is additive across 0.2 → 0.4. No breaking signature changes; the new methods are net-new namespaces on existing clients (`functions.schedules`, `auth.exportMyData`).

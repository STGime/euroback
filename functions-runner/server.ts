/**
 * Eurobase Edge Functions Runner
 *
 * Deno HTTP server that receives proxied requests from the Gateway,
 * loads function code from PostgreSQL, and executes it in a sandboxed context.
 *
 * This server runs inside the Kapsule cluster on an internal ClusterIP — it
 * is NEVER exposed to the public internet. Only the Gateway can reach it.
 */

import { isPaidPlan } from "./plans.ts";
import { asServiceError, quoteIdent, rlsContextStatements, tenantFuncRole, validIdentRe } from "./role.ts";
import { privilegeStatementError, uuidRe } from "./sql_guard.ts";
import { isBrokenConnection, isConnectionDrop, isLoginError, isPoolerBusyError, TenantDBPool } from "./tenant_db.ts";
import { functionCacheKey } from "./cache_key.ts";
import { dbErrorReply } from "./bridge.ts";
import type {
  ParentToWorker,
  SerializedRequest,
  SerializedResponse,
  WorkerToParent,
} from "./bridge.ts";
import { newVerifier, type Verifier } from "./hmac.ts";
import { openSealed, requirePerTenantSealed, resolveVaultSecret } from "./vault.ts";
import { RouteCache, type TenantDbRow, TenantDbNotReady, type TenantRoute } from "./tenant_route.ts";
import { createSignedUrl, deleteObject, uploadObject } from "./storage.ts";
import { createLogCapture, encodeLogLinesHeader } from "./logs.ts";
import { onWorkerError } from "./worker_errors.ts";
import { buildResponseBody } from "./response.ts";
import { type ExtensionCheck, finishExtensionCheck, startExtensionCheck } from "./extension_check.ts";
import { lateSqlRecord } from "./late_sql.ts";

// Closes GHSA-7428-mvpp-rhr7 layer 1: the runner's own login
// (`eurobase_function_runner`) has no grants on any tenant schema and,
// since stage B phase 1b, no membership in any tenant role. Customer SQL
// runs on a separate connection that logs in as the tenant's own
// `<schema>_func` role (see tenant_db.ts).
//
// The legacy DATABASE_URL env var is kept as a fallback during the
// rollout window so the runner doesn't crash on a partial-state deploy
// (k8s Secret update racing with pod restart). Once
// DATABASE_URL_FUNCTION_RUNNER is in every environment, the fallback
// can be removed.
const DB_URL = Deno.env.get("DATABASE_URL_FUNCTION_RUNNER") ?? Deno.env.get("DATABASE_URL") ?? "";

// One tenant's broken connection must never take down the runner for
// everyone: postgres.js can emit a connection error as an unhandled
// rejection (e.g. when PgBouncer closes a client after query_wait_timeout)
// in addition to rejecting the pending query. Log it and keep serving.
globalThis.addEventListener("unhandledrejection", (e) => {
  e.preventDefault();
  const r = e.reason as { code?: string; message?: string } | undefined;
  if (r?.code) {
    // Database driver error (postgres.js); the pending query was rejected too.
    console.warn(`[runner] db connection error (unhandled rejection): ${r.code} ${r.message ?? ""}`);
  } else {
    // Anything else is a runner bug: log loudly with a stable prefix to alert on.
    console.error(`[runner] BUG unhandled rejection: ${r?.message ?? String(e.reason)}`, (e.reason as Error)?.stack ?? "");
  }
});
// Same for an uncaught exception (e.g. thrown in an event listener): log it
// and keep serving, instead of exiting the process.
globalThis.addEventListener("error", (e) => {
  e.preventDefault();
  console.error(`[runner] BUG uncaught error: ${e.message}`, (e.error as Error)?.stack ?? "");
});
const PORT = parseInt(Deno.env.get("PORT") ?? "8000");
const MAX_CONCURRENT = parseInt(Deno.env.get("MAX_CONCURRENT_ISOLATES") ?? "50");
const CODE_CACHE_SIZE = parseInt(Deno.env.get("CODE_CACHE_SIZE") ?? "200");
const CODE_CACHE_TTL = parseInt(Deno.env.get("CODE_CACHE_TTL_SECONDS") ?? "300") * 1000;
// Byte budget for cached code (UTF-16 strings: ~2 bytes per char), so
// the cache stays bounded however large individual functions are.
const CODE_CACHE_MAX_BYTES = parseInt(Deno.env.get("CODE_CACHE_MAX_BYTES") ?? String(128 * 1024 * 1024));

// HMAC settings — closes GHSA-7428-mvpp-rhr7 layer 3.
//
// FUNCTIONS_RUNNER_HMAC_SECRET: shared secret with the gateway, ≥32 bytes.
// FUNCTIONS_RUNNER_HMAC_REQUIRE_SIGNED:
//   - "true"  → strict mode: missing/invalid signatures return 401.
//   - other   → soft mode: warn-only on missing signatures, but invalid
//               signatures are still rejected. Used briefly during the
//               rollout window where some gateway pods may not yet have
//               the secret.
const HMAC_SECRET = Deno.env.get("FUNCTIONS_RUNNER_HMAC_SECRET") ?? "";
const HMAC_REQUIRE_SIGNED = (Deno.env.get("FUNCTIONS_RUNNER_HMAC_REQUIRE_SIGNED") ?? "").toLowerCase() === "true";

// ── Size limits ──

const REQUEST_SIZE_FREE = 1 * 1024 * 1024;   // 1 MB
const REQUEST_SIZE_PRO = 5 * 1024 * 1024;     // 5 MB

const RESPONSE_SIZE_LIMIT = 5 * 1024 * 1024;  // 5 MB
const LOG_OUTPUT_LIMIT = 10 * 1024;            // 10 KB per invocation

// ── Simple LRU code cache ──

interface CachedFunction {
  code: string;
  env_vars: Record<string, string>;
  // The function may call ctx.db.asService().
  allowServiceRole: boolean;
  cachedAt: number;
}

const codeCache = new Map<string, CachedFunction>();
let codeCacheBytes = 0;

function entryBytes(fn: CachedFunction): number {
  let n = fn.code.length * 2;
  for (const [k, v] of Object.entries(fn.env_vars ?? {})) n += (k.length + v.length) * 2;
  return n;
}

function dropCached(key: string): void {
  const entry = codeCache.get(key);
  if (!entry) return;
  codeCache.delete(key);
  codeCacheBytes -= entryBytes(entry);
}

function getCached(key: string): CachedFunction | null {
  const entry = codeCache.get(key);
  if (!entry) return null;
  if (Date.now() - entry.cachedAt > CODE_CACHE_TTL) {
    dropCached(key);
    return null;
  }
  // Move to the end so eviction (oldest first) is least-recently-used
  // rather than first-inserted. (A project cycling through more
  // functions than the cache holds still evicts others; the cache only
  // saves a database load per invocation.)
  codeCache.delete(key);
  codeCache.set(key, entry);
  return entry;
}

function setCache(key: string, fn: CachedFunction): void {
  dropCached(key);
  const size = entryBytes(fn);
  if (size > CODE_CACHE_MAX_BYTES) return; // too big to cache; load on each call
  // Evict least-recently-used until there's room by count and bytes.
  while (codeCache.size > 0 && (codeCache.size >= CODE_CACHE_SIZE || codeCacheBytes + size > CODE_CACHE_MAX_BYTES)) {
    const oldest = codeCache.keys().next().value;
    if (oldest === undefined) break;
    dropCached(oldest);
  }
  codeCache.set(key, fn);
  codeCacheBytes += size;
}

// ── Concurrency limiter ──

let activeConcurrency = 0;

// ── Worker bootstrap ──
//
// Loaded once at startup. Each invocation creates a per-tenant Web
// Worker from this code with `permissions: 'none'` — no net, no env, no
// read/write/run/ffi. User JS runs there in isolation; capability calls
// (DB, vault, log) are proxied back to this parent process via
// postMessage.
//
// Closes GHSA-7428-mvpp-rhr7 layer 2.
const BOOTSTRAP_PATH = new URL("./worker_bootstrap.js", import.meta.url);
let bootstrapBlobUrl: string | null = null;

async function getBootstrapBlobUrl(): Promise<string> {
  if (bootstrapBlobUrl) return bootstrapBlobUrl;
  const code = await Deno.readTextFile(BOOTSTRAP_PATH);
  const blob = new Blob([code], { type: "application/javascript" });
  bootstrapBlobUrl = URL.createObjectURL(blob);
  return bootstrapBlobUrl;
}

// ── Database connection ──

// Use dynamic import for postgres — Deno supports it natively via deno.land/x.
// The shared connection (eurobase_function_runner) is used only for the
// platform lookups: runner_get_function and vault_get_for_runner.
// deno-lint-ignore no-explicit-any
let sql: any = null;

// Per-tenant logins (stage B): ctx.db.sql runs on a connection
// authenticated as the tenant's `<schema>_func` role. Requires
// FUNC_PASSWORD_SECRET; without it ctx.db.sql fails.
const FUNC_PASSWORD_SECRET = Deno.env.get("FUNC_PASSWORD_SECRET") ?? "";
// Tenant connections go through PgBouncer when set (#641 PR 3), e.g.
// postgres://pgbouncer.eurobase.svc.cluster.local:6432/eurobase_tenant?sslmode=disable
// (user/password are filled in per tenant). Unset: straight to Postgres.
const FUNC_DB_POOLER_URL = Deno.env.get("FUNC_DB_POOLER_URL") ?? "";
// Per pod. With FUNC_DB_POOLER_URL these are client connections to
// PgBouncer (cheap; its max_client_conn is 500 per replica) — see the
// budget note on the HPA in deploy/k8s/functions.yaml.
const TENANT_CONN_CAP = parseInt(Deno.env.get("RUNNER_TENANT_CONN_CAP") ?? (FUNC_DB_POOLER_URL ? "30" : "10"));
let tenantPool: TenantDBPool | null = null;
// Where each project's tenant data lives (#676): shared cluster, or a Team
// project's dedicated instance. Cached briefly per project.
const tenantRoutes = new RouteCache();

async function getTenantPool(): Promise<TenantDBPool | null> {
  if (FUNC_PASSWORD_SECRET.length < 32 || !DB_URL) return null;
  if (tenantPool) return tenantPool;
  const { default: postgres } = await import("https://deno.land/x/postgresjs@v3.4.7/mod.js");
  tenantPool = new TenantDBPool(
    FUNC_DB_POOLER_URL || DB_URL,
    FUNC_PASSWORD_SECRET,
    (url: string) => postgres(url, { max: 1, idle_timeout: 30 }),
    TENANT_CONN_CAP,
  );
  return tenantPool;
}

async function getDB() {
  if (sql) return sql;
  const { default: postgres } = await import("https://deno.land/x/postgresjs@v3.4.7/mod.js");
  sql = postgres(DB_URL, { max: 3 }); // platform lookups only
  return sql;
}

// ── Load function code ──

async function loadFunction(
  functionId: string,
  projectId: string,
  version: string | null = null,
): Promise<CachedFunction | null> {
  // Key by project+id+version so a redeploy is effective immediately
  // instead of after TTL expiry (see cache_key.ts, closes #200), and so a
  // cached entry is only ever served to the project it belongs to.
  const cacheKey = functionCacheKey(`${projectId}:${functionId}`, version);
  const cached = getCached(cacheKey);
  if (cached) return cached;

  try {
    const db = await getDB();
    // compiled_code is the esbuild artifact the gateway produces on
    // deploy (TS stripped, ESM -> CommonJS, closes #189). NULL means
    // the function predates the transpile step — fall back to the raw
    // source, which for those functions is plain JS by contract.
    //
    // env_vars at rest (#206): the legacy `env_vars` JSONB is plaintext
    // and being phased out; new writes land in (env_vars_blob,
    // env_vars_nonce, env_vars_key_version) sealed with the per-tenant
    // HKDF-derived AES-256-GCM key. We JOIN projects to get
    // schema_name (the HKDF salt — same one functions-runner/vault.ts
    // already uses for ctx.vault.get).
    //
    // Loaded through public.runner_get_function (migrations 000125/000126):
    // a SECURITY DEFINER lookup scoped to the calling project. The runner
    // role has no direct access to platform tables.
    const [row] = await db`
      SELECT code, env_vars_legacy, env_vars_blob, env_vars_nonce,
             env_vars_key_version, schema_name, allow_service_role
        FROM public.runner_get_function(${functionId}::uuid, ${projectId}::uuid)
    `;
    if (!row) return null;

    const env = await resolveEnvVars(row);

    const fn: CachedFunction = {
      code: row.code,
      env_vars: env,
      // Anything but true is "no".
      allowServiceRole: row.allow_service_role === true,
      cachedAt: Date.now(),
    };
    setCache(cacheKey, fn);
    return fn;
  } catch (err) {
    console.error("Failed to load function:", err);
    return null;
  }
}

// resolveEnvVars implements the read-path documented in migration 000067:
// sealed columns take precedence; legacy plaintext is the lazy-migration
// fallback; both absent is the empty map.
//
// A decryption failure is loudly logged and downgraded to an empty map.
// We deliberately do NOT fall through to legacy plaintext here — a
// developer who set env vars and saw them sealed shouldn't see them
// silently disappear and we shouldn't paper over a key-mismatch by
// reading the column we promised was deprecated.
async function resolveEnvVars(row: {
  env_vars_legacy: unknown;
  env_vars_blob: Uint8Array | null;
  env_vars_nonce: Uint8Array | null;
  env_vars_key_version: number | null;
  schema_name: string;
}): Promise<Record<string, string>> {
  const { env_vars_blob: blob, env_vars_nonce: nonce, env_vars_key_version: keyVer, schema_name: schemaName } = row;

  if (blob && nonce && keyVer != null) {
    try {
      const plaintext = await openSealed(schemaName, blob, nonce, keyVer);
      return JSON.parse(plaintext);
    } catch (err) {
      console.error(
        "[fn] env_vars decrypt failed — running with empty env until key is healed",
        err instanceof Error ? err.message : err,
      );
      return {};
    }
  }

  const legacy = row.env_vars_legacy;
  if (legacy == null) return {};
  if (typeof legacy === "string") {
    try {
      return JSON.parse(legacy) as Record<string, string>;
    } catch {
      return {};
    }
  }
  return legacy as Record<string, string>;
}

// ── Execute function ──

async function executeFunction(
  fn: CachedFunction,
  req: Request,
  headers: Headers,
): Promise<Response> {
  const projectId = headers.get("X-Project-ID") ?? "";
  const schemaName = headers.get("X-Schema-Name") ?? "";
  const userId = headers.get("X-User-ID") ?? "";
  const userEmail = headers.get("X-User-Email") ?? "";
  const plan = headers.get("X-Plan") ?? "free";
  const requestId = headers.get("X-Request-ID") ?? crypto.randomUUID();
  const functionId = headers.get("X-Function-ID") ?? "";
  // Set when the invocation answers 504 (runUserHandlerInWorker).
  let timedOut = false;

  // Determine timeout based on plan.
  const timeoutMs = isPaidPlan(plan) ? 60_000 : 10_000;

  // Defence-in-depth: validate schema name shape before it reaches SQL.
  // The gateway already validates this, but the runner is on the cluster
  // network and a future misconfiguration could expose it more broadly
  // (these headers are HMAC-verified in authenticateRequest below; this
  // shape check is the second layer).
  if (!validIdentRe.test(schemaName)) {
    return jsonResponse({ error: "invalid schema name", requestId }, 400);
  }
  const funcRole = tenantFuncRole(schemaName);
  if (!validIdentRe.test(funcRole)) {
    // Belt-and-braces: tenantFuncRole() should never return invalid since
    // schemaName already passed validIdentRe, but hard-fail if it does.
    return jsonResponse({ error: "invalid tenant role", requestId }, 400);
  }

  // The per-invocation Web Worker (created below) runs user JS with
  // `permissions: 'none'`. DB / vault calls come back to this parent
  // over postMessage and run here under the per-tenant role.
  // Mirrors query.TenantSearchPath: the project schema, then the shared
  // pgcrypto wrappers (000170). No public, as for SDK SQL and cron.
  const setPathSQL = "SET LOCAL search_path TO " + quoteIdent(schemaName) + ", ext_pgcrypto";
  const db = await getDB();

  // Where this project's tenant data lives (#676), per call (RouteCache
  // keeps it for a few seconds). A Team project runs on its dedicated
  // instance; a failed lookup or an instance that isn't serving (not yet
  // active, being upgraded / restored / in maintenance) fails the call
  // (retryable) — never the shared cluster.
  function tenantRoute(): Promise<TenantRoute> {
    return tenantRoutes.get(projectId, async (pid) => {
      try {
        return await db`SELECT id::text AS id, host, port, database_name, state FROM public.runner_get_tenant_db(${pid}::uuid)` as unknown as TenantDbRow[];
      } catch (err) {
        console.error(`[tenant-db] route lookup for ${pid} failed`, err instanceof Error ? err.message : err);
        throw new Error("database routing is unavailable for this project; retry shortly");
      }
    });
  }
  async function dedicatedTarget() {
    const r = await tenantRoute();
    if (r.kind === "not_ready") throw new TenantDbNotReady(r.state);
    return r.kind === "dedicated" ? r.target : undefined;
  }
  // deno-lint-ignore no-explicit-any
  async function vaultLookup(): Promise<((name: string) => Promise<any>) | undefined> {
    const target = await dedicatedTarget();
    if (!target) return undefined; // shared cluster: public.vault_get_for_runner
    const tp = await getTenantPool();
    if (!tp) throw new Error("database access is not configured on this runner (FUNC_PASSWORD_SECRET)");
    return async (name: string) => {
      const lease = await tp.acquire(schemaName, funcRole, target);
      try {
        const rows = await lease.client.unsafe(
          `SELECT encrypted, nonce, key_version FROM ${quoteIdent(schemaName)}.runner_vault_get($1)`,
          [name],
        );
        return requirePerTenantSealed(rows);
      } catch (err) {
        if (isLoginError(err) || isBrokenConnection(err)) lease.invalidate();
        throw err;
      } finally {
        lease.release();
      }
    };
  }
  const logCapture = createLogCapture(projectId, LOG_OUTPUT_LIMIT);

  // deno-lint-ignore no-explicit-any
  async function runDBSql(query: string, params: unknown[], asService = false): Promise<any> {
    const callStartedAt = Date.now();
    try {
      const rows = await runDBSqlOnce(query, params, asService);
      logIfLate(callStartedAt);
      return rows;
    } catch (err) {
      logIfLate(callStartedAt, err);
      throw err;
    }
  }

  // A call that ends after the invocation's budget: its caller already got
  // 504, so record how it ended (see late_sql.ts).
  function logIfLate(callStartedAt: number, ...err: unknown[]) {
    const rec = lateSqlRecord({
      timedOut, callStartedAt, now: Date.now(), budgetMs: timeoutMs,
      projectId, functionId, requestId, err: err.length ? err[0] : undefined,
    });
    if (rec) console.warn(JSON.stringify(rec));
  }

  // deno-lint-ignore no-explicit-any
  async function runDBSqlOnce(query: string, params: unknown[], asService = false): Promise<any> {
    // ctx.db.asService() needs the function's own setting. Checked here,
    // before anything reaches the database. A call without a user is the
    // service role anyway, so code shared by user calls and cron runs
    // doesn't need the setting for the latter.
    if (asService && userId) {
      const denied = asServiceError(fn.allowServiceRole);
      if (denied) throw new Error(denied);
    }
    // Customer SQL must not change the role or search_path set below.
    const guardErr = privilegeStatementError(query);
    if (guardErr) throw new Error(guardErr);

    // Statement timeout per transaction, matching the invocation budget,
    // so a query from an invocation that already timed out can't keep a
    // per-tenant connection busy.
    const timeoutSQL = `SET LOCAL statement_timeout = ${timeoutMs}`;

    // Customer SQL only ever runs on a connection that logs in as the
    // tenant's own `<schema>_func` role (stage B phase 1b). There is no
    // shared-connection fallback: the runner's own login is no longer a
    // member of any tenant role, and falling back is exactly the path a
    // tenant could steer into to reach another tenant.
    const tp = await getTenantPool();
    if (!tp) {
      throw new Error("database access is not configured on this runner (FUNC_PASSWORD_SECRET)");
    }
    // Throws the retryable not-ready / routing error itself.
    const target = await dedicatedTarget();
    // One retry when the connection drops before the transaction started
    // (pooler restart, idle-close race): no SQL has run yet, so it's safe.
    for (let attempt = 1; ; attempt++) {
      let started = false;
      let lease;
      try {
        lease = await tp.acquire(schemaName, funcRole, target);
        // deno-lint-ignore no-explicit-any
        return await lease.client.begin(async (tx: any) => {
          started = true;
          // The statement timeout, search_path and (last) string-literal
          // parsing: the server tokenizes string literals the way
          // sql_guard.ts does, whatever earlier customer code changed
          // (transaction-local). Constant SQL, sent in one round trip; on the
          // shared cluster together with the extension check's first read.
          const prelude = `${timeoutSQL}; ${setPathSQL}; SET LOCAL standard_conforming_strings = on`;
          // Shared cluster: the statement (and any function or trigger it
          // runs) may not change the database's extensions. A dedicated
          // (Team) database is the customer's own: no check there.
          let check: ExtensionCheck = null;
          if (target) await tx.unsafe(prelude).simple();
          else check = await startExtensionCheck(tx, funcRole, prelude);
          // Mirror the gateway's RLS context so auth_uid() /
          // is_service_role() behave the same in functions as in gateway
          // REST — see rlsContextStatements in role.ts. Closes #188.
          for (const stmt of rlsContextStatements(userId, asService)) {
            await tx.unsafe(stmt.sql, stmt.params);
          }
          const rows = await tx.unsafe(query, params);
          await finishExtensionCheck(tx, check);
          return rows;
        });
      } catch (err) {
        // Errors raised once the transaction started (customer SQL, even
        // with an auth-like SQLSTATE) pass through unchanged. A broken
        // connection is still dropped, so the next call gets a new one
        // instead of failing on the old client for good.
        if (started) {
          if (isBrokenConnection(err)) {
            lease?.invalidate();
            console.warn(`[tenant-db] connection for ${funcRole} broke during a transaction (${(err as { code?: string }).code}); dropped`);
          }
          throw err;
        }
        // A connection that closed or ended with a FATAL before any SQL
        // ran is retried once on a new client (login failures and a busy
        // pooler are FATAL too, but get their own answers below).
        const droppedBeforeStart = isConnectionDrop(err) ||
          (isBrokenConnection(err) && !isLoginError(err) && !isPoolerBusyError(err));
        if (droppedBeforeStart && attempt === 1) {
          lease?.invalidate();
          console.warn(`[tenant-db] connection for ${funcRole} dropped before the transaction; retrying once`);
          continue;
        }
        if (isPoolerBusyError(err)) {
          lease?.invalidate();
          console.warn(`[tenant-db] pooler busy for ${funcRole}`);
          throw new Error("the database is busy for this project; retry shortly");
        }
        // A failed login (not applied yet for a brand-new project) gets a
        // retryable message and a fresh client next time.
        if (isLoginError(err)) {
          lease?.invalidate();
          console.warn(`[tenant-db] login for ${funcRole} failed (${(err as { code?: string }).code})`);
          throw new Error("database login for this project is unavailable; retry shortly");
        }
        // Dedicated instance unreachable / refusing before any SQL ran
        // (DNS, TLS, CONNECT not granted yet): same retryable shape, the
        // driver's error goes to our log only.
        if (target) {
          lease?.invalidate();
          console.warn(`[tenant-db] dedicated database for ${funcRole} unavailable`, err instanceof Error ? err.message : err);
          throw new Error("the project's database is unavailable; retry shortly");
        }
        if (isBrokenConnection(err)) lease?.invalidate();
        throw err;
      } finally {
        lease?.release();
      }
    }
  }

  // Materialise the request body up front. The worker can't stream
  // across the postMessage boundary, and we already enforce a 5MB
  // request-size limit upstream, so a single Uint8Array is fine.
  let bodyBytes: Uint8Array | null = null;
  if (req.body) {
    bodyBytes = new Uint8Array(await req.arrayBuffer());
  }
  const serializedRequest: SerializedRequest = {
    method: req.method,
    url: req.url,
    headers: [...req.headers.entries()],
    body: bodyBytes,
  };

  const bootstrapUrl = await getBootstrapBlobUrl();
  // Worker capability boundaries — closes #83. We allow outbound `net`
  // because edge functions need to call external APIs (Stripe, OpenAI,
  // fal.ai, etc.); cluster-internal egress (Postgres, gateway, kube-dns
  // beyond UDP/53) is blocked by the k8s NetworkPolicy on the functions
  // Deployment, so user JS still can't reach internal services. Every
  // other permission is explicitly denied to keep credential isolation
  // intact (env was the original load-bearing property — sandbox_test
  // still asserts Deno.env is unreadable).
  //
  // Defaults of unspecified keys would inherit from the parent process,
  // which has --allow-env / --allow-read=/app — so we list every
  // permission explicitly and never rely on defaults.
  const worker = new Worker(bootstrapUrl, {
    type: "module",
    deno: {
      permissions: {
        net: true,
        env: false,
        read: false,
        write: false,
        run: false,
        ffi: false,
        sys: false,
        import: false,
      },
    },
  });

  return await runUserHandlerInWorker({
    worker,
    fn,
    requestId,
    projectId,
    schemaName,
    userId,
    serializedRequest,
    user: userId ? { id: userId, email: userEmail } : null,
    timeoutMs,
    runDBSql,
    vaultLookup,
    db,
    logCapture,
    onTimeout: () => {
      timedOut = true;
    },
  });
}

// runUserHandlerInWorker drives the load → invoke → result lifecycle for
// a single Worker. Wires up the postMessage RPC for db.sql / vault.get /
// log, enforces the timeout, and tears the worker down on every exit.
async function runUserHandlerInWorker(opts: {
  worker: Worker;
  fn: CachedFunction;
  requestId: string;
  projectId: string;
  schemaName: string;
  userId: string;
  serializedRequest: SerializedRequest;
  user: { id: string; email: string } | null;
  timeoutMs: number;
  runDBSql: (query: string, params: unknown[], asService?: boolean) => Promise<unknown>;
  // deno-lint-ignore no-explicit-any
  vaultLookup: () => Promise<((name: string) => Promise<any>) | undefined>;
  // deno-lint-ignore no-explicit-any
  db: any;
  // deno-lint-ignore no-explicit-any
  logCapture: ReturnType<typeof createLogCapture>;
  // Called when the invocation answers 504.
  onTimeout?: () => void;
}): Promise<Response> {
  const {
    worker,
    fn,
    requestId,
    projectId,
    schemaName,
    userId,
    serializedRequest,
    user,
    timeoutMs,
    runDBSql,
    vaultLookup,
    db,
    logCapture,
    onTimeout,
  } = opts;
  const storageCtx = { projectID: projectId, schemaName, userID: userId };

  let timeoutTimer: number | undefined;
  let settled = false;

  return new Promise<Response>((resolve) => {
    const cleanup = () => {
      if (settled) return;
      settled = true;
      if (timeoutTimer !== undefined) clearTimeout(timeoutTimer);
      try {
        worker.terminate();
      } catch (_) {
        // worker may already be gone.
      }
    };

    // Attaches captured log lines to the response header the
    // gateway parses in HandleInvoke to persist into
    // edge_function_logs.log_lines. Header omitted when the
    // invocation emitted no ctx.log.* calls (nothing to persist).
    // Base64 because header values must be ASCII-safe and log
    // messages/data are user-supplied UTF-8.
    const attachLogsHeader = (headers: Headers) => {
      const encoded = encodeLogLinesHeader(logCapture.getLines());
      if (encoded) headers.set("X-Function-Logs", encoded);
    };

    const respondError = (status: number, message: string) => {
      cleanup();
      const errResponse = jsonResponse({ error: message, requestId }, status);
      attachLogsHeader(errResponse.headers);
      resolve(errResponse);
    };

    const respondResponse = (serialized: SerializedResponse) => {
      cleanup();
      // The worker shares its global with tenant code, so check the shape.
      if (!serialized || typeof serialized !== "object" || !Array.isArray(serialized.headers) ||
          (serialized.body != null && !(serialized.body instanceof Uint8Array))) {
        const malformed = jsonResponse({ error: "invalid function response", requestId }, 500);
        attachLogsHeader(malformed.headers);
        resolve(malformed);
        return;
      }
      if ((serialized.body?.byteLength ?? 0) > RESPONSE_SIZE_LIMIT) {
        const tooLarge = jsonResponse({
          error: "Response too large",
          limit: `${RESPONSE_SIZE_LIMIT / 1024 / 1024}MB`,
          requestId,
        }, 413);
        attachLogsHeader(tooLarge.headers);
        resolve(tooLarge);
        return;
      }
      const built = buildResponseBody(serialized.status, serialized.body);
      if (!built.ok) {
        const invalid = jsonResponse({ error: built.error, requestId }, 500);
        attachLogsHeader(invalid.headers);
        resolve(invalid);
        return;
      }
      try {
        const headers = new Headers();
        for (const [k, v] of serialized.headers) headers.set(k, v);
        headers.set("X-Request-ID", requestId);
        attachLogsHeader(headers);
        resolve(new Response(built.body, { status: built.status, headers }));
      } catch (err) {
        // Never leave the request unanswered (e.g. a header Deno refuses).
        const failed = jsonResponse({ error: `invalid function response: ${err instanceof Error ? err.message : String(err)}`, requestId }, 500);
        attachLogsHeader(failed.headers);
        resolve(failed);
      }
    };

    timeoutTimer = setTimeout(() => {
      onTimeout?.();
      respondError(504, "Function timed out");
    }, timeoutMs);

    onWorkerError(worker, (message) => {
      console.error(`[fn:${projectId}] Worker error:`, message);
      respondError(500, message || "worker error");
    });

    worker.addEventListener("message", (event: MessageEvent) => {
      // Anything this listener throws would be uncaught in the runner: answer
      // the invocation with a 500 instead.
      try {
        if (settled) return;
        const msg = event.data as WorkerToParent;
        if (!msg || typeof msg.type !== "string") return;
        switch (msg.type) {
          case "loaded": {
            const invokeMsg: ParentToWorker = {
              type: "invoke",
              request: serializedRequest,
              env: fn.env_vars,
              user,
              requestId,
              timeoutMs,
            };
            worker.postMessage(invokeMsg);
            break;
          }
          case "result":
            respondResponse(msg.response);
            break;
          case "error":
            respondError(500, msg.message);
            break;
          case "log":
            if (msg.level === "ERROR") logCapture.error(msg.msg, msg.data as Record<string, unknown> | undefined);
            else if (msg.level === "WARN") logCapture.warn(msg.msg, msg.data as Record<string, unknown> | undefined);
            else logCapture.info(msg.msg, msg.data as Record<string, unknown> | undefined);
            break;
          case "db.sql.call": {
            // Run the query under the per-tenant role and post the
            // result back. Errors are reported as `error` strings so the
            // worker's RPC layer can rebuild an Error.
            runDBSql(msg.query, msg.params, msg.service === true)
              .then((rows) => {
                if (settled) return;
                const reply: ParentToWorker = { type: "db.sql.result", id: msg.id, rows };
                worker.postMessage(reply);
              })
              .catch((err) => {
                if (settled) return;
                const reply: ParentToWorker = { type: "db.sql.result", id: msg.id, ...dbErrorReply(err) };
                worker.postMessage(reply);
              });
            break;
          }
          case "vault.get.call": {
            // Closes #79: read the encrypted blob via the SECURITY DEFINER
            // helper public.vault_get_for_runner (migration 000049,
            // key_version added in 000061) and decrypt locally with the
            // key for the version the secret was sealed with (#201).
            // Missing secret → null; platform-side failures (no key,
            // lookup/decrypt failure) → error, which the worker's RPC
            // layer surfaces to user code as a thrown Error so "secret
            // missing" and "vault broken" are distinguishable.
            // A Team project's vault is on its dedicated instance (#676):
            // read it there through <schema>.runner_vault_get as the
            // project's own function role.
            vaultLookup()
              .then((lookup) => resolveVaultSecret(db, projectId, schemaName, msg.name, lookup))
              .catch((err) => ({ error: `vault unavailable: ${err instanceof Error ? err.message : String(err)}` }))
              .then((result) => {
                if (settled) return;
                if ("error" in result) {
                  logCapture.warn(`vault.get(${JSON.stringify(msg.name)}) failed: ${result.error}`);
                  const reply: ParentToWorker = { type: "vault.get.result", id: msg.id, value: null, error: result.error };
                  worker.postMessage(reply);
                  return;
                }
                const reply: ParentToWorker = { type: "vault.get.result", id: msg.id, value: result.value };
                worker.postMessage(reply);
              })
              .catch((err) => {
                if (settled) return;
                console.error(`[fn:${projectId}] vault.get failed`, err);
                const reply: ParentToWorker = { type: "vault.get.result", id: msg.id, value: null, error: "vault unavailable: internal error" };
                worker.postMessage(reply);
              });
            break;
          }
          case "storage.upload.call": {
            // Closes #85. POST the bytes to the gateway's HMAC-protected
            // /internal/functions/storage/upload. Errors come back as
            // `{ error: string }` so the worker's RPC layer rejects the
            // user-side Promise; success delivers `{ key, size }`.
            uploadObject(storageCtx, msg.key, msg.body, msg.contentType ?? "application/octet-stream")
              .then((result) => {
                if (settled) return;
                const reply: ParentToWorker = { type: "storage.upload.result", id: msg.id, ...result };
                worker.postMessage(reply);
              });
            break;
          }
          case "storage.signed_url.call": {
            createSignedUrl(storageCtx, msg.key, msg.operation, {
              expiresIn: msg.expiresIn,
              contentType: msg.contentType,
            }).then((result) => {
              if (settled) return;
              const reply: ParentToWorker = { type: "storage.signed_url.result", id: msg.id, ...result };
              worker.postMessage(reply);
            });
            break;
          }
          case "storage.delete.call": {
            deleteObject(storageCtx, msg.key).then((result) => {
              if (settled) return;
              const reply: ParentToWorker = { type: "storage.delete.result", id: msg.id, ...result };
              worker.postMessage(reply);
            });
            break;
          }
        }
          } catch (err) {
        console.error(`[runner] BUG message handling failed: ${err instanceof Error ? err.message : String(err)}`, (err as Error)?.stack ?? "");
        respondError(500, "internal error while handling the function's response");
      }
    });

    // First message: ship user code so the worker can load it via
    // Function constructor. Doing this on a tick separation ensures
    // the message-event listener above is fully wired before we send.
    queueMicrotask(() => {
      const loadMsg: ParentToWorker = { type: "load", code: fn.code };
      worker.postMessage(loadMsg);
    });
  });
}

// ── Helpers ──

function jsonResponse(body: Record<string, unknown>, status: number): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { "Content-Type": "application/json" },
  });
}

// ── HMAC verifier (lazy-initialised) ──
//
// Constructed once on the first authenticated request. We don't await
// the import key at module-load so a transient secret-typo crash
// surfaces as a 500 on the first request, not at process boot — the
// pod stays running and operators can fix the env var without rolling
// the deployment.
let _verifier: Verifier | null = null;
let _verifierError: Error | null = null;

async function getVerifier(): Promise<Verifier | null> {
  if (_verifier) return _verifier;
  if (_verifierError) return null;
  if (!HMAC_SECRET) return null;
  try {
    _verifier = await newVerifier(HMAC_SECRET);
    return _verifier;
  } catch (err) {
    _verifierError = err instanceof Error ? err : new Error(String(err));
    console.error(
      "FATAL: failed to initialise HMAC verifier — gateway → runner traffic is unauthenticated",
      _verifierError,
    );
    return null;
  }
}

// authenticateRequest verifies the HMAC signature on /invoke. Behaviour:
//   - Strict mode (HMAC_REQUIRE_SIGNED=true) and HMAC_SECRET set:
//     returns 401 on missing or bad signature.
//   - Soft mode (default) and HMAC_SECRET set:
//     missing signature → warn + accept; bad signature → 401.
//   - HMAC_SECRET unset:
//     warn + accept (rollout window only).
//
// Returns null on success, a Response on rejection.
async function authenticateRequest(req: Request, requestId: string): Promise<Response | null> {
  if (!HMAC_SECRET) {
    if (HMAC_REQUIRE_SIGNED) {
      console.error(
        "rejecting unsigned request: FUNCTIONS_RUNNER_HMAC_REQUIRE_SIGNED=true but HMAC_SECRET is empty",
      );
      return jsonResponse({ error: "runner misconfigured", requestId }, 500);
    }
    console.warn("HMAC_SECRET not set — accepting unsigned request (rollout-window soft mode)");
    return null;
  }
  const verifier = await getVerifier();
  if (!verifier) {
    return jsonResponse({ error: "runner misconfigured", requestId }, 500);
  }
  const result = await verifier.verify(req.headers);
  if (result.ok) return null;

  if (result.reason === "missing" && !HMAC_REQUIRE_SIGNED) {
    console.warn("accepting unsigned request (soft mode); set FUNCTIONS_RUNNER_HMAC_REQUIRE_SIGNED=true to enforce");
    return null;
  }
  console.warn(`rejecting request: ${result.reason}`);
  return jsonResponse({ error: "unauthorized", reason: result.reason, requestId }, 401);
}

// ── HTTP Server ──

Deno.serve({ port: PORT }, async (req: Request): Promise<Response> => {
  const url = new URL(req.url);

  // Health check — never authenticated.
  if (url.pathname === "/health") {
    return jsonResponse({
      status: "ok",
      active: activeConcurrency,
      cached: codeCache.size,
    }, 200);
  }

  // Function invocation.
  if (url.pathname === "/invoke") {
    const functionId = req.headers.get("X-Function-ID");
    const functionVersion = req.headers.get("X-Function-Version");
    const requestId = req.headers.get("X-Request-ID") ?? crypto.randomUUID();
    const plan = req.headers.get("X-Plan") ?? "free";

    // Authenticate before doing any work.
    const rejection = await authenticateRequest(req, requestId);
    if (rejection) return rejection;

    if (!functionId) {
      return jsonResponse({ error: "Missing X-Function-ID header", requestId }, 400);
    }

    // Enforce request body size limit.
    const contentLength = parseInt(req.headers.get("Content-Length") ?? "0");
    const maxRequestSize = isPaidPlan(plan) ? REQUEST_SIZE_PRO : REQUEST_SIZE_FREE;
    if (contentLength > maxRequestSize) {
      return jsonResponse({
        error: "Request body too large",
        limit: `${maxRequestSize / 1024 / 1024}MB`,
        requestId,
      }, 413);
    }

    // Concurrency check.
    if (activeConcurrency >= MAX_CONCURRENT) {
      return jsonResponse({ error: "Too many concurrent executions", requestId }, 429);
    }

    // Load function code.
    const projectIdHeader = req.headers.get("X-Project-ID") ?? "";
    if (!uuidRe.test(projectIdHeader)) {
      return jsonResponse({ error: "invalid project id", requestId }, 400);
    }
    const fn = await loadFunction(functionId, projectIdHeader, functionVersion);
    if (!fn) {
      return jsonResponse({ error: "Function not found or disabled", requestId }, 404);
    }

    // Execute.
    activeConcurrency++;
    try {
      return await executeFunction(fn, req, req.headers);
    } finally {
      activeConcurrency--;
    }
  }

  return jsonResponse({ error: "Not found" }, 404);
});

console.log(`Eurobase Function Runner listening on port ${PORT}`);

// Per-tenant database connections for ctx.db.sql (stage B).
//
// When FUNC_PASSWORD_SECRET is set, customer SQL runs on a connection
// that *logs in as* the tenant's `<schema>_func` role (password derived
// the same way as internal/tenantlogin.FuncPassword), so the session
// identity itself is the tenant. There is no shared-connection fallback
// (phase 1b): the runner's own login is a member of no tenant role.
//
// Budget (shared cluster, max_connections=100): one connection per
// tenant, a soft global cap, idle close, LRU eviction of *idle* entries
// only — a connection with a transaction in flight is never closed.

import { type DedicatedTarget, dedicatedDbUrl, dedicatedSubject, targetKey } from "./tenant_route.ts";

const enc = new TextEncoder();

/**
 * HMAC-SHA256(secret, "funcpw:" + subject), hex. Must match Go FuncPassword.
 * The subject is the schema on the shared cluster, dedicatedSubject() on a
 * Team project's instance.
 */
export async function funcPassword(secret: string, schema: string): Promise<string> {
  const key = await crypto.subtle.importKey("raw", enc.encode(secret), { name: "HMAC", hash: "SHA-256" }, false, ["sign"]);
  const sig = new Uint8Array(await crypto.subtle.sign("HMAC", key, enc.encode("funcpw:" + schema)));
  return Array.from(sig, (b) => b.toString(16).padStart(2, "0")).join("");
}

/** Builds the tenant connection URL from the runner's own DB URL. */
export function tenantDbUrl(baseUrl: string, role: string, password: string): string {
  const u = new URL(baseUrl);
  u.username = encodeURIComponent(role);
  u.password = encodeURIComponent(password);
  return u.toString();
}

// deno-lint-ignore no-explicit-any
export type SqlClient = any;
export type ClientFactory = (url: string) => SqlClient;

interface Entry {
  client: Promise<SqlClient>;
  lastUsed: number;
  inUse: number;
  /** Dropped from the cache; closed once its last lease is released. */
  dropped?: boolean;
}

export interface Lease {
  client: SqlClient;
  release: () => void;
  /**
   * Drops this lease's client (after a failed login or a broken
   * connection) if it is still the cached one. The client is closed once
   * every lease on it has been released.
   */
  invalidate: () => void;
}

export class TenantDBPool {
  private entries = new Map<string, Entry>();

  constructor(
    private readonly baseUrl: string,
    private readonly secret: string,
    private readonly factory: ClientFactory,
    private readonly cap = 20,
    private readonly now: () => number = Date.now,
  ) {}

  get size(): number {
    return this.entries.size;
  }

  /**
   * Leases the tenant's client. Concurrent first calls share one client;
   * the caller must release() when its transaction has finished.
   */
  async acquire(schema: string, role: string, target?: DedicatedTarget): Promise<Lease> {
    // A Team project's client connects to its dedicated instance (#676);
    // the key includes the target so a shared-cluster client is never
    // reused for it (or the other way round after an upgrade).
    const key = target ? `${schema}@${targetKey(target)}` : schema;
    let entry = this.entries.get(key);
    if (!entry) {
      this.evictIdleOverCap();
      const client = funcPassword(this.secret, target ? dedicatedSubject(target, schema) : schema).then((pw) =>
        this.factory(target ? dedicatedDbUrl(target, role, pw) : tenantDbUrl(this.baseUrl, role, pw))
      );
      entry = { client, lastUsed: this.now(), inUse: 0 };
      this.entries.set(key, entry);
    }
    entry.inUse++;
    entry.lastUsed = this.now();
    const e = entry;
    let released = false;
    try {
      const client = await e.client;
      return {
        client,
        release: () => {
          if (released) return;
          released = true;
          e.inUse--;
          e.lastUsed = this.now();
          if (e.dropped && e.inUse === 0) this.close(e);
        },
        invalidate: () => {
          if (this.entries.get(key) === e) this.drop(key);
        },
      };
    } catch (err) {
      e.inUse--;
      if (this.entries.get(key) === e) this.entries.delete(key);
      throw err;
    }
  }

  /** Evicts least-recently-used *idle* entries while at/over the cap. */
  private evictIdleOverCap(): void {
    while (this.entries.size >= this.cap) {
      let oldest: string | null = null;
      let oldestAt = Infinity;
      for (const [k, v] of this.entries) {
        if (v.inUse === 0 && v.lastUsed < oldestAt) {
          oldest = k;
          oldestAt = v.lastUsed;
        }
      }
      if (oldest === null) return; // all busy: soft cap, idle_timeout reclaims later
      this.drop(oldest);
    }
  }

  /**
   * Removes an entry and closes its client in the background once idle:
   * now, or when its last lease is released. Never kills a running
   * transaction. Closing explicitly matters for a broken client, whose
   * connection may never go idle for postgres.js idle_timeout.
   */
  private drop(schema: string): void {
    const e = this.entries.get(schema);
    if (!e) return;
    this.entries.delete(schema);
    e.dropped = true;
    if (e.inUse === 0) this.close(e);
  }

  private close(e: Entry): void {
    e.client.then((c) => c.end({ timeout: 5 })).catch(() => {
      // closing a broken client is best-effort
    });
  }
}

/**
 * A failed tenant login: bad password / role not loginable (28P01, 28000),
 * the role's CONNECTION LIMIT reached (53300), or PgBouncer refusing the
 * login (it reports auth failures as 08P01 "SASL authentication failed").
 */
export function isLoginError(err: unknown): boolean {
  // deno-lint-ignore no-explicit-any
  const e = err as any;
  const code = e?.code;
  if (code === "28P01" || code === "28000" || code === "53300") return true;
  return code === "08P01" && /authentication failed/i.test(String(e?.message ?? ""));
}

/**
 * PgBouncer could not serve the client in time: the tenant's pool stayed
 * full past query_wait_timeout, or the pooler is out of client slots.
 * Both arrive as 08P01 and close the connection; the call is retryable.
 */
export function isPoolerBusyError(err: unknown): boolean {
  // deno-lint-ignore no-explicit-any
  const e = err as any;
  return e?.code === "08P01" &&
    /query_wait_timeout|no more connections allowed|server login/i.test(String(e?.message ?? ""));
}

/**
 * The client's connection can't be trusted any more: the driver's own
 * connection errors, or a FATAL error from the server or PgBouncer (a
 * FATAL always ends the session: PgBouncer's "server conn crashed?",
 * 57P01 admin shutdown, …). A SQLSTATE alone is not enough: project SQL
 * can raise any SQLSTATE (RAISE … USING ERRCODE = '08006'), but only at
 * severity ERROR, so a raised code never drops the client. Project SQL
 * can still end its own session for real (e.g. a very short
 * idle_in_transaction_session_timeout); that drops and reopens its own
 * client, which gains it nothing over the reconnect the driver already
 * did before. The client must not be reused after such an error, even
 * when it ended a transaction that had already started.
 */
export function isBrokenConnection(err: unknown): boolean {
  // deno-lint-ignore no-explicit-any
  const e = err as any;
  const code = String(e?.code ?? "");
  // postgres.js connection errors; never a 5-character SQLSTATE.
  if (code.startsWith("CONNECTION_") || ["CONNECT_TIMEOUT", "ECONNRESET", "ECONNABORTED", "ENOTCONN", "EPIPE", "ETIMEDOUT"].includes(code)) {
    return true;
  }
  const severity = String(e?.severity ?? e?.severity_local ?? "");
  return severity === "FATAL" || severity === "PANIC";
}

/**
 * The connection closed or reset before a transaction started (pooler
 * restart, idle-close race) — safe to retry on a fresh client. A draining
 * PgBouncer (SIGINT safe shutdown) refuses a new BEGIN with
 * `08P01 server shutting down`; the retry lands on the other replica.
 */
export function isConnectionDrop(err: unknown): boolean {
  // deno-lint-ignore no-explicit-any
  const e = err as any;
  if (e?.code === "08P01" && /server shutting down/i.test(String(e?.message ?? ""))) return true;
  return ["CONNECTION_CLOSED", "CONNECTION_ENDED", "CONNECTION_DESTROYED", "ECONNRESET", "EPIPE"].includes(e?.code);
}

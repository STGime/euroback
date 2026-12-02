// Extension check for customer SQL on the shared cluster (000169). Mirrors
// db.WithExtensionCheck in the gateway: project code may not create, alter
// or drop the database's extensions, which every project on the shared
// database depends on.

export const EXTENSION_CHANGE_REFUSAL =
  "extensions are managed by the platform: they belong to the whole database, not to your project, " +
  "so project code can't create, change or remove them. On Pro, contact support and we enable the one you need " +
  "for your project; on Team, install it over your database's direct connection";

// deno-lint-ignore no-explicit-any
type Tx = { unsafe: (sql: string, params?: unknown[]) => Promise<any[]> };

const access = new Map<string, { ok: boolean; until: number }>();

/** Test hook: forget cached access answers. */
export function resetExtensionCheckCache(): void {
  access.clear();
}

/** Whether the session's role may call public.extension_fingerprint(); never fails the transaction. */
async function canRead(tx: Tx, role: string): Promise<boolean> {
  const cached = access.get(role);
  if (cached && Date.now() < cached.until) return cached.ok;
  // EXECUTE alone isn't enough: calling public.x also needs USAGE on the schema.
  const rows = await tx.unsafe(
    "SELECT pg_catalog.has_function_privilege(pg_catalog.to_regprocedure('public.extension_fingerprint()'), 'EXECUTE') " +
      "AND pg_catalog.has_schema_privilege('public', 'USAGE') AS ok",
  );
  const ok = rows[0]?.ok === true;
  if (!ok && rows[0]?.ok === false) {
    console.warn(`[tenant-db] extension check skipped: ${role} can't execute public.extension_fingerprint()`);
  }
  access.set(role, { ok, until: Date.now() + (ok ? 5 * 60_000 : 60_000) });
  return ok;
}

async function fingerprint(tx: Tx, role: string): Promise<string> {
  try {
    const rows = await tx.unsafe("SELECT public.extension_fingerprint() AS fp");
    return String(rows[0].fp);
  } catch (err) {
    // Function or grant gone since it was cached: probe again next time.
    access.delete(role);
    throw err;
  }
}

/**
 * Runs run() in tx and throws EXTENSION_CHANGE_REFUSAL (which rolls the
 * transaction back) when it changed the database's extensions. Skipped when
 * the role can't read the fingerprint (a brand-new project, a dedicated
 * database: callers also skip dedicated databases themselves).
 */
export async function withExtensionCheck<T>(tx: Tx, role: string, run: () => Promise<T>): Promise<T> {
  if (!(await canRead(tx, role))) return await run();
  const before = await fingerprint(tx, role);
  const result = await run();
  // No xid: the transaction wrote nothing, so it changed no extension and
  // has no deferred trigger events. Most calls are reads.
  const [{ wrote }] = await tx.unsafe("SELECT pg_catalog.pg_current_xact_id_if_assigned() IS NOT NULL AS wrote");
  if (!wrote) return result;
  // Deferred constraint triggers would run at COMMIT, after the check. (One
  // that defers new work again still runs at COMMIT: a known residual.)
  await tx.unsafe("SET CONSTRAINTS ALL IMMEDIATE");
  if ((await fingerprint(tx, role)) !== before) throw new Error(EXTENSION_CHANGE_REFUSAL);
  return result;
}

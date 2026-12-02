// Extension check for customer SQL on the shared cluster (000169). Mirrors
// db.StartExtensionCheck / Finish in the gateway: project code may not
// create, alter or drop the database's extensions, which every project on
// the shared database depends on.
//
// Cost: the fingerprint read before the customer statement travels with the
// transaction's own setup statements (one simple-protocol round trip), and
// the check after it is one more round trip. Both carry only constant SQL.

export const EXTENSION_CHANGE_REFUSAL =
  "extensions are managed by the platform: they belong to the whole database, not to your project, " +
  "so project code can't create, change or remove them. On Pro, contact support and we enable the one you need " +
  "for your project; on Team, install it over your database's direct connection";

// deno-lint-ignore no-explicit-any
type Query = Promise<any[]> & { simple(): Promise<any[]> };
type Tx = { unsafe: (sql: string, params?: unknown[]) => Query };

const FINGERPRINT_SQL = "SELECT public.extension_fingerprint() AS fp";
// SET CONSTRAINTS first: deferred constraint triggers would otherwise run at
// COMMIT, after the check. (One that defers new work again still runs at
// COMMIT: a known residual.) No xid means the transaction wrote nothing, so
// it changed no extension: the fingerprint isn't read then.
const FINISH_SQL = "SET CONSTRAINTS ALL IMMEDIATE; " +
  "SELECT CASE WHEN pg_catalog.pg_current_xact_id_if_assigned() IS NULL THEN NULL " +
  "ELSE public.extension_fingerprint() END AS fp";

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

/** Rows of the last statement of a simple-protocol query (postgres.js nests them when there are several). */
// deno-lint-ignore no-explicit-any
function lastRows(result: any[]): any[] {
  return result.length > 0 && Array.isArray(result[0]) ? result[result.length - 1] : result;
}

/** A started check; null when the role can't read the fingerprint (skipped). */
export type ExtensionCheck = { role: string; before: string } | null;

/**
 * Runs prelude (constant, parameter-free setup SQL the caller sends at this
 * point anyway, statements separated by ";"; may be "") and, when the role
 * can read it, the extension fingerprint, in one round trip. Skipped when
 * the role can't (a brand-new project, a dedicated database: callers also
 * skip dedicated databases themselves).
 */
export async function startExtensionCheck(tx: Tx, role: string, prelude: string): Promise<ExtensionCheck> {
  if (!(await canRead(tx, role))) {
    if (prelude) await tx.unsafe(prelude).simple();
    return null;
  }
  try {
    const rows = lastRows(await tx.unsafe(prelude ? `${prelude}; ${FINGERPRINT_SQL}` : FINGERPRINT_SQL).simple());
    return { role, before: String(rows[0].fp) };
  } catch (err) {
    // Function or grant gone since it was cached: probe again next time.
    access.delete(role);
    throw err;
  }
}

/** Throws EXTENSION_CHANGE_REFUSAL (which rolls the transaction back) when the extensions changed since start. */
export async function finishExtensionCheck(tx: Tx, check: ExtensionCheck): Promise<void> {
  if (!check) return;
  // An error from SET CONSTRAINTS (a deferred trigger) is the customer's and
  // passes through unchanged. Any error also drops the cached "allowed", in
  // case it was the fingerprint call (function or grant gone): the next call
  // just probes again.
  let rows;
  try {
    rows = lastRows(await tx.unsafe(FINISH_SQL).simple());
  } catch (err) {
    access.delete(check.role);
    throw err;
  }
  const after = rows[0]?.fp;
  if (after === null || after === undefined) return;
  if (String(after) !== check.before) throw new Error(EXTENSION_CHANGE_REFUSAL);
}

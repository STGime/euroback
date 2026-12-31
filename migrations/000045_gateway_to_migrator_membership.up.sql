-- 000045_gateway_to_migrator_membership.up.sql
--
-- Grants eurobase_gateway membership to eurobase_migrator so migrator
-- (and eurobase_developer, which is a member of migrator per 000044)
-- inherits gateway's privileges. Without this, tables created by the
-- gateway role (via the SDK DDL endpoint, or via the platform path
-- before the developer-pool deploy) are invisible to the platform path
-- — every SELECT against them fails with "permission denied".
--
-- This GRANT was originally executed manually after the platform-pool
-- deploy uncovered the gap. Adding it here ensures fresh databases
-- (staging, DR rebuilds, ephemeral CI envs) get the same topology
-- without operator intervention.
--
-- Requires the executing role (eurobase_migrator) to be admin on
-- eurobase_gateway. On Scaleway managed Postgres, eurobase_migrator
-- has the "admin" attribute (CREATEROLE-equivalent), which is
-- sufficient. If this migration is ever run by a less-privileged role
-- it will fail with "permission denied to grant role" — that's the
-- signal to escalate via the Scaleway console (run as eurobase_api or
-- _rdb_superadmin).

BEGIN;

-- Idempotent: re-running is safe; PG silently no-ops a redundant GRANT.
--
-- WITH INHERIT TRUE is explicit (#632): the migrator role created by
-- scripts/db/apply-migrations.sh is NOINHERIT (prod's migrator is INHERIT,
-- rolinherit=true), and on PG16 a grant's inherit option defaults to the
-- member's INHERIT attribute — so a plain GRANT gives membership without
-- inherited privileges and the USAGE check below fails on any freshly
-- built database. Prod passed originally because the grant had already
-- been done by hand (see header); editing in place is safe, prod's
-- schema_migrations is far past this version.
-- Skip if already present (e.g. granted during the console bootstrap);
-- otherwise grant — needs ADMIN on eurobase_gateway — or fail with the
-- console command.
DO $$
BEGIN
    IF NOT pg_has_role('eurobase_migrator', 'eurobase_gateway', 'USAGE') THEN
        BEGIN
            GRANT eurobase_gateway TO eurobase_migrator WITH INHERIT TRUE;
        EXCEPTION WHEN insufficient_privilege THEN
            RAISE EXCEPTION 'eurobase_migrator does not inherit eurobase_gateway and the migrating role cannot grant it. Run as the Scaleway admin: GRANT eurobase_gateway TO eurobase_migrator WITH INHERIT TRUE;';
        END;
    END IF;
END$$;

-- Verify the membership took effect — fail fast if it didn't.
DO $$
BEGIN
    IF NOT pg_has_role('eurobase_migrator', 'eurobase_gateway', 'USAGE') THEN
        RAISE EXCEPTION 'GRANT eurobase_gateway TO eurobase_migrator did not take effect (membership graph still missing the gateway leg)';
    END IF;
END$$;

COMMIT;

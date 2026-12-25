-- 000192_reapply_auth_email_live_lookup.up.sql
--
-- Closes #636. Migration 000052 rewrote auth.email() and every tenant's
-- auth_email() to read the user's email live from <schema>.users instead
-- of the app.end_user_email GUC, which the gateway stopped setting (#111).
-- Its DO loop backfilled the tenants that existed then, and later
-- provision_tenant revisions gave new tenants the live body.
--
-- In production, 000052 was forced past schema_migrations when its
-- unqualified `users` body failed CREATE-time validation on a fresh
-- database (#632); the repaired 000052 only helps fresh databases. So in
-- prod auth.email() was still the 000048 GUC version (always NULL) and
-- the tenants created before 000052 never got the backfill (their
-- auth_email() also returned NULL).
--
-- Re-apply 000052's bodies here for existing tenants. Idempotent:
-- tenants that already have the live body are replaced with the same
-- definition, and CREATE OR REPLACE keeps ownership and grants.
--
-- Body validation is skipped for the global function because the
-- unqualified `users` reference only resolves under a tenant search_path
-- at call time (#632); RESET before the per-tenant loop so those bodies
-- are validated against each tenant's users table.
--
-- No explicit BEGIN/COMMIT: golang-migrate wraps the file.

SET check_function_bodies = off;

-- ── 1. Global auth.email() (000048/000052 live-lookup form) ─────────
-- search_path is set per-request to the tenant schema + public, so the
-- unqualified `users` reference resolves to the caller's tenant.
CREATE OR REPLACE FUNCTION auth.email() RETURNS text
    LANGUAGE sql STABLE AS $$
    SELECT email FROM users WHERE id = public.current_end_user_id()
$$;

ALTER FUNCTION auth.email() OWNER TO eurobase_migrator;
GRANT EXECUTE ON FUNCTION auth.email() TO eurobase_gateway, eurobase_function_runner;

RESET check_function_bodies;

-- ── 2. Backfill per-tenant auth_email() on every existing tenant ────
-- Each tenant has its own auth_email(); rewrite it to read the tenant's
-- users table live. Schema-qualified, so search_path cannot redirect it.
DO $$
DECLARE
    rec RECORD;
BEGIN
    FOR rec IN
        SELECT p.schema_name
          FROM public.projects p
          JOIN pg_namespace n ON n.nspname = p.schema_name
         WHERE p.schema_name IS NOT NULL
    LOOP
        EXECUTE format(
            'CREATE OR REPLACE FUNCTION %I.auth_email() RETURNS text
             LANGUAGE sql STABLE AS $_$
               SELECT email FROM %I.users WHERE id = public.current_end_user_id();
             $_$', rec.schema_name, rec.schema_name
        );
    END LOOP;
END$$;

-- public.extension_fingerprint(): one hash of the database's extensions.
--
-- Extensions belong to the whole database, so on the shared cluster a
-- project creating, altering or dropping one affects every project on it.
-- The gateway (data API, RPC), cron and the functions runner read this
-- fingerprint before and after running a project's code in a transaction
-- and refuse (roll back) when it changed — including changes made by
-- triggers, RLS policy functions or functions called later.
--
-- SECURITY DEFINER (owner eurobase_migrator) because the catalog lockdown
-- limits pg_extension to platform roles. It returns only an md5 hash: no
-- names, schemas or versions. EXECUTE only for the roles that run project
-- code: the shared login roles here, each tenant's `_func` / `_ddl` role
-- below; the login keepers (tenantlogin) grant it to new tenants.
--
-- No explicit BEGIN/COMMIT: golang-migrate wraps the file.

CREATE OR REPLACE FUNCTION public.extension_fingerprint()
RETURNS text
LANGUAGE sql
STABLE
SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $f$
    -- Same inputs as the owner-rights guard's fingerprint (000168), plus
    -- the owner: create / drop, version, schema, members, comment.
    SELECT md5(coalesce(string_agg(e.oid::text || ':' || e.extname || ':' || e.extversion
                                   || ':' || e.extnamespace::text || ':' || e.extowner::text
                                   || ':' || (SELECT count(*) FROM pg_depend d
                                               WHERE d.refclassid = 'pg_extension'::regclass
                                                 AND d.refobjid = e.oid AND d.deptype = 'e')::text
                                   || ':' || coalesce((SELECT ds.description FROM pg_description ds
                                                        WHERE ds.objoid = e.oid AND ds.classoid = 'pg_extension'::regclass
                                                          AND ds.objsubid = 0), ''),
                                   ',' ORDER BY e.oid), ''))
      FROM pg_extension e
$f$;

ALTER FUNCTION public.extension_fingerprint() OWNER TO eurobase_migrator;
REVOKE ALL ON FUNCTION public.extension_fingerprint() FROM PUBLIC;
GRANT EXECUTE ON FUNCTION public.extension_fingerprint() TO eurobase_gateway, eurobase_developer;

DO $backfill$
DECLARE v_role TEXT;
BEGIN
    FOR v_role IN
        SELECT r.rolname
          FROM public.projects p
          JOIN pg_roles r ON r.rolname IN (p.schema_name || '_func', p.schema_name || '_ddl')
         WHERE p.schema_name IS NOT NULL
    LOOP
        EXECUTE format('GRANT EXECUTE ON FUNCTION public.extension_fingerprint() TO %I', v_role);
    END LOOP;
END$backfill$;

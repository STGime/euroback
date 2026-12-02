-- Owner-rights guard: extension changes (shared cluster).
--
-- Extensions belong to the whole database, so on the shared cluster a
-- project creating, changing or removing one affects every project on it.
-- public.owner_rights_objects (000158) gains one row of kind 'extensions':
-- a fingerprint of every extension in the database (incl. version,
-- schema, members and comment). The guard reads it
-- before and after the developer's SQL, in the same transaction, and
-- refuses (rolls back) the request when it changed — DO blocks and dynamic
-- SQL included. Same signature: existing EXECUTE grants (per-tenant _ddl
-- roles, eurobase_developer) are kept by CREATE OR REPLACE.
--
-- No explicit BEGIN/COMMIT: golang-migrate wraps the file.

CREATE OR REPLACE FUNCTION public.owner_rights_objects(p_schema text)
RETURNS TABLE (kind text, key text, name text, options text[])
LANGUAGE plpgsql
STABLE
SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $f$
#variable_conflict use_column
BEGIN
    IF NOT (session_user::text = p_schema || '_ddl'
            OR pg_has_role(session_user, 'eurobase_migrator', 'MEMBER')
            OR EXISTS (SELECT 1 FROM pg_roles r WHERE r.rolname = session_user AND r.rolsuper)) THEN
        RAISE EXCEPTION 'owner_rights_objects: not allowed for this schema'
            USING ERRCODE = '42501';
    END IF;
    RETURN QUERY
        WITH ns AS (SELECT n.oid FROM pg_namespace n WHERE n.nspname = p_schema)
        SELECT CASE c.relkind WHEN 'm' THEN 'materialized' ELSE 'view' END,
               c.oid::text || ':' || md5(coalesce((
                   SELECT r.ev_action::text FROM pg_rewrite r
                    WHERE r.ev_class = c.oid AND r.rulename = '_RETURN'), '')),
               c.relname::text, coalesce(c.reloptions, '{}'::text[])
          FROM pg_class c
         WHERE c.relnamespace = (SELECT oid FROM ns) AND c.relkind IN ('v', 'm')
        UNION ALL
        SELECT 'definer', p.oid::text || ':' || md5(pg_get_functiondef(p.oid)),
               p.proname::text, '{}'::text[]
          FROM pg_proc p
         WHERE p.pronamespace = (SELECT oid FROM ns) AND p.prosecdef AND p.prokind IN ('f', 'p')
        UNION ALL
        SELECT 'rule', r.oid::text || ':' || md5(r.ev_action::text || coalesce(r.ev_qual::text, '')
                   || r.ev_type::text || r.is_instead::text),
               (r.rulename || ' on ' || c.relname)::text, '{}'::text[]
          FROM pg_rewrite r
          JOIN pg_class c ON c.oid = r.ev_class
         WHERE c.relnamespace = (SELECT oid FROM ns) AND r.rulename <> '_RETURN'
           AND r.ev_enabled <> 'D'
        UNION ALL
        -- One fingerprint of every extension in the database (not only
        -- this schema: extensions are database-wide). The guard refuses a
        -- request that changes it. A hash, so no names are revealed.
        -- Covers create / drop (oid), ALTER … UPDATE (version), SET SCHEMA
        -- (namespace), ALTER … ADD / DROP member (member count) and
        -- COMMENT ON EXTENSION (comment).
        SELECT 'extensions',
               md5(coalesce(string_agg(e.oid::text || ':' || e.extname || ':' || e.extversion
                                       || ':' || e.extnamespace::text
                                       || ':' || (SELECT count(*) FROM pg_depend d
                                                   WHERE d.refclassid = 'pg_extension'::regclass
                                                     AND d.refobjid = e.oid AND d.deptype = 'e')::text
                                       || ':' || coalesce((SELECT ds.description FROM pg_description ds
                                                            WHERE ds.objoid = e.oid AND ds.classoid = 'pg_extension'::regclass
                                                              AND ds.objsubid = 0), ''),
                                       ',' ORDER BY e.oid), '')),
               ''::text, '{}'::text[]
          FROM pg_extension e;
END;
$f$;

ALTER FUNCTION public.owner_rights_objects(text) OWNER TO eurobase_migrator;
REVOKE ALL ON FUNCTION public.owner_rights_objects(text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION public.owner_rights_objects(text) TO eurobase_developer;

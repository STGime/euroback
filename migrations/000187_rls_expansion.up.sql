-- Row-level-security expansion guard (shared cluster) and blocked policies.
--
-- Reading a table with row-level security adds its policies to the query;
-- a policy that reads another protected table adds that table's policies
-- too, recursively. Rewriting and planning that expansion isn't bounded by
-- work_mem and doesn't check statement_timeout often enough, so one deep
-- chain can take most of the instance's memory and stall every project.
--
-- 1. public.owner_rights_objects (000158 / 000168) also returns the
--    policy graph of the caller's own schema (kinds rls_table, rls_policy,
--    rls_view). The guard reads it before and after a developer's SQL and
--    refuses changes that make a table's expansion too deep. Same
--    signature: existing EXECUTE grants are kept by CREATE OR REPLACE, and
--    code that doesn't know the new kinds ignores them.
-- 2. public.rls_policy_blocked(): a policy expression the platform puts on
--    a table whose existing policies expand too far, in place of those
--    policies (saved in public.blocked_rls_policies). It raises an error,
--    so app reads and writes fail at once instead of expanding. It isn't
--    SECURITY DEFINER and only raises, so EXECUTE goes to PUBLIC: policies
--    are evaluated as the querying role, which is any project's runtime
--    login.
-- 3. public.blocked_rls_policies: the saved policies, so they can be put
--    back. Platform table; no access for runtime roles.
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
        -- Row-level-security expansion (000187): the guard estimates how
        -- far reading each table expands through policies that read other
        -- protected tables. Tables with their RLS flag, each policy with
        -- its table, command and the tables its expressions read, and the
        -- tables each view reads. A table reference is matched by its
        -- range-table entry (":rtekind 0 :relid N"), so the permission
        -- entry that repeats it isn't counted twice.
        SELECT 'rls_table', c.oid::text, c.relname::text,
               ARRAY[c.relrowsecurity::text]
          FROM pg_class c
         WHERE c.relnamespace = (SELECT oid FROM ns) AND c.relkind IN ('r', 'p')
        UNION ALL
        SELECT 'rls_policy', p.oid::text, c.relname::text,
               ARRAY[c.oid::text, p.polcmd::text,
                     coalesce((SELECT string_agg(m[1], ',') FROM regexp_matches(coalesce(p.polqual::text, ''),
                               ':rtekind 0 :relid (\d+)', 'g') AS m), ''),
                     coalesce((SELECT string_agg(m[1], ',') FROM regexp_matches(coalesce(p.polwithcheck::text, ''),
                               ':rtekind 0 :relid (\d+)', 'g') AS m), '')]
          FROM pg_policy p
          JOIN pg_class c ON c.oid = p.polrelid
         WHERE c.relnamespace = (SELECT oid FROM ns)
        UNION ALL
        SELECT 'rls_view', c.oid::text, c.relname::text,
               ARRAY[coalesce((SELECT string_agg(m[1], ',')
                                 FROM pg_rewrite r,
                                      regexp_matches(r.ev_action::text, ':rtekind 0 :relid (\d+)', 'g') AS m
                                WHERE r.ev_class = c.oid AND r.rulename = '_RETURN'), '')]
          FROM pg_class c
         WHERE c.relnamespace = (SELECT oid FROM ns) AND c.relkind IN ('v', 'm')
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

CREATE OR REPLACE FUNCTION public.rls_policy_blocked()
RETURNS boolean
LANGUAGE plpgsql
STABLE
SET search_path = pg_catalog, pg_temp
AS $f$
BEGIN
    RAISE EXCEPTION 'row-level security on this table is paused: its policies read other protected tables so deeply that a single query could exhaust the shared database'
        USING ERRCODE = '54001',
              HINT = 'The project owner can still read and change it in the console. See Docs > Row-level security > Nested policies, then ask support to restore the policies.';
END;
$f$;

ALTER FUNCTION public.rls_policy_blocked() OWNER TO eurobase_migrator;
GRANT EXECUTE ON FUNCTION public.rls_policy_blocked() TO PUBLIC;

CREATE TABLE IF NOT EXISTS public.blocked_rls_policies (
    id           bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    project_id   uuid NOT NULL,
    schema_name  text NOT NULL,
    table_name   text NOT NULL,
    policy_name  text NOT NULL,
    command      text NOT NULL,
    permissive   boolean NOT NULL,
    roles        text[] NOT NULL,
    using_expr   text,
    check_expr   text,
    estimate     bigint NOT NULL,
    blocked_at   timestamptz NOT NULL DEFAULT now(),
    restored_at  timestamptz
);
CREATE INDEX IF NOT EXISTS idx_blocked_rls_policies_project ON public.blocked_rls_policies (project_id, blocked_at DESC);
ALTER TABLE public.blocked_rls_policies OWNER TO eurobase_migrator;
REVOKE ALL ON public.blocked_rls_policies FROM PUBLIC;
REVOKE ALL ON public.blocked_rls_policies FROM eurobase_gateway;

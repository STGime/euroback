-- Upgrades onto a database of its own (#685): the new instance is created
-- while the project keeps running on the shared cluster (its row stays in
-- state 'standby', which no route reads). Functions and cron only pause for
-- the freeze, the copy and the cutover ('copying', 'cutting_over'), not for
-- the 5-10 minutes the instance takes to create ('requested',
-- 'provisioning').
--
-- Also: project_upgrades.copy_result keeps what the copy copied (rows and
-- checksum per table), so the worker can check right before cutover that
-- nothing wrote to the shared copy since, also after a retry.
--
-- No explicit BEGIN/COMMIT: golang-migrate wraps the file.

ALTER TABLE public.project_upgrades ADD COLUMN IF NOT EXISTS copy_result jsonb;

CREATE OR REPLACE FUNCTION public.runner_get_tenant_db(p_project_id uuid)
RETURNS TABLE(id uuid, host text, port integer, database_name text, state text)
LANGUAGE plpgsql
STABLE
SECURITY DEFINER
SET search_path = public, pg_temp
AS $$
BEGIN
    IF EXISTS (SELECT 1 FROM public.project_upgrades u
                WHERE u.project_id = p_project_id
                  AND u.state IN ('copying', 'cutting_over')) THEN
        RETURN QUERY SELECT NULL::uuid, NULL::text, NULL::integer, NULL::text, 'upgrading'::text;
        RETURN;
    END IF;
    IF EXISTS (SELECT 1 FROM public.restore_operations r
                WHERE r.project_id = p_project_id
                  AND r.state = 'cutover') THEN
        RETURN QUERY SELECT NULL::uuid, NULL::text, NULL::integer, NULL::text, 'restoring'::text;
        RETURN;
    END IF;
    IF EXISTS (SELECT 1 FROM public.projects p
                 JOIN public.project_databases pd ON pd.project_id = p.id
                WHERE p.id = p_project_id AND p.maintenance_mode
                  AND pd.state IN ('provisioning', 'active', 'restoring')
                  AND pd.deleted_at IS NULL) THEN
        RETURN QUERY SELECT NULL::uuid, NULL::text, NULL::integer, NULL::text, 'maintenance'::text;
        RETURN;
    END IF;
    RETURN QUERY
    SELECT pd.id, pd.host, pd.port, pd.database_name, pd.state
      FROM public.project_databases pd
     WHERE pd.project_id = p_project_id
       AND pd.state IN ('provisioning', 'active', 'restoring')
       AND pd.deleted_at IS NULL
     ORDER BY (pd.state = 'active') DESC, pd.created_at DESC
     LIMIT 1;
END
$$;

ALTER FUNCTION public.runner_get_tenant_db(uuid) OWNER TO eurobase_migrator;
REVOKE ALL ON FUNCTION public.runner_get_tenant_db(uuid) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION public.runner_get_tenant_db(uuid) TO eurobase_function_runner;

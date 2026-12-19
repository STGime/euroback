-- Upgrades onto a database of its own (#685), the rollback window:
--   * an admin can roll a live upgrade back (state 'rolling_back', then
--     'rolled_back'): the project returns to the shared copy kept from the
--     freeze; writes made after the move are lost (owner's consent).
--   * a confirmed upgrade's shared copy is dropped (purged_at).
-- 'rolled_back' is terminal like 'confirmed' / 'failed', so the project
-- can be upgraded again. Functions and cron pause during 'rolling_back'
-- as during the copy (runner_get_tenant_db answers 'upgrading').
--
-- No explicit BEGIN/COMMIT: golang-migrate wraps the file.

ALTER TABLE public.project_upgrades ADD COLUMN IF NOT EXISTS rolled_back_at timestamptz;
ALTER TABLE public.project_upgrades ADD COLUMN IF NOT EXISTS purged_at timestamptz;

DROP INDEX IF EXISTS public.ux_project_upgrades_active;
CREATE UNIQUE INDEX ux_project_upgrades_active
    ON public.project_upgrades (project_id)
    WHERE state NOT IN ('confirmed', 'failed', 'rolled_back');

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
                  AND u.state IN ('copying', 'cutting_over', 'rolling_back')) THEN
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

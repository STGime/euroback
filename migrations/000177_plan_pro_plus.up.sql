-- 000177_plan_pro_plus.up.sql
--
-- Pro+ (pro_plus, #1057): a project with a small database of its own
-- (dbprovider.SizeDev), priced from plan_limits.price_cents (€49/mo).
-- Nothing can create one yet: POST /v1/tenants answers 402 for it and the
-- new-project checkout doesn't accept it until a later change.
--
-- The row starts as a copy of Pro's row (every column that exists now),
-- so it matches Pro unless set below. Limits that differ
-- from Pro: database 25 GB, storage 200 GB, bandwidth 500 GB, 250k MAU,
-- 25k realtime connections; the database features (dedicated_db, daily
-- backups kept 7 days, one included restore per month).
--
-- pending_projects.plan admits pro_plus so the checkout can hold one.

BEGIN;

DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM public.plan_limits WHERE plan = 'pro') THEN
        RAISE EXCEPTION '000177: plan_limits has no pro row to copy';
    END IF;
END $$;

-- Copy Pro's row under the new name (no temp table: one statement).
INSERT INTO public.plan_limits
SELECT (jsonb_populate_record(NULL::public.plan_limits,
                              to_jsonb(p) || '{"plan": "pro_plus"}'::jsonb)).*
  FROM public.plan_limits p
 WHERE p.plan = 'pro'
    ON CONFLICT (plan) DO NOTHING;

UPDATE public.plan_limits
   SET price_cents                 = 4900,
       db_size_mb                  = 25600,
       storage_mb                  = 204800,
       bandwidth_mb                = 512000,
       mau_limit                   = 250000,
       ws_connections              = 25000,
       dedicated_db                = true,
       backup_retention_days       = 7,
       included_restores_per_month = 1,
       project_limit               = 0,
       webhook_limit               = 0
 WHERE plan = 'pro_plus';

ALTER TABLE public.pending_projects
    DROP CONSTRAINT pending_projects_plan_check,
    ADD CONSTRAINT pending_projects_plan_check CHECK (plan IN ('pro', 'pro_plus', 'team'));

COMMIT;

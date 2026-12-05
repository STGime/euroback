-- 000177_plan_pro_plus.down.sql
--
-- Refuses while any project, subscription or pending checkout is on
-- pro_plus: dropping the row would leave them without limits.

BEGIN;

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM public.projects WHERE plan = 'pro_plus')
       OR EXISTS (SELECT 1 FROM public.subscriptions WHERE plan = 'pro_plus')
       OR EXISTS (SELECT 1 FROM public.pending_projects WHERE plan = 'pro_plus') THEN
        RAISE EXCEPTION '000177 down: pro_plus is in use';
    END IF;
END $$;

ALTER TABLE public.pending_projects
    DROP CONSTRAINT pending_projects_plan_check,
    ADD CONSTRAINT pending_projects_plan_check CHECK (plan IN ('pro', 'team'));

DELETE FROM public.plan_limits WHERE plan = 'pro_plus';

COMMIT;

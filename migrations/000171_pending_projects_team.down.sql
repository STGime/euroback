-- Back to Pro only. A pending Team checkout still open at rollback time
-- is removed (its payment, if it completes, is refunded by the webhook as
-- an expired pending project).
DELETE FROM public.pending_projects WHERE plan <> 'pro';

ALTER TABLE public.pending_projects
    DROP CONSTRAINT pending_projects_plan_check,
    ADD CONSTRAINT pending_projects_plan_check CHECK (plan = 'pro');

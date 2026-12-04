-- A Team beta project pays for itself through the normal checkout: its
-- free beta record (status 'beta_grant') must not block the checkout's
-- 'incomplete' subscription. The live-subscription index no longer
-- counts beta_grant; a separate index keeps one beta record per project.
-- The confirmed payment closes the beta record (billing webhook).
DROP INDEX IF EXISTS public.idx_subscriptions_project_live;
CREATE UNIQUE INDEX idx_subscriptions_project_live
    ON public.subscriptions (project_id)
    WHERE status IN ('incomplete', 'active', 'past_due');
CREATE UNIQUE INDEX IF NOT EXISTS idx_subscriptions_project_beta_grant
    ON public.subscriptions (project_id)
    WHERE status = 'beta_grant';

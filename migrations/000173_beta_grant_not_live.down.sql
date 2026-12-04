-- Back to one live row per project counting beta_grant: a beta record
-- next to a checkout or paid subscription is closed first.
UPDATE public.subscriptions b
   SET status = 'canceled', canceled_at = COALESCE(b.canceled_at, now())
 WHERE b.status = 'beta_grant'
   AND EXISTS (SELECT 1 FROM public.subscriptions s
                WHERE s.project_id = b.project_id
                  AND s.status IN ('incomplete', 'active', 'past_due'));
DROP INDEX IF EXISTS public.idx_subscriptions_project_beta_grant;
DROP INDEX IF EXISTS public.idx_subscriptions_project_live;
CREATE UNIQUE INDEX idx_subscriptions_project_live
    ON public.subscriptions (project_id)
    WHERE status IN ('incomplete', 'active', 'past_due', 'beta_grant');

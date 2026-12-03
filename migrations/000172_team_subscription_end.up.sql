-- When a paid Team / Legal Team subscription ends (cancelled, or a renewal
-- that kept failing), the project is suspended, its database is kept for
-- 30 days so the owner can copy their data, then the project is deleted.
--
-- billing_suspended_at   set when billing moved the project from active to
--                        suspended; subscribing again reactivates only
--                        then (a suspension made for another reason stays)
-- subscription_ended_at  when the subscription ended
-- data_delete_after      when the project is deleted unless it is paid for
--                        again
-- deletion_reminded_at   when the owner was told the deletion is near
ALTER TABLE public.projects
    ADD COLUMN IF NOT EXISTS billing_suspended_at  TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS subscription_ended_at TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS data_delete_after     TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS deletion_reminded_at  TIMESTAMPTZ;

CREATE INDEX IF NOT EXISTS ix_projects_data_delete_after
    ON public.projects (data_delete_after) WHERE data_delete_after IS NOT NULL;

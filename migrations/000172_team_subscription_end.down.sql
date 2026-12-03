DROP INDEX IF EXISTS public.ix_projects_data_delete_after;
ALTER TABLE public.projects
    DROP COLUMN IF EXISTS deletion_reminded_at,
    DROP COLUMN IF EXISTS data_delete_after,
    DROP COLUMN IF EXISTS subscription_ended_at,
    DROP COLUMN IF EXISTS billing_suspended_at;

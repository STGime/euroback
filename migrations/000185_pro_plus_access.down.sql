BEGIN;
DROP INDEX IF EXISTS public.ix_platform_users_pro_plus_access;
ALTER TABLE public.platform_users
    DROP COLUMN IF EXISTS pro_plus_access_granted_by,
    DROP COLUMN IF EXISTS pro_plus_access_granted_at,
    DROP COLUMN IF EXISTS pro_plus_access;
COMMIT;

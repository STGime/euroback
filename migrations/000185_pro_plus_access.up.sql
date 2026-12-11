-- Pro+ allowlist. With PRO_PLUS_CHECKOUT_ENABLED=allowlist only accounts
-- with pro_plus_access can see and buy Pro+ projects; =true opens Pro+ to
-- every account and this flag no longer matters. Same three-column shape
-- as team_beta_access (000084) and legal_team_beta_access (000087).
BEGIN;

ALTER TABLE public.platform_users
    ADD COLUMN pro_plus_access            BOOLEAN     NOT NULL DEFAULT false,
    ADD COLUMN pro_plus_access_granted_at TIMESTAMPTZ,
    ADD COLUMN pro_plus_access_granted_by UUID        REFERENCES public.platform_users(id) ON DELETE SET NULL;

CREATE INDEX ix_platform_users_pro_plus_access
    ON public.platform_users(pro_plus_access_granted_at DESC)
    WHERE pro_plus_access = true;

COMMIT;

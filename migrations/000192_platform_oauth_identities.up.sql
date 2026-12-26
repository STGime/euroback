-- 000192_platform_oauth_identities.up.sql
-- Platform (developer-account) OAuth sign-in: GitHub (#1135) + Google (#1136).
--
-- One row per provider identity linked to a public.platform_users account —
-- the console mirror of the per-tenant <schema>.user_identities table. The
-- platform auth path runs on the gateway pool (same as platform_users /
-- SignIn), so eurobase_gateway keeps DML here (it also gets it via the
-- ALTER DEFAULT PRIVILEGES grant, migration 000037); eurobase_developer is
-- granted explicitly for console/admin paths. No secrets live here (just the
-- provider + provider_user_id + email), unlike the passkey tables that are
-- revoked from the gateway.

CREATE TABLE IF NOT EXISTS public.platform_user_identities (
    id               UUID        PRIMARY KEY DEFAULT uuid_generate_v4(),
    platform_user_id UUID        NOT NULL REFERENCES public.platform_users(id) ON DELETE CASCADE,
    provider         TEXT        NOT NULL,
    provider_user_id TEXT        NOT NULL,
    email            TEXT,
    identity_data    JSONB       NOT NULL DEFAULT '{}'::jsonb,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    last_sign_in_at  TIMESTAMPTZ,
    -- A provider identity maps to exactly one platform account.
    CONSTRAINT uq_platform_user_identities_provider UNIQUE (provider, provider_user_id)
);

CREATE INDEX IF NOT EXISTS ix_platform_user_identities_user
    ON public.platform_user_identities (platform_user_id);

GRANT SELECT, INSERT, UPDATE, DELETE ON public.platform_user_identities TO eurobase_gateway;
GRANT SELECT, INSERT, UPDATE, DELETE ON public.platform_user_identities TO eurobase_developer;

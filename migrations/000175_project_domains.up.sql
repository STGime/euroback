-- 000175_project_domains.up.sql
--
-- Custom domains per project (#15). A project can attach its own
-- hostname (e.g. api.customer.com) in addition to <slug>.eurobase.app.
-- This migration adds the control-plane table only; routing a custom
-- host to its project and per-domain TLS land in follow-up PRs.
--
-- Gated by plan_limits.custom_domain (already true for Pro + Team); the
-- HTTP API (/platform/projects/{id}/domains) enforces it.
--
-- Verification is ownership-proof via a TXT record
-- (_eurobase-challenge.<hostname> = verification_token); a hostname only
-- routes once status = 'verified'. hostname is globally unique so one
-- hostname maps to exactly one project.
--
-- Migrator-owned table in public: migration 000037's ALTER DEFAULT
-- PRIVILEGES auto-grants eurobase_gateway full DML (same as
-- platform_allowlist), which the gateway needs to resolve a custom host
-- to its project at request time. Hostnames are not sensitive, so no
-- REVOKE. No explicit BEGIN/COMMIT: golang-migrate wraps the file.

CREATE TABLE IF NOT EXISTS public.project_domains (
    id                 UUID PRIMARY KEY DEFAULT uuid_generate_v4(),
    project_id         UUID NOT NULL REFERENCES public.projects(id) ON DELETE CASCADE,
    hostname           TEXT NOT NULL,
    status             TEXT NOT NULL DEFAULT 'pending'
                           CHECK (status IN ('pending', 'verified', 'failed')),
    verification_token TEXT NOT NULL,
    verified_at        TIMESTAMPTZ,
    created_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
    -- One hostname belongs to one project. Stored lowercased by the app.
    CONSTRAINT project_domains_hostname_key UNIQUE (hostname)
);

CREATE INDEX IF NOT EXISTS ix_project_domains_project_id
    ON public.project_domains (project_id);

-- Fast lookup of a verified host for routing (follow-up PR).
CREATE INDEX IF NOT EXISTS ix_project_domains_verified
    ON public.project_domains (hostname) WHERE status = 'verified';

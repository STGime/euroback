-- 000180_welcome_email.up.sql
--
-- The welcome email to a project's app users (auth_config
-- send_welcome_email, off by default) goes out once per user. This table
-- records who got it (or is getting it): the gateway inserts a row before
-- sending, and a second insert for the same user does nothing, so a
-- second confirmation, a parallel request or an admin un-confirming and
-- the user confirming again don't send it twice. Shared cluster for every
-- tier, like project_email_log. Rows go with their project.
--
-- Also lets project_email_log record the welcome email.
-- No explicit BEGIN/COMMIT: golang-migrate wraps the file.

SET LOCAL lock_timeout = '5s';

CREATE TABLE IF NOT EXISTS public.project_welcome_emails (
    project_id  UUID NOT NULL REFERENCES public.projects(id) ON DELETE CASCADE,
    user_id     UUID NOT NULL,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (project_id, user_id)
);

-- Default privileges (000037) give the gateway full DML; it only inserts
-- (INSERT … ON CONFLICT DO NOTHING needs nothing else).
REVOKE ALL ON public.project_welcome_emails FROM eurobase_gateway;
GRANT INSERT ON public.project_welcome_emails TO eurobase_gateway;
GRANT SELECT, DELETE ON public.project_welcome_emails TO eurobase_developer;

ALTER TABLE public.project_email_log DROP CONSTRAINT IF EXISTS project_email_log_flow_check;
ALTER TABLE public.project_email_log ADD CONSTRAINT project_email_log_flow_check
    CHECK (flow IN ('verification', 'password_reset', 'magic_link', 'password_changed', 'welcome'));

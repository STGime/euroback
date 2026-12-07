-- 000180_welcome_email.down.sql
DELETE FROM public.project_email_log WHERE flow = 'welcome';
ALTER TABLE public.project_email_log DROP CONSTRAINT IF EXISTS project_email_log_flow_check;
ALTER TABLE public.project_email_log ADD CONSTRAINT project_email_log_flow_check
    CHECK (flow IN ('verification', 'password_reset', 'magic_link', 'password_changed'));
DROP TABLE IF EXISTS public.project_welcome_emails;

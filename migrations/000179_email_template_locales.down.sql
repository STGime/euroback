-- Back to one template per project and type: the per-language versions
-- are deleted (the all-languages template, locale '', is kept).

SET LOCAL lock_timeout = '5s';

DELETE FROM public.email_templates WHERE locale <> '';
ALTER TABLE public.email_templates
    DROP CONSTRAINT IF EXISTS email_templates_project_type_locale_key;
ALTER TABLE public.email_templates
    ADD CONSTRAINT email_templates_project_id_template_type_key
        UNIQUE (project_id, template_type);
ALTER TABLE public.email_templates DROP CONSTRAINT IF EXISTS email_templates_locale_check;
ALTER TABLE public.email_templates DROP COLUMN IF EXISTS locale;

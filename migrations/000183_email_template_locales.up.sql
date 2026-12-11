-- Custom auth email templates per language. A template saved before this
-- migration (and any saved without a language) has locale '' and is used
-- for every language that has no version of its own, as before; a
-- template with a locale ('de', 'fr', …, the languages of
-- internal/locale) is used for app users who get emails in that language.
-- Order when sending: the user's language, then '', then the built-in
-- translation.
--
-- No explicit BEGIN/COMMIT: golang-migrate wraps the file.

SET LOCAL lock_timeout = '5s';

ALTER TABLE public.email_templates
    ADD COLUMN locale TEXT NOT NULL DEFAULT '';
ALTER TABLE public.email_templates
    ADD CONSTRAINT email_templates_locale_check
        CHECK (locale = '' OR locale ~ '^[a-z]{2,3}$');

-- One template per project, type and language (was: per project and type).
DO $u$
DECLARE
    v_con text;
BEGIN
    SELECT c.conname INTO v_con
      FROM pg_constraint c
     WHERE c.conrelid = 'public.email_templates'::regclass
       AND c.contype = 'u'
       AND (SELECT array_agg(a.attname::text ORDER BY a.attname)
              FROM pg_attribute a
             WHERE a.attrelid = c.conrelid AND a.attnum = ANY (c.conkey))
           = ARRAY['project_id', 'template_type'];
    IF v_con IS NULL THEN
        RAISE EXCEPTION 'email_templates: unique (project_id, template_type) not found';
    END IF;
    EXECUTE format('ALTER TABLE public.email_templates DROP CONSTRAINT %I', v_con);
END$u$;

ALTER TABLE public.email_templates
    ADD CONSTRAINT email_templates_project_type_locale_key
        UNIQUE (project_id, template_type, locale);

-- No explicit BEGIN/COMMIT: golang-migrate wraps the file.
DROP TABLE IF EXISTS public.invoice_lines;
ALTER TABLE public.project_upgrades DROP COLUMN IF EXISTS checkout_id;
DROP TABLE IF EXISTS public.upgrade_checkouts;
DROP FUNCTION IF EXISTS public.upgrade_checkouts_touch_updated_at();

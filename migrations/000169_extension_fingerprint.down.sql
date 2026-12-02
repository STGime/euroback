-- Reverts 000169. Code that reads the fingerprint skips the check when the
-- function is missing.
DROP FUNCTION IF EXISTS public.extension_fingerprint();

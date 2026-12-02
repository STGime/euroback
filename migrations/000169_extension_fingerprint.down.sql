-- Reverts 000169. Code that reads the fingerprint skips the check when the
-- function is missing (a role cached as allowed fails one request, then
-- probes again).
DROP FUNCTION IF EXISTS public.extension_fingerprint();

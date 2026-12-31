-- 000192_reapply_auth_email_live_lookup.down.sql
--
-- Intentionally a no-op: re-applying the live lookup repairs functions
-- that returned NULL because the gateway no longer sets the
-- app.end_user_email GUC (#111). Reverting to the GUC body would only
-- reintroduce the bug; rolling back below 000052 runs 000052's down
-- migration if that old behaviour is really needed.

SELECT 1;

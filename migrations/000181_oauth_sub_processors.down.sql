BEGIN;
-- service_dependencies rows go with them (ON DELETE CASCADE).
DELETE FROM sub_processors WHERE service IN ('oauth_apple', 'oauth_microsoft', 'oauth_linkedin');
COMMIT;

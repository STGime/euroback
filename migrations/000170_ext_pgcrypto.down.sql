-- Drops the wrappers one by one with RESTRICT, so the rollback refuses
-- while project objects (policies, column defaults, views, SQL-standard
-- function bodies) still depend on one, then the empty schema.
DO $down$
DECLARE v_fn regprocedure;
BEGIN
    IF to_regnamespace('ext_pgcrypto') IS NULL THEN
        RETURN;
    END IF;
    FOR v_fn IN SELECT p.oid::regprocedure FROM pg_proc p
                 WHERE p.pronamespace = 'ext_pgcrypto'::regnamespace
    LOOP
        EXECUTE format('DROP FUNCTION %s RESTRICT', v_fn);
    END LOOP;
END$down$;
DROP SCHEMA IF EXISTS ext_pgcrypto RESTRICT;

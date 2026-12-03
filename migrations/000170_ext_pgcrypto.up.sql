-- ext_pgcrypto: pgcrypto's functions for every project on the shared cluster.
--
-- The pgcrypto extension is installed once for the whole database, in
-- public, and its functions aren't executable by project roles. Project
-- SQL on SDK SQL, edge functions and cron doesn't have public on its
-- search path either. This schema holds one thin wrapper per pgcrypto
-- function (same name, arguments and result), and every tenant search path
-- has ext_pgcrypto right after the project's own schema (query.TenantSearchPath,
-- the functions runner, cron), so unqualified digest(), hmac(), crypt(),
-- gen_salt(), gen_random_bytes(), pgp_sym_encrypt() … work on every path,
-- and ext_pgcrypto.digest(...) works qualified.
--
-- Each wrapper is SECURITY DEFINER, owned by eurobase_migrator (which may
-- execute the extension's functions), with a pinned search_path, and only
-- passes its arguments to the schema-qualified pgcrypto function: no table
-- access, nothing else runs with the owner's rights. pgcrypto is available
-- to every project by decision, so EXECUTE goes to PUBLIC (a documented
-- exception to the per-role rule for definer functions in public); the
-- schema gives USAGE only, no CREATE. gen_random_uuid() is left out: it is
-- built into PostgreSQL. Long-running calls (a high bcrypt cost) are
-- cancelled by the statement and request time limits like any other query.
--
-- No explicit BEGIN/COMMIT: golang-migrate wraps the file.

DO $check$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_extension WHERE extname = 'pgcrypto'
                    AND extnamespace = 'public'::regnamespace) THEN
        RAISE EXCEPTION 'pgcrypto is not installed in schema public';
    END IF;
END$check$;

-- Plain CREATE (no IF NOT EXISTS): never adopt a schema someone else made.
CREATE SCHEMA ext_pgcrypto;
ALTER SCHEMA ext_pgcrypto OWNER TO eurobase_migrator;
REVOKE ALL ON SCHEMA ext_pgcrypto FROM PUBLIC;
GRANT USAGE ON SCHEMA ext_pgcrypto TO PUBLIC;

CREATE OR REPLACE FUNCTION ext_pgcrypto.digest(text, text) RETURNS bytea
    LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE SECURITY DEFINER SET search_path = pg_catalog, pg_temp
    AS $f$ SELECT public.digest($1, $2) $f$;
CREATE OR REPLACE FUNCTION ext_pgcrypto.digest(bytea, text) RETURNS bytea
    LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE SECURITY DEFINER SET search_path = pg_catalog, pg_temp
    AS $f$ SELECT public.digest($1, $2) $f$;
CREATE OR REPLACE FUNCTION ext_pgcrypto.hmac(text, text, text) RETURNS bytea
    LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE SECURITY DEFINER SET search_path = pg_catalog, pg_temp
    AS $f$ SELECT public.hmac($1, $2, $3) $f$;
CREATE OR REPLACE FUNCTION ext_pgcrypto.hmac(bytea, bytea, text) RETURNS bytea
    LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE SECURITY DEFINER SET search_path = pg_catalog, pg_temp
    AS $f$ SELECT public.hmac($1, $2, $3) $f$;
CREATE OR REPLACE FUNCTION ext_pgcrypto.crypt(text, text) RETURNS text
    LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE SECURITY DEFINER SET search_path = pg_catalog, pg_temp
    AS $f$ SELECT public.crypt($1, $2) $f$;
CREATE OR REPLACE FUNCTION ext_pgcrypto.gen_salt(text) RETURNS text
    LANGUAGE sql VOLATILE STRICT PARALLEL SAFE SECURITY DEFINER SET search_path = pg_catalog, pg_temp
    AS $f$ SELECT public.gen_salt($1) $f$;
CREATE OR REPLACE FUNCTION ext_pgcrypto.gen_salt(text, integer) RETURNS text
    LANGUAGE sql VOLATILE STRICT PARALLEL SAFE SECURITY DEFINER SET search_path = pg_catalog, pg_temp
    AS $f$ SELECT public.gen_salt($1, $2) $f$;
CREATE OR REPLACE FUNCTION ext_pgcrypto.encrypt(bytea, bytea, text) RETURNS bytea
    LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE SECURITY DEFINER SET search_path = pg_catalog, pg_temp
    AS $f$ SELECT public.encrypt($1, $2, $3) $f$;
CREATE OR REPLACE FUNCTION ext_pgcrypto.decrypt(bytea, bytea, text) RETURNS bytea
    LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE SECURITY DEFINER SET search_path = pg_catalog, pg_temp
    AS $f$ SELECT public.decrypt($1, $2, $3) $f$;
CREATE OR REPLACE FUNCTION ext_pgcrypto.encrypt_iv(bytea, bytea, bytea, text) RETURNS bytea
    LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE SECURITY DEFINER SET search_path = pg_catalog, pg_temp
    AS $f$ SELECT public.encrypt_iv($1, $2, $3, $4) $f$;
CREATE OR REPLACE FUNCTION ext_pgcrypto.decrypt_iv(bytea, bytea, bytea, text) RETURNS bytea
    LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE SECURITY DEFINER SET search_path = pg_catalog, pg_temp
    AS $f$ SELECT public.decrypt_iv($1, $2, $3, $4) $f$;
CREATE OR REPLACE FUNCTION ext_pgcrypto.gen_random_bytes(integer) RETURNS bytea
    LANGUAGE sql VOLATILE STRICT PARALLEL SAFE SECURITY DEFINER SET search_path = pg_catalog, pg_temp
    AS $f$ SELECT public.gen_random_bytes($1) $f$;
CREATE OR REPLACE FUNCTION ext_pgcrypto.pgp_sym_encrypt(text, text) RETURNS bytea
    LANGUAGE sql VOLATILE STRICT PARALLEL SAFE SECURITY DEFINER SET search_path = pg_catalog, pg_temp
    AS $f$ SELECT public.pgp_sym_encrypt($1, $2) $f$;
CREATE OR REPLACE FUNCTION ext_pgcrypto.pgp_sym_encrypt_bytea(bytea, text) RETURNS bytea
    LANGUAGE sql VOLATILE STRICT PARALLEL SAFE SECURITY DEFINER SET search_path = pg_catalog, pg_temp
    AS $f$ SELECT public.pgp_sym_encrypt_bytea($1, $2) $f$;
CREATE OR REPLACE FUNCTION ext_pgcrypto.pgp_sym_encrypt(text, text, text) RETURNS bytea
    LANGUAGE sql VOLATILE STRICT PARALLEL SAFE SECURITY DEFINER SET search_path = pg_catalog, pg_temp
    AS $f$ SELECT public.pgp_sym_encrypt($1, $2, $3) $f$;
CREATE OR REPLACE FUNCTION ext_pgcrypto.pgp_sym_encrypt_bytea(bytea, text, text) RETURNS bytea
    LANGUAGE sql VOLATILE STRICT PARALLEL SAFE SECURITY DEFINER SET search_path = pg_catalog, pg_temp
    AS $f$ SELECT public.pgp_sym_encrypt_bytea($1, $2, $3) $f$;
CREATE OR REPLACE FUNCTION ext_pgcrypto.pgp_sym_decrypt(bytea, text) RETURNS text
    LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE SECURITY DEFINER SET search_path = pg_catalog, pg_temp
    AS $f$ SELECT public.pgp_sym_decrypt($1, $2) $f$;
CREATE OR REPLACE FUNCTION ext_pgcrypto.pgp_sym_decrypt_bytea(bytea, text) RETURNS bytea
    LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE SECURITY DEFINER SET search_path = pg_catalog, pg_temp
    AS $f$ SELECT public.pgp_sym_decrypt_bytea($1, $2) $f$;
CREATE OR REPLACE FUNCTION ext_pgcrypto.pgp_sym_decrypt(bytea, text, text) RETURNS text
    LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE SECURITY DEFINER SET search_path = pg_catalog, pg_temp
    AS $f$ SELECT public.pgp_sym_decrypt($1, $2, $3) $f$;
CREATE OR REPLACE FUNCTION ext_pgcrypto.pgp_sym_decrypt_bytea(bytea, text, text) RETURNS bytea
    LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE SECURITY DEFINER SET search_path = pg_catalog, pg_temp
    AS $f$ SELECT public.pgp_sym_decrypt_bytea($1, $2, $3) $f$;
CREATE OR REPLACE FUNCTION ext_pgcrypto.pgp_pub_encrypt(text, bytea) RETURNS bytea
    LANGUAGE sql VOLATILE STRICT PARALLEL SAFE SECURITY DEFINER SET search_path = pg_catalog, pg_temp
    AS $f$ SELECT public.pgp_pub_encrypt($1, $2) $f$;
CREATE OR REPLACE FUNCTION ext_pgcrypto.pgp_pub_encrypt_bytea(bytea, bytea) RETURNS bytea
    LANGUAGE sql VOLATILE STRICT PARALLEL SAFE SECURITY DEFINER SET search_path = pg_catalog, pg_temp
    AS $f$ SELECT public.pgp_pub_encrypt_bytea($1, $2) $f$;
CREATE OR REPLACE FUNCTION ext_pgcrypto.pgp_pub_encrypt(text, bytea, text) RETURNS bytea
    LANGUAGE sql VOLATILE STRICT PARALLEL SAFE SECURITY DEFINER SET search_path = pg_catalog, pg_temp
    AS $f$ SELECT public.pgp_pub_encrypt($1, $2, $3) $f$;
CREATE OR REPLACE FUNCTION ext_pgcrypto.pgp_pub_encrypt_bytea(bytea, bytea, text) RETURNS bytea
    LANGUAGE sql VOLATILE STRICT PARALLEL SAFE SECURITY DEFINER SET search_path = pg_catalog, pg_temp
    AS $f$ SELECT public.pgp_pub_encrypt_bytea($1, $2, $3) $f$;
CREATE OR REPLACE FUNCTION ext_pgcrypto.pgp_pub_decrypt(bytea, bytea) RETURNS text
    LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE SECURITY DEFINER SET search_path = pg_catalog, pg_temp
    AS $f$ SELECT public.pgp_pub_decrypt($1, $2) $f$;
CREATE OR REPLACE FUNCTION ext_pgcrypto.pgp_pub_decrypt_bytea(bytea, bytea) RETURNS bytea
    LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE SECURITY DEFINER SET search_path = pg_catalog, pg_temp
    AS $f$ SELECT public.pgp_pub_decrypt_bytea($1, $2) $f$;
CREATE OR REPLACE FUNCTION ext_pgcrypto.pgp_pub_decrypt(bytea, bytea, text) RETURNS text
    LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE SECURITY DEFINER SET search_path = pg_catalog, pg_temp
    AS $f$ SELECT public.pgp_pub_decrypt($1, $2, $3) $f$;
CREATE OR REPLACE FUNCTION ext_pgcrypto.pgp_pub_decrypt_bytea(bytea, bytea, text) RETURNS bytea
    LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE SECURITY DEFINER SET search_path = pg_catalog, pg_temp
    AS $f$ SELECT public.pgp_pub_decrypt_bytea($1, $2, $3) $f$;
CREATE OR REPLACE FUNCTION ext_pgcrypto.pgp_pub_decrypt(bytea, bytea, text, text) RETURNS text
    LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE SECURITY DEFINER SET search_path = pg_catalog, pg_temp
    AS $f$ SELECT public.pgp_pub_decrypt($1, $2, $3, $4) $f$;
CREATE OR REPLACE FUNCTION ext_pgcrypto.pgp_pub_decrypt_bytea(bytea, bytea, text, text) RETURNS bytea
    LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE SECURITY DEFINER SET search_path = pg_catalog, pg_temp
    AS $f$ SELECT public.pgp_pub_decrypt_bytea($1, $2, $3, $4) $f$;
CREATE OR REPLACE FUNCTION ext_pgcrypto.pgp_key_id(bytea) RETURNS text
    LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE SECURITY DEFINER SET search_path = pg_catalog, pg_temp
    AS $f$ SELECT public.pgp_key_id($1) $f$;
CREATE OR REPLACE FUNCTION ext_pgcrypto.armor(bytea) RETURNS text
    LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE SECURITY DEFINER SET search_path = pg_catalog, pg_temp
    AS $f$ SELECT public.armor($1) $f$;
CREATE OR REPLACE FUNCTION ext_pgcrypto.armor(bytea, text[], text[]) RETURNS text
    LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE SECURITY DEFINER SET search_path = pg_catalog, pg_temp
    AS $f$ SELECT public.armor($1, $2, $3) $f$;
CREATE OR REPLACE FUNCTION ext_pgcrypto.dearmor(text) RETURNS bytea
    LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE SECURITY DEFINER SET search_path = pg_catalog, pg_temp
    AS $f$ SELECT public.dearmor($1) $f$;
CREATE OR REPLACE FUNCTION ext_pgcrypto.pgp_armor_headers(text) RETURNS TABLE(key text, value text)
    LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE SECURITY DEFINER SET search_path = pg_catalog, pg_temp
    AS $f$ SELECT * FROM public.pgp_armor_headers($1) $f$;

ALTER FUNCTION ext_pgcrypto.digest(text, text) OWNER TO eurobase_migrator;
ALTER FUNCTION ext_pgcrypto.digest(bytea, text) OWNER TO eurobase_migrator;
ALTER FUNCTION ext_pgcrypto.hmac(text, text, text) OWNER TO eurobase_migrator;
ALTER FUNCTION ext_pgcrypto.hmac(bytea, bytea, text) OWNER TO eurobase_migrator;
ALTER FUNCTION ext_pgcrypto.crypt(text, text) OWNER TO eurobase_migrator;
ALTER FUNCTION ext_pgcrypto.gen_salt(text) OWNER TO eurobase_migrator;
ALTER FUNCTION ext_pgcrypto.gen_salt(text, integer) OWNER TO eurobase_migrator;
ALTER FUNCTION ext_pgcrypto.encrypt(bytea, bytea, text) OWNER TO eurobase_migrator;
ALTER FUNCTION ext_pgcrypto.decrypt(bytea, bytea, text) OWNER TO eurobase_migrator;
ALTER FUNCTION ext_pgcrypto.encrypt_iv(bytea, bytea, bytea, text) OWNER TO eurobase_migrator;
ALTER FUNCTION ext_pgcrypto.decrypt_iv(bytea, bytea, bytea, text) OWNER TO eurobase_migrator;
ALTER FUNCTION ext_pgcrypto.gen_random_bytes(integer) OWNER TO eurobase_migrator;
ALTER FUNCTION ext_pgcrypto.pgp_sym_encrypt(text, text) OWNER TO eurobase_migrator;
ALTER FUNCTION ext_pgcrypto.pgp_sym_encrypt_bytea(bytea, text) OWNER TO eurobase_migrator;
ALTER FUNCTION ext_pgcrypto.pgp_sym_encrypt(text, text, text) OWNER TO eurobase_migrator;
ALTER FUNCTION ext_pgcrypto.pgp_sym_encrypt_bytea(bytea, text, text) OWNER TO eurobase_migrator;
ALTER FUNCTION ext_pgcrypto.pgp_sym_decrypt(bytea, text) OWNER TO eurobase_migrator;
ALTER FUNCTION ext_pgcrypto.pgp_sym_decrypt_bytea(bytea, text) OWNER TO eurobase_migrator;
ALTER FUNCTION ext_pgcrypto.pgp_sym_decrypt(bytea, text, text) OWNER TO eurobase_migrator;
ALTER FUNCTION ext_pgcrypto.pgp_sym_decrypt_bytea(bytea, text, text) OWNER TO eurobase_migrator;
ALTER FUNCTION ext_pgcrypto.pgp_pub_encrypt(text, bytea) OWNER TO eurobase_migrator;
ALTER FUNCTION ext_pgcrypto.pgp_pub_encrypt_bytea(bytea, bytea) OWNER TO eurobase_migrator;
ALTER FUNCTION ext_pgcrypto.pgp_pub_encrypt(text, bytea, text) OWNER TO eurobase_migrator;
ALTER FUNCTION ext_pgcrypto.pgp_pub_encrypt_bytea(bytea, bytea, text) OWNER TO eurobase_migrator;
ALTER FUNCTION ext_pgcrypto.pgp_pub_decrypt(bytea, bytea) OWNER TO eurobase_migrator;
ALTER FUNCTION ext_pgcrypto.pgp_pub_decrypt_bytea(bytea, bytea) OWNER TO eurobase_migrator;
ALTER FUNCTION ext_pgcrypto.pgp_pub_decrypt(bytea, bytea, text) OWNER TO eurobase_migrator;
ALTER FUNCTION ext_pgcrypto.pgp_pub_decrypt_bytea(bytea, bytea, text) OWNER TO eurobase_migrator;
ALTER FUNCTION ext_pgcrypto.pgp_pub_decrypt(bytea, bytea, text, text) OWNER TO eurobase_migrator;
ALTER FUNCTION ext_pgcrypto.pgp_pub_decrypt_bytea(bytea, bytea, text, text) OWNER TO eurobase_migrator;
ALTER FUNCTION ext_pgcrypto.pgp_key_id(bytea) OWNER TO eurobase_migrator;
ALTER FUNCTION ext_pgcrypto.armor(bytea) OWNER TO eurobase_migrator;
ALTER FUNCTION ext_pgcrypto.armor(bytea, text[], text[]) OWNER TO eurobase_migrator;
ALTER FUNCTION ext_pgcrypto.dearmor(text) OWNER TO eurobase_migrator;
ALTER FUNCTION ext_pgcrypto.pgp_armor_headers(text) OWNER TO eurobase_migrator;
GRANT EXECUTE ON FUNCTION ext_pgcrypto.digest(text, text) TO PUBLIC;
GRANT EXECUTE ON FUNCTION ext_pgcrypto.digest(bytea, text) TO PUBLIC;
GRANT EXECUTE ON FUNCTION ext_pgcrypto.hmac(text, text, text) TO PUBLIC;
GRANT EXECUTE ON FUNCTION ext_pgcrypto.hmac(bytea, bytea, text) TO PUBLIC;
GRANT EXECUTE ON FUNCTION ext_pgcrypto.crypt(text, text) TO PUBLIC;
GRANT EXECUTE ON FUNCTION ext_pgcrypto.gen_salt(text) TO PUBLIC;
GRANT EXECUTE ON FUNCTION ext_pgcrypto.gen_salt(text, integer) TO PUBLIC;
GRANT EXECUTE ON FUNCTION ext_pgcrypto.encrypt(bytea, bytea, text) TO PUBLIC;
GRANT EXECUTE ON FUNCTION ext_pgcrypto.decrypt(bytea, bytea, text) TO PUBLIC;
GRANT EXECUTE ON FUNCTION ext_pgcrypto.encrypt_iv(bytea, bytea, bytea, text) TO PUBLIC;
GRANT EXECUTE ON FUNCTION ext_pgcrypto.decrypt_iv(bytea, bytea, bytea, text) TO PUBLIC;
GRANT EXECUTE ON FUNCTION ext_pgcrypto.gen_random_bytes(integer) TO PUBLIC;
GRANT EXECUTE ON FUNCTION ext_pgcrypto.pgp_sym_encrypt(text, text) TO PUBLIC;
GRANT EXECUTE ON FUNCTION ext_pgcrypto.pgp_sym_encrypt_bytea(bytea, text) TO PUBLIC;
GRANT EXECUTE ON FUNCTION ext_pgcrypto.pgp_sym_encrypt(text, text, text) TO PUBLIC;
GRANT EXECUTE ON FUNCTION ext_pgcrypto.pgp_sym_encrypt_bytea(bytea, text, text) TO PUBLIC;
GRANT EXECUTE ON FUNCTION ext_pgcrypto.pgp_sym_decrypt(bytea, text) TO PUBLIC;
GRANT EXECUTE ON FUNCTION ext_pgcrypto.pgp_sym_decrypt_bytea(bytea, text) TO PUBLIC;
GRANT EXECUTE ON FUNCTION ext_pgcrypto.pgp_sym_decrypt(bytea, text, text) TO PUBLIC;
GRANT EXECUTE ON FUNCTION ext_pgcrypto.pgp_sym_decrypt_bytea(bytea, text, text) TO PUBLIC;
GRANT EXECUTE ON FUNCTION ext_pgcrypto.pgp_pub_encrypt(text, bytea) TO PUBLIC;
GRANT EXECUTE ON FUNCTION ext_pgcrypto.pgp_pub_encrypt_bytea(bytea, bytea) TO PUBLIC;
GRANT EXECUTE ON FUNCTION ext_pgcrypto.pgp_pub_encrypt(text, bytea, text) TO PUBLIC;
GRANT EXECUTE ON FUNCTION ext_pgcrypto.pgp_pub_encrypt_bytea(bytea, bytea, text) TO PUBLIC;
GRANT EXECUTE ON FUNCTION ext_pgcrypto.pgp_pub_decrypt(bytea, bytea) TO PUBLIC;
GRANT EXECUTE ON FUNCTION ext_pgcrypto.pgp_pub_decrypt_bytea(bytea, bytea) TO PUBLIC;
GRANT EXECUTE ON FUNCTION ext_pgcrypto.pgp_pub_decrypt(bytea, bytea, text) TO PUBLIC;
GRANT EXECUTE ON FUNCTION ext_pgcrypto.pgp_pub_decrypt_bytea(bytea, bytea, text) TO PUBLIC;
GRANT EXECUTE ON FUNCTION ext_pgcrypto.pgp_pub_decrypt(bytea, bytea, text, text) TO PUBLIC;
GRANT EXECUTE ON FUNCTION ext_pgcrypto.pgp_pub_decrypt_bytea(bytea, bytea, text, text) TO PUBLIC;
GRANT EXECUTE ON FUNCTION ext_pgcrypto.pgp_key_id(bytea) TO PUBLIC;
GRANT EXECUTE ON FUNCTION ext_pgcrypto.armor(bytea) TO PUBLIC;
GRANT EXECUTE ON FUNCTION ext_pgcrypto.armor(bytea, text[], text[]) TO PUBLIC;
GRANT EXECUTE ON FUNCTION ext_pgcrypto.dearmor(text) TO PUBLIC;
GRANT EXECUTE ON FUNCTION ext_pgcrypto.pgp_armor_headers(text) TO PUBLIC;

-- Fail loud rather than ship wrappers that error at run time: the owner must
-- be able to execute every pgcrypto function it wraps.
DO $verify$
DECLARE
    v_missing text;
BEGIN
    SELECT string_agg(p.oid::regprocedure::text, ', ') INTO v_missing
      FROM pg_proc p
      JOIN pg_depend d ON d.objid = p.oid AND d.classid = 'pg_proc'::regclass AND d.deptype = 'e'
      JOIN pg_extension e ON e.oid = d.refobjid AND e.extname = 'pgcrypto'
     WHERE p.proname <> 'gen_random_uuid'
       AND (NOT has_function_privilege('eurobase_migrator', p.oid, 'EXECUTE')
            OR NOT EXISTS (SELECT 1 FROM pg_proc w
                            WHERE w.pronamespace = 'ext_pgcrypto'::regnamespace
                              AND w.proname = p.proname
                              AND w.proargtypes = p.proargtypes
                              AND w.prosecdef
                              AND w.proowner = 'eurobase_migrator'::regrole));
    IF v_missing IS NOT NULL THEN
        RAISE EXCEPTION 'ext_pgcrypto: no wrapper, or eurobase_migrator can''t execute: %', v_missing;
    END IF;
    -- Nothing else in the schema: only the wrappers, each pinned and
    -- executable by every role.
    SELECT string_agg(w.oid::regprocedure::text, ', ') INTO v_missing
      FROM pg_proc w
     WHERE w.pronamespace = 'ext_pgcrypto'::regnamespace
       AND (NOT w.prosecdef OR w.proowner <> 'eurobase_migrator'::regrole
            OR w.proconfig IS DISTINCT FROM ARRAY['search_path=pg_catalog, pg_temp']
            OR NOT has_function_privilege('public', w.oid, 'EXECUTE')
            OR NOT EXISTS (SELECT 1 FROM pg_proc p
                             JOIN pg_depend d ON d.objid = p.oid AND d.classid = 'pg_proc'::regclass AND d.deptype = 'e'
                             JOIN pg_extension e ON e.oid = d.refobjid AND e.extname = 'pgcrypto'
                            WHERE p.proname = w.proname AND p.proargtypes = w.proargtypes
                              AND p.prorettype = w.prorettype));
    IF v_missing IS NOT NULL THEN
        RAISE EXCEPTION 'ext_pgcrypto: unexpected function(s): %', v_missing;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_class WHERE relnamespace = 'ext_pgcrypto'::regnamespace)
       OR EXISTS (SELECT 1 FROM pg_type WHERE typnamespace = 'ext_pgcrypto'::regnamespace) THEN
        RAISE EXCEPTION 'ext_pgcrypto: holds objects other than the wrappers';
    END IF;
END$verify$;

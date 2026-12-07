-- dedicated_pgcrypto.sql
--
-- pgcrypto on a dedicated (Pro+ / Team) instance, laid out as on the shared
-- cluster (migration 000170): the extension in public and one thin wrapper
-- per function in schema ext_pgcrypto, which every tenant search path
-- lists right after the project's own schema (query.TenantSearchPath, the
-- functions runner, cron). Unqualified digest(), crypt(), gen_salt() …
-- and ext_pgcrypto.digest(...) then work the same on both, so project SQL
-- moves between them unchanged.
--
-- Runs as the instance owner (eurobase_owner), which owns the wrappers.
-- The wrapper definitions are 000170's, verbatim (TestDedicatedPgcrypto_
-- MatchesMigration); only the ownership differs. Idempotent: the worker
-- applies it at bootstrap and, on instances without ext_pgcrypto, from its
-- periodic pass (never again once the schema exists, so a customer's own
-- changes on their database are left alone).

DO $check$
DECLARE
    v_schema text;
BEGIN
    SELECT n.nspname INTO v_schema
      FROM pg_extension e JOIN pg_namespace n ON n.oid = e.extnamespace
     WHERE e.extname = 'pgcrypto';
    IF v_schema IS NULL THEN
        CREATE EXTENSION pgcrypto WITH SCHEMA public;
    ELSIF v_schema <> 'public' THEN
        RAISE EXCEPTION 'pgcrypto is installed in schema %, not public: ext_pgcrypto wrappers not created', v_schema;
    END IF;
END$check$;

CREATE SCHEMA IF NOT EXISTS ext_pgcrypto;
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

-- Every pgcrypto function (but gen_random_uuid, built into PostgreSQL) has
-- its wrapper.
DO $verify$
DECLARE
    v_missing text;
BEGIN
    SELECT string_agg(p.oid::regprocedure::text, ', ') INTO v_missing
      FROM pg_proc p
      JOIN pg_depend d ON d.objid = p.oid AND d.classid = 'pg_proc'::regclass AND d.deptype = 'e'
      JOIN pg_extension e ON e.oid = d.refobjid AND e.extname = 'pgcrypto'
     WHERE p.proname <> 'gen_random_uuid'
       AND NOT EXISTS (SELECT 1 FROM pg_proc w
                        WHERE w.pronamespace = 'ext_pgcrypto'::regnamespace
                          AND w.proname = p.proname
                          AND w.proargtypes = p.proargtypes
                          AND w.prosecdef);
    IF v_missing IS NOT NULL THEN
        RAISE EXCEPTION 'ext_pgcrypto: no wrapper for %', v_missing;
    END IF;
END$verify$;

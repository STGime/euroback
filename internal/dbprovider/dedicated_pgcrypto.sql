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
--
-- The verify block at the end expects a wrapper for every pgcrypto
-- function: when the engine moves to a pgcrypto with new functions (e.g.
-- PG17+), add their wrappers here and in a shared-cluster migration first.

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

-- Create the schema, or reuse one this role owns (a bootstrap run again);
-- never one another role owns or may create objects in: every tenant
-- search path puts ext_pgcrypto before public.
DO $schema$
DECLARE
    v_owner oid;
BEGIN
    SELECT nspowner INTO v_owner FROM pg_namespace WHERE nspname = 'ext_pgcrypto';
    IF v_owner IS NULL THEN
        CREATE SCHEMA ext_pgcrypto;
    ELSIF v_owner <> current_user::regrole THEN
        RAISE EXCEPTION 'schema ext_pgcrypto exists and is owned by %, not %', v_owner::regrole, current_user;
    END IF;
END$schema$;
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

-- As 000170's check, with this role as the owner: every pgcrypto function
-- (but gen_random_uuid, built into PostgreSQL) has its wrapper, which this
-- role can run; the schema holds only the wrappers, each pinned and
-- executable by every role; and only this role may create objects in it.
DO $verify$
DECLARE
    v_missing text;
BEGIN
    SELECT string_agg(p.oid::regprocedure::text, ', ') INTO v_missing
      FROM pg_proc p
      JOIN pg_depend d ON d.objid = p.oid AND d.classid = 'pg_proc'::regclass AND d.deptype = 'e'
      JOIN pg_extension e ON e.oid = d.refobjid AND e.extname = 'pgcrypto'
     WHERE p.proname <> 'gen_random_uuid'
       AND (NOT has_function_privilege(current_user, p.oid, 'EXECUTE')
            OR NOT EXISTS (SELECT 1 FROM pg_proc w
                            WHERE w.pronamespace = 'ext_pgcrypto'::regnamespace
                              AND w.proname = p.proname
                              AND w.proargtypes = p.proargtypes
                              AND w.prosecdef
                              AND w.proowner = current_user::regrole));
    IF v_missing IS NOT NULL THEN
        RAISE EXCEPTION 'ext_pgcrypto: no wrapper, or % can''t execute: %', current_user, v_missing;
    END IF;
    SELECT string_agg(w.oid::regprocedure::text, ', ') INTO v_missing
      FROM pg_proc w
     WHERE w.pronamespace = 'ext_pgcrypto'::regnamespace
       AND (NOT w.prosecdef OR w.proowner <> current_user::regrole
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
    -- Granted CREATE (read from the ACL: superusers always have it).
    SELECT string_agg(CASE WHEN a.grantee = 0 THEN 'PUBLIC' ELSE a.grantee::regrole::text END, ', ') INTO v_missing
      FROM pg_namespace n, aclexplode(n.nspacl) a
     WHERE n.nspname = 'ext_pgcrypto'
       AND a.privilege_type = 'CREATE'
       AND a.grantee <> n.nspowner;
    IF v_missing IS NOT NULL THEN
        RAISE EXCEPTION 'ext_pgcrypto: other roles may create objects in it: %', v_missing;
    END IF;
END$verify$;

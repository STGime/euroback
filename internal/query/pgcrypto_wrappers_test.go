package query

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// pgcrypto's functions work for a project role on every tenant search path
// (TenantSearchPath, with and without public) through the ext_pgcrypto
// wrappers (000170) — also when, as on the shared cluster, the role can't
// execute the extension's own functions in public.
func TestPgcryptoWrappers_DB(t *testing.T) {
	adminURL := os.Getenv("CONVERGE_TEST_ADMIN_URL")
	if adminURL == "" {
		t.Skip("CONVERGE_TEST_ADMIN_URL not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, adminURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	var exists bool
	if err := pool.QueryRow(ctx, `SELECT to_regnamespace('ext_pgcrypto') IS NOT NULL`).Scan(&exists); err != nil || !exists {
		// The test databases are built with every migration applied: a
		// missing schema means 000170 broke, not "not applicable".
		t.Fatalf("schema ext_pgcrypto not installed (migration 000170): %v", err)
	}

	// Every wrapper runs as eurobase_migrator with a pinned search_path, and
	// there is one for each pgcrypto function except gen_random_uuid.
	var bad []string
	rows, err := pool.Query(ctx, `
		SELECT p.oid::regprocedure::text
		  FROM pg_proc p
		  JOIN pg_depend d ON d.objid = p.oid AND d.classid = 'pg_proc'::regclass AND d.deptype = 'e'
		  JOIN pg_extension e ON e.oid = d.refobjid AND e.extname = 'pgcrypto'
		 WHERE p.proname <> 'gen_random_uuid'
		   AND NOT EXISTS (SELECT 1 FROM pg_proc w
		                    WHERE w.pronamespace = 'ext_pgcrypto'::regnamespace
		                      AND w.proname = p.proname AND w.proargtypes = p.proargtypes
		                      AND w.prosecdef AND w.proowner = 'eurobase_migrator'::regrole
		                      AND w.proconfig = ARRAY['search_path=pg_catalog, pg_temp'])`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		bad = append(bad, s)
	}
	rows.Close()
	if len(bad) > 0 {
		t.Fatalf("pgcrypto functions without a pinned SECURITY DEFINER wrapper: %v", bad)
	}

	schema := fmt.Sprintf("tenant_pgcrypto_%d", os.Getpid())
	ident := pgx.Identifier{schema}.Sanitize()
	role := pgx.Identifier{schema + "_func"}.Sanitize()
	cleanup := func() {
		for _, q := range []string{"DROP SCHEMA IF EXISTS " + ident + " CASCADE", "DROP OWNED BY " + role, "DROP ROLE IF EXISTS " + role} {
			_, _ = pool.Exec(context.Background(), q)
		}
	}
	cleanup()
	t.Cleanup(cleanup)
	for _, q := range []string{"CREATE SCHEMA " + ident, "CREATE ROLE " + role + " NOLOGIN",
		"GRANT USAGE ON SCHEMA " + ident + " TO " + role, "GRANT USAGE ON SCHEMA public TO " + role} {
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}

	for _, includePublic := range []bool{false, true} {
		t.Run(fmt.Sprintf("public=%v", includePublic), func(t *testing.T) {
			tx, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(ctx) //nolint:errcheck
			// As on the shared cluster: the extension's own functions are
			// not executable by project roles, only by the migrator.
			// Rolled back with the transaction.
			var originals []string
			rows, err := tx.Query(ctx, `
				SELECT p.oid::regprocedure::text
				  FROM pg_proc p
				  JOIN pg_depend d ON d.objid = p.oid AND d.classid = 'pg_proc'::regclass AND d.deptype = 'e'
				  JOIN pg_extension e ON e.oid = d.refobjid AND e.extname = 'pgcrypto'
				 WHERE p.proname <> 'gen_random_uuid'`)
			if err != nil {
				t.Fatal(err)
			}
			for rows.Next() {
				var s string
				if err := rows.Scan(&s); err != nil {
					t.Fatal(err)
				}
				originals = append(originals, s)
			}
			rows.Close()
			if len(originals) < 30 {
				t.Fatalf("expected pgcrypto's functions, got %d", len(originals))
			}
			for _, fn := range originals {
				for _, q := range []string{"REVOKE EXECUTE ON FUNCTION " + fn + " FROM PUBLIC",
					"GRANT EXECUTE ON FUNCTION " + fn + " TO eurobase_migrator"} {
					if _, err := tx.Exec(ctx, q); err != nil {
						t.Fatalf("%s: %v", q, err)
					}
				}
			}
			for _, q := range []string{"SET LOCAL ROLE " + role, "SET LOCAL search_path TO " + TenantSearchPath(schema, includePublic)} {
				if _, err := tx.Exec(ctx, q); err != nil {
					t.Fatalf("%s: %v", q, err)
				}
			}
			var (
				sha               string
				nBytes            int
				hashOK            bool
				hmacSame          bool
				decrypted         string
				resolvesToWrapper bool
			)
			err = tx.QueryRow(ctx, `
				SELECT encode(digest('abc', 'sha256'), 'hex'),
				       length(gen_random_bytes(16)),
				       (SELECT crypt('pw', h) = h FROM (SELECT crypt('pw', gen_salt('bf', 6)) AS h) s),
				       hmac('m', 'k', 'sha256') = ext_pgcrypto.hmac('m', 'k', 'sha256'),
				       pgp_sym_decrypt(pgp_sym_encrypt('secret', 'k'), 'k'),
				       'digest(text,text)'::regprocedure = 'ext_pgcrypto.digest(text,text)'::regprocedure`).
				Scan(&sha, &nBytes, &hashOK, &hmacSame, &decrypted, &resolvesToWrapper)
			if err != nil {
				t.Fatalf("pgcrypto as a project role: %v", err)
			}
			if sha != "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad" || nBytes != 16 ||
				!hashOK || !hmacSame || decrypted != "secret" {
				t.Fatalf("unexpected results: sha=%s bytes=%d bcrypt=%v hmac=%v decrypt=%q", sha, nBytes, hashOK, hmacSame, decrypted)
			}
			if !resolvesToWrapper {
				t.Fatal("unqualified digest() doesn't resolve to the ext_pgcrypto wrapper")
			}
			// The schema is for calling, not for creating objects.
			if _, err := tx.Exec(ctx, "SAVEPOINT s"); err != nil {
				t.Fatal(err)
			}
			_, err = tx.Exec(ctx, "CREATE FUNCTION ext_pgcrypto.planted() RETURNS int LANGUAGE sql AS 'SELECT 1'")
			var pgErr *pgconn.PgError
			if !errors.As(err, &pgErr) || pgErr.Code != "42501" {
				t.Fatalf("creating an object in ext_pgcrypto as a project role: want 42501, got %v", err)
			}
		})
	}
}

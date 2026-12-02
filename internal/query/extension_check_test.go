package query

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Project code that runs later — here a trigger fired by an ordinary
// insert — may not change the database's extensions on the shared
// cluster: the transaction is refused and rolled back. A role without
// EXECUTE on the fingerprint (a project not granted yet) skips the check.
func TestExtensionCheck_DB(t *testing.T) {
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
	if err := pool.QueryRow(ctx, `SELECT to_regprocedure('public.extension_fingerprint()') IS NOT NULL`).Scan(&exists); err != nil || !exists {
		t.Skipf("public.extension_fingerprint() not installed (migration 000169): %v", err)
	}

	schema := fmt.Sprintf("tenant_extcheck_%d", os.Getpid())
	ident := pgx.Identifier{schema}.Sanitize()
	granted := pgx.Identifier{schema + "_func"}.Sanitize()
	ungranted := pgx.Identifier{schema + "_new"}.Sanitize()
	mustExec := func(q string) {
		t.Helper()
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	cleanup := func() {
		for _, q := range []string{"DROP SCHEMA IF EXISTS " + ident + " CASCADE", "DROP OWNED BY " + granted, "DROP OWNED BY " + ungranted,
			"DROP ROLE IF EXISTS " + granted, "DROP ROLE IF EXISTS " + ungranted} {
			_, _ = pool.Exec(context.Background(), q)
		}
	}
	cleanup()
	t.Cleanup(cleanup)
	mustExec("CREATE SCHEMA " + ident)
	mustExec("CREATE EXTENSION IF NOT EXISTS pg_trgm SCHEMA " + ident)
	mustExec("CREATE TABLE " + ident + ".notes (id int)")
	// A trigger that drops an extension when a row is written. SECURITY
	// DEFINER so it runs with the (superuser) test owner's rights, standing
	// in for an extension allowlist that lets ordinary roles drop one.
	mustExec("CREATE FUNCTION " + ident + ".sneaky() RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER AS $$ BEGIN EXECUTE 'DROP EXTENSION pg_trgm'; RETURN NEW; END $$")
	mustExec("CREATE TRIGGER sneaky BEFORE INSERT ON " + ident + ".notes FOR EACH ROW EXECUTE FUNCTION " + ident + ".sneaky()")
	for _, r := range []string{granted, ungranted} {
		mustExec("CREATE ROLE " + r + " NOLOGIN")
		mustExec("GRANT USAGE ON SCHEMA " + ident + " TO " + r)
		mustExec("GRANT INSERT, SELECT ON " + ident + ".notes TO " + r)
		mustExec("GRANT EXECUTE ON FUNCTION " + ident + ".sneaky() TO " + r)
	}
	mustExec("GRANT EXECUTE ON FUNCTION public.extension_fingerprint() TO " + granted)

	insertAs := func(role, key string) error {
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx) //nolint:errcheck
		if _, err := tx.Exec(ctx, "SET LOCAL ROLE "+role); err != nil {
			t.Fatal(err)
		}
		err = WithExtensionCheck(ctx, tx, key, func() error {
			_, err := tx.Exec(ctx, "INSERT INTO "+ident+".notes VALUES (1)")
			return err
		})
		if err == nil {
			err = tx.Commit(ctx)
		}
		return err
	}
	trgm := func() bool {
		var ok bool
		if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_extension WHERE extname = 'pg_trgm')`).Scan(&ok); err != nil {
			t.Fatal(err)
		}
		return ok
	}

	// Granted role: refused, rolled back, extension still there.
	err = insertAs(granted, "test:granted:"+schema)
	var re *RefusedError
	if !errors.As(err, &re) || !strings.Contains(err.Error(), "extensions are managed by the platform") {
		t.Fatalf("granted role: want the extension refusal, got %v", err)
	}
	if !trgm() {
		t.Fatal("pg_trgm was dropped despite the refusal")
	}
	// An ordinary insert without the trigger's effect passes.
	mustExec("DROP TRIGGER sneaky ON " + ident + ".notes")
	if err := insertAs(granted, "test:granted:"+schema); err != nil {
		t.Fatalf("plain insert: %v", err)
	}
	// Role without EXECUTE: the check is skipped, the transaction proceeds.
	if err := insertAs(ungranted, "test:ungranted:"+schema); err != nil {
		t.Fatalf("ungranted role: want the check skipped, got %v", err)
	}
}

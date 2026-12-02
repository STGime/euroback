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
	// An extension no other test uses, installed by this test only, so a
	// regression can't drop something other tests in the job rely on.
	var preexisting bool
	if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_extension WHERE extname = 'isn')`).Scan(&preexisting); err != nil {
		t.Fatal(err)
	}
	if preexisting {
		t.Skip("extension isn already installed in this database")
	}
	mustExec("CREATE EXTENSION isn SCHEMA " + ident)
	mustExec("CREATE TABLE " + ident + ".notes (id int)")
	// A trigger that drops an extension when a row is written. SECURITY
	// DEFINER so it runs with the (superuser) test owner's rights, standing
	// in for a role that may drop an extension.
	mustExec("CREATE FUNCTION " + ident + ".sneaky() RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER AS $$ BEGIN EXECUTE 'DROP EXTENSION isn'; RETURN NEW; END $$")
	mustExec("CREATE TRIGGER sneaky BEFORE INSERT ON " + ident + ".notes FOR EACH ROW EXECUTE FUNCTION " + ident + ".sneaky()")
	mustExec("CREATE FUNCTION " + ident + ".sneaky_late() RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER AS $$ BEGIN EXECUTE 'DROP EXTENSION isn'; RETURN NULL; END $$")
	for _, r := range []string{granted, ungranted} {
		mustExec("CREATE ROLE " + r + " NOLOGIN")
		mustExec("GRANT USAGE ON SCHEMA " + ident + " TO " + r)
		mustExec("GRANT INSERT, SELECT ON " + ident + ".notes TO " + r)
		mustExec("GRANT EXECUTE ON FUNCTION " + ident + ".sneaky() TO " + r)
		mustExec("GRANT EXECUTE ON FUNCTION " + ident + ".sneaky_late() TO " + r)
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
		if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_extension WHERE extname = 'isn')`).Scan(&ok); err != nil {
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
		t.Fatal("isn was dropped despite the refusal")
	}
	// A deferred constraint trigger (runs at COMMIT) is fired before the
	// check, so it is caught too. (One that defers new work again from there
	// is a known residual.)
	mustExec("DROP TRIGGER sneaky ON " + ident + ".notes")
	mustExec("CREATE CONSTRAINT TRIGGER sneaky_late AFTER INSERT ON " + ident + ".notes DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION " + ident + ".sneaky_late()")
	err = insertAs(granted, "test:granted:"+schema)
	if !errors.As(err, &re) {
		t.Fatalf("deferred trigger: want the extension refusal, got %v", err)
	}
	if !trgm() {
		t.Fatal("isn was dropped by a deferred trigger")
	}
	mustExec("DROP TRIGGER sneaky_late ON " + ident + ".notes")
	// An ordinary insert without the trigger's effect passes.
	if err := insertAs(granted, "test:granted:"+schema); err != nil {
		t.Fatalf("plain insert: %v", err)
	}
	// Role without EXECUTE: the check is skipped, the transaction proceeds.
	if err := insertAs(ungranted, "test:ungranted:"+schema); err != nil {
		t.Fatalf("ungranted role: want the check skipped, got %v", err)
	}

	// Start with a prelude (the caller's setup SQL in the same round trip):
	// the prelude applies — the unqualified insert below needs its
	// search_path — and the check still refuses, for the granted role; the
	// ungranted role gets the prelude without a check.
	insertWithPrelude := func(role, key string) error {
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx) //nolint:errcheck
		if _, err := tx.Exec(ctx, "SET LOCAL ROLE "+role); err != nil {
			t.Fatal(err)
		}
		chk, err := StartExtensionCheck(ctx, tx, key, "SET LOCAL search_path TO "+ident+"; SET LOCAL statement_timeout = '5s'")
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "INSERT INTO notes VALUES (2)"); err != nil {
			return err
		}
		if err := FinishExtensionCheck(ctx, tx, chk); err != nil {
			return err
		}
		return tx.Commit(ctx)
	}
	if err := insertWithPrelude(granted, "test:granted:"+schema); err != nil {
		t.Fatalf("prelude, plain insert: %v", err)
	}
	if err := insertWithPrelude(ungranted, "test:ungranted:"+schema); err != nil {
		t.Fatalf("prelude, ungranted role: %v", err)
	}
	mustExec("CREATE TRIGGER sneaky BEFORE INSERT ON " + ident + ".notes FOR EACH ROW EXECUTE FUNCTION " + ident + ".sneaky()")
	if err := insertWithPrelude(granted, "test:granted:"+schema); !errors.As(err, &re) {
		t.Fatalf("prelude: want the extension refusal, got %v", err)
	}
	if !trgm() {
		t.Fatal("isn was dropped despite the refusal (prelude path)")
	}
	mustExec("DROP TRIGGER sneaky ON " + ident + ".notes")

	// A deferred trigger's own error comes back unchanged, not as a refusal.
	mustExec("CREATE FUNCTION " + ident + ".fails_late() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'late failure'; END $$")
	mustExec("GRANT EXECUTE ON FUNCTION " + ident + ".fails_late() TO " + granted)
	mustExec("CREATE CONSTRAINT TRIGGER fails_late AFTER INSERT ON " + ident + ".notes DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION " + ident + ".fails_late()")
	err = insertWithPrelude(granted, "test:granted:"+schema)
	if err == nil || errors.As(err, &re) || !strings.Contains(err.Error(), "late failure") {
		t.Fatalf("deferred trigger error: want 'late failure' unchanged, got %v", err)
	}
	mustExec("DROP TRIGGER fails_late ON " + ident + ".notes")

	// A read: no xid, passes (and Finish doesn't read the fingerprint).
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if _, err := tx.Exec(ctx, "SET LOCAL ROLE "+granted); err != nil {
		t.Fatal(err)
	}
	chk, err := StartExtensionCheck(ctx, tx, "test:granted:"+schema, "SET LOCAL search_path TO "+ident)
	if err != nil {
		t.Fatal(err)
	}
	var n int
	if err := tx.QueryRow(ctx, "SELECT count(*) FROM notes").Scan(&n); err != nil {
		t.Fatal(err)
	}
	if err := FinishExtensionCheck(ctx, tx, chk); err != nil {
		t.Fatalf("read: %v", err)
	}
}

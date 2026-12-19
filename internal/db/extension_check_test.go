package db

import (
	"context"
	"os"
	"testing"

	"github.com/jackc/pgx/v5"
)

// A project moved to a database of its own keeps its schema name, so the
// same cache key is used on a database without public.extension_fingerprint():
// the shared cluster's cached "yes" must not be reused there (the first cron
// run after a move failed with "function … does not exist").
func TestStartExtensionCheck_CachePerDatabase(t *testing.T) {
	url := os.Getenv("DATABASE_URL")
	if url == "" || testing.Short() {
		t.Skip("DATABASE_URL not set")
	}
	ctx := context.Background()
	withFn, err := pgx.Connect(ctx, url)
	if err != nil {
		t.Skipf("connect: %v", err)
	}
	defer withFn.Close(ctx)
	var has bool
	if err := withFn.QueryRow(ctx, `SELECT to_regprocedure('public.extension_fingerprint()') IS NOT NULL`).Scan(&has); err != nil {
		t.Fatal(err)
	}
	if !has {
		if _, err := withFn.Exec(ctx, `CREATE FUNCTION public.extension_fingerprint() RETURNS text LANGUAGE sql AS $$ SELECT 'test' $$`); err != nil {
			t.Skipf("can't create public.extension_fingerprint(): %v", err)
		}
		defer withFn.Exec(ctx, `DROP FUNCTION public.extension_fingerprint()`) //nolint:errcheck
	}
	// The maintenance database stands in for the moved project's own one.
	cfg := withFn.Config().Copy()
	cfg.Database = "postgres"
	without, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		t.Skipf("connect to the postgres database: %v", err)
	}
	defer without.Close(ctx)
	if err := without.QueryRow(ctx, `SELECT to_regprocedure('public.extension_fingerprint()') IS NOT NULL`).Scan(&has); err != nil || has {
		t.Skipf("postgres database has the function too (%v)", err)
	}

	const key = "func:tenant_moved_test"
	start := func(conn *pgx.Conn) (*ExtensionCheck, error) {
		tx, err := conn.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx) //nolint:errcheck
		return StartExtensionCheck(ctx, tx, key, "SET LOCAL statement_timeout = '5s'")
	}
	c, err := start(withFn)
	if err != nil || !c.active {
		t.Fatalf("on the database with the function: active=%v err=%v, want active", c != nil && c.active, err)
	}
	c, err = start(without)
	if err != nil {
		t.Fatalf("on the database without it (same key): %v", err)
	}
	if c.active {
		t.Fatal("check active on a database without the function")
	}
}

package dbprovider

import (
	"context"
	"os"
	"regexp"
	"strings"
	"testing"
)

// The dedicated wrappers are 000170's, verbatim: project SQL that uses
// pgcrypto must behave the same on the shared cluster and on a dedicated
// instance (and survive a move between them).
func TestDedicatedPgcrypto_MatchesMigration(t *testing.T) {
	mig, err := os.ReadFile("../../migrations/000170_ext_pgcrypto.up.sql")
	if err != nil {
		t.Fatal(err)
	}
	defs := func(sql string) []string {
		lines := strings.Split(sql, "\n")
		var out []string
		for i, l := range lines {
			if strings.HasPrefix(l, "CREATE OR REPLACE FUNCTION ext_pgcrypto.") && i+2 < len(lines) {
				out = append(out, l+"\n"+lines[i+1]+"\n"+lines[i+2])
			}
			if strings.HasPrefix(l, "GRANT EXECUTE ON FUNCTION ext_pgcrypto.") {
				out = append(out, l)
			}
		}
		return out
	}
	want, got := defs(string(mig)), defs(dedicatedPgcryptoSQL)
	if len(want) < 70 {
		t.Fatalf("parsed only %d definitions from 000170", len(want))
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("dedicated_pgcrypto.sql wrappers differ from migration 000170 (%d vs %d definitions)", len(got), len(want))
	}
	// Owned by whoever runs it (the instance owner); never the shared
	// cluster's roles, which don't exist there.
	if regexp.MustCompile(`eurobase_migrator|eurobase_developer`).MatchString(dedicatedPgcryptoSQL) {
		t.Error("dedicated_pgcrypto.sql names a shared-cluster role")
	}
}

// On a dedicated instance: pgcrypto through ext_pgcrypto works for the
// runtime role with a tenant search path, qualified and not, and applying
// it again changes nothing. Runs in the rls-isolation workflow.
func TestRLS_DedicatedPgcrypto(t *testing.T) {
	owner, gateway, schema, cleanup := setupDedicatedTest(t)
	defer cleanup()
	ctx := context.Background()

	if err := EnsurePgcrypto(ctx, owner); err != nil {
		t.Fatalf("EnsurePgcrypto: %v", err)
	}
	if err := EnsurePgcrypto(ctx, owner); err != nil {
		t.Fatalf("EnsurePgcrypto again: %v", err)
	}
	if ok, err := PgcryptoReady(ctx, owner); err != nil || !ok {
		t.Fatalf("PgcryptoReady = %v, %v", ok, err)
	}

	// A fresh install (the bootstrap may already have made the schema).
	if _, err := owner.Exec(ctx, `DROP SCHEMA ext_pgcrypto CASCADE`); err != nil {
		t.Fatal(err)
	}
	if ok, err := PgcryptoReady(ctx, owner); err != nil || ok {
		t.Fatalf("PgcryptoReady after drop = %v, %v", ok, err)
	}
	if err := EnsurePgcrypto(ctx, owner); err != nil {
		t.Fatalf("EnsurePgcrypto, fresh: %v", err)
	}

	// Refused: another role may create objects in the schema (it sits
	// before public on every tenant search path).
	var gwRole string
	if err := gateway.QueryRow(ctx, `SELECT current_user`).Scan(&gwRole); err != nil {
		t.Fatal(err)
	}
	if _, err := owner.Exec(ctx, `GRANT CREATE ON SCHEMA ext_pgcrypto TO `+quoteIdentTest(gwRole)); err != nil {
		t.Fatal(err)
	}
	if err := EnsurePgcrypto(ctx, owner); err == nil || !strings.Contains(err.Error(), "other roles may create") {
		t.Errorf("EnsurePgcrypto with CREATE granted to %s = %v, want a refusal", gwRole, err)
	}
	if _, err := owner.Exec(ctx, `REVOKE CREATE ON SCHEMA ext_pgcrypto FROM `+quoteIdentTest(gwRole)); err != nil {
		t.Fatal(err)
	}

	// Refused: an extra function in the schema.
	if _, err := owner.Exec(ctx, `CREATE FUNCTION ext_pgcrypto.extra() RETURNS int LANGUAGE sql AS 'SELECT 1'`); err != nil {
		t.Fatal(err)
	}
	if err := EnsurePgcrypto(ctx, owner); err == nil || !strings.Contains(err.Error(), "unexpected function") {
		t.Errorf("EnsurePgcrypto with an extra function = %v, want a refusal", err)
	}
	if _, err := owner.Exec(ctx, `DROP FUNCTION ext_pgcrypto.extra()`); err != nil {
		t.Fatal(err)
	}

	// Refused: pgcrypto lives in another schema.
	if _, err := owner.Exec(ctx, `DROP SCHEMA ext_pgcrypto CASCADE;
		CREATE SCHEMA pgc_elsewhere; ALTER EXTENSION pgcrypto SET SCHEMA pgc_elsewhere`); err != nil {
		t.Fatal(err)
	}
	err := EnsurePgcrypto(ctx, owner)
	if _, rerr := owner.Exec(ctx, `ALTER EXTENSION pgcrypto SET SCHEMA public; DROP SCHEMA pgc_elsewhere`); rerr != nil {
		t.Fatal(rerr)
	}
	if err == nil || !strings.Contains(err.Error(), "not public") {
		t.Errorf("EnsurePgcrypto with pgcrypto elsewhere = %v, want a refusal", err)
	}
	if err := EnsurePgcrypto(ctx, owner); err != nil {
		t.Fatalf("EnsurePgcrypto, restored: %v", err)
	}

	conn, err := gateway.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	tx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if _, err := tx.Exec(ctx, `SELECT set_config('search_path', quote_ident($1) || ', ext_pgcrypto', true)`, schema); err != nil {
		t.Fatal(err)
	}
	var hex, qualified string
	if err := tx.QueryRow(ctx, `SELECT encode(digest('abc', 'sha256'), 'hex'),
	                                  encode(ext_pgcrypto.hmac('abc', 'k', 'sha256'), 'hex')`).Scan(&hex, &qualified); err != nil {
		t.Fatalf("pgcrypto as the runtime role: %v", err)
	}
	if hex != "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad" {
		t.Errorf("digest = %s", hex)
	}
	var match bool
	if err := tx.QueryRow(ctx, `WITH h AS (SELECT crypt('pw', gen_salt('bf', 4)) AS v)
	                             SELECT crypt('pw', v) = v FROM h`).Scan(&match); err != nil || !match {
		t.Errorf("crypt round trip: match=%v err=%v", match, err)
	}
}

func quoteIdentTest(s string) string { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }

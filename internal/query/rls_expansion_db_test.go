package query

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// TestRLSExpansionGuard_DB runs the expansion rule against real Postgres,
// through public.owner_rights_objects where migration 000187 is applied
// (the shared cluster) and the direct catalog query otherwise:
//
//	CONVERGE_TEST_ADMIN_URL=postgres://postgres@localhost:5432/eurobase \
//	go test ./internal/query/ -run TestRLSExpansionGuard_DB
func TestRLSExpansionGuard_DB(t *testing.T) {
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
	t.Cleanup(func() { ConfigureRLSExpansionGuard(RLSExpansionLog, nil) })

	schema := fmt.Sprintf("tenant_rlsx_%d", os.Getpid())
	ident := pgx.Identifier{schema}.Sanitize()
	owner := pgx.Identifier{schema + "_owner"}.Sanitize()
	mustExec := func(q string) {
		t.Helper()
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	mustExec("DROP SCHEMA IF EXISTS " + ident + " CASCADE")
	mustExec("DROP ROLE IF EXISTS " + owner)
	mustExec("CREATE ROLE " + owner + " NOLOGIN")
	mustExec("CREATE SCHEMA " + ident + " AUTHORIZATION " + owner)
	var hasHelper bool
	if err := pool.QueryRow(ctx, `SELECT to_regprocedure('public.owner_rights_objects(text)') IS NOT NULL`).Scan(&hasHelper); err != nil {
		t.Fatal(err)
	}
	if hasHelper {
		mustExec("GRANT EXECUTE ON FUNCTION public.owner_rights_objects(text) TO " + owner)
	}
	t.Cleanup(func() {
		for _, q := range []string{"DROP SCHEMA IF EXISTS " + ident + " CASCADE", "DROP OWNED BY " + owner, "DROP ROLE IF EXISTS " + owner} {
			if _, err := pool.Exec(context.Background(), q); err != nil {
				t.Logf("cleanup %s: %v", q, err)
			}
		}
	})
	asOwner := func(q string) {
		t.Helper()
		mustExec("SET ROLE " + owner + "; " + q + "; RESET ROLE")
	}
	// A chain c0 ← c1 ← … ← c9: each policy reads the previous table.
	// E(c1) = 2, E(c_k) = 1 + 2·E(c_{k-1}): E(c8) = 383, E(c9) = 767.
	asOwner("CREATE TABLE " + ident + ".c0 (id int)")
	for k := 1; k <= 9; k++ {
		asOwner(fmt.Sprintf("CREATE TABLE %s.c%d (id int); ALTER TABLE %s.c%d ENABLE ROW LEVEL SECURITY; "+
			"CREATE POLICY p ON %s.c%d USING (EXISTS (SELECT 1 FROM %s.c%d x WHERE x.id = c%d.id))",
			ident, k, ident, k, ident, k, ident, k-1, k))
	}

	run := func(ctx context.Context, sql string) error {
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx) //nolint:errcheck
		if _, err := tx.Exec(ctx, "SET LOCAL search_path TO "+ident+"; SET LOCAL ROLE "+owner); err != nil {
			t.Fatal(err)
		}
		return withOwnerRightsGuard(ctx, tx, schema, func() error {
			_, err := tx.Exec(ctx, sql)
			return err
		})
	}

	// The RLS audit reports the same estimates the guard compares.
	audit, err := AuditRLS(ctx, pool, schema)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][2]any{"c0": {int64(1), "ok"}, "c7": {int64(191), "ok"}, "c8": {int64(383), "high"}, "c9": {int64(767), "over"}}
	for _, e := range audit {
		if w, ok := want[e.TableName]; ok {
			if e.NestedChecks != w[0] || e.NestedChecksLevel != w[1] {
				t.Errorf("audit %s: nested_checks %d %q, want %v %v", e.TableName, e.NestedChecks, e.NestedChecksLevel, w[0], w[1])
			}
			delete(want, e.TableName)
		}
	}
	if len(want) != 0 {
		t.Errorf("audit lacks %v", want)
	}
	// A view over the deepest table is listed among the nested objects.
	asOwner("CREATE VIEW " + ident + ".vv WITH (security_invoker = true) AS SELECT a.id FROM " + ident + ".c9 a JOIN " + ident + ".c9 b USING (id)")
	_, objects, err := AuditRLSWithObjects(ctx, pool, schema)
	if err != nil {
		t.Fatal(err)
	}
	if len(objects) != 1 || objects[0].Name != "vv" || objects[0].Kind != "view" || objects[0].NestedChecks != 1+4*767 || objects[0].NestedChecksLevel != "over" {
		t.Errorf("nested objects = %+v", objects)
	}
	asOwner("DROP VIEW " + ident + ".vv")

	// A table the platform paused reads as 1; the audit reports it as
	// paused with the estimate it had (public.blocked_rls_policies, 000187).
	var hasBlocked bool
	if err := pool.QueryRow(ctx, `SELECT to_regclass('public.blocked_rls_policies') IS NOT NULL`).Scan(&hasBlocked); err != nil {
		t.Fatal(err)
	}
	if !hasBlocked {
		mustExec(`CREATE TABLE public.blocked_rls_policies (schema_name text NOT NULL, table_name text NOT NULL, estimate bigint NOT NULL, restored_at timestamptz)`)
		t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DROP TABLE IF EXISTS public.blocked_rls_policies`) })
	}
	if _, err := pool.Exec(ctx, `INSERT INTO public.blocked_rls_policies (schema_name, table_name, estimate) VALUES ($1, 'c8', 383)`, schema); err != nil {
		t.Skipf("blocked_rls_policies has other required columns here: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM public.blocked_rls_policies WHERE schema_name = $1`, schema)
	})
	audit, err = AuditRLS(ctx, pool, schema)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range audit {
		if e.TableName == "c8" && (e.NestedChecksLevel != "paused" || e.NestedChecks != 383) {
			t.Errorf("paused c8: %d %q", e.NestedChecks, e.NestedChecksLevel)
		}
	}
	if _, err := pool.Exec(ctx, `DELETE FROM public.blocked_rls_policies WHERE schema_name = $1`, schema); err != nil {
		t.Fatal(err)
	}

	ConfigureRLSExpansionGuard(RLSExpansionEnforce, nil)
	refused := []string{
		// A new table on top of the chain (E 1 + 2·767).
		"CREATE TABLE c10 (id int); ALTER TABLE c10 ENABLE ROW LEVEL SECURITY; CREATE POLICY p ON c10 USING (EXISTS (SELECT 1 FROM c9 x WHERE x.id = c10.id))",
		// A second reference raises c9 itself.
		"CREATE POLICY q ON c9 USING (EXISTS (SELECT 1 FROM c8 y WHERE y.id = c9.id))",
		// Turning row-level security on makes the existing policies count.
		"CREATE TABLE d (id int); CREATE POLICY p ON d USING (EXISTS (SELECT 1 FROM c9 x WHERE x.id = d.id)); ALTER TABLE d ENABLE ROW LEVEL SECURITY",
		// A view reading the deepest table twice.
		"CREATE VIEW v WITH (security_invoker = true) AS SELECT a.id FROM c9 a JOIN c9 b USING (id)",
		// Dynamic SQL.
		"DO $$ BEGIN EXECUTE 'CREATE POLICY q ON c9 USING (EXISTS (SELECT 1 FROM c8 y WHERE y.id = c9.id))'; END $$",
	}
	for _, sql := range refused {
		err := run(ctx, sql)
		var re *RefusedError
		if !errors.As(err, &re) || !strings.Contains(err.Error(), "nested row-level-security checks") {
			t.Errorf("%s: want the expansion refusal, got %v", sql, err)
		}
	}
	allowed := []string{
		// c9 is already above the limit (767); changes that don't raise it pass.
		"ALTER TABLE c9 ADD COLUMN note text",
		"CREATE INDEX ON c9 (id)",
		"INSERT INTO c0 VALUES (1)",
		// Lowering it passes too.
		"DROP POLICY p ON c9",
		// Below the limit: a table on c7 (E 191 → 383).
		"CREATE TABLE e (id int); ALTER TABLE e ENABLE ROW LEVEL SECURITY; CREATE POLICY p ON e USING (EXISTS (SELECT 1 FROM c7 x WHERE x.id = e.id))",
		// A function in a policy isn't expanded into the query.
		"CREATE FUNCTION f(i int) RETURNS boolean LANGUAGE sql STABLE AS 'SELECT EXISTS (SELECT 1 FROM c9 WHERE id = i)'; " +
			"CREATE TABLE g (id int); ALTER TABLE g ENABLE ROW LEVEL SECURITY; CREATE POLICY p ON g USING (f(id))",
	}
	for _, sql := range allowed {
		if err := run(ctx, sql); err != nil {
			t.Errorf("%s: %v", sql, err)
		}
	}

	// Log mode: nothing refused, the alert names the table.
	var alerted []string
	ConfigureRLSExpansionGuard(RLSExpansionLog, func(_ string, tables []string) { alerted = append(alerted, tables...) })
	if err := run(ctx, refused[0]); err != nil {
		t.Fatalf("log mode: %v", err)
	}
	if len(alerted) != 1 || !strings.HasPrefix(alerted[0], "c10 (") {
		t.Fatalf("alerted = %v", alerted)
	}

	// A database of the project's own: a warning, never a refusal.
	ConfigureRLSExpansionGuard(RLSExpansionEnforce, nil)
	dctx := WithWarnings(WithDedicatedDB(ctx))
	if err := run(dctx, refused[0]); err != nil {
		t.Fatalf("dedicated: %v", err)
	}
	if w := Warnings(dctx); len(w) != 1 || w[0].Table != "c10" || w[0].Estimate != 1+2*767 {
		t.Fatalf("dedicated warnings = %+v", w)
	}
}

// TestRLSPolicyBlocked_DB: a table whose policies were swapped for
// public.rls_policy_blocked() (000187) refuses app reads and writes at
// once, while its owner keeps access.
func TestRLSPolicyBlocked_DB(t *testing.T) {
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
	var installed bool
	if err := pool.QueryRow(ctx, `SELECT to_regprocedure('public.rls_policy_blocked()') IS NOT NULL`).Scan(&installed); err != nil || !installed {
		t.Skipf("public.rls_policy_blocked not installed (migration 000187): %v", err)
	}
	schema := fmt.Sprintf("tenant_rlsblock_%d", os.Getpid())
	ident := pgx.Identifier{schema}.Sanitize()
	owner := pgx.Identifier{schema + "_owner"}.Sanitize()
	reader := pgx.Identifier{schema + "_func"}.Sanitize()
	mustExec := func(q string) {
		t.Helper()
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	for _, q := range []string{"DROP SCHEMA IF EXISTS " + ident + " CASCADE", "DROP ROLE IF EXISTS " + reader, "DROP ROLE IF EXISTS " + owner} {
		mustExec(q)
	}
	mustExec("CREATE ROLE " + owner + " NOLOGIN")
	mustExec("CREATE ROLE " + reader + " NOLOGIN")
	mustExec("CREATE SCHEMA " + ident + " AUTHORIZATION " + owner)
	t.Cleanup(func() {
		for _, q := range []string{"DROP SCHEMA IF EXISTS " + ident + " CASCADE", "DROP OWNED BY " + reader, "DROP OWNED BY " + owner,
			"DROP ROLE IF EXISTS " + reader, "DROP ROLE IF EXISTS " + owner} {
			_, _ = pool.Exec(context.Background(), q)
		}
	})
	mustExec("SET ROLE " + owner + "; CREATE TABLE " + ident + ".t (id int); INSERT INTO " + ident + ".t VALUES (1); " +
		"ALTER TABLE " + ident + ".t ENABLE ROW LEVEL SECURITY; " +
		"CREATE POLICY blocked ON " + ident + ".t USING (public.rls_policy_blocked()) WITH CHECK (public.rls_policy_blocked()); " +
		"GRANT USAGE ON SCHEMA " + ident + " TO " + reader + "; GRANT SELECT, INSERT ON " + ident + ".t TO " + reader + "; RESET ROLE")

	as := func(role, q string) error {
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx) //nolint:errcheck
		if _, err := tx.Exec(ctx, "SET LOCAL ROLE "+role); err != nil {
			t.Fatal(err)
		}
		_, err = tx.Exec(ctx, q)
		return err
	}
	for _, q := range []string{"SELECT * FROM " + ident + ".t", "INSERT INTO " + ident + ".t VALUES (2)"} {
		err := as(reader, q)
		var pe *pgconn.PgError
		if !errors.As(err, &pe) || pe.Code != "54001" || !strings.Contains(pe.Message, "paused") {
			t.Errorf("%s as the app role: want 54001, got %v", q, err)
		}
	}
	if err := as(owner, "SELECT * FROM "+ident+".t"); err != nil {
		t.Errorf("owner read: %v", err)
	}
	// The saved-policy table isn't reachable for runtime roles.
	var canRead bool
	if err := pool.QueryRow(ctx, `SELECT has_table_privilege('eurobase_gateway', 'public.blocked_rls_policies', 'SELECT')`).Scan(&canRead); err == nil && canRead {
		t.Error("eurobase_gateway can read public.blocked_rls_policies")
	}
}

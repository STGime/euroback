package upgradecopy

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/eurobase/euroback/internal/dbprovider"
	"github.com/eurobase/euroback/internal/query"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// The DB tests need two PostgreSQL 16 servers:
//
//   - UPGRADE_COPY_SRC_ADMIN_URL: a superuser on a database built by
//     scripts/db/apply-migrations.sh (the shared cluster's shape and roles);
//   - UPGRADE_COPY_SRC_DEV_URL: eurobase_developer on that database (what
//     Copy and Inspect run as in production);
//   - UPGRADE_COPY_DST_OWNER_URL: eurobase_owner on a second server (a
//     dedicated instance; the test bootstraps it).
//
// UPGRADE_COPY_PG_BIN names the directory of pg_dump / pg_restore (16).
// UPGRADE_COPY_REQUIRE=1 (CI) turns a missing setting into a failure.
// .github/workflows/upgrade-copy.yml runs them.
type testEnv struct {
	admin, dev  *pgxpool.Pool
	dstOwnerURL string
	pgDump      string
	pgRestore   string
}

func setupEnv(t *testing.T) *testEnv {
	t.Helper()
	bail := t.Skipf
	if os.Getenv("UPGRADE_COPY_REQUIRE") == "1" {
		bail = t.Fatalf
	}
	adminURL, devURL, dstURL := os.Getenv("UPGRADE_COPY_SRC_ADMIN_URL"), os.Getenv("UPGRADE_COPY_SRC_DEV_URL"), os.Getenv("UPGRADE_COPY_DST_OWNER_URL")
	if adminURL == "" || devURL == "" || dstURL == "" {
		bail("UPGRADE_COPY_SRC_ADMIN_URL / UPGRADE_COPY_SRC_DEV_URL / UPGRADE_COPY_DST_OWNER_URL not set")
		return nil
	}
	ctx := context.Background()
	e := &testEnv{dstOwnerURL: dstURL, pgDump: "pg_dump", pgRestore: "pg_restore"}
	if dir := os.Getenv("UPGRADE_COPY_PG_BIN"); dir != "" {
		e.pgDump, e.pgRestore = filepath.Join(dir, "pg_dump"), filepath.Join(dir, "pg_restore")
	}
	var err error
	if e.admin, err = pgxpool.New(ctx, adminURL); err != nil {
		t.Fatal(err)
	}
	if e.dev, err = pgxpool.New(ctx, devURL); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.admin.Close(); e.dev.Close() })
	return e
}

// newSourceProject creates a Free project on the shared cluster with
// provision_tenant and returns its id and schema.
func newSourceProject(t *testing.T, e *testEnv) (string, string) {
	t.Helper()
	ctx := context.Background()
	var id string
	if err := e.admin.QueryRow(ctx, `SELECT gen_random_uuid()::text`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	schema := SchemaFor(id)
	run(t, e.admin,
		`SET LOCAL ROLE eurobase_migrator`,
		`INSERT INTO platform_users (id, email) VALUES ('`+id+`', '`+id+`@copy.test')`,
		`INSERT INTO projects (id, owner_id, name, slug, schema_name, s3_bucket, region, plan, status)
		 VALUES ('`+id+`', '`+id+`', 'copy', 'copy-`+id[:8]+`', 'tmp', 'b-`+id[:8]+`', 'fr-par', 'free', 'provisioning')`,
		`SELECT provision_tenant('`+id+`', 'copy', 'free')`,
		`UPDATE projects SET status = 'active' WHERE id = '`+id+`'`,
	)
	t.Cleanup(func() {
		// The schema (and an extension installed in it: extensions are
		// database-wide). Platform rows stay: audit rows are append-only.
		_, _ = e.admin.Exec(context.Background(), `DROP SCHEMA IF EXISTS `+ident(schema)+` CASCADE`)
	})
	return id, schema
}

// exec runs statements in one transaction.
func run(t *testing.T, pool *pgxpool.Pool, stmts ...string) {
	t.Helper()
	ctx := context.Background()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	for _, s := range stmts {
		if _, err := tx.Exec(ctx, s); err != nil {
			t.Fatalf("%v\nstmt: %s", err, s)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
}

func bootstrapTarget(t *testing.T, e *testEnv, projectID string) *pgx.Conn {
	t.Helper()
	ctx := context.Background()
	const pw = "0123456789abcdef0123456789abcdef"
	if _, _, err := dbprovider.BootstrapDedicated(ctx, e.dstOwnerURL, projectID, "copy", pw, pw, nil); err != nil {
		t.Fatalf("bootstrap target: %v", err)
	}
	conn, err := pgx.Connect(ctx, e.dstOwnerURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		s := SchemaFor(projectID)
		_, _ = conn.Exec(context.Background(), `DROP SCHEMA IF EXISTS `+ident(s)+` CASCADE`)
		_, _ = conn.Exec(context.Background(), `DELETE FROM public.eurobase_upgrade_copies WHERE schema_name = $1`, s)
		_, _ = conn.Exec(context.Background(), `DELETE FROM public.tenant_migration_markers WHERE schema_name = $1`, s)
		conn.Close(context.Background())
	})
	return conn
}

func scalar[T any](t *testing.T, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, sql string, args ...any) T {
	t.Helper()
	var v T
	if err := q.QueryRow(context.Background(), sql, args...).Scan(&v); err != nil {
		t.Fatalf("%v\nquery: %s", err, sql)
	}
	return v
}

func TestCopy_DB(t *testing.T) {
	e := setupEnv(t)
	ctx := context.Background()
	id, s := newSourceProject(t, e)
	q := func(name string) string { return qualified(s, name) }
	ddl := ident(s + "_ddl")
	user := "11111111-2222-3333-4444-555555555555"

	run(t, e.admin,
		// An extension in the project's schema.
		`CREATE EXTENSION citext WITH SCHEMA `+ident(s),
		// System-table rows (the system tables are the migrator's).
		`SET LOCAL ROLE eurobase_migrator`,
		`INSERT INTO `+q("users")+` (id, email, password_hash) VALUES ('`+user+`', 'a@copy.test', '$2a$12$not.a.real.hash')`,
		`INSERT INTO `+q("user_identities")+` (user_id, provider, provider_user_id) VALUES ('`+user+`', 'google', 'g1')`,
		`INSERT INTO `+q("refresh_tokens")+` (user_id, token_hash, expires_at) VALUES ('`+user+`', 'h1', now() + interval '1 day')`,
		`INSERT INTO `+q("vault_secrets")+` (name, secret, nonce, key_version) VALUES ('k', '\x01', '\x02', 1)`,
		`INSERT INTO `+q("storage_objects")+` (key, size_bytes, uploaded_by) VALUES ('a/b.txt', 3, '`+user+`')`,
		// The DDL login keeper's grant (tenantlogin): _ddl may reference users.
		`GRANT REFERENCES ON `+q("users")+` TO `+ddl,
		`INSERT INTO public.tenant_migrations (project_id, version, name, sql, checksum) VALUES
		    ('`+id+`', 1, 'one', 'select 1', 'c1'), ('`+id+`', 2, 'two', 'select 2', 'c2')`,
		// The project's own objects, as tenant migrations create them.
		`SET LOCAL ROLE `+ddl,
		`CREATE TYPE `+q("mood")+` AS ENUM ('ok', 'meh')`,
		`CREATE DOMAIN `+q("positive")+` AS int CHECK (VALUE > 0)`,
		`CREATE TABLE `+q("profiles")+` (
		    id serial PRIMARY KEY,
		    user_id uuid REFERENCES `+q("users")+`(id) ON DELETE CASCADE,
		    mood `+q("mood")+`,
		    score `+q("positive")+`,
		    name text NOT NULL,
		    name_upper text GENERATED ALWAYS AS (upper(name)) STORED,
		    fingerprint bytea DEFAULT ext_pgcrypto.digest('x', 'sha256'),
		    created_at timestamptz DEFAULT now())`,
		`ALTER TABLE `+q("profiles")+` ENABLE ROW LEVEL SECURITY`,
		`CREATE POLICY own ON `+q("profiles")+` USING (user_id = `+q("auth_uid")+`())`,
		`CREATE TABLE `+q("items")+` (id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY, profile_id int REFERENCES `+q("profiles")+`(id), title text)`,
		`CREATE INDEX items_title ON `+q("items")+` (lower(title))`,
		`COMMENT ON TABLE `+q("items")+` IS 'things'`,
		`CREATE FUNCTION `+q("touch")+`() RETURNS trigger LANGUAGE plpgsql AS $f$BEGIN NEW.title := coalesce(NEW.title, 'untitled'); RETURN NEW; END$f$`,
		`CREATE TRIGGER items_touch BEFORE INSERT ON `+q("items")+` FOR EACH ROW EXECUTE FUNCTION `+q("touch")+`()`,
		`CREATE FUNCTION `+q("count_items")+`() RETURNS bigint LANGUAGE sql STABLE AS 'SELECT count(*) FROM `+s+`.items'`,
		`CREATE VIEW `+q("profile_names")+` WITH (security_invoker = true) AS SELECT id, name FROM `+q("profiles"),
		`CREATE TABLE `+q("forced")+` (id int PRIMARY KEY, note text)`,
		`INSERT INTO `+q("forced")+` VALUES (1, 'a'), (2, 'b')`,
		`ALTER TABLE `+q("forced")+` ENABLE ROW LEVEL SECURITY`,
		`ALTER TABLE `+q("forced")+` FORCE ROW LEVEL SECURITY`,
		`CREATE POLICY nobody ON `+q("forced")+` USING (false)`,
		`CREATE TABLE `+q("events")+` (id int, at date) PARTITION BY RANGE (at)`,
		`CREATE TABLE `+q("events_2026")+` PARTITION OF `+q("events")+` FOR VALUES FROM ('2026-01-01') TO ('2027-01-01')`,
		`INSERT INTO `+q("events")+` VALUES (1, '2026-03-01'), (2, '2026-04-01'), (3, '2026-05-01')`,
		`CREATE TABLE `+q("tags")+` (name `+q("citext")+` PRIMARY KEY)`,
		`INSERT INTO `+q("tags")+` VALUES ('Go'), ('SQL')`,
		`INSERT INTO `+q("profiles")+` (user_id, mood, score, name) VALUES ('`+user+`', 'ok', 5, 'ann'), (NULL, 'meh', 1, 'bob')`,
		`INSERT INTO `+q("items")+` (profile_id, title) VALUES (1, 'x'), (2, NULL)`,
		// A table end users may only read, but whose name they may change.
		`REVOKE INSERT, UPDATE, DELETE ON `+q("profiles")+` FROM eurobase_gateway`,
		`GRANT UPDATE (name) ON `+q("profiles")+` TO eurobase_gateway`,
		// A sequence ahead of the rows.
		`SELECT nextval('`+s+`.profiles_id_seq') FROM generate_series(1, 5)`,
	)

	rep, err := Inspect(ctx, e.dev, s, InspectOptions{LimitBytes: 25 << 30})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Blocking() {
		t.Fatalf("Inspect blocks a clean project: %+v", rep.Findings)
	}
	if strings.Join(rep.Extensions, ",") != "citext" {
		t.Errorf("Inspect extensions = %v, want [citext]", rep.Extensions)
	}

	dconn := bootstrapTarget(t, e, id)
	srcSeq := scalar[int64](t, e.admin, `SELECT last_value FROM `+q("profiles_id_seq"))

	res, err := Copy(ctx, Source{Pool: e.dev, PgDump: e.pgDump}, Target{OwnerDSN: e.dstOwnerURL, PgRestore: e.pgRestore},
		Options{ProjectID: id, DisplayName: "copy", TempDir: t.TempDir()})
	if err != nil {
		t.Fatalf("Copy: %v", err)
	}
	if res.Markers != 2 {
		t.Errorf("markers = %d, want 2", res.Markers)
	}
	// The source is unchanged since the copy (FORCE tables included) …
	if err := SourceUnchanged(ctx, Source{Pool: e.dev}, id, res); err != nil {
		t.Errorf("SourceUnchanged right after the copy: %v", err)
	}
	// … until something writes to it (the row is removed again).
	itemsSeq := scalar[int64](t, e.admin, `SELECT last_value FROM `+q("items_id_seq"))
	run(t, e.admin, `INSERT INTO `+q("items")+` (title) VALUES ('recheck')`)
	if err := SourceUnchanged(ctx, Source{Pool: e.dev}, id, res); !errors.Is(err, ErrSourceChanged) || !strings.Contains(err.Error(), "items") {
		t.Errorf("SourceUnchanged after an update = %v, want ErrSourceChanged naming items", err)
	}
	run(t, e.admin, `DELETE FROM `+q("items")+` WHERE title = 'recheck'`,
		`SELECT setval('`+q("items_id_seq")+`', `+itoa(itemsSeq)+`, true)`)

	// Rows.
	for table, want := range map[string]int64{
		"users": 1, "user_identities": 1, "refresh_tokens": 1, "vault_secrets": 1, "storage_objects": 1,
		"profiles": 2, "items": 2, "events": 3, "tags": 2, "todos": 3,
	} {
		if got := scalar[int64](t, dconn, `SELECT count(*) FROM `+q(table)); got != want {
			t.Errorf("%s: %d rows on the target, want %d", table, got, want)
		}
	}
	// FORCE ROW LEVEL SECURITY applies to the (non-superuser) owner too:
	// its policy hides every row, so count with FORCE off, rolled back.
	if got := scalar[int64](t, dconn, `SELECT count(*) FROM `+q("forced")); got != 0 {
		t.Errorf("forced: the owner sees %d rows through FORCE, want 0", got)
	}
	ftx, err := dconn.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ftx.Exec(ctx, `ALTER TABLE `+q("forced")+` NO FORCE ROW LEVEL SECURITY`); err != nil {
		t.Fatal(err)
	}
	if got := scalar[int64](t, ftx, `SELECT count(*) FROM `+q("forced")); got != 2 {
		t.Errorf("forced: %d rows on the target, want 2", got)
	}
	_ = ftx.Rollback(ctx)
	// Sequences continue where the source was; identity too.
	if got := scalar[int64](t, dconn, `SELECT nextval('`+s+`.profiles_id_seq')`); got != srcSeq+1 {
		t.Errorf("profiles_id_seq nextval = %d, want %d", got, srcSeq+1)
	}
	// Triggers, generated columns, defaults (pgcrypto through ext_pgcrypto,
	// #1086), functions, views, the extension's type.
	if got := scalar[string](t, dconn, `INSERT INTO `+q("items")+` (profile_id) VALUES (1) RETURNING title`); got != "untitled" {
		t.Errorf("trigger: title = %q", got)
	}
	if got := scalar[string](t, dconn, `SELECT name_upper FROM `+q("profiles")+` WHERE name = 'ann'`); got != "ANN" {
		t.Errorf("generated column = %q", got)
	}
	if got := scalar[bool](t, dconn, `INSERT INTO `+q("profiles")+` (name) VALUES ('cy') RETURNING fingerprint IS NOT NULL`); !got {
		t.Error("pgcrypto default didn't apply")
	}
	if got := scalar[int64](t, dconn, `SELECT `+q("count_items")+`()`); got != 3 {
		t.Errorf("count_items() = %d", got)
	}
	if got := scalar[int64](t, dconn, `SELECT count(*) FROM `+q("tags")+` WHERE name OPERATOR(`+ident(s)+`.=) 'go'`); got != 1 {
		t.Errorf("citext lookup = %d", got)
	}
	if got := scalar[bool](t, dconn, `SELECT relforcerowsecurity FROM pg_class WHERE oid = $1::regclass`, q("forced")); !got {
		t.Error("forced lost FORCE ROW LEVEL SECURITY")
	}
	// Roles: the source's rights for the SDK role (the REVOKE and the
	// column grant above) and the function role; the read-only role
	// only reads.
	for _, c := range []struct {
		role, table, priv string
		want              bool
	}{
		{"eurobase_gateway", "profiles", "SELECT", true}, {"eurobase_gateway", "profiles", "INSERT", false},
		{"eurobase_gateway", "profiles", "UPDATE", false}, {"eurobase_gateway", "items", "INSERT", true},
		{s + "_func", "profiles", "SELECT", true}, {s + "_func", "profiles", "INSERT", true},
		{"eurobase_readonly", "profiles", "SELECT", true}, {"eurobase_readonly", "profiles", "INSERT", false},
	} {
		if got := scalar[bool](t, dconn, `SELECT has_table_privilege($1, $2, $3)`, c.role, q(c.table), c.priv); got != c.want {
			t.Errorf("%s %s on %s = %t, want %t", c.role, c.priv, c.table, got, c.want)
		}
	}
	if got := scalar[bool](t, dconn, `SELECT has_column_privilege('eurobase_gateway', $1, 'name', 'UPDATE')`, q("profiles")); !got {
		t.Error("eurobase_gateway lost UPDATE (name) on profiles")
	}
	if got := scalar[int64](t, dconn, `SELECT count(*) FROM public.tenant_migration_markers WHERE schema_name = $1`, s); got != 2 {
		t.Errorf("markers on the target = %d", got)
	}
	// Nothing changed on the source.
	if got := scalar[bool](t, e.admin, `SELECT relforcerowsecurity FROM pg_class WHERE oid = $1::regclass`, q("forced")); !got {
		t.Error("source table lost FORCE ROW LEVEL SECURITY")
	}

	// Verify notices a changed row and a changed right on the target.
	stx, err := e.dev.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
	if err != nil {
		t.Fatal(err)
	}
	if err := applySettings(ctx, stx, "SET LOCAL search_path = pg_catalog, pg_temp", "SET LOCAL row_security = off"); err != nil {
		t.Fatal(err)
	}
	plan, err := readSource(ctx, stx, s, id)
	_ = stx.Rollback(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// The target gained an items row above; take it out so only the
	// tampering below differs.
	for _, stmt := range []string{
		`DELETE FROM ` + q("items") + ` WHERE id > 2`,
		`DELETE FROM ` + q("profiles") + ` WHERE name = 'cy'`,
		`SELECT setval('` + s + `.profiles_id_seq', ` + itoa(srcSeq) + `, true)`,
		`SELECT setval('` + s + `.items_id_seq', 2, true)`,
	} {
		if _, err := dconn.Exec(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	if err := verify(ctx, dconn, s, plan, res); err != nil {
		t.Fatalf("verify right after the copy: %v", err)
	}
	if _, err := dconn.Exec(ctx, `UPDATE `+q("items")+` SET title = 'changed' WHERE id = 1;
		GRANT INSERT ON `+q("profiles")+` TO eurobase_gateway`); err != nil {
		t.Fatal(err)
	}
	err = verify(ctx, dconn, s, plan, res)
	if !errors.Is(err, ErrVerify) || !strings.Contains(err.Error(), "table items") || !strings.Contains(err.Error(), "right only on the target: profiles") {
		t.Fatalf("verify after tampering: %v", err)
	}

	// A second Copy refuses: the target holds the finished copy.
	_, err = Copy(ctx, Source{Pool: e.dev, PgDump: e.pgDump}, Target{OwnerDSN: e.dstOwnerURL, PgRestore: e.pgRestore},
		Options{ProjectID: id, TempDir: t.TempDir()})
	if !errors.Is(err, ErrAlreadyCopied) {
		t.Fatalf("second Copy: err = %v, want ErrAlreadyCopied", err)
	}
}

// An unfinished Copy is started over; a target schema with someone
// else's data is never touched.
func TestCopy_TargetGuard_DB(t *testing.T) {
	e := setupEnv(t)
	ctx := context.Background()
	id, s := newSourceProject(t, e)
	dconn := bootstrapTarget(t, e, id)

	// Data the copy didn't put there.
	if _, err := dconn.Exec(ctx, `INSERT INTO `+qualified(s, "users")+` (email) VALUES ('live@copy.test')`); err != nil {
		t.Fatal(err)
	}
	_, err := Copy(ctx, Source{Pool: e.dev, PgDump: e.pgDump}, Target{OwnerDSN: e.dstOwnerURL, PgRestore: e.pgRestore},
		Options{ProjectID: id, TempDir: t.TempDir()})
	if !errors.Is(err, ErrTargetNotEmpty) {
		t.Fatalf("err = %v, want ErrTargetNotEmpty", err)
	}
	if got := scalar[int64](t, dconn, `SELECT count(*) FROM `+qualified(s, "users")); got != 1 {
		t.Fatalf("the target's users = %d, want 1 (left alone)", got)
	}

	// An unfinished copy of this project that started before that row
	// was written: traffic reached the target since, so no restart.
	if _, err := dconn.Exec(ctx, `INSERT INTO public.eurobase_upgrade_copies (schema_name, project_id, started_at) VALUES ($1, $2, now() - interval '1 hour')`, s, id); err != nil {
		t.Fatal(err)
	}
	_, err = Copy(ctx, Source{Pool: e.dev, PgDump: e.pgDump}, Target{OwnerDSN: e.dstOwnerURL, PgRestore: e.pgRestore},
		Options{ProjectID: id, TempDir: t.TempDir()})
	if !errors.Is(err, ErrTargetNotEmpty) {
		t.Fatalf("restart over newer writes: err = %v, want ErrTargetNotEmpty", err)
	}
	// Started after the row: the row is the earlier attempt's, start over.
	if _, err := dconn.Exec(ctx, `UPDATE public.eurobase_upgrade_copies SET started_at = now() WHERE schema_name = $1`, s); err != nil {
		t.Fatal(err)
	}
	if _, err := Copy(ctx, Source{Pool: e.dev, PgDump: e.pgDump}, Target{OwnerDSN: e.dstOwnerURL, PgRestore: e.pgRestore},
		Options{ProjectID: id, TempDir: t.TempDir()}); err != nil {
		t.Fatalf("Copy over an unfinished copy: %v", err)
	}
	if got := scalar[int64](t, dconn, `SELECT count(*) FROM `+qualified(s, "users")); got != 0 {
		t.Fatalf("the target's users = %d, want 0 (the source's)", got)
	}
}

func TestInspect_Blocking_DB(t *testing.T) {
	e := setupEnv(t)
	ctx := context.Background()
	_, s := newSourceProject(t, e)
	q := func(name string) string { return qualified(s, name) }
	ddl := ident(s + "_ddl")
	run(t, e.admin,
		`CREATE FUNCTION public.copytest_helper() RETURNS int LANGUAGE sql AS 'SELECT 1'`,
		`GRANT EXECUTE ON FUNCTION public.copytest_helper() TO PUBLIC`,
		`SET LOCAL ROLE eurobase_migrator`,
		`INSERT INTO `+q("vault_secrets")+` (name, secret, nonce, key_version) VALUES ('old', '\x01', '\x02', 0)`,
		`CREATE FUNCTION `+q("on_user")+`() RETURNS trigger LANGUAGE plpgsql AS $f$BEGIN RETURN NEW; END$f$`,
		`CREATE TRIGGER on_user AFTER INSERT ON `+q("users")+` FOR EACH ROW EXECUTE FUNCTION `+q("on_user")+`()`,
		`CREATE POLICY extra ON `+q("users")+` USING (true)`,
		`ALTER TABLE `+q("users")+` ADD COLUMN nickname text`,
		`SET LOCAL ROLE `+ddl,
		`CREATE TABLE `+q("t")+` (id int DEFAULT public.copytest_helper())`,
		`ALTER TABLE `+q("t")+` ENABLE ROW LEVEL SECURITY`,
		`CREATE POLICY ddl_only ON `+q("t")+` TO `+ddl+` USING (true)`,
		`CREATE FUNCTION `+q("sneaky")+`() RETURNS void LANGUAGE plpgsql AS $f$BEGIN EXECUTE 'SET ROLE eurobase_migrator'; END$f$`,
		`CREATE FUNCTION `+q("definer")+`() RETURNS int LANGUAGE sql SECURITY DEFINER AS 'SELECT 1'`,
		`CREATE FUNCTION `+q("calls_public")+`() RETURNS int LANGUAGE plpgsql AS $f$BEGIN RETURN public.copytest_helper() + public.is_service_role()::int; END$f$`,
		`CREATE TABLE `+q("blobs")+` (id int, data oid)`,
	)
	t.Cleanup(func() {
		_, _ = e.admin.Exec(context.Background(), `DROP SCHEMA IF EXISTS `+ident(s)+` CASCADE; DROP FUNCTION IF EXISTS public.copytest_helper()`)
	})

	rep, err := Inspect(ctx, e.dev, s, InspectOptions{LimitBytes: 1})
	if err != nil {
		t.Fatal(err)
	}
	codes := map[string]bool{}
	for _, f := range rep.Findings {
		codes[f.Code+"/"+map[bool]string{true: "block", false: "warn"}[f.Blocking]] = true
	}
	for _, want := range []string{
		"size/block", "dependency/block", "policy_role/block", "function_role/block",
		"vault_legacy_key/block", "system_trigger/block", "system_policy/warn", "owner_rights/warn",
		"system_column/block", "large_object/warn", "body_reference/warn",
	} {
		if !codes[want] {
			t.Errorf("missing finding %s; got %+v", want, rep.Findings)
		}
	}
}

func TestCheckProject_DB(t *testing.T) {
	e := setupEnv(t)
	ctx := context.Background()
	id, _ := newSourceProject(t, e)

	fs, err := CheckProject(ctx, e.dev, id, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(fs) != 0 {
		t.Fatalf("an active Free project: findings %+v", fs)
	}

	run(t, e.admin,
		`SET LOCAL ROLE eurobase_migrator`,
		`UPDATE projects SET maintenance_mode = true WHERE id = '`+id+`'`,
		`INSERT INTO export_requests (project_id, requested_by, status) VALUES ('`+id+`', '`+id+`', 'running')`,
	)
	fs, err = CheckProject(ctx, e.dev, id, "")
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, f := range fs {
		got[f.Code] = f.Blocking
	}
	if !got["maintenance"] || !got["export_running"] {
		t.Fatalf("findings %+v, want maintenance and export_running blocking", fs)
	}

	// At the freeze the upgrade asks: its own maintenance mode and new
	// database don't count; the export still does.
	var upgradeID string
	if err := e.admin.QueryRow(ctx, `
WITH db AS (
    INSERT INTO project_databases (project_id, provider, provider_instance_id, host, port, database_name, username, password_ciphertext, password_nonce, state)
    VALUES ($1, 'scaleway', 'i-`+id[:8]+`', 'h', 5432, 'rdb', 'eurobase_owner', '\x00', '\x00', 'active') RETURNING id)
INSERT INTO project_upgrades (project_id, from_plan, to_plan, state, project_database_id)
SELECT $1, 'free', 'pro_plus', 'copying', id FROM db RETURNING id::text`, id).Scan(&upgradeID); err != nil {
		t.Fatal(err)
	}
	fs, err = CheckProject(ctx, e.dev, id, upgradeID)
	if err != nil {
		t.Fatal(err)
	}
	got = map[string]bool{}
	for _, f := range fs {
		got[f.Code] = true
	}
	if got["maintenance"] || got["has_database"] || got["upgrade_running"] || !got["export_running"] {
		t.Fatalf("at the freeze: findings %+v, want only export_running", fs)
	}
	// Without the upgrade id the new database blocks.
	fs, _ = CheckProject(ctx, e.dev, id, "")
	got = map[string]bool{}
	for _, f := range fs {
		got[f.Code] = true
	}
	if !got["has_database"] || !got["upgrade_running"] {
		t.Fatalf("without the upgrade: findings %+v, want has_database and upgrade_running", fs)
	}

	if _, err := CheckProject(ctx, e.dev, "00000000-0000-4000-8000-000000000000", ""); !errors.Is(err, ErrProjectNotFound) {
		t.Fatalf("unknown project: err = %v", err)
	}
}

// systemShapeSQL describes the system tables ($2) of schema $1 (also $3,
// as text): columns,
// constraints, indexes, policies and row-level security, with the schema
// name replaced, so the shared cluster's provisioning and the dedicated
// bootstrap can be compared line by line.
const systemShapeSQL = `
SELECT replace(line, $3::text, 'S') FROM (
    SELECT 'column ' || c.relname || '.' || a.attname || ' ' || format_type(a.atttypid, a.atttypmod)
           || ' notnull=' || a.attnotnull::text || ' default=' || COALESCE(pg_get_expr(d.adbin, d.adrelid), '') AS line
      FROM pg_attribute a JOIN pg_class c ON c.oid = a.attrelid
      LEFT JOIN pg_attrdef d ON d.adrelid = a.attrelid AND d.adnum = a.attnum
     WHERE c.relnamespace = $1::regnamespace AND c.relname = ANY($2) AND a.attnum > 0 AND NOT a.attisdropped
    UNION ALL
    SELECT 'constraint ' || c.relname || ' ' || pg_get_constraintdef(k.oid)
      FROM pg_constraint k JOIN pg_class c ON c.oid = k.conrelid
     WHERE c.relnamespace = $1::regnamespace AND c.relname = ANY($2)
    UNION ALL
    SELECT 'index ' || pg_get_indexdef(x.indexrelid)
      FROM pg_index x JOIN pg_class c ON c.oid = x.indrelid
     WHERE c.relnamespace = $1::regnamespace AND c.relname = ANY($2)
    UNION ALL
    SELECT 'policy ' || c.relname || '.' || p.polname || ' ' || p.polcmd::text || ' '
           || COALESCE(pg_get_expr(p.polqual, p.polrelid), '') || ' | ' || COALESCE(pg_get_expr(p.polwithcheck, p.polrelid), '')
      FROM pg_policy p JOIN pg_class c ON c.oid = p.polrelid
     WHERE c.relnamespace = $1::regnamespace AND c.relname = ANY($2)
    UNION ALL
    SELECT 'rls ' || relname || ' ' || relrowsecurity::text || ' ' || relforcerowsecurity::text
      FROM pg_class WHERE relnamespace = $1::regnamespace AND relname = ANY($2)
) s ORDER BY 1`

// The system tables a project gets on the shared cluster and on a
// database of its own must have the same shape: Copy moves their rows
// column by column, and the platform's code runs the same statements on
// both (a column missing on one side breaks that feature there).
func TestSystemTableParity_DB(t *testing.T) {
	e := setupEnv(t)
	ctx := context.Background()
	id, s := newSourceProject(t, e)
	dconn := bootstrapTarget(t, e, id)
	system := query.TenantSystemTables()

	shape := func(q interface {
		Query(context.Context, string, ...any) (pgx.Rows, error)
	}) []string {
		rows, err := q.Query(ctx, `SET search_path = pg_catalog`)
		if err == nil {
			rows.Close()
		}
		rows, err = q.Query(ctx, systemShapeSQL, s, system, s)
		if err != nil {
			t.Fatal(err)
		}
		out, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	conn, err := e.admin.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	sharedShape, dedicatedShape := shape(conn), shape(dconn)
	onlyShared, onlyDedicated := diff(sharedShape, dedicatedShape)
	// Inspect's list of system-table columns matches both.
	var cols []string
	for _, l := range sharedShape {
		if strings.HasPrefix(l, "column ") {
			cols = append(cols, strings.Fields(l)[1])
		}
	}
	var want []string
	for tbl, cs := range systemColumns {
		for _, c := range cs {
			want = append(want, tbl+"."+c)
		}
	}
	if a, b := diff(cols, want); len(a)+len(b) > 0 {
		t.Errorf("systemColumns is out of date: in the schema only %v, in the list only %v", a, b)
	}
	for _, l := range onlyShared {
		t.Errorf("only on the shared cluster: %s", l)
	}
	for _, l := range onlyDedicated {
		t.Errorf("only on a database of its own: %s", l)
	}
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

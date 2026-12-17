package upgradecopy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/eurobase/euroback/internal/dbprovider"
	"github.com/eurobase/euroback/internal/query"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Source is the shared cluster.
type Source struct {
	// Pool must read every table of the tenant schema with row-level
	// security off and may switch FORCE ROW LEVEL SECURITY off inside a
	// transaction it rolls back: the developer pool (eurobase_developer,
	// as the compliance export reads). pg_dump logs in with its settings.
	Pool *pgxpool.Pool
	// PgDump is the pg_dump binary ("pg_dump" from PATH when empty). Its
	// major version must be the server's or newer, and no newer than the
	// target's pg_restore.
	PgDump string
}

// Target is the project's new database.
type Target struct {
	// OwnerDSN logs in as the instance owner (eurobase_owner).
	OwnerDSN string
	// PgRestore is the pg_restore binary ("pg_restore" when empty).
	PgRestore string
}

// Options for Copy.
type Options struct {
	ProjectID string
	// DisplayName is passed to provision_tenant on the target.
	DisplayName string
	// TempDir holds the dump while it is restored (os.TempDir when
	// empty). The dump is schema only.
	TempDir string
	Logger  *slog.Logger
}

// TableResult is one table's copy.
type TableResult struct {
	Table  string `json:"table"`
	Rows   int64  `json:"rows"`
	System bool   `json:"system"`
	// Checksum of the rows on the source (see hashSQL); Verify computes
	// it again on the target.
	Checksum string `json:"checksum"`
}

// Result of a finished Copy.
type Result struct {
	Schema     string        `json:"schema"`
	Tables     []TableResult `json:"tables"`
	Sequences  int           `json:"sequences"`
	Markers    int           `json:"markers"`
	Extensions []string      `json:"extensions"`
	Duration   time.Duration `json:"duration"`
}

var (
	// ErrTargetNotEmpty: the target schema holds data Copy didn't put
	// there. Copy never overwrites it.
	ErrTargetNotEmpty = errors.New("upgradecopy: the target schema already holds data")
	// ErrAlreadyCopied: a finished Copy of this project is on the target.
	ErrAlreadyCopied = errors.New("upgradecopy: the project was already copied to the target")
	// ErrVerify: the copy doesn't match the source.
	ErrVerify = errors.New("upgradecopy: the copy doesn't match the source")
	// ErrCopyRunning: another Copy of this project holds the target.
	ErrCopyRunning = errors.New("upgradecopy: another copy of this project is running on the target")
)

// pgDumpLockWait bounds pg_dump's wait for each table lock.
var pgDumpLockWait = 30 * time.Second

// Copy copies the project's tenant schema from the shared cluster to the
// target instance, then verifies it (see the package doc). The source
// must be frozen for writes while it runs. Nothing on the shared cluster
// is changed: the one write, switching FORCE ROW LEVEL SECURITY off to
// read such a table, is rolled back.
//
// A failed Copy leaves the target's schema half filled and marked
// unfinished; Copy run again for the same project starts it over.
func Copy(ctx context.Context, src Source, dst Target, opts Options) (*Result, error) {
	start := time.Now()
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	schema := SchemaFor(opts.ProjectID)
	if !schemaNameRE.MatchString(schema) {
		return nil, fmt.Errorf("upgradecopy: unexpected project id %q", opts.ProjectID)
	}
	logger = logger.With("project_id", opts.ProjectID, "schema", schema)

	// ── Source snapshot ──────────────────────────────────────────────
	sconn, err := src.Pool.Acquire(ctx)
	if err != nil {
		return nil, fmt.Errorf("upgradecopy: source: %w", err)
	}
	defer func() {
		if sconn != nil {
			sconn.Release()
		}
	}()
	stx, err := sconn.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
	if err != nil {
		return nil, fmt.Errorf("upgradecopy: source: begin: %w", err)
	}
	defer stx.Rollback(context.WithoutCancel(ctx)) //nolint:errcheck
	for _, s := range []string{
		"SET LOCAL search_path = pg_catalog, pg_temp",
		"SET LOCAL row_security = off",
		// Read tables and sequences with these privileges, never a view
		// or foreign table under a table's name.
		"SET LOCAL restrict_nonsystem_relation_kind = 'view, foreign-table'",
		"SET LOCAL statement_timeout = '30min'",
		// Idle while pg_dump and the pre-data restore run; bounded so a
		// vanished worker doesn't hold the snapshot for long.
		"SET LOCAL idle_in_transaction_session_timeout = '30min'",
	} {
		if _, err := stx.Exec(ctx, s); err != nil {
			return nil, fmt.Errorf("upgradecopy: source: %w", err)
		}
	}
	if err := applySettings(ctx, stx); err != nil {
		return nil, fmt.Errorf("upgradecopy: source: %w", err)
	}
	// pg_export_snapshot must come from the top-level transaction, before
	// any savepoint.
	var snapshot string
	if err := stx.QueryRow(ctx, `SELECT pg_export_snapshot()`).Scan(&snapshot); err != nil {
		return nil, fmt.Errorf("upgradecopy: export snapshot: %w", err)
	}
	plan, err := readSource(ctx, stx, schema, opts.ProjectID)
	if err != nil {
		return nil, err
	}

	// ── Schema dump (same snapshot) ──────────────────────────────────
	dir, err := os.MkdirTemp(opts.TempDir, "upgradecopy-")
	if err != nil {
		return nil, fmt.Errorf("upgradecopy: temp dir: %w", err)
	}
	defer os.RemoveAll(dir) //nolint:errcheck
	dumpFile := filepath.Join(dir, "schema.dump")
	if err := runPgDump(ctx, src, schema, snapshot, plan.systemTables, dumpFile); err != nil {
		return nil, err
	}
	listFile := filepath.Join(dir, "restore.list")
	if err := writeRestoreList(ctx, dst, dumpFile, listFile, schema, logger); err != nil {
		return nil, err
	}

	// ── Target ───────────────────────────────────────────────────────
	dcfg, err := pgx.ParseConfig(dst.OwnerDSN)
	if err != nil {
		return nil, fmt.Errorf("upgradecopy: target DSN: %w", err)
	}
	dconn, err := pgx.ConnectConfig(ctx, dcfg)
	if err != nil {
		return nil, fmt.Errorf("upgradecopy: target: %w", err)
	}
	defer dconn.Close(context.WithoutCancel(ctx)) //nolint:errcheck

	// One Copy per project on the target at a time (released when the
	// connection closes).
	var locked bool
	if err := dconn.QueryRow(ctx, `SELECT pg_try_advisory_lock(hashtextextended('eurobase-upgrade-copy:' || $1, 0))`, schema).Scan(&locked); err != nil {
		return nil, fmt.Errorf("upgradecopy: target lock: %w", err)
	}
	if !locked {
		return nil, ErrCopyRunning
	}

	if err := resetTarget(ctx, dconn, schema, opts, plan.extensions); err != nil {
		return nil, err
	}
	logger.Info("upgradecopy: target schema reset", "extensions", plan.extensions)

	if err := runPgRestore(ctx, dst, dcfg, dumpFile, listFile, "pre-data"); err != nil {
		return nil, err
	}

	res := &Result{Schema: schema, Extensions: plan.extensions}
	if err := copyData(ctx, stx, dconn, schema, plan, res); err != nil {
		return nil, err
	}
	logger.Info("upgradecopy: rows copied", "tables", len(res.Tables))
	// Everything Verify needs from the source is read: let the snapshot go
	// before the post-data restore (index and constraint builds).
	if err := stx.Rollback(ctx); err != nil {
		return nil, fmt.Errorf("upgradecopy: source: end snapshot: %w", err)
	}
	sconn.Release()
	sconn = nil

	if err := runPgRestore(ctx, dst, dcfg, dumpFile, listFile, "post-data"); err != nil {
		return nil, err
	}

	// The function role's privileges on the restored objects, and the
	// read-only role's lockdown, as for a project born on its own
	// database (the schema was dropped and created again).
	if err := dbprovider.EnsureFuncRole(ctx, dconn, schema); err != nil {
		return nil, fmt.Errorf("upgradecopy: function role: %w", err)
	}
	if err := dbprovider.LockdownReadonlyGrants(ctx, dst.OwnerDSN, schema, logger); err != nil {
		return nil, fmt.Errorf("upgradecopy: read-only grants: %w", err)
	}
	// The source's rights for the SDK role, the function role and PUBLIC.
	if err := applyPrivileges(ctx, dconn, schema, plan); err != nil {
		return nil, err
	}

	if err := verify(ctx, dconn, schema, plan, res); err != nil {
		return nil, err
	}
	if _, err := dconn.Exec(ctx,
		`UPDATE public.eurobase_upgrade_copies SET finished_at = now() WHERE schema_name = $1`, schema); err != nil {
		return nil, fmt.Errorf("upgradecopy: mark finished: %w", err)
	}
	res.Duration = time.Since(start)
	logger.Info("upgradecopy: done", "tables", len(res.Tables), "sequences", res.Sequences,
		"markers", res.Markers, "duration", res.Duration)
	return res, nil
}

// sourcePlan is what Copy reads from the source snapshot before copying.
type sourcePlan struct {
	systemTables []string
	tables       []sourceTable
	sequences    []sequenceValue
	extensions   []string
	markers      []marker
	// For Verify, read in the snapshot.
	inventory       []string
	columnTypes     map[string]string
	privileges      []string
	columnACLTables []string
	bootstrapBodies []string
}

type sourceTable struct {
	name    string
	columns []string
	forced  bool
	system  bool
}

type sequenceValue struct {
	name      string
	lastValue int64
	isCalled  bool
}

type marker struct {
	version  int64
	checksum string
}

func readSource(ctx context.Context, tx pgx.Tx, schema, projectID string) (*sourcePlan, error) {
	p := &sourcePlan{systemTables: query.TenantSystemTables()}
	isSystem := map[string]bool{}
	for _, t := range p.systemTables {
		isSystem[t] = true
	}

	var exists bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_namespace WHERE nspname = $1)`, schema).Scan(&exists); err != nil {
		return nil, fmt.Errorf("upgradecopy: source: %w", err)
	}
	if !exists {
		return nil, fmt.Errorf("upgradecopy: source schema %s doesn't exist", schema)
	}

	// Ordinary tables and partitions (a partitioned parent holds no rows
	// of its own), minus the rows of extension-owned tables.
	rows, err := tx.Query(ctx, `
SELECT c.relname, c.relforcerowsecurity,
       ARRAY(SELECT a.attname::text FROM pg_attribute a
              WHERE a.attrelid = c.oid AND a.attnum > 0 AND NOT a.attisdropped AND a.attgenerated = ''
              ORDER BY a.attnum)
  FROM pg_class c
 WHERE c.relnamespace = $1::regnamespace AND c.relkind = 'r'
   AND NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.classid = 'pg_class'::regclass AND d.objid = c.oid AND d.deptype = 'e')
 ORDER BY c.relname`, schema)
	if err != nil {
		return nil, fmt.Errorf("upgradecopy: source tables: %w", err)
	}
	for rows.Next() {
		var t sourceTable
		if err := rows.Scan(&t.name, &t.forced, &t.columns); err != nil {
			rows.Close()
			return nil, fmt.Errorf("upgradecopy: source tables: %w", err)
		}
		t.system = isSystem[t.name]
		p.tables = append(p.tables, t)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("upgradecopy: source tables: %w", err)
	}
	for _, s := range p.systemTables {
		found := false
		for _, t := range p.tables {
			found = found || t.name == s
		}
		if !found {
			return nil, fmt.Errorf("upgradecopy: source system table %s is missing", s)
		}
	}
	// System tables first (users before the tables that reference it),
	// then the project's tables by name.
	sort.SliceStable(p.tables, func(i, j int) bool {
		a, b := p.tables[i], p.tables[j]
		if a.system != b.system {
			return a.system
		}
		if a.system && (a.name == "users") != (b.name == "users") {
			return a.name == "users"
		}
		return a.name < b.name
	})

	seqNames, err := strings1(ctx, tx, `
SELECT c.relname FROM pg_class c
 WHERE c.relnamespace = $1::regnamespace AND c.relkind = 'S'
   AND NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.classid = 'pg_class'::regclass AND d.objid = c.oid AND d.deptype = 'e')
 ORDER BY 1`, schema)
	if err != nil {
		return nil, fmt.Errorf("upgradecopy: source sequences: %w", err)
	}
	for _, n := range seqNames {
		v := sequenceValue{name: n}
		if err := tx.QueryRow(ctx, fmt.Sprintf(`SELECT last_value, is_called FROM %s`, qualified(schema, n))).
			Scan(&v.lastValue, &v.isCalled); err != nil {
			return nil, fmt.Errorf("upgradecopy: sequence %s: %w", n, err)
		}
		p.sequences = append(p.sequences, v)
	}

	if p.extensions, err = strings1(ctx, tx,
		`SELECT extname FROM pg_extension WHERE extnamespace = $1::regnamespace ORDER BY 1`, schema); err != nil {
		return nil, fmt.Errorf("upgradecopy: source extensions: %w", err)
	}

	mrows, err := tx.Query(ctx,
		`SELECT version, checksum FROM public.tenant_migrations WHERE project_id = $1 ORDER BY version`, projectID)
	if err != nil {
		return nil, fmt.Errorf("upgradecopy: migration history: %w", err)
	}
	for mrows.Next() {
		var m marker
		if err := mrows.Scan(&m.version, &m.checksum); err != nil {
			mrows.Close()
			return nil, fmt.Errorf("upgradecopy: migration history: %w", err)
		}
		p.markers = append(p.markers, m)
	}
	mrows.Close()
	if err := mrows.Err(); err != nil {
		return nil, fmt.Errorf("upgradecopy: migration history: %w", err)
	}

	if p.inventory, err = inventory(ctx, tx, schema, p.systemTables); err != nil {
		return nil, fmt.Errorf("upgradecopy: source objects: %w", err)
	}
	if p.columnTypes, err = columnTypes(ctx, tx, schema); err != nil {
		return nil, fmt.Errorf("upgradecopy: source column types: %w", err)
	}
	if p.columnACLTables, err = strings1(ctx, tx, columnACLTablesSQL, schema); err != nil {
		return nil, fmt.Errorf("upgradecopy: source column grants: %w", err)
	}
	if p.privileges, err = privileges(ctx, tx, schema, p.systemTables, p.columnACLTables); err != nil {
		return nil, fmt.Errorf("upgradecopy: source privileges: %w", err)
	}
	if p.bootstrapBodies, err = bootstrapBodies(ctx, tx, schema); err != nil {
		return nil, fmt.Errorf("upgradecopy: source functions: %w", err)
	}
	return p, nil
}

func runPgDump(ctx context.Context, src Source, schema, snapshot string, system []string, out string) error {
	bin := src.PgDump
	if bin == "" {
		bin = "pg_dump"
	}
	path, err := exec.LookPath(bin)
	if err != nil {
		return fmt.Errorf("upgradecopy: pg_dump: %w", err)
	}
	args := []string{
		"--schema-only", "--format=custom", "--file=" + out,
		"--no-owner", "--no-privileges", "--no-security-labels",
		"--no-tablespaces", "--no-publications", "--no-subscriptions",
		"--strict-names", `--schema="` + schema + `"`,
		"--snapshot=" + snapshot, fmt.Sprintf("--lock-wait-timeout=%dms", pgDumpLockWait.Milliseconds()),
	}
	for _, t := range system {
		args = append(args, `--exclude-table="`+schema+`"."`+t+`"`)
	}
	cfg := src.Pool.Config()
	return runTool(ctx, path, args, libpqEnv(cfg.ConnConfig, cfg.ConnString(), "eurobase-upgrade-dump"), "pg_dump")
}

func writeRestoreList(ctx context.Context, dst Target, dumpFile, listFile, schema string, logger *slog.Logger) error {
	path, err := exec.LookPath(pgRestoreBin(dst))
	if err != nil {
		return fmt.Errorf("upgradecopy: pg_restore: %w", err)
	}
	cmd := exec.CommandContext(ctx, path, "--list", dumpFile)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH")}
	var out, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("upgradecopy: pg_restore --list: %w: %s", err, firstLine(stderr.String()))
	}
	kept, dropped := filterTOC(out.String(), schema)
	logger.Info("upgradecopy: restore list", "skipped", len(dropped))
	return os.WriteFile(listFile, []byte(kept), 0o600)
}

func pgRestoreBin(dst Target) string {
	if dst.PgRestore == "" {
		return "pg_restore"
	}
	return dst.PgRestore
}

func runPgRestore(ctx context.Context, dst Target, cfg *pgx.ConnConfig, dumpFile, listFile, section string) error {
	path, err := exec.LookPath(pgRestoreBin(dst))
	if err != nil {
		return fmt.Errorf("upgradecopy: pg_restore: %w", err)
	}
	args := []string{
		"--section=" + section, "--use-list=" + listFile,
		"--no-owner", "--no-privileges", "--no-security-labels", "--no-tablespaces",
		"--single-transaction", "--exit-on-error",
		"--dbname=" + cfg.Database, dumpFile,
	}
	return runTool(ctx, path, args, libpqEnv(cfg, dst.OwnerDSN, "eurobase-upgrade-restore"), "pg_restore "+section)
}

// runTool runs a PostgreSQL client tool. Its error output goes into the
// returned error (first lines only): it names objects, not data. Hosts
// and passwords come from the environment, never from arguments.
func runTool(ctx context.Context, path string, args, env []string, what string) error {
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Env = env
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	cmd.WaitDelay = 5 * time.Second
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("upgradecopy: %s: %w: %s", what, err, firstLines(stderr.String(), 5))
	}
	return nil
}

func firstLine(s string) string { return firstLines(s, 1) }

func firstLines(s string, n int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) > n {
		lines = lines[:n]
	}
	return strings.Join(lines, " | ")
}

// resetTarget makes the target's tenant schema what the dedicated
// bootstrap makes it, without the sample table, plus the extensions the
// source schema has. It refuses a schema holding data Copy didn't put
// there.
func resetTarget(ctx context.Context, conn *pgx.Conn, schema string, opts Options, extensions []string) error {
	// The record of copies on this instance, kept on its own (a refused
	// copy rolls back everything below).
	for _, s := range []string{
		`CREATE TABLE IF NOT EXISTS public.eurobase_upgrade_copies (
		     schema_name text PRIMARY KEY,
		     project_id  uuid NOT NULL,
		     started_at  timestamptz NOT NULL DEFAULT now(),
		     finished_at timestamptz
		 )`,
		"REVOKE ALL ON public.eurobase_upgrade_copies FROM PUBLIC",
	} {
		if _, err := conn.Exec(ctx, s); err != nil {
			return fmt.Errorf("upgradecopy: target: %w", err)
		}
	}
	tx, err := conn.Begin(ctx)
	if err != nil {
		return fmt.Errorf("upgradecopy: target: begin: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if _, err := tx.Exec(ctx, "SET LOCAL lock_timeout = '10s'"); err != nil {
		return fmt.Errorf("upgradecopy: target: %w", err)
	}
	var finished *time.Time
	err = tx.QueryRow(ctx,
		`SELECT finished_at FROM public.eurobase_upgrade_copies WHERE schema_name = $1 FOR UPDATE`, schema).Scan(&finished)
	switch {
	case err == nil && finished != nil:
		return ErrAlreadyCopied
	case err == nil:
		// An unfinished Copy of this project: start over, unless anything
		// was written to the schema since it started (traffic reached the
		// target after a failed attempt).
		if err := requireNoWritesSince(ctx, tx, schema); err != nil {
			return err
		}
	case errors.Is(err, pgx.ErrNoRows):
		if err := requireFreshSchema(ctx, tx, schema); err != nil {
			return err
		}
	default:
		return fmt.Errorf("upgradecopy: target: %w", err)
	}

	if _, err := tx.Exec(ctx,
		`INSERT INTO public.eurobase_upgrade_copies (schema_name, project_id) VALUES ($1, $2)
		 ON CONFLICT (schema_name) DO UPDATE SET started_at = now(), finished_at = NULL`,
		schema, opts.ProjectID); err != nil {
		return fmt.Errorf("upgradecopy: target: %w", err)
	}
	name := opts.DisplayName
	if name == "" {
		name = schema
	}
	for _, s := range []string{
		"DROP SCHEMA IF EXISTS " + ident(schema) + " CASCADE",
	} {
		if _, err := tx.Exec(ctx, s); err != nil {
			return fmt.Errorf("upgradecopy: target: %w", err)
		}
	}
	var got string
	if err := tx.QueryRow(ctx, `SELECT public.provision_tenant($1::uuid, $2)`, opts.ProjectID, name).Scan(&got); err != nil {
		return fmt.Errorf("upgradecopy: target: provision_tenant: %w", err)
	}
	if got != schema {
		return fmt.Errorf("upgradecopy: target: provision_tenant made %s, want %s", got, schema)
	}
	// The sample table: the source's own todos (if it still has one)
	// comes with the restore.
	if _, err := tx.Exec(ctx, "DROP TABLE IF EXISTS "+qualified(schema, "todos")+" CASCADE"); err != nil {
		return fmt.Errorf("upgradecopy: target: %w", err)
	}
	for _, e := range extensions {
		if _, err := tx.Exec(ctx, fmt.Sprintf("CREATE EXTENSION IF NOT EXISTS %s WITH SCHEMA %s", ident(e), ident(schema))); err != nil {
			return fmt.Errorf("upgradecopy: target: extension %s: %w", e, err)
		}
		var in string
		if err := tx.QueryRow(ctx,
			`SELECT n.nspname FROM pg_extension e JOIN pg_namespace n ON n.oid = e.extnamespace WHERE e.extname = $1`, e).Scan(&in); err != nil {
			return fmt.Errorf("upgradecopy: target: extension %s: %w", e, err)
		}
		if in != schema {
			return fmt.Errorf("upgradecopy: target: extension %s is installed in %s, not in the project's schema", e, in)
		}
	}
	return tx.Commit(ctx)
}

// requireFreshSchema refuses a target schema with any rows in its system
// tables or any table besides them and the sample table.
func requireFreshSchema(ctx context.Context, tx pgx.Tx, schema string) error {
	var exists bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_namespace WHERE nspname = $1)`, schema).Scan(&exists); err != nil {
		return fmt.Errorf("upgradecopy: target: %w", err)
	}
	if !exists {
		return nil
	}
	allowed := append(query.TenantSystemTables(), "todos")
	var others int
	if err := tx.QueryRow(ctx,
		`SELECT count(*) FROM pg_catalog.pg_class
		  WHERE relnamespace = $1::regnamespace AND relkind IN ('r', 'p', 'v', 'm') AND NOT (relname = ANY($2))`,
		schema, allowed).Scan(&others); err != nil {
		return fmt.Errorf("upgradecopy: target: %w", err)
	}
	if others > 0 {
		return ErrTargetNotEmpty
	}
	// Only the bootstrap's functions, and the sample table's sample rows.
	var funcs int
	if err := tx.QueryRow(ctx,
		`SELECT count(*) FROM pg_catalog.pg_proc
		  WHERE pronamespace = $1::regnamespace AND NOT (proname = ANY($2))`,
		schema, []string{"auth_uid", "auth_role", "auth_email", "runner_vault_get"}).Scan(&funcs); err != nil {
		return fmt.Errorf("upgradecopy: target: %w", err)
	}
	if funcs > 0 {
		return ErrTargetNotEmpty
	}
	var todos int64
	if err := tx.QueryRow(ctx, `SELECT CASE WHEN to_regclass($1) IS NULL THEN 0 ELSE 1 END`, qualified(schema, "todos")).Scan(&todos); err != nil {
		return fmt.Errorf("upgradecopy: target: %w", err)
	}
	if todos == 1 {
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM `+qualified(schema, "todos")).Scan(&todos); err != nil {
			return fmt.Errorf("upgradecopy: target: %w", err)
		}
		if todos > 3 {
			return ErrTargetNotEmpty
		}
	}
	for _, t := range query.TenantSystemTables() {
		var has bool
		if err := tx.QueryRow(ctx, fmt.Sprintf(`SELECT EXISTS (SELECT 1 FROM %s)`, qualified(schema, t))).Scan(&has); err != nil {
			return fmt.Errorf("upgradecopy: target: %s: %w", t, err)
		}
		if has {
			return ErrTargetNotEmpty
		}
	}
	return nil
}

// requireNoWritesSince refuses to start a copy over when a system table
// has a row created after the unfinished copy started (rows Copy writes
// keep the source's created_at).
func requireNoWritesSince(ctx context.Context, tx pgx.Tx, schema string) error {
	tables, err := strings1(ctx, tx, `
SELECT c.relname FROM pg_catalog.pg_class c JOIN pg_catalog.pg_attribute a ON a.attrelid = c.oid
 WHERE c.relnamespace = $1::regnamespace AND c.relname = ANY($2) AND a.attname = 'created_at' AND NOT a.attisdropped`,
		schema, query.TenantSystemTables())
	if err != nil {
		// The schema may be gone after a failed first attempt.
		var exists bool
		if e := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_catalog.pg_namespace WHERE nspname = $1)`, schema).Scan(&exists); e == nil && !exists {
			return nil
		}
		return fmt.Errorf("upgradecopy: target: %w", err)
	}
	for _, t := range tables {
		var newer bool
		if err := tx.QueryRow(ctx, fmt.Sprintf(
			`SELECT EXISTS (SELECT 1 FROM %s WHERE created_at > (SELECT started_at FROM public.eurobase_upgrade_copies WHERE schema_name = $1))`,
			qualified(schema, t)), schema).Scan(&newer); err != nil {
			return fmt.Errorf("upgradecopy: target: %s: %w", t, err)
		}
		if newer {
			return fmt.Errorf("%w: %s has rows written after the unfinished copy started", ErrTargetNotEmpty, t)
		}
	}
	return nil
}

// copyData copies every table's rows (COPY, text format, the source
// snapshot), the sequences' values and the migration markers, in one
// target transaction.
func copyData(ctx context.Context, stx pgx.Tx, dconn *pgx.Conn, schema string, plan *sourcePlan, res *Result) error {
	dtx, err := dconn.Begin(ctx)
	if err != nil {
		return fmt.Errorf("upgradecopy: target: begin: %w", err)
	}
	defer dtx.Rollback(context.WithoutCancel(ctx)) //nolint:errcheck
	if err := applySettings(ctx, dtx, "SET LOCAL lock_timeout = '10s'"); err != nil {
		return fmt.Errorf("upgradecopy: target: %w", err)
	}
	dstTypes, err := columnTypes(ctx, dtx, schema)
	if err != nil {
		return fmt.Errorf("upgradecopy: target column types: %w", err)
	}

	for _, t := range plan.tables {
		if err := checkTargetColumns(t, plan.columnTypes, dstTypes); err != nil {
			return err
		}
		n, h, err := copyTable(ctx, stx, dtx, schema, t)
		if err != nil {
			return fmt.Errorf("upgradecopy: table %s: %w", t.name, err)
		}
		res.Tables = append(res.Tables, TableResult{Table: t.name, Rows: n, System: t.system, Checksum: h.sum})
	}

	for _, s := range plan.sequences {
		if _, err := dtx.Exec(ctx, `SELECT pg_catalog.setval($1::regclass, $2, $3)`,
			qualified(schema, s.name), s.lastValue, s.isCalled); err != nil {
			return fmt.Errorf("upgradecopy: sequence %s: %w", s.name, err)
		}
	}
	res.Sequences = len(plan.sequences)

	// Applied tenant migrations: the history stays on the shared cluster;
	// the target gets a marker per version so none is applied again
	// (MigrationExecutor.ApplyDedicated).
	if _, err := dtx.Exec(ctx, `DELETE FROM public.tenant_migration_markers WHERE schema_name = $1`, schema); err != nil {
		return fmt.Errorf("upgradecopy: markers: %w", err)
	}
	for _, m := range plan.markers {
		if _, err := dtx.Exec(ctx,
			`INSERT INTO public.tenant_migration_markers (schema_name, version, checksum) VALUES ($1, $2, $3)`,
			schema, m.version, m.checksum); err != nil {
			return fmt.Errorf("upgradecopy: marker %d: %w", m.version, err)
		}
	}
	res.Markers = len(plan.markers)
	return dtx.Commit(ctx)
}

// checkTargetColumns refuses a table whose source columns the target
// table doesn't have, or has with another type (text COPY would round or
// shift values without an error).
func checkTargetColumns(t sourceTable, srcTypes, dstTypes map[string]string) error {
	var problems []string
	for _, c := range t.columns {
		st, dt := srcTypes[t.name+"."+c], dstTypes[t.name+"."+c]
		switch {
		case dt == "":
			problems = append(problems, c+" missing")
		case st != dt:
			problems = append(problems, fmt.Sprintf("%s is %s on the source, %s on the target", c, st, dt))
		}
	}
	if len(problems) > 0 {
		return fmt.Errorf("upgradecopy: target table %s: %s", t.name, strings.Join(problems, "; "))
	}
	return nil
}

// copyTable streams one table from the source snapshot into the target
// and returns the source's row count and checksum (read in the same
// snapshot). A table with FORCE ROW LEVEL SECURITY is read in a savepoint
// that switches it off and is rolled back (as the compliance export does).
func copyTable(ctx context.Context, stx pgx.Tx, dtx pgx.Tx, schema string, t sourceTable) (int64, tableHash, error) {
	reader := stx
	if t.forced {
		sp, err := stx.Begin(ctx)
		if err != nil {
			return 0, tableHash{}, err
		}
		defer sp.Rollback(context.WithoutCancel(ctx)) //nolint:errcheck
		for _, s := range []string{
			"SET LOCAL lock_timeout = '5s'",
			"ALTER TABLE " + qualified(schema, t.name) + " NO FORCE ROW LEVEL SECURITY",
		} {
			if _, err := sp.Exec(ctx, s); err != nil {
				return 0, tableHash{}, err
			}
		}
		reader = sp
	}
	h, err := readHash(ctx, reader, schema, t.name, t.columns)
	if err != nil {
		return 0, tableHash{}, fmt.Errorf("checksum: %w", err)
	}

	if len(t.columns) == 0 {
		// A table without columns: COPY needs a column; its rows can't be
		// told apart anyway.
		tag, err := dtx.Exec(ctx, fmt.Sprintf(`INSERT INTO %s SELECT FROM generate_series(1, $1)`, qualified(schema, t.name)), h.rows)
		if err != nil {
			return 0, tableHash{}, err
		}
		return tag.RowsAffected(), h, nil
	}
	cols := make([]string, len(t.columns))
	for i, c := range t.columns {
		cols[i] = ident(c)
	}
	target := qualified(schema, t.name) + " (" + strings.Join(cols, ", ") + ")"

	pr, pw := io.Pipe()
	errc := make(chan error, 1)
	var copied int64
	go func() {
		tag, err := reader.Conn().PgConn().CopyTo(ctx, pw, "COPY "+target+" TO STDOUT")
		copied = tag.RowsAffected()
		pw.CloseWithError(err)
		errc <- err
	}()
	tag, werr := dtx.Conn().PgConn().CopyFrom(ctx, pr, "COPY "+target+" FROM STDIN")
	_ = pr.CloseWithError(errTargetClosed)
	rerr := <-errc
	switch {
	case rerr != nil && !causedBy(rerr, errTargetClosed):
		// The source failed first; the target's error only follows it.
		return 0, tableHash{}, fmt.Errorf("read: %w", rerr)
	case werr != nil:
		// The target refused (a constraint, a type): the source read
		// failed, if at all, only because the pipe closed.
		return 0, tableHash{}, fmt.Errorf("write: %w", werr)
	case rerr != nil:
		return 0, tableHash{}, fmt.Errorf("read: %w", rerr)
	}
	if tag.RowsAffected() != copied || copied != h.rows {
		return 0, tableHash{}, fmt.Errorf("%d rows in the snapshot, %d read, %d written", h.rows, copied, tag.RowsAffected())
	}
	return copied, h, nil
}

var errTargetClosed = errors.New("target closed the copy")

// causedBy: errors.Is, or the message (the driver may not wrap a writer's
// error).
func causedBy(err, target error) bool {
	return errors.Is(err, target) || strings.Contains(err.Error(), target.Error())
}

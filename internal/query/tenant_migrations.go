package query

// Tenant-level schema migrations — closes #190.
//
// Tenants previously had no sanctioned way to run versioned schema
// migrations: /v1/db/sql is SELECT-only, the DDL REST endpoints are
// imperative and unversioned, and `eurobase migrations` was a platform
// tool. This adds a single chokepoint through which every channel (CLI,
// console, MCP) applies versioned SQL against the tenant schema.
//
// Trust model (see the design comment on #190): platform plane only.
// The endpoint requires platform auth (PAT / console session, developer
// role minimum) — the same plane that already gets migrator-powered DDL
// via /platform/.../schema/*. Data-plane keys (anon/secret) deliberately
// cannot run migrations: a leaked secret key must never escalate from
// data exposure to schema destruction.
//
// Containment: the migration runs as eurobase_migrator with search_path
// pinned to the tenant schema, in one transaction, guarded by a
// per-project advisory lock. The validator below is defense-in-depth on
// top of that — it rejects the known escape hatches rather than trying
// to parse SQL.

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/eurobase/euroback/internal/tenantlogin"
)

// TenantMigration is one applied migration row.
type TenantMigration struct {
	Version   int64     `json:"version"`
	Name      string    `json:"name"`
	Checksum  string    `json:"checksum"`
	AppliedBy string    `json:"applied_by,omitempty"`
	AppliedAt time.Time `json:"applied_at"`
}

// maxMigrationSQLBytes bounds a single migration body. Large data loads
// belong in the data plane, not the migration channel.
const maxMigrationSQLBytes = 512 * 1024

// publicHelperAllowRe matches the public.* helper functions that tenant
// SQL legitimately references — RLS policy presets are built from
// public.is_service_role() / public.current_end_user_id(), and the
// sensitive-table policies use public.is_internal_auth_path(). These are
// blanked before the forbidden-schema scan so the general `public.` ban
// doesn't reject every realistic RLS policy.
//
// public.uuid_generate_v4 is deliberately NOT here: it's owned by the
// Scaleway bootstrap superadmin (not eurobase_migrator), so the per-tenant
// _ddl role can't be granted EXECUTE on it and a migration using it would
// fail at apply with an opaque "permission denied for function". It's
// rejected up front with a pointer to core gen_random_uuid() instead.
var publicHelperAllowRe = regexp.MustCompile(
	`(?i)\bpublic\s*\.\s*(is_service_role|current_end_user_id|is_internal_auth_path)\b`,
)

// uuidGenerateV4Re matches public.uuid_generate_v4() / uuid_generate_v4()
// so the channel can reject it with an actionable message (see above).
var uuidGenerateV4Re = regexp.MustCompile(`(?i)\b(public\s*\.\s*)?uuid_generate_v4\s*\(`)

// forbiddenMigSchemaRe rejects qualified references to schemas a tenant
// migration must not reach: the platform's public schema, catalogs, and
// any tenant schema (including the caller's own — search_path is pinned,
// so qualification is never needed; forbidding it keeps the regex free
// of per-request state).
var forbiddenMigSchemaRe = regexp.MustCompile(
	`(?i)\b(public|pg_catalog|information_schema|tenant_[a-z0-9_]+)\s*\.`,
)

// forbiddenMigStatementRes are escape hatches rejected outright. The
// scan runs on text with string literals, dollar-quoted bodies, and
// comments blanked, so function bodies don't false-positive — and,
// deliberately, are not scanned either: developer-authored function
// bodies are an accepted surface (the console's RPC-function endpoint
// already creates them under migrator). SECURITY DEFINER is the
// exception that must stay visible: it appears outside the body and
// would permanently capture migrator privileges in a tenant-callable
// function.
var forbiddenMigStatementRes = []struct {
	re  *regexp.Regexp
	msg string
}{
	{regexp.MustCompile(`(?i)\bsecurity\s+definer\b`), "SECURITY DEFINER functions are not allowed in migrations"},
	{regexp.MustCompile(`(?i)\b(commit|rollback|savepoint|prepare\s+transaction)\b`), "transaction control statements are not allowed — the migration already runs in a transaction"},
	{regexp.MustCompile(`(?i)\bbegin\s*;`), "transaction control statements are not allowed — the migration already runs in a transaction"},
	{regexp.MustCompile(`(?i)\b(set|reset)\s+(local\s+|session\s+)?(role|session_authorization|search_path)\b`), "changing role or search_path is not allowed in migrations"},
	{regexp.MustCompile(`(?i)\b(create|alter|drop)\s+(role|user|group|database|extension|event\s+trigger|publication|subscription|tablespace|server|foreign\s+data\s+wrapper)\b`), "managing roles, databases, extensions, or server objects is not allowed in migrations"},
	{regexp.MustCompile(`(?i)\b(create|drop|alter)\s+schema\b`), "schema management is not allowed — migrations run inside your project schema"},
	{regexp.MustCompile(`(?i)\b(grant|revoke)\b`), "GRANT/REVOKE are not allowed in migrations — access control is managed by the platform"},
	{regexp.MustCompile(`(?i)\balter\s+system\b`), "ALTER SYSTEM is not allowed"},
	{regexp.MustCompile(`(?i)\b(standard_conforming_strings|backslash_quote|escape_string_warning)\b`), "changing how string literals are parsed is not allowed in migrations"},
	{regexp.MustCompile(`(?i)\bcopy\b`), "COPY is not allowed in migrations — load data via the SDK or REST API"},
}

// ValidateTenantMigrationSQL rejects migration SQL that reaches outside
// the tenant schema or uses statements the channel forbids. Exported for
// the handler and tests.
func ValidateTenantMigrationSQL(sql string) error {
	trimmed := strings.TrimSpace(sql)
	if trimmed == "" {
		return errors.New("migration sql is empty")
	}
	if len(trimmed) > maxMigrationSQLBytes {
		return fmt.Errorf("migration sql exceeds %d bytes", maxMigrationSQLBytes)
	}

	stripped := stripSQLLiterals(trimmed)
	// uuid_generate_v4 (uuid-ossp) is owned by the Scaleway bootstrap
	// superadmin and ungrantable to the per-tenant _ddl role — reject it
	// early with a fix rather than let it fail opaquely at apply.
	if uuidGenerateV4Re.MatchString(stripped) {
		return errors.New("uuid_generate_v4() is not available to tenant migrations — use the built-in gen_random_uuid() instead")
	}
	// Blank the allowlisted public helpers (same length, so offsets still
	// match the original text), then scan for any remaining qualified
	// reference to a forbidden schema.
	scanned := publicHelperAllowRe.ReplaceAllStringFunc(stripped, func(m string) string {
		return strings.Repeat(" ", len(m))
	})
	if loc := forbiddenMigSchemaRe.FindStringIndex(scanned); loc != nil {
		return fmt.Errorf("migration references a forbidden schema (%s): only unqualified names in your project schema are allowed (RLS helpers like public.is_service_role() are exempt)",
			forbiddenReference(trimmed, scanned, loc))
	}
	for _, f := range forbiddenMigStatementRes {
		if f.re.MatchString(scanned) {
			return errors.New(f.msg)
		}
	}
	// Same rule as the SQL editor, transaction endpoint and cron: no
	// pg_-prefixed catalog objects, qualified or not (the check above only
	// sees qualified references, and catalog views resolve unqualified).
	if err := ValidateNoCatalogRefs(trimmed); err != nil {
		return err
	}
	// And the editor's role / session / privilege guard (set_config,
	// ALTER DEFAULT PRIVILEGES, OWNER TO, …), which the patterns above
	// only partly cover.
	return ValidateNoPrivilegeStatements(trimmed)
}

// forbiddenRefNameRe reads the object name after a schema qualifier: a
// plain identifier or a double-quoted one.
var forbiddenRefNameRe = regexp.MustCompile(`^\s*("(?:[^"]|"")*"|[\p{L}_][\p{L}\p{N}_$]*)`)

// forbiddenReference returns the forbidden qualified reference the scan
// found at loc (in scanned, which has the same length as original), with
// the object name read from the original text, e.g. `public.auth_uid`, so
// the error says what to change. Capped at 80 characters; control
// characters (possible inside a quoted name) become "?". When no name can
// be read (a comment after the dot, end of input), it is "public.…".
func forbiddenReference(original, scanned string, loc []int) string {
	qual := strings.Join(strings.Fields(scanned[loc[0]:loc[1]]), "")
	// stripSQLLiterals keeps every byte's position; the check guards the
	// offset arithmetic should that ever change.
	if len(original) != len(scanned) {
		return qual + "…"
	}
	name := forbiddenRefNameRe.FindStringSubmatch(original[loc[1]:])
	if name == nil {
		return qual + "…"
	}
	ref := strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return '?'
		}
		return r
	}, qual+name[1])
	if r := []rune(ref); len(r) > 80 {
		ref = string(r[:80]) + "…"
	}
	return ref
}

// MigrationChecksum is the canonical checksum of a migration body —
// sha256 over the trimmed SQL, hex-encoded. Used to make re-applies
// idempotent and to detect edited history.
func MigrationChecksum(sql string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(sql)))
	return hex.EncodeToString(sum[:])
}

// ErrMigrationChecksumMismatch is returned when a version is re-applied
// with different SQL than the recorded application.
var ErrMigrationChecksumMismatch = errors.New("this version was already applied with different sql — bump the version instead of editing an applied migration")

// tenantDDLRole is the per-tenant schema-scoped DDL LOGIN role name
// (migration 000063): owns its own schema's application tables, member of
// nothing, no public.* table access. The gateway connects AS this role to
// run a migration, so RESET ROLE inside a body lands on the same role and
// cannot pivot into another tenant.
func tenantDDLRole(schemaName string) string { return schemaName + "_ddl" }

// MigrationExecutor runs tenant migrations under per-tenant LOGIN roles.
//
// adminPool connects as eurobase_developer (member of migrator) and is
// used only to set the per-tenant role's login password (SET LOCAL ROLE
// eurobase_migrator; ALTER ROLE …). baseConnConfig is a template parsed
// from DATABASE_URL — each apply clones it, overrides User/Password to the
// per-tenant ddl role, and opens a short-lived connection so the migration
// runs as a role that can reach exactly one tenant. passwordSecret derives
// each role's password (HMAC-SHA256, hex — injection-safe in the ALTER
// ROLE literal). Nil/empty secret ⇒ Enabled()==false ⇒ the endpoint fails
// closed; migrations never run on a privileged pool.
type MigrationExecutor struct {
	adminPool      *pgxpool.Pool
	baseConnConfig *pgx.ConnConfig
	passwordSecret []byte
	// ensureLogin, when set, means the `_ddl` login is persistent (see
	// WithPersistentLogin): Apply ensures it instead of promoting and
	// demoting around each run.
	ensureLogin func(ctx context.Context, schema string) error
}

// WithPersistentLogin switches the executor to the persistent `_ddl` login
// (DDL_PERSISTENT_LOGIN, kept by the worker's tenantlogin.DDLEnsurer):
// ensure applies the login settings for one schema — idempotent, so a
// tenant the worker hasn't reached yet still works.
func (e *MigrationExecutor) WithPersistentLogin(ensure func(ctx context.Context, schema string) error) *MigrationExecutor {
	if e != nil {
		e.ensureLogin = ensure
	}
	return e
}

// NewMigrationExecutor builds an executor. Returns a disabled executor
// (Enabled()==false) when secret is empty or baseDSN can't be parsed.
func NewMigrationExecutor(adminPool *pgxpool.Pool, baseDSN string, secret []byte) *MigrationExecutor {
	e := &MigrationExecutor{adminPool: adminPool, passwordSecret: secret}
	if len(secret) == 0 || baseDSN == "" {
		return e
	}
	cfg, err := pgx.ParseConfig(baseDSN)
	if err != nil {
		return &MigrationExecutor{adminPool: adminPool} // disabled
	}
	e.baseConnConfig = cfg
	return e
}

// Enabled reports whether tenant migrations can run (secret + base DSN +
// admin pool all present).
func (e *MigrationExecutor) Enabled() bool {
	return e != nil && len(e.passwordSecret) > 0 && e.baseConnConfig != nil && e.adminPool != nil
}

// ddlRolePassword derives the per-tenant login password — HMAC-SHA256 of
// the schema under the shared secret, hex-encoded (safe to interpolate
// into an ALTER ROLE … PASSWORD literal).
func (e *MigrationExecutor) ddlRolePassword(schemaName string) string {
	mac := hmac.New(sha256.New, e.passwordSecret)
	mac.Write([]byte("ddlpw:" + schemaName))
	return hex.EncodeToString(mac.Sum(nil))
}

// setRoleLogin promotes (login=true, sets the password) or demotes
// (login=false, NOLOGIN) the per-tenant ddl role, run as migrator via the
// admin pool. ddlRole is a validated identifier; password is hex.
//
// On promote it also (re)grants CONNECT and verifies it actually took:
// GRANT CONNECT ON DATABASE as a non-owner migrator is a silent no-op
// (WARNING, not error), so if PUBLIC's CONNECT is revoked and migrator
// doesn't own the DB the role can't connect. has_database_privilege is
// true iff the role can connect (via the grant OR PUBLIC), so it's the
// authoritative check — fail loud here rather than with an opaque
// "permission denied for database" at connect time.
func (e *MigrationExecutor) setRoleLogin(ctx context.Context, schemaName, ddlRole, password string, login bool) error {
	tx, err := e.adminPool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin admin tx: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if _, err := tx.Exec(ctx, "SET LOCAL ROLE eurobase_migrator"); err != nil {
		return fmt.Errorf("set migrator role: %w", err)
	}
	if !login {
		if _, err := tx.Exec(ctx, fmt.Sprintf("ALTER ROLE %s WITH NOLOGIN", pgx.Identifier{ddlRole}.Sanitize())); err != nil {
			return fmt.Errorf("demote ddl role: %w", err)
		}
		return tx.Commit(ctx)
	}

	// Never reopen the shared copy of a project that moved to a database
	// of its own (#685): its logins stay closed.
	if moved, err := tenantlogin.SchemaMoved(ctx, tx, schemaName); err != nil {
		return err
	} else if moved {
		return tenantlogin.ErrSchemaMoved
	}
	if _, err := tx.Exec(ctx, fmt.Sprintf("ALTER ROLE %s WITH LOGIN PASSWORD '%s'", pgx.Identifier{ddlRole}.Sanitize(), password)); err != nil {
		return fmt.Errorf("promote ddl role: %w", err)
	}
	db := e.baseConnConfig.Database
	if _, err := tx.Exec(ctx, fmt.Sprintf("GRANT CONNECT ON DATABASE %s TO %s",
		pgx.Identifier{db}.Sanitize(), pgx.Identifier{ddlRole}.Sanitize())); err != nil {
		return fmt.Errorf("grant connect: %w", err)
	}
	var canConnect bool
	if err := tx.QueryRow(ctx, "SELECT has_database_privilege($1, $2, 'CONNECT')", ddlRole, db).Scan(&canConnect); err != nil {
		return fmt.Errorf("verify connect privilege: %w", err)
	}
	if !canConnect {
		return fmt.Errorf("tenant migrations misconfigured: role %q has no CONNECT on database %q and eurobase_migrator could not grant it — make eurobase_migrator the owner of the %q database (or grant it CONNECT … WITH GRANT OPTION) via the bootstrap owner", ddlRole, db, db)
	}

	// (Re)grant USAGE ON SCHEMA public and verify it took — same silent-no-op
	// hazard as CONNECT. On Scaleway, schema public is owned by
	// pg_database_owner (_rdb_superadmin), so eurobase_migrator can grant
	// USAGE only once the bootstrap owner has granted it USAGE … WITH GRANT
	// OPTION; otherwise the GRANT is a WARNING-not-error no-op. The _ddl role
	// needs USAGE to resolve the apply path's ad-hoc public.* references
	// (public.tenant_migration_checksum / record_tenant_migration bookkeeping,
	// and CREATE POLICY … public.is_service_role() in migration bodies) —
	// EXECUTE on those functions is not enough, schema USAGE is checked at
	// name-resolution time. has_schema_privilege is the authoritative check;
	// fail loud here rather than with an opaque "permission denied for schema
	// public" once we're connected as the role.
	if _, err := tx.Exec(ctx, fmt.Sprintf("GRANT USAGE ON SCHEMA public TO %s",
		pgx.Identifier{ddlRole}.Sanitize())); err != nil {
		return fmt.Errorf("grant public usage: %w", err)
	}
	var hasPublicUsage bool
	if err := tx.QueryRow(ctx, "SELECT has_schema_privilege($1, 'public', 'USAGE')", ddlRole).Scan(&hasPublicUsage); err != nil {
		return fmt.Errorf("verify public usage: %w", err)
	}
	if !hasPublicUsage {
		return fmt.Errorf("tenant migrations misconfigured: role %q has no USAGE on schema public and eurobase_migrator could not grant it — grant eurobase_migrator USAGE ON SCHEMA public … WITH GRANT OPTION via the bootstrap owner", ddlRole)
	}
	// The credential tables are the platform's: a migration body runs as
	// this role and gets no privilege on them (also when the persistent
	// login, whose keeper does the same, is off).
	if err := tenantlogin.RevokeCredentialAccess(ctx, tx, schemaName, ddlRole); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// Apply applies one versioned migration against the project's tenant
// schema. Returns applied=false (no error) when the identical
// version+checksum was already applied — re-runs are no-ops.
//
// Containment is by Postgres role privilege, not the validator. The
// gateway promotes tenant_<id>_ddl to LOGIN with a derived password (via
// the admin pool, as migrator), then opens a short-lived connection AS
// that role. The role owns only its own schema and is a member of nothing,
// so a body's UPDATE public.projects / tenant_other.* / RESET-ROLE pivot
// all fail at the permission layer. Bookkeeping uses the session_user-
// bound SECURITY DEFINER helpers (000063) — the role has no direct grant
// on public.tenant_migrations, so a body can neither forge nor read other
// projects' history. The validator stays as defense-in-depth.
//
// One transaction on the per-tenant connection: advisory-lock the project,
// idempotency check, run the body via the simple protocol (multi-statement
// is the point — the deliberate inverse of the cron-SQL single-statement
// hardening, GHSA-fjjq-cqq9-q793), record via the helper.
func (e *MigrationExecutor) Apply(ctx context.Context, projectID, schemaName string, version int64, name, sqlText string) (applied bool, err error) {
	if !e.Enabled() {
		return false, errors.New("tenant migrations are not enabled on this deployment")
	}
	if version <= 0 {
		return false, errors.New("version must be a positive integer")
	}
	if !validIdentRe.MatchString(schemaName) {
		return false, errors.New("invalid schema name")
	}
	if err := ValidateTenantMigrationSQL(sqlText); err != nil {
		return false, refused(err)
	}
	checksum := MigrationChecksum(sqlText)
	ddlRole := tenantDDLRole(schemaName)
	password := e.ddlRolePassword(schemaName)

	// Without a persistent login: promote the per-tenant role to LOGIN with
	// the derived password, run the migration, then demote it back to
	// NOLOGIN, so the login exists only during an apply. With a persistent
	// login (WithPersistentLogin) the worker keeps it — see below.
	cfg := e.baseConnConfig.Copy()
	cfg.User = ddlRole
	cfg.Password = password

	var conn *pgx.Conn
	if e.ensureLogin != nil {
		// Persistent login (DDL_PERSISTENT_LOGIN): the worker keeps the
		// role loginable, so just connect. Only when the login is refused
		// (a tenant the worker hasn't reached yet, or a password the
		// tenant changed) apply its settings and retry once — never on
		// every run, and never switch the login off: that would break the
		// project's other connections.
		conn, err = pgx.ConnectConfig(ctx, cfg)
		if err != nil && isLoginRefused(err) {
			if ensureErr := e.ensureLogin(ctx, schemaName); ensureErr != nil {
				return false, fmt.Errorf("ensure %s login: %w", ddlRole, ensureErr)
			}
			conn, err = pgx.ConnectConfig(ctx, cfg)
		}
		if err != nil {
			return false, fmt.Errorf("connect as %s: %w", ddlRole, err)
		}
	} else {
		// One retry covers the race where a concurrent apply for the same tenant
		// demoted the role to NOLOGIN between our promote and connect.
		for attempt := 0; attempt < 2; attempt++ {
			if err = e.setRoleLogin(ctx, schemaName, ddlRole, password, true); err != nil {
				return false, err
			}
			conn, err = pgx.ConnectConfig(ctx, cfg)
			if err == nil {
				break
			}
			if attempt == 1 {
				return false, fmt.Errorf("connect as %s: %w", ddlRole, err)
			}
		}
		// Demote back to NOLOGIN on the way out (best-effort; uses the parent
		// ctx so a cancelled request still attempts the lockdown).
		defer func() {
			_ = e.setRoleLogin(context.WithoutCancel(ctx), schemaName, ddlRole, "", false)
		}()
	}
	defer conn.Close(ctx)

	tx, err := conn.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("begin migration tx: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	// Serialize concurrent applies for this project.
	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1, 190))", projectID); err != nil {
		return false, fmt.Errorf("acquire migration lock: %w", err)
	}

	// Idempotency / tamper check via the session_user-bound helper (the
	// role has no direct SELECT on public.tenant_migrations).
	var existing *string
	if err := tx.QueryRow(ctx, "SELECT public.tenant_migration_checksum($1)", version).Scan(&existing); err != nil {
		return false, fmt.Errorf("check migration history: %w", err)
	}
	if existing != nil {
		if *existing == checksum {
			return false, nil // already applied, identical — no-op
		}
		return false, ErrMigrationChecksumMismatch
	}

	// Pin the execution context and run the body. current_user is already
	// tenant_<id>_ddl (we connected as it), so no SET ROLE is needed —
	// and a body's RESET ROLE lands right back here.
	if _, err := tx.Exec(ctx, "SET LOCAL search_path TO "+TenantSearchPath(schemaName, false)); err != nil {
		return false, fmt.Errorf("set search_path: %w", err)
	}
	// Same string-parsing setting as the other customer-SQL paths, so the
	// server reads the body the way the validator did.
	if _, err := tx.Exec(ctx, "SET LOCAL standard_conforming_strings = on"); err != nil {
		return false, fmt.Errorf("set standard_conforming_strings: %w", err)
	}
	if _, err := tx.Exec(ctx, "SET LOCAL statement_timeout = '60s'"); err != nil {
		return false, fmt.Errorf("set statement_timeout: %w", err)
	}
	// Service identity, as in the SQL editor on this same login: the
	// platform-managed tables (users, user_identities, storage_objects)
	// are under RLS for this role, and a migration that seeds or imports
	// users needs their service branch. The credential tables stay closed
	// (no privilege, and their policy doesn't admit the service role).
	if _, err := tx.Exec(ctx, "SELECT set_config('app.end_user_role', 'service', true)"); err != nil {
		return false, fmt.Errorf("set service identity: %w", err)
	}
	if err := withOwnerRightsGuard(ctx, tx, schemaName, func() error {
		if _, err := conn.PgConn().Exec(ctx, sqlText).ReadAll(); err != nil {
			return fmt.Errorf("migration failed: %w", err)
		}
		return nil
	}); err != nil {
		return false, err
	}

	// Record via the session_user-bound SECURITY DEFINER helper.
	if _, err := tx.Exec(ctx, "SELECT public.record_tenant_migration($1, $2, $3, $4)",
		version, name, sqlText, checksum); err != nil {
		return false, fmt.Errorf("record migration: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("commit migration: %w", err)
	}
	return true, nil
}

// dedicatedMarkerDDL creates, on a Team project's dedicated database, the
// table that records which migrations ran there. The history itself stays
// in public.tenant_migrations on the shared cluster (a platform table);
// the marker is written in the same transaction as the migration body, so
// if the shared history write fails after the dedicated commit, the next
// run sees the marker and records the history instead of running the body
// again. The dedicated bootstrap creates it; ApplyDedicated creates it on
// first use for an instance bootstrapped earlier. Owner only.
const dedicatedMarkerDDL = `CREATE TABLE IF NOT EXISTS public.tenant_migration_markers (
	schema_name text NOT NULL,
	version     bigint NOT NULL CHECK (version > 0),
	checksum    text NOT NULL,
	applied_at  timestamptz NOT NULL DEFAULT now(),
	PRIMARY KEY (schema_name, version)
);
REVOKE ALL ON public.tenant_migration_markers FROM PUBLIC`

// revokeMarkerAccessSQL removes any rights the instance's other roles may
// hold on the marker table (default privileges, a provider's setup), for
// the roles that exist. schemaName is a validated identifier.
func revokeMarkerAccessSQL(schemaName string) string {
	return fmt.Sprintf(`DO $m$
DECLARE r text;
BEGIN
	FOREACH r IN ARRAY ARRAY['eurobase_gateway', 'eurobase_readonly', '%s_func'] LOOP
		IF EXISTS (SELECT 1 FROM pg_catalog.pg_roles WHERE rolname = r) THEN
			EXECUTE format('REVOKE ALL ON public.tenant_migration_markers FROM %%I', r);
		END IF;
	END LOOP;
END
$m$`, schemaName)
}

// ErrMigrationRunning: another migration for the project holds the lock.
var ErrMigrationRunning = errors.New("another migration for this project is running — try again when it has finished")

// ErrMigrationNotRecorded: the migration was applied on the dedicated
// database but its history couldn't be written; the next run records it
// (without running the body again).
var ErrMigrationNotRecorded = errors.New("the migration was applied but not yet recorded — run it again to record it (it won't run twice)")

// DedicatedEnabled reports whether migrations can run on a Team project's
// dedicated database: only the shared bookkeeping pool is needed (the body
// runs on the dedicated owner pool from the request).
func (e *MigrationExecutor) DedicatedEnabled() bool {
	return e != nil && e.adminPool != nil
}

// ApplyDedicated applies one versioned migration on a Team project's
// dedicated database (ded: its owner pool), with the history on the shared
// cluster. Returns applied=false (no error) when the identical
// version+checksum is already recorded.
//
// The run is serialized on the dedicated database (the instance belongs to
// this project): a try-lock there, so a concurrent run gets
// ErrMigrationRunning instead of waiting. The shared cluster is touched
// only briefly — a history read before and an insert after the dedicated
// commit — so a long body never holds a shared-pool connection. In one
// dedicated transaction: marker check, body (same validator, pins and
// owner-rights guard as Apply), marker. A marker without a history row
// (the history write failed after the dedicated commit) is recorded on the
// next run without running the body again.
func (e *MigrationExecutor) ApplyDedicated(ctx context.Context, ded *pgxpool.Pool, projectID, schemaName string, version int64, name, sqlText string) (applied bool, err error) {
	if !e.DedicatedEnabled() || ded == nil {
		return false, errors.New("tenant migrations on a dedicated database are not available")
	}
	if version <= 0 {
		return false, errors.New("version must be a positive integer")
	}
	if !validIdentRe.MatchString(schemaName) {
		return false, errors.New("invalid schema name")
	}
	if err := ValidateTenantMigrationSQL(sqlText); err != nil {
		return false, refused(err)
	}
	checksum := MigrationChecksum(sqlText)

	// Shared history: recorded already → no-op or mismatch, without
	// touching the dedicated database.
	recorded, err := e.recordedChecksum(ctx, projectID, version)
	if err != nil {
		return false, err
	}
	if recorded != nil {
		if *recorded == checksum {
			return false, nil
		}
		return false, ErrMigrationChecksumMismatch
	}

	// Dedicated database: lock, marker check, body, marker — one transaction.
	dconn, err := ded.Acquire(ctx)
	if err != nil {
		return false, fmt.Errorf("connect to the dedicated database: %w", err)
	}
	defer dconn.Release()
	dtx, err := dconn.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("begin migration tx: %w", err)
	}
	defer dtx.Rollback(ctx) //nolint:errcheck
	var locked bool
	if err := dtx.QueryRow(ctx, "SELECT pg_try_advisory_xact_lock(hashtextextended($1, 190))", projectID).Scan(&locked); err != nil {
		return false, fmt.Errorf("acquire migration lock: %w", err)
	}
	if !locked {
		return false, ErrMigrationRunning
	}
	var markersExist bool
	if err := dtx.QueryRow(ctx, "SELECT to_regclass('public.tenant_migration_markers') IS NOT NULL").Scan(&markersExist); err != nil {
		return false, fmt.Errorf("check migration markers: %w", err)
	}
	if !markersExist {
		if _, err := dtx.Exec(ctx, dedicatedMarkerDDL); err != nil {
			return false, fmt.Errorf("create migration markers: %w", err)
		}
		if _, err := dtx.Exec(ctx, revokeMarkerAccessSQL(schemaName)); err != nil {
			return false, fmt.Errorf("restrict migration markers: %w", err)
		}
	}
	var marked *string
	if err := dtx.QueryRow(ctx,
		`SELECT checksum FROM public.tenant_migration_markers WHERE schema_name = $1 AND version = $2`,
		schemaName, version).Scan(&marked); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return false, fmt.Errorf("check migration marker: %w", err)
	}
	if marked != nil && *marked != checksum {
		return false, ErrMigrationChecksumMismatch
	}
	if marked == nil {
		if _, err := dtx.Exec(ctx, "SET LOCAL search_path TO "+TenantSearchPath(schemaName, false)); err != nil {
			return false, fmt.Errorf("set search_path: %w", err)
		}
		if _, err := dtx.Exec(ctx, "SET LOCAL standard_conforming_strings = on"); err != nil {
			return false, fmt.Errorf("set standard_conforming_strings: %w", err)
		}
		if _, err := dtx.Exec(ctx, "SET LOCAL statement_timeout = '60s'"); err != nil {
			return false, fmt.Errorf("set statement_timeout: %w", err)
		}
		// A database of the project's own: expansion warnings, never refusals.
		if err := withOwnerRightsGuard(WithDedicatedDB(ctx), dtx, schemaName, func() error {
			if _, err := dconn.Conn().PgConn().Exec(ctx, sqlText).ReadAll(); err != nil {
				return fmt.Errorf("migration failed: %w", err)
			}
			return nil
		}); err != nil {
			return false, err
		}
		// The body may have changed search_path; the marker is schema-qualified.
		if _, err := dtx.Exec(ctx,
			`INSERT INTO public.tenant_migration_markers (schema_name, version, checksum) VALUES ($1, $2, $3)`,
			schemaName, version, checksum); err != nil {
			return false, fmt.Errorf("record migration marker: %w", err)
		}
	}
	if err := dtx.Commit(ctx); err != nil {
		return false, fmt.Errorf("commit migration: %w", err)
	}

	// The body is committed: record the history even if the client has
	// gone away, within a short bound.
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	if err := e.recordHistory(rctx, projectID, version, name, sqlText, checksum); err != nil {
		slog.Error("tenant migration applied on the dedicated database but not recorded",
			"project_id", projectID, "version", version, "error", err)
		return false, ErrMigrationNotRecorded
	}
	return true, nil
}

// recordedChecksum reads a version's checksum from the shared history
// (nil when not recorded), in a short transaction as migrator.
func (e *MigrationExecutor) recordedChecksum(ctx context.Context, projectID string, version int64) (*string, error) {
	tx, err := e.adminPool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin history tx: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if _, err := tx.Exec(ctx, "SET LOCAL ROLE eurobase_migrator"); err != nil {
		return nil, fmt.Errorf("set migrator role: %w", err)
	}
	if _, err := tx.Exec(ctx, "SET LOCAL statement_timeout = '10s'"); err != nil {
		return nil, fmt.Errorf("set statement_timeout: %w", err)
	}
	var cs *string
	if err := tx.QueryRow(ctx,
		`SELECT checksum FROM public.tenant_migrations WHERE project_id = $1 AND version = $2`,
		projectID, version).Scan(&cs); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("check migration history: %w", err)
	}
	return cs, nil
}

// recordHistory writes the shared history row. A row already there with
// the same checksum (a concurrent recovery) is fine; a different one is a
// mismatch.
func (e *MigrationExecutor) recordHistory(ctx context.Context, projectID string, version int64, name, sqlText, checksum string) error {
	tx, err := e.adminPool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin history tx: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if _, err := tx.Exec(ctx, "SET LOCAL ROLE eurobase_migrator"); err != nil {
		return fmt.Errorf("set migrator role: %w", err)
	}
	if _, err := tx.Exec(ctx, "SET LOCAL statement_timeout = '10s'"); err != nil {
		return fmt.Errorf("set statement_timeout: %w", err)
	}
	var existing string
	err = tx.QueryRow(ctx,
		`INSERT INTO public.tenant_migrations (project_id, version, name, sql, checksum, applied_by)
		 VALUES ($1, $2, $3, $4, $5, 'dedicated database')
		 ON CONFLICT (project_id, version) DO NOTHING
		 RETURNING checksum`,
		projectID, version, name, sqlText, checksum).Scan(&existing)
	if errors.Is(err, pgx.ErrNoRows) {
		if err := tx.QueryRow(ctx,
			`SELECT checksum FROM public.tenant_migrations WHERE project_id = $1 AND version = $2`,
			projectID, version).Scan(&existing); err != nil {
			return fmt.Errorf("re-check history: %w", err)
		}
		if existing != checksum {
			return ErrMigrationChecksumMismatch
		}
	} else if err != nil {
		return fmt.Errorf("record migration: %w", err)
	}
	return tx.Commit(ctx)
}

// ListTenantMigrations returns the applied-migration history for a project.
func ListTenantMigrations(ctx context.Context, pool *pgxpool.Pool, projectID string) ([]TenantMigration, error) {
	rows, err := pool.Query(ctx,
		`SELECT version, name, checksum, COALESCE(applied_by, ''), applied_at
		 FROM public.tenant_migrations WHERE project_id = $1 ORDER BY version`,
		projectID)
	if err != nil {
		return nil, fmt.Errorf("list migrations: %w", err)
	}
	defer rows.Close()

	out := []TenantMigration{}
	for rows.Next() {
		var m TenantMigration
		if err := rows.Scan(&m.Version, &m.Name, &m.Checksum, &m.AppliedBy, &m.AppliedAt); err != nil {
			return nil, fmt.Errorf("scan migration: %w", err)
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// stripSQLLiterals blanks single-quoted strings, double-quoted
// identifiers, dollar-quoted bodies, and comments so token scans don't
// false-positive on quoted text. String and identifier boundaries follow
// the shared tokenizer (scanIdentifiersAndDots): E-prefixed strings use backslash
// escapes, and '$' inside an identifier is part of the name.
func stripSQLLiterals(sql string) string {
	out := make([]byte, 0, len(sql))
	blank := func(n int) {
		for i := 0; i < n; i++ {
			out = append(out, ' ')
		}
	}
	s := sql
	i, n := 0, len(s)
	for i < n {
		c := s[i]
		switch {
		case c == '\'':
			// An E prefix (a lone E/e word right before the quote) means
			// backslash escapes, as in the shared tokenizer.
			escaped := i >= 1 && (s[i-1] == 'E' || s[i-1] == 'e') && (i < 2 || !isIdentCont(s[i-2]))
			j, _ := skipQuoted(s, i, '\'', escaped)
			blank(j - i)
			i = j
		case c == '"':
			j, _ := skipQuoted(s, i, '"', false)
			blank(j - i)
			i = j
		case c == '$' && i > 0 && isIdentCont(s[i-1]):
			// Part of an identifier (e.g. a$b), not a dollar quote.
			out = append(out, c)
			i++
		case c == '$':
			// dollar-quote: $tag$ ... $tag$
			j := i + 1
			for j < n && (s[j] == '_' || isAlnumByte(s[j])) {
				j++
			}
			if j < n && s[j] == '$' {
				tag := s[i : j+1]
				end := strings.Index(s[j+1:], tag)
				if end >= 0 {
					total := (j + 1 + end + len(tag)) - i
					blank(total)
					i += total
					continue
				}
				// unterminated dollar quote: blank the rest
				blank(n - i)
				i = n
				continue
			}
			out = append(out, c)
			i++
		case c == '-' && i+1 < n && s[i+1] == '-':
			j := i
			for j < n && s[j] != '\n' {
				j++
			}
			blank(j - i)
			i = j
		case c == '/' && i+1 < n && s[i+1] == '*':
			depth := 1
			j := i + 2
			for j < n && depth > 0 {
				if j+1 < n && s[j] == '/' && s[j+1] == '*' {
					depth++
					j += 2
				} else if j+1 < n && s[j] == '*' && s[j+1] == '/' {
					depth--
					j += 2
				} else {
					j++
				}
			}
			blank(j - i)
			i = j
		default:
			out = append(out, c)
			i++
		}
	}
	return string(out)
}

func isAlnumByte(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
}

// isLoginRefused reports a server refusal of the login itself — wrong
// password (28P01) or a role that may not log in (28000) — as opposed to
// a network or capacity error.
func isLoginRefused(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && (pgErr.Code == "28P01" || pgErr.Code == "28000")
}

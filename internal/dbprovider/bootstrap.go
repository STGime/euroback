package dbprovider

// Team-tier M2.5 part 2b — bootstrap a fresh dedicated managed-PG
// instance for tenant SDK traffic.
//
// Flow, driven by ProvisionTeamDatabaseWorker after the provider
// reports state=active:
//
//   1. Open a short-lived connection to the dedicated instance as
//      the Scaleway-provisioned owner (eurobase_owner).
//   2. Apply dedicated_bootstrap.sql (extensions, public helpers,
//      NOLOGIN eurobase_gateway role, provision_tenant function).
//      Idempotent: safe to re-run on worker retry.
//   3. Set a fresh LOGIN password on eurobase_gateway and return
//      the plaintext to the caller so it can be sealed + stored.
//      Password never lands in the SQL bundle (which is source-tree
//      committed) and is never logged.
//   4. Call provision_tenant(project_id, name) to create the tenant
//      schema, tables, RLS policies, and grants.
//
// The runtime credential the caller receives here is what M2.5
// part 2a's project_databases.runtime_* columns hold. Once
// populated, PoolCache.Get picks it up automatically (via
// Record.EffectiveCredential) — SDK traffic then lands on the
// dedicated instance as a NON-OWNER, and RLS is enforced.

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
)

//go:embed dedicated_bootstrap.sql
var dedicatedBootstrapSQL string

// RuntimeCredential is the non-owner login the SDK pool cache
// authenticates as after bootstrap. Caller seals the Password
// through Cipher.Seal and writes ciphertext + nonce + version into
// project_databases.runtime_*. Plaintext is discarded immediately
// after sealing.
type RuntimeCredential struct {
	Username string
	Password string
}

// DeriveRuntimePassword produces the deterministic hex password
// for the eurobase_gateway login on a dedicated instance.
// HMAC-SHA256 over a shared secret + a per-instance salt
// (project_database_id) → 64 hex chars.
//
// Why deterministic (not random): the M4 `/connection/rotate` path
// aside, the runtime password is set by TWO uncoupled workers on
// this codebase — the provision worker (including its resume-on-
// retry path) and the backfill sweeper. If they generated random
// passwords, concurrent or re-run calls could ALTER ROLE with
// different values, and the persisted `runtime_password_ciphertext`
// could disagree with what Scaleway currently holds → pool cache
// opens with a stale password → silent auth failures. Deriving
// from a stable input ensures every ALTER sets the identical
// value, and any writer's ciphertext matches Scaleway.
//
// Same pattern as `_ddl` role passwords in
// internal/query/tenant_migrations.go (HMAC-SHA256, hex-encoded).
//
// Requires a non-empty secret. Ops sets RUNTIME_PASSWORD_SECRET in
// eurobase-secrets; a nil/empty secret is a configuration error
// the caller must surface (BootstrapDedicated does).
func DeriveRuntimePassword(secret []byte, projectDatabaseID string) string {
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte("runtime-pw:"))
	mac.Write([]byte(projectDatabaseID))
	return hex.EncodeToString(mac.Sum(nil))
}

// DeriveReadonlyPassword mirrors DeriveRuntimePassword for the
// eurobase_readonly login. Same secret input, distinct domain-
// separator tag so the two derived passwords can never collide even
// under identical projectDatabaseID. Same retry/idempotency reasoning:
// deterministic → every ALTER ROLE sets the identical value → the
// persisted ciphertext always matches Scaleway.
func DeriveReadonlyPassword(secret []byte, projectDatabaseID string) string {
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte("readonly-pw:"))
	mac.Write([]byte(projectDatabaseID))
	return hex.EncodeToString(mac.Sum(nil))
}

// BootstrapCredentials bundles the two non-owner credentials the
// dedicated bootstrap materialises: the runtime cred (read/write, SDK
// traffic) and the readonly cred (SELECT-only, M4 Direct Connection
// UI's "Read-only" toggle). Caller seals both passwords through
// Cipher.Seal and persists each into its own project_databases
// column set (runtime_* / readonly_*).
type BootstrapCredentials struct {
	Runtime  RuntimeCredential
	Readonly RuntimeCredential
}

// BootstrapDedicated brings a fresh dedicated instance to the point
// where it can serve SDK traffic as a non-owner runtime role:
//
//   * Extensions + helper functions installed.
//   * eurobase_gateway role created (NOLOGIN → LOGIN with the
//     supplied deterministic password).
//   * public.provision_tenant() defined.
//   * The tenant schema + tables + RLS policies + grants for the
//     given project_id installed via provision_tenant.
//
// Idempotent per project (schema-exists check inside
// provision_tenant), and idempotent per instance (all bootstrap
// SQL uses CREATE OR REPLACE / IF NOT EXISTS). A retried worker
// call sets the same deterministic password on eurobase_gateway
// and returns — so concurrent and re-run bootstraps for the same
// project always converge on the identical live credential.
//
// runtimePassword MUST be the deterministic value from
// DeriveRuntimePassword(secret, projectDatabaseID). The 64-char
// hex shape is enforced (isHexChars) as a defensive belt against a
// caller passing a random-shaped value that would (a) reintroduce
// the Scaleway/DB mismatch race, and (b) potentially embed a SQL
// literal in the one DDL statement pgx cannot bind-parameterise.
//
// Returns both non-owner credentials the caller must seal + persist:
// the runtime cred (eurobase_gateway, R/W) and the readonly cred
// (eurobase_readonly, SELECT-only). Also returns the tenant schema
// name. Both passwords echo their derived inputs; the SQL layer
// materialises them via ALTER ROLE and grants happen in
// provision_tenant.
func BootstrapDedicated(
	ctx context.Context,
	ownerDSN string,
	projectID, displayName string,
	runtimePassword string,
	readonlyPassword string,
	logger *slog.Logger,
) (*BootstrapCredentials, string, error) {
	if logger == nil {
		logger = slog.Default()
	}
	if runtimePassword == "" {
		return nil, "", errors.New("bootstrap: runtime password required — call DeriveRuntimePassword first")
	}
	if !isHexChars(runtimePassword) {
		return nil, "", errors.New("bootstrap: runtime password is not hex — refusing to inject into DDL")
	}
	if readonlyPassword == "" {
		return nil, "", errors.New("bootstrap: readonly password required — call DeriveReadonlyPassword first")
	}
	if !isHexChars(readonlyPassword) {
		return nil, "", errors.New("bootstrap: readonly password is not hex — refusing to inject into DDL")
	}

	// Short-lived owner connection. We don't cache this — a fresh
	// managed-PG instance is provisioned once and never bootstrapped
	// twice on the happy path. Retries pay the reconnect cost but
	// gain a clean-slate connection.
	connCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	cfg, err := pgx.ParseConfig(ownerDSN)
	if err != nil {
		return nil, "", fmt.Errorf("bootstrap: parse owner DSN: %w", err)
	}
	conn, err := pgx.ConnectConfig(connCtx, cfg)
	if err != nil {
		return nil, "", fmt.Errorf("bootstrap: connect as owner: %w", err)
	}
	defer conn.Close(context.Background()) //nolint:errcheck

	// Step 1: apply the shared bootstrap SQL. Idempotent — all
	// statements are CREATE ... IF NOT EXISTS, CREATE OR REPLACE
	// FUNCTION, or wrapped in DO $$ ... IF NOT EXISTS blocks.
	if _, err := conn.Exec(ctx, dedicatedBootstrapSQL); err != nil {
		return nil, "", fmt.Errorf("bootstrap: apply bootstrap.sql: %w", err)
	}
	logger.Info("dedicated bootstrap SQL applied")

	// Step 1b: pgcrypto + ext_pgcrypto, as on the shared cluster. Not
	// fatal: the worker's periodic pass installs it when it's missing.
	if err := EnsurePgcrypto(ctx, conn); err != nil {
		logger.Error("dedicated bootstrap: pgcrypto not installed; the worker retries", "error", err)
	}

	// Step 2: set the runtime password. Deterministic — every
	// bootstrap call for the same project sets the identical
	// value, so concurrent runners can't diverge Scaleway from
	// the persisted ciphertext.
	if _, err := conn.Exec(ctx,
		fmt.Sprintf(`ALTER ROLE eurobase_gateway WITH LOGIN PASSWORD '%s'`, runtimePassword),
	); err != nil {
		return nil, "", fmt.Errorf("bootstrap: set eurobase_gateway password: %w", err)
	}

	// Step 2b: set the readonly password. Same deterministic pattern
	// as the runtime password, distinct HMAC domain tag → the two
	// passwords never collide.
	if _, err := conn.Exec(ctx,
		fmt.Sprintf(`ALTER ROLE eurobase_readonly WITH LOGIN CONNECTION LIMIT %d PASSWORD '%s'`, ReadonlyConnLimit, readonlyPassword),
	); err != nil {
		return nil, "", fmt.Errorf("bootstrap: set eurobase_readonly password: %w", err)
	}

	// Step 3: provision the tenant schema. This is a call to the
	// function defined by step 1's SQL. Idempotent: if the schema
	// already exists (retry), provision_tenant returns the schema
	// name and exits early — see the pg_namespace guard. Per-tenant
	// grants for BOTH eurobase_gateway and eurobase_readonly live at
	// the end of provision_tenant's body.
	var schemaName string
	if err := conn.QueryRow(ctx,
		`SELECT public.provision_tenant($1::uuid, $2)`,
		projectID, displayName,
	).Scan(&schemaName); err != nil {
		return nil, "", fmt.Errorf("bootstrap: provision_tenant: %w", err)
	}
	logger.Info("tenant schema provisioned on dedicated instance",
		"project_id", projectID,
		"schema", schemaName)

	// Step 4 (#676): the edge-functions role + vault helper. Idempotent,
	// and run on every bootstrap — provision_tenant exits early on a
	// retry, this doesn't.
	if err := EnsureFuncRole(ctx, conn, schemaName); err != nil {
		return nil, "", fmt.Errorf("bootstrap: %w", err)
	}

	// Step 5: the read-only login finds the project's tables unqualified
	// (is_service_role() above already lets it read every row).
	if err := EnsureReadonlyAccess(ctx, conn, schemaName); err != nil {
		return nil, "", fmt.Errorf("bootstrap: %w", err)
	}

	return &BootstrapCredentials{
		Runtime: RuntimeCredential{
			Username: "eurobase_gateway",
			Password: runtimePassword,
		},
		Readonly: RuntimeCredential{
			Username: "eurobase_readonly",
			Password: readonlyPassword,
		},
	}, schemaName, nil
}

// LockdownReadonlyGrants forces eurobase_readonly to SELECT-only on
// the tenant schema. Needed because Scaleway RDB's
// PUT /rdb/v1/…/privileges endpoint (called by the worker after
// BootstrapDedicated to get CONNECT) with `permission=readonly` in
// fact grants MORE than SELECT — verified empirically against
// myteam3 today: after the API call, eurobase_readonly could
// INSERT into `tenant_….todos`. Their `readonly` naming is
// misleading; the effective grant looks like CRUD + a matching
// ALTER DEFAULT PRIVILEGES rule so future tables inherit it.
//
// This function REVOKEs the writes and re-asserts SELECT-only via
// both `ON ALL TABLES` (existing) and `ALTER DEFAULT PRIVILEGES`
// (future). Runs as eurobase_owner (the DSN's user), which has
// grantor rights on schemas it owns — no _rdb_superadmin required.
//
// Idempotent: repeat runs converge on the same state.
//
// Called from the worker path AFTER SetPrivilege so it always wins
// against the Scaleway API's implicit grants.
func LockdownReadonlyGrants(ctx context.Context, ownerDSN, schemaName string, logger *slog.Logger) error {
	if logger == nil {
		logger = slog.Default()
	}
	if schemaName == "" {
		return errors.New("lockdown readonly: schemaName required")
	}

	connCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	cfg, err := pgx.ParseConfig(ownerDSN)
	if err != nil {
		return fmt.Errorf("lockdown readonly: parse owner DSN: %w", err)
	}
	conn, err := pgx.ConnectConfig(connCtx, cfg)
	if err != nil {
		return fmt.Errorf("lockdown readonly: connect as owner: %w", err)
	}
	defer conn.Close(context.Background()) //nolint:errcheck

	stmts := []string{
		// Existing tables in the tenant schema — REVOKE all writes.
		fmt.Sprintf(`REVOKE INSERT, UPDATE, DELETE, TRUNCATE, REFERENCES, TRIGGER ON ALL TABLES IN SCHEMA %q FROM eurobase_readonly`, schemaName),
		// Existing sequences — REVOKE UPDATE (which allows nextval/setval writes);
		// SELECT + USAGE stay so cursor-based reads work.
		fmt.Sprintf(`REVOKE UPDATE ON ALL SEQUENCES IN SCHEMA %q FROM eurobase_readonly`, schemaName),
		// Future tables/sequences: reset default privileges from the
		// Scaleway grant back to SELECT-only. The ALTER DEFAULT
		// PRIVILEGES calls in provision_tenant already set SELECT;
		// this REVOKE strips any extras Scaleway added.
		fmt.Sprintf(`ALTER DEFAULT PRIVILEGES FOR ROLE eurobase_owner IN SCHEMA %q REVOKE INSERT, UPDATE, DELETE, TRUNCATE, REFERENCES, TRIGGER ON TABLES FROM eurobase_readonly`, schemaName),
		fmt.Sprintf(`ALTER DEFAULT PRIVILEGES FOR ROLE eurobase_owner IN SCHEMA %q REVOKE UPDATE ON SEQUENCES FROM eurobase_readonly`, schemaName),
		// Re-assert SELECT to be safe (idempotent; already there from
		// provision_tenant but explicit is better in a lockdown path).
		fmt.Sprintf(`GRANT SELECT ON ALL TABLES IN SCHEMA %q TO eurobase_readonly`, schemaName),
		fmt.Sprintf(`GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA %q TO eurobase_readonly`, schemaName),
	}
	for _, s := range stmts {
		if _, err := conn.Exec(ctx, s); err != nil {
			return fmt.Errorf("lockdown readonly: %s: %w", s, err)
		}
	}
	logger.Info("readonly role locked down to SELECT-only on tenant schema",
		"schema", schemaName)
	return nil
}

// isHexChars is a belt-and-suspenders check that a candidate
// password contains only hex characters — the shape DeriveRuntimePassword
// produces. Guards the one DDL statement pgx cannot bind-
// parameterise (`ALTER ROLE … PASSWORD '…'`) against a future
// caller passing a value that could embed a SQL literal.
func isHexChars(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F')) {
			return false
		}
	}
	return true
}

//go:embed dedicated_func_role.sql
var dedicatedFuncRoleSQL string

// EnsureFuncRole (re)defines public.ensure_tenant_func_role and applies it
// to schema on a dedicated instance, as its owner (#676): the tenant's
// <schema>_func role (NOLOGIN — tenantlogin sets the login) with exactly
// the shared cluster's privileges, and the <schema>.runner_vault_get
// helper. Idempotent. Run it again after the provider's SetPrivilege on
// the role, which may grant more (the lockdown strips it).
func EnsureFuncRole(ctx context.Context, db interface {
	Begin(context.Context) (pgx.Tx, error)
}, schema string) error {
	tx, err := db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("ensure function role: begin: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	// Don't queue behind the customer's own locks (it's their database);
	// the worker's next pass retries.
	if _, err := tx.Exec(ctx, `SET LOCAL lock_timeout = '5s'`); err != nil {
		return fmt.Errorf("ensure function role: %w", err)
	}
	if _, err := tx.Exec(ctx, dedicatedFuncRoleSQL); err != nil {
		return fmt.Errorf("apply dedicated_func_role.sql: %w", err)
	}
	if _, err := tx.Exec(ctx, `SELECT public.ensure_tenant_func_role($1)`, schema); err != nil {
		return fmt.Errorf("ensure_tenant_func_role: %w", err)
	}
	return tx.Commit(ctx)
}

// FuncRoleReady reports whether schema's function role and vault helper
// already exist on a dedicated instance. The worker's periodic pass only
// runs EnsureFuncRole when they don't, so it never re-grants privileges a
// Team customer revoked on their own database.
func FuncRoleReady(ctx context.Context, db interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, schema string) (bool, error) {
	var ok bool
	err := db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = $1)
		AND to_regprocedure(quote_ident($2) || '.runner_vault_get(text)') IS NOT NULL`,
		schema+"_func", schema).Scan(&ok)
	return ok, err
}

//go:embed dedicated_pgcrypto.sql
var dedicatedPgcryptoSQL string

// EnsurePgcrypto installs pgcrypto and its ext_pgcrypto wrappers on a
// dedicated instance, as its owner, laid out as on the shared cluster
// (migration 000170), so project SQL that uses digest(), crypt() … runs
// the same on both. Idempotent; refuses (error) when pgcrypto already
// lives in a schema other than public.
func EnsurePgcrypto(ctx context.Context, db interface {
	Begin(context.Context) (pgx.Tx, error)
}) error {
	tx, err := db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("ensure pgcrypto: begin: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	// It's the customer's database: don't queue behind their locks, and
	// don't run without a bound (the bootstrap passes its parent context).
	if _, err := tx.Exec(ctx, `SET LOCAL lock_timeout = '5s'; SET LOCAL statement_timeout = '60s'`); err != nil {
		return fmt.Errorf("ensure pgcrypto: %w", err)
	}
	if _, err := tx.Exec(ctx, dedicatedPgcryptoSQL); err != nil {
		return fmt.Errorf("apply dedicated_pgcrypto.sql: %w", err)
	}
	return tx.Commit(ctx)
}

// PgcryptoReady reports whether the ext_pgcrypto schema exists on a
// dedicated instance. The worker's periodic pass only runs EnsurePgcrypto
// when it doesn't, so it never redoes what a customer changed on their
// own database.
func PgcryptoReady(ctx context.Context, db interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}) (bool, error) {
	var ok bool
	err := db.QueryRow(ctx, `SELECT to_regnamespace('ext_pgcrypto') IS NOT NULL`).Scan(&ok)
	return ok, err
}

// System-table columns and indexes the shared cluster's provisioning has
// that dedicated instances bootstrapped before they were added lack
// (000104: email_tokens.attempts, the phone-code guess counter, and its
// lookup index). The worker's per-instance pass adds them.
const systemColumnsReadySQL = `
SELECT EXISTS (
    SELECT 1 FROM pg_catalog.pg_attribute
     WHERE attrelid = to_regclass(quote_ident($1) || '.email_tokens')
       AND attname = 'attempts' AND NOT attisdropped)
   AND to_regclass(quote_ident($1) || '.idx_email_tokens_user_type_expires') IS NOT NULL`

// SystemColumnsReady reports whether schema's system tables have the
// columns and indexes EnsureSystemColumns adds.
func SystemColumnsReady(ctx context.Context, db interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, schema string) (bool, error) {
	var ok bool
	err := db.QueryRow(ctx, systemColumnsReadySQL, schema).Scan(&ok)
	return ok, err
}

// EnsureSystemColumns adds them, as the instance owner. Idempotent. The
// column has a constant default, so adding it doesn't rewrite the table;
// both statements wait at most 5 s for the table's lock (it's the
// customer's database: the worker's next pass retries).
func EnsureSystemColumns(ctx context.Context, db interface {
	Begin(context.Context) (pgx.Tx, error)
}, schema string) error {
	tx, err := db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("ensure system columns: begin: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	table := pgx.Identifier{schema, "email_tokens"}.Sanitize()
	for _, s := range []string{
		`SET LOCAL lock_timeout = '5s'`,
		`SET LOCAL statement_timeout = '60s'`,
		`ALTER TABLE ` + table + ` ADD COLUMN IF NOT EXISTS attempts INT NOT NULL DEFAULT 0`,
		`CREATE INDEX IF NOT EXISTS idx_email_tokens_user_type_expires ON ` + table + ` (user_id, token_type, expires_at DESC)`,
	} {
		if _, err := tx.Exec(ctx, s); err != nil {
			return fmt.Errorf("ensure system columns: %w", err)
		}
	}
	return tx.Commit(ctx)
}
